package daemon

import (
	"math"
	"testing"
)

// tone fills n samples with a sine of the given RMS amplitude (0..1).
func tone(rms float64, n int) []int16 {
	amp := rms * math.Sqrt2 * 32767
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(amp * math.Sin(2*math.Pi*220*float64(i)/16000))
	}
	return out
}

func TestQuietRmsIgnoresWakeWord(t *testing.T) {
	// 1.5 s of quiet room followed by 0.4 s of a loud wake word.
	buf := append(tone(0.002, 24000), tone(0.9, 6400)...)
	got := quietRms(buf)
	if got > 0.01 {
		t.Fatalf("quietRms=%f, want the quiet part (<0.01), wake word leaked in", got)
	}
}

func TestQuietRmsEmpty(t *testing.T) {
	if got := quietRms(nil); got != 0 {
		t.Fatalf("quietRms(nil)=%f, want 0", got)
	}
}

func TestCapGateNeverDeaf(t *testing.T) {
	// A wildly overestimated ambient must not push the start threshold above
	// everyday speech: that was the "listens two seconds then gives up" bug.
	if got := capGate(0, 0.5); got > 0.03 {
		t.Fatalf("capGate=%f, want <=0.03", got)
	}
	// A quiet room keeps a low threshold.
	if got := capGate(0.001, 0.004); got > 0.006 {
		t.Fatalf("capGate=%f, want ~0.005", got)
	}
}

func TestAmplifyClamps(t *testing.T) {
	out := amplify([]int16{30000, -30000}, 4)
	if out[0] != 32767 || out[1] != -32768 {
		t.Fatalf("amplify did not clamp: %v", out)
	}
	if got := amplify([]int16{100, -100}, 1); got[0] != 100 || got[1] != -100 {
		t.Fatalf("gain 1 must pass samples through: %v", got)
	}
}

func TestNormalizeCommandLiftsQuietSpeech(t *testing.T) {
	out := normalizeCommand(tone(0.01, 16000))
	var peak int
	for _, s := range out {
		if a := int(s); a < 0 {
			if -a > peak {
				peak = -a
			}
		} else if a > peak {
			peak = a
		}
	}
	if peak < 29000 {
		t.Fatalf("peak=%d, want the phrase lifted to ~30000", peak)
	}
}
