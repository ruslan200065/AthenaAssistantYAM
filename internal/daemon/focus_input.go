package daemon

import (
	"math"
	"time"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/spatial"
)

// focusedInput keeps one spatial filter for this turn. The ordinary microphone
// remains the fallback and the wake detector always gets its usual channel.
type focusedInput struct {
	beam       *spatial.Focus
	checked    bool
	gain       float64
	lastFrame  uint64
	lastEnd    time.Time
	continuous bool
}

func (t *captureTap) commandPCM(frame audioChunk, mono []int16, confirmed bool) ([]int16, bool) {
	f := &t.focus
	if len(frame.mics[0]) < len(mono) || len(mono) == 0 {
		f.continuous = false
		return mono, false
	}
	if !f.checked && confirmed && t.speaker != nil {
		f.checked = true
		f.beam = speakerBeam(*t.speaker, t.tv)
	}
	if f.beam == nil || (f.gain == 0 && !confirmed) {
		return mono, false
	}
	gap := !f.continuous || f.lastFrame+1 != frame.seq || frame.end.Sub(f.lastEnd) > 250*time.Millisecond
	if gap {
		f.beam.Reset()
	}
	channels := frame.mics
	for i := range channels {
		channels[i] = channels[i][len(channels[i])-len(mono):]
	}
	filtered := f.beam.Process(channels)
	if f.gain == 0 {
		// Calibrate level once on a frame containing the locked speaker. Do not
		// turn up the TV or background during the following pauses.
		var power float64
		for _, sample := range filtered {
			power += float64(sample) * float64(sample)
		}
		level := math.Sqrt(power / float64(len(filtered)))
		if level < 6 {
			return mono, false
		}
		f.gain = min(32, max(.5, 1100/level))
	}
	f.continuous, f.lastFrame, f.lastEnd = true, frame.seq, frame.end
	out := make([]int16, len(filtered))
	var peak float64
	for _, sample := range filtered {
		peak = max(peak, math.Abs(float64(sample)))
	}
	gain := f.gain
	if peak*gain > 30000 {
		gain = 30000 / peak
	}
	fade := min(96, len(filtered)) // 6 ms on joining or rejoining the aligned stream.
	for i, sample := range filtered {
		value := float64(sample) * gain
		if gap && i < fade {
			mix := float64(i) / float64(fade)
			value = (1-mix)*float64(mono[i]) + mix*value
		}
		out[i] = int16(value)
	}
	return out, true
}
