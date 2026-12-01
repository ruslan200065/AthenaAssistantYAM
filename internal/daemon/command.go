package daemon

import (
	"context"
	"errors"
	"log"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/foreground"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/gateway"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/kws"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/spatial"
)

type audioChunk struct {
	pcm       []int16
	mics      [4][]int16
	seq       uint64
	end       time.Time
	direction directionEvidence
	hasDelays bool
}

type roomLevel struct {
	end uint64
	rms float64
}

type captureTap struct {
	d          *Daemon
	ch         chan audioChunk
	gain       float64
	wake       bool
	wakeVoice  bool // recent pre-roll already contains foreground speech
	pre        []int16
	preEnd     uint64
	lead       []int16
	room       float64
	background foreground.Room
	speaker    *spatial.Delays
	tv         *spatial.DelayProfile
	focus      focusedInput
	closeOnce  sync.Once
}

// The history and subscription share a lock so the same frame cannot be
// included in both the pre-roll and the live queue.
func (d *Daemon) beginTap(preRoll bool) *captureTap {
	d.mu.Lock()
	gain := d.settings.Gain
	d.mu.Unlock()

	d.histMu.Lock()
	defer d.histMu.Unlock()
	t := &captureTap{d: d, ch: d.rawAudio.add(256), gain: math.Max(1, math.Min(8, gain)), wake: preRoll}
	// Estimate the room from history preceding the latest wake or cue.
	levels := make([]float64, 0, len(d.roomHistory))
	for i := len(d.roomHistory) - 1; i >= 0 && len(levels) < 125; i-- {
		level := d.roomHistory[i]
		if d.histEnd-level.end >= kws.SampleRate*3/2 {
			levels = append(levels, level.rms)
		}
	}
	if len(levels) >= 40 {
		t.background = foreground.Estimate(levels)
		t.room = levels[len(levels)/4]
	}
	if preRoll {
		n := min(len(d.hist), kws.SampleRate*3/2)
		t.pre = append([]int16(nil), d.hist[len(d.hist)-n:]...)
		t.preEnd = d.histEnd
		t.speaker, t.tv = d.direction.wakeSource()
	}
	return t
}

func (d *Daemon) publishCommandAudio(raw []int16, end time.Time, mics [4][]int16, playback bool) {
	d.histMu.Lock()
	defer d.histMu.Unlock()
	const keep = kws.SampleRate * 4
	const roomKeep = kws.SampleRate * 12
	if playback {
		d.roomPower, d.roomSamples = 0, 0
	} else {
		for i := 0; i < len(raw); {
			n := min(len(raw)-i, voiceFrame-d.roomSamples)
			part := rmsOf(raw[i : i+n])
			d.roomPower += part * part * float64(n)
			d.roomSamples += n
			i += n
			if d.roomSamples == voiceFrame {
				d.roomHistory = append(d.roomHistory, roomLevel{d.histEnd + uint64(i), math.Sqrt(d.roomPower / voiceFrame)})
				d.roomPower, d.roomSamples = 0, 0
			}
		}
	}
	d.histEnd += uint64(len(raw))
	expired := 0
	for expired < len(d.roomHistory) && d.histEnd-d.roomHistory[expired].end > roomKeep {
		expired++
	}
	if expired > 0 {
		d.roomHistory = d.roomHistory[:copy(d.roomHistory, d.roomHistory[expired:])]
	}
	d.hist = append(d.hist, raw...)
	if len(d.hist) > keep {
		d.hist = d.hist[:copy(d.hist, d.hist[len(d.hist)-keep:])]
	}
	if !d.rawAudio.hasSubscribers() {
		return
	}
	direction, hasDelays := d.direction.recentDelays(end)
	d.commandFrame++
	frame := audioChunk{pcm: append([]int16(nil), raw...), end: end, seq: d.commandFrame,
		direction: direction, hasDelays: hasDelays}
	if len(mics[0]) == len(raw) && len(mics[1]) == len(raw) && len(mics[2]) == len(raw) && len(mics[3]) == len(raw) {
		storage := make([]int16, 4*len(raw))
		for i, channel := range mics {
			frame.mics[i] = storage[i*len(raw) : (i+1)*len(raw)]
			copy(frame.mics[i], channel)
		}
	}
	d.rawAudio.publish(frame)
}

func (t *captureTap) fromTV(frame audioChunk) bool {
	if t.tv == nil || !frame.hasDelays {
		return false
	}
	if t.speaker != nil && t.speaker.Distance(t.tv.Delays) < max(.38, 2*t.tv.Radius) {
		return false
	}
	radius := t.tv.Radius
	if t.speaker == nil {
		// With no speaker direction, require a tighter TV match and keep
		// any frame with evidence of a separate source.
		if frame.direction.hasAlternate {
			return false
		}
		radius *= .85
	}
	for _, delays := range frame.direction.delays {
		if delays.Distance(t.tv.Delays) > radius ||
			(t.speaker != nil && delays.Distance(*t.speaker) < max(.25, 1.4*t.tv.Radius)) {
			return false
		}
	}
	return t.speaker == nil || frame.direction.scanner == nil ||
		!frame.direction.scanner.DistinctPeak(frame.direction.levels, *t.tv, frame.direction.tvResponse, *t.speaker)
}

func (t *captureTap) fromSpeaker(frame audioChunk, pcm []int16) bool {
	if t.speaker == nil || rmsOf(pcm) < .003 {
		return false
	}
	if frame.direction.hasAlternate && frame.direction.alternate.Distance(*t.speaker) <= .24 {
		return true
	}
	return frame.hasDelays && frame.direction.delays[0].Distance(*t.speaker) <= .20 &&
		frame.direction.delays[1].Distance(*t.speaker) <= .20
}

func (t *captureTap) fromElsewhere(frame audioChunk) bool {
	if !t.focus.continuous || t.speaker == nil || t.tv == nil || !frame.hasDelays {
		return false
	}
	a, b := frame.direction.delays[0], frame.direction.delays[1]
	if a.Distance(b) > .18 || min(a.Distance(*t.speaker), b.Distance(*t.speaker)) < .50 {
		return false
	}
	return frame.direction.scanner == nil || !frame.direction.scanner.DistinctPeak(
		frame.direction.levels, *t.tv, frame.direction.tvResponse, *t.speaker)
}

func (t *captureTap) close() {
	t.closeOnce.Do(func() { t.d.rawAudio.remove(t.ch) })
}

type foregroundWindow struct {
	gate foreground.Gate
	lead []int16
}

func (w *foregroundWindow) add(pcm, toCore []int16, spatialSpeech bool) bool {
	w.lead = append(w.lead, toCore...)
	const leadSamples = kws.SampleRate / 2
	if len(w.lead) > leadSamples {
		w.lead = w.lead[:copy(w.lead, w.lead[len(w.lead)-leadSamples:])]
	}
	return spatialSpeech || foregroundIn(pcm, &w.gate)
}

const foregroundWait = 2200 * time.Millisecond

// A wake may already be over when the detector reports it. Check its recent
// audio first, then keep the start of any speech that follows.
func (t *captureTap) waitForForeground(ctx context.Context, wakeScore float32) bool {
	const wakeTailSamples = 9 * kws.SampleRate / 10
	wakeAudio := t.pre[max(0, len(t.pre)-wakeTailSamples):]
	wake := foreground.New(t.background)
	if foregroundIn(wakeAudio, &wake) {
		t.wakeVoice = true
		return true
	}
	if wakeScore >= .85 && (t.speaker != nil || !t.d.direction.wakeLooksLikeTV()) {
		quietWake := foreground.NewQuietWake(t.background)
		if foregroundIn(wakeAudio, &quietWake) {
			t.wakeVoice = true
			log.Printf("athena: quiet wake accepted (score %.3f)", wakeScore)
			return true
		}
		if wakeScore >= .97 {
			// A loud room can raise the conversation gate above a nearby wake.
			// Keep an acoustic floor and the TV direction veto for this case.
			evidence := foreground.NewQuietWake(foreground.Room{})
			if foregroundIn(wakeAudio, &evidence) {
				t.wakeVoice = true
				log.Printf("athena: confident wake accepted above background gate (score %.3f)", wakeScore)
				return true
			}
		}
	}

	timer := time.NewTimer(foregroundWait)
	defer timer.Stop()
	window := foregroundWindow{gate: foreground.New(t.background)}
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			log.Printf("athena: wake held locally: no foreground speech (room floor %.4f, upper %.4f)", t.background.Floor, t.background.Upper)
			return false
		case frame := <-t.ch:
			speaker := t.fromSpeaker(frame, frame.pcm)
			if t.speaker != nil && !speaker && t.fromTV(frame) {
				window.gate = foreground.New(t.background)
				continue
			}
			toCore, _ := t.commandPCM(frame, frame.pcm, speaker)
			if window.add(frame.pcm, toCore, speaker) {
				t.lead = window.lead
				return true
			}
		}
	}
}

func foregroundIn(pcm []int16, gate *foreground.Gate) bool {
	for i := 0; i < len(pcm); i += voiceFrame {
		part := pcm[i:min(i+voiceFrame, len(pcm))]
		if gate.Add(rmsOf(part), len(part)) {
			return true
		}
	}
	return false
}

// after trims only the part captured before the end of playback. This also
// works for frames queued while listen.ack was in flight.
func (c audioChunk) after(cutoff time.Time) []int16 {
	if cutoff.IsZero() {
		return c.pcm
	}
	if !c.end.After(cutoff) {
		return nil
	}
	available := min(c.end.Sub(cutoff), time.Duration(len(c.pcm))*time.Second/kws.SampleRate)
	count := int(available * kws.SampleRate / time.Second)
	return c.pcm[len(c.pcm)-count:]
}

// normalizeCommand lifts quiet speech to a comfortable level without touching
// already-loud samples.
func normalizeCommand(pcm []int16) []int16 {
	var peak int
	for _, s := range pcm {
		a := int(s)
		if a < 0 {
			a = -a
		}
		if a > peak {
			peak = a
		}
	}
	if peak < 100 || peak >= 30000 {
		return pcm
	}
	scale := 30000.0 / float64(peak)
	out := make([]int16, len(pcm))
	for i, s := range pcm {
		v := float64(s) * scale
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		out[i] = int16(v)
	}
	return out
}

// phraseEnd tracks unamplified 20 ms frames so workstation gain and large
// maind packets cannot hide the silence between words.
type phraseEnd struct {
	room            float64
	foregroundFloor float64
	voiced, quiet   int
	voiceRun        int
	peak            float64
}

const voiceFrame = kws.SampleRate / 50

func (v *phraseEnd) observe(pcm []int16) {
	v.observeAudio(pcm, false)
}

func (v *phraseEnd) observeAudio(pcm []int16, spatialSpeech bool) {
	for len(pcm) > 0 {
		n := min(voiceFrame, len(pcm))
		level := rmsOf(pcm[:n])
		pcm = pcm[n:]
		start := max(0.00035, min(0.012, v.room*2.5))
		gate := start
		hadSpeech := v.heard()
		if hadSpeech {
			gate = max(v.foregroundFloor, v.room*1.5, min(start, v.peak*0.24))
			if v.foregroundFloor > 0 {
				// Use some of the contrast from the current voice. Bound the
				// change to the room level so a shout cannot hide quiet words.
				gate = max(gate, min(v.peak*0.55, v.foregroundFloor*1.35))
			}
		} else {
			gate = max(start, v.foregroundFloor)
		}
		if spatialSpeech {
			gate = min(gate, .003)
		}
		if level >= gate {
			v.voiced += n
			v.peak = max(v.peak, level)
			v.voiceRun += n
			// In a noisy room, a brief peak from the TV is still part of
			// the pause. Require sustained speech to restart the silence clock.
			if v.foregroundFloor == 0 || !hadSpeech || v.voiceRun >= 3*voiceFrame {
				v.quiet = 0
				continue
			}
		} else {
			v.voiceRun = 0
		}
		if hadSpeech {
			v.quiet += n
		}
	}
}

func (v *phraseEnd) heard() bool { return v.voiced >= 4*voiceFrame }

func (d *Daemon) streamTurn(ctx context.Context, sess *gateway.Session, ack *gateway.Ack, tap *captureTap, wait, commandLimit time.Duration, muteUntil time.Time, onProcessing func()) (*gateway.Reply, int, error) {
	defer d.setMicLevel(0)
	const replyWait = 50 * time.Second
	readCtx, cancelRead := context.WithTimeout(ctx, wait+commandLimit+replyWait)
	type result struct {
		reply *gateway.Reply
		err   error
	}
	outcome := make(chan result, 1)
	readerDone := make(chan struct{})
	speechFinished := make(chan struct{})
	speechDone := speechFinished
	go func() {
		defer close(readerDone)
		reply, err := sess.ReadReply(readCtx, ack.UtteranceID, func() { close(speechFinished) })
		outcome <- result{reply, err}
	}()
	defer func() {
		cancelRead()
		<-readerDone
	}()

	capture := tap.ch
	if tap.wakeVoice {
		wait = min(wait, foregroundWait)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	gate := phraseEnd{room: tap.room, foregroundFloor: tap.background.Continuation()}
	endSilence := ack.EndSilenceSeconds
	if endSilence <= 0 {
		endSilence = 0.9
	}
	endSamples := int(max(0.4, min(2.0, endSilence)) * kws.SampleRate)
	firstVoice := false
	sent := 0
	tvSamples := 0
	var lastTV time.Time
	spatialSpeechSamples := 0
	focusedSamples := 0
	stopCapture := func() {
		capture = nil
		speechDone = nil
		d.setMicLevel(0)
		timer.Reset(replyWait)
		if onProcessing != nil {
			onProcessing()
		}
	}
	finish := func(reason string) error {
		log.Printf("athena: audio.end (%s), sent %.2f s", reason, float64(sent)/kws.SampleRate)
		if tvSamples > 0 {
			log.Printf("athena: direction treated %.2f s from the TV sector as background", float64(tvSamples)/kws.SampleRate)
		}
		if spatialSpeechSamples > 0 {
			log.Printf("athena: direction confirmed %.2f s from the speaker", float64(spatialSpeechSamples)/kws.SampleRate)
		}
		if focusedSamples > 0 {
			log.Printf("athena: beamformed %.2f s for Core", float64(focusedSamples)/kws.SampleRate)
		}
		stopCapture()
		return sess.FinishTurn(readCtx, gate.peak)
	}
	admitted := tap.wakeVoice || len(tap.lead) > 0 || !tap.background.Noisy()
	admission := foregroundWindow{gate: foreground.New(tap.background)}
	if admitted && len(tap.pre)+len(tap.lead) > 0 {
		initial := append(tap.pre, tap.lead...)
		if err := sess.WriteLead(readCtx, initial); err != nil {
			return nil, sent, err
		}
		sent += len(initial)
		if len(tap.lead) > 0 {
			gate.observe(tap.lead)
			firstVoice = true
			timer.Reset(commandLimit)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil, sent, ctx.Err()
		case <-speechDone:
			stopCapture()
		case <-timer.C:
			if capture == nil {
				return nil, sent, errors.New("gateway: таймаут ответа Core")
			}
			if !firstVoice && !gate.heard() && (!tap.wake || sent == 0) {
				log.Printf("athena: no foreground speech (room floor %.4f, upper %.4f)", tap.background.Floor, tap.background.Upper)
				return nil, sent, nil
			}
			if err := finish("speech_limit"); err != nil {
				return nil, sent, err
			}
		case res := <-outcome:
			sess.AcceptTerminal()
			return res.reply, sent, res.err
		case frame := <-capture:
			pcm := frame.after(muteUntil)
			if len(pcm) == 0 {
				continue
			}
			speaker := tap.fromSpeaker(frame, pcm)
			toCore, focused := tap.commandPCM(frame, pcm, speaker)
			tv := (firstVoice || tap.speaker != nil) && !speaker && tap.fromTV(frame)
			if tv {
				lastTV = frame.end
			} else if speaker || frame.hasDelays || frame.direction.hasAlternate {
				lastTV = time.Time{}
			}
			// TV direction can disappear briefly between analysis windows.
			// Keep advancing the silence clock, but keep uncertain PCM intact.
			tvGap := !lastTV.IsZero() && frame.end.Sub(lastTV) <= 200*time.Millisecond
			background := tvGap || (!speaker && tap.fromElsewhere(frame))
			if focused {
				focusedSamples += len(toCore)
				d.direction.markFocus(time.Now())
			}
			if tv {
				tvSamples += len(pcm)
			}
			if speaker {
				spatialSpeechSamples += len(pcm)
			}
			if !admitted {
				if background {
					admission.gate = foreground.New(tap.background)
				}
				admitted = !background && admission.add(pcm, toCore, speaker)
				if !admitted {
					continue
				}
				if err := sess.WriteLead(readCtx, admission.lead); err != nil {
					return nil, sent, err
				}
				sent += len(admission.lead)
				gate.observeAudio(admission.lead, speaker)
				admission.lead = nil
				firstVoice = true
				timer.Reset(commandLimit)
				continue
			}
			if background {
				gate.voiceRun = 0
				if gate.heard() {
					gate.quiet += len(pcm)
				}
				admission.gate = foreground.New(tap.background)
			} else {
				gate.observeAudio(pcm, speaker)
			}
			if !firstVoice && !background {
				postWakeVoice := speaker || gate.heard()
				if tap.wakeVoice {
					postWakeVoice = speaker || foregroundIn(pcm, &admission.gate)
				}
				if postWakeVoice {
					firstVoice = true
					timer.Reset(commandLimit)
				}
			}
			d.setMicLevel(math.Min(1, rmsOf(pcm)*tap.gain*8))
			if tv && firstVoice {
				// Keep timing, but do not append confirmed TV speech to STT.
				toCore = make([]int16, len(toCore))
			}
			if err := sess.WriteAudio(readCtx, toCore); err != nil {
				return nil, sent, err
			}
			sent += len(pcm)
			if firstVoice && gate.quiet >= endSamples {
				if err := finish("silence"); err != nil {
					return nil, sent, err
				}
			}
		}
	}
}

// capGate keeps the start threshold tied to the room but never above a level
// where ordinary speech would be ignored. A bad ambient estimate (residual
// playback, a fan switching on) used to push the gate to 0.6 and the station
// went deaf for the whole turn.
func capGate(gate, ambient float64) float64 {
	if ambient > 0 && ambient*1.25 > gate {
		gate = ambient * 1.25
	}
	if gate > 0.03 {
		gate = 0.03
	}
	return gate
}

// percentile returns the share-th percentile of a level window (0..1).
// It is used as the typical level of the current phrase: the average is too
// easily dragged by a single clap, the peak by a chime tail.
func rmsOf(pcm []int16) float64 {
	if len(pcm) == 0 {
		return 0
	}
	var sum float64
	for _, s := range pcm {
		f := float64(s) / 32768
		sum += f * f
	}
	return math.Sqrt(sum / float64(len(pcm)))
}

// quietRms is the background level of a buffer that also contains the wake word.
// A plain RMS would be dominated by the (clipped) wake word itself, so the
// level is the 25th percentile of 20 ms frames: the quiet part of the room.
func quietRms(pcm []int16) float64 {
	const frame = 320 // 20 ms at 16 kHz
	levels := make([]float64, 0, len(pcm)/frame+1)
	for i := 0; i+frame <= len(pcm); i += frame {
		levels = append(levels, rmsOf(pcm[i:i+frame]))
	}
	if len(levels) == 0 {
		return rmsOf(pcm)
	}
	sort.Float64s(levels)
	return levels[len(levels)/4]
}
