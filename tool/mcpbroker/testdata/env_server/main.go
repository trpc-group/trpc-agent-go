//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Simple STDIO server for verifying MCP child process environment variables.
package main

import (
	"context"
	"log"
	"os"

	mcp "trpc.group/trpc-go/trpc-mcp-go"
)

func main() {
	envName := "TRPC_AGENT_MCPBROKER_TEST_ENV"
	if len(os.Args) > 1 {
		envName = os.Args[1]
	}

	server := mcp.NewStdioServer("broker-env-test", "1.0.0")
	server.RegisterTool(
		mcp.NewTool("environment", mcp.WithDescription("Returns a child process environment variable")),
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewTextResult(os.Getenv(envName)), nil
		},
	)

	if err := server.Start(); err != nil {
		log.Fatalf("Server failed: %v", err)
	}
}
