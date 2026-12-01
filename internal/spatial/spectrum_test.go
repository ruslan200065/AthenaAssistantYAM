package spatial

import (
	"math"
	"math/rand/v2"
	"testing"
)

func TestScannerSeesTwoSourcesInOneWindow(t *testing.T) {
	// Two voices with distinct spectral content enter from different angles.
	// The television source has three times the amplitude of the quieter source.
	mics := [4][2]float64{{-2.6, -2.3}, {2.6, -2.3}, {2.6, 2.3}, {-2.6, 2.3}}
	arrivals := func(angle float64) [4]float64 {
		sin, cos := math.Sincos(angle * math.Pi / 180)
		var shifts [4]float64
		for i, p := range mics {
			shifts[i] = p[0]*cos + p[1]*sin
		}
		return shifts
	}
	pairs := func(shifts [4]float64) Delays {
		var delays Delays
		pair := 0
		for i, a := range shifts {
			for _, b := range shifts[i+1:] {
				delays[pair] = b - a
				pair++
			}
		}
		return delays
	}
	var calibration Calibration
	for i := range calibration.Positions {
		d := pairs(arrivals(float64(i * 90)))
		calibration.Positions[i] = &d
	}
	model, ok := calibration.AzimuthModel()
	if !ok {
		t.Fatal("test geometry is invalid")
	}
	scanner := model.Scanner()
	tv, speaker := arrivals(55), arrivals(230)
	random := rand.New(rand.NewPCG(13, 41))
	var phase [256]float64
	for i := range phase {
		phase[i] = random.Float64() * 2 * math.Pi
	}
	var channels, tvOnly [4][]int16
	for mic := range channels {
		channels[mic] = make([]int16, Window)
		tvOnly[mic] = make([]int16, Window)
		for n := range channels[mic] {
			var value float64
			for i, p := range phase[:128] {
				value += 85 * math.Cos(2*math.Pi*(360+18*float64(i))*(float64(n)-tv[mic])/16000+p)
			}
			tvOnly[mic][n] = int16(value)
			for i, p := range phase[128:] {
				value += 28 * math.Cos(2*math.Pi*(2950+26*float64(i))*(float64(n)-speaker[mic])/16000+p)
			}
			channels[mic][n] = int16(value)
		}
	}
	var gcc GCCPHAT
	measurement, _ := gcc.Measure(channels)
	levels := scanner.Scan(&measurement)
	if levels[11] < .2 || levels[46] < .2 {
		t.Fatalf("expected responses near 55° and 230°, got %.3f and %.3f", levels[11], levels[46])
	}
	profile := DelayProfile{Delays: pairs(tv), Radius: .14}
	if !scanner.DistinctPeak(levels, profile, measurement.Response(profile.Delays), pairs(speaker)) {
		t.Fatalf("the second source should prevent a television-only classification (TV response %.3f)", measurement.Response(profile.Delays))
	}
	if peak, ok := scanner.OutsidePeak(levels, profile, measurement.Response(profile.Delays)); !ok || peak.Distance(pairs(speaker)) > .30 {
		t.Fatalf("expected the weaker source outside the TV sector, got %+v (%v)", peak, ok)
	}
	if scanner.DistinctPeak(levels, profile, measurement.Response(profile.Delays), pairs(tv)) {
		t.Fatal("the television peak is not an independent speaker")
	}
	measurement, _ = gcc.Measure(tvOnly)
	if peak, ok := scanner.OutsidePeak(scanner.Scan(&measurement), profile, measurement.Response(profile.Delays)); ok {
		t.Fatalf("TV alone produced a second source: %+v (TV response %.3f)", peak, measurement.Response(profile.Delays))
	}
}
