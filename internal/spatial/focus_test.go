package spatial

import (
	"math"
	"testing"
)

func TestFocusKeepsSpeakerAndAttenuatesTV(t *testing.T) {
	// Rounded lags measured on the Station 2, including its shorter baseline.
	voice := Delays{-.055, -.781, -.783, -.714, -.731, -.017}
	tv := DelayProfile{Delays: Delays{-.066, .130, .126, .244, .182, -.014}, Radius: .158}
	filter := NewFocus(voice, tv)
	if filter == nil {
		t.Fatal("distinct measured directions should allow beamforming")
	}
	voiceArrivals, _ := arrivals(voice)
	tvArrivals, _ := arrivals(tv.Delays)
	var voicePCM, tvPCM, mix [4][]int16
	const n = 4096
	for mic := range mix {
		voicePCM[mic], tvPCM[mic], mix[mic] = make([]int16, n), make([]int16, n), make([]int16, n)
		for i := range mix[mic] {
			var a, b float64
			for j, hz := range []float64{500, 1000, 1850, 2800, 3500, 4600, 5500} {
				omega := 2 * math.Pi * hz / 16000
				a += 220 * math.Sin(omega*(float64(i)-voiceArrivals[mic])+float64(j))
				b += 660 * math.Cos(omega*(float64(i)-tvArrivals[mic])+float64(j)*.6)
			}
			voicePCM[mic][i], tvPCM[mic][i] = int16(a), int16(b)
			mix[mic][i] = voicePCM[mic][i] + tvPCM[mic][i]
		}
	}
	inputPower := func(samples []int16) float64 {
		var total float64
		for _, value := range samples[focusTaps:] {
			total += float64(value) * float64(value)
		}
		return total
	}
	outputPower := func(samples []float32) float64 {
		var total float64
		for _, value := range samples[focusTaps:] {
			total += float64(value) * float64(value)
		}
		return total
	}
	voiceOut := filter.Process(voicePCM)
	filter.Reset()
	tvOut := filter.Process(tvPCM)
	filter.Reset()
	mixOut := filter.Process(mix)
	voiceDB := 10 * math.Log10(outputPower(voiceOut)/inputPower(voicePCM[0]))
	tvDB := 10 * math.Log10(outputPower(tvOut)/inputPower(tvPCM[0]))
	t.Logf("voice %.2f dB, television %.2f dB", voiceDB, tvDB)
	if math.Abs(voiceDB) > 1 || tvDB > -5 {
		t.Fatalf("voice should stay near unity and the TV should be attenuated")
	}
	for i := range mixOut {
		if math.Abs(float64(mixOut[i]-voiceOut[i]-tvOut[i])) > .02 {
			t.Fatalf("mixed audio was not filtered linearly at sample %d", i)
		}
	}
}

func TestFocusRejectsUnobservableSeparation(t *testing.T) {
	tv := DelayProfile{Delays: Delays{0, 1, 1, 1, 1, 0}, Radius: .14}
	if NewFocus(tv.Delays, tv) != nil {
		t.Fatal("speaker overlapping the television must keep the ordinary channel")
	}
}
