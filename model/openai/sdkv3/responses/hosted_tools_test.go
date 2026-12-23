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

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/deferred"
)

func TestWebSearchDeclaration(t *testing.T) {
	req := &model.Request{Messages: []model.Message{model.NewUserMessage("go releases")}}
	enabled := WithHostedTools(WebSearch{})
	got := captureRequest(t, req, enabled)
	requireJSONField(t, `[{"type":"web_search"}]`, got.body["tools"])
	require.NotContains(t, got.body, "tool_choice")
	require.NotContains(t, captureRequest(t, req, enabled, WithHostedTools()).body, "tools")

	got = captureRequest(t, req, WithHostedTools(WebSearch{SearchContextSize: "provider-specific"}))
	requireJSONField(t, `[{"type":"web_search","search_context_size":"provider-specific"}]`, got.body["tools"])

	live := false
	filters := &WebSearchFilters{AllowedDomains: []string{"go.dev"}, BlockedDomains: []string{"example.org"}}
	location := &WebSearchUserLocation{City: "London", Country: "GB", Region: "England", Timezone: "Europe/London"}
	nested := map[string]any{"number": int64(9007199254740993)}
	web := &WebSearch{
		Filters: filters, SearchContextSize: "high", UserLocation: location,
		ExternalWebAccess: &live, ExtraFields: map[string]any{"future": nested},
	}
	configured := WithHostedTools(web)
	live = true
	filters.AllowedDomains[0], filters.BlockedDomains[0] = "other", "other"
	location.City = "other"
	web.SearchContextSize = "low"
	nested["number"] = 0
	m := New("gpt-5.4", enabled, configured)
	params, _, err := m.buildParams(context.Background(), req)
	require.NoError(t, err)
	data, err := json.Marshal(params.Tools)
	require.NoError(t, err)
	require.Contains(t, string(data), "9007199254740993")
	require.JSONEq(t, `[{"type":"web_search","external_web_access":false,"search_context_size":"high",
		"filters":{"allowed_domains":["go.dev"],"blocked_domains":["example.org"]},
		"user_location":{"type":"approximate","country":"GB","region":"England","city":"London","timezone":"Europe/London"},
		"future":{"number":9007199254740993}}]`, string(data))

	got = captureRequest(t, req, WithHostedTools(WebSearch{
		ExternalWebAccess: &live, UserLocation: &WebSearchUserLocation{},
		Filters: &WebSearchFilters{BlockedDomains: []string{"example.org"}},
	}))
	requireJSONField(t, `[{"type":"web_search","external_web_access":true,"user_location":{"type":"approximate"},
		"filters":{"blocked_domains":["example.org"]}}]`, got.body["tools"])
}

func TestInvalidHostedToolsFailBeforeHTTP(t *testing.T) {
	srv, calls := rejectingServer(t)
	for _, tc := range []struct {
		tool HostedTool
		want string
	}{
		{nil, "hosted tool 0 is nil"},
		{(*WebSearch)(nil), "hosted tool 0 is nil"},
		{WebSearch{ExtraFields: map[string]any{"type": "function"}}, "reserved web_search field"},
		{WebSearch{ExtraFields: map[string]any{"filters": nil}}, "reserved web_search field"},
		{WebSearch{ExtraFields: map[string]any{"broken": func() {}}}, "encode web_search field"},
	} {
		m := New("gpt-5.4", WithAPIKey("test"), WithBaseURL(srv.URL), WithHostedTools(tc.tool))
		ch, err := m.GenerateContent(context.Background(), &model.Request{})
		require.ErrorContains(t, err, tc.want)
		require.Nil(t, ch)
	}
	require.Zero(t, calls.Load())
}

func TestWebSearchWithLocalToolsAndToolChoice(t *testing.T) {
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("release notes")},
		Tools:    map[string]tool.Tool{"lookup": deferred.Tool(searchTestTool{name: "lookup"})},
	}
	web := WithHostedTools(WebSearch{})
	force := WithExtraFields(map[string]any{"tool_choice": map[string]any{"type": "web_search"}})
	client := WithClientToolSearch(func(context.Context, *ToolSearchRequest) ([]ToolSearchEntry, error) {
		return nil, nil
	})
	for _, opt := range []Option{client, WithHostedToolSearch()} {
		plain := captureRequest(t, req, opt)
		got := captureRequest(t, req, opt, web, force)
		require.Equal(t, append(plain.body["tools"].([]any), map[string]any{"type": "web_search"}), got.body["tools"])
		requireJSONField(t, `{"type":"web_search"}`, got.body["tool_choice"])
	}

	req.ExtraFields = map[string]any{"tool_choice": "none"}
	got := captureRequest(t, req, web, force)
	require.Equal(t, "none", got.body["tool_choice"])
	req.ExtraFields = map[string]any{"tool_choice": map[string]any{"type": "web_search"}}
	got = captureRequest(t, req, web)
	requireJSONField(t, `{"type":"web_search"}`, got.body["tool_choice"])

	m := New("gpt-5.4", web, force)
	params, _, err := m.buildParams(modelrequest.WithToolsDisabled(context.Background()), req)
	require.NoError(t, err)
	body, err := json.Marshal(params)
	require.NoError(t, err)
	require.NotContains(t, string(body), `"tools"`)
	require.NotContains(t, string(body), `"tool_choice"`)
}

func TestWebSearchStreamUsesDoneItems(t *testing.T) {
	const search = `{"type":"web_search_call","id":"ws","status":"completed","action":{"type":"search","query":"Go","sources":[{"type":"url","url":"https://go.dev"}]}}`
	const answer = `{"type":"message","id":"msg","status":"completed","role":"assistant","content":[{"type":"output_text","text":"answer"}]}`
	const progress = `{"type":"response.web_search_call.searching","output_index":0,"item_id":"ws"}`
	const done = `{"type":"response.output_item.done","output_index":0,"item":` + search + `}`
	const message = `{"type":"response.output_item.done","output_index":1,"item":` + answer + `}`
	const answerOnly = `{"type":"response.completed","response":{"id":"resp","status":"completed","output":[` + answer + `]}}`
	checkOutput := func(want string, events ...string) {
		t.Helper()
		got := collectStream(t, events...)
		require.Len(t, got, 1)
		require.Nil(t, got[0].Error)
		require.True(t, got[0].Done)
		msg := got[0].Choices[0].Message
		require.Equal(t, "answer", msg.Content)
		require.Empty(t, msg.ToolCalls)
		require.NotNil(t, msg.ProviderData)
		require.JSONEq(t, want, string(msg.ProviderData.Payload))
	}

	checkOutput("["+search+","+answer+"]", progress, done, message, emptyCompletedEvent)
	checkOutput("["+search+","+answer+"]", progress, done, message, answerOnly)
	checkOutput("["+answer+"]", progress, message, emptyCompletedEvent)
	requireTerminalError(t, collectStream(t, progress, done, message,
		`{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"failed"}}}`))
}
