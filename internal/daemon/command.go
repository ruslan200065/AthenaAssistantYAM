package daemon

import (
	"context"
	"errors"
	"log"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/gateway"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/kws"
)

var errNoAudio = errors.New("athena: нет аудио со станции")

// wakeSettle covers only the very start of the capture tap. The station used
// to ignore 800 ms after the wake word, which is exactly where a request
// spoken in one breath begins ("Афина, включи свет"): the command lost its
// first syllable and the recognizer got a tail. Quasar does not do this: it
// subscribes 80 ms *before* the spotter fires and streams everything. We keep
// the same idea — a small tail guard, no dead window.
const wakeSettle = 80 * time.Millisecond

// settleFor covers the follow-up chime plus a little tail.
func settleFor(sound time.Duration) time.Duration {
	s := sound + 100*time.Millisecond
	if s < 300*time.Millisecond {
		s = 300 * time.Millisecond
	}
	return s
}

// captureTap buffers the microphone from the wake moment until the network turn
// is ready. The core's listen.ack takes a round trip over the internet; without
// this tap the first half second of speech is lost and a short phrase arrives
// as silence.
type captureTap struct {
	d     *Daemon
	ch    chan []int16
	gain  float64
	start time.Time
	// ambient is the room level measured on the pre-roll *before* the wake word.
	// Measuring it from the captured buffer is wrong: the buffer already contains
	// the command, so the "room" ends up as loud as the voice and the gate closes.
	ambient float64

	mu  sync.Mutex
	buf []int16
}

const tapMaxSamples = 16000 * 10 // ten seconds is plenty

func (d *Daemon) beginTap() *captureTap {
	d.mu.Lock()
	gain := d.settings.Gain
	d.mu.Unlock()
	if gain <= 0 {
		gain = 1
	}
	t := &captureTap{d: d, ch: d.rawAudio.add(256), gain: gain, start: time.Now()}
	// Quasar subscribes a little before the spotter fires; we cannot, but we can
	// keep a rolling history of the raw stream and start the command with it.
	// Without this the first word after "Афина" is lost: the user says the whole
	// request while the wake word is still being confirmed.
	if preroll := d.recentRaw(kws.SampleRate * 3 / 2); len(preroll) > 0 {
		t.buf = append(t.buf, amplify(preroll, gain)...)
		t.start = time.Now().Add(-time.Duration(len(preroll)) * time.Second / kws.SampleRate)
		// The tail of the pre-roll is the wake word itself; the room is in front
		// of it. Drop 300 ms so a loud "Афина" cannot be mistaken for the room.
		if cut := len(preroll) - kws.SampleRate*3/10; cut > 8000 {
			t.ambient = quietRms(preroll[:cut])
		}
	}
	go func() {
		for pcm := range t.ch {
			amp := amplify(pcm, gain)
			t.mu.Lock()
			if room := tapMaxSamples - len(t.buf); room > 0 {
				if len(amp) > room {
					amp = amp[:room]
				}
				t.buf = append(t.buf, amp...)
			}
			t.mu.Unlock()
		}
	}()
	return t
}

// pushHistory keeps the last two seconds of the raw microphone stream so a wake
// hit can start the command slightly before the word was confirmed.
func (d *Daemon) pushHistory(raw []int16) {
	const keep = kws.SampleRate * 2
	d.histMu.Lock()
	d.hist = append(d.hist, raw...)
	if len(d.hist) > keep {
		d.hist = append([]int16(nil), d.hist[len(d.hist)-keep:]...)
	}
	d.histMu.Unlock()
}

// recentRaw returns up to n of the most recent raw samples.
func (d *Daemon) recentRaw(n int) []int16 {
	d.histMu.Lock()
	defer d.histMu.Unlock()
	if n <= 0 || len(d.hist) == 0 {
		return nil
	}
	if n > len(d.hist) {
		n = len(d.hist)
	}
	return append([]int16(nil), d.hist[len(d.hist)-n:]...)
}

// take returns what was buffered after the settle window and forgets it, so the
// live capture does not append the same samples twice.
func (t *captureTap) take(settle time.Duration) []int16 {
	t.mu.Lock()
	defer t.mu.Unlock()
	skip := int(settle.Seconds() * kws.SampleRate)
	out := []int16(nil)
	if skip < len(t.buf) {
		out = append([]int16(nil), t.buf[skip:]...)
	}
	t.buf = nil
	return out
}

// close unsubscribes; remove() closes the channel, which ends the collector.
func (t *captureTap) close() { t.d.rawAudio.remove(t.ch) }

// captureCommand waits for one spoken command after a wake hit. The station's
// microphone arrives very quiet (-55..-70 dBFS on the vqe channel), so the
// configured gain is applied to the samples themselves; without it the core and
// the recognizer only ever see near-silence. The VAD thresholds below work on
// the unamplified values, so a quiet mic still counts as speech.
// settle covers the wake chime: audio during it is ignored so the chime is not
// mistaken for speech and is not sent to the recognizer. Returns nil when
// nobody speaks.
func (d *Daemon) captureCommand(ctx context.Context, tap *captureTap, max, settle, waitFor time.Duration, onLevel func(float64), onAudio func([]int16)) ([]int16, error) {
	d.mu.Lock()
	ok := d.audioOK
	d.mu.Unlock()
	if !ok {
		return nil, errNoAudio
	}
	own := false
	if tap == nil {
		tap = d.beginTap()
		own = true
	}
	if own {
		defer tap.close()
	}
	gain := tap.gain
	if gain <= 0 {
		gain = 1
	}

	if onLevel != nil {
		onLevel(0)
		defer onLevel(0)
	}

	// Speech that arrived while the core was answering listen.ack.
	buf := tap.take(settle)
	// Stream it right away: the core closes a turn that has been open for four
	// seconds without a single audio frame, and the station used to keep the
	// whole phrase locally until the very end.
	if onAudio != nil && len(buf) > 0 {
		onAudio(append([]int16(nil), buf...))
	}
	// The tap starts one and a half seconds before the wake word, so the
	// beginning of the buffer is the room with nobody talking. Measure it once:
	// that is the most reliable background level we can get, and it never
	// contains the command itself.
	ambientSeed := tap.ambient
	if ambientSeed <= 0 {
		if pre := len(buf); pre > 0 {
			if pre > 32000 {
				pre = 32000
			}
			ambientSeed = quietRms(buf[:pre])
		}
	}
	start := tap.start
	settleUntil := start.Add(settle)

	// wait_for_speech_seconds is the window in which the user may start
	// speaking. It starts after the wake chime has died down, not while the
	// station is still playing its own sound, otherwise a third of the core's
	// window is lost before the microphone is effectively open.
	waitSpeech := settle + waitFor
	if waitFor <= 0 {
		waitSpeech = settle + 4*time.Second
	}
	if max < waitSpeech {
		waitSpeech = max
	}
	timer := time.NewTimer(max)
	defer timer.Stop()

	noise := 0.004
	const floorRMS = 0.0005
	// peak is the loudest frame of the current utterance. Once we know how loud
	// the speaker is, the silence threshold is measured against that peak: a
	// quiet voice at 0.04 must still count as speech after a 0.21 syllable.
	speaking := false
	peak := 0.0
	levels := make([]float64, 0, 256)
	ambient := ambientSeed
	// Chunks are 400 ms each; two of them give a reliable room level without
	// eating into a short command.
	ambientChunks := 2
	chunks := 0
	var silenceMS, voicedMS int
	loudChunks := 0
	lastLog := time.Now()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			if !speaking || voicedMS < 120 {
				return nil, nil
			}
			return normalizeCommand(trimCommand(buf)), nil
		case pcm := <-tap.ch:
			if time.Now().Before(settleUntil) {
				continue
			}
			buf = append(buf, amplify(pcm, gain)...)
			if onAudio != nil {
				onAudio(amplify(pcm, gain))
			}
			lvl := rmsOf(pcm) * gain
			if onLevel != nil {
				onLevel(math.Min(1, lvl*8))
			}
			ms := len(pcm) * 1000 / kws.SampleRate
			if ms <= 0 {
				continue
			}
			chunks++
			// Everything below is measured in the amplified domain: the stream
			// that actually goes to the recognizer. vqe_gain arrives at ~0.001
			// RMS, so an unamplified threshold would never call it speech.
			gate := math.Max(floorRMS*gain, noise*2.0)
			// Calibrate the room right after the chime, before anyone speaks.
			// Without this the noise estimate stays at its 0.004 seed while a
			// TV or a fan keeps the channel at 0.04, and the hum is taken for
			// speech until the utterance limit. The window is counted in chunks,
			// not from `start`: the pre-roll moves `start` a second into the
			// past, so a clock-based window closes before the first chunk.
			if !speaking && voicedMS == 0 && chunks <= ambientChunks {
				if ambient <= 0 {
					ambient = lvl
				} else if lvl < ambient*3 {
					ambient = 0.8*ambient + 0.2*lvl
				}
			}
			gate = capGate(gate, ambient)
			thr := gate
			if speaking {
				// Relative to the typical level of this phrase, not its single
				// loudest frame and not a running average: a fan that keeps the
				// room at 0.017 must not glue the phrase together for nine
				// seconds after the person has stopped talking.
				base := percentile(levels, 0.75)
				if base <= 0 {
					base = lvl
				}
				thr = math.Max(floorRMS*gain*0.5, math.Min(peak*0.15, base*0.6))
				if ambient > 0 {
					thr = math.Max(thr, ambient*1.3)
				}
			}
			if lvl >= gate {
				if len(levels) < 256 {
					levels = append(levels, lvl)
				} else {
					copy(levels, levels[1:])
					levels[len(levels)-1] = lvl
				}
			}
			if time.Since(lastLog) >= 2*time.Second {
				lastLog = time.Now()
				log.Printf("athena: level rms=%.5f thr=%.5f peak=%.5f speaking=%v voiced=%dms silence=%dms",
					lvl, thr, peak, speaking, voicedMS, silenceMS)
			}
			if !speaking {
				if lvl < noise*2 {
					noise = 0.98*noise + 0.02*lvl
				}
				// A backup trigger: a person clearly louder than the room must be
				// heard even if the gate was seeded by a bad ambient estimate
				// (residual playback, a fan switching on, a TV tail).
				if ambient > 0 && lvl > ambient*1.15 {
					loudChunks++
				} else {
					loudChunks = 0
				}
				if lvl >= gate || (loudChunks >= 3 && time.Since(start) > waitSpeech/2) {					speaking = true
					peak = lvl
					voicedMS, silenceMS = ms, 0
				} else if time.Since(start) >= waitSpeech {
					return nil, nil
				}
				continue
			}
			if lvl > peak {
				peak = lvl
			}
			if lvl >= thr {
				voicedMS += ms
				silenceMS = 0
			} else {
				silenceMS += ms
			}
			if silenceMS >= 1200 {
				if voicedMS < 120 {
					return nil, nil
				}
				return normalizeCommand(trimCommand(buf)), nil
			}
		}
	}
}

// amplify scales captured samples by the configured gain, clamping so a loud
// room cannot wrap around into noise.
func amplify(pcm []int16, gain float64) []int16 {
	if gain <= 1 {
		return pcm
	}
	out := make([]int16, len(pcm))
	for i, s := range pcm {
		v := float64(s) * gain
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		out[i] = int16(v)
	}
	return out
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

// trimCommand drops leading/trailing room noise while keeping a little
// context for the recognizer.
func trimCommand(pcm []int16) []int16 {
	s, e, ok := kws.FindSpeech(pcm)
	if !ok {
		return pcm
	}
	pad := kws.SampleRate / 10 // 100 ms
	s = max(0, s-pad)
	e = min(len(pcm), e+pad)
	return pcm[s:e]
}

// streamTurn forwards microphone audio to the core and stops as soon as the core
// answers. Quasar works the same way: local VAD is disabled (`vadEnabled: false`)
// and the server decides where the phrase ends. There is no local threshold to
// tune, so a noisy room cannot glue the phrase together.
func (d *Daemon) streamTurn(ctx context.Context, sess *gateway.Session, tap *captureTap, max, settle time.Duration, muteUntil time.Time) (*gateway.Reply, int, error) {
	if pre := tap.take(settle); len(pre) > 0 {
		if err := sess.WriteAudio(pre); err != nil {
			return nil, 0, err
		}
	}
	timer := time.NewTimer(max)
	defer timer.Stop()
	outcome := make(chan struct {
		reply *gateway.Reply
		err   error
	}, 1)
	go func() {
		reply, err := sess.ReadReply()
		outcome <- struct {
			reply *gateway.Reply
			err   error
		}{reply, err}
	}()
	sent := 0
	level := 0.0
	for {
		select {
		case <-ctx.Done():
			_ = sess.FinishTurn(level)
			return nil, sent, ctx.Err()
		case <-timer.C:
			_ = sess.FinishTurn(level)
			// The answer may already be on its way; wait for it, but not forever:
			// a half-dead link used to leave the station hanging with no cue.
			select {
			case res := <-outcome:
				return res.reply, sent, res.err
			case <-time.After(10 * time.Second):
				return nil, sent, errors.New("gateway: нет ответа после audio.end")
			}
		case res := <-outcome:
			_ = sess.FinishTurn(level)
			return res.reply, sent, res.err
		case pcm := <-tap.ch:
			if !muteUntil.IsZero() && time.Now().Before(muteUntil) {
				// The wake chime is playing through the speaker; it must not go
				// to the recognizer as if it were the user's voice.
				continue
			}
			level = rmsOf(pcm) * tap.gain
			d.setMicLevel(math.Min(1, level*8))
			if err := sess.WriteAudio(amplify(pcm, tap.gain)); err != nil {
				_ = sess.FinishTurn(level)
				return nil, sent, err
			}
			sent += len(pcm)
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
func percentile(levels []float64, share float64) float64 {
	if len(levels) == 0 {
		return 0
	}
	sorted := append([]float64(nil), levels...)
	sort.Float64s(sorted)
	idx := int(float64(len(sorted)-1) * share)
	return sorted[idx]
}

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
