package spatial

import (
	"math"
	"math/rand/v2"
	"testing"
)

func TestGCCPHATFractionalLags(t *testing.T) {
	// Unequal microphone gain must not change a broadband arrival delay.
	rng := rand.New(rand.NewPCG(11, 41))
	var phase [180]float64
	for i := range phase {
		phase[i] = rng.Float64() * 2 * math.Pi
	}
	var channels [4][]int16
	shifts := [4]float64{0, 1.35, -.55, 2.8}
	for i, shift := range shifts {
		channels[i] = make([]int16, Window)
		for n := range channels[i] {
			var value float64
			for i, phi := range phase {
				freq := 330 + 29*float64(i)
				value += math.Cos(2*math.Pi*freq*(float64(n)-shift)/16000 + phi)
			}
			channels[i][n] = int16((35+13*float64(i))*value + 30*(rng.Float64()-.5))
		}
	}
	var estimator GCCPHAT
	got, reliable := estimator.Measure(channels)
	if !reliable || !got.HasDelays {
		t.Fatalf("broadband phase measurements were rejected: %+v", got)
	}
	pair := 0
	for i, a := range shifts {
		for _, b := range shifts[i+1:] {
			if want := b - a; math.Abs(got.Delays[pair]-want) > .10 {
				t.Errorf("pair %d: want %.2f, got %.3f", pair, want, got.Delays[pair])
			}
			pair++
		}
	}
}

func TestCalibratedDirection(t *testing.T) {
	random := rand.New(rand.NewPCG(7, 9))
	var estimator GCCPHAT
	source := make([]float64, Window+32)
	for i := range source {
		source[i] = float64(random.IntN(8000) - 4000)
	}
	positions := [4][2]float64{{-1.5, -1.5}, {1.5, -1.5}, {1.5, 1.5}, {-1.5, 1.5}}
	measure := func(angle, gain float64) (Measurement, bool) {
		var channels [4][]int16
		sin, cos := math.Sincos(angle * math.Pi / 180)
		for i, p := range positions {
			channels[i] = make([]int16, Window)
			shift := p[0]*cos + p[1]*sin
			for j := range channels[i] {
				k := float64(j+16) - shift
				left := int(k)
				fraction := k - float64(left)
				channels[i][j] = int16(gain * (source[left]*(1-fraction) + source[left+1]*fraction))
			}
		}
		return estimator.Measure(channels)
	}
	var calibration Calibration
	for i := range calibration.Positions {
		sample, ok := measure(float64(i*90), 1)
		if !ok {
			t.Fatalf("no delays for %d°", i*90)
		}
		calibration.Positions[i] = &sample.Delays
	}
	model, ok := calibration.Model()
	if !ok {
		t.Fatal("valid four-sided calibration was rejected")
	}
	for _, angle := range []float64{0, 17, 45, 68, 112, 135, 159, 181, 225, 243, 278, 315, 342, 359} {
		sample, ok := measure(angle, 1)
		if !ok {
			t.Fatalf("no delays for %.0f°", angle)
		}
		bearing, ok := model.Estimate(sample.Delays)
		if !ok || AngularDistance(bearing.Angle, angle) > 10 {
			t.Fatalf("want %.0f°, got %+v (accepted=%t)", angle, bearing, ok)
		}
	}
	if _, ok := model.Estimate(Delays{}); ok {
		t.Fatal("zero delays are not a confident horizontal bearing")
	}
	quiet, reliable := measure(180, .001)
	if reliable || !quiet.HasDelays {
		t.Fatalf("quiet raw delays should be available for diagnostics only: %+v", quiet)
	}
	if preview, precise, ok := calibration.Preview(quiet.Delays); !ok || !precise || AngularDistance(preview.Angle, 180) > 10 {
		t.Fatalf("want quiet rear preview, got %+v (%v, %v)", preview, precise, ok)
	}
}

func TestCalibrationRejectsSameDirection(t *testing.T) {
	reference := Delays{1, 2, 3, 1, 2, 1}
	c := Calibration{Positions: [4]*Delays{&reference, &reference, &reference, &reference}}
	if _, ok := c.Model(); ok {
		t.Fatal("four identical positions cannot establish orientation")
	}
	if _, ok := c.AzimuthModel(); ok {
		t.Fatal("four identical positions cannot establish a diagnostic azimuth")
	}
}

func TestStationCalibrationIdentifiesFourSides(t *testing.T) {
	front := Delays{-.382, -.022, -.474, .533, .025, -.319}
	right := Delays{-.018, .779, .767, .817, .794, .008}
	back := Delays{.070, -.009, .173, -.144, .022, .126}
	left := Delays{-.055, -.781, -.783, -.714, -.731, -.017}
	c := Calibration{Positions: [4]*Delays{&front, &right, &back, &left}}
	if _, ok := c.Model(); ok {
		t.Fatal("weak front/back delays must not create a full-angle estimate")
	}
	separation := c.Separations()
	if *separation[0] >= *separation[1] {
		t.Fatal("expected left/right separation to be stronger")
	}
	for _, shot := range []struct {
		delays Delays
		axis   string
		want   float64
	}{{left, "left_right", -1}, {right, "left_right", 1}, {front, "front_back", 1}, {back, "front_back", -1}} {
		// A live frame can vary around its stored reference.
		shot.delays[0] += .12
		shot.delays[3] -= .1
		got, ok := c.EstimateSide(shot.delays)
		if !ok || got.Axis != shot.axis || got.Position != shot.want {
			t.Fatalf("want %.0f on %s axis, got %+v (accepted=%t)", shot.want, shot.axis, got, ok)
		}
	}
	for _, pair := range [][2]Delays{{front, back}, {left, right}, {front, right}} {
		var between Delays
		for i := range between {
			between[i] = (pair[0][i] + pair[1][i]) / 2
		}
		if got, ok := c.EstimateSide(between); ok {
			t.Fatalf("uncertain reading was classified as %+v", got)
		}
	}
}

func TestAzimuthWithWeakIndependentAxis(t *testing.T) {
	// Relative microphone coordinates projected onto front/right (in samples).
	// A short front/back baseline still resolves mirrored angles if it is independent.
	mics := [4][2]float64{{-.24, -.9}, {.24, -.9}, {.24, .9}, {-.24, .9}}
	delays := func(angle float64) Delays {
		sin, cos := math.Sincos(angle * math.Pi / 180)
		var out Delays
		pair := 0
		for i, a := range mics {
			for _, b := range mics[i+1:] {
				out[pair] = (b[0]-a[0])*cos + (b[1]-a[1])*sin
				pair++
			}
		}
		return out
	}
	var calibration Calibration
	for i := range calibration.Positions {
		ref := delays(float64(i * 90))
		calibration.Positions[i] = &ref
	}
	if _, ok := calibration.Model(); ok {
		t.Fatal("weak geometry must not be used to gate speech")
	}
	for _, angle := range []float64{28.4, 56.6, 123.4, 151.6, 207.1, 328.8, 359.3} {
		got, precise, ok := calibration.Preview(delays(angle))
		if !ok || !precise || AngularDistance(got.Angle, angle) > .6 {
			t.Fatalf("want %.1f°, got %+v (angle=%t, exists=%t)", angle, got, precise, ok)
		}
	}
}
