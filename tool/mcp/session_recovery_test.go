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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	tmcp "trpc.group/trpc-go/trpc-mcp-go"
)

// recoveryServer counts executions inside the MCP tool handler, independently
// of HTTP attempts. A lost response is discarded only after the effect occurs.
// Configure redirect before starting the server; use setRedirect afterward.
type recoveryServer struct {
	initializes         atomic.Int32
	calls               atomic.Int32
	executions          atomic.Int32
	requests            atomic.Int32
	deletes             atomic.Int32
	redirects           atomic.Int32
	badHeaders          atomic.Int32
	h2Requests          atomic.Int32
	isError             bool
	mode                string
	businessErr         string
	callResult          any
	stateless           bool
	redirect            int
	redirectFinalStatus int
	headers             http.Header
	onInit              func(http.ResponseWriter, *http.Request, int32) bool
	onList              func(http.ResponseWriter, *http.Request) bool
	onCall              func(http.ResponseWriter, *http.Request) bool
	onExecute           func(*tmcp.CallToolRequest)

	redirectMu sync.RWMutex
	handlerMu  sync.RWMutex
	handler    http.Handler
}

func (s *recoveryServer) setRedirect(status int) {
	s.redirectMu.Lock()
	defer s.redirectMu.Unlock()
	s.redirect = status
}

func (s *recoveryServer) execute(_ context.Context, req *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
	n := s.executions.Add(1)
	if s.onExecute != nil {
		s.onExecute(req)
	}
	if s.isError {
		return tmcp.NewErrorResult("EOF not initialized session not found"), nil
	}
	if s.businessErr != "" {
		return nil, errors.New(s.businessErr)
	}
	return tmcp.NewTextResult(fmt.Sprintf("applied-count-%d", n)), nil
}

func (s *recoveryServer) start(t *testing.T) *httptest.Server {
	t.Helper()
	s.replaceHandler()
	remote := httptest.NewServer(s.httpHandler(t))
	t.Cleanup(remote.Close)
	return remote
}

func (s *recoveryServer) startTLSHTTP2(t *testing.T) (*httptest.Server, *http.Client) {
	t.Helper()
	s.replaceHandler()
	remote := httptest.NewUnstartedServer(s.httpHandler(t))
	remote.EnableHTTP2 = true
	remote.StartTLS()
	t.Cleanup(remote.Close)
	return remote, remote.Client()
}

func (s *recoveryServer) httpHandler(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		if r.ProtoMajor == 2 {
			s.h2Requests.Add(1)
		}
		if r.Method == http.MethodDelete {
			s.deletes.Add(1)
		}
		s.redirectMu.RLock()
		redirect := s.redirect
		s.redirectMu.RUnlock()
		if redirect != 0 && r.URL.Path == "/mcp" {
			s.redirects.Add(1)
			http.Redirect(w, r, "/mcp/", redirect)
			return
		}
		if redirect != 0 && r.URL.Path == "/mcp/" {
			r.URL.Path = "/mcp"
		}
		if s.redirectFinalStatus != 0 {
			http.Error(w, "final redirect rejection", s.redirectFinalStatus)
			return
		}
		if !s.hasExpectedHeaders(r.Header) {
			s.badHeaders.Add(1)
			http.Error(w, "missing configured headers", http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var request struct {
			Method string `json:"method"`
			ID     any    `json:"id"`
		}
		_ = json.Unmarshal(body, &request)
		switch request.Method {
		case "initialize":
			n := s.initializes.Add(1)
			if s.onInit != nil && s.onInit(w, r, n) {
				return
			}
		case "tools/list":
			if s.onList != nil && s.onList(w, r) {
				return
			}
		case "tools/call":
			n := s.calls.Add(1)
			if s.onCall != nil && s.onCall(w, r) {
				return
			}
			if s.callResult != nil {
				s.currentHandler().ServeHTTP(httptest.NewRecorder(), r)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": request.ID, "result": s.callResult,
				})
				return
			}
			if s.mode == "drop before" {
				connection, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Errorf("hijack before dispatch: %v", err)
					return
				}
				_ = connection.Close()
				return
			}
			if s.businessErr != "" {
				_, businessErr := s.execute(r.Context(), &tmcp.CallToolRequest{})
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": request.ID,
					"error": map[string]any{"code": -32603, "message": businessErr.Error()},
				})
				return
			}
			if s.mode == "404" || s.mode == "later 404" && n > 1 || (s.mode == "expired once" || s.mode == "expired then drop") && n == 1 {
				http.Error(w, "not initialized: EOF session not found HTTP 404", http.StatusNotFound)
				return
			}
			if (s.mode == "drop first" && n == 1) || s.mode == "drop every" || s.mode == "500" || s.mode == "expired then drop" {
				s.currentHandler().ServeHTTP(httptest.NewRecorder(), r)
				if s.mode == "500" {
					http.Error(w, "EOF session not found", http.StatusInternalServerError)
					return
				}
				connection, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Errorf("hijack response: %v", err)
					return
				}
				_ = connection.Close()
				return
			}
		}
		s.currentHandler().ServeHTTP(w, r)
	})
}

func (s *recoveryServer) replaceHandler() {
	server := tmcp.NewServer("recovery-test", "1.0.0",
		tmcp.WithStatelessMode(s.stateless), tmcp.WithPostSSEEnabled(false), tmcp.WithGetSSEEnabled(false))
	server.RegisterTool(tmcp.NewTool("EOF"), s.execute)
	s.handlerMu.Lock()
	s.handler = server.HTTPHandler()
	s.handlerMu.Unlock()
}

func (s *recoveryServer) currentHandler() http.Handler {
	s.handlerMu.RLock()
	defer s.handlerMu.RUnlock()
	return s.handler
}

func (s *recoveryServer) hasExpectedHeaders(headers http.Header) bool {
	for key, want := range s.headers {
		got := headers.Values(key)
		if len(got) != len(want) {
			return false
		}
		for i := range want {
			if got[i] != want[i] {
				return false
			}
		}
	}
	return true
}

func TestSessionRecovery_ResultDecodingFailureDoesNotReplay(t *testing.T) {
	for _, test := range []struct {
		name       string
		result     any
		business   string
		message    string
		disabled   bool
		typedError bool
	}{
		{name: "content missing", result: map[string]any{}, message: "content is missing"},
		{name: "content not array", result: map[string]any{"content": map[string]any{}}, message: "content is not an array"},
		{name: "content not object", result: map[string]any{"content": []any{"text"}}, message: "content is not an object"},
		{name: "unsupported content", result: map[string]any{"content": []any{map[string]any{"type": "unknown"}}}, message: "unsupported content type: unknown"},
		{name: "result not object", result: []any{}, message: "failed to unmarshal response", typedError: true},
		{name: "reconnect disabled", result: map[string]any{"content": map[string]any{}}, message: "content is not an array", disabled: true},
		{name: "business mentions decoding", business: "content is not an array", message: "tool call error: content is not an array (code: -32603)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := &recoveryServer{callResult: test.result, businessErr: test.business}
			remote := fixture.start(t)
			options := []ToolSetOption{WithSessionTermination(time.Second), WithMCPOptions(tmcp.WithClientGetSSEEnabled(false))}
			if !test.disabled {
				options = append(options, WithSessionReconnect(3))
			}
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"}, options...)
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, ts.Init(ctx))
			id := ts.sessionManager.client.(tmcp.SessionClient).GetSessionID()
			tools := ts.Tools(ctx)
			require.Len(t, tools, 1)
			result, err := tools[0].(tool.CallableTool).Call(ctx, []byte(`{}`))
			require.Nil(t, result)
			require.ErrorContains(t, err, test.message)
			if !test.disabled && test.business == "" {
				require.ErrorContains(t, err, "execution outcome may be uncertain")
				require.ErrorContains(t, err, "request was not automatically replayed")
			} else {
				require.EqualError(t, err, "failed to call tool EOF: "+test.message)
			}
			if test.typedError {
				var cause *json.UnmarshalTypeError
				require.ErrorAs(t, err, &cause)
			} else {
				require.EqualError(t, errors.Unwrap(err), test.message)
			}
			require.Equal(t, int32(1), fixture.executions.Load())
			require.Equal(t, int32(1), fixture.calls.Load())
			require.Equal(t, int32(1), fixture.initializes.Load())
			require.Zero(t, fixture.deletes.Load())
			require.Equal(t, id, ts.sessionManager.client.(tmcp.SessionClient).GetSessionID())
			require.Equal(t, http.StatusOK, recoveryListStatus(t, remote, id))
			require.NoError(t, ts.Close())
			require.Equal(t, int32(1), fixture.deletes.Load())
		})
	}
}

func recoveryListStatus(t *testing.T, remote *httptest.Server, id string) int {
	return recoveryListStatusWithHeaders(t, remote, id, nil)
}

func recoveryListStatusWithHeaders(t *testing.T, remote *httptest.Server, id string, headers http.Header) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, remote.URL+"/mcp",
		bytes.NewBufferString(`{"jsonrpc":"2.0","id":100,"method":"tools/list"}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Session-Id", id)
	for key, values := range headers {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	response, err := remote.Client().Do(req)
	require.NoError(t, err)
	defer response.Body.Close()
	return response.StatusCode
}

// A read-only request still owns a stateful session. Replacing its client on
// business text would DELETE usable remote state with termination enabled.
func TestSessionRecovery_BusinessErrorsKeepSession(t *testing.T) {
	for _, operation := range []string{"tools/call", "tools/list", "isError"} {
		t.Run(operation, func(t *testing.T) {
			fixture := &recoveryServer{}
			remote := fixture.start(t)
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
				WithSessionReconnect(3), WithSessionTermination(time.Second),
				WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			require.NoError(t, ts.Init(context.Background()))
			id := ts.sessionManager.client.(tmcp.SessionClient).GetSessionID()
			const message = "report template not initialized: EOF session_expired: session not found HTTP 404 status code 404"
			switch operation {
			case "tools/call":
				fixture.businessErr = message
				_, err := ts.sessionManager.callTool(context.Background(), "EOF", nil)
				require.ErrorContains(t, err, message)
				require.NotErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
				require.NotContains(t, err.Error(), "execution outcome")
				require.Equal(t, int32(1), fixture.executions.Load())
			case "tools/list":
				fixture.onList = func(w http.ResponseWriter, r *http.Request) bool {
					var request struct{ ID any }
					require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
					w.Header().Set("Content-Type", "application/json")
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
						"jsonrpc": "2.0", "id": request.ID,
						"error": map[string]any{"code": -32602, "message": message},
					}))
					return true
				}
				_, err := ts.sessionManager.listTools(context.Background())
				require.ErrorContains(t, err, message)
				require.NotErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
			case "isError":
				fixture.isError = true
				result, err := ts.sessionManager.callTool(context.Background(), "EOF", nil)
				require.NoError(t, err)
				require.True(t, result.IsError)
				require.Equal(t, int32(1), fixture.executions.Load())
			}
			require.Equal(t, int32(1), fixture.initializes.Load())
			require.Zero(t, fixture.deletes.Load())
			require.Equal(t, id, ts.sessionManager.client.(tmcp.SessionClient).GetSessionID())
			fixture.onList = nil
			fixture.businessErr = ""
			fixture.isError = false
			require.Equal(t, http.StatusOK, recoveryListStatus(t, remote, id))
			result, err := ts.sessionManager.callTool(context.Background(), "EOF", nil)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.NoError(t, ts.Close())
			require.Equal(t, int32(1), fixture.deletes.Load())
			require.Equal(t, http.StatusNotFound, recoveryListStatus(t, remote, id))
		})
	}
}

func TestSessionRecovery_ExpiredSessionThenLostResponse(t *testing.T) {
	fixture := &recoveryServer{mode: "expired then drop"}
	remote := fixture.start(t)
	ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
		WithSessionReconnect(3), WithSessionTermination(time.Second), WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
	t.Cleanup(func() { require.NoError(t, ts.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, ts.Init(ctx))
	_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
	require.ErrorContains(t, err, "execution outcome may be uncertain")
	require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
	require.Equal(t, int32(2), fixture.calls.Load())
	require.Equal(t, int32(1), fixture.executions.Load())
	require.Equal(t, int32(2), fixture.initializes.Load())
}

func TestSessionRecovery_ServerExpiresSession(t *testing.T) {
	for _, operation := range []string{"tools/call", "tools/list"} {
		t.Run(operation, func(t *testing.T) {
			fixture := &recoveryServer{}
			remote := fixture.start(t)
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable_http", ServerURL: remote.URL + "/mcp"},
				WithSessionReconnect(3), WithSessionTermination(time.Second),
				WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			require.NoError(t, ts.Init(context.Background()))
			id := ts.sessionManager.client.(tmcp.SessionClient).GetSessionID()
			// Expire the server's actual state while retaining the client's old ID.
			req, err := http.NewRequest(http.MethodDelete, remote.URL+"/mcp", nil)
			require.NoError(t, err)
			req.Header.Set("Mcp-Session-Id", id)
			response, err := remote.Client().Do(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, response.StatusCode)
			require.NoError(t, response.Body.Close())
			require.Equal(t, http.StatusNotFound, recoveryListStatus(t, remote, id))
			if operation == "tools/list" {
				_, err = ts.sessionManager.listTools(context.Background())
				require.NoError(t, err)
				require.Zero(t, fixture.executions.Load())
			}
			result, err := ts.sessionManager.callTool(context.Background(), "EOF", nil)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, int32(1), fixture.executions.Load())
			wantCalls := int32(1)
			if operation == "tools/call" {
				wantCalls = 2
			}
			require.Equal(t, wantCalls, fixture.calls.Load())
			require.Equal(t, int32(2), fixture.initializes.Load())
			newID := ts.sessionManager.client.(tmcp.SessionClient).GetSessionID()
			require.NotEqual(t, id, newID)
			require.Equal(t, http.StatusOK, recoveryListStatus(t, remote, newID))
		})
	}
}

func TestSessionRecovery_CallExecutionCounts(t *testing.T) {
	for _, test := range []struct {
		name       string
		mode       string
		business   string
		stateless  bool
		transport  string
		reconnect  bool
		wantEffect int32
	}{
		{name: "normal", reconnect: true, wantEffect: 1},
		{name: "first response lost", mode: "drop first", reconnect: true, wantEffect: 1},
		{name: "every response lost", mode: "drop every", reconnect: true, wantEffect: 1},
		{name: "business not initialized", business: "report template not initialized", reconnect: true, wantEffect: 1},
		{name: "business session keywords", business: "EOF session_expired: session not found HTTP 404 status code 404", reconnect: true, wantEffect: 1},
		{name: "HTTP 500 tool named EOF", mode: "500", reconnect: true, wantEffect: 1},
		{name: "persistent stateful HTTP 404", mode: "404", reconnect: true},
		{name: "expired stateful session recovers", mode: "expired once", reconnect: true, wantEffect: 1},
		{name: "streamable_http alias recovers", mode: "expired once", transport: "streamable_http", reconnect: true, wantEffect: 1},
		{name: "stateless HTTP 404", mode: "404", stateless: true, reconnect: true},
		{name: "reconnect disabled", mode: "drop every", wantEffect: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := &recoveryServer{mode: test.mode, businessErr: test.business, stateless: test.stateless}
			remote := fixture.start(t)
			options := []ToolSetOption{WithMCPOptions(tmcp.WithClientGetSSEEnabled(false))}
			if test.reconnect {
				options = append(options, WithSessionReconnect(3), WithSessionTermination(time.Second))
			}
			transport := test.transport
			if transport == "" {
				transport = "streamable"
			}
			ts := NewMCPToolSet(ConnectionConfig{Transport: transport, ServerURL: remote.URL + "/mcp"}, options...)
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, ts.Init(ctx))
			tools := ts.Tools(ctx)
			require.Len(t, tools, 1)
			id := ts.sessionManager.client.(tmcp.SessionClient).GetSessionID()
			result, err := tools[0].(tool.CallableTool).Call(ctx, []byte(`{}`))
			require.Equal(t, test.wantEffect, fixture.executions.Load())
			wantAttempts := int32(1)
			if test.mode == "404" && !test.stateless {
				wantAttempts = 4
			}
			if test.mode == "expired once" {
				wantAttempts = 2
			}
			require.Equal(t, wantAttempts, fixture.calls.Load())
			require.Equal(t, wantAttempts, fixture.initializes.Load())
			if wantAttempts == 1 && !test.stateless {
				require.Zero(t, fixture.deletes.Load())
				require.Equal(t, http.StatusOK, recoveryListStatus(t, remote, id))
			}
			if (test.mode == "" || test.mode == "expired once") && test.business == "" {
				require.NoError(t, err)
				require.NotNil(t, result)
			} else {
				require.Nil(t, result)
				require.Error(t, err)
				if test.reconnect && test.business == "" && !(test.mode == "404" && !test.stateless) {
					require.ErrorContains(t, err, "execution outcome may be uncertain")
					require.ErrorContains(t, err, "request was not automatically replayed")
				} else {
					require.NotContains(t, err.Error(), "execution outcome")
				}
				if test.business != "" {
					require.ErrorContains(t, err, test.business)
					require.NotErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
				} else {
					require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
				}
			}
		})
	}
}

type recoveryHTTPHandler func(context.Context, *http.Client, *http.Request) (*http.Response, error)

func (f recoveryHTTPHandler) Handle(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	return f(ctx, client, req)
}

// v0.0.21 preserves a handler's error separately from the SDK status wrapper.
// Even an identical error string and response trace cannot authorize replay.
func TestSessionRecovery_HandlerAfterSuccessDoesNotReplay(t *testing.T) {
	for _, operation := range []string{"tools/call", "tools/list"} {
		for _, wrapped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s wrapped sentinel=%t", operation, wrapped), func(t *testing.T) {
				fixture := &recoveryServer{}
				remote := fixture.start(t)
				cause := errors.New("status code 404")
				if wrapped {
					cause = fmt.Errorf("%w: status code 404", tmcp.ErrHTTPRequestFailed)
				}
				var enabled atomic.Bool
				handler := recoveryHTTPHandler(func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
					response, err := client.Do(req.WithContext(ctx))
					if tmcp.RPCMethodFromContext(ctx) == operation && enabled.Load() && err == nil {
						_ = response.Body.Close()
						return nil, cause
					}
					return response, err
				})
				ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
					WithSessionReconnect(3), WithSessionTermination(time.Second), WithMCPOptions(tmcp.WithClientGetSSEEnabled(false), tmcp.WithHTTPReqHandler(handler)))
				t.Cleanup(func() { require.NoError(t, ts.Close()) })
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				require.NoError(t, ts.Init(ctx))
				enabled.Store(true)
				var err error
				if operation == "tools/call" {
					_, err = ts.sessionManager.callTool(ctx, "EOF", nil)
					require.ErrorContains(t, err, "execution outcome may be uncertain")
				} else {
					_, err = ts.sessionManager.listTools(ctx)
				}
				require.ErrorIs(t, err, cause)
				if !wrapped && operation == "tools/call" {
					raw := errors.Unwrap(err)
					require.EqualError(t, raw, "tool call request failed: HTTP request failed: status code 404")
					_, multiple := errors.Unwrap(raw).(interface{ Unwrap() []error })
					require.True(t, multiple)
				}
				require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
				wantEffects := int32(0)
				if operation == "tools/call" {
					wantEffects = 1
				}
				require.Equal(t, wantEffects, fixture.executions.Load())
				require.Equal(t, wantEffects, fixture.calls.Load())
				require.Zero(t, fixture.deletes.Load())
				id := ts.sessionManager.client.(tmcp.SessionClient).GetSessionID()
				require.Equal(t, http.StatusOK, recoveryListStatus(t, remote, id))
				require.Equal(t, int32(1), fixture.initializes.Load())
			})
		}
	}
}

func TestSessionRecovery_CallPreservesCauses(t *testing.T) {
	for _, transport := range []string{"stdio", "sse", "streamable"} {
		t.Run(transport, func(t *testing.T) {
			manager := newMCPSessionManager(ConnectionConfig{Transport: transport}, nil,
				&SessionReconnectConfig{EnableAutoReconnect: true, MaxReconnectAttempts: 3})
			var executions int
			cause := &net.OpError{Op: "read", Net: "tcp", Err: io.EOF}
			manager.client = &stubConnector{callToolFn: func(context.Context, *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
				executions++
				return nil, fmt.Errorf("session_expired: not initialized: %w", cause)
			}}
			result, err := manager.callTool(context.Background(), "EOF", nil)
			require.Nil(t, result)
			require.ErrorContains(t, err, "execution outcome may be uncertain")
			require.ErrorIs(t, err, io.EOF)
			var recovered *net.OpError
			require.ErrorAs(t, err, &recovered)
			require.Same(t, cause, recovered)
			require.Equal(t, 1, executions)
		})
	}
}

func TestSessionRecovery_HandlerTransportCausesAfterEffect(t *testing.T) {
	for _, cause := range []error{io.ErrUnexpectedEOF,
		&net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET},
		&net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}} {
		t.Run(cause.Error(), func(t *testing.T) {
			fixture := &recoveryServer{}
			remote := fixture.start(t)
			handler := recoveryHTTPHandler(func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
				response, err := client.Do(req.WithContext(ctx))
				if tmcp.RPCMethodFromContext(ctx) == "tools/call" && err == nil {
					_ = response.Body.Close()
					return nil, cause
				}
				return response, err
			})
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
				WithSessionReconnect(3), WithSessionTermination(time.Second),
				WithMCPOptions(tmcp.WithClientGetSSEEnabled(false), tmcp.WithHTTPReqHandler(handler)))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			require.NoError(t, ts.Init(context.Background()))
			_, err := ts.sessionManager.callTool(context.Background(), "EOF", nil)
			require.ErrorIs(t, err, cause)
			require.ErrorContains(t, err, "execution outcome may be uncertain")
			require.Equal(t, int32(1), fixture.executions.Load())
			require.Equal(t, int32(1), fixture.calls.Load())
			require.Equal(t, int32(1), fixture.initializes.Load())
			require.Zero(t, fixture.deletes.Load())
		})
	}
}

func TestSessionRecovery_ListingRemainsBounded(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		t.Run(fmt.Sprintf("persistent=%t", persistent), func(t *testing.T) {
			fixture := &recoveryServer{}
			var lists atomic.Int32
			fixture.onList = func(w http.ResponseWriter, r *http.Request) bool {
				n := lists.Add(1)
				if n == 1 || persistent {
					http.Error(w, "session expired", http.StatusNotFound)
					return true
				}
				return false
			}
			remote := fixture.start(t)
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
				WithSessionReconnect(2), WithSessionTermination(time.Second), WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := ts.Init(ctx)
			if persistent {
				require.ErrorContains(t, err, "status code 404")
				require.Equal(t, int32(3), lists.Load())
				require.Equal(t, int32(3), fixture.initializes.Load())
			} else {
				require.NoError(t, err)
				require.Equal(t, int32(2), lists.Load())
				require.Equal(t, int32(2), fixture.initializes.Load())
			}
			require.Zero(t, fixture.calls.Load())
			require.Zero(t, fixture.executions.Load())
		})
	}
}

func TestSessionRecovery_ListingTransportFailuresKeepSession(t *testing.T) {
	for _, mode := range []string{"EOF", "500", "stateless 404"} {
		t.Run(mode, func(t *testing.T) {
			fixture := &recoveryServer{stateless: mode == "stateless 404"}
			remote := fixture.start(t)
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
				WithSessionReconnect(3), WithSessionTermination(time.Second),
				WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			require.NoError(t, ts.Init(context.Background()))
			id := ts.sessionManager.client.(tmcp.SessionClient).GetSessionID()
			var lists atomic.Int32
			fixture.onList = func(w http.ResponseWriter, r *http.Request) bool {
				lists.Add(1)
				if mode == "EOF" {
					connection, _, err := w.(http.Hijacker).Hijack()
					require.NoError(t, err)
					_ = connection.Close()
				} else {
					status := http.StatusInternalServerError
					if mode == "stateless 404" {
						status = http.StatusNotFound
					}
					http.Error(w, "EOF session not found not initialized", status)
				}
				return true
			}
			_, err := ts.sessionManager.listTools(context.Background())
			require.Error(t, err)
			require.Equal(t, int32(1), lists.Load())
			require.Equal(t, int32(1), fixture.initializes.Load())
			require.Zero(t, fixture.deletes.Load())
			fixture.onList = nil
			require.Equal(t, http.StatusOK, recoveryListStatus(t, remote, id))
		})
	}
}

func TestSessionRecovery_LastReinitializationPreservesCancellation(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(fmt.Sprintf("deadline=%t", deadline), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			want := context.Canceled
			if deadline {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 250*time.Millisecond)
				want = context.DeadlineExceeded
			}
			defer cancel()
			fixture := &recoveryServer{}
			fixture.onInit = func(w http.ResponseWriter, r *http.Request, n int32) bool {
				if n == 1 {
					return false
				}
				if !deadline {
					cancel()
				}
				<-r.Context().Done()
				return true
			}
			fixture.onList = func(w http.ResponseWriter, r *http.Request) bool {
				http.Error(w, "expired session", http.StatusNotFound)
				return true
			}
			remote := fixture.start(t)
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
				WithSessionReconnect(1), WithSessionTermination(time.Second), WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			err := ts.Init(ctx)
			require.ErrorIs(t, err, want)
			require.ErrorContains(t, err, "status code 404")
			require.Equal(t, int32(2), fixture.initializes.Load())
			require.Zero(t, fixture.calls.Load())
			require.Zero(t, fixture.executions.Load())
		})
	}
}

func TestSessionRecovery_CallCancellationPreservesSDKError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fixture := &recoveryServer{}
	remote := fixture.start(t)
	handler := recoveryHTTPHandler(func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
		if req.Context().Value(dynamicHeaderContextKey{}) == "cancel call" {
			cancel()
			return nil, context.Canceled
		}
		return client.Do(req.WithContext(ctx))
	})
	ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
		WithSessionReconnect(3), WithSessionTermination(time.Second), WithMCPOptions(tmcp.WithClientGetSSEEnabled(false), tmcp.WithHTTPReqHandler(handler)))
	t.Cleanup(func() { require.NoError(t, ts.Close()) })
	require.NoError(t, ts.Init(ctx))
	result, err := ts.sessionManager.callTool(context.WithValue(ctx, dynamicHeaderContextKey{}, "cancel call"), "EOF", nil)
	require.Nil(t, result)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
	require.ErrorContains(t, err, "execution outcome may be uncertain")
	require.Equal(t, int32(1), fixture.initializes.Load())
	require.Zero(t, fixture.calls.Load())
	require.Zero(t, fixture.executions.Load())
}

func TestSessionRecovery_HTTPConfigurationSurvivesRecovery(t *testing.T) {
	for _, custom := range []bool{false, true} {
		t.Run(fmt.Sprintf("custom handler=%t", custom), func(t *testing.T) {
			fixture := &recoveryServer{mode: "expired once"}
			var lists, handled, hooks, factories, traces atomic.Int32
			fixture.onList = func(w http.ResponseWriter, r *http.Request) bool {
				if lists.Add(1) == 1 {
					http.Error(w, "expired", http.StatusNotFound)
					return true
				}
				return false
			}
			remote := fixture.start(t)
			handler := recoveryHTTPHandler(func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
				handled.Add(1)
				if req.Header.Get("Authorization") != "Bearer dynamic" || req.Header.Get("X-Static") != "configured" {
					return nil, errors.New("configured headers missing")
				}
				if req.Method != http.MethodDelete && ctx.Value(dynamicHeaderContextKey{}) != "dynamic" {
					return nil, errors.New("request context missing")
				}
				clientCopy := *client
				clientCopy.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("redirect rejected") }
				return clientCopy.Do(req.WithContext(ctx))
			})
			// Applications configure this SDK factory globally. The implementation
			// must leave it intact and forward the service name and opaque options.
			originalFactory := tmcp.NewHTTPReqHandler
			t.Cleanup(func() { tmcp.NewHTTPReqHandler = originalFactory })
			marker := &struct{}{}
			tmcp.NewHTTPReqHandler = func(service string, options ...tmcp.HTTPReqHandlerOption) tmcp.HTTPReqHandler {
				factories.Add(1)
				require.Equal(t, "recovery-service", service)
				// The SDK forwards each option through both its config and transport options.
				require.Equal(t, []tmcp.HTTPReqHandlerOption{marker, marker}, options)
				return handler
			}
			options := []tmcp.ClientOption{
				tmcp.WithClientGetSSEEnabled(false), tmcp.WithServiceName("recovery-service"),
				tmcp.WithHTTPReqHandlerOption(marker),
				tmcp.WithHTTPBeforeRequest(func(ctx context.Context, req *http.Request) error {
					hooks.Add(1)
					token, _ := ctx.Value(dynamicHeaderContextKey{}).(string)
					if token == "" {
						token = "dynamic"
					}
					req.Header.Set("Authorization", "Bearer "+token)
					return nil
				}),
			}
			if custom {
				options = append(options, tmcp.WithHTTPReqHandler(handler))
			}
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp",
				Headers: map[string]string{"Authorization": "Bearer static", "X-Static": "configured"}},
				WithSessionReconnect(2), WithSessionTermination(time.Second), WithMCPOptions(options...))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), dynamicHeaderContextKey{}, "dynamic"), 5*time.Second)
			defer cancel()
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { traces.Add(1) }})
			require.NoError(t, ts.Init(ctx))
			result, err := ts.sessionManager.callTool(ctx, "EOF", nil)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, int32(3), fixture.initializes.Load())
			require.Equal(t, int32(2), fixture.calls.Load())
			require.Equal(t, int32(1), fixture.executions.Load())
			require.Equal(t, fixture.requests.Load(), handled.Load())
			require.Equal(t, handled.Load(), hooks.Load())
			require.Equal(t, handled.Load(), traces.Load())
			if custom {
				require.Zero(t, factories.Load())
			} else {
				require.Equal(t, int32(3), factories.Load())
			}
		})
	}
}

func TestSessionRecovery_LocalPreflightDoesNotExecuteTool(t *testing.T) {
	fixture := &recoveryServer{}
	remote := fixture.start(t)
	manager := newMCPSessionManager(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
		[]tmcp.ClientOption{tmcp.WithClientGetSSEEnabled(false)},
		&SessionReconnectConfig{EnableAutoReconnect: true, MaxReconnectAttempts: 2})
	t.Cleanup(func() { require.NoError(t, manager.close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := manager.callTool(ctx, "EOF", nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, int32(1), fixture.initializes.Load())
	require.Equal(t, int32(1), fixture.calls.Load())
	require.Equal(t, int32(1), fixture.executions.Load())
}

func TestSessionRecovery_MissingHeaderOrTraceFailsClosed(t *testing.T) {
	for _, operation := range []string{"tools/call", "tools/list"} {
		for _, mode := range []string{"remove session header", "remove trace", "modify session header", "duplicate session header", "multiple HTTP writes"} {
			t.Run(operation+"/"+mode, func(t *testing.T) {
				fixture := &recoveryServer{mode: "404"}
				if mode == "multiple HTTP writes" {
					fixture.mode = "later 404"
				}
				var enabled atomic.Bool
				var lists atomic.Int32
				fixture.onList = func(w http.ResponseWriter, r *http.Request) bool {
					if operation != "tools/list" || !enabled.Load() {
						return false
					}
					n := lists.Add(1)
					if mode == "multiple HTTP writes" && n == 1 {
						return false
					}
					http.Error(w, "session not found", http.StatusNotFound)
					return true
				}
				remote := fixture.start(t)
				handler := recoveryHTTPHandler(func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
					if tmcp.RPCMethodFromContext(ctx) == operation && enabled.Load() {
						switch mode {
						case "remove session header":
							req.Header.Del("Mcp-Session-Id")
						case "modify session header":
							req.Header.Set("Mcp-Session-Id", "another-session")
						case "duplicate session header":
							req.Header.Add("Mcp-Session-Id", req.Header.Get("Mcp-Session-Id"))
						case "remove trace":
							ctx = context.Background()
						case "multiple HTTP writes":
							response, err := client.Do(req.WithContext(ctx))
							if err != nil {
								return response, err
							}
							_ = response.Body.Close()
							body, err := req.GetBody()
							if err != nil {
								return nil, err
							}
							req = req.Clone(ctx)
							req.Body = body
						}
					}
					return client.Do(req.WithContext(ctx))
				})
				ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
					WithSessionReconnect(3), WithSessionTermination(time.Second), WithMCPOptions(tmcp.WithClientGetSSEEnabled(false), tmcp.WithHTTPReqHandler(handler)))
				t.Cleanup(func() { require.NoError(t, ts.Close()) })
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				require.NoError(t, ts.Init(ctx))
				enabled.Store(true)
				var err error
				if operation == "tools/call" {
					_, err = ts.sessionManager.callTool(ctx, "EOF", nil)
					require.ErrorContains(t, err, "execution outcome may be uncertain")
				} else {
					_, err = ts.sessionManager.listTools(ctx)
				}
				require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
				wantCalls, wantEffects := int32(1), int32(0)
				if mode == "multiple HTTP writes" {
					wantCalls = 2
					wantEffects = 1
				}
				if operation == "tools/call" {
					require.Equal(t, wantCalls, fixture.calls.Load())
				} else {
					require.Equal(t, wantCalls, lists.Load())
					wantEffects = 0
				}
				require.Equal(t, int32(1), fixture.initializes.Load())
				require.Equal(t, wantEffects, fixture.executions.Load())
				require.Zero(t, fixture.deletes.Load())
			})
		}
	}
}

func TestSessionRecovery_LastCallReinitializationPreservesCancellation(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(fmt.Sprintf("deadline=%t", deadline), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			want := context.Canceled
			if deadline {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 250*time.Millisecond)
				want = context.DeadlineExceeded
			}
			defer cancel()
			fixture := &recoveryServer{mode: "404"}
			fixture.onInit = func(w http.ResponseWriter, r *http.Request, n int32) bool {
				if n == 1 {
					return false
				}
				if !deadline {
					cancel()
				}
				<-r.Context().Done()
				return true
			}
			remote := fixture.start(t)
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"}, WithSessionReconnect(1), WithSessionTermination(time.Second), WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			require.NoError(t, ts.Init(ctx))
			_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
			require.ErrorIs(t, err, want)
			require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
			require.Equal(t, int32(1), fixture.calls.Load())
			require.Equal(t, int32(2), fixture.initializes.Load())
			require.Zero(t, fixture.executions.Load())
		})
	}
}

func TestSessionRecovery_LocalClosedClientRecoversBeforeDispatch(t *testing.T) {
	fixture := &recoveryServer{}
	remote := fixture.start(t)
	manager := newMCPSessionManager(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"}, []tmcp.ClientOption{tmcp.WithClientGetSSEEnabled(false)}, &SessionReconnectConfig{EnableAutoReconnect: true, MaxReconnectAttempts: 2})
	t.Cleanup(func() { require.NoError(t, manager.close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, manager.connect(ctx))
	require.NoError(t, manager.client.Close())
	result, err := manager.callTool(ctx, "EOF", nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, int32(2), fixture.initializes.Load())
	require.Equal(t, int32(1), fixture.calls.Load())
	require.Equal(t, int32(1), fixture.executions.Load())
}

// The standard HTTP client reports the same inspectable EOF when the server
// drops the connection before tool execution or after committing the effect.
func TestSessionRecovery_RealEOFDoesNotIdentifyExecution(t *testing.T) {
	for _, applied := range []bool{false, true} {
		t.Run(fmt.Sprintf("effect applied=%t", applied), func(t *testing.T) {
			mode, wantEffects := "drop before", int32(0)
			if applied {
				mode = "drop every"
				wantEffects = 1
			}
			fixture := &recoveryServer{mode: mode}
			remote := fixture.start(t)
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"}, WithSessionReconnect(3), WithSessionTermination(time.Second), WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, ts.Init(ctx))
			var writes atomic.Int32
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { writes.Add(1) }})
			_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
			require.ErrorContains(t, err, "execution outcome may be uncertain")
			require.ErrorIs(t, err, io.EOF)
			require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
			var urlErr *url.Error
			require.ErrorAs(t, err, &urlErr)
			require.ErrorIs(t, urlErr.Err, io.EOF)
			require.Equal(t, int32(1), writes.Load())
			require.Equal(t, int32(1), fixture.calls.Load())
			require.Equal(t, wantEffects, fixture.executions.Load())
			require.Equal(t, int32(1), fixture.initializes.Load())
		})
	}
}

func TestSessionRecovery_InitializationTimeoutUsesCallerBudget(t *testing.T) {
	for _, operation := range []string{"tools/call", "tools/list"} {
		for _, exhausted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s exhausted=%t", operation, exhausted), func(t *testing.T) {
				fixture := &recoveryServer{mode: "expired once"}
				fixture.onInit = func(_ http.ResponseWriter, r *http.Request, n int32) bool {
					if n == 2 || exhausted && n > 1 {
						<-r.Context().Done()
						return true
					}
					return false
				}
				var enabled atomic.Bool
				var lists atomic.Int32
				fixture.onList = func(w http.ResponseWriter, _ *http.Request) bool {
					if operation == "tools/list" && enabled.Load() && lists.Add(1) == 1 {
						http.Error(w, "expired session", http.StatusNotFound)
						return true
					}
					return false
				}
				remote := fixture.start(t)
				ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp", Timeout: 500 * time.Millisecond},
					WithSessionReconnect(2), WithSessionTermination(time.Second), WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
				t.Cleanup(func() { require.NoError(t, ts.Close()) })
				ctx := context.Background()
				initCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				require.NoError(t, ts.Init(initCtx))
				enabled.Store(true)
				var err error
				if operation == "tools/call" {
					_, err = ts.sessionManager.callTool(ctx, "EOF", nil)
				} else {
					_, err = ts.sessionManager.listTools(ctx)
				}
				require.NoError(t, ctx.Err())
				require.Equal(t, int32(3), fixture.initializes.Load())
				if exhausted {
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
					require.ErrorContains(t, err, "status code 404")
					require.Zero(t, fixture.executions.Load())
				} else {
					require.NoError(t, err)
					if operation == "tools/call" {
						require.Equal(t, int32(1), fixture.executions.Load())
					}
				}
			})
		}
	}
}

func TestSessionRecovery_SameOriginRedirectValidatesLaterCall(t *testing.T) {
	for _, protocol := range []string{"http1", "http2"} {
		for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			for _, staticHeaders := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/status=%d/static_headers=%t", protocol, status, staticHeaders), func(t *testing.T) {
					expectedHeaders := http.Header{}
					config := ConnectionConfig{Transport: "streamable"}
					if staticHeaders {
						config.Headers = map[string]string{
							"Authorization": "Bearer redirect-test",
							"X-Feature":     "configured",
						}
						expectedHeaders.Set("Authorization", "Bearer redirect-test")
						expectedHeaders.Set("X-Feature", "configured")
					}
					fixture := &recoveryServer{redirect: status, headers: expectedHeaders}
					mcpOptions := []tmcp.ClientOption{tmcp.WithClientGetSSEEnabled(false)}
					var remote *httptest.Server
					if protocol == "http2" {
						var tlsClient *http.Client
						remote, tlsClient = fixture.startTLSHTTP2(t)
						transport := tlsClient.Transport
						mcpOptions = append(mcpOptions, tmcp.WithHTTPReqHandler(recoveryHTTPHandler(
							func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
								clientCopy := *client
								clientCopy.Transport = transport
								return clientCopy.Do(req.WithContext(ctx))
							},
						)))
					} else {
						remote = fixture.start(t)
					}
					config.ServerURL = remote.URL + "/mcp"
					ts := NewMCPToolSet(config, WithSessionReconnect(3), WithSessionTermination(time.Second),
						WithMCPOptions(mcpOptions...))
					t.Cleanup(func() { require.NoError(t, ts.Close()) })
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					require.NoError(t, ts.Init(ctx))
					tools := ts.Tools(ctx)
					require.Len(t, tools, 1)
					callable, ok := tools[0].(tool.CallableTool)
					require.True(t, ok)
					oldID := ts.sessionManager.client.(tmcp.SessionClient).GetSessionID()
					require.NotEmpty(t, oldID)
					result, err := callable.Call(ctx, []byte(`{}`))
					require.NoError(t, err)
					require.NotNil(t, result)
					require.Equal(t, int32(1), fixture.executions.Load())
					require.Equal(t, int32(1), fixture.initializes.Load())

					// Replace the remote stateful server so the old session is unknown.
					fixture.replaceHandler()
					require.Equal(t, http.StatusNotFound,
						recoveryListStatusWithHeaders(t, remote, oldID, expectedHeaders))

					// The first redirected rejection is ambiguous and must not replay.
					result, err = callable.Call(ctx, []byte(`{}`))
					require.Nil(t, result)
					require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
					require.ErrorContains(t, err, "execution outcome may be uncertain")
					require.ErrorContains(t, err, "status code 404")
					require.Equal(t, int32(1), fixture.executions.Load())
					require.Equal(t, int32(1), fixture.initializes.Load())
					require.Equal(t, int32(2), fixture.calls.Load())
					require.Zero(t, fixture.deletes.Load())

					// A later independent call validates the session and may recover it.
					result, err = callable.Call(ctx, []byte(`{}`))
					require.NoError(t, err)
					require.NotNil(t, result)
					newID := ts.sessionManager.client.(tmcp.SessionClient).GetSessionID()
					require.NotEmpty(t, newID)
					require.NotEqual(t, oldID, newID)
					require.Equal(t, int32(2), fixture.executions.Load())
					require.Equal(t, int32(2), fixture.initializes.Load())
					require.Equal(t, int32(3), fixture.calls.Load())

					result, err = callable.Call(ctx, []byte(`{}`))
					require.NoError(t, err)
					require.NotNil(t, result)
					require.Equal(t, int32(3), fixture.executions.Load())
					require.Equal(t, int32(2), fixture.initializes.Load())
					require.Equal(t, int32(4), fixture.calls.Load())
					require.Zero(t, fixture.badHeaders.Load())
					require.NotZero(t, fixture.redirects.Load())
					if protocol == "http2" {
						require.NotZero(t, fixture.h2Requests.Load())
					} else {
						require.Zero(t, fixture.h2Requests.Load())
					}
					require.Equal(t, http.StatusOK,
						recoveryListStatusWithHeaders(t, remote, newID, expectedHeaders))
				})
			}
		}
	}
}

func TestSessionRecovery_SameOriginRedirectBusinessErrorsKeepSession(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(fmt.Sprintf("status=%d", status), func(t *testing.T) {
			fixture := &recoveryServer{
				redirect:    status,
				businessErr: "report template not initialized: EOF session_expired: session not found HTTP 404",
			}
			remote := fixture.start(t)
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
				WithSessionReconnect(3), WithSessionTermination(time.Second),
				WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, ts.Init(ctx))
			id := ts.sessionManager.client.(tmcp.SessionClient).GetSessionID()
			_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
			require.ErrorContains(t, err, fixture.businessErr)
			require.NotErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
			require.NotContains(t, err.Error(), "execution outcome")
			require.Equal(t, int32(1), fixture.initializes.Load())
			require.Equal(t, int32(1), fixture.executions.Load())
			require.Zero(t, fixture.deletes.Load())
			require.Equal(t, id, ts.sessionManager.client.(tmcp.SessionClient).GetSessionID())

			fixture.businessErr = ""
			result, err := ts.sessionManager.callTool(ctx, "EOF", nil)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, int32(1), fixture.initializes.Load())
			require.Equal(t, int32(2), fixture.executions.Load())
			require.Zero(t, fixture.deletes.Load())
			require.Equal(t, http.StatusOK, recoveryListStatus(t, remote, id))
		})
	}
}

func TestSessionRecovery_SameOriginRedirectLostResponseDoesNotReplay(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(fmt.Sprintf("status=%d", status), func(t *testing.T) {
			fixture := &recoveryServer{redirect: status, mode: "drop every"}
			remote := fixture.start(t)
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
				WithSessionReconnect(3), WithSessionTermination(time.Second),
				WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, ts.Init(ctx))
			_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
			require.ErrorContains(t, err, "execution outcome may be uncertain")
			require.ErrorIs(t, err, io.EOF)
			require.Equal(t, int32(1), fixture.calls.Load())
			require.Equal(t, int32(1), fixture.executions.Load())
			require.Equal(t, int32(1), fixture.initializes.Load())
			require.Zero(t, fixture.deletes.Load())
		})
	}
}

func TestSessionRecovery_SameOriginRedirectValidationRemainsBounded(t *testing.T) {
	fixture := &recoveryServer{redirect: http.StatusTemporaryRedirect}
	remote := fixture.start(t)
	ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
		WithSessionReconnect(2), WithSessionTermination(time.Second),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
	t.Cleanup(func() { require.NoError(t, ts.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, ts.Init(ctx))
	fixture.replaceHandler()
	_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
	require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
	require.Equal(t, int32(1), fixture.calls.Load())
	require.Equal(t, int32(1), fixture.initializes.Load())
	fixture.onInit = func(w http.ResponseWriter, _ *http.Request, n int32) bool {
		if n == 1 {
			return false
		}
		http.Error(w, "initialization unavailable", http.StatusServiceUnavailable)
		return true
	}
	_, err = ts.sessionManager.callTool(ctx, "EOF", nil)
	require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
	require.ErrorContains(t, err, "status code 503")
	require.Equal(t, int32(1), fixture.calls.Load())
	require.Equal(t, int32(3), fixture.initializes.Load())
	require.Zero(t, fixture.executions.Load())
}

func TestSessionRecovery_UnsupportedRedirectStatusesDoNotReplay(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther} {
		t.Run(fmt.Sprintf("status=%d", status), func(t *testing.T) {
			fixture := &recoveryServer{}
			remote := fixture.start(t)
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
				WithSessionReconnect(3), WithSessionTermination(time.Second),
				WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, ts.Init(ctx))
			fixture.setRedirect(status)
			fixture.redirectFinalStatus = http.StatusNotFound
			_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
			require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
			require.ErrorContains(t, err, "execution outcome may be uncertain")
			require.Equal(t, int32(1), fixture.initializes.Load())
			require.Zero(t, fixture.calls.Load())
			require.Zero(t, fixture.executions.Load())
			require.Zero(t, fixture.deletes.Load())
		})
	}
}

func TestSessionRecovery_DefaultTransportRetryDoesNotReplay(t *testing.T) {
	fixture := &recoveryServer{redirect: http.StatusTemporaryRedirect, mode: "drop first"}
	fixture.onCall = func(w http.ResponseWriter, _ *http.Request) bool {
		if fixture.calls.Load() == 2 {
			http.Error(w, "session expired", http.StatusNotFound)
			return true
		}
		return false
	}
	remote := fixture.start(t)
	ts := NewMCPToolSet(ConnectionConfig{
		Transport: "streamable",
		ServerURL: remote.URL + "/mcp",
		Headers:   map[string]string{"Idempotency-Key": "tool-call-1"},
	}, WithSessionReconnect(3), WithSessionTermination(time.Second),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
	t.Cleanup(func() { require.NoError(t, ts.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, ts.Init(ctx))
	tools := ts.Tools(ctx)
	require.Len(t, tools, 1)
	callable, ok := tools[0].(tool.CallableTool)
	require.True(t, ok)

	result, err := callable.Call(ctx, []byte(`{}`))
	require.Nil(t, result)
	require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
	require.ErrorContains(t, err, "execution outcome may be uncertain")
	require.Equal(t, int32(1), fixture.executions.Load())
	require.Equal(t, int32(1), fixture.initializes.Load())
	calls := fixture.calls.Load()
	if calls == 1 {
		// Older net/http versions do not automatically retry POST requests that
		// carry Idempotency-Key. The custom handler test covers that retry shape
		// independently of the Go version.
		require.ErrorIs(t, err, io.EOF)
		require.Zero(t, fixture.deletes.Load())
		return
	}
	require.Equal(t, int32(2), calls)
	require.Zero(t, fixture.deletes.Load())

	fixture.onCall = nil
	fixture.mode = ""
	result, err = callable.Call(ctx, []byte(`{}`))
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, int32(2), fixture.executions.Load())
	require.Equal(t, int32(1), fixture.initializes.Load())
	require.Equal(t, int32(3), fixture.calls.Load())
}

func TestSessionRecovery_HandlerRetryAfterRedirectDoesNotReplay(t *testing.T) {
	fixture := &recoveryServer{redirect: http.StatusTemporaryRedirect, mode: "drop first"}
	fixture.onCall = func(w http.ResponseWriter, _ *http.Request) bool {
		if fixture.calls.Load() == 2 {
			http.Error(w, "session expired", http.StatusNotFound)
			return true
		}
		return false
	}
	remote := fixture.start(t)
	var manualRetryPending atomic.Bool
	manualRetryPending.Store(true)
	handler := recoveryHTTPHandler(func(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
		if tmcp.RPCMethodFromContext(ctx) != "tools/call" ||
			!manualRetryPending.CompareAndSwap(true, false) {
			return client.Do(req.WithContext(ctx))
		}
		var redirected *http.Request
		getBody := req.GetBody
		clientCopy := *client
		clientCopy.CheckRedirect = func(next *http.Request, _ []*http.Request) error {
			redirected = next.Clone(next.Context())
			return nil
		}
		_, err := clientCopy.Do(req.WithContext(ctx))
		if err == nil {
			return nil, errors.New("expected redirected response loss")
		}
		if redirected == nil {
			return nil, fmt.Errorf("redirected request not observed: %w", err)
		}
		if getBody == nil {
			return nil, errors.New("request body is not replayable")
		}
		body, err := getBody()
		if err != nil {
			return nil, err
		}
		retry := redirected.Clone(ctx)
		retry.Body = body
		return clientCopy.Do(retry.WithContext(ctx))
	})
	ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
		WithSessionReconnect(3), WithSessionTermination(time.Second),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false), tmcp.WithHTTPReqHandler(handler)))
	t.Cleanup(func() { require.NoError(t, ts.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, ts.Init(ctx))
	tools := ts.Tools(ctx)
	require.Len(t, tools, 1)
	callable, ok := tools[0].(tool.CallableTool)
	require.True(t, ok)

	result, err := callable.Call(ctx, []byte(`{}`))
	require.Nil(t, result)
	require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
	require.ErrorContains(t, err, "execution outcome may be uncertain")
	require.Equal(t, int32(1), fixture.executions.Load())
	require.Equal(t, int32(1), fixture.initializes.Load())
	require.Equal(t, int32(2), fixture.calls.Load())
	require.Zero(t, fixture.deletes.Load())

	fixture.onCall = nil
	fixture.mode = ""
	result, err = callable.Call(ctx, []byte(`{}`))
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, int32(2), fixture.executions.Load())
	require.Equal(t, int32(1), fixture.initializes.Load())
	require.Equal(t, int32(3), fixture.calls.Load())
}

func TestSessionRecovery_SameOriginRedirectConcurrentValidationRecoversOnce(t *testing.T) {
	fixture := &recoveryServer{redirect: http.StatusTemporaryRedirect}
	remote := fixture.start(t)
	ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
		WithSessionReconnect(3), WithSessionTermination(time.Second),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
	t.Cleanup(func() { require.NoError(t, ts.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, ts.Init(ctx))
	fixture.replaceHandler()

	firstCalls := make(chan struct{})
	var arrivals atomic.Int32
	fixture.onCall = func(_ http.ResponseWriter, r *http.Request) bool {
		if n := arrivals.Add(1); n <= 2 {
			if n == 2 {
				// Both initial requests must reach the expired session before either fails.
				close(firstCalls)
			}
			select {
			case <-firstCalls:
			case <-r.Context().Done():
				return true
			}
		}
		return false
	}

	callConcurrently := func() []error {
		results := make(chan error, 2)
		for i := 0; i < 2; i++ {
			go func() {
				_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
				results <- err
			}()
		}
		out := make([]error, 0, 2)
		for i := 0; i < 2; i++ {
			out = append(out, <-results)
		}
		return out
	}

	for _, err := range callConcurrently() {
		require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
	}
	require.Equal(t, int32(1), fixture.initializes.Load())
	require.Equal(t, int32(2), fixture.calls.Load())
	require.Zero(t, fixture.executions.Load())

	for _, err := range callConcurrently() {
		require.NoError(t, err)
	}
	require.Equal(t, int32(2), fixture.initializes.Load())
	require.Equal(t, int32(4), fixture.calls.Load())
	require.Equal(t, int32(2), fixture.executions.Load())
}

func TestSessionRecovery_ConcurrentRecoveryWithoutTermination(t *testing.T) {
	for _, redirect := range []int{0, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(fmt.Sprintf("redirect=%d", redirect), func(t *testing.T) {
			fixture := &recoveryServer{redirect: redirect}
			remote := fixture.start(t)
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
				WithSessionReconnect(1), WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, ts.Init(ctx))
			fixture.replaceHandler()
			if redirect != 0 {
				_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
				require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
			}

			arrived := make(chan struct{}, 2)
			release := make(chan struct{})
			var requests atomic.Int32
			barrier := func(_ http.ResponseWriter, r *http.Request) bool {
				if requests.Add(1) <= 2 {
					arrived <- struct{}{}
					select {
					case <-release:
					case <-r.Context().Done():
						return true
					}
				}
				return false
			}
			if redirect == 0 {
				fixture.onCall = barrier
			} else {
				fixture.onList = barrier
			}
			results := make(chan error, 2)
			for i := 0; i < 2; i++ {
				go func() {
					_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
					results <- err
				}()
			}
			waitForValidationSignal(t, arrived, "first caller did not reach the expired session")
			waitForValidationSignal(t, arrived, "second caller did not reach the expired session")
			close(release)
			for i := 0; i < 2; i++ {
				require.NoError(t, <-results)
			}
			require.Equal(t, int32(2), fixture.initializes.Load())
			require.Equal(t, int32(2), fixture.executions.Load())
			require.Zero(t, fixture.deletes.Load())
		})
	}
}

type recoverySessionConnector struct{ *stubConnector }

func (*recoverySessionConnector) GetSessionID() string { return "test-session" }

func (*recoverySessionConnector) TerminateSession(context.Context) error { return nil }

func TestSessionRecovery_ValidationBookkeepingDoesNotWaitForRPC(t *testing.T) {
	for _, operation := range []string{"probe", "canceled probe", "listing", "mark", "new mark"} {
		t.Run(operation, func(t *testing.T) {
			manager := newMCPSessionManager(ConnectionConfig{Transport: "streamable"}, nil,
				&SessionReconnectConfig{EnableAutoReconnect: true, MaxReconnectAttempts: 1})
			manager.clientGeneration = 1
			manager.connected, manager.initialized = true, true
			manager.resetSessionValidation(1)
			if operation != "mark" {
				manager.markSessionNeedsValidation(1)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			var lists atomic.Int32
			manager.client = &recoverySessionConnector{&stubConnector{
				listToolsFn: func(context.Context, *tmcp.ListToolsRequest) (*tmcp.ListToolsResult, error) {
					if lists.Add(1) == 1 {
						close(started)
						<-release
					} else if operation == "canceled probe" {
						cancel()
					}
					return &tmcp.ListToolsResult{}, nil
				},
				callToolFn: func(ctx context.Context, _ *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
					if operation == "mark" || operation == "new mark" {
						trace := httptrace.ContextClientTrace(ctx)
						for i := 0; i < 2; i++ {
							trace.WroteHeaderField("Mcp-Session-Id", []string{"test-session"})
							trace.WroteHeaders()
						}
						return nil, fmt.Errorf("tool call request failed: %w",
							fmt.Errorf("%w: status code 404", tmcp.ErrHTTPRequestFailed))
					}
					return &tmcp.CallToolResult{}, ctx.Err()
				},
			}}
			slowDone := make(chan error, 1)
			go func() {
				_, err := manager.listTools(context.Background())
				slowDone <- err
			}()
			waitForValidationSignal(t, started, "slow listing did not acquire the session read lock")
			fastDone := make(chan error, 1)
			go func() {
				if operation == "listing" {
					_, err := manager.listTools(ctx)
					fastDone <- err
				} else {
					_, err := manager.callTool(ctx, "EOF", nil)
					fastDone <- err
				}
			}()
			select {
			case err := <-fastDone:
				switch operation {
				case "mark", "new mark":
					require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
				case "canceled probe":
					require.ErrorIs(t, err, context.Canceled)
				default:
					require.NoError(t, err)
				}
			case <-time.After(2 * time.Second):
				unblock()
				<-fastDone
				<-slowDone
				t.Fatal("validation bookkeeping waited for an unrelated RPC")
			}
			_, pending := manager.sessionValidationSnapshot(1)
			require.Equal(t, operation == "mark" || operation == "new mark", pending)
			unblock()
			require.NoError(t, <-slowDone)
			_, pending = manager.sessionValidationSnapshot(1)
			require.Equal(t, operation == "mark" || operation == "new mark", pending,
				"a stale successful listing must not clear a newer validation mark")
		})
	}
}

func TestSessionRecovery_SameOriginRedirectValidationPreservesCancellation(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(fmt.Sprintf("status=%d", status), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fixture := &recoveryServer{redirect: status}
			remote := fixture.start(t)
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
				WithSessionReconnect(3), WithSessionTermination(time.Second),
				WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			require.NoError(t, ts.Init(ctx))
			fixture.replaceHandler()
			_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
			require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
			fixture.onInit = func(_ http.ResponseWriter, r *http.Request, n int32) bool {
				if n == 1 {
					return false
				}
				cancel()
				<-r.Context().Done()
				return true
			}
			_, err = ts.sessionManager.callTool(ctx, "EOF", nil)
			require.ErrorIs(t, err, context.Canceled)
			require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
			require.Equal(t, int32(1), fixture.calls.Load())
			require.Equal(t, int32(2), fixture.initializes.Load())
			require.Zero(t, fixture.executions.Load())
		})
	}
}

func TestSessionRecovery_ConcurrentValidationOwnsCancellation(t *testing.T) {
	fixture := &recoveryServer{redirect: http.StatusTemporaryRedirect}
	remote := fixture.start(t)
	ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
		WithSessionReconnect(3), WithSessionTermination(time.Second),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
	t.Cleanup(func() { require.NoError(t, ts.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, ts.Init(ctx))
	fixture.replaceHandler()
	_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
	require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)

	var probes atomic.Int32
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	fixture.onList = func(_ http.ResponseWriter, r *http.Request) bool {
		if probes.Add(1) <= 2 {
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return true
			}
		}
		return false
	}
	liveResult, canceledResult := make(chan error, 1), make(chan error, 1)
	canceledCtx, cancelCall := context.WithCancel(ctx)
	defer cancelCall()
	go func() {
		_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
		liveResult <- err
	}()
	waitForValidationSignal(t, started, "live caller did not start its probe")
	go func() {
		_, err := ts.sessionManager.callTool(canceledCtx, "EOF", nil)
		canceledResult <- err
	}()
	waitForValidationSignal(t, started, "second caller did not start its own probe")
	cancelCall()
	select {
	case err := <-canceledResult:
		require.ErrorIs(t, err, context.Canceled)
	case <-ctx.Done():
		t.Fatal("canceled caller waited for the live probe")
	}
	require.Equal(t, int32(1), fixture.initializes.Load())
	unblock()
	select {
	case err := <-liveResult:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("live caller did not recover")
	}
	require.Equal(t, int32(2), fixture.initializes.Load())
	require.Equal(t, int32(2), fixture.calls.Load())
	require.Equal(t, int32(1), fixture.executions.Load())
}

func TestSessionRecovery_ValidationProbeTimeout(t *testing.T) {
	fixture := &recoveryServer{redirect: http.StatusTemporaryRedirect}
	remote := fixture.start(t)
	ts := NewMCPToolSet(ConnectionConfig{
		Transport: "streamable", ServerURL: remote.URL + "/mcp", Timeout: time.Second,
	}, WithSessionReconnect(2), WithSessionTermination(time.Second),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
	t.Cleanup(func() { require.NoError(t, ts.Close()) })
	require.NoError(t, ts.Init(context.Background()))
	fixture.replaceHandler()
	_, err := ts.sessionManager.callTool(context.Background(), "EOF", nil)
	require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
	var probes atomic.Int32
	fixture.onList = func(_ http.ResponseWriter, r *http.Request) bool {
		probes.Add(1)
		<-r.Context().Done()
		return true
	}
	_, err = ts.sessionManager.callTool(context.Background(), "EOF", nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
	require.Equal(t, int32(1), probes.Load())
	require.Equal(t, int32(1), fixture.initializes.Load())
	_, pending := ts.sessionManager.sessionValidationSnapshot(ts.sessionManager.clientGeneration)
	require.True(t, pending)
}

func TestSessionRecovery_ValidationAndCallShareReconnectBudget(t *testing.T) {
	fixture := &recoveryServer{redirect: http.StatusTemporaryRedirect}
	remote := fixture.start(t)
	ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
		WithSessionReconnect(1), WithSessionTermination(time.Second),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
	t.Cleanup(func() { require.NoError(t, ts.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, ts.Init(ctx))
	fixture.replaceHandler()
	_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
	require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
	// The probe consumes the only reconnect attempt. A subsequent direct tool
	// rejection must not start a second recovery budget in the same invocation.
	fixture.onInit = func(_ http.ResponseWriter, _ *http.Request, _ int32) bool {
		fixture.setRedirect(0)
		return false
	}
	fixture.onCall = func(w http.ResponseWriter, _ *http.Request) bool {
		http.Error(w, "expired session", http.StatusNotFound)
		return true
	}
	_, err = ts.sessionManager.callTool(ctx, "EOF", nil)
	require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
	require.Equal(t, int32(2), fixture.initializes.Load())
	require.Equal(t, int32(2), fixture.calls.Load())
	require.Zero(t, fixture.executions.Load())
}

func TestSessionRecovery_DelayedRecoveryPreservesValidation(t *testing.T) {
	fixture := &recoveryServer{redirect: http.StatusTemporaryRedirect}
	remote := fixture.start(t)
	ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
		WithSessionReconnect(3), WithSessionTermination(time.Second),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
	t.Cleanup(func() { require.NoError(t, ts.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, ts.Init(ctx))
	oldGeneration := ts.sessionManager.clientGeneration
	oldEpoch, _ := ts.sessionManager.sessionValidationSnapshot(oldGeneration)
	fixture.replaceHandler()
	_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
	require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
	_, err = ts.sessionManager.callTool(ctx, "EOF", nil)
	require.NoError(t, err)
	fixture.replaceHandler()
	_, err = ts.sessionManager.callTool(ctx, "EOF", nil)
	require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
	generation := ts.sessionManager.clientGeneration
	epoch, pending := ts.sessionManager.sessionValidationSnapshot(generation)
	require.True(t, pending)
	ts.sessionManager.markSessionNeedsValidation(oldGeneration)
	ts.sessionManager.clearSessionValidation(oldGeneration, oldEpoch)
	currentEpoch, pending := ts.sessionManager.sessionValidationSnapshot(generation)
	require.True(t, pending)
	require.Equal(t, epoch, currentEpoch, "old validation results must not update the new generation")
	reused, err := ts.sessionManager.recreateSession(ctx, oldGeneration)
	require.NoError(t, err)
	require.True(t, reused)
	_, err = ts.sessionManager.callTool(ctx, "EOF", nil)
	require.NoError(t, err, "old recovery must preserve the new session's pending validation")
	require.Equal(t, int32(3), fixture.initializes.Load())
	require.Equal(t, int32(2), fixture.executions.Load())
}

func TestSessionRecovery_LaterListingDoesNotProbeTwice(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired=%t", expired), func(t *testing.T) {
			fixture := &recoveryServer{redirect: http.StatusTemporaryRedirect}
			remote := fixture.start(t)
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
				WithSessionReconnect(3), WithSessionTermination(time.Second),
				WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, ts.Init(ctx))
			if expired {
				fixture.replaceHandler()
			} else {
				fixture.onCall = func(w http.ResponseWriter, _ *http.Request) bool {
					http.Error(w, "ambiguous rejection", http.StatusNotFound)
					return true
				}
			}
			_, err := ts.sessionManager.callTool(ctx, "EOF", nil)
			require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)
			var lists atomic.Int32
			fixture.onList = func(http.ResponseWriter, *http.Request) bool {
				lists.Add(1)
				return false
			}
			require.NoError(t, ts.Init(ctx))
			want := int32(1)
			if expired {
				want++
			}
			require.Equal(t, want, lists.Load())
			_, pending := ts.sessionManager.sessionValidationSnapshot(ts.sessionManager.clientGeneration)
			require.False(t, pending)
			require.Equal(t, want, fixture.initializes.Load())
		})
	}
}

func waitForValidationSignal(t *testing.T, signal <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatal(message)
	}
}

// A failed invocation stays failed. A later, independently submitted invocation
// may restore a client only from reliable local state or its own rejected session.
func TestSessionRecovery_NewCallAfterUncertainOutcome(t *testing.T) {
	for _, restore := range []string{"usable session", "disconnected client", "expired session"} {
		t.Run(restore, func(t *testing.T) {
			fixture := &recoveryServer{mode: "drop first"}
			var effectMu sync.Mutex
			effects := map[string]int{}
			fixture.onExecute = func(req *tmcp.CallToolRequest) {
				effectMu.Lock()
				defer effectMu.Unlock()
				effects[req.Params.Arguments["operation"].(string)]++
			}
			remote := fixture.start(t)
			ts := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: remote.URL + "/mcp"},
				WithSessionReconnect(3), WithSessionTermination(time.Second), WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
			t.Cleanup(func() { require.NoError(t, ts.Close()) })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, ts.Init(ctx))
			old := ts.sessionManager.client
			oldID := old.(tmcp.SessionClient).GetSessionID()
			tools := ts.Tools(ctx)
			require.Len(t, tools, 1)
			callable := tools[0].(tool.CallableTool)
			result, firstErr := callable.Call(ctx, []byte(`{"operation":"first"}`))
			require.Nil(t, result)
			require.ErrorContains(t, firstErr, "execution outcome may be uncertain")
			require.ErrorIs(t, firstErr, tmcp.ErrHTTPRequestFailed)
			require.Equal(t, int32(1), fixture.calls.Load())
			require.Equal(t, int32(1), fixture.executions.Load())
			require.Equal(t, int32(1), fixture.initializes.Load())
			require.Zero(t, fixture.deletes.Load())
			require.Equal(t, http.StatusOK, recoveryListStatus(t, remote, oldID))
			wantCalls, wantInitializes, wantDeletes := int32(2), int32(1), int32(0)
			switch restore {
			case "disconnected client":
				require.NoError(t, old.Close())
				require.Equal(t, tmcp.StateDisconnected, old.GetState())
				wantInitializes, wantDeletes = 2, 1
			case "expired session":
				// Expire remote state without clearing the SDK's retained session ID.
				req, err := http.NewRequestWithContext(ctx, http.MethodDelete, remote.URL+"/mcp", nil)
				require.NoError(t, err)
				req.Header.Set("Mcp-Session-Id", oldID)
				response, err := remote.Client().Do(req)
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, response.StatusCode)
				require.NoError(t, response.Body.Close())
				require.Equal(t, http.StatusNotFound, recoveryListStatus(t, remote, oldID))
				wantCalls, wantInitializes, wantDeletes = 3, 2, 2
			}
			result, err := callable.Call(ctx, []byte(`{"operation":"second"}`))
			require.NoError(t, err)
			require.NotNil(t, result)
			require.ErrorContains(t, firstErr, "execution outcome may be uncertain")
			require.Equal(t, wantCalls, fixture.calls.Load())
			require.Equal(t, int32(2), fixture.executions.Load())
			effectMu.Lock()
			gotEffects := map[string]int{"first": effects["first"], "second": effects["second"]}
			effectMu.Unlock()
			require.Equal(t, map[string]int{"first": 1, "second": 1}, gotEffects)
			require.Equal(t, wantInitializes, fixture.initializes.Load())
			require.Equal(t, wantDeletes, fixture.deletes.Load())
			id := ts.sessionManager.client.(tmcp.SessionClient).GetSessionID()
			require.Equal(t, http.StatusOK, recoveryListStatus(t, remote, id))
			require.NoError(t, ts.Close())
			require.Equal(t, wantDeletes+1, fixture.deletes.Load())
		})
	}
}
