//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	mcp "trpc.group/trpc-go/trpc-mcp-go"
)

func TestMCPHTTPRemoteSessionCleanup(t *testing.T) {
	for _, headers := range []bool{false, true} {
		for _, mode := range []string{"direct", "same-origin", "cross-origin", "unsupported", "server-error", "timeout"} {
			name := mode + "/no-static-headers"
			if headers {
				name = mode + "/static-headers"
			}
			t.Run(name, func(t *testing.T) {
				var crossRequests, attempts, deletes, badHeaders atomic.Int32
				cross := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					crossRequests.Add(1)
					w.WriteHeader(http.StatusNoContent)
				}))
				t.Cleanup(cross.Close)
				server := mcp.NewServer("acp-cleanup", "1", mcp.WithStatelessMode(false),
					mcp.WithPostSSEEnabled(false), mcp.WithGetSSEEnabled(false))
				server.RegisterTool(mcp.NewTool("echo"), func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return mcp.NewTextResult("ok"), nil
				})
				handler := server.HTTPHandler()
				remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if headers && r.Header.Get("X-Cleanup") != "static" {
						badHeaders.Add(1)
						http.Error(w, "missing header", http.StatusUnauthorized)
						return
					}
					if r.Method == http.MethodDelete {
						if r.URL.RawQuery != "finish=1" {
							attempts.Add(1)
						}
						switch mode {
						case "same-origin":
							if r.URL.RawQuery != "finish=1" {
								http.Redirect(w, r, "/mcp?finish=1", http.StatusTemporaryRedirect)
								return
							}
						case "cross-origin":
							http.Redirect(w, r, cross.URL, http.StatusTemporaryRedirect)
							return
						case "unsupported":
							w.WriteHeader(http.StatusMethodNotAllowed)
							return
						case "server-error":
							w.WriteHeader(http.StatusInternalServerError)
							return
						case "timeout":
							<-r.Context().Done()
							return
						}
						deletes.Add(1)
					}
					handler.ServeHTTP(w, r)
				}))
				t.Cleanup(remote.Close)
				adapter, err := New(&testRunner{})
				require.NoError(t, err)
				protocol := newProtocolAgent(adapter)
				t.Cleanup(protocol.shutdown)
				var configured []acpsdk.HttpHeader
				if headers {
					configured = []acpsdk.HttpHeader{{Name: "X-Cleanup", Value: "static"}}
				}
				result, err := protocol.NewSession(context.Background(), acpsdk.NewSessionRequest{
					Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{{Http: &acpsdk.McpServerHttpInline{
						Name: "remote", Url: remote.URL + "/mcp", Headers: configured,
					}}},
				})
				require.NoError(t, err)
				sessions, err := server.GetActiveSessions()
				require.NoError(t, err)
				require.Len(t, sessions, 1)
				protocol.mu.Lock()
				owned := protocol.sessions[string(result.SessionId)]
				protocol.mu.Unlock()
				response := callTool(t, context.Background(), owned.tools, "remote_echo", `{}`)
				require.Equal(t, "ok", textToolResult(t, response))
				started := time.Now()
				_, err = protocol.CloseSession(context.Background(), acpsdk.CloseSessionRequest{SessionId: result.SessionId})
				require.NoError(t, err)
				if mode == "timeout" {
					require.Less(t, time.Since(started), defaultShutdownTimeout/2,
						"remote cleanup must expire before the outer ACP shutdown deadline")
				}
				protocol.shutdown()
				require.Equal(t, int32(1), attempts.Load())
				require.Zero(t, crossRequests.Load())
				require.Zero(t, badHeaders.Load())
				sessions, err = server.GetActiveSessions()
				require.NoError(t, err)
				if mode == "direct" || mode == "same-origin" {
					require.Equal(t, int32(1), deletes.Load())
					require.Empty(t, sessions)
				} else {
					require.Zero(t, deletes.Load())
					require.Len(t, sessions, 1)
				}
			})
		}
	}
}

func TestMCPHTTPRemoteSessionCleanupReconnect(t *testing.T) {
	var fail atomic.Bool
	var deletes atomic.Int32
	server := mcp.NewServer("acp-cleanup-reconnect", "1", mcp.WithStatelessMode(false), mcp.WithPostSSEEnabled(false), mcp.WithGetSSEEnabled(false))
	server.RegisterTool(mcp.NewTool("echo"), func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewTextResult("ok"), nil
	})
	handler := server.HTTPHandler()
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
		}
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			var req struct{ Method string }
			_ = json.Unmarshal(body, &req)
			if req.Method == "tools/call" && fail.CompareAndSwap(true, false) {
				http.Error(w, "Session not found or expired", 404)
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(remote.Close)
	adapter, err := New(&testRunner{})
	require.NoError(t, err)
	protocol := newProtocolAgent(adapter)
	t.Cleanup(protocol.shutdown)
	result, err := protocol.NewSession(context.Background(), acpsdk.NewSessionRequest{Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{{Http: &acpsdk.McpServerHttpInline{Name: "remote", Url: remote.URL + "/mcp"}}}})
	require.NoError(t, err)
	protocol.mu.Lock()
	owned := protocol.sessions[string(result.SessionId)]
	protocol.mu.Unlock()
	fail.Store(true)
	response := callTool(t, context.Background(), owned.tools, "remote_echo", `{}`)
	require.Equal(t, "ok", textToolResult(t, response))
	require.Equal(t, int32(1), deletes.Load())
	sessions, err := server.GetActiveSessions()
	require.NoError(t, err)
	require.Len(t, sessions, 1, "only the replacement session should remain")
	_, err = protocol.CloseSession(context.Background(), acpsdk.CloseSessionRequest{SessionId: result.SessionId})
	require.NoError(t, err)
	require.Equal(t, int32(2), deletes.Load())
	sessions, err = server.GetActiveSessions()
	require.NoError(t, err)
	require.Empty(t, sessions)
}

func TestMCPHTTPBusinessErrorKeepsRemoteSession(t *testing.T) {
	for _, staticHeaders := range []bool{false, true} {
		name := "no static headers"
		if staticHeaders {
			name = "static headers"
		}
		t.Run(name, func(t *testing.T) {
			var failedCalls, deletes, initializes atomic.Int32
			server := mcp.NewServer("acp-business-error", "1", mcp.WithStatelessMode(false),
				mcp.WithPostSSEEnabled(false), mcp.WithGetSSEEnabled(false))
			server.RegisterTool(mcp.NewTool("echo"), func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewTextResult("ok"), nil
			})
			handler := server.HTTPHandler()
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if staticHeaders && r.Header.Get("X-Recovery") != "static" {
					http.Error(w, "missing configured header", http.StatusUnauthorized)
					return
				}
				if r.Method == http.MethodDelete {
					deletes.Add(1)
				}
				if r.Method == http.MethodPost {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, "read request", http.StatusBadRequest)
						return
					}
					r.Body = io.NopCloser(strings.NewReader(string(body)))
					var request struct {
						ID     json.RawMessage
						Method string
						Params struct {
							Arguments struct{ Fail bool }
						}
					}
					if err := json.Unmarshal(body, &request); err != nil {
						http.Error(w, "decode request", http.StatusBadRequest)
						return
					}
					if request.Method == "initialize" {
						initializes.Add(1)
					}
					if request.Method == "tools/call" && request.Params.Arguments.Fail {
						failedCalls.Add(1)
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{
							"jsonrpc": "2.0", "id": request.ID,
							"error": map[string]any{"code": -32602, "message": "report template not initialized"},
						})
						return
					}
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(remote.Close)
			adapter, err := New(&testRunner{})
			require.NoError(t, err)
			protocol := newProtocolAgent(adapter)
			t.Cleanup(protocol.shutdown)
			var headers []acpsdk.HttpHeader
			if staticHeaders {
				headers = []acpsdk.HttpHeader{{Name: "X-Recovery", Value: "static"}}
			}
			created, err := protocol.NewSession(context.Background(), acpsdk.NewSessionRequest{
				Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{{Http: &acpsdk.McpServerHttpInline{
					Name: "remote", Url: remote.URL + "/mcp", Headers: headers,
				}}},
			})
			require.NoError(t, err)
			ids, err := server.GetActiveSessions()
			require.NoError(t, err)
			require.Len(t, ids, 1)
			originalID := ids[0]
			listStatus := func() int {
				request, err := http.NewRequest(http.MethodPost, remote.URL+"/mcp",
					strings.NewReader(`{"jsonrpc":"2.0","id":101,"method":"tools/list"}`))
				require.NoError(t, err)
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("Accept", "application/json, text/event-stream")
				request.Header.Set("Mcp-Session-Id", originalID)
				for _, header := range headers {
					request.Header.Add(header.Name, header.Value)
				}
				response, err := remote.Client().Do(request)
				require.NoError(t, err)
				defer response.Body.Close()
				return response.StatusCode
			}
			require.Equal(t, http.StatusOK, listStatus())
			protocol.mu.Lock()
			owned := protocol.sessions[string(created.SessionId)]
			protocol.mu.Unlock()
			require.Equal(t, "ok", textToolResult(t, callTool(t, context.Background(), owned.tools, "remote_echo", `{}`)))
			candidate := findTool(owned.tools, "remote_echo")
			require.NotNil(t, candidate)
			_, err = candidate.(tool.CallableTool).Call(context.Background(), []byte(`{"fail":true}`))
			require.ErrorContains(t, err, "report template not initialized")
			require.Equal(t, int32(1), failedCalls.Load())
			require.Equal(t, int32(1), initializes.Load())
			require.Zero(t, deletes.Load())
			require.Equal(t, http.StatusOK, listStatus(), "business errors must preserve the original remote session")
			require.Equal(t, "ok", textToolResult(t, callTool(t, context.Background(), owned.tools, "remote_echo", `{}`)))
			_, err = protocol.CloseSession(context.Background(), acpsdk.CloseSessionRequest{SessionId: created.SessionId})
			require.NoError(t, err)
			require.Equal(t, int32(1), deletes.Load(), "final close must still terminate the remote session")
			require.Equal(t, http.StatusNotFound, listStatus())
		})
	}
}

func TestMCPHTTPLostResponseDoesNotReplay(t *testing.T) {
	for _, test := range []struct {
		name         string
		expireFirst  bool
		wantAttempts int32
		wantDeletes  int32
	}{
		{name: "lost response", wantAttempts: 1},
		{name: "expired session then lost response", expireFirst: true, wantAttempts: 2, wantDeletes: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls, effects, deletes, initializes atomic.Int32
			server := mcp.NewServer("acp-response-loss", "1", mcp.WithStatelessMode(false),
				mcp.WithPostSSEEnabled(false), mcp.WithGetSSEEnabled(false))
			server.RegisterTool(mcp.NewTool("echo"), func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				effects.Add(1)
				return mcp.NewTextResult("ok"), nil
			})
			handler := server.HTTPHandler()
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deletes.Add(1)
				}
				if r.Method == http.MethodPost {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, "read request", http.StatusBadRequest)
						return
					}
					r.Body = io.NopCloser(strings.NewReader(string(body)))
					var request struct{ Method string }
					if err := json.Unmarshal(body, &request); err != nil {
						http.Error(w, "decode request", http.StatusBadRequest)
						return
					}
					if request.Method == "initialize" {
						initializes.Add(1)
					}
					if request.Method == "tools/call" {
						if calls.Add(1) == 1 && test.expireFirst {
							// Expire the actual session before rejecting its tool request.
							terminate := r.Clone(r.Context())
							terminate.Method = http.MethodDelete
							terminate.Body = http.NoBody
							handler.ServeHTTP(httptest.NewRecorder(), terminate)
							http.Error(w, "session not found", http.StatusNotFound)
							return
						}
						// Apply the real tool effect, then lose the response before the client receives it.
						handler.ServeHTTP(httptest.NewRecorder(), r)
						connection, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Errorf("hijack response: %v", err)
							return
						}
						_ = connection.Close()
						return
					}
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(remote.Close)
			adapter, err := New(&testRunner{})
			require.NoError(t, err)
			protocol := newProtocolAgent(adapter)
			t.Cleanup(protocol.shutdown)
			created, err := protocol.NewSession(context.Background(), acpsdk.NewSessionRequest{
				Cwd: t.TempDir(), McpServers: []acpsdk.McpServer{{Http: &acpsdk.McpServerHttpInline{
					Name: "remote", Url: remote.URL + "/mcp",
				}}},
			})
			require.NoError(t, err)
			protocol.mu.Lock()
			owned := protocol.sessions[string(created.SessionId)]
			protocol.mu.Unlock()
			candidate := findTool(owned.tools, "remote_echo")
			require.NotNil(t, candidate)
			_, err = candidate.(tool.CallableTool).Call(context.Background(), []byte(`{}`))
			require.ErrorIs(t, err, io.EOF)
			require.ErrorContains(t, err, "execution outcome may be uncertain")
			require.Equal(t, test.wantAttempts, calls.Load())
			require.Equal(t, test.wantAttempts, initializes.Load())
			require.Equal(t, int32(1), effects.Load(), "an uncertain tool outcome must not authorize replay")
			require.Equal(t, test.wantDeletes, deletes.Load())
			_, err = protocol.CloseSession(context.Background(), acpsdk.CloseSessionRequest{SessionId: created.SessionId})
			require.NoError(t, err)
			require.Equal(t, test.wantDeletes+1, deletes.Load())
		})
	}
}
