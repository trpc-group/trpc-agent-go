//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package processor

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/errorcontent"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/internal/videoref"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestSelectedSummaryVideoScope(t *testing.T) {
	stored := func(id string) *session.Summary {
		return &session.Summary{Summary: id, VideoRefs: []session.VideoReference{{AssetID: id}}}
	}
	sess := &session.Session{ID: "s", Summaries: map[string]*session.Summary{
		"": stored("all"), "app/a": stored("a"), "app/b": stored("b"),
		"app-other": stored("other"), "app/c": {VideoRefs: []session.VideoReference{{AssetID: "empty"}}},
	}}
	inv := agent.NewInvocation(agent.WithInvocationSession(sess), agent.WithInvocationEventFilterKey("app"))
	inv.Model = &interruptedRoundModel{}
	p := NewContentRequestProcessor(WithAddSessionSummary(true), WithBranchFilterMode(BranchFilterModePrefix))
	require.Equal(t, []session.VideoReference{{AssetID: "a"}, {AssetID: "b"}}, p.sessionSummaryForRequest(inv, false).videoRefs)
	require.Empty(t, p.sessionSummaryForRequest(inv, true).videoRefs)
	p.BranchFilterMode = BranchFilterModeAll
	require.Equal(t, stored("all").VideoRefs, p.sessionSummaryForRequest(inv, false).videoRefs)
	p.BranchFilterMode = BranchFilterModeExact
	require.Empty(t, p.sessionSummaryForRequest(inv, false).videoRefs)
	sess.Summaries["app"] = stored("exact")
	p.BranchFilterMode = BranchFilterModePrefix
	selected := p.sessionSummaryForRequest(inv, false)
	require.Equal(t, stored("exact").VideoRefs, selected.videoRefs)
	selected.videoRefs[0].AssetID = "mutated"
	require.Equal(t, "exact", sess.Summaries["app"].VideoRefs[0].AssetID)
	prefix := p.ProviderActionResumeHistory(inv, nil)
	require.Len(t, prefix, 1)
	require.Equal(t, "exact", prefix[0].ContentParts[0].Video.AssetID)
	inv.Model = &mockModel{}
	require.Empty(t, p.ProviderActionResumeHistory(inv, nil))
	p.TimelineFilterMode = TimelineFilterCurrentInvocation
	require.Empty(t, p.sessionSummaryForRequest(inv, false).videoRefs)
	p.TimelineFilterMode = TimelineFilterAll
	p.AddSessionSummary = false
	require.Empty(t, p.sessionSummaryForRequest(inv, false).videoRefs)
}

func TestVideoPrefixPreservesUserAttachmentsAndPrecedesToolResults(t *testing.T) {
	held := model.NewUserMessage("use this")
	held.AddVideoAssetID("held")
	held.AddVideoAssetID("held")
	tool := model.NewToolMessage("render", "render", "ready")
	tool.AddVideoAssetID("tool")
	reattached := model.NewUserMessage("inspect again")
	reattached.AddVideoAssetID("again")
	req := &model.Request{Messages: []model.Message{held}}
	h := projectedHistory{messages: []model.Message{tool, reattached}}
	refs := []session.VideoReference{
		{AssetID: "held"}, {AssetID: "again"}, {AssetID: "tool"},
		{AssetID: "v"}, {AssetID: "v"}, {FileID: "bad"},
	}
	got := h.withVideoHistory(req, refs, nil)
	require.Equal(t, h.messages, got.messages)
	require.Len(t, got.videoPrefix, 1)
	require.Equal(t, model.RoleUser, got.videoPrefix[0].Role)
	require.Len(t, got.videoPrefix[0].ContentParts, 2)
	require.Equal(t, "tool", got.videoPrefix[0].ContentParts[0].Video.AssetID)
	require.Equal(t, "v", got.videoPrefix[0].ContentParts[1].Video.AssetID)
	require.Len(t, req.Messages[0].ContentParts, 2)
	require.Empty(t, h.withVideoHistory(req, refs[:2], nil).videoPrefix)
}

func TestVideoRecordKeepsIndependentItems(t *testing.T) {
	const drop = `{"type":"video_metadata_call","id":"unavailable","execution":"server","file_id":"file-old","call_id":"old"},
        {"type":"video_metadata_call_output","execution":"server","call_id":"old","output":{"width":1}}`
	const keep = `{"type":"video_metadata_call","id":"visible","execution":"server","file_id":"file-new","call_id":"new"},
        {"type":"video_metadata_call_output","execution":"server","call_id":"new","output":{"width":2}},
        {"type":"tool_search_call","execution":"client","call_id":"search","arguments":{}},
        {"type":"function_call","call_id":"f","name":"render","arguments":"{}"},
        {"type":"message","id":"done","status":"completed","role":"assistant","content":[{"type":"output_text","text":"blue"}]},
        {"type":"future","opaque":9007199254740993}`
	msg := testTextMessage(t, true, "blue")
	original := json.RawMessage("[" + drop + "," + keep + "]")
	msg.ProviderData.Payload = original
	originalData := msg.ProviderData
	h := projectedHistory{messages: []model.Message{msg}, items: []summaryview.Item{{Message: msg, EffectiveEvent: event.Event{ID: "old"}}}}
	refs := []session.VideoReference{{FileID: "file-new"}}
	got := h.withVideoHistory(nil, refs, map[string]bool{"old": true})
	require.Len(t, got.messages, 1)
	require.Equal(t, "blue", got.messages[0].Content)
	require.JSONEq(t, "["+keep+"]", string(got.messages[0].ProviderData.Payload))
	require.Contains(t, string(got.messages[0].ProviderData.Payload), "9007199254740993")
	require.Equal(t, got.items[0].Message, got.messages[0])
	require.Equal(t, original, originalData.Payload)
}

func TestOldVideoResultsMatchOnlyTheirSourceAndKind(t *testing.T) {
	const call = `[{"type":"video_metadata_call","id":"meta","execution":"client","call_id":"same","video_id":"v"}]`
	const out = `[{"type":"video_%s_call_output","status":"completed","execution":"client","call_id":"same","output":{"width":2}}]`
	for _, tc := range []struct{ name, source, kind, producer, want string }{
		{"first", "a", "metadata", testProviderDataModel, "a"},
		{"second", "b", "metadata", testProviderDataModel, "b"},
		{"legacy", "", "metadata", testProviderDataModel, "b"},
		{"wrong source", "other", "metadata", testProviderDataModel, ""},
		{"wrong kind", "b", "read", testProviderDataModel, ""},
		{"wrong producer", "b", "metadata", "different", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h projectedHistory
			for _, id := range []string{"a", "b", "out"} {
				m := testTextMessage(t, true, id)
				m.ProviderData.Payload = json.RawMessage(call)
				evt := event.Event{ID: id}
				if id == "out" {
					m.Role, m.ToolID = model.RoleTool, "same"
					m.ProviderData.Model = tc.producer
					m.ProviderData.Payload = json.RawMessage(fmt.Sprintf(out, tc.kind))
					if tc.source != "" {
						require.NoError(t, event.SetExtension(&evt, providerActionSourceExtension, tc.source))
					}
				}
				h.items = append(h.items, summaryview.Item{Message: m, EffectiveEvent: evt})
				h.messages = append(h.messages, m)
			}
			h = h.withVideoHistory(nil, []session.VideoReference{{AssetID: "v"}}, map[string]bool{"a": true, "b": true, "out": true})
			if tc.want == "" {
				require.Empty(t, h.messages)
				require.Empty(t, h.items)
				return
			}
			require.Len(t, h.messages, 2)
			require.Equal(t, tc.want, h.items[0].EffectiveEvent.ID)
			require.Equal(t, tc.want, h.messages[0].Content)
			require.Equal(t, "same", h.messages[1].ToolID)
		})
	}
}

func TestVideoCompactionCountsRetainedParts(t *testing.T) {
	msg := model.NewToolMessage("call", "render", "log")
	msg.AddVideoAssetID("v1")
	msg.ContentParts = append(msg.ContentParts, model.ContentPart{Type: model.ContentTypeVideo, Video: &model.Video{Data: []byte("video")}},
		model.ContentPart{Type: model.ContentTypeImage, Image: &model.Image{Data: []byte("image")}})
	counter := &sequenceTokenCounter{counts: []int{100, 25}}
	compact, changed, saved := compactHistoricalToolResultMessageWithCounter(context.Background(), msg, 50, counter)
	require.True(t, changed)
	require.Equal(t, 75, saved)
	require.True(t, isRecoverablePlaceholderContent(compact.Content))
	require.Len(t, compact.ContentParts, 1)
	require.Equal(t, &model.Video{AssetID: "v1"}, compact.ContentParts[0].Video)
	require.NotSame(t, msg.ContentParts[0].Video, compact.ContentParts[0].Video)
	require.Len(t, msg.ContentParts, 3)
	_, again, _ := compactHistoricalToolResultMessageWithCounter(context.Background(), compact, 10, counter)
	require.False(t, again)
	require.Equal(t, 2, counter.calls)
}

func TestMergedUserVideoSources(t *testing.T) {
	for _, prefix := range []bool{false, true} {
		t.Run(fmt.Sprintf("contextPrefix=%t", prefix), func(t *testing.T) {
			var events []event.Event
			for i, id := range []string{"first", "second", "third"} {
				msg := model.NewUserMessage(id)
				if prefix {
					msg.Content = contextPrefix + id
				} else if i > 0 {
					failed := event.NewErrorEvent("inv", "app", "flow_error", "retry")
					failed.Response.Choices = []model.Choice{{
						Message: model.NewAssistantMessage(errorcontent.FallbackMessage),
					}}
					errorcontent.MarkSynthetic(failed)
					events = append(events, *failed)
				}
				if i == 1 {
					msg.AddVideoFileID("file-second")
				} else {
					msg.AddVideoAssetID(id)
				}
				evt := newSessionEvent("user", msg)
				evt.ID = id
				events = append(events, evt)
			}
			inv := agent.NewInvocation(agent.WithInvocationSession(&session.Session{ID: "s", Events: events}))
			req := &model.Request{}
			NewContentRequestProcessor().ProcessRequest(context.Background(), inv, req, nil)
			require.Len(t, req.Messages, 1)
			require.Len(t, req.Messages[0].ContentParts, 3)
			summaryview.Finalize(inv, req, 20)
			ctx := summaryview.ContextForAsyncSummary(context.Background(), inv)
			sources, present := summaryview.VideoSources(ctx, "s")
			require.True(t, present)
			require.Equal(t, map[videoref.Source]bool{
				{EventID: "first", Reference: session.VideoReference{AssetID: "first"}}:       true,
				{EventID: "second", Reference: session.VideoReference{FileID: "file-second"}}: true,
				{EventID: "third", Reference: session.VideoReference{AssetID: "third"}}:       true,
			}, sources)
		})
	}
}

func TestCompactResumeToolRoundKeepsOnlyClientVideoReferences(t *testing.T) {
	msg := model.NewToolMessage("call", "render", "large log")
	msg.AddVideoAssetID("v1")
	msg.AddVideoFileID("file-hosted")
	msg.ContentParts = append(msg.ContentParts,
		model.ContentPart{Type: model.ContentTypeVideo, Video: &model.Video{Data: []byte("raw")}},
		model.ContentPart{Type: model.ContentTypeImage, Image: &model.Image{Data: []byte("image")}})
	tail := map[int]event.Event{1: newSessionEvent("app", msg)}
	cfg := ContextCompactionConfig{
		Enabled: true, ToolResultMaxTokens: 10,
		TokenCounter: &sequenceTokenCounter{counts: []int{100}},
	}
	got := compactResumeToolRound(context.Background(), tail, cfg)[1].Choices[0].Message
	require.True(t, isRecoverablePlaceholderContent(got.Content))
	require.Len(t, got.ContentParts, 1)
	require.Equal(t, &model.Video{AssetID: "v1"}, got.ContentParts[0].Video)
	require.NotSame(t, msg.ContentParts[0].Video, got.ContentParts[0].Video)
	require.Len(t, tail[1].Choices[0].Message.ContentParts, 4)
}
