//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// Server serves real-time WebSocket sessions (Bridge or Proxy mode) and
// WebRTC control-plane endpoints (/client_secrets and /sdp).
type Server struct {
	opts              options
	wsPath            string
	clientSecretsPath string
	sdpPath           string

	mu           sync.Mutex
	shuttingDown bool
	conns        map[uint64]context.CancelFunc
	nextConnID   atomic.Uint64
	wg           sync.WaitGroup
}

// New creates a new realtime Server. At least one of WithLiveRunner,
// WithProxyTarget, or WithWebRTCNegotiator must be provided.
func New(opts ...Option) (*Server, error) {
	o := options{
		pathPrefix:      defaultPathPrefix,
		maxMessageBytes: defaultMaxMessageBytes,
		dialTimeout:     defaultDialTimeout,
		writeTimeout:    defaultWriteTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.liveRunner == nil && o.proxyTarget == nil && o.negotiator == nil {
		return nil, errors.New("server/realtime: at least one of live runner, proxy target, or WebRTC negotiator is required")
	}
	return &Server{
		opts:              o,
		wsPath:            o.pathPrefix,
		clientSecretsPath: o.pathPrefix + "/client_secrets",
		sdpPath:           o.pathPrefix + "/sdp",
		conns:             make(map[uint64]context.CancelFunc),
	}, nil
}

// Handler returns the Server as an http.Handler.
func (s *Server) Handler() http.Handler {
	return s
}

// RegisterOnShutdown wires HTTP server shutdown to drain all active WebSocket sessions.
func (s *Server) RegisterOnShutdown(srv *http.Server) {
	if srv == nil {
		return
	}
	srv.RegisterOnShutdown(func() {
		_ = s.Shutdown(context.Background())
	})
}

// ActiveConnections returns the number of currently active WebSocket connections.
func (s *Server) ActiveConnections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// Shutdown rejects new WebSocket upgrades, cancels all active WebSocket sessions,
// and waits until all sessions drain or ctx expires.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.shuttingDown = true
	cancels := make([]context.CancelFunc, 0, len(s.conns))
	for _, cancel := range s.conns {
		cancels = append(cancels, cancel)
	}
	s.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ServeHTTP dispatches incoming requests using exact path matching.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case s.wsPath:
		s.handleWebSocket(w, r)
	case s.clientSecretsPath:
		s.handleClientSecrets(w, r)
	case s.sdpPath:
		s.handleSDP(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (string, bool) {
	if s.opts.authFunc == nil {
		uid := r.URL.Query().Get("user_id")
		if uid == "" {
			uid = "anonymous"
		}
		return uid, true
	}
	uid, err := s.opts.authFunc(r)
	if err != nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", err.Error())
		return "", false
	}
	if uid == "" {
		uid = "anonymous"
	}
	return uid, true
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "WebSocket endpoint requires GET")
		return
	}
	if s.opts.liveRunner == nil && s.opts.proxyTarget == nil {
		writeJSONError(w, http.StatusNotImplemented, "ws_not_configured", "WebSocket mode is not configured on this server")
		return
	}

	userID, ok := s.authenticate(w, r)
	if !ok {
		return
	}

	connCtx, connCancel, connID, accepted := s.registerConn(r.Context())
	if !accepted {
		writeJSONError(w, http.StatusServiceUnavailable, "server_shutting_down", "server is shutting down")
		return
	}
	defer s.unregisterConn(connID, connCancel)

	acceptOpts := &websocket.AcceptOptions{}
	if len(s.opts.originPatterns) > 0 {
		acceptOpts.OriginPatterns = s.opts.originPatterns
	} else {
		acceptOpts.InsecureSkipVerify = true
	}

	conn, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
		return
	}
	conn.SetReadLimit(s.opts.maxMessageBytes)
	defer func() {
		_ = conn.Close(websocket.StatusNormalClosure, "session ended")
	}()

	if s.opts.liveRunner != nil {
		s.serveBridge(connCtx, conn, r, userID)
		return
	}
	s.serveProxy(connCtx, conn, r)
}

func (s *Server) registerConn(parent context.Context) (context.Context, context.CancelFunc, uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shuttingDown {
		return nil, nil, 0, false
	}
	id := s.nextConnID.Add(1)
	ctx, cancel := context.WithCancel(parent)
	s.conns[id] = cancel
	s.wg.Add(1)
	return ctx, cancel, id, true
}

func (s *Server) unregisterConn(id uint64, cancel context.CancelFunc) {
	cancel()
	s.mu.Lock()
	delete(s.conns, id)
	s.mu.Unlock()
	s.wg.Done()
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": msg,
		},
	})
}

func writeWSJSON(ctx context.Context, conn *websocket.Conn, timeout time.Duration, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := conn.Write(wctx, websocket.MessageText, raw); err != nil {
		return fmt.Errorf("write ws frame: %w", err)
	}
	return nil
}
