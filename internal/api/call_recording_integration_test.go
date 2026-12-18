//go:build integration

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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

	var reject atomic.Bool
	reject.Store(true)
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reject.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer core.Close()
	srv.coreURL = core.URL
	toggle := func(actor, role, body string, want int) uuid.UUID {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/calls/"+call.ID.String()+"/record", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+makeToken(t, issuer, key, actor, actor, role, nil))
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s: got %d want %d %s", role, w.Code, want, w.Body.String())
		}
		var state struct {
			ID     uuid.UUID `json:"recorder_session_id"`
			Active bool      `json:"is_recorded"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &state); err != nil {
			t.Fatal(err)
		}
		if state.Active != (want == 200 && strings.Contains(body, "true")) {
			t.Fatalf("state: %+v", state)
		}
		return state.ID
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
	state := func(actor string, want int, interval uuid.UUID) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/calls/"+call.ID.String()+"/record", nil)
		req.Header.Set("Authorization", "Bearer "+makeToken(t, issuer, key, actor, actor, "chat_user", nil))
		res := httptest.NewRecorder()
		srv.ServeHTTP(res, req)
		var body struct {
			CallID uuid.UUID `json:"call_id"`
			Active bool      `json:"is_recorded"`
			ID     uuid.UUID `json:"recorder_session_id"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil || res.Code != want || body.Active != (interval != uuid.Nil) || body.ID != interval || want == 200 && body.CallID != call.ID {
			t.Fatalf("sync status %d body %s err %v", res.Code, res.Body.String(), err)
		}
	}

	state(callee, 200, uuid.Nil)
	toggle("not-a-party", "chat_admin", `{"record":true}`, http.StatusForbidden)
	toggle(caller, "chat_user", `{"record":true}`, http.StatusForbidden)
	check(call.ID, http.StatusNotFound)
	reject.Store(false)
	first := toggle(caller, "chat_user", `{"record":true}`, http.StatusOK)
	if first == uuid.Nil || first == call.ID || toggle(callee, "chat_user", `{"record":true}`, http.StatusOK) != first {
		t.Fatal("a rejected interval must not be reused, repeated starts must be idempotent")
	}
	check(first, http.StatusOK)
	state(callee, 200, first)
	state("not-a-party", 404, uuid.Nil)
	toggle(callee, "chat_user", `{"record":false}`, http.StatusOK)
	state(caller, 200, uuid.Nil)
	check(first, http.StatusNotFound)
	pending, _, err := st.PrepareCallRecording(t.Context(), call.ID)
	if err != nil {
		t.Fatal(err)
	}
	check(pending, http.StatusNotFound)
	state(callee, 200, uuid.Nil)
	toggle(caller, "chat_user", `{"record":false}`, http.StatusOK)
	if err := st.ConfirmCallRecording(t.Context(), call.ID, pending); err != store.ErrCallEnded {
		t.Fatalf("late success: %v", err)
	}
	second := toggle(callee, "chat_user", `{"record":true}`, http.StatusOK)
	if second == first {
		t.Fatal("a new recording interval must get a new ID")
	}
	check(first, http.StatusNotFound)
	check(second, http.StatusOK)
	state(caller, 200, second)

	closed, ended, err := st.FinishCallSession(t.Context(), call.ID, "ended")
	state(caller, 200, uuid.Nil)
	if err != nil || !closed || ended == nil || *ended != second {
		t.Fatalf("FinishCallSession did not return the active interval: %v %v %v", closed, ended, err)
	}
	check(second, http.StatusNotFound)
}
