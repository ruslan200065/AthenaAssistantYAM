package daemon

import (
	"context"
	"encoding/binary"
	"errors"
	"log"
	"os/exec"
	"strings"
	"time"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/gateway"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/luna"
)

const intercomFrame = 320

type stationCall struct {
	id            int64
	active        bool
	cancel        context.CancelFunc
	stopRing      context.CancelFunc
	mic, playback chan []byte
	failed        <-chan struct{}
	tail          []int16
}

func (d *Daemon) stationGateway(ctx context.Context) {
	for ctx.Err() == nil {
		cfg := d.athenaSettings()
		if cfg.AthenaURL != "" && cfg.AthenaToken != "" {
			gw := gateway.New(cfg.AthenaURL, cfg.AthenaToken)
			gw.Intercom = true
			gw.PreferWAV = cfg.TTSVoice == ""
			gw.MaxPhraseSeconds = cfg.RecognizeTimeoutSeconds
			session, err := gw.Open(ctx)
			if err == nil {
				d.connectionMu.Lock()
				d.stationSession = session
				d.connectionMu.Unlock()
				d.stationEvents(ctx, session, cfg)
				d.connectionMu.Lock()
				d.stationSession = nil
				d.connectionMu.Unlock()
				session.Close()
			} else if ctx.Err() == nil {
				log.Printf("athena: gateway offline: %v", err)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

func (d *Daemon) stationEvents(ctx context.Context, session *gateway.Session, cfg Settings) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var call *stationCall
	finish := func() {
		if call == nil {
			return
		}
		d.connectionMu.Lock()
		d.stationCall = nil
		d.connectionMu.Unlock()
		if call.stopRing != nil {
			call.stopRing()
		}
		if call.cancel != nil {
			call.cancel()
		}
		call = nil
	}
	defer finish()
	for {
		var failed <-chan struct{}
		if call != nil {
			failed = call.failed
		}
		select {
		case <-ctx.Done():
			return
		case <-session.Done():
			return
		case <-ticker.C:
			now := d.athenaSettings()
			if now.AthenaURL != cfg.AthenaURL || now.AthenaToken != cfg.AthenaToken ||
				now.TTSVoice != cfg.TTSVoice || now.RecognizeTimeoutSeconds != cfg.RecognizeTimeoutSeconds {
				return
			}
		case <-failed:
			_ = session.IntercomControl(ctx, "end", call.id)
			finish()
		case event, ok := <-session.IntercomEvents():
			if !ok {
				return
			}
			if len(event.PCM) != 0 {
				if call != nil && call.active {
					select {
					case call.playback <- event.PCM:
					default:
					}
				}
				continue
			}
			if event.Type == "command" && event.CommandID > 0 {
				if call != nil {
					_ = session.CommandResult(ctx, event.CommandID, "failed", "Идёт разговор")
				} else {
					go d.stationCommand(ctx, session, cfg, event)
				}
				continue
			}
			if event.SessionID <= 0 {
				continue
			}
			switch event.Type {
			case "intercom.invite", "intercom.ringing":
				if call != nil {
					continue
				}
				call = &stationCall{id: event.SessionID}
				if event.Type == "intercom.invite" && !event.Ring {
					if !d.openStationMedia(ctx, session, call) {
						_ = session.IntercomControl(ctx, "end", call.id)
						finish()
					} else if err := session.IntercomControl(ctx, "answer", call.id); err != nil {
						return
					}
				} else if event.Type == "intercom.invite" {
					ringCtx, stop := context.WithCancel(ctx)
					call.stopRing = stop
					go d.playSound(ringCtx, luna.New(cfg.LunaURL), "listen")
				}
			case "intercom.active":
				if call == nil || call.id != event.SessionID {
					continue
				}
				if call.stopRing != nil {
					call.stopRing()
				}
				if call.cancel == nil && !d.openStationMedia(ctx, session, call) {
					_ = session.IntercomControl(ctx, "end", call.id)
					finish()
					continue
				}
				d.connectionMu.Lock()
				call.active = true
				d.connectionMu.Unlock()
				log.Printf("athena: intercom %d active", call.id)
			case "intercom.ended":
				if call != nil && call.id == event.SessionID {
					log.Printf("athena: intercom %d ended", call.id)
					finish()
				}
			}
		}
	}
}

func (d *Daemon) openStationMedia(parent context.Context, session *gateway.Session, call *stationCall) bool {
	ctx, cancel := context.WithCancel(parent)
	player := exec.CommandContext(ctx, "aplay", "-q", "-D", "sysdefault:CARD=AMLAUGESOUND",
		"-t", "raw", "-f", "S16_LE", "-r", "16000", "-c", "1", "--buffer-time=80000", "--period-time=20000")
	sink, err := player.StdinPipe()
	if err == nil {
		err = player.Start()
	}
	if err != nil {
		cancel()
		if sink != nil {
			_ = sink.Close()
		}
		log.Printf("athena: intercom playback: %v", err)
		return false
	}
	call.cancel = cancel
	call.mic = make(chan []byte, 12)
	call.playback = make(chan []byte, 16)
	call.failed = ctx.Done()
	d.connectionMu.Lock()
	d.stationCall = call
	if d.stationTurnCancel != nil {
		d.stationTurnCancel()
	}
	d.connectionMu.Unlock()
	go func() {
		defer cancel()
		if err := player.Wait(); err != nil && ctx.Err() == nil {
			log.Printf("athena: intercom aplay exited: %v", err)
		}
	}()
	go func() {
		defer sink.Close()
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case frame := <-call.playback:
				if n, err := sink.Write(frame); err != nil || n != len(frame) {
					return
				}
			}
		}
	}()
	go func() {
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case frame := <-call.mic:
				if session.WriteIntercom(ctx, frame) != nil {
					return
				}
			}
		}
	}()
	return true
}

func (d *Daemon) sendStationMic(raw []int16) bool {
	d.connectionMu.Lock()
	defer d.connectionMu.Unlock()
	call := d.stationCall
	if call == nil {
		return false
	}
	if !call.active {
		return true
	}
	for len(raw) > 0 {
		count := min(intercomFrame-len(call.tail), len(raw))
		call.tail = append(call.tail, raw[:count]...)
		raw = raw[count:]
		if len(call.tail) != intercomFrame {
			continue
		}
		frame := make([]byte, intercomFrame*2)
		for i, sample := range call.tail {
			binary.LittleEndian.PutUint16(frame[i*2:], uint16(sample))
		}
		call.tail = call.tail[:0]
		select {
		case call.mic <- frame:
		default:
		}
	}
	return true
}

func (d *Daemon) borrowStationSession(ctx context.Context) (*gateway.Session, error) {
	waitCtx, stop := context.WithTimeout(ctx, 4*time.Second)
	defer stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		d.connectionMu.Lock()
		session, busy := d.stationSession, d.stationCall != nil
		d.connectionMu.Unlock()
		if busy {
			return nil, errAthenaBusy
		}
		if session != nil {
			select {
			case <-session.Done():
			default:
				return session, nil
			}
		}
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("athena: ядро не подключено")
		case <-ticker.C:
		}
	}
}

func (d *Daemon) stationCommand(ctx context.Context, session *gateway.Session, cfg Settings, event gateway.IntercomEvent) {
	id := event.CommandID
	if event.CommandKind != "tts" && event.CommandKind != "announce" {
		_ = session.CommandResult(ctx, id, "failed", "Эта команда не поддерживается")
		return
	}
	text := strings.TrimSpace(event.Payload.Text)
	if text == "" || cfg.MuteReplies {
		_ = session.CommandResult(ctx, id, "failed", "Озвучка выключена или текст пуст")
		return
	}
	if !d.athenaMu.TryLock() {
		_ = session.CommandResult(ctx, id, "failed", "Колонка занята")
		return
	}
	defer d.athenaMu.Unlock()
	d.connectionMu.Lock()
	if d.stationCall != nil {
		d.connectionMu.Unlock()
		_ = session.CommandResult(ctx, id, "failed", "Идёт разговор")
		return
	}
	playCtx, stop := context.WithTimeout(ctx, 30*time.Second)
	d.stationTurnCancel = stop
	d.connectionMu.Unlock()
	defer func() {
		stop()
		d.connectionMu.Lock()
		d.stationTurnCancel = nil
		d.connectionMu.Unlock()
	}()
	_ = session.CommandResult(ctx, id, "delivered", "")
	if _, err := d.speakReply(playCtx, cfg, text, "", nil); err != nil {
		_ = session.CommandResult(ctx, id, "failed", "Не удалось озвучить сообщение")
		return
	}
	_ = session.CommandResult(ctx, id, "done", "")
}
