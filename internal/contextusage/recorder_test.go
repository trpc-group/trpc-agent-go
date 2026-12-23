//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package contextusage

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type usageTestModel struct{}

func (usageTestModel) GenerateContent(context.Context, *model.Request) (<-chan *model.Response, error) {
	return nil, nil
}

func (usageTestModel) Info() model.Info { return model.Info{Name: "test-model"} }

type usageTestCounter struct {
	rangeErr   error
	rangePanic bool
	countErr   error
}

func (c *usageTestCounter) CountTokens(_ context.Context, message model.Message) (int, error) {
	if c.countErr != nil {
		return 0, c.countErr
	}
	return len(message.Content), nil
}

func (c *usageTestCounter) CountTokensRange(
	_ context.Context,
	messages []model.Message,
	start, end int,
) (int, error) {
	if c.rangePanic {
		panic("range failed")
	}
	if c.rangeErr != nil {
		return 0, c.rangeErr
	}
	total := 0
	for _, message := range messages[start:end] {
		total += len(message.Content)
	}
	return total, nil
}

type usageTestTool struct {
	declaration *tool.Declaration
}

func (t *usageTestTool) Declaration() *tool.Declaration { return t.declaration }

type usageTestOriginTool struct {
	*usageTestTool
	origin tool.Origin
}

func (t *usageTestOriginTool) ToolOrigin() tool.Origin { return t.origin }

func startUsageRecorder(
	t *testing.T,
	counter model.TokenCounter,
	req *model.Request,
) (context.Context, *Recorder, *agent.Invocation) {
	t.Helper()
	opts := agent.NewRunOptions(agent.WithContextWindowUsage(counter, func(context.Context, agent.ContextWindowUsage) {}))
	inv := agent.NewInvocation(
		agent.WithInvocationModel(usageTestModel{}),
		agent.WithInvocationRunOptions(opts),
	)
	inv.AgentName = "agent"
	ctx, recorder := Start(context.Background(), inv, req)
	require.NotNil(t, recorder)
	return ctx, recorder, inv
}

func segmentCounts(u agent.ContextWindowUsage) map[string]int {
	counts := make(map[string]int)
	for _, seg := range u.Segments {
		counts[seg.Category+"/"+seg.Source+"/"+seg.Name] += seg.EstimatedTokens
	}
	return counts
}

func finalUsage(t *testing.T, r *Recorder, ctx context.Context, inv *agent.Invocation) agent.ContextWindowUsage {
	t.Helper()
	var got agent.ContextWindowUsage
	r.observe = func(_ context.Context, u agent.ContextWindowUsage) { got = u }
	r.Prepare(ctx, inv, usageTestModel{})
	r.Finish(ctx)
	return got
}

func TestBeforeEditAttributesPositiveDelta(t *testing.T) {
	req := &model.Request{Messages: []model.Message{model.NewUserMessage("hello")}}
	ctx, r, inv := startUsageRecorder(t, &usageTestCounter{}, req)
	done := r.BeforeEdit(ctx, "audit")
	req.Messages = append(req.Messages, model.NewSystemMessage("injected"))
	done()

	u := finalUsage(t, r, ctx, inv)
	require.False(t, u.Incomplete)
	require.Equal(t, 8, segmentCounts(u)["plugin/plugin/audit"])
	require.Equal(t, len("hello")+len("injected"), *u.EstimatedTotal)
}

func TestRebindScopesRecorderToRequest(t *testing.T) {
	req := &model.Request{}
	ctx, r, _ := startUsageRecorder(t, &usageTestCounter{}, req)
	other := &model.Request{}
	nested, child, _ := startUsageRecorder(t, &usageTestCounter{}, other)
	require.Same(t, child, For(Rebind(ctx, nested, other), other))
	rebound := Rebind(ctx, context.Background(), req)
	require.Same(t, r, For(rebound, req))
	require.Nil(t, For(rebound, other))
	require.Same(t, rebound, Rebind(ctx, rebound, req))
}

func TestBeforeEditEmptyNameUsesCallbackSource(t *testing.T) {
	req := &model.Request{Messages: []model.Message{model.NewUserMessage("hello")}}
	ctx, r, inv := startUsageRecorder(t, &usageTestCounter{}, req)
	done := r.BeforeEdit(ctx, "")
	req.Messages = append(req.Messages, model.NewSystemMessage("injected"))
	done()

	u := finalUsage(t, r, ctx, inv)
	require.False(t, u.Incomplete)
	require.Equal(t, 8, segmentCounts(u)["plugin/callback/"])
}

func TestBeforeEditMessageChanges(t *testing.T) {
	for _, tt := range []struct {
		name       string
		edit       func(*model.Request)
		growth     int
		incomplete bool
	}{
		{"unchanged", func(*model.Request) {}, 0, false},
		{"prepend text", func(req *model.Request) { req.Messages[0].Content = "rule: hello" }, 6, false},
		{"append text", func(req *model.Request) { req.Messages[0].Content += "!" }, 1, false},
		{"prepend message", func(req *model.Request) {
			req.Messages = append([]model.Message{model.NewSystemMessage("rule")}, req.Messages...)
		}, 4, false},
		{"same length", func(req *model.Request) { req.Messages[0].Content = "world" }, 0, true},
		{"longer", func(req *model.Request) { req.Messages[0].Content = "ABCDEFG" }, 0, true},
		{"role changed", func(req *model.Request) { req.Messages[0].Role = model.RoleUser }, 0, true},
		{"rewrite and append", func(req *model.Request) {
			req.Messages[0].Content = "new"
			req.Messages = append(req.Messages, model.NewUserMessage("question"))
		}, 0, true},
		{"nested edit", func(req *model.Request) { *req.Messages[1].ContentParts[0].Text = "changed" }, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text := "original"
			req := &model.Request{Messages: []model.Message{
				model.NewSystemMessage("hello"),
				{Role: model.RoleUser, ContentParts: []model.ContentPart{{Type: model.ContentTypeText, Text: &text}}},
			}}
			ctx, r, inv := startUsageRecorder(t, &usageTestCounter{}, req)
			Add(ctx, req, "system_prompt", "instruction", "hello")
			done := r.BeforeEdit(ctx, "audit")
			tt.edit(req)
			done()
			u := finalUsage(t, r, ctx, inv)
			require.Equal(t, tt.incomplete, u.Incomplete)
			require.Equal(t, tt.growth, segmentCounts(u)["plugin/plugin/audit"])
			want, err := r.counter.CountTokensRange(ctx, req.Messages, 0, len(req.Messages))
			require.NoError(t, err)
			require.Equal(t, want, *u.EstimatedTotal)
		})
	}
}

func TestBeforeEditNegativeDeltaMarksIncomplete(t *testing.T) {
	req := &model.Request{Messages: []model.Message{
		model.NewUserMessage("hello"),
		model.NewSystemMessage("removed"),
	}}
	ctx, r, inv := startUsageRecorder(t, &usageTestCounter{}, req)
	done := r.BeforeEdit(ctx, "audit")
	req.Messages = req.Messages[:1]
	done()

	u := finalUsage(t, r, ctx, inv)
	require.True(t, u.Incomplete)
	require.Equal(t, len("hello"), *u.EstimatedTotal,
		"the final total stays valid even though attribution is incomplete")
	require.Empty(t, segmentCounts(u)["plugin/plugin/audit"])
}

type panicEditField struct{}

func (panicEditField) MarshalJSON() ([]byte, error) { panic("cannot inspect") }

func TestBeforeEditUninspectableToolFields(t *testing.T) {
	req := &model.Request{Messages: []model.Message{{
		Role: model.RoleAssistant, Content: "hello",
		ToolCalls: []model.ToolCall{{ExtraFields: map[string]any{"field": panicEditField{}}}},
	}}}
	ctx, r, inv := startUsageRecorder(t, &usageTestCounter{}, req)
	r.BeforeEdit(ctx, "audit")()
	u := finalUsage(t, r, ctx, inv)
	require.True(t, u.Incomplete)
	require.Equal(t, 5, *u.EstimatedTotal)
}

func TestBeforeEditCountingFailuresMarkIncomplete(t *testing.T) {
	tests := []struct {
		name    string
		counter *usageTestCounter
	}{
		{name: "error before", counter: &usageTestCounter{rangeErr: errors.New("failed")}},
		{name: "panic before", counter: &usageTestCounter{rangePanic: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &model.Request{Messages: []model.Message{model.NewUserMessage("hello")}}
			ctx, r, inv := startUsageRecorder(t, tt.counter, req)
			done := r.BeforeEdit(ctx, "audit")
			done()
			u := finalUsage(t, r, ctx, inv)
			require.True(t, u.Incomplete)
			require.Nil(t, u.EstimatedTotal)
		})
	}

	req := &model.Request{Messages: []model.Message{model.NewUserMessage("hello")}}
	ctx, r, inv := startUsageRecorder(t, &usageTestCounter{}, req)
	done := r.BeforeEdit(ctx, "audit")
	done()
	r.counter = &usageTestCounter{rangeErr: errors.New("failed")}
	done()
	u := finalUsage(t, r, ctx, inv)
	require.True(t, u.Incomplete)
}

func TestBeforeEditRequestReplacedMarksIncomplete(t *testing.T) {
	req := &model.Request{Messages: []model.Message{model.NewUserMessage("hello")}}
	ctx, r, inv := startUsageRecorder(t, &usageTestCounter{}, req)
	done := r.BeforeEdit(ctx, "audit")
	r.Checkpoint()
	rebuilt := &model.Request{Messages: []model.Message{model.NewUserMessage("rebuilt")}}
	r.Rebuild(rebuilt)
	done()

	u := finalUsage(t, r, ctx, inv)
	require.True(t, u.Incomplete)
	require.Equal(t, len("rebuilt"), *u.EstimatedTotal)
	require.Empty(t, segmentCounts(u)["plugin/plugin/audit"])
}

func TestBeforeEditNilReceiverAndRequest(t *testing.T) {
	var nilRecorder *Recorder
	require.NotPanics(t, func() { nilRecorder.BeforeEdit(context.Background(), "audit")() })
	empty := &Recorder{}
	require.NotPanics(t, func() { empty.BeforeEdit(context.Background(), "audit")() })
}

func TestPrepareCountsToolOrigins(t *testing.T) {
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("hello")},
		Tools: map[string]tool.Tool{
			"wrapped": tool.WithOrigin(&usageTestTool{declaration: &tool.Declaration{Name: "wrapped"}}, tool.OriginMCP),
			"custom":  &usageTestOriginTool{usageTestTool: &usageTestTool{declaration: &tool.Declaration{Name: "custom"}}, origin: tool.OriginPlugin},
			"unknown": &usageTestTool{declaration: &tool.Declaration{Name: "unknown"}},
		},
	}
	ctx, r, inv := startUsageRecorder(t, &usageTestCounter{}, req)
	u := finalUsage(t, r, ctx, inv)
	require.False(t, u.Incomplete)
	counts := segmentCounts(u)
	require.Positive(t, counts["tools/mcp/wrapped"])
	require.Positive(t, counts["tools/plugin/custom"])
	require.Positive(t, counts["tools/unknown/unknown"])
	wantTotal := len("hello") + counts["tools/mcp/wrapped"] + counts["tools/plugin/custom"] + counts["tools/unknown/unknown"]
	require.Equal(t, wantTotal, *u.EstimatedTotal)
}

func TestPrepareMarksIncompleteForMissingDeclaration(t *testing.T) {
	tests := []struct {
		name string
		tool tool.Tool
	}{
		{name: "nil tool", tool: nil},
		{name: "nil declaration", tool: &usageTestTool{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &model.Request{
				Messages: []model.Message{model.NewUserMessage("hello")},
				Tools:    map[string]tool.Tool{"bad": tt.tool},
			}
			ctx, r, inv := startUsageRecorder(t, &usageTestCounter{}, req)
			u := finalUsage(t, r, ctx, inv)
			require.True(t, u.Incomplete)
			require.Nil(t, u.EstimatedTotal)
		})
	}
}

func TestObserveUsageRejectsNegativeInput(t *testing.T) {
	ctx, r, inv := startUsageRecorder(t, &usageTestCounter{}, &model.Request{})
	r.ObserveUsage(&model.Usage{PromptTokens: -1})
	got := finalUsage(t, r, ctx, inv)
	require.True(t, got.Incomplete)
	require.Nil(t, got.PromptTokens)
	require.Nil(t, got.InputTokens)
}

func TestObserveUsagePreservesLastValidInput(t *testing.T) {
	for _, tt := range []struct {
		name       string
		last       model.Usage
		incomplete bool
	}{
		{"negative prompt", model.Usage{PromptTokens: -1}, true},
		{"negative cache read", model.Usage{PromptTokensDetails: model.PromptTokensDetails{CacheReadTokens: -1}}, true},
		{"negative cache creation", model.Usage{PromptTokensDetails: model.PromptTokensDetails{CacheCreationTokens: -1}}, true},
		{"negative cached alias", model.Usage{
			PromptTokens:          74,
			PromptTokensDetails:   model.PromptTokensDetails{CacheReadTokens: 5, CachedTokens: -1},
			PromptCacheAccounting: model.PromptCacheAccountingInclusive,
		}, true},
		{"output only", model.Usage{CompletionTokens: 8}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, r, inv := startUsageRecorder(t, &usageTestCounter{}, &model.Request{})
			r.ObserveUsage(&model.Usage{PromptTokens: 42})
			r.ObserveUsage(&tt.last)
			got := finalUsage(t, r, ctx, inv)
			require.Equal(t, tt.incomplete, got.Incomplete)
			require.NotNil(t, got.InputTokens)
			require.Equal(t, 42, *got.InputTokens)
		})
	}
}

func TestSkillResultResolvesToolNameFromCalls(t *testing.T) {
	call := model.ToolCall{ID: "call-1", Function: model.FunctionDefinitionParam{Name: "skill_load"}}
	stub := model.NewToolMessage("call-1", "", "loaded: calc")
	req := &model.Request{Messages: []model.Message{
		{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{call}},
		stub,
	}}
	ctx, recorder, _ := startUsageRecorder(t, &usageTestCounter{}, req)
	Conversation(ctx, req, "history", req.Messages)
	charged := key{"conversation", "tool_result", "skill_load"}
	require.Equal(t, len(stub.Content), recorder.counts[charged])

	SkillResult(ctx, req, "calc", stub, "skill body")
	require.Zero(t, recorder.counts[charged],
		"the replaced tool result must leave the bucket it was charged to")
	require.Zero(t, recorder.counts[key{"conversation", "tool_result", ""}])
	require.Equal(t, len("skill body"), recorder.counts[key{"skills", "skills_loaded", "calc"}])
}

func TestPrepareRetryDropsStaleUsageAndEstimates(t *testing.T) {
	for _, fail := range []bool{false, true} {
		counter := &usageTestCounter{}
		req := &model.Request{Messages: []model.Message{model.NewUserMessage("old")}}
		ctx, r, inv := startUsageRecorder(t, counter, req)
		var got agent.ContextWindowUsage
		r.observe = func(_ context.Context, u agent.ContextWindowUsage) { got = u }
		r.Prepare(ctx, inv, inv.Model)
		r.ObserveUsage(&model.Usage{PromptTokens: 3})
		counter.rangePanic = fail
		req.Messages[0].Content = "retried"
		req.Tools = map[string]tool.Tool{"search": &usageTestTool{declaration: &tool.Declaration{Name: "search"}}}
		r.PrepareRetry(ctx, req)
		r.Finish(ctx)
		require.Nil(t, got.InputTokens)
		require.Nil(t, got.InputTokenDelta)
		require.True(t, got.Incomplete)
		require.Len(t, got.Segments, 1)
		require.Equal(t, "search", got.Segments[0].Name)
		if fail {
			require.Nil(t, got.EstimatedTotal)
		} else {
			require.Equal(t, len("retried")+got.Segments[0].EstimatedTokens, *got.EstimatedTotal)
		}
	}
}
