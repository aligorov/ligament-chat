package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aligorov/ligament-chat/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type callPolicy struct {
	Mode   string `json:"mode"`
	Caller bool   `json:"caller_manual"`
	Callee bool   `json:"callee_manual"`
}

func (p callPolicy) canToggle(c *store.CallSession, actor string) bool {
	return p.Mode == "manual" && (actor == c.CallerUserID && p.Caller || actor == c.CalleeUserID && p.Callee)
}

func (p callPolicy) permitsInterval(c *store.CallSession) bool {
	return p.Mode == "auto" || p.canToggle(c, c.RecordingActor)
}

func (s *Server) callPolicy(ctx context.Context, c *store.CallSession) callPolicy {
	if s.coreURL == "" || s.st == nil {
		return callPolicy{}
	}
	payload, _ := json.Marshal(struct {
		Caller string `json:"caller_username"`
		Callee string `json:"target_username"`
	}{c.CallerUserID, c.CalleeUserID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.coreURL, "/")+"/apps/chat/api/v1/internal/call-policy", bytes.NewReader(payload))
	if err != nil {
		return callPolicy{}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Ligament-Webhook-Secret", s.st.GetPrimaryWebhookSecret(ctx))
	client := &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return callPolicy{}
	}
	defer resp.Body.Close()
	if resp.StatusCode == 403 {
		return callPolicy{Mode: "excluded"}
	}
	var p callPolicy
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&p) != nil {
		return callPolicy{}
	}
	switch p.Mode {
	case "manual", "auto", "off", "excluded":
		return p
	default:
		return callPolicy{}
	}
}

func (s *Server) broadcastRecording(call *store.CallSession, p callPolicy, enabled bool, id *uuid.UUID, failed bool) {
	if s.hub == nil {
		return
	}
	for _, user := range []string{call.CallerUserID, call.CalleeUserID} {
		s.hub.SendDirect(user, HubMessage{Type: "call.recording", ChatID: call.ChatID.String(), Payload: map[string]any{
			"call_id": call.ID.String(), "is_recorded": enabled, "recorder_session_id": id,
			"can_record": p.canToggle(call, user), "mandatory": p.Mode == "auto", "recording_failed": failed,
		}})
	}
}

// A single server-owned interval for both sides. A browser never selects
// the actor or requests the automatic path.
func (s *Server) startInterval(ctx context.Context, call *store.CallSession, actor string, video bool, p callPolicy) (uuid.UUID, int) {
	recID, running, err := s.st.PrepareCallRecording(ctx, call.ID)
	if err != nil {
		return uuid.Nil, 409
	}
	if running {
		return recID, 200
	}
	status := s.notifyCoreCallStarted(ctx, call.ID, recID, call.CallerUserID, call.CallerUserID, call.CalleeUserID, call.CalleeUserID, call.ChatID.String(), video, actor)
	if status != http.StatusOK {
		if status != 403 && status != 409 && status != 410 {
			status = 502
		}
		return uuid.Nil, status
	}
	if err := s.st.ConfirmCallRecording(ctx, call.ID, recID, actor, video); err != nil {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		notifyCoreCallEnded(closeCtx, s.st, s.coreURL, call.ID, recID, "start_cancelled")
		return uuid.Nil, 409
	}
	s.broadcastRecording(call, p, true, &recID, false)
	return recID, 200
}

func (s *Server) stopInterval(ctx context.Context, call *store.CallSession, p callPolicy, reason string) error {
	id, err := s.st.StopCallRecording(ctx, call.ID)
	if err != nil {
		return err
	}
	s.broadcastRecording(call, p, false, id, false)
	if id != nil {
		go func() {
			end, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			notifyCoreCallEnded(end, s.st, s.coreURL, call.ID, *id, reason)
		}()
	}
	return nil
}

// An answered signal, never a ringing invitation or a GET, arms automatic
// recording. Re-evaluate while connected so revocations also stop open peers.
func (s *Server) watchRecording(ac ActiveCall, websocket bool) {
	id, err := uuid.Parse(ac.CallID)
	if err != nil || id == uuid.Nil || s.hub == nil || s.st == nil || s.coreURL == "" {
		return
	}
	if _, exists := s.recordingWatches.LoadOrStore(id, true); exists {
		return
	}
	defer s.recordingWatches.Delete(id)
	active := func() bool {
		if !websocket {
			return true
		}
		live, ok := s.hub.ActiveCallByID(ac.CallID)
		return ok && live.Connected && live.CallerID == ac.CallerID && live.CalleeID == ac.CalleeID
	}
	var previous callPolicy
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	lifetime, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
	defer cancel()
	for {
		if !active() {
			s.hub.finishStoredCall(ac.CallID)
			return
		}
		ctx, done := context.WithTimeout(lifetime, 12*time.Second)
		call, err := s.st.GetCallSession(ctx, id)
		transient := websocket && errors.Is(err, pgx.ErrNoRows)
		if transient {
			// Manual-only calls do not need a stored row until someone presses Record.
			call = &store.CallSession{ID: id, CallerUserID: ac.CallerID, CalleeUserID: ac.CalleeID, Status: "active"}
			call.ChatID, _ = uuid.Parse(ac.ChatID)
		} else if err != nil {
			done()
			if errors.Is(err, pgx.ErrNoRows) {
				return
			}
			select {
			case <-tick.C:
				continue
			case <-lifetime.Done():
				return
			case <-s.hub.done:
				return
			}
		}
		if call.CallerUserID != ac.CallerID || call.CalleeUserID != ac.CalleeID {
			done()
			return
		}
		if call.Status == "ringing" && s.st.UpdateCallStatus(ctx, id, "active") == nil {
			call.Status = "active"
		}
		if call.Status != "active" {
			done()
			return
		}
		p := s.callPolicy(ctx, call)
		if !active() {
			done()
			s.hub.finishStoredCall(ac.CallID)
			return
		}
		switch {
		case p.Mode == "auto" && !call.IsRecorded:
			if transient {
				call, err = s.loadCallSession(ctx, id)
			}
			if err == nil && call.CallerUserID == ac.CallerID && call.CalleeUserID == ac.CalleeID {
				if _, status := s.startInterval(ctx, call, "", ac.IsVideo || call.IsVideo, p); status != 200 {
					s.broadcastRecording(call, p, false, nil, true)
				}
			}
		case call.IsRecorded && !p.permitsInterval(call):
			// If the initiating grant is revoked, require a fresh manual action.
			if err := s.stopInterval(ctx, call, p, "policy_changed"); err != nil {
				s.broadcastRecording(call, p, false, call.RecorderSessionID, true)
			}
		case p != previous:
			current, err := s.st.GetCallSession(ctx, id)
			if err == nil && current.Status == "active" {
				s.broadcastRecording(current, p, current.IsRecorded, current.RecorderSessionID, false)
			} else if transient && errors.Is(err, pgx.ErrNoRows) {
				s.broadcastRecording(call, p, false, nil, false)
			}
		}
		previous = p
		done()
		select {
		case <-tick.C:
		case <-lifetime.Done():
			s.hub.finishStoredCall(ac.CallID)
			return
		case <-s.hub.done:
			return
		}
	}
}
