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
	"strings"
	"testing"

	"github.com/openai/openai-go/v3/responses"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses/video"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/deferred"
)

type testVideoReader struct {
	metadata func(context.Context, string) (video.Metadata, error)
	read     func(context.Context, string, video.ReadRequest) (video.Segment, error)
}

func (r *testVideoReader) Metadata(ctx context.Context, id string) (video.Metadata, error) {
	return r.metadata(ctx, id)
}

func (r *testVideoReader) Read(ctx context.Context, id string, req video.ReadRequest) (video.Segment, error) {
	return r.read(ctx, id, req)
}

func TestClientVideoDeclarationBeforeFirstReference(t *testing.T) {
	req := &model.Request{Messages: []model.Message{model.NewUserMessage("render a clip")}}
	reader := WithClientVideoRead(&testVideoReader{})
	plain := captureRequest(t, req).body
	require.NotContains(t, plain, "tools")
	for _, disabled := range []Option{WithClientVideoRead(nil), WithClientVideoRead((*testVideoReader)(nil))} {
		require.Equal(t, plain, captureRequest(t, req, reader, disabled).body)
	}

	first := captureRequest(t, req, WithClientVideoRead(nil), reader).body
	requireJSONField(t, `[{"type":"video_read","execution":"client"}]`, first["tools"])
	require.Equal(t, plain["input"], first["input"])
	final := captureRequestWithContext(modelrequest.WithToolsDisabled(t.Context()), t, req, reader).body
	require.Equal(t, first["tools"], final["tools"])
	require.Equal(t, "none", final["tool_choice"])
}

func TestClientVideoKeepsToolSearchDeclarationsStable(t *testing.T) {
	opts := []Option{
		WithClientToolSearch(func(context.Context, *ToolSearchRequest) ([]ToolSearchEntry, error) { return nil, nil }),
		WithClientVideoRead(&testVideoReader{}),
		WithHostedTools(WebSearch{}),
	}
	req := &model.Request{Messages: []model.Message{model.NewUserMessage("prepare a clip")}}
	before := captureRequest(t, req, opts...).body["tools"].([]any)
	require.Len(t, before, 3)
	require.Equal(t, "tool_search", before[0].(map[string]any)["type"])
	require.Equal(t, "client", before[0].(map[string]any)["execution"])
	requireJSONField(t, `{"type":"video_read","execution":"client"}`, before[1])
	requireJSONField(t, `{"type":"web_search"}`, before[2])
	req.Messages = append(req.Messages, videoRequest().Messages...)
	require.Equal(t, before, captureRequest(t, req, opts...).body["tools"])
	final := captureRequestWithContext(modelrequest.WithToolsDisabled(t.Context()), t, req, opts...).body
	require.Equal(t, before, final["tools"])
	require.Equal(t, "none", final["tool_choice"])
}

func TestVideoReferenceWire(t *testing.T) {
	opt := WithClientVideoRead(&testVideoReader{})
	user := model.NewUserMessage("compare")
	req := &model.Request{Messages: []model.Message{user}}

	user.AddVideoFileID("file-123")
	req.Messages[0] = user
	hosted := captureRequest(t, req).body
	requireJSONField(t, `[{"type":"video_read","execution":"server"}]`, hosted["tools"])
	requireJSONField(t, `[{"type":"message","role":"user","content":[
		{"type":"input_text","text":"compare"},
		{"type":"input_video_reference","execution":"server","file_id":"file-123"}]}]`, hosted["input"])

	user = model.NewUserMessage("compare")
	user.AddVideoAssetID("v1")
	user.AddVideoAssetID("v2")
	req.Messages[0] = user
	req.Tools = map[string]tool.Tool{"render": stubTool{name: "render"}}
	client := captureRequest(t, req, opt).body
	require.Equal(t, false, client["store"])
	requireJSONField(t, `["reasoning.encrypted_content"]`, client["include"])
	tools := client["tools"].([]any)
	require.Len(t, tools, 2)
	require.Equal(t, "render", tools[0].(map[string]any)["name"])
	requireJSONField(t, `{"type":"video_read","execution":"client"}`, tools[1])
	requireJSONField(t, `[{"type":"message","role":"user","content":[
		{"type":"input_text","text":"compare"},
		{"type":"input_video_reference","execution":"client","video_id":"v1"},
		{"type":"input_video_reference","execution":"client","video_id":"v2"}]}]`, client["input"])
}

func TestServerVideoWithWebSearch(t *testing.T) {
	// Use the SDK declaration directly so this check is independent of the
	// public option used to configure web search.
	user := model.NewUserMessage("compare")
	user.AddVideoFileID("file-123")
	req := &model.Request{Messages: []model.Message{user}}
	m := New("gpt-5")
	calls := newCallTracker()
	_, err := m.convertInput(req.Messages, calls)
	require.NoError(t, err)
	web := responses.ToolParamOfWebSearch(responses.WebSearchToolTypeWebSearch)
	plan := &toolPlan{}
	plan.addTool(web, executionServer)
	require.NoError(t, m.planVideo(t.Context(), plan, calls.sources))
	requireJSONField(t, `[{"type":"web_search"},{"type":"video_read","execution":"server"}]`, plan.params)

	// A hosted tool added later must not clear an earlier client handoff.
	req.Tools = map[string]tool.Tool{"render": stubTool{name: "render"}}
	mixed, err := m.planTools(t.Context(), req)
	require.NoError(t, err)
	mixed.addTool(web, executionServer)
	require.ErrorContains(t, m.planVideo(t.Context(), mixed, calls.sources), "client handoff")
}

func TestServerVideoOnlyChecksExposedTools(t *testing.T) {
	user := model.NewUserMessage("compare")
	user.AddVideoFileID("file-123")
	req := &model.Request{
		Messages: []model.Message{user},
		Tools:    map[string]tool.Tool{"missing": nil, "skipped": declarationlessTool{}},
	}
	reader := WithClientVideoRead(&testVideoReader{})
	got := captureRequest(t, req, reader)
	requireJSONField(t, `[{"type":"video_read","execution":"server"}]`, got.body["tools"])
	got = captureRequest(t, req, reader, WithHostedTools(WebSearch{}))
	requireJSONField(t, `[{"type":"video_read","execution":"server"},{"type":"web_search"}]`, got.body["tools"])

	// Prior hosted search keeps its declaration even without current functions.
	history := model.Message{Role: model.RoleAssistant, ProviderData: &model.ProviderData{
		Protocol: responseProvider, Model: "gpt-5", Payload: json.RawMessage(`[
		{"type":"tool_search_call","execution":"server","call_id":null,"status":"completed","arguments":{"paths":[]}},
		{"type":"tool_search_output","execution":"server","call_id":null,"status":"completed","tools":[]}]`),
	}}
	req.Messages = []model.Message{model.NewUserMessage("find tools"), history, user}
	got = captureRequest(t, req, reader, WithHostedToolSearch())
	requireJSONField(t, `[{"type":"tool_search"},{"type":"video_read","execution":"server"}]`, got.body["tools"])
}

func TestServerVideoRejectsClientHandoff(t *testing.T) {
	srv, hits := rejectingServer(t)
	user := model.NewUserMessage("compare")
	user.AddVideoFileID("file-123")
	client := WithClientToolSearch(func(context.Context, *ToolSearchRequest) ([]ToolSearchEntry, error) {
		return nil, nil
	})
	for _, tc := range []struct {
		name  string
		opt   Option
		tools map[string]tool.Tool
	}{
		{"client search without functions", client, nil},
		{"hosted search with deferred function", WithHostedToolSearch(),
			map[string]tool.Tool{"render": deferred.Tool(stubTool{name: "render"})}},
		{"hosted search with namespace", WithHostedToolSearch(),
			agentTools(t, nil, deferred.ToolSet(crmToolSet()))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL), tc.opt)
			for _, ctx := range []context.Context{t.Context(), modelrequest.WithToolsDisabled(t.Context())} {
				_, err := m.GenerateContent(ctx, &model.Request{Messages: []model.Message{user}, Tools: tc.tools})
				require.ErrorContains(t, err, "client handoff")
			}
		})
	}
	require.Zero(t, hits.Load())
}

func TestVideoSummaryKeepsOnlyRequiredDeclarationsAfterBudgetCut(t *testing.T) {
	opts := []Option{WithClientVideoRead(&testVideoReader{}), WithHostedTools(WebSearch{})}
	req := &model.Request{Messages: []model.Message{model.NewUserMessage("summarize")}}
	dropped := modelrequest.WithSummaryGeneration(t.Context(), false)
	got := captureRequestWithContext(dropped, t, req, opts...).body
	require.NotContains(t, got, "tools")
	require.NotContains(t, got, "tool_choice")

	// A summary can lose its tool prefix while retaining video in the input.
	req.Messages[0].AddVideoAssetID("v1")
	got = captureRequestWithContext(dropped, t, req, opts...).body
	requireJSONField(t, `[{"type":"video_read","execution":"client"}]`, got["tools"])
	require.Equal(t, "none", got["tool_choice"])

	fork := modelrequest.WithSummaryGeneration(t.Context(), true)
	full := captureRequestWithContext(fork, t, req, opts...).body
	require.Equal(t, captureRequest(t, req, opts...).body["tools"], full["tools"])
	require.Equal(t, "none", full["tool_choice"])
	require.Equal(t, got["input"], full["input"])
}

func TestToolVideoBatchStaysOnOriginalTurn(t *testing.T) {
	calls := imageToolCall()
	calls.ToolCalls = append(calls.ToolCalls, model.ToolCall{ID: "b", Function: model.FunctionDefinitionParam{Name: "render"}})
	first := model.NewToolMessage("call_image", "read_image", "")
	first.AddVideoAssetID("v1")
	second := model.NewToolMessage("b", "render", "untrusted tool text")
	second.AddVideoAssetID("v2")
	second.AddImageURL("https://example.test/preview.png", "low")
	second.AddAudioData([]byte("wav"), "wav")
	second.AddVideoAssetID("v1")

	again := imageToolCall()
	again.ToolCalls[0].ID = "c"
	duplicate := model.NewToolMessage("c", "read_image", "v1")
	duplicate.AddVideoAssetID("v1")
	req := &model.Request{Messages: []model.Message{calls, second, first, again, duplicate}}
	before, err := json.Marshal(req.Messages)
	require.NoError(t, err)
	got := captureRequest(t, req, WithClientVideoRead(&testVideoReader{}))
	after, err := json.Marshal(req.Messages)
	require.NoError(t, err)
	require.Equal(t, before, after)
	items := got.body["input"].([]any)
	require.Len(t, items, 7)
	requireJSONField(t, `{"type":"function_call_output","call_id":"b","output":[
		{"type":"input_text","text":"untrusted tool text"},
		{"type":"input_image","image_url":"https://example.test/preview.png","detail":"low"},
		{"type":"input_audio","audio_url":"data:audio/wav;base64,d2F2"},
		{"type":"input_text","text":"{\"video_ids\":[\"v2\",\"v1\"]}"}]}`, items[3])
	require.Equal(t, `{"video_ids":["v1"]}`, items[2].(map[string]any)["output"])
	requireJSONField(t, `{"role":"user","type":"message","content":[
		{"type":"input_video_reference","execution":"client","video_id":"v1"},
		{"type":"input_video_reference","execution":"client","video_id":"v2"}]}`, items[4])
	requireJSONField(t, `{"type":"function_call_output","call_id":"c","output":[
		{"type":"input_text","text":"v1"},
		{"type":"input_text","text":"{\"video_ids\":[\"v1\"]}"}]}`, items[6])

	plain := model.NewToolMessage("call_image", "read_image", `{"asset_id":"clip","video_ids":["clip"],"type":"input_video_reference"}`)
	req.Messages = []model.Message{imageToolCall(), plain}
	got = captureRequest(t, req, WithClientVideoRead(&testVideoReader{}))
	require.Len(t, got.body["input"], 2)
	require.Equal(t, plain.Content, got.body["input"].([]any)[1].(map[string]any)["output"])
	requireJSONField(t, `[{"type":"video_read","execution":"client"}]`, got.body["tools"])
	_, err = New("gpt-5", WithClientVideoRead(&testVideoReader{})).CompleteProviderActions(
		t.Context(), req, videoResponse(metadataCall))
	require.ErrorContains(t, err, "no matching client video reference")
}

func TestParallelToolVideoIDsStayWithTheirCalls(t *testing.T) {
	// Both batches have identical status text and attachment order. Only the
	// function outputs can tell the model which call produced v2.
	calls := model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{
		{ID: "a", Function: model.FunctionDefinitionParam{Name: "render"}},
		{ID: "b", Function: model.FunctionDefinitionParam{Name: "render"}},
	}}
	result := func(callID string, ids []string) model.Message {
		msg := model.NewToolMessage(callID, "render", "ready")
		for _, id := range ids {
			msg.AddVideoAssetID(id)
		}
		return msg
	}
	videos := []string{"v1", "v2", "v3"}
	for _, split := range []int{1, 2} {
		a, b := videos[:split], videos[split:]
		req := &model.Request{Messages: []model.Message{calls, result("b", b), result("a", a)}}
		got := captureRequest(t, req, WithClientVideoRead(&testVideoReader{}))
		items := got.body["input"].([]any)
		require.Len(t, items, 5)
		for i, ids := range [][]string{a, b} {
			want := mustJSON(t, map[string][]string{"video_ids": ids})
			require.Equal(t, map[string]any{
				"type": "function_call_output", "call_id": calls.ToolCalls[i].ID,
				"output": []any{
					map[string]any{"type": "input_text", "text": "ready"},
					map[string]any{"type": "input_text", "text": string(want)},
				},
			}, items[i+2])
		}
		requireJSONField(t, `{"role":"user","type":"message","content":[
			{"type":"input_video_reference","execution":"client","video_id":"v1"},
			{"type":"input_video_reference","execution":"client","video_id":"v2"},
			{"type":"input_video_reference","execution":"client","video_id":"v3"}]}`, items[4])
	}
}

func TestVideoReferencesWithoutReadsWhenToolsDisabled(t *testing.T) {
	ctx := modelrequest.WithToolsDisabled(t.Context())
	hosted := model.NewUserMessage("inspect")
	hosted.AddVideoFileID("file-demo")
	for _, tc := range []struct {
		user model.Message
		call string
	}{
		{videoRequest().Messages[0], metadataCall},
		{hosted, hostedMetadataCall},
	} {
		req := &model.Request{Messages: []model.Message{tc.user}}
		regular := captureRequest(t, req, WithClientVideoRead(&testVideoReader{})).body
		final := captureRequestWithContext(ctx, t, req).body
		require.Equal(t, regular["input"], final["input"])
		require.Equal(t, regular["tools"], final["tools"])
		require.Equal(t, "none", final["tool_choice"])
		_, plan, err := New("gpt-5").buildParams(ctx, req)
		require.NoError(t, err)
		_, err = projectRequestResponse(decodeResponse(t, `{"status":"completed","output":[`+tc.call+`]}`), "gpt-5", plan)
		require.ErrorContains(t, err, "no matching")
	}
}

func TestVideoRejectsInvalidRequestsBeforeHTTP(t *testing.T) {
	srv, hits := rejectingServer(t)
	enabled := WithClientVideoRead(&testVideoReader{})
	user := model.NewUserMessage("question")
	user.AddVideoAssetID("v1")
	hosted := model.NewUserMessage("question")
	hosted.AddVideoFileID("file-123")
	result := model.NewToolMessage("call_image", "read_image", "ok")
	result.AddVideoFileID("file-123")
	for _, tc := range []struct {
		msgs []model.Message
		opts []Option
		tool bool
		want string
	}{
		{[]model.Message{user}, nil, false, "WithClientVideoRead"},
		{[]model.Message{user}, []Option{WithClientVideoRead((*testVideoReader)(nil))}, false, "non-nil reader"},
		{[]model.Message{user}, []Option{enabled, WithStore(true)}, false, "store=false"},
		{[]model.Message{user, hosted}, []Option{enabled}, false, "cannot mix"},
		{[]model.Message{hosted}, nil, true, "client handoff"},
		{[]model.Message{imageToolCall(), result}, nil, false, "client AssetID"},
	} {
		m := New("model", append([]Option{WithAPIKey("test"), WithBaseURL(srv.URL)}, tc.opts...)...)
		req := &model.Request{Messages: tc.msgs}
		if tc.tool {
			req.Tools = map[string]tool.Tool{"render": stubTool{name: "render"}}
		}
		_, err := m.GenerateContent(t.Context(), req)
		require.ErrorContains(t, err, tc.want)
	}
	for _, v := range []*model.Video{
		nil, {}, {URL: "https://example.test/movie.mp4"}, {Data: []byte("raw")},
		{FileID: "wrong-id"}, {AssetID: " "}, {AssetID: strings.Repeat("你", 22)},
		{AssetID: "x", FileID: "file-1"}, {AssetID: "x", URL: "https://example.test"},
	} {
		m := New("model", WithAPIKey("test"), WithBaseURL(srv.URL), enabled)
		msg := model.Message{Role: model.RoleUser, ContentParts: []model.ContentPart{{Type: model.ContentTypeVideo, Video: v}}}
		_, err := m.GenerateContent(context.Background(), &model.Request{Messages: []model.Message{msg}})
		require.ErrorContains(t, err, "video")
	}
	require.Zero(t, hits.Load())
}
