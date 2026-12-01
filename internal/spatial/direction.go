// Package spatial estimates the direction of a dominant source from four
// synchronized microphones. Its angles are relative to a calibrated front.
package spatial

import (
	"math"
	"sort"
)

const Window = 1280 // 80 ms at 16 kHz

type Delays [6]float64

type Measurement struct {
	Delays
	Strength  float64
	HasDelays bool
	curves    [6]lagCurve
}

type Calibration struct {
	Positions   [4]*Delays    `json:"positions"` // front, right, back, left
	TV          *float64      `json:"tv_angle,omitempty"`
	TVReference *DelayProfile `json:"tv_reference,omitempty"`
}

type DelayProfile struct {
	Delays Delays  `json:"delays"`
	Radius float64 `json:"radius"` // RMS delay difference, in samples
}

type Bearing struct {
	Angle      float64 `json:"angle"`
	Confidence float64 `json:"confidence"`
}

type AxisEstimate struct {
	Axis       string  `json:"axis"`
	Position   float64 `json:"position"` // from -1 at the first reference to +1 at the second
	Confidence float64 `json:"confidence"`
}

// Reference selects the louder half of the captured measurements and checks
// that they describe a consistent sound source before saving a reference.
func Reference(samples []Measurement) (Delays, bool) {
	if len(samples) < 7 {
		return Delays{}, false
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i].Strength > samples[j].Strength })
	samples = samples[:max(5, len(samples)/2)]
	var median Delays
	values := make([]float64, len(samples))
	for i := range median {
		for j, sample := range samples {
			values[j] = sample.Delays[i]
		}
		sort.Float64s(values)
		median[i] = values[len(values)/2]
	}
	stable := 0
	for _, sample := range samples {
		if distanceSquared(sample.Delays, median) <= 6*.38*.38 {
			stable++
		}
	}
	return median, stable*5 >= len(samples)*4
}

// TVProfile requires a repeatable location and allows for the measured spread.
func TVProfile(samples []Measurement) (DelayProfile, bool) {
	ref, ok := Reference(samples)
	if !ok {
		return DelayProfile{}, false
	}
	distances := make([]float64, max(5, len(samples)/2))
	for i := range distances {
		distances[i] = samples[i].Delays.Distance(ref)
	}
	sort.Float64s(distances)
	spread := distances[(len(distances)-1)*4/5]
	return DelayProfile{Delays: ref, Radius: max(.14, spread+.07)}, spread <= .25
}

type Model struct {
	center, front, right Delays
}

// Separations reports the measured differences between opposite positions,
// in samples RMS over the microphone pairs.
func (c Calibration) Separations() [2]*float64 {
	var out [2]*float64
	for i, pair := range [2][2]int{{0, 2}, {3, 1}} {
		a, b := c.Positions[pair[0]], c.Positions[pair[1]]
		if a != nil && b != nil {
			value := math.Sqrt(distanceSquared(*a, *b) / 6)
			out[i] = &value
		}
	}
	return out
}

// EstimateSide matches the live delays against every recorded side. This lets
// the panel use a weak but distinctive reference without estimating an angle.
func (c Calibration) EstimateSide(delays Delays) (AxisEstimate, bool) {
	best, nearest, alternative := c.nearestSide(delays)
	if best < 0 || c.Positions[(best+2)%4] == nil {
		return AxisEstimate{}, false
	}
	separation := math.Sqrt(distanceSquared(*c.Positions[best], *c.Positions[(best+2)%4]) / 6)
	limit := min(.38, .7*separation)
	margin := alternative - nearest
	if separation < .45 || nearest >= limit || margin < max(.07, .18*separation) {
		return AxisEstimate{}, false
	}
	// In an asymmetric calibration, the center of one pair can sit near a
	// reference of the other pair. Suppress readings too close to either center.
	for i := 0; i < 2; i++ {
		a, b := c.Positions[i], c.Positions[i+2]
		if a == nil || b == nil {
			continue
		}
		var midpoint Delays
		for j := range midpoint {
			midpoint[j] = (a[j] + b[j]) / 2
		}
		if distanceSquared(delays, midpoint) < 6*.09*.09 {
			return AxisEstimate{}, false
		}
	}
	confidence := min(1, margin/(.5*separation)) * (1 - nearest/limit)
	return AxisEstimate{
		Axis: [2]string{"front_back", "left_right"}[best%2], Position: [4]float64{1, 1, -1, -1}[best],
		Confidence: confidence,
	}, true
}

// Preview projects the latest raw delays onto the calibration for diagnostics.
// A weak or ambiguous estimate still has an angle and a quality score.
func (c Calibration) Preview(delays Delays) (Bearing, bool, bool) {
	if model, ok := c.AzimuthModel(); ok {
		bearing, _ := model.Estimate(delays)
		return bearing, true, true
	}
	best, nearest, alternative := c.nearestSide(delays)
	if best < 0 || math.IsInf(alternative, 1) {
		return Bearing{}, false, false
	}
	confidence := min(1, (alternative-nearest)/.25) * max(0, 1-nearest/.5)
	return Bearing{Angle: float64(best * 90), Confidence: confidence}, false, true
}

func (c Calibration) nearestSide(delays Delays) (best int, nearest, alternative float64) {
	best = -1
	nearest, alternative = math.Inf(1), math.Inf(1)
	for i, ref := range c.Positions {
		if ref == nil {
			continue
		}
		residual := math.Sqrt(distanceSquared(delays, *ref) / 6)
		if residual < nearest {
			best, nearest, alternative = i, residual, nearest
		} else {
			alternative = min(alternative, residual)
		}
	}
	return best, nearest, alternative
}

func (c Calibration) Model() (Model, bool) {
	return c.buildModel(false)
}

// AzimuthModel allows a narrower but observable second axis for diagnostics.
// The voice path continues to require the more conservative Model.
func (c Calibration) AzimuthModel() (Model, bool) {
	return c.buildModel(true)
}

func (c Calibration) buildModel(preview bool) (Model, bool) {
	for _, sample := range c.Positions {
		if sample == nil {
			return Model{}, false
		}
	}
	f, r, b, l := *c.Positions[0], *c.Positions[1], *c.Positions[2], *c.Positions[3]
	var m Model
	var dot, ff, rr float64
	for i := range f {
		m.center[i] = (f[i] + r[i] + b[i] + l[i]) / 4
		m.front[i] = (f[i] - b[i]) / 2
		m.right[i] = (r[i] - l[i]) / 2
		dot += m.front[i] * m.right[i]
		ff += m.front[i] * m.front[i]
		rr += m.right[i] * m.right[i]
	}
	if preview {
		// The smaller eigenvalue of the two-axis Gram matrix measures the
		// independent delay signal along the least observable direction.
		weakest := (ff + rr - math.Hypot(ff-rr, 2*dot)) / 2
		if weakest < 6*.10*.10 {
			return Model{}, false
		}
	} else if ff < 1 || rr < 1 || math.Abs(dot) > .85*math.Sqrt(ff*rr) {
		return Model{}, false
	}
	// Opposite directions should have compatible centers.
	for i := range f {
		if math.Abs((f[i]+b[i]-r[i]-l[i])/2) > 1 {
			return Model{}, false
		}
	}
	return m, true
}

func (m Model) Estimate(delays Delays) (Bearing, bool) {
	var scores [72]float64
	var best int
	for i := range scores {
		theta := float64(i) * math.Pi / 36
		sin, cos := math.Sincos(theta)
		var predicted Delays
		for j := range predicted {
			predicted[j] = m.center[j] + cos*m.front[j] + sin*m.right[j]
		}
		scores[i] = distanceSquared(delays, predicted)
		if scores[i] < scores[best] {
			best = i
		}
	}
	residual := math.Sqrt(scores[best] / 6)
	var alternative = math.Inf(1)
	for i, score := range scores {
		if AngularDistance(float64(i*5), float64(best*5)) >= 45 {
			alternative = min(alternative, score)
		}
	}
	margin := math.Sqrt(alternative/6) - residual
	confidence := min(1, margin/.35) * max(0, 1-residual/.65)
	left, center, right := scores[(best+len(scores)-1)%len(scores)], scores[best], scores[(best+1)%len(scores)]
	angle := float64(best * 5)
	if curvature := left - 2*center + right; curvature > 0 {
		angle += 2.5 * (left - right) / curvature
	}
	return Bearing{Angle: math.Mod(angle+360, 360), Confidence: confidence}, residual < .5 && margin >= .13 && confidence >= .28
}

func AngularDistance(a, b float64) float64 {
	delta := math.Abs(a - b)
	return min(delta, 360-delta)
}

func distanceSquared(a, b Delays) float64 {
	var sum float64
	for i := range a {
		delta := a[i] - b[i]
		sum += delta * delta
	}
	return sum
}

func (d Delays) Distance(other Delays) float64 {
	return math.Sqrt(distanceSquared(d, other) / float64(len(d)))
}
