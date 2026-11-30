//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/mcp"
)

func TestSTDIOConnectionConfigEnv(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	envName := fmt.Sprintf("TRPC_AGENT_MCP_TEST_ENV_%d", time.Now().UnixNano())
	envValue := "forwarded-to-child"
	t.Setenv(envName, "inherited-parent-value")
	toolSet := mcp.NewMCPToolSet(mcp.ConnectionConfig{
		Transport: "stdio",
		Command:   "go",
		Args:      []string{"run", "./env_server/main.go", envName},
		Env:       map[string]string{envName: envValue},
		Timeout:   10 * time.Second,
	})
	t.Cleanup(func() {
		require.NoError(t, toolSet.Close())
	})

	require.NoError(t, toolSet.Init(ctx))
	tools := toolSet.Tools(ctx)
	var environmentTool tool.CallableTool
	for _, candidate := range tools {
		if candidate.Declaration().Name != "environment" {
			continue
		}
		var ok bool
		environmentTool, ok = candidate.(tool.CallableTool)
		require.True(t, ok)
		break
	}
	require.NotNil(t, environmentTool)

	result, err := environmentTool.Call(ctx, []byte("{}"))
	require.NoError(t, err)
	payload, err := json.Marshal(result)
	require.NoError(t, err)
	assert.Contains(t, string(payload), envValue)
}
