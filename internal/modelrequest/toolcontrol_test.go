//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package modelrequest

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestToolsDisabled(t *testing.T) {
	require.False(t, ToolsDisabled(context.Background()))
	require.True(t, ToolsDisabled(WithToolsDisabled(context.Background())))
}

func TestSummaryGenerationDoesNotDisableToolsForOtherAdapters(t *testing.T) {
	ctx := context.Background()
	_, ok := SummaryToolsFromContext(nil)
	require.False(t, ok)
	_, ok = SummaryToolsFromContext(ctx)
	require.False(t, ok)
	for _, preserve := range []bool{false, true} {
		summary := WithSummaryGeneration(ctx, preserve)
		got, ok := SummaryToolsFromContext(summary)
		require.True(t, ok)
		require.Equal(t, preserve, got)
		require.False(t, ToolsDisabled(summary))
		require.True(t, ToolsDisabled(WithSummaryGeneration(WithToolsDisabled(ctx), preserve)))
	}
}

func TestDeleteToolControlFields(t *testing.T) {
	fields := map[string]any{
		"tool_choice":         "required",
		"parallel_tool_calls": true,
		"tools":               []any{},
		"function_call":       "auto",
		"functions":           []any{},
		"custom_tool":         map[string]any{},
		"FunctionCall":        "auto",
		"Functions":           []any{},
		"CustomTool":          map[string]any{},
		"keep":                "value",
	}

	DeleteToolControlFields(fields)

	require.Equal(t, map[string]any{"keep": "value"}, fields)
	require.True(t, IsToolControlField("ToolChoice"))
	require.False(t, IsToolControlField("keep"))

	unfiltered := map[string]any{"tool_choice": "required", "keep": "value"}
	require.Equal(t, unfiltered, FilterToolControlFields(unfiltered, false))
	require.Equal(
		t,
		map[string]any{"keep": "value"},
		FilterToolControlFields(unfiltered, true),
	)
}

func TestFilterToolControlObject(t *testing.T) {
	filtered, ok := FilterToolControlObject(json.RawMessage(`{
		"model": "test-model",
		"tools": [],
		"tool_choice": "required",
		"custom": "value"
	}`))

	require.True(t, ok)
	data, err := json.Marshal(filtered)
	require.NoError(t, err)
	var captured map[string]any
	require.NoError(t, json.Unmarshal(data, &captured))
	require.Equal(t, map[string]any{
		"model":  "test-model",
		"custom": "value",
	}, captured)

	_, ok = FilterToolControlObject("not-an-object")
	require.False(t, ok)
	_, ok = FilterToolControlObject(nil)
	require.False(t, ok)
}
