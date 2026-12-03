package gateway

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestIntercomAndDialogueShareOneConnection(t *testing.T) {
	pcm := bytes.Repeat([]byte{0x18, 0x00}, 320)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		var greeting hello
		if err := conn.ReadJSON(&greeting); err != nil || !slices.Contains(greeting.Capabilities, "intercom") {
			t.Errorf("hello: %v, %#v", err, greeting.Capabilities)
			return
		}
		conn.WriteJSON(map[string]any{"type": "welcome"})
		conn.WriteJSON(map[string]any{"type": "intercom.invite", "session_id": 14, "ring": false})
		var answer IntercomEvent
		if err := conn.ReadJSON(&answer); err != nil || answer.SessionID != 14 || answer.Type != "intercom.answer" {
			t.Errorf("answer: %v, %#v", err, answer)
			return
		}
		conn.WriteJSON(map[string]any{"type": "intercom.active", "session_id": 14})
		conn.WriteMessage(websocket.BinaryMessage, pcm)
		kind, payload, err := conn.ReadMessage()
		if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(payload, pcm) {
			t.Errorf("uplink: %v, %d bytes", err, len(payload))
			return
		}
		conn.WriteJSON(map[string]any{"type": "intercom.ended", "session_id": 14})
		var start audioStart
		if err := conn.ReadJSON(&start); err != nil || start.Type != "audio.start" {
			t.Errorf("audio.start: %v, %#v", err, start)
			return
		}
		conn.WriteJSON(map[string]any{"type": "listen.ack", "utterance_id": start.UtteranceID})
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client := New(server.URL, "test")
	client.Intercom = true
	session, err := client.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	next := func() IntercomEvent {
		t.Helper()
		select {
		case event, ok := <-session.IntercomEvents():
			if !ok {
				t.Fatal("connection closed early")
			}
			return event
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return IntercomEvent{}
		}
	}
	if invite := next(); invite.Type != "intercom.invite" || invite.Ring {
		t.Fatalf("%#v", invite)
	}
	if err = session.IntercomControl(ctx, "answer", 14); err != nil {
		t.Fatal(err)
	}
	if active := next(); active.Type != "intercom.active" {
		t.Fatalf("%#v", active)
	}
	if frame := next(); !bytes.Equal(frame.PCM, pcm) {
		t.Fatalf("got %d bytes", len(frame.PCM))
	}
	if err = session.WriteIntercom(ctx, pcm); err != nil {
		t.Fatal(err)
	}
	if ended := next(); ended.Type != "intercom.ended" {
		t.Fatalf("%#v", ended)
	}
	if _, err = session.BeginTurn(ctx, false, 0, "", 0); err != nil {
		t.Fatal(err)
	}
}
