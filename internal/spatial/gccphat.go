package spatial

import "math"

const (
	fftSize   = 2048 // Zero padding for the 1280-sample input window.
	phatSize  = 2 * fftSize
	lagFactor = phatSize / fftSize
	maxLag    = 9 * lagFactor
	firstBin  = (300*fftSize + 15999) / 16000
	lastBin   = 6500 * fftSize / 16000
)

var (
	forwardFFT = newFFTPlan(fftSize, -1)
	inverseFFT = newFFTPlan(phatSize, 1)
	taper      = func() (window [Window]float64) {
		for i := range window {
			window[i] = .5 - .5*math.Cos(2*math.Pi*float64(i)/float64(Window-1))
		}
		return window
	}()
)

// GCCPHAT owns scratch buffers for one stream of synchronized microphones.
type GCCPHAT struct {
	spectra [4][fftSize]complex128
	pair    [phatSize]complex128
}

func (g *GCCPHAT) Measure(channels [4][]int16) (Measurement, bool) {
	var out Measurement
	for i, channel := range channels {
		if len(channel) != Window {
			return Measurement{}, false
		}
		var energy, sum float64
		for j, value := range channel {
			sum += float64(value)
			if j > 0 {
				diff := float64(value) - float64(channel[j-1])
				energy += diff * diff
			}
		}
		out.Strength += math.Sqrt(energy/(Window-1)) / (4 * 32768)
		mean := sum / Window
		spectrum := g.spectra[i][:]
		clear(spectrum[Window:])
		for j, value := range channel {
			spectrum[j] = complex((float64(value)-mean)*taper[j], 0)
		}
		forwardFFT.transform(spectrum)
	}
	if out.Strength == 0 {
		return out, false
	}
	out.HasDelays = true
	reliable := out.Strength >= .00015
	var pair int
	for i := range g.spectra {
		for j := i + 1; j < len(g.spectra); j++ {
			delay, peak, bins := g.delay(g.spectra[i][:], g.spectra[j][:], &out.curves[pair])
			out.Delays[pair] = delay
			out.HasDelays = out.HasDelays && bins > 0
			reliable = reliable && bins >= 24 && peak >= .32 && math.Abs(delay) < float64(maxLag)/lagFactor
			pair++
		}
	}
	// In a dominant single-source window, pairwise lags close each triangle.
	d := out.Delays
	consistent := math.Abs(d[0]+d[3]-d[1]) <= .8 && math.Abs(d[0]+d[4]-d[2]) <= .8 &&
		math.Abs(d[1]+d[5]-d[2]) <= .8
	return out, reliable && consistent
}

func (g *GCCPHAT) delay(a, b []complex128, curve *lagCurve) (delay, peak float64, bins int) {
	clear(g.pair[:])
	var strongest float64
	for k := firstBin; k <= lastBin; k++ {
		// conj(X) * Y makes a positive lag mean the second mic received it later.
		x, y := a[k], b[k]
		cross := complex(real(x), -imag(x)) * y
		g.pair[k] = cross
		strongest = max(strongest, real(cross)*real(cross)+imag(cross)*imag(cross))
	}
	if strongest == 0 {
		return 0, 0, 0
	}
	for k := firstBin; k <= lastBin; k++ {
		cross := g.pair[k]
		power := real(cross)*real(cross) + imag(cross)*imag(cross)
		// Very weak bins mostly carry random phase. PHAT normalizes the rest.
		if power <= strongest*1e-6 {
			g.pair[k] = 0
			continue
		}
		unit := cross * complex(1/math.Sqrt(power), 0)
		g.pair[k], g.pair[phatSize-k] = unit, complex(real(unit), -imag(unit))
		bins++
	}
	inverseFFT.transform(g.pair[:])
	correlation := func(lag int) float64 { return real(g.pair[(phatSize+lag)%phatSize]) }
	best := 0
	scale := 1 / float64(2*bins)
	for lag := -maxLag; lag <= maxLag; lag++ {
		curve[lag+maxLag] = float32(correlation(lag) * scale)
		if correlation(lag) > correlation(best) {
			best = lag
		}
	}
	refined := float64(best)
	if best > -maxLag && best < maxLag {
		a, b, c := correlation(best-1), correlation(best), correlation(best+1)
		if curvature := a - 2*b + c; curvature < 0 {
			refined += .5 * (a - c) / curvature
		}
	}
	return refined / lagFactor, correlation(best) * scale, bins
}

type fftPlan struct {
	reverse []int
	roots   []complex128
}

func newFFTPlan(size int, sign float64) fftPlan {
	p := fftPlan{reverse: make([]int, size), roots: make([]complex128, size/2)}
	for i := 1; i < size; i++ {
		p.reverse[i] = p.reverse[i/2]/2 + (i%2)*(size/2)
	}
	for i := range p.roots {
		s, c := math.Sincos(sign * 2 * math.Pi * float64(i) / float64(size))
		p.roots[i] = complex(c, s)
	}
	return p
}

// transform uses an unnormalized radix-2 FFT. Delay peak position is invariant
// to scaling, and the peak score is normalized by the number of retained bins.
func (p fftPlan) transform(data []complex128) {
	for i, j := range p.reverse {
		if j > i {
			data[i], data[j] = data[j], data[i]
		}
	}
	for width := 2; width <= len(data); width *= 2 {
		half, stride := width/2, len(data)/width
		for start := 0; start < len(data); start += width {
			for offset := 0; offset < half; offset++ {
				i, j := start+offset, start+offset+half
				a, b := data[i], data[j]*p.roots[offset*stride]
				data[i], data[j] = a+b, a-b
			}
		}
	}
}
