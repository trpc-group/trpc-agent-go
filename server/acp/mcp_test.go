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
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	jsonRPCInvalidParamsCode = -32602
	jsonRPCInternalErrorCode = -32603
)

func TestNormalizeMCPServerName(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "mixed case", input: "Demo Server", want: "demo_server"},
		{name: "punctuation", input: "GitHub-API.v2", want: "github_api_v2"},
		{name: "already normalized", input: "server_1", want: "server_1"},
		{name: "empty", input: " ", wantErr: true},
		{name: "no alphanumeric", input: "---", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := normalizeMCPServerName(test.input)
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestValidateMCPServer(t *testing.T) {
	usedNames := make(map[string]struct{})
	stdio, err := validateMCPServer(acpsdk.McpServer{
		Stdio: &acpsdk.McpServerStdio{
			Name:    "Demo Server",
			Command: "server",
			Env: []acpsdk.EnvVariable{{
				Name:  "TOKEN",
				Value: "secret",
			}},
		},
	}, usedNames)
	require.NoError(t, err)
	assert.Equal(t, "Demo Server", stdio.stdio.Name)
	assert.Equal(t, "demo_server", stdio.name)
	assert.Equal(t, "stdio", stdio.transport())
	assert.Equal(t, map[string]string{"TOKEN": "secret"}, mcpEnv(stdio.stdio.Env))

	httpConfig, err := validateMCPServer(acpsdk.McpServer{
		Http: &acpsdk.McpServerHttpInline{
			Name: "Remote API",
			Url:  "https://example.com/mcp",
			Headers: []acpsdk.HttpHeader{
				{Name: "Authorization", Value: "Bearer secret"},
				{Name: "X-API-Key", Value: "key"},
			},
		},
	}, usedNames)
	require.NoError(t, err)
	assert.Equal(t, "remote_api", httpConfig.name)
	assert.Equal(t, "http", httpConfig.transport())
	connectionConfig := httpConfig.connectionConfig()
	assert.Equal(t, "streamable", connectionConfig.Transport)
	assert.Equal(t, "https://example.com/mcp", connectionConfig.ServerURL)
	assert.Nil(t, connectionConfig.Headers)
	assert.Equal(t, []string{"Bearer secret"}, mcpHeaders(httpConfig.http.Headers).Values("Authorization"))
	assert.Equal(t, []string{"key"}, mcpHeaders(httpConfig.http.Headers).Values("X-API-Key"))

	tests := []struct {
		name           string
		server         acpsdk.McpServer
		usedNames      map[string]struct{}
		wantCode       int
		wantErrorMatch string
	}{
		{
			name:           "missing transport",
			server:         acpsdk.McpServer{},
			wantCode:       jsonRPCInvalidParamsCode,
			wantErrorMatch: "exactly one MCP transport must be specified",
		},
		{
			name: "multiple transports",
			server: acpsdk.McpServer{
				Stdio: &acpsdk.McpServerStdio{Name: "server", Command: "server"},
				Http:  &acpsdk.McpServerHttpInline{Name: "server"},
			},
			wantCode:       jsonRPCInvalidParamsCode,
			wantErrorMatch: "exactly one MCP transport must be specified",
		},
		{
			name: "missing name",
			server: acpsdk.McpServer{
				Stdio: &acpsdk.McpServerStdio{Command: "server"},
			},
			wantCode:       jsonRPCInvalidParamsCode,
			wantErrorMatch: "MCP server name is required",
		},
		{
			name: "missing command",
			server: acpsdk.McpServer{
				Stdio: &acpsdk.McpServerStdio{Name: "server"},
			},
			wantCode:       jsonRPCInvalidParamsCode,
			wantErrorMatch: "MCP server command is required",
		},
		{
			name: "missing HTTP URL",
			server: acpsdk.McpServer{
				Http: &acpsdk.McpServerHttpInline{Name: "server"},
			},
			wantCode:       jsonRPCInvalidParamsCode,
			wantErrorMatch: "MCP server URL is required",
		},
		{
			name: "relative HTTP URL",
			server: acpsdk.McpServer{
				Http: &acpsdk.McpServerHttpInline{
					Name: "server",
					Url:  "example.com/mcp",
				},
			},
			wantCode:       jsonRPCInvalidParamsCode,
			wantErrorMatch: "absolute HTTP or HTTPS URL",
		},
		{
			name: "non-HTTP URL",
			server: acpsdk.McpServer{
				Http: &acpsdk.McpServerHttpInline{
					Name: "server",
					Url:  "ftp://example.com/mcp",
				},
			},
			wantCode:       jsonRPCInvalidParamsCode,
			wantErrorMatch: "absolute HTTP or HTTPS URL",
		},
		{
			name: "missing HTTP header name",
			server: acpsdk.McpServer{
				Http: &acpsdk.McpServerHttpInline{
					Name:    "server",
					Url:     "https://example.com/mcp",
					Headers: []acpsdk.HttpHeader{{Value: "secret"}},
				},
			},
			wantCode:       jsonRPCInvalidParamsCode,
			wantErrorMatch: "HTTP header name is required",
		},
		{
			name: "SSE transport",
			server: acpsdk.McpServer{
				Sse: &acpsdk.McpServerSseInline{
					Name: "server",
					Url:  "https://example.com/sse",
				},
			},
			wantCode:       jsonRPCInvalidParamsCode,
			wantErrorMatch: "unsupported MCP transport",
		},
		{
			name: "ACP transport",
			server: acpsdk.McpServer{
				Acp: &acpsdk.McpServerAcpInline{Name: "server"},
			},
			wantCode:       jsonRPCInvalidParamsCode,
			wantErrorMatch: "unsupported MCP transport",
		},
		{
			name: "missing env name",
			server: acpsdk.McpServer{
				Stdio: &acpsdk.McpServerStdio{
					Name:    "server",
					Command: "server",
					Env:     []acpsdk.EnvVariable{{Value: "secret"}},
				},
			},
			wantCode:       jsonRPCInvalidParamsCode,
			wantErrorMatch: "environment variable name is required",
		},
		{
			name: "normalized name conflict",
			server: acpsdk.McpServer{
				Stdio: &acpsdk.McpServerStdio{
					Name:    "DEMO_SERVER",
					Command: "server",
				},
			},
			usedNames:      map[string]struct{}{"demo_server": {}},
			wantCode:       jsonRPCInvalidParamsCode,
			wantErrorMatch: "conflicts after normalization",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := validateMCPServer(test.server, test.usedNames)
			require.Error(t, err)
			var requestError *acpsdk.RequestError
			require.True(t, errors.As(err, &requestError))
			assert.Equal(t, test.wantCode, requestError.Code)
			assert.Contains(t, err.Error(), test.wantErrorMatch)
		})
	}
}

func TestValidateMCPHTTPHeaders(t *testing.T) {
	for _, test := range []struct {
		name    string
		headers []acpsdk.HttpHeader
		wantErr bool
	}{
		{name: "no headers"},
		{name: "trimmed name", headers: []acpsdk.HttpHeader{{Name: " X-API-Key ", Value: "secret"}}},
		{name: "empty value", headers: []acpsdk.HttpHeader{{Name: "X-Empty"}}},
		{name: "tab in value", headers: []acpsdk.HttpHeader{{Name: "X-Test", Value: "first\tsecond"}}},
		{name: "repeated name", headers: []acpsdk.HttpHeader{{Name: "X-Test", Value: "first"}, {Name: "x-test", Value: "second"}}},
		{name: "space in name", headers: []acpsdk.HttpHeader{{Name: "X Bad", Value: "secret"}}, wantErr: true},
		{name: "colon in name", headers: []acpsdk.HttpHeader{{Name: "X:Bad", Value: "secret"}}, wantErr: true},
		{name: "newline in name", headers: []acpsdk.HttpHeader{{Name: "X\nBad", Value: "secret"}}, wantErr: true},
		{name: "non-ASCII name", headers: []acpsdk.HttpHeader{{Name: "X-测试", Value: "secret"}}, wantErr: true},
		{name: "CRLF in value", headers: []acpsdk.HttpHeader{{Name: "X-Test", Value: "secret\r\nX-Injected: yes"}}, wantErr: true},
		{name: "CR in value", headers: []acpsdk.HttpHeader{{Name: "X-Test", Value: "secret\r"}}, wantErr: true},
		{name: "LF in value", headers: []acpsdk.HttpHeader{{Name: "X-Test", Value: "secret\n"}}, wantErr: true},
		{name: "NUL in value", headers: []acpsdk.HttpHeader{{Name: "X-Test", Value: "secret\x00"}}, wantErr: true},
		{name: "DEL in value", headers: []acpsdk.HttpHeader{{Name: "X-Test", Value: "secret\x7f"}}, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, err := validateMCPServer(acpsdk.McpServer{
				Http: &acpsdk.McpServerHttpInline{
					Name: "remote", Url: "https://example.com/mcp", Headers: test.headers,
				},
			}, make(map[string]struct{}))
			if !test.wantErr {
				require.NoError(t, err)
				assert.Equal(t, test.headers, config.http.Headers)
				return
			}
			var requestError *acpsdk.RequestError
			require.ErrorAs(t, err, &requestError)
			assert.Equal(t, jsonRPCInvalidParamsCode, requestError.Code)
			assert.Contains(t, err.Error(), "HTTP header name or value is invalid")
			assert.NotContains(t, err.Error(), "secret")
		})
	}
}

func TestValidateMCPHTTPURL(t *testing.T) {
	for _, test := range []struct {
		name    string
		url     string
		wantErr bool
	}{
		{name: "HTTP domain", url: "http://example.com/mcp"},
		{name: "HTTPS domain", url: "https://example.com/mcp"},
		{name: "localhost with port", url: "http://localhost:8080/mcp"},
		{name: "IPv4 with port", url: "http://127.0.0.1:8080/mcp"},
		{name: "IPv6", url: "http://[::1]/mcp"},
		{name: "IPv6 with port", url: "http://[::1]:8080/mcp"},
		{name: "surrounding whitespace", url: " https://example.com/mcp "},
		{name: "empty", wantErr: true},
		{name: "relative", url: "example.com/mcp", wantErr: true},
		{name: "non-HTTP scheme", url: "ftp://example.com/mcp", wantErr: true},
		{name: "malformed port", url: "http://example.com:invalid/mcp", wantErr: true},
		{name: "missing host", url: "http:///mcp", wantErr: true},
		{name: "HTTP port without hostname", url: "http://:8080/mcp", wantErr: true},
		{name: "HTTPS port without hostname", url: "https://:443/mcp", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateMCPHTTPURL("remote", test.url)
			if !test.wantErr {
				require.NoError(t, err)
				return
			}
			var requestError *acpsdk.RequestError
			require.ErrorAs(t, err, &requestError)
			assert.Equal(t, jsonRPCInvalidParamsCode, requestError.Code)
		})
	}
}

func TestMCPHeaders(t *testing.T) {
	assert.Nil(t, mcpHeaders(nil))
	headers := mcpHeaders([]acpsdk.HttpHeader{
		{Name: "Authorization", Value: "Bearer secret"},
		{Name: " X-API-Key ", Value: "key"},
		{Name: "X-Feature", Value: "first"},
		{Name: "x-feature", Value: "second"},
	})
	assert.Equal(t, []string{"Bearer secret"}, headers.Values("Authorization"))
	assert.Equal(t, []string{"key"}, headers.Values("X-API-Key"))
	assert.Equal(t, []string{"first", "second"}, headers.Values("X-Feature"))
}

func TestSameOriginHTTPReqHandler(t *testing.T) {
	crossOriginHits := 0
	crossOriginServer := httptest.NewServer(http.HandlerFunc(
		func(response http.ResponseWriter, _ *http.Request) {
			crossOriginHits++
			response.WriteHeader(http.StatusNoContent)
		},
	))
	defer crossOriginServer.Close()

	server := httptest.NewServer(http.HandlerFunc(
		func(response http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case "/same-origin":
				http.Redirect(response, request, "/final", http.StatusTemporaryRedirect)
			case "/cross-origin":
				http.Redirect(
					response,
					request,
					crossOriginServer.URL+"/final",
					http.StatusTemporaryRedirect,
				)
			default:
				response.WriteHeader(http.StatusNoContent)
			}
		},
	))
	defer server.Close()

	handler := sameOriginHTTPReqHandler{}
	client := &http.Client{}
	send := func(path string) error {
		request, err := http.NewRequestWithContext(
			context.Background(),
			http.MethodGet,
			server.URL+path,
			nil,
		)
		require.NoError(t, err)
		response, err := handler.Handle(context.Background(), client, request)
		if response != nil {
			require.NoError(t, response.Body.Close())
		}
		return err
	}

	require.NoError(t, send("/direct"))
	require.NoError(t, send("/same-origin"))
	require.ErrorIs(t, send("/cross-origin"), errMCPCrossOriginRedirect)
	assert.Zero(t, crossOriginHits)
}

func TestSameHTTPOrigin(t *testing.T) {
	tests := []struct {
		name   string
		first  string
		second string
		want   bool
	}{
		{
			name:   "same origin",
			first:  "https://example.com/mcp",
			second: "https://example.com/redirected",
			want:   true,
		},
		{
			name:   "default HTTPS port",
			first:  "https://example.com/mcp",
			second: "https://example.com:443/redirected",
			want:   true,
		},
		{
			name:   "host case",
			first:  "https://EXAMPLE.com/mcp",
			second: "https://example.COM/redirected",
			want:   true,
		},
		{
			name:   "different host",
			first:  "https://example.com/mcp",
			second: "https://api.example.com/redirected",
			want:   false,
		},
		{
			name:   "different scheme",
			first:  "http://example.com/mcp",
			second: "https://example.com/redirected",
			want:   false,
		},
		{
			name:   "different port",
			first:  "https://example.com/mcp",
			second: "https://example.com:8443/redirected",
			want:   false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			first, err := url.Parse(test.first)
			require.NoError(t, err)
			second, err := url.Parse(test.second)
			require.NoError(t, err)
			assert.Equal(t, test.want, sameHTTPOrigin(first, second))
		})
	}
}

func TestMCPEnv(t *testing.T) {
	assert.Nil(t, mcpEnv(nil))
	assert.Equal(t, map[string]string{
		"FIRST":  "one",
		"SECOND": "two",
	}, mcpEnv([]acpsdk.EnvVariable{
		{Name: "FIRST", Value: "one"},
		{Name: "SECOND", Value: "two"},
	}))
}

func TestValidateMCPToolNamesDetectsCrossServerCollisions(t *testing.T) {
	used := make(map[string]string)
	require.NoError(t, validateMCPToolNames(
		"foo_bar",
		[]tool.Tool{namedDeclarationTool{name: "foo_bar_baz"}},
		used,
	))

	err := validateMCPToolNames(
		"foo",
		[]tool.Tool{namedDeclarationTool{name: "foo_bar_baz"}},
		used,
	)
	require.Error(t, err)
	var requestError *acpsdk.RequestError
	require.ErrorAs(t, err, &requestError)
	assert.Equal(t, jsonRPCInvalidParamsCode, requestError.Code)
	assert.Contains(t, err.Error(), "conflict after server prefixing")
}

func TestValidateSessionToolNamesDetectsACPToolCollisions(t *testing.T) {
	err := validateSessionToolNames([]tool.Tool{
		namedDeclarationTool{name: clientWriteTextFileToolName},
		namedDeclarationTool{name: clientWriteTextFileToolName},
	})
	require.Error(t, err)
	var requestError *acpsdk.RequestError
	require.ErrorAs(t, err, &requestError)
	assert.Equal(t, jsonRPCInvalidParamsCode, requestError.Code)
	assert.Equal(t, map[string]any{
		"toolName": clientWriteTextFileToolName,
		"reason":   "ACP session tool names must be unique",
	}, requestError.Data)
}

type namedDeclarationTool struct {
	name string
}

func (t namedDeclarationTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: t.name}
}
