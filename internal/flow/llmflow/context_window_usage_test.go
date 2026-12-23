//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package llmflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow/processor"
	"trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/internal/summarytoken"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func windowResponse(n int) *model.Response {
	return &model.Response{
		Done: true, Usage: &model.Usage{PromptTokens: n},
		Choices: []model.Choice{{Message: model.NewAssistantMessage("ok")}},
	}
}

func runWindowStep(t *testing.T, f *Flow, m model.Model, opts ...agent.RunOption) error {
	t.Helper()
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationModel(m),
		agent.WithInvocationMessage(model.NewUserMessage("question")),
		agent.WithInvocationRunOptions(agent.NewRunOptions(opts...)),
	)
	_, err := f.runOneStep(context.Background(), inv, make(chan *event.Event, 32))
	return err
}

func TestContextWindowUsage(t *testing.T) {
	const input = 50
	const window = 200
	counter := model.NewSimpleTokenCounter(model.WithApproxRunesPerToken(1))
	var got []agent.ContextWindowUsage
	opt := agent.WithContextWindowUsage(counter, func(_ context.Context, u agent.ContextWindowUsage) {
		got = append(got, u)
	})
	fn := function.NewFunctionTool(func(context.Context, struct{}) (int, error) {
		return 1, nil
	}, function.WithName("lookup"))
	callbacks := model.NewCallbacks()
	callbacks.RegisterBeforeModel(func(_ context.Context, req *model.Request) (*model.Response, error) {
		req.Tools["lookup"] = fn
		return nil, nil
	})
	f := New([]flow.RequestProcessor{
		processor.NewInstructionRequestProcessor("do this", "rules"),
		processor.NewIdentityRequestProcessor("Reviewer", "", processor.WithAddNameToInstruction(true)),
		processor.NewContentRequestProcessor(),
	}, nil, Options{ModelCallbacks: callbacks})
	m := &mockModel{responses: []*model.Response{windowResponse(input)}}
	require.NoError(t, runWindowStep(t, f, m))
	baseline := m.LastRequest()
	require.NoError(t, runWindowStep(t, f, m, opt, agent.WithContextWindowUsage(nil, nil)))
	require.Empty(t, got)
	require.NoError(t, runWindowStep(t, f, m, opt, agent.WithModelContextWindow(window)))
	require.Equal(t, baseline, m.LastRequest())
	require.Len(t, got, 1)
	u := got[0]
	require.Equal(t, 0.25, *u.WindowRatio)
	require.Equal(t, input, *u.InputTokens)
	require.False(t, u.Incomplete)
	require.NotEmpty(t, u.CallID)
	enc, err := json.Marshal(fn.Declaration())
	require.NoError(t, err)
	want, err := counter.CountTokensRange(context.Background(), baseline.Messages, 0, len(baseline.Messages))
	require.NoError(t, err)
	require.Equal(t, want+len(enc), *u.EstimatedTotal)
	require.Equal(t, input-want-len(enc), *u.InputTokenDelta)
	sums := map[string]int{}
	for _, seg := range u.Segments {
		sums[seg.Source] += seg.EstimatedTokens
		require.Equal(t, float64(seg.EstimatedTokens)/window, *seg.WindowRatio)
	}
	require.Equal(t, 5, sums["global_instruction"])
	require.Equal(t, 7, sums["instruction"])
	require.Positive(t, sums["identity"])
	require.Equal(t, 8, sums["current_input"])
	require.Equal(t, len(enc), sums["function"])
	raw, err := json.Marshal(u)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "do this")
	require.NoError(t, runWindowStep(t, f, m, opt))
	require.Len(t, got, 2)
	require.NotEqual(t, u.CallID, got[1].CallID)
	require.Nil(t, got[1].ContextWindow)
	require.Nil(t, got[1].WindowRatio)
}

func TestContextWindowUsageLifecycle(t *testing.T) {
	const partialInput = 900
	const finalInput = 40
	const observedCalls = 3
	var got []agent.ContextWindowUsage
	opt := agent.WithContextWindowUsage(nil, func(_ context.Context, u agent.ContextWindowUsage) { got = append(got, u) })
	procs := []flow.RequestProcessor{
		processor.NewInstructionRequestProcessor("system", ""), processor.NewContentRequestProcessor(),
	}
	f := New(procs, nil, Options{})
	partial := windowResponse(partialInput)
	partial.IsPartial = true
	partial.Done = false
	final := windowResponse(finalInput)
	final.Usage.PromptTokensDetails = model.PromptTokensDetails{
		CachedTokens: 6, CacheReadTokens: 6, CacheCreationTokens: 4,
	}
	final.Usage.PromptCacheAccounting = model.PromptCacheAccountingExclusive
	require.NoError(t, runWindowStep(t, f, &mockModel{responses: []*model.Response{partial, final}}, opt))
	require.Len(t, got, 1)
	require.Equal(t, finalInput, *got[0].PromptTokens)
	require.Equal(t, 50, *got[0].InputTokens)
	require.Equal(t, 50-*got[0].EstimatedTotal, *got[0].InputTokenDelta)
	require.Equal(t, 6, *got[0].CacheReadTokens)
	require.NoError(t, runWindowStep(t, f, &lazyTailoringModel{}, opt))
	require.Len(t, got, 2)
	require.True(t, got[1].Tailored)
	require.Nil(t, got[1].InputTokens)
	require.Nil(t, got[1].InputTokenDelta)
	require.NotNil(t, got[1].EstimatedTotal)
	require.Error(t, runWindowStep(t, f, &mockModel{ShouldError: true}, opt))
	require.Len(t, got, observedCalls)
	require.Nil(t, got[2].InputTokens)
	callbacks := model.NewCallbacks().RegisterBeforeModel(func(context.Context, *model.Request) (*model.Response, error) {
		return windowResponse(2), nil
	})
	shortCircuit := New(procs, nil, Options{ModelCallbacks: callbacks})
	require.NoError(t, runWindowStep(t, shortCircuit, &mockModel{ShouldError: true}, opt))
	require.Len(t, got, observedCalls)
}

func TestContextWindowUsageCancellationBeforeDispatch(t *testing.T) {
	callbacks := model.NewCallbacks().RegisterBeforeModel(func(
		ctx context.Context, _ *model.BeforeModelArgs,
	) (*model.BeforeModelResult, error) {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		return &model.BeforeModelResult{Context: ctx}, nil
	})
	f := New([]flow.RequestProcessor{
		processor.NewInstructionRequestProcessor("system", ""),
	}, nil, Options{ModelCallbacks: callbacks})
	m := &mockModel{}
	snapshots := 0
	err := runWindowStep(t, f, m, agent.WithContextWindowUsage(nil, func(context.Context, agent.ContextWindowUsage) {
		snapshots++
	}))
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, m.LastRequest())
	require.Zero(t, snapshots)
}

type brokenCounter struct{ model.TokenCounter }

func (brokenCounter) CountTokens(context.Context, model.Message) (int, error) { panic("unavailable") }
func (brokenCounter) CountTokensRange(context.Context, []model.Message, int, int) (int, error) {
	return 0, errors.New("unavailable")
}

func TestContextWindowUsageFailuresDoNotBreakModel(t *testing.T) {
	const input = 11
	f := New([]flow.RequestProcessor{processor.NewInstructionRequestProcessor("hello", "")}, nil, Options{})
	m := &mockModel{responses: []*model.Response{windowResponse(input)}}
	var got agent.ContextWindowUsage
	opt := agent.WithContextWindowUsage(brokenCounter{}, func(_ context.Context, u agent.ContextWindowUsage) {
		got = u
		panic("observer failure")
	})
	require.NoError(t, runWindowStep(t, f, m, opt))
	require.True(t, got.Incomplete)
	require.Nil(t, got.EstimatedTotal)
	require.Nil(t, got.InputTokenDelta)
	require.Equal(t, input, *got.InputTokens)
}

func TestContextWindowRebuild(t *testing.T) {
	const input = 42
	svc := &summaryInjectingService{Service: inmemory.NewSessionService()}
	t.Cleanup(func() { require.NoError(t, svc.Close()) })
	sess := &session.Session{Events: []event.Event{{
		RequestID: "old", Timestamp: time.Now().Add(-time.Hour),
		Response: &model.Response{
			Done: true, Choices: []model.Choice{{Message: model.NewUserMessage(strings.Repeat("old ", 5000))}},
		},
	}}}
	var got agent.ContextWindowUsage
	opts := agent.NewRunOptions(
		agent.WithContextWindowUsage(nil, func(_ context.Context, u agent.ContextWindowUsage) { got = u }),
		agent.WithModelContextWindow(10000), agent.WithRequestID("current"))
	inv := agent.NewInvocation(agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationModel(&mockModel{responses: []*model.Response{windowResponse(input)}}),
		agent.WithInvocationRunOptions(opts), agent.WithInvocationSession(sess), agent.WithInvocationSessionService(svc),
		agent.WithInvocationMessage(model.NewUserMessage("current")), agent.WithInvocationEventFilterKey("branch/test"))
	f := New([]flow.RequestProcessor{
		processor.NewInstructionRequestProcessor("prefix", ""),
		processor.NewContentRequestProcessor(processor.WithAddSessionSummary(true)),
	}, nil, Options{EnableContextCompaction: true, ContextCompactionThresholdRatio: 0.2,
		ModelCallbacks: model.NewCallbacks().RegisterBeforeModel(func(_ context.Context, req *model.Request) (*model.Response, error) {
			req.Messages = append(req.Messages, model.NewUserMessage("keep this callback"))
			return nil, nil
		}),
	})
	_, err := f.runOneStep(context.Background(), inv, make(chan *event.Event, 32))
	require.NoError(t, err)
	require.Equal(t, 1, svc.Calls())
	sums := map[string]int{}
	for _, seg := range got.Segments {
		sums[seg.Source] += seg.EstimatedTokens
	}
	require.Positive(t, sums["instruction"])
	require.Positive(t, sums["session_summary"])
	require.Positive(t, sums["callback"])
	require.False(t, got.Incomplete)
	require.Less(t, sums["history"], 100)
}

type countingCounter struct {
	model.TokenCounter
	calls int
}

func (c *countingCounter) CountTokens(context.Context, model.Message) (int, error) {
	c.calls++
	return 1, nil
}
func (c *countingCounter) CountTokensRange(context.Context, []model.Message, int, int) (int, error) {
	c.calls++
	return 1, nil
}

func TestContextWindowUsageOptIn(t *testing.T) {
	counter := &countingCounter{}
	f := New([]flow.RequestProcessor{processor.NewInstructionRequestProcessor("system", "")}, nil, Options{})
	m := &mockModel{responses: []*model.Response{windowResponse(100)}}
	require.NoError(t, runWindowStep(t, f, m, agent.WithContextWindowUsage(counter, nil)))
	require.Zero(t, counter.calls)
	var got agent.ContextWindowUsage
	opt := agent.WithContextWindowUsage(counter, func(_ context.Context, u agent.ContextWindowUsage) { got = u })
	require.NoError(t, runWindowStep(t, f, m, opt))
	require.Positive(t, counter.calls)
	require.Equal(t, 100, *got.InputTokens)
	require.Equal(t, 1, got.Segments[0].EstimatedTokens)
}

func TestContextWindowUsageMessageBudgets(t *testing.T) {
	ctx := context.Background()
	counter := model.NewSimpleTokenCounter(model.WithApproxRunesPerToken(1))
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("hello")},
		Tools: map[string]tool.Tool{"lookup": function.NewFunctionTool(
			func(context.Context, struct{}) (int, error) { return 1, nil },
			function.WithName("lookup"), function.WithDescription(strings.Repeat("schema", 500)),
		)},
	}
	for _, observe := range []bool{false, true} {
		opts := agent.NewRunOptions(agent.WithModelContextWindow(20000))
		if observe {
			agent.WithContextWindowUsage(counter, func(context.Context, agent.ContextWindowUsage) {})(&opts)
		}
		inv := agent.NewInvocation(agent.WithInvocationModel(&mockModel{}), agent.WithInvocationRunOptions(opts))
		decision := syncCompactContextDecision(ctx, inv, req, 0.5, counter)
		require.NoError(t, decision.err)
		estimate, err := modelrequest.EstimateRequestInput(ctx, counter, req)
		require.NoError(t, err)
		require.Positive(t, estimate.ToolTokens)
		require.Equal(t, len("hello"), decision.messageTokenCount)
		require.Equal(t, estimate.ToolTokens, decision.toolTokenCount)
		require.Equal(t, estimate.TotalTokens, decision.tokenCount)
		require.False(t, decision.shouldCompact)

		summaryview.AttachProjection(inv, &summaryview.View{
			ContentRequestLength: len(req.Messages),
			Items:                []summaryview.Item{{Message: req.Messages[0], RequestIndex: 0}},
		})
		budget := &countingCounter{}
		finalizeSummaryView(ctx, inv, req, budget)
		require.Equal(t, 1, budget.calls, "only the message range should be counted")
		require.Equal(t, 1, summaryview.BindingFromInvocation(inv).RequestTokens)
	}
}

type toolCountErrorCounter struct {
	model.TokenCounter
	err    error
	tokens int
}

func (c toolCountErrorCounter) CountTokens(context.Context, model.Message) (int, error) {
	return c.tokens, c.err
}

func TestContextWindowUsageCompactionCountsTools(t *testing.T) {
	ctx := context.Background()
	counter := model.NewSimpleTokenCounter(model.WithApproxRunesPerToken(1))
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("hello")},
		Tools: map[string]tool.Tool{"huge": function.NewFunctionTool(
			func(context.Context, struct{}) (int, error) { return 1, nil },
			function.WithName("huge"),
			function.WithDescription(strings.Repeat("x", 5200)),
		)},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationModel(&mockModel{}),
		agent.WithInvocationRunOptions(agent.NewRunOptions(agent.WithModelContextWindow(10000))),
	)
	decision := syncCompactContextDecision(ctx, inv, req, 0.5, counter)
	require.NoError(t, decision.err)
	require.Equal(t, len("hello"), decision.messageTokenCount)
	require.Positive(t, decision.toolTokenCount)
	require.Equal(t, decision.messageTokenCount+decision.toolTokenCount, decision.tokenCount)
	require.GreaterOrEqual(t, decision.tokenCount, decision.threshold)
	require.True(t, decision.shouldCompact)
	require.Empty(t, decision.skipReason)

	smallWindowInv := agent.NewInvocation(
		agent.WithInvocationModel(&mockModel{}),
		agent.WithInvocationRunOptions(agent.NewRunOptions(agent.WithModelContextWindow(2000))),
	)
	decision = syncCompactContextDecision(ctx, smallWindowInv, req, 0.5, counter)
	require.NoError(t, decision.err)
	require.GreaterOrEqual(t, decision.toolTokenCount, decision.contextWindow)
	require.False(t, decision.shouldCompact)
	require.Equal(t, contextCompactionSkipReasonToolDeclarationsExceedWindow, decision.skipReason)

	failing := toolCountErrorCounter{TokenCounter: counter, err: errors.New("tool declaration count failed")}
	for _, n := range []int{4999, 5000, 10001} {
		req.Messages = []model.Message{model.NewUserMessage(strings.Repeat("x", n))}
		decision = syncCompactContextDecision(ctx, inv, req, 0.5, failing)
		require.NoError(t, decision.err)
		require.Equal(t, n, decision.messageTokenCount)
		require.Zero(t, decision.toolTokenCount)
		require.Equal(t, n, decision.tokenCount)
		require.Equal(t, n >= 5000, decision.shouldCompact)
	}
	for _, err := range []error{context.Canceled, context.DeadlineExceeded} {
		failing.err = err
		decision = syncCompactContextDecision(ctx, inv, req, 0.5, failing)
		require.NoError(t, decision.err)
		require.True(t, decision.shouldCompact, "the parent context is still live")
	}
	failing.err, failing.tokens = nil, -9000
	decision = syncCompactContextDecision(ctx, inv, req, 0.5, failing)
	require.NoError(t, decision.err)
	require.Zero(t, decision.toolTokenCount)
	require.True(t, decision.shouldCompact)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	decision = syncCompactContextDecision(canceled, inv, req, 0.5, failing)
	require.ErrorIs(t, decision.err, context.Canceled)
	require.False(t, decision.shouldCompact)
}

func TestContextWindowUsagePluginAndToolOrigins(t *testing.T) {
	const injected = "injected by plugin"
	origins := []tool.Origin{tool.OriginMCP, tool.OriginSubAgent, tool.OriginSkill, tool.OriginPlugin, tool.OriginKnowledge}
	pm := plugin.MustNewManager(&hookPlugin{name: "audit", reg: func(r *plugin.Registry) {
		r.BeforeModel(func(_ context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
			req := args.Request
			req.Messages = append(req.Messages, model.NewSystemMessage(injected))
			for _, origin := range origins {
				fn := function.NewFunctionTool(func(context.Context, struct{}) (int, error) { return 1, nil },
					function.WithName(string(origin)), function.WithDescription("lookup"))
				req.Tools[string(origin)] = tool.WithOrigin(fn, origin)
			}
			return nil, nil
		})
	}})
	t.Cleanup(func() { require.NoError(t, pm.Close(context.Background())) })
	counter := model.NewSimpleTokenCounter(model.WithApproxRunesPerToken(1))
	var got agent.ContextWindowUsage
	opt := agent.WithContextWindowUsage(counter, func(_ context.Context, u agent.ContextWindowUsage) { got = u })
	inv := agent.NewInvocation(agent.WithInvocationAgent(&minimalAgent{}), agent.WithInvocationPlugins(pm),
		agent.WithInvocationModel(&mockModel{responses: []*model.Response{windowResponse(10)}}),
		agent.WithInvocationRunOptions(agent.NewRunOptions(opt)))
	f := New([]flow.RequestProcessor{processor.NewInstructionRequestProcessor("hello", "")}, nil, Options{})
	_, err := f.runOneStep(context.Background(), inv, make(chan *event.Event, 32))
	require.NoError(t, err)
	counts := make(map[string]int)
	for _, seg := range got.Segments {
		counts[seg.Category+"/"+seg.Source+"/"+seg.Name] += seg.EstimatedTokens
	}
	require.Equal(t, len(injected), counts["plugin/plugin/audit"])
	for _, origin := range origins {
		require.Positive(t, counts["tools/"+string(origin)+"/"+string(origin)])
	}
}

func TestContextWindowUsagePreservesRecorderAcrossCallbacks(t *testing.T) {
	type key struct{}
	replacement, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, "value"))
	defer cancel()
	pm := plugin.MustNewManager(
		&hookPlugin{name: "replace", reg: func(r *plugin.Registry) {
			r.BeforeModel(func(context.Context, *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
				return &model.BeforeModelResult{Context: replacement}, nil
			})
		}},
		&hookPlugin{name: "second", reg: func(r *plugin.Registry) {
			r.BeforeModel(func(ctx context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
				require.Equal(t, "value", ctx.Value(key{}))
				require.Equal(t, replacement.Done(), ctx.Done())
				args.Request.Messages = append(args.Request.Messages, model.NewSystemMessage("ABCDE"))
				return nil, nil
			})
		}},
	)
	t.Cleanup(func() { require.NoError(t, pm.Close(context.Background())) })
	callbacks := model.NewCallbacks().RegisterBeforeModel(func(_ context.Context, req *model.Request) (*model.Response, error) {
		req.Messages = append(req.Messages, model.NewUserMessage("user"))
		return nil, nil
	})
	var got agent.ContextWindowUsage
	opt := agent.WithContextWindowUsage(model.NewSimpleTokenCounter(model.WithApproxRunesPerToken(1)),
		func(_ context.Context, u agent.ContextWindowUsage) { got = u })
	inv := agent.NewInvocation(agent.WithInvocationAgent(&minimalAgent{}), agent.WithInvocationPlugins(pm),
		agent.WithInvocationModel(&mockModel{responses: []*model.Response{windowResponse(14)}}),
		agent.WithInvocationRunOptions(agent.NewRunOptions(opt)))
	f := New([]flow.RequestProcessor{
		processor.NewInstructionRequestProcessor("hello", ""),
	}, nil, Options{ModelCallbacks: callbacks})
	_, err := f.runOneStep(context.Background(), inv, make(chan *event.Event, 32))
	require.NoError(t, err)
	require.False(t, got.Incomplete)
	require.Equal(t, 14, *got.EstimatedTotal)
	counts := make(map[string]int)
	for _, seg := range got.Segments {
		counts[seg.Source+"/"+seg.Name] += seg.EstimatedTokens
	}
	require.Equal(t, map[string]int{"instruction/": 5, "plugin/second": 5, "callback/": 4}, counts)
}

type windowCounterModel struct {
	*mockModel
	counter model.TokenCounter
	lookups int
}

// TokenCounter records lookups to verify that observation is opt-in.
func (m *windowCounterModel) TokenCounter() model.TokenCounter {
	m.lookups++
	return m.counter
}

func TestContextWindowUsageCounterPriority(t *testing.T) {
	old := summarytoken.Get()
	t.Cleanup(func() { summarytoken.Set(old) })
	const instruction = "abcdefgh"
	summarytoken.Set(model.NewSimpleTokenCounter(model.WithApproxRunesPerToken(1)))
	configured := &countingCounter{}
	override := model.NewSimpleTokenCounter(model.WithApproxRunesPerToken(2))
	base := &mockModel{responses: []*model.Response{windowResponse(1)}}
	selected := &windowCounterModel{mockModel: base, counter: configured}
	f := New([]flow.RequestProcessor{processor.NewInstructionRequestProcessor(instruction, "")}, nil, Options{})
	selectModel := agent.WithModelSelector(func(context.Context, *agent.Invocation) (model.Model, error) {
		return selected, nil
	})
	var got agent.ContextWindowUsage
	observe := func(_ context.Context, u agent.ContextWindowUsage) { got = u }
	require.NoError(t, runWindowStep(t, f, base, selectModel))
	require.Zero(t, selected.lookups)
	require.NoError(t, runWindowStep(t, f, base, selectModel, agent.WithContextWindowUsage(override, observe)))
	require.Equal(t, len(instruction)/2, *got.EstimatedTotal)
	require.Equal(t, len(instruction)/2, got.Segments[0].EstimatedTokens)
	require.Zero(t, selected.lookups)

	auto := agent.WithContextWindowUsage(nil, observe)
	require.NoError(t, runWindowStep(t, f, base, selectModel, auto))
	require.Equal(t, 1, selected.lookups)
	require.Positive(t, configured.calls)
	require.False(t, got.Incomplete)
	require.Equal(t, 1, *got.EstimatedTotal)
	require.Equal(t, 1, got.Segments[0].EstimatedTokens)

	selected.counter = brokenCounter{}
	require.NoError(t, runWindowStep(t, f, base, selectModel, auto))
	require.True(t, got.Incomplete)
	require.Nil(t, got.EstimatedTotal)

	selected.counter = nil
	require.NoError(t, runWindowStep(t, f, base, selectModel, auto))
	require.Equal(t, len(instruction), *got.EstimatedTotal)
	require.Equal(t, len(instruction), got.Segments[0].EstimatedTokens)
	require.NoError(t, runWindowStep(t, f, base, auto))
	require.Equal(t, len(instruction), *got.EstimatedTotal)
}

func TestContextWindowUsageCacheAccounting(t *testing.T) {
	const input = 17
	const cached = 8
	f := New([]flow.RequestProcessor{processor.NewInstructionRequestProcessor("system", "")}, nil, Options{})
	var got agent.ContextWindowUsage
	opt := agent.WithContextWindowUsage(nil, func(_ context.Context, u agent.ContextWindowUsage) { got = u })
	first := windowResponse(input)
	first.Usage.PromptTokensDetails.CachedTokens = cached
	m := &mockModel{responses: []*model.Response{first, windowResponse(0)}}
	require.NoError(t, runWindowStep(t, f, m, opt))
	require.Equal(t, input, *got.PromptTokens)
	require.Equal(t, cached, *got.CacheReadTokens)
	require.Nil(t, got.InputTokens)
	require.Nil(t, got.InputTokenDelta)
	require.True(t, got.Incomplete)
	first.Usage.PromptCacheAccounting = model.PromptCacheAccountingInclusive
	require.NoError(t, runWindowStep(t, f, m, opt))
	require.Equal(t, input, *got.InputTokens)
	require.False(t, got.Incomplete)
}

type rewrittenRetryModel struct{ modelRetryTestBinder }

func (rewrittenRetryModel) GenerateContent(ctx context.Context, req *model.Request) (<-chan *model.Response, error) {
	bound := ctx.Value(modelRetryTestCallbacksKey{}).(modelRetryTestCallbacks)
	req.Messages = []model.Message{model.NewUserMessage(strings.Repeat("u", 80))}
	if _, _, err := bound.before(ctx, req); err != nil {
		return nil, err
	}
	ch := make(chan *model.Response, 1)
	ch <- windowResponse(90)
	close(ch)
	return ch, nil
}

func TestContextWindowUsageRetryMeasuresFinalRequest(t *testing.T) {
	var snapshots []agent.ContextWindowUsage
	counter := model.NewSimpleTokenCounter(model.WithApproxRunesPerToken(1))
	opt := agent.WithContextWindowUsage(counter, func(_ context.Context, u agent.ContextWindowUsage) {
		snapshots = append(snapshots, u)
	})
	calls := 0
	callbacks := model.NewCallbacks().RegisterBeforeModel(func(_ context.Context, req *model.Request) (*model.Response, error) {
		calls++
		if calls == 2 {
			req.Messages[0].Content += strings.Repeat("x", 10)
		}
		return nil, nil
	})
	f := New([]flow.RequestProcessor{processor.NewInstructionRequestProcessor("abcd", "")}, nil,
		Options{ModelCallbacks: callbacks})
	require.NoError(t, runWindowStep(t, f, rewrittenRetryModel{}, opt))
	require.Equal(t, 2, calls)
	require.Len(t, snapshots, 1)
	got := snapshots[0]
	require.Equal(t, 90, *got.EstimatedTotal)
	require.Equal(t, 90, *got.InputTokens)
	require.Zero(t, *got.InputTokenDelta)
	require.True(t, got.Incomplete)
	require.Empty(t, got.Segments, "the original instruction was discarded")
}
