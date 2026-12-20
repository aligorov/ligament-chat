//go:build integration

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

	var reject atomic.Bool
	reject.Store(true)
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/call-policy") {
			writeJSON(w, 200, callPolicy{Mode: "manual", Caller: true, Callee: true})
			return
		}
		if reject.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer core.Close()
	srv.coreURL = core.URL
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
	admitted, err := st.GetActiveCallRecording(t.Context(), first, callee)
	if err != nil || admitted.RecordingActor != caller {
		t.Fatalf("manual starter lost on replay: %+v %v", admitted, err)
	}
	for _, rule := range []struct {
		policy callPolicy
		want   bool
	}{
		{callPolicy{Mode: "manual", Caller: true}, true},
		{callPolicy{Mode: "manual", Caller: true, Callee: true}, true},
		{callPolicy{Mode: "manual", Callee: true}, false},
		{callPolicy{Mode: "auto"}, true},
		{callPolicy{Mode: "excluded"}, false},
		{callPolicy{}, false},
	} {
		if rule.policy.permitsInterval(admitted) != rule.want {
			t.Fatalf("unexpected grant for %+v", rule.policy)
		}
	}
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
	if err := st.ConfirmCallRecording(t.Context(), call.ID, pending, caller, false); err != store.ErrCallEnded {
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

func TestAutomaticCallRules(t *testing.T) {
	for _, rest := range []bool{false, true} {
		t.Run(map[bool]string{false: "WebSocket", true: "HTTP"}[rest], func(t *testing.T) {
			srv, st, _, key, issuer := setupTestEnvironment(t)
			srv.hub.SetStore(st)
			caller, callee := "a-"+uuid.NewString(), "b-"+uuid.NewString()
			chat, err := st.GetOrCreateDirectChat(t.Context(), caller, callee, caller, callee)
			if err != nil {
				t.Fatal(err)
			}
			call := &store.CallSession{ID: uuid.New(), ChatID: chat.ID, CallerUserID: caller, CalleeUserID: callee, IsVideo: true, Status: "ringing"}
			var policy atomic.Value
			policy.Store(callPolicy{Mode: "auto"})
			var starts, stops atomic.Int32
			core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/call-policy"):
					writeJSON(w, 200, policy.Load())
				case strings.HasSuffix(r.URL.Path, "/call-started"):
					var input struct {
						Auto  bool      `json:"automatic"`
						User  string    `json:"requested_by"`
						ID    uuid.UUID `json:"recorder_session_id"`
						Video bool      `json:"is_video"`
					}
					if json.NewDecoder(r.Body).Decode(&input) != nil || !input.Auto || input.User != "" || input.ID == uuid.Nil || !input.Video {
						t.Errorf("bad automatic request %+v", input)
					}
					starts.Add(1)
					writeJSON(w, 200, map[string]string{"status": "ok"})
				case strings.HasSuffix(r.URL.Path, "/call-ended"):
					stops.Add(1)
					writeJSON(w, 200, map[string]string{"status": "ok"})
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			}))
			defer core.Close()
			srv.coreURL = core.URL
			srv.hub.setCoreURL(core.URL)
			request := func(actor, path, body string, want int) map[string]any {
				t.Helper()
				method := http.MethodPost
				if body == "" {
					method = http.MethodGet
				}
				req := httptest.NewRequest(method, "/api/v1/calls/"+call.ID.String()+path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+makeToken(t, issuer, key, actor, actor, "chat_user", nil))
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, req)
				var response map[string]any
				if w.Code != want || json.Unmarshal(w.Body.Bytes(), &response) != nil {
					t.Fatalf("%d want %d %s", w.Code, want, w.Body.String())
				}
				return response
			}
			if rest {
				if err := st.CreateCallSession(t.Context(), call); err != nil {
					t.Fatal(err)
				}
				request(caller, "/status", `{"status":"active"}`, 403)
				request(callee, "/status", `{"status":"active"}`, 200)
			} else {
				srv.hub.StartActiveCall(caller, caller, callee, chat.ID.String(), 0, true, call.ID.String())
				srv.hub.MarkActiveCallConnected(callee, caller, uuid.NewString())
				if c, _ := srv.hub.ActiveCallByID(call.ID.String()); c.Connected {
					t.Fatal("wrong answer matched")
				}
				before := request(caller, "/record", "", 200)
				if before["is_recorded"] != false || starts.Load() != 0 {
					t.Fatal("recording before answer")
				}
				srv.hub.MarkActiveCallConnected(callee, caller, call.ID.String())
				srv.hub.MarkActiveCallConnected(callee, caller, call.ID.String())
			}
			wait := func(fn func() bool) {
				t.Helper()
				end := time.Now().Add(9 * time.Second)
				for time.Now().Before(end) {
					if fn() {
						return
					}
					time.Sleep(35 * time.Millisecond)
				}
				t.Fatalf("timed out: starts=%d stops=%d", starts.Load(), stops.Load())
			}
			wait(func() bool { c, e := st.GetCallSession(t.Context(), call.ID); return e == nil && c.IsRecorded })
			current, err := st.GetCallSession(t.Context(), call.ID)
			if err != nil || !current.IsVideo || current.RecordingActor != "" || current.RecorderSessionID == nil {
				t.Fatalf("automatic video context not persisted: %+v, %v", current, err)
			}
			active, err := st.GetActiveCallRecording(t.Context(), *current.RecorderSessionID, callee)
			if err != nil || !active.IsVideo || active.RecordingActor != "" {
				t.Fatalf("missing admission details: %+v %v", active, err)
			}
			for _, person := range []string{caller, callee} {
				state := request(person, "/record", "", 200)
				if state["mandatory"] != true || state["can_record"] != false || state["is_recorded"] != true {
					t.Fatal(state)
				}
				request(person, "/record", `{"record":false}`, 403)
			}
			if starts.Load() != 1 {
				t.Fatal("duplicate interval")
			}
			if !rest {
				policy.Store(callPolicy{Mode: "excluded"})
				wait(func() bool { return stops.Load() == 1 })
				state := request(caller, "/record", "", 200)
				if state["can_record"] != false || state["is_recorded"] != false {
					t.Fatal(state)
				}
				request(callee, "/record", `{"record":true}`, 403)
				policy.Store(callPolicy{Mode: "auto"})
				wait(func() bool {
					c, e := st.GetCallSession(t.Context(), call.ID)
					return e == nil && c.IsRecorded && c.RecorderSessionID != nil && *c.RecorderSessionID != call.ID
				})
			}
			request(caller, "/status", `{"status":"ended"}`, 200)
			wait(func() bool { return stops.Load() == starts.Load() })
		})
	}
}
