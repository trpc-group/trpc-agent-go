//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	tmcp "trpc.group/trpc-go/trpc-mcp-go"
)

type cleanupServer struct {
	server         *tmcp.Server
	remote         *httptest.Server
	mu             sync.Mutex
	deletes        []string
	headers        []http.Header
	status         int
	block          bool
	failCall       atomic.Bool
	failList       atomic.Bool
	initCount      atomic.Int32
	failInitialize atomic.Int32
}

func newCleanupServer(t *testing.T, stateless bool) *cleanupServer {
	t.Helper()
	s := &cleanupServer{server: tmcp.NewServer("cleanup-test", "1",
		tmcp.WithStatelessMode(stateless), tmcp.WithPostSSEEnabled(false),
		tmcp.WithGetSSEEnabled(false), tmcp.WithServerPath("/custom/mcp"))}
	s.server.RegisterTool(tmcp.NewTool("echo"),
		func(context.Context, *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
			return tmcp.NewTextResult("ok"), nil
		})
	handler := s.server.HTTPHandler()
	s.remote = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			s.mu.Lock()
			s.deletes = append(s.deletes, r.Header.Get("Mcp-Session-Id"))
			s.headers = append(s.headers, r.Header.Clone())
			s.mu.Unlock()
			if s.block {
				<-r.Context().Done()
				return
			}
			if s.status != 0 {
				w.WriteHeader(s.status)
				return
			}
		}
		if r.Method == http.MethodPost {
			var req struct{ Method string }
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			_ = json.Unmarshal(body, &req)
			if req.Method == "initialize" {
				if s.initCount.Add(1) == s.failInitialize.Load() {
					// A failed handshake with a session ID belongs to SDK cleanup.
					w.Header().Set("Mcp-Session-Id", "failed-initialize")
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":123}}`))
					return
				}
			}
			if (req.Method == "tools/call" && s.failCall.CompareAndSwap(true, false)) ||
				(req.Method == "tools/list" && s.failList.CompareAndSwap(true, false)) {
				http.Error(w, "Session not found or expired", http.StatusNotFound)
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(s.remote.Close)
	return s
}

func (s *cleanupServer) deleted() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.deletes...)
}

func (s *cleanupServer) toolSet(opts ...ToolSetOption) *ToolSet {
	return NewMCPToolSet(ConnectionConfig{Transport: "streamable_http",
		ServerURL: s.remote.URL + s.server.Path()},
		append([]ToolSetOption{WithMCPOptions(tmcp.WithClientGetSSEEnabled(false))}, opts...)...)
}

func (s *cleanupServer) listStatus(t *testing.T, id string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, s.remote.URL+s.server.Path(),
		strings.NewReader(`{"jsonrpc":"2.0","id":100,"method":"tools/list"}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Session-Id", id)
	resp, err := s.remote.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	return resp.StatusCode
}

func TestToolSet_SessionTermination(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options []ToolSetOption
		enabled bool
	}{
		{name: "default"},
		{name: "zero", options: []ToolSetOption{WithSessionTermination(0)}},
		{name: "negative", options: []ToolSetOption{WithSessionTermination(-time.Second)}},
		{name: "enabled", options: []ToolSetOption{WithSessionTermination(time.Second)}, enabled: true},
		{name: "disabled by later option", options: []ToolSetOption{WithSessionTermination(time.Second), WithSessionTermination(0)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCleanupServer(t, false)
			ts := s.toolSet(tc.options...)
			t.Cleanup(func() { _ = ts.Close() })
			require.NoError(t, ts.Init(context.Background()))
			client := ts.sessionManager.client.(tmcp.SessionClient)
			id := client.GetSessionID()
			require.NotEmpty(t, id)
			require.Equal(t, http.StatusOK, s.listStatus(t, id))
			require.NoError(t, ts.Close())
			require.NoError(t, ts.Close())
			require.Equal(t, tmcp.StateDisconnected, client.GetState())
			if tc.enabled {
				require.Equal(t, []string{id}, s.deleted())
				require.Equal(t, http.StatusNotFound, s.listStatus(t, id))
			} else {
				require.Empty(t, s.deleted())
				require.Equal(t, http.StatusOK, s.listStatus(t, id))
			}
		})
	}
}

func TestToolSet_SessionTerminationStateless(t *testing.T) {
	s := newCleanupServer(t, true)
	ts := s.toolSet(WithSessionTermination(time.Second))
	require.NoError(t, ts.Init(context.Background()))
	client := ts.sessionManager.client.(tmcp.SessionClient)
	require.Empty(t, client.GetSessionID())
	require.NoError(t, ts.Close())
	require.Equal(t, tmcp.StateDisconnected, client.GetState())
	require.Empty(t, s.deleted())
}

func TestToolSet_SessionTerminationReconnect(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		block   bool
		enabled bool
	}{
		{name: "default"},
		{name: "success", enabled: true},
		{name: "unsupported DELETE", status: 405, enabled: true},
		{name: "server error", status: 500, enabled: true},
		{name: "timeout", block: true, enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCleanupServer(t, false)
			s.status, s.block = tc.status, tc.block
			opts := []ToolSetOption{WithSessionReconnect(1), WithMCPOptions(tmcp.WithSimpleRetry(3))}
			if tc.enabled {
				opts = append(opts, WithSessionTermination(50*time.Millisecond))
			}
			ts := s.toolSet(opts...)
			t.Cleanup(func() { _ = ts.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, ts.Init(ctx))
			old := ts.sessionManager.client.(tmcp.SessionClient)
			oldID := old.GetSessionID()
			tools := ts.Tools(ctx)
			require.Len(t, tools, 1)
			s.failCall.Store(true)
			_, err := tools[0].(tool.CallableTool).Call(ctx, []byte(`{}`))
			require.NoError(t, err)
			require.Equal(t, tmcp.StateDisconnected, old.GetState())
			next := ts.sessionManager.client.(tmcp.SessionClient)
			nextID := next.GetSessionID()
			require.NotEqual(t, oldID, nextID)
			require.Equal(t, http.StatusOK, s.listStatus(t, nextID))
			if tc.enabled {
				require.Equal(t, []string{oldID}, s.deleted())
			} else {
				require.Empty(t, s.deleted())
			}
			require.NoError(t, ts.Close())
			require.NoError(t, ts.Close())
			require.Equal(t, tmcp.StateDisconnected, next.GetState())
			if tc.enabled {
				require.Equal(t, []string{oldID, nextID}, s.deleted())
				if tc.status == 0 && !tc.block {
					require.Equal(t, http.StatusNotFound, s.listStatus(t, oldID))
					require.Equal(t, http.StatusNotFound, s.listStatus(t, nextID))
				}
			}
		})
	}
}

type cleanupRequestHandler func(context.Context, *http.Client, *http.Request) (*http.Response, error)

func (h cleanupRequestHandler) Handle(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	return h(ctx, client, req)
}

func TestToolSet_SessionTerminationHTTPOptions(t *testing.T) {
	s := newCleanupServer(t, false)
	var handled atomic.Int32
	var deadlines atomic.Int32
	ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: s.remote.URL + "/ignored",
		Headers: map[string]string{"X-Static": "static", "X-Override": "original"}},
		WithSessionTermination(time.Second), WithSessionReconnect(1),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false), tmcp.WithClientPath(s.server.Path()),
			tmcp.WithServiceName("cleanup-service"), tmcp.WithHTTPReqHandlerOption("cleanup-option"),
			tmcp.WithHTTPHeaders(http.Header{"X-Override": []string{"override"}, "X-Static": []string{"static"}}),
			tmcp.WithHTTPBeforeRequest(func(ctx context.Context, req *http.Request) error {
				req.Header.Set("X-Hook", "applied")
				if token, ok := ctx.Value(dynamicHeaderContextKey{}).(string); ok {
					req.Header.Set("X-Dynamic", token)
				}
				if req.Method == http.MethodDelete {
					if _, ok := ctx.Deadline(); ok {
						deadlines.Add(1)
					}
				}
				return nil
			}),
			tmcp.WithHTTPReqHandler(cleanupRequestHandler(func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodDelete {
					handled.Add(1)
				}
				req.Header.Set("X-Handler", "applied")
				return client.Do(req.WithContext(ctx))
			}))))
	t.Cleanup(func() { _ = ts.Close() })
	initCtx := context.WithValue(context.Background(), dynamicHeaderContextKey{}, "init-token")
	require.NoError(t, ts.Init(initCtx))
	s.failCall.Store(true)
	callCtx := context.WithValue(context.Background(), dynamicHeaderContextKey{}, "call-token")
	_, err := ts.Tools(callCtx)[0].(tool.CallableTool).Call(callCtx, []byte(`{}`))
	require.NoError(t, err)
	require.NoError(t, ts.Close())
	require.Equal(t, int32(2), handled.Load())
	require.Equal(t, int32(2), deadlines.Load())
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Len(t, s.headers, 2)
	for _, h := range s.headers {
		require.Equal(t, "static", h.Get("X-Static"))
		require.Equal(t, "override", h.Get("X-Override"))
		require.Equal(t, "applied", h.Get("X-Hook"))
		require.Equal(t, "applied", h.Get("X-Handler"))
	}
	require.Equal(t, "call-token", s.headers[0].Get("X-Dynamic"))
	require.Empty(t, s.headers[1].Get("X-Dynamic"), "Close must not retain a previous context's credentials")
}

type cleanupSessionClient struct {
	*stubConnector
	id        string
	terminate func(context.Context) error
}

func (c *cleanupSessionClient) GetSessionID() string                       { return c.id }
func (c *cleanupSessionClient) TerminateSession(ctx context.Context) error { return c.terminate(ctx) }

func TestToolSet_SessionTerminationWarning(t *testing.T) {
	for _, cause := range []error{nil, errors.New("cleanup auth unavailable"), errors.New("HTTP 500"), context.DeadlineExceeded} {
		t.Run(fmt.Sprint(cause), func(t *testing.T) {
			core, observed := observer.New(zapcore.InfoLevel)
			original := log.ContextDefault
			log.ContextDefault = zap.New(core).Sugar()
			t.Cleanup(func() { log.ContextDefault = original })
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable_http"}, WithSessionTermination(time.Second))
			closed := 0
			ts.sessionManager.client = &cleanupSessionClient{
				stubConnector: &stubConnector{closeFn: func() error { closed++; return nil }},
				id:            "remote",
				terminate:     func(context.Context) error { return cause },
			}
			ts.sessionManager.connected, ts.sessionManager.initialized = true, true
			require.NoError(t, ts.Close(), "remote errors must not change the local close result")
			require.NoError(t, ts.Close())
			require.Equal(t, 1, closed)
			entries := observed.FilterMessageSnippet("Failed to terminate MCP session during client cleanup").All()
			if cause == nil {
				require.Empty(t, entries)
			} else {
				require.Len(t, entries, 1)
				require.Equal(t, zapcore.WarnLevel, entries[0].Level)
				require.Contains(t, entries[0].Message, cause.Error())
			}
		})
	}
}

func TestToolSet_SessionTerminationCapabilitiesAndCloseErrors(t *testing.T) {
	for _, tc := range []struct {
		name, transport, id string
		capability          bool
		wantTermination     bool
	}{
		{name: "stdio", transport: "stdio", id: "local", capability: true},
		{name: "SSE", transport: "sse", id: "sse-id", capability: true},
		{name: "no session capability", transport: "streamable"},
		{name: "no ID", transport: "streamable", capability: true},
		{name: "session", transport: "streamable", capability: true, id: "remote", wantTermination: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := NewMCPToolSet(ConnectionConfig{Transport: tc.transport}, WithSessionTermination(time.Second))
			closed, terminated := 0, 0
			closeCause := &net.OpError{Op: "close", Err: errors.New("local failure")}
			stub := &stubConnector{closeFn: func() error { closed++; return closeCause }}
			var client tmcp.Connector = stub
			if tc.capability {
				client = &cleanupSessionClient{stubConnector: stub, id: tc.id,
					terminate: func(ctx context.Context) error { terminated++; return context.DeadlineExceeded }}
			}
			ts.sessionManager.client = client
			ts.sessionManager.connected, ts.sessionManager.initialized = true, true
			err := ts.Close()
			require.ErrorIs(t, err, closeCause)
			var opErr *net.OpError
			require.ErrorAs(t, err, &opErr)
			require.Same(t, closeCause, opErr)
			require.Contains(t, err.Error(), "failed to close MCP session: failed to close MCP client:")
			require.NoError(t, ts.Close())
			require.Equal(t, 1, closed)
			if tc.wantTermination {
				require.Equal(t, 1, terminated)
			} else {
				require.Zero(t, terminated)
			}
		})
	}
}

func TestToolSet_SessionTerminationInitializationFailure(t *testing.T) {
	for _, failAt := range []int32{1, 2} {
		t.Run(fmt.Sprint(failAt), func(t *testing.T) {
			s := newCleanupServer(t, false)
			s.failInitialize.Store(failAt)
			ts := s.toolSet(WithSessionTermination(time.Second), WithSessionReconnect(1))
			if failAt == 1 {
				require.Error(t, ts.Init(context.Background()))
			} else {
				require.NoError(t, ts.Init(context.Background()))
				s.failCall.Store(true)
				_, err := ts.Tools(context.Background())[0].(tool.CallableTool).Call(context.Background(), []byte(`{}`))
				require.Error(t, err)
				require.Contains(t, err.Error(), "404", "reconnect must return the original operation error")
			}
			require.NoError(t, ts.Close())
			require.Nil(t, ts.sessionManager.client)
			ids := s.deleted()
			require.Len(t, ids, int(failAt))
			require.Equal(t, "failed-initialize", ids[len(ids)-1])
		})
	}
}

func TestToolSet_SessionTerminationHTTPFactory(t *testing.T) {
	s := newCleanupServer(t, false)
	original := tmcp.NewHTTPReqHandler
	t.Cleanup(func() { tmcp.NewHTTPReqHandler = original })
	var services []string
	var options [][]tmcp.HTTPReqHandlerOption
	var deletes atomic.Int32
	// This test alone supplies the SDK's existing factory extension point.
	tmcp.NewHTTPReqHandler = func(service string, opts ...tmcp.HTTPReqHandlerOption) tmcp.HTTPReqHandler {
		services = append(services, service)
		options = append(options, opts)
		return cleanupRequestHandler(func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodDelete {
				deletes.Add(1)
			}
			return client.Do(req.WithContext(ctx))
		})
	}
	ts := s.toolSet(WithSessionTermination(time.Second), WithSessionReconnect(1),
		WithMCPOptions(tmcp.WithServiceName("cleanup-service"), tmcp.WithHTTPReqHandlerOption("factory-option")))
	t.Cleanup(func() { _ = ts.Close() })
	require.NoError(t, ts.Init(context.Background()))
	s.failCall.Store(true)
	_, err := ts.Tools(context.Background())[0].(tool.CallableTool).Call(context.Background(), []byte(`{}`))
	require.NoError(t, err)
	require.NoError(t, ts.Close())
	require.Equal(t, []string{"cleanup-service", "cleanup-service"}, services)
	require.Len(t, options, 2)
	for _, opts := range options {
		require.Contains(t, opts, "factory-option")
	}
	require.Equal(t, int32(2), deletes.Load())
}

func TestToolSet_SessionTerminationHookFailure(t *testing.T) {
	s := newCleanupServer(t, false)
	var attempts atomic.Int32
	ts := s.toolSet(WithSessionTermination(time.Second), WithMCPOptions(
		tmcp.WithHTTPBeforeRequest(func(_ context.Context, req *http.Request) error {
			if req.Method == http.MethodDelete {
				attempts.Add(1)
				return errors.New("cleanup auth unavailable")
			}
			return nil
		})))
	require.NoError(t, ts.Init(context.Background()))
	client := ts.sessionManager.client
	require.NoError(t, ts.Close())
	require.NoError(t, ts.Close())
	require.Equal(t, tmcp.StateDisconnected, client.GetState())
	require.Equal(t, int32(1), attempts.Load())
	require.Empty(t, s.deleted())
}

func TestToolSet_SessionTerminationReconnectCancellation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		cancel  bool
	}{
		{name: "caller cancellation", timeout: time.Second, cancel: true},
		{name: "earlier caller deadline", timeout: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCleanupServer(t, false)
			started := make(chan context.Context, 1)
			finished := make(chan error, 1)
			ts := s.toolSet(WithSessionTermination(2*time.Second), WithSessionReconnect(1), WithMCPOptions(
				tmcp.WithHTTPReqHandler(cleanupRequestHandler(func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodDelete {
						started <- ctx
						<-ctx.Done()
						finished <- ctx.Err()
						return nil, ctx.Err()
					}
					return client.Do(req.WithContext(ctx))
				}))))
			require.NoError(t, ts.Init(context.Background()))
			old := ts.sessionManager.client
			tools := ts.Tools(context.Background())
			s.failCall.Store(true)
			ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), dynamicHeaderContextKey{}, "reconnect-token"), tc.timeout)
			defer cancel()
			result := make(chan error, 1)
			go func() { _, err := tools[0].(tool.CallableTool).Call(ctx, []byte(`{}`)); result <- err }()
			select {
			case cleanupCtx := <-started:
				require.Equal(t, "reconnect-token", cleanupCtx.Value(dynamicHeaderContextKey{}))
				deadline, _ := ctx.Deadline()
				cleanupDeadline, _ := cleanupCtx.Deadline()
				require.Equal(t, deadline, cleanupDeadline)
				if tc.cancel {
					cancel()
				}
			case <-time.After(3 * time.Second):
				t.Fatal("cleanup did not start")
			}
			select {
			case err := <-result:
				require.Error(t, err)
				require.Contains(t, err.Error(), "404", "reconnect failure preserves the original operation error")
			case <-time.After(3 * time.Second):
				t.Fatal("cancellation did not release reconnect")
			}
			if tc.cancel {
				require.ErrorIs(t, <-finished, context.Canceled)
			} else {
				require.ErrorIs(t, <-finished, context.DeadlineExceeded)
			}
			require.Equal(t, tmcp.StateDisconnected, old.GetState())
			require.NoError(t, ts.Close())
		})
	}
}

func TestToolSet_SessionTerminationConcurrentClose(t *testing.T) {
	ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable"}, WithSessionTermination(time.Second))
	var terminated, closed atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	ts.sessionManager.client = &cleanupSessionClient{stubConnector: &stubConnector{
		closeFn: func() error { closed.Add(1); return fmt.Errorf("benign: %w", os.ErrProcessDone) },
	}, id: "remote", terminate: func(ctx context.Context) error {
		terminated.Add(1)
		close(started)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	ts.sessionManager.connected, ts.sessionManager.initialized = true, true
	results := make(chan error, 8)
	go func() { results <- ts.Close() }()
	<-started
	for i := 0; i < 7; i++ {
		go func() { results <- ts.Close() }()
	}
	require.Zero(t, closed.Load(), "local close must wait for termination to finish")
	close(release)
	for i := 0; i < 8; i++ {
		require.NoError(t, <-results)
	}
	require.Equal(t, int32(1), terminated.Load())
	require.Equal(t, int32(1), closed.Load())
}

func TestToolSet_SessionTerminationWaitsForInFlightCall(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	server := tmcp.NewServer("in-flight-cleanup", "1", tmcp.WithStatelessMode(false),
		tmcp.WithPostSSEEnabled(false), tmcp.WithGetSSEEnabled(false))
	server.RegisterTool(tmcp.NewTool("echo"), func(ctx context.Context, _ *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
		close(started)
		select {
		case <-release:
			return tmcp.NewTextResult("ok"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	remote := httptest.NewServer(server.HTTPHandler())
	t.Cleanup(remote.Close)
	var attempts atomic.Int32
	var released, earlyCleanup atomic.Bool
	cleanupStarted := make(chan struct{})
	ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + server.Path()},
		WithSessionTermination(time.Second), WithMCPOptions(tmcp.WithClientGetSSEEnabled(false),
			tmcp.WithHTTPReqHandler(cleanupRequestHandler(func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodDelete {
					attempts.Add(1)
					if !released.Load() {
						earlyCleanup.Store(true)
					}
					close(cleanupStarted)
				}
				return client.Do(req.WithContext(ctx))
			}))))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, ts.Init(ctx))
	client := ts.sessionManager.client
	callable := ts.Tools(ctx)[0].(tool.CallableTool)
	called := make(chan error, 1)
	go func() { _, err := callable.Call(ctx, []byte(`{}`)); called <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("call did not start")
	}
	closed := make(chan error, 1)
	go func() { closed <- ts.Close() }()
	select {
	case <-cleanupStarted:
		t.Fatal("cleanup raced an in-flight call")
	case <-time.After(20 * time.Millisecond):
	}
	released.Store(true)
	close(release)
	select {
	case err := <-called:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("call did not complete")
	}
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("close did not complete")
	}
	require.False(t, earlyCleanup.Load(), "cleanup must wait for the in-flight call to be released")
	require.Equal(t, int32(1), attempts.Load())
	require.Equal(t, tmcp.StateDisconnected, client.GetState())
	sessions, err := server.GetActiveSessions()
	require.NoError(t, err)
	require.Empty(t, sessions)
}

func TestToolSet_SessionTerminationConcurrentCloseTimeout(t *testing.T) {
	const timeout = 40 * time.Millisecond
	s := newCleanupServer(t, false)
	started := make(chan context.Context, 1)
	var attempts atomic.Int32
	ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: s.remote.URL + s.server.Path(),
		Timeout: 5 * time.Second}, WithSessionTermination(timeout), WithMCPOptions(
		tmcp.WithClientGetSSEEnabled(false),
		tmcp.WithHTTPReqHandler(cleanupRequestHandler(func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodDelete {
				attempts.Add(1)
				started <- ctx
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return client.Do(req.WithContext(ctx))
		}))))
	t.Cleanup(func() { _ = ts.Close() })
	require.NoError(t, ts.Init(context.Background()))
	client := ts.sessionManager.client
	results := make(chan error, 8)
	begin := time.Now()
	go func() { results <- ts.Close() }()
	var cleanupCtx context.Context
	select {
	case cleanupCtx = <-started:
	case <-time.After(time.Second):
		t.Fatal("cleanup did not start")
	}
	deadline, ok := cleanupCtx.Deadline()
	require.True(t, ok)
	require.False(t, deadline.Before(begin.Add(timeout)))
	require.False(t, deadline.After(time.Now().Add(timeout)), "cleanup must use its own timeout, not ConnectionConfig.Timeout")
	for i := 0; i < 7; i++ {
		go func() { results <- ts.Close() }()
	}
	for i := 0; i < 8; i++ {
		select {
		case err := <-results:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("cleanup timeout did not release concurrent Close calls")
		}
	}
	require.ErrorIs(t, cleanupCtx.Err(), context.DeadlineExceeded)
	require.Equal(t, int32(1), attempts.Load())
	require.Equal(t, tmcp.StateDisconnected, client.GetState())
}

func TestToolSet_SessionTerminationCancelsGetStream(t *testing.T) {
	for _, outcome := range []string{"success", "unsupported", "timeout"} {
		t.Run(outcome, func(t *testing.T) {
			s := newCleanupServer(t, false)
			getStarted := make(chan context.Context, 2)
			getFinished := make(chan struct{}, 2)
			var attempts atomic.Int32
			ts := s.toolSet(WithSessionTermination(40*time.Millisecond), WithSessionReconnect(1), WithMCPOptions(
				tmcp.WithClientGetSSEEnabled(true),
				tmcp.WithHTTPReqHandler(cleanupRequestHandler(func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
					switch req.Method {
					case http.MethodGet:
						getStarted <- ctx
						<-ctx.Done()
						getFinished <- struct{}{}
						return nil, ctx.Err()
					case http.MethodDelete:
						attempts.Add(1)
						if outcome == "unsupported" {
							return mcpHTTPResponse(http.StatusMethodNotAllowed, ""), nil
						}
						if outcome == "timeout" {
							<-ctx.Done()
							return nil, ctx.Err()
						}
					}
					return client.Do(req.WithContext(ctx))
				}))))
			t.Cleanup(func() { _ = ts.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, ts.Init(ctx))
			awaitGet := func() context.Context {
				t.Helper()
				select {
				case getCtx := <-getStarted:
					return getCtx
				case <-ctx.Done():
					t.Fatal("GET stream did not start")
					return nil
				}
			}
			awaitGetClose := func(getCtx context.Context) {
				t.Helper()
				select {
				case <-getFinished:
					require.ErrorIs(t, getCtx.Err(), context.Canceled)
				case <-ctx.Done():
					t.Fatal("retired GET stream did not stop")
				}
			}
			oldGetCtx := awaitGet()
			s.failCall.Store(true)
			_, err := ts.Tools(ctx)[0].(tool.CallableTool).Call(ctx, []byte(`{}`))
			require.NoError(t, err)
			awaitGetClose(oldGetCtx)
			newGetCtx := awaitGet()
			require.NoError(t, newGetCtx.Err(), "replacement stream must remain live")
			require.NoError(t, ts.Close())
			awaitGetClose(newGetCtx)
			require.NoError(t, ts.Close())
			require.Equal(t, int32(2), attempts.Load())
		})
	}
}

func TestToolSet_SessionTerminationCloseDuringReconnect(t *testing.T) {
	s := newCleanupServer(t, false)
	started, release := make(chan struct{}), make(chan struct{})
	var attempts atomic.Int32
	var firstDeleteFinished atomic.Bool
	var mu sync.Mutex
	var ids []string
	ts := s.toolSet(WithSessionTermination(time.Second), WithSessionReconnect(1), WithMCPOptions(
		tmcp.WithHTTPReqHandler(cleanupRequestHandler(func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodDelete {
				mu.Lock()
				ids = append(ids, req.Header.Get("Mcp-Session-Id"))
				mu.Unlock()
				if attempts.Add(1) == 1 {
					defer firstDeleteFinished.Store(true)
					close(started)
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
			}
			return client.Do(req.WithContext(ctx))
		}))))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, ts.Init(ctx))
	old := ts.sessionManager.client.(tmcp.SessionClient)
	oldID := old.GetSessionID()
	callable := ts.Tools(ctx)[0].(tool.CallableTool)
	s.failCall.Store(true)
	called := make(chan error, 1)
	go func() { _, err := callable.Call(ctx, []byte(`{}`)); called <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("reconnect cleanup did not start")
	}
	type closeResult struct {
		err                 error
		firstDeleteFinished bool
	}
	closed := make(chan closeResult, 1)
	go func() {
		err := ts.Close()
		closed <- closeResult{err: err, firstDeleteFinished: firstDeleteFinished.Load()}
	}()
	select {
	case result := <-closed:
		t.Fatalf("Close bypassed the retiring-client owner: %v", result.err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	select {
	case result := <-closed:
		require.NoError(t, result.err)
		require.True(t, result.firstDeleteFinished, "Close must wait for the retiring client's DELETE to finish")
	case <-ctx.Done():
		t.Fatal("Close did not finish after reconnect")
	}
	select {
	case <-called:
		// The replacement can close before the retried call acquires its read lock.
	case <-ctx.Done():
		t.Fatal("concurrent call did not finish")
	}
	require.NoError(t, ts.Close())
	require.Equal(t, tmcp.StateDisconnected, old.GetState())
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, ids, 2)
	require.Equal(t, oldID, ids[0])
	require.NotEqual(t, ids[0], ids[1])
	require.Equal(t, []string{ids[0], ids[1]}, s.deleted())
	require.Equal(t, int32(2), s.initCount.Load())
	require.Nil(t, ts.sessionManager.client)
}

// cleanupRecoveryContextKey selects a delayed recovery through the existing
// context logging callback, after the failed operation releases its read lock.
type cleanupRecoveryContextKey struct{}

func TestToolSet_SessionTerminationDelayedReconnect(t *testing.T) {
	for _, operation := range []string{"call", "list"} {
		for _, tc := range []struct {
			name             string
			timeout          time.Duration
			replacementFails bool
			maxAttempts      int
			gateAttempt      int
		}{
			{name: "default", maxAttempts: 1, gateAttempt: 1},
			{name: "zero", maxAttempts: 1, gateAttempt: 1},
			{name: "negative", timeout: -time.Second, maxAttempts: 1, gateAttempt: 1},
			{name: "enabled", timeout: time.Second, maxAttempts: 1, gateAttempt: 1},
			{name: "replacement also fails", timeout: time.Second, replacementFails: true, maxAttempts: 1, gateAttempt: 1},
			{name: "last remaining attempt", timeout: time.Second, replacementFails: true, maxAttempts: 2, gateAttempt: 2},
		} {
			t.Run(operation+"/"+tc.name, func(t *testing.T) {
				s := newCleanupServer(t, false)
				opts := []ToolSetOption{WithSessionReconnect(tc.maxAttempts)}
				if tc.name != "default" {
					opts = append(opts, WithSessionTermination(tc.timeout))
				}
				ts := s.toolSet(opts...)
				t.Cleanup(func() { _ = ts.Close() })
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				require.NoError(t, ts.Init(ctx))
				callable := ts.Tools(ctx)[0].(tool.CallableTool)
				oldID := ts.sessionManager.client.(tmcp.SessionClient).GetSessionID()
				started, release := make(chan struct{}), make(chan struct{})
				done := make(chan struct{})
				var once sync.Once
				var recoveryCalls atomic.Int32
				var recovered atomic.Int32
				original := log.DebugfContext
				log.DebugfContext = func(ctx context.Context, format string, args ...any) {
					if ctx.Value(cleanupRecoveryContextKey{}) == true && strings.HasPrefix(format, "Session reconnection successful") && recovered.Add(1) < int32(tc.gateAttempt) {
						if operation == "call" {
							s.failCall.Store(true)
						} else {
							s.failList.Store(true)
						}
					}
					if ctx.Value(cleanupRecoveryContextKey{}) == true && strings.HasPrefix(format, "Session expired error detected") && recoveryCalls.Add(1) == int32(tc.gateAttempt) {
						once.Do(func() {
							close(started)
							select {
							case <-release:
							case <-ctx.Done():
							}
						})
					}
					original(ctx, format, args...)
				}
				t.Cleanup(func() {
					cancel()
					<-done
					log.DebugfContext = original
				})
				if operation == "call" {
					s.failCall.Store(true)
				} else {
					s.failList.Store(true)
				}
				delayed := make(chan error, 1)
				go func() {
					defer close(done)
					delayedCtx := context.WithValue(ctx, cleanupRecoveryContextKey{}, true)
					if operation == "call" {
						_, err := callable.Call(delayedCtx, []byte(`{}`))
						delayed <- err
					} else {
						delayed <- ts.Init(delayedCtx)
					}
				}()
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal("delayed recovery did not reach the gate")
				}
				// This call fails on the same old client, completes its own
				// reconnect, and uses the replacement before recovery resumes.
				s.failCall.Store(true)
				_, err := callable.Call(ctx, []byte(`{}`))
				require.NoError(t, err)
				retiredIDs := s.deleted()
				replacementID := ts.sessionManager.client.(tmcp.SessionClient).GetSessionID()
				require.NotEqual(t, oldID, replacementID)
				require.Equal(t, http.StatusOK, s.listStatus(t, replacementID))
				if tc.replacementFails {
					if operation == "call" {
						s.failCall.Store(true)
					} else {
						s.failList.Store(true)
					}
				}
				close(release)
				select {
				case err := <-delayed:
					require.NoError(t, err)
				case <-ctx.Done():
					t.Fatal("delayed recovery did not complete")
				}
				currentID := ts.sessionManager.client.(tmcp.SessionClient).GetSessionID()
				if tc.timeout > 0 && !tc.replacementFails {
					require.Equal(t, replacementID, currentID, "an old failure must reuse the healthy replacement")
					require.Equal(t, int32(tc.gateAttempt+1), s.initCount.Load())
					require.Equal(t, []string{oldID}, s.deleted())
					require.Equal(t, http.StatusOK, s.listStatus(t, replacementID))
				} else {
					require.NotEqual(t, replacementID, currentID)
					require.Equal(t, int32(tc.gateAttempt+2), s.initCount.Load())
					if tc.timeout > 0 {
						require.Equal(t, append(append([]string(nil), retiredIDs...), replacementID), s.deleted(), "a failure on the replacement can still retire it")
					} else {
						require.Empty(t, s.deleted())
						require.Equal(t, http.StatusOK, s.listStatus(t, replacementID), "disabled cleanup preserves local-only reconnect behavior")
					}
				}
				_, err = callable.Call(ctx, []byte(`{}`))
				require.NoError(t, err)
				require.NoError(t, ts.Close())
				require.NoError(t, ts.Close())
				if tc.timeout > 0 {
					want := append([]string(nil), retiredIDs...)
					if tc.replacementFails {
						want = append(want, replacementID)
					}
					want = append(want, currentID)
					require.Equal(t, want, s.deleted())
					sessions, err := s.server.GetActiveSessions()
					require.NoError(t, err)
					require.Empty(t, sessions)
				}
			})
		}
	}
}

// Repeated replacements between a failed RPC and recovery must not make the
// operation retry indefinitely even though reuse preserves reconnect attempts.
func TestToolSet_SessionTerminationReuseRetryLimit(t *testing.T) {
	for _, operation := range []string{"call", "list"} {
		for _, maxAttempts := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/%d", operation, maxAttempts), func(t *testing.T) {
				s := newCleanupServer(t, false)
				ts := s.toolSet(WithSessionTermination(time.Second), WithSessionReconnect(maxAttempts))
				t.Cleanup(func() { _ = ts.Close() })
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				require.NoError(t, ts.Init(ctx))
				callable := ts.Tools(ctx)[0].(tool.CallableTool)
				recoveryCalls, reuseRetries := 0, 0
				var replacementErr error
				failOperation := func() {
					if operation == "call" {
						s.failCall.Store(true)
					} else {
						s.failList.Store(true)
					}
				}
				original := log.DebugfContext
				log.DebugfContext = func(callCtx context.Context, format string, args ...any) {
					if callCtx.Value(cleanupRecoveryContextKey{}) == true {
						if strings.HasPrefix(format, "Session expired error detected") {
							recoveryCalls++
							// Another caller replaces the failed client while this
							// operation has released its read lock before recovery.
							s.failCall.Store(true)
							_, replacementErr = callable.Call(ctx, []byte(`{}`))
						}
						if strings.HasPrefix(format, "Session reconnection successful") {
							reuseRetries++
							failOperation()
						}
					}
					original(callCtx, format, args...)
				}
				t.Cleanup(func() { log.DebugfContext = original })
				failOperation()
				operationCtx := context.WithValue(ctx, cleanupRecoveryContextKey{}, true)
				var err error
				if operation == "call" {
					_, err = callable.Call(operationCtx, []byte(`{}`))
				} else {
					err = ts.Init(operationCtx)
				}
				require.ErrorContains(t, err, "404")
				require.NoError(t, replacementErr)
				require.NoError(t, ctx.Err(), "the retry limit must stop the operation before its deadline")
				require.Equal(t, maxAttempts, reuseRetries)
				require.Equal(t, maxAttempts+1, recoveryCalls)
				require.Equal(t, int32(maxAttempts+2), s.initCount.Load())
				require.Len(t, s.deleted(), maxAttempts+1)
				_, err = callable.Call(ctx, []byte(`{}`))
				if operation == "list" {
					require.ErrorContains(t, err, "no current complete catalog metadata")
				} else {
					require.NoError(t, err, "the newer replacement remains usable")
				}
				require.NoError(t, ts.Close())
				require.Len(t, s.deleted(), maxAttempts+2)
				sessions, err := s.server.GetActiveSessions()
				require.NoError(t, err)
				require.Empty(t, sessions)
			})
		}
	}
}
