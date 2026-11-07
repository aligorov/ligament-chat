package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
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
