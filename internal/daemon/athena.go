package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/athena"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/gateway"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/luna"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/wav"
)

var errAthenaBusy = errors.New("athena: предыдущий запрос ещё выполняется")

// athenaSettings returns a snapshot safe to use outside d.mu.
func (d *Daemon) athenaSettings() Settings {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.settings
}

// runAthena handles one wake-word hit without touching native Alice. The
// first turn is a normal wake turn; every reply with listen=true opens a
// follow-up window on the same gateway session, with the stock listen sound
// and the LED animation again, until the core ends the dialogue.
func (d *Daemon) runAthena(ctx context.Context, wakeWord string, wakeScore float32, focused *wakePreRoll) error {
	if !d.athenaMu.TryLock() {
		return errAthenaBusy
	}
	defer d.athenaMu.Unlock()

	ctx, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()
	d.connectionMu.Lock()
	persistent, busy := d.stationRunning, d.stationCall != nil
	if !busy {
		d.stationTurnCancel = cancelTurn
	}
	d.connectionMu.Unlock()
	if busy {
		return errAthenaBusy
	}
	defer func() {
		d.connectionMu.Lock()
		d.stationTurnCancel = nil
		d.connectionMu.Unlock()
	}()

	cfg := d.athenaSettings()
	lc := luna.New(cfg.LunaURL)

	// Buffer the microphone from the wake moment. The core's listen.ack is a
	// round trip to the server, and speech that happens during it must not be
	// lost: without the tap a short phrase arrives as silence.
	tap := d.beginTap(wakeWord != "")
	defer tap.close()
	tap.applyWakePreRoll(focused)
	if tap.wake && !tap.wakeVoice && tap.background.Noisy() && !tap.waitForForeground(ctx, wakeScore) {
		return ctx.Err()
	}

	// Athena owns the ring for the whole turn: the music animation yields at
	// once, and the panel is cleared before they are allowed back.
	d.beginAthenaLED()
	defer d.endAthenaLED()

	// Never leave the matrix lit when the turn exits for any reason.
	defer func() {
		if cfg.LEDFeedback {
			clearLEDFramebuffer()
		}
	}()

	// The LED context is independent of a single turn: it is stopped
	// explicitly before TTS, restarted for every follow-up, and cancelled on
	// every exit path.
	ledCtx, ledCancel := context.WithCancel(ctx)
	defer ledCancel()

	var phaseShow *ledShow
	stopPhase := func() {
		phaseShow.stop(lc)
		phaseShow = nil
	}
	startPhase := func(mode ledMode, level func() float64) {
		if cfg.LEDFeedback {
			stopPhase()
			var azimuth *float64
			if mode == ledListen {
				azimuth = d.direction.listenAzimuth(tap.speaker, tap.wake)
				if azimuth != nil {
					log.Printf("led: speaker direction %.0f degrees", *azimuth)
				}
			}
			phaseShow = d.startLEDAnimation(ledCtx, mode, level, false, false, azimuth)
		}
	}
	defer stopPhase()
	startThinking := func() { startPhase(ledThink, nil) }

	startPhase(ledListen, d.micLevelValue)

	var sess *gateway.Session
	var err error
	if persistent {
		sess, err = d.borrowStationSession(ctx)
	} else {
		gw := gateway.New(cfg.AthenaURL, cfg.AthenaToken)
		gw.PreferWAV = cfg.TTSVoice == ""
		gw.MaxPhraseSeconds = cfg.RecognizeTimeoutSeconds
		sess, err = gw.Open(ctx)
	}
	if err != nil {
		if !errors.Is(err, errAthenaBusy) && ctx.Err() == nil {
			d.athenaError(ctx, lc, cfg)
		}
		return err
	}
	if persistent {
		defer func() {
			cleanupCtx, stop := context.WithTimeout(context.Background(), time.Second)
			defer stop()
			sess.ResetTurn(cleanupCtx)
		}()
	} else {
		defer sess.Close()
	}

	// Open the utterance before capturing: listen.ack carries
	// wait_for_speech_seconds, so the microphone stays open exactly as long as
	// the core expects instead of an arbitrary local 4 seconds.
	ack, err := sess.BeginTurn(ctx, false, 0, wakeWord, len(tap.pre))
	if err != nil {
		tap.close()
		stopPhase()
		return d.finishVoiceTurn(ctx, lc, cfg, nil, err)
	}

	var convID int64
	var muteUntil time.Time
	if wakeWord != "" {
		cueCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		d.playSound(cueCtx, lc, "wake")
		cancel()
	}
	followUpSeconds := 0
	room := tap.room
	background := tap.background
	speaker, tv := tap.speaker, tap.tv
	for {
		waitSeconds := max(ack.WaitForSpeechSeconds, ack.NoSpeechSeconds)
		if followUpSeconds > 0 {
			waitSeconds = min(waitSeconds, float64(followUpSeconds))
		}
		log.Printf("athena: listen.ack: wait=%.1fs, no_speech=%.1fs, end_silence=%.1fs", waitSeconds, ack.NoSpeechSeconds, ack.EndSilenceSeconds)
		wait := time.Duration(waitSeconds * float64(time.Second))
		commandLimit := time.Duration(cfg.RecognizeTimeoutSeconds) * time.Second
		if ack.MaxPhraseSeconds > 0 {
			commandLimit = min(commandLimit, time.Duration(ack.MaxPhraseSeconds)*time.Second)
		}
		reply, streamed, err := d.streamTurn(ctx, sess, ack, tap, wait, commandLimit, muteUntil, startThinking)
		tap.close()
		if err != nil || reply == nil || reply.Early {
			stopPhase()
			if reply != nil && reply.ConversationID != 0 {
				convID = reply.ConversationID
			}
			_ = sess.EndConversation(ctx, convID)
			return d.finishVoiceTurn(ctx, lc, cfg, reply, err)
		}
		log.Printf("athena: streamed %.1f s to the core (listen=%v end=%v)", float64(streamed)/16000, reply.Listen, reply.End)
		if strings.TrimSpace(reply.Text) != "" {
			if _, err := d.speakReply(ctx, cfg, reply.Text, reply.AudioURL, stopPhase); err != nil {
				stopPhase()
				_ = sess.PlaybackStopped(ctx, "error")
				return d.finishVoiceTurn(ctx, lc, cfg, nil, err)
			}
		}
		stopPhase()
		if err := sess.PlaybackStopped(ctx, "finished"); err != nil {
			return d.finishVoiceTurn(ctx, lc, cfg, nil, err)
		}

		convID = reply.ConversationID
		if !reply.Listen || reply.End {
			return sess.EndConversation(ctx, convID)
		}
		tap = d.beginTap(false)
		tap.speaker, tap.tv = speaker, tv
		tap.background = background // The latest history can contain the station’s own reply.
		tap.room = room             // The latest history can still contain the station’s TTS.
		startPhase(ledListen, d.micLevelValue)
		if cue := d.playSound(ctx, lc, "listen"); cue > 0 {
			muteUntil = time.Now().Add(cue + 150*time.Millisecond)
		} else {
			muteUntil = time.Time{}
		}

		followUpSeconds = reply.FollowUpTimeoutSeconds
		ack, err = sess.BeginTurn(ctx, true, convID, "", 0)
		if err != nil {
			tap.close()
			stopPhase()
			_ = sess.EndConversation(ctx, convID)
			return d.finishVoiceTurn(ctx, lc, cfg, nil, err)
		}
	}
}

func (d *Daemon) finishVoiceTurn(ctx context.Context, lc *luna.Client, cfg Settings, reply *gateway.Reply, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var drop *gateway.DropError
	var reason string
	if errors.As(err, &drop) {
		reason = drop.Reason
	} else if reply != nil && reply.Early {
		reason = reply.Reason
	}
	switch reason {
	case "wake_lost":
		d.wakeLost(ctx, cfg)
		return nil
	case "no_speech", "no_audio", "empty_audio", "listen_timeout", "speech_timeout", "wake_only", "wake_unconfirmed",
		"not_addressed", "playback_echo", "intercom_active", "too_quiet", "calibration":
		log.Printf("athena: listening finished without speech (%s)", reason)
		return nil
	}
	if err == nil && reply == nil {
		return nil
	}
	d.athenaError(ctx, lc, cfg)
	if err == nil {
		err = fmt.Errorf("gateway: диалог завершён (%s)", reason)
	}
	return err
}

// wakeLost hands the request over to the other station without an error sound.
func (d *Daemon) wakeLost(ctx context.Context, cfg Settings) {
	log.Printf("athena: wake_lost: another station accepted the request, handing off")
	if cfg.LEDFeedback {
		d.showWakeLostLED(ctx)
	}
}

// athenaError reports an explicit failure or rejection: the stock error sound
// plus one red heartbeat for 1.5 s, then the panel is turned off. Silence is
// handled separately and must not use this path.
func (d *Daemon) athenaError(ctx context.Context, lc *luna.Client, cfg Settings) {
	d.playSound(ctx, lc, "error")
	if cfg.LEDFeedback {
		pulseErrorLED(ctx, lc)
	}
}

// AskAthena is used by the test endpoint: it bypasses wake-word recognition.
func (d *Daemon) AskAthena(ctx context.Context, text string) error {
	if !d.athenaMu.TryLock() {
		return errAthenaBusy
	}
	defer d.athenaMu.Unlock()
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.New("athena: пустой текст")
	}
	return d.askAthena(ctx, d.athenaSettings(), text)
}

func (d *Daemon) askAthena(ctx context.Context, cfg Settings, text string) error {
	if cfg.AthenaURL == "" || cfg.AthenaToken == "" {
		return errors.New("athena: укажите URL и токен устройства")
	}
	ac := athena.New(cfg.AthenaURL, cfg.AthenaToken)
	resp, err := ac.Ask(ctx, text)
	if err != nil {
		return err
	}
	if strings.TrimSpace(resp.Reply) == "" {
		log.Printf("athena: empty reply (conversation %d)", resp.ConversationID)
		return nil
	}
	log.Printf("athena: reply %q (%.0f ms)", resp.Reply, float64(resp.LatencyMS))
	_, err = d.speakReply(ctx, cfg, resp.Reply, "", nil)
	return err
}

// speakReply synthesizes the answer, runs the inverted speaking animation for
// the real playback duration, and waits for Luna to finish playing. The
// caller can then send playback.stopped to the core and open a follow-up.
func (d *Daemon) speakReply(ctx context.Context, cfg Settings, reply, audioURL string, beforePlayback func()) (time.Duration, error) {
	if cfg.MuteReplies {
		return 0, nil
	}
	ac := athena.New(cfg.AthenaURL, cfg.AthenaToken)
	var pcm []int16
	var rate int
	var err error
	if audioURL != "" {
		pcm, rate, err = ac.FetchReplyWAV(ctx, audioURL)
		if err != nil {
			log.Printf("athena: cannot use Core reply audio: %v", err)
		}
	}
	if len(pcm) == 0 {
		pcm, rate, err = ac.TTS(ctx, reply, cfg.TTSVoice)
		if err != nil {
			return 0, err
		}
	}
	if len(pcm) == 0 {
		return 0, errors.New("athena: tts returned no audio")
	}
	playFor := time.Duration(len(pcm)) * time.Second / time.Duration(rate)
	d.muteDetection(playFor + time.Second)
	lc := luna.New(cfg.LunaURL)
	if beforePlayback != nil {
		beforePlayback()
	}

	var show *ledShow
	if cfg.LEDFeedback {
		show = d.startLEDAnimation(ctx, ledSpeak, speechLevel(pcm, rate), false, false, nil)
	}
	defer show.stop(lc)

	if err := lc.PlayWAV(ctx, wav.Encode(pcm, rate)); err != nil {
		return 0, err
	}
	log.Printf("athena: playing %d Hz, %.1f s", rate, float64(len(pcm))/float64(rate))
	select {
	case <-time.After(playFor + 500*time.Millisecond):
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	return playFor, nil
}

func (d *Daemon) athenaConfigView() map[string]any {
	d.mu.Lock()
	defer d.mu.Unlock()
	return map[string]any{
		"athena_url":                d.settings.AthenaURL,
		"athena_token_set":          d.settings.AthenaToken != "",
		"luna_url":                  d.settings.LunaURL,
		"channel":                   d.settings.Channel,
		"recognize_timeout_seconds": d.settings.RecognizeTimeoutSeconds,
		"tts_voice":                 d.settings.TTSVoice,
		"mute_replies":              d.settings.MuteReplies,
	}
}

func (d *Daemon) athenaHealth(ctx context.Context) map[string]any {
	cfg := d.athenaSettings()
	out := map[string]any{
		"athena_url":  cfg.AthenaURL,
		"luna_url":    cfg.LunaURL,
		"configured":  cfg.AthenaURL != "" && cfg.AthenaToken != "",
		"recognize_s": cfg.RecognizeTimeoutSeconds,
	}
	if cfg.AthenaURL != "" && cfg.AthenaToken != "" {
		ac := athena.New(cfg.AthenaURL, cfg.AthenaToken)
		resp, err := ac.Health(ctx)
		if err != nil {
			out["athena_error"] = err.Error()
		} else {
			out["athena"] = resp
		}
	}
	if cfg.LunaURL != "" {
		code, err := luna.New(cfg.LunaURL).Health(ctx)
		if err != nil {
			out["luna_error"] = err.Error()
		} else {
			out["luna_status"] = code
		}
	}
	return out
}
