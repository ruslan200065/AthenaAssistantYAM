package daemon

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/foreground"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/wav"
)

func TestVoiceDialogueKeepsQueuedAudioAndEndsQuietly(t *testing.T) {
	d := newTestDaemon(t)
	d.settings.Gain = 12 // Station gain is for the wake detector, not Core audio.
	d.settings.LEDFeedback = false
	d.settings.MuteReplies = false

	var jobs, audioFetches, resynthesis atomic.Int32
	pongDuringPlayback := make(chan struct{})
	luna := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if jobs.Add(1) == 1 {
			select {
			case <-pongDuringPlayback:
			case <-time.After(800 * time.Millisecond):
				t.Error("gateway did not answer a ping while Luna was playing")
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer luna.Close()
	d.settings.LunaURL = luna.URL

	history := tone(0.008, 4*16000)
	history[len(history)-1] = 12000
	d.publishCommandAudio(history, time.Now(), [4][]int16{}, false)
	pre := history[len(history)-16000*3/2:]
	onset := tone(0.04, 7*voiceFrame)
	finished := make(chan bool, 1)
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/assistant/audio/test.wav":
			audioFetches.Add(1)
			_, _ = w.Write(wav.Encode([]int16{1, 2}, 16000))
			return
		case "/api/device/tts":
			resynthesis.Add(1)
			http.Error(w, "unexpected duplicate synthesis", http.StatusInternalServerError)
			return
		}
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(4 * time.Second))
		readEvent := func(want string) map[string]any {
			t.Helper()
			var event map[string]any
			if err := conn.ReadJSON(&event); err != nil {
				t.Errorf("read %s: %v", want, err)
				return nil
			}
			if event["type"] != want {
				t.Errorf("event = %v, want %s", event["type"], want)
				return nil
			}
			return event
		}
		send := func(event map[string]any) bool {
			t.Helper()
			if err := conn.WriteJSON(event); err != nil {
				t.Error(err)
				return false
			}
			return true
		}
		readAudio := func(want []int16) bool {
			t.Helper()
			var got []int16
			for len(got) < len(want) {
				kind, data, err := conn.ReadMessage()
				if err != nil || kind != websocket.BinaryMessage || len(data)%2 != 0 {
					t.Errorf("read audio: kind=%d, bytes=%d, err=%v", kind, len(data), err)
					return false
				}
				for len(data) >= 2 {
					got = append(got, int16(binary.LittleEndian.Uint16(data[:2])))
					data = data[2:]
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("PCM = %v, want %v", got, want)
				return false
			}
			return true
		}

		hello := readEvent("hello")
		if hello == nil || !send(map[string]any{"type": "welcome"}) {
			return
		}
		first := readEvent("audio.start")
		if first == nil || first["wake"] != true || first["wake_included"] != true || first["wake_confirmation"] != "Афина" || first["wake_preroll_samples"] != float64(len(pre)) || first["max_phrase_seconds"] != float64(d.settings.RecognizeTimeoutSeconds) {
			t.Error("first turn should be a wake turn")
			return
		}
		id := first["utterance_id"]
		d.publishCommandAudio([]int16{2}, time.Now(), [4][]int16{}, false)
		d.publishCommandAudio([]int16{3}, time.Now(), [4][]int16{}, false)
		want := append(append(slices.Clone(pre), onset...), 2, 3)
		if !send(map[string]any{"type": "listen.ack", "utterance_id": id, "end_silence_seconds": 0.4}) || !readAudio(want) {
			return
		}
		speech := make([]int16, 5*voiceFrame)
		for i := range speech {
			speech[i] = 1800
		}
		d.publishCommandAudio(speech, time.Now(), [4][]int16{}, false)
		d.publishCommandAudio(make([]int16, 16000/2), time.Now(), [4][]int16{}, false)
		if !readAudio(speech) || !readAudio(make([]int16, 16000/2)) || readEvent("audio.end") == nil {
			return
		}
		if !send(map[string]any{"type": "asr.final", "utterance_id": id}) ||
			!send(map[string]any{"type": "assistant.reply", "utterance_id": id, "text": "Reply", "listen": true, "conversation_id": 7}) ||
			!send(map[string]any{"type": "audio.url", "utterance_id": id, "url": "/api/assistant/audio/test.wav"}) {
			return
		}
		conn.SetPongHandler(func(payload string) error {
			if payload == "during-playback" {
				close(pongDuringPlayback)
			}
			return nil
		})
		if err := conn.WriteControl(websocket.PingMessage, []byte("during-playback"), time.Now().Add(time.Second)); err != nil {
			t.Error(err)
			return
		}
		if readEvent("playback.stopped") == nil {
			return
		}
		next := readEvent("audio.start")
		if next == nil || next["follow_up"] != true || next["conversation_id"] != float64(7) {
			t.Error("expected follow-up for conversation 7")
			return
		}
		id = next["utterance_id"]
		now := time.Now()
		d.publishCommandAudio([]int16{99}, now.Add(-time.Second), [4][]int16{}, false)
		background := tone(0.008, 16000)
		nearbyVoice := tone(0.05, 8*voiceFrame)
		d.publishCommandAudio(background, now.Add(2*time.Second), [4][]int16{}, false)
		d.publishCommandAudio(nearbyVoice, now.Add(3*time.Second), [4][]int16{}, false)
		lead := append(slices.Clone(background), nearbyVoice...)
		lead = lead[len(lead)-16000/2:]
		if !send(map[string]any{"type": "listen.ack", "utterance_id": id, "wait_for_speech_seconds": 1}) || !readAudio(lead) {
			return
		}
		if !send(map[string]any{"type": "utterance.drop", "utterance_id": id, "reason": "no_speech"}) {
			return
		}
		finished <- readEvent("conversation.end") != nil
	}))
	defer core.Close()
	d.settings.AthenaURL = core.URL

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			d.rawAudio.mu.Lock()
			capturing := len(d.rawAudio.subs) > 0
			d.rawAudio.mu.Unlock()
			if capturing {
				d.publishCommandAudio(onset, time.Now(), [4][]int16{}, false)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	if err := d.runAthena(ctx, "Афина", 0, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case ok := <-finished:
		if !ok {
			t.Fatal("Core did not get conversation.end")
		}
	case <-ctx.Done():
		t.Fatal("dialogue did not finish")
	}
	if n := jobs.Load(); n != 3 {
		t.Fatalf("Luna got %d audio jobs, want a wake cue, one answer and one follow-up cue", n)
	}
	if audioFetches.Load() != 1 || resynthesis.Load() != 0 {
		t.Fatalf("WAV downloads=%d; extra TTS requests=%d", audioFetches.Load(), resynthesis.Load())
	}
}

func TestNoisyWakeWithoutForegroundNeverOpensCoreTurn(t *testing.T) {
	d := newTestDaemon(t)
	d.publishCommandAudio(tone(.02, 4*16000), time.Now(), [4][]int16{}, false)
	var requests atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	defer core.Close()
	d.settings.AthenaURL = core.URL
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		frame := tone(.02, voiceFrame)
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				d.publishCommandAudio(frame, now, [4][]int16{}, false)
			}
		}
	}()
	_ = d.runAthena(ctx, "Афина", 0, nil)
	if got := requests.Load(); got != 0 {
		t.Fatalf("background triggered %d Core requests", got)
	}
}

func TestNoisyWakeUsesSpeechAlreadyInPreRoll(t *testing.T) {
	// The spotter reported the wake after this voice had already ended.
	// Only TV-level sound remains, so waiting for a second onset would fail.
	tap := &captureTap{
		background: foreground.Room{Floor: .0195, Upper: .0316},
		pre:        tone(.024, 16000*3/2),
	}
	copy(tap.pre[len(tap.pre)-7*voiceFrame-3*voiceFrame:], tone(.055, 7*voiceFrame))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if !tap.waitForForeground(ctx, 0) || !tap.wakeVoice || len(tap.lead) != 0 {
		t.Fatal("foreground in the wake audio should open the turn immediately")
	}
}

func TestDefaultLaunchFiltersLegacyAlice(t *testing.T) {
	d, err := New(Options{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	d.settings.Words["w"] = &WordSettings{Enabled: true, Actions: []string{actAlice}}
	if actions := d.actionsFor("w"); len(actions) != 0 {
		t.Fatalf("default launch resolved legacy Alice action: %v", actions)
	}
}
