package foreground

import "sort"

// Room describes sound captured before the wake word or follow-up.
type Room struct {
	Floor float64
	Upper float64
}

// Estimate consumes independent 20 ms RMS measurements.
func Estimate(levels []float64) Room {
	if len(levels) < 40 {
		return Room{}
	}
	sort.Float64s(levels)
	return Room{Floor: levels[len(levels)*35/100], Upper: levels[len(levels)*75/100]}
}

func (r Room) Noisy() bool { return r.Floor >= 0.004 || r.Upper >= 0.012 }

// Continuation treats the same background as silence after nearby speech.
func (r Room) Continuation() float64 {
	if !r.Noisy() {
		return 0
	}
	return max(r.Floor*1.55, r.Upper*1.15)
}

// Gate admits a phrase only after sustained sound above the room baseline.
type Gate struct {
	threshold        float64
	requiredSamples  int
	confidentSamples int
	gapSamples       int
	spanSamples      int
}

func New(room Room) Gate {
	if !room.Noisy() {
		return Gate{}
	}
	return Gate{threshold: max(room.Floor*1.8, room.Upper*1.55), requiredSamples: 1920}
}

// NewQuietWake still requires sustained acoustic evidence. Its lower level
// is only used to verify a keyword already detected in two KWS windows.
func NewQuietWake(room Room) Gate {
	return Gate{threshold: max(.004, room.Floor*1.2, room.Upper*1.05), requiredSamples: 960}
}

func (g *Gate) Add(rms float64, samples int) bool {
	if g.requiredSamples == 0 {
		return true
	}
	g.spanSamples += samples
	if g.spanSamples > 3200 { // require the voice evidence within 200 ms
		g.confidentSamples, g.spanSamples = 0, samples
	}
	if rms >= g.threshold {
		g.confidentSamples += samples
		g.gapSamples = 0
	} else {
		g.gapSamples += samples
		if g.gapSamples > 640 { // short consonants and gaps within speech
			g.confidentSamples, g.spanSamples = 0, 0
		}
	}
	return g.confidentSamples >= g.requiredSamples
}
