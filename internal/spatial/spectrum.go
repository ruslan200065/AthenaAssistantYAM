package spatial

import "math"

const DirectionBins = 72

type lagCurve [2*maxLag + 1]float32

type Spectrum [DirectionBins]float32

// Scanner caches the expected delays of each direction. Scanning uses the
// entire GCC-PHAT lag curve of every pair, including secondary peaks.
type Scanner struct {
	directions [DirectionBins]Delays
}

func (m Model) Scanner() Scanner {
	var scanner Scanner
	for bin := range scanner.directions {
		sin, cos := math.Sincos(2 * math.Pi * float64(bin) / DirectionBins)
		for pair := range m.center {
			scanner.directions[bin][pair] = m.center[pair] + cos*m.front[pair] + sin*m.right[pair]
		}
	}
	return scanner
}

func (s *Scanner) Scan(m *Measurement) Spectrum {
	var out Spectrum
	if !m.HasDelays {
		return out
	}
	for bin, delays := range s.directions {
		out[bin] = m.Response(delays)
	}
	return out
}

func (m *Measurement) Response(delays Delays) float32 {
	var score float32
	for pair, delay := range delays {
		score += m.curves[pair].at(delay)
	}
	return score / float32(len(delays))
}

func (c *lagCurve) at(delay float64) float32 {
	x := delay*lagFactor + maxLag
	if x < 0 || x >= float64(len(c)-1) {
		return 0
	}
	i := int(x)
	fraction := float32(x - float64(i))
	return c[i] + fraction*(c[i+1]-c[i])
}

// DistinctPeak checks for a local maximum with independent timing evidence.
// A shoulder of the TV lobe and a near-identical delay vector do not count.
func (s *Scanner) DistinctPeak(levels Spectrum, tv DelayProfile, tvResponse float32, speaker Delays) bool {
	if tvResponse >= .86 {
		return false
	}
	for bin, level := range levels {
		delays := s.directions[bin]
		if level >= .20 && levels.prominence(bin) >= .035 &&
			delays.Distance(tv.Delays) >= max(.38, 2*tv.Radius) && delays.Distance(speaker) <= .24 {
			return true
		}
	}
	return false
}

func (s *Scanner) OutsidePeak(levels Spectrum, tv DelayProfile, tvResponse float32) (Delays, bool) {
	// A near-unit response at the exact TV delays is evidence of a single
	// coherent source. Other maxima may be sidelobes of that same source.
	if tvResponse >= .86 {
		return Delays{}, false
	}
	var best float32
	var source Delays
	for bin, level := range levels {
		if level < .24 || level <= best || levels.prominence(bin) < .055 {
			continue
		}
		delays := s.directions[bin]
		if delays.Distance(tv.Delays) >= max(.42, 2.2*tv.Radius) {
			best, source = level, delays
		}
	}
	return source, best > 0
}

func (s *Spectrum) prominence(bin int) float32 {
	center := s[bin]
	if center < s[(bin+1)%DirectionBins] || center < s[(bin+DirectionBins-1)%DirectionBins] {
		return 0
	}
	return center - max(s[(bin+DirectionBins-5)%DirectionBins], s[(bin+5)%DirectionBins])
}
