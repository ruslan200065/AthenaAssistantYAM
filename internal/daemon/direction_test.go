package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/spatial"
)

func TestLoadDirectionReusesExistingStationReferences(t *testing.T) {
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, "direction.json")
	currentPath := filepath.Join(dir, "direction-gcc-phat.json")
	front := spatial.Delays{-.382, -.022, -.474, .533, .025, -.319}
	right := spatial.Delays{-.018, .779, .767, .817, .794, .008}
	back := spatial.Delays{.070, -.009, .173, -.144, .022, .126}
	left := spatial.Delays{-.055, -.781, -.783, -.714, -.731, -.017}
	tv := 225.0
	old := spatial.Calibration{Positions: [4]*spatial.Delays{&front, &right, &back, &left}, TV: &tv}
	data, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	verify := func(tracker *directionTracker) {
		t.Helper()
		want := [4]spatial.Delays{front, right, back, left}
		for i, ref := range tracker.calibration.Positions {
			if ref == nil || *ref != want[i] {
				t.Fatalf("wrong reference at index %d: %v", i, ref)
			}
		}
		if tracker.calibration.TV == nil || *tracker.calibration.TV != tv {
			t.Fatal("TV angle should retain its original coordinates")
		}
		if _, ok := tracker.calibration.AzimuthModel(); !ok {
			t.Fatal("expected the migrated station references to support a full diagnostic circle")
		}
	}
	tracker := new(directionTracker)
	tracker.load(currentPath)
	verify(tracker)
	if err := tracker.saveLocked(tracker.calibration); err != nil {
		t.Fatal(err)
	}
	reopened := new(directionTracker)
	reopened.load(currentPath)
	verify(reopened)
}

func TestWakeSourceUsesStableSecondPeakWhenTVDominates(t *testing.T) {
	tv := spatial.DelayProfile{Delays: spatial.Delays{0, 1, 1, 1, 1, 0}, Radius: .14}
	speaker := spatial.Delays{0, -1, -1, -1, -1, 0}
	now := time.Now()
	tracker := directionTracker{calibration: spatial.Calibration{TVReference: &tv}}
	for i := 0; i < 3; i++ {
		at := now.Add(-time.Duration(3-i) * 90 * time.Millisecond)
		tracker.samples = append(tracker.samples, directionSample{
			at: at, Measurement: spatial.Measurement{Delays: tv.Delays, Strength: .01},
		})
		tracker.alternates = append(tracker.alternates, directionSample{
			at: at, Measurement: spatial.Measurement{Delays: speaker, Strength: .01},
		})
	}
	if found, profile := tracker.wakeSource(); found == nil || *found != speaker || profile != &tv {
		t.Fatal("stable second source was not recognized while television dominated")
	}
	tracker.alternates[1].Delays[1] += 1
	if found, _ := tracker.wakeSource(); found != nil {
		t.Fatal("an unstable second source must not activate directional filtering")
	}
}
