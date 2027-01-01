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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	mcp "trpc.group/trpc-go/trpc-mcp-go"
)

const (
	mcpHelperEnv       = "ACP_TEST_MCP_HELPER"
	mcpHelperExitEnv   = "ACP_TEST_MCP_EXIT"
	mcpHelperPIDEnv    = "ACP_TEST_MCP_PID_FILE"
	mcpHelperValueEnv  = "ACP_TEST_MCP_VALUE"
	mcpHelperSecretEnv = "ACP_TEST_MCP_SECRET"
	mcpHelperToolEnv   = "ACP_TEST_MCP_TOOL_NAME"
	mcpHelperBlockEnv  = "ACP_TEST_MCP_BLOCK_FILE"
)

type applicationHTTPReqHandler struct {
	transport http.RoundTripper
}

func (h applicationHTTPReqHandler) Handle(
	ctx context.Context,
	client *http.Client,
	request *http.Request,
) (*http.Response, error) {
	request.Header.Set("X-Application-Handler", "applied")
	clientCopy := *client
	if h.transport != nil {
		clientCopy.Transport = h.transport
	}
	return clientCopy.Do(request.WithContext(ctx))
}

func TestMain(m *testing.M) {
	if os.Getenv(mcpHelperEnv) == "1" {
		runMCPTestServer()
		return
	}
	os.Exit(m.Run())
}

func runMCPTestServer() {
	if os.Getenv(mcpHelperExitEnv) == "1" {
		os.Exit(2)
	}
	pidFile := os.Getenv(mcpHelperPIDEnv)
	if pidFile != "" {
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}

	server := mcp.NewStdioServer("acp-test-server", "1.0.0")
	server.RegisterTool(
		mcp.NewTool("echo", mcp.WithDescription("Echo tool arguments")),
		func(_ context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			result, err := json.Marshal(request.Params.Arguments)
			if err != nil {
				return nil, err
			}
			return mcp.NewTextResult(string(result)), nil
		},
	)
	server.RegisterTool(
		mcp.NewTool("env", mcp.WithDescription("Read an environment variable")),
		func(_ context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			name, _ := request.Params.Arguments["name"].(string)
			return mcp.NewTextResult(os.Getenv(name)), nil
		},
	)
	server.RegisterTool(
		mcp.NewTool("pid", mcp.WithDescription("Return the server process ID")),
		func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewTextResult(strconv.Itoa(os.Getpid())), nil
		},
	)
	server.RegisterTool(
		mcp.NewTool("block", mcp.WithDescription("Block until the server stops")),
		func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if blockFile := os.Getenv(mcpHelperBlockEnv); blockFile != "" {
				if err := os.WriteFile(blockFile, []byte("started"), 0o600); err != nil {
					return nil, err
				}
			}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	)
	if toolName := os.Getenv(mcpHelperToolEnv); toolName != "" {
		server.RegisterTool(
			mcp.NewTool(toolName, mcp.WithDescription("Test collision tool")),
			func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewTextResult(toolName), nil
			},
		)
	}

	if err := server.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

func TestMCPPromptUsesStdioToolsAndEnvironment(t *testing.T) {
	run := &testRunner{}
	server, err := New(
		run,
		withSessionIDGenerator(func() string { return "mcp-session" }),
	)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	pidFile := filepath.Join(t.TempDir(), "server.pid")
	session, err := protocolAgent.NewSession(
		context.Background(),
		acpsdk.NewSessionRequest{
			Cwd: t.TempDir(),
			McpServers: []acpsdk.McpServer{
				testStdioMCPServer("Demo Server", "session-value", pidFile),
			},
		},
	)
	require.NoError(t, err)
	t.Cleanup(protocolAgent.shutdown)

	sessionState := protocolAgent.sessions[string(session.SessionId)]
	require.NotNil(t, sessionState)
	assert.ElementsMatch(t, []string{
		"demo_server_block",
		"demo_server_echo",
		"demo_server_env",
		"demo_server_pid",
	}, toolNames(sessionState.tools))

	var environmentValue string
	var echoArguments map[string]any
	var promptToolNames []string
	run.run = func(ctx context.Context) <-chan *event.Event {
		call := run.lastCall()
		promptToolNames = toolNames(call.options.AdditionalTools)
		environmentValue = textToolResult(t, callTool(
			t,
			ctx,
			call.options.AdditionalTools,
			"demo_server_env",
			`{"name":"ACP_TEST_MCP_VALUE"}`,
		))
		echoResult := textToolResult(t, callTool(
			t,
			ctx,
			call.options.AdditionalTools,
			"demo_server_echo",
			`{"text":"hello"}`,
		))
		require.NoError(t, json.Unmarshal([]byte(echoResult), &echoArguments))
		events := make(chan *event.Event)
		close(events)
		return events
	}

	response, err := protocolAgent.Prompt(
		context.Background(),
		acpsdk.PromptRequest{
			SessionId: session.SessionId,
			Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("use the tool")},
		},
	)
	require.NoError(t, err)
	assert.Equal(t, acpsdk.StopReasonEndTurn, response.StopReason)
	assert.Equal(t, "session-value", environmentValue)
	assert.Equal(t, map[string]any{"text": "hello"}, echoArguments)
	assert.ElementsMatch(t, []string{
		"demo_server_block",
		"demo_server_echo",
		"demo_server_env",
		"demo_server_pid",
	}, promptToolNames)

	pid := readPIDFile(t, pidFile)
	_, err = protocolAgent.CloseSession(
		context.Background(),
		acpsdk.CloseSessionRequest{SessionId: session.SessionId},
	)
	require.NoError(t, err)
	requireProcessExited(t, pid)
}

func TestMCPMultipleServersUsePrefixedIsolatedTools(t *testing.T) {
	server, err := New(
		&testRunner{},
		withSessionIDGenerator(func() string { return "mcp-multiple" }),
	)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	alphaPIDFile := filepath.Join(t.TempDir(), "alpha.pid")
	betaPIDFile := filepath.Join(t.TempDir(), "beta.pid")
	session, err := protocolAgent.NewSession(
		context.Background(),
		acpsdk.NewSessionRequest{
			Cwd: t.TempDir(),
			McpServers: []acpsdk.McpServer{
				testStdioMCPServer("Alpha", "alpha-value", alphaPIDFile),
				testStdioMCPServer("Beta Server", "beta-value", betaPIDFile),
			},
		},
	)
	require.NoError(t, err)
	t.Cleanup(protocolAgent.shutdown)
	sessionState := protocolAgent.sessions[string(session.SessionId)]
	require.NotNil(t, sessionState)
	assert.ElementsMatch(t, []string{
		"alpha_block",
		"alpha_echo",
		"alpha_env",
		"alpha_pid",
		"beta_server_block",
		"beta_server_echo",
		"beta_server_env",
		"beta_server_pid",
	}, toolNames(sessionState.tools))

	alphaPID := textToolResult(t, callTool(t, context.Background(), sessionState.tools, "alpha_pid", `{}`))
	betaPID := textToolResult(t, callTool(t, context.Background(), sessionState.tools, "beta_server_pid", `{}`))
	assert.NotEqual(t, alphaPID, betaPID)
	assert.Equal(t, "alpha-value", textToolResult(t, callTool(
		t,
		context.Background(),
		sessionState.tools,
		"alpha_env",
		`{"name":"ACP_TEST_MCP_VALUE"}`,
	)))
	assert.Equal(t, "beta-value", textToolResult(t, callTool(
		t,
		context.Background(),
		sessionState.tools,
		"beta_server_env",
		`{"name":"ACP_TEST_MCP_VALUE"}`,
	)))

	alphaPIDNumber := readPIDFile(t, alphaPIDFile)
	betaPIDNumber := readPIDFile(t, betaPIDFile)
	_, err = protocolAgent.CloseSession(
		context.Background(),
		acpsdk.CloseSessionRequest{SessionId: session.SessionId},
	)
	require.NoError(t, err)
	requireProcessExited(t, alphaPIDNumber)
	requireProcessExited(t, betaPIDNumber)
}

func TestMCPHTTPToolsAndHeaders(t *testing.T) {
	originalFactory := mcp.NewHTTPReqHandler
	t.Cleanup(func() {
		mcp.NewHTTPReqHandler = originalFactory
	})
	mcp.NewHTTPReqHandler = func(
		string,
		...mcp.HTTPReqHandlerOption,
	) mcp.HTTPReqHandler {
		return applicationHTTPReqHandler{}
	}

	const (
		authorization = "Bearer acp-http-secret"
		apiKey        = "acp-http-api-key"
		featureFirst  = "first-feature"
		featureSecond = "second-feature"
	)
	mcpServer := mcp.NewServer(
		"acp-http-test",
		"1.0.0",
		mcp.WithStatelessMode(true),
		mcp.WithPostSSEEnabled(false),
		mcp.WithGetSSEEnabled(false),
	)
	mcpServer.RegisterTool(
		mcp.NewTool("echo", mcp.WithDescription("Echo a message")),
		func(_ context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			message, _ := request.Params.Arguments["message"].(string)
			return mcp.NewTextResult(message), nil
		},
	)
	mcpHandler := mcpServer.HTTPHandler()
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		features := request.Header.Values("X-Feature")
		if request.Header.Get("Authorization") != authorization ||
			request.Header.Get("X-API-Key") != apiKey ||
			request.Header.Get("X-Application-Handler") != "applied" ||
			len(features) != 2 ||
			features[0] != featureFirst ||
			features[1] != featureSecond {
			http.Error(w, "missing MCP credentials", http.StatusUnauthorized)
			return
		}
		mcpHandler.ServeHTTP(w, request)
	}))
	defer httpServer.Close()

	server, err := New(
		&testRunner{},
		withSessionIDGenerator(func() string { return "mcp-http-session" }),
	)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	t.Cleanup(protocolAgent.shutdown)

	response, err := protocolAgent.NewSession(
		context.Background(),
		acpsdk.NewSessionRequest{
			Cwd: t.TempDir(),
			McpServers: []acpsdk.McpServer{{
				Http: &acpsdk.McpServerHttpInline{
					Name: "Remote API",
					Url:  httpServer.URL + "/mcp",
					Headers: []acpsdk.HttpHeader{
						{Name: "Authorization", Value: authorization},
						{Name: "X-API-Key", Value: apiKey},
						{Name: "X-Feature", Value: featureFirst},
						{Name: "X-Feature", Value: featureSecond},
					},
				},
			}},
		},
	)
	require.NoError(t, err)

	protocolAgent.mu.Lock()
	session := protocolAgent.sessions[string(response.SessionId)]
	protocolAgent.mu.Unlock()
	require.NotNil(t, session)
	result := callTool(
		t,
		context.Background(),
		session.tools,
		"remote_api_echo",
		`{"message":"hello over HTTP"}`,
	)
	assert.Equal(t, "hello over HTTP", textToolResult(t, result))

	_, err = protocolAgent.CloseSession(
		context.Background(),
		acpsdk.CloseSessionRequest{SessionId: response.SessionId},
	)
	require.NoError(t, err)
}

func TestMCPHTTPMissingHostnameRejectedBeforeConnection(t *testing.T) {
	var requests atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(remote.Close)
	remoteURL, err := url.Parse(remote.URL)
	require.NoError(t, err)

	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			server, err := New(&testRunner{})
			require.NoError(t, err)
			protocolAgent := newProtocolAgent(server)
			t.Cleanup(protocolAgent.shutdown)
			ctx, cancel := context.WithTimeout(context.Background(), defaultMCPInitTimeout)
			defer cancel()
			response, err := protocolAgent.NewSession(ctx, acpsdk.NewSessionRequest{
				Cwd: t.TempDir(),
				McpServers: []acpsdk.McpServer{
					// All configurations must be validated before any server is contacted.
					{Http: &acpsdk.McpServerHttpInline{Name: "valid", Url: remote.URL + "/mcp"}},
					{Http: &acpsdk.McpServerHttpInline{
						Name: "invalid", Url: scheme + "://:" + remoteURL.Port() + "/mcp",
					}},
				},
			})
			var requestError *acpsdk.RequestError
			require.ErrorAs(t, err, &requestError)
			assert.Equal(t, jsonRPCInvalidParamsCode, requestError.Code)
			assert.Empty(t, response.SessionId)
			assert.Empty(t, protocolAgent.sessions)
			assert.Zero(t, requests.Load())
		})
	}
}

func TestMCPHTTPInvalidHeadersRejectedBeforeConnection(t *testing.T) {
	var requests atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(remote.Close)
	for _, test := range []struct {
		name   string
		header acpsdk.HttpHeader
	}{
		{name: "invalid name", header: acpsdk.HttpHeader{Name: "X Bad", Value: "secret"}},
		{name: "invalid value", header: acpsdk.HttpHeader{Name: "X-Test", Value: "secret\r\nX-Injected: yes"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, err := New(&testRunner{})
			require.NoError(t, err)
			protocolAgent := newProtocolAgent(server)
			t.Cleanup(protocolAgent.shutdown)
			ctx, cancel := context.WithTimeout(context.Background(), defaultMCPInitTimeout)
			defer cancel()
			response, err := protocolAgent.NewSession(ctx, acpsdk.NewSessionRequest{
				Cwd: t.TempDir(),
				McpServers: []acpsdk.McpServer{
					{Http: &acpsdk.McpServerHttpInline{Name: "valid", Url: remote.URL + "/mcp"}},
					{Http: &acpsdk.McpServerHttpInline{
						Name: "invalid", Url: remote.URL + "/mcp", Headers: []acpsdk.HttpHeader{test.header},
					}},
				},
			})
			var requestError *acpsdk.RequestError
			require.ErrorAs(t, err, &requestError)
			assert.Equal(t, jsonRPCInvalidParamsCode, requestError.Code)
			assert.NotContains(t, err.Error(), "secret")
			assert.Empty(t, response.SessionId)
			assert.Empty(t, protocolAgent.sessions)
			assert.Zero(t, requests.Load())
		})
	}
}

func TestMCPHTTPPromptRecoversExpiredSession(t *testing.T) {
	for _, protocol := range []string{"http1", "http2"} {
		for _, route := range []struct {
			name   string
			status int
		}{
			{name: "direct"},
			{name: "same origin 307", status: http.StatusTemporaryRedirect},
			{name: "same origin 308", status: http.StatusPermanentRedirect},
		} {
			for _, test := range []struct {
				name    string
				headers []acpsdk.HttpHeader
			}{
				{name: "no static headers"},
				{
					name: "static headers",
					headers: []acpsdk.HttpHeader{
						{Name: "Authorization", Value: "Bearer reconnect-test-key"},
						{Name: "X-Feature", Value: "first"},
						{Name: "X-Feature", Value: "second"},
					},
				},
			} {
				t.Run(protocol+"/"+route.name+"/"+test.name, func(t *testing.T) {
					var executions, h2Requests atomic.Int32
					newHandler := func() http.Handler {
						server := mcp.NewServer("reconnect-test", "1.0.0",
							mcp.WithStatelessMode(false),
							mcp.WithPostSSEEnabled(false),
							mcp.WithGetSSEEnabled(false),
						)
						server.RegisterTool(mcp.NewTool("echo"),
							func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
								executions.Add(1)
								return mcp.NewTextResult("ok"), nil
							},
						)
						return server.HTTPHandler()
					}
					var mu sync.Mutex
					currentHandler := newHandler()
					var initializeHeaders, callHeaders []http.Header
					handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.ProtoMajor == 2 {
							h2Requests.Add(1)
						}
						if route.status != 0 && r.URL.Path == "/mcp" {
							http.Redirect(w, r, "/mcp/", route.status)
							return
						}
						if route.status != 0 && r.URL.Path == "/mcp/" {
							r.URL.Path = "/mcp"
						}
						if len(test.headers) > 0 &&
							(r.Header.Get("Authorization") != test.headers[0].Value ||
								!assert.Equal(t, []string{"first", "second"}, r.Header.Values("X-Feature"))) {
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
						}
						if err := json.Unmarshal(body, &request); err != nil {
							http.Error(w, err.Error(), http.StatusBadRequest)
							return
						}
						mu.Lock()
						switch request.Method {
						case "initialize":
							initializeHeaders = append(initializeHeaders, r.Header.Clone())
						case "tools/call":
							callHeaders = append(callHeaders, r.Header.Clone())
						}
						current := currentHandler
						mu.Unlock()
						current.ServeHTTP(w, r)
					})
					var remote *httptest.Server
					if protocol == "http2" {
						unstarted := httptest.NewUnstartedServer(handler)
						unstarted.EnableHTTP2 = true
						unstarted.StartTLS()
						remote = unstarted
					} else {
						remote = httptest.NewServer(handler)
					}
					t.Cleanup(remote.Close)
					if protocol == "http2" {
						originalFactory := mcp.NewHTTPReqHandler
						t.Cleanup(func() { mcp.NewHTTPReqHandler = originalFactory })
						transport := remote.Client().Transport
						mcp.NewHTTPReqHandler = func(string, ...mcp.HTTPReqHandlerOption) mcp.HTTPReqHandler {
							return applicationHTTPReqHandler{transport: transport}
						}
					}

					run := &testRunner{}
					server, err := New(run)
					require.NoError(t, err)
					protocolAgent := newProtocolAgent(server)
					t.Cleanup(protocolAgent.shutdown)
					ctx, cancel := context.WithTimeout(context.Background(), defaultMCPInitTimeout)
					defer cancel()
					session, err := protocolAgent.NewSession(ctx, acpsdk.NewSessionRequest{
						Cwd: t.TempDir(),
						McpServers: []acpsdk.McpServer{{Http: &acpsdk.McpServerHttpInline{
							Name: "remote", Url: remote.URL + "/mcp", Headers: test.headers,
						}}},
					})
					require.NoError(t, err)
					var results []string
					var callErrors []error
					run.run = func(ctx context.Context) <-chan *event.Event {
						candidate := findTool(run.lastCall().options.AdditionalTools, "remote_echo")
						require.NotNil(t, candidate)
						callable, ok := candidate.(tool.CallableTool)
						require.True(t, ok)
						result, err := callable.Call(ctx, []byte(`{}`))
						callErrors = append(callErrors, err)
						if err == nil {
							results = append(results, textToolResult(t, result))
						}
						events := make(chan *event.Event)
						close(events)
						return events
					}
					prompt := func() {
						response, err := protocolAgent.Prompt(ctx, acpsdk.PromptRequest{
							SessionId: session.SessionId,
							Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("use the tool")},
						})
						require.NoError(t, err)
						assert.Equal(t, acpsdk.StopReasonEndTurn, response.StopReason)
					}

					prompt()
					// Replace the remote server at the same URL so its old session is unknown.
					mu.Lock()
					currentHandler = newHandler()
					mu.Unlock()
					if route.status == 0 {
						prompt()
						prompt()
					} else {
						prompt()
						require.Len(t, callErrors, 2)
						require.ErrorIs(t, callErrors[1], mcp.ErrHTTPRequestFailed)
						require.ErrorContains(t, callErrors[1], "execution outcome may be uncertain")
						prompt()
						prompt()
					}
					assert.Equal(t, []string{"ok", "ok", "ok"}, results)
					assert.Equal(t, int32(3), executions.Load())
					wantCalls := 3
					if route.status != 0 {
						wantCalls = 4
					}
					assert.Equal(t, wantCalls, run.callCount())
					if protocol == "http2" {
						assert.NotZero(t, h2Requests.Load())
					} else {
						assert.Zero(t, h2Requests.Load())
					}
					mu.Lock()
					defer mu.Unlock()
					require.Len(t, initializeHeaders, 2)
					for _, headers := range initializeHeaders {
						assert.Empty(t, headers.Get("Mcp-Session-Id"))
					}
					require.Len(t, callHeaders, 4)
					oldID := callHeaders[0].Get("Mcp-Session-Id")
					newID := callHeaders[2].Get("Mcp-Session-Id")
					require.NotEmpty(t, oldID)
					require.NotEmpty(t, newID)
					assert.NotEqual(t, oldID, newID)
					assert.Equal(t, oldID, callHeaders[1].Get("Mcp-Session-Id"))
					assert.Equal(t, newID, callHeaders[3].Get("Mcp-Session-Id"))
				})
			}
		}
	}
}

func TestMCPHTTPSessionReconnectFailures(t *testing.T) {
	for _, test := range []struct {
		name             string
		status           int
		cancelInitialize bool
		wantInitializes  int32
		wantCalls        int32
	}{
		{name: "persistent 404", status: http.StatusNotFound, wantInitializes: 4, wantCalls: 4},
		{name: "HTTP 500", status: http.StatusInternalServerError, wantInitializes: 1, wantCalls: 1},
		{name: "canceled reinitialization", status: http.StatusNotFound, cancelInitialize: true, wantInitializes: 2, wantCalls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), defaultMCPInitTimeout)
			defer cancel()
			var initializes, calls, executions atomic.Int32
			server := mcp.NewServer("reconnect-failure-test", "1.0.0",
				mcp.WithStatelessMode(false),
				mcp.WithPostSSEEnabled(false),
				mcp.WithGetSSEEnabled(false),
			)
			server.RegisterTool(mcp.NewTool("echo"),
				func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					executions.Add(1)
					return mcp.NewTextResult("ok"), nil
				},
			)
			handler := server.HTTPHandler()
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				var request struct {
					Method string `json:"method"`
				}
				if err := json.Unmarshal(body, &request); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				switch request.Method {
				case "initialize":
					assert.Empty(t, r.Header.Get("Mcp-Session-Id"))
					if initializes.Add(1) > 1 && test.cancelInitialize {
						cancel()
						<-r.Context().Done()
						return
					}
				case "tools/call":
					calls.Add(1)
					assert.NotEmpty(t, r.Header.Get("Mcp-Session-Id"))
					http.Error(w, "remote MCP request rejected", test.status)
					return
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(remote.Close)
			tools, toolSets, err := initializeMCPServers(ctx, []acpsdk.McpServer{{
				Http: &acpsdk.McpServerHttpInline{Name: "remote", Url: remote.URL + "/mcp"},
			}})
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, closeMCPServers(context.Background(), toolSets, defaultShutdownTimeout))
			})
			candidate := findTool(tools, "remote_echo")
			require.NotNil(t, candidate)
			callable, ok := candidate.(tool.CallableTool)
			require.True(t, ok)
			result, err := callable.Call(ctx, []byte(`{}`))
			assert.Nil(t, result)
			if test.cancelInitialize {
				assert.ErrorIs(t, err, context.Canceled)
			} else {
				assert.ErrorContains(t, err, fmt.Sprintf("status code %d", test.status))
			}
			assert.Equal(t, test.wantInitializes, initializes.Load())
			assert.Equal(t, test.wantCalls, calls.Load())
			assert.Zero(t, executions.Load())
		})
	}
}

func TestMCPHTTPStatefulRedirects(t *testing.T) {
	for _, protocol := range []string{"http1", "http2"} {
		for _, config := range []struct {
			name    string
			headers []acpsdk.HttpHeader
		}{
			{name: "no static headers"},
			{
				name:    "static headers",
				headers: []acpsdk.HttpHeader{{Name: "X-API-Key", Value: "redirect-test-key"}},
			},
		} {
			t.Run(protocol+"/"+config.name, func(t *testing.T) {
				mcpServer := mcp.NewServer(
					"redirect-test", "1.0.0",
					mcp.WithStatelessMode(false),
					mcp.WithPostSSEEnabled(false),
					mcp.WithGetSSEEnabled(false),
				)
				mcpServer.RegisterTool(mcp.NewTool("echo"),
					func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return mcp.NewTextResult("ok"), nil
					},
				)
				mcpHandler := mcpServer.HTTPHandler()
				crossOriginHeaders := make(chan http.Header, 4)
				crossOriginServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					crossOriginHeaders <- r.Header.Clone()
					mcpHandler.ServeHTTP(w, r)
				}))
				t.Cleanup(crossOriginServer.Close)
				callHeaders := make(chan http.Header, 8)
				var h2Requests atomic.Int32
				httpHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.ProtoMajor == 2 {
						h2Requests.Add(1)
					}
					if r.Header.Get("X-Application-Handler") != "applied" {
						http.Error(w, "missing application header", http.StatusUnauthorized)
						return
					}
					for _, header := range config.headers {
						if r.Header.Get(header.Name) != header.Value {
							http.Error(w, "missing configured header", http.StatusUnauthorized)
							return
						}
					}
					body, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					r.Body = io.NopCloser(bytes.NewReader(body))
					var request struct {
						Method string `json:"method"`
						Params struct {
							Arguments struct {
								Redirect string `json:"redirect"`
								Status   int    `json:"status"`
							} `json:"arguments"`
						} `json:"params"`
					}
					if err := json.Unmarshal(body, &request); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					if request.Method == "tools/call" {
						callHeaders <- r.Header.Clone()
						if r.URL.Path == "/mcp" && request.Params.Arguments.Redirect != "" {
							http.Redirect(w, r, request.Params.Arguments.Redirect, request.Params.Arguments.Status)
							return
						}
					}
					r.URL.Path = "/mcp"
					mcpHandler.ServeHTTP(w, r)
				})
				var httpServer *httptest.Server
				if protocol == "http2" {
					unstarted := httptest.NewUnstartedServer(httpHandler)
					unstarted.EnableHTTP2 = true
					unstarted.StartTLS()
					httpServer = unstarted
				} else {
					httpServer = httptest.NewServer(httpHandler)
				}
				t.Cleanup(httpServer.Close)
				originalFactory := mcp.NewHTTPReqHandler
				t.Cleanup(func() { mcp.NewHTTPReqHandler = originalFactory })
				var transport http.RoundTripper
				if protocol == "http2" {
					transport = httpServer.Client().Transport
				}
				mcp.NewHTTPReqHandler = func(string, ...mcp.HTTPReqHandlerOption) mcp.HTTPReqHandler {
					return applicationHTTPReqHandler{transport: transport}
				}

				ctx, cancel := context.WithTimeout(context.Background(), defaultMCPInitTimeout)
				defer cancel()
				tools, toolSets, err := initializeMCPServers(ctx, []acpsdk.McpServer{{
					Http: &acpsdk.McpServerHttpInline{
						Name: "remote", Url: httpServer.URL + "/mcp", Headers: config.headers,
					},
				}})
				require.NoError(t, err)
				t.Cleanup(func() {
					require.NoError(t, closeMCPServers(context.Background(), toolSets, defaultShutdownTimeout))
				})
				candidate := findTool(tools, "remote_echo")
				require.NotNil(t, candidate)
				callable, ok := candidate.(tool.CallableTool)
				require.True(t, ok)
				for _, test := range []struct {
					name     string
					redirect string
					status   int
					wantErr  bool
				}{
					{name: "direct"},
					{name: "same origin 307", redirect: "/redirected", status: http.StatusTemporaryRedirect},
					{name: "same origin 308", redirect: "/redirected", status: http.StatusPermanentRedirect},
					{name: "cross origin 307", redirect: crossOriginServer.URL + "/mcp", status: http.StatusTemporaryRedirect, wantErr: true},
					{name: "cross origin 308", redirect: crossOriginServer.URL + "/mcp", status: http.StatusPermanentRedirect, wantErr: true},
				} {
					t.Run(test.name, func(t *testing.T) {
						arguments, err := json.Marshal(map[string]any{"redirect": test.redirect, "status": test.status})
						require.NoError(t, err)
						result, err := callable.Call(ctx, arguments)
						if test.wantErr {
							assert.ErrorContains(t, err, errMCPCrossOriginRedirect.Error())
							assert.Nil(t, result)
						} else {
							require.NoError(t, err)
							assert.Equal(t, "ok", textToolResult(t, result))
						}
						select {
						case headers := <-callHeaders:
							assert.NotEmpty(t, headers.Get("Mcp-Session-Id"))
						default:
							t.Fatal("tools/call did not reach the configured origin")
						}
						if !test.wantErr && test.redirect != "" {
							select {
							case headers := <-callHeaders:
								assert.NotEmpty(t, headers.Get("Mcp-Session-Id"))
							default:
								t.Fatal("tools/call did not follow the same-origin redirect")
							}
						}
						select {
						case headers := <-crossOriginHeaders:
							t.Errorf("cross-origin request received session ID %q", headers.Get("Mcp-Session-Id"))
						default:
						}
					})
				}
				if protocol == "http2" {
					assert.NotZero(t, h2Requests.Load())
				} else {
					assert.Zero(t, h2Requests.Load())
				}
			})
		}
	}
}

func TestMCPToolNameCollisionClosesAllServers(t *testing.T) {
	server, err := New(
		&testRunner{},
		withSessionIDGenerator(func() string { return "mcp-tool-collision" }),
	)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	t.Cleanup(protocolAgent.shutdown)
	firstPIDFile := filepath.Join(t.TempDir(), "first.pid")
	secondPIDFile := filepath.Join(t.TempDir(), "second.pid")

	_, err = protocolAgent.NewSession(
		context.Background(),
		acpsdk.NewSessionRequest{
			Cwd: t.TempDir(),
			McpServers: []acpsdk.McpServer{
				testStdioMCPServerWithTool("foo_bar", "first", firstPIDFile, "baz"),
				testStdioMCPServerWithTool("foo", "second", secondPIDFile, "bar_baz"),
			},
		},
	)
	require.ErrorContains(t, err, "conflict after server prefixing")
	var requestError *acpsdk.RequestError
	require.ErrorAs(t, err, &requestError)
	assert.Equal(t, jsonRPCInvalidParamsCode, requestError.Code)
	assert.Empty(t, protocolAgent.sessions)
	requireProcessExited(t, readPIDFile(t, firstPIDFile))
	requireProcessExited(t, readPIDFile(t, secondPIDFile))
}

func TestMCPToolNameConflictsWithACPFileTool(t *testing.T) {
	server, err := New(
		&testRunner{},
		WithClientFileWriteEnabled(true),
		withSessionIDGenerator(func() string { return "mcp-acp-tool-collision" }),
	)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	t.Cleanup(protocolAgent.shutdown)
	_, err = protocolAgent.Initialize(
		context.Background(),
		acpsdk.InitializeRequest{
			ProtocolVersion: acpsdk.ProtocolVersionNumber,
			ClientCapabilities: acpsdk.ClientCapabilities{
				Fs: acpsdk.FileSystemCapabilities{
					WriteTextFile: true,
				},
			},
		},
	)
	require.NoError(t, err)
	pidFile := filepath.Join(t.TempDir(), "server.pid")

	_, err = protocolAgent.NewSession(
		context.Background(),
		acpsdk.NewSessionRequest{
			Cwd: t.TempDir(),
			McpServers: []acpsdk.McpServer{
				testStdioMCPServerWithTool(
					"trpc_acp",
					"value",
					pidFile,
					"write_text_file",
				),
			},
		},
	)
	require.ErrorContains(t, err, "ACP session tool names must be unique")
	var requestError *acpsdk.RequestError
	require.ErrorAs(t, err, &requestError)
	assert.Equal(t, jsonRPCInvalidParamsCode, requestError.Code)
	assert.Empty(t, protocolAgent.sessions)
	server.sessionMu.Lock()
	assert.Empty(t, server.activeSessionIDs)
	server.sessionMu.Unlock()
	requireProcessExited(t, readPIDFile(t, pidFile))
}

func TestCanceledNewSessionClosesPreparedMCPServers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server, err := New(
		&testRunner{},
		withSessionIDGenerator(func() string {
			cancel()
			return "mcp-canceled-session"
		}),
	)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	pidFile := filepath.Join(t.TempDir(), "server.pid")

	_, err = protocolAgent.NewSession(
		ctx,
		acpsdk.NewSessionRequest{
			Cwd: t.TempDir(),
			McpServers: []acpsdk.McpServer{
				testStdioMCPServer("Canceled", "value", pidFile),
			},
		},
	)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, protocolAgent.sessions)
	assert.Zero(t, activeSessionIDCount(server))
	requireProcessExited(t, readPIDFile(t, pidFile))
}

func TestMCPCallToolUsesPromptContextInsteadOfInitTimeout(t *testing.T) {
	tools, toolSets, err := initializeMCPServersWithTimeout(
		context.Background(),
		[]acpsdk.McpServer{testStdioMCPServer("calltimeout", "value", "")},
		300*time.Millisecond,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		closeMCPServers(context.Background(), toolSets, time.Second)
	})
	blocking := findTool(tools, "calltimeout_block")
	require.NotNil(t, blocking)

	callCtx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	started := time.Now()
	callDone := make(chan error, 1)
	go func() {
		_, callErr := blocking.(tool.CallableTool).Call(callCtx, []byte(`{}`))
		callDone <- callErr
	}()
	select {
	case err = <-callDone:
		require.Error(t, err)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		elapsed := time.Since(started)
		assert.GreaterOrEqual(t, elapsed, 500*time.Millisecond)
		assert.Less(t, elapsed, 2*time.Second)
	case <-time.After(2 * time.Second):
		t.Fatal("MCP tool call did not return after its context deadline")
	}
}

func TestMCPSessionsUseSeparateProcesses(t *testing.T) {
	nextSessionID := 0
	server, err := New(
		&testRunner{},
		withSessionIDGenerator(func() string {
			nextSessionID++
			return fmt.Sprintf("mcp-session-%d", nextSessionID)
		}),
	)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	firstPIDFile := filepath.Join(t.TempDir(), "first.pid")
	secondPIDFile := filepath.Join(t.TempDir(), "second.pid")
	first, err := protocolAgent.NewSession(
		context.Background(),
		acpsdk.NewSessionRequest{
			Cwd:        t.TempDir(),
			McpServers: []acpsdk.McpServer{testStdioMCPServer("Shared", "first", firstPIDFile)},
		},
	)
	require.NoError(t, err)
	t.Cleanup(protocolAgent.shutdown)
	second, err := protocolAgent.NewSession(
		context.Background(),
		acpsdk.NewSessionRequest{
			Cwd:        t.TempDir(),
			McpServers: []acpsdk.McpServer{testStdioMCPServer("Shared", "second", secondPIDFile)},
		},
	)
	require.NoError(t, err)

	firstState := protocolAgent.sessions[string(first.SessionId)]
	secondState := protocolAgent.sessions[string(second.SessionId)]
	require.NotNil(t, firstState)
	require.NotNil(t, secondState)
	firstPID := textToolResult(t, callTool(t, context.Background(), firstState.tools, "shared_pid", `{}`))
	secondPID := textToolResult(t, callTool(t, context.Background(), secondState.tools, "shared_pid", `{}`))
	assert.NotEqual(t, firstPID, secondPID)
	assert.Equal(t, "first", textToolResult(t, callTool(
		t,
		context.Background(),
		firstState.tools,
		"shared_env",
		`{"name":"ACP_TEST_MCP_VALUE"}`,
	)))
	assert.Equal(t, "second", textToolResult(t, callTool(
		t,
		context.Background(),
		secondState.tools,
		"shared_env",
		`{"name":"ACP_TEST_MCP_VALUE"}`,
	)))

	firstPIDNumber := readPIDFile(t, firstPIDFile)
	secondPIDNumber := readPIDFile(t, secondPIDFile)
	protocolAgent.shutdown()
	requireProcessExited(t, firstPIDNumber)
	requireProcessExited(t, secondPIDNumber)
}

func TestMCPInitializationFailureCleansUpAndDoesNotUseSessionID(t *testing.T) {
	server, err := New(
		&testRunner{},
		withSessionIDGenerator(func() string { return "mcp-after-failure" }),
	)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	pidFile := filepath.Join(t.TempDir(), "first.pid")
	failing := testStdioMCPServer("Failing", "unused", "")
	failing.Stdio.Env = append(failing.Stdio.Env, acpsdk.EnvVariable{
		Name:  mcpHelperExitEnv,
		Value: "1",
	}, acpsdk.EnvVariable{
		Name:  mcpHelperSecretEnv,
		Value: "top-secret",
	})

	_, err = protocolAgent.NewSession(
		context.Background(),
		acpsdk.NewSessionRequest{
			Cwd: t.TempDir(),
			McpServers: []acpsdk.McpServer{
				testStdioMCPServer("First", "first", pidFile),
				failing,
			},
		},
	)
	require.Error(t, err)
	var requestError *acpsdk.RequestError
	require.ErrorAs(t, err, &requestError)
	assert.Equal(t, jsonRPCInternalErrorCode, requestError.Code)
	assert.NotContains(t, err.Error(), "top-secret")
	requireProcessExited(t, readPIDFile(t, pidFile))

	session, err := protocolAgent.NewSession(
		context.Background(),
		acpsdk.NewSessionRequest{Cwd: t.TempDir()},
	)
	require.NoError(t, err)
	assert.Equal(t, acpsdk.SessionId("mcp-after-failure"), session.SessionId)
	protocolAgent.shutdown()
}

func TestMCPNewSessionRejectedDuringShutdownSkipsToolsetInitialization(t *testing.T) {
	server, err := New(
		&testRunner{},
		withSessionIDGenerator(func() string { return "mcp-shutdown-session" }),
	)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	t.Cleanup(protocolAgent.shutdown)
	protocolAgent.shutdownWithTimeout(time.Second)

	pidFile := filepath.Join(t.TempDir(), "server.pid")
	_, err = protocolAgent.NewSession(
		context.Background(),
		acpsdk.NewSessionRequest{
			Cwd:        t.TempDir(),
			McpServers: []acpsdk.McpServer{testStdioMCPServer("Shutdown", "value", pidFile)},
		},
	)
	require.ErrorContains(t, err, "shutting down")
	assert.Empty(t, protocolAgent.sessions)
	_, statErr := os.Stat(pidFile)
	assert.True(t, os.IsNotExist(statErr))
	server.sessionMu.Lock()
	defer server.sessionMu.Unlock()
	assert.Empty(t, server.activeSessionIDs)
}

func TestMCPPromptCancellationCancelsToolCall(t *testing.T) {
	run := &testRunner{}
	server, err := New(
		run,
		withSessionIDGenerator(func() string { return "mcp-cancel" }),
	)
	require.NoError(t, err)
	protocolAgent := newProtocolAgent(server)
	blockFile := filepath.Join(t.TempDir(), "block.started")
	blockingServer := testStdioMCPServer("Blocking", "value", "")
	blockingServer.Stdio.Env = append(blockingServer.Stdio.Env, acpsdk.EnvVariable{
		Name:  mcpHelperBlockEnv,
		Value: blockFile,
	})
	session, err := protocolAgent.NewSession(
		context.Background(),
		acpsdk.NewSessionRequest{
			Cwd:        t.TempDir(),
			McpServers: []acpsdk.McpServer{blockingServer},
		},
	)
	require.NoError(t, err)
	t.Cleanup(protocolAgent.shutdown)
	callDone := make(chan error, 1)
	run.run = func(ctx context.Context) <-chan *event.Event {
		events := make(chan *event.Event)
		go func() {
			defer close(events)
			call := run.lastCall()
			blocking := findTool(call.options.AdditionalTools, "blocking_block")
			if blocking == nil {
				callDone <- errors.New("blocking tool not found")
				return
			}
			_, callErr := blocking.(tool.CallableTool).Call(ctx, []byte(`{}`))
			callDone <- callErr
		}()
		return events
	}

	promptDone := make(chan struct {
		response acpsdk.PromptResponse
		err      error
	}, 1)
	go func() {
		response, promptErr := protocolAgent.Prompt(
			context.Background(),
			acpsdk.PromptRequest{
				SessionId: session.SessionId,
				Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("block")},
			},
		)
		promptDone <- struct {
			response acpsdk.PromptResponse
			err      error
		}{response: response, err: promptErr}
	}()
	waitForBlockSignal(t, blockFile, callDone)
	require.NoError(t, protocolAgent.Cancel(
		context.Background(),
		acpsdk.CancelNotification{SessionId: session.SessionId},
	))
	select {
	case callErr := <-callDone:
		assert.ErrorIs(t, callErr, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("MCP tool call was not canceled")
	}
	select {
	case got := <-promptDone:
		require.NoError(t, got.err)
		assert.Equal(t, acpsdk.StopReasonCancelled, got.response.StopReason)
	case <-time.After(5 * time.Second):
		t.Fatal("prompt did not return after cancellation")
	}
	protocolAgent.shutdown()
}

func testStdioMCPServer(name, value, pidFile string) acpsdk.McpServer {
	env := []acpsdk.EnvVariable{
		{Name: mcpHelperEnv, Value: "1"},
		{Name: mcpHelperValueEnv, Value: value},
	}
	if pidFile != "" {
		env = append(env, acpsdk.EnvVariable{Name: mcpHelperPIDEnv, Value: pidFile})
	}
	return acpsdk.McpServer{
		Stdio: &acpsdk.McpServerStdio{
			Name:    name,
			Command: os.Args[0],
			Env:     env,
		},
	}
}

func waitForBlockSignal(t *testing.T, path string, callDone <-chan error) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case err := <-callDone:
			t.Fatalf("MCP tool returned before blocking: %v", err)
		default:
		}
		if _, err := os.Stat(path); err == nil {
			return
		} else if !os.IsNotExist(err) {
			t.Fatalf("stat MCP block signal: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("MCP block handler did not signal request acceptance")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func testStdioMCPServerWithTool(
	name string,
	value string,
	pidFile string,
	toolName string,
) acpsdk.McpServer {
	server := testStdioMCPServer(name, value, pidFile)
	server.Stdio.Env = append(server.Stdio.Env, acpsdk.EnvVariable{
		Name:  mcpHelperToolEnv,
		Value: toolName,
	})
	return server
}

func findTool(tools []tool.Tool, name string) tool.Tool {
	for _, candidate := range tools {
		if candidate != nil && candidate.Declaration().Name == name {
			return candidate
		}
	}
	return nil
}

func callTool(
	t *testing.T,
	ctx context.Context,
	tools []tool.Tool,
	name string,
	arguments string,
) any {
	t.Helper()
	candidate := findTool(tools, name)
	require.NotNil(t, candidate, "tool %q not found", name)
	callable, ok := candidate.(tool.CallableTool)
	require.True(t, ok)
	result, err := callable.Call(ctx, []byte(arguments))
	require.NoError(t, err)
	return result
}

func textToolResult(t *testing.T, result any) string {
	t.Helper()
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	var contents []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	require.NoError(t, json.Unmarshal(raw, &contents))
	require.NotEmpty(t, contents)
	return contents[0].Text
}

func toolNames(tools []tool.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, candidate := range tools {
		names = append(names, candidate.Declaration().Name)
	}
	return names
}

func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	pid, err := strconv.Atoi(string(data))
	require.NoError(t, err)
	require.Positive(t, pid)
	return pid
}

func requireProcessExited(t *testing.T, pid int) {
	t.Helper()
	if !processExitCheckSupported() {
		t.Skip("process exit signal check is not supported on this platform")
	}
	require.Eventually(t, func() bool {
		process, err := os.FindProcess(pid)
		if err != nil {
			return true
		}
		return processHasExited(process)
	}, 5*time.Second, 20*time.Millisecond, "expected process %d to exit", pid)
}
