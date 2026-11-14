package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/aligorov/ligament-chat/internal/store"
	"github.com/google/uuid"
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

	if err := s.st.UpdateCallSession(r.Context(), callID, req.Status, call.IsRecorded, call.RecorderSessionID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_update_call"})
		return
	}

	isEnding := req.Status == "ended" || req.Status == "rejected" || req.Status == "missed"
	wasAlreadyEnded := call.Status == "ended" || call.Status == "rejected" || call.Status == "missed"
	if isEnding && !wasAlreadyEnded {
		if (req.Status == "missed" || req.Status == "rejected") && s.hub != nil {
			go s.hub.notifyCoreCallDismiss(call.CalleeUserID, call.CallerUserID, call.ChatID.String(), req.Status)
			go func() {
				bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				s.hub.RecordMissedCall(bgCtx, callID.String(), call.CallerUserID, "", call.CalleeUserID, call.ChatID.String(), 0, false, req.Status)
			}()
		}
		if call.IsRecorded {
			go func() {
				bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				s.notifyCoreCallEnded(bgCtx, callID, req.Status)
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

	isAdmin := claims != nil && (claims.Role == "admin" || claims.Role == "superadmin" || claims.Role == "chat_admin")
	if !isAdmin && call.CallerUserID != userID && call.CalleeUserID != userID {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access_denied_to_call"})
		return
	}

	var req toggleRecordingReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}

	if call.Status == "ended" || call.Status == "rejected" || call.Status == "missed" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "call_already_ended"})
		return
	}

	status := call.Status
	if status == "" {
		status = "active"
	}

	if req.Record {
		recID := callID
		if err := s.st.UpdateCallSession(r.Context(), callID, status, true, &recID); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_update_recording_state"})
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

		notifyCtx, notifyCancel := context.WithTimeout(r.Context(), 3*time.Second)
		s.notifyCoreCallStarted(notifyCtx, callID, call.CallerUserID, callerDisplay, call.CalleeUserID, targetDisplay, call.ChatID.String(), req.IsVideo)
		notifyCancel()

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

	// req.Record == false
	if err := s.st.UpdateCallSession(r.Context(), callID, status, false, nil); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_update_recording_state"})
		return
	}

	if call.IsRecorded {
		go func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			s.notifyCoreCallEnded(bgCtx, callID, "user_stopped")
		}()
	}

	if s.hub != nil {
		recMsg := HubMessage{
			Type:   "call.recording",
			ChatID: call.ChatID.String(),
			Payload: map[string]any{
				"call_id":     callID.String(),
				"is_recorded": false,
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

func (s *Server) notifyCoreCallStarted(ctx context.Context, callID uuid.UUID, callerUsername, callerDisplay, targetUsername, targetDisplay, chatID string, isVideo bool) {
	if s.coreURL == "" {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"call_id":         callID.String(),
		"caller_username": callerUsername,
		"caller_display":  callerDisplay,
		"target_username": targetUsername,
		"target_display":  targetDisplay,
		"chat_id":         chatID,
		"is_video":        isVideo,
	})
	if err != nil {
		return
	}
	endpoint := strings.TrimRight(s.coreURL, "/") + "/apps/chat/api/v1/internal/call-started"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err == nil && resp != nil {
		_ = resp.Body.Close()
	}
}

func (s *Server) notifyCoreCallEnded(ctx context.Context, callID uuid.UUID, reason string) {
	if s.coreURL == "" {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"call_id": callID.String(),
		"reason":  reason,
	})
	if err != nil {
		return
	}
	endpoint := strings.TrimRight(s.coreURL, "/") + "/apps/chat/api/v1/internal/call-ended"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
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
