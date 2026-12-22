//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	tmcp "trpc.group/trpc-go/trpc-mcp-go"
)

type dynamicHeaderContextKey struct{}

func TestToolSet_HTTPTypeUnionSchema(t *testing.T) {
	inputSchema := json.RawMessage(`{"type":"object","properties":{"limit":{"type":["null","integer"],"default":50}}}`)
	outputSchema := json.RawMessage(`{"type":"object","properties":{"count":{"type":["integer","null"]}}}`)
	arguments := make(chan map[string]any, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if request.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any = map[string]any{}
		switch request.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": "2025-03-26",
				"serverInfo":      map[string]any{"name": "schema-test", "version": "1.0.0"},
				"capabilities":    map[string]any{},
			}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{
				"name": "read_records", "inputSchema": inputSchema, "outputSchema": outputSchema,
			}}}
		case "tools/call":
			args, _ := request.Params["arguments"].(map[string]any)
			arguments <- args
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	toolSet := NewMCPToolSet(ConnectionConfig{Transport: "streamable", ServerURL: server.URL},
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)))
	defer func() { require.NoError(t, toolSet.Close()) }()
	require.NoError(t, toolSet.Init(ctx))
	tools := toolSet.Tools(ctx)
	require.Len(t, tools, 1)
	declaration := tools[0].Declaration()
	for _, schema := range []*tool.Schema{
		declaration.InputSchema.Properties["limit"], declaration.OutputSchema.Properties["count"],
	} {
		require.Empty(t, schema.Type)
		require.Len(t, schema.AnyOf, 2)
	}
	require.Equal(t, "null", declaration.InputSchema.Properties["limit"].AnyOf[0].Type)
	require.Equal(t, "integer", declaration.InputSchema.Properties["limit"].AnyOf[1].Type)
	require.Equal(t, float64(50), declaration.InputSchema.Properties["limit"].Default)
	require.Equal(t, "integer", declaration.OutputSchema.Properties["count"].AnyOf[0].Type)
	require.Equal(t, "null", declaration.OutputSchema.Properties["count"].AnyOf[1].Type)
	require.Empty(t, declaration.InputSchema.Required, "optional and nullable are independent")
	callable, ok := tools[0].(tool.CallableTool)
	require.True(t, ok)
	for _, tc := range []struct {
		args string
		want any
	}{
		{`{"limit":100}`, float64(100)},
		{`{"limit":null}`, nil},
		{`{"limit":"100"}`, "100"},
	} {
		_, err := callable.Call(ctx, []byte(tc.args))
		require.NoError(t, err)
		select {
		case received := <-arguments:
			require.Contains(t, received, "limit")
			require.Equal(t, tc.want, received["limit"], "the client must not coerce argument types")
		case <-ctx.Done():
			t.Fatal("tools/call was not received")
		}
	}
}

// TestToolSet_PerRequestHeadersViaBeforeRequest verifies that a user-supplied
// mcp.WithHTTPBeforeRequest hook (passed through WithMCPOptions) observes the
// per-call context for every outgoing MCP HTTP request, so callers can read
// context values and inject request-scoped headers such as per-user auth
// tokens.
func TestToolSet_PerRequestHeadersViaBeforeRequest(t *testing.T) {
	handler := &recordingMCPHTTPHandler{}
	toolSet := NewMCPToolSet(
		ConnectionConfig{
			Transport: "streamable",
			ServerURL: "http://mcp.test",
			Headers: map[string]string{
				"X-Static": "static",
			},
		},
		WithMCPOptions(
			tmcp.WithClientGetSSEEnabled(false),
			tmcp.WithHTTPReqHandler(handler),
			tmcp.WithHTTPBeforeRequest(
				func(ctx context.Context, req *http.Request) error {
					token, ok := ctx.Value(dynamicHeaderContextKey{}).(string)
					if !ok || token == "" {
						return nil
					}
					req.Header.Set("Authorization", "Bearer "+token)
					req.Header.Set("X-Dynamic", token)
					return nil
				},
			),
		),
	)
	defer func() { _ = toolSet.Close() }()

	initCtx := context.WithValue(
		context.Background(),
		dynamicHeaderContextKey{},
		"init-token",
	)
	require.NoError(t, toolSet.sessionManager.connect(initCtx))

	callCtx := context.WithValue(
		context.Background(),
		dynamicHeaderContextKey{},
		"call-token",
	)
	_, err := toolSet.sessionManager.callTool(
		callCtx,
		"echo",
		map[string]any{"q": "hello"},
	)
	require.NoError(t, err)

	initHeaders := handler.headersForMethod(t, "initialize")
	require.Equal(t, "static", initHeaders.Get("X-Static"))
	require.Equal(t, "Bearer init-token", initHeaders.Get("Authorization"))
	require.Equal(t, "init-token", initHeaders.Get("X-Dynamic"))

	callHeaders := handler.headersForMethod(t, "tools/call")
	require.Equal(t, "static", callHeaders.Get("X-Static"))
	require.Equal(t, "Bearer call-token", callHeaders.Get("Authorization"))
	require.Equal(t, "call-token", callHeaders.Get("X-Dynamic"))
}

// TestToolSet_BeforeRequestHookReturnsError verifies that a non-nil error
// returned from WithHTTPBeforeRequest aborts the MCP request and is surfaced
// to the caller.
func TestToolSet_BeforeRequestHookReturnsError(t *testing.T) {
	handler := &recordingMCPHTTPHandler{}
	toolSet := NewMCPToolSet(
		ConnectionConfig{
			Transport: "streamable",
			ServerURL: "http://mcp.test",
		},
		WithMCPOptions(
			tmcp.WithClientGetSSEEnabled(false),
			tmcp.WithHTTPReqHandler(handler),
			tmcp.WithHTTPBeforeRequest(
				func(ctx context.Context, req *http.Request) error {
					return context.Canceled
				},
			),
		),
	)
	defer func() { _ = toolSet.Close() }()

	err := toolSet.sessionManager.connect(context.Background())
	require.Error(t, err)
}

type recordingMCPHTTPHandler struct {
	mu       sync.Mutex
	requests []recordedMCPRequest
}

type recordedMCPRequest struct {
	method  string
	headers http.Header
}

func (h *recordingMCPHTTPHandler) Handle(
	_ context.Context,
	_ *http.Client,
	req *http.Request,
) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		ID     any    `json:"id"`
		Method string `json:"method"`
	}
	_ = json.Unmarshal(body, &envelope)

	h.mu.Lock()
	h.requests = append(h.requests, recordedMCPRequest{
		method:  envelope.Method,
		headers: req.Header.Clone(),
	})
	h.mu.Unlock()

	if envelope.ID == nil {
		return mcpHTTPResponse(http.StatusAccepted, ""), nil
	}

	switch envelope.Method {
	case "initialize":
		return mcpJSONRPCResponse(http.StatusOK, envelope.ID, map[string]any{
			"protocolVersion": "2025-03-26",
			"serverInfo": map[string]any{
				"name":    "test",
				"version": "1.0.0",
			},
			"capabilities": map[string]any{},
		}), nil
	case "tools/call":
		return mcpJSONRPCResponse(http.StatusOK, envelope.ID, map[string]any{
			"content": []map[string]any{{
				"type": "text",
				"text": "ok",
			}},
		}), nil
	default:
		return mcpJSONRPCResponse(http.StatusOK, envelope.ID, map[string]any{
			"tools": []any{},
		}), nil
	}
}

func (h *recordingMCPHTTPHandler) headersForMethod(
	t *testing.T,
	method string,
) http.Header {
	t.Helper()

	h.mu.Lock()
	defer h.mu.Unlock()
	for _, req := range h.requests {
		if req.method == method {
			return req.headers
		}
	}
	require.Failf(t, "missing recorded MCP request", "method %s", method)
	return nil
}

func mcpHTTPResponse(status int, body string) *http.Response {
	header := make(http.Header)
	header.Set("Content-Type", "application/json")
	return &http.Response{
		StatusCode: status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func mcpJSONRPCResponse(status int, id any, result any) *http.Response {
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
	return mcpHTTPResponse(status, string(body))
}

func TestToolSet_ConcurrentCallsShareStreamableSession(t *testing.T) {
	const callCount = 4
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var inFlight atomic.Int32
	allInFlight := make(chan struct{})
	server := tmcp.NewServer("echo", "1.0",
		tmcp.WithStatelessMode(false),
		tmcp.WithPostSSEEnabled(false),
		tmcp.WithGetSSEEnabled(false),
	)
	server.RegisterTool(
		tmcp.NewTool("echo", tmcp.WithString("text", tmcp.Required())),
		func(_ context.Context, req *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
			// Hold every response until all calls have reached the same server.
			if inFlight.Add(1) == callCount {
				close(allInFlight)
			}
			defer inFlight.Add(-1)
			select {
			case <-allInFlight:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			text, _ := req.Params.Arguments["text"].(string)
			return tmcp.NewTextResult(text), nil
		},
	)
	srv := httptest.NewServer(server.HTTPHandler())
	defer srv.Close()
	ts := NewMCPToolSet(
		ConnectionConfig{Transport: "streamable", ServerURL: srv.URL + server.Path()},
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)),
	)
	defer func() { require.NoError(t, ts.Close()) }()
	require.NoError(t, ts.Init(ctx))
	tools := ts.Tools(ctx)
	require.Len(t, tools, 1)
	callable, ok := tools[0].(tool.CallableTool)
	require.True(t, ok)

	var results [callCount]struct {
		value any
		err   error
	}
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			args := fmt.Sprintf(`{"text":"call-%d"}`, i)
			results[i].value, results[i].err = callable.Call(ctx, []byte(args))
		}(i)
	}
	wg.Wait()
	select {
	case <-allInFlight:
	default:
		t.Fatalf("expected %d concurrent tool calls before the deadline", callCount)
	}
	for i, result := range results {
		require.NoError(t, result.err)
		data, err := json.Marshal(result.value)
		require.NoError(t, err)
		require.JSONEq(t, fmt.Sprintf(`[{"type":"text","text":"call-%d"}]`, i), string(data))
	}
	sessions, err := server.GetActiveSessions()
	require.NoError(t, err)
	require.Len(t, sessions, 1)
}

func TestToolSet_StreamableHTTP404TriggersSessionReconnect(t *testing.T) {
	var initCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusOK)
			return
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("sess-%d", n))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-03-26",
					"serverInfo":      map[string]any{"name": "test", "version": "1.0.0"},
					"capabilities":    map[string]any{},
				},
			})
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []any{map[string]any{
						"name":        "lookup",
						"description": "lookup item",
						"inputSchema": map[string]any{"type": "object"},
					}},
				},
			})
		case "tools/call":
			if r.Header.Get("Mcp-Session-Id") == "sess-1" {
				http.Error(w, "Session not found or expired", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "ok"}},
				},
			})
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ts := NewMCPToolSet(
		ConnectionConfig{
			Transport: "streamable",
			ServerURL: srv.URL,
			Timeout:   2 * time.Second,
		},
		WithSessionReconnect(3),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)),
	)
	defer func() { require.NoError(t, ts.Close()) }()

	require.NoError(t, ts.Init(ctx))
	tools := ts.Tools(ctx)
	require.Len(t, tools, 1)

	callable, ok := tools[0].(tool.CallableTool)
	require.True(t, ok)

	res, err := callable.Call(ctx, []byte(`{}`))
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, int32(2), initCount.Load())
}

func newReconnectMockMCPServer(
	t *testing.T,
	expectedCallSID string,
	onInit func(attempt int32, r *http.Request),
	onCall func(sid string, w http.ResponseWriter, r *http.Request) bool,
) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	if expectedCallSID == "" {
		expectedCallSID = "sess-2"
	}
	var initCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusOK)
			return
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			if onInit != nil {
				onInit(n, r)
			}
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("sess-%d", n))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-03-26",
					"serverInfo":      map[string]any{"name": "test", "version": "1.0.0"},
					"capabilities":    map[string]any{},
				},
			})
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []any{map[string]any{
						"name":        "lookup",
						"description": "lookup item",
						"inputSchema": map[string]any{"type": "object"},
					}},
				},
			})
		case "tools/call":
			sid := r.Header.Get("Mcp-Session-Id")
			if onCall != nil && onCall(sid, w, r) {
				return
			}
			if sid != expectedCallSID {
				http.Error(w, "Session not found or expired", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "ok"}},
				},
			})
		}
	}))
	return srv, &initCount
}

func TestToolSet_ConcurrentReconnect_LeaderCancelDoesNotFailWaiter(t *testing.T) {
	var sess1CallCount atomic.Int32
	bothSess1Arrived := make(chan struct{})
	reinitLeaderCh := make(chan string, 1)
	leaderCanceled := make(chan struct{})
	var reinitHeaderObserved atomic.Bool

	srv, initCount := newReconnectMockMCPServer(
		t,
		"sess-2",
		func(attempt int32, r *http.Request) {
			if attempt != 2 {
				return
			}
			token := r.Header.Get("X-Dynamic")
			reinitHeaderObserved.Store(token == "caller-1" || token == "caller-2")
			reinitLeaderCh <- token
			select {
			case <-leaderCanceled:
			case <-r.Context().Done():
			}
		},
		func(sid string, w http.ResponseWriter, r *http.Request) bool {
			if sid != "sess-1" {
				return false
			}
			if sess1CallCount.Add(1) == 2 {
				close(bothSess1Arrived)
			}
			select {
			case <-bothSess1Arrived:
			case <-r.Context().Done():
				return true
			}
			http.Error(w, "Session not found or expired", http.StatusNotFound)
			return true
		},
	)
	defer srv.Close()

	ts := NewMCPToolSet(
		ConnectionConfig{
			Transport: "streamable",
			ServerURL: srv.URL,
			Timeout:   2 * time.Second,
		},
		WithSessionReconnect(1),
		WithMCPOptions(
			tmcp.WithClientGetSSEEnabled(false),
			tmcp.WithHTTPBeforeRequest(func(ctx context.Context, req *http.Request) error {
				if token, ok := ctx.Value(dynamicHeaderContextKey{}).(string); ok && token != "" {
					req.Header.Set("X-Dynamic", token)
				}
				return nil
			}),
		),
	)
	defer func() { require.NoError(t, ts.Close()) }()

	initCtx := context.WithValue(context.Background(), dynamicHeaderContextKey{}, "init")
	require.NoError(t, ts.Init(initCtx))
	callable := ts.Tools(initCtx)[0].(tool.CallableTool)

	ctx1, cancel1 := context.WithCancel(
		context.WithValue(context.Background(), dynamicHeaderContextKey{}, "caller-1"),
	)
	defer cancel1()
	ctx2, cancel2 := context.WithCancel(
		context.WithValue(context.Background(), dynamicHeaderContextKey{}, "caller-2"),
	)
	defer cancel2()

	err1Ch := make(chan error, 1)
	err2Ch := make(chan error, 1)
	go func() {
		_, err := callable.Call(ctx1, []byte(`{}`))
		err1Ch <- err
	}()
	go func() {
		_, err := callable.Call(ctx2, []byte(`{}`))
		err2Ch <- err
	}()

	var leader string
	select {
	case leader = <-reinitLeaderCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reconnect initialize")
	}

	var leaderErrCh, waiterErrCh chan error
	if leader == "caller-1" {
		cancel1()
		leaderErrCh, waiterErrCh = err1Ch, err2Ch
	} else {
		cancel2()
		leaderErrCh, waiterErrCh = err2Ch, err1Ch
	}

	select {
	case err := <-leaderErrCh:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for canceled leader call to return")
	}

	close(leaderCanceled)

	select {
	case err := <-waiterErrCh:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for healthy waiter call to complete")
	}

	require.True(t, reinitHeaderObserved.Load(), "detached reconnect context must preserve context values")
	require.Equal(t, int32(2), initCount.Load())
}

func TestToolSet_ConcurrentReconnect_WaiterRespectsOwnDeadline(t *testing.T) {
	reinitStarted := make(chan struct{})
	releaseReinit := make(chan struct{})
	var reinitOnce sync.Once

	srv, initCount := newReconnectMockMCPServer(
		t,
		"sess-2",
		func(attempt int32, r *http.Request) {
			if attempt != 2 {
				return
			}
			reinitOnce.Do(func() { close(reinitStarted) })
			select {
			case <-releaseReinit:
			case <-r.Context().Done():
			}
		},
		nil,
	)
	defer srv.Close()

	ts := NewMCPToolSet(
		ConnectionConfig{
			Transport: "streamable",
			ServerURL: srv.URL,
			Timeout:   2 * time.Second,
		},
		WithSessionReconnect(1),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)),
	)
	defer func() { require.NoError(t, ts.Close()) }()

	require.NoError(t, ts.Init(context.Background()))
	callable := ts.Tools(context.Background())[0].(tool.CallableTool)

	leaderErrCh := make(chan error, 1)
	go func() {
		_, err := callable.Call(context.Background(), []byte(`{}`))
		leaderErrCh <- err
	}()

	select {
	case <-reinitStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for leader reconnect to start")
	}

	waiterCtx, cancelWaiter := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelWaiter()
	_, waiterErr := callable.Call(waiterCtx, []byte(`{}`))
	require.ErrorIs(t, waiterErr, context.DeadlineExceeded)

	close(releaseReinit)
	require.NoError(t, <-leaderErrCh)
	require.Equal(t, int32(2), initCount.Load())
}

func TestToolSet_ConcurrentReconnect_StaleAndBurstErrorsReconnectOnce(t *testing.T) {
	const workers = 8
	var sess1CallCount atomic.Int32
	allSess1Arrived := make(chan struct{})
	srv, initCount := newReconnectMockMCPServer(
		t,
		"sess-2",
		nil,
		func(sid string, w http.ResponseWriter, r *http.Request) bool {
			if sid != "sess-1" {
				return false
			}
			if sess1CallCount.Add(1) == workers {
				close(allSess1Arrived)
			}
			select {
			case <-allSess1Arrived:
			case <-r.Context().Done():
				return true
			}
			http.Error(w, "Session not found or expired", http.StatusNotFound)
			return true
		},
	)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ts := NewMCPToolSet(
		ConnectionConfig{
			Transport: "streamable",
			ServerURL: srv.URL,
			Timeout:   2 * time.Second,
		},
		WithSessionReconnect(3),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)),
	)
	defer func() { require.NoError(t, ts.Close()) }()

	require.NoError(t, ts.Init(ctx))
	staleGen := ts.sessionManager.currentSessionGeneration()
	callable := ts.Tools(ctx)[0].(tool.CallableTool)

	// Burst of concurrent calls all hitting expired sess-1 must converge to a single reconnect.
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := callable.Call(ctx, []byte(`{}`))
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, int32(workers), sess1CallCount.Load())
	require.Equal(t, int32(2), initCount.Load())

	// A late/staggered error from staleGen must not tear down the already-replaced sess-2.
	require.NoError(t, ts.sessionManager.recreateSessionForGeneration(ctx, staleGen))
	require.Equal(t, int32(2), initCount.Load())

	_, err := callable.Call(ctx, []byte(`{}`))
	require.NoError(t, err)
	require.Equal(t, int32(2), initCount.Load())
}

func TestToolSet_ConnectInitFailureClearsClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	ts := NewMCPToolSet(
		ConnectionConfig{
			Transport: "streamable",
			ServerURL: srv.URL,
			Timeout:   time.Second,
		},
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)),
	)
	defer func() { require.NoError(t, ts.Close()) }()

	err := ts.Init(context.Background())
	require.Error(t, err)

	ts.sessionManager.mu.RLock()
	client := ts.sessionManager.client
	connected := ts.sessionManager.connected
	ts.sessionManager.mu.RUnlock()
	require.Nil(t, client)
	require.False(t, connected)
}

func TestToolSet_CloseThenReinitReconnects(t *testing.T) {
	srv, initCount := newReconnectMockMCPServer(t, "sess-3", nil, nil)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ts := NewMCPToolSet(
		ConnectionConfig{
			Transport: "streamable",
			ServerURL: srv.URL,
			Timeout:   2 * time.Second,
		},
		WithSessionReconnect(1),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)),
	)
	defer func() { require.NoError(t, ts.Close()) }()

	// 1. Initial Init creates sess-1, then Close marks manager closed.
	require.NoError(t, ts.Init(ctx))
	require.NoError(t, ts.Close())

	// 2. Re-opening via Init creates sess-2 and clears closed state.
	require.NoError(t, ts.Init(ctx))
	require.Equal(t, int32(2), initCount.Load())

	// 3. Call hits expired sess-2 and must still auto-reconnect to sess-3.
	callable := ts.Tools(ctx)[0].(tool.CallableTool)
	res, err := callable.Call(ctx, []byte(`{}`))
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, int32(3), initCount.Load())
}

func TestToolSet_ConcurrentToolsJoinsInFlightReconnect(t *testing.T) {
	reinitStarted := make(chan struct{})
	releaseReinit := make(chan struct{})
	var reinitOnce sync.Once

	srv, initCount := newReconnectMockMCPServer(
		t,
		"sess-2",
		func(attempt int32, r *http.Request) {
			if attempt != 2 {
				return
			}
			reinitOnce.Do(func() { close(reinitStarted) })
			select {
			case <-releaseReinit:
			case <-r.Context().Done():
			}
		},
		nil,
	)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ts := NewMCPToolSet(
		ConnectionConfig{
			Transport: "streamable",
			ServerURL: srv.URL,
			Timeout:   2 * time.Second,
		},
		WithSessionReconnect(1),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)),
	)
	defer func() { require.NoError(t, ts.Close()) }()

	require.NoError(t, ts.Init(ctx))
	callable := ts.Tools(ctx)[0].(tool.CallableTool)

	callErrCh := make(chan error, 1)
	go func() {
		_, err := callable.Call(ctx, []byte(`{}`))
		callErrCh <- err
	}()

	select {
	case <-reinitStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reconnect to start")
	}

	// While reconnect is in flight and disconnected, concurrent Tools/Init
	// must join the shared flight instead of creating a competing client.
	toolsDone := make(chan []tool.Tool, 1)
	go func() {
		toolsDone <- ts.Tools(ctx)
	}()

	connectErrCh := make(chan error, 1)
	go func() {
		connectErrCh <- ts.sessionManager.connect(ctx)
	}()

	close(releaseReinit)

	require.NoError(t, <-callErrCh)
	require.NoError(t, <-connectErrCh)
	tools := <-toolsDone
	require.Len(t, tools, 1)
	require.Equal(t, int32(2), initCount.Load())
}

func TestToolSet_CloseDuringInFlightReconnectDoesNotPublish(t *testing.T) {
	reinitStarted := make(chan struct{})
	releaseReinit := make(chan struct{})
	var reinitOnce sync.Once

	srv, initCount := newReconnectMockMCPServer(
		t,
		"sess-2",
		func(attempt int32, r *http.Request) {
			if attempt != 2 {
				return
			}
			reinitOnce.Do(func() { close(reinitStarted) })
			select {
			case <-releaseReinit:
			case <-r.Context().Done():
			}
		},
		nil,
	)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ts := NewMCPToolSet(
		ConnectionConfig{
			Transport: "streamable",
			ServerURL: srv.URL,
			Timeout:   2 * time.Second,
		},
		WithSessionReconnect(1),
		WithMCPOptions(tmcp.WithClientGetSSEEnabled(false)),
	)
	defer func() { _ = ts.Close() }()

	require.NoError(t, ts.Init(ctx))
	callable := ts.Tools(ctx)[0].(tool.CallableTool)

	callErrCh := make(chan error, 1)
	go func() {
		_, err := callable.Call(ctx, []byte(`{}`))
		callErrCh <- err
	}()

	select {
	case <-reinitStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reconnect to start")
	}

	require.NoError(t, ts.Close())
	close(releaseReinit)

	require.Error(t, <-callErrCh)
	require.Equal(t, int32(2), initCount.Load())
	require.False(t, ts.sessionManager.isConnected())

	ts.sessionManager.mu.RLock()
	client := ts.sessionManager.client
	closed := ts.sessionManager.closed
	ts.sessionManager.mu.RUnlock()
	require.Nil(t, client)
	require.True(t, closed)
}

func TestSessionManager_LifecycleAndErrorBranches(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	mgr := newMCPSessionManager(
		ConnectionConfig{
			Transport: "streamable",
			ServerURL: srv.URL,
			Timeout:   time.Second,
		},
		[]tmcp.ClientOption{tmcp.WithClientGetSSEEnabled(false)},
		nil,
	)

	// 1. connect() with an already-canceled context returns context.Canceled immediately.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	err := mgr.connect(canceledCtx)
	require.ErrorIs(t, err, context.Canceled)

	// 2. recreateSession() against a failing server returns a re-initialize error.
	err = mgr.recreateSession(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to re-initialize MCP session")

	// 3. After close(), recreateSession and doRecreateSession both reject with "transport is closed".
	require.NoError(t, mgr.close())
	err = mgr.recreateSession(context.Background())
	require.ErrorContains(t, err, "transport is closed")
	err = mgr.doRecreateSession(context.Background())
	require.ErrorContains(t, err, "transport is closed")

	// 4. When session generation has already advanced, a canceled caller receives context.Canceled.
	mgr.mu.Lock()
	mgr.closed = false
	mgr.connected = true
	mgr.initialized = true
	mgr.sessionGen = 2
	mgr.mu.Unlock()

	err = mgr.recreateSessionForGeneration(canceledCtx, 1)
	require.ErrorIs(t, err, context.Canceled)
}
