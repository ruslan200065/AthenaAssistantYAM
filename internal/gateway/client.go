// Package gateway speaks the Athena Device Gateway v1 WebSocket protocol.
//
// A wake hit opens one session. The first turn uploads the command with
// wake=true. If the core keeps the dialogue open (reply.listen), the same
// socket is reused for follow-up turns with follow_up=true and the previous
// conversation_id. This is what makes the core's "listen after answer" work;
// a one-turn client closes the socket and silently loses every follow-up.
package gateway

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type Client struct {
	BaseURL          string // http(s) URL including /api
	Token            string
	DeviceID         string
	Firmware         string
	Hardware         string
	PreferWAV        bool
	MaxPhraseSeconds int
	Intercom         bool
}

func New(baseURL, token string) *Client {
	return &Client{
		BaseURL:  strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		Token:    token,
		DeviceID: "yandexstation_2",
		Firmware: "athena-yam 0.2.58",
		Hardware: "yandexstation_2",
	}
}

// WSURL converts http://host/api to ws://host/api/device/ws.
func WSURL(base string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("gateway: неподдерживаемая схема %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("gateway: пустой адрес")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/device/ws"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

type hello struct {
	Type         string   `json:"type"`
	DeviceID     string   `json:"device_id"`
	Token        string   `json:"token"`
	Kind         string   `json:"kind"`
	Firmware     string   `json:"firmware"`
	Hardware     string   `json:"hardware"`
	Capabilities []string `json:"capabilities"`
}

type audioStart struct {
	Type               string  `json:"type"`
	UtteranceID        string  `json:"utterance_id"`
	SampleRate         int     `json:"sample_rate"`
	Format             string  `json:"format"`
	WakeIncluded       bool    `json:"wake_included,omitempty"`
	WakeConfirmation   string  `json:"wake_confirmation,omitempty"`
	WakePrerollSamples int     `json:"wake_preroll_samples,omitempty"`
	MaxPhraseSeconds   int     `json:"max_phrase_seconds,omitempty"`
	Wake               bool    `json:"wake,omitempty"`
	FollowUp           bool    `json:"follow_up,omitempty"`
	ConversationID     int64   `json:"conversation_id,omitempty"`
	WakeLevel          float64 `json:"wake_level,omitempty"`
}

type audioEnd struct {
	Type        string   `json:"type"`
	UtteranceID string   `json:"utterance_id"`
	Level       *float64 `json:"level,omitempty"`
}

type event struct {
	Type                   string          `json:"type"`
	UtteranceID            string          `json:"utterance_id"`
	Text                   string          `json:"text"`
	ConversationID         json.RawMessage `json:"conversation_id"`
	Listen                 bool            `json:"listen"`
	End                    bool            `json:"end"`
	ConversationState      string          `json:"conversation_state"`
	FollowUpTimeoutSeconds int             `json:"follow_up_timeout_seconds"`
	EndSilenceSeconds      float64         `json:"end_silence_seconds"`
	NoSpeechSeconds        float64         `json:"no_speech_seconds"`
	MaxPhraseSeconds       int             `json:"max_phrase_seconds"`
	AudioURL               string          `json:"url"`
	WaitForSpeechSeconds   float64         `json:"wait_for_speech_seconds"`
	SampleRate             int             `json:"sample_rate"`
	Reason                 string          `json:"reason"`
	Code                   string          `json:"code"`
	Message                string          `json:"message"`
}

// Reply is the part of assistant.reply that the station needs.
type Reply struct {
	AudioURL               string
	Text                   string
	Listen                 bool
	End                    bool
	Early                  bool
	Reason                 string
	ConversationID         int64
	ConversationState      string
	FollowUpTimeoutSeconds int
}

// DropError means the core rejected the utterance (echo, not addressed,
// intercom, wake lost). The caller should close the microphone, not stop
// playback.
type DropError struct{ Reason string }

func (e *DropError) Error() string { return "gateway: запрос отклонён: " + e.Reason }

// Ack is the core's answer to audio.start. The station must keep the
// microphone open for WaitForSpeechSeconds before the user starts talking.
type Ack struct {
	EndSilenceSeconds    float64
	NoSpeechSeconds      float64
	MaxPhraseSeconds     int
	UtteranceID          string
	SampleRate           int
	WaitForSpeechSeconds float64
}

type IntercomEvent struct {
	Type        string `json:"type"`
	SessionID   int64  `json:"session_id"`
	Ring        bool   `json:"ring"`
	PCM         []byte `json:"-"`
	CommandID   int64  `json:"id"`
	CommandKind string `json:"kind"`
	Payload     struct {
		Text string `json:"text"`
	} `json:"payload"`
}

type Session struct {
	conn             *websocket.Conn
	pending          string // owned by the turn's writer
	preferWAV        bool
	maxPhraseSeconds int
	events           chan event
	intercom         chan IntercomEvent
	done             <-chan struct{}
	persistent       bool
	readErr          error // published by closing events
	cancel           context.CancelFunc
	writeMu          sync.Mutex
	closeOnce        sync.Once
}

// Open dials the gateway and completes hello/welcome. Keep the returned
// session for the whole conversation.
func (c *Client) Open(ctx context.Context) (*Session, error) {
	if c.BaseURL == "" {
		return nil, errors.New("gateway: не задан URL Афины")
	}
	if c.Token == "" {
		return nil, errors.New("gateway: не задан токен устройства")
	}
	wsURL, err := WSURL(c.BaseURL)
	if err != nil {
		return nil, err
	}

	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, _, err := websocket.DefaultDialer.DialContext(dialCtx, wsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("gateway: connect: %w", err)
	}
	conn.SetReadLimit(1 << 20)

	caps := []string{"audio_in", "audio_out", "wake_word", "vad", "led"}
	if c.Intercom {
		caps = append(caps, "intercom")
	}
	if c.PreferWAV {
		caps = append(caps, "audio_url_wav")
	}
	_ = conn.SetWriteDeadline(deadline(ctx, 10*time.Second))
	if err := conn.WriteJSON(hello{
		Type: "hello", DeviceID: c.DeviceID, Token: c.Token,
		Kind: "yandexstation", Firmware: c.Firmware, Hardware: c.Hardware,
		Capabilities: caps,
	}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("gateway: hello: %w", err)
	}

	_ = conn.SetReadDeadline(deadline(ctx, 12*time.Second))
	var head event
	if err := conn.ReadJSON(&head); err != nil {
		conn.Close()
		return nil, fmt.Errorf("gateway: welcome: %w", err)
	}
	if head.Type == "error" {
		conn.Close()
		return nil, fmt.Errorf("gateway: %s: %s", firstNonEmpty(head.Code, "error"), head.Message)
	}
	if head.Type != "welcome" {
		conn.Close()
		return nil, fmt.Errorf("gateway: ожидался welcome, получено %q", head.Type)
	}
	_ = conn.SetReadDeadline(time.Time{})
	sessionCtx, stopSession := context.WithCancel(ctx)
	s := &Session{
		conn: conn, preferWAV: c.PreferWAV, maxPhraseSeconds: c.MaxPhraseSeconds,
		events: make(chan event, 32), cancel: stopSession,
		intercom: make(chan IntercomEvent, 64), done: sessionCtx.Done(), persistent: c.Intercom,
	}
	go s.receive(sessionCtx)
	go s.heartbeat(sessionCtx)
	return s, nil
}

// Keep the sole WebSocket reader running while Luna speaks. Gorilla handles
// protocol ping/pong from this read loop, including between dialogue turns.
func (s *Session) receive(ctx context.Context) {
	defer close(s.events)
	defer close(s.intercom)
	stop := context.AfterFunc(ctx, func() { _ = s.conn.Close() })
	defer stop()
	for {
		kind, data, err := s.conn.ReadMessage()
		if err != nil {
			s.readErr = err
			s.cancel()
			return
		}
		if kind == websocket.BinaryMessage {
			if s.persistent && len(data) == 640 {
				select {
				case s.intercom <- IntercomEvent{PCM: data}:
				default:
				}
			}
			continue
		}
		var ev event
		if err := json.Unmarshal(data, &ev); err != nil {
			s.readErr = err
			s.cancel()
			return
		}
		if s.persistent && (strings.HasPrefix(ev.Type, "intercom.") || ev.Type == "command") {
			var call IntercomEvent
			if json.Unmarshal(data, &call) == nil {
				select {
				case s.intercom <- call:
				default:
					s.readErr = errors.New("gateway: intercom queue full")
					s.cancel()
					return
				}
			}
			continue
		}
		switch ev.Type {
		case "listen.ack", "conversation.end", "utterance.drop", "assistant.cancel",
			"assistant.error", "error", "assistant.reply", "audio.url", "asr.final", "assistant.thinking":
		default:
			continue
		}
		if s.persistent {
			select {
			case s.events <- ev:
			default:
				s.readErr = errors.New("gateway: dialogue queue full")
				s.cancel()
				return
			}
			continue
		}
		select {
		case s.events <- ev:
		case <-ctx.Done():
			s.readErr = ctx.Err()
			return
		}
	}
}

func (s *Session) Done() <-chan struct{}                { return s.done }
func (s *Session) IntercomEvents() <-chan IntercomEvent { return s.intercom }

func (s *Session) IntercomControl(ctx context.Context, action string, id int64) error {
	return s.writeJSON(ctx, 2*time.Second, map[string]any{"type": "intercom." + action, "session_id": id})
}

func (s *Session) WriteIntercom(ctx context.Context, frame []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = s.conn.SetWriteDeadline(deadline(ctx, time.Second))
	return s.conn.WriteMessage(websocket.BinaryMessage, frame)
}

func (s *Session) heartbeat(ctx context.Context) {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.writeJSON(ctx, 5*time.Second, map[string]string{"type": "heartbeat", "status": "online"}); err != nil {
				s.cancel()
				_ = s.conn.Close()
				return
			}
		}
	}
}

func (s *Session) nextEvent(ctx context.Context) (event, error) {
	select {
	case <-ctx.Done():
		return event{}, ctx.Err()
	case ev, ok := <-s.events:
		if !ok {
			return event{}, s.readErr
		}
		return ev, nil
	}
}

func (s *Session) writeJSON(ctx context.Context, timeout time.Duration, value any) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = s.conn.SetWriteDeadline(deadline(ctx, timeout))
	return s.conn.WriteJSON(value)
}

// BeginTurn opens one utterance and waits for listen.ack. It must be called
// before local capture: the ack carries wait_for_speech_seconds, which tells
// the station how long the user may take to start talking.
func (s *Session) BeginTurn(ctx context.Context, followUp bool, conversationID int64, wakeWord string, wakePrerollSamples int) (*Ack, error) {
	if s.conn == nil {
		return nil, errors.New("gateway: сессия закрыта")
	}
	if s.pending != "" {
		return nil, errors.New("gateway: предыдущий ход ещё не отправлен")
	}
	id := fmt.Sprintf("u-%d", time.Now().UnixNano())

	start := audioStart{
		Type: "audio.start", UtteranceID: id, SampleRate: 16000,
		Format: "pcm_s16le", MaxPhraseSeconds: s.maxPhraseSeconds,
	}
	if followUp {
		start.FollowUp = true
		start.ConversationID = conversationID
	} else {
		start.Wake = true
		if wakeWord != "" && wakePrerollSamples >= 8000 {
			start.WakeIncluded = true
			start.WakeConfirmation = wakeWord
			start.WakePrerollSamples = wakePrerollSamples
		}
	}
	if err := s.writeJSON(ctx, 10*time.Second, start); err != nil {
		return nil, fmt.Errorf("gateway: audio.start: %w", err)
	}

	ackCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		ev, err := s.nextEvent(ackCtx)
		if err != nil {
			return nil, fmt.Errorf("gateway: ожидание listen.ack: %w", err)
		}
		if ev.UtteranceID != "" && ev.UtteranceID != id {
			continue
		}
		switch ev.Type {
		case "listen.ack":
			s.pending = id
			wait := ev.WaitForSpeechSeconds
			if wait <= 0 {
				wait = 10
			}
			wait = min(wait, 60)
			return &Ack{
				UtteranceID:          id,
				SampleRate:           ev.SampleRate,
				WaitForSpeechSeconds: wait,
				EndSilenceSeconds:    ev.EndSilenceSeconds,
				NoSpeechSeconds:      ev.NoSpeechSeconds,
				MaxPhraseSeconds:     ev.MaxPhraseSeconds,
			}, nil
		case "conversation.end":
			if !followUp {
				// A reply with listen=false is followed by conversation.end.
				// Consume that stale frame before opening the new turn.
				continue
			}
			return nil, &DropError{Reason: firstNonEmpty(ev.Reason, "conversation_end")}
		case "utterance.drop", "assistant.cancel":
			return nil, &DropError{Reason: firstNonEmpty(ev.Reason, "unknown")}
		case "assistant.error", "error":
			return nil, fmt.Errorf("gateway: %s: %s", firstNonEmpty(ev.Code, "error"), ev.Message)
		}
	}
}

// SendTurn streams the captured PCM for the utterance opened by BeginTurn and
// waits for assistant.reply.
func (s *Session) SendTurn(ctx context.Context, pcm []int16) (*Reply, error) {
	if s.conn == nil {
		return nil, errors.New("gateway: сессия закрыта")
	}
	if s.pending == "" {
		return nil, errors.New("gateway: нет открытого хода")
	}
	if len(pcm) == 0 {
		return nil, errors.New("gateway: нет аудио")
	}
	if err := s.WriteAudio(ctx, pcm); err != nil {
		return nil, err
	}
	return s.EndAudio(ctx, PCMLevel(pcm))
}

// WriteAudio streams PCM during capture. Short batches preserve pauses on
// Core versions that measure the level once per WebSocket frame.
func (s *Session) WriteAudio(ctx context.Context, pcm []int16) error {
	if s.conn == nil {
		return errors.New("gateway: сессия закрыта")
	}
	const chunk = 1600 // 100 ms: keep end-of-speech responsive on older Core builds.
	for off := 0; off < len(pcm); off += chunk {
		end := min(off+chunk, len(pcm))
		if err := s.WriteLead(ctx, pcm[off:end]); err != nil {
			return err
		}
	}
	return nil
}

// WriteLead keeps the verified speech onset and its pre-roll in one frame.
// This lets Core see speech immediately even if the listening window has
// already spent time waiting on the microphone.
func (s *Session) WriteLead(ctx context.Context, pcm []int16) error {
	if s.conn == nil {
		return errors.New("gateway: сессия закрыта")
	}
	buf := make([]byte, 2*len(pcm))
	for i, v := range pcm {
		binary.LittleEndian.PutUint16(buf[2*i:], uint16(v))
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = s.conn.SetWriteDeadline(deadline(ctx, 5*time.Second))
	if err := s.conn.WriteMessage(websocket.BinaryMessage, buf); err != nil {
		return fmt.Errorf("gateway: audio: %w", err)
	}
	return nil
}

// FinishTurn sends audio.end without waiting for the answer. Used when the reply
// has already been read concurrently while the microphone was still streaming.
func (s *Session) FinishTurn(ctx context.Context, level float64) error {
	if s.conn == nil {
		return errors.New("gateway: сессия закрыта")
	}
	if s.pending == "" {
		return nil
	}
	id := s.pending
	s.pending = ""
	return s.writeJSON(ctx, 10*time.Second, audioEnd{Type: "audio.end", UtteranceID: id, Level: &level})
}

// EndAudio closes the utterance and waits for the answer.
func (s *Session) EndAudio(ctx context.Context, level float64) (*Reply, error) {
	id := s.pending
	if err := s.FinishTurn(ctx, level); err != nil {
		return nil, err
	}
	readCtx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	return s.ReadReply(readCtx, id, nil)
}

// AcceptTerminal releases the writer's turn after the Core has closed it.
func (s *Session) ResetTurn(ctx context.Context) {
	if s.pending == "" {
		return
	}
	s.pending = ""
	_ = s.writeJSON(ctx, time.Second, map[string]string{"type": "conversation.end"})
}

func (s *Session) CommandResult(ctx context.Context, id int64, status, message string) error {
	return s.writeJSON(ctx, 2*time.Second, map[string]any{
		"type": "command.ack", "id": id, "status": status, "error": message,
	})
}

func (s *Session) AcceptTerminal() { s.pending = "" }

// ReadReply consumes events for this turn from the session reader.
func (s *Session) ReadReply(ctx context.Context, id string, onSpeechDone func()) (*Reply, error) {
	conn := s.conn
	if conn == nil {
		return nil, errors.New("gateway: сессия закрыта")
	}
	notify := func() {
		if onSpeechDone != nil {
			onSpeechDone()
			onSpeechDone = nil
		}
	}
	var reply *Reply
	for {
		ev, err := s.nextEvent(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("gateway: чтение ответа: %w", err)
		}
		if ev.UtteranceID != "" && id != "" && ev.UtteranceID != id {
			continue
		}
		switch ev.Type {
		case "assistant.reply":
			notify()
			reply = &Reply{
				Text:                   strings.TrimSpace(ev.Text),
				Listen:                 ev.Listen,
				End:                    ev.End,
				ConversationID:         parseID(ev.ConversationID),
				ConversationState:      ev.ConversationState,
				FollowUpTimeoutSeconds: ev.FollowUpTimeoutSeconds,
			}
			if !s.preferWAV || reply.Text == "" {
				return reply, nil
			}
		case "audio.url":
			if reply != nil {
				reply.AudioURL = ev.AudioURL
				return reply, nil
			}
		case "conversation.end":
			if reply != nil {
				return reply, nil
			}
			// The core closes the dialogue before/without a reply. This is an
			// early cancellation, not a normal answer (normal answers arrive as
			// assistant.reply first).
			return &Reply{
				End:            true,
				Early:          true,
				Reason:         firstNonEmpty(ev.Reason, "conversation_end"),
				ConversationID: parseID(ev.ConversationID),
			}, nil
		case "utterance.drop", "assistant.cancel":
			return nil, &DropError{Reason: firstNonEmpty(ev.Reason, "unknown")}
		case "assistant.error", "error":
			return nil, fmt.Errorf("gateway: %s: %s", firstNonEmpty(ev.Code, "error"), ev.Message)
		case "asr.final", "assistant.thinking":
			notify()
		}
	}
}

// PCMLevel is the RMS the core expects in audio.end.
func PCMLevel(pcm []int16) float64 {
	var sum float64
	for _, v := range pcm {
		f := float64(v) / 32768
		sum += f * f
	}
	if len(pcm) == 0 {
		return 0
	}
	return math.Sqrt(sum / float64(len(pcm)))
}

// Turn is the simple one-shot helper: open the utterance, immediately send
// the already-captured PCM, and read the reply. Callers that need the ack's
// wait_for_speech_seconds should use BeginTurn + SendTurn instead.
func (s *Session) Turn(ctx context.Context, pcm []int16, followUp bool, conversationID int64) (*Reply, error) {
	if _, err := s.BeginTurn(ctx, followUp, conversationID, "", 0); err != nil {
		return nil, err
	}
	return s.SendTurn(ctx, pcm)
}

// PlaybackStopped tells the core that our TTS finished. The core then ends
// the echo window and restores ducked music.
func (s *Session) PlaybackStopped(ctx context.Context, reason string) error {
	if s.conn == nil {
		return nil
	}
	return s.writeJSON(ctx, 5*time.Second, map[string]any{
		"type": "playback.stopped", "reason": reason,
	})
}

// EndConversation frees the wake owner and closes the dialogue on the core.
func (s *Session) EndConversation(ctx context.Context, conversationID int64) error {
	if s.conn == nil {
		return nil
	}
	return s.writeJSON(ctx, 5*time.Second, map[string]any{
		"type": "conversation.end", "conversation_id": conversationID,
	})
}

func (s *Session) Close() {
	if s.conn == nil {
		return
	}
	s.closeOnce.Do(func() {
		_ = s.conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(time.Second))
		s.cancel()
		_ = s.conn.Close()
	})
}

// Ask is the old one-turn helper, kept for callers that do not need
// follow-ups. It opens, sends, closes.
func (c *Client) Ask(ctx context.Context, pcm []int16) (string, error) {
	s, err := c.Open(ctx)
	if err != nil {
		return "", err
	}
	defer s.Close()
	reply, err := s.Turn(ctx, pcm, false, 0)
	if err != nil {
		return "", err
	}
	return reply.Text, nil
}

func parseID(raw json.RawMessage) int64 {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if s == "" || s == "null" {
		return 0
	}
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

func deadline(ctx context.Context, timeout time.Duration) time.Time {
	end := time.Now().Add(timeout)
	if limit, ok := ctx.Deadline(); ok && limit.Before(end) {
		return limit
	}
	return end
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
