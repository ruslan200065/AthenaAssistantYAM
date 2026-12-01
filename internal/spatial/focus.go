package spatial

import (
	"math"
	"math/cmplx"
)

const focusTaps = 64

var focusIFFT = newFFTPlan(focusTaps, 1)

// Focus is a streaming, diagonal-loaded beamformer. It preserves gain at
// the confirmed speaker and attenuates the calibrated television direction.
// Its regularization limits amplification when the two directions are hard
// to distinguish at a particular frequency.
type Focus struct {
	coeff [4][focusTaps]float32
	ring  [4][2 * focusTaps]float32
	index int
}

func NewFocus(speaker Delays, tv DelayProfile) *Focus {
	if !(speaker.Distance(tv.Delays) >= max(.38, 2*tv.Radius)) {
		return nil
	}
	return newBeam(speaker, &tv)
}

// NewBeam aligns and averages the microphones when no TV profile is available.
func NewBeam(speaker Delays) *Focus {
	return newBeam(speaker, nil)
}

func newBeam(speaker Delays, tv *DelayProfile) *Focus {
	target, ok := arrivals(speaker)
	if !ok {
		return nil
	}
	var noise [4]float64
	var reject float64
	if tv != nil {
		noise, ok = arrivals(tv.Delays)
		if !ok {
			return nil
		}
		reject = .91
	}
	var spectrum [4][focusTaps]complex128
	for bin := 0; bin <= focusTaps/2; bin++ {
		omega := 2 * math.Pi * float64(bin) / focusTaps
		var towardVoice, towardTV [4]complex128
		var overlap complex128
		for mic := range target {
			towardVoice[mic] = unitPhase(-omega * target[mic])
			towardTV[mic] = unitPhase(-omega * noise[mic])
			overlap += cmplx.Conj(towardTV[mic]) * towardVoice[mic] / 4
		}
		gain := 4 * (1 - reject*cmplx.Abs(overlap)*cmplx.Abs(overlap))
		delay := unitPhase(-omega * (focusTaps / 2))
		for mic := range target {
			weight := towardVoice[mic] - complex(reject, 0)*towardTV[mic]*overlap
			h := cmplx.Conj(weight) * delay / complex(gain, 0)
			if bin == 0 || bin == focusTaps/2 {
				spectrum[mic][bin] = complex(real(h), 0)
			} else {
				spectrum[mic][bin], spectrum[mic][focusTaps-bin] = h, cmplx.Conj(h)
			}
		}
	}
	focus := new(Focus)
	for mic := range spectrum {
		focusIFFT.transform(spectrum[mic][:])
		for tap, value := range spectrum[mic] {
			window := .5 - .5*math.Cos(2*math.Pi*float64(tap)/focusTaps)
			focus.coeff[mic][tap] = float32(real(value) * window / focusTaps)
		}
	}
	return focus
}

func unitPhase(angle float64) complex128 {
	s, c := math.Sincos(angle)
	return complex(c, s)
}

// arrivals fits four centered arrival times to the six observed differences.
func arrivals(delays Delays) ([4]float64, bool) {
	var out [4]float64
	pair := 0
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			lag := delays[pair]
			if !(math.Abs(lag) <= float64(maxLag)/lagFactor) {
				return out, false
			}
			out[i] -= lag / 4
			out[j] += lag / 4
			pair++
		}
	}
	pair = 0
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if math.Abs(out[j]-out[i]-delays[pair]) > .4 {
				return out, false
			}
			pair++
		}
	}
	return out, true
}

// Process returns one sample per input sample. The caller supplies synchronized
// channels and resets the delay line when there is a gap.
func (f *Focus) Process(mics [4][]int16) []float32 {
	for _, channel := range mics {
		if len(channel) != len(mics[0]) {
			return nil
		}
	}
	out := make([]float32, len(mics[0]))
	for i := range out {
		f.index = (f.index - 1 + focusTaps) % focusTaps
		var value float32
		for mic, channel := range mics {
			sample := float32(channel[i])
			f.ring[mic][f.index], f.ring[mic][f.index+focusTaps] = sample, sample
			past := f.ring[mic][f.index : f.index+focusTaps]
			for tap, weight := range f.coeff[mic] {
				value += past[tap] * weight
			}
		}
		out[i] = value
	}
	return out
}

func (f *Focus) Reset() {
	f.ring = [4][2 * focusTaps]float32{}
	f.index = 0
}
