//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package llmflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow/calllimit"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow/processor"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type summaryInjectingService struct {
	session.Service
	mu    sync.Mutex
	calls int
}

func (s *summaryInjectingService) CreateSessionSummary(
	_ context.Context,
	sess *session.Session,
	filterKey string,
	_ bool,
) error {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()

	sess.SummariesMu.Lock()
	defer sess.SummariesMu.Unlock()
	if sess.Summaries == nil {
		sess.Summaries = make(map[string]*session.Summary)
	}
	sess.Summaries[filterKey] = &session.Summary{
		Summary:   "compressed history",
		UpdatedAt: time.Now().Add(time.Minute),
	}
	return nil
}

func (s *summaryInjectingService) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type contextCapturingSummaryService struct {
	session.Service
	mu            sync.Mutex
	calls         int
	parentRequest *model.Request
}

func (s *contextCapturingSummaryService) CreateSessionSummary(
	ctx context.Context,
	sess *session.Session,
	filterKey string,
	_ bool,
) error {
	parent, _ := summary.CacheSafeForkRequestFromContext(ctx)
	s.mu.Lock()
	s.calls++
	s.parentRequest = parent
	s.mu.Unlock()

	sess.SummariesMu.Lock()
	defer sess.SummariesMu.Unlock()
	if sess.Summaries == nil {
		sess.Summaries = make(map[string]*session.Summary)
	}
	sess.Summaries[filterKey] = &session.Summary{
		Summary:   "compressed with captured parent",
		UpdatedAt: time.Now().Add(time.Minute),
	}
	return nil
}

func (s *contextCapturingSummaryService) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *contextCapturingSummaryService) ParentRequest() *model.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.parentRequest
}

type summaryFailingService struct {
	session.Service
	mu    sync.Mutex
	calls int
	err   error
}

func (s *summaryFailingService) CreateSessionSummary(
	context.Context,
	*session.Session,
	string,
	bool,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return s.err
}

func (s *summaryFailingService) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type summaryPartialFailureService struct {
	session.Service
	mu    sync.Mutex
	calls int
	err   error
}

func (s *summaryPartialFailureService) CreateSessionSummary(
	_ context.Context,
	sess *session.Session,
	filterKey string,
	_ bool,
) error {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()

	sess.SummariesMu.Lock()
	defer sess.SummariesMu.Unlock()
	if sess.Summaries == nil {
		sess.Summaries = make(map[string]*session.Summary)
	}
	sess.Summaries[filterKey] = &session.Summary{
		Summary:   "compressed despite persistence failure",
		UpdatedAt: time.Now().Add(time.Minute),
	}
	return s.err
}

func (s *summaryPartialFailureService) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type postRebuildFailingTokenCounter struct {
	rangeCalls int
}

func (c *postRebuildFailingTokenCounter) CountTokens(
	context.Context,
	model.Message,
) (int, error) {
	return 1, nil
}

func (c *postRebuildFailingTokenCounter) CountTokensRange(
	context.Context,
	[]model.Message,
	int,
	int,
) (int, error) {
	c.rangeCalls++
	if c.rangeCalls == 1 {
		return 3000, nil
	}
	return 0, errors.New("post-rebuild token count failed")
}

func captureWarningLogs(t *testing.T) func() string {
	t.Helper()
	var warnings []string
	oldWarnfContext := log.WarnfContext
	log.WarnfContext = func(_ context.Context, format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() {
		log.WarnfContext = oldWarnfContext
	})
	return func() string {
		return strings.Join(warnings, "\n")
	}
}

func captureInfoLogs(t *testing.T) func() string {
	t.Helper()
	var infos []string
	oldInfofContext := log.InfofContext
	log.InfofContext = func(_ context.Context, format string, args ...any) {
		infos = append(infos, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() {
		log.InfofContext = oldInfofContext
	})
	return func() string {
		return strings.Join(infos, "\n")
	}
}

func TestSummarySnapshotAdvancedUsesBoundary(t *testing.T) {
	cutoff := time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC)
	sess := &session.Session{
		Summaries: map[string]*session.Summary{
			"": {
				Summary:   "same summary",
				UpdatedAt: cutoff.Add(2 * time.Minute),
				Boundary: session.NewSummaryBoundary(
					"",
					cutoff,
				),
			},
		},
	}
	before := snapshotSummary(sess, "")

	sess.Summaries[""].Boundary = session.NewSummaryBoundary(
		"",
		cutoff.Add(time.Minute),
	)
	after := snapshotSummary(sess, "")

	require.True(t, before.advanced(after))
}

func TestSummarySnapshotAdvancedUsesBoundaryEventID(t *testing.T) {
	cutoff := time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC)
	sess := &session.Session{
		Summaries: map[string]*session.Summary{
			"": {
				Summary: "same summary",
				Boundary: session.NewSummaryBoundaryWithEventID(
					"",
					cutoff,
					"event-1",
				),
			},
		},
	}
	before := snapshotSummary(sess, "")

	sess.Summaries[""].Boundary = session.NewSummaryBoundaryWithEventID(
		"",
		cutoff,
		"event-2",
	)
	after := snapshotSummary(sess, "")

	require.True(t, before.advanced(after))
}

type countingRequestProcessor struct {
	mu       sync.Mutex
	calls    int
	messages []model.Message
}

func (p *countingRequestProcessor) ProcessRequest(
	_ context.Context,
	_ *agent.Invocation,
	req *model.Request,
	_ chan<- *event.Event,
) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	if req == nil {
		return
	}
	req.Messages = append(req.Messages, p.messages...)
}

func (p *countingRequestProcessor) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

type unsafeTailRequestProcessor struct {
	calls int
}

func (p *unsafeTailRequestProcessor) ProcessRequest(
	_ context.Context,
	_ *agent.Invocation,
	req *model.Request,
	_ chan<- *event.Event,
) {
	p.calls++
	if req == nil {
		return
	}
	req.Messages = append(req.Messages, model.NewSystemMessage("unsafe tail"))
}

type compactingModel struct {
	name   string
	window int
}

func (m *compactingModel) Info() model.Info {
	return model.Info{
		Name:          m.name,
		ContextWindow: m.window,
	}
}

func (m *compactingModel) GenerateContent(
	context.Context,
	*model.Request,
) (<-chan *model.Response, error) {
	ch := make(chan *model.Response)
	close(ch)
	return ch, nil
}

type toolsCheckingTailRequestProcessor struct {
	sawNilTools         bool
	sawStructuredOutput bool
	sawStop             []string
}

func (p *toolsCheckingTailRequestProcessor) ProcessRequest(
	_ context.Context,
	_ *agent.Invocation,
	_ *model.Request,
	_ chan<- *event.Event,
) {
}

func (p *toolsCheckingTailRequestProcessor) SupportsContextCompactionRebuild(
	_ *agent.Invocation,
) bool {
	return true
}

func (p *toolsCheckingTailRequestProcessor) RebuildRequestForContextCompaction(
	_ context.Context,
	_ *agent.Invocation,
	req *model.Request,
) {
	if req == nil {
		return
	}
	if req.Tools == nil {
		p.sawNilTools = true
	}
	p.sawStop = append([]string(nil), req.Stop...)
	p.sawStructuredOutput = req.StructuredOutput != nil &&
		req.StructuredOutput.JSONSchema != nil
}

type sessionLoadDeletingRequestProcessor struct{}

func (p *sessionLoadDeletingRequestProcessor) ProcessRequest(
	_ context.Context,
	_ *agent.Invocation,
	req *model.Request,
	_ chan<- *event.Event,
) {
	if req == nil || req.Tools == nil {
		return
	}
	delete(req.Tools, "session_load")
}

func toolResultRecoverySession(toolPayload string) *session.Session {
	return &session.Session{
		Events: []event.Event{
			{
				ID:           "tool-call-event",
				RequestID:    "req-old",
				InvocationID: "inv-old",
				Response: &model.Response{
					Done: true,
					Choices: []model.Choice{{Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{{
							Type: "function",
							ID:   "call_1",
							Function: model.FunctionDefinitionParam{
								Name:      "worker",
								Arguments: []byte(`{}`),
							},
						}},
					}}},
				},
			},
			{
				ID:           "tool-result-event",
				RequestID:    "req-old",
				InvocationID: "inv-old",
				Response: &model.Response{
					Done: true,
					Choices: []model.Choice{{
						Message: model.NewToolMessage(
							"call_1",
							"worker",
							toolPayload,
						),
					}},
				},
			},
		},
	}
}

func toolResultContent(messages []model.Message, toolID string) string {
	for _, msg := range messages {
		if msg.Role == model.RoleTool && msg.ToolID == toolID {
			return msg.Content
		}
	}
	return ""
}

type testSkillRepo struct {
	skills map[string]*skill.Skill
}

func (r *testSkillRepo) Summaries() []skill.Summary {
	if len(r.skills) == 0 {
		return nil
	}
	out := make([]skill.Summary, 0, len(r.skills))
	for _, sk := range r.skills {
		if sk == nil {
			continue
		}
		out = append(out, sk.Summary)
	}
	return out
}

func (r *testSkillRepo) Get(name string) (*skill.Skill, error) {
	if r == nil || r.skills == nil {
		return nil, errors.New("skill not found")
	}
	sk, ok := r.skills[name]
	if !ok || sk == nil {
		return nil, errors.New("skill not found")
	}
	return sk, nil
}

func (r *testSkillRepo) Path(name string) (string, error) {
	if _, err := r.Get(name); err != nil {
		return "", err
	}
	return "", nil
}

func TestMaybeCompactContextBeforeLLM_RebuildsRequestWithSummary(t *testing.T) {
	modelName := "compact-retry-model"
	model.RegisterModelContextWindow(modelName, 10000)

	baseSvc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, baseSvc.Close())
	})

	service := &summaryInjectingService{Service: baseSvc}
	longContent := strings.Repeat("history ", 2000)
	sess := &session.Session{
		Events: []event.Event{
			{
				RequestID: "req-old",
				Timestamp: time.Now().Add(-time.Hour),
				Response: &model.Response{
					Done: true,
					Choices: []model.Choice{{
						Message: model.NewUserMessage(longContent),
					}},
				},
			},
		},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(service),
		agent.WithInvocationMessage(model.NewUserMessage("current")),
		agent.WithInvocationRunOptions(agent.RunOptions{
			RequestID:                    "req-current",
			LatencyDiagnosticsEnabled:    true,
			LatencyDiagnosticsEmitEvents: true,
		}),
		agent.WithInvocationModel(&compactingModel{name: modelName}),
		agent.WithInvocationEventFilterKey("branch/test"),
	)

	f := New(
		[]flow.RequestProcessor{
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(true),
			),
		},
		nil,
		Options{
			EnableContextCompaction:         true,
			ContextCompactionThresholdRatio: 0.2,
		},
	)

	req := &model.Request{}
	rebuildPlan := f.preprocess(context.Background(), inv, req, nil)
	require.Len(t, req.Messages, 2)
	require.Contains(t, req.Messages[0].Content, longContent)

	eventChan := make(chan *event.Event, 2)
	rebuilt := f.maybeCompactContextBeforeLLM(
		context.Background(),
		inv,
		eventChan,
		req,
		rebuildPlan,
	)

	require.Equal(t, 1, service.Calls())
	require.NotSame(t, req, rebuilt)
	require.Len(t, rebuilt.Messages, 2)
	require.Equal(t, model.RoleSystem, rebuilt.Messages[0].Role)
	require.Contains(t, rebuilt.Messages[0].Content, "compressed history")
	require.Equal(t, "current", rebuilt.Messages[1].Content)
	require.Len(t, eventChan, 2)

	startEvent := <-eventChan
	startDiagnostic, ok, err := event.GetExtension[event.LatencyDiagnostic](
		startEvent,
		event.LatencyDiagnosticExtensionKey,
	)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, model.ObjectTypePreprocessingStatus, startEvent.Object)
	require.Equal(t, "context_compaction", startDiagnostic.Stage)
	require.Equal(t, "started", startDiagnostic.Status)

	doneEvent := <-eventChan
	doneDiagnostic, ok, err := event.GetExtension[event.LatencyDiagnostic](
		doneEvent,
		event.LatencyDiagnosticExtensionKey,
	)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "completed", doneDiagnostic.Status)
	require.NotNil(t, doneDiagnostic.Updated)
	require.True(t, *doneDiagnostic.Updated)
}

func TestMaybeCompactContextBeforeLLM_LogsPostCountError(t *testing.T) {
	modelName := "compact-retry-post-count-error"
	model.RegisterModelContextWindow(modelName, 10000)
	warningLogs := captureWarningLogs(t)
	service := &summaryInjectingService{}
	sess := &session.Session{Events: []event.Event{{
		RequestID: "req-old",
		Timestamp: time.Now().Add(-time.Hour),
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewUserMessage("history"),
			}},
		},
	}}}
	counter := &postRebuildFailingTokenCounter{}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(service),
		agent.WithInvocationMessage(model.NewUserMessage("current")),
		agent.WithInvocationModel(&compactingModel{name: modelName}),
	)
	f := New(
		[]flow.RequestProcessor{
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(true),
				processor.WithContextCompactionTokenCounter(counter),
			),
		},
		nil,
		Options{
			EnableContextCompaction:         true,
			ContextCompactionThresholdRatio: 0.2,
		},
	)
	req := &model.Request{}
	rebuildPlan := f.preprocess(context.Background(), inv, req, nil)

	rebuilt := f.maybeCompactContextBeforeLLM(
		context.Background(),
		inv,
		nil,
		req,
		rebuildPlan,
	)

	require.NotSame(t, req, rebuilt)
	require.Equal(t, 2, counter.rangeCalls)
	logged := warningLogs()
	require.Contains(t, logged, "outcome=post_count_error")
	require.Contains(t, logged, "post_request_tokens=-1")
	require.NotContains(t, logged, "outcome=success")
	binding := summaryview.BindingFromInvocation(inv)
	require.Contains(t, logged, fmt.Sprintf("summary_view_present=%t", binding.Present))
	require.Contains(t, logged, fmt.Sprintf("summary_view_bound=%t", binding.Bound))
	require.Contains(t, logged, fmt.Sprintf("summary_view_items=%d", binding.Items))
	require.Contains(t, logged, fmt.Sprintf("binding_reason=%s", binding.Reason))
}

func TestMaybeCompactContextBeforeLLM_SummarizesSanitizedOrphanToolCall(
	t *testing.T,
) {
	summaryModel := &mockModel{responses: []*model.Response{{
		Done: true,
		Choices: []model.Choice{{
			Message: model.NewAssistantMessage("compressed orphan history"),
		}},
	}}}
	service := inmemory.NewSessionService(inmemory.WithSummarizer(
		summary.NewSummarizer(
			summaryModel,
			summary.WithTokenThreshold(1),
			summary.WithPrompt("Conversation:\n{conversation_text}\n\nSummary:"),
		),
	))
	t.Cleanup(func() {
		require.NoError(t, service.Close())
	})

	ctx := context.Background()
	sess, err := service.CreateSession(ctx, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "orphan-compaction",
	}, nil)
	require.NoError(t, err)
	oldUser := event.New("inv-old", "user")
	oldUser.RequestID = "req-old"
	oldUser.Timestamp = time.Now().Add(-time.Hour)
	oldUser.Response = &model.Response{
		Done: true,
		Choices: []model.Choice{{
			Message: model.NewUserMessage(strings.Repeat("history ", 2000)),
		}},
	}
	require.NoError(t, service.AppendEvent(ctx, sess, oldUser))
	orphanCall := event.New("inv-old", "assistant")
	orphanCall.RequestID = "req-old"
	orphanCall.Timestamp = oldUser.Timestamp.Add(time.Second)
	orphanCall.Response = &model.Response{
		Done: true,
		Choices: []model.Choice{{Message: model.Message{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{{
				ID:   "call_orphan",
				Type: "function",
				Function: model.FunctionDefinitionParam{
					Name:      "shell",
					Arguments: []byte(`{"command":"pwd"}`),
				},
			}},
		}}},
	}
	require.NoError(t, service.AppendEvent(ctx, sess, orphanCall))

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(service),
		agent.WithInvocationMessage(model.NewUserMessage("current")),
		agent.WithInvocationRunOptions(agent.RunOptions{
			RequestID: "req-current",
		}),
		agent.WithInvocationModel(&compactingModel{
			name:   "orphan-compaction-model",
			window: 10000,
		}),
	)
	f := New(
		[]flow.RequestProcessor{
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(true),
			),
		},
		nil,
		Options{
			EnableContextCompaction:         true,
			ContextCompactionThresholdRatio: 0.2,
		},
	)

	req := &model.Request{}
	rebuildPlan := f.preprocess(ctx, inv, req, nil)
	view, ok := summaryview.Snapshot(inv)
	require.True(t, ok)
	require.True(t, view.Bound)
	require.Len(t, req.Messages, 3)
	require.Contains(t, req.Messages[1].Content, "orphan_tool_call")

	rebuilt := f.maybeCompactContextBeforeLLM(
		ctx,
		inv,
		nil,
		req,
		rebuildPlan,
	)

	require.NotSame(t, req, rebuilt)
	require.Len(t, rebuilt.Messages, 2)
	require.Contains(t, rebuilt.Messages[0].Content, "compressed orphan history")
	require.Equal(t, "current", rebuilt.Messages[1].Content)
	summaryRequest := summaryModel.LastRequest()
	require.NotNil(t, summaryRequest)
	require.Contains(t, summaryRequest.Messages[0].Content, "orphan_tool_call")
	sess.SummariesMu.RLock()
	storedSummary := sess.Summaries[""]
	sess.SummariesMu.RUnlock()
	require.NotNil(t, storedSummary)
	boundary := storedSummary.CutoffBoundary()
	require.NotNil(t, boundary)
	require.Equal(
		t,
		orphanCall.ID,
		boundary.LastEventID,
	)
}

func TestMaybeCompactContextBeforeLLM_PassesParentRequestForCacheSafeFork(t *testing.T) {
	modelName := "compact-retry-cache-safe-fork"
	model.RegisterModelContextWindow(modelName, 10000)

	baseSvc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, baseSvc.Close())
	})

	service := &contextCapturingSummaryService{Service: baseSvc}
	longContent := strings.Repeat("history ", 2000)
	sess := &session.Session{
		Events: []event.Event{
			{
				RequestID: "req-old",
				Timestamp: time.Now().Add(-time.Hour),
				Response: &model.Response{
					Done: true,
					Choices: []model.Choice{{
						Message: model.NewUserMessage(longContent),
					}},
				},
			},
		},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(service),
		agent.WithInvocationMessage(model.NewUserMessage("current")),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req-current"}),
		agent.WithInvocationModel(&compactingModel{name: modelName}),
		agent.WithInvocationEventFilterKey("branch/test"),
	)

	f := New(
		[]flow.RequestProcessor{
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(true),
			),
		},
		nil,
		Options{
			EnableContextCompaction:         true,
			ContextCompactionThresholdRatio: 0.2,
		},
	)

	req := &model.Request{}
	rebuildPlan := f.preprocess(context.Background(), inv, req, nil)
	rebuilt := f.maybeCompactContextBeforeLLM(
		context.Background(),
		inv,
		nil,
		req,
		rebuildPlan,
	)

	require.Equal(t, 1, service.Calls())
	require.Same(t, req, service.ParentRequest())
	require.NotSame(t, req, rebuilt)
}

func TestRunOneStep_CallLimitFinalizationParticipatesInContextBudget(
	t *testing.T,
) {
	baseSvc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, baseSvc.Close())
	})

	service := &contextCapturingSummaryService{Service: baseSvc}
	oldContent := strings.Repeat("h", 1995)
	sess := &session.Session{Events: []event.Event{{
		RequestID: "req-old",
		Timestamp: time.Now().Add(-time.Hour),
		Response: &model.Response{Done: true, Choices: []model.Choice{{
			Message: model.NewUserMessage(oldContent),
		}}},
	}}}
	modelStub := &mockModel{responses: []*model.Response{{
		Done: true,
		Choices: []model.Choice{{
			Message: model.NewAssistantMessage("final answer"),
		}},
	}}}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(service),
		agent.WithInvocationMessage(model.NewUserMessage("q")),
		agent.WithInvocationRunOptions(agent.NewRunOptions(
			agent.WithRequestID("req-current"),
			agent.WithModelContextWindow(4000),
		)),
		agent.WithInvocationModel(modelStub),
	)
	inv.MaxLLMCalls = 1
	instruction := strings.Repeat("f", 10)
	calllimit.Configure(inv, &instruction, nil)
	counter := model.NewSimpleTokenCounter(
		model.WithApproxRunesPerToken(1),
	)
	f := New(
		[]flow.RequestProcessor{
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(true),
				processor.WithContextCompactionTokenCounter(counter),
			),
		},
		nil,
		Options{
			EnableContextCompaction:         true,
			ContextCompactionThresholdRatio: 0.5,
		},
	)

	lastEvent, err := f.runOneStep(
		context.Background(),
		inv,
		make(chan *event.Event, 8),
	)

	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.Equal(t, 1, service.Calls())
	parent := service.ParentRequest()
	require.NotNil(t, parent)
	require.Len(t, parent.Messages, 2)
	require.Equal(t, oldContent, parent.Messages[0].Content)
	require.Equal(t, "q", parent.Messages[1].Content)
	baseTokens, err := counter.CountTokensRange(
		context.Background(),
		parent.Messages,
		0,
		len(parent.Messages),
	)
	require.NoError(t, err)
	require.Less(t, baseTokens, 2000)
	budgetMessages := append(
		append([]model.Message(nil), parent.Messages...),
		model.NewUserMessage(instruction),
	)
	budgetTokens, err := counter.CountTokensRange(
		context.Background(),
		budgetMessages,
		0,
		len(budgetMessages),
	)
	require.NoError(t, err)
	require.GreaterOrEqual(t, budgetTokens, 2000)

	providerRequest := modelStub.LastRequest()
	require.NotNil(t, providerRequest)
	require.Len(t, providerRequest.Messages, 3)
	require.Contains(t, providerRequest.Messages[0].Content, "compressed with captured parent")
	require.Equal(t, "q", providerRequest.Messages[1].Content)
	require.Equal(t, instruction, providerRequest.Messages[2].Content)
}

func TestRunOneStep_CompactionCountsOnlyVisibleFinalizationTools(t *testing.T) {
	const threshold = contextCompactionMinTokens
	const window = 2 * threshold
	for _, tc := range []struct {
		name          string
		history       string
		schemaSize    int
		normal        bool
		toolLimit     bool
		preserve      bool
		wantSummaries int
	}{
		{name: "normal", history: "short", schemaSize: threshold, normal: true, wantSummaries: 1},
		{name: "omit", history: "short", schemaSize: threshold},
		{name: "preserve", history: "short", schemaSize: threshold, preserve: true, wantSummaries: 1},
		{
			name: "oversized omitted tool cannot block summary", history: strings.Repeat("h", window),
			schemaSize: window, toolLimit: true, wantSummaries: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &contextCapturingSummaryService{Service: inmemory.NewSessionService()}
			t.Cleanup(func() { require.NoError(t, svc.Close()) })
			sess := &session.Session{Events: []event.Event{{
				RequestID: "old", Timestamp: time.Now().Add(-time.Hour),
				Response: &model.Response{Done: true, Choices: []model.Choice{{
					Message: model.NewUserMessage(tc.history),
				}}},
			}}}
			stub := &mockModel{responses: []*model.Response{windowResponse(1)}}
			var m model.Model = stub
			if tc.preserve {
				m = &preservingFinalizationModel{stub}
			}
			lookup := &finalizationDeclarationTool{&tool.Declaration{
				Name: "lookup", Description: strings.Repeat("x", tc.schemaSize),
			}}
			inv := agent.NewInvocation(
				agent.WithInvocationAgent(&minimalAgent{tools: []tool.Tool{lookup}}),
				agent.WithInvocationModel(m),
				agent.WithInvocationSession(sess),
				agent.WithInvocationSessionService(svc),
				agent.WithInvocationMessage(model.NewUserMessage("q")),
				agent.WithInvocationRunOptions(agent.NewRunOptions(
					agent.WithRequestID("current"), agent.WithModelContextWindow(window),
				)),
			)
			instruction := "finish"
			if tc.toolLimit {
				calllimit.Configure(inv, nil, &instruction)
				calllimit.ScheduleToolFinalization(inv)
			} else if !tc.normal {
				inv.MaxLLMCalls = 1
				calllimit.Configure(inv, &instruction, nil)
			}
			var visible bool
			callbacks := model.NewCallbacks()
			callbacks.RegisterBeforeModel(func(_ context.Context, req *model.Request) (*model.Response, error) {
				_, visible = req.Tools["lookup"]
				return nil, nil
			})
			f := newFinalizationCompactionFlow(callbacks)
			_, err := f.runOneStep(context.Background(), inv, make(chan *event.Event, 8))
			require.NoError(t, err)
			req := stub.LastRequest()
			require.NotNil(t, req)
			if !tc.normal {
				require.Equal(t, instruction, req.Messages[len(req.Messages)-1].Content)
			}
			require.Equal(t, tc.normal || tc.preserve, visible)
			require.Equal(t, tc.wantSummaries, svc.Calls())
			if tc.wantSummaries > 0 {
				require.Contains(t, svc.ParentRequest().Tools, "lookup")
			}
		})
	}
}

func newFinalizationCompactionFlow(callbacks *model.Callbacks) *Flow {
	counter := model.NewSimpleTokenCounter(model.WithApproxRunesPerToken(1))
	return New([]flow.RequestProcessor{
		processor.NewContentRequestProcessor(
			processor.WithAddSessionSummary(true),
			processor.WithContextCompactionTokenCounter(counter),
		),
	}, nil, Options{
		EnableContextCompaction:         true,
		ContextCompactionThresholdRatio: 0.5,
		ModelCallbacks:                  callbacks,
	})
}

func TestMaybeCompactContextBeforeLLM_SkipsWithoutSummaryAwareProcessor(t *testing.T) {
	modelName := "compact-retry-no-summary"
	model.RegisterModelContextWindow(modelName, 10000)

	baseSvc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, baseSvc.Close())
	})

	service := &summaryInjectingService{Service: baseSvc}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{}),
		agent.WithInvocationSessionService(service),
		agent.WithInvocationModel(&compactingModel{name: modelName}),
	)

	f := New(
		[]flow.RequestProcessor{
			&seedMessagesRequestProcessor{
				messages: []model.Message{
					model.NewUserMessage(strings.Repeat("payload ", 2000)),
				},
			},
		},
		nil,
		Options{
			EnableContextCompaction:         true,
			ContextCompactionThresholdRatio: 0.2,
		},
	)

	req := &model.Request{}
	rebuildPlan := f.preprocess(context.Background(), inv, req, nil)
	rebuilt := f.maybeCompactContextBeforeLLM(
		context.Background(),
		inv,
		nil,
		req,
		rebuildPlan,
	)

	require.Equal(t, 0, service.Calls())
	require.Same(t, req, rebuilt)
}

func TestMaybeCompactContextBeforeLLM_SkipsWhenSummaryInjectionDisabled(t *testing.T) {
	modelName := "compact-retry-summary-disabled"
	model.RegisterModelContextWindow(modelName, 10000)

	baseSvc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, baseSvc.Close())
	})

	service := &summaryInjectingService{Service: baseSvc}
	longContent := strings.Repeat("history ", 2000)
	sess := &session.Session{
		Events: []event.Event{
			{
				RequestID: "req-old",
				Timestamp: time.Now().Add(-time.Hour),
				Response: &model.Response{
					Done: true,
					Choices: []model.Choice{{
						Message: model.NewUserMessage(longContent),
					}},
				},
			},
		},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(service),
		agent.WithInvocationMessage(model.NewUserMessage("current")),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req-current"}),
		agent.WithInvocationModel(&compactingModel{name: modelName}),
		agent.WithInvocationEventFilterKey("branch/test"),
	)

	f := New(
		[]flow.RequestProcessor{
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(false),
				processor.WithEnableContextCompaction(true),
				processor.WithContextCompactionToolResultMaxTokens(10),
			),
		},
		nil,
		Options{
			EnableContextCompaction:         true,
			ContextCompactionThresholdRatio: 0.2,
		},
	)

	req := &model.Request{}
	rebuildPlan := f.preprocess(context.Background(), inv, req, nil)

	rebuilt := f.maybeCompactContextBeforeLLM(
		context.Background(),
		inv,
		nil,
		req,
		rebuildPlan,
	)

	require.Equal(t, 0, service.Calls())
	require.Same(t, req, rebuilt)
}

func TestMaybeCompactContextBeforeLLM_SkipsWhenSummaryRefreshFails(t *testing.T) {
	modelName := "compact-retry-summary-error"
	model.RegisterModelContextWindow(modelName, 10000)
	const sensitiveErrorText = "sensitive summary provider content"
	warningLogs := captureWarningLogs(t)

	baseSvc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, baseSvc.Close())
	})

	service := &summaryFailingService{
		Service: baseSvc,
		err:     errors.New(sensitiveErrorText),
	}
	longContent := strings.Repeat("history ", 2000)
	sess := &session.Session{
		Events: []event.Event{
			{
				RequestID: "req-old",
				Timestamp: time.Now().Add(-time.Hour),
				Response: &model.Response{
					Done: true,
					Choices: []model.Choice{{
						Message: model.NewUserMessage(longContent),
					}},
				},
			},
		},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(service),
		agent.WithInvocationMessage(model.NewUserMessage("current")),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req-current"}),
		agent.WithInvocationModel(&compactingModel{name: modelName}),
		agent.WithInvocationEventFilterKey("branch/test"),
	)

	f := New(
		[]flow.RequestProcessor{
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(true),
			),
		},
		nil,
		Options{
			EnableContextCompaction:         true,
			ContextCompactionThresholdRatio: 0.2,
		},
	)

	req := &model.Request{}
	rebuildPlan := f.preprocess(context.Background(), inv, req, nil)

	rebuilt := f.maybeCompactContextBeforeLLM(
		context.Background(),
		inv,
		nil,
		req,
		rebuildPlan,
	)

	require.Equal(t, 1, service.Calls())
	require.Same(t, req, rebuilt)
	logged := warningLogs()
	require.Contains(t, logged, "outcome=summary_error")
	require.Contains(t, logged, "schema_version=1")
	require.Contains(t, logged, `filter_key="branch/test"`)
	require.Contains(t, logged, "filter_key_truncated=false")
	require.NotContains(t, logged, sensitiveErrorText)
	require.NotContains(t, logged, "post_request_tokens=0")
}

func TestRunContextCompactionLogsRebuildUnavailable(t *testing.T) {
	warningLogs := captureWarningLogs(t)
	service := &summaryInjectingService{}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{}),
		agent.WithInvocationSessionService(service),
	)
	req := &model.Request{Messages: []model.Message{
		model.NewSystemMessage("stable"),
		model.NewUserMessage("history"),
		model.NewUserMessage("current"),
	}}
	decision := contextCompactionDecision{
		shouldCompact: true,
		tokenCount:    3000,
		threshold:     2000,
		contextWindow: 4000,
	}

	rebuilt := new(Flow).runContextCompaction(
		context.Background(),
		inv,
		nil,
		req,
		&contextCompactionRebuildPlan{},
		decision,
	)

	require.Same(t, req, rebuilt)
	logged := warningLogs()
	require.Contains(t, logged, "outcome=rebuild_unavailable")
	require.Contains(t, logged, "schema_version=1")
	require.Contains(t, logged, `filter_key=""`)
	require.Contains(t, logged, "filter_key_truncated=false")
	require.Contains(t, logged, "post_request_tokens=3000")
	require.Contains(t, logged, "binding_reason=absent")
}

// TestRunContextCompactionReportsBindingReason proves the compaction record
// names the stage that broke the model-visible binding. A bare
// summary_view_bound=false cannot be traced back to a cause after the fact.
func TestRunContextCompactionReportsBindingReason(t *testing.T) {
	warningLogs := captureWarningLogs(t)
	service := &summaryInjectingService{}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{}),
		agent.WithInvocationSessionService(service),
	)
	req := &model.Request{Messages: []model.Message{
		model.NewSystemMessage("stable"),
		model.NewUserMessage("history"),
	}}
	summaryview.AttachProjection(inv, &summaryview.View{
		SessionID:            "session",
		ContentRequestLength: 2,
		Items: []summaryview.Item{{
			Message:      model.NewUserMessage("history"),
			RequestIndex: 1,
		}},
	})
	// Provider-side token tailoring rewrote the request for the previous
	// model call, so the projection is no longer proof of visibility.
	summaryview.InvalidateBinding(inv)

	new(Flow).runContextCompaction(
		context.Background(),
		inv,
		nil,
		req,
		&contextCompactionRebuildPlan{},
		contextCompactionDecision{
			shouldCompact: true,
			tokenCount:    3000,
			threshold:     2000,
			contextWindow: 4000,
		},
	)

	logged := warningLogs()
	require.Contains(t, logged, "summary_view_present=true")
	require.Contains(t, logged, "summary_view_bound=false")
	require.Contains(t, logged,
		"binding_reason="+summaryview.BindingReasonInvalidated)
}

// TestMaybeCompactContextBeforeLLM_SuccessLogsPostFinalizeBinding proves the
// success record reads the invocation binding after rebuild Finalize, not the
// snapshot frozen before summarization.
func TestMaybeCompactContextBeforeLLM_SuccessLogsPostFinalizeBinding(t *testing.T) {
	modelName := "compact-success-post-finalize-binding"
	model.RegisterModelContextWindow(modelName, 10000)
	infoLogs := captureInfoLogs(t)
	warningLogs := captureWarningLogs(t)

	baseSvc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, baseSvc.Close())
	})

	service := &summaryInjectingService{Service: baseSvc}
	longContent := strings.Repeat("history ", 2000)
	sess := &session.Session{
		Events: []event.Event{{
			RequestID: "req-old",
			Timestamp: time.Now().Add(-time.Hour),
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewUserMessage(longContent),
				}},
			},
		}},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(service),
		agent.WithInvocationMessage(model.NewUserMessage("current")),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req-current"}),
		agent.WithInvocationModel(&compactingModel{name: modelName}),
		agent.WithInvocationEventFilterKey("branch/test"),
	)

	f := New(
		[]flow.RequestProcessor{
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(true),
			),
		},
		nil,
		Options{
			EnableContextCompaction:         true,
			ContextCompactionThresholdRatio: 0.2,
		},
	)

	req := &model.Request{}
	rebuildPlan := f.preprocess(context.Background(), inv, req, nil)
	summaryview.InvalidateBinding(inv)
	preBinding := summaryview.BindingFromInvocation(inv)
	require.False(t, preBinding.Bound)
	require.Equal(t, summaryview.BindingReasonInvalidated, preBinding.Reason)

	rebuilt := f.maybeCompactContextBeforeLLM(
		context.Background(),
		inv,
		nil,
		req,
		rebuildPlan,
	)

	require.NotSame(t, req, rebuilt)
	postBinding := summaryview.BindingFromInvocation(inv)
	require.True(t, postBinding.Bound)
	require.Equal(t, summaryview.BindingReasonBound, postBinding.Reason)
	require.NotEqual(t, preBinding.Reason, postBinding.Reason)

	logged := infoLogs()
	require.Contains(t, logged, "outcome=success")
	require.Contains(t, logged, "summary_view_bound=true")
	require.Contains(t, logged,
		"binding_reason="+summaryview.BindingReasonBound)
	require.Contains(t, logged,
		fmt.Sprintf("summary_view_items=%d", postBinding.Items))
	require.NotContains(t, logged,
		"binding_reason="+summaryview.BindingReasonInvalidated)
	require.Empty(t, warningLogs())
}

func TestMaybeCompactContextBeforeLLM_RebuildsWithoutReplayingEarlierProcessors(t *testing.T) {
	modelName := "compact-retry-safe-rebuild"
	model.RegisterModelContextWindow(modelName, 10000)

	baseSvc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, baseSvc.Close())
	})

	service := &summaryInjectingService{Service: baseSvc}
	prefixProcessor := &countingRequestProcessor{
		messages: []model.Message{model.NewSystemMessage("prefix guidance")},
	}
	longContent := strings.Repeat("history ", 2000)
	sess := &session.Session{
		Events: []event.Event{{
			RequestID: "req-old",
			Timestamp: time.Now().Add(-time.Hour),
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewUserMessage(longContent),
				}},
			},
		}},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(service),
		agent.WithInvocationMessage(model.NewUserMessage("current")),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req-current"}),
		agent.WithInvocationModel(&compactingModel{name: modelName}),
		agent.WithInvocationEventFilterKey("branch/test"),
	)

	f := New(
		[]flow.RequestProcessor{
			prefixProcessor,
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(true),
			),
			processor.NewTimeRequestProcessor(
				processor.WithAddCurrentTime(true),
			),
		},
		nil,
		Options{
			EnableContextCompaction:         true,
			ContextCompactionThresholdRatio: 0.2,
		},
	)

	req := &model.Request{}
	rebuildPlan := f.preprocess(context.Background(), inv, req, nil)
	require.Equal(t, 1, prefixProcessor.Calls())

	rebuilt := f.maybeCompactContextBeforeLLM(
		context.Background(),
		inv,
		nil,
		req,
		rebuildPlan,
	)

	require.Equal(t, 1, prefixProcessor.Calls())
	require.Equal(t, 1, service.Calls())
	require.NotSame(t, req, rebuilt)
	require.Contains(t, rebuilt.Messages[0].Content, "prefix guidance")
	require.Contains(t, rebuilt.Messages[0].Content, "compressed history")
	require.Contains(t, rebuilt.Messages[0].Content, "The current date is:")
	require.Equal(t, "current", rebuilt.Messages[len(rebuilt.Messages)-1].Content)
}

func TestMaybeCompactContextBeforeLLM_SkipsWhenUnsafeTailProcessorPresent(t *testing.T) {
	modelName := "compact-retry-unsafe-tail"
	model.RegisterModelContextWindow(modelName, 10000)

	baseSvc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, baseSvc.Close())
	})

	service := &summaryInjectingService{Service: baseSvc}
	longContent := strings.Repeat("history ", 2000)
	sess := &session.Session{
		Events: []event.Event{{
			RequestID: "req-old",
			Timestamp: time.Now().Add(-time.Hour),
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewUserMessage(longContent),
				}},
			},
		}},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(service),
		agent.WithInvocationMessage(model.NewUserMessage("current")),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req-current"}),
		agent.WithInvocationModel(&compactingModel{name: modelName}),
		agent.WithInvocationEventFilterKey("branch/test"),
	)

	f := New(
		[]flow.RequestProcessor{
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(true),
			),
			&unsafeTailRequestProcessor{},
		},
		nil,
		Options{
			EnableContextCompaction:         true,
			ContextCompactionThresholdRatio: 0.2,
		},
	)

	req := &model.Request{}
	rebuildPlan := f.preprocess(context.Background(), inv, req, nil)
	require.Nil(t, rebuildPlan)

	rebuilt := f.maybeCompactContextBeforeLLM(
		context.Background(),
		inv,
		nil,
		req,
		rebuildPlan,
	)

	require.Equal(t, 0, service.Calls())
	require.Same(t, req, rebuilt)
}

func TestMaybeCompactContextBeforeLLM_RebuildsAfterPartialSummaryFailure(t *testing.T) {
	modelName := "compact-retry-partial-summary-error"
	model.RegisterModelContextWindow(modelName, 10000)
	warningLogs := captureWarningLogs(t)

	baseSvc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, baseSvc.Close())
	})

	service := &summaryPartialFailureService{
		Service: baseSvc,
		err:     context.DeadlineExceeded,
	}
	longContent := strings.Repeat("history ", 2000)
	sess := &session.Session{
		Events: []event.Event{{
			RequestID: "req-old",
			Timestamp: time.Now().Add(-time.Hour),
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewUserMessage(longContent),
				}},
			},
		}},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(service),
		agent.WithInvocationMessage(model.NewUserMessage("current")),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req-current"}),
		agent.WithInvocationModel(&compactingModel{name: modelName}),
		agent.WithInvocationEventFilterKey("branch/test"),
	)

	f := New(
		[]flow.RequestProcessor{
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(true),
			),
		},
		nil,
		Options{
			EnableContextCompaction:         true,
			ContextCompactionThresholdRatio: 0.2,
		},
	)

	req := &model.Request{}
	rebuildPlan := f.preprocess(context.Background(), inv, req, nil)
	summaryview.InvalidateBinding(inv)
	preBinding := summaryview.BindingFromInvocation(inv)
	require.False(t, preBinding.Bound)
	require.Equal(t, summaryview.BindingReasonInvalidated, preBinding.Reason)

	rebuilt := f.maybeCompactContextBeforeLLM(
		context.Background(),
		inv,
		nil,
		req,
		rebuildPlan,
	)

	require.Equal(t, 1, service.Calls())
	require.NotSame(t, req, rebuilt)
	require.Contains(t, rebuilt.Messages[0].Content, "compressed despite persistence failure")
	require.Equal(t, "current", rebuilt.Messages[1].Content)

	postBinding := summaryview.BindingFromInvocation(inv)
	require.True(t, postBinding.Bound)
	require.Equal(t, summaryview.BindingReasonBound, postBinding.Reason)
	logged := warningLogs()
	require.Contains(t, logged, "outcome=persistence_error")
	require.Contains(t, logged, "summary_view_bound=true")
	require.Contains(t, logged,
		"binding_reason="+summaryview.BindingReasonBound)
	require.NotContains(t, logged,
		"binding_reason="+summaryview.BindingReasonInvalidated)
}

func TestMaybeCompactContextBeforeLLM_RebuildPreservesPreContentRequestState(
	t *testing.T,
) {
	modelName := "compact-retry-preserve-request-state"
	model.RegisterModelContextWindow(modelName, 10000)

	baseSvc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, baseSvc.Close())
	})

	service := &summaryInjectingService{Service: baseSvc}
	tailProcessor := &toolsCheckingTailRequestProcessor{}
	longContent := strings.Repeat("history ", 2000)
	sess := &session.Session{
		Events: []event.Event{{
			RequestID: "req-old",
			Timestamp: time.Now().Add(-time.Hour),
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewUserMessage(longContent),
				}},
			},
		}},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(service),
		agent.WithInvocationMessage(model.NewUserMessage("current")),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req-current"}),
		agent.WithInvocationModel(&compactingModel{name: modelName}),
		agent.WithInvocationEventFilterKey("branch/test"),
	)

	f := New(
		[]flow.RequestProcessor{
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(true),
			),
			tailProcessor,
		},
		nil,
		Options{
			EnableContextCompaction:         true,
			ContextCompactionThresholdRatio: 0.2,
		},
	)

	req := &model.Request{
		GenerationConfig: model.GenerationConfig{
			Stop: []string{"DONE"},
		},
		StructuredOutput: &model.StructuredOutput{
			Type: model.StructuredOutputJSONSchema,
			JSONSchema: &model.JSONSchemaConfig{
				Name:   "result",
				Schema: map[string]any{"type": "object"},
			},
		},
	}
	rebuildPlan := f.preprocess(context.Background(), inv, req, nil)

	rebuilt := f.maybeCompactContextBeforeLLM(
		context.Background(),
		inv,
		nil,
		req,
		rebuildPlan,
	)

	require.Equal(t, 1, service.Calls())
	require.NotSame(t, req, rebuilt)
	require.False(t, tailProcessor.sawNilTools)
	require.Equal(t, []string{"DONE"}, tailProcessor.sawStop)
	require.True(t, tailProcessor.sawStructuredOutput)
	require.Equal(t, []string{"DONE"}, rebuilt.Stop)
	require.NotNil(t, rebuilt.StructuredOutput)
	require.Equal(t, "result", rebuilt.StructuredOutput.JSONSchema.Name)
	require.Equal(
		t,
		"object",
		rebuilt.StructuredOutput.JSONSchema.Schema["type"],
	)
}

func TestMaybeCompactContextBeforeLLM_RebuildsWithSkillsToolResultTailWhenSafe(
	t *testing.T,
) {
	modelName := "compact-retry-skills-tail-safe"
	model.RegisterModelContextWindow(modelName, 10000)

	baseSvc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, baseSvc.Close())
	})

	service := &summaryInjectingService{Service: baseSvc}
	repo := &testSkillRepo{
		skills: map[string]*skill.Skill{
			"calc": {
				Summary: skill.Summary{Name: "calc", Description: "math"},
				Body:    "calculator skill body",
			},
		},
	}
	longContent := strings.Repeat("history ", 2000)
	sess := &session.Session{
		State: session.StateMap{
			skill.LoadedKey("tester", "calc"): []byte("1"),
		},
		Events: []event.Event{{
			RequestID: "req-old",
			Timestamp: time.Now().Add(-time.Hour),
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewUserMessage(longContent),
				}},
			},
		}},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(service),
		agent.WithInvocationMessage(model.NewUserMessage("current")),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req-current"}),
		agent.WithInvocationModel(&compactingModel{name: modelName}),
		agent.WithInvocationEventFilterKey("branch/test"),
	)
	inv.AgentName = "tester"

	f := New(
		[]flow.RequestProcessor{
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(true),
			),
			processor.NewSkillsToolResultRequestProcessor(
				repo,
				processor.WithSkillsToolResultLoadMode(processor.SkillLoadModeTurn),
			),
		},
		nil,
		Options{
			EnableContextCompaction:         true,
			ContextCompactionThresholdRatio: 0.2,
		},
	)

	req := &model.Request{
		Messages: []model.Message{
			{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					Type: "function",
					ID:   "tc1",
					Function: model.FunctionDefinitionParam{
						Name:      "skill_load",
						Arguments: []byte(`{"skill":"calc"}`),
					},
				}},
			},
			{
				Role:     model.RoleTool,
				ToolName: "skill_load",
				ToolID:   "tc1",
				Content:  "loaded: calc",
			},
		},
	}
	rebuildPlan := f.preprocess(context.Background(), inv, req, nil)
	require.NotNil(t, rebuildPlan)

	rebuilt := f.maybeCompactContextBeforeLLM(
		context.Background(),
		inv,
		nil,
		req,
		rebuildPlan,
	)

	require.Equal(t, 1, service.Calls())
	require.NotSame(t, req, rebuilt)
	require.Len(t, rebuildPlan.tailProcessors, 1)
	var rebuiltToolContent string
	for _, msg := range rebuilt.Messages {
		if msg.Role == model.RoleTool && msg.ToolName == "skill_load" {
			rebuiltToolContent = msg.Content
			break
		}
	}
	require.Contains(t, rebuiltToolContent, "[Loaded] calc")
	require.Contains(t, rebuiltToolContent, "calculator skill body")
}

func TestPreprocess_SkipsSkillsToolResultTailWhenLoadModeOnceIsActive(
	t *testing.T,
) {
	repo := &testSkillRepo{
		skills: map[string]*skill.Skill{
			"calc": {
				Summary: skill.Summary{Name: "calc"},
				Body:    "calculator skill body",
			},
		},
	}
	inv := &agent.Invocation{
		AgentName: "tester",
		Session: &session.Session{
			State: session.StateMap{
				skill.LoadedKey("tester", "calc"): []byte("1"),
			},
		},
	}

	f := New(
		[]flow.RequestProcessor{
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(true),
			),
			processor.NewSkillsToolResultRequestProcessor(
				repo,
				processor.WithSkillsToolResultLoadMode(processor.SkillLoadModeOnce),
			),
		},
		nil,
		Options{EnableContextCompaction: true},
	)

	rebuildPlan := f.preprocess(context.Background(), inv, &model.Request{}, nil)
	require.Nil(t, rebuildPlan)
}

func TestMaybeCompactContextBeforeLLM_InitialGuards(t *testing.T) {
	f := New(
		[]flow.RequestProcessor{
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(true),
			),
		},
		nil,
		Options{
			EnableContextCompaction:         true,
			ContextCompactionThresholdRatio: 0.2,
		},
	)

	req := &model.Request{Messages: []model.Message{model.NewUserMessage("hello")}}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{}),
		agent.WithInvocationSessionService(inmemory.NewSessionService()),
	)
	t.Cleanup(func() {
		require.NoError(t, inv.SessionService.Close())
	})

	require.Nil(t, f.maybeCompactContextBeforeLLM(
		context.Background(),
		inv,
		nil,
		nil,
		nil,
	))

	disabled := New(
		f.requestProcessors,
		nil,
		Options{EnableContextCompaction: false},
	)
	require.Same(t, req, disabled.maybeCompactContextBeforeLLM(
		context.Background(),
		inv,
		nil,
		req,
		nil,
	))
	require.Same(t, req, f.maybeCompactContextBeforeLLM(
		context.Background(),
		nil,
		nil,
		req,
		nil,
	))
	require.Same(t, req, f.maybeCompactContextBeforeLLM(
		context.Background(),
		agent.NewInvocation(
			agent.WithInvocationSessionService(inmemory.NewSessionService()),
		),
		nil,
		req,
		nil,
	))
	require.Same(t, req, f.maybeCompactContextBeforeLLM(
		context.Background(),
		agent.NewInvocation(
			agent.WithInvocationSession(&session.Session{}),
		),
		nil,
		req,
		nil,
	))
}

func TestRebuildRequestForContextCompaction_PopulatesFilteredTools(t *testing.T) {
	tailProcessor := &toolsCheckingTailRequestProcessor{}
	f := New(
		[]flow.RequestProcessor{
			processor.NewContentRequestProcessor(
				processor.WithAddSessionSummary(true),
			),
			tailProcessor,
		},
		nil,
		Options{EnableContextCompaction: true},
	)
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&minimalAgent{
			tools: []tool.Tool{
				&mockLongRunnerTool{name: "search"},
			},
		}),
		agent.WithInvocationSession(&session.Session{}),
	)

	require.Nil(t, f.rebuildRequestForContextCompaction(
		context.Background(),
		inv,
		nil,
	))

	req := &model.Request{}
	rebuildPlan := f.preprocess(context.Background(), inv, req, nil)
	require.NotNil(t, rebuildPlan)
	require.Contains(t, rebuildPlan.beforeContent.Tools, "search")

	rebuilt := f.rebuildRequestForContextCompaction(
		context.Background(),
		inv,
		rebuildPlan,
	)

	require.NotNil(t, rebuilt)
	require.False(t, tailProcessor.sawNilTools)
	require.Contains(t, rebuilt.Tools, "search")
}

func TestRebuildRequestForContextCompaction_ContentSeesSessionLoadTool(
	t *testing.T,
) {
	svc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, svc.Close())
	})
	toolPayload := strings.Repeat("payload ", 128)
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&minimalAgent{
			tools: []tool.Tool{
				&mockLongRunnerTool{name: "worker"},
				&mockLongRunnerTool{name: "session_load"},
			},
		}),
		agent.WithInvocationSession(toolResultRecoverySession(toolPayload)),
		agent.WithInvocationSessionService(svc),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req-current"}),
	)
	contentProcessor := processor.NewContentRequestProcessor(
		processor.WithAddSessionSummary(true),
		processor.WithEnableContextCompaction(true),
		processor.WithContextCompactionKeepRecentRequests(0),
		processor.WithContextCompactionToolResultMaxTokens(1),
	)
	f := New(
		[]flow.RequestProcessor{
			contentProcessor,
		},
		nil,
		Options{EnableContextCompaction: true},
	)
	req := &model.Request{}
	rebuildPlan := f.preprocess(context.Background(), inv, req, nil)
	require.NotNil(t, rebuildPlan)
	require.Contains(t, rebuildPlan.beforeContent.Tools, "session_load")

	rebuilt := f.rebuildRequestForContextCompaction(
		context.Background(),
		inv,
		rebuildPlan,
	)

	require.NotNil(t, rebuilt)
	require.Contains(t, rebuilt.Tools, "session_load")
	compactedToolResult := toolResultContent(rebuilt.Messages, "call_1")
	require.Contains(t, compactedToolResult, "Use session_load")
	require.Contains(t, compactedToolResult, "event_id: tool-result-event")
	require.NotContains(t, compactedToolResult, toolPayload)
}

func TestRebuildRequestForContextCompaction_PreservesPreContentToolMutation(
	t *testing.T,
) {
	svc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, svc.Close())
	})
	toolPayload := strings.Repeat("payload ", 128)
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&minimalAgent{
			tools: []tool.Tool{
				&mockLongRunnerTool{name: "worker"},
				&mockLongRunnerTool{name: "session_load"},
			},
		}),
		agent.WithInvocationSession(toolResultRecoverySession(toolPayload)),
		agent.WithInvocationSessionService(svc),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req-current"}),
	)
	contentProcessor := processor.NewContentRequestProcessor(
		processor.WithAddSessionSummary(true),
		processor.WithEnableContextCompaction(true),
		processor.WithContextCompactionKeepRecentRequests(0),
		processor.WithContextCompactionToolResultMaxTokens(1),
	)
	f := New(
		[]flow.RequestProcessor{
			&sessionLoadDeletingRequestProcessor{},
			contentProcessor,
		},
		nil,
		Options{EnableContextCompaction: true},
	)
	req := &model.Request{}
	rebuildPlan := f.preprocess(context.Background(), inv, req, nil)
	require.NotNil(t, rebuildPlan)
	require.NotContains(t, req.Tools, "session_load")
	require.NotContains(t, rebuildPlan.beforeContent.Tools, "session_load")

	rebuilt := f.rebuildRequestForContextCompaction(
		context.Background(),
		inv,
		rebuildPlan,
	)

	require.NotNil(t, rebuilt)
	require.NotContains(t, rebuilt.Tools, "session_load")
	compactedToolResult := toolResultContent(rebuilt.Messages, "call_1")
	require.NotContains(t, compactedToolResult, "Use session_load")
	require.Contains(t, compactedToolResult, "read-only or idempotent")
	require.Contains(t, compactedToolResult, "event_id: tool-result-event")
	require.NotContains(t, compactedToolResult, toolPayload)
}

func TestSupportsSyncSummaryRetry(t *testing.T) {
	tests := []struct {
		name       string
		processors []flow.RequestProcessor
		want       bool
	}{
		{
			name: "summary aware content processor",
			processors: []flow.RequestProcessor{
				processor.NewContentRequestProcessor(
					processor.WithAddSessionSummary(true),
				),
			},
			want: true,
		},
		{
			name: "summary disabled",
			processors: []flow.RequestProcessor{
				processor.NewContentRequestProcessor(
					processor.WithAddSessionSummary(false),
				),
			},
			want: false,
		},
		{
			name: "non all timeline filter",
			processors: []flow.RequestProcessor{
				processor.NewContentRequestProcessor(
					processor.WithAddSessionSummary(true),
					processor.WithTimelineFilterMode(processor.TimelineFilterCurrentRequest),
				),
			},
			want: false,
		},
		{
			name: "non content processor",
			processors: []flow.RequestProcessor{
				&seedMessagesRequestProcessor{
					messages: []model.Message{model.NewUserMessage("hello")},
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := New(tt.processors, nil, Options{})
			require.Equal(t, tt.want, f.supportsSyncSummaryRetry())
		})
	}
}

func TestNormalizeContextCompactionThresholdRatio(t *testing.T) {
	require.Equal(t, defaultContextCompactionThresholdRatio,
		normalizeContextCompactionThresholdRatio(0))
	require.Equal(t, defaultContextCompactionThresholdRatio,
		normalizeContextCompactionThresholdRatio(1.5))
	require.Equal(t, defaultContextCompactionThresholdRatio,
		normalizeContextCompactionThresholdRatio(-0.1))
	require.Equal(t, 0.5, normalizeContextCompactionThresholdRatio(0.5))
}

func TestContextCompactionThreshold(t *testing.T) {
	t.Run("reports minimum token clamp", func(t *testing.T) {
		threshold, basis := contextCompactionThresholdForWindow(10000, 0.1)
		require.Equal(t, 2000, threshold)
		require.Equal(
			t,
			contextCompactionThresholdBasisMinimumTokens,
			basis,
		)
	})

	t.Run("caps to small model window", func(t *testing.T) {
		const modelName = "compact-threshold-small-window"
		model.RegisterModelContextWindow(modelName, 1024)

		inv := agent.NewInvocation(
			agent.WithInvocationModel(&compactingModel{name: modelName}),
		)
		require.Equal(t, 1024, contextCompactionThreshold(inv, 0.1))
		_, basis := contextCompactionThresholdForWindow(1024, 0.1)
		require.Equal(
			t,
			contextCompactionThresholdBasisContextWindow,
			basis,
		)
	})

	t.Run("uses fallback window for unknown model", func(t *testing.T) {
		inv := agent.NewInvocation(
			agent.WithInvocationModel(&compactingModel{name: "compact-threshold-unknown"}),
		)
		require.Equal(t, 5734, contextCompactionThreshold(inv, 0))
	})

	t.Run("uses model instance window", func(t *testing.T) {
		inv := agent.NewInvocation(
			agent.WithInvocationModel(&compactingModel{
				name:   "compact-threshold-instance",
				window: 40000,
			}),
		)
		require.Equal(t, 20000, contextCompactionThreshold(inv, 0.5))
	})

	t.Run("run option overrides model instance window", func(t *testing.T) {
		inv := agent.NewInvocation(
			agent.WithInvocationModel(&compactingModel{
				name:   "compact-threshold-run-option",
				window: 40000,
			}),
			agent.WithInvocationRunOptions(
				agent.NewRunOptions(agent.WithModelContextWindow(10000)),
			),
		)
		require.Equal(t, 5000, contextCompactionThreshold(inv, 0.5))
	})
}

func TestShouldSyncCompactContext(t *testing.T) {
	const modelName = "compact-threshold-sync"
	model.RegisterModelContextWindow(modelName, 1024)

	inv := agent.NewInvocation(
		agent.WithInvocationModel(&compactingModel{name: modelName}),
	)

	require.False(t, shouldSyncCompactContext(context.Background(), nil, &model.Request{
		Messages: []model.Message{model.NewUserMessage("hello")},
	}, 0.5, nil))
	require.False(t, shouldSyncCompactContext(context.Background(), inv, nil, 0.5, nil))
	require.False(t, shouldSyncCompactContext(context.Background(), inv, &model.Request{}, 0.5, nil))

	require.False(t, shouldSyncCompactContext(context.Background(), inv, &model.Request{
		Messages: []model.Message{model.NewUserMessage(strings.Repeat("a", 100))},
	}, 0.5, nil))
	require.True(t, shouldSyncCompactContext(context.Background(), inv, &model.Request{
		Messages: []model.Message{model.NewUserMessage(strings.Repeat("a", 5000))},
	}, 0.5, nil))

	customCounterInv := agent.NewInvocation(
		agent.WithInvocationModel(&compactingModel{
			name:   "compact-threshold-custom-counter",
			window: 10000,
		}),
	)
	customCounterReq := &model.Request{
		Messages: []model.Message{model.NewUserMessage(strings.Repeat("a", 12000))},
	}
	require.False(t, shouldSyncCompactContext(
		context.Background(),
		customCounterInv,
		customCounterReq,
		0.5,
		nil,
	))
	require.True(t, shouldSyncCompactContext(
		context.Background(),
		customCounterInv,
		customCounterReq,
		0.5,
		model.NewSimpleTokenCounter(model.WithApproxRunesPerToken(1)),
	))
}

func TestCloneRequestForContextCompaction_DeepCopiesMutableFields(t *testing.T) {
	require.Nil(t, cloneRequestForContextCompaction(nil))

	text := "hello"
	index := 3
	req := &model.Request{
		Messages: []model.Message{{
			Role: model.RoleUser,
			ContentParts: []model.ContentPart{{
				Type: model.ContentTypeText,
				Text: &text,
			}, {
				Type: model.ContentTypeImage,
				Image: &model.Image{
					URL:    "https://example.com/a.png",
					Data:   []byte{1, 2, 3},
					Detail: "high",
				},
			}, {
				Type: model.ContentTypeAudio,
				Audio: &model.Audio{
					Data:   []byte{4, 5, 6},
					Format: "wav",
				},
			}, {
				Type: model.ContentTypeVideo,
				Video: &model.Video{
					Data:   []byte{7, 8, 9},
					Format: "mp4",
				},
			}, {
				Type: model.ContentTypeFile,
				File: &model.File{
					Name: "test.txt",
					Data: []byte("abc"),
				},
			}},
			ToolCalls: []model.ToolCall{{
				Type: "function",
				ID:   "call-1",
				Function: model.FunctionDefinitionParam{
					Name:      "search",
					Arguments: []byte(`{"q":"go"}`),
				},
				Index: &index,
				ExtraFields: map[string]any{
					"nested": map[string]any{"k": "v"},
				},
			}},
		}},
		GenerationConfig: model.GenerationConfig{
			Stop: []string{"DONE"},
		},
		StructuredOutput: &model.StructuredOutput{
			Type: model.StructuredOutputJSONSchema,
			JSONSchema: &model.JSONSchemaConfig{
				Name:   "schema",
				Schema: map[string]any{"type": "object"},
			},
		},
		Tools: map[string]tool.Tool{},
	}

	cloned := cloneRequestForContextCompaction(req)
	require.NotNil(t, cloned)
	require.NotSame(t, req, cloned)

	req.Messages[0].ContentParts[0].Text = nil
	req.Messages[0].ContentParts[1].Image.Data[0] = 9
	req.Messages[0].ContentParts[2].Audio.Data[0] = 8
	req.Messages[0].ContentParts[3].Video.Data[0] = 0
	req.Messages[0].ContentParts[4].File.Data[0] = 'z'
	req.Messages[0].ToolCalls[0].Function.Arguments[0] = '['
	req.Messages[0].ToolCalls[0].ExtraFields["nested"] = map[string]any{"k": "changed"}
	req.Messages[0].ToolCalls[0].Index = nil
	req.Stop[0] = "STOP"
	req.StructuredOutput.JSONSchema.Schema["type"] = "array"
	req.Tools["search"] = nil

	require.NotNil(t, cloned.Messages[0].ContentParts[0].Text)
	require.Equal(t, "hello", *cloned.Messages[0].ContentParts[0].Text)
	require.Equal(t, []byte{1, 2, 3}, cloned.Messages[0].ContentParts[1].Image.Data)
	require.Equal(t, []byte{4, 5, 6}, cloned.Messages[0].ContentParts[2].Audio.Data)
	require.Equal(t, []byte{7, 8, 9}, cloned.Messages[0].ContentParts[3].Video.Data)
	require.Equal(t, []byte("abc"), cloned.Messages[0].ContentParts[4].File.Data)
	require.Equal(
		t,
		[]byte(`{"q":"go"}`),
		cloned.Messages[0].ToolCalls[0].Function.Arguments,
	)
	require.Equal(
		t,
		map[string]any{"nested": map[string]any{"k": "v"}},
		cloned.Messages[0].ToolCalls[0].ExtraFields,
	)
	require.NotNil(t, cloned.Messages[0].ToolCalls[0].Index)
	require.Equal(t, 3, *cloned.Messages[0].ToolCalls[0].Index)
	require.Equal(t, []string{"DONE"}, cloned.Stop)
	require.Equal(
		t,
		"object",
		cloned.StructuredOutput.JSONSchema.Schema["type"],
	)
	require.Empty(t, cloned.Tools)
	fallbackCloned := cloneJSONMapForContextCompaction(
		map[string]any{"bad": make(chan int)},
	)
	_, ok := fallbackCloned["bad"].(chan int)
	require.True(t, ok)
	require.Nil(t, cloneJSONMapForContextCompaction(nil))
}

type callbackCompactionCounter struct {
	model.TokenCounter
	toolCounts int
}

func (c *callbackCompactionCounter) CountTokens(ctx context.Context, msg model.Message) (int, error) {
	c.toolCounts++
	return c.TokenCounter.CountTokens(ctx, msg)
}

type compactionWindowModel struct {
	*mockModel
	sent *model.Request
}

func (m *compactionWindowModel) GenerateContent(ctx context.Context, req *model.Request) (<-chan *model.Response, error) {
	m.sent = req
	return m.mockModel.GenerateContent(ctx, req)
}

func (*compactionWindowModel) Info() model.Info {
	return model.Info{Name: "selected", ContextWindow: 2 * contextCompactionMinTokens}
}

func TestRunOneStep_CompactionAfterBeforeModel(t *testing.T) {
	const threshold = contextCompactionMinTokens
	for _, tc := range []struct {
		name           string
		history        int
		initialTool    int
		wantSummaries  int
		wantToolCounts int
	}{
		{"add tool", 10, 0, 1, 1},
		{"change invocation model", threshold, 0, 1, 0},
		{"remove tool", 10, threshold, 0, 0},
		{"remove oversized tool", 2 * threshold, 2 * threshold, 1, 0},
		{"append prompt", 10, 0, 1, 0},
		{"edit prompt and input", 2 * threshold, 0, 1, 0},
		{"redact history", 2 * threshold, 0, 0, 0},
		{"custom response", 2 * threshold, threshold, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &contextCapturingSummaryService{Service: inmemory.NewSessionService()}
			t.Cleanup(func() { require.NoError(t, svc.Close()) })
			sess := &session.Session{Events: []event.Event{{
				RequestID: "old", Timestamp: time.Now().Add(-time.Hour),
				Response: &model.Response{Done: true, Choices: []model.Choice{{
					Message: model.NewUserMessage(strings.Repeat("h", tc.history)),
				}}},
			}}}
			lookup := &finalizationDeclarationTool{&tool.Declaration{
				Name: "lookup", Description: strings.Repeat("x", max(tc.initialTool, threshold)),
			}}
			a := &minimalAgent{}
			if tc.initialTool > 0 {
				a.tools = []tool.Tool{lookup}
			}
			stub := &mockModel{responses: []*model.Response{windowResponse(1)}}
			selected := &compactionWindowModel{mockModel: stub}
			inv := agent.NewInvocation(
				agent.WithInvocationAgent(a), agent.WithInvocationModel(selected),
				agent.WithInvocationSession(sess), agent.WithInvocationSessionService(svc),
				agent.WithInvocationMessage(model.NewUserMessage("q")),
				agent.WithInvocationRunOptions(agent.NewRunOptions(
					agent.WithRequestID("current"),
				)),
			)
			counter := &callbackCompactionCounter{TokenCounter: model.NewSimpleTokenCounter(model.WithApproxRunesPerToken(1))}
			var calls int
			callbacks := model.NewCallbacks().RegisterBeforeModel(func(_ context.Context, req *model.Request) (*model.Response, error) {
				calls++
				require.Zero(t, svc.Calls())
				req.Stop = []string{"stop"}
				req.ExtraFields = map[string]any{"key": "value"}
				switch tc.name {
				case "change invocation model":
					inv.Model = &compactingModel{window: 100 * threshold}
				case "add tool":
					req.Tools["lookup"] = lookup
				case "remove tool", "remove oversized tool":
					delete(req.Tools, "lookup")
				case "append prompt":
					req.Messages = append([]model.Message{model.NewSystemMessage("first")}, req.Messages...)
					req.Messages = append(req.Messages, model.NewUserMessage(strings.Repeat("p", threshold)))
				case "edit prompt and input":
					req.Messages[0].Content = "edited prompt"
					req.Messages[2].Content = "edited input"
				case "redact history":
					req.Messages[1].Content = strings.Repeat("*", tc.history)
				case "custom response":
					return windowResponse(1), nil
				}
				return nil, nil
			})
			f := New([]flow.RequestProcessor{
				processor.NewInstructionRequestProcessor("prompt", ""),
				processor.NewContentRequestProcessor(processor.WithAddSessionSummary(true),
					processor.WithContextCompactionTokenCounter(counter)),
			}, nil, Options{EnableContextCompaction: true, ContextCompactionThresholdRatio: 0.5, ModelCallbacks: callbacks})
			_, err := f.runOneStep(context.Background(), inv, make(chan *event.Event, 16))
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			require.Equal(t, tc.wantSummaries, svc.Calls())
			require.Equal(t, tc.wantToolCounts, counter.toolCounts)
			if tc.name == "custom response" {
				require.Nil(t, stub.LastRequest())
				return
			}
			request := selected.sent
			require.NotNil(t, request)
			sent := request.Messages
			require.Equal(t, []string{"stop"}, request.Stop)
			require.Equal(t, "value", request.ExtraFields["key"])
			if tc.wantSummaries > 0 {
				require.Contains(t, fmt.Sprint(sent), "compressed with captured parent")
			}
			switch tc.name {
			case "add tool":
				require.Same(t, lookup, request.Tools["lookup"])
			case "remove tool", "remove oversized tool":
				require.Empty(t, request.Tools)
			case "append prompt":
				require.Equal(t, "first", sent[0].Content)
				require.Equal(t, strings.Repeat("p", threshold), sent[len(sent)-1].Content)
			case "edit prompt and input":
				require.Contains(t, sent[0].Content, "edited prompt")
				require.Equal(t, "edited input", sent[len(sent)-1].Content)
			case "redact history":
				require.Equal(t, strings.Repeat("*", tc.history), sent[1].Content)
			}
		})
	}
}
