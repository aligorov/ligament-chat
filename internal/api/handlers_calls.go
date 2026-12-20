package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/aligorov/ligament-chat/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type startCallReq struct {
	IsVideo      bool      `json:"is_video"`
	ChatID       uuid.UUID `json:"chat_id"`
	CalleeUserID string    `json:"callee_user_id"`
}

// handleStartCall — POST /api/v1/calls/start
func (s *Server) handleStartCall(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)
	var req startCallReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}

	if req.CalleeUserID == "" || req.ChatID == uuid.Nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing_required_fields"})
		return
	}

	callerName := claims.ActorName
	if callerName == "" {
		callerName = userID
	}

	call := &store.CallSession{
		ID:           uuid.New(),
		ChatID:       req.ChatID,
		CallerUserID: userID,
		CalleeUserID: req.CalleeUserID,
		Status:       "ringing",
		IsVideo:      req.IsVideo,
	}

	if err := s.st.CreateCallSession(r.Context(), call); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_create_call"})
		return
	}

	// Отправляем прямой вызов собеседнику через WebSocket
	s.hub.SendDirect(req.CalleeUserID, HubMessage{
		Type:     "call.invite",
		ChatID:   req.ChatID.String(),
		TargetID: req.CalleeUserID,
		Payload: map[string]any{
			"call_id":        call.ID.String(),
			"caller_user_id": userID,
			"caller_name":    callerName,
			"is_video":       req.IsVideo,
		},
	})

	writeJSON(w, http.StatusCreated, call)
}

type updateCallStatusReq struct {
	Status string `json:"status"` // active, ended, rejected, missed
}

// handleCallStatus — POST /api/v1/calls/{id}/status
func (s *Server) handleCallStatus(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)

	callIDStr := r.PathValue("id")
	callID, err := uuid.Parse(callIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_call_id"})
		return
	}

	call, err := s.loadCallSession(r.Context(), callID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "call_not_found"})
		return
	}

	isAdmin := claims != nil && (claims.Role == "admin" || claims.Role == "superadmin" || claims.Role == "chat_admin")
	if !isAdmin && call.CallerUserID != userID && call.CalleeUserID != userID {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access_denied_to_call"})
		return
	}

	var req updateCallStatusReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}

	isEnding := req.Status == "ended" || req.Status == "rejected" || req.Status == "missed"
	if !isEnding {
		if req.Status != "active" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_status"})
			return
		}
		if call.Status != "active" && userID != call.CalleeUserID {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "callee_required"})
			return
		}
		if err := s.st.UpdateCallStatus(r.Context(), callID, req.Status); err != nil {
			if errors.Is(err, store.ErrCallEnded) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "call_already_ended"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_update_call"})
			return
		}
		if s.hub != nil && call.Status != "active" {
			if _, ok := s.hub.ActiveCallByID(callIDStr); ok {
				s.hub.MarkActiveCallConnected(call.CalleeUserID, call.CallerUserID, callIDStr)
			} else {
				go s.watchRecording(ActiveCall{CallID: callIDStr, CallerID: call.CallerUserID, CalleeID: call.CalleeUserID, ChatID: call.ChatID.String(), Connected: true, IsVideo: call.IsVideo}, false)
			}
		}
	} else {
		changed, recordingID, err := s.st.FinishCallSession(r.Context(), callID, req.Status)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_update_call"})
			return
		}
		if !changed {
			writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
		if (req.Status == "missed" || req.Status == "rejected") && s.hub != nil {
			go s.hub.notifyCoreCallDismiss(call.CalleeUserID, call.CallerUserID, call.ChatID.String(), req.Status)
			go func() {
				bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				s.hub.RecordMissedCall(bgCtx, callID.String(), call.CallerUserID, "", call.CalleeUserID, call.ChatID.String(), 0, false, req.Status)
			}()
		}
		if recordingID != nil {
			go func() {
				bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				notifyCoreCallEnded(bgCtx, s.st, s.coreURL, callID, *recordingID, req.Status)
			}()
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type toggleRecordingReq struct {
	Record  bool `json:"record"`
	IsVideo bool `json:"is_video,omitempty"`
}

// handleToggleRecording — POST /api/v1/calls/{id}/record
// Переключение записи звонка через Core / ligament-recoder
func (s *Server) handleToggleRecording(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)

	callIDStr := r.PathValue("id")
	callID, err := uuid.Parse(callIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_call_id"})
		return
	}

	call, err := s.loadCallSession(r.Context(), callID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "call_not_found"})
		return
	}

	if call.CallerUserID != userID && call.CalleeUserID != userID {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access_denied_to_call"})
		return
	}

	var req toggleRecordingReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}

	if call.Status == "ended" || call.Status == "rejected" || call.Status == "missed" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "call_already_ended"})
		return
	}

	policy := s.callPolicy(r.Context(), call)
	if !policy.canToggle(call, userID) {
		code := "recording_disabled"
		if policy.Mode == "auto" {
			code = "recording_mandatory"
		}
		if policy.Mode == "" {
			writeJSON(w, 503, map[string]string{"error": "policy_unavailable"})
			return
		}
		writeJSON(w, 403, map[string]string{"error": code})
		return
	}
	if req.Record {
		video := req.IsVideo || call.IsVideo
		if s.hub != nil {
			if active, ok := s.hub.ActiveCallByID(callID.String()); ok {
				video = active.IsVideo || video
			}
		}
		recID, status := s.startInterval(r.Context(), call, userID, video, policy)
		if status != 200 {
			writeJSON(w, status, map[string]string{"error": "recording_start_failed"})
			return
		}
		writeJSON(w, 200, map[string]any{"is_recorded": true, "recorder_session_id": recID, "can_record": true})
		return
	}
	if err := s.stopInterval(r.Context(), call, policy, "user_stopped"); err != nil {
		writeJSON(w, 409, map[string]string{"error": "call_not_active"})
		return
	}
	writeJSON(w, 200, map[string]bool{"is_recorded": false, "can_record": true})
}

// handleRecordingState reconciles a missed notification after a reconnect.
// Reading a P2P call must not create a session or reserve a recording interval.
func (s *Server) handleRecordingState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil || id == uuid.Nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_call_id"})
		return
	}
	claims, _ := claimsFromContext(r.Context())
	user := getUserID(claims)
	call, err := s.st.GetCallSession(r.Context(), id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "recording_lookup_failed"})
		return
	}
	if call == nil && s.hub != nil {
		if active, ok := s.hub.ActiveCallByID(id.String()); ok {
			call = &store.CallSession{CallerUserID: active.CallerID, CalleeUserID: active.CalleeID, Status: "ringing"}
			if active.Connected {
				call.Status = "active"
			}
		}
	}
	if call == nil || user == "" || user != call.CallerUserID && user != call.CalleeUserID {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "call_not_found"})
		return
	}
	var policy callPolicy
	if call.Status == "active" {
		policy = s.callPolicy(r.Context(), call)
	}
	var interval *uuid.UUID
	if call.Status == "active" && call.IsRecorded && policy.permitsInterval(call) {
		interval = call.RecorderSessionID
	}
	writeJSON(w, http.StatusOK, struct {
		CallID      uuid.UUID  `json:"call_id"`
		Recorded    bool       `json:"is_recorded"`
		Interval    *uuid.UUID `json:"recorder_session_id,omitempty"`
		CanRecord   bool       `json:"can_record"`
		Mandatory   bool       `json:"mandatory"`
		Unavailable bool       `json:"policy_unavailable,omitempty"`
	}{id, interval != nil, interval, policy.canToggle(call, user), policy.Mode == "auto", policy.Mode == ""})
}

// handleGetCallRecording confirms that a participant can stream to the current interval.
func (s *Server) handleGetCallRecording(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil || id == uuid.Nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_recording_id"})
		return
	}
	claims, _ := claimsFromContext(r.Context())
	call, err := s.st.GetActiveCallRecording(r.Context(), id, getUserID(claims))
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "recording_unavailable"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "recording_lookup_failed"})
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Caller string `json:"caller_username"`
		Callee string `json:"target_username"`
		Video  bool   `json:"is_video"`
		Actor  string `json:"requested_by"`
	}{call.CallerUserID, call.CalleeUserID, call.IsVideo, call.RecordingActor})
}

func (s *Server) notifyCoreCallStarted(ctx context.Context, callID, recordingID uuid.UUID, callerUsername, callerDisplay, targetUsername, targetDisplay, chatID string, isVideo bool, actor string) int {
	if s.coreURL == "" {
		return http.StatusBadGateway
	}
	payload, err := json.Marshal(map[string]any{
		"call_id":             callID.String(),
		"recorder_session_id": recordingID.String(),
		"caller_username":     callerUsername,
		"caller_display":      callerDisplay,
		"target_username":     targetUsername,
		"target_display":      targetDisplay,
		"chat_id":             chatID,
		"is_video":            isVideo,
		"requested_by":        actor,
		"automatic":           actor == "",
	})
	if err != nil {
		return http.StatusBadGateway
	}
	endpoint := strings.TrimRight(s.coreURL, "/") + "/apps/chat/api/v1/internal/call-started"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return http.StatusBadGateway
	}
	req.Header.Set("Content-Type", "application/json")
	if s.st != nil {
		if secret := s.st.GetPrimaryWebhookSecret(ctx); secret != "" {
			req.Header.Set("X-Ligament-Webhook-Secret", secret)
		}
	}
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return http.StatusBadGateway
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode
	}
	var result struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&result); err != nil || result.Status != "ok" {
		return http.StatusBadGateway
	}
	return http.StatusOK
}

func notifyCoreCallEnded(ctx context.Context, st *store.Store, coreURL string, callID, recordingID uuid.UUID, reason string) {
	if coreURL == "" {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"call_id":             callID.String(),
		"recorder_session_id": recordingID.String(),
		"reason":              reason,
	})
	if err != nil {
		return
	}
	endpoint := strings.TrimRight(coreURL, "/") + "/apps/chat/api/v1/internal/call-ended"
	secret := ""
	if st != nil {
		secret = st.GetPrimaryWebhookSecret(ctx)
	}
	client := &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, delay := range []time.Duration{0, 150 * time.Millisecond, 500 * time.Millisecond} {
		select {
		case <-ctx.Done():
			slog.Warn("call end acknowledgement timed out", "interval", recordingID)
			return
		case <-time.After(delay):
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			break
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ligament-Webhook-Secret", secret)
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		var ack struct {
			Status string `json:"status"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&ack)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && err == nil && ack.Status == "ok" {
			return
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			break
		}
	}
	slog.Warn("unconfirmed call end", "interval", recordingID)
}

// loadCallSession возвращает сессию звонка из БД. P2P-звонки идут через WS-сигналинг
// (webrtc.signal) и живут в памяти хаба — такие фиксируются в БД при первом обращении.
func (s *Server) loadCallSession(ctx context.Context, callID uuid.UUID) (*store.CallSession, error) {
	call, err := s.st.GetCallSession(ctx, callID)
	if err == nil || s.hub == nil || !errors.Is(err, pgx.ErrNoRows) {
		return call, err
	}
	ac, ok := s.hub.ActiveCallByID(callID.String())
	if !ok || !ac.Connected {
		return nil, err
	}
	chatUUID, _ := uuid.Parse(ac.ChatID)
	if chatUUID == uuid.Nil && ac.CallerID != "" && ac.CalleeID != "" && s.st != nil {
		if directChat, dcErr := s.st.GetOrCreateDirectChat(ctx, ac.CallerID, ac.CalleeID, ac.CallerName, ""); dcErr == nil && directChat != nil {
			chatUUID = directChat.ID
		}
	}
	created := &store.CallSession{
		ID:           callID,
		ChatID:       chatUUID,
		CallerUserID: ac.CallerID,
		CalleeUserID: ac.CalleeID,
		Status:       "active",
		IsVideo:      ac.IsVideo,
	}
	if cErr := s.st.CreateCallSession(ctx, created); cErr != nil {
		// Второй участник мог создать сессию параллельно
		return s.st.GetCallSession(ctx, callID)
	}
	return created, nil
}
