//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package mcpbroker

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
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	agenttool "trpc.group/trpc-go/trpc-agent-go/tool"
	legacymcp "trpc.group/trpc-go/trpc-agent-go/tool/mcp"
	tmcp "trpc.group/trpc-go/trpc-mcp-go"
)

type brokerHTTPServer struct {
	URL string

	server       *httptest.Server
	mu           sync.Mutex
	methodCount  map[string]int
	lastCallBody []byte
	lastXTest    string
	lastAuth     string
	requiredAuth string
}

func startBrokerHTTPServer(t *testing.T) *brokerHTTPServer {
	t.Helper()
	return startBrokerHTTPServerWithOptions(t, brokerHTTPServerOptions{})
}

type brokerHTTPServerOptions struct {
	RequiredAuth       string
	RegisterDottedTool bool
	RegisterStructured bool
	ServerPath         string
}

func startBrokerHTTPServerWithOptions(t *testing.T, opts brokerHTTPServerOptions) *brokerHTTPServer {
	t.Helper()

	mcpServer := tmcp.NewServer(
		"broker-test-server",
		"1.0.0",
		tmcp.WithServerPath(func() string {
			if strings.TrimSpace(opts.ServerPath) != "" {
				return opts.ServerPath
			}
			return "/mcp"
		}()),
	)

	type echoOutput struct {
		Message string `json:"message"`
	}

	echoTool := tmcp.NewTool(
		"echo",
		tmcp.WithDescription("Echo text."),
		tmcp.WithString("text", tmcp.Required(), tmcp.Description("Text to echo.")),
		tmcp.WithOutputStruct[echoOutput](),
	)
	mcpServer.RegisterTool(echoTool, func(ctx context.Context, req *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
		text, _ := req.Params.Arguments["text"].(string)
		return tmcp.NewTextResult("Echo: " + text), nil
	})

	addTool := tmcp.NewTool(
		"add",
		tmcp.WithDescription("Add two numbers."),
		tmcp.WithNumber("a", tmcp.Required(), tmcp.Description("First number.")),
		tmcp.WithNumber("b", tmcp.Required(), tmcp.Description("Second number.")),
	)
	mcpServer.RegisterTool(addTool, func(ctx context.Context, req *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
		a, _ := req.Params.Arguments["a"].(float64)
		b, _ := req.Params.Arguments["b"].(float64)
		return tmcp.NewTextResult(fmt.Sprintf("%g", a+b)), nil
	})

	if opts.RegisterStructured {
		type structuredOutput struct {
			Message string `json:"message"`
		}

		structuredTool := tmcp.NewTool(
			"structured_echo",
			tmcp.WithDescription("Echo text as structured output."),
			tmcp.WithString("text", tmcp.Required(), tmcp.Description("Text to echo.")),
			tmcp.WithOutputStruct[structuredOutput](),
		)
		mcpServer.RegisterTool(structuredTool, func(ctx context.Context, req *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
			text, _ := req.Params.Arguments["text"].(string)
			message := "Echo: " + text
			return &tmcp.CallToolResult{
				Content:           []tmcp.Content{tmcp.NewTextContent("duplicate text: " + message)},
				StructuredContent: map[string]any{"message": message},
			}, nil
		})
	}

	if opts.RegisterDottedTool {
		dottedTool := tmcp.NewTool(
			"smartsheet.list_tables",
			tmcp.WithDescription("List tables for a smart sheet."),
			tmcp.WithString("file_id", tmcp.Required(), tmcp.Description("Sheet file id.")),
		)
		mcpServer.RegisterTool(dottedTool, func(ctx context.Context, req *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
			fileID, _ := req.Params.Arguments["file_id"].(string)
			return tmcp.NewTextResult("tables for " + fileID), nil
		})
	}

	result := &brokerHTTPServer{
		methodCount:  map[string]int{},
		requiredAuth: opts.RequiredAuth,
	}

	baseHandler := mcpServer.HTTPHandler()
	result.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if result.requiredAuth != "" && authHeader != result.requiredAuth {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		if r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))

			var request struct {
				Method string `json:"method"`
			}
			if err := json.Unmarshal(body, &request); err == nil && request.Method != "" {
				result.mu.Lock()
				result.methodCount[request.Method]++
				if request.Method == "tools/call" {
					result.lastCallBody = body
				}
				result.mu.Unlock()
			}
		}

		result.mu.Lock()
		result.lastXTest = r.Header.Get("X-Test")
		result.lastAuth = authHeader
		result.mu.Unlock()

		baseHandler.ServeHTTP(w, r)
	}))
	serverPath := opts.ServerPath
	if strings.TrimSpace(serverPath) == "" {
		serverPath = "/mcp"
	}
	result.URL = result.server.URL + serverPath
	return result
}

func (s *brokerHTTPServer) Close() {
	s.server.CloseClientConnections()
	s.server.Close()
}

func (s *brokerHTTPServer) MethodCount(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.methodCount[method]
}

func (s *brokerHTTPServer) LastCallBody() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastCallBody
}

func (s *brokerHTTPServer) LastXTest() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastXTest
}

func (s *brokerHTTPServer) LastAuthorization() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAuth
}

func packageDir(t *testing.T) string {
	t.Helper()
	_, currentFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Dir(currentFile)
}

func stdioServerDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(packageDir(t), "testdata", "stdio_server")
}

func envStdioServerDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(packageDir(t), "testdata", "env_server")
}

func TestBrokerCallPreservesNumericArguments(t *testing.T) {
	server := startBrokerHTTPServer(t)
	t.Cleanup(server.Close)
	broker := New(WithServers(map[string]legacymcp.ConnectionConfig{
		"calculator": {ServerURL: server.URL, Transport: "streamable_http"},
	}))
	var call agenttool.CallableTool
	for _, candidate := range broker.Tools() {
		if candidate.Declaration().Name == callToolToolName {
			call, _ = candidate.(agenttool.CallableTool)
			break
		}
	}
	require.NotNil(t, call)

	_, err := call.Call(context.Background(), []byte(`{
		"selector":"calculator.add",
		"arguments":{"a":9007199254740993,"b":0.1234567890123456789}
	}`))
	require.NoError(t, err)
	var request struct {
		Params struct {
			Arguments map[string]json.RawMessage `json:"arguments"`
		} `json:"params"`
	}
	require.NoError(t, json.Unmarshal(server.LastCallBody(), &request))
	require.Equal(t, "9007199254740993", string(request.Params.Arguments["a"]))
	require.Equal(t, "0.1234567890123456789", string(request.Params.Arguments["b"]))
}

func TestListServers_ReturnsConfiguredServers(t *testing.T) {
	broker := New(
		WithServers(map[string]legacymcp.ConnectionConfig{
			"from_code": {
				Command: "go",
				Args:    []string{"run", "./server"},
			},
		}),
	)

	output, err := broker.listServers(context.Background(), listServersInput{})
	require.NoError(t, err)
	require.Len(t, output.Servers, 1)

	require.Equal(t, "from_code", output.Servers[0].Name)
	require.Equal(t, "stdio", output.Servers[0].Transport)
	require.Empty(t, output.Servers[0].Description)
}

func TestListServers_ReturnsDescription(t *testing.T) {
	broker := New(
		WithServers(map[string]legacymcp.ConnectionConfig{
			"crm": {
				ServerURL:   "https://crm.example.com/mcp",
				Description: "CRM tools for customer lookup and order management.",
			},
			"code": {
				Command: "go",
				Args:    []string{"run", "./server"},
			},
		}),
	)

	output, err := broker.listServers(context.Background(), listServersInput{})
	require.NoError(t, err)
	require.Len(t, output.Servers, 2)

	serverByName := make(map[string]listServersServer, len(output.Servers))
	for _, s := range output.Servers {
		serverByName[s.Name] = s
	}

	require.Equal(t, "CRM tools for customer lookup and order management.", serverByName["crm"].Description)
	require.Empty(t, serverByName["code"].Description)
}

func TestResolveNamedServers_TrimsNamesAndRejectsCollisions(t *testing.T) {
	broker := New(WithServers(map[string]legacymcp.ConnectionConfig{
		" trimmed ": {
			Command: "go",
		},
	}))

	servers, merged, err := broker.resolveNamedServers()
	require.NoError(t, err)
	require.Len(t, servers, 1)
	require.Equal(t, "trimmed", servers[0].Name)
	require.Contains(t, merged, "trimmed")
	require.NotContains(t, merged, " trimmed ")

	target, err := broker.resolveTarget(targetInput{ServerName: " trimmed "})
	require.NoError(t, err)
	require.Equal(t, "trimmed", target.Name)

	broker = New(WithServers(map[string]legacymcp.ConnectionConfig{
		"dup": {
			Command: "go",
		},
		" dup ": {
			Command: "go",
		},
	}))
	_, _, err = broker.resolveNamedServers()
	require.Error(t, err)
	require.Contains(t, err.Error(), "duplicate MCP server name")
}

func TestListTools_TargetValidation(t *testing.T) {
	broker := New(WithServers(map[string]legacymcp.ConnectionConfig{
		"named": {
			Command: "go",
			Args:    []string{"run", stdioServerDir(t)},
			Timeout: 10 * time.Second,
		},
	}))

	_, err := broker.listTools(context.Background(), listToolsInput{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "selector is required")

	output, err := broker.listTools(context.Background(), listToolsInput{
		Selector:  "named",
		Transport: "streamable",
		Headers:   map[string]string{"X-Test": "ignored"},
	})
	require.NoError(t, err)
	require.Len(t, output.Tools, 2)
}

func TestListTools_ReturnsBriefSummariesOnly(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	broker := New(WithAllowAdHocHTTP(true))

	output, err := broker.listTools(context.Background(), listToolsInput{Selector: server.URL})
	require.NoError(t, err)
	require.Len(t, output.Tools, 2)
	require.NotEmpty(t, output.Tools[0].Signature)
}

func TestInspectTools_ReturnsInputSchemaOnlyByDefault(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	broker := New(WithAllowAdHocHTTP(true))
	output, err := broker.inspectTools(context.Background(), inspectToolsInput{
		Selector: server.URL,
		Tools:    []string{"echo"},
	})
	require.NoError(t, err)
	require.Len(t, output.Tools, 1)
	require.NotNil(t, output.Tools[0].InputSchema)
	require.Contains(t, output.Tools[0].InputSchema, "properties")
	require.Nil(t, output.Tools[0].OutputSchema)
	require.True(t, output.Tools[0].HasOutputSchema)
}

func TestInspectTools_IncludeOutputSchema(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	broker := New(WithAllowAdHocHTTP(true))
	output, err := broker.inspectTools(context.Background(), inspectToolsInput{
		Selector:            server.URL,
		Tools:               []string{"echo"},
		IncludeOutputSchema: true,
	})
	require.NoError(t, err)
	require.Len(t, output.Tools, 1)
	require.NotNil(t, output.Tools[0].OutputSchema)
	require.Contains(t, output.Tools[0].OutputSchema, "properties")
}

func TestInspectTools_Validation(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	broker := New(WithAllowAdHocHTTP(true))

	_, err := broker.inspectTools(context.Background(), inspectToolsInput{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "tools is required")

	_, err = broker.inspectTools(context.Background(), inspectToolsInput{
		Selector: server.URL,
		Tools:    []string{"missing"},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "requested MCP tools not found")
}

func TestAdHocHeaderDenylist_IsCaseInsensitive(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	broker := New(WithAllowAdHocHTTP(true))
	_, err := broker.listTools(context.Background(), listToolsInput{
		Selector: server.URL,
		Headers:  map[string]string{"AUTHORIZATION": "Bearer token"},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "not allowed")
}

func TestNamedStdioServer_ListTools(t *testing.T) {
	broker := New(WithServers(map[string]legacymcp.ConnectionConfig{
		"local_stdio": {
			Command: "go",
			Args:    []string{"run", stdioServerDir(t)},
			Timeout: 10 * time.Second,
		},
	}))

	output, err := broker.listTools(context.Background(), listToolsInput{
		Selector: "local_stdio",
	})
	require.NoError(t, err)
	require.Len(t, output.Tools, 2)
	require.Equal(t, "add", output.Tools[0].Name)
	require.Equal(t, "echo", output.Tools[1].Name)
	require.Equal(t, "local_stdio.add", output.Tools[0].Selector)
}

func TestNamedStdioServer_ConnectionConfigEnv(t *testing.T) {
	envName := fmt.Sprintf("TRPC_AGENT_MCPBROKER_TEST_ENV_%d", time.Now().UnixNano())
	envValue := "broker-child-env"
	configuredEnv := map[string]string{envName: envValue}
	var sawEnv bool

	broker := New(
		WithServers(map[string]legacymcp.ConnectionConfig{
			"env_stdio": {
				Command: "go",
				Args:    []string{"run", envStdioServerDir(t), envName},
				Env:     configuredEnv,
				Timeout: 10 * time.Second,
			},
		}),
		WithClientOptionsProvider(func(_ context.Context, req *ClientOptionsRequest) (*ClientOptions, error) {
			require.Equal(t, envValue, req.Config.Env[envName])
			req.Config.Env[envName] = "mutated-by-callback"
			sawEnv = true
			return nil, nil
		}),
	)
	configuredEnv[envName] = "mutated-after-new"

	output, err := broker.callTool(context.Background(), callToolInput{
		Selector:  "env_stdio.environment",
		Arguments: map[string]any{},
	})
	require.NoError(t, err)
	require.True(t, sawEnv)
	require.Len(t, output.Content, 1)
	textContent, ok := output.Content[0].(tmcp.TextContent)
	require.True(t, ok)
	require.Equal(t, envValue, textContent.Text)
}

func TestClientOptionsProvider_StdioMetadataAndDoesNotBreakStdio(t *testing.T) {
	var sawStdio bool

	broker := New(
		WithServers(map[string]legacymcp.ConnectionConfig{
			"local_stdio": {
				Command: "go",
				Args:    []string{"run", stdioServerDir(t)},
				Timeout: 10 * time.Second,
			},
		}),
		WithClientOptionsProvider(func(ctx context.Context, req *ClientOptionsRequest) (*ClientOptions, error) {
			require.Equal(t, TargetTypeStdio, req.TargetType)
			require.Equal(t, OriginCode, req.Origin)
			require.Equal(t, PhaseListTools, req.Phase)
			sawStdio = true
			return &ClientOptions{
				Stdio: []tmcp.StdioClientOption{
					tmcp.WithStdioCapabilities(map[string]any{"mcpbroker_test": true}),
				},
			}, nil
		}),
	)

	output, err := broker.listTools(context.Background(), listToolsInput{
		Selector: "local_stdio",
	})
	require.NoError(t, err)
	require.True(t, sawStdio)
	require.Len(t, output.Tools, 2)
}

func TestNamedHTTPServer_ListToolsAndCallTool(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	broker := New(WithServers(map[string]legacymcp.ConnectionConfig{
		"http_named": {
			ServerURL: server.URL,
			Transport: "streamable_http",
			Timeout:   5 * time.Second,
		},
	}))

	toolsOutput, err := broker.listTools(context.Background(), listToolsInput{
		Selector: "http_named",
	})
	require.NoError(t, err)
	require.Len(t, toolsOutput.Tools, 2)

	callOutput, err := broker.callTool(context.Background(), callToolInput{
		Selector:  "http_named.echo",
		Arguments: map[string]any{"text": "hello"},
	})
	require.NoError(t, err)
	require.Len(t, callOutput.Content, 1)

	textContent, ok := callOutput.Content[0].(tmcp.TextContent)
	require.True(t, ok)
	require.Equal(t, "Echo: hello", textContent.Text)
}

func TestAdHocHTTPServer_ListToolsAndCallTool(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	broker := New(WithAllowAdHocHTTP(true))

	toolsOutput, err := broker.listTools(context.Background(), listToolsInput{
		Selector: server.URL,
		Headers:  map[string]string{"X-Test": "from-list"},
	})
	require.NoError(t, err)
	require.Len(t, toolsOutput.Tools, 2)
	require.Equal(t, "from-list", server.LastXTest())

	callOutput, err := broker.callTool(context.Background(), callToolInput{
		Selector: server.URL + ".echo",
		Headers:  map[string]string{"X-Test": "from-call"},
		Arguments: map[string]any{
			"text": "ad-hoc",
		},
	})
	require.NoError(t, err)
	require.Equal(t, "from-call", server.LastXTest())
	require.Len(t, callOutput.Content, 1)
}

func TestCallTool_PrefersStructuredContent(t *testing.T) {
	server := startBrokerHTTPServerWithOptions(t, brokerHTTPServerOptions{
		RegisterStructured: true,
	})
	defer server.Close()

	broker := New(WithAllowAdHocHTTP(true))

	callOutput, err := broker.callTool(context.Background(), callToolInput{
		Selector:  server.URL + ".structured_echo",
		Arguments: map[string]any{"text": "structured"},
	})
	require.NoError(t, err)
	require.Empty(t, callOutput.Content)

	structured, ok := callOutput.StructuredContent.(map[string]any)
	require.True(t, ok)
	require.Equal(t, "Echo: structured", structured["message"])
}

func TestAdHocHTTPServer_DottedToolSelectorRoundTrip(t *testing.T) {
	server := startBrokerHTTPServerWithOptions(t, brokerHTTPServerOptions{
		RegisterDottedTool: true,
	})
	defer server.Close()

	broker := New(WithAllowAdHocHTTP(true))

	toolsOutput, err := broker.listTools(context.Background(), listToolsInput{
		Selector: server.URL,
	})
	require.NoError(t, err)
	dottedSelector := ""
	for _, listed := range toolsOutput.Tools {
		if listed.Name == "smartsheet.list_tables" {
			dottedSelector = listed.Selector
			break
		}
	}
	require.Equal(t, server.URL+".smartsheet.list_tables", dottedSelector)

	callOutput, err := broker.callTool(context.Background(), callToolInput{
		Selector:  dottedSelector,
		Arguments: map[string]any{"file_id": "sheet_123"},
	})
	require.NoError(t, err)
	require.Len(t, callOutput.Content, 1)

	textContent, ok := callOutput.Content[0].(tmcp.TextContent)
	require.True(t, ok)
	require.Equal(t, "tables for sheet_123", textContent.Text)
}

func TestAdHocHTTPServer_FragmentToolSelectorStillSupported(t *testing.T) {
	server := startBrokerHTTPServerWithOptions(t, brokerHTTPServerOptions{
		RegisterDottedTool: true,
	})
	defer server.Close()

	broker := New(WithAllowAdHocHTTP(true))

	callOutput, err := broker.callTool(context.Background(), callToolInput{
		Selector:  server.URL + "#tool=smartsheet.list_tables",
		Arguments: map[string]any{"file_id": "sheet_456"},
	})
	require.NoError(t, err)
	require.Len(t, callOutput.Content, 1)

	textContent, ok := callOutput.Content[0].(tmcp.TextContent)
	require.True(t, ok)
	require.Equal(t, "tables for sheet_456", textContent.Text)
}

func TestAdHocHTTPServer_QuerySelectorUsesFragmentForm(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	selector := server.URL + "?tenant=alpha"
	broker := New(WithAllowAdHocHTTP(true))

	toolsOutput, err := broker.listTools(context.Background(), listToolsInput{
		Selector: selector,
	})
	require.NoError(t, err)
	echoSelector := ""
	for _, listed := range toolsOutput.Tools {
		if listed.Name == "echo" {
			echoSelector = listed.Selector
			break
		}
	}
	require.Equal(t, selector+"#tool=echo", echoSelector)

	callOutput, err := broker.callTool(context.Background(), callToolInput{
		Selector:  echoSelector,
		Arguments: map[string]any{"text": "query"},
	})
	require.NoError(t, err)
	require.Len(t, callOutput.Content, 1)

	textContent, ok := callOutput.Content[0].(tmcp.TextContent)
	require.True(t, ok)
	require.Equal(t, "Echo: query", textContent.Text)
}

func TestAdHocHTTPServer_DottedEndpointUsesFragmentForm(t *testing.T) {
	server := startBrokerHTTPServerWithOptions(t, brokerHTTPServerOptions{
		ServerPath: "/v1/mcp.v2",
	})
	defer server.Close()

	broker := New(WithAllowAdHocHTTP(true))

	toolsOutput, err := broker.listTools(context.Background(), listToolsInput{
		Selector: server.URL,
	})
	require.NoError(t, err)
	echoSelector := ""
	for _, listed := range toolsOutput.Tools {
		if listed.Name == "echo" {
			echoSelector = listed.Selector
			break
		}
	}
	require.Equal(t, server.URL+"#tool=echo", echoSelector)

	callOutput, err := broker.callTool(context.Background(), callToolInput{
		Selector:  echoSelector,
		Arguments: map[string]any{"text": "path-dot"},
	})
	require.NoError(t, err)
	require.Len(t, callOutput.Content, 1)

	textContent, ok := callOutput.Content[0].(tmcp.TextContent)
	require.True(t, ok)
	require.Equal(t, "Echo: path-dot", textContent.Text)
}

func TestNamedServerWithDots_RoundTrip(t *testing.T) {
	server := startBrokerHTTPServerWithOptions(t, brokerHTTPServerOptions{
		RegisterDottedTool: true,
	})
	defer server.Close()

	broker := New(WithServers(map[string]legacymcp.ConnectionConfig{
		"docs.prod": {
			ServerURL: server.URL,
			Transport: "streamable_http",
			Timeout:   5 * time.Second,
		},
	}))

	toolsOutput, err := broker.listTools(context.Background(), listToolsInput{
		Selector: "docs.prod",
	})
	require.NoError(t, err)
	dottedSelector := ""
	for _, listed := range toolsOutput.Tools {
		if listed.Name == "smartsheet.list_tables" {
			dottedSelector = listed.Selector
			break
		}
	}
	require.Equal(t, "docs.prod.smartsheet.list_tables", dottedSelector)

	callOutput, err := broker.callTool(context.Background(), callToolInput{
		Selector:  dottedSelector,
		Arguments: map[string]any{"file_id": "sheet_named"},
	})
	require.NoError(t, err)
	require.Len(t, callOutput.Content, 1)

	textContent, ok := callOutput.Content[0].(tmcp.TextContent)
	require.True(t, ok)
	require.Equal(t, "tables for sheet_named", textContent.Text)
}

func TestNamedHTTPServer_HeaderInjectorAddsAuthorization(t *testing.T) {
	server := startBrokerHTTPServerWithOptions(t, brokerHTTPServerOptions{
		RequiredAuth: "Bearer named-token",
	})
	defer server.Close()

	type ctxKey string
	const tokenKey ctxKey = "token"

	broker := New(
		WithServers(map[string]legacymcp.ConnectionConfig{
			"http_named": {
				ServerURL: server.URL,
				Transport: "streamable_http",
				Timeout:   5 * time.Second,
			},
		}),
		WithHTTPHeaderInjector(func(ctx context.Context, req *HeaderInjectRequest) (map[string]string, error) {
			if req.BaseURL != server.URL || req.Phase != PhaseListTools {
				return nil, nil
			}
			token, _ := ctx.Value(tokenKey).(string)
			if token == "" {
				return nil, nil
			}
			return map[string]string{
				"Authorization": "Bearer " + token,
			}, nil
		}),
	)

	output, err := broker.listTools(context.WithValue(context.Background(), tokenKey, "named-token"), listToolsInput{
		Selector: "http_named",
	})
	require.NoError(t, err)
	require.Len(t, output.Tools, 2)
	require.Equal(t, "Bearer named-token", server.LastAuthorization())
}

func TestAdHocHTTPServer_HeaderInjectorCanInjectAuthorization(t *testing.T) {
	server := startBrokerHTTPServerWithOptions(t, brokerHTTPServerOptions{
		RequiredAuth: "Bearer adhoc-token",
	})
	defer server.Close()

	broker := New(
		WithAllowAdHocHTTP(true),
		WithHTTPHeaderInjector(func(ctx context.Context, req *HeaderInjectRequest) (map[string]string, error) {
			require.True(t, req.IsAdHoc)
			require.Equal(t, server.URL, req.BaseURL)
			return map[string]string{
				"Authorization": "Bearer adhoc-token",
			}, nil
		}),
	)

	output, err := broker.listTools(context.Background(), listToolsInput{
		Selector: server.URL,
	})
	require.NoError(t, err)
	require.Len(t, output.Tools, 2)
	require.Equal(t, "Bearer adhoc-token", server.LastAuthorization())
}

func TestClientOptionsProvider_AdHocReceivesMetadataAndCanAdjustHTTP(t *testing.T) {
	server := startBrokerHTTPServerWithOptions(t, brokerHTTPServerOptions{
		RequiredAuth: "Bearer provider-token",
	})
	defer server.Close()

	var captured *ClientOptionsRequest

	broker := New(
		WithAllowAdHocHTTP(true),
		WithHTTPHeaderInjector(func(ctx context.Context, req *HeaderInjectRequest) (map[string]string, error) {
			return map[string]string{"Authorization": "Bearer wrong-token"}, nil
		}),
		WithClientOptionsProvider(func(ctx context.Context, req *ClientOptionsRequest) (*ClientOptions, error) {
			captured = req
			return &ClientOptions{
				HTTP: []tmcp.ClientOption{
					tmcp.WithHTTPBeforeRequest(func(ctx context.Context, httpReq *http.Request) error {
						httpReq.Header.Set("Authorization", "Bearer provider-token")
						return nil
					}),
				},
			}, nil
		}),
	)

	output, err := broker.listTools(context.Background(), listToolsInput{Selector: server.URL})
	require.NoError(t, err)
	require.Len(t, output.Tools, 2)

	require.NotNil(t, captured)
	require.Equal(t, OriginAdhoc, captured.Origin)
	require.Equal(t, TargetTypeHTTP, captured.TargetType)
	require.Equal(t, PhaseListTools, captured.Phase)
	require.Equal(t, server.URL, captured.BaseURL)
	require.Empty(t, captured.ServerName)
	require.Equal(t, server.URL, captured.Selector)

	require.Equal(t, "Bearer provider-token", server.LastAuthorization())
}

func TestClientOptionsProvider_NamedServerMetadata(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	var captured *ClientOptionsRequest

	broker := New(
		WithServers(map[string]legacymcp.ConnectionConfig{
			"http_named": {
				ServerURL: server.URL,
				Transport: "streamable_http",
				Timeout:   5 * time.Second,
			},
		}),
		WithClientOptionsProvider(func(ctx context.Context, req *ClientOptionsRequest) (*ClientOptions, error) {
			captured = req
			return nil, nil
		}),
	)

	_, err := broker.listTools(context.Background(), listToolsInput{Selector: "http_named"})
	require.NoError(t, err)

	require.NotNil(t, captured)
	require.Equal(t, OriginCode, captured.Origin)
	require.Equal(t, "http_named", captured.ServerName)
	require.Equal(t, "http_named", captured.Selector)
	require.Equal(t, server.URL, captured.BaseURL)
	require.Equal(t, PhaseListTools, captured.Phase)
}

func TestClientOptionsProvider_InspectToolsMetadata(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	var captured *ClientOptionsRequest

	broker := New(
		WithAllowAdHocHTTP(true),
		WithClientOptionsProvider(func(ctx context.Context, req *ClientOptionsRequest) (*ClientOptions, error) {
			captured = req
			return nil, nil
		}),
	)

	output, err := broker.inspectTools(context.Background(), inspectToolsInput{
		Selector: server.URL,
		Tools:    []string{"echo"},
	})
	require.NoError(t, err)
	require.Len(t, output.Tools, 1)

	require.NotNil(t, captured)
	require.Equal(t, OriginAdhoc, captured.Origin)
	require.Equal(t, TargetTypeHTTP, captured.TargetType)
	require.Equal(t, PhaseInspectTools, captured.Phase)
	require.Equal(t, server.URL, captured.BaseURL)
	require.Equal(t, server.URL, captured.Selector)
	require.Empty(t, captured.ServerName)
	require.Empty(t, captured.ToolName)
}

func TestClientOptionsProvider_CallToolMetadata(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	var captured *ClientOptionsRequest

	broker := New(
		WithAllowAdHocHTTP(true),
		WithClientOptionsProvider(func(ctx context.Context, req *ClientOptionsRequest) (*ClientOptions, error) {
			captured = req
			return nil, nil
		}),
	)

	selector := server.URL + ".echo"
	callOutput, err := broker.callTool(context.Background(), callToolInput{
		Selector:  selector,
		Arguments: map[string]any{"text": "hello"},
	})
	require.NoError(t, err)
	require.Len(t, callOutput.Content, 1)

	require.NotNil(t, captured)
	require.Equal(t, OriginAdhoc, captured.Origin)
	require.Equal(t, TargetTypeHTTP, captured.TargetType)
	require.Equal(t, PhaseCallTool, captured.Phase)
	require.Equal(t, "echo", captured.ToolName)
	require.Equal(t, server.URL, captured.BaseURL)
	require.Equal(t, selector, captured.Selector)
	require.Empty(t, captured.ServerName)
}

func TestClientOptionsProvider_RequestConfigIsDefensivelyCloned(t *testing.T) {
	server := startBrokerHTTPServerWithOptions(t, brokerHTTPServerOptions{
		RequiredAuth: "Bearer original-token",
	})
	defer server.Close()

	configuredHeaders := map[string]string{"Authorization": "Bearer original-token"}

	broker := New(
		WithServers(map[string]legacymcp.ConnectionConfig{
			"http_named": {
				ServerURL: server.URL,
				Transport: "streamable_http",
				Headers:   configuredHeaders,
				Timeout:   5 * time.Second,
			},
		}),
		WithClientOptionsProvider(func(ctx context.Context, req *ClientOptionsRequest) (*ClientOptions, error) {
			require.Equal(t, server.URL, req.Config.ServerURL)
			require.Equal(t, "Bearer original-token", req.Config.Headers["Authorization"])
			req.Config.ServerURL = "http://provider-mutation.invalid"
			req.Config.Headers["Authorization"] = "Bearer mutated-token"
			req.Config.Headers["X-Provider-Injected"] = "yes"
			return nil, nil
		}),
	)

	output, err := broker.listTools(context.Background(), listToolsInput{Selector: "http_named"})
	require.NoError(t, err)
	require.Len(t, output.Tools, 2)

	require.Equal(t, "Bearer original-token", server.LastAuthorization(),
		"mutation through req.Config.Headers must not affect the real request headers")
	require.Equal(t, map[string]string{"Authorization": "Bearer original-token"}, configuredHeaders,
		"mutation through req.Config.Headers must not affect the broker's stored server config")
}

func TestClientOptionsProvider_ErrorStopsBeforeConnect(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	denyErr := errors.New("MCP endpoint denied by policy")

	broker := New(
		WithAllowAdHocHTTP(true),
		WithClientOptionsProvider(func(ctx context.Context, req *ClientOptionsRequest) (*ClientOptions, error) {
			require.Equal(t, OriginAdhoc, req.Origin)
			return nil, denyErr
		}),
	)

	_, err := broker.listTools(context.Background(), listToolsInput{Selector: server.URL})
	require.ErrorIs(t, err, denyErr)
	require.Equal(t, 0, server.MethodCount("initialize"), "provider error must abort before MCP initialize")
}

func TestClientOptionsProvider_PanicIsRecoveredAsError(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	broker := New(
		WithAllowAdHocHTTP(true),
		WithClientOptionsProvider(func(ctx context.Context, req *ClientOptionsRequest) (*ClientOptions, error) {
			panic("provider blew up")
		}),
	)

	_, err := broker.listTools(context.Background(), listToolsInput{Selector: server.URL})
	require.Error(t, err)
	require.ErrorIs(t, err, ErrClientOptionsProviderPanicked,
		"panic must surface as an error wrapping the sentinel for errors.Is detection")
	require.Contains(t, err.Error(), "provider blew up",
		"recovered panic value must be preserved in the error message")
	require.Equal(t, 0, server.MethodCount("initialize"),
		"panicking provider must abort before MCP initialize")
}

func TestClientOptionsProvider_NilOptionEntriesAreFilteredOut(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	var beforeRequestCalled atomic.Bool

	broker := New(
		WithAllowAdHocHTTP(true),
		WithClientOptionsProvider(func(ctx context.Context, req *ClientOptionsRequest) (*ClientOptions, error) {
			return &ClientOptions{
				HTTP: []tmcp.ClientOption{
					nil,
					tmcp.WithHTTPBeforeRequest(func(ctx context.Context, httpReq *http.Request) error {
						beforeRequestCalled.Store(true)
						return nil
					}),
					nil,
				},
			}, nil
		}),
	)

	output, err := broker.listTools(context.Background(), listToolsInput{Selector: server.URL})
	require.NoError(t, err, "nil entries in HTTP options must not crash trpc-mcp-go")
	require.Len(t, output.Tools, 2)
	require.True(t, beforeRequestCalled.Load(),
		"non-nil HTTP option must still execute after nil filtering")
}

func TestNamedHTTPServer_HeaderInjectorCanonicalizesOverrides(t *testing.T) {
	server := startBrokerHTTPServerWithOptions(t, brokerHTTPServerOptions{
		RequiredAuth: "Bearer injected-token",
	})
	defer server.Close()

	broker := New(
		WithServers(map[string]legacymcp.ConnectionConfig{
			"http_named": {
				ServerURL: server.URL,
				Headers:   map[string]string{"authorization": "Bearer configured-token"},
			},
		}),
		WithHTTPHeaderInjector(func(ctx context.Context, req *HeaderInjectRequest) (map[string]string, error) {
			return map[string]string{"Authorization": "Bearer injected-token"}, nil
		}),
	)

	output, err := broker.listTools(context.Background(), listToolsInput{
		Selector: "http_named",
	})
	require.NoError(t, err)
	require.Len(t, output.Tools, 2)
	require.Equal(t, "Bearer injected-token", server.LastAuthorization())
}

func TestErrorInterceptor_CanWrapListToolsError(t *testing.T) {
	server := startBrokerHTTPServerWithOptions(t, brokerHTTPServerOptions{
		RequiredAuth: "Bearer missing-token",
	})
	defer server.Close()

	broker := New(
		WithAllowAdHocHTTP(true),
		WithErrorInterceptor(func(ctx context.Context, req *BrokerErrorRequest) (*BrokerErrorDecision, error) {
			require.Equal(t, PhaseListTools, req.Phase)
			require.Equal(t, server.URL, req.BaseURL)
			return &BrokerErrorDecision{
				Handled:   true,
				WrapError: fmt.Errorf("connect this provider in the host application before retrying"),
			}, nil
		}),
	)

	_, err := broker.listTools(context.Background(), listToolsInput{
		Selector: server.URL,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "connect this provider in the host application before retrying")
}

func TestErrorInterceptor_CanWrapCallError(t *testing.T) {
	server := startBrokerHTTPServerWithOptions(t, brokerHTTPServerOptions{
		RequiredAuth: "Bearer missing-token",
	})
	defer server.Close()

	broker := New(
		WithAllowAdHocHTTP(true),
		WithErrorInterceptor(func(ctx context.Context, req *BrokerErrorRequest) (*BrokerErrorDecision, error) {
			require.Equal(t, PhaseCallTool, req.Phase)
			require.Equal(t, "echo", req.ToolName)
			return &BrokerErrorDecision{
				Handled:   true,
				WrapError: fmt.Errorf("authorization required for %s", req.BaseURL),
			}, nil
		}),
	)

	_, err := broker.callTool(context.Background(), callToolInput{
		Selector:  server.URL + ".echo",
		Arguments: map[string]any{"text": "hello"},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "authorization required")
}

func TestOneShot_ReinitializesPerCall(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	broker := New(WithServers(map[string]legacymcp.ConnectionConfig{
		"http_named": {
			ServerURL: server.URL,
			Timeout:   5 * time.Second,
		},
	}))

	_, err := broker.listTools(context.Background(), listToolsInput{Selector: "http_named"})
	require.NoError(t, err)
	_, err = broker.listTools(context.Background(), listToolsInput{Selector: "http_named"})
	require.NoError(t, err)

	require.Equal(t, 2, server.MethodCount("initialize"))
	require.Equal(t, 2, server.MethodCount("tools/list"))
}

func TestBrokerTools_CoexistWithLegacyMCPToolSet(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	legacyToolSet := legacymcp.NewMCPToolSet(legacymcp.ConnectionConfig{
		Transport: "streamable_http",
		ServerURL: server.URL,
		Timeout:   5 * time.Second,
	})
	require.NoError(t, legacyToolSet.Init(context.Background()))
	defer legacyToolSet.Close()

	broker := New()
	agent := llmagent.New(
		"broker-agent",
		llmagent.WithTools(broker.Tools()),
		llmagent.WithToolSets([]agenttool.ToolSet{legacyToolSet}),
	)

	names := make([]string, 0, len(agent.Tools()))
	for _, tl := range agent.Tools() {
		names = append(names, tl.Declaration().Name)
	}

	require.Contains(t, names, listServersToolName)
	require.Contains(t, names, listToolsToolName)
	require.Contains(t, names, inspectToolsToolName)
	require.Contains(t, names, callToolToolName)
	require.Contains(t, names, "mcp_echo")
}

func TestBrokerTools_PublicSurface(t *testing.T) {
	broker := New()

	tools := broker.Tools()
	require.Len(t, tools, 4)

	names := []string{
		tools[0].Declaration().Name,
		tools[1].Declaration().Name,
		tools[2].Declaration().Name,
		tools[3].Declaration().Name,
	}
	require.ElementsMatch(t, []string{
		listServersToolName,
		listToolsToolName,
		inspectToolsToolName,
		callToolToolName,
	}, names)
}

func TestBrokerTools_HaveExplicitOutputSchemas(t *testing.T) {
	broker := New()

	for _, tl := range broker.Tools() {
		decl := tl.Declaration()
		require.NotNil(t, decl.OutputSchema, decl.Name)
		require.Equal(t, "object", decl.OutputSchema.Type, decl.Name)
	}
}

func TestCallTool_MissingSelector(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	broker := New(WithAllowAdHocHTTP(true))
	_, err := broker.callTool(context.Background(), callToolInput{
		Arguments: map[string]any{},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "selector is required")
}

func TestCallTool_MissingArgumentsObject(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	broker := New(WithAllowAdHocHTTP(true))
	_, err := broker.callTool(context.Background(), callToolInput{
		Selector: server.URL + ".echo",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "arguments is required")
}

func TestCallTool_MissingRequiredArguments(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	broker := New(WithAllowAdHocHTTP(true))
	_, err := broker.callTool(context.Background(), callToolInput{
		Selector:  server.URL + ".add",
		Arguments: map[string]any{},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), `missing required arguments for MCP tool "add": a, b`)
}

func TestCallTool_ExplicitNullRequiredArgumentIsNotMissing(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	broker := New(WithAllowAdHocHTTP(true))
	output, err := broker.callTool(context.Background(), callToolInput{
		Selector:  server.URL + ".echo",
		Arguments: map[string]any{"text": nil},
	})
	require.NoError(t, err)
	require.Len(t, output.Content, 1)
}

func TestCallTool_NamedServerIgnoresAdHocNoiseAndValidatesArguments(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	broker := New(WithServers(map[string]legacymcp.ConnectionConfig{
		"http_named": {
			ServerURL: server.URL,
			Transport: "streamable_http",
			Timeout:   5 * time.Second,
		},
	}))

	_, err := broker.callTool(context.Background(), callToolInput{
		Selector:  "http_named.add",
		Transport: "streamable",
		Headers:   map[string]string{"X-Test": "ignored"},
		Arguments: map[string]any{},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), `missing required arguments for MCP tool "add": a, b`)
}

func TestAllowCustomDenylistHeaders(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	broker := New(
		WithAllowAdHocHTTP(true),
		WithAdHocSensitiveHeaderDenylist([]string{"X-Internal-Token"}),
	)

	_, err := broker.listTools(context.Background(), listToolsInput{
		Selector: server.URL,
		Headers:  map[string]string{"x-internal-token": "secret"},
	})
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "x-internal-token")
}

func TestSelectToolsForInspection_MatchesExactCase(t *testing.T) {
	selected, err := selectToolsForInspection([]tmcp.Tool{
		{Name: "Foo"},
		{Name: "foo"},
	}, []string{"foo"})
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, "foo", selected[0].Name)

	_, err = selectToolsForInspection([]tmcp.Tool{{Name: "Foo"}}, []string{"foo"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "foo")
}

func TestSelectToolsForInspection_RejectsEmptyAndDeduplicates(t *testing.T) {
	tools := []tmcp.Tool{{Name: "alpha"}, {Name: "beta"}}

	selected, err := selectToolsForInspection(tools, []string{"alpha", " alpha ", "beta"})
	require.NoError(t, err)
	require.Equal(t, []string{"alpha", "beta"}, []string{selected[0].Name, selected[1].Name})

	_, err = selectToolsForInspection(tools, []string{" "})
	require.Error(t, err)
	require.Contains(t, err.Error(), "empty tool names")
}

func TestResolveTargetValidation(t *testing.T) {
	broker := New(WithServers(map[string]legacymcp.ConnectionConfig{
		"named": {Command: "go"},
	}))

	_, err := broker.resolveTarget(targetInput{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "exactly one")

	_, err = broker.resolveTarget(targetInput{ServerName: "missing"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "unknown MCP server")

	_, err = broker.resolveTarget(targetInput{URL: "https://example.com/mcp"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "ad-hoc HTTP MCP is disabled")

	target, err := New(WithAllowAdHocHTTP(true)).resolveTarget(targetInput{URL: "https://example.com/mcp"})
	require.NoError(t, err)
	require.Equal(t, OriginAdhoc, target.Origin)
	require.Equal(t, targetTypeHTTP, target.TargetType)

	_, err = New(WithAllowAdHocHTTP(true)).resolveTarget(targetInput{URL: "custom://service/mcp"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "requires http or https")
}

func TestSplitNamedToolSelectorBranches(t *testing.T) {
	broker := New(WithServers(map[string]legacymcp.ConnectionConfig{
		"docs":      {Command: "go"},
		"docs.prod": {Command: "go"},
	}))

	server, toolName, err := broker.splitNamedToolSelector("docs.prod.smartsheet.list_tables")
	require.NoError(t, err)
	require.Equal(t, "docs.prod", server)
	require.Equal(t, "smartsheet.list_tables", toolName)

	server, toolName, err = broker.splitNamedToolSelector("docs.echo")
	require.NoError(t, err)
	require.Equal(t, "docs", server)
	require.Equal(t, "echo", toolName)

	_, _, err = broker.splitNamedToolSelector("")
	require.Error(t, err)
	require.Contains(t, err.Error(), "selector is required")

	_, _, err = broker.splitNamedToolSelector("docs.")
	require.Error(t, err)
	require.Contains(t, err.Error(), "call selector")

	_, _, err = broker.splitNamedToolSelector("missing.echo")
	require.Error(t, err)
	require.Contains(t, err.Error(), "unknown MCP server")
}

func TestSplitHTTPToolSelectorBranches(t *testing.T) {
	baseURL, toolName, err := splitHTTPToolSelector("https://example.com/mcp#tool=smartsheet.list_tables")
	require.NoError(t, err)
	require.Equal(t, "https://example.com/mcp", baseURL)
	require.Equal(t, "smartsheet.list_tables", toolName)

	baseURL, toolName, err = splitHTTPToolSelector("https://example.com/mcp.echo")
	require.NoError(t, err)
	require.Equal(t, "https://example.com/mcp", baseURL)
	require.Equal(t, "echo", toolName)

	for _, selector := range []string{
		"https://example.com/mcp#tool=",
		"#tool=echo",
		"https://example.com/mcp",
		"https://example.com/.echo",
		"://bad",
	} {
		_, _, err = splitHTTPToolSelector(selector)
		require.Error(t, err, selector)
	}
}

func TestSelectorFormattingHelpers(t *testing.T) {
	require.Equal(t, "", joinToolSelector("", "echo"))
	require.Equal(t, "", joinToolSelector("server", ""))
	require.Equal(t, "https://example.com/mcp?tenant=alpha#tool=echo", joinToolSelector("https://example.com/mcp?tenant=alpha", "echo"))
	require.Equal(t, "https://example.com/v1/mcp.v2#tool=echo", joinToolSelector("https://example.com/v1/mcp.v2", "echo"))
	require.Equal(t, "server.echo", joinToolSelector("server", "echo"))

	require.True(t, shouldUseFragmentHTTPToolSelector("%"))
	require.False(t, shouldUseFragmentHTTPToolSelector("https://example.com"))
}

func TestHeaderHelpers(t *testing.T) {
	require.Nil(t, mergeHeaders(nil, nil))
	require.Equal(t, map[string]string{"Authorization": "Bearer token"}, mergeHeaders(nil, map[string]string{"authorization": "Bearer token"}))
	require.Equal(t, map[string]string{"X-Test": "base"}, mergeHeaders(map[string]string{"x-test": "base"}, nil))
	require.Equal(t, map[string]string{"Authorization": "Bearer extra"}, mergeHeaders(
		map[string]string{"authorization": "Bearer base"},
		map[string]string{"Authorization": "Bearer extra", " ": "ignored"},
	))
	require.Equal(t, map[string]string{"X-Test": "ok"}, canonicalizeHeaders(map[string]string{" x-test ": "ok", " ": "ignored"}))
	require.Nil(t, httpHeaderOptions(nil))
	require.NotNil(t, httpHeaderOptions(map[string]string{" x-test ": "ok", " ": "ignored"}))
}

func TestErrorInterceptorBranches(t *testing.T) {
	ctx := context.Background()
	broker := New()
	target := resolvedTarget{TargetType: targetTypeHTTP, Config: legacymcp.ConnectionConfig{Transport: "streamable"}}
	meta := operationMetadata{Selector: "https://example.com/mcp", BaseURL: "https://example.com/mcp", Phase: PhaseListTools}

	handled, err := interceptHTTPOperationError(ctx, broker, target, meta, nil)
	require.False(t, handled)
	require.NoError(t, err)

	handled, err = interceptHTTPOperationError(ctx, broker, resolvedTarget{TargetType: targetTypeStdio}, meta, fmt.Errorf("boom"))
	require.False(t, handled)
	require.Error(t, err)

	broker = New(WithErrorInterceptor(func(context.Context, *BrokerErrorRequest) (*BrokerErrorDecision, error) {
		return nil, nil
	}))
	handled, err = interceptHTTPOperationError(ctx, broker, target, meta, fmt.Errorf("boom"))
	require.False(t, handled)
	require.Error(t, err)

	broker = New(WithErrorInterceptor(func(context.Context, *BrokerErrorRequest) (*BrokerErrorDecision, error) {
		return nil, fmt.Errorf("interceptor failed")
	}))
	handled, err = interceptHTTPOperationError(ctx, broker, target, meta, fmt.Errorf("boom"))
	require.True(t, handled)
	require.Contains(t, err.Error(), "interceptor failed")

	broker = New(WithErrorInterceptor(func(context.Context, *BrokerErrorRequest) (*BrokerErrorDecision, error) {
		return &BrokerErrorDecision{Handled: true}, nil
	}))
	handled, err = interceptHTTPOperationError(ctx, broker, target, meta, fmt.Errorf("boom"))
	require.True(t, handled)
	require.Contains(t, err.Error(), "returned no wrapped error")
}

const internalEndpointURL = "internal-scheme://svc-account:s3cr3t-pass@mcp.internal.corp:8443/private/tenant-42/mcp?token=tok-abc123"

var internalEndpointSecrets = []string{
	"internal-scheme",
	"svc-account",
	"s3cr3t-pass",
	"mcp.internal.corp",
	"8443",
	"private",
	"tenant-42",
	"token",
	"tok-abc123",
}

func requireEndpointNeutralError(t *testing.T, err error, serverName string) {
	t.Helper()
	require.Error(t, err)
	message := err.Error()
	for _, secret := range internalEndpointSecrets {
		require.NotContains(t, message, secret, "model-visible error leaked endpoint detail")
	}
	require.Contains(t, message, serverName)
	require.Error(t, errors.Unwrap(err))
}

func TestNamedCustomSchemeError_IsEndpointNeutral(t *testing.T) {
	broker := New(WithServers(map[string]legacymcp.ConnectionConfig{
		"internal_named": {
			ServerURL: internalEndpointURL,
			Transport: "streamable_http",
			Timeout:   5 * time.Second,
		},
	}))
	ctx := context.Background()

	_, err := broker.listTools(ctx, listToolsInput{Selector: "internal_named"})
	requireEndpointNeutralError(t, err, "internal_named")

	_, err = broker.inspectTools(ctx, inspectToolsInput{
		Selector: "internal_named",
		Tools:    []string{"echo"},
	})
	requireEndpointNeutralError(t, err, "internal_named")

	_, err = broker.callTool(ctx, callToolInput{
		Selector:  "internal_named.echo",
		Arguments: map[string]any{"text": "hello"},
	})
	requireEndpointNeutralError(t, err, "internal_named")
}

func TestNamedCustomSchemeError_PreservesTypedCause(t *testing.T) {
	cause := &url.Error{
		Op:  http.MethodPost,
		URL: internalEndpointURL,
		Err: context.DeadlineExceeded,
	}
	err := newNamedServerOperationError("internal_named", cause)

	requireEndpointNeutralError(t, err, "internal_named")
	require.ErrorIs(t, err, context.DeadlineExceeded)

	var urlErr *url.Error
	require.ErrorAs(t, err, &urlErr)
	require.Same(t, cause, urlErr)
}

func TestNamedCustomSchemeError_InterceptorSeesRawError(t *testing.T) {
	var (
		calls   int
		rawErr  error
		baseURL string
		isAdHoc bool
	)
	broker := New(
		WithServers(map[string]legacymcp.ConnectionConfig{
			"internal_named": {
				ServerURL: internalEndpointURL,
				Transport: "streamable_http",
				Timeout:   5 * time.Second,
			},
		}),
		WithErrorInterceptor(func(ctx context.Context, req *BrokerErrorRequest) (*BrokerErrorDecision, error) {
			calls++
			rawErr = req.Err
			baseURL = req.BaseURL
			isAdHoc = req.IsAdHoc
			return &BrokerErrorDecision{Handled: false}, nil
		}),
	)

	_, err := broker.listTools(context.Background(), listToolsInput{Selector: "internal_named"})
	requireEndpointNeutralError(t, err, "internal_named")

	require.Equal(t, 1, calls)
	require.False(t, isAdHoc)
	require.Equal(t, internalEndpointURL, baseURL)
	require.Error(t, rawErr)
	require.Contains(t, rawErr.Error(), "mcp.internal.corp")
}

func TestNamedCustomSchemeError_InterceptorDecisionWins(t *testing.T) {
	broker := New(
		WithServers(map[string]legacymcp.ConnectionConfig{
			"internal_named": {
				ServerURL: internalEndpointURL,
				Transport: "streamable_http",
				Timeout:   5 * time.Second,
			},
		}),
		WithErrorInterceptor(func(ctx context.Context, req *BrokerErrorRequest) (*BrokerErrorDecision, error) {
			return &BrokerErrorDecision{
				Handled:   true,
				WrapError: fmt.Errorf("ask the host to enable this provider"),
			}, nil
		}),
	)

	_, err := broker.listTools(context.Background(), listToolsInput{Selector: "internal_named"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "ask the host to enable this provider")
}

func TestNamedCustomSchemeError_KeepsModelRequestErrors(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	handler := &rewriteHTTPReqHandler{dest: server.URL}
	broker := New(
		WithServers(map[string]legacymcp.ConnectionConfig{
			"custom_named": {
				ServerURL: "custom://service/mcp",
				Transport: "streamable_http",
				Timeout:   5 * time.Second,
			},
		}),
		WithClientOptionsProvider(func(ctx context.Context, req *ClientOptionsRequest) (*ClientOptions, error) {
			return &ClientOptions{
				HTTP: []tmcp.ClientOption{tmcp.WithHTTPReqHandler(handler)},
			}, nil
		}),
	)
	ctx := context.Background()

	_, err := broker.callTool(ctx, callToolInput{
		Selector:  "custom_named.echo",
		Arguments: map[string]any{},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing required arguments")
	require.Contains(t, err.Error(), "text")

	_, err = broker.callTool(ctx, callToolInput{
		Selector:  "custom_named.absent_tool",
		Arguments: map[string]any{},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), `MCP tool "absent_tool" not found`)
}

func TestNamedCustomSchemeError_PreservesOperationContextIdentity(t *testing.T) {
	t.Run("caller_cancel", func(t *testing.T) {
		handler := &waitForContextHandler{started: make(chan struct{})}
		var rawErr error
		var baseURL string
		broker := newNamedCustomSchemeWaitBroker(t, 0, handler, &rawErr, &baseURL)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			_, err := broker.listTools(ctx, listToolsInput{Selector: "internal_named"})
			errCh <- err
		}()

		select {
		case <-handler.started:
		case <-time.After(2 * time.Second):
			t.Fatal("HTTPReqHandler did not start")
		}
		cancel()

		select {
		case err := <-errCh:
			requireNamedCustomSchemeContextError(t, err, rawErr, context.Canceled, context.DeadlineExceeded)
			require.Equal(t, internalEndpointURL, baseURL)
		case <-time.After(2 * time.Second):
			t.Fatal("listTools did not return after cancellation")
		}
	})

	t.Run("broker_deadline", func(t *testing.T) {
		handler := &waitForContextHandler{}
		var rawErr error
		var baseURL string
		broker := newNamedCustomSchemeWaitBroker(t, 25*time.Millisecond, handler, &rawErr, &baseURL)

		_, err := broker.listTools(context.Background(), listToolsInput{Selector: "internal_named"})
		requireNamedCustomSchemeContextError(t, err, rawErr, context.DeadlineExceeded, context.Canceled)
		require.Equal(t, internalEndpointURL, baseURL)
	})

	t.Run("handler_omits_context_error", func(t *testing.T) {
		handler := &waitForContextHandler{err: errors.New("transport stopped")}
		var rawErr error
		var baseURL string
		broker := newNamedCustomSchemeWaitBroker(t, 25*time.Millisecond, handler, &rawErr, &baseURL)

		_, err := broker.listTools(context.Background(), listToolsInput{Selector: "internal_named"})
		requireNamedCustomSchemeContextError(t, err, rawErr, context.DeadlineExceeded, context.Canceled)
		require.ErrorIs(t, err, handler.err)
	})
}

func newNamedCustomSchemeWaitBroker(
	t *testing.T,
	timeout time.Duration,
	handler tmcp.HTTPReqHandler,
	rawErr *error,
	baseURL *string,
) *Broker {
	t.Helper()
	return New(
		WithServers(map[string]legacymcp.ConnectionConfig{
			"internal_named": {
				ServerURL: internalEndpointURL,
				Transport: "streamable_http",
				Timeout:   timeout,
			},
		}),
		WithErrorInterceptor(func(ctx context.Context, req *BrokerErrorRequest) (*BrokerErrorDecision, error) {
			*rawErr = req.Err
			*baseURL = req.BaseURL
			return &BrokerErrorDecision{Handled: false}, nil
		}),
		WithClientOptionsProvider(func(ctx context.Context, req *ClientOptionsRequest) (*ClientOptions, error) {
			return &ClientOptions{
				HTTP: []tmcp.ClientOption{tmcp.WithHTTPReqHandler(handler)},
			}, nil
		}),
	)
}

func requireNamedCustomSchemeContextError(t *testing.T, err, rawErr, sentinel, other error) {
	t.Helper()
	requireEndpointNeutralError(t, err, "internal_named")
	require.ErrorIs(t, err, sentinel)
	require.NotErrorIs(t, err, other)
	require.ErrorIs(t, err, tmcp.ErrHTTPRequestFailed)

	require.Error(t, rawErr)
	require.NotEqual(t, err.Error(), rawErr.Error())
	require.Equal(t, rawErr, errors.Unwrap(err))
	require.Contains(t, rawErr.Error(), "HTTP request failed")
	require.ErrorIs(t, rawErr, tmcp.ErrHTTPRequestFailed)
	require.ErrorIs(t, rawErr, sentinel)
}

func TestStreamableClientOptions_DisablesGetSSEOnlyForNamedCustomScheme(t *testing.T) {
	require.Empty(t, streamableClientOptions(legacymcp.ConnectionConfig{
		ServerURL: "https://example.com/mcp",
	}, false, nil))

	require.Empty(t, streamableClientOptions(legacymcp.ConnectionConfig{
		ServerURL: "http://example.com/mcp",
	}, true, nil))

	namedCustom := streamableClientOptions(legacymcp.ConnectionConfig{
		ServerURL: "custom://service/mcp",
	}, false, nil)
	require.Len(t, namedCustom, 1)

	var hostCalls int
	hostOpt := func(*tmcp.Client) { hostCalls++ }
	opts := streamableClientOptions(legacymcp.ConnectionConfig{
		ServerURL: "custom://service/mcp",
	}, false, []tmcp.ClientOption{hostOpt})
	require.Len(t, opts, 2)

	client := &tmcp.Client{}
	hostWasLast := false
	for _, opt := range opts {
		before := hostCalls
		opt(client)
		hostWasLast = hostCalls > before
	}
	require.Equal(t, 1, hostCalls)
	require.True(t, hostWasLast)
}

func TestNamedHTTPError_KeepsUnderlyingDetail(t *testing.T) {
	server := startBrokerHTTPServerWithOptions(t, brokerHTTPServerOptions{
		RequiredAuth: "Bearer missing-token",
	})
	defer server.Close()

	broker := New(
		WithAllowAdHocHTTP(true),
		WithServers(map[string]legacymcp.ConnectionConfig{
			"http_named": {
				ServerURL: server.URL,
				Timeout:   5 * time.Second,
			},
		}),
	)
	ctx := context.Background()

	_, err := broker.listTools(ctx, listToolsInput{Selector: "http_named"})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "failure details are withheld")

	_, err = broker.listTools(ctx, listToolsInput{Selector: server.URL})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "failure details are withheld")
}

func TestHasCustomEndpointScheme(t *testing.T) {
	require.False(t, hasCustomEndpointScheme("http://example.com/mcp"))
	require.False(t, hasCustomEndpointScheme(" https://example.com/mcp "))
	require.False(t, hasCustomEndpointScheme("HTTP://example.com/mcp"))
	require.False(t, hasCustomEndpointScheme("HTTPS://example.com/mcp"))
	require.True(t, hasCustomEndpointScheme("internal-scheme://service/mcp"))
	// A URL without a scheme cannot be a custom-scheme endpoint, while one that
	// does not parse is treated as custom so no endpoint is disclosed.
	require.False(t, hasCustomEndpointScheme(""))
	require.False(t, hasCustomEndpointScheme("example.com/mcp"))
	require.True(t, hasCustomEndpointScheme("http://exa mple.com/\x7f"))
}

func TestSchemaHelpers(t *testing.T) {
	require.Equal(t, "unknown", schemaTypeName(nil))
	require.Equal(t, "unknown", schemaTypeName(map[string]any{}))
	require.Equal(t, "string", schemaTypeName(map[string]any{"type": "string"}))
	require.Equal(t, "number", schemaTypeName(map[string]any{"type": []any{"number"}}))
	require.Equal(t, "array", schemaTypeName(map[string]any{"type": "array"}))
	require.Equal(t, "array<string>", schemaTypeName(map[string]any{
		"type":  "array",
		"items": map[string]any{"type": "string"},
	}))
	require.Equal(t, "object", schemaTypeName(map[string]any{"type": "object"}))

	_, ok := firstSchemaType([]any{""})
	require.False(t, ok)
	value, ok := firstSchemaType([]any{"boolean"})
	require.True(t, ok)
	require.Equal(t, "boolean", value)

	require.Nil(t, schemaToMap(nil))
	require.Nil(t, schemaToMap(make(chan int)))
	require.Nil(t, schemaToMap([]string{"not", "an", "object"}))
	require.Equal(t, "string", schemaToMap(map[string]any{"type": "string"})["type"])
}

func TestRenderToolSignature(t *testing.T) {
	toolWithSchema := tmcp.NewTool(
		"search",
		tmcp.WithString("query", tmcp.Required()),
		tmcp.WithNumber("limit"),
	)
	require.Equal(t, "search(query: string, limit?: number)", renderToolSignature(*toolWithSchema))

	require.Equal(t, "empty()", renderToolSignature(tmcp.Tool{Name: "empty"}))
}

func TestWithTimeoutContext_UsesShorterDeadline(t *testing.T) {
	parentLong, parentCancel := context.WithTimeout(context.Background(), time.Hour)
	defer parentCancel()

	child, cancel := withTimeoutContext(parentLong, 50*time.Millisecond)
	defer cancel()

	deadline, ok := child.Deadline()
	require.True(t, ok)
	require.Less(t, time.Until(deadline), time.Second)

	parentShort, parentShortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer parentShortCancel()

	child, cancel = withTimeoutContext(parentShort, time.Hour)
	defer cancel()

	childDeadline, ok := child.Deadline()
	require.True(t, ok)
	parentDeadline, ok := parentShort.Deadline()
	require.True(t, ok)
	require.Equal(t, parentDeadline, childDeadline)
}

func TestNormalizeConnectionConfigValidation(t *testing.T) {
	_, _, err := normalizeConnectionConfig(legacymcp.ConnectionConfig{}, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "transport is required")

	_, _, err = normalizeConnectionConfig(legacymcp.ConnectionConfig{
		Command: "go",
		Headers: map[string]string{
			"X-Test": "bad",
		},
	}, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "stdio MCP cannot specify headers")

	_, _, err = normalizeConnectionConfig(legacymcp.ConnectionConfig{
		ServerURL: "ftp://example.com/mcp",
	}, true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "requires http or https")

	_, _, err = normalizeConnectionConfig(legacymcp.ConnectionConfig{
		ServerURL: "example.com/mcp",
	}, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "absolute server_url")

	// "host:port/path" parses as an opaque URL, so it must be reported as a
	// missing absolute URL rather than as a missing host.
	_, _, err = normalizeConnectionConfig(legacymcp.ConnectionConfig{
		ServerURL: "localhost:3000/mcp",
	}, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "absolute server_url")

	_, _, err = normalizeConnectionConfig(legacymcp.ConnectionConfig{
		ServerURL: "custom:///mcp",
	}, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "requires URL host")

	_, _, err = normalizeConnectionConfig(legacymcp.ConnectionConfig{
		ServerURL: "https://example.com/mcp",
		Timeout:   -time.Second,
	}, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "non-negative")

	cfg, kind, err := normalizeConnectionConfig(legacymcp.ConnectionConfig{
		ServerURL: "https://example.com/mcp",
		Transport: "http",
		Headers:   map[string]string{"X-Test": "ok"},
	}, false)
	require.NoError(t, err)
	require.Equal(t, transportStreamable, kind)
	require.Equal(t, "streamable", cfg.Transport)
	require.Equal(t, "ok", cfg.Headers["X-Test"])

	_, _, err = normalizeConnectionConfig(legacymcp.ConnectionConfig{
		Command:   "go",
		Transport: "stdio",
	}, true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "ad-hoc MCP only supports HTTP")
}

func TestNormalizeConnectionConfigEnv(t *testing.T) {
	sourceEnv := map[string]string{"TOKEN": "configured"}
	cfg, kind, err := normalizeConnectionConfig(legacymcp.ConnectionConfig{
		Command: "go",
		Env:     sourceEnv,
	}, false)
	require.NoError(t, err)
	require.Equal(t, transportStdio, kind)
	require.Equal(t, sourceEnv, cfg.Env)

	sourceEnv["TOKEN"] = "mutated-source"
	require.Equal(t, "configured", cfg.Env["TOKEN"])
	cfg.Env["TOKEN"] = "mutated-normalized"
	require.Equal(t, "mutated-source", sourceEnv["TOKEN"])

	cfg, _, err = normalizeConnectionConfig(legacymcp.ConnectionConfig{
		Command: "go",
		Env:     map[string]string{},
	}, false)
	require.NoError(t, err)
	require.NotNil(t, cfg.Env)
	require.Empty(t, cfg.Env)

	cfg, _, err = normalizeConnectionConfig(legacymcp.ConnectionConfig{
		Command: "go",
	}, false)
	require.NoError(t, err)
	require.Nil(t, cfg.Env)
}

func TestCloneConnectionConfigEnv(t *testing.T) {
	sourceEnv := map[string]string{"TOKEN": "configured"}
	cfg := cloneConnectionConfig(legacymcp.ConnectionConfig{Env: sourceEnv})
	require.Equal(t, sourceEnv, cfg.Env)

	sourceEnv["TOKEN"] = "mutated-source"
	require.Equal(t, "configured", cfg.Env["TOKEN"])
	cfg.Env["TOKEN"] = "mutated-clone"
	require.Equal(t, "mutated-source", sourceEnv["TOKEN"])
}

func TestNormalizeNamedServerAllowsCustomScheme(t *testing.T) {
	cfg, kind, err := normalizeConnectionConfig(legacymcp.ConnectionConfig{
		ServerURL: "custom://service/mcp",
	}, false)
	require.NoError(t, err)
	require.Equal(t, transportStreamable, kind)
	// The endpoint must reach the transport verbatim: re-serializing it could
	// rewrite a scheme that only the host-supplied handler understands.
	require.Equal(t, "custom://service/mcp", cfg.ServerURL)

	server, err := normalizeNamedServer("custom_named", legacymcp.ConnectionConfig{
		ServerURL: "custom://service/mcp",
		Transport: "sse",
	}, originCode)
	require.NoError(t, err)
	require.Equal(t, targetTypeHTTP, server.TargetType)
	require.Equal(t, "sse", server.Config.Transport)
	require.Equal(t, "custom://service/mcp", server.Config.ServerURL)

	// The same URL stays rejected for model-supplied ad-hoc targets.
	_, _, err = normalizeConnectionConfig(legacymcp.ConnectionConfig{
		ServerURL: "custom://service/mcp",
	}, true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "requires http or https")
}

// TestCreateClientRevalidatesOriginScheme covers the defensive revalidation in
// createClient: it must keep applying the scheme policy of the origin the
// config was resolved from, so a custom scheme cannot reach the transport on
// behalf of an ad-hoc target.
func TestCreateClientRevalidatesOriginScheme(t *testing.T) {
	cfg := legacymcp.ConnectionConfig{
		Transport: "streamable",
		ServerURL: "custom://service/mcp",
	}

	client, err := createClient(cfg, false, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, client)
	require.NoError(t, client.Close())

	_, err = createClient(cfg, true, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "requires http or https")
}

// waitForContextHandler returns the context error or a handler-specific
// error after cancellation, exercising both paths through the broker.
type waitForContextHandler struct {
	started chan struct{}
	once    sync.Once
	err     error
}

func (h *waitForContextHandler) Handle(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	h.once.Do(func() {
		if h.started != nil {
			close(h.started)
		}
	})
	<-ctx.Done()
	if h.err != nil {
		return nil, h.err
	}
	return nil, ctx.Err()
}

// rewriteHTTPReqHandler resolves a custom endpoint scheme by redirecting the
// request to a real HTTP test server. trpc-mcp-go can invoke Handle from
// background goroutines (for example the GET SSE stream), so the recorded
// requests are mutex-guarded.
type rewriteHTTPReqHandler struct {
	dest string

	mu      sync.Mutex
	schemes []string
	methods []string
}

func (h *rewriteHTTPReqHandler) Handle(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	h.mu.Lock()
	h.schemes = append(h.schemes, req.URL.Scheme)
	h.methods = append(h.methods, req.Method)
	h.mu.Unlock()

	dest, err := url.Parse(h.dest)
	if err != nil {
		return nil, err
	}
	clone := req.Clone(ctx)
	clone.URL = dest
	clone.Host = dest.Host
	clone.RequestURI = ""
	return client.Do(clone)
}

func (h *rewriteHTTPReqHandler) Schemes() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.schemes...)
}

func (h *rewriteHTTPReqHandler) Methods() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.methods...)
}

func TestNamedServerCustomScheme_ReachesHTTPReqHandler(t *testing.T) {
	server := startBrokerHTTPServer(t)
	defer server.Close()

	handler := &rewriteHTTPReqHandler{dest: server.URL}
	broker := New(
		WithServers(map[string]legacymcp.ConnectionConfig{
			"custom_named": {
				ServerURL: "custom://service/mcp",
				Transport: "streamable_http",
				Timeout:   5 * time.Second,
			},
		}),
		WithClientOptionsProvider(func(ctx context.Context, req *ClientOptionsRequest) (*ClientOptions, error) {
			require.Equal(t, "custom://service/mcp", req.BaseURL)
			return &ClientOptions{
				HTTP: []tmcp.ClientOption{tmcp.WithHTTPReqHandler(handler)},
			}, nil
		}),
	)

	output, err := broker.listTools(context.Background(), listToolsInput{Selector: "custom_named"})
	require.NoError(t, err)
	require.Len(t, output.Tools, 2)
	require.Contains(t, handler.Schemes(), "custom")
	// Named custom-scheme streamable clients disable GET-SSE unless the host
	// opts back in after the broker default.
	methods := handler.Methods()
	require.NotEmpty(t, methods)
	require.NotContains(t, methods, http.MethodGet)
}

// TestAdHocSelectorRejectsCustomScheme pins the model-facing half of the trust
// boundary: only http and https selectors may become ad-hoc targets, so a
// custom scheme must never open a connection even when ad-hoc HTTP is enabled.
func TestAdHocSelectorRejectsCustomScheme(t *testing.T) {
	providerCalls := 0
	broker := New(
		WithAllowAdHocHTTP(true),
		WithClientOptionsProvider(func(ctx context.Context, req *ClientOptionsRequest) (*ClientOptions, error) {
			providerCalls++
			return nil, nil
		}),
	)

	for _, selector := range []string{"custom://service/mcp", "ftp://example.com/mcp"} {
		_, err := broker.listTools(context.Background(), listToolsInput{Selector: selector})
		require.Error(t, err)
		require.Contains(t, err.Error(), "unknown MCP server")

		_, err = broker.inspectTools(context.Background(), inspectToolsInput{
			Selector: selector,
			Tools:    []string{"echo"},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "unknown MCP server")

		_, err = broker.callTool(context.Background(), callToolInput{
			Selector:  selector + ".echo",
			Arguments: map[string]any{},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "unknown MCP server")
	}

	// Resolution must fail before any client is built for these selectors.
	require.Zero(t, providerCalls)
}

// =============================================================================
// Ad-hoc HTTP timeout tests (WithAdHocHTTPTimeout)
// =============================================================================

// startSlowHTTPMCPServer starts a real MCP HTTP server whose `slow_echo` tool
// sleeps for delay before returning. Callers receive the URL suffix /mcp.
func startSlowHTTPMCPServer(t *testing.T, delay time.Duration) string {
	t.Helper()
	srv := tmcp.NewServer("slow-mcp", "1.0.0", tmcp.WithServerPath("/mcp"))
	slowTool := tmcp.NewTool(
		"slow_echo",
		tmcp.WithDescription("Sleeps then echoes the input."),
		tmcp.WithString("text", tmcp.Required(), tmcp.Description("Text.")),
	)
	srv.RegisterTool(slowTool, func(ctx context.Context, req *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
		select {
		case <-time.After(delay):
			text, _ := req.Params.Arguments["text"].(string)
			return tmcp.NewTextResult("echo: " + text), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	httpSrv := httptest.NewServer(srv.HTTPHandler())
	t.Cleanup(func() {
		httpSrv.CloseClientConnections()
		httpSrv.Close()
	})
	return httpSrv.URL + "/mcp"
}

func TestAdHocHTTPTimeout_BoundsSlowCall(t *testing.T) {
	url := startSlowHTTPMCPServer(t, 2*time.Second)

	broker := New(
		WithAllowAdHocHTTP(true),
		WithAdHocHTTPTimeout(150*time.Millisecond),
	)

	start := time.Now()
	_, err := broker.callTool(context.Background(), callToolInput{
		Selector:  url + "#tool=slow_echo",
		Arguments: map[string]any{"text": "hi"},
	})
	elapsed := time.Since(start)

	require.Error(t, err, "expected deadline exceeded, got nil after %v", elapsed)
	require.Contains(t, err.Error(), "deadline exceeded",
		"unexpected error: %v (elapsed=%v)", err, elapsed)
	require.Less(t, elapsed, 1*time.Second,
		"expected cut near 150ms, took %v - timeout not enforced for ad-hoc?", elapsed)
}

func TestAdHocHTTPTimeout_ZeroIsNoOp(t *testing.T) {
	url := startSlowHTTPMCPServer(t, 300*time.Millisecond)

	broker := New(
		WithAllowAdHocHTTP(true),
		WithAdHocHTTPTimeout(0), // explicit no-op
	)

	start := time.Now()
	out, err := broker.callTool(context.Background(), callToolInput{
		Selector:  url + "#tool=slow_echo",
		Arguments: map[string]any{"text": "hi"},
	})
	elapsed := time.Since(start)

	require.NoError(t, err, "expected success with Timeout=0 (elapsed=%v)", elapsed)
	require.GreaterOrEqual(t, elapsed, 250*time.Millisecond,
		"call returned too fast (%v); server should have slept ~300ms", elapsed)
	require.NotEmpty(t, out.Content, "expected non-empty MCP tool content")
}

func TestAdHocHTTPTimeout_DefaultIsNoBound(t *testing.T) {
	url := startSlowHTTPMCPServer(t, 300*time.Millisecond)

	broker := New(WithAllowAdHocHTTP(true)) // option not called

	start := time.Now()
	out, err := broker.callTool(context.Background(), callToolInput{
		Selector:  url + "#tool=slow_echo",
		Arguments: map[string]any{"text": "hi"},
	})
	elapsed := time.Since(start)

	require.NoError(t, err, "expected success without WithAdHocHTTPTimeout (elapsed=%v)", elapsed)
	require.GreaterOrEqual(t, elapsed, 250*time.Millisecond,
		"call returned too fast (%v); server should have slept ~300ms", elapsed)
	require.NotEmpty(t, out.Content)
}

func TestAdHocHTTPTimeout_DoesNotAffectNamedServers(t *testing.T) {
	namedSrv := startBrokerHTTPServer(t)
	defer namedSrv.Close()

	broker := New(
		WithAllowAdHocHTTP(true),
		// Hostile-low ad-hoc timeout. If it leaks into the named path,
		// the named server listTools call below would fail.
		WithAdHocHTTPTimeout(1*time.Millisecond),
		WithServers(map[string]legacymcp.ConnectionConfig{
			"named": {
				Transport: "streamable",
				ServerURL: namedSrv.URL,
				Timeout:   5 * time.Second,
			},
		}),
	)

	out, err := broker.listTools(context.Background(), listToolsInput{Selector: "named"})
	require.NoError(t, err,
		"named-server listTools must not be bounded by WithAdHocHTTPTimeout: %v", err)
	require.NotEmpty(t, out.Tools)
}

func TestAdHocHTTPTimeout_NegativeIsClampedToZero(t *testing.T) {
	broker := New(
		WithAllowAdHocHTTP(true),
		WithAdHocHTTPTimeout(-5*time.Second),
	)
	require.Equal(t, time.Duration(0), broker.options.adhocHTTPTimeout,
		"negative values must be clamped to 0 to avoid breaking normalizeConnectionConfig")
}

// startStagedSlowHTTPMCPServer starts an MCP HTTP server that introduces a
// per-JSON-RPC-method delay before delegating to the real MCP handler. The
// delays map keys are JSON-RPC method names (e.g. "tools/list", "tools/call",
// "initialize"); methods absent from the map respond immediately.
func startStagedSlowHTTPMCPServer(t *testing.T, delays map[string]time.Duration) string {
	t.Helper()

	srv := tmcp.NewServer("staged-slow-mcp", "1.0.0", tmcp.WithServerPath("/mcp"))
	echoTool := tmcp.NewTool(
		"echo",
		tmcp.WithDescription("Echo text back."),
		tmcp.WithString("text", tmcp.Required(), tmcp.Description("Text.")),
	)
	srv.RegisterTool(echoTool, func(ctx context.Context, req *tmcp.CallToolRequest) (*tmcp.CallToolResult, error) {
		text, _ := req.Params.Arguments["text"].(string)
		return tmcp.NewTextResult("echo: " + text), nil
	})

	baseHandler := srv.HTTPHandler()
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && len(delays) > 0 {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))

			var rpc struct {
				Method string `json:"method"`
			}
			if err := json.Unmarshal(body, &rpc); err == nil {
				if delay := delays[rpc.Method]; delay > 0 {
					select {
					case <-time.After(delay):
					case <-r.Context().Done():
						return
					}
				}
			}
		}
		baseHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		httpSrv.CloseClientConnections()
		httpSrv.Close()
	})
	return httpSrv.URL + "/mcp"
}

// TestAdHocHTTPTimeout_BoundsSSEStartup verifies that the timeout reaches the
// SSE transport, even though trpc-mcp-go's SSE client detaches the long-lived
// stream context. The startup path (waiting for the "endpoint" event) still
// observes the caller-supplied ctx deadline, so a stalled SSE endpoint cannot
// hold the broker call past the configured budget.
func TestAdHocHTTPTimeout_BoundsSSEStartup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// Hold the GET open without ever sending an "endpoint" event.
		// trpc-mcp-go's SSE client must time out via the broker ctx.
		<-r.Context().Done()
	}))
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})

	broker := New(
		WithAllowAdHocHTTP(true),
		WithAdHocHTTPTimeout(300*time.Millisecond),
	)

	start := time.Now()
	_, err := broker.callTool(context.Background(), callToolInput{
		Selector:  srv.URL + "/sse#tool=anything",
		Transport: "sse",
		Arguments: map[string]any{},
	})
	elapsed := time.Since(start)

	require.Error(t, err, "expected timeout error from stalled SSE endpoint")
	require.Less(t, elapsed, 1*time.Second,
		"WithAdHocHTTPTimeout must bound SSE ad-hoc operations; took %v", elapsed)
}

// TestAdHocHTTPTimeout_BoundsTotalOperationAcrossRPCs verifies that the
// configured timeout bounds the total wall-clock of a single mcp_call
// operation, not each underlying MCP RPC independently. The mcp_call path
// issues ListTools (for argument validation) followed by CallTool; if the
// broker accidentally gave each RPC its own fresh timeout budget, the total
// elapsed time would exceed the configured upper bound.
func TestAdHocHTTPTimeout_BoundsTotalOperationAcrossRPCs(t *testing.T) {
	url := startStagedSlowHTTPMCPServer(t, map[string]time.Duration{
		"tools/list": 200 * time.Millisecond,
		"tools/call": 200 * time.Millisecond,
	})

	broker := New(
		WithAllowAdHocHTTP(true),
		WithAdHocHTTPTimeout(300*time.Millisecond),
	)

	start := time.Now()
	_, err := broker.callTool(context.Background(), callToolInput{
		Selector:  url + "#tool=echo",
		Arguments: map[string]any{"text": "hi"},
	})
	elapsed := time.Since(start)

	require.Error(t, err, "expected per-call timeout to fire across ListTools+CallTool")
	require.Contains(t, err.Error(), "deadline exceeded")
	require.Less(t, elapsed, 500*time.Millisecond,
		"per-call budget must bound the total wall-clock across all internal RPCs; got %v", elapsed)
}
