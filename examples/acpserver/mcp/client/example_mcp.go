//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package main

import (
	"context"
	"net/http"
	"net/http/httptest"

	acpsdk "github.com/coder/acp-go-sdk"

	mcp "trpc.group/trpc-go/trpc-mcp-go"
)

const (
	httpMCPAuthorizationHeader = "Authorization"
	httpMCPAuthorizationValue  = "Bearer acp-http-example"
	httpMCPPath                = "/mcp"
)

func newExampleMCPServers() ([]acpsdk.McpServer, func()) {
	httpMCPServer, cleanupHTTP := newHTTPExampleMCPServer()
	return []acpsdk.McpServer{
		{
			Stdio: &acpsdk.McpServerStdio{
				Name:    stdioMCPServerName,
				Command: "go",
				Args:    []string{"run", "./mcpserver"},
				Env: []acpsdk.EnvVariable{{
					Name:  "ACP_EXAMPLE_MCP_GREETING",
					Value: stdioGreeting,
				}},
			},
		},
		httpMCPServer,
	}, cleanupHTTP
}

func newHTTPExampleMCPServer() (acpsdk.McpServer, func()) {
	mcpServer := mcp.NewServer(
		"acp-http-mcp-example",
		"1.0.0",
		mcp.WithServerPath(httpMCPPath),
		mcp.WithStatelessMode(true),
		mcp.WithPostSSEEnabled(false),
		mcp.WithGetSSEEnabled(false),
	)
	mcpServer.RegisterTool(
		mcp.NewTool(
			"greet",
			mcp.WithDescription("Return the HTTP MCP example greeting."),
		),
		func(
			_ context.Context,
			_ *mcp.CallToolRequest,
		) (*mcp.CallToolResult, error) {
			return mcp.NewTextResult(httpGreeting), nil
		},
	)

	mcpHandler := mcpServer.HTTPHandler()
	httpServer := httptest.NewServer(http.HandlerFunc(
		func(response http.ResponseWriter, request *http.Request) {
			if request.Header.Get(httpMCPAuthorizationHeader) != httpMCPAuthorizationValue {
				http.Error(response, "missing example Authorization header", http.StatusUnauthorized)
				return
			}
			mcpHandler.ServeHTTP(response, request)
		},
	))
	return acpsdk.McpServer{
		Http: &acpsdk.McpServerHttpInline{
			Name: httpMCPServerName,
			Url:  httpServer.URL + httpMCPPath,
			Headers: []acpsdk.HttpHeader{{
				Name:  httpMCPAuthorizationHeader,
				Value: httpMCPAuthorizationValue,
			}},
		},
	}, httpServer.Close
}
