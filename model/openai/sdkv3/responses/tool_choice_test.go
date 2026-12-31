//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package responses

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/openai/openai-go/v3/option"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/internal/jsonmap"
	"trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func TestAllowedToolsChangesOnlyTheChoice(t *testing.T) {
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("hi")},
		Tools: map[string]tool.Tool{
			"lookup": stubTool{name: "lookup"},
			"list":   stubTool{name: "list"},
		},
	}
	base := captureRequest(t, req).body
	require.Len(t, base["tools"], 2)
	defaults := map[string]any{"tool_choice": map[string]any{
		"type": "allowed_tools", "mode": "auto",
		"tools": []map[string]any{{"type": "function", "name": "lookup"}},
	}}
	// Failover and hedge clone extra fields through JSON, producing []any.
	override := jsonmap.Clone(map[string]any{"tool_choice": map[string]any{
		"type": "allowed_tools", "mode": "required",
		"tools": []map[string]any{{"type": "function", "name": "list"}},
	}})
	beforeDefaults, beforeOverride := mustJSON(t, defaults), mustJSON(t, override)
	for _, stream := range []bool{false, true} {
		req.Stream = stream
		for _, tc := range []struct {
			fields map[string]any
			want   string
		}{
			{nil, `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"lookup"}]}`},
			{override, `{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"list"}]}`},
			{map[string]any{"tool_choice": "none"}, `"none"`},
			{map[string]any{"tool_choice": map[string]any{"name": "list"}}, `{"type":"function","name":"list"}`},
		} {
			req.ExtraFields = tc.fields
			got := captureRequest(t, req, WithExtraFields(defaults)).body
			require.Equal(t, stream, got["stream"] == true)
			require.Equal(t, base["tools"], got["tools"])
			requireJSONField(t, tc.want, got["tool_choice"])
		}
	}
	require.Equal(t, beforeDefaults, mustJSON(t, defaults))
	require.Equal(t, beforeOverride, mustJSON(t, override))
}

func TestAllowedToolsPreservesReferencesWithoutDeclaringTools(t *testing.T) {
	refs := []map[string]any{
		{"type": "function", "name": "lookup"},
		{"type": "web_search"},
		{"type": "mcp", "server_label": "docs", "name": "search"},
		{"type": "extension", "config": map[string]any{"sources": []string{"a", "b"}}},
	}
	choice := map[string]any{"type": "allowed_tools", "mode": "auto", "tools": refs}
	want := mustJSON(t, choice)
	got := captureRequest(t, &model.Request{
		Messages:    []model.Message{model.NewUserMessage("hi")},
		ExtraFields: map[string]any{"tool_choice": choice},
	})
	requireJSONField(t, string(want), got.body["tool_choice"])
	require.NotContains(t, got.body, "tools")
}

func TestToolChoicePathPrecedence(t *testing.T) {
	paths := map[string]any{
		"tool_choice.type":  "allowed_tools",
		"tool_choice.mode":  "auto",
		"tool_choice.tools": []map[string]any{{"type": "function", "name": "lookup"}},
		"metadata.source":   "caller",
	}
	const allowed = `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"lookup"}]}`
	function := map[string]any{"tool_choice": map[string]any{"type": "function", "name": "list"}}
	replacement := map[string]any{"tool_choice": map[string]any{
		"type": "allowed_tools", "mode": "required",
		"tools": []map[string]any{{"type": "function", "name": "list"}},
	}}
	functionPaths := map[string]any{"tool_choice.type": "function", "tool_choice.name": "list"}
	for _, tc := range []struct {
		name             string
		defaults, fields map[string]any
		want             string
	}{
		{"paths only", nil, paths, allowed},
		{"disable model paths", paths, map[string]any{"tool_choice": "none"}, `"none"`},
		{"replace model paths", paths, function, `{"type":"function","name":"list"}`},
		{"replace same type paths", paths, replacement,
			`{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"list"}]}`},
		{"switch from function to allowed tools", function, paths, allowed},
		{"switch from string to paths", map[string]any{"tool_choice": "none"}, paths, allowed},
		{"switch from implicit function", map[string]any{"tool_choice": map[string]any{"name": "list"}}, paths, allowed},
		{"switch between dotted types", paths, functionPaths, `{"type":"function","name":"list"}`},
		{"patch same type", paths, map[string]any{"tool_choice.type": "allowed_tools", "tool_choice.mode": "required"},
			`{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"lookup"}]}`},
		{"patch model object", function, map[string]any{"tool_choice.name": "lookup", "metadata.source": "caller"},
			`{"type":"function","name":"lookup"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := captureRequest(t, &model.Request{
				Messages: []model.Message{model.NewUserMessage("hi")}, ExtraFields: tc.fields,
			}, WithExtraFields(tc.defaults))
			requireJSONField(t, tc.want, got.body["tool_choice"])
			requireJSONField(t, `{"source":"caller"}`, got.body["metadata"])
		})
	}
}

func TestInvalidAllowedToolsRejectedBeforeHTTP(t *testing.T) {
	srv, calls := rejectingServer(t)
	choice := func(mode, refs any) map[string]any {
		return map[string]any{"tool_choice": map[string]any{"type": "allowed_tools", "mode": mode, "tools": refs}}
	}
	valid := []map[string]any{{"type": "function", "name": "lookup"}}
	for _, tc := range []struct {
		name   string
		fields map[string]any
		want   string
	}{
		{"missing mode", map[string]any{"tool_choice": map[string]any{"type": "allowed_tools", "tools": valid}}, "tool_choice.mode"},
		{"unsupported mode", choice("none", valid), "tool_choice.mode"},
		{"non-string mode", choice(true, valid), "tool_choice.mode"},
		{"missing tools", map[string]any{"tool_choice": map[string]any{"type": "allowed_tools", "mode": "auto"}}, "tool_choice.tools"},
		{"empty tools", choice("auto", []any{}), "tool_choice.tools"},
		{"invalid list", choice("auto", "lookup"), "tool_choice.tools"},
		{"invalid entry", choice("auto", []any{valid[0], "lookup"}), "tool_choice.tools[1] must be an object"},
		{"null entry", choice("auto", []map[string]any{nil}), "tool_choice.tools[0] must be an object"},
		{"blank type", choice("auto", []map[string]any{{"type": " "}}), "tool_choice.tools[0].type"},
		{"missing function name", choice("required", []any{map[string]any{"type": "function"}}), "tool_choice.tools[0].name"},
		{"blank function name", choice("auto", []map[string]any{{"type": "function", "name": " "}}), "tool_choice.tools[0].name"},
		{"mixed paths", map[string]any{"tool_choice": "none", "tool_choice.mode": "required"}, "tool_choice"},
		{"mixed object and paths", map[string]any{
			"tool_choice":      map[string]any{"type": "allowed_tools", "mode": "auto", "tools": valid},
			"tool_choice.mode": "required",
		}, "cannot combine tool_choice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, asDefault := range []bool{true, false} {
				req := &model.Request{Messages: []model.Message{model.NewUserMessage("hi")}}
				opts := []Option{WithAPIKey("test"), WithBaseURL(srv.URL)}
				if asDefault {
					opts = append(opts, WithExtraFields(tc.fields))
				} else {
					req.ExtraFields = tc.fields
				}
				ch, err := New("gpt-5", opts...).GenerateContent(context.Background(), req)
				require.ErrorContains(t, err, tc.want)
				require.Nil(t, ch)
			}
		})
	}
	require.Zero(t, calls.Load())
}

func TestSummaryToolChoiceOverridesExtraFieldsAndSDKOptions(t *testing.T) {
	ctx := modelrequest.WithSummaryGeneration(context.Background(), true)
	req := &model.Request{
		Messages:    []model.Message{model.NewUserMessage("Summarize")},
		Tools:       map[string]tool.Tool{"lookup": stubTool{name: "lookup"}},
		ExtraFields: map[string]any{"tool_choice.type": "function", "tool_choice.name": "lookup"},
	}
	sdk := WithOpenAIOptions(option.WithJSONSet("tool_choice", "required"))
	got := captureRequestWithContext(ctx, t, req, sdk)
	require.Len(t, got.body["tools"], 1)
	require.Equal(t, "none", got.body["tool_choice"])
	require.Equal(t, "lookup", req.ExtraFields["tool_choice.name"])

	// A parent can have no tool definitions of its own.
	req.Tools = nil
	got = captureRequestWithContext(ctx, t, req, sdk)
	require.NotContains(t, got.body, "tools")
	require.NotContains(t, got.body, "tool_choice")

	// A standalone retry must suppress even SDK-supplied declarations.
	ctx = modelrequest.WithSummaryGeneration(context.Background(), false)
	got = captureRequestWithContext(ctx, t, req, sdk, WithHostedTools(WebSearch{}),
		WithOpenAIOptions(option.WithJSONSet("tools", []map[string]any{{"type": "web_search"}})))
	require.NotContains(t, got.body, "tools")
	require.NotContains(t, got.body, "tool_choice")
}

func TestNoDeclaredToolsOmitsToolFields(t *testing.T) {
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("hi")},
		Tools:    map[string]tool.Tool{"missing": nil, "empty": toolWithoutDeclaration{}},
	}
	for _, ctx := range []context.Context{t.Context(), modelrequest.WithToolsDisabled(t.Context())} {
		got := captureRequestWithContext(ctx, t, req).body
		require.NotContains(t, got, "tools")
		require.NotContains(t, got, "tool_choice")
	}
}

func TestToolChoiceWithReplayedDeclarations(t *testing.T) {
	const tool = `{"type":"function","name":"lookup","parameters":{"type":"object"}}`
	for _, tc := range []struct {
		name, item string
		declares   bool
	}{
		{"loaded tools", `{"type":"tool_search_output","execution":"server","tools":[` + tool + `]}`, true},
		{"empty search", `{"type":"tool_search_output","execution":"server","tools":[]}`, false},
		{"empty additions", `{"type":"additional_tools","role":"developer","tools":[]}`, false},
		{"add tools", `{"type":"configuration_update","tools":{"add":[` + tool + `]}}`, true},
		{"replace tools", `{"type":"configuration_update","tools":{"replace":[` + tool + `]}}`, true},
		{"unrelated update", `{"type":"configuration_update","reasoning":{"effort":"low"}}`, false},
		{"remove only", `{"type":"configuration_update","tools":{"remove":[{"type":"function","name":"lookup"}]}}`, false},
		{"opaque tools", `{"type":"vendor_record","tools":[` + tool + `]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := model.NewAssistantMessage("")
			msg.ProviderData = &model.ProviderData{Protocol: responseProvider, Model: "gpt-5",
				Payload: json.RawMessage("[" + tc.item + "]")}
			req := &model.Request{Messages: []model.Message{msg, model.NewUserMessage("finish")}}
			sdk := WithOpenAIOptions(option.WithJSONSet("tool_choice", "required"),
				option.WithJSONSet("tools", []map[string]any{{"type": "web_search"}}))
			ctx := modelrequest.WithToolsDisabled(context.Background())
			got := captureRequestWithContext(ctx, t, req, sdk)
			require.NotContains(t, got.body, "tools")
			if tc.declares {
				require.Equal(t, "none", got.body["tool_choice"])
			} else {
				require.NotContains(t, got.body, "tool_choice")
			}
			ordinary := captureRequest(t, req, sdk)
			require.Equal(t, "required", ordinary.body["tool_choice"])
			require.Equal(t, ordinary.body["input"], got.body["input"])
		})
	}
}

func TestFinalizationPreservesOnlyPlannedToolsAndOverridesChoice(t *testing.T) {
	ctx := modelrequest.WithToolsDisabled(context.Background())
	req := &model.Request{
		Messages:    []model.Message{model.NewUserMessage("hi")},
		Tools:       map[string]tool.Tool{"lookup": stubTool{name: "lookup"}},
		ExtraFields: map[string]any{"tool_choice.mode": "required", "metadata.source": "caller"},
	}
	defaults := map[string]any{
		"tool_choice": map[string]any{
			"type": "allowed_tools", "mode": "required",
			"tools": []map[string]any{{"type": "function", "name": "lookup"}},
		},
		"parallel_tool_calls": true,
	}
	normal := captureRequest(t, req, WithExtraFields(defaults)).body
	require.Len(t, normal["tools"], 1)
	for _, stream := range []bool{false, true} {
		req.Stream = stream
		got := captureRequestWithContext(ctx, t, req, WithExtraFields(defaults),
			WithOpenAIOptions(option.WithJSONSet("tool_choice", "required"),
				option.WithJSONSet("parallel_tool_calls", true),
				option.WithJSONSet("tools", []map[string]any{{"type": "web_search"}})))
		require.Equal(t, normal["tools"], got.body["tools"])
		require.Equal(t, "none", got.body["tool_choice"])
		require.NotContains(t, got.body, "parallel_tool_calls")
		requireJSONField(t, `{"source":"caller"}`, got.body["metadata"])
	}
	require.Len(t, req.Tools, 1)
	require.Equal(t, "required", req.ExtraFields["tool_choice.mode"])
}
