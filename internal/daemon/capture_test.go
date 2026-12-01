package daemon

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/foreground"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/spatial"
)

// tone fills n samples with a sine of the given RMS amplitude (0..1).
func tone(rms float64, n int) []int16 {
	amp := rms * math.Sqrt2 * 32767
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(amp * math.Sin(2*math.Pi*220*float64(i)/16000))
	}
	return out
}

func TestQuietRmsIgnoresWakeWord(t *testing.T) {
	// 1.5 s of quiet room followed by 0.4 s of a loud wake word.
	buf := append(tone(0.002, 24000), tone(0.9, 6400)...)
	got := quietRms(buf)
	if got > 0.01 {
		t.Fatalf("quietRms=%f, want the quiet part (<0.01), wake word leaked in", got)
	}
}

func TestQuietRmsEmpty(t *testing.T) {
	if got := quietRms(nil); got != 0 {
		t.Fatalf("quietRms(nil)=%f, want 0", got)
	}
}

func TestCapGateNeverDeaf(t *testing.T) {
	// A wildly overestimated ambient must not push the start threshold above
	// everyday speech: that was the "listens two seconds then gives up" bug.
	if got := capGate(0, 0.5); got > 0.03 {
		t.Fatalf("capGate=%f, want <=0.03", got)
	}
	// A quiet room keeps a low threshold.
	if got := capGate(0.001, 0.004); got > 0.006 {
		t.Fatalf("capGate=%f, want ~0.005", got)
	}
}

func TestNormalizeCommandLiftsQuietSpeech(t *testing.T) {
	out := normalizeCommand(tone(0.01, 16000))
	var peak int
	for _, s := range out {
		if a := int(s); a < 0 {
			if -a > peak {
				peak = -a
			}
		} else if a > peak {
			peak = a
		}
	}
	if peak < 29000 {
		t.Fatalf("peak=%d, want the phrase lifted to ~30000", peak)
	}
}

func TestPhraseEndTreatsSteadyRoomSoundAsSilence(t *testing.T) {
	phrase := phraseEnd{room: 0.007, foregroundFloor: 0.02}
	phrase.observe(tone(0.055, 8*voiceFrame))
	phrase.observe(tone(0.017, 50*voiceFrame))
	if !phrase.heard() || phrase.quiet < 16000 {
		t.Fatalf("background kept the command open: voiced=%d quiet=%d", phrase.voiced, phrase.quiet)
	}
}

func TestPhraseEndIgnoresTVPeaksBetweenWords(t *testing.T) {
	phrase := phraseEnd{room: .014, foregroundFloor: .027}
	phrase.observe(tone(.065, 10*voiceFrame))
	phrase.observe(tone(.021, 3*voiceFrame))
	for i := 0; i < 3; i++ {
		phrase.observe(tone(.04, 2*voiceFrame))
		phrase.observe(tone(.021, 8*voiceFrame))
	}
	if phrase.quiet != 33*voiceFrame {
		t.Fatalf("TV peaks restarted the silence clock: %d samples", phrase.quiet)
	}
	phrase.observe(tone(.044, 5*voiceFrame))
	if phrase.quiet != 0 {
		t.Fatalf("continued nearby speech should end the pause: %d samples", phrase.quiet)
	}
	phrase.observe(tone(.021, 3*voiceFrame))
	for i := 0; i < 5; i++ {
		phrase.observe(tone(.04, 2*voiceFrame))
		phrase.observe(tone(.021, 8*voiceFrame))
	}
	if phrase.quiet < 45*voiceFrame {
		t.Fatalf("TV kept the turn past the 900 ms silence allowance: %d samples", phrase.quiet)
	}
}

func TestPhraseEndKeepsQuietRoomResponse(t *testing.T) {
	phrase := phraseEnd{room: .002}
	phrase.observe(tone(.03, 10*voiceFrame))
	phrase.observe(tone(.001, 20*voiceFrame))
	phrase.observe(tone(.012, voiceFrame))
	if phrase.quiet != 0 {
		t.Fatalf("quiet-room speech should restart silence immediately: %d samples", phrase.quiet)
	}
}

func TestTVProfileRequiresTwoMatchingWindows(t *testing.T) {
	tv := spatial.DelayProfile{Delays: spatial.Delays{0, 1, 1, 1, 1, 0}, Radius: .14}
	speaker := spatial.Delays{0, -1, -1, -1, -1, 0}
	tap := &captureTap{tv: &tv, speaker: &speaker}
	frame := audioChunk{hasDelays: true, direction: directionEvidence{
		delays: [2]spatial.Delays{tv.Delays, {0, 1.1, 1.09, 1.06, 1, 0}},
	}}
	if !tap.fromTV(frame) {
		t.Fatal("television on the other side of the speaker was not identified")
	}
	frame.hasDelays = false
	if tap.fromTV(frame) {
		t.Fatal("uncertain direction must leave the audio gate unchanged")
	}
	frame.hasDelays = true
	frame.direction.delays[1] = speaker
	if tap.fromTV(frame) {
		t.Fatal("one television window must not mask a transition to speech")
	}
	frame.direction.delays[1] = tv.Delays
	tap.speaker = nil
	if !tap.fromTV(frame) {
		t.Fatal("stable television must count as background before a speaker direction is known")
	}
	frame.direction.hasAlternate = true
	if tap.fromTV(frame) {
		t.Fatal("an alternate source must preserve speech even without a locked speaker")
	}
	frame.direction.hasAlternate = false
	tap.speaker = &tv.Delays
	if tap.fromTV(frame) {
		t.Fatal("speech in the television sector must not be suppressed by angle alone")
	}
}

func TestSpatialSpeechSurvivesLoudRoomFloor(t *testing.T) {
	voice := tone(.012, 8*voiceFrame)
	plain := phraseEnd{room: .03, foregroundFloor: .045}
	plain.observe(voice)
	if plain.heard() {
		t.Fatal("test voice should be below ordinary threshold")
	}
	spatiallyConfirmed := phraseEnd{room: .03, foregroundFloor: .045}
	spatiallyConfirmed.observeAudio(voice, true)
	if !spatiallyConfirmed.heard() || spatiallyConfirmed.quiet != 0 {
		t.Fatal("confirmation from another direction should let quiet speech keep the turn open")
	}
}

func TestCommandFocusStartsOnConfirmedSpeakerAndFallsBackOnMissingChannels(t *testing.T) {
	tv := spatial.DelayProfile{Delays: spatial.Delays{-.066, .130, .126, .244, .182, -.014}, Radius: .158}
	speaker := spatial.Delays{-.055, -.781, -.783, -.714, -.731, -.017}
	tap := &captureTap{speaker: &speaker, tv: &tv}
	mono := tone(.05, 512)
	frame := audioChunk{seq: 1}
	for i := range frame.mics {
		frame.mics[i] = tone(.008, len(mono))
	}
	if _, focused := tap.commandPCM(frame, mono, false); focused {
		t.Fatal("unconfirmed source must keep the original PCM")
	}
	if out, focused := tap.commandPCM(frame, mono, true); !focused || len(out) != len(mono) || out[250] == mono[250] {
		t.Fatal("a confirmed speaker must get filtered PCM with an unchanged sample count")
	}
	frame.seq++
	frame.mics = [4][]int16{}
	if out, focused := tap.commandPCM(frame, mono, true); focused || &out[0] != &mono[0] {
		t.Fatal("missing aligned channels must fall back to the ordinary channel")
	}
}

func TestConfirmedQuietWakeRequiresLocalEvidenceAndRejectsTV(t *testing.T) {
	pre := make([]int16, 9*16000/10)
	copy(pre[6*voiceFrame:], tone(.027, 3*voiceFrame))
	room := foreground.Room{Floor: .013, Upper: .0218}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // The standard wait must never delay this test.
	tap := &captureTap{d: &Daemon{}, background: room, pre: pre}
	if !tap.waitForForeground(ctx, .918) || !tap.wakeVoice {
		t.Fatal("confident quiet wake with sustained acoustic evidence was discarded")
	}
	tap.wakeVoice = false
	if tap.waitForForeground(ctx, .78) {
		t.Fatal("borderline keyword must keep the standard foreground condition")
	}
	tv := spatial.DelayProfile{Delays: spatial.Delays{0, 1, 1, 1, 1, 0}, Radius: .15}
	tap.d.direction.calibration.TVReference = &tv
	for i := 0; i < 4; i++ {
		tap.d.direction.samples = append(tap.d.direction.samples, directionSample{
			at:          time.Now().Add(-time.Duration(4-i) * 40 * time.Millisecond),
			Measurement: spatial.Measurement{Delays: tv.Delays},
		})
	}
	if tap.waitForForeground(ctx, .99) {
		t.Fatal("a stable television source must not pass the quiet wake condition")
	}
}

func TestConfidentWakeCanOpenInLoudRoomWithAcousticEvidence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	room := foreground.Room{Floor: .048, Upper: .25}
	tap := &captureTap{d: &Daemon{}, background: room, pre: tone(.027, 6*voiceFrame)}
	if !tap.waitForForeground(ctx, .988) || !tap.wakeVoice {
		t.Fatal("confirmed quiet cue was rejected by the noisy-room threshold")
	}
	tap.wakeVoice = false
	if tap.waitForForeground(ctx, .90) {
		t.Fatal("moderate score must still pass the ordinary gate")
	}
	tap.pre = make([]int16, 6*voiceFrame)
	if tap.waitForForeground(ctx, .999) {
		t.Fatal("high score cannot open a silent recording")
	}
}
