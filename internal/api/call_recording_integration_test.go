//go:build integration

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aligorov/ligament-chat/internal/store"
	"github.com/google/uuid"
)

func TestCallRecordingIntervalsAndAdmission(t *testing.T) {
	srv, st, _, key, issuer := setupTestEnvironment(t)
	caller := "caller-" + uuid.NewString()
	callee := "callee-" + uuid.NewString()
	chat, err := st.GetOrCreateDirectChat(t.Context(), caller, callee, caller, callee)
	if err != nil {
		t.Fatal(err)
	}
	call := &store.CallSession{ID: uuid.New(), ChatID: chat.ID, CallerUserID: caller, CalleeUserID: callee, Status: "ringing"}
	if err := st.CreateCallSession(t.Context(), call); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/calls/"+call.ID.String()+"/status", strings.NewReader(`{"status":"active"}`))
	req.Header.Set("Authorization", "Bearer "+makeToken(t, issuer, key, callee, callee, "chat_user", nil))
	res := httptest.NewRecorder()
	srv.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("answering call returned %d: %s", res.Code, res.Body.String())
	}
	active, err := st.GetCallSession(t.Context(), call.ID)
	if err != nil || active.Status != "active" || active.StartedAt == nil {
		t.Fatalf("answered call was not marked active: %v, %v", active, err)
	}

	recording := func(enabled bool) uuid.UUID {
		t.Helper()
		id, err := st.SetCallRecording(t.Context(), call.ID, enabled)
		if err != nil || id == nil {
			t.Fatalf("SetCallRecording(%v): id=%v err=%v", enabled, id, err)
		}
		return *id
	}
	check := func(id uuid.UUID, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/recording-sessions/"+id.String(), nil)
		req.Header.Set("Authorization", "Bearer "+makeToken(t, issuer, key, caller, caller, "chat_user", nil))
		res := httptest.NewRecorder()
		srv.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("recording lookup returned %d, want %d: %s", res.Code, want, res.Body.String())
		}
	}

	first := recording(true)
	if first != call.ID || recording(true) != first {
		t.Fatal("initial or repeated start changed the recording ID")
	}
	check(first, http.StatusOK)
	if recording(false) != first {
		t.Fatal("stop did not return the previous recording ID")
	}
	check(first, http.StatusNotFound)
	second := recording(true)
	if second == first {
		t.Fatal("a new recording interval must get a new ID")
	}
	check(first, http.StatusNotFound)
	check(second, http.StatusOK)

	closed, ended, err := st.FinishCallSession(t.Context(), call.ID, "ended")
	if err != nil || !closed || ended == nil || *ended != second {
		t.Fatalf("FinishCallSession did not return the active interval: %v %v %v", closed, ended, err)
	}
	check(second, http.StatusNotFound)
}
