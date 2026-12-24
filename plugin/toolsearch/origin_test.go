//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package toolsearch

import (
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func TestPluginToolsReportPluginOrigin(t *testing.T) {
	p := New(nil, WithInvocationMode(DispatchToolCalls))
	require.Equal(t, tool.OriginPlugin, tool.OriginOf(p.searchTool))
	require.NotNil(t, p.searchTool.Declaration())
	require.Equal(t, tool.OriginPlugin, tool.OriginOf(p.callTool))
	require.NotNil(t, p.callTool.Declaration())

	wrapped := p.searchToolWithCatalog(nil)
	require.Equal(t, tool.OriginPlugin, tool.OriginOf(wrapped))
	require.Equal(t, p.searchTool, wrapped.(*searchToolWithDynamicDesc).Original())
	require.NotNil(t, wrapped.Declaration())
}

func TestRenamedToolPreservesUnderlyingOrigin(t *testing.T) {
	functionTool := newTestTool("echo", "echo input")
	require.Equal(t, tool.OriginFunction, tool.OriginOf(functionTool))
	renamed := newRenamedTool(functionTool, "server")
	require.Equal(t, tool.OriginFunction, tool.OriginOf(renamed))

	mcpTool := tool.WithOrigin(newTestTool("echo", "echo input"), tool.OriginMCP)
	renamedMCP := newRenamedTool(mcpTool, "server")
	require.Equal(t, tool.OriginMCP, tool.OriginOf(renamedMCP))
	require.NotNil(t, renamedMCP.Declaration())

	ctx, _ := ctxWithInvocation()
	_, err := renamedMCP.(tool.CallableTool).Call(ctx, []byte(`{}`))
	require.NoError(t, err)
}

func TestMCPToolboxToolOrigin(t *testing.T) {
	ts := &fakeToolSet{
		name: "weather",
		tools: []tool.Tool{
			tool.WithOrigin(newTestTool("get_forecast", "forecast"), tool.OriginMCP),
		},
	}
	p := New(nil, WithMCPToolboxes([]MCPToolbox{
		{ServerName: "weather", Description: "weather data", ToolSet: ts},
	}))
	ctx, _ := ctxWithInvocation()
	p.materializeAllMCP(ctx)
	p.mu.RLock()
	defer p.mu.RUnlock()
	require.Contains(t, p.toolsByName, "mcp__weather__get_forecast")
	require.Equal(t, tool.OriginMCP, tool.OriginOf(p.toolsByName["mcp__weather__get_forecast"]))
}
