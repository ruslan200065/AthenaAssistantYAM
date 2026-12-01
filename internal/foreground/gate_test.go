package foreground

import "testing"

func TestSpeechAboveSustainedBackground(t *testing.T) {
	levels := make([]float64, 80)
	for i := range levels {
		levels[i] = 0.008 + float64(i%4)*0.002
	}
	room := Estimate(levels)
	if !room.Noisy() {
		t.Fatal("sustained background must tighten admission")
	}
	gate := New(room)
	for i := 0; i < 20; i++ {
		// Speech-like peaks from the same continuous background.
		if gate.Add(0.012+float64(i%3)*0.004, 320) {
			t.Fatal("background admitted as a command")
		}
	}
	for i := 0; i < 5; i++ {
		if gate.Add(0.04, 320) {
			t.Fatal("short spike admitted too early")
		}
	}
	if !gate.Add(0.04, 320) {
		t.Fatal("nearby voice was not admitted")
	}
}

func TestQuietRoomAndInsufficientHistory(t *testing.T) {
	for _, levels := range [][]float64{nil, make([]float64, 80)} {
		gate := New(Estimate(levels))
		if !gate.Add(0.001, 320) {
			t.Fatal("quiet room must keep the normal capture path")
		}
	}
}

func TestIntermittentTVStillRequiresForeground(t *testing.T) {
	levels := make([]float64, 100)
	for i := range levels {
		if i%3 == 0 {
			levels[i] = 0.02
		} else {
			levels[i] = 0.001
		}
	}
	gate := New(Estimate(levels))
	for _, level := range levels {
		if gate.Add(level, 320) {
			t.Fatal("background admitted as nearby speech")
		}
	}
	for i, level := range []float64{.035, .035, .001, .035, .035, .001, .035, .035} {
		if gate.Add(level, 320) != (i == 7) {
			t.Fatalf("unexpected gate decision on voice frame %d", i)
		}
	}
}
