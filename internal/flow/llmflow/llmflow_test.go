//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package llmflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	atrace "trpc.group/trpc-go/trpc-agent-go/agent/trace"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow/calllimit"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow/processor"
	imodelrequest "trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/steer"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryfork"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	itelemetry "trpc.group/trpc-go/trpc-agent-go/internal/telemetry"
	"trpc.group/trpc-go/trpc-agent-go/internal/tracecapture"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	semconvmetrics "trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/metrics"
	semconvtrace "trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/trace"
	"trpc.group/trpc-go/trpc-agent-go/telemetry/trace"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

// Additional unit tests for long-running tool tracking and preprocess

func TestCloneRequestForContextCompactionDeepCopiesExtraFields(t *testing.T) {
	req := &model.Request{
		ExtraFields: map[string]any{
			"prompt_cache_key": "cache-1",
			"metadata": map[string]any{
				"session_id": "session-1",
			},
		},
	}

	cloned := cloneRequestForContextCompaction(req)
	require.NotNil(t, cloned)
	require.NotNil(t, cloned.ExtraFields)

	cloned.ExtraFields["prompt_cache_key"] = "changed"
	clonedMetadata := cloned.ExtraFields["metadata"].(map[string]any)
	clonedMetadata["session_id"] = "changed"

	require.Equal(t, "cache-1", req.ExtraFields["prompt_cache_key"])
	metadata := req.ExtraFields["metadata"].(map[string]any)
	require.Equal(t, "session-1", metadata["session_id"])
}

// mockLongRunnerTool implements tool.Tool and a LongRunning() flag.
type mockLongRunnerTool struct {
	name string
	long bool
}

func (m *mockLongRunnerTool) Declaration() *tool.Declaration { return &tool.Declaration{Name: m.name} }
func (m *mockLongRunnerTool) LongRunning() bool              { return m.long }

func useSpanRecorder(t *testing.T) *tracetest.SpanRecorder {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	originalProvider := trace.TracerProvider
	originalTracer := trace.Tracer
	trace.TracerProvider = provider
	trace.Tracer = provider.Tracer("llm-flow-disable-tracing-test")
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		trace.TracerProvider = originalProvider
		trace.Tracer = originalTracer
	})
	return recorder
}

func TestCollectLongRunningToolIDs(t *testing.T) {
	calls := []model.ToolCall{
		{ID: "1", Function: model.FunctionDefinitionParam{Name: "fast"}},
		{ID: "2", Function: model.FunctionDefinitionParam{Name: "slow"}},
		{ID: "3", Function: model.FunctionDefinitionParam{Name: "unknown"}},
		{ID: "4", Function: model.FunctionDefinitionParam{Name: "nolong"}},
	}
	tools := map[string]tool.Tool{
		"fast":   &mockLongRunnerTool{name: "fast", long: false},
		"slow":   &mockLongRunnerTool{name: "slow", long: true},
		"nolong": &mockLongRunnerTool{name: "nolong", long: false},
		// unknown not present
	}
	got := collectLongRunningToolIDs(calls, tools)
	require.Contains(t, got, "2")
	require.Len(t, got, 1)
}

// minimalAgent exposes tools for preprocess test.
type minimalAgent struct{ tools []tool.Tool }

func (m *minimalAgent) Run(context.Context, *agent.Invocation) (<-chan *event.Event, error) {
	ch := make(chan *event.Event)
	close(ch)
	return ch, nil
}
func (m *minimalAgent) Tools() []tool.Tool              { return m.tools }
func (m *minimalAgent) Info() agent.Info                { return agent.Info{Name: "a"} }
func (m *minimalAgent) SubAgents() []agent.Agent        { return nil }
func (m *minimalAgent) FindSubAgent(string) agent.Agent { return nil }

// flowRecordingSpan captures trace attributes for assertions.
type flowRecordingSpan struct {
	oteltrace.Span
	attrs []attribute.KeyValue
}

func newFlowRecordingSpan() *flowRecordingSpan {
	_, span := oteltrace.NewNoopTracerProvider().Tracer("test").Start(context.Background(), "llmflow-test")
	return &flowRecordingSpan{Span: span}
}

func (s *flowRecordingSpan) IsRecording() bool {
	return true
}

func (s *flowRecordingSpan) SetAttributes(kv ...attribute.KeyValue) {
	s.attrs = append(s.attrs, kv...)
	s.Span.SetAttributes(kv...)
}

func flowHasAttr(attrs []attribute.KeyValue, key string, want any) bool {
	for _, kv := range attrs {
		if string(kv.Key) == key &&
			fmt.Sprint(kv.Value.AsInterface()) == fmt.Sprint(want) {
			return true
		}
	}
	return false
}

func lastFlowAttrStringValue(attrs []attribute.KeyValue, key string) (string, bool) {
	for i := len(attrs) - 1; i >= 0; i-- {
		if string(attrs[i].Key) == key {
			return attrs[i].Value.AsString(), true
		}
	}
	return "", false
}

func flowCountAttr(attrs []attribute.KeyValue, key string) int {
	count := 0
	for _, kv := range attrs {
		if string(kv.Key) == key {
			count++
		}
	}
	return count
}

func TestLatencyDiagnosticHelpers(t *testing.T) {
	ctx := context.Background()
	_, disabledSpan, disabledStarted := startLatencySpan(ctx, nil, "disabled")
	require.False(t, disabledStarted)
	require.Nil(t, disabledSpan)
	finishLatencySpan(nil, false, errors.New("ignored"))

	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationSession(session.NewSession("app", "user", "sess")),
		agent.WithInvocationRunOptions(agent.RunOptions{
			LatencyDiagnosticsEnabled:    true,
			LatencyDiagnosticsEmitEvents: true,
			RequestID:                    "req-latency",
		}),
	)
	req := &model.Request{
		Messages:         []model.Message{model.NewUserMessage("hi")},
		GenerationConfig: model.GenerationConfig{Stream: true},
		Tools: map[string]tool.Tool{
			"slow": &mockLongRunnerTool{name: "slow", long: true},
		},
	}

	_, span, started := startLatencySpan(
		ctx,
		inv,
		latencySpanFlowRun,
		attribute.String("test.attr", "value"),
	)
	require.True(t, started)
	finishLatencySpan(span, started, errors.New("boom"))

	reqAttrs := latencyRequestAttrs(req)
	require.True(t, flowHasAttr(reqAttrs, "llmflow.request.messages", 1))
	require.True(t, flowHasAttr(reqAttrs, "llmflow.request.tools", 1))
	require.True(t, flowHasAttr(reqAttrs, "llmflow.request.stream", true))
	require.Nil(t, latencyRequestAttrs(nil))

	resp := &model.Response{
		Done:      true,
		IsPartial: true,
		Object:    model.ObjectTypePreprocessingStatus,
		Error:     &model.ResponseError{Type: model.ErrorTypeRunError},
		Choices:   []model.Choice{{Index: 1}},
	}
	respAttrs := latencyResponseAttrs(resp)
	require.True(t, flowHasAttr(respAttrs, "llmflow.response.done", true))
	require.True(t, flowHasAttr(respAttrs, "llmflow.response.partial", true))
	require.True(t, flowHasAttr(respAttrs, "llmflow.response.choices", 1))
	require.True(
		t,
		flowHasAttr(
			respAttrs,
			"llmflow.response.object",
			model.ObjectTypePreprocessingStatus,
		),
	)
	require.True(
		t,
		flowHasAttr(
			respAttrs,
			"llmflow.response.error_type",
			string(model.ErrorTypeRunError),
		),
	)
	require.Nil(t, latencyResponseAttrs(nil))
	require.True(t, latencyTraceResponseDetails(nil))
	require.True(t, latencyTraceResponseDetails(resp))
	require.False(t, latencyTraceResponseDetails(&model.Response{}))

	invAttrs := latencyInvocationAttrs(inv)
	require.True(t, flowHasAttr(invAttrs, "llmflow.agent", "a"))
	require.True(t, flowHasAttr(invAttrs, "llmflow.request_id", "req-latency"))
	require.True(t, flowHasAttr(invAttrs, "llmflow.session.events", 0))
	require.Nil(t, latencyInvocationAttrs(nil))

	require.Empty(t, latencyProcessorName(nil))
	require.Equal(
		t,
		"mockRequestProcessor",
		latencyProcessorName(&mockRequestProcessor{}),
	)
	require.Equal(t, "stage", latencyProcessorStageSpanName("stage", nil))
	require.Equal(
		t,
		"stage.mockRequestProcessor",
		latencyProcessorStageSpanName("stage", &mockRequestProcessor{}),
	)
}

func TestEmitLatencyDiagnosticEventAndContextAttrs(t *testing.T) {
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationRunOptions(agent.RunOptions{
			LatencyDiagnosticsEnabled:    true,
			LatencyDiagnosticsEmitEvents: true,
		}),
	)
	ch := make(chan *event.Event, 1)
	emitLatencyDiagnosticEvent(
		context.Background(),
		inv,
		ch,
		event.LatencyDiagnostic{
			Stage:  latencyDiagnosticStageCompact,
			Status: latencyDiagnosticStatusStart,
		},
	)
	evt := <-ch
	diagnostic, ok, err := event.GetExtension[event.LatencyDiagnostic](
		evt,
		event.LatencyDiagnosticExtensionKey,
	)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, latencyDiagnosticStageCompact, diagnostic.Stage)
	require.Equal(t, latencyDiagnosticStatusStart, diagnostic.Status)

	disabled := agent.NewInvocation(
		agent.WithInvocationRunOptions(agent.RunOptions{
			LatencyDiagnosticsEnabled: true,
		}),
	)
	emitLatencyDiagnosticEvent(
		context.Background(),
		disabled,
		ch,
		event.LatencyDiagnostic{Status: latencyDiagnosticStatusSkip},
	)
	require.Empty(t, ch)

	req := &model.Request{
		Messages:         []model.Message{model.NewUserMessage("hi")},
		GenerationConfig: model.GenerationConfig{Stream: true},
	}
	attrs := contextCompactionAttrs(
		contextCompactionDecision{
			shouldCompact:  true,
			tokenCount:     10,
			threshold:      8,
			contextWindow:  16,
			thresholdBasis: contextCompactionThresholdBasisContextWindow,
		},
		req,
	)
	require.True(
		t,
		flowHasAttr(attrs, "llmflow.context_compaction.triggered", true),
	)
	require.True(
		t,
		flowHasAttr(attrs, "llmflow.context_compaction.token_count", 10),
	)
	require.True(
		t,
		flowHasAttr(attrs, "llmflow.context_compaction.threshold", 8),
	)
	require.True(
		t,
		flowHasAttr(attrs, "llmflow.context_compaction.context_window", 16),
	)
	require.True(t, flowHasAttr(
		attrs,
		"llmflow.context_compaction.threshold_basis",
		"context_window",
	))
	tailoringAttrs := tokenTailoringAttrs([]imodelrequest.TokenTailoringRecord{{
		Provider:       "test.Model",
		MaxInputTokens: 100,
		BeforeMessages: 10,
		AfterMessages:  4,
	}})
	require.True(t, flowHasAttr(
		tailoringAttrs,
		"llmflow.token_tailoring.applied",
		true,
	))
	require.True(t, flowHasAttr(
		tailoringAttrs,
		"llmflow.token_tailoring.after_messages",
		4,
	))
	emptyTailoringAttrs := tokenTailoringAttrs(nil)
	require.Len(t, emptyTailoringAttrs, 2)
	require.True(t, flowHasAttr(
		emptyTailoringAttrs,
		"llmflow.token_tailoring.applied",
		false,
	))
	require.True(t, flowHasAttr(
		emptyTailoringAttrs,
		"llmflow.token_tailoring.apply_count",
		0,
	))
	minimumAttrs := contextCompactionAttrs(
		contextCompactionDecision{
			thresholdBasis: contextCompactionThresholdBasisMinimumTokens,
		},
		req,
	)
	require.True(t, flowHasAttr(
		minimumAttrs,
		"llmflow.context_compaction.threshold_basis",
		"minimum_tokens",
	))
}

func TestPreprocess_AddsAgentToolsWhenPresent(t *testing.T) {
	f := New(nil, nil, Options{})
	req := &model.Request{Tools: map[string]tool.Tool{}}
	inv := agent.NewInvocation()
	inv.Agent = &minimalAgent{tools: []tool.Tool{&mockLongRunnerTool{name: "t1"}}}
	ch := make(chan *event.Event, 4)
	f.preprocess(context.Background(), inv, req, ch)
	require.Contains(t, req.Tools, "t1")
}

func TestPreprocess_DowngradesOrphanToolCallBeforeModel(t *testing.T) {
	modelStub := &mockModel{
		responses: []*model.Response{
			{
				Choices: []model.Choice{{
					Message: model.Message{Role: model.RoleAssistant, Content: "ok"},
				}},
			},
		},
	}
	f := New(
		[]flow.RequestProcessor{
			&seedMessagesRequestProcessor{
				messages: []model.Message{
					model.NewUserMessage("read file"),
					{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{
							{
								ID: "call_orphan",
								Function: model.FunctionDefinitionParam{
									Name:      "test_tool",
									Arguments: []byte(`{"path":"a.txt"}`),
								},
							},
						},
					},
					model.NewUserMessage("retry"),
				},
			},
		},
		nil,
		Options{},
	)
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&minimalAgent{tools: []tool.Tool{
			&mockLongRunnerTool{name: "test_tool"},
		}}),
		agent.WithInvocationModel(modelStub),
	)
	req := &model.Request{Tools: map[string]tool.Tool{}}
	ch := make(chan *event.Event, 4)

	f.preprocess(context.Background(), inv, req, ch)
	_, seq, _, err := f.callLLM(context.Background(), inv, req, inv.Model)
	require.NoError(t, err)
	seq(func(resp *model.Response) bool { return false })

	captured := modelStub.LastRequest()
	require.NotNil(t, captured)
	require.Len(t, captured.Messages, 3)
	require.Equal(t, model.RoleUser, captured.Messages[0].Role)
	require.Equal(t, "read file", captured.Messages[0].Content)
	require.Equal(t, model.RoleUser, captured.Messages[1].Role)
	require.Contains(t, captured.Messages[1].Content, "[orphan_tool_call]")
	require.Empty(t, captured.Messages[1].ToolCalls)
	require.Equal(t, model.RoleUser, captured.Messages[2].Role)
	require.Equal(t, "retry", captured.Messages[2].Content)
}

func TestCreateLLMResponseEvent_LongRunningIDs(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation()
	req := &model.Request{Tools: map[string]tool.Tool{
		"slow": &mockLongRunnerTool{name: "slow", long: true},
	}}
	rsp := &model.Response{Choices: []model.Choice{{Message: model.Message{ToolCalls: []model.ToolCall{{ID: "x", Function: model.FunctionDefinitionParam{Name: "slow"}}}}}}}
	evt := f.createLLMResponseEvent(inv, inv, rsp, req)
	require.Contains(t, evt.LongRunningToolIDs, "x")
}

func TestMaybeConsumeQueuedUserMessages_NoQueue(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation()
	ch := make(chan *event.Event, 1)

	drained, err := f.maybeConsumeQueuedUserMessages(
		context.Background(),
		inv,
		ch,
	)
	require.NoError(t, err)
	require.Zero(t, drained)
	require.Empty(t, ch)
}

func TestMaybeConsumeQueuedUserMessages_DrainsInOrder(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-steer"),
		agent.WithInvocationRunOptions(agent.RunOptions{
			RequestID: "req-steer",
		}),
	)

	queue := steer.NewQueue()
	steer.Attach(inv, queue)
	require.True(t, queue.Enqueue(model.NewUserMessage("first")))
	require.True(t, queue.Enqueue(model.NewUserMessage("second")))

	ch := make(chan *event.Event, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 2; i++ {
			evt := <-ch
			require.NotNil(t, evt)
			require.Equal(t, queuedUserAuthor, evt.Author)
			require.True(t, evt.RequiresCompletion)
			meta, ok, err := event.GetExtension[steer.QueuedUserMessageMetadata](
				evt,
				steer.ExtensionKeyQueuedUserMessage,
			)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, steer.QueuedUserMessageStatusConsumed, meta.Status)
			require.Equal(
				t,
				[]string{"first", "second"}[i],
				evt.Choices[0].Message.Content,
			)
			require.NoError(
				t,
				inv.NotifyCompletion(
					context.Background(),
					agent.GetAppendEventNoticeKey(evt.ID),
				),
			)
		}
	}()

	drained, err := f.maybeConsumeQueuedUserMessages(
		context.Background(),
		inv,
		ch,
	)
	require.NoError(t, err)
	require.Equal(t, 2, drained)
	<-done
	require.Equal(t, "second", inv.Message.Content)
	require.Nil(t, steer.Drain(inv))
}

func TestMaybeConsumeQueuedUserMessages_ContextCanceledOnEmit(
	t *testing.T,
) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation()
	queue := steer.NewQueue()
	steer.Attach(inv, queue)
	require.True(t, queue.Enqueue(model.NewUserMessage("hello")))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := f.maybeConsumeQueuedUserMessages(
		ctx,
		inv,
		make(chan *event.Event),
	)
	require.ErrorIs(t, err, context.Canceled)
}

func TestFlowEventWaitTimeout(t *testing.T) {
	require.Equal(
		t,
		eventCompletionTimeout,
		flowEventWaitTimeout(context.Background()),
	)

	ctx, cancel := context.WithDeadline(
		context.Background(),
		time.Now().Add(25*time.Millisecond),
	)
	defer cancel()

	timeout := flowEventWaitTimeout(ctx)
	require.Greater(t, timeout, 0*time.Millisecond)
	require.LessOrEqual(t, timeout, 25*time.Millisecond)
}

func TestRun_ClosesQueuedUserMessagesAfterTerminalStep(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-close-steer"),
		agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationModel(&mockModel{
			responses: []*model.Response{
				{
					Done: true,
					Choices: []model.Choice{
						{Message: model.NewAssistantMessage("done")},
					},
				},
			},
		}),
	)

	queue := steer.NewQueue()
	steer.Attach(inv, queue)

	eventChan, err := f.Run(context.Background(), inv)
	require.NoError(t, err)

	for evt := range eventChan {
		if evt == nil || !evt.RequiresCompletion {
			continue
		}
		require.NoError(
			t,
			inv.NotifyCompletion(
				context.Background(),
				agent.GetAppendEventNoticeKey(evt.ID),
			),
		)
	}

	require.False(t, queue.Enqueue(model.NewUserMessage("late")))
}

// enqueueOnFirstCallModel queues a follow-up while its first call is running,
// the way a user steers during the final model call.
type enqueueOnFirstCallModel struct {
	*mockModel
	queue *steer.Queue
	calls int
}

func (m *enqueueOnFirstCallModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	m.calls++
	if m.calls == 1 {
		m.queue.Enqueue(model.NewUserMessage("follow-up"))
	}
	return m.mockModel.GenerateContent(ctx, req)
}

func newFinalAnswerModel(queue *steer.Queue) *enqueueOnFirstCallModel {
	return &enqueueOnFirstCallModel{
		mockModel: &mockModel{
			responses: []*model.Response{{
				Done: true,
				Choices: []model.Choice{
					{Message: model.NewAssistantMessage("done")},
				},
			}},
		},
		queue: queue,
	}
}

// currentMessageRequestProcessor sends the invocation's current message, which
// the flow replaces with each follow-up it drains.
type currentMessageRequestProcessor struct{}

func (*currentMessageRequestProcessor) ProcessRequest(
	_ context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	_ chan<- *event.Event,
) {
	req.Messages = append(req.Messages, invocation.Message)
}

// runSteerFlow runs the flow to the end, acknowledging every event that waits
// for completion. onStart runs at each iteration's start event, before it is
// acknowledged, so the flow has not drained the queue yet.
func runSteerFlow(
	t *testing.T,
	inv *agent.Invocation,
	onStart func(start int),
) (starts int) {
	t.Helper()
	f := New([]flow.RequestProcessor{&currentMessageRequestProcessor{}}, nil, Options{})
	eventChan, err := f.Run(context.Background(), inv)
	require.NoError(t, err)
	for evt := range eventChan {
		if evt == nil || !evt.RequiresCompletion {
			continue
		}
		if evt.Response != nil && evt.Object == "" &&
			len(evt.Choices) == 0 && evt.Error == nil {
			starts++
			if onStart != nil {
				onStart(starts)
			}
		}
		require.NoError(
			t,
			inv.NotifyCompletion(
				context.Background(),
				agent.GetAppendEventNoticeKey(evt.ID),
			),
		)
	}
	return starts
}

func TestRun_ConsumesFollowUpQueuedDuringFinalModelCall(t *testing.T) {
	queue := steer.NewQueue()
	m := newFinalAnswerModel(queue)
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-steer-final"),
		agent.WithInvocationMessage(model.NewUserMessage("first")),
		agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationModel(m),
	)
	steer.Attach(inv, queue)

	starts := runSteerFlow(t, inv, nil)

	require.Equal(t, 2, m.calls, "follow-up was not sent to the model")
	require.Equal(t, "follow-up", m.LastRequest().Messages[0].Content)
	require.Equal(t, 2, starts)
	require.False(t, queue.Enqueue(model.NewUserMessage("late")))
}

func TestRun_EndsWhenFollowUpWithdrawnBeforeDrain(t *testing.T) {
	queue := steer.NewQueue()
	m := newFinalAnswerModel(queue)
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-steer-withdrawn"),
		agent.WithInvocationMessage(model.NewUserMessage("first")),
		agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationModel(m),
	)
	steer.Attach(inv, queue)

	starts := runSteerFlow(t, inv, func(start int) {
		if start == 2 {
			require.Len(t, queue.Discard(), 1)
		}
	})

	require.Equal(t, 1, m.calls, "model was called again with no new message")
	require.Equal(t, 2, starts)
	require.False(t, queue.Enqueue(model.NewUserMessage("late")))
}

// enqueueAfterDrainProcessor enqueues a replacement follow-up when the queued
// messages span of the second drain ends empty. The span ends in a defer, so
// this runs after Drain returns and before the flow retries CloseIfEmpty.
type enqueueAfterDrainProcessor struct {
	*tracetest.SpanRecorder
	queue    *steer.Queue
	drains   []int
	accepted bool
}

func (p *enqueueAfterDrainProcessor) OnEnd(span sdktrace.ReadOnlySpan) {
	if span.Name() != latencySpanQueuedMessages {
		return
	}
	for _, attr := range span.Attributes() {
		if attr.Key != "llmflow.queued_messages" {
			continue
		}
		drained := int(attr.Value.AsInt64())
		p.drains = append(p.drains, drained)
		if len(p.drains) == 2 && drained == 0 {
			p.accepted = p.queue.Enqueue(model.NewUserMessage("replacement"))
		}
		return
	}
}

// Not parallel: useSpanRecorder swaps the global tracer.
func TestRun_ConsumesFollowUpEnqueuedAfterEmptyDrain(t *testing.T) {
	queue := steer.NewQueue()
	m := newFinalAnswerModel(queue)

	useSpanRecorder(t)
	provider, ok := trace.TracerProvider.(*sdktrace.TracerProvider)
	require.True(t, ok)
	processor := &enqueueAfterDrainProcessor{
		SpanRecorder: tracetest.NewSpanRecorder(),
		queue:        queue,
	}
	provider.RegisterSpanProcessor(processor)

	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-steer-replacement"),
		agent.WithInvocationMessage(model.NewUserMessage("first")),
		agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationModel(m),
		agent.WithInvocationRunOptions(agent.RunOptions{
			LatencyDiagnosticsEnabled: true,
		}),
	)
	steer.Attach(inv, queue)

	starts := runSteerFlow(t, inv, func(start int) {
		if start == 2 {
			discarded := queue.Discard()
			require.Len(t, discarded, 1)
			require.Equal(t, "follow-up", discarded[0].Content)
		}
	})

	require.True(t, processor.accepted)
	require.Equal(t, []int{0, 0, 1}, processor.drains)
	// Three iterations, but only two model calls.
	require.Equal(t, 3, starts)
	require.Equal(t, 2, m.calls)
	req := m.LastRequest()
	require.Len(t, req.Messages, 1)
	require.Equal(t, model.RoleUser, req.Messages[0].Role)
	require.Equal(t, "replacement", req.Messages[0].Content)
	require.False(t, queue.Enqueue(model.NewUserMessage("late")))
}

// TestProcessStreamingResponses_RepairsToolCallArgumentsWhenEnabled verifies tool call arguments are repaired when enabled.
func TestProcessStreamingResponses_RepairsToolCallArgumentsWhenEnabled(t *testing.T) {
	f := New(nil, nil, Options{})
	repairEnabled := true
	inv := agent.NewInvocation(agent.WithInvocationRunOptions(agent.RunOptions{
		ToolCallArgumentsJSONRepairEnabled: &repairEnabled,
	}))
	req := &model.Request{}
	response := &model.Response{
		Choices: []model.Choice{
			{
				Message: model.Message{
					ToolCalls: []model.ToolCall{
						{
							ID:   "call-1",
							Type: "function",
							Function: model.FunctionDefinitionParam{
								Name:      "tool",
								Arguments: []byte("{a:2}"),
							},
						},
					},
				},
			},
		},
	}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(response)
	}

	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(context.Background(), "s")
	defer span.End()

	lastEvent, err := f.processStreamingResponses(ctx, inv, nil, req, responseSeq, eventChan, span, true)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.Equal(t, "{\"a\":2}", string(response.Choices[0].Message.ToolCalls[0].Function.Arguments))
}

func TestProcessStreamingResponses_RejectsEmptyCompletedToolCallNameBeforeEmit(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation(agent.WithInvocationID("inv-empty-tool-name"))
	response := &model.Response{
		Done: true,
		Choices: []model.Choice{
			{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{
						{
							ID: "call-empty-name",
							Function: model.FunctionDefinitionParam{
								Arguments: []byte(`{"command":"pwd"}`),
							},
						},
					},
				},
			},
		},
	}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(response)
	}

	eventChan := make(chan *event.Event, 1)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(context.Background(), "s")
	defer span.End()

	lastEvent, err := f.processStreamingResponses(
		ctx,
		inv,
		nil,
		&model.Request{},
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.ErrorContains(t, err, "tool call function name is empty")
	require.ErrorContains(t, err, `id="call-empty-name"`)
	require.Nil(t, lastEvent)
	require.Empty(t, eventChan)
}

func TestRunOneStepRejectedToolCallTelemetry(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial=%t", partial), func(t *testing.T) {
			recorder := useSpanRecorder(t)
			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer provider.Shutdown(context.Background())
			counter, err := provider.Meter(semconvmetrics.MeterNameChat).Int64Counter("chat.requests")
			require.NoError(t, err)
			old := itelemetry.ChatMetricTRPCAgentGoClientRequestCnt
			itelemetry.ChatMetricTRPCAgentGoClientRequestCnt = counter
			defer func() { itelemetry.ChatMetricTRPCAgentGoClientRequestCnt = old }()

			var responses []*model.Response
			if partial {
				responses = append(responses, &model.Response{
					ID:        "first",
					IsPartial: true,
					Usage:     &model.Usage{PromptTokens: 7},
					Choices:   []model.Choice{{Delta: model.NewAssistantMessage("prior")}},
				})
			}
			invalid := model.Message{
				Role:      model.RoleAssistant,
				ToolCalls: []model.ToolCall{{ID: "incomplete"}},
			}
			responses = append(responses, &model.Response{
				ID:      "last",
				Done:    true,
				Choices: []model.Choice{{Message: invalid}},
			})
			f := New([]flow.RequestProcessor{&seedMessagesRequestProcessor{
				messages: []model.Message{model.NewUserMessage("test")},
			}}, nil, Options{})
			inv := agent.NewInvocation(agent.WithInvocationModel(&mockModel{responses: responses}))
			_, err = f.runOneStep(context.Background(), inv, make(chan *event.Event, 8))
			require.ErrorContains(t, err, "tool call function name is empty")

			var metrics metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(context.Background(), &metrics))
			require.True(t, resourceMetricsContainAttribute(metrics,
				semconvtrace.KeyErrorType, semconvtrace.ValueDefaultErrorType))
			spans := recorder.Ended()
			require.Len(t, spans, 1)
			span := spans[0]
			attrs := attribute.NewSet(span.Attributes()...)
			require.Equal(t, codes.Error, span.Status().Code)
			require.Equal(t, err.Error(), span.Status().Description)
			require.True(t, attributeSetContains(attrs, semconvtrace.KeyGenAIOperationName, itelemetry.OperationChat))
			require.True(t, attributeSetContains(attrs, semconvtrace.KeyErrorType, semconvtrace.ValueDefaultErrorType))
			output, ok := attrs.Value(semconvtrace.KeyGenAIOutputMessages)
			require.Equal(t, partial, ok)
			if partial {
				usage, found := attrs.Value(semconvtrace.KeyGenAIUsageInputTokens)
				require.True(t, found)
				require.Equal(t, int64(7), usage.AsInt64())
				require.Contains(t, output.AsString(), "prior")
				require.NotContains(t, output.AsString(), "incomplete")
			}
		})
	}
}

func TestValidateCompletedToolCallNames(t *testing.T) {
	validCall := model.ToolCall{
		ID: "call-valid",
		Function: model.FunctionDefinitionParam{
			Name:      "shell",
			Arguments: []byte(`{"command":"pwd"}`),
		},
	}
	emptyCall := validCall
	emptyCall.ID = "call-empty"
	emptyCall.Function.Name = " \t"

	tests := []struct {
		name     string
		response *model.Response
		wantErr  bool
	}{
		{name: "nil response"},
		{
			name: "partial response may have incomplete name",
			response: &model.Response{
				IsPartial: true,
				Choices: []model.Choice{{
					Delta: model.Message{ToolCalls: []model.ToolCall{emptyCall}},
				}},
			},
		},
		{
			name: "completed message with valid name",
			response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{ToolCalls: []model.ToolCall{validCall}},
				}},
			},
		},
		{
			name: "completed message with empty name",
			response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{ToolCalls: []model.ToolCall{emptyCall}},
				}},
			},
			wantErr: true,
		},
		{
			name: "completed delta with empty name",
			response: &model.Response{
				Choices: []model.Choice{{
					Delta: model.Message{ToolCalls: []model.ToolCall{emptyCall}},
				}},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateCompletedToolCallNames(tt.response)
			if tt.wantErr {
				require.ErrorContains(t, err, "tool call function name is empty")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestRunOneStep_DisableTracingSkipsSpanCreation(t *testing.T) {
	recorder := useSpanRecorder(t)
	f := New([]flow.RequestProcessor{&seedMessagesRequestProcessor{
		messages: []model.Message{model.NewUserMessage("test")},
	}}, nil, Options{})
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-disable-tracing"),
		agent.WithInvocationRunOptions(agent.RunOptions{
			DisableTracing: true,
		}),
	)
	inv.AgentName = "test-agent"
	inv.Model = &mockModel{
		responses: []*model.Response{
			{
				Model: "mock",
				Choices: []model.Choice{
					{Message: model.NewAssistantMessage("ok")},
				},
			},
		},
	}
	eventChan := make(chan *event.Event, 4)
	_, err := f.runOneStep(context.Background(), inv, eventChan)
	require.NoError(t, err)
	require.Empty(t, recorder.Ended())
}

func ensureInvocationTraceStepForTest(
	inv *agent.Invocation,
	input string,
) tracecapture.StepLease {
	nodeID := agent.InvocationTraceNodeID(inv)
	traceCtx := agent.NewInvocationContext(context.Background(), inv)
	lease := tracecapture.EnsureInvocationStep(
		traceCtx,
		func() string {
			return agent.StartExecutionTraceStep(
				inv,
				nodeID,
				&atrace.Snapshot{Text: input},
				nil,
			)
		},
	)
	tracecapture.SetStepNodeType(traceCtx, lease.StepID, "llm")
	return lease
}

func TestRunOneStep_UpdatesCurrentExecutionTraceStepOnSuccess(t *testing.T) {
	f := New(
		[]flow.RequestProcessor{
			&seedMessagesRequestProcessor{
				messages: []model.Message{model.NewUserMessage("trace me")},
			},
		},
		nil,
		Options{},
	)
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationModel(&mockModel{
			responses: []*model.Response{
				{
					Done: true,
					Usage: &model.Usage{
						PromptTokens:     2,
						CompletionTokens: 3,
						TotalTokens:      5,
					},
					Choices: []model.Choice{
						{Message: model.NewAssistantMessage("ok")},
					},
				},
			},
		}),
		agent.WithInvocationRunOptions(agent.RunOptions{ExecutionTraceEnabled: true}),
	)
	eventChan := make(chan *event.Event, 8)
	lease := ensureInvocationTraceStepForTest(inv, "entry")
	require.True(t, lease.Owns)
	lastEvent, err := f.runOneStep(context.Background(), inv, eventChan)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	lastEvent, err = f.runOneStep(context.Background(), inv, eventChan)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	executionTrace := agent.BuildExecutionTrace(inv, atrace.TraceStatusCompleted)
	require.NotNil(t, executionTrace)
	require.Len(t, executionTrace.Steps, 1)
	step := executionTrace.Steps[0]
	require.Equal(t, inv.InvocationID, step.InvocationID)
	require.Equal(t, "a", step.NodeID)
	require.NotNil(t, step.Input)
	require.Contains(t, step.Input.Text, "trace me")
	require.Nil(t, step.Output, "runOneStep must not finish the node-level step")
	require.True(t, step.EndedAt.IsZero())
	require.Empty(t, step.PredecessorStepIDs)
	require.Empty(t, step.Error)
	require.Equal(t, 4, step.Usage.PromptTokens)
	require.Equal(t, 6, step.Usage.CompletionTokens)
	require.Equal(t, 10, step.Usage.TotalTokens)
	agent.FinishExecutionTraceStep(inv, lease.StepID, nil, nil)
	tracecapture.ReleaseInvocationStep(lease)
}

func TestRunOneStep_RecordsUsageBeforeReturningProcessError(t *testing.T) {
	f := New(
		[]flow.RequestProcessor{&seedMessagesRequestProcessor{
			messages: []model.Message{model.NewUserMessage("trace me")},
		}},
		nil,
		Options{ModelCallbacks: model.NewCallbacks().RegisterAfterModel(
			func(
				context.Context,
				*model.AfterModelArgs,
			) (*model.AfterModelResult, error) {
				return nil, errors.New("after-model failed")
			},
		)},
	)
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationModel(&mockModel{responses: []*model.Response{{
			Done: true,
			Usage: &model.Usage{
				PromptTokens:     2,
				CompletionTokens: 3,
				TotalTokens:      5,
			},
			Choices: []model.Choice{{Message: model.NewAssistantMessage("unused")}},
		}}}),
		agent.WithInvocationRunOptions(agent.RunOptions{ExecutionTraceEnabled: true}),
	)
	lease := ensureInvocationTraceStepForTest(inv, "entry")
	require.True(t, lease.Owns)

	lastEvent, err := f.runOneStep(
		context.Background(),
		inv,
		make(chan *event.Event, 8),
	)
	require.Error(t, err)
	require.Nil(t, lastEvent)
	executionTrace := agent.BuildExecutionTrace(inv, atrace.TraceStatusFailed)
	require.Len(t, executionTrace.Steps, 1)
	require.NotNil(t, executionTrace.Steps[0].Usage)
	require.Equal(t, 2, executionTrace.Steps[0].Usage.PromptTokens)
	require.Equal(t, 3, executionTrace.Steps[0].Usage.CompletionTokens)
	require.Equal(t, 5, executionTrace.Steps[0].Usage.TotalTokens)

	agent.FinishExecutionTraceStep(inv, lease.StepID, nil, err)
	tracecapture.ReleaseInvocationStep(lease)
}

func TestRunOneStep_TraceCapturesRequestAfterBeforeModelCallback(t *testing.T) {
	callbacks := model.NewCallbacks().RegisterBeforeModel(
		func(
			ctx context.Context,
			args *model.BeforeModelArgs,
		) (*model.BeforeModelResult, error) {
			_ = ctx
			args.Request.Messages = []model.Message{
				model.NewUserMessage("after callback"),
			}
			return nil, nil
		},
	)
	f := New(
		[]flow.RequestProcessor{&seedMessagesRequestProcessor{
			messages: []model.Message{model.NewUserMessage("before callback")},
		}},
		nil,
		Options{ModelCallbacks: callbacks},
	)
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationModel(&mockModel{responses: []*model.Response{{
			Done: true,
			Usage: &model.Usage{
				PromptTokens: 1,
				TotalTokens:  1,
			},
			Choices: []model.Choice{{Message: model.NewAssistantMessage("ok")}},
		}}}),
		agent.WithInvocationRunOptions(agent.RunOptions{ExecutionTraceEnabled: true}),
	)
	lease := ensureInvocationTraceStepForTest(inv, "entry")
	require.True(t, lease.Owns)

	lastEvent, err := f.runOneStep(context.Background(), inv, make(chan *event.Event, 8))
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	trace := agent.BuildExecutionTrace(inv, atrace.TraceStatusCompleted)
	require.Len(t, trace.Steps, 1)
	require.Contains(t, trace.Steps[0].Input.Text, "after callback")
	require.NotContains(t, trace.Steps[0].Input.Text, "before callback")
	require.Equal(t, 1, trace.Steps[0].Usage.TotalTokens)

	agent.FinishExecutionTraceStep(inv, lease.StepID, nil, nil)
	tracecapture.ReleaseInvocationStep(lease)
}

func TestRunOneStep_BeforeModelCustomResponseKeepsEntryTraceData(t *testing.T) {
	callbacks := model.NewCallbacks().RegisterBeforeModel(
		func(context.Context, *model.Request) (*model.Response, error) {
			return &model.Response{
				Done:    true,
				Usage:   &model.Usage{TotalTokens: 99},
				Choices: []model.Choice{{Message: model.NewAssistantMessage("custom")}},
			}, nil
		},
	)
	f := New(
		[]flow.RequestProcessor{&seedMessagesRequestProcessor{
			messages: []model.Message{model.NewUserMessage("never sent")},
		}},
		nil,
		Options{ModelCallbacks: callbacks},
	)
	callModel := &captureModel{}
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationModel(callModel),
		agent.WithInvocationRunOptions(agent.RunOptions{ExecutionTraceEnabled: true}),
	)
	lease := ensureInvocationTraceStepForTest(inv, "entry")
	require.True(t, lease.Owns)

	lastEvent, err := f.runOneStep(context.Background(), inv, make(chan *event.Event, 8))
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.False(t, callModel.called)
	trace := agent.BuildExecutionTrace(inv, atrace.TraceStatusCompleted)
	require.Len(t, trace.Steps, 1)
	require.Equal(t, "entry", trace.Steps[0].Input.Text)
	require.Nil(t, trace.Steps[0].Usage)

	agent.FinishExecutionTraceStep(inv, lease.StepID, nil, nil)
	tracecapture.ReleaseInvocationStep(lease)
}

func TestRunOneStep_AttachesCacheSafeSummaryForkRequest(t *testing.T) {
	f := New(
		[]flow.RequestProcessor{
			&seedMessagesRequestProcessor{
				messages: []model.Message{
					model.NewSystemMessage("stable system"),
					model.NewUserMessage("current user"),
				},
			},
		},
		nil,
		Options{},
	)
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationModel(&mockModel{
			responses: []*model.Response{
				{
					Done: true,
					Choices: []model.Choice{
						{Message: model.NewAssistantMessage("ok")},
					},
				},
			},
		}),
	)
	eventChan := make(chan *event.Event, 8)
	_, err := f.runOneStep(context.Background(), inv, eventChan)
	require.NoError(t, err)

	parent, ok := summaryfork.Request(inv)
	require.True(t, ok)
	require.NotNil(t, parent)
	require.Equal(
		t,
		[]model.Message{
			model.NewSystemMessage("stable system"),
			model.NewUserMessage("current user"),
		},
		parent.Messages,
	)
}

func TestCallLLM_TokenTailoringInvalidatesSummarySnapshots(t *testing.T) {
	callModel := &tailoringModel{}
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation(agent.WithInvocationModel(callModel))
	req := &model.Request{Messages: []model.Message{
		model.NewSystemMessage("stable"),
		model.NewUserMessage("history"),
		model.NewUserMessage("current"),
	}}
	summaryview.AttachProjection(inv, &summaryview.View{
		ContentRequestLength: len(req.Messages),
		Items: []summaryview.Item{{
			Message:      req.Messages[1],
			RequestIndex: 1,
		}},
	})

	_, seq, modelCalled, err := f.callLLM(
		context.Background(),
		inv,
		req,
		callModel,
	)

	require.NoError(t, err)
	require.True(t, modelCalled)
	require.NotNil(t, seq)
	view, ok := summaryview.Snapshot(inv)
	require.True(t, ok)
	require.False(t, view.Bound)
	_, ok = summaryfork.Request(inv)
	require.False(t, ok)
}

func TestCallLLMPreTailoringToolPairDiagnostics(t *testing.T) {
	call := model.Message{
		Role: model.RoleAssistant,
		ToolCalls: []model.ToolCall{
			{ID: "private-call-a", Function: model.FunctionDefinitionParam{Name: "private-tool", Arguments: []byte(`{"tag":"private-args"}`)}},
			{ID: "private-call-b"},
		},
	}
	reply := model.NewToolMessage("private-call-a", "private-tool", "private-result")
	replyB := model.NewToolMessage("private-call-b", "private-tool", "second result")
	orphan := model.NewToolMessage("private-orphan", "private-tool", "private-result")
	for _, tc := range []struct {
		name, detail string
		added        []model.Message
		location     string
		pending      int
	}{
		{"complete", "", []model.Message{replyB}, "", 0},
		{"missing before next historical user", "missing_tool_result", []model.Message{model.NewUserMessage("private-next-user")}, "rejected_item_index=3, rejected_item_role=user", 1},
		{"missing at end", "missing_tool_result", nil, "", 1},
		{"unmatched result", "unmatched_tool_result", []model.Message{orphan}, "rejected_item_index=3, rejected_item_role=tool", 1},
		{"invalid call", "invalid_tool_call", []model.Message{{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{}}}}, "rejected_item_index=3, rejected_item_role=assistant", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureInjectionLogs(t)
			msgs := []model.Message{model.NewUserMessage("private-history"), call, reply}
			msgs = append(msgs, tc.added...)
			msgs = append(msgs, model.NewUserMessage("current user"))
			request := &model.Request{Messages: msgs}
			callModel := &benchTailoringIterModel{record: &imodelrequest.TokenTailoringRecord{
				Provider: "test", MaxInputTokens: 100, OverBudgetInputTokens: 200,
				BeforeMessages: len(msgs), AfterMessages: 3,
			}}
			inv := agent.NewInvocation(agent.WithInvocationModel(callModel))
			inv.Session = session.NewSession("private-app", "private-user-id", "private-session")
			inv.AgentName, inv.Branch = "root", "root"
			view := &summaryview.View{SessionID: inv.Session.ID, FilterKey: inv.Session.AppName, ContentRequestLength: len(msgs)}
			for i, msg := range msgs {
				e := event.New("fixture", inv.AgentName)
				e.ID, e.Timestamp = fmt.Sprintf("private-event-%d", i), time.Unix(int64(i+1), 0)
				e.FilterKey, e.Branch = inv.Session.AppName, inv.Branch
				e.Response = &model.Response{Choices: []model.Choice{{Message: msg}}}
				view.Items = append(view.Items, summaryview.Item{
					Message: msg, EffectiveEvent: *e, RequestIndex: i,
					Boundary: summaryview.Boundary{EventID: e.ID, Timestamp: e.Timestamp},
				})
			}
			summaryview.AttachProjection(inv, view)
			f := New(nil, nil, Options{})
			_, seq, called, err := f.callLLM(context.Background(), inv, request, callModel)
			require.NoError(t, err)
			require.True(t, called)
			drainResponseSeq(t, seq)

			debug, warn := logs.snapshot()
			var lines []string
			for _, line := range append(debug, warn...) {
				if strings.Contains(line, "Session summary recovery result:") {
					lines = append(lines, line)
				}
			}
			if tc.detail == "" {
				require.Empty(t, lines)
				async, ok := summaryview.SnapshotForAsyncSummary(inv)
				require.True(t, ok)
				require.True(t, summaryview.IsPreTailoring(summaryview.ContextWithView(context.Background(), async)))
				return
			}
			require.True(t, summaryview.PreTailoringRejected(inv))
			require.Len(t, lines, 1)
			require.Contains(t, lines[0], "stage=input_proof, outcome=skipped, reason=incomplete_historical_tool_group")
			require.Contains(t, lines[0], "detail="+tc.detail)
			require.Contains(t, lines[0], fmt.Sprintf("pending_tool_calls=%d", tc.pending))
			if tc.location != "" {
				require.Contains(t, lines[0], tc.location)
			} else {
				require.NotContains(t, lines[0], "rejected_item_")
			}
			require.NotContains(t, lines[0], "rejected_item_filter_key_empty")
			require.NotContains(t, lines[0], "private-")
		})
	}
}

func TestTokenTailoringCollapsedHistory(t *testing.T) {
	tests := []struct {
		name   string
		before int
		after  int
		want   bool
	}{
		{name: "many messages collapse to two", before: 16, after: 2, want: true},
		{name: "many messages collapse to one", before: 16, after: 1, want: true},
		{name: "three messages collapse to two", before: 3, after: 2, want: true},
		{name: "two messages remain one", before: 2, after: 1, want: false},
		{name: "history remains", before: 16, after: 3, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			record := imodelrequest.TokenTailoringRecord{
				BeforeMessages: tt.before,
				AfterMessages:  tt.after,
			}
			require.Equal(t, tt.want, tokenTailoringCollapsedHistory(record))
		})
	}
}

func TestCallLLM_LazyTokenTailoringFinalizesDiagnosticsAfterIteration(
	t *testing.T,
) {
	recorder := useSpanRecorder(t)
	callModel := &lazyTailoringModel{}
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation(
		agent.WithInvocationModel(callModel),
		agent.WithInvocationRunOptions(agent.RunOptions{
			LatencyDiagnosticsEnabled: true,
		}),
	)
	req := &model.Request{Messages: []model.Message{
		model.NewSystemMessage("stable"),
		model.NewUserMessage("history"),
	}}
	summaryview.AttachProjection(inv, &summaryview.View{
		ContentRequestLength: len(req.Messages),
		Items: []summaryview.Item{{
			Message:      req.Messages[1],
			RequestIndex: 1,
		}},
	})

	_, seq, modelCalled, err := f.callLLM(
		context.Background(),
		inv,
		req,
		callModel,
	)
	require.NoError(t, err)
	require.True(t, modelCalled)
	require.NotNil(t, seq)
	for _, ended := range recorder.Ended() {
		require.NotEqual(t, latencySpanCallLLM, ended.Name())
	}
	view, ok := summaryview.Snapshot(inv)
	require.True(t, ok)
	require.True(t, view.Bound)
	_, ok = summaryfork.Request(inv)
	require.True(t, ok)

	var responses int
	seq(func(*model.Response) bool {
		responses++
		return true
	})
	require.Equal(t, 1, responses)
	view, ok = summaryview.Snapshot(inv)
	require.True(t, ok)
	require.False(t, view.Bound)
	_, ok = summaryfork.Request(inv)
	require.False(t, ok)

	var callAttrs []attribute.KeyValue
	for _, ended := range recorder.Ended() {
		if ended.Name() == latencySpanCallLLM {
			callAttrs = ended.Attributes()
			break
		}
	}
	require.NotNil(t, callAttrs)
	require.True(t, flowHasAttr(
		callAttrs,
		"llmflow.token_tailoring.applied",
		true,
	))
	require.True(t, flowHasAttr(
		callAttrs,
		"llmflow.token_tailoring.apply_count",
		1,
	))
}

func TestRunOneStep_LeavesExecutionTraceFinalizationToOwnerWhenModelFails(t *testing.T) {
	f := New(
		[]flow.RequestProcessor{
			&seedMessagesRequestProcessor{
				messages: []model.Message{model.NewUserMessage("trace failure")},
			},
		},
		nil,
		Options{},
	)
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationModel(&mockModel{ShouldError: true}),
		agent.WithInvocationRunOptions(agent.RunOptions{ExecutionTraceEnabled: true}),
	)
	eventChan := make(chan *event.Event, 8)
	lease := ensureInvocationTraceStepForTest(inv, "entry")
	require.True(t, lease.Owns)
	lastEvent, err := f.runOneStep(context.Background(), inv, eventChan)
	require.Error(t, err)
	require.Nil(t, lastEvent)
	executionTrace := agent.BuildExecutionTrace(inv, atrace.TraceStatusFailed)
	require.NotNil(t, executionTrace)
	require.Len(t, executionTrace.Steps, 1)
	step := executionTrace.Steps[0]
	require.NotNil(t, step.Input)
	require.Contains(t, step.Input.Text, "trace failure")
	require.Nil(t, step.Output)
	require.Empty(t, step.Error, "runOneStep must not finish the node-level step")
	require.True(t, step.EndedAt.IsZero())
	agent.FinishExecutionTraceStep(inv, lease.StepID, nil, err)
	tracecapture.ReleaseInvocationStep(lease)
}

func TestProcessStreamingResponses_UsesInvocationFromContextForResponseOptions(t *testing.T) {
	f := New(nil, nil, Options{})
	baseInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-base"),
	)
	baseInvocation.AgentName = "base-agent"
	updatedInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-updated"),
		agent.WithInvocationRunOptions(agent.RunOptions{
			DisableResponseUsageTracking:  true,
			DisablePartialEventIDs:        true,
			DisablePartialEventTimestamps: true,
		}),
		agent.WithInvocationSession(&session.Session{
			ID: "sess-updated",
		}),
	)
	updatedInvocation.AgentName = "updated-agent"
	req := &model.Request{}
	respTimestamp := time.Unix(1, 0).UTC()
	response := &model.Response{
		IsPartial: true,
		Timestamp: respTimestamp,
		Choices: []model.Choice{
			{Message: model.NewAssistantMessage("partial")},
		},
	}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(response)
	}
	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(
		agent.NewInvocationContext(context.Background(), updatedInvocation),
		"s",
	)
	defer span.End()

	lastEvent, err := f.processStreamingResponses(
		ctx,
		baseInvocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.Nil(t, response.Usage)
	require.Empty(t, lastEvent.ID)
	require.Equal(t, respTimestamp, lastEvent.Timestamp)
	require.Equal(t, baseInvocation.InvocationID, lastEvent.InvocationID)
	require.Equal(t, baseInvocation.AgentName, lastEvent.Author)
}

func TestProcessStreamingResponses_DisableResponseUsageTrackingStillRecordsMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	originalProvider := itelemetry.MeterProvider
	originalMeter := itelemetry.ChatMeter
	originalRequestCnt := itelemetry.ChatMetricTRPCAgentGoClientRequestCnt
	originalTokenUsage := itelemetry.ChatMetricGenAIClientTokenUsage
	originalOperationDuration := itelemetry.ChatMetricGenAIClientOperationDuration
	originalServerTimeToFirstToken := itelemetry.ChatMetricGenAIServerTimeToFirstToken
	originalClientTimeToFirstToken := itelemetry.ChatMetricTRPCAgentGoClientTimeToFirstToken
	originalTimePerOutputToken := itelemetry.ChatMetricTRPCAgentGoClientTimePerOutputToken
	originalOutputTokenPerTime := itelemetry.ChatMetricTRPCAgentGoClientOutputTokenPerTime
	defer func() {
		itelemetry.MeterProvider = originalProvider
		itelemetry.ChatMeter = originalMeter
		itelemetry.ChatMetricTRPCAgentGoClientRequestCnt = originalRequestCnt
		itelemetry.ChatMetricGenAIClientTokenUsage = originalTokenUsage
		itelemetry.ChatMetricGenAIClientOperationDuration = originalOperationDuration
		itelemetry.ChatMetricGenAIServerTimeToFirstToken = originalServerTimeToFirstToken
		itelemetry.ChatMetricTRPCAgentGoClientTimeToFirstToken = originalClientTimeToFirstToken
		itelemetry.ChatMetricTRPCAgentGoClientTimePerOutputToken = originalTimePerOutputToken
		itelemetry.ChatMetricTRPCAgentGoClientOutputTokenPerTime = originalOutputTokenPerTime
	}()
	itelemetry.MeterProvider = provider
	itelemetry.ChatMeter = provider.Meter(semconvmetrics.MeterNameChat)
	requestCnt, err := itelemetry.ChatMeter.Int64Counter("trpc_agent_go.client.request.cnt")
	require.NoError(t, err)
	itelemetry.ChatMetricTRPCAgentGoClientRequestCnt = requestCnt
	itelemetry.ChatMetricGenAIClientTokenUsage = nil
	itelemetry.ChatMetricGenAIClientOperationDuration = nil
	itelemetry.ChatMetricGenAIServerTimeToFirstToken = nil
	itelemetry.ChatMetricTRPCAgentGoClientTimeToFirstToken = nil
	itelemetry.ChatMetricTRPCAgentGoClientTimePerOutputToken = nil
	itelemetry.ChatMetricTRPCAgentGoClientOutputTokenPerTime = nil
	f := New(nil, nil, Options{})
	invocation := agent.NewInvocation(
		agent.WithInvocationID("inv-disable-usage-metrics"),
		agent.WithInvocationRunOptions(agent.RunOptions{
			DisableResponseUsageTracking: true,
		}),
	)
	invocation.AgentName = "agent-disable-usage-metrics"
	req := &model.Request{}
	response := &model.Response{
		Choices: []model.Choice{
			{Message: model.NewAssistantMessage("done")},
		},
	}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(response)
	}
	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(
		agent.NewInvocationContext(context.Background(), invocation),
		"s",
	)
	defer span.End()
	lastEvent, err := f.processStreamingResponses(
		ctx,
		invocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.Nil(t, response.Usage)
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	require.NotEmpty(t, rm.ScopeMetrics)
}

func TestObservabilityInvocationViewsExcludeState(t *testing.T) {
	const stateKey = "benchmark:large-state"
	baseModel := &mockModel{}
	selectedModel := &mockIterModel{}
	baseSession := &session.Session{
		ID:      "session-base",
		UserID:  "user-base",
		AppName: "app-base",
	}
	base := agent.NewInvocation(
		agent.WithInvocationID("invocation-base"),
		agent.WithInvocationModel(baseModel),
		agent.WithInvocationSession(baseSession),
	)
	base.AgentName = "agent-base"
	base.SetState(stateKey, make([]byte, 1024))

	callView := observabilityInvocationForModel(base, selectedModel)
	require.NotSame(t, base, callView)
	require.Equal(t, base.InvocationID, callView.InvocationID)
	require.Equal(t, base.AgentName, callView.AgentName)
	require.Same(t, baseSession, callView.Session)
	require.Same(t, selectedModel, callView.Model)
	_, ok := agent.GetStateValue[[]byte](callView, stateKey)
	require.False(t, ok)

	require.Same(t, callView, observabilityInvocationForCurrent(base, callView))
	updatedSession := &session.Session{
		ID:      "session-updated",
		UserID:  "user-updated",
		AppName: "app-updated",
	}
	updated := agent.NewInvocation(
		agent.WithInvocationID("invocation-updated"),
		agent.WithInvocationModel(baseModel),
		agent.WithInvocationSession(updatedSession),
	)
	updated.AgentName = "agent-updated"
	updatedView := observabilityInvocationForCurrent(updated, callView)
	require.Equal(t, base.InvocationID, updatedView.InvocationID)
	require.Equal(t, base.AgentName, updatedView.AgentName)
	require.Same(t, updatedSession, updatedView.Session)
	require.Same(t, selectedModel, updatedView.Model)
	_, ok = agent.GetStateValue[[]byte](updatedView, stateKey)
	require.False(t, ok)
}

func TestProcessStreamingResponses_UsesStableInvocationForMetricsMetadata(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	originalProvider := itelemetry.MeterProvider
	originalMeter := itelemetry.ChatMeter
	originalRequestCnt := itelemetry.ChatMetricTRPCAgentGoClientRequestCnt
	originalTokenUsage := itelemetry.ChatMetricGenAIClientTokenUsage
	originalOperationDuration := itelemetry.ChatMetricGenAIClientOperationDuration
	originalServerTimeToFirstToken := itelemetry.ChatMetricGenAIServerTimeToFirstToken
	originalClientTimeToFirstToken := itelemetry.ChatMetricTRPCAgentGoClientTimeToFirstToken
	originalTimePerOutputToken := itelemetry.ChatMetricTRPCAgentGoClientTimePerOutputToken
	originalOutputTokenPerTime := itelemetry.ChatMetricTRPCAgentGoClientOutputTokenPerTime
	defer func() {
		itelemetry.MeterProvider = originalProvider
		itelemetry.ChatMeter = originalMeter
		itelemetry.ChatMetricTRPCAgentGoClientRequestCnt = originalRequestCnt
		itelemetry.ChatMetricGenAIClientTokenUsage = originalTokenUsage
		itelemetry.ChatMetricGenAIClientOperationDuration = originalOperationDuration
		itelemetry.ChatMetricGenAIServerTimeToFirstToken = originalServerTimeToFirstToken
		itelemetry.ChatMetricTRPCAgentGoClientTimeToFirstToken = originalClientTimeToFirstToken
		itelemetry.ChatMetricTRPCAgentGoClientTimePerOutputToken = originalTimePerOutputToken
		itelemetry.ChatMetricTRPCAgentGoClientOutputTokenPerTime = originalOutputTokenPerTime
	}()
	itelemetry.MeterProvider = provider
	itelemetry.ChatMeter = provider.Meter(semconvmetrics.MeterNameChat)
	requestCnt, err := itelemetry.ChatMeter.Int64Counter("trpc_agent_go.client.request.cnt")
	require.NoError(t, err)
	itelemetry.ChatMetricTRPCAgentGoClientRequestCnt = requestCnt
	itelemetry.ChatMetricGenAIClientTokenUsage = nil
	itelemetry.ChatMetricGenAIClientOperationDuration = nil
	itelemetry.ChatMetricGenAIServerTimeToFirstToken = nil
	itelemetry.ChatMetricTRPCAgentGoClientTimeToFirstToken = nil
	itelemetry.ChatMetricTRPCAgentGoClientTimePerOutputToken = nil
	itelemetry.ChatMetricTRPCAgentGoClientOutputTokenPerTime = nil
	f := New(nil, nil, Options{})
	baseInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-base-metrics"),
		agent.WithInvocationModel(&mockModel{}),
		agent.WithInvocationSession(&session.Session{
			ID:      "sess-base-metrics",
			UserID:  "user-base-metrics",
			AppName: "app-base-metrics",
		}),
	)
	baseInvocation.AgentName = "agent-base-metrics"
	updatedInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-updated-metrics"),
		agent.WithInvocationModel(&mockIterModel{}),
		agent.WithInvocationSession(&session.Session{
			ID: "sess-updated-metrics",
		}),
	)
	updatedInvocation.AgentName = "agent-updated-metrics"
	req := &model.Request{}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(&model.Response{
			Choices: []model.Choice{
				{Message: model.NewAssistantMessage("done")},
			},
		})
	}
	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(
		agent.NewInvocationContext(context.Background(), updatedInvocation),
		"s",
	)
	defer span.End()
	lastEvent, err := f.processStreamingResponses(
		ctx,
		baseInvocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	require.True(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyGenAIAgentName, baseInvocation.AgentName))
	require.True(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyGenAIRequestModel, baseInvocation.Model.Info().Name))
	require.True(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyGenAIConversationID, baseInvocation.Session.ID))
	require.True(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyTRPCAgentGoUserID, baseInvocation.Session.UserID))
	require.True(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyTRPCAgentGoAppName, baseInvocation.Session.AppName))
	require.False(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyGenAIAgentName, updatedInvocation.AgentName))
	require.False(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyGenAIRequestModel, updatedInvocation.Model.Info().Name))
	require.False(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyGenAIConversationID, updatedInvocation.Session.ID))
}

func TestProcessStreamingResponses_UsesUpdatedInvocationForMetricsMetadataWhenBaseIsSparse(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	originalProvider := itelemetry.MeterProvider
	originalMeter := itelemetry.ChatMeter
	originalRequestCnt := itelemetry.ChatMetricTRPCAgentGoClientRequestCnt
	originalTokenUsage := itelemetry.ChatMetricGenAIClientTokenUsage
	originalOperationDuration := itelemetry.ChatMetricGenAIClientOperationDuration
	originalServerTimeToFirstToken := itelemetry.ChatMetricGenAIServerTimeToFirstToken
	originalClientTimeToFirstToken := itelemetry.ChatMetricTRPCAgentGoClientTimeToFirstToken
	originalTimePerOutputToken := itelemetry.ChatMetricTRPCAgentGoClientTimePerOutputToken
	originalOutputTokenPerTime := itelemetry.ChatMetricTRPCAgentGoClientOutputTokenPerTime
	defer func() {
		itelemetry.MeterProvider = originalProvider
		itelemetry.ChatMeter = originalMeter
		itelemetry.ChatMetricTRPCAgentGoClientRequestCnt = originalRequestCnt
		itelemetry.ChatMetricGenAIClientTokenUsage = originalTokenUsage
		itelemetry.ChatMetricGenAIClientOperationDuration = originalOperationDuration
		itelemetry.ChatMetricGenAIServerTimeToFirstToken = originalServerTimeToFirstToken
		itelemetry.ChatMetricTRPCAgentGoClientTimeToFirstToken = originalClientTimeToFirstToken
		itelemetry.ChatMetricTRPCAgentGoClientTimePerOutputToken = originalTimePerOutputToken
		itelemetry.ChatMetricTRPCAgentGoClientOutputTokenPerTime = originalOutputTokenPerTime
	}()
	itelemetry.MeterProvider = provider
	itelemetry.ChatMeter = provider.Meter(semconvmetrics.MeterNameChat)
	requestCnt, err := itelemetry.ChatMeter.Int64Counter("trpc_agent_go.client.request.cnt")
	require.NoError(t, err)
	itelemetry.ChatMetricTRPCAgentGoClientRequestCnt = requestCnt
	itelemetry.ChatMetricGenAIClientTokenUsage = nil
	itelemetry.ChatMetricGenAIClientOperationDuration = nil
	itelemetry.ChatMetricGenAIServerTimeToFirstToken = nil
	itelemetry.ChatMetricTRPCAgentGoClientTimeToFirstToken = nil
	itelemetry.ChatMetricTRPCAgentGoClientTimePerOutputToken = nil
	itelemetry.ChatMetricTRPCAgentGoClientOutputTokenPerTime = nil
	f := New(nil, nil, Options{})
	baseInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-base-sparse-metrics"),
		agent.WithInvocationRunOptions(agent.RunOptions{
			DisableResponseUsageTracking: true,
		}),
	)
	updatedModel := &mockModel{}
	updatedInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-updated-full-metrics"),
		agent.WithInvocationModel(updatedModel),
		agent.WithInvocationSession(&session.Session{
			ID:      "sess-updated-full-metrics",
			UserID:  "user-updated-full-metrics",
			AppName: "app-updated-full-metrics",
		}),
	)
	updatedInvocation.AgentName = "agent-updated-full-metrics"
	req := &model.Request{}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(&model.Response{
			Choices: []model.Choice{
				{Message: model.NewAssistantMessage("done")},
			},
		})
	}
	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(
		agent.NewInvocationContext(context.Background(), updatedInvocation),
		"s",
	)
	defer span.End()
	lastEvent, err := f.processStreamingResponses(
		ctx,
		baseInvocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	require.True(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyGenAIAgentName, updatedInvocation.AgentName))
	require.True(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyGenAIRequestModel, updatedModel.Info().Name))
	require.True(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyGenAIConversationID, updatedInvocation.Session.ID))
	require.True(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyTRPCAgentGoUserID, updatedInvocation.Session.UserID))
	require.True(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyTRPCAgentGoAppName, updatedInvocation.Session.AppName))
}

func TestProcessStreamingResponses_UsesUpdatedInvocationForMetricsMetadataAfterCallbackOnSingleChunk(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	originalProvider := itelemetry.MeterProvider
	originalMeter := itelemetry.ChatMeter
	originalRequestCnt := itelemetry.ChatMetricTRPCAgentGoClientRequestCnt
	originalTokenUsage := itelemetry.ChatMetricGenAIClientTokenUsage
	originalOperationDuration := itelemetry.ChatMetricGenAIClientOperationDuration
	originalServerTimeToFirstToken := itelemetry.ChatMetricGenAIServerTimeToFirstToken
	originalClientTimeToFirstToken := itelemetry.ChatMetricTRPCAgentGoClientTimeToFirstToken
	originalTimePerOutputToken := itelemetry.ChatMetricTRPCAgentGoClientTimePerOutputToken
	originalOutputTokenPerTime := itelemetry.ChatMetricTRPCAgentGoClientOutputTokenPerTime
	defer func() {
		itelemetry.MeterProvider = originalProvider
		itelemetry.ChatMeter = originalMeter
		itelemetry.ChatMetricTRPCAgentGoClientRequestCnt = originalRequestCnt
		itelemetry.ChatMetricGenAIClientTokenUsage = originalTokenUsage
		itelemetry.ChatMetricGenAIClientOperationDuration = originalOperationDuration
		itelemetry.ChatMetricGenAIServerTimeToFirstToken = originalServerTimeToFirstToken
		itelemetry.ChatMetricTRPCAgentGoClientTimeToFirstToken = originalClientTimeToFirstToken
		itelemetry.ChatMetricTRPCAgentGoClientTimePerOutputToken = originalTimePerOutputToken
		itelemetry.ChatMetricTRPCAgentGoClientOutputTokenPerTime = originalOutputTokenPerTime
	}()
	itelemetry.MeterProvider = provider
	itelemetry.ChatMeter = provider.Meter(semconvmetrics.MeterNameChat)
	requestCnt, err := itelemetry.ChatMeter.Int64Counter("trpc_agent_go.client.request.cnt")
	require.NoError(t, err)
	itelemetry.ChatMetricTRPCAgentGoClientRequestCnt = requestCnt
	itelemetry.ChatMetricGenAIClientTokenUsage = nil
	itelemetry.ChatMetricGenAIClientOperationDuration = nil
	itelemetry.ChatMetricGenAIServerTimeToFirstToken = nil
	itelemetry.ChatMetricTRPCAgentGoClientTimeToFirstToken = nil
	itelemetry.ChatMetricTRPCAgentGoClientTimePerOutputToken = nil
	itelemetry.ChatMetricTRPCAgentGoClientOutputTokenPerTime = nil
	updatedModel := &mockModel{}
	updatedInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-updated-after-metrics"),
		agent.WithInvocationModel(updatedModel),
		agent.WithInvocationSession(&session.Session{
			ID:      "sess-updated-after-metrics",
			UserID:  "user-updated-after-metrics",
			AppName: "app-updated-after-metrics",
		}),
	)
	updatedInvocation.AgentName = "agent-updated-after-metrics"
	f := New(nil, nil, Options{
		ModelCallbacks: model.NewCallbacks().RegisterAfterModel(
			func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
				return &model.AfterModelResult{
					Context: agent.NewInvocationContext(ctx, updatedInvocation),
				}, nil
			},
		),
	})
	baseInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-base-after-metrics"),
	)
	req := &model.Request{}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(&model.Response{
			Choices: []model.Choice{
				{Message: model.NewAssistantMessage("done")},
			},
		})
	}
	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(
		agent.NewInvocationContext(context.Background(), baseInvocation),
		"s",
	)
	defer span.End()
	lastEvent, err := f.processStreamingResponses(
		ctx,
		baseInvocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	require.True(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyGenAIAgentName, updatedInvocation.AgentName))
	require.True(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyGenAIRequestModel, updatedModel.Info().Name))
	require.True(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyGenAIConversationID, updatedInvocation.Session.ID))
	require.True(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyTRPCAgentGoUserID, updatedInvocation.Session.UserID))
	require.True(t, resourceMetricsContainAttribute(rm, semconvtrace.KeyTRPCAgentGoAppName, updatedInvocation.Session.AppName))
}

func TestProcessStreamingResponses_UsesUpdatedInvocationForResponseUsageTiming(t *testing.T) {
	updatedInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-updated-usage"),
		agent.WithInvocationRunOptions(agent.RunOptions{
			DisableResponseUsageTracking: true,
		}),
	)
	var callbackCount int
	f := New(nil, nil, Options{
		ModelCallbacks: model.NewCallbacks().RegisterAfterModel(
			func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
				callbackCount++
				if callbackCount == 2 {
					return &model.AfterModelResult{
						Context: agent.NewInvocationContext(ctx, updatedInvocation),
					}, nil
				}
				return &model.AfterModelResult{}, nil
			},
		),
	})
	baseInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-base-usage"),
	)
	req := &model.Request{}
	response1 := &model.Response{
		IsPartial: true,
		Choices: []model.Choice{
			{Message: model.NewAssistantMessage("partial")},
		},
	}
	response2 := &model.Response{
		Choices: []model.Choice{
			{Message: model.NewAssistantMessage("done")},
		},
	}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(response1)
		yield(response2)
	}
	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(
		agent.NewInvocationContext(context.Background(), baseInvocation),
		"s",
	)
	defer span.End()
	lastEvent, err := f.processStreamingResponses(
		ctx,
		baseInvocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.NotNil(t, response1.Usage)
	require.Nil(t, response2.Usage)
}

func TestProcessStreamingResponses_RequestAttributeStateIgnoresLaterModelMutation(t *testing.T) {
	var callbackCount int
	f := New(nil, nil, Options{
		ModelCallbacks: model.NewCallbacks().RegisterAfterModel(
			func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
				callbackCount++
				if callbackCount == 2 {
					args.Request.Messages[0].Content = "bbbb" // Same length, different bytes.
				}
				return &model.AfterModelResult{}, nil
			},
		),
	})
	invocation := agent.NewInvocation(agent.WithInvocationID("inv-request-attribute-state"))
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("aaaa")},
	}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(&model.Response{
			IsPartial: true,
			Choices: []model.Choice{{
				Delta: model.Message{Role: model.RoleAssistant, Content: "partial"},
			}},
		})
		yield(&model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewAssistantMessage("done"),
			}},
		})
	}
	eventChan := make(chan *event.Event, 10)
	span := newFlowRecordingSpan()

	lastEvent, err := f.processStreamingResponses(
		context.Background(),
		invocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)

	inputJSON, ok := lastFlowAttrStringValue(span.attrs, semconvtrace.KeyGenAIInputMessages)
	require.True(t, ok, "missing input message trace attribute")
	var messages []struct {
		Content string `json:"content"`
	}
	require.NoError(t, json.Unmarshal([]byte(inputJSON), &messages))
	require.Len(t, messages, 1)
	require.Equal(t, "aaaa", messages[0].Content)
}

func TestProcessStreamingResponses_RequestAttributeStateCapturesFirstAfterModelMutation(t *testing.T) {
	var callbackCount int
	f := New(nil, nil, Options{
		ModelCallbacks: model.NewCallbacks().RegisterAfterModel(
			func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
				callbackCount++
				if callbackCount == 1 {
					args.Request.Messages[0].Content = "bbbb" // Same length, different bytes.
				}
				return &model.AfterModelResult{}, nil
			},
		),
	})
	invocation := agent.NewInvocation(agent.WithInvocationID("inv-request-first-chunk-mutation"))
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("aaaa")},
	}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(&model.Response{
			IsPartial: true,
			Choices: []model.Choice{{
				Delta: model.Message{Role: model.RoleAssistant, Content: "partial"},
			}},
		})
		yield(&model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewAssistantMessage("done"),
			}},
		})
	}
	eventChan := make(chan *event.Event, 10)
	span := newFlowRecordingSpan()

	lastEvent, err := f.processStreamingResponses(
		context.Background(),
		invocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.Equal(t, 2, callbackCount)

	inputJSON, ok := lastFlowAttrStringValue(span.attrs, semconvtrace.KeyGenAIInputMessages)
	require.True(t, ok, "missing input message trace attribute")
	var messages []struct {
		Content string `json:"content"`
	}
	require.NoError(t, json.Unmarshal([]byte(inputJSON), &messages))
	require.Len(t, messages, 1)
	require.Equal(t, "bbbb", messages[0].Content)
	require.Equal(t, 1, flowCountAttr(span.attrs, semconvtrace.KeyGenAIInputMessages))
}

func TestProcessStreamingResponses_AttachesTimingInfoBeforeAfterModelCallbacks(t *testing.T) {
	var callbackTimingInfo *model.TimingInfo
	f := New(nil, nil, Options{
		ModelCallbacks: model.NewCallbacks().RegisterAfterModel(
			func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
				require.NotNil(t, args.Response)
				require.NotNil(t, args.Response.Usage)
				require.NotNil(t, args.Response.Usage.TimingInfo)
				require.NotZero(t, args.Response.Usage.TimingInfo.FirstTokenDuration)
				callbackTimingInfo = args.Response.Usage.TimingInfo
				return &model.AfterModelResult{}, nil
			},
		),
	})
	invocation := agent.NewInvocation(
		agent.WithInvocationID("inv-callback-timing"),
	)
	response := &model.Response{
		Choices: []model.Choice{
			{Message: model.NewAssistantMessage("done")},
		},
	}
	responseSeq := func(yield func(*model.Response) bool) {
		time.Sleep(time.Millisecond)
		yield(response)
	}
	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(
		agent.NewInvocationContext(context.Background(), invocation),
		"s",
	)
	defer span.End()
	lastEvent, err := f.processStreamingResponses(
		ctx,
		invocation,
		nil,
		&model.Request{},
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.NotNil(t, response.Usage)
	require.Same(t, callbackTimingInfo, response.Usage.TimingInfo)
}

func TestProcessStreamingResponses_UsesUpdatedInvocationForResponseUsageTimingOnSingleChunk(t *testing.T) {
	updatedInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-updated-single-usage"),
		agent.WithInvocationRunOptions(agent.RunOptions{
			DisableResponseUsageTracking: true,
		}),
	)
	f := New(nil, nil, Options{
		ModelCallbacks: model.NewCallbacks().RegisterAfterModel(
			func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
				return &model.AfterModelResult{
					Context: agent.NewInvocationContext(ctx, updatedInvocation),
				}, nil
			},
		),
	})
	baseInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-base-single-usage"),
	)
	req := &model.Request{}
	response := &model.Response{
		Choices: []model.Choice{
			{Message: model.NewAssistantMessage("done")},
		},
	}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(response)
	}
	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(
		agent.NewInvocationContext(context.Background(), baseInvocation),
		"s",
	)
	defer span.End()
	lastEvent, err := f.processStreamingResponses(
		ctx,
		baseInvocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.Nil(t, response.Usage)
}

func TestProcessStreamingResponses_PreservesTimingInfoWhenInvocationChanges(t *testing.T) {
	updatedInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-updated-usage"),
	)
	var callbackCount int
	f := New(nil, nil, Options{
		ModelCallbacks: model.NewCallbacks().RegisterAfterModel(
			func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
				callbackCount++
				if callbackCount == 2 {
					return &model.AfterModelResult{
						Context: agent.NewInvocationContext(ctx, updatedInvocation),
					}, nil
				}
				return &model.AfterModelResult{}, nil
			},
		),
	})
	baseInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-base-usage"),
	)
	req := &model.Request{}
	response1 := &model.Response{
		IsPartial: true,
		Choices: []model.Choice{
			{Message: model.NewAssistantMessage("partial")},
		},
	}
	response2 := &model.Response{
		IsPartial: true,
		Choices: []model.Choice{
			{Message: model.NewAssistantMessage("partial-updated")},
		},
	}
	response3 := &model.Response{
		Choices: []model.Choice{
			{Message: model.NewAssistantMessage("done")},
		},
	}
	responseSeq := func(yield func(*model.Response) bool) {
		time.Sleep(time.Millisecond)
		yield(response1)
		time.Sleep(time.Millisecond)
		yield(response2)
		yield(response3)
	}
	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(
		agent.NewInvocationContext(context.Background(), baseInvocation),
		"s",
	)
	defer span.End()
	lastEvent, err := f.processStreamingResponses(
		ctx,
		baseInvocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.NotNil(t, response1.Usage)
	require.NotNil(t, response2.Usage)
	require.NotSame(t, response1.Usage, response2.Usage)
	require.Same(t, baseInvocation.GetOrCreateTimingInfo(), response1.Usage.TimingInfo)
	require.Same(t, updatedInvocation.GetOrCreateTimingInfo(), response2.Usage.TimingInfo)
	require.NotZero(t, response2.Usage.TimingInfo.FirstTokenDuration)
	require.Equal(
		t,
		response1.Usage.TimingInfo.FirstTokenDuration,
		response2.Usage.TimingInfo.FirstTokenDuration,
	)
}

func TestProcessStreamingResponses_PreservesReasoningTimingWhenInvocationChanges(t *testing.T) {
	updatedInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-updated-reasoning"),
	)
	var callbackCount int
	f := New(nil, nil, Options{
		ModelCallbacks: model.NewCallbacks().RegisterAfterModel(
			func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
				callbackCount++
				if callbackCount == 1 {
					return &model.AfterModelResult{
						Context: agent.NewInvocationContext(ctx, updatedInvocation),
					}, nil
				}
				return &model.AfterModelResult{}, nil
			},
		),
	})
	baseInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-base-reasoning"),
	)
	req := &model.Request{
		GenerationConfig: model.GenerationConfig{
			Stream: true,
		},
	}
	response1 := &model.Response{
		IsPartial: true,
		Choices: []model.Choice{
			{Delta: model.Message{ReasoningContent: "thinking"}},
		},
	}
	response2 := &model.Response{
		IsPartial: true,
		Choices: []model.Choice{
			{Delta: model.Message{ReasoningContent: "thinking-more"}},
		},
	}
	response3 := &model.Response{
		Choices: []model.Choice{
			{Delta: model.Message{Content: "done"}},
		},
	}
	responseSeq := func(yield func(*model.Response) bool) {
		time.Sleep(time.Millisecond)
		yield(response1)
		time.Sleep(time.Millisecond)
		yield(response2)
		yield(response3)
	}
	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(
		agent.NewInvocationContext(context.Background(), baseInvocation),
		"s",
	)
	defer span.End()
	lastEvent, err := f.processStreamingResponses(
		ctx,
		baseInvocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.Zero(t, baseInvocation.GetOrCreateTimingInfo().ReasoningDuration)
	require.Greater(t, updatedInvocation.GetOrCreateTimingInfo().ReasoningDuration, time.Duration(0))
}

func TestProcessStreamingResponses_PreservesReasoningTimingWhenTrackingDisabledMidStream(t *testing.T) {
	updatedInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-updated-disable-reasoning"),
		agent.WithInvocationRunOptions(agent.RunOptions{
			DisableResponseUsageTracking: true,
		}),
	)
	var callbackCount int
	f := New(nil, nil, Options{
		ModelCallbacks: model.NewCallbacks().RegisterAfterModel(
			func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
				callbackCount++
				if callbackCount == 1 {
					return &model.AfterModelResult{
						Context: agent.NewInvocationContext(ctx, updatedInvocation),
					}, nil
				}
				return &model.AfterModelResult{}, nil
			},
		),
	})
	baseInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-base-disable-reasoning"),
	)
	req := &model.Request{
		GenerationConfig: model.GenerationConfig{
			Stream: true,
		},
	}
	response1 := &model.Response{
		IsPartial: true,
		Choices: []model.Choice{
			{Delta: model.Message{ReasoningContent: "thinking"}},
		},
	}
	response2 := &model.Response{
		IsPartial: true,
		Choices: []model.Choice{
			{Delta: model.Message{ReasoningContent: "thinking-more"}},
		},
	}
	response3 := &model.Response{
		Choices: []model.Choice{
			{Delta: model.Message{Content: "done"}},
		},
	}
	responseSeq := func(yield func(*model.Response) bool) {
		time.Sleep(time.Millisecond)
		yield(response1)
		time.Sleep(time.Millisecond)
		yield(response2)
		yield(response3)
	}
	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(
		agent.NewInvocationContext(context.Background(), baseInvocation),
		"s",
	)
	defer span.End()
	lastEvent, err := f.processStreamingResponses(
		ctx,
		baseInvocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.Greater(t, baseInvocation.GetOrCreateTimingInfo().ReasoningDuration, time.Duration(0))
	require.Nil(t, response2.Usage)
	require.Nil(t, response3.Usage)
}

func TestProcessStreamingResponses_PreservesOriginalInvocationEventMetadata(t *testing.T) {
	f := New(nil, nil, Options{
		ModelCallbacks: model.NewCallbacks().RegisterAfterModel(
			func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
				updatedInvocation := agent.NewInvocation(
					agent.WithInvocationID("inv-updated-event"),
					agent.WithInvocationRunOptions(agent.RunOptions{
						DisablePartialEventIDs:        true,
						DisablePartialEventTimestamps: true,
					}),
				)
				return &model.AfterModelResult{
					Context: agent.NewInvocationContext(ctx, updatedInvocation),
				}, nil
			},
		),
	})
	baseInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-base-event"),
		agent.WithInvocationRunOptions(agent.RunOptions{
			RequestID: "req-base",
		}),
		agent.WithInvocationEventFilterKey("filter-base"),
	)
	baseInvocation.AgentName = "base-agent"
	req := &model.Request{}
	response := &model.Response{
		IsPartial: true,
		Choices: []model.Choice{
			{Message: model.NewAssistantMessage("partial")},
		},
	}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(response)
	}
	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(
		agent.NewInvocationContext(context.Background(), baseInvocation),
		"s",
	)
	defer span.End()

	lastEvent, err := f.processStreamingResponses(
		ctx,
		baseInvocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.Equal(t, baseInvocation.InvocationID, lastEvent.InvocationID)
	require.Equal(t, baseInvocation.AgentName, lastEvent.Author)
	require.Equal(t, baseInvocation.RunOptions.RequestID, lastEvent.RequestID)
	require.Equal(t, baseInvocation.GetEventFilterKey(), lastEvent.FilterKey)
	require.Empty(t, lastEvent.ID)
	require.True(t, lastEvent.Timestamp.IsZero())
}

func TestProcessStreamingResponses_PostprocessUsesOriginalInvocation(t *testing.T) {
	updatedInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-updated-postprocess"),
	)
	f := New(nil, []flow.ResponseProcessor{&endInvocationResponseProcessor{}}, Options{
		ModelCallbacks: model.NewCallbacks().RegisterAfterModel(
			func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
				return &model.AfterModelResult{
					Context: agent.NewInvocationContext(ctx, updatedInvocation),
				}, nil
			},
		),
	})
	baseInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-base-postprocess"),
	)
	req := &model.Request{}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(&model.Response{
			Choices: []model.Choice{
				{Message: model.NewAssistantMessage("done")},
			},
		})
	}
	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(
		agent.NewInvocationContext(context.Background(), baseInvocation),
		"s",
	)
	defer span.End()

	lastEvent, err := f.processStreamingResponses(
		ctx,
		baseInvocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.True(t, baseInvocation.EndInvocation)
	require.False(t, updatedInvocation.EndInvocation)
}

func TestProcessStreamingResponses_AfterModelErrorKeepsOriginalInvocationEventMetadata(t *testing.T) {
	var callbackCount int
	updatedInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-updated-error"),
	)
	f := New(nil, nil, Options{
		ModelCallbacks: model.NewCallbacks().RegisterAfterModel(
			func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
				callbackCount++
				if callbackCount == 1 {
					return &model.AfterModelResult{
						Context: agent.NewInvocationContext(ctx, updatedInvocation),
					}, nil
				}
				return nil, errors.New("after-model boom")
			},
		),
	})
	baseInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-base-error"),
		agent.WithInvocationEventFilterKey("flow/base"),
		agent.WithInvocationRunOptions(agent.RunOptions{
			RequestID: "req-base-error",
		}),
	)
	baseInvocation.AgentName = "base-agent"
	req := &model.Request{}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(&model.Response{
			IsPartial: true,
			Choices: []model.Choice{
				{Message: model.NewAssistantMessage("partial")},
			},
		})
		yield(&model.Response{
			IsPartial: true,
			Choices: []model.Choice{
				{Message: model.NewAssistantMessage("partial-2")},
			},
		})
	}
	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	ctx, span := tracer.Start(
		agent.NewInvocationContext(context.Background(), baseInvocation),
		"s",
	)
	defer span.End()

	lastEvent, err := f.processStreamingResponses(
		ctx,
		baseInvocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.Error(t, err)
	require.Nil(t, lastEvent)
	var errorEvent *event.Event
	for len(eventChan) > 0 {
		evt := <-eventChan
		if evt != nil && evt.Error != nil {
			errorEvent = evt
			break
		}
	}
	require.NotNil(t, errorEvent)
	require.Equal(t, baseInvocation.InvocationID, errorEvent.InvocationID)
	require.Equal(t, baseInvocation.AgentName, errorEvent.Author)
	require.Equal(t, baseInvocation.RunOptions.RequestID, errorEvent.RequestID)
	require.Equal(t, baseInvocation.GetEventFilterKey(), errorEvent.FilterKey)
	require.Equal(t, model.ErrorTypeFlowError, errorEvent.Error.Type)
}

func TestProcessStreamingResponses_UsesStableInvocationForTraceMetadata(t *testing.T) {
	updatedInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-updated-trace"),
	)
	f := New(nil, nil, Options{
		ModelCallbacks: model.NewCallbacks().RegisterAfterModel(
			func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
				return &model.AfterModelResult{
					Context: agent.NewInvocationContext(ctx, updatedInvocation),
				}, nil
			},
		),
	})
	modelImpl := &mockModel{}
	baseInvocation := agent.NewInvocation(
		agent.WithInvocationID("inv-base-trace"),
		agent.WithInvocationModel(modelImpl),
		agent.WithInvocationSession(&session.Session{
			ID:     "sess-base-trace",
			UserID: "user-base-trace",
		}),
	)
	req := &model.Request{}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(&model.Response{
			Choices: []model.Choice{
				{Message: model.NewAssistantMessage("done")},
			},
		})
	}
	eventChan := make(chan *event.Event, 10)
	span := newFlowRecordingSpan()
	lastEvent, err := f.processStreamingResponses(
		agent.NewInvocationContext(context.Background(), baseInvocation),
		baseInvocation,
		nil,
		req,
		responseSeq,
		eventChan,
		span,
		true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.True(t, flowHasAttr(span.attrs, semconvtrace.KeyInvocationID, baseInvocation.InvocationID))
	require.True(t, flowHasAttr(span.attrs, semconvtrace.KeyGenAIConversationID, baseInvocation.Session.ID))
	require.True(t, flowHasAttr(span.attrs, semconvtrace.KeyRunnerUserID, baseInvocation.Session.UserID))
	require.True(t, flowHasAttr(span.attrs, semconvtrace.KeyGenAIRequestModel, modelImpl.Info().Name))
}

// mockAgent implements agent.Agent for testing
type mockAgent struct {
	name  string
	tools []tool.CallableTool
}

func (m *mockAgent) Run(ctx context.Context, invocation *agent.Invocation) (<-chan *event.Event, error) {
	// Simple mock implementation
	eventChan := make(chan *event.Event, 1)
	defer close(eventChan)
	return eventChan, nil
}

func (m *mockAgent) Tools() []tool.CallableTool {
	return m.tools
}

func (m *mockAgent) Info() agent.Info {
	return agent.Info{
		Name:        m.name,
		Description: "Mock agent for testing",
	}
}

func (m *mockAgent) SubAgents() []agent.Agent {
	return nil
}

func (m *mockAgent) FindSubAgent(name string) agent.Agent {
	return nil
}

// mockAgentWithTools implements agent.Agent with tool.Tool support
type mockAgentWithTools struct {
	name  string
	tools []tool.Tool
}

func (m *mockAgentWithTools) Run(ctx context.Context, invocation *agent.Invocation) (<-chan *event.Event, error) {
	eventChan := make(chan *event.Event, 1)
	defer close(eventChan)
	return eventChan, nil
}

func (m *mockAgentWithTools) Tools() []tool.Tool {
	return m.tools
}

func (m *mockAgentWithTools) Info() agent.Info {
	return agent.Info{
		Name:        m.name,
		Description: "Mock agent with tools for testing",
	}
}

func (m *mockAgentWithTools) SubAgents() []agent.Agent {
	return nil
}

func (m *mockAgentWithTools) FindSubAgent(name string) agent.Agent {
	return nil
}

// testLLMRequest returns a minimal request that passes the empty-messages guard.
func testLLMRequest() *model.Request {
	return &model.Request{
		Messages: []model.Message{model.NewUserMessage("test")},
	}
}

func newRunFlow(respProcessors []flow.ResponseProcessor, opts ...Options) *Flow {
	opt := Options{}
	if len(opts) > 0 {
		opt = opts[0]
	}
	return New(
		[]flow.RequestProcessor{&seedMessagesRequestProcessor{
			messages: []model.Message{model.NewUserMessage("test")},
		}},
		respProcessors,
		opt,
	)
}

func runInvocationWithUserMessage(m model.Model, opts ...agent.InvocationOptions) *agent.Invocation {
	opts = append(opts, agent.WithInvocationModel(m))
	inv := agent.NewInvocation(opts...)
	inv.Message = model.NewUserMessage("test")
	return inv
}

// mockModel implements model.Model for testing
type mockModel struct {
	ShouldError bool
	responses   []*model.Response
	currentIdx  int
	mu          sync.Mutex
	requests    []*model.Request
}

type tailoringModel struct{}

func (m *tailoringModel) Info() model.Info {
	return model.Info{Name: "tailoring-model"}
}

func (m *tailoringModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	beforeMessages := len(req.Messages)
	req.Messages = req.Messages[:1]
	imodelrequest.RecordTokenTailoring(
		ctx,
		imodelrequest.TokenTailoringRecord{
			Provider:       "tailoringModel",
			MaxInputTokens: 100,
			BeforeMessages: beforeMessages,
			AfterMessages:  len(req.Messages),
		},
	)
	respChan := make(chan *model.Response, 1)
	respChan <- &model.Response{
		Done: true,
		Choices: []model.Choice{{
			Message: model.NewAssistantMessage("ok"),
		}},
	}
	close(respChan)
	return respChan, nil
}

type lazyTailoringModel struct{}

func (m *lazyTailoringModel) Info() model.Info {
	return model.Info{Name: "lazy-tailoring-model"}
}

func (m *lazyTailoringModel) GenerateContent(
	context.Context,
	*model.Request,
) (<-chan *model.Response, error) {
	return nil, errors.New("unexpected GenerateContent call")
}

func (m *lazyTailoringModel) GenerateContentIter(
	ctx context.Context,
	req *model.Request,
) (model.Seq[*model.Response], error) {
	return func(yield func(*model.Response) bool) {
		beforeMessages := len(req.Messages)
		req.Messages = req.Messages[:1]
		imodelrequest.RecordTokenTailoring(
			ctx,
			imodelrequest.TokenTailoringRecord{
				Provider:       "lazyTailoringModel",
				MaxInputTokens: 100,
				BeforeMessages: beforeMessages,
				AfterMessages:  len(req.Messages),
			},
		)
		yield(&model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewAssistantMessage("ok"),
			}},
		})
	}, nil
}

type namedFlowModel struct {
	name   string
	called bool
	mu     sync.Mutex
}

func (m *namedFlowModel) Info() model.Info {
	return model.Info{Name: m.name}
}

func (m *namedFlowModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	m.mu.Lock()
	m.called = true
	m.mu.Unlock()
	respChan := make(chan *model.Response, 1)
	respChan <- &model.Response{
		Done: true,
		Choices: []model.Choice{{
			Message: model.NewAssistantMessage("ok"),
		}},
	}
	close(respChan)
	return respChan, nil
}

func (m *namedFlowModel) Called() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.called
}

type captureInvocationModelNameProcessor struct {
	modelName string
}

func (p *captureInvocationModelNameProcessor) ProcessRequest(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	ch chan<- *event.Event,
) {
	if invocation != nil && invocation.Model != nil {
		p.modelName = invocation.Model.Info().Name
	}
}

func (m *mockModel) Info() model.Info {
	return model.Info{
		Name: "mock",
	}
}

func (m *mockModel) GenerateContent(ctx context.Context, req *model.Request) (<-chan *model.Response, error) {
	if m.ShouldError {
		return nil, errors.New("mock model error")
	}
	m.recordRequest(req)

	respChan := make(chan *model.Response, len(m.responses))

	go func() {
		defer close(respChan)
		for _, resp := range m.responses {
			select {
			case respChan <- resp:
			case <-ctx.Done():
				return
			}
		}
	}()

	return respChan, nil
}

func (m *mockModel) recordRequest(req *model.Request) {
	if req == nil {
		return
	}
	cloned := &model.Request{
		Messages: cloneMessagesForTest(req.Messages),
	}
	m.mu.Lock()
	m.requests = append(m.requests, cloned)
	m.mu.Unlock()
}

func (m *mockModel) LastRequest() *model.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.requests) == 0 {
		return nil
	}
	return m.requests[len(m.requests)-1]
}

func cloneMessagesForTest(messages []model.Message) []model.Message {
	if messages == nil {
		return nil
	}
	cloned := make([]model.Message, len(messages))
	for i, msg := range messages {
		cloned[i] = msg
		if len(msg.ContentParts) > 0 {
			cloned[i].ContentParts = append([]model.ContentPart(nil), msg.ContentParts...)
		}
		if len(msg.ToolCalls) > 0 {
			cloned[i].ToolCalls = append([]model.ToolCall(nil), msg.ToolCalls...)
		}
	}
	return cloned
}

type mockIterModel struct {
	IterSeq model.Seq[*model.Response]
	IterErr error

	GenerateContentCalled     bool
	GenerateContentIterCalled bool
}

func (m *mockIterModel) Info() model.Info {
	return model.Info{Name: "mock-iter"}
}

func (m *mockIterModel) GenerateContent(ctx context.Context, req *model.Request) (<-chan *model.Response, error) {
	m.GenerateContentCalled = true
	ch := make(chan *model.Response)
	close(ch)
	return ch, nil
}

func (m *mockIterModel) GenerateContentIter(ctx context.Context, req *model.Request) (model.Seq[*model.Response], error) {
	m.GenerateContentIterCalled = true
	if m.IterErr != nil {
		return nil, m.IterErr
	}
	return m.IterSeq, nil
}

type stubPluginManager struct{}

func (stubPluginManager) AgentCallbacks() *agent.Callbacks { return nil }
func (stubPluginManager) ModelCallbacks() *model.Callbacks { return nil }
func (stubPluginManager) ToolCallbacks() *tool.Callbacks   { return nil }
func (stubPluginManager) OnEvent(context.Context, *agent.Invocation, *event.Event) (*event.Event, error) {
	return nil, nil
}
func (stubPluginManager) Close(context.Context) error { return nil }

// mockRequestProcessor implements flow.RequestProcessor
type mockRequestProcessor struct{}

func (m *mockRequestProcessor) ProcessRequest(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	ch chan<- *event.Event,
) {
	evt := event.New(invocation.InvocationID, invocation.AgentName)
	evt.Object = "preprocessing"
	select {
	case ch <- evt:
	default:
	}
}

type seedMessagesRequestProcessor struct {
	messages []model.Message
}

func (p *seedMessagesRequestProcessor) ProcessRequest(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	ch chan<- *event.Event,
) {
	req.Messages = append(req.Messages, cloneMessagesForTest(p.messages)...)
}

const flowRunPanicTestMsg = "boom"

type panicRequestProcessor struct{}

func (p *panicRequestProcessor) ProcessRequest(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	ch chan<- *event.Event,
) {
	panic(errors.New(flowRunPanicTestMsg))
}

// mockResponseProcessor implements flow.ResponseProcessor
type mockResponseProcessor struct{}

func (m *mockResponseProcessor) ProcessResponse(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	resp *model.Response,
	ch chan<- *event.Event,
) {
	evt := event.New(invocation.InvocationID, invocation.AgentName)
	evt.Object = "postprocessing"
	select {
	case ch <- evt:
	default:
	}
}

type cancelResponseProcessor struct {
	cancel context.CancelFunc
}

func (c *cancelResponseProcessor) ProcessResponse(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	resp *model.Response,
	ch chan<- *event.Event,
) {
	c.cancel()
}

type endInvocationResponseProcessor struct{}

func (p *endInvocationResponseProcessor) ProcessResponse(
	ctx context.Context,
	invocation *agent.Invocation,
	req *model.Request,
	resp *model.Response,
	ch chan<- *event.Event,
) {
	if invocation != nil {
		invocation.EndInvocation = true
	}
}

func TestFlow_Interface(t *testing.T) {
	llmFlow := New(nil, nil, Options{})
	var f flow.Flow = llmFlow

	// Test that the flow implements the interface
	log.Debugf("Flow interface test: %v", f)

	// Simple compile test
	var _ flow.Flow = f
}

func TestFlow_Run_RecoversPanic(t *testing.T) {
	ctx, cancel := context.WithTimeout(
		context.Background(),
		2*time.Second,
	)
	defer cancel()

	llmFlow := New(
		[]flow.RequestProcessor{&panicRequestProcessor{}},
		nil,
		Options{},
	)
	invocation := agent.NewInvocation(
		agent.WithInvocationModel(&mockModel{}),
		agent.WithInvocationSession(&session.Session{ID: "test-session"}),
	)
	eventChan, err := llmFlow.Run(ctx, invocation)
	require.NoError(t, err)

	var errorEvent *event.Event
	for evt := range eventChan {
		if evt.RequiresCompletion {
			key := agent.AppendEventNoticeKeyPrefix + evt.ID
			invocation.NotifyCompletion(ctx, key)
		}
		if evt.Error != nil {
			errorEvent = evt
		}
	}

	require.NotNil(t, errorEvent)
	require.Equal(t, model.ErrorTypeFlowError, errorEvent.Error.Type)
	require.Contains(t, errorEvent.Error.Message, flowRunPanicTestMsg)
}

const flowRunPanicTestUnknownValue = 123

func TestRecoverFlowRunPanic_NoPanic(t *testing.T) {
	func() {
		defer recoverFlowRunPanic(context.Background(), nil, nil)
	}()
}

func TestRecoverFlowRunPanic_EmitsEventForUnknownType(t *testing.T) {
	ctx := context.Background()
	invocation := &agent.Invocation{
		InvocationID: "test-invocation",
		AgentName:    "test-agent",
	}
	eventChan := make(chan *event.Event, 1)

	func() {
		defer recoverFlowRunPanic(ctx, invocation, eventChan)
		panic(flowRunPanicTestUnknownValue)
	}()

	select {
	case evt := <-eventChan:
		require.NotNil(t, evt.Error)
		require.Equal(t, model.ErrorTypeFlowError, evt.Error.Type)
		require.Contains(t, evt.Error.Message, "123")
	default:
		t.Fatal("expected error event")
	}
}

func TestFlowInvocationIDAndAgentName(t *testing.T) {
	require.Equal(t, "", flowInvocationID(nil))
	require.Equal(t, "", flowAgentName(nil))

	invocation := &agent.Invocation{
		InvocationID: "test-invocation",
		AgentName:    "test-agent",
	}
	require.Equal(t, invocation.InvocationID, flowInvocationID(invocation))
	require.Equal(t, invocation.AgentName, flowAgentName(invocation))
}

func TestModelCallbacks_BeforeSkip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	modelCallbacks := model.NewCallbacks()
	modelCallbacks.RegisterBeforeModel(func(ctx context.Context, req *model.Request) (*model.Response, error) {
		return &model.Response{ID: "skip-response"}, nil // Return custom response to skip model call
	})

	llmFlow := New(nil, nil, Options{ModelCallbacks: modelCallbacks})
	invocation := agent.NewInvocation(
		agent.WithInvocationModel(&mockModel{
			responses: []*model.Response{{ID: "should-not-be-called"}},
		}),
		agent.WithInvocationSession(&session.Session{ID: "test-session"}),
	)
	eventChan, err := llmFlow.Run(ctx, invocation)
	require.NoError(t, err)
	var events []*event.Event
	for evt := range eventChan {
		if evt.RequiresCompletion {
			key := agent.AppendEventNoticeKeyPrefix + evt.ID
			invocation.NotifyCompletion(ctx, key)
		}
		events = append(events, evt)
		if len(events) >= 2 {
			break
		}
	}
	require.Equal(t, 2, len(events))
	require.Equal(t, "skip-response", events[1].Response.ID)
}

func TestModelCBs_BeforeCustom(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	modelCallbacks := model.NewCallbacks()
	modelCallbacks.RegisterBeforeModel(func(ctx context.Context, req *model.Request) (*model.Response, error) {
		return &model.Response{ID: "custom-before"}, nil
	})

	llmFlow := New(nil, nil, Options{ModelCallbacks: modelCallbacks})
	invocation := agent.NewInvocation(
		agent.WithInvocationModel(&mockModel{
			responses: []*model.Response{{ID: "should-not-be-called"}},
		}),
		agent.WithInvocationSession(&session.Session{ID: "test-session"}),
	)
	eventChan, err := llmFlow.Run(ctx, invocation)
	require.NoError(t, err)
	var events []*event.Event
	for evt := range eventChan {
		if evt.RequiresCompletion {
			key := agent.AppendEventNoticeKeyPrefix + evt.ID
			invocation.NotifyCompletion(ctx, key)
		}
		events = append(events, evt)
		if len(events) >= 2 {
			break
		}
	}
	require.Equal(t, 2, len(events))
	require.Equal(t, "custom-before", events[1].Response.ID)
}

func TestModelCallbacks_BeforeError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	modelCallbacks := model.NewCallbacks()
	modelCallbacks.RegisterBeforeModel(func(ctx context.Context, req *model.Request) (*model.Response, error) {
		return nil, errors.New("before error")
	})

	llmFlow := New(nil, nil, Options{ModelCallbacks: modelCallbacks})
	invocation := agent.NewInvocation(
		agent.WithInvocationModel(&mockModel{
			responses: []*model.Response{{ID: "should-not-be-called"}},
		}),
		agent.WithInvocationSession(&session.Session{ID: "test-session"}),
	)
	eventChan, err := llmFlow.Run(ctx, invocation)
	require.NoError(t, err)
	var events []*event.Event
	for evt := range eventChan {
		if evt.RequiresCompletion {
			key := agent.AppendEventNoticeKeyPrefix + evt.ID
			invocation.NotifyCompletion(ctx, key)
		}
		events = append(events, evt)
		if len(events) >= 2 {
			break
		}
		// Receive the first error event and cancel ctx to prevent deadlock.
		if evt.Error != nil && evt.Error.Message == "before error" {
			cancel()
			break
		}
	}
	require.Equal(t, 2, len(events))
	require.Equal(t, "before error", events[1].Error.Message)
}

func TestModelCallbacks_BeforeSetsContext_AfterSeesValue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	const want = "ctx-from-before"
	afterSawCh := make(chan string, 1)

	modelCallbacks := model.NewCallbacks().
		RegisterBeforeModel(func(
			ctx context.Context,
			args *model.BeforeModelArgs,
		) (*model.BeforeModelResult, error) {
			return &model.BeforeModelResult{
				Context: context.WithValue(ctx, testCtxKey{}, want),
			}, nil
		}).
		RegisterAfterModel(func(
			ctx context.Context,
			args *model.AfterModelArgs,
		) (*model.AfterModelResult, error) {
			if v, ok := ctx.Value(testCtxKey{}).(string); ok {
				select {
				case afterSawCh <- v:
				default:
				}
			}
			return nil, nil
		})

	llmFlow := newRunFlow(nil, Options{ModelCallbacks: modelCallbacks})
	invocation := runInvocationWithUserMessage(&mockModel{
		responses: []*model.Response{
			{
				Done: true,
				Choices: []model.Choice{
					{Message: model.NewAssistantMessage("ok")},
				},
			},
		},
	}, agent.WithInvocationSession(&session.Session{ID: "test-session"}))

	eventChan, err := llmFlow.Run(ctx, invocation)
	require.NoError(t, err)

	for evt := range eventChan {
		if evt.RequiresCompletion {
			key := agent.AppendEventNoticeKeyPrefix + evt.ID
			invocation.NotifyCompletion(ctx, key)
		}
	}

	select {
	case got := <-afterSawCh:
		require.Equal(t, want, got)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for after callback to observe context value")
	}
}

func TestModelCBs_AfterOverride(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	modelCallbacks := model.NewCallbacks()
	modelCallbacks.RegisterAfterModel(
		func(ctx context.Context, req *model.Request, rsp *model.Response, modelErr error) (*model.Response, error) {
			return &model.Response{Object: "after-override"}, nil
		},
	)

	llmFlow := newRunFlow(nil, Options{ModelCallbacks: modelCallbacks})
	invocation := runInvocationWithUserMessage(&mockModel{
		responses: []*model.Response{{ID: "original"}},
	}, agent.WithInvocationSession(&session.Session{ID: "test-session"}))
	eventChan, err := llmFlow.Run(ctx, invocation)
	require.NoError(t, err)
	var events []*event.Event
	for evt := range eventChan {
		if evt.RequiresCompletion {
			key := agent.AppendEventNoticeKeyPrefix + evt.ID
			invocation.NotifyCompletion(ctx, key)
		}
		events = append(events, evt)
		if len(events) >= 2 {
			break
		}
	}
	require.Equal(t, 2, len(events))
	t.Log(events[0])
	require.Equal(t, "after-override", events[1].Response.Object)
}

func TestModelCallbacks_AfterError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	modelCallbacks := model.NewCallbacks()
	modelCallbacks.RegisterAfterModel(
		func(ctx context.Context, req *model.Request, rsp *model.Response, modelErr error) (*model.Response, error) {
			return nil, errors.New("after error")
		},
	)

	llmFlow := newRunFlow(nil, Options{ModelCallbacks: modelCallbacks})
	invocation := runInvocationWithUserMessage(&mockModel{
		responses: []*model.Response{{ID: "original"}},
	}, agent.WithInvocationSession(&session.Session{ID: "test-session"}))
	eventChan, err := llmFlow.Run(ctx, invocation)
	require.NoError(t, err)
	var events []*event.Event
	for evt := range eventChan {
		if evt.RequiresCompletion {
			key := agent.AppendEventNoticeKeyPrefix + evt.ID
			invocation.NotifyCompletion(ctx, key)
		}
		events = append(events, evt)
		if len(events) >= 2 {
			break
		}
		// Receive the first error event and cancel ctx to prevent deadlock.
		if evt.Error != nil && evt.Error.Message == "after error" {
			cancel()
			break
		}
	}
	require.Equal(t, 2, len(events))
	require.Equal(t, "after error", events[1].Error.Message)
}

func TestFlow_RunBeforeModelCallbacks_NoModelCallbacks(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation()
	inv.Plugins = stubPluginManager{}

	ctx := context.Background()
	gotCtx, resp, err := f.runBeforeModelCallbacks(ctx, inv, &model.Request{}, inv.Model)
	require.NoError(t, err)
	require.Equal(t, ctx, gotCtx)
	require.Nil(t, resp)
}

func TestFlow_RunBeforeModelCallbacks_PreservesInvocationContext(t *testing.T) {
	inv := agent.NewInvocation(agent.WithInvocationID("invocation-id"))
	local := model.NewCallbacks().RegisterBeforeModel(func(
		ctx context.Context,
		args *model.BeforeModelArgs,
	) (*model.BeforeModelResult, error) {
		callbackInvocation, ok := agent.InvocationFromContext(ctx)
		require.True(t, ok)
		require.Same(t, inv, callbackInvocation)
		return &model.BeforeModelResult{Context: context.WithValue(ctx, testCtxKey{}, "v")}, nil
	})
	f := New(nil, nil, Options{ModelCallbacks: local})
	gotCtx, resp, err := f.runBeforeModelCallbacks(context.Background(), inv, &model.Request{}, inv.Model)
	require.NoError(t, err)
	require.Nil(t, resp)
	require.Equal(t, "v", gotCtx.Value(testCtxKey{}))
	callbackInvocation, ok := agent.InvocationFromContext(gotCtx)
	require.True(t, ok)
	require.Same(t, inv, callbackInvocation)
}

func TestFlow_RunBeforeModelCallbacks_PreservesReplacedInvocationContext(t *testing.T) {
	inv := agent.NewInvocation(agent.WithInvocationID("original-invocation-id"))
	replacementInvocation := agent.NewInvocation(agent.WithInvocationID("replacement-invocation-id"))
	local := model.NewCallbacks().RegisterBeforeModel(func(
		ctx context.Context,
		args *model.BeforeModelArgs,
	) (*model.BeforeModelResult, error) {
		return &model.BeforeModelResult{
			Context: agent.NewInvocationContext(context.WithValue(ctx, testCtxKey{}, "v"), replacementInvocation),
		}, nil
	})
	f := New(nil, nil, Options{ModelCallbacks: local})
	gotCtx, resp, err := f.runBeforeModelCallbacks(context.Background(), inv, &model.Request{}, inv.Model)
	require.NoError(t, err)
	require.Nil(t, resp)
	require.Equal(t, "v", gotCtx.Value(testCtxKey{}))
	callbackInvocation, ok := agent.InvocationFromContext(gotCtx)
	require.True(t, ok)
	require.Same(t, replacementInvocation, callbackInvocation)
}

func TestFlow_RunBeforeModelCallbacks_PreservesInvocationContextWithinCallbackGroup(t *testing.T) {
	inv := agent.NewInvocation(agent.WithInvocationID("invocation-id"))
	local := model.NewCallbacks().
		RegisterBeforeModel(func(
			ctx context.Context,
			args *model.BeforeModelArgs,
		) (*model.BeforeModelResult, error) {
			return &model.BeforeModelResult{
				Context: context.WithValue(context.Background(), testCtxKey{}, "v"),
			}, nil
		}).
		RegisterBeforeModel(func(
			ctx context.Context,
			args *model.BeforeModelArgs,
		) (*model.BeforeModelResult, error) {
			callbackInvocation, ok := agent.InvocationFromContext(ctx)
			require.True(t, ok)
			require.Same(t, inv, callbackInvocation)
			return nil, nil
		})
	f := New(nil, nil, Options{ModelCallbacks: local})
	gotCtx, resp, err := f.runBeforeModelCallbacks(context.Background(), inv, &model.Request{}, inv.Model)
	require.NoError(t, err)
	require.Nil(t, resp)
	require.Equal(t, "v", gotCtx.Value(testCtxKey{}))
	callbackInvocation, ok := agent.InvocationFromContext(gotCtx)
	require.True(t, ok)
	require.Same(t, inv, callbackInvocation)
}

func TestFlow_RunBeforeModelCallbacks_PreservesReplacedInvocationWithinCallbackGroup(t *testing.T) {
	inv := agent.NewInvocation(agent.WithInvocationID("original-invocation-id"))
	replacementInvocation := agent.NewInvocation(agent.WithInvocationID("replacement-invocation-id"))
	local := model.NewCallbacks().
		RegisterBeforeModel(func(
			ctx context.Context,
			args *model.BeforeModelArgs,
		) (*model.BeforeModelResult, error) {
			return &model.BeforeModelResult{
				Context: agent.NewInvocationContext(context.Background(), replacementInvocation),
			}, nil
		}).
		RegisterBeforeModel(func(
			ctx context.Context,
			args *model.BeforeModelArgs,
		) (*model.BeforeModelResult, error) {
			callbackInvocation, ok := agent.InvocationFromContext(ctx)
			require.True(t, ok)
			require.Same(t, replacementInvocation, callbackInvocation)
			return nil, nil
		})
	f := New(nil, nil, Options{ModelCallbacks: local})
	gotCtx, resp, err := f.runBeforeModelCallbacks(context.Background(), inv, &model.Request{}, inv.Model)
	require.NoError(t, err)
	require.Nil(t, resp)
	callbackInvocation, ok := agent.InvocationFromContext(gotCtx)
	require.True(t, ok)
	require.Same(t, replacementInvocation, callbackInvocation)
}

func TestFlow_RunBeforeModelCallbacks_PreservesReplacementInvocationForFreshResultContext(t *testing.T) {
	inv := agent.NewInvocation(agent.WithInvocationID("original-invocation-id"))
	replacementInvocation := agent.NewInvocation(agent.WithInvocationID("replacement-invocation-id"))
	local := model.NewCallbacks().
		RegisterBeforeModel(func(
			ctx context.Context,
			args *model.BeforeModelArgs,
		) (*model.BeforeModelResult, error) {
			return &model.BeforeModelResult{
				Context: agent.NewInvocationContext(context.Background(), replacementInvocation),
			}, nil
		}).
		RegisterBeforeModel(func(
			ctx context.Context,
			args *model.BeforeModelArgs,
		) (*model.BeforeModelResult, error) {
			callbackInvocation, ok := agent.InvocationFromContext(ctx)
			require.True(t, ok)
			require.Same(t, replacementInvocation, callbackInvocation)
			return &model.BeforeModelResult{
				Context: context.WithValue(context.Background(), testCtxKey{}, "v"),
			}, nil
		})
	f := New(nil, nil, Options{ModelCallbacks: local})
	gotCtx, resp, err := f.runBeforeModelCallbacks(context.Background(), inv, &model.Request{}, inv.Model)
	require.NoError(t, err)
	require.Nil(t, resp)
	require.Equal(t, "v", gotCtx.Value(testCtxKey{}))
	callbackInvocation, ok := agent.InvocationFromContext(gotCtx)
	require.True(t, ok)
	require.Same(t, replacementInvocation, callbackInvocation)
}

func TestFlow_RunBeforeModelCallbacks_DoesNotMutateSharedBeforeModelResult(t *testing.T) {
	sharedResult := &model.BeforeModelResult{
		Context: context.WithValue(context.Background(), testCtxKey{}, "v"),
	}
	local := model.NewCallbacks().RegisterBeforeModel(func(
		ctx context.Context,
		args *model.BeforeModelArgs,
	) (*model.BeforeModelResult, error) {
		return sharedResult, nil
	})
	f := New(nil, nil, Options{ModelCallbacks: local})
	firstInvocation := agent.NewInvocation(agent.WithInvocationID("first-invocation-id"))
	firstCtx, resp, err := f.runBeforeModelCallbacks(context.Background(), firstInvocation, &model.Request{}, firstInvocation.Model)
	require.NoError(t, err)
	require.Nil(t, resp)
	require.Equal(t, "v", firstCtx.Value(testCtxKey{}))
	firstCallbackInvocation, ok := agent.InvocationFromContext(firstCtx)
	require.True(t, ok)
	require.Same(t, firstInvocation, firstCallbackInvocation)
	secondInvocation := agent.NewInvocation(agent.WithInvocationID("second-invocation-id"))
	secondCtx, resp, err := f.runBeforeModelCallbacks(context.Background(), secondInvocation, &model.Request{}, secondInvocation.Model)
	require.NoError(t, err)
	require.Nil(t, resp)
	require.Equal(t, "v", secondCtx.Value(testCtxKey{}))
	secondCallbackInvocation, ok := agent.InvocationFromContext(secondCtx)
	require.True(t, ok)
	require.Same(t, secondInvocation, secondCallbackInvocation)
	_, ok = agent.InvocationFromContext(sharedResult.Context)
	require.False(t, ok)
}

func TestFlow_GenerateContentSeq_UsesIterModel(t *testing.T) {
	f := New(nil, nil, Options{})
	iterModel := &mockIterModel{
		IterSeq: func(yield func(*model.Response) bool) {
			yield(&model.Response{ID: "iter"})
		},
	}
	inv := agent.NewInvocation(agent.WithInvocationModel(iterModel))

	seq, err := f.generateContentSeq(context.Background(), inv, testLLMRequest(), inv.Model)
	require.NoError(t, err)
	require.True(t, iterModel.GenerateContentIterCalled)
	require.False(t, iterModel.GenerateContentCalled)

	var responses []*model.Response
	seq(func(resp *model.Response) bool {
		responses = append(responses, resp)
		return true
	})
	require.Len(t, responses, 1)
	require.Equal(t, "iter", responses[0].ID)
}

func TestFlow_GenerateContentSeq_AssignsGeneratedIDForStreamingResponses(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation(agent.WithInvocationModel(&mockModel{
		responses: []*model.Response{
			{Object: model.ObjectTypeChatCompletionChunk, IsPartial: true},
			{Object: model.ObjectTypeChatCompletion, Done: true},
		},
	}))
	seq, err := f.generateContentSeq(context.Background(), inv, testLLMRequest(), inv.Model)
	require.NoError(t, err)
	var responses []*model.Response
	seq(func(resp *model.Response) bool {
		responses = append(responses, resp)
		return true
	})
	require.Len(t, responses, 2)
	require.NotEmpty(t, responses[0].ID)
	require.Equal(t, responses[0].ID, responses[1].ID)
}

func TestFlow_GenerateContentSeq_PreservesActiveResponseIDWhenLaterChunksMissIt(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation(agent.WithInvocationModel(&mockModel{
		responses: []*model.Response{
			{ID: "resp-1", Object: model.ObjectTypeChatCompletionChunk, IsPartial: true},
			{Object: model.ObjectTypeChatCompletion, Done: true},
		},
	}))
	seq, err := f.generateContentSeq(context.Background(), inv, testLLMRequest(), inv.Model)
	require.NoError(t, err)
	var responses []*model.Response
	seq(func(resp *model.Response) bool {
		responses = append(responses, resp)
		return true
	})
	require.Len(t, responses, 2)
	require.Equal(t, "resp-1", responses[0].ID)
	require.Equal(t, "resp-1", responses[1].ID)
}

func TestFlow_GenerateContentSeq_KeepsGeneratedIDWhenRealIDArrivesLate(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation(agent.WithInvocationModel(&mockModel{
		responses: []*model.Response{
			{Object: model.ObjectTypeChatCompletionChunk, IsPartial: true},
			{ID: "real-1", Object: model.ObjectTypeChatCompletion, Done: true},
		},
	}))
	seq, err := f.generateContentSeq(context.Background(), inv, testLLMRequest(), inv.Model)
	require.NoError(t, err)
	var responses []*model.Response
	seq(func(resp *model.Response) bool {
		responses = append(responses, resp)
		return true
	})
	require.Len(t, responses, 2)
	require.NotEmpty(t, responses[0].ID)
	require.Equal(t, responses[0].ID, responses[1].ID)
	require.NotEqual(t, "real-1", responses[0].ID)
	require.NotEqual(t, "real-1", responses[1].ID)
}

func TestFlow_GenerateContentSeq_ResetsGeneratedIDAfterFinalResponse(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation(agent.WithInvocationModel(&mockModel{
		responses: []*model.Response{
			{Object: model.ObjectTypeChatCompletion, Done: true},
			{Object: model.ObjectTypeChatCompletion, Done: true},
		},
	}))
	seq, err := f.generateContentSeq(context.Background(), inv, testLLMRequest(), inv.Model)
	require.NoError(t, err)
	var responses []*model.Response
	seq(func(resp *model.Response) bool {
		responses = append(responses, resp)
		return true
	})
	require.Len(t, responses, 2)
	require.NotEmpty(t, responses[0].ID)
	require.NotEmpty(t, responses[1].ID)
	require.NotEqual(t, responses[0].ID, responses[1].ID)
}

func TestFlow_GenerateContentSeq_IterModelAssignsGeneratedIDForStreamingResponses(t *testing.T) {
	f := New(nil, nil, Options{})
	iterModel := &mockIterModel{
		IterSeq: func(yield func(*model.Response) bool) {
			yield(&model.Response{Object: model.ObjectTypeChatCompletionChunk, IsPartial: true})
			yield(&model.Response{Object: model.ObjectTypeChatCompletion, Done: true})
		},
	}
	inv := agent.NewInvocation(agent.WithInvocationModel(iterModel))
	seq, err := f.generateContentSeq(context.Background(), inv, testLLMRequest(), inv.Model)
	require.NoError(t, err)
	require.True(t, iterModel.GenerateContentIterCalled)
	var responses []*model.Response
	seq(func(resp *model.Response) bool {
		responses = append(responses, resp)
		return true
	})
	require.Len(t, responses, 2)
	require.NotEmpty(t, responses[0].ID)
	require.Equal(t, responses[0].ID, responses[1].ID)
}

func TestNormalizeResponseIDs_NilSequence(t *testing.T) {
	require.Nil(t, normalizeResponseIDs(nil))
}

func TestNormalizeResponseIDs_PassesThroughNilResponse(t *testing.T) {
	seq := normalizeResponseIDs(func(yield func(*model.Response) bool) {
		yield(nil)
		yield(&model.Response{Object: model.ObjectTypeChatCompletion, Done: true, IsPartial: true})
		yield(&model.Response{Object: model.ObjectTypeChatCompletion, Done: true})
	})
	require.NotNil(t, seq)
	var responses []*model.Response
	seq(func(resp *model.Response) bool {
		responses = append(responses, resp)
		return true
	})
	require.Len(t, responses, 3)
	require.Nil(t, responses[0])
	require.NotEmpty(t, responses[1].ID)
	require.Equal(t, responses[1].ID, responses[2].ID)
}

func TestNormalizeResponseID_PreservesResponseWhenCurrentIDIsNil(t *testing.T) {
	resp := &model.Response{ID: "resp-1"}
	require.Same(t, resp, normalizeResponseID(resp, nil))
	require.Nil(t, normalizeResponseID(nil, new(string)))
}

func TestFlow_GenerateContentSeq_IterModelError(t *testing.T) {
	f := New(nil, nil, Options{})
	iterModel := &mockIterModel{
		IterErr: errors.New("iter error"),
	}
	inv := agent.NewInvocation(agent.WithInvocationModel(iterModel))

	seq, err := f.generateContentSeq(context.Background(), inv, testLLMRequest(), inv.Model)
	require.Error(t, err)
	require.Nil(t, seq)
	require.True(t, iterModel.GenerateContentIterCalled)
}

func TestFlow_GenerateContentSeq_NilIterModel(t *testing.T) {
	f := New(nil, nil, Options{})
	iterModel := &mockIterModel{}
	inv := agent.NewInvocation(agent.WithInvocationModel(iterModel))

	seq, err := f.generateContentSeq(context.Background(), inv, testLLMRequest(), inv.Model)
	require.ErrorContains(t, err, errMsgNoModelResponse)
	require.Nil(t, seq)
	require.True(t, iterModel.GenerateContentIterCalled)
	require.False(t, iterModel.GenerateContentCalled)
}

func TestFlow_GenerateContentSeq_NoResponseModel(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation(agent.WithInvocationModel(&noResponseModel{}))
	seq, err := f.generateContentSeq(context.Background(), inv, testLLMRequest(), inv.Model)
	require.NoError(t, err)
	require.NotNil(t, seq)
}

func TestFlow_CallLLM_MaxLLMCallsExceeded(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation(
		agent.WithInvocationModel(&mockModel{
			responses: []*model.Response{{ID: "ok"}},
		}),
	)
	inv.MaxLLMCalls = 1

	_, _, _, err := f.callLLM(context.Background(), inv, testLLMRequest(), inv.Model)
	require.NoError(t, err)

	_, _, _, err = f.callLLM(context.Background(), inv, testLLMRequest(), inv.Model)
	require.Error(t, err)
	require.Contains(t, err.Error(), "max LLM calls (1) exceeded")
}

func TestFlow_CallLLM_FinalizesOnLastAllowedCall(t *testing.T) {
	instruction := "finish with the available context"
	callbacks := model.NewCallbacks().
		RegisterBeforeModel(
			func(
				ctx context.Context,
				args *model.BeforeModelArgs,
			) (*model.BeforeModelResult, error) {
				require.True(t, imodelrequest.ToolsDisabled(ctx))
				require.Nil(t, args.Request.Tools)
				require.NotContains(t, args.Request.ExtraFields, "tool_choice")
				require.Equal(t, "value", args.Request.ExtraFields["keep"])
				require.Len(t, args.Request.Messages, 3)
				require.Equal(t, "base instruction", args.Request.Messages[0].Content)
				require.Equal(t, model.RoleUser, args.Request.Messages[2].Role)
				require.Equal(t, instruction, args.Request.Messages[2].Content)

				// Finalization remains tool-free even if a callback attempts
				// to restore tools and replaces the callback context.
				args.Request.Tools = map[string]tool.Tool{
					"lookup": &mockLongRunnerTool{name: "lookup"},
				}
				args.Request.ExtraFields["tool_choice"] = "required"
				return &model.BeforeModelResult{
					Context: context.Background(),
				}, nil
			},
		).
		RegisterBeforeModel(
			func(
				ctx context.Context,
				args *model.BeforeModelArgs,
			) (*model.BeforeModelResult, error) {
				require.True(t, imodelrequest.ToolsDisabled(ctx))
				require.Nil(t, args.Request.Tools)
				require.NotContains(t, args.Request.ExtraFields, "tool_choice")

				args.Request.Tools = map[string]tool.Tool{
					"lookup": &mockLongRunnerTool{name: "lookup"},
				}
				args.Request.ExtraFields["tool_choice"] = "required"
				return nil, nil
			},
		)
	f := New(nil, nil, Options{ModelCallbacks: callbacks})
	modelStub := &mockModel{
		responses: []*model.Response{{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewAssistantMessage("final"),
			}},
		}},
	}
	inv := agent.NewInvocation(agent.WithInvocationModel(modelStub))
	inv.MaxLLMCalls = 1
	calllimit.Configure(inv, &instruction, nil)
	req := &model.Request{
		Messages: []model.Message{
			model.NewSystemMessage("base instruction"),
			model.NewUserMessage("question"),
		},
		Tools: map[string]tool.Tool{
			"lookup": &mockLongRunnerTool{name: "lookup"},
		},
		ExtraFields: map[string]any{
			"tool_choice": "required",
			"keep":        "value",
		},
	}

	gotCtx, seq, modelCalled, err := f.callLLM(
		context.Background(),
		inv,
		req,
		inv.Model,
	)

	require.NoError(t, err)
	require.True(t, modelCalled)
	require.NotNil(t, seq)
	require.True(t, imodelrequest.ToolsDisabled(gotCtx))
	require.Nil(t, req.Tools)
	require.NotContains(t, req.ExtraFields, "tool_choice")
	require.Equal(t, "value", req.ExtraFields["keep"])
	require.Equal(t, "base instruction", req.Messages[0].Content)
	require.Len(t, req.Messages, 3)
	require.Equal(t, model.RoleUser, req.Messages[2].Role)
	require.Equal(t, instruction, req.Messages[2].Content)
	require.True(t, calllimit.Active(inv))
}

func TestFlow_CallLLM_FinalizationIsExcludedFromSummaryFork(t *testing.T) {
	instruction := "finish with the available context"
	rewrittenInstruction := "rewritten finalization instruction"
	callbackPart := "callback-added content part"
	callbacks := model.NewCallbacks().RegisterBeforeModel(
		func(
			_ context.Context,
			args *model.BeforeModelArgs,
		) (*model.BeforeModelResult, error) {
			require.NotNil(t, args.Request)
			require.NotEmpty(t, args.Request.Messages)
			tail := &args.Request.Messages[len(args.Request.Messages)-1]
			require.Equal(t, instruction, tail.Content)
			tail.Content = rewrittenInstruction
			tail.ContentParts = append(
				tail.ContentParts,
				model.ContentPart{
					Type: model.ContentTypeText,
					Text: &callbackPart,
				},
			)
			return nil, nil
		},
	)
	response := &model.Response{
		Done: true,
		Choices: []model.Choice{{
			Message: model.NewAssistantMessage("final answer"),
		}},
	}
	modelStub := &mockModel{responses: []*model.Response{response}}
	f := New(nil, nil, Options{ModelCallbacks: callbacks})
	inv := agent.NewInvocation(agent.WithInvocationModel(modelStub))
	inv.MaxLLMCalls = 1
	calllimit.Configure(inv, &instruction, nil)
	req := &model.Request{Messages: []model.Message{
		model.NewUserMessage("real user question"),
	}}

	_, _, modelCalled, err := f.callLLM(
		context.Background(),
		inv,
		req,
		inv.Model,
	)

	require.NoError(t, err)
	require.True(t, modelCalled)
	require.Len(t, req.Messages, 2)
	require.Equal(t, rewrittenInstruction, req.Messages[1].Content)
	require.Len(t, req.Messages[1].ContentParts, 1)
	require.Equal(t, callbackPart, *req.Messages[1].ContentParts[0].Text)
	fork, ok := summaryfork.Request(inv)
	require.True(t, ok)
	require.Len(t, fork.Messages, 1)
	require.Equal(t, "real user question", fork.Messages[0].Content)

	summaryfork.AppendResponse(inv, response)
	fork, ok = summaryfork.Request(inv)
	require.True(t, ok)
	require.Len(t, fork.Messages, 2)
	require.Equal(t, "real user question", fork.Messages[0].Content)
	require.Equal(t, "final answer", fork.Messages[1].Content)
}

func TestAppendCallLimitFinalizationMessage_PreservesSystemContentParts(
	t *testing.T,
) {
	partText := "existing content part"
	req := &model.Request{
		Messages: []model.Message{
			{
				Role:    model.RoleSystem,
				Content: "existing content",
				ContentParts: []model.ContentPart{{
					Type: model.ContentTypeText,
					Text: &partText,
				}},
			},
			model.NewUserMessage("question"),
		},
	}

	appendCallLimitFinalizationMessage(req, "finalize now")

	require.Len(t, req.Messages, 3)
	require.Equal(t, model.RoleSystem, req.Messages[0].Role)
	require.Equal(t, "existing content", req.Messages[0].Content)
	require.Len(t, req.Messages[0].ContentParts, 1)
	require.Equal(t, partText, *req.Messages[0].ContentParts[0].Text)
	require.Equal(t, model.RoleUser, req.Messages[2].Role)
	require.Equal(t, "finalize now", req.Messages[2].Content)
}

func TestRequestWithoutCallLimitFinalizationMessage_KeepsMatchingUserMessage(
	t *testing.T,
) {
	instruction := "finalize now"
	req := &model.Request{Messages: []model.Message{
		model.NewUserMessage(instruction),
	}}
	marker := appendCallLimitFinalizationMessage(req, instruction)
	require.Len(t, req.Messages, 2)

	filtered := requestWithoutCallLimitFinalizationMessage(req, marker)
	require.Len(t, filtered.Messages, 1)
	require.Equal(t, instruction, filtered.Messages[0].Content)
	require.Len(t, req.Messages, 2)

	// If a callback removes the transient message, filtering must not remove
	// the pre-existing user message with identical content.
	req.Messages = req.Messages[:1]
	filtered = requestWithoutCallLimitFinalizationMessage(req, marker)
	require.Same(t, req, filtered)
	require.Len(t, filtered.Messages, 1)
}

func TestRunOneStep_LLMCallLimitFinalizationEndsInvocation(t *testing.T) {
	modelStub := &mockModel{
		responses: []*model.Response{{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewAssistantMessage("final"),
			}},
		}},
	}
	f := newRunFlow(nil)
	inv := runInvocationWithUserMessage(modelStub)
	inv.MaxLLMCalls = 1
	instruction := ""
	calllimit.Configure(inv, &instruction, nil)

	lastEvent, err := f.runOneStep(
		context.Background(),
		inv,
		make(chan *event.Event, 8),
	)

	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.True(t, inv.EndInvocation)
	require.False(t, calllimit.Active(inv))
	req := modelStub.LastRequest()
	require.NotNil(t, req)
	require.Len(t, req.Messages, 2)
	require.Equal(t, model.RoleUser, req.Messages[0].Role)
	require.Equal(t, "test", req.Messages[0].Content)
	require.Equal(t, model.RoleUser, req.Messages[len(req.Messages)-1].Role)
	require.Equal(t, calllimit.DefaultInstruction, req.Messages[len(req.Messages)-1].Content)
}

func TestFlow_CallLLM_LLMFinalizationPrecedesPendingToolFinalization(t *testing.T) {
	f := New(nil, nil, Options{})
	modelStub := &mockModel{
		responses: []*model.Response{{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewAssistantMessage("final"),
			}},
		}},
	}
	inv := agent.NewInvocation(agent.WithInvocationModel(modelStub))
	inv.MaxLLMCalls = 1
	llmInstruction := "finish for the LLM limit"
	toolInstruction := "finish for the tool limit"
	calllimit.Configure(inv, &llmInstruction, &toolInstruction)
	require.True(t, calllimit.RecordToolIteration(inv, 1))
	calllimit.ScheduleToolFinalization(inv)
	req := testLLMRequest()

	_, _, _, err := f.callLLM(
		context.Background(),
		inv,
		req,
		inv.Model,
	)

	require.NoError(t, err)
	require.Len(t, req.Messages, 2)
	require.Equal(t, model.RoleUser, req.Messages[1].Role)
	require.Equal(t, llmInstruction, req.Messages[1].Content)
	require.NotEqual(t, toolInstruction, req.Messages[1].Content)
}

func TestFlow_CallLLM_ToolFinalizationDoesNotExceedLLMBudget(t *testing.T) {
	f := New(nil, nil, Options{})
	modelStub := &mockModel{
		responses: []*model.Response{{Done: true}},
	}
	inv := agent.NewInvocation(agent.WithInvocationModel(modelStub))
	inv.MaxLLMCalls = 1
	toolInstruction := "finish for the tool limit"
	calllimit.Configure(inv, nil, &toolInstruction)

	_, _, _, err := f.callLLM(
		context.Background(),
		inv,
		testLLMRequest(),
		inv.Model,
	)
	require.NoError(t, err)
	require.True(t, calllimit.RecordToolIteration(inv, 1))
	calllimit.ScheduleToolFinalization(inv)

	_, _, _, err = f.callLLM(
		context.Background(),
		inv,
		testLLMRequest(),
		inv.Model,
	)
	require.ErrorContains(t, err, "max LLM calls (1) exceeded")
	require.False(t, calllimit.Active(inv))
}

func TestProcessStreamingResponses_ContextCancelledAfterPostprocess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := New(nil, []flow.ResponseProcessor{&cancelResponseProcessor{cancel: cancel}}, Options{})

	inv := agent.NewInvocation()
	req := &model.Request{}
	responseSeq := func(yield func(*model.Response) bool) {
		yield(&model.Response{ID: "resp", Done: true})
	}

	eventChan := make(chan *event.Event, 10)
	tracer := oteltrace.NewNoopTracerProvider().Tracer("t")
	_, span := tracer.Start(ctx, "s")
	defer span.End()

	_, err := f.processStreamingResponses(ctx, inv, nil, req, responseSeq, eventChan, span, true)
	require.ErrorIs(t, err, context.Canceled)
}

// noResponseModel returns a closed channel without emitting any responses.
type noResponseModel struct{}

func (m *noResponseModel) Info() model.Info { return model.Info{Name: "noresp"} }
func (m *noResponseModel) GenerateContent(ctx context.Context, req *model.Request) (<-chan *model.Response, error) {
	ch := make(chan *model.Response)
	close(ch)
	return ch, nil
}

func TestRun_NoPanicWhenModelReturnsNoResponses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	f := newRunFlow(nil)
	inv := runInvocationWithUserMessage(&noResponseModel{})
	ch, err := f.Run(ctx, inv)
	require.NoError(t, err)
	var errorEvent *event.Event
	var count int
	for evt := range ch {
		if evt.RequiresCompletion {
			key := agent.AppendEventNoticeKeyPrefix + evt.ID
			inv.NotifyCompletion(ctx, key)
		}
		count++
		if evt != nil && evt.Error != nil {
			errorEvent = evt
		}
	}
	require.Equal(t, 1, count)
	require.Nil(t, errorEvent)
}

func TestRun_NilIterModelEmitsErrorEvent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	f := newRunFlow(nil)
	inv := runInvocationWithUserMessage(&mockIterModel{})

	ch, err := f.Run(ctx, inv)
	require.NoError(t, err)

	var errorEvent *event.Event
	var count int
	for evt := range ch {
		if evt.RequiresCompletion {
			key := agent.AppendEventNoticeKeyPrefix + evt.ID
			inv.NotifyCompletion(ctx, key)
		}
		count++
		if evt != nil && evt.Error != nil {
			errorEvent = evt
		}
	}
	require.Equal(t, 2, count)
	require.NotNil(t, errorEvent)
	require.Equal(t, model.ErrorTypeFlowError, errorEvent.Error.Type)
	require.Contains(t, errorEvent.Error.Message, errMsgNoModelResponse)
}

func resourceMetricsContainAttribute(rm metricdata.ResourceMetrics, key, value string) bool {
	for _, scopeMetric := range rm.ScopeMetrics {
		for _, metric := range scopeMetric.Metrics {
			switch data := metric.Data.(type) {
			case metricdata.Sum[int64]:
				for _, point := range data.DataPoints {
					if attributeSetContains(point.Attributes, key, value) {
						return true
					}
				}
			case metricdata.Sum[float64]:
				for _, point := range data.DataPoints {
					if attributeSetContains(point.Attributes, key, value) {
						return true
					}
				}
			case metricdata.Histogram[int64]:
				for _, point := range data.DataPoints {
					if attributeSetContains(point.Attributes, key, value) {
						return true
					}
				}
			case metricdata.Histogram[float64]:
				for _, point := range data.DataPoints {
					if attributeSetContains(point.Attributes, key, value) {
						return true
					}
				}
			}
		}
	}
	return false
}

func attributeSetContains(set attribute.Set, key, value string) bool {
	for _, kv := range set.ToSlice() {
		if string(kv.Key) == key && kv.Value.AsString() == value {
			return true
		}
	}
	return false
}

// TestRunAfterModelCallbacks_ErrorPassing tests that modelErr is correctly passed to callbacks
// when response.Error is not nil.
func TestRunAfterModelCallbacks_ErrorPassing(t *testing.T) {
	tests := []struct {
		name       string
		response   *model.Response
		wantErr    bool
		wantErrMsg string
	}{
		{
			name: "response with error",
			response: &model.Response{
				Error: &model.ResponseError{
					Type:    model.ErrorTypeAPIError,
					Message: "rate limit exceeded",
				},
			},
			wantErr:    true,
			wantErrMsg: "api_error: rate limit exceeded",
		},
		{
			name: "response without error",
			response: &model.Response{
				Choices: []model.Choice{{Index: 0, Message: model.NewAssistantMessage("ok")}},
			},
			wantErr:    false,
			wantErrMsg: "",
		},
		{
			name:       "nil response",
			response:   nil,
			wantErr:    false,
			wantErrMsg: "",
		},
		{
			name: "response with nil error field",
			response: &model.Response{
				Error: nil,
			},
			wantErr:    false,
			wantErrMsg: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var receivedErr error
			callbacks := model.NewCallbacks().RegisterAfterModel(
				func(ctx context.Context, req *model.Request, rsp *model.Response, modelErr error) (*model.Response, error) {
					receivedErr = modelErr
					return nil, nil
				},
			)

			flow := &Flow{
				modelCallbacks: callbacks,
			}

			_, _, err := flow.runAfterModelCallbacks(
				context.Background(),
				nil,
				&model.Request{},
				tt.response,
			)
			require.NoError(t, err)

			if tt.wantErr {
				require.NotNil(t, receivedErr, "expected callback to receive error, but got nil")
				require.Equal(t, tt.wantErrMsg, receivedErr.Error(), "error message mismatch")
			} else {
				require.Nil(t, receivedErr, "expected callback to receive nil error, but got: %v", receivedErr)
			}
		})
	}
}

// blockingModel emits one response then waits for ctx cancellation.
type blockingModel struct{}

func (m *blockingModel) Info() model.Info {
	return model.Info{Name: "blocking"}
}

func (m *blockingModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	ch := make(chan *model.Response, 1)
	ch <- &model.Response{
		Choices: []model.Choice{
			{
				Message: model.NewAssistantMessage("hi"),
			},
		},
	}
	go func() {
		defer close(ch)
		<-ctx.Done()
	}()
	return ch, nil
}

func TestFlow_Run_ContextCanceledIsGraceful(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	f := New(nil, nil, Options{})
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationModel(&blockingModel{}),
	)

	ch, err := f.Run(ctx, inv)
	require.NoError(t, err)

	var sawLLMEvent bool
	for evt := range ch {
		if evt.RequiresCompletion {
			key := agent.AppendEventNoticeKeyPrefix + evt.ID
			_ = inv.NotifyCompletion(ctx, key)
		}
		if evt.Response != nil {
			sawLLMEvent = true
			cancel()
		}
	}
	require.True(t, sawLLMEvent)
}

type hookPlugin struct {
	name string
	reg  func(r *plugin.Registry)
}

func (p *hookPlugin) Name() string { return p.name }

func (p *hookPlugin) Register(r *plugin.Registry) {
	if p.reg != nil {
		p.reg(r)
	}
}

type captureModel struct {
	called bool
}

func (m *captureModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	m.called = true
	ch := make(chan *model.Response, 1)
	ch <- &model.Response{Done: true}
	close(ch)
	return ch, nil
}

func (m *captureModel) Info() model.Info { return model.Info{Name: "m"} }

func TestFlow_CallLLM_PluginBeforeModelCanShortCircuit(t *testing.T) {
	plugCalled := false
	localCalled := false

	p := &hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.BeforeModel(func(
				ctx context.Context,
				args *model.BeforeModelArgs,
			) (*model.BeforeModelResult, error) {
				plugCalled = true
				return &model.BeforeModelResult{
					CustomResponse: &model.Response{Done: true},
				}, nil
			})
		},
	}
	pm := plugin.MustNewManager(p)

	local := model.NewCallbacks().RegisterBeforeModel(
		func(ctx context.Context, req *model.Request) (*model.Response, error) {
			localCalled = true
			return nil, nil
		},
	)

	flow := &Flow{modelCallbacks: local}
	m := &captureModel{}
	inv := &agent.Invocation{
		AgentName: "a",
		Model:     m,
		Plugins:   pm,
	}

	_, ch, modelCalled, err := flow.callLLM(context.Background(), inv, testLLMRequest(), inv.Model)
	require.NoError(t, err)
	require.False(t, modelCalled)
	ch(func(_ *model.Response) bool { return true })
	require.True(t, plugCalled)
	require.False(t, localCalled)
	require.False(t, m.called)
}

type testCtxKey struct{}

func TestFlow_CallLLM_PluginBeforeModelError(t *testing.T) {
	plugCalled := false
	localCalled := false

	p := &hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.BeforeModel(func(
				ctx context.Context,
				args *model.BeforeModelArgs,
			) (*model.BeforeModelResult, error) {
				plugCalled = true
				return nil, fmt.Errorf("boom")
			})
		},
	}
	pm := plugin.MustNewManager(p)

	local := model.NewCallbacks().RegisterBeforeModel(
		func(ctx context.Context, req *model.Request) (*model.Response, error) {
			localCalled = true
			return nil, nil
		},
	)

	flow := &Flow{modelCallbacks: local}
	m := &captureModel{}
	inv := &agent.Invocation{
		AgentName: "a",
		Model:     m,
		Plugins:   pm,
	}

	_, ch, modelCalled, err := flow.callLLM(context.Background(), inv, testLLMRequest(), inv.Model)
	require.Error(t, err)
	require.Nil(t, ch)
	require.False(t, modelCalled)
	require.True(t, plugCalled)
	require.False(t, localCalled)
	require.False(t, m.called)
}

func TestFlow_CallLLM_PluginBeforeModelContextPropagates(t *testing.T) {
	plugCalled := false
	localSaw := ""

	p := &hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.BeforeModel(func(
				ctx context.Context,
				args *model.BeforeModelArgs,
			) (*model.BeforeModelResult, error) {
				plugCalled = true
				return &model.BeforeModelResult{
					Context: context.WithValue(ctx, testCtxKey{}, "v"),
				}, nil
			})
		},
	}
	pm := plugin.MustNewManager(p)

	local := model.NewCallbacks().RegisterBeforeModel(
		func(ctx context.Context, req *model.Request) (*model.Response, error) {
			if v, ok := ctx.Value(testCtxKey{}).(string); ok {
				localSaw = v
			}
			return &model.Response{Done: true}, nil
		},
	)

	flow := &Flow{modelCallbacks: local}
	m := &captureModel{}
	inv := &agent.Invocation{
		AgentName: "a",
		Model:     m,
		Plugins:   pm,
	}

	_, ch, modelCalled, err := flow.callLLM(context.Background(), inv, testLLMRequest(), inv.Model)
	require.NoError(t, err)
	require.False(t, modelCalled)
	ch(func(_ *model.Response) bool { return true })
	require.True(t, plugCalled)
	require.Equal(t, "v", localSaw)

}

func TestFlow_AfterModelPluginOverridesLocal(t *testing.T) {
	localCalled := false
	custom := &model.Response{Done: true}

	p := &hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.AfterModel(func(
				ctx context.Context,
				args *model.AfterModelArgs,
			) (*model.AfterModelResult, error) {
				return &model.AfterModelResult{
					CustomResponse: custom,
				}, nil
			})
		},
	}
	pm := plugin.MustNewManager(p)

	local := model.NewCallbacks().RegisterAfterModel(
		func(
			ctx context.Context,
			req *model.Request,
			rsp *model.Response,
			modelErr error,
		) (*model.Response, error) {
			localCalled = true
			return nil, nil
		},
	)

	flow := &Flow{modelCallbacks: local}
	inv := &agent.Invocation{Plugins: pm}

	_, got, err := flow.runAfterModelCallbacks(
		context.Background(),
		inv,
		&model.Request{},
		&model.Response{Done: true},
	)
	require.NoError(t, err)
	require.Equal(t, custom, got)
	require.False(t, localCalled)
}

func TestFlow_AfterModelPluginError(t *testing.T) {
	p := &hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.AfterModel(func(
				ctx context.Context,
				args *model.AfterModelArgs,
			) (*model.AfterModelResult, error) {
				return nil, fmt.Errorf("boom")
			})
		},
	}
	pm := plugin.MustNewManager(p)

	flow := &Flow{modelCallbacks: nil}
	inv := &agent.Invocation{Plugins: pm}

	_, _, err := flow.runAfterModelCallbacks(
		context.Background(),
		inv,
		&model.Request{},
		&model.Response{Done: true},
	)
	require.Error(t, err)
}

func TestFlow_AfterModelPluginContextPropagatesToLocal(t *testing.T) {
	localSaw := ""
	p := &hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.AfterModel(func(
				ctx context.Context,
				args *model.AfterModelArgs,
			) (*model.AfterModelResult, error) {
				return &model.AfterModelResult{
					Context: context.WithValue(ctx, testCtxKey{}, "v"),
				}, nil
			})
		},
	}
	pm := plugin.MustNewManager(p)

	local := model.NewCallbacks().RegisterAfterModel(
		func(
			ctx context.Context,
			req *model.Request,
			rsp *model.Response,
			modelErr error,
		) (*model.Response, error) {
			if v, ok := ctx.Value(testCtxKey{}).(string); ok {
				localSaw = v
			}
			return nil, nil
		},
	)

	flow := &Flow{modelCallbacks: local}
	inv := &agent.Invocation{Plugins: pm}

	_, _, err := flow.runAfterModelCallbacks(
		context.Background(),
		inv,
		&model.Request{},
		&model.Response{Done: true},
	)
	require.NoError(t, err)
	require.Equal(t, "v", localSaw)
}

func TestFlow_AfterModelPluginSeesResponseError(t *testing.T) {
	sawErr := ""
	p := &hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.AfterModel(func(
				ctx context.Context,
				args *model.AfterModelArgs,
			) (*model.AfterModelResult, error) {
				if args != nil && args.Error != nil {
					sawErr = args.Error.Error()
				}
				return nil, nil
			})
		},
	}
	pm := plugin.MustNewManager(p)

	flow := &Flow{modelCallbacks: nil}
	inv := &agent.Invocation{Plugins: pm}
	rsp := &model.Response{
		Done: true,
		Error: &model.ResponseError{
			Type:    "test",
			Message: "boom",
		},
	}

	_, _, err := flow.runAfterModelCallbacks(
		context.Background(),
		inv,
		&model.Request{},
		rsp,
	)
	require.NoError(t, err)
	require.Contains(t, sawErr, "test")
	require.Contains(t, sawErr, "boom")
}

func TestFlow_callLLM_NoModel(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation()
	req := testLLMRequest()

	_, ch, modelCalled, err := f.callLLM(context.Background(), inv, req, inv.Model)
	require.Error(t, err)
	require.Nil(t, ch)
	require.False(t, modelCalled)
}

func TestFlow_callLLM_EmptyMessages(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation(
		agent.WithInvocationModel(&mockModel{}),
	)

	_, ch, modelCalled, err := f.callLLM(context.Background(), inv, &model.Request{}, inv.Model)
	require.Error(t, err)
	require.EqualError(t, err, errMsgNoLLMMessages)
	require.Nil(t, ch)
	require.False(t, modelCalled)
}

func TestFlow_generateContentSeq_EmptyMessages(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation(
		agent.WithInvocationModel(&mockModel{}),
	)

	seq, err := f.generateContentSeq(context.Background(), inv, &model.Request{}, inv.Model)
	require.Error(t, err)
	require.EqualError(t, err, errMsgNoLLMMessages)
	require.Nil(t, seq)
}

func TestFlow_callLLM_ModelError(t *testing.T) {
	f := New(nil, nil, Options{})
	inv := agent.NewInvocation(
		agent.WithInvocationModel(&mockModel{ShouldError: true}),
	)
	req := testLLMRequest()

	_, ch, modelCalled, err := f.callLLM(context.Background(), inv, req, inv.Model)
	require.Error(t, err)
	require.Nil(t, ch)
	require.True(t, modelCalled)
}

func TestFlow_RunOneStep_ModelSelectorSelectsBeforePreprocess(t *testing.T) {
	baseModel := &namedFlowModel{name: "base"}
	selectedModel := &namedFlowModel{name: "selected"}
	processor := &captureInvocationModelNameProcessor{}
	f := New(
		[]flow.RequestProcessor{
			&seedMessagesRequestProcessor{
				messages: []model.Message{model.NewUserMessage("test")},
			},
			processor,
		},
		nil,
		Options{
			BaseModelResolver: func(inv *agent.Invocation) ModelBaseResolution {
				return ModelBaseResolution{
					Model:              baseModel,
					AllowAgentSelector: true,
				}
			},
			ModelSelector: func(ctx context.Context, inv *agent.Invocation) (model.Model, error) {
				require.Equal(t, "base", inv.Model.Info().Name)
				return selectedModel, nil
			},
		},
	)
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&minimalAgent{}),
		agent.WithInvocationID("selector-inv"),
	)
	eventChan := make(chan *event.Event, 10)
	_, err := f.runOneStep(context.Background(), inv, eventChan)
	require.NoError(t, err)
	require.Equal(t, "selected", processor.modelName)
	require.False(t, baseModel.Called())
	require.True(t, selectedModel.Called())
	require.Nil(t, inv.Model)
}

func TestFlow_SelectModelForStep_RunLevelNilSuppressesAgentSelector(t *testing.T) {
	baseModel := &namedFlowModel{name: "base"}
	agentSelectorCalled := false
	f := New(
		nil,
		nil,
		Options{
			BaseModelResolver: func(inv *agent.Invocation) ModelBaseResolution {
				return ModelBaseResolution{
					Model:              baseModel,
					AllowAgentSelector: true,
				}
			},
			ModelSelector: func(ctx context.Context, inv *agent.Invocation) (model.Model, error) {
				agentSelectorCalled = true
				return &namedFlowModel{name: "agent"}, nil
			},
		},
	)
	inv := agent.NewInvocation(
		agent.WithInvocationRunOptions(agent.NewRunOptions(
			agent.WithModelSelector(func(ctx context.Context, inv *agent.Invocation) (model.Model, error) {
				inv.Model = &namedFlowModel{name: "ignored"}
				return nil, nil
			}),
		)),
	)
	got, err := f.selectModelForStep(context.Background(), inv)
	require.NoError(t, err)
	require.Same(t, baseModel, got)
	require.Nil(t, inv.Model)
	require.False(t, agentSelectorCalled)
}

func TestFlow_SelectModelForStep_NoSelectorUsesBaseModelResolver(t *testing.T) {
	currentModel := &namedFlowModel{name: "current"}
	resolvedModel := &namedFlowModel{name: "resolved"}
	resolverCalled := false
	f := New(
		nil,
		nil,
		Options{
			BaseModelResolver: func(inv *agent.Invocation) ModelBaseResolution {
				resolverCalled = true
				return ModelBaseResolution{
					Model:              resolvedModel,
					AllowAgentSelector: true,
				}
			},
		},
	)
	inv := agent.NewInvocation(agent.WithInvocationModel(currentModel))
	got, err := f.selectModelForStep(context.Background(), inv)
	require.NoError(t, err)
	require.Same(t, resolvedModel, got)
	require.Same(t, currentModel, inv.Model)
	require.True(t, resolverCalled)
}

func TestFlow_CallLLM_BeforeModelCannotReplaceCallModel(t *testing.T) {
	selectedModel := &namedFlowModel{name: "selected"}
	hijackModel := &namedFlowModel{name: "hijack"}
	callbacks := model.NewCallbacks().RegisterBeforeModel(
		func(ctx context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
			inv, ok := agent.InvocationFromContext(ctx)
			require.True(t, ok)
			inv.Model = hijackModel
			return nil, nil
		},
	)
	f := New(nil, nil, Options{ModelCallbacks: callbacks})
	inv := agent.NewInvocation(agent.WithInvocationModel(selectedModel))
	_, seq, _, err := f.callLLM(context.Background(), inv, testLLMRequest(), selectedModel)
	require.NoError(t, err)
	seq(func(response *model.Response) bool { return true })
	require.True(t, selectedModel.Called())
	require.False(t, hijackModel.Called())
	require.Equal(t, hijackModel, inv.Model)
}

func TestFlow_Postprocess_WithProcessor(t *testing.T) {
	respProcessor := &mockResponseProcessor{}
	f := New(nil, []flow.ResponseProcessor{respProcessor}, Options{})

	ctx := context.Background()
	inv := agent.NewInvocation()
	req := &model.Request{}
	resp := &model.Response{
		Choices: []model.Choice{
			{
				Message: model.NewAssistantMessage("ok"),
			},
		},
	}
	eventCh := make(chan *event.Event, 2)

	f.postprocess(ctx, inv, req, resp, eventCh)

	var count int
	for {
		select {
		case <-eventCh:
			count++
		default:
			goto done
		}
	}

done:
	require.Equal(t, 1, count)
}

// Test that when RunOptions.Resume is enabled and the latest session event
// is an assistant tool_call response, the flow executes the pending tool
// before issuing a new LLM request.
func TestRun_WithResumeExecutesPendingToolCalls(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	// Record invocations of the test tool.
	var toolCalls []string
	testTool := function.NewFunctionTool(
		func(_ context.Context, req *struct {
			Value string `json:"value"`
		}) (*struct {
			Value string `json:"value"`
		}, error) {
			toolCalls = append(toolCalls, req.Value)
			return &struct {
				Value string `json:"value"`
			}{Value: "ok:" + req.Value}, nil
		},
		function.WithName("resume_tool"),
		function.WithDescription("resume test tool"),
	)

	// Session contains a single assistant tool_call response.
	sess := &session.Session{}
	resp := &model.Response{
		Done: true,
		Choices: []model.Choice{
			{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{
						{
							ID: "call-1",
							Function: model.FunctionDefinitionParam{
								Name:      "resume_tool",
								Arguments: []byte(`{"value":"resume"}`),
							},
						},
					},
				},
			},
		},
	}
	toolCallEvent := event.NewResponseEvent("inv-1", "agent-resume", resp)
	sess.Events = append(sess.Events, *toolCallEvent)

	// Agent with the test tool and a model that returns no responses.
	agentWithTool := &mockAgentWithTools{
		name:  "agent-resume",
		tools: []tool.Tool{testTool},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-1"),
		agent.WithInvocationAgent(agentWithTool),
		agent.WithInvocationSession(sess),
		agent.WithInvocationModel(&noResponseModel{}),
		agent.WithInvocationRunOptions(agent.RunOptions{
			Resume: true,
		}),
	)
	inv.Message = model.NewUserMessage("test")

	llmFlow := New(
		[]flow.RequestProcessor{&seedMessagesRequestProcessor{
			messages: []model.Message{model.NewUserMessage("test")},
		}},
		[]flow.ResponseProcessor{
			processor.NewFunctionCallResponseProcessor(false, nil),
		},
		Options{},
	)

	eventCh, err := llmFlow.Run(ctx, inv)
	require.NoError(t, err)

	var sawToolResult bool
	for evt := range eventCh {
		if evt.RequiresCompletion {
			key := agent.AppendEventNoticeKeyPrefix + evt.ID
			_ = inv.NotifyCompletion(ctx, key)
		}
		if evt.Response != nil && evt.Response.IsToolResultResponse() {
			sawToolResult = true
		}
		require.Nil(t, evt.Error)
	}

	require.True(t, sawToolResult, "expected tool result event when resuming")
	require.Len(t, toolCalls, 1)
	require.Equal(t, "resume", toolCalls[0])
}

type countingSessionService struct {
	session.Service
	mu         sync.Mutex
	calls      int
	filterKeys []string
}

func (c *countingSessionService) CreateSessionSummary(
	ctx context.Context,
	sess *session.Session,
	filterKey string,
	force bool,
) error {
	c.mu.Lock()
	c.calls++
	c.filterKeys = append(c.filterKeys, filterKey)
	c.mu.Unlock()
	return c.Service.CreateSessionSummary(ctx, sess, filterKey, force)
}

func (c *countingSessionService) snapshot() (int, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	keys := make([]string, len(c.filterKeys))
	copy(keys, c.filterKeys)
	return c.calls, keys
}

type twoStepToolCallModel struct {
	mu      sync.Mutex
	callNum int
}

func (m *twoStepToolCallModel) Info() model.Info {
	return model.Info{Name: "two-step"}
}

func (m *twoStepToolCallModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	m.mu.Lock()
	m.callNum++
	callNum := m.callNum
	m.mu.Unlock()

	response := &model.Response{Done: true}
	if callNum == 1 {
		response.Choices = []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID: "call-1",
					Function: model.FunctionDefinitionParam{
						Name:      "intra_run_tool",
						Arguments: []byte("{}"),
					},
				}},
			},
		}}
	} else {
		response.Choices = []model.Choice{{
			Message: model.NewAssistantMessage("done"),
		}}
	}

	ch := make(chan *model.Response, 1)
	ch <- response
	close(ch)
	return ch, nil
}

func (m *twoStepToolCallModel) Calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.callNum
}

func TestRun_SyncSummaryIntraRun_TriggersBetweenIterations(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	baseSvc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, baseSvc.Close())
	})

	sess, err := baseSvc.CreateSession(
		ctx,
		session.Key{AppName: "app", UserID: "user", SessionID: "sess"},
		nil,
	)
	require.NoError(t, err)

	countingSvc := &countingSessionService{Service: baseSvc}
	modelStub := &twoStepToolCallModel{}
	toolStub := function.NewFunctionTool(
		func(_ context.Context, req *struct{}) (*struct{}, error) {
			return &struct{}{}, nil
		},
		function.WithName("intra_run_tool"),
		function.WithDescription("intra run tool"),
	)
	agentWithTool := &mockAgentWithTools{
		name:  "agent-intra-run",
		tools: []tool.Tool{toolStub},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-intra-run"),
		agent.WithInvocationAgent(agentWithTool),
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(countingSvc),
		agent.WithInvocationModel(modelStub),
		agent.WithInvocationEventFilterKey("branch/agent-intra-run"),
	)
	inv.Message = model.NewUserMessage("test")

	llmFlow := New(
		[]flow.RequestProcessor{&seedMessagesRequestProcessor{
			messages: []model.Message{model.NewUserMessage("test")},
		}},
		[]flow.ResponseProcessor{
			processor.NewFunctionCallResponseProcessor(false, nil),
		},
		Options{SyncSummaryIntraRun: true},
	)

	eventCh, err := llmFlow.Run(ctx, inv)
	require.NoError(t, err)
	for evt := range eventCh {
		if evt.RequiresCompletion {
			key := agent.AppendEventNoticeKeyPrefix + evt.ID
			_ = inv.NotifyCompletion(ctx, key)
		}
	}

	calls, filterKeys := countingSvc.snapshot()
	require.Equal(t, 2, modelStub.Calls())
	require.Equal(t, 1, calls)
	require.Equal(t, []string{"branch/agent-intra-run"}, filterKeys)

	// Verify the state key is set so the runner can skip async enqueue.
	syncSummaryIntraRun, ok := agent.GetStateValue[bool](
		inv, agent.SyncSummaryIntraRunStateKey,
	)
	require.True(t, ok, "SyncSummaryIntraRunStateKey should be set")
	require.True(t, syncSummaryIntraRun)
}

// errSessionService wraps a real session.Service but forces
// CreateSessionSummary to return an error for testing the
// error-log branch in maybeIntraRunSummary.
type errSessionService struct {
	session.Service
}

func (e *errSessionService) CreateSessionSummary(
	_ context.Context,
	_ *session.Session,
	_ string,
	_ bool,
) error {
	return errors.New("forced summary error")
}

func TestMaybeSyncSummaryIntraRun_GuardClauses(t *testing.T) {
	f := &Flow{syncSummaryIntraRun: true}
	ctx := context.Background()

	// nil invocation — should not panic.
	f.maybeSyncSummaryIntraRun(ctx, nil)

	// Non-nil invocation with nil Session.
	inv := agent.NewInvocation()
	inv.Session = nil
	f.maybeSyncSummaryIntraRun(ctx, inv)

	// Non-nil invocation with session but nil SessionService.
	inv.Session = &session.Session{}
	inv.SessionService = nil
	f.maybeSyncSummaryIntraRun(ctx, inv)

	// syncSummaryIntraRun disabled — should skip even with full
	// invocation.
	fOff := &Flow{syncSummaryIntraRun: false}
	inv.SessionService = inmemory.NewSessionService()
	t.Cleanup(func() {
		_ = inv.SessionService.Close()
	})
	fOff.maybeSyncSummaryIntraRun(ctx, inv)
}

func TestMaybeSyncSummaryIntraRun_ErrorBranch(t *testing.T) {
	f := &Flow{syncSummaryIntraRun: true}
	ctx := context.Background()

	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{}),
		agent.WithInvocationSessionService(
			&errSessionService{},
		),
		agent.WithInvocationEventFilterKey("branch/err"),
	)

	// Should not panic; just logs the error internally.
	f.maybeSyncSummaryIntraRun(ctx, inv)
}

func TestMaybeSyncSummaryIntraRun_AttachesCacheSafeForkRequest(t *testing.T) {
	f := &Flow{syncSummaryIntraRun: true}
	svc := &contextCapturingSummaryService{}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{}),
		agent.WithInvocationSessionService(svc),
		agent.WithInvocationEventFilterKey("branch/fork"),
	)
	parent := &model.Request{
		Messages: []model.Message{
			model.NewSystemMessage("system"),
			model.NewUserMessage("question"),
		},
	}
	summaryfork.Attach(inv, parent)
	parent.Messages[1].Content = "mutated"

	f.maybeSyncSummaryIntraRun(context.Background(), inv)

	require.Equal(t, 1, svc.Calls())
	got := svc.ParentRequest()
	require.NotNil(t, got)
	require.Len(t, got.Messages, 2)
	require.Equal(t, "question", got.Messages[1].Content)
}

func TestMaybeSyncSummaryIntraRun_FallsBackWithoutForkRequest(t *testing.T) {
	f := &Flow{syncSummaryIntraRun: true}
	svc := &contextCapturingSummaryService{}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{}),
		agent.WithInvocationSessionService(svc),
		agent.WithInvocationEventFilterKey("branch/fallback"),
	)

	f.maybeSyncSummaryIntraRun(context.Background(), inv)

	require.Equal(t, 1, svc.Calls())
	require.Nil(t, svc.ParentRequest())
}

func TestRun_SyncSummaryIntraRun_NilInvocation(t *testing.T) {
	// When invocation is nil and syncSummaryIntraRun is true,
	// the SetState guard should prevent a nil-pointer panic.
	llmFlow := New(
		nil,
		nil,
		Options{SyncSummaryIntraRun: true},
	)
	eventCh, err := llmFlow.Run(
		context.Background(), nil,
	)
	require.NoError(t, err)

	// Drain events; the flow should exit quickly since there is
	// no model to call.
	for range eventCh {
	}
}

func TestWaitEventTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	timeout := WaitEventTimeout(ctx)
	require.InDelta(t, time.Second.Seconds(), timeout.Seconds(), 0.1)
}

func TestWaitEventTimeout_NoDeadline(t *testing.T) {
	ctx := context.Background()
	timeout := WaitEventTimeout(ctx)
	require.Equal(t, 5*time.Second, timeout)
}

func TestProcessStreamingResponses_CallbackClearsTotalTokens(t *testing.T) {
	f := New(nil, nil, Options{
		ModelCallbacks: model.NewCallbacks().RegisterAfterModel(
			func(ctx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
				if args.Response.IsPartial {
					return nil, nil
				}
				replacement := *args.Response
				replacement.Usage = &model.Usage{PromptTokens: 100, CompletionTokens: 11}
				return &model.AfterModelResult{CustomResponse: &replacement}, nil
			},
		),
	})
	invocation := agent.NewInvocation(agent.WithInvocationID("clear-total"))
	responseSeq := func(yield func(*model.Response) bool) {
		if !yield(&model.Response{
			IsPartial: true,
			Usage:     &model.Usage{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110},
		}) {
			return
		}
		yield(&model.Response{
			Done:    true,
			Choices: []model.Choice{{Message: model.NewAssistantMessage("done")}},
			Usage:   &model.Usage{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110},
		})
	}
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer provider.Shutdown(context.Background())
	ctx, span := provider.Tracer("test").Start(
		agent.NewInvocationContext(context.Background(), invocation), "chat",
	)
	lastEvent, err := f.processStreamingResponses(
		ctx, invocation, nil,
		&model.Request{GenerationConfig: model.GenerationConfig{Stream: true}},
		responseSeq, make(chan *event.Event, 10), span, true,
	)
	require.NoError(t, err)
	require.NotNil(t, lastEvent)
	require.Zero(t, lastEvent.Usage.TotalTokens)
	span.End()
	attrs := map[string]attribute.Value{}
	for _, kv := range recorder.Ended()[0].Attributes() {
		attrs[string(kv.Key)] = kv.Value
	}
	total, present := attrs[semconvtrace.KeyGenAIUsageTotalTokens]
	require.True(t, present)
	require.Zero(t, total.AsInt64())
	require.Equal(t, int64(100), attrs[semconvtrace.KeyGenAIUsageInputTokens].AsInt64())
	require.Equal(t, int64(11), attrs[semconvtrace.KeyGenAIUsageOutputTokens].AsInt64())
}
