package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aligorov/ligament-chat/internal/contract"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

func TestNotifyCoreCallStarted(t *testing.T) {
	var mu sync.Mutex
	var receivedBody map[string]any
	var receivedPath string

	coreSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		receivedPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&receivedBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer coreSrv.Close()

	srv := &Server{
		coreURL: coreSrv.URL,
	}

	callID := uuid.New()
	chatID := uuid.New().String()
	srv.notifyCoreCallStarted(context.Background(), callID, callID, "alice", "Alice Smith", "bob", "Bob Jones", chatID, true, "alice")

	mu.Lock()
	defer mu.Unlock()

	if receivedPath != "/apps/chat/api/v1/internal/call-started" {
		t.Fatalf("expected path /apps/chat/api/v1/internal/call-started, got %s", receivedPath)
	}
	if receivedBody["call_id"] != callID.String() {
		t.Errorf("expected call_id %s, got %v", callID.String(), receivedBody["call_id"])
	}
	if receivedBody["caller_username"] != "alice" {
		t.Errorf("expected caller_username 'alice', got %v", receivedBody["caller_username"])
	}
	if receivedBody["caller_display"] != "Alice Smith" {
		t.Errorf("expected caller_display 'Alice Smith', got %v", receivedBody["caller_display"])
	}
	if receivedBody["target_username"] != "bob" {
		t.Errorf("expected target_username 'bob', got %v", receivedBody["target_username"])
	}
	if receivedBody["target_display"] != "Bob Jones" {
		t.Errorf("expected target_display 'Bob Jones', got %v", receivedBody["target_display"])
	}
	if receivedBody["is_video"] != true {
		t.Errorf("expected is_video true, got %v", receivedBody["is_video"])
	}
}

func TestNotifyCoreCallEnded(t *testing.T) {
	var mu sync.Mutex
	var receivedBody map[string]any
	var receivedPath string

	coreSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		receivedPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&receivedBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer coreSrv.Close()

	callID := uuid.New()
	notifyCoreCallEnded(context.Background(), nil, coreSrv.URL, callID, callID, "user_stopped")

	mu.Lock()
	defer mu.Unlock()

	if receivedPath != "/apps/chat/api/v1/internal/call-ended" {
		t.Fatalf("expected path /apps/chat/api/v1/internal/call-ended, got %s", receivedPath)
	}
	if receivedBody["call_id"] != callID.String() {
		t.Errorf("expected call_id %s, got %v", callID.String(), receivedBody["call_id"])
	}
	if receivedBody["reason"] != "user_stopped" {
		t.Errorf("expected reason 'user_stopped', got %v", receivedBody["reason"])
	}
}

func TestCallEndRetriesUntilAcknowledged(t *testing.T) {
	call, id := uuid.New(), uuid.New()
	var attempts atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID     uuid.UUID `json:"recorder_session_id"`
			Reason string    `json:"reason"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.ID != id || body.Reason != "policy_changed" {
			t.Error("retry lost the original recording ID or reason")
		}
		switch attempts.Add(1) {
		case 1:
			w.WriteHeader(http.StatusBadGateway)
		case 2:
			writeJSON(w, 200, map[string]string{"status": "pending"})
		default:
			writeJSON(w, 200, map[string]string{"status": "ok"})
		}
	}))
	defer core.Close()
	notifyCoreCallEnded(t.Context(), nil, core.URL, call, id, "policy_changed")
	if attempts.Load() != 3 {
		t.Fatal("missing retries", attempts.Load())
	}
}

func TestCallHandlers_InvalidIDs(t *testing.T) {
	srv := &Server{}

	// Invalid call ID in handleCallStatus
	req := httptest.NewRequest("POST", "/api/v1/calls/invalid-uuid/status", strings.NewReader(`{"status":"ended"}`))
	req.SetPathValue("id", "invalid-uuid")
	w := httptest.NewRecorder()
	srv.handleCallStatus(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("handleCallStatus: expected status 400 for invalid call id, got %d", w.Code)
	}

	// Invalid call ID in handleToggleRecording
	req = httptest.NewRequest("POST", "/api/v1/calls/invalid-uuid/record", strings.NewReader(`{"record":true}`))
	req.SetPathValue("id", "invalid-uuid")
	w = httptest.NewRecorder()
	srv.handleToggleRecording(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("handleToggleRecording: expected status 400 for invalid call id, got %d", w.Code)
	}
}

func TestActiveCallLifecycle_MissedVsConnected(t *testing.T) {
	hub := NewHub()

	// Unanswered call returns missed once (idempotent consume)
	hub.StartActiveCall("alice", "Alice", "bob", "chat-1", 0, true, "call-1")
	missed, ok := hub.ConsumeCallIfMissed("bob", "alice") // order-independent key
	if !ok || missed == nil || missed.CallID != "call-1" || !missed.IsVideo {
		t.Fatalf("expected active call to be consumed as missed, got ok=%v call=%+v", ok, missed)
	}
	if _, again := hub.ConsumeCallIfMissed("alice", "bob"); again {
		t.Fatalf("expected second consume to return false")
	}

	// Answered call must NEVER be consumed as missed
	hub.StartActiveCall("alice", "Alice", "bob", "chat-1", 0, false, "call-2")
	hub.MarkActiveCallConnected("bob", "alice", "call-2")
	if ac, ok := hub.ConsumeCallIfMissed("alice", "bob"); ok || ac != nil {
		t.Fatalf("expected connected call not to be marked missed, got ok=%v call=%+v", ok, ac)
	}
}

func TestNotifyCoreCallDismiss(t *testing.T) {
	var mu sync.Mutex
	var receivedBody map[string]any
	var receivedPath string

	coreSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		receivedPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&receivedBody)
		w.WriteHeader(http.StatusOK)
	}))
	defer coreSrv.Close()

	hub := NewHub()
	hub.setCoreURL(coreSrv.URL)
	hub.notifyCoreCallDismiss("bob", "alice", "chat-123", "answered_elsewhere")

	mu.Lock()
	defer mu.Unlock()
	if receivedPath != "/apps/chat/api/v1/internal/notify-call-dismiss" {
		t.Fatalf("unexpected dismiss path: %s", receivedPath)
	}
	if receivedBody["target_user"] != "bob" || receivedBody["caller"] != "alice" || receivedBody["chat_id"] != "chat-123" || receivedBody["reason"] != "answered_elsewhere" {
		t.Fatalf("unexpected dismiss body: %+v", receivedBody)
	}
}

func dialTestWSClient(t *testing.T, wsURL, username, actorName string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL+"?user="+username+"&name="+actorName, nil)
	if err != nil {
		t.Fatalf("dial ws (%s): %v", username, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func startTestCallWS(t *testing.T, hub *Hub) string {
	t.Helper()
	stop := make(chan struct{})
	go hub.Run(stop)
	t.Cleanup(func() { close(stop) })

	srv := &Server{hub: hub}
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := &contract.ChatClaims{
			Username:  r.URL.Query().Get("user"),
			ActorName: r.URL.Query().Get("name"),
			ExpiresAt: time.Now().Add(time.Minute).Unix(),
		}
		srv.handleWS(w, r.WithContext(context.WithValue(r.Context(), ctxKeyClaims, claims)))
	}))
	t.Cleanup(wsSrv.Close)
	return "ws" + strings.TrimPrefix(wsSrv.URL, "http")
}

func writeTestCallWS(t *testing.T, conn *websocket.Conn, msg HubMessage) {
	t.Helper()
	if err := conn.WriteJSON(msg); err != nil {
		t.Fatalf("send %q: %v", msg.Type, err)
	}
}

func readTestCallWS(t *testing.T, conn *websocket.Conn, types ...string) HubMessage {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		var msg HubMessage
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatalf("read one of %v: %v", types, err)
		}
		if slices.Contains(types, msg.Type) {
			return msg
		}
	}
}

func TestHubWebRTCSignal_IceRestartAndRoomDirect(t *testing.T) {
	notifyCall := make(chan struct{}, 2)
	coreSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/apps/chat/api/v1/internal/notify-call" {
			select {
			case notifyCall <- struct{}{}:
			default:
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(coreSrv.Close)

	hub := NewHub()
	hub.setCoreURL(coreSrv.URL)
	wsURL := startTestCallWS(t, hub)
	alice := dialTestWSClient(t, wsURL, "alice", "Alice")
	bobInRoom := dialTestWSClient(t, wsURL, "bob", "Bob")
	bobLobby := dialTestWSClient(t, wsURL, "bob", "Bob")

	readTestCallWS(t, bobLobby, "presence.snapshot")
	writeTestCallWS(t, bobInRoom, HubMessage{Type: "room.join", ChatID: "room-1"})
	// The room can echo this event only after processing the preceding join.
	writeTestCallWS(t, bobInRoom, HubMessage{Type: "chat.typing", ChatID: "room-1"})
	if msg := readTestCallWS(t, bobInRoom, "chat.typing"); msg.ChatID != "room-1" || msg.Payload["user_id"] != "bob" {
		t.Fatalf("unexpected room echo: %+v", msg)
	}

	// SendDirectIfNotInRoom delivers ONLY to bobLobby, not bobInRoom
	hub.SendDirectIfNotInRoom("bob", "chat:room-1", HubMessage{
		Type:   "chat.message",
		ChatID: "room-1",
		Payload: map[string]any{
			"body": "hello-outside",
		},
	})

	if msg := readTestCallWS(t, bobLobby, "chat.message"); msg.ChatID != "room-1" || msg.Payload["body"] != "hello-outside" {
		t.Fatalf("unexpected lobby message: %+v", msg)
	}

	// A marker on the same direct queue follows any misrouted chat message.
	hub.SendDirect("bob", HubMessage{Type: "test.direct.done"})
	if msg := readTestCallWS(t, bobInRoom, "chat.message", "test.direct.done"); msg.Type != "test.direct.done" {
		t.Fatalf("in-room client got an unexpected direct message: %+v", msg)
	}

	writeTestCallWS(t, alice, HubMessage{
		Type:     "webrtc.signal",
		ChatID:   "room-1",
		TargetID: "bob",
		Payload:  map[string]any{"type": "offer", "call_id": "c-live", "is_video": false},
	})
	if msg := readTestCallWS(t, bobInRoom, "webrtc.signal"); msg.Payload["type"] != "offer" || msg.Payload["call_id"] != "c-live" {
		t.Fatalf("unexpected original offer: %+v", msg)
	}
	select {
	case <-notifyCall:
	case <-time.After(2 * time.Second):
		t.Fatal("initial offer did not send a call notification")
	}

	writeTestCallWS(t, bobInRoom, HubMessage{
		Type:     "webrtc.signal",
		ChatID:   "room-1",
		TargetID: "alice",
		Payload:  map[string]any{"type": "answer", "sdp": "test-sdp", "call_id": "c-live"},
	})
	if msg := readTestCallWS(t, alice, "webrtc.signal"); msg.Payload["type"] != "answer" || msg.Payload["call_id"] != "c-live" {
		t.Fatalf("unexpected answer: %+v", msg)
	}

	writeTestCallWS(t, alice, HubMessage{
		Type:     "webrtc.signal",
		ChatID:   "room-1",
		TargetID: "bob",
		Payload:  map[string]any{"type": "offer", "ice_restart": true, "call_id": "c-live"},
	})
	if msg := readTestCallWS(t, bobInRoom, "webrtc.signal"); msg.Payload["ice_restart"] != true || msg.Payload["call_id"] != "c-live" {
		t.Fatalf("unexpected restart offer: %+v", msg)
	}

	if ac, ok := hub.ActiveCallByID("c-live"); !ok || !ac.Connected {
		t.Fatalf("expected connected call after ICE restart, got ok=%v ac=%+v", ok, ac)
	}

	select {
	case <-notifyCall:
		t.Fatal("ICE restart sent a second call notification")
	case <-time.After(100 * time.Millisecond):
	}
}

// Телефон абонента, проснувшийся от push, получает offer и ранние ICE, даже если
// у абонента уже открыт десктоп; буфер живёт до answer.
func TestHubWebRTCSignal_LateDeviceGetsOffer(t *testing.T) {
	wsURL := startTestCallWS(t, NewHub())
	alice := dialTestWSClient(t, wsURL, "alice", "alice")
	desktop := dialTestWSClient(t, wsURL, "bob", "bob")
	readTestCallWS(t, desktop, "presence.snapshot")

	writeTestCallWS(t, alice, HubMessage{Type: "webrtc.signal", ChatID: "room-1", TargetID: "bob",
		Payload: map[string]any{"type": "offer", "call_id": "c-1", "sdp": "x"}})
	writeTestCallWS(t, alice, HubMessage{Type: "webrtc.signal", ChatID: "room-1", TargetID: "bob",
		Payload: map[string]any{"type": "candidate", "candidate": "c", "call_id": "c-1"}})

	checkOfferAndCandidate := func(conn *websocket.Conn) {
		t.Helper()
		for _, kind := range []string{"offer", "candidate"} {
			msg := readTestCallWS(t, conn, "webrtc.signal")
			if msg.Payload["type"] != kind || msg.Payload["call_id"] != "c-1" {
				t.Fatalf("expected %s for c-1, got %+v", kind, msg)
			}
		}
	}
	// The Hub buffers both signals before delivering them to the desktop.
	checkOfferAndCandidate(desktop)
	phone := dialTestWSClient(t, wsURL, "bob", "bob")
	checkOfferAndCandidate(phone)
}
