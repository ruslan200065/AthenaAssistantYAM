package daemon

import (
	"testing"
	"time"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/kws"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/spatial"
)

func TestFocusedWakeNeedsDistinctDirectionAndKeepsLeadingAudio(t *testing.T) {
	det, err := kws.NewDetector(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := focusedWake{detector: det}
	now := time.Now()
	tv := spatial.DelayProfile{Delays: spatial.Delays{-.066, .130, .126, .244, .182, -.014}, Radius: .158}
	view := wakeSteering{tv: &tv}
	var channels [4][]int16
	for i := range channels {
		channels[i] = tone(.005, 512)
	}
	ignore := func(int, float32) {}
	for i := 0; i < 3; i++ {
		f.push(channels, view, now, ignore)
	}
	if f.beam != nil || len(f.pending[0]) != 1536 {
		t.Fatal("ordinary room sound must only fill pre-roll")
	}
	view.valid = true
	view.speaker = spatial.Delays{-.055, -.781, -.783, -.714, -.731, -.017}
	f.push(channels, view, now, ignore)
	if f.beam == nil || len(f.history.last(3000)) != 2048 || len(f.pending[0]) != 0 {
		t.Fatal("first confirmed direction must process earlier aligned frames too")
	}
	f.push([4][]int16{}, view, now, ignore)
	if f.beam != nil || f.history != nil {
		t.Fatal("missing raw channels must clear secondary stream")
	}
}

func TestFocusedWakePreRollKeepsAudioAfterHit(t *testing.T) {
	tv := spatial.DelayProfile{Delays: spatial.Delays{-.066, .130, .126, .244, .182, -.014}, Radius: .158}
	speaker := spatial.Delays{-.055, -.781, -.783, -.714, -.731, -.017}
	tap := captureTap{pre: make([]int16, 6000), preEnd: 10000}
	filtered := make([]int16, 4800)
	for i := range filtered {
		filtered[i] = 83
	}
	tap.applyWakePreRoll(&wakePreRoll{pcm: filtered, end: 9500, gain: 6,
		steering: wakeSteering{speaker: speaker, tv: &tv, valid: true}})
	if !tap.wakeVoice || tap.focus.beam == nil || tap.speaker == nil || *tap.speaker != speaker {
		t.Fatal("selected direction and pre-roll were not carried into the command")
	}
	if tap.pre[699] != 0 || tap.pre[700] != 83 || tap.pre[5499] != 83 || tap.pre[5500] != 0 {
		t.Fatal("the focused data overwrote audio outside its sample range")
	}
}

func TestFocusedWakeWithoutTVProfile(t *testing.T) {
	det, err := kws.NewDetector(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := focusedWake{detector: det}
	now := time.Now()
	delays := spatial.Delays{-.055, -.781, -.783, -.714, -.731, -.017}
	var channels [4][]int16
	for i := range channels {
		channels[i] = tone(.01, kws.StepSamp)
	}
	f.push(channels, wakeSteering{speaker: delays, valid: true}, now, func(int, float32) {})
	if f.beam == nil || f.selected.tv != nil || len(f.history.last(kws.StepSamp)) != kws.StepSamp {
		t.Fatal("stable source must be usable with the uncalibrated beam")
	}
}

func TestWakeGainPreventsClippingAndRecoversGradually(t *testing.T) {
	pcm := []int16{-12000, 300}
	gain := boundedWakeGain(pcm, 6, 6)
	if gain != 2.5 || float64(pcm[0])*gain != -30000 {
		t.Fatalf("hot PCM lost headroom: gain %v", gain)
	}
	pcm = make([]int16, 1000)
	if recovery := boundedWakeGain(pcm, 6, gain); recovery <= gain || recovery >= 6 {
		t.Fatalf("gain failed to release gradually: %v", recovery)
	}
	if calm := boundedWakeGain([]int16{600}, 6, 0); calm != 6 {
		t.Fatalf("quiet speech lost configured gain: %v", calm)
	}
}

func TestPlaybackDoesNotBecomeTheNoiseFloor(t *testing.T) {
	var d Daemon
	now := time.Now()
	for i := 0; i < 240; i++ {
		d.publishCommandAudio(tone(.006, 160), now, [4][]int16{}, false)
	}
	d.publishCommandAudio(tone(.2, 5*kws.SampleRate), now, [4][]int16{}, true)
	d.publishCommandAudio(tone(.012, kws.SampleRate), now, [4][]int16{}, false)
	tap := d.beginTap(true)
	defer tap.close()
	if tap.background.Floor <= 0 || tap.background.Upper > .01 {
		t.Fatalf("room estimate included the station's playback: %+v", tap.background)
	}
	if len(tap.pre) != 3*kws.SampleRate/2 {
		t.Fatal("excluding playback from the room estimate must preserve the audio timeline")
	}
}
