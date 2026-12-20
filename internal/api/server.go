package api

import (
	"net/http"
	"sync"

	"github.com/aligorov/ligament-chat/internal/store"
)

type Server struct {
	recordingWatches sync.Map
	st               *store.Store
	hub              *Hub
	mux              *http.ServeMux
	dataDir          string
	recorderURL      string
	coreURL          string
}

func NewServer(st *store.Store, hub *Hub, dataDir, recorderURL, coreURL string) *Server {
	s := &Server{
		st:          st,
		hub:         hub,
		mux:         http.NewServeMux(),
		dataDir:     dataDir,
		recorderURL: recorderURL,
		coreURL:     coreURL,
	}
	if hub != nil {
		hub.setCoreURL(coreURL)
		hub.mu.Lock()
		hub.onAnswer = func(ac ActiveCall) { s.watchRecording(ac, true) }
		hub.mu.Unlock()
	}

	s.routes()
	return s
}

func (s *Server) routes() {
	// Healthcheck
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{
			"status":   "ok",
			"service":  "ligament-chat",
			"core_url": s.coreURL,
		})
	})

	// Core Trust handshake
	s.mux.HandleFunc("POST /api/v1/auth/trust", s.handleRegisterTrust)

	// WebSocket Gateway
	s.mux.Handle("GET /api/v1/ws", s.authMiddleware(http.HandlerFunc(s.handleWS)))

	// Chats & Topics
	s.mux.Handle("GET /api/v1/chats", s.authMiddleware(http.HandlerFunc(s.handleListChats)))
	s.mux.Handle("POST /api/v1/chats", s.authMiddleware(http.HandlerFunc(s.handleCreateChat)))
	s.mux.Handle("GET /api/v1/chats/{id}", s.authMiddleware(http.HandlerFunc(s.handleGetChat)))
	s.mux.Handle("DELETE /api/v1/chats/{id}", s.authMiddleware(http.HandlerFunc(s.handleDeleteChat)))
	s.mux.Handle("GET /api/v1/chats/{id}/members", s.authMiddleware(http.HandlerFunc(s.handleListMembers)))
	s.mux.Handle("POST /api/v1/chats/{id}/members", s.authMiddleware(http.HandlerFunc(s.handleAddMember)))
	s.mux.Handle("PUT /api/v1/chats/{id}/members/{user_id}", s.authMiddleware(http.HandlerFunc(s.handleUpdateMember)))
	s.mux.Handle("DELETE /api/v1/chats/{id}/members/{user_id}", s.authMiddleware(http.HandlerFunc(s.handleRemoveMember)))
	s.mux.Handle("GET /api/v1/chats/{id}/topics", s.authMiddleware(http.HandlerFunc(s.handleListTopics)))
	s.mux.Handle("POST /api/v1/chats/{id}/topics", s.authMiddleware(http.HandlerFunc(s.handleCreateTopic)))
	s.mux.Handle("PATCH /api/v1/chats/{id}/topics/{topic_id}", s.authMiddleware(http.HandlerFunc(s.handleUpdateTopic)))
	s.mux.Handle("PUT /api/v1/chats/{id}/topics/{topic_id}", s.authMiddleware(http.HandlerFunc(s.handleUpdateTopic)))
	s.mux.Handle("DELETE /api/v1/chats/{id}/topics/{topic_id}", s.authMiddleware(http.HandlerFunc(s.handleDeleteTopic)))
	s.mux.Handle("GET /api/v1/chats/{id}/messages", s.authMiddleware(http.HandlerFunc(s.handleListMessages)))
	s.mux.Handle("POST /api/v1/chats/{id}/messages", s.authMiddleware(http.HandlerFunc(s.handleSendMessage)))
	s.mux.Handle("PUT /api/v1/chats/{id}/messages/{msg_id}", s.authMiddleware(http.HandlerFunc(s.handleEditMessage)))
	s.mux.Handle("DELETE /api/v1/chats/{id}/messages/{msg_id}", s.authMiddleware(http.HandlerFunc(s.handleDeleteMessage)))
	s.mux.Handle("POST /api/v1/chats/{id}/read", s.authMiddleware(http.HandlerFunc(s.handleReadPointer)))

	// WebRTC Calls
	s.mux.Handle("POST /api/v1/calls/start", s.authMiddleware(http.HandlerFunc(s.handleStartCall)))
	s.mux.Handle("POST /api/v1/calls/{id}/status", s.authMiddleware(http.HandlerFunc(s.handleCallStatus)))
	s.mux.Handle("POST /api/v1/calls/{id}/record", s.authMiddleware(http.HandlerFunc(s.handleToggleRecording)))
	s.mux.Handle("GET /api/v1/calls/{id}/record", s.authMiddleware(http.HandlerFunc(s.handleRecordingState)))
	s.mux.Handle("GET /api/v1/recording-sessions/{id}", s.authMiddleware(http.HandlerFunc(s.handleGetCallRecording)))

	// Attachments
	s.mux.Handle("POST /api/v1/attachments/upload", s.authMiddleware(http.HandlerFunc(s.handleUploadAttachment)))
	s.mux.Handle("GET /api/v1/attachments/{id}/download", s.authMiddleware(http.HandlerFunc(s.handleDownloadAttachment)))

	// Presence & Statuses
	s.mux.Handle("GET /api/v1/presence", s.authMiddleware(http.HandlerFunc(s.handleGetPresence)))
	s.mux.Handle("PUT /api/v1/presence", s.authMiddleware(http.HandlerFunc(s.handleUpdatePresence)))
	s.mux.Handle("POST /api/v1/presence", s.authMiddleware(http.HandlerFunc(s.handleUpdatePresence)))
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// CORS headers for native apps / desktop
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Requested-With")

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	s.mux.ServeHTTP(w, r)
}
