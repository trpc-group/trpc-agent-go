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
