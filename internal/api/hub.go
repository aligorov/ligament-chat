package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aligorov/ligament-chat/internal/contract"
	"github.com/aligorov/ligament-chat/internal/store"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

const (
	writeWait      = 10 * time.Second
	pongWait       = 60 * time.Second
	pingPeriod     = (pongWait * 9) / 10
	maxMessageSize = 65536
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin: func(r *http.Request) bool {
		return true // Same origin checks handled by Core proxy / token verification
	},
}

// HubMessage представляет сообщение WebSocket протокола
type HubMessage struct {
	Type     string         `json:"type"` // chat.message, chat.read, chat.typing, webrtc.signal, call.invite, etc.
	ChatID   string         `json:"chat_id,omitempty"`
	TopicID  int64          `json:"topic_id,omitempty"`
	TargetID string         `json:"target_id,omitempty"` // callee / target user ID
	Payload  map[string]any `json:"payload,omitempty"`
}

type Client struct {
	hub     *Hub
	st      *store.Store
	claims  *contract.ChatClaims
	conn    *websocket.Conn
	userID  string
	send    chan []byte
	rooms   map[string]bool
	roomsMu sync.RWMutex
}

type Hub struct {
	onAnswer      func(ActiveCall)
	done          chan struct{}
	mu            sync.RWMutex
	st            *store.Store
	clients       map[*Client]bool
	userClients   map[string]map[*Client]bool
	roomClients   map[string]map[*Client]bool
	userPresences map[string]*store.UserPresence
	pendingCalls  map[string]*PendingCall // targetUserID -> PendingCall
	activeCalls   map[string]*ActiveCall  // callPairKey(callerID, calleeID) -> ActiveCall
	coreURL       string
	register      chan *Client
	unregister    chan *Client
	broadcast     chan *broadcastEvent
	direct        chan *directEvent
}

// ActiveCall отслеживает жизненный цикл P2P звонка от offer до answer/завершения
type ActiveCall struct {
	CallID     string
	CallerID   string
	CallerName string
	CalleeID   string
	ChatID     string
	TopicID    int64
	IsVideo    bool
	Connected  bool
	StartedAt  time.Time
}

// PendingCall представляет отложенный входящий вызов (когда адресат временно не в сети / в фоне)
type PendingCall struct {
	CallerID   string
	TargetID   string
	ChatID     string
	TopicID    int64
	Payload    map[string]any
	Candidates []map[string]any
	CreatedAt  time.Time
	ExpiresAt  time.Time
	Timer      *time.Timer
}

type broadcastEvent struct {
	room string
	data []byte
}

type directEvent struct {
	targetUserID string
	exceptClient *Client
	excludeRoom  string
	data         []byte
}

func NewHub(st ...*store.Store) *Hub {
	h := &Hub{
		done:          make(chan struct{}),
		clients:       make(map[*Client]bool),
		userClients:   make(map[string]map[*Client]bool),
		roomClients:   make(map[string]map[*Client]bool),
		userPresences: make(map[string]*store.UserPresence),
		pendingCalls:  make(map[string]*PendingCall),
		activeCalls:   make(map[string]*ActiveCall),
		register:      make(chan *Client),
		unregister:    make(chan *Client),
		broadcast:     make(chan *broadcastEvent, 256),
		direct:        make(chan *directEvent, 256),
	}
	if len(st) > 0 && st[0] != nil {
		h.st = st[0]
		if list, err := h.st.ListUserPresences(context.Background()); err == nil {
			h.userPresences = list
		}
	}
	return h
}

func (h *Hub) setCoreURL(coreURL string) {
	h.mu.Lock()
	h.coreURL = coreURL
	h.mu.Unlock()
}

func (h *Hub) SetStore(st *store.Store) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.st = st
	if st != nil {
		if list, err := st.ListUserPresences(context.Background()); err == nil {
			for k, v := range list {
				h.userPresences[k] = v
			}
		}
	}
}

func (h *Hub) unregisterClientLocked(client *Client) {
	if _, ok := h.clients[client]; !ok {
		return
	}
	delete(h.clients, client)
	close(client.send)
	if uMap, ok := h.userClients[client.userID]; ok {
		delete(uMap, client)
		if len(uMap) == 0 {
			delete(h.userClients, client.userID)
			// Если у пользователя не осталось активных сессий, отменяем инициированные им ожидающие звонки
			for targetID, pc := range h.pendingCalls {
				if pc.CallerID == client.userID {
					if pc.Timer != nil {
						pc.Timer.Stop()
					}
					delete(h.pendingCalls, targetID)
				}
			}
		}
	}
	client.roomsMu.RLock()
	for room := range client.rooms {
		if rMap, ok := h.roomClients[room]; ok {
			delete(rMap, client)
			if len(rMap) == 0 {
				delete(h.roomClients, room)
			}
		}
	}
	client.roomsMu.RUnlock()
}

// EvictUser немедленно завершает все активные WebSocket соединения пользователя (отзыв доступа).
func (h *Hub) EvictUser(userID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var targets []*Client
	for client := range h.userClients[userID] {
		targets = append(targets, client)
	}
	for _, client := range targets {
		h.unregisterClientLocked(client)
		_ = client.conn.Close()
	}
}

// CreatePendingCall ставит звонок в буфер звонкового окна абонента (для всех его устройств,
// включая те, что проснутся от push позже). Возвращает false, если абоненту уже звонит
// другой пользователь — новый вызов должен получить busy, а не перезаписать текущий.
func (h *Hub) CreatePendingCall(callerID, targetID, chatID string, topicID int64, payload map[string]any, ttl time.Duration, onTimeout func()) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	if old, exists := h.pendingCalls[targetID]; exists {
		if old.CallerID != callerID && time.Now().Before(old.ExpiresAt) {
			return false
		}
		// Повторный offer того же звонящего заменяет предыдущий
		if old.Timer != nil {
			old.Timer.Stop()
		}
	}

	pc := &PendingCall{
		CallerID:  callerID,
		TargetID:  targetID,
		ChatID:    chatID,
		TopicID:   topicID,
		Payload:   payload,
		CreatedAt: time.Now(),
		ExpiresAt: time.Now().Add(ttl),
	}

	pc.Timer = time.AfterFunc(ttl, func() {
		h.mu.Lock()
		cur, exists := h.pendingCalls[targetID]
		if exists && cur == pc {
			delete(h.pendingCalls, targetID)
		}
		h.mu.Unlock()

		if exists && cur == pc && onTimeout != nil {
			onTimeout()
		}
	})

	h.pendingCalls[targetID] = pc
	return true
}

// CancelPendingCall отменяет ожидающий вызов между звонящим и адресатом
func (h *Hub) CancelPendingCall(callerID, targetID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if pc, ok := h.pendingCalls[targetID]; ok && pc.CallerID == callerID {
		if pc.Timer != nil {
			pc.Timer.Stop()
		}
		delete(h.pendingCalls, targetID)
	}
}

// AddPendingCallCandidate буферизует ICE-кандидат для ожидающего звонка, пока абонент просыпается
func (h *Hub) AddPendingCallCandidate(callerID, targetID string, payload map[string]any) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if pc, ok := h.pendingCalls[targetID]; ok && pc.CallerID == callerID {
		pc.Candidates = append(pc.Candidates, payload)
		return true
	}
	return false
}

func callPairKey(userA, userB string) string {
	if userA < userB {
		return userA + "\x00" + userB
	}
	return userB + "\x00" + userA
}

// StartActiveCall регистрирует начатый вызов для отслеживания ответа или пропуска
func (h *Hub) StartActiveCall(callerID, callerName, calleeID, chatID string, topicID int64, isVideo bool, callID string) *ActiveCall {
	if strings.TrimSpace(callID) == "" {
		callID = uuid.NewString()
	}
	if strings.TrimSpace(callerName) == "" {
		callerName = callerID
	}
	ac := &ActiveCall{
		CallID:     callID,
		CallerID:   callerID,
		CallerName: callerName,
		CalleeID:   calleeID,
		ChatID:     chatID,
		TopicID:    topicID,
		IsVideo:    isVideo,
		StartedAt:  time.Now(),
	}
	h.mu.Lock()
	h.activeCalls[callPairKey(callerID, calleeID)] = ac
	h.mu.Unlock()
	return ac
}

// ActiveCallByID возвращает копию отслеживаемого P2P-звонка по его call_id
func (h *Hub) ActiveCallByID(callID string) (ActiveCall, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, ac := range h.activeCalls {
		if ac.CallID == callID {
			return *ac, true
		}
	}
	return ActiveCall{}, false
}

// MarkActiveCallConnected отмечает, что абонент ответил на звонок
func (h *Hub) MarkActiveCallConnected(userA, userB, callID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ac, ok := h.activeCalls[callPairKey(userA, userB)]; ok && !ac.Connected {
		if callID != ac.CallID || ac.CalleeID != userA || ac.CallerID != userB {
			return
		}
		ac.Connected = true
		if h.onAnswer != nil {
			go h.onAnswer(*ac)
		}
	}
}

// ConsumeCallIfMissed завершает отслеживание вызова и возвращает ActiveCall, только если ответ не состоялся
func (h *Hub) ConsumeCallIfMissed(userA, userB string) (*ActiveCall, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := callPairKey(userA, userB)
	ac, ok := h.activeCalls[key]
	if !ok {
		return nil, false
	}
	delete(h.activeCalls, key)
	if ac.Connected {
		return nil, false
	}
	return ac, true
}

// finishStoredCall closes persisted recording admission before notifying Core.
func (h *Hub) finishStoredCall(callID string) {
	h.mu.RLock()
	st, coreURL := h.st, h.coreURL
	h.mu.RUnlock()
	id, err := uuid.Parse(callID)
	if err != nil || st == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	changed, recordingID, err := st.FinishCallSession(ctx, id, "ended")
	if err != nil {
		slog.Warn("hub.finish_call_session", "call_id", id, "error", err)
		return
	}
	if changed && recordingID != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			notifyCoreCallEnded(ctx, st, coreURL, id, *recordingID, "ended")
		}()
	}
}

func (h *Hub) finishMissedCall(ac *ActiveCall, reason string) {
	if ac == nil {
		return
	}
	go h.notifyCoreCallDismiss(ac.CalleeID, ac.CallerID, ac.ChatID, reason)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		h.RecordMissedCall(ctx, ac.CallID, ac.CallerID, ac.CallerName, ac.CalleeID, ac.ChatID, ac.TopicID, ac.IsVideo, reason)
	}()
}

// RecordMissedCall идемпотентно сохраняет сообщение о пропущенном звонке, рассылает WS и отправляет push в Core
func (h *Hub) RecordMissedCall(ctx context.Context, callID, callerID, callerName, calleeID, chatID string, topicID int64, isVideo bool, reason string) {
	if h.st == nil || strings.TrimSpace(callerID) == "" || strings.TrimSpace(calleeID) == "" {
		return
	}
	if strings.TrimSpace(callID) == "" {
		callID = uuid.NewString()
	}
	if strings.TrimSpace(callerName) == "" {
		callerName = callerID
	}

	chatUUID, err := uuid.Parse(strings.TrimSpace(chatID))
	if err != nil || chatUUID == uuid.Nil {
		dmChat, dmErr := h.st.GetOrCreateDirectChat(ctx, callerID, calleeID, callerName, calleeID)
		if dmErr != nil || dmChat == nil {
			slog.Warn("hub.missed_call_resolve_chat_failed", "error", dmErr, "caller", callerID, "callee", calleeID)
			return
		}
		chatUUID = dmChat.ID
	}

	body := "📞 Пропущенный звонок"
	if isVideo {
		body = "📹 Пропущенный видеозвонок"
	}

	msg := &store.Message{
		ChatID:      chatUUID,
		TopicID:     topicID,
		SenderID:    callerID,
		SenderName:  callerName,
		ClientMsgID: "call_missed_" + callID,
		Body:        body,
		Kind:        store.MsgKindLinkCall,
		Metadata: map[string]any{
			"call_id":        callID,
			"call_status":    "missed",
			"call_reason":    reason,
			"is_video":       isVideo,
			"caller_user_id": callerID,
			"callee_user_id": calleeID,
		},
	}
	if err := h.st.SendMessage(ctx, msg, nil); err != nil {
		slog.Warn("hub.missed_call_save_failed", "error", err, "chat_id", chatUUID.String(), "call_id", callID)
		return
	}
	_ = h.st.UpdateReadPointer(ctx, chatUUID, topicID, callerID, msg.ID)

	roomName := "chat:" + chatUUID.String()
	evMsg := HubMessage{
		Type:    "chat.message",
		ChatID:  chatUUID.String(),
		TopicID: topicID,
		Payload: map[string]any{
			"message": msg,
		},
	}
	h.BroadcastToRoom(roomName, evMsg)
	h.SendDirectIfNotInRoom(callerID, roomName, evMsg)
	h.SendDirectIfNotInRoom(calleeID, roomName, evMsg)

	if !h.IsUserInRoom(roomName, calleeID) {
		h.notifyCoreMessage(calleeID, chatUUID.String(), callerName, callerName, body)
	}
}

func (h *Hub) postCoreInternal(endpoint string, payload []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if h.st != nil {
		if secret := h.st.GetPrimaryWebhookSecret(ctx); secret != "" {
			req.Header.Set("X-Ligament-Webhook-Secret", secret)
		}
	}
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Do(req)
	if err == nil && resp != nil {
		_ = resp.Body.Close()
	}
}

// notifyCoreCallDismiss уведомляет Core о необходимости скрыть уведомление о входящем звонке на других устройствах
func (h *Hub) notifyCoreCallDismiss(targetUser, callerID, chatID, reason string) {
	h.mu.RLock()
	coreURL := h.coreURL
	h.mu.RUnlock()

	if coreURL == "" {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"target_user": targetUser,
		"caller":      callerID,
		"chat_id":     chatID,
		"reason":      reason,
	})
	if err != nil {
		return
	}
	endpoint := strings.TrimRight(coreURL, "/") + "/apps/chat/api/v1/internal/notify-call-dismiss"
	h.postCoreInternal(endpoint, payload)
}

// notifyCoreCall уведомляет Core о звонке временно отключенному абоненту для отправки push.
// call_id сквозной: клиент регистрирует в CallKit тот же UUID, что придёт в WebRTC offer.
func (h *Hub) notifyCoreCall(callerID, targetID, chatID, callID string, isVideo bool) {
	h.mu.RLock()
	coreURL := h.coreURL
	h.mu.RUnlock()

	if coreURL == "" {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"caller":      callerID,
		"target_user": targetID,
		"chat_id":     chatID,
		"call_id":     callID,
		"is_video":    isVideo,
	})
	if err != nil {
		return
	}
	endpoint := strings.TrimRight(coreURL, "/") + "/apps/chat/api/v1/internal/notify-call"
	h.postCoreInternal(endpoint, payload)
}

// notifyCoreUnread уведомляет Core о наличии непрочитанных сообщений у пользователя (периодический воркер-напоминатель).
func (h *Hub) notifyCoreUnread(targetUser string, totalUnread, chatsCount int, chatID, chatTitle, senderName, lastMessage string) {
	h.mu.RLock()
	coreURL := h.coreURL
	h.mu.RUnlock()

	if coreURL == "" {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"target_user":  targetUser,
		"total_unread": totalUnread,
		"chats_count":  chatsCount,
		"chat_id":      chatID,
		"chat_title":   chatTitle,
		"sender_name":  senderName,
		"last_message": lastMessage,
	})
	if err != nil {
		return
	}
	endpoint := strings.TrimRight(coreURL, "/") + "/apps/chat/api/v1/internal/notify-unread"
	h.postCoreInternal(endpoint, payload)
}

// notifyCoreMessage отправляет мгновенное уведомление в Core при отправке сообщения офлайн-участнику.
func (h *Hub) notifyCoreMessage(targetUser, chatID, chatTitle, senderName, messageBody string) {
	h.mu.RLock()
	coreURL := h.coreURL
	h.mu.RUnlock()

	if coreURL == "" {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"target_user":  targetUser,
		"chat_id":      chatID,
		"chat_title":   chatTitle,
		"sender_name":  senderName,
		"message_body": messageBody,
	})
	if err != nil {
		return
	}
	endpoint := strings.TrimRight(coreURL, "/") + "/apps/chat/api/v1/internal/notify-message"
	h.postCoreInternal(endpoint, payload)
}

// IsUserInRoom проверяет, находится ли пользователь прямо сейчас в комнате (например chat:<id>)
func (h *Hub) IsUserInRoom(room, userID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	clients, ok := h.roomClients[room]
	if !ok {
		return false
	}
	for c := range clients {
		if c.userID == userID {
			return true
		}
	}
	return false
}

func (h *Hub) Run(stop <-chan struct{}) {
	defer close(h.done)
	for {
		select {
		case <-stop:
			h.mu.Lock()
			for c := range h.clients {
				close(c.send)
				_ = c.conn.Close()
			}
			h.clients = make(map[*Client]bool)
			h.userClients = make(map[string]map[*Client]bool)
			h.roomClients = make(map[string]map[*Client]bool)
			h.mu.Unlock()
			return

		case client := <-h.register:
			h.mu.Lock()
			h.clients[client] = true
			if _, ok := h.userClients[client.userID]; !ok {
				h.userClients[client.userID] = make(map[*Client]bool)
			}
			prevCount := len(h.userClients[client.userID])
			h.userClients[client.userID][client] = true
			userRoom := "user:" + client.userID
			if _, ok := h.roomClients[userRoom]; !ok {
				h.roomClients[userRoom] = make(map[*Client]bool)
			}
			h.roomClients[userRoom][client] = true
			client.roomsMu.Lock()
			client.rooms[userRoom] = true
			client.roomsMu.Unlock()

			firstConnect := (prevCount == 0)
			p := h.effectivePresenceLocked(client.userID)

			// Если абоненту сейчас звонят, досылаем offer и ранние ICE новому устройству
			// (проснулось от push). Звонок остаётся в буфере до answer/reject/таймаута,
			// чтобы его получили и другие устройства абонента.
			var pending *PendingCall
			if pc, ok := h.pendingCalls[client.userID]; ok && time.Now().Before(pc.ExpiresAt) {
				pending = &PendingCall{
					CallerID:   pc.CallerID,
					ChatID:     pc.ChatID,
					TopicID:    pc.TopicID,
					Payload:    pc.Payload,
					Candidates: append([]map[string]any(nil), pc.Candidates...),
				}
			}
			h.mu.Unlock()

			if pending != nil {
				// Немедленно доставляем WebRTC offer новому подключению адресата
				client.sendDirect(HubMessage{
					Type:     "webrtc.signal",
					ChatID:   pending.ChatID,
					TopicID:  pending.TopicID,
					TargetID: pending.CallerID,
					Payload:  pending.Payload,
				})
				// Досылаем все накопленные ранние ICE-кандидаты от звонящего
				for _, cand := range pending.Candidates {
					client.sendDirect(HubMessage{
						Type:     "webrtc.signal",
						ChatID:   pending.ChatID,
						TopicID:  pending.TopicID,
						TargetID: pending.CallerID,
						Payload:  cand,
					})
				}
			}

			if firstConnect {
				h.BroadcastAll(HubMessage{
					Type: "presence.update",
					Payload: map[string]any{
						"presence": p,
					},
				})
			}

		case client := <-h.unregister:
			h.mu.Lock()
			h.unregisterClientLocked(client)
			userLeft := (len(h.userClients[client.userID]) == 0)
			p := h.effectivePresenceLocked(client.userID)
			var disconnectedCalls []*ActiveCall
			if userLeft {
				for key, ac := range h.activeCalls {
					if ac.CallerID == client.userID || ac.Connected && ac.CalleeID == client.userID {
						delete(h.activeCalls, key)
						if !ac.Connected {
							disconnectedCalls = append(disconnectedCalls, ac)
						} else {
							go h.finishStoredCall(ac.CallID)
						}
					}
				}
			}
			h.mu.Unlock()

			for _, ac := range disconnectedCalls {
				// Run — единственный читатель h.direct: доставляем синхронно, без записи в канал,
				// иначе при заполненном буфере хаб заблокирует сам себя.
				if data, err := json.Marshal(HubMessage{
					Type:     "webrtc.signal",
					ChatID:   ac.ChatID,
					TopicID:  ac.TopicID,
					TargetID: ac.CallerID,
					Payload: map[string]any{
						"type":   "cancel",
						"reason": "canceled_by_caller",
					},
				}); err == nil {
					h.deliverDirect(&directEvent{targetUserID: ac.CalleeID, data: data})
				}
				h.CancelPendingCall(ac.CallerID, ac.CalleeID)
				h.finishMissedCall(ac, "caller_disconnected")
			}

			if userLeft {
				h.BroadcastAll(HubMessage{
					Type: "presence.update",
					Payload: map[string]any{
						"presence": p,
					},
				})
			}

		case ev := <-h.broadcast:
			h.mu.RLock()
			var deadClients []*Client
			for client := range h.roomClients[ev.room] {
				select {
				case client.send <- ev.data:
				default:
					deadClients = append(deadClients, client)
				}
			}
			h.mu.RUnlock()

			if len(deadClients) > 0 {
				h.mu.Lock()
				for _, client := range deadClients {
					h.unregisterClientLocked(client)
				}
				h.mu.Unlock()
			}

		case ev := <-h.direct:
			h.deliverDirect(ev)
		}
	}
}

// deliverDirect раздаёт событие клиентам пользователя. Вызывается только из Run.
func (h *Hub) deliverDirect(ev *directEvent) {
	h.mu.RLock()
	var deadClients []*Client
	var excluded map[*Client]bool
	if ev.excludeRoom != "" {
		excluded = h.roomClients[ev.excludeRoom]
	}
	for client := range h.userClients[ev.targetUserID] {
		if ev.exceptClient != nil && client == ev.exceptClient {
			continue
		}
		if excluded != nil && excluded[client] {
			continue
		}
		select {
		case client.send <- ev.data:
		default:
			deadClients = append(deadClients, client)
		}
	}
	h.mu.RUnlock()

	if len(deadClients) == 0 {
		return
	}
	h.mu.Lock()
	for _, client := range deadClients {
		h.unregisterClientLocked(client)
	}
	h.mu.Unlock()
}

// BroadcastToRoom отправляет событие всем подписчикам комнаты (чата или топика)
func (h *Hub) BroadcastToRoom(room string, msg HubMessage) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	h.broadcast <- &broadcastEvent{
		room: room,
		data: data,
	}
}

// IsUserOnline проверяет, подключен ли пользователь хотя бы одним активным клиентом WebSocket
func (h *Hub) IsUserOnline(userID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.userClients[userID]) > 0
}

// UserClientCount возвращает количество активных подключений пользователя
func (h *Hub) UserClientCount(userID string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.userClients[userID])
}

// SendDirect отправляет событие конкретному пользователю на все его клиенты (P2P сигналинг звонков)
func (h *Hub) SendDirect(targetUserID string, msg HubMessage) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	h.direct <- &directEvent{
		targetUserID: targetUserID,
		data:         data,
	}
}

// SendDirectIfNotInRoom отправляет событие клиентам пользователя, которые не подписаны на указанную комнату
func (h *Hub) SendDirectIfNotInRoom(targetUserID, excludeRoom string, msg HubMessage) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	h.direct <- &directEvent{
		targetUserID: targetUserID,
		excludeRoom:  excludeRoom,
		data:         data,
	}
}

// SendToUserExcept отправляет событие всем клиентам пользователя, кроме указанного (c)
func (h *Hub) SendToUserExcept(targetUserID string, except *Client, msg HubMessage) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	h.direct <- &directEvent{
		targetUserID: targetUserID,
		exceptClient: except,
		data:         data,
	}
}

// BroadcastAll рассылает сообщение всем подключенным клиентам чата
func (h *Hub) BroadcastAll(msg HubMessage) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	h.mu.RLock()
	var deadClients []*Client
	for client := range h.clients {
		select {
		case client.send <- data:
		default:
			deadClients = append(deadClients, client)
		}
	}
	h.mu.RUnlock()

	if len(deadClients) > 0 {
		h.mu.Lock()
		for _, client := range deadClients {
			h.unregisterClientLocked(client)
		}
		h.mu.Unlock()
	}
}

func (h *Hub) effectivePresenceLocked(userID string) store.UserPresence {
	isOnline := len(h.userClients[userID]) > 0
	custom, ok := h.userPresences[userID]
	if ok && custom != nil {
		p := *custom
		p.IsOnline = isOnline
		if p.Status == "" {
			if isOnline {
				p.Status = "online"
			} else {
				p.Status = "offline"
			}
		}
		return p
	}

	st := "offline"
	if isOnline {
		st = "online"
	}
	return store.UserPresence{
		UserID:    userID,
		Status:    st,
		IsOnline:  isOnline,
		UpdatedAt: time.Now().UTC(),
	}
}

// UpdateUserPresence обновляет статус сотрудника (в сети, занят, в отпуске и др.)
func (h *Hub) UpdateUserPresence(ctx context.Context, userID, status, statusText string) store.UserPresence {
	h.mu.Lock()
	if h.st != nil {
		_, _ = h.st.SetUserPresence(ctx, userID, status, statusText)
	}
	now := time.Now().UTC()
	h.userPresences[userID] = &store.UserPresence{
		UserID:     userID,
		Status:     status,
		StatusText: statusText,
		UpdatedAt:  now,
	}
	p := h.effectivePresenceLocked(userID)
	h.mu.Unlock()

	h.BroadcastAll(HubMessage{
		Type: "presence.update",
		Payload: map[string]any{
			"presence": p,
		},
	})
	return p
}

// GetPresencesSnapshot возвращает снимок статусов всех пользователей
func (h *Hub) GetPresencesSnapshot() []store.UserPresence {
	h.mu.RLock()
	defer h.mu.RUnlock()

	allUsers := make(map[string]bool)
	for u := range h.userClients {
		if len(h.userClients[u]) > 0 {
			allUsers[u] = true
		}
	}
	for u := range h.userPresences {
		allUsers[u] = true
	}

	res := make([]store.UserPresence, 0, len(allUsers))
	for u := range allUsers {
		res = append(res, h.effectivePresenceLocked(u))
	}
	return res
}

// GetUserPresence возвращает текущий статус сотрудника
func (h *Hub) GetUserPresence(userID string) store.UserPresence {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.effectivePresenceLocked(userID)
}

func (c *Client) readPump() {
	defer func() {
		c.hub.unregister <- c
		_ = c.conn.Close()
	}()
	c.conn.SetReadLimit(maxMessageSize)
	_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		_, message, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				slog.Debug("ws.read_error", "err", err)
			}
			break
		}

		var msg HubMessage
		if err := json.Unmarshal(message, &msg); err != nil {
			continue
		}

		switch msg.Type {
		case "presence.set":
			var req struct {
				Status     string `json:"status"`
				StatusText string `json:"status_text"`
			}
			if msg.Payload != nil {
				if b, err := json.Marshal(msg.Payload); err == nil {
					_ = json.Unmarshal(b, &req)
				}
			}
			c.hub.UpdateUserPresence(context.Background(), c.userID, req.Status, req.StatusText)
		case "room.join":
			if msg.ChatID != "" {
				chatID, err := uuid.Parse(msg.ChatID)
				if err == nil && c.st != nil {
					var groups []string
					var dept, role string
					if c.claims != nil {
						groups = c.claims.ADGroups
						dept = c.claims.Department
						role = c.claims.Role
					}
					// Авторизация подписки: проверяем право доступа к чату перед добавлением в комнату WS
					ok, _, aErr := c.st.CanAccessChat(context.Background(), chatID, c.userID, groups, dept, role)
					if aErr != nil || !ok {
						slog.Warn("ws.room_join_denied", "chat_id", msg.ChatID, "user_id", c.userID)
						continue
					}
				}

				roomKey := "chat:" + msg.ChatID
				c.roomsMu.Lock()
				c.rooms[roomKey] = true
				c.roomsMu.Unlock()

				c.hub.mu.Lock()
				if _, ok := c.hub.roomClients[roomKey]; !ok {
					c.hub.roomClients[roomKey] = make(map[*Client]bool)
				}
				c.hub.roomClients[roomKey][c] = true
				c.hub.mu.Unlock()
			}
		case "room.leave":
			if msg.ChatID != "" {
				roomKey := "chat:" + msg.ChatID
				c.roomsMu.Lock()
				delete(c.rooms, roomKey)
				c.roomsMu.Unlock()

				c.hub.mu.Lock()
				if rMap, ok := c.hub.roomClients[roomKey]; ok {
					delete(rMap, c)
				}
				c.hub.mu.Unlock()
			}
		case "chat.typing":
			if msg.ChatID != "" {
				chatID, err := uuid.Parse(msg.ChatID)
				if err == nil && c.st != nil {
					var groups []string
					var dept, role string
					if c.claims != nil {
						groups = c.claims.ADGroups
						dept = c.claims.Department
						role = c.claims.Role
					}
					ok, _, aErr := c.st.CanAccessChat(context.Background(), chatID, c.userID, groups, dept, role)
					if aErr != nil || !ok {
						continue
					}
				}
				roomKey := "chat:" + msg.ChatID
				c.hub.BroadcastToRoom(roomKey, HubMessage{
					Type:    "chat.typing",
					ChatID:  msg.ChatID,
					TopicID: msg.TopicID,
					Payload: map[string]any{"user_id": c.userID},
				})
			}
		case "call.invite", "call.answered", "call.hangup", "call.rejected":
			// Сигналинг состояния вызова
			if msg.TargetID != "" {
				c.hub.SendDirect(msg.TargetID, HubMessage{
					Type:     msg.Type,
					ChatID:   msg.ChatID,
					TargetID: c.userID,
					Payload:  msg.Payload,
				})
			} else if msg.ChatID != "" {
				c.hub.BroadcastToRoom("chat:"+msg.ChatID, HubMessage{
					Type:     msg.Type,
					ChatID:   msg.ChatID,
					TargetID: c.userID,
					Payload:  msg.Payload,
				})
			}
		case "webrtc.signal":
			// Сигналинг WebRTC (SDP offer/answer, ICE candidate, ringing, hangup, reject)
			if msg.ChatID != "" {
				chatID, err := uuid.Parse(msg.ChatID)
				if err == nil && c.st != nil {
					var groups []string
					var dept, role string
					if c.claims != nil {
						groups = c.claims.ADGroups
						dept = c.claims.Department
						role = c.claims.Role
					}
					ok, _, aErr := c.st.CanAccessChat(context.Background(), chatID, c.userID, groups, dept, role)
					if aErr != nil || !ok {
						slog.Warn("ws.webrtc_signal_denied", "chat_id", msg.ChatID, "user_id", c.userID)
						continue
					}
				}
			}

			if msg.TargetID != "" {
				sigType, _ := msg.Payload["type"].(string)
				isIceRestart := false
				if msg.Payload != nil {
					if ir, ok := msg.Payload["ice_restart"].(bool); ok {
						isIceRestart = ir
					}
				}

				// ICE кандидаты буферизуем для устройств абонента, которые ещё проснутся от push,
				// и одновременно доставляем уже подключённым устройствам.
				if sigType == "candidate" || sigType == "candidates" {
					c.hub.AddPendingCallCandidate(c.userID, msg.TargetID, msg.Payload)
				}

				// Если это исходящий вызов (offer)
				if (sigType == "offer" || sigType == "invite") && !isIceRestart {
					isVideo := false
					var callID string
					if msg.Payload != nil {
						if iv, ok := msg.Payload["is_video"].(bool); ok {
							isVideo = iv
						}
						if cid, ok := msg.Payload["call_id"].(string); ok && cid != "" {
							callID = cid
						}
					}
					if callID == "" {
						callID = uuid.NewString()
						if msg.Payload != nil {
							msg.Payload["call_id"] = callID
						}
					}
					callerName := c.userID
					if c.claims != nil && c.claims.ActorName != "" {
						callerName = c.claims.ActorName
					}

					p := c.hub.GetUserPresence(msg.TargetID)
					if p.Status == "vacation" {
						statusLabel := "Абонент в отпуске"
						if p.StatusText != "" {
							statusLabel += " (" + p.StatusText + ")"
						}
						c.sendDirect(HubMessage{
							Type:     "webrtc.signal",
							ChatID:   msg.ChatID,
							TargetID: msg.TargetID,
							Payload: map[string]any{
								"type":   "offline",
								"status": statusLabel,
								"reason": "user_vacation",
							},
						})
						targetID := msg.TargetID
						chatID := msg.ChatID
						topicID := msg.TopicID
						callerID := c.userID
						go func() {
							ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
							defer cancel()
							c.hub.RecordMissedCall(ctx, callID, callerID, callerName, targetID, chatID, topicID, isVideo, "user_vacation")
						}()
						continue
					}

					// Звонковое окно 35 секунд (как в TG) действует для всех устройств абонента:
					// онлайн-десктоп получает offer сразу, телефон — после пробуждения от push.
					targetID := msg.TargetID
					chatID := msg.ChatID
					topicID := msg.TopicID
					callerID := c.userID
					accepted := c.hub.CreatePendingCall(callerID, targetID, chatID, topicID, msg.Payload, 35*time.Second, func() {
						if missed, ok := c.hub.ConsumeCallIfMissed(callerID, targetID); ok {
							c.hub.finishMissedCall(missed, "call_timeout")
						}
						c.sendDirect(HubMessage{
							Type:     "webrtc.signal",
							ChatID:   chatID,
							TopicID:  topicID,
							TargetID: targetID,
							Payload: map[string]any{
								"type":   "offline",
								"status": "Абонент не ответил (таймаут)",
								"reason": "call_timeout",
							},
						})
						// Гасим звонок на всех устройствах абонента
						c.hub.SendDirect(targetID, HubMessage{
							Type:     "webrtc.signal",
							ChatID:   chatID,
							TopicID:  topicID,
							TargetID: callerID,
							Payload: map[string]any{
								"type":   "cancel",
								"reason": "call_timeout",
							},
						})
					})
					if !accepted {
						// Абоненту уже звонит другой пользователь: не перебиваем его вызов
						c.sendDirect(HubMessage{
							Type:     "webrtc.signal",
							ChatID:   chatID,
							TopicID:  topicID,
							TargetID: targetID,
							Payload:  map[string]any{"type": "busy"},
						})
						continue
					}

					c.hub.StartActiveCall(callerID, callerName, targetID, chatID, topicID, isVideo, callID)

					// Всегда оповещаем Core для отправки push на мобильные устройства абонента
					// (для мультидевайсного вызова, даже если один клиент активен на десктопе)
					go c.hub.notifyCoreCall(callerID, targetID, chatID, callID, isVideo)

					if !c.hub.IsUserOnline(targetID) {
						// Отправляем звонящему статус ringing (звучат длинные гудки)
						c.sendDirect(HubMessage{
							Type:     "webrtc.signal",
							ChatID:   chatID,
							TargetID: targetID,
							Payload: map[string]any{
								"type":   "ringing",
								"status": "Вызов абонента...",
							},
						})
						continue
					}
				}

				if sigType == "answer" {
					c.hub.CancelPendingCall(msg.TargetID, c.userID)
					answeredID, _ := msg.Payload["call_id"].(string)
					c.hub.MarkActiveCallConnected(c.userID, msg.TargetID, answeredID)
					go c.hub.notifyCoreCallDismiss(c.userID, msg.TargetID, msg.ChatID, "answered_elsewhere")
					c.hub.SendDirect(msg.TargetID, HubMessage{
						Type:     "webrtc.signal",
						ChatID:   msg.ChatID,
						TargetID: c.userID,
						Payload:  msg.Payload,
					})
					// Всем остальным устройствам ответившего абонента шлём отмену (answered_elsewhere)
					c.hub.SendToUserExcept(c.userID, c, HubMessage{
						Type:     "webrtc.signal",
						ChatID:   msg.ChatID,
						TargetID: msg.TargetID,
						Payload: map[string]any{
							"type":   "cancel",
							"reason": "answered_elsewhere",
						},
					})
					continue
				}

				if sigType == "reject" || sigType == "rejected" {
					c.hub.CancelPendingCall(msg.TargetID, c.userID)
					c.hub.CancelPendingCall(c.userID, msg.TargetID)
					if missed, ok := c.hub.ConsumeCallIfMissed(c.userID, msg.TargetID); ok {
						c.hub.finishMissedCall(missed, "rejected")
					}
					c.hub.SendDirect(msg.TargetID, HubMessage{
						Type:     "webrtc.signal",
						ChatID:   msg.ChatID,
						TargetID: c.userID,
						Payload:  msg.Payload,
					})
					// Всем остальным устройствам отклонившего абонента шлём отмену (declined_elsewhere)
					c.hub.SendToUserExcept(c.userID, c, HubMessage{
						Type:     "webrtc.signal",
						ChatID:   msg.ChatID,
						TargetID: msg.TargetID,
						Payload: map[string]any{
							"type":   "cancel",
							"reason": "declined_elsewhere",
						},
					})
					continue
				}

				if sigType == "hangup" || sigType == "cancel" {
					callID, _ := msg.Payload["call_id"].(string)
					if ac, ok := c.hub.ActiveCallByID(callID); ok && ac.Connected && ac.ChatID == msg.ChatID &&
						callPairKey(ac.CallerID, ac.CalleeID) == callPairKey(c.userID, msg.TargetID) {
						c.hub.finishStoredCall(callID)
					}
					c.hub.CancelPendingCall(c.userID, msg.TargetID)
					c.hub.CancelPendingCall(msg.TargetID, c.userID)
					if missed, ok := c.hub.ConsumeCallIfMissed(c.userID, msg.TargetID); ok {
						c.hub.finishMissedCall(missed, "canceled_by_caller")
					}
					c.hub.SendDirect(msg.TargetID, HubMessage{
						Type:     "webrtc.signal",
						ChatID:   msg.ChatID,
						TargetID: c.userID,
						Payload:  msg.Payload,
					})
					c.hub.SendToUserExcept(c.userID, c, HubMessage{
						Type:     "webrtc.signal",
						ChatID:   msg.ChatID,
						TargetID: msg.TargetID,
						Payload: map[string]any{
							"type":   "cancel",
							"reason": "canceled_by_caller",
						},
					})
					continue
				}

				if sigType == "busy" {
					// Если у пользователя несколько устройств, не сбрасываем звонок для звонящего сразу:
					// другие устройства могут быть свободны и звонить
					if c.hub.UserClientCount(c.userID) > 1 {
						continue
					}
					if missed, ok := c.hub.ConsumeCallIfMissed(c.userID, msg.TargetID); ok {
						c.hub.finishMissedCall(missed, "busy")
					}
					c.hub.CancelPendingCall(msg.TargetID, c.userID)
				}

				c.hub.SendDirect(msg.TargetID, HubMessage{
					Type:     "webrtc.signal",
					ChatID:   msg.ChatID,
					TargetID: c.userID, // Отправитель становится target для ответа
					Payload:  msg.Payload,
				})
			}
		}
	}
}

func (c *Client) sendDirect(msg HubMessage) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	select {
	case c.send <- data:
	default:
	}
}

func (c *Client) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		_ = c.conn.Close()
	}()

	for {
		select {
		case message, ok := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}

			if err := c.conn.WriteMessage(websocket.TextMessage, message); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// handleWS — GET /api/v1/ws (апгрейд до WebSocket)
func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	claims, ok := claimsFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}

	var lastMsgID int64
	if sID := r.URL.Query().Get("last_message_id"); sID != "" {
		if val, err := strconv.ParseInt(sID, 10, 64); err == nil && val > 0 {
			lastMsgID = val
		}
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Error("ws.upgrade_failed", "err", err)
		return
	}

	userID := getUserID(claims)
	client := &Client{
		hub:    s.hub,
		st:     s.st,
		claims: claims,
		conn:   conn,
		userID: userID,
		send:   make(chan []byte, 256),
		rooms:  make(map[string]bool),
	}

	s.hub.register <- client

	// Сразу отправляем текущий снимок присутствия подключившемуся клиенту
	snapshot := s.hub.GetPresencesSnapshot()
	if b, err := json.Marshal(HubMessage{
		Type: "presence.snapshot",
		Payload: map[string]any{
			"presences": snapshot,
		},
	}); err == nil {
		select {
		case client.send <- b:
		default:
		}
	}

	// Если передан last_message_id, досылаем пропущенные клиентом сообщения
	if lastMsgID > 0 {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			missed, err := s.st.ListMissedMessagesForUser(ctx, userID, claims.ADGroups, claims.Department, claims.Role, lastMsgID, 200)
			if err != nil {
				slog.Error("ws.gap_sync_failed", "user_id", userID, "since_id", lastMsgID, "err", err)
				return
			}
			for _, m := range missed {
				b, err := json.Marshal(HubMessage{
					Type:    "chat.message",
					ChatID:  m.ChatID.String(),
					TopicID: m.TopicID,
					Payload: map[string]any{
						"message":  m,
						"gap_sync": true,
					},
				})
				if err != nil {
					continue
				}
				select {
				case client.send <- b:
				case <-time.After(500 * time.Millisecond):
					return
				}
			}
		}()
	}

	go client.writePump()
	go client.readPump()
}
