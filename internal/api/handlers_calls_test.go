package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
	srv.notifyCoreCallStarted(context.Background(), callID, "alice", "Alice Smith", "bob", "Bob Jones", chatID, true)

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

	srv := &Server{
		coreURL: coreSrv.URL,
	}

	callID := uuid.New()
	srv.notifyCoreCallEnded(context.Background(), callID, "user_stopped")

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
	hub.MarkActiveCallConnected("bob", "alice")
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
	hub.coreURL = coreSrv.URL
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

func TestHubWebRTCSignal_IceRestartAndRoomDirect(t *testing.T) {
	var mu sync.Mutex
	var corePaths []string

	coreSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		corePaths = append(corePaths, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer coreSrv.Close()

	hub := NewHub()
	hub.coreURL = coreSrv.URL
	stop := make(chan struct{})
	go hub.Run(stop)
	defer close(stop)

	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		user := r.URL.Query().Get("user")
		name := r.URL.Query().Get("name")
		client := &Client{
			hub:    hub,
			claims: &contract.ChatClaims{Username: user, ActorName: name},
			conn:   conn,
			userID: user,
			send:   make(chan []byte, 64),
			rooms:  make(map[string]bool),
		}
		hub.register <- client
		go client.writePump()
		client.readPump()
	}))
	defer wsSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")
	alice := dialTestWSClient(t, wsURL, "alice", "Alice")
	bobInRoom := dialTestWSClient(t, wsURL, "bob", "Bob")
	bobLobby := dialTestWSClient(t, wsURL, "bob", "Bob")

	// Wait for registration and drain initial presence updates
	_ = bobInRoom.WriteJSON(HubMessage{Type: "room.join", ChatID: "room-1"})
	time.Sleep(60 * time.Millisecond)

	// SendDirectIfNotInRoom delivers ONLY to bobLobby, not bobInRoom
	hub.SendDirectIfNotInRoom("bob", "chat:room-1", HubMessage{
		Type:   "chat.message",
		ChatID: "room-1",
		Payload: map[string]any{
			"body": "hello-outside",
		},
	})

	_ = bobLobby.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	gotLobbyChat := false
	for i := 0; i < 5; i++ {
		var m HubMessage
		if err := bobLobby.ReadJSON(&m); err != nil {
			break
		}
		if m.Type == "chat.message" && m.ChatID == "room-1" {
			gotLobbyChat = true
			break
		}
	}
	if !gotLobbyChat {
		t.Fatalf("expected bobLobby to receive direct chat.message outside room-1")
	}

	_ = bobInRoom.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	for {
		var m HubMessage
		if err := bobInRoom.ReadJSON(&m); err != nil {
			break
		}
		if m.Type == "chat.message" && m.ChatID == "room-1" {
			t.Fatalf("expected bobInRoom NOT to receive SendDirectIfNotInRoom duplicate")
		}
	}

	// Offer -> Answer -> ice_restart Offer must keep Connected=true and NOT trigger second notify-call
	_ = alice.WriteJSON(HubMessage{
		Type:     "webrtc.signal",
		ChatID:   "room-1",
		TargetID: "bob",
		Payload:  map[string]any{"type": "offer", "call_id": "c-live", "is_video": false},
	})
	time.Sleep(60 * time.Millisecond)

	_ = bobInRoom.WriteJSON(HubMessage{
		Type:     "webrtc.signal",
		ChatID:   "room-1",
		TargetID: "alice",
		Payload:  map[string]any{"type": "answer"},
	})
	time.Sleep(60 * time.Millisecond)

	// Send ICE restart offer
	_ = alice.WriteJSON(HubMessage{
		Type:     "webrtc.signal",
		ChatID:   "room-1",
		TargetID: "bob",
		Payload:  map[string]any{"type": "offer", "ice_restart": true},
	})
	time.Sleep(80 * time.Millisecond)

	if ac, missed := hub.ConsumeCallIfMissed("alice", "bob"); missed || ac != nil {
		t.Fatalf("expected ice_restart offer NOT to reset connected state to missed, got missed=%v ac=%+v", missed, ac)
	}

	mu.Lock()
	defer mu.Unlock()
	notifyCallCount := 0
	for _, p := range corePaths {
		if p == "/apps/chat/api/v1/internal/notify-call" {
			notifyCallCount++
		}
	}
	if notifyCallCount != 1 {
		t.Fatalf("expected exactly 1 notify-call (ice_restart must not trigger ring push), got %d (%v)", notifyCallCount, corePaths)
	}
}

// Телефон абонента, проснувшийся от push, получает offer и ранние ICE, даже если
// у абонента уже открыт десктоп; буфер живёт до answer.
func TestHubWebRTCSignal_LateDeviceGetsOffer(t *testing.T) {
	hub := NewHub()
	stop := make(chan struct{})
	go hub.Run(stop)
	defer close(stop)

	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		user := r.URL.Query().Get("user")
		client := &Client{
			hub:    hub,
			claims: &contract.ChatClaims{Username: user, ActorName: user},
			conn:   conn,
			userID: user,
			send:   make(chan []byte, 64),
			rooms:  make(map[string]bool),
		}
		hub.register <- client
		go client.writePump()
		client.readPump()
	}))
	defer wsSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(wsSrv.URL, "http")
	alice := dialTestWSClient(t, wsURL, "alice", "alice")
	_ = dialTestWSClient(t, wsURL, "bob", "bob") // десктоп онлайн
	time.Sleep(60 * time.Millisecond)

	_ = alice.WriteJSON(HubMessage{Type: "webrtc.signal", ChatID: "room-1", TargetID: "bob",
		Payload: map[string]any{"type": "offer", "call_id": "c-1", "sdp": "x"}})
	_ = alice.WriteJSON(HubMessage{Type: "webrtc.signal", ChatID: "room-1", TargetID: "bob",
		Payload: map[string]any{"type": "candidate", "candidate": "c"}})
	time.Sleep(60 * time.Millisecond)

	phone := dialTestWSClient(t, wsURL, "bob", "bob")
	_ = phone.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	gotOffer, gotCand := false, false
	for i := 0; i < 10 && !(gotOffer && gotCand); i++ {
		var m HubMessage
		if err := phone.ReadJSON(&m); err != nil {
			break
		}
		if m.Type != "webrtc.signal" {
			continue
		}
		switch m.Payload["type"] {
		case "offer":
			gotOffer = true
		case "candidate":
			gotCand = true
		}
	}
	if !gotOffer || !gotCand {
		t.Fatalf("late device must receive buffered offer and candidate, offer=%v cand=%v", gotOffer, gotCand)
	}
}
