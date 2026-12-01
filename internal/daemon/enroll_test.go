package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/kws"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/wav"
)

func TestEnrollmentReadsLegacyAndReplacesRecordingSet(t *testing.T) {
	d := newTestDaemon(t)
	word := d.wordDir("test")
	if err := os.MkdirAll(word, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := wav.WriteFile(filepath.Join(word, "take-01.wav"), []int16{1}, kws.SampleRate); err != nil {
		t.Fatal(err)
	}
	e, err := d.startEnroll("test")
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Takes) != 1 || !slices.Equal(e.Takes[0], []int16{1}) {
		t.Fatalf("legacy takes: %v", e.Takes)
	}
	for _, sample := range []int16{2, 3} {
		if err := d.saveEnrollment(&enrollment{
			ID: "test", Name: "test", Takes: [][]int16{{sample}}, Ambient: []int16{0},
		}); err != nil {
			t.Fatal(err)
		}
	}
	current, err := d.startEnroll("test")
	if err != nil {
		t.Fatal(err)
	}
	if len(current.Takes) != 1 || !slices.Equal(current.Takes[0], []int16{3}) {
		t.Fatalf("current takes: %v", current.Takes)
	}
	dirs, err := filepath.Glob(filepath.Join(word, "recordings-*"))
	if err != nil || len(dirs) != 1 {
		t.Fatalf("expected one committed snapshot, got %v (%v)", dirs, err)
	}
}
