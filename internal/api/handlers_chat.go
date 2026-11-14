package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aligorov/ligament-chat/internal/contract"
	"github.com/aligorov/ligament-chat/internal/store"
	"github.com/google/uuid"
)

func getUserID(claims *contract.ChatClaims) string {
	if claims == nil {
		return ""
	}
	if claims.Username != "" {
		return claims.Username
	}
	return claims.Subject
}

// handleListChats — GET /api/v1/chats
func (s *Server) handleListChats(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)
	chats, err := s.st.ListUserChats(r.Context(), userID, claims.ADGroups, claims.Department, claims.Role)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_list_chats"})
		return
	}
	if chats == nil {
		chats = []store.Chat{}
	}
	writeJSON(w, http.StatusOK, chats)
}

type createChatReq struct {
	Kind           string                  `json:"kind"` // direct, group, channel, forum
	Title          string                  `json:"title"`
	Description    string                  `json:"description"`
	AvatarURL      string                  `json:"avatar_url"`
	IsForum        bool                    `json:"is_forum"`
	TargetUser     string                  `json:"target_user"`
	TargetName     string                  `json:"target_name"`
	Members        []string                `json:"members"`
	InitialMembers []string                `json:"initial_members"`
	AccessRules    []store.GroupAccessRule `json:"access_rules"`
}

// handleCreateChat — POST /api/v1/chats
func (s *Server) handleCreateChat(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)

	var req createChatReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}

	req.Title = strings.TrimSpace(req.Title)
	if req.Kind == "" {
		req.Kind = store.ChatKindGroup
	}

	// 1. Создание или открытие существующего личного диалога 1-на-1
	if req.Kind == store.ChatKindDirect {
		target := strings.TrimSpace(req.TargetUser)
		if target == "" && len(req.InitialMembers) > 0 {
			target = strings.TrimSpace(req.InitialMembers[0])
		}
		if target == "" && len(req.Members) > 0 {
			target = strings.TrimSpace(req.Members[0])
		}
		if target == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "target_user_required"})
			return
		}

		targetName := strings.TrimSpace(req.TargetName)
		if targetName == "" {
			targetName = req.Title
		}
		if targetName == "" {
			targetName = target
		}

		actorName := claims.ActorName
		if actorName == "" {
			actorName = userID
		}

		chat, err := s.st.GetOrCreateDirectChat(r.Context(), userID, target, actorName, targetName)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_create_direct_chat"})
			return
		}

		// Трансляция события создания диалога в WebSocket-комнаты обоих участников
		createdMsg := HubMessage{
			Type:    "chat.created",
			ChatID:  chat.ID.String(),
			Payload: map[string]any{"chat": chat},
		}
		s.hub.SendDirect(userID, createdMsg)
		s.hub.SendDirect(target, createdMsg)
		s.hub.BroadcastToRoom("user:"+userID, createdMsg)
		s.hub.BroadcastToRoom("user:"+target, createdMsg)

		writeJSON(w, http.StatusOK, chat)
		return
	}

	// 2. Создание группы, канала или форума
	if req.Title == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty_chat_title"})
		return
	}

	membersMap := make(map[string]struct{})
	for _, m := range req.InitialMembers {
		if tr := strings.TrimSpace(m); tr != "" {
			membersMap[tr] = struct{}{}
		}
	}
	for _, m := range req.Members {
		if tr := strings.TrimSpace(m); tr != "" {
			membersMap[tr] = struct{}{}
		}
	}
	var allMembers []string
	for m := range membersMap {
		allMembers = append(allMembers, m)
	}

	chat := &store.Chat{
		ID:          uuid.New(),
		Kind:        req.Kind,
		Title:       req.Title,
		Description: req.Description,
		AvatarURL:   req.AvatarURL,
		IsForum:     req.IsForum,
		CreatedBy:   userID,
	}

	if err := s.st.CreateChat(r.Context(), chat, allMembers, req.AccessRules); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_create_chat"})
		return
	}

	writeJSON(w, http.StatusCreated, chat)
}

// handleGetChat — GET /api/v1/chats/{id}
func (s *Server) handleGetChat(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)

	chatIDStr := r.PathValue("id")
	chatID, err := uuid.Parse(chatIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_chat_id"})
		return
	}

	ok, _, err := s.st.CanAccessChat(r.Context(), chatID, userID, claims.ADGroups, claims.Department, claims.Role)
	if err != nil || !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access_denied"})
		return
	}

	chat, err := s.st.GetChat(r.Context(), chatID, userID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "chat_not_found"})
		return
	}

	writeJSON(w, http.StatusOK, chat)
}

// handleDeleteChat — DELETE /api/v1/chats/{id}
func (s *Server) handleDeleteChat(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	chatIDStr := r.PathValue("id")
	chatID, err := uuid.Parse(chatIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_chat_id"})
		return
	}

	userID := getUserID(claims)
	isAdmin := claims.Role == "admin" || claims.Role == "superadmin" || claims.Role == "chat_admin"
	if err := s.st.DeleteChat(r.Context(), chatID, userID, isAdmin); err != nil {
		if strings.HasPrefix(err.Error(), "forbidden") {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_delete_chat"})
		return
	}
	// Строки вложений удалены каскадно, удаляем и файлы чата с диска
	if err := os.RemoveAll(filepath.Join(s.dataDir, "attachments", chatID.String())); err != nil {
		slog.Warn("chat: attachments dir cleanup failed", "err", err, "chat_id", chatID)
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// handleListTopics — GET /api/v1/chats/{id}/topics
func (s *Server) handleListTopics(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)
	chatIDStr := r.PathValue("id")
	chatID, err := uuid.Parse(chatIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_chat_id"})
		return
	}

	ok, _, err := s.st.CanAccessChat(r.Context(), chatID, userID, claims.ADGroups, claims.Department, claims.Role)
	if err != nil || !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access_denied"})
		return
	}

	topics, err := s.st.ListChatTopics(r.Context(), chatID, userID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_list_topics"})
		return
	}
	if topics == nil {
		topics = []store.ChatTopic{}
	}

	writeJSON(w, http.StatusOK, topics)
}

func isChatManager(role, globalRole string) bool {
	return role == store.MemberRoleAdmin || role == store.MemberRoleModerator ||
		globalRole == "admin" || globalRole == "superadmin" || globalRole == "chat_admin" ||
		globalRole == "moderator" || globalRole == "operator"
}

type createTopicReq struct {
	Title     string `json:"title"`
	IconEmoji string `json:"icon_emoji"`
	IsPinned  *bool  `json:"is_pinned,omitempty"`
	IsClosed  *bool  `json:"is_closed,omitempty"`
}

// handleCreateTopic — POST /api/v1/chats/{id}/topics
func (s *Server) handleCreateTopic(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)
	chatIDStr := r.PathValue("id")
	chatID, err := uuid.Parse(chatIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_chat_id"})
		return
	}

	ok, role, err := s.st.CanAccessChat(r.Context(), chatID, userID, claims.ADGroups, claims.Department, claims.Role)
	if err != nil || !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access_denied"})
		return
	}
	if role == "viewer" || role == store.MemberRoleReadOnly {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "read_only_mode"})
		return
	}

	var req createTopicReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}

	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty_topic_title"})
		return
	}
	if req.IconEmoji == "" {
		req.IconEmoji = "💬"
	}

	topic := &store.ChatTopic{
		ChatID:    chatID,
		Title:     req.Title,
		IconEmoji: req.IconEmoji,
		CreatedBy: userID,
	}

	if isChatManager(role, claims.Role) {
		if req.IsPinned != nil {
			topic.IsPinned = *req.IsPinned
		}
		if req.IsClosed != nil {
			topic.IsClosed = *req.IsClosed
		}
	}

	if err := s.st.CreateTopic(r.Context(), topic); err != nil {
		if store.IsUniqueViolation(err) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "topic_already_exists"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_create_topic"})
		return
	}

	// Транслируем создание темы всем участникам в WebSocket-комнату чата
	s.hub.BroadcastToRoom("chat:"+chatID.String(), HubMessage{
		Type:    "chat.topic_created",
		ChatID:  chatID.String(),
		TopicID: topic.ID,
		Payload: map[string]any{"topic": topic},
	})

	writeJSON(w, http.StatusCreated, topic)
}

type updateTopicReq struct {
	Title     string `json:"title"`
	IconEmoji string `json:"icon_emoji"`
	IsPinned  *bool  `json:"is_pinned"`
	IsClosed  *bool  `json:"is_closed"`
}

// handleUpdateTopic — PATCH / PUT /api/v1/chats/{id}/topics/{topic_id}
func (s *Server) handleUpdateTopic(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)
	chatIDStr := r.PathValue("id")
	chatID, err := uuid.Parse(chatIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_chat_id"})
		return
	}
	topicIDStr := r.PathValue("topic_id")
	topicID, err := strconv.ParseInt(topicIDStr, 10, 64)
	if err != nil || topicID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_topic_id"})
		return
	}

	ok, role, err := s.st.CanAccessChat(r.Context(), chatID, userID, claims.ADGroups, claims.Department, claims.Role)
	if err != nil || !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access_denied"})
		return
	}

	topic, err := s.st.GetTopic(r.Context(), chatID, topicID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "topic_not_found"})
		return
	}

	var req updateTopicReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}

	isManager := isChatManager(role, claims.Role)
	if !isManager {
		// Обычные участники не могут управлять чужими темами и не могут менять статус pinned / closed
		if topic.CreatedBy != userID || req.IsPinned != nil || req.IsClosed != nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin_or_moderator_required"})
			return
		}
	}

	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" {
		req.Title = topic.Title
	}
	if req.IconEmoji == "" {
		req.IconEmoji = topic.IconEmoji
	}

	updated, err := s.st.UpdateTopic(r.Context(), chatID, topicID, req.Title, req.IconEmoji, req.IsPinned, req.IsClosed)
	if err != nil {
		if store.IsUniqueViolation(err) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "topic_title_exists"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_update_topic"})
		return
	}

	// Транслируем обновление темы участникам
	s.hub.BroadcastToRoom("chat:"+chatID.String(), HubMessage{
		Type:    "chat.topic_updated",
		ChatID:  chatID.String(),
		TopicID: updated.ID,
		Payload: map[string]any{"topic": updated},
	})

	writeJSON(w, http.StatusOK, updated)
}

// handleDeleteTopic — DELETE /api/v1/chats/{id}/topics/{topic_id}
func (s *Server) handleDeleteTopic(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)
	chatIDStr := r.PathValue("id")
	chatID, err := uuid.Parse(chatIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_chat_id"})
		return
	}
	topicIDStr := r.PathValue("topic_id")
	topicID, err := strconv.ParseInt(topicIDStr, 10, 64)
	if err != nil || topicID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_topic_id"})
		return
	}

	ok, role, err := s.st.CanAccessChat(r.Context(), chatID, userID, claims.ADGroups, claims.Department, claims.Role)
	if err != nil || !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access_denied"})
		return
	}

	topic, err := s.st.GetTopic(r.Context(), chatID, topicID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "topic_not_found"})
		return
	}

	if topic.IsGeneral {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot_delete_general_topic"})
		return
	}

	isManager := isChatManager(role, claims.Role)
	if !isManager && topic.CreatedBy != userID {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin_or_moderator_required"})
		return
	}

	paths, err := s.st.DeleteTopic(r.Context(), chatID, topicID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_delete_topic"})
		return
	}
	for _, p := range paths {
		_ = os.Remove(p)
	}

	s.hub.BroadcastToRoom("chat:"+chatID.String(), HubMessage{
		Type:    "chat.topic_deleted",
		ChatID:  chatID.String(),
		TopicID: topicID,
		Payload: map[string]any{"topic_id": topicID},
	})

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleListMessages — GET /api/v1/chats/{id}/messages
func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)
	chatIDStr := r.PathValue("id")
	chatID, err := uuid.Parse(chatIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_chat_id"})
		return
	}

	ok, _, err := s.st.CanAccessChat(r.Context(), chatID, userID, claims.ADGroups, claims.Department, claims.Role)
	if err != nil || !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access_denied"})
		return
	}

	q := r.URL.Query()
	var topicID int64
	if tStr := q.Get("topic_id"); tStr != "" {
		topicID, _ = strconv.ParseInt(tStr, 10, 64)
	}
	var beforeID int64
	if bStr := q.Get("before_id"); bStr != "" {
		beforeID, _ = strconv.ParseInt(bStr, 10, 64)
	}
	limit := 50
	if lStr := q.Get("limit"); lStr != "" {
		if parsed, err := strconv.Atoi(lStr); err == nil && parsed > 0 && parsed <= 100 {
			limit = parsed
		}
	}

	msgs, err := s.st.ListMessages(r.Context(), chatID, topicID, beforeID, limit, userID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_list_messages"})
		return
	}
	if msgs == nil {
		msgs = []store.Message{}
	}

	writeJSON(w, http.StatusOK, msgs)
}

type sendMessageReq struct {
	TopicID          int64          `json:"topic_id"`
	ClientMsgID      string         `json:"client_msg_id"`
	ReplyToID        *int64         `json:"reply_to_id"`
	ForwardMessageID *int64         `json:"forward_message_id,omitempty"`
	Body             string         `json:"body"`
	Kind             string         `json:"kind"`
	SecretTTLSeconds *int           `json:"secret_ttl_seconds"`
	Metadata         map[string]any `json:"metadata"`
	AttachmentIDs    []string       `json:"attachment_ids"`
	Attachments      []string       `json:"attachments"`
}

// handleSendMessage — POST /api/v1/chats/{id}/messages
func (s *Server) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)
	chatIDStr := r.PathValue("id")
	chatID, err := uuid.Parse(chatIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_chat_id"})
		return
	}

	ok, role, err := s.st.CanAccessChat(r.Context(), chatID, userID, claims.ADGroups, claims.Department, claims.Role)
	if err != nil || !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access_denied"})
		return
	}
	if role == "viewer" || role == store.MemberRoleReadOnly {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "read_only_mode"})
		return
	}

	var req sendMessageReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}

	// Проверяем статус топика форума (если отправка в топик)
	if req.TopicID > 0 {
		topic, tErr := s.st.GetTopic(r.Context(), chatID, req.TopicID)
		if tErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "topic_not_found"})
			return
		}
		if topic.IsClosed && !isChatManager(role, claims.Role) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "topic_closed"})
			return
		}
	}

	// Извлекаем вложения из attachment_ids, attachments или metadata
	var parsedAttIDs []uuid.UUID
	for _, idStr := range req.AttachmentIDs {
		if id, err := uuid.Parse(idStr); err == nil {
			parsedAttIDs = append(parsedAttIDs, id)
		}
	}
	for _, idStr := range req.Attachments {
		if id, err := uuid.Parse(idStr); err == nil {
			parsedAttIDs = append(parsedAttIDs, id)
		}
	}
	if req.Metadata != nil {
		if rawAtts, ok := req.Metadata["attachments"].([]any); ok {
			for _, a := range rawAtts {
				if aMap, ok := a.(map[string]any); ok {
					if idStr, ok := aMap["id"].(string); ok {
						if id, err := uuid.Parse(idStr); err == nil {
							parsedAttIDs = append(parsedAttIDs, id)
						}
					}
				}
			}
		}
		if rawAttID, ok := req.Metadata["attachment_id"].(string); ok {
			if id, err := uuid.Parse(rawAttID); err == nil {
				parsedAttIDs = append(parsedAttIDs, id)
			}
		}
	}

	// Обработка пересылки сообщения (forward)
	if req.ForwardMessageID != nil && *req.ForwardMessageID > 0 {
		orig, origErr := s.st.GetMessage(r.Context(), *req.ForwardMessageID)
		if origErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "forward_message_not_found"})
			return
		}
		// Проверяем доступ пользователя к исходному чату
		canAccessOrig, _, cErr := s.st.CanAccessChat(r.Context(), orig.ChatID, userID, claims.ADGroups, claims.Department, claims.Role)
		if cErr != nil || !canAccessOrig {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "cannot_forward_from_chat"})
			return
		}
		if req.Metadata == nil {
			req.Metadata = make(map[string]any)
		}
		req.Metadata["forward"] = map[string]any{
			"original_message_id": orig.ID,
			"original_chat_id":    orig.ChatID.String(),
			"sender_id":           orig.SenderID,
			"sender_name":         orig.SenderName,
		}
		if strings.TrimSpace(req.Body) == "" {
			req.Body = orig.Body
		}
		if len(parsedAttIDs) == 0 && len(orig.Attachments) > 0 {
			for _, att := range orig.Attachments {
				parsedAttIDs = append(parsedAttIDs, att.ID)
			}
		}
	}

	req.Body = strings.TrimSpace(req.Body)
	if req.Body == "" && len(parsedAttIDs) == 0 && req.Kind != store.MsgKindLinkCall {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty_body"})
		return
	}
	if req.Body == "" && len(parsedAttIDs) > 0 {
		req.Body = "Вложение"
	}
	if req.Kind == "" {
		if len(parsedAttIDs) > 0 {
			req.Kind = "file"
		} else {
			req.Kind = store.MsgKindText
		}
	}
	clientMsgID := strings.TrimSpace(req.ClientMsgID)
	if clientMsgID == "" {
		clientMsgID = uuid.NewString()
	}

	senderName := claims.ActorName
	if senderName == "" {
		senderName = userID
	}

	msg := &store.Message{
		ChatID:           chatID,
		TopicID:          req.TopicID,
		SenderID:         userID,
		SenderName:       senderName,
		ClientMsgID:      clientMsgID,
		ReplyToID:        req.ReplyToID,
		Body:             req.Body,
		Kind:             req.Kind,
		SecretTTLSeconds: req.SecretTTLSeconds,
		Metadata:         req.Metadata,
	}

	if err := s.st.SendMessage(r.Context(), msg, parsedAttIDs); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_send_message"})
		return
	}

	// Отправитель автоматически сдвигает свой read pointer на отправленное сообщение
	_ = s.st.UpdateReadPointer(r.Context(), chatID, req.TopicID, userID, msg.ID)

	roomName := "chat:" + chatID.String()
	wsMsg := HubMessage{
		Type:    "chat.message",
		ChatID:  chatID.String(),
		TopicID: req.TopicID,
		Payload: map[string]any{
			"message": msg,
		},
	}

	// Broadcast нового сообщения в WebSocket комнату
	s.hub.BroadcastToRoom(roomName, wsMsg)

	// Асинхронно доставляем событие онлайн-участникам вне комнаты и отправляем push отсутствующим
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		members, err := s.st.GetChatMemberUserIDs(ctx, chatID)
		if err != nil || len(members) == 0 {
			return
		}
		for _, memberID := range members {
			s.hub.SendDirectIfNotInRoom(memberID, roomName, wsMsg)
			if memberID == userID {
				continue
			}
			if !s.hub.IsUserInRoom(roomName, memberID) {
				s.hub.notifyCoreMessage(memberID, chatID.String(), senderName, senderName, msg.Body)
			}
		}
	}()

	writeJSON(w, http.StatusCreated, msg)
}

type deleteMessageReq struct {
	ForEveryone bool `json:"for_everyone"`
}

// handleDeleteMessage — DELETE /api/v1/chats/{id}/messages/{msg_id}
func (s *Server) handleDeleteMessage(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)
	chatIDStr := r.PathValue("id")
	chatID, err := uuid.Parse(chatIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_chat_id"})
		return
	}
	msgIDStr := r.PathValue("msg_id")
	msgID, err := strconv.ParseInt(msgIDStr, 10, 64)
	if err != nil || msgID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_message_id"})
		return
	}

	ok, role, err := s.st.CanAccessChat(r.Context(), chatID, userID, claims.ADGroups, claims.Department, claims.Role)
	if err != nil || !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access_denied"})
		return
	}

	forEveryone := false
	if r.URL.Query().Get("for_everyone") == "true" || r.URL.Query().Get("for_everyone") == "1" {
		forEveryone = true
	}
	if !forEveryone && r.Body != nil && r.ContentLength > 0 {
		var req deleteMessageReq
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			forEveryone = req.ForEveryone
		}
	}

	isAdminOrMod := (role == store.MemberRoleAdmin || role == store.MemberRoleModerator || claims.Role == "admin" || claims.Role == "superadmin")

	deletedMsg, attPaths, dErr := s.st.DeleteMessage(r.Context(), chatID, msgID, userID, forEveryone, isAdminOrMod)
	if dErr != nil {
		if errors.Is(dErr, store.ErrForbidden) {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error":   "forbidden",
				"message": "Недостаточно прав для удаления этого сообщения у всех участников",
			})
			return
		}
		if errors.Is(dErr, store.ErrMessageNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "message_not_found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_delete_message"})
		return
	}
	for _, p := range attPaths {
		_ = os.Remove(p)
	}

	if forEveryone {
		s.hub.BroadcastToRoom("chat:"+chatID.String(), HubMessage{
			Type:    "chat.message_deleted",
			ChatID:  chatID.String(),
			TopicID: deletedMsg.TopicID,
			Payload: map[string]any{
				"message_id":   msgID,
				"for_everyone": true,
				"deleted_by":   userID,
			},
		})
	} else {
		s.hub.SendDirect(userID, HubMessage{
			Type:    "chat.message_deleted",
			ChatID:  chatID.String(),
			TopicID: deletedMsg.TopicID,
			Payload: map[string]any{
				"message_id":   msgID,
				"for_everyone": false,
				"deleted_by":   userID,
			},
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":       "deleted",
		"message_id":   msgID,
		"for_everyone": forEveryone,
	})
}

type editMessageReq struct {
	Body string `json:"body"`
}

// handleEditMessage — PUT /api/v1/chats/{id}/messages/{msg_id}
func (s *Server) handleEditMessage(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)
	chatIDStr := r.PathValue("id")
	chatID, err := uuid.Parse(chatIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_chat_id"})
		return
	}
	msgIDStr := r.PathValue("msg_id")
	msgID, err := strconv.ParseInt(msgIDStr, 10, 64)
	if err != nil || msgID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_message_id"})
		return
	}

	ok, role, err := s.st.CanAccessChat(r.Context(), chatID, userID, claims.ADGroups, claims.Department, claims.Role)
	if err != nil || !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access_denied"})
		return
	}
	if role == "viewer" || role == store.MemberRoleReadOnly {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "read_only_mode"})
		return
	}

	var req editMessageReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}
	req.Body = strings.TrimSpace(req.Body)
	if req.Body == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty_body"})
		return
	}

	updatedMsg, eErr := s.st.EditMessage(r.Context(), chatID, msgID, userID, req.Body)
	if eErr != nil {
		if errors.Is(eErr, store.ErrForbidden) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden", "message": "Вы можете редактировать только свои сообщения"})
			return
		}
		if errors.Is(eErr, store.ErrMessageNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "message_not_found"})
			return
		}
		if errors.Is(eErr, store.ErrCannotEdit) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot_edit"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_edit_message"})
		return
	}

	s.hub.BroadcastToRoom("chat:"+chatID.String(), HubMessage{
		Type:    "chat.message_updated",
		ChatID:  chatID.String(),
		TopicID: updatedMsg.TopicID,
		Payload: map[string]any{
			"message": updatedMsg,
		},
	})

	writeJSON(w, http.StatusOK, updatedMsg)
}

type readPointerReq struct {
	TopicID    int64 `json:"topic_id"`
	LastReadID int64 `json:"last_read_id"`
}

// handleReadPointer — POST /api/v1/chats/{id}/read
func (s *Server) handleReadPointer(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)
	chatIDStr := r.PathValue("id")
	chatID, err := uuid.Parse(chatIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_chat_id"})
		return
	}

	var req readPointerReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}

	if err := s.st.UpdateReadPointer(r.Context(), chatID, req.TopicID, userID, req.LastReadID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_update_read_pointer"})
		return
	}

	// Трансляция перемещения указателя прочтения в WebSocket комнату
	s.hub.BroadcastToRoom("chat:"+chatID.String(), HubMessage{
		Type:    "chat.read_pointer",
		ChatID:  chatID.String(),
		TopicID: req.TopicID,
		Payload: map[string]any{
			"user_id":      userID,
			"last_read_id": req.LastReadID,
		},
	})

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleListMembers — GET /api/v1/chats/{id}/members
func (s *Server) handleListMembers(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)
	chatIDStr := r.PathValue("id")
	chatID, err := uuid.Parse(chatIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_chat_id"})
		return
	}

	ok, _, err := s.st.CanAccessChat(r.Context(), chatID, userID, claims.ADGroups, claims.Department, claims.Role)
	if err != nil || !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access_denied"})
		return
	}

	members, err := s.st.ListChatMembers(r.Context(), chatID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_list_members"})
		return
	}
	writeJSON(w, http.StatusOK, members)
}

type addMemberReq struct {
	UserID      string `json:"user_id"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"` // admin, moderator, member, read_only
}

// handleAddMember — POST /api/v1/chats/{id}/members
func (s *Server) handleAddMember(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)
	chatIDStr := r.PathValue("id")
	chatID, err := uuid.Parse(chatIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_chat_id"})
		return
	}

	ok, myRole, err := s.st.CanAccessChat(r.Context(), chatID, userID, claims.ADGroups, claims.Department, claims.Role)
	if err != nil || !ok || (myRole != store.MemberRoleAdmin && myRole != store.MemberRoleModerator) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin_or_moderator_required"})
		return
	}

	var req addMemberReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}
	req.UserID = strings.TrimSpace(req.UserID)
	if req.UserID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty_user_id"})
		return
	}
	if req.Role == "" {
		req.Role = store.MemberRoleMember
	}

	if err := s.st.AddOrUpdateChatMember(r.Context(), chatID, req.UserID, req.DisplayName, req.Role); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_add_member"})
		return
	}

	event := HubMessage{
		Type:   "chat.member_added",
		ChatID: chatID.String(),
		Payload: map[string]any{
			"user_id":      req.UserID,
			"display_name": req.DisplayName,
			"role":         req.Role,
		},
	}
	s.hub.BroadcastToRoom("chat:"+chatID.String(), event)
	s.hub.SendDirect(req.UserID, event)

	writeJSON(w, http.StatusCreated, map[string]string{"status": "ok"})
}

type updateMemberReq struct {
	Role        string `json:"role"`
	DisplayName string `json:"display_name"`
}

// handleUpdateMember — PUT /api/v1/chats/{id}/members/{user_id}
func (s *Server) handleUpdateMember(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)
	chatIDStr := r.PathValue("id")
	chatID, err := uuid.Parse(chatIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_chat_id"})
		return
	}
	targetUserID := r.PathValue("user_id")
	if targetUserID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty_user_id"})
		return
	}

	ok, myRole, err := s.st.CanAccessChat(r.Context(), chatID, userID, claims.ADGroups, claims.Department, claims.Role)
	if err != nil || !ok || myRole != store.MemberRoleAdmin {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin_required"})
		return
	}

	var req updateMemberReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}
	if req.Role == "" {
		req.Role = store.MemberRoleMember
	}

	if err := s.st.AddOrUpdateChatMember(r.Context(), chatID, targetUserID, req.DisplayName, req.Role); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_update_member"})
		return
	}

	s.hub.BroadcastToRoom("chat:"+chatID.String(), HubMessage{
		Type:   "chat.member_updated",
		ChatID: chatID.String(),
		Payload: map[string]any{
			"user_id": targetUserID,
			"role":    req.Role,
		},
	})

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleRemoveMember — DELETE /api/v1/chats/{id}/members/{user_id}
func (s *Server) handleRemoveMember(w http.ResponseWriter, r *http.Request) {
	claims, _ := claimsFromContext(r.Context())
	userID := getUserID(claims)
	chatIDStr := r.PathValue("id")
	chatID, err := uuid.Parse(chatIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_chat_id"})
		return
	}
	targetUserID := r.PathValue("user_id")
	if targetUserID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty_user_id"})
		return
	}

	ok, myRole, err := s.st.CanAccessChat(r.Context(), chatID, userID, claims.ADGroups, claims.Department, claims.Role)
	if err != nil || !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "access_denied"})
		return
	}
	if myRole != store.MemberRoleAdmin && userID != targetUserID {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin_required"})
		return
	}

	if err := s.st.RemoveChatMember(r.Context(), chatID, targetUserID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed_to_remove_member"})
		return
	}

	s.hub.BroadcastToRoom("chat:"+chatID.String(), HubMessage{
		Type:   "chat.member_removed",
		ChatID: chatID.String(),
		Payload: map[string]any{
			"user_id": targetUserID,
		},
	})

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
