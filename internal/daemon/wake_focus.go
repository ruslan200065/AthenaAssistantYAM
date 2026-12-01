package daemon

import (
	"math"
	"time"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/kws"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/spatial"
)

const wakeFocusBuffer = 16 * 320 // preserve up to 320 ms before a direction locks

type wakeSteering struct {
	speaker spatial.Delays
	tv      *spatial.DelayProfile
	valid   bool
}

func speakerBeam(speaker spatial.Delays, tv *spatial.DelayProfile) *spatial.Focus {
	if tv == nil {
		return spatial.NewBeam(speaker)
	}
	return spatial.NewFocus(speaker, *tv)
}

type wakePreRoll struct {
	steering wakeSteering
	pcm      []int16
	end      uint64
	gain     float64
}

// focusedWake provides an independent keyword detector on the extracted source.
// All its samples are from the same clock as the ordinary command history.
type focusedWake struct {
	detector *kws.Detector
	beam     *spatial.Focus
	selected wakeSteering
	lastSeen time.Time
	pending  [4][]int16
	history  *ring
	gain     float64
}

func (f *focusedWake) reset() {
	if f.detector != nil {
		f.detector.Reset()
	}
	f.beam, f.lastSeen, f.gain = nil, time.Time{}, 0
	f.selected = wakeSteering{}
	for i := range f.pending {
		f.pending[i] = f.pending[i][:0]
	}
	f.history = nil
}

func (f *focusedWake) push(mics [4][]int16, steer wakeSteering, now time.Time, hit func(int, float32)) {
	if f.detector == nil {
		return
	}
	if len(mics[0]) == 0 {
		if f.beam != nil || len(f.pending[0]) != 0 {
			f.reset()
		}
		return
	}
	if f.beam != nil && (now.Sub(f.lastSeen) > 1500*time.Millisecond ||
		steer.tv != f.selected.tv) {
		f.reset()
	}
	if f.beam == nil {
		for i, channel := range mics {
			f.pending[i] = append(f.pending[i], channel...)
			if len(f.pending[i]) > wakeFocusBuffer {
				f.pending[i] = f.pending[i][:copy(f.pending[i], f.pending[i][len(f.pending[i])-wakeFocusBuffer:])]
			}
		}
		if !steer.valid {
			return
		}
		beam := speakerBeam(steer.speaker, steer.tv)
		if beam == nil {
			return
		}
		f.beam, f.selected, f.lastSeen = beam, steer, now
		f.history = newRing(3 * kws.SampleRate)
		var quiet [kws.StepSamp]int16
		// Warm the model without duplicating the start of the utterance.
		for range kws.Ctx + 10 {
			f.detector.Push(quiet[:], func(int, float32) {})
		}
		mics = f.pending
		defer func() {
			for i := range f.pending {
				f.pending[i] = f.pending[i][:0]
			}
		}()
	} else if steer.valid && steer.speaker.Distance(f.selected.speaker) <= .24 {
		f.lastSeen = now
	}

	filtered := f.beam.Process(mics)
	if len(filtered) == 0 {
		f.reset()
		return
	}
	var power, peak float64
	for _, audio := range filtered {
		x := float64(audio)
		power += x * x
		peak = max(peak, math.Abs(x))
	}
	if f.gain == 0 {
		rms := math.Sqrt(power / float64(len(filtered)))
		f.gain = max(1, min(24, 900/max(6, rms)))
	}
	gain := f.gain
	if peak*gain > 28500 {
		gain = 28500 / peak
	}
	pcm := make([]int16, len(filtered))
	for i, value := range filtered {
		pcm[i] = int16(float64(value) * gain)
	}
	f.history.write(pcm)
	f.detector.Push(pcm, func(i int, score float32) {
		if now.Sub(f.lastSeen) <= 550*time.Millisecond && (f.selected.tv != nil || score >= .88) {
			hit(i, score)
		}
	})
}

// applyWakePreRoll overlays only the matching sample interval, so samples
// captured between detection and opening the tap are still retained.
func (t *captureTap) applyWakePreRoll(capture *wakePreRoll) {
	if capture == nil || len(capture.pcm) == 0 ||
		uint64(len(t.pre)) > t.preEnd || uint64(len(capture.pcm)) > capture.end {
		return
	}
	from := max(t.preEnd-uint64(len(t.pre)), capture.end-uint64(len(capture.pcm)))
	to := min(t.preEnd, capture.end)
	if from >= to || to-from < kws.SampleRate/5 {
		return
	}
	dstStart := from - (t.preEnd - uint64(len(t.pre)))
	srcStart := from - (capture.end - uint64(len(capture.pcm)))
	copy(t.pre[dstStart:dstStart+to-from], capture.pcm[srcStart:srcStart+to-from])
	t.speaker, t.tv = &capture.steering.speaker, capture.steering.tv
	t.wakeVoice = true
	if beam := speakerBeam(*t.speaker, t.tv); beam != nil {
		t.focus.beam, t.focus.gain, t.focus.checked = beam, capture.gain, true
	}
}
