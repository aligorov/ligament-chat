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

type startCallReq struct {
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
		if err := s.st.UpdateCallStatus(r.Context(), callID, req.Status); err != nil {
			if errors.Is(err, store.ErrCallEnded) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "call_already_ended"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_update_call"})
			return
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

	if req.Record {
		recID, active, err := s.st.PrepareCallRecording(r.Context(), callID)
		if errors.Is(err, store.ErrCallEnded) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "call_not_active"})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_update_recording_state"})
			return
		}
		if active {
			writeJSON(w, http.StatusOK, map[string]any{"is_recorded": true, "recorder_session_id": recID})
			return
		}
		callerDisplay := call.CallerUserID
		targetDisplay := call.CalleeUserID
		if claims != nil && claims.ActorName != "" {
			if userID == call.CallerUserID {
				callerDisplay = claims.ActorName
			} else if userID == call.CalleeUserID {
				targetDisplay = claims.ActorName
			}
		}

		notifyCtx, notifyCancel := context.WithTimeout(r.Context(), 6*time.Second)
		status := s.notifyCoreCallStarted(notifyCtx, callID, recID, call.CallerUserID, callerDisplay, call.CalleeUserID, targetDisplay, call.ChatID.String(), req.IsVideo)
		notifyCancel()
		if status != http.StatusOK {
			if status != http.StatusForbidden && status != http.StatusConflict && status != http.StatusGone {
				status = http.StatusBadGateway
			}
			writeJSON(w, status, map[string]string{"error": "recording_start_failed"})
			return
		}
		if err := s.st.ConfirmCallRecording(r.Context(), callID, recID); err != nil {
			// An in-flight stop/end wins. Close only our own interval at Recorder.
			closeCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			defer cancel()
			notifyCoreCallEnded(closeCtx, s.st, s.coreURL, callID, recID, "start_cancelled")
			writeJSON(w, http.StatusConflict, map[string]string{"error": "recording_cancelled"})
			return
		}

		if s.hub != nil {
			recMsg := HubMessage{
				Type:   "call.recording",
				ChatID: call.ChatID.String(),
				Payload: map[string]any{
					"call_id":             callID.String(),
					"is_recorded":         true,
					"recorder_session_id": recID.String(),
				},
			}
			s.hub.SendDirect(call.CallerUserID, recMsg)
			if call.CalleeUserID != call.CallerUserID {
				s.hub.SendDirect(call.CalleeUserID, recMsg)
			}
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"is_recorded":         true,
			"recorder_session_id": recID,
		})
		return
	}

	recID, err := s.st.StopCallRecording(r.Context(), callID)
	if errors.Is(err, store.ErrCallEnded) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "call_not_active"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_update_recording_state"})
		return
	}
	if recID != nil {
		go func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			notifyCoreCallEnded(bgCtx, s.st, s.coreURL, callID, *recID, "user_stopped")
		}()
	}

	if s.hub != nil {
		recMsg := HubMessage{
			Type:   "call.recording",
			ChatID: call.ChatID.String(),
			Payload: map[string]any{
				"call_id":             callID.String(),
				"is_recorded":         false,
				"recorder_session_id": recID,
			},
		}
		s.hub.SendDirect(call.CallerUserID, recMsg)
		if call.CalleeUserID != call.CallerUserID {
			s.hub.SendDirect(call.CalleeUserID, recMsg)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"is_recorded": false,
	})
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
			call = &store.CallSession{CallerUserID: active.CallerID, CalleeUserID: active.CalleeID}
		}
	}
	if call == nil || user == "" || user != call.CallerUserID && user != call.CalleeUserID {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "call_not_found"})
		return
	}
	var interval *uuid.UUID
	if call.Status == "active" && call.IsRecorded {
		interval = call.RecorderSessionID
	}
	writeJSON(w, http.StatusOK, struct {
		CallID   uuid.UUID  `json:"call_id"`
		Recorded bool       `json:"is_recorded"`
		Interval *uuid.UUID `json:"recorder_session_id,omitempty"`
	}{id, interval != nil, interval})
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
	}{call.CallerUserID, call.CalleeUserID})
}

func (s *Server) notifyCoreCallStarted(ctx context.Context, callID, recordingID uuid.UUID, callerUsername, callerDisplay, targetUsername, targetDisplay, chatID string, isVideo bool) int {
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if st != nil {
		if secret := st.GetPrimaryWebhookSecret(ctx); secret != "" {
			req.Header.Set("X-Ligament-Webhook-Secret", secret)
		}
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err == nil && resp != nil {
		_ = resp.Body.Close()
	}
}

// loadCallSession возвращает сессию звонка из БД. P2P-звонки идут через WS-сигналинг
// (webrtc.signal) и живут в памяти хаба — такие фиксируются в БД при первом обращении.
func (s *Server) loadCallSession(ctx context.Context, callID uuid.UUID) (*store.CallSession, error) {
	call, err := s.st.GetCallSession(ctx, callID)
	if err == nil || s.hub == nil {
		return call, err
	}
	ac, ok := s.hub.ActiveCallByID(callID.String())
	if !ok {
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
	}
	if cErr := s.st.CreateCallSession(ctx, created); cErr != nil {
		// Второй участник мог создать сессию параллельно
		return s.st.GetCallSession(ctx, callID)
	}
	return created, nil
}
