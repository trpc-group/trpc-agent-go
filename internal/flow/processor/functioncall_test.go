//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	atrace "trpc.group/trpc-go/trpc-agent-go/agent/trace"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/graph"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow/calllimit"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/sessionroute"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	itool "trpc.group/trpc-go/trpc-agent-go/internal/tool"
	"trpc.group/trpc-go/trpc-agent-go/internal/toolcall"
	"trpc.group/trpc-go/trpc-agent-go/internal/tracecapture"
	"trpc.group/trpc-go/trpc-agent-go/knowledge"
	knowledgedoc "trpc.group/trpc-go/trpc-agent-go/knowledge/document"
	knowledgegraph "trpc.group/trpc-go/trpc-agent-go/knowledge/graph"
	knowledgetool "trpc.group/trpc-go/trpc-agent-go/knowledge/tool"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	skillstate "trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/telemetry/trace"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	agenttool "trpc.group/trpc-go/trpc-agent-go/tool/agent"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
	skilltool "trpc.group/trpc-go/trpc-agent-go/tool/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool/transfer"
)

// mockModel implements model.Model for testing
type mockModel struct {
	ShouldError bool
	responses   []*model.Response
	currentIdx  int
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

func useSpanRecorder(t *testing.T) *tracetest.SpanRecorder {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	originalProvider := trace.TracerProvider
	originalTracer := trace.Tracer
	trace.TracerProvider = provider
	trace.Tracer = provider.Tracer("function-call-disable-tracing-test")
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		trace.TracerProvider = originalProvider
		trace.Tracer = originalTracer
	})
	return recorder
}

// Minimal callable tool used by tests above
type mockCallableTool struct {
	declaration *tool.Declaration
	callFn      func(ctx context.Context, args []byte) (any, error)
}

func (m *mockCallableTool) Declaration() *tool.Declaration { return m.declaration }
func (m *mockCallableTool) Call(ctx context.Context, args []byte) (any, error) {
	return m.callFn(ctx, args)
}

func TestFunctionCallResponseProcessor_RecordsExecutionTraceToolsAndSkills(t *testing.T) {
	inv, ctx := newExecutionTraceProcessorInvocation(t)
	callbacks := tool.NewCallbacks()
	callbacks.RegisterBeforeTool(func(
		_ context.Context,
		args *tool.BeforeToolArgs,
	) (*tool.BeforeToolResult, error) {
		if args.ToolName != "lookup" {
			return nil, nil
		}
		return &tool.BeforeToolResult{
			ModifiedArguments: []byte(`{"city":"Berlin"}`),
		}, nil
	})
	tools := map[string]tool.Tool{
		"lookup": &mockCallableTool{
			declaration: &tool.Declaration{Name: "lookup"},
			callFn: func(_ context.Context, args []byte) (any, error) {
				assert.JSONEq(t, `{"city":"Berlin"}`, string(args))
				return map[string]any{"temperature": 18}, nil
			},
		},
		"skill_load": &mockCallableTool{
			declaration: &tool.Declaration{Name: "skill_load"},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return "loaded: research", nil
			},
		},
	}
	rsp := &model.Response{Choices: []model.Choice{{Message: model.Message{ToolCalls: []model.ToolCall{
		{ID: "call-lookup", Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte(`{"city":"Paris"}`)}},
		{ID: "call-skill", Function: model.FunctionDefinitionParam{Name: "skill_load", Arguments: []byte(`{"skill":"research"}`)}},
	}}}}}
	ch := make(chan *event.Event, 1)
	NewFunctionCallResponseProcessor(false, callbacks).ProcessResponse(ctx, inv, &model.Request{Tools: tools}, rsp, ch)
	executionTrace := agent.BuildExecutionTrace(inv, atrace.TraceStatusCompleted)
	require.NotNil(t, executionTrace)
	require.Len(t, executionTrace.Steps, 1)
	step := executionTrace.Steps[0]
	require.Len(t, step.Tools, 2)
	require.Equal(t, atrace.Tool{
		ID:        "call-lookup",
		Name:      "lookup",
		Arguments: map[string]any{"city": "Berlin"},
		Result:    map[string]any{"temperature": float64(18)},
	}, step.Tools[0])
	require.Equal(t, atrace.Tool{
		ID:        "call-skill",
		Name:      "skill_load",
		Arguments: map[string]any{"skill": "research"},
		Result:    "loaded: research",
	}, step.Tools[1])
	require.Equal(t, []atrace.Skill{{Name: "research"}}, step.Skills)
}

func TestFunctionCallResponseProcessor_RecordsExecutionTraceToolErrors(t *testing.T) {
	inv, ctx := newExecutionTraceProcessorInvocation(t)
	tools := map[string]tool.Tool{
		"unstable": &mockCallableTool{
			declaration: &tool.Declaration{Name: "unstable"},
			callFn: func(context.Context, []byte) (any, error) {
				return nil, errors.New("boom")
			},
		},
	}
	rsp := &model.Response{Choices: []model.Choice{{Message: model.Message{ToolCalls: []model.ToolCall{
		{ID: "call-error", Function: model.FunctionDefinitionParam{Name: "unstable", Arguments: []byte(`{"attempt":1}`)}},
	}}}}}
	ch := make(chan *event.Event, 1)
	NewFunctionCallResponseProcessor(false, nil).ProcessResponse(ctx, inv, &model.Request{Tools: tools}, rsp, ch)
	executionTrace := agent.BuildExecutionTrace(inv, atrace.TraceStatusCompleted)
	require.NotNil(t, executionTrace)
	require.Len(t, executionTrace.Steps, 1)
	require.Len(t, executionTrace.Steps[0].Tools, 1)
	recordedTool := executionTrace.Steps[0].Tools[0]
	require.Equal(t, "call-error", recordedTool.ID)
	require.Equal(t, "unstable", recordedTool.Name)
	require.Equal(t, map[string]any{"attempt": float64(1)}, recordedTool.Arguments)
	require.Nil(t, recordedTool.Result)
	require.Contains(t, recordedTool.Error, "boom")
	require.Empty(t, executionTrace.Steps[0].Skills)
}

func TestFunctionCallResponseProcessor_RecordsParallelPerCallTraceToolsInCallOrder(t *testing.T) {
	inv, ctx := newExecutionTraceProcessorInvocation(t)
	inv.RunOptions.ToolResultEventPerCallEnabled = true
	fastDone := make(chan struct{})
	tools := map[string]tool.Tool{
		"slow": &mockCallableTool{
			declaration: &tool.Declaration{Name: "slow"},
			callFn: func(ctx context.Context, _ []byte) (any, error) {
				select {
				case <-fastDone:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return "slow result", nil
			},
		},
		"fast": &mockCallableTool{
			declaration: &tool.Declaration{Name: "fast"},
			callFn: func(context.Context, []byte) (any, error) {
				close(fastDone)
				return "fast result", nil
			},
		},
	}
	rsp := &model.Response{Choices: []model.Choice{{Message: model.Message{ToolCalls: []model.ToolCall{
		{ID: "call-slow", Function: model.FunctionDefinitionParam{Name: "slow", Arguments: []byte(`{"index":0}`)}},
		{ID: "call-fast", Function: model.FunctionDefinitionParam{Name: "fast", Arguments: []byte(`{"index":1}`)}},
	}}}}}
	ch := make(chan *event.Event, 2)
	NewFunctionCallResponseProcessor(true, nil).ProcessResponse(ctx, inv, &model.Request{Tools: tools}, rsp, ch)
	executionTrace := agent.BuildExecutionTrace(inv, atrace.TraceStatusCompleted)
	require.NotNil(t, executionTrace)
	require.Len(t, executionTrace.Steps, 1)
	require.Len(t, executionTrace.Steps[0].Tools, 2)
	require.Equal(t, "slow", executionTrace.Steps[0].Tools[0].Name)
	require.Equal(t, "fast", executionTrace.Steps[0].Tools[1].Name)
	require.Equal(t, "slow result", executionTrace.Steps[0].Tools[0].Result)
	require.Equal(t, "fast result", executionTrace.Steps[0].Tools[1].Result)
}

func TestFunctionCallResponseProcessor_RecordsParallelTerminalToolErrors(t *testing.T) {
	inv, ctx := newExecutionTraceProcessorInvocation(t)
	tools := map[string]tool.Tool{
		"stop": &mockCallableTool{
			declaration: &tool.Declaration{Name: "stop"},
			callFn: func(context.Context, []byte) (any, error) {
				return nil, agent.NewStopError("stop now")
			},
		},
		"ok": &mockCallableTool{
			declaration: &tool.Declaration{Name: "ok"},
			callFn: func(context.Context, []byte) (any, error) {
				return "ok", nil
			},
		},
	}
	rsp := &model.Response{Choices: []model.Choice{{Message: model.Message{ToolCalls: []model.ToolCall{
		{ID: "call-stop", Function: model.FunctionDefinitionParam{Name: "stop", Arguments: []byte(`{"index":0}`)}},
		{ID: "call-ok", Function: model.FunctionDefinitionParam{Name: "ok", Arguments: []byte(`{"index":1}`)}},
	}}}}}
	_, err := NewFunctionCallResponseProcessor(true, nil).handleFunctionCalls(
		ctx,
		inv,
		rsp,
		tools,
		nil,
	)
	require.Error(t, err)
	executionTrace := agent.BuildExecutionTrace(inv, atrace.TraceStatusFailed)
	require.NotNil(t, executionTrace)
	require.Len(t, executionTrace.Steps, 1)
	var stopTool atrace.Tool
	for _, recordedTool := range executionTrace.Steps[0].Tools {
		if recordedTool.ID == "call-stop" {
			stopTool = recordedTool
			break
		}
	}
	require.Equal(t, "stop", stopTool.Name)
	require.Equal(t, map[string]any{"index": float64(0)}, stopTool.Arguments)
	require.Contains(t, stopTool.Error, "stop now")
	require.Nil(t, stopTool.Result)
}

func TestFunctionCallResponseProcessor_RecordsSequentialTerminalToolErrors(t *testing.T) {
	inv, ctx := newExecutionTraceProcessorInvocation(t)
	tools := map[string]tool.Tool{
		"stop": &mockCallableTool{
			declaration: &tool.Declaration{Name: "stop"},
			callFn: func(context.Context, []byte) (any, error) {
				return nil, agent.NewStopError("stop now")
			},
		},
	}
	rsp := &model.Response{Choices: []model.Choice{{Message: model.Message{ToolCalls: []model.ToolCall{
		{ID: "call-stop", Function: model.FunctionDefinitionParam{Name: "stop", Arguments: []byte(`{"index":0}`)}},
	}}}}}
	_, err := NewFunctionCallResponseProcessor(false, nil).handleFunctionCalls(
		ctx,
		inv,
		rsp,
		tools,
		nil,
	)
	require.Error(t, err)
	_, ok := agent.AsStopError(err)
	require.True(t, ok)
	executionTrace := agent.BuildExecutionTrace(inv, atrace.TraceStatusFailed)
	require.NotNil(t, executionTrace)
	require.Len(t, executionTrace.Steps, 1)
	require.Len(t, executionTrace.Steps[0].Tools, 1)
	recordedTool := executionTrace.Steps[0].Tools[0]
	require.Equal(t, "call-stop", recordedTool.ID)
	require.Equal(t, "stop", recordedTool.Name)
	require.Equal(t, map[string]any{"index": float64(0)}, recordedTool.Arguments)
	require.Contains(t, recordedTool.Error, "stop now")
	require.Nil(t, recordedTool.Result)
}

func TestFunctionCallResponseProcessor_RecordsSequentialPerCallTerminalToolErrors(t *testing.T) {
	inv, ctx := newExecutionTraceProcessorInvocation(t)
	inv.RunOptions.ToolResultEventPerCallEnabled = true
	tools := map[string]tool.Tool{
		"stop": &mockCallableTool{
			declaration: &tool.Declaration{Name: "stop"},
			callFn: func(context.Context, []byte) (any, error) {
				return nil, agent.NewStopError("stop now")
			},
		},
	}
	rsp := &model.Response{Choices: []model.Choice{{Message: model.Message{ToolCalls: []model.ToolCall{
		{ID: "call-stop", Function: model.FunctionDefinitionParam{Name: "stop", Arguments: []byte(`{"index":0}`)}},
	}}}}}
	_, err := NewFunctionCallResponseProcessor(false, nil).handleFunctionCallsAndSendEventWithRequest(
		ctx,
		inv,
		&model.Request{Tools: tools},
		rsp,
		make(chan *event.Event, 1),
	)
	require.Error(t, err)
	_, ok := agent.AsStopError(err)
	require.True(t, ok)
	executionTrace := agent.BuildExecutionTrace(inv, atrace.TraceStatusFailed)
	require.NotNil(t, executionTrace)
	require.Len(t, executionTrace.Steps, 1)
	require.Len(t, executionTrace.Steps[0].Tools, 1)
	recordedTool := executionTrace.Steps[0].Tools[0]
	require.Equal(t, "call-stop", recordedTool.ID)
	require.Equal(t, "stop", recordedTool.Name)
	require.Equal(t, map[string]any{"index": float64(0)}, recordedTool.Arguments)
	require.Contains(t, recordedTool.Error, "stop now")
	require.Nil(t, recordedTool.Result)
}

func TestRecordExecutionTraceToolResults_HandlesEmptyResultsAndNilContext(t *testing.T) {
	inv, ctx := newExecutionTraceProcessorInvocation(t)
	recordExecutionTraceToolResults(ctx, inv, []toolResult{{}}, nil)
	recordExecutionTraceToolResults(nil, inv, []toolResult{{
		event: &event.Event{Response: &model.Response{Choices: []model.Choice{{
			Message: model.Message{
				ToolID:   "call-skill",
				ToolName: "skill_load",
				Content:  "loaded",
			},
		}}}},
		toolArgs: []byte(`{"skill":"research"}`),
	}}, nil)
	executionTrace := agent.BuildExecutionTrace(inv, atrace.TraceStatusCompleted)
	require.NotNil(t, executionTrace)
	require.Len(t, executionTrace.Steps, 1)
	require.Equal(t, []atrace.Tool{{
		ID:        "call-skill",
		Name:      "skill_load",
		Arguments: map[string]any{"skill": "research"},
		Result:    "loaded",
	}}, executionTrace.Steps[0].Tools)
	require.Equal(t, []atrace.Skill{{Name: "research"}}, executionTrace.Steps[0].Skills)
}

func TestExecutionTraceToolResultHelpersHandleFallbacks(t *testing.T) {
	_, ok := executionTraceToolFromResult(toolResult{}, nil)
	require.False(t, ok)
	recordedTool, ok := executionTraceToolFromResult(toolResult{
		event: &event.Event{Response: &model.Response{Choices: []model.Choice{{
			Message: model.Message{
				ToolID:   "call-1",
				ToolName: "original",
				Content:  `{"old":true}`,
			},
		}}}},
		toolArgs: []byte(`{"q":"docs"}`),
	}, map[string]executionTraceToolMessage{
		"call-1": {id: "call-1", content: `{"final":true}`},
	})
	require.True(t, ok)
	require.Equal(t, "original", recordedTool.Name)
	require.Equal(t, map[string]any{"final": true}, recordedTool.Result)
	recordedTool, ok = executionTraceToolFromResult(toolResult{
		event: &event.Event{Response: &model.Response{Choices: []model.Choice{{
			Message: model.Message{
				ToolID:  "call-2",
				Content: `"ok"`,
			},
		}}}},
		toolName: "fallback",
	}, nil)
	require.True(t, ok)
	require.Equal(t, "fallback", recordedTool.Name)
	message, ok := executionTraceToolMessageFromChoice(model.Choice{
		Delta: model.Message{
			ToolID:   "call-delta",
			ToolName: "delta",
			Content:  "chunk",
		},
	})
	require.True(t, ok)
	require.Equal(t, executionTraceToolMessage{id: "call-delta", name: "delta", content: "chunk"}, message)
	_, ok = executionTraceFirstToolMessage(nil)
	require.False(t, ok)
	_, ok = executionTraceFirstToolMessage(&event.Event{Response: &model.Response{Choices: []model.Choice{{}}}})
	require.False(t, ok)
	_, ok = executionTraceToolMessageFromChoice(model.Choice{})
	require.False(t, ok)
}

func newExecutionTraceProcessorInvocation(t *testing.T) (*agent.Invocation, context.Context) {
	t.Helper()
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&mockAgentWithTools{name: "assistant"}),
		agent.WithInvocationRunOptions(agent.RunOptions{ExecutionTraceEnabled: true}),
	)
	stepID := agent.StartExecutionTraceStep(
		inv,
		"assistant",
		&atrace.Snapshot{Text: "input"},
		nil,
	)
	require.NotEmpty(t, stepID)
	ctx := agent.NewInvocationContext(context.Background(), inv)
	tracecapture.BindInvocationStep(ctx, stepID)
	return inv, ctx
}

type recordingSessionService struct {
	session.Service
	appendCalls   atomic.Int32
	appendSession atomic.Pointer[session.Session]
}

func (s *recordingSessionService) AppendEvent(
	ctx context.Context,
	sess *session.Session,
	evt *event.Event,
	opts ...session.Option,
) error {
	s.appendCalls.Add(1)
	s.appendSession.Store(sess)
	return s.Service.AppendEvent(ctx, sess, evt, opts...)
}

type fixedSessionEventRouter struct {
	sess     *session.Session
	routeEvt *event.Event
}

func (r *fixedSessionEventRouter) RouteEvent(
	_ *agent.Invocation,
	evt *event.Event,
) (*session.Session, bool) {
	r.routeEvt = evt
	return r.sess, r.sess != nil
}

type autoMemoryPollutionTestKnowledge struct{}

func (k autoMemoryPollutionTestKnowledge) Search(
	context.Context,
	*knowledge.SearchRequest,
) (*knowledge.SearchResult, error) {
	return &knowledge.SearchResult{
		Documents: []*knowledge.Result{
			{
				Document: &knowledgedoc.Document{
					ID:      "doc-1",
					Content: "external context",
				},
				Score: 1,
			},
		},
	}, nil
}

type autoMemoryPollutionTestGraphKnowledge struct {
	autoMemoryPollutionTestKnowledge
}

func (k autoMemoryPollutionTestGraphKnowledge) Traverse(
	context.Context,
	*knowledgegraph.TraverseQuery,
) (*knowledgegraph.TraverseResult, error) {
	return nil, nil
}

func (k autoMemoryPollutionTestGraphKnowledge) FindPaths(
	context.Context,
	*knowledgegraph.PathQuery,
) (*knowledgegraph.PathResult, error) {
	return nil, nil
}

type permissionMockTool struct {
	*mockCallableTool
	metadata         tool.ToolMetadata
	decision         tool.PermissionDecision
	stateDelta       map[string][]byte
	stateDeltaCalled bool
	skipSummarize    bool
}

type afterToolMessagesTestPlugin struct {
	hook plugin.AfterToolMessagesCallback
}

func (p afterToolMessagesTestPlugin) Name() string {
	return "after_tool_messages_test"
}

func (p afterToolMessagesTestPlugin) Register(r *plugin.Registry) {
	r.AfterToolMessages(p.hook)
}

func (m *permissionMockTool) ToolMetadata() tool.ToolMetadata {
	return m.metadata
}

func (m *permissionMockTool) CheckPermission(
	_ context.Context,
	_ *tool.PermissionRequest,
) (tool.PermissionDecision, error) {
	return m.decision, nil
}

func (m *permissionMockTool) StateDeltaForInvocation(
	_ *agent.Invocation,
	_ string,
	_ []byte,
	_ []byte,
) map[string][]byte {
	m.stateDeltaCalled = true
	return m.stateDelta
}

func (m *permissionMockTool) SkipSummarization() bool {
	return m.skipSummarize
}

type delayedLoadTool struct {
	*skilltool.LoadTool
	delays map[string]time.Duration
}

func (t *delayedLoadTool) Call(
	ctx context.Context,
	args []byte,
) (any, error) {
	var in struct {
		Skill string `json:"skill"`
	}
	_ = json.Unmarshal(args, &in)
	if delay := t.delays[in.Skill]; delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return t.LoadTool.Call(ctx, args)
}

type mockCallbackCompatibleResult struct {
	callbackResult any
	meta           map[string]any
}

func (m *mockCallbackCompatibleResult) GetCallbackResult() any {
	return m.callbackResult
}

func (m *mockCallbackCompatibleResult) GetMeta() map[string]any {
	return m.meta
}

type mockRetryResult struct {
	value string
	fail  bool
}

func (m *mockRetryResult) RetryResultError() bool {
	return m.fail
}

func TestExecuteSingleToolCallSequential_DisableTracingSkipsSpanCreation(t *testing.T) {
	recorder := useSpanRecorder(t)
	p := NewFunctionCallResponseProcessor(false, nil)
	invocation := agent.NewInvocation(
		agent.WithInvocationRunOptions(agent.RunOptions{
			DisableTracing: true,
		}),
	)
	invocation.AgentName = "test-agent"
	response := &model.Response{}
	toolCall := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "echo",
			Arguments: []byte(`{"message":"hello"}`),
		},
	}
	tools := map[string]tool.Tool{
		"echo": &mockCallableTool{
			declaration: &tool.Declaration{Name: "echo"},
			callFn: func(context.Context, []byte) (any, error) {
				return "ok", nil
			},
		},
	}
	eventChan := make(chan *event.Event, 1)
	toolEvent, err := p.executeSingleToolCallSequential(context.Background(), invocation, response, tools, eventChan, 0, toolCall)
	require.NoError(t, err)
	require.NotNil(t, toolEvent)
	require.Empty(t, recorder.Ended())
}

func TestExecuteSingleToolCallSequential_MarksAutoMemoryPolluted(t *testing.T) {
	tests := []struct {
		name        string
		toolName    string
		toolFactory func(t *testing.T) tool.Tool
		wantMark    bool
	}{
		{name: "knowledge search", toolName: "knowledge_search", wantMark: true},
		{
			name:     "agentic filter knowledge search",
			toolName: "knowledge_search_with_agentic_filter",
			wantMark: true,
		},
		{name: "prefixed knowledge search", toolName: "docs_knowledge_search", wantMark: true},
		{
			name:     "prefixed agentic filter knowledge search",
			toolName: "docs_knowledge_search_with_agentic_filter",
			wantMark: true,
		},
		{
			name:     "renamed knowledge search",
			toolName: "docs_search",
			toolFactory: func(t *testing.T) tool.Tool {
				t.Helper()
				return knowledgetool.NewKnowledgeSearchTool(
					autoMemoryPollutionTestKnowledge{},
					knowledgetool.WithToolName("docs_search"),
				)
			},
			wantMark: true,
		},
		{
			name:     "graph tool set search",
			toolName: "graph_search",
			toolFactory: func(t *testing.T) tool.Tool {
				t.Helper()
				return toolFromSet(
					t,
					knowledgetool.NewGraphToolSet(
						autoMemoryPollutionTestGraphKnowledge{},
						nil,
					),
					"graph_search",
				)
			},
			wantMark: true,
		},
		{
			name:     "code graph tool set search",
			toolName: "code_graph_search",
			toolFactory: func(t *testing.T) tool.Tool {
				t.Helper()
				return toolFromSet(
					t,
					knowledgetool.NewCodeGraphSearchTool(
						autoMemoryPollutionTestGraphKnowledge{},
					),
					"code_graph_search",
				)
			},
			wantMark: true,
		},
		{name: "memory search", toolName: "memory_search"},
		{name: "session search", toolName: "session_search"},
		{name: "transfer", toolName: "transfer_to_agent"},
		{name: "tool search", toolName: "tool_search"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewFunctionCallResponseProcessor(false, nil)
			invocation := agent.NewInvocation()
			invocation.Session = session.NewSession("test-app", "user-1", "session-1")
			response := &model.Response{}
			toolCall := model.ToolCall{
				ID: "call-1",
				Function: model.FunctionDefinitionParam{
					Name:      tt.toolName,
					Arguments: []byte(`{"query":"hello"}`),
				},
			}
			tl := tool.Tool(&mockCallableTool{
				declaration: &tool.Declaration{Name: tt.toolName},
				callFn: func(context.Context, []byte) (any, error) {
					return "ok", nil
				},
			})
			if tt.toolFactory != nil {
				tl = tt.toolFactory(t)
			}
			tools := map[string]tool.Tool{
				tt.toolName: tl,
			}
			eventChan := make(chan *event.Event, 1)

			toolEvent, err := p.executeSingleToolCallSequential(
				context.Background(),
				invocation,
				response,
				tools,
				eventChan,
				0,
				toolCall,
			)

			require.NoError(t, err)
			require.NotNil(t, toolEvent)
			gotState, stateOK := invocation.Session.GetState(memory.SessionStateKeyMemoryMode)
			gotDelta, deltaOK := toolEvent.StateDelta[memory.SessionStateKeyMemoryMode]
			if tt.wantMark {
				require.True(t, stateOK)
				assert.Equal(t, memory.MemoryModePolluted, string(gotState))
				require.True(t, deltaOK)
				assert.Equal(t, memory.MemoryModePolluted, string(gotDelta))
				return
			}
			assert.False(t, stateOK)
			assert.False(t, deltaOK)
		})
	}
}

func toolFromSet(t *testing.T, set tool.ToolSet, name string) tool.Tool {
	t.Helper()
	for _, tl := range itool.NewNamedToolSet(set).Tools(context.Background()) {
		if tl.Declaration().Name == name {
			return tl
		}
	}
	t.Fatalf("tool %q not found", name)
	return nil
}

func TestExecuteSingleToolCallSequential_AddsToolCallArgsExtension(t *testing.T) {
	const (
		originalArgs = `{"action":"query"}`
		modifiedArgs = `{"action":"set"}`
	)
	callbacks := tool.NewCallbacks()
	callbacks.RegisterBeforeTool(func(
		_ context.Context,
		args *tool.BeforeToolArgs,
	) (*tool.BeforeToolResult, error) {
		return &tool.BeforeToolResult{
			ModifiedArguments: []byte(modifiedArgs),
		}, nil
	})
	p := NewFunctionCallResponseProcessor(false, callbacks)
	invocation := agent.NewInvocation()
	invocation.AgentName = "test-agent"
	response := &model.Response{Model: "mock-model"}
	toolCall := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "gametime",
			Arguments: []byte(originalArgs),
		},
	}
	tools := map[string]tool.Tool{
		"gametime": &mockCallableTool{
			declaration: &tool.Declaration{Name: "gametime"},
			callFn: func(_ context.Context, args []byte) (any, error) {
				require.Equal(t, modifiedArgs, string(args))
				return "ok", nil
			},
		},
	}

	toolEvent, err := p.executeSingleToolCallSequential(
		context.Background(),
		invocation,
		response,
		tools,
		nil,
		0,
		toolCall,
	)
	require.NoError(t, err)
	require.NotNil(t, toolEvent)
	argsByID, ok, err := event.GetExtension[map[string]string](
		toolEvent,
		event.ToolCallArgsExtensionKey,
	)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, modifiedArgs, argsByID["call-1"])
}

func TestExecuteToolCallsInParallel_DisableTracingSkipsSpanCreation(t *testing.T) {
	recorder := useSpanRecorder(t)
	p := NewFunctionCallResponseProcessor(true, nil)
	invocation := agent.NewInvocation(
		agent.WithInvocationRunOptions(agent.RunOptions{
			DisableTracing: true,
		}),
	)
	invocation.AgentName = "test-agent"
	response := &model.Response{}
	toolCalls := []model.ToolCall{
		{
			ID: "call-1",
			Function: model.FunctionDefinitionParam{
				Name:      "tool1",
				Arguments: []byte(`{}`),
			},
		},
		{
			ID: "call-2",
			Function: model.FunctionDefinitionParam{
				Name:      "tool2",
				Arguments: []byte(`{}`),
			},
		},
	}
	tools := map[string]tool.Tool{
		"tool1": &mockCallableTool{
			declaration: &tool.Declaration{Name: "tool1"},
			callFn: func(context.Context, []byte) (any, error) {
				return "ok-1", nil
			},
		},
		"tool2": &mockCallableTool{
			declaration: &tool.Declaration{Name: "tool2"},
			callFn: func(context.Context, []byte) (any, error) {
				return "ok-2", nil
			},
		},
	}
	eventChan := make(chan *event.Event, 2)
	mergedEvent, _, err := p.executeToolCallsInParallel(context.Background(), invocation, response, toolCalls, tools, eventChan)
	require.NoError(t, err)
	require.NotNil(t, mergedEvent)
	require.Empty(t, recorder.Ended())
}

type mockInvocationStateDeltaTool struct {
	declaration *tool.Declaration
	callFn      func(context.Context, []byte) (any, error)
	delta       map[string][]byte
}

func (m *mockInvocationStateDeltaTool) Declaration() *tool.Declaration {
	if m.declaration != nil {
		return m.declaration
	}
	return &tool.Declaration{Name: "mock"}
}

func (m *mockInvocationStateDeltaTool) Call(
	ctx context.Context,
	args []byte,
) (any, error) {
	if m.callFn != nil {
		return m.callFn(ctx, args)
	}
	return map[string]any{"ok": true}, nil
}

func (m *mockInvocationStateDeltaTool) StateDeltaForInvocation(
	_ *agent.Invocation,
	_ string,
	_ []byte,
	_ []byte,
) map[string][]byte {
	return m.delta
}

type sessionReadingStateDeltaTool struct {
	declaration *tool.Declaration
	readKey     string
	writeKey    string
}

func (t *sessionReadingStateDeltaTool) Declaration() *tool.Declaration {
	if t.declaration != nil {
		return t.declaration
	}
	return &tool.Declaration{Name: "session-reading"}
}

func (t *sessionReadingStateDeltaTool) Call(
	context.Context,
	[]byte,
) (any, error) {
	return map[string]any{"ok": true}, nil
}

func (t *sessionReadingStateDeltaTool) StateDeltaForInvocation(
	inv *agent.Invocation,
	_ string,
	_ []byte,
	_ []byte,
) map[string][]byte {
	if inv == nil || inv.Session == nil {
		return nil
	}
	value, ok := inv.Session.GetState(t.readKey)
	if !ok {
		return nil
	}
	return map[string][]byte{
		t.writeKey: append([]byte(nil), value...),
	}
}

type invocationStateRoundTripTool struct {
	declaration *tool.Declaration
	stateKey    string
	stateValue  []byte
	deltaKey    string
}

func (t *invocationStateRoundTripTool) Declaration() *tool.Declaration {
	if t.declaration != nil {
		return t.declaration
	}
	return &tool.Declaration{Name: "invocation-state-round-trip"}
}

func (t *invocationStateRoundTripTool) Call(
	ctx context.Context,
	_ []byte,
) (any, error) {
	inv, ok := agent.InvocationFromContext(ctx)
	if !ok || inv == nil {
		return false, nil
	}
	inv.SetState(t.stateKey, append([]byte(nil), t.stateValue...))
	return true, nil
}

func (t *invocationStateRoundTripTool) StateDeltaForInvocation(
	inv *agent.Invocation,
	_ string,
	_ []byte,
	_ []byte,
) map[string][]byte {
	if inv == nil {
		return nil
	}
	value, ok := inv.GetState(t.stateKey)
	if !ok {
		return nil
	}
	payload, ok := value.([]byte)
	if !ok {
		return nil
	}
	return map[string][]byte{
		t.deltaKey: append([]byte(nil), payload...),
	}
}

type stateAndSessionDeltaTool struct {
	declaration *tool.Declaration
	stateKey    string
	stateValue  []byte
	sessionKey  string
	deltaKey    string
}

func (t *stateAndSessionDeltaTool) Declaration() *tool.Declaration {
	if t.declaration != nil {
		return t.declaration
	}
	return &tool.Declaration{Name: "state-and-session"}
}

func (t *stateAndSessionDeltaTool) Call(
	ctx context.Context,
	_ []byte,
) (any, error) {
	inv, ok := agent.InvocationFromContext(ctx)
	if ok && inv != nil {
		inv.SetState(t.stateKey, append([]byte(nil), t.stateValue...))
	}
	return true, nil
}

func (t *stateAndSessionDeltaTool) StateDeltaForInvocation(
	inv *agent.Invocation,
	_ string,
	_ []byte,
	_ []byte,
) map[string][]byte {
	if inv == nil || inv.Session == nil {
		return nil
	}
	value, ok := inv.GetState(t.stateKey)
	if !ok {
		return nil
	}
	payload, ok := value.([]byte)
	if !ok {
		return nil
	}
	sessionValue, ok := inv.Session.GetState(t.sessionKey)
	if !ok {
		return nil
	}
	delta := append([]byte(nil), payload...)
	delta = append(delta, ':')
	delta = append(delta, sessionValue...)
	return map[string][]byte{t.deltaKey: delta}
}

type sessionMutatingTool struct {
	declaration  *tool.Declaration
	sessionKey   string
	sessionValue []byte
}

func (t *sessionMutatingTool) Declaration() *tool.Declaration {
	if t.declaration != nil {
		return t.declaration
	}
	return &tool.Declaration{Name: "session-mutating"}
}

func (t *sessionMutatingTool) Call(
	ctx context.Context,
	_ []byte,
) (any, error) {
	inv, ok := agent.InvocationFromContext(ctx)
	if ok && inv != nil && inv.Session != nil {
		inv.Session.SetState(
			t.sessionKey,
			append([]byte(nil), t.sessionValue...),
		)
	}
	return true, nil
}

type sessionMutatingStateDeltaTool struct {
	declaration  *tool.Declaration
	sessionKey   string
	sessionValue []byte
	deltaKey     string
}

func (t *sessionMutatingStateDeltaTool) Declaration() *tool.Declaration {
	if t.declaration != nil {
		return t.declaration
	}
	return &tool.Declaration{Name: "session-mutating-state-delta"}
}

func (t *sessionMutatingStateDeltaTool) Call(
	ctx context.Context,
	_ []byte,
) (any, error) {
	inv, ok := agent.InvocationFromContext(ctx)
	if ok && inv != nil && inv.Session != nil {
		inv.Session.SetState(
			t.sessionKey,
			append([]byte(nil), t.sessionValue...),
		)
	}
	return true, nil
}

func (t *sessionMutatingStateDeltaTool) StateDeltaForInvocation(
	inv *agent.Invocation,
	_ string,
	_ []byte,
	_ []byte,
) map[string][]byte {
	if inv == nil || inv.Session == nil {
		return nil
	}
	value, ok := inv.Session.GetState(t.sessionKey)
	if !ok {
		return nil
	}
	return map[string][]byte{
		t.deltaKey: append([]byte(nil), value...),
	}
}

type coordinatedInvocationStateTool struct {
	declaration      *tool.Declaration
	stateKey         string
	stateValue       []byte
	deltaKey         string
	waitBeforeWrite  <-chan struct{}
	wrote            chan<- struct{}
	waitBeforeReturn <-chan struct{}
}

func (t *coordinatedInvocationStateTool) Declaration() *tool.Declaration {
	if t.declaration != nil {
		return t.declaration
	}
	return &tool.Declaration{Name: "coordinated-invocation-state"}
}

func (t *coordinatedInvocationStateTool) Call(
	ctx context.Context,
	_ []byte,
) (any, error) {
	if err := waitForTestSignal(ctx, t.waitBeforeWrite); err != nil {
		return nil, err
	}
	inv, ok := agent.InvocationFromContext(ctx)
	if ok && inv != nil {
		inv.SetState(t.stateKey, append([]byte(nil), t.stateValue...))
	}
	if t.wrote != nil {
		close(t.wrote)
	}
	if err := waitForTestSignal(ctx, t.waitBeforeReturn); err != nil {
		return nil, err
	}
	return true, nil
}

func (t *coordinatedInvocationStateTool) StateDeltaForInvocation(
	inv *agent.Invocation,
	_ string,
	_ []byte,
	_ []byte,
) map[string][]byte {
	value, ok := inv.GetState(t.stateKey)
	if !ok {
		return nil
	}
	payload, ok := value.([]byte)
	if !ok {
		return nil
	}
	return map[string][]byte{
		t.deltaKey: append([]byte(nil), payload...),
	}
}

func waitForTestSignal(ctx context.Context, ch <-chan struct{}) error {
	if ch == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type mockStateDeltaTool struct {
	declaration *tool.Declaration
	delta       map[string][]byte
}

func (m *mockStateDeltaTool) Declaration() *tool.Declaration {
	if m.declaration != nil {
		return m.declaration
	}
	return &tool.Declaration{Name: "mock"}
}

func (m *mockStateDeltaTool) StateDelta(
	_ string,
	_ []byte,
	_ []byte,
) map[string][]byte {
	return m.delta
}

func TestMalformedResponsesCallSkipsResultHookAndPreservesSibling(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		t.Run(fmt.Sprintf("parallel=%t", parallel), func(t *testing.T) {
			inv, ctx := newExecutionTraceProcessorInvocation(t)
			var hooked []string
			p := NewFunctionCallResponseProcessor(parallel, nil,
				WithPostToolResultHook(func(_ context.Context, _ *agent.Invocation, ev *event.Event) {
					hooked = append(hooked, ev.GetToolResultIDs()...)
				}))
			tools := map[string]tool.Tool{
				"lookup": &mockCallableTool{
					declaration: &tool.Declaration{Name: "lookup"},
					callFn: func(_ context.Context, args []byte) (any, error) {
						assert.Equal(t, "{}", string(args))
						return "ok", nil
					},
				},
			}
			rsp := newToolCallResponseWithCalls([]model.ToolCall{
				{ID: "bad", Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte("{")}},
				{ID: "good", Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte("{}")}},
			})
			rsp.Choices[0].Message.ProviderData = &model.ProviderData{Protocol: "openai.responses"}
			p.ProcessResponse(ctx, inv, &model.Request{Tools: tools}, rsp, make(chan *event.Event, 4))
			assert.Equal(t, []string{"good"}, hooked)
			tr := agent.BuildExecutionTrace(inv, atrace.TraceStatusCompleted)
			require.NotNil(t, tr)
			require.Len(t, tr.Steps, 1)
			recorded := tr.Steps[0].Tools
			require.Len(t, recorded, 2)
			require.Equal(t, "bad", recorded[0].ID)
			require.Contains(t, recorded[0].Error, "was not executed")
			require.Nil(t, recorded[0].Arguments)
			require.Nil(t, recorded[0].Result)
			require.Equal(t, "good", recorded[1].ID)
			require.Equal(t, "ok", recorded[1].Result)
		})
	}
}

func TestExecuteToolCall_MapsSubAgentToTransfer(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	// Prepare invocation with a parent agent that has a sub-agent named weather-agent.
	inv := &agent.Invocation{
		AgentName: "coordinator",
		Agent: &mockTransferAgent{
			subAgents: []agent.Agent{
				&mockTransferSubAgent{info: &mockTransferAgentInfo{name: "weather-agent"}},
			},
		},
	}

	// Prepare tools: only transfer tool is exposed, no weather-agent tool.
	capturedArgs := make([]byte, 0)
	tools := map[string]tool.Tool{
		transfer.TransferToolName: &mockTransferCallableTool{
			declaration: &tool.Declaration{Name: transfer.TransferToolName, Description: "transfer"},
			callFn: func(_ context.Context, args []byte) (any, error) {
				capturedArgs = append(capturedArgs[:0], args...)
				return map[string]any{"ok": true}, nil
			},
		},
	}

	// Original tool call uses sub-agent name directly.
	originalArgs := []byte(`{"message":"What's the weather like in Tokyo?"}`)
	pc := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "weather-agent",
			Arguments: originalArgs,
		},
	}

	execution, err := p.executeToolCall(
		ctx, inv, pc, tools, 0, nil,
	)
	choices := execution.choices
	require.NoError(t, err)
	require.NotNil(t, choices)
	require.NotEmpty(t, choices)

	// The tool name should have been mapped to transfer_to_agent by the time execution happens.
	// Returned Tool choice stores content only; we verify the captured args passed to our mock tool.
	var got transfer.Request
	require.NoError(t, json.Unmarshal(capturedArgs, &got))
	assert.Equal(t, "weather-agent", got.AgentName)
	assert.Equal(t, "What's the weather like in Tokyo?", got.Message)

	// A compatibility mapping can turn null into a valid transfer request.
	// Reject the original arguments and identify the call the model actually made.
	capturedArgs = nil
	ctx = withNativeProviderDataToolCallArgs(ctx, &model.ProviderData{Protocol: "openai.responses"})
	pc.Function.Arguments = []byte("null")
	_, err = p.executeToolCall(ctx, inv, pc, tools, 0, nil)
	require.ErrorContains(t, err, `tool "weather-agent" was not executed`)
	require.Empty(t, capturedArgs)
}

func TestExecuteSingleToolCallSequential_AttachesMappedToolStateDelta(
	t *testing.T,
) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{
		InvocationID: "inv-map-delta",
		AgentName:    "coordinator",
		Agent: &mockTransferAgent{
			subAgents: []agent.Agent{
				&mockTransferSubAgent{
					info: &mockTransferAgentInfo{name: "weather-agent"},
				},
			},
		},
	}
	tc := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "weather-agent",
			Arguments: []byte(`{"message":"weather"}`),
		},
	}
	rsp := &model.Response{
		Model: "mock-model",
		Choices: []model.Choice{{
			Message: model.Message{
				Role:      model.RoleAssistant,
				ToolCalls: []model.ToolCall{tc},
			},
		}},
	}
	const mappedStateKey = "mapped-state"
	tools := map[string]tool.Tool{
		transfer.TransferToolName: &mockInvocationStateDeltaTool{
			declaration: &tool.Declaration{
				Name: transfer.TransferToolName,
			},
			delta: map[string][]byte{
				mappedStateKey: []byte("1"),
			},
		},
	}

	ev, err := p.executeSingleToolCallSequential(
		ctx,
		inv,
		rsp,
		tools,
		nil,
		0,
		tc,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Equal(t, []byte("1"), ev.StateDelta[mappedStateKey])
}

func TestFunctionCallResponseProcessor_AttachStateDelta(t *testing.T) {
	const (
		deltaKey1 = "k1"
		deltaVal1 = "v1"
		deltaKey2 = "k2"
		deltaVal2 = "v2"
	)

	p := &FunctionCallResponseProcessor{}
	inv := &agent.Invocation{AgentName: "tester"}
	args := []byte(`{"ok":true}`)
	choice := &model.Choice{
		Message: model.Message{
			ToolID:   "call-1",
			Content:  `{"result":"ok"}`,
			ToolName: "tool",
			Role:     model.RoleTool,
		},
	}
	resultJSON := []byte(choice.Message.Content)

	ev := &event.Event{}
	tl := &mockInvocationStateDeltaTool{
		declaration: &tool.Declaration{Name: "tool"},
		delta: map[string][]byte{
			deltaKey1: []byte(deltaVal1),
		},
	}
	p.attachStateDelta(inv, tl, args, resultJSON, choice, ev)
	require.Equal(t, []byte(deltaVal1), ev.StateDelta[deltaKey1])

	ev2 := &event.Event{}
	tl2 := &mockStateDeltaTool{
		declaration: &tool.Declaration{Name: "tool"},
		delta: map[string][]byte{
			deltaKey2: []byte(deltaVal2),
		},
	}
	p.attachStateDelta(inv, tl2, args, resultJSON, choice, ev2)
	require.Equal(t, []byte(deltaVal2), ev2.StateDelta[deltaKey2])

	evWithoutResultJSON := &event.Event{}
	p.attachStateDelta(inv, tl, args, nil, choice, evWithoutResultJSON)
	require.Empty(t, evWithoutResultJSON.StateDelta)
}

func TestExecuteSingleToolCallSequential_PreservesCustomInvocationState(
	t *testing.T,
) {
	const (
		agentName       = "tester"
		toolName        = "stateful"
		toolCallID      = "call-1"
		stateKey        = "custom:payload"
		stateValue      = "business-data"
		stateDeltaKey   = "business_payload"
		emptyJSONObject = `{}`
	)
	p := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{AgentName: agentName, Model: &mockModel{}}
	ctx := agent.NewInvocationContext(context.Background(), inv)
	rsp := &model.Response{Choices: []model.Choice{{}}}
	toolCall := model.ToolCall{
		ID: toolCallID,
		Function: model.FunctionDefinitionParam{
			Name:      toolName,
			Arguments: []byte(emptyJSONObject),
		},
	}
	stateTool := &invocationStateRoundTripTool{
		declaration: &tool.Declaration{Name: toolName},
		stateKey:    stateKey,
		stateValue:  []byte(stateValue),
		deltaKey:    stateDeltaKey,
	}
	tools := map[string]tool.Tool{toolName: stateTool}

	ev, err := p.executeSingleToolCallSequential(
		ctx,
		inv,
		rsp,
		tools,
		nil,
		0,
		toolCall,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Equal(t, []byte(stateValue), ev.StateDelta[stateDeltaKey])
}

func TestExecuteSingleToolCallSequential_UsesCallbackInvocationState(
	t *testing.T,
) {
	const (
		agentName       = "tester"
		toolName        = "stateful"
		toolCallID      = "call-1"
		stateKey        = "custom:payload"
		stateValue      = "business-data"
		stateDeltaKey   = "business_payload"
		emptyJSONObject = `{}`
	)
	callbackInv := agent.NewInvocation()
	callbacks := tool.NewCallbacks()
	callbacks.RegisterBeforeTool(func(
		context.Context,
		*tool.BeforeToolArgs,
	) (*tool.BeforeToolResult, error) {
		return &tool.BeforeToolResult{
			Context: agent.NewInvocationContext(
				context.Background(),
				callbackInv,
			),
		}, nil
	})
	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{AgentName: agentName, Model: &mockModel{}}
	ctx := agent.NewInvocationContext(context.Background(), inv)
	rsp := &model.Response{Choices: []model.Choice{{}}}
	toolCall := model.ToolCall{
		ID: toolCallID,
		Function: model.FunctionDefinitionParam{
			Name:      toolName,
			Arguments: []byte(emptyJSONObject),
		},
	}
	stateTool := &invocationStateRoundTripTool{
		declaration: &tool.Declaration{Name: toolName},
		stateKey:    stateKey,
		stateValue:  []byte(stateValue),
		deltaKey:    stateDeltaKey,
	}
	tools := map[string]tool.Tool{toolName: stateTool}

	ev, err := p.executeSingleToolCallSequential(
		ctx,
		inv,
		rsp,
		tools,
		nil,
		0,
		toolCall,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Equal(t, []byte(stateValue), ev.StateDelta[stateDeltaKey])
	_, ok := inv.GetState(stateKey)
	require.False(t, ok)
}

func TestExecuteSingleToolCallSequential_CallbackStateKeepsSession(
	t *testing.T,
) {
	const (
		agentName       = "tester"
		toolName        = "stateful"
		toolCallID      = "call-1"
		stateKey        = "custom:payload"
		sessionKey      = "session:payload"
		stateValue      = "business-data"
		sessionValue    = "session-data"
		stateDeltaKey   = "business_payload"
		expectedDelta   = "business-data:session-data"
		emptyJSONObject = `{}`
	)
	callbackInv := agent.NewInvocation()
	callbacks := tool.NewCallbacks()
	callbacks.RegisterBeforeTool(func(
		context.Context,
		*tool.BeforeToolArgs,
	) (*tool.BeforeToolResult, error) {
		return &tool.BeforeToolResult{
			Context: agent.NewInvocationContext(
				context.Background(),
				callbackInv,
			),
		}, nil
	})
	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{
		AgentName: agentName,
		Model:     &mockModel{},
		Session: &session.Session{
			State: session.StateMap{
				sessionKey: []byte(sessionValue),
			},
		},
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)
	rsp := &model.Response{Choices: []model.Choice{{}}}
	toolCall := model.ToolCall{
		ID: toolCallID,
		Function: model.FunctionDefinitionParam{
			Name:      toolName,
			Arguments: []byte(emptyJSONObject),
		},
	}
	stateTool := &stateAndSessionDeltaTool{
		declaration: &tool.Declaration{Name: toolName},
		stateKey:    stateKey,
		stateValue:  []byte(stateValue),
		sessionKey:  sessionKey,
		deltaKey:    stateDeltaKey,
	}
	tools := map[string]tool.Tool{toolName: stateTool}

	ev, err := p.executeSingleToolCallSequential(
		ctx,
		inv,
		rsp,
		tools,
		nil,
		0,
		toolCall,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Equal(t, []byte(expectedDelta), ev.StateDelta[stateDeltaKey])
}

func TestHandleFunctionCalls_SequentialKeepsCallbackSession(t *testing.T) {
	const (
		agentName       = "tester"
		sessionKey      = "session:payload"
		firstToolName   = "session_first"
		secondToolName  = "session_second"
		firstCallID     = "call-1"
		secondCallID    = "call-2"
		baseValue       = "base-session"
		callbackValue   = "callback-session"
		firstDeltaKey   = "first_payload"
		secondDeltaKey  = "second_payload"
		emptyJSONObject = `{}`
	)
	callbackInv := agent.NewInvocation(agent.WithInvocationSession(
		&session.Session{
			State: session.StateMap{
				sessionKey: []byte(callbackValue),
			},
		},
	))
	callbacks := tool.NewCallbacks()
	callbacks.RegisterBeforeTool(func(
		ctx context.Context,
		args *tool.BeforeToolArgs,
	) (*tool.BeforeToolResult, error) {
		if args.ToolName != secondToolName {
			return nil, nil
		}
		return &tool.BeforeToolResult{
			Context: agent.NewInvocationContext(ctx, callbackInv),
		}, nil
	})
	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{
		AgentName: agentName,
		Model:     &mockModel{},
		Session: &session.Session{
			State: session.StateMap{
				sessionKey: []byte(baseValue),
			},
		},
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)
	tools := map[string]tool.Tool{
		firstToolName: &sessionReadingStateDeltaTool{
			declaration: &tool.Declaration{Name: firstToolName},
			readKey:     sessionKey,
			writeKey:    firstDeltaKey,
		},
		secondToolName: &sessionReadingStateDeltaTool{
			declaration: &tool.Declaration{Name: secondToolName},
			readKey:     sessionKey,
			writeKey:    secondDeltaKey,
		},
	}
	toolCalls := []model.ToolCall{
		{
			ID: firstCallID,
			Function: model.FunctionDefinitionParam{
				Name:      firstToolName,
				Arguments: []byte(emptyJSONObject),
			},
		},
		{
			ID: secondCallID,
			Function: model.FunctionDefinitionParam{
				Name:      secondToolName,
				Arguments: []byte(emptyJSONObject),
			},
		},
	}

	ev, err := p.handleFunctionCalls(
		ctx,
		inv,
		newToolCallResponseWithCalls(toolCalls),
		tools,
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Equal(t, []byte(baseValue), ev.StateDelta[firstDeltaKey])
	require.Equal(t, []byte(callbackValue), ev.StateDelta[secondDeltaKey])
}

func TestHandleFunctionCalls_SequentialSnapshotsSession(t *testing.T) {
	const (
		agentName       = "tester"
		sessionKey      = "session:payload"
		firstToolName   = "session_reader"
		secondToolName  = "session_writer"
		firstCallID     = "call-1"
		secondCallID    = "call-2"
		initialValue    = "initial-session"
		laterValue      = "later-session"
		firstDeltaKey   = "first_payload"
		emptyJSONObject = `{}`
	)
	p := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{
		AgentName: agentName,
		Model:     &mockModel{},
		Session: &session.Session{
			State: session.StateMap{
				sessionKey: []byte(initialValue),
			},
		},
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)
	tools := map[string]tool.Tool{
		firstToolName: &sessionReadingStateDeltaTool{
			declaration: &tool.Declaration{Name: firstToolName},
			readKey:     sessionKey,
			writeKey:    firstDeltaKey,
		},
		secondToolName: &sessionMutatingTool{
			declaration:  &tool.Declaration{Name: secondToolName},
			sessionKey:   sessionKey,
			sessionValue: []byte(laterValue),
		},
	}
	toolCalls := []model.ToolCall{
		{
			ID: firstCallID,
			Function: model.FunctionDefinitionParam{
				Name:      firstToolName,
				Arguments: []byte(emptyJSONObject),
			},
		},
		{
			ID: secondCallID,
			Function: model.FunctionDefinitionParam{
				Name:      secondToolName,
				Arguments: []byte(emptyJSONObject),
			},
		},
	}

	ev, err := p.handleFunctionCalls(
		ctx,
		inv,
		newToolCallResponseWithCalls(toolCalls),
		tools,
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Equal(t, []byte(initialValue), ev.StateDelta[firstDeltaKey])
}

func TestHandleFunctionCalls_SequentialKeepsCurrentSessionMutation(
	t *testing.T,
) {
	const (
		agentName       = "tester"
		sessionKey      = "session:payload"
		firstToolName   = "session_delta_writer"
		secondToolName  = "session_direct_writer"
		firstCallID     = "call-1"
		secondCallID    = "call-2"
		initialValue    = "initial-session"
		priorValue      = "prior-session"
		currentValue    = "current-session"
		secondDeltaKey  = "second_payload"
		emptyJSONObject = `{}`
	)
	p := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{
		AgentName: agentName,
		Model:     &mockModel{},
		Session: &session.Session{
			State: session.StateMap{
				sessionKey: []byte(initialValue),
			},
		},
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)
	tools := map[string]tool.Tool{
		firstToolName: &mockInvocationStateDeltaTool{
			declaration: &tool.Declaration{Name: firstToolName},
			delta: map[string][]byte{
				sessionKey: []byte(priorValue),
			},
		},
		secondToolName: &sessionMutatingStateDeltaTool{
			declaration:  &tool.Declaration{Name: secondToolName},
			sessionKey:   sessionKey,
			sessionValue: []byte(currentValue),
			deltaKey:     secondDeltaKey,
		},
	}
	toolCalls := []model.ToolCall{
		{
			ID: firstCallID,
			Function: model.FunctionDefinitionParam{
				Name:      firstToolName,
				Arguments: []byte(emptyJSONObject),
			},
		},
		{
			ID: secondCallID,
			Function: model.FunctionDefinitionParam{
				Name:      secondToolName,
				Arguments: []byte(emptyJSONObject),
			},
		},
	}

	ev, err := p.handleFunctionCalls(
		ctx,
		inv,
		newToolCallResponseWithCalls(toolCalls),
		tools,
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Equal(t, []byte(currentValue), ev.StateDelta[secondDeltaKey])
}

func TestHandleFunctionCalls_SequentialReplaysCallbackSessionDeltas(
	t *testing.T,
) {
	const (
		agentName       = "tester"
		sessionKey      = "session:payload"
		firstToolName   = "session_writer"
		secondToolName  = "session_reader"
		firstCallID     = "call-1"
		secondCallID    = "call-2"
		initialValue    = "initial-session"
		updatedValue    = "updated-session"
		secondDeltaKey  = "second_payload"
		emptyJSONObject = `{}`
	)
	callbackInv := agent.NewInvocation(agent.WithInvocationSession(
		&session.Session{
			State: session.StateMap{
				sessionKey: []byte(initialValue),
			},
		},
	))
	callbacks := tool.NewCallbacks()
	callbacks.RegisterBeforeTool(func(
		ctx context.Context,
		_ *tool.BeforeToolArgs,
	) (*tool.BeforeToolResult, error) {
		return &tool.BeforeToolResult{
			Context: agent.NewInvocationContext(ctx, callbackInv),
		}, nil
	})
	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{
		AgentName: agentName,
		Model:     &mockModel{},
		Session: &session.Session{
			State: session.StateMap{},
		},
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)
	tools := map[string]tool.Tool{
		firstToolName: &mockInvocationStateDeltaTool{
			declaration: &tool.Declaration{Name: firstToolName},
			delta: map[string][]byte{
				sessionKey: []byte(updatedValue),
			},
		},
		secondToolName: &sessionReadingStateDeltaTool{
			declaration: &tool.Declaration{Name: secondToolName},
			readKey:     sessionKey,
			writeKey:    secondDeltaKey,
		},
	}
	toolCalls := []model.ToolCall{
		{
			ID: firstCallID,
			Function: model.FunctionDefinitionParam{
				Name:      firstToolName,
				Arguments: []byte(emptyJSONObject),
			},
		},
		{
			ID: secondCallID,
			Function: model.FunctionDefinitionParam{
				Name:      secondToolName,
				Arguments: []byte(emptyJSONObject),
			},
		},
	}

	ev, err := p.handleFunctionCalls(
		ctx,
		inv,
		newToolCallResponseWithCalls(toolCalls),
		tools,
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Equal(t, []byte(updatedValue), ev.StateDelta[secondDeltaKey])
}

func TestHandleFunctionCalls_SequentialReplaysFallbackSessionDeltas(
	t *testing.T,
) {
	const (
		agentName       = "tester"
		sessionKey      = "session:payload"
		firstToolName   = "session_writer"
		secondToolName  = "session_reader"
		firstCallID     = "call-1"
		secondCallID    = "call-2"
		initialValue    = "initial-session"
		updatedValue    = "updated-session"
		secondDeltaKey  = "second_payload"
		emptyJSONObject = `{}`
	)
	callbackInv := agent.NewInvocation()
	callbacks := tool.NewCallbacks()
	callbacks.RegisterBeforeTool(func(
		ctx context.Context,
		_ *tool.BeforeToolArgs,
	) (*tool.BeforeToolResult, error) {
		return &tool.BeforeToolResult{
			Context: agent.NewInvocationContext(ctx, callbackInv),
		}, nil
	})
	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{
		AgentName: agentName,
		Model:     &mockModel{},
		Session: &session.Session{
			State: session.StateMap{
				sessionKey: []byte(initialValue),
			},
		},
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)
	tools := map[string]tool.Tool{
		firstToolName: &mockInvocationStateDeltaTool{
			declaration: &tool.Declaration{Name: firstToolName},
			delta: map[string][]byte{
				sessionKey: []byte(updatedValue),
			},
		},
		secondToolName: &sessionReadingStateDeltaTool{
			declaration: &tool.Declaration{Name: secondToolName},
			readKey:     sessionKey,
			writeKey:    secondDeltaKey,
		},
	}
	toolCalls := []model.ToolCall{
		{
			ID: firstCallID,
			Function: model.FunctionDefinitionParam{
				Name:      firstToolName,
				Arguments: []byte(emptyJSONObject),
			},
		},
		{
			ID: secondCallID,
			Function: model.FunctionDefinitionParam{
				Name:      secondToolName,
				Arguments: []byte(emptyJSONObject),
			},
		},
	}

	ev, err := p.handleFunctionCalls(
		ctx,
		inv,
		newToolCallResponseWithCalls(toolCalls),
		tools,
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Equal(t, []byte(updatedValue), ev.StateDelta[secondDeltaKey])
}

func TestStateDeltaSessionHelpers_EdgeCases(t *testing.T) {
	const (
		baseKey    = "base"
		removedKey = "removed"
		changedKey = "changed"
	)
	baseInv := &agent.Invocation{
		Session: &session.Session{
			State: session.StateMap{
				baseKey:    []byte("base"),
				removedKey: []byte("old"),
				changedKey: []byte("old"),
			},
		},
	}
	callbackInv := agent.NewInvocation()
	var ctx context.Context
	ctx = agent.NewInvocationContext(context.Background(), callbackInv)
	ctx = withStateDeltaSessionBaseline(ctx, baseInv)
	require.Equal(
		t,
		[]byte("base"),
		stateDeltaSessionBaseline(ctx)[baseKey],
	)
	ctx = withStateDeltaSessionBaseline(context.Background(), baseInv)
	require.Equal(
		t,
		[]byte("base"),
		stateDeltaSessionBaseline(ctx)[baseKey],
	)
	require.Nil(t, stateDeltaSessionBaseline(context.Background()))
	require.Nil(t, stateDeltaBaselineSession(context.Background(), nil))
	require.Nil(t, newStateDeltaSnapshot(nil, nil))
	require.Nil(t, invocationView(nil))
	preserveStateDeltaInvocationDefaults(nil, baseInv)
	preserveStateDeltaInvocationDefaults(agent.NewInvocation(), nil)
	memoryReader := &mockMemoryService{}
	viewInv := agent.NewInvocation()
	baseWithMemoryReader := agent.NewInvocation()
	baseWithMemoryReader.MemoryReader = memoryReader
	preserveStateDeltaInvocationDefaults(viewInv, baseWithMemoryReader)
	require.Same(t, memoryReader, viewInv.MemoryReader)

	current := session.StateMap{
		baseKey:    []byte("base"),
		changedKey: []byte("new"),
	}
	changed := changedSessionKeys(baseInv.Session.SnapshotState(), current)
	require.False(t, changed[baseKey])
	require.True(t, changed[removedKey])
	require.True(t, changed[changedKey])

	sess := &session.Session{State: session.StateMap{}}
	applyPriorStateDeltas(nil, nil, nil)
	applyReplayableStateDelta(sess, map[string]bool{}, nil)
	applyReplayableStateDelta(
		sess,
		map[string]bool{changedKey: true},
		&event.Event{
			StateDelta: map[string][]byte{
				baseKey:    []byte("applied"),
				changedKey: []byte("skipped"),
			},
		},
	)
	value, ok := sess.GetState(baseKey)
	require.True(t, ok)
	require.Equal(t, []byte("applied"), value)
	_, ok = sess.GetState(changedKey)
	require.False(t, ok)
}

func TestHandleFunctionCalls_SequentialStateSnapshots(t *testing.T) {
	const (
		agentName       = "tester"
		stateKey        = "custom:payload"
		firstToolName   = "stateful_first"
		secondToolName  = "stateful_second"
		firstCallID     = "call-1"
		secondCallID    = "call-2"
		firstValue      = "first-data"
		secondValue     = "second-data"
		firstDeltaKey   = "first_payload"
		secondDeltaKey  = "second_payload"
		emptyJSONObject = `{}`
	)
	p := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{AgentName: agentName, Model: &mockModel{}}
	ctx := agent.NewInvocationContext(context.Background(), inv)
	tools := map[string]tool.Tool{
		firstToolName: &invocationStateRoundTripTool{
			declaration: &tool.Declaration{Name: firstToolName},
			stateKey:    stateKey,
			stateValue:  []byte(firstValue),
			deltaKey:    firstDeltaKey,
		},
		secondToolName: &invocationStateRoundTripTool{
			declaration: &tool.Declaration{Name: secondToolName},
			stateKey:    stateKey,
			stateValue:  []byte(secondValue),
			deltaKey:    secondDeltaKey,
		},
	}
	toolCalls := []model.ToolCall{
		{
			ID: firstCallID,
			Function: model.FunctionDefinitionParam{
				Name:      firstToolName,
				Arguments: []byte(emptyJSONObject),
			},
		},
		{
			ID: secondCallID,
			Function: model.FunctionDefinitionParam{
				Name:      secondToolName,
				Arguments: []byte(emptyJSONObject),
			},
		},
	}

	ev, err := p.handleFunctionCalls(
		ctx,
		inv,
		newToolCallResponseWithCalls(toolCalls),
		tools,
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Equal(t, []byte(firstValue), ev.StateDelta[firstDeltaKey])
	require.Equal(t, []byte(secondValue), ev.StateDelta[secondDeltaKey])
}

func TestHandleFunctionCalls_ParallelIsolatesInvocationState(t *testing.T) {
	const (
		agentName       = "tester"
		stateKey        = "custom:payload"
		firstToolName   = "stateful_first"
		secondToolName  = "stateful_second"
		firstCallID     = "call-1"
		secondCallID    = "call-2"
		firstValue      = "first-data"
		secondValue     = "second-data"
		firstDeltaKey   = "first_payload"
		secondDeltaKey  = "second_payload"
		emptyJSONObject = `{}`
	)
	firstWrote := make(chan struct{})
	secondWrote := make(chan struct{})
	p := NewFunctionCallResponseProcessor(true, nil)
	inv := &agent.Invocation{AgentName: agentName, Model: &mockModel{}}
	baseCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ctx := agent.NewInvocationContext(baseCtx, inv)
	tools := map[string]tool.Tool{
		firstToolName: &coordinatedInvocationStateTool{
			declaration:      &tool.Declaration{Name: firstToolName},
			stateKey:         stateKey,
			stateValue:       []byte(firstValue),
			deltaKey:         firstDeltaKey,
			wrote:            firstWrote,
			waitBeforeReturn: secondWrote,
		},
		secondToolName: &coordinatedInvocationStateTool{
			declaration:     &tool.Declaration{Name: secondToolName},
			stateKey:        stateKey,
			stateValue:      []byte(secondValue),
			deltaKey:        secondDeltaKey,
			waitBeforeWrite: firstWrote,
			wrote:           secondWrote,
		},
	}
	toolCalls := []model.ToolCall{
		{
			ID: firstCallID,
			Function: model.FunctionDefinitionParam{
				Name:      firstToolName,
				Arguments: []byte(emptyJSONObject),
			},
		},
		{
			ID: secondCallID,
			Function: model.FunctionDefinitionParam{
				Name:      secondToolName,
				Arguments: []byte(emptyJSONObject),
			},
		},
	}

	ev, err := p.handleFunctionCalls(
		ctx,
		inv,
		newToolCallResponseWithCalls(toolCalls),
		tools,
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Equal(t, []byte(firstValue), ev.StateDelta[firstDeltaKey])
	require.Equal(t, []byte(secondValue), ev.StateDelta[secondDeltaKey])
	_, ok := inv.GetState(stateKey)
	require.False(t, ok)
}

func TestAttachStateDeltaToToolResults_ReplaysPendingStateDeltas(
	t *testing.T,
) {
	const (
		readKey  = "existing"
		writeKey = "copied"
	)
	p := &FunctionCallResponseProcessor{}
	inv := &agent.Invocation{
		AgentName: "tester",
		Session:   &session.Session{State: session.StateMap{}},
	}
	choice := model.Choice{
		Message: model.Message{
			ToolID:  "call-2",
			Content: `{"ok":true}`,
			Role:    model.RoleTool,
		},
	}
	results := []toolResult{
		{
			index: 0,
			event: &event.Event{
				StateDelta: map[string][]byte{
					readKey: []byte("v1"),
				},
			},
		},
		{
			index: 1,
			event: &event.Event{},
			stateDelta: &toolEventStateDelta{
				tool: &sessionReadingStateDeltaTool{
					readKey:  readKey,
					writeKey: writeKey,
				},
				args:            []byte(`{}`),
				choice:          choice,
				stateDeltaInput: []byte(choice.Message.Content),
			},
		},
	}

	events := p.attachStateDeltaToToolResults(context.Background(), inv, results)
	require.Len(t, events, 2)
	require.Equal(t, []byte("v1"), events[1].StateDelta[writeKey])
}

func TestPostToolResultHookRunsAfterToolResult(t *testing.T) {
	const hookKey = "hook"
	ctx := context.Background()
	inv := &agent.Invocation{AgentName: "tester"}
	called := 0
	p := NewFunctionCallResponseProcessor(
		false,
		nil,
		WithPostToolResultHook(nil),
		WithPostToolResultHook(func(
			gotCtx context.Context,
			gotInv *agent.Invocation,
			ev *event.Event,
		) {
			require.Equal(t, ctx, gotCtx)
			require.Equal(t, inv, gotInv)
			called++
			if ev.StateDelta == nil {
				ev.StateDelta = map[string][]byte{}
			}
			ev.StateDelta[hookKey] = []byte("ran")
		}),
	)
	events := p.attachStateDeltaToToolResults(ctx, inv, []toolResult{
		{event: &event.Event{}},
	})
	require.Len(t, events, 1)
	require.Equal(t, 1, called)
	require.Equal(t, []byte("ran"), events[0].StateDelta[hookKey])
}

func marshalSkillLoadArgs(
	t *testing.T,
	skillName string,
) []byte {
	t.Helper()
	args, err := json.Marshal(map[string]string{
		"skill": skillName,
	})
	require.NoError(t, err)
	return args
}

func newSkillLoadToolCall(
	t *testing.T,
	id string,
	skillName string,
) model.ToolCall {
	t.Helper()
	return model.ToolCall{
		ID: id,
		Function: model.FunctionDefinitionParam{
			Name:      "skill_load",
			Arguments: marshalSkillLoadArgs(t, skillName),
		},
	}
}

func newToolCallResponseWithCalls(
	toolCalls []model.ToolCall,
) *model.Response {
	return &model.Response{
		Model: "mock-model",
		Choices: []model.Choice{{
			Message: model.Message{
				Role:      model.RoleAssistant,
				ToolCalls: toolCalls,
			},
		}},
	}
}

func TestHandleFunctionCalls_SequentialUsesMergedInvocationStateDelta(
	t *testing.T,
) {
	const agentName = "tester"
	loadTool := skilltool.NewLoadTool(nil)
	tools := map[string]tool.Tool{
		loadTool.Declaration().Name: loadTool,
	}
	inv := &agent.Invocation{
		AgentName: agentName,
		Session: &session.Session{
			State: session.StateMap{
				skillstate.LoadedOrderKey(agentName): []byte(
					`["a","b","c","d"]`,
				),
			},
		},
	}
	toolCalls := []model.ToolCall{
		newSkillLoadToolCall(t, "call-1", "a"),
		newSkillLoadToolCall(t, "call-2", "b"),
	}

	ev, err := NewFunctionCallResponseProcessor(
		false,
		nil,
	).handleFunctionCalls(
		context.Background(),
		inv,
		newToolCallResponseWithCalls(toolCalls),
		tools,
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Equal(
		t,
		`["c","d","a","b"]`,
		string(ev.StateDelta[skillstate.LoadedOrderKey(agentName)]),
	)
}

func TestHandleFunctionCalls_ParallelUsesMergedInvocationStateDelta(
	t *testing.T,
) {
	const agentName = "tester"
	loadTool := &delayedLoadTool{
		LoadTool: skilltool.NewLoadTool(nil),
		delays: map[string]time.Duration{
			"a": 50 * time.Millisecond,
		},
	}
	tools := map[string]tool.Tool{
		loadTool.Declaration().Name: loadTool,
	}
	inv := &agent.Invocation{
		AgentName: agentName,
		Session: &session.Session{
			State: session.StateMap{
				skillstate.LoadedOrderKey(agentName): []byte(
					`["a","b","c","d"]`,
				),
			},
		},
	}
	toolCalls := []model.ToolCall{
		newSkillLoadToolCall(t, "call-1", "a"),
		newSkillLoadToolCall(t, "call-2", "b"),
	}

	ev, err := NewFunctionCallResponseProcessor(
		true,
		nil,
	).handleFunctionCalls(
		context.Background(),
		inv,
		newToolCallResponseWithCalls(toolCalls),
		tools,
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Equal(
		t,
		`["c","d","a","b"]`,
		string(ev.StateDelta[skillstate.LoadedOrderKey(agentName)]),
	)
}

func TestExecuteToolCall(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	// Prepare invocation with a parent agent that has a sub-agent named weather-agent.
	inv := &agent.Invocation{
		AgentName: "weather-agent",
	}

	// Prepare tools: only transfer tool is exposed, no weather-agent tool.
	tools := map[string]tool.Tool{
		"weather-agent": &mockCallableTool{
			declaration: &tool.Declaration{Name: "weather-agent", Description: "get weather"},
			callFn: func(_ context.Context, args []byte) (any, error) {
				return "Tokyo'weather is good", nil
			},
		},
	}

	// Original tool call uses sub-agent name directly.
	originalArgs := []byte(`{"message":"What's the weather like in Tokyo?"}`)
	pc := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "weather-agent",
			Arguments: originalArgs,
		},
	}

	execution, err := p.executeToolCall(
		ctx, inv, pc, tools, 0, nil,
	)
	choices := execution.choices
	res, _ := json.Marshal("Tokyo'weather is good")
	require.NoError(t, err)
	require.Len(t, choices, 1)
	assert.Equal(t, string(res), choices[0].Message.Content)
}

func TestExecuteToolCall_StreamableFinalStateOnlyResultSkipsNullToolMessage(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{
		InvocationID: "inv-state-only",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "final",
			Arguments: []byte(`{}`),
		},
	}
	tools := map[string]tool.Tool{
		"final": &finalResultStreamTool{
			name:       "final",
			stateDelta: map[string][]byte{"final": []byte(`"ok"`)},
		},
	}
	eventCh := make(chan *event.Event, 4)
	execution, err := p.executeToolCall(
		ctx,
		inv,
		tc,
		tools,
		0,
		eventCh,
	)
	choices := execution.choices
	require.NoError(t, err)
	require.Len(t, choices, 1)
	require.Equal(t, model.RoleTool, choices[0].Message.Role)
	require.Equal(t, tc.ID, choices[0].Message.ToolID)
	require.Equal(t, "null", choices[0].Message.Content)
	first := <-eventCh
	require.NotNil(t, first)
	require.True(t, first.IsPartial)
	require.Equal(t, "line-1", first.Choices[0].Delta.Content)
	second := <-eventCh
	require.NotNil(t, second)
	require.True(t, second.IsPartial)
	require.Equal(t, []byte(`"ok"`), second.StateDelta["final"])
	select {
	case evt := <-eventCh:
		require.Failf(t, "unexpected tool message event", "%#v", evt)
	default:
	}
}

func TestExecuteToolCall_ToolResultMessagesCallback_Nil_NoOverride(t *testing.T) {
	ctx := context.Background()

	resultValue := map[string]any{"value": 42}
	tools := map[string]tool.Tool{
		"echo": &mockCallableTool{
			declaration: &tool.Declaration{Name: "echo", Description: "echo tool"},
			callFn: func(_ context.Context, args []byte) (any, error) {
				return resultValue, nil
			},
		},
	}

	callbacks := tool.NewCallbacks()
	var called bool
	callbacks.RegisterToolResultMessages(func(ctx context.Context, in *tool.ToolResultMessagesInput) (any, error) {
		called = true
		return nil, nil // explicit "no override"
	})

	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{AgentName: "echo-agent"}

	pc := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "echo",
			Arguments: []byte(`{}`),
		},
	}

	execution, err := p.executeToolCall(
		ctx, inv, pc, tools, 0, nil,
	)
	choices := execution.choices
	require.NoError(t, err)
	require.True(t, called, "ToolResultMessages callback should be invoked")
	require.Len(t, choices, 1)

	wantBytes, err := json.Marshal(resultValue)
	require.NoError(t, err)
	assert.Equal(t, model.RoleTool, choices[0].Message.Role)
	assert.Equal(t, pc.ID, choices[0].Message.ToolID)
	assert.Equal(t, "echo", choices[0].Message.ToolName)
	assert.Equal(t, string(wantBytes), choices[0].Message.Content)
}

func TestProcessResponse_ToolResultMessagesNoAttachmentBudgetByDefault(
	t *testing.T,
) {
	ctx := context.Background()

	tools := map[string]tool.Tool{
		"first": &mockCallableTool{
			declaration: &tool.Declaration{Name: "first"},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return map[string]any{"ok": true}, nil
			},
		},
		"second": &mockCallableTool{
			declaration: &tool.Declaration{Name: "second"},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return map[string]any{"ok": true}, nil
			},
		},
	}

	var grants []int
	callbacks := tool.NewCallbacks()
	callbacks.RegisterToolResultMessages(func(
		ctx context.Context,
		_ *tool.ToolResultMessagesInput,
	) (any, error) {
		grants = append(
			grants,
			tool.ReserveToolResultAttachments(ctx, 4),
		)
		return nil, nil
	})

	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{
		InvocationID: "inv-1",
		AgentName:    "echo-agent",
	}
	req := &model.Request{Tools: tools}
	rsp := &model.Response{
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{
					{
						ID: "call-1",
						Function: model.FunctionDefinitionParam{
							Name:      "first",
							Arguments: []byte(`{}`),
						},
					},
					{
						ID: "call-2",
						Function: model.FunctionDefinitionParam{
							Name:      "second",
							Arguments: []byte(`{}`),
						},
					},
				},
			},
		}},
	}
	ch := make(chan *event.Event, 1)

	p.ProcessResponse(ctx, inv, req, rsp, ch)

	require.Equal(t, []int{4, 4}, grants)
	select {
	case <-ch:
	default:
		t.Fatal("expected merged tool response event")
	}
}

func TestProcessResponse_ToolResultMessagesShareAttachmentBudget(
	t *testing.T,
) {
	ctx := context.Background()

	tools := map[string]tool.Tool{
		"first": &mockCallableTool{
			declaration: &tool.Declaration{Name: "first"},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return map[string]any{"ok": true}, nil
			},
		},
		"second": &mockCallableTool{
			declaration: &tool.Declaration{Name: "second"},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return map[string]any{"ok": true}, nil
			},
		},
	}

	var grants []int
	callbacks := tool.NewCallbacks()
	callbacks.RegisterToolResultMessages(func(
		ctx context.Context,
		_ *tool.ToolResultMessagesInput,
	) (any, error) {
		grants = append(
			grants,
			tool.ReserveToolResultAttachments(ctx, 4),
		)
		return nil, nil
	})

	p := NewFunctionCallResponseProcessor(
		false,
		callbacks,
		WithToolResultAttachmentBudget(6),
	)
	inv := &agent.Invocation{
		InvocationID: "inv-1",
		AgentName:    "echo-agent",
	}
	req := &model.Request{Tools: tools}
	rsp := &model.Response{
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{
					{
						ID: "call-1",
						Function: model.FunctionDefinitionParam{
							Name:      "first",
							Arguments: []byte(`{}`),
						},
					},
					{
						ID: "call-2",
						Function: model.FunctionDefinitionParam{
							Name:      "second",
							Arguments: []byte(`{}`),
						},
					},
				},
			},
		}},
	}
	ch := make(chan *event.Event, 1)

	p.ProcessResponse(ctx, inv, req, rsp, ch)

	require.Equal(t, []int{4, 2}, grants)
	select {
	case <-ch:
	default:
		t.Fatal("expected merged tool response event")
	}
}

func TestProcessResponse_ToolResultMessagesBudgetIsPerPass(
	t *testing.T,
) {
	ctx := tool.WithToolResultAttachmentBudget(context.Background(), 1)
	require.Equal(t, 1, tool.ReserveToolResultAttachments(ctx, 1))

	tools := map[string]tool.Tool{
		"first": &mockCallableTool{
			declaration: &tool.Declaration{Name: "first"},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return map[string]any{"ok": true}, nil
			},
		},
		"second": &mockCallableTool{
			declaration: &tool.Declaration{Name: "second"},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return map[string]any{"ok": true}, nil
			},
		},
	}

	var grants []int
	callbacks := tool.NewCallbacks()
	callbacks.RegisterToolResultMessages(func(
		ctx context.Context,
		_ *tool.ToolResultMessagesInput,
	) (any, error) {
		grants = append(
			grants,
			tool.ReserveToolResultAttachments(ctx, 4),
		)
		return nil, nil
	})

	p := NewFunctionCallResponseProcessor(
		false,
		callbacks,
		WithToolResultAttachmentBudget(6),
	)
	inv := &agent.Invocation{
		InvocationID: "inv-1",
		AgentName:    "echo-agent",
	}
	req := &model.Request{Tools: tools}
	rsp := &model.Response{
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{
					{
						ID: "call-1",
						Function: model.FunctionDefinitionParam{
							Name:      "first",
							Arguments: []byte(`{}`),
						},
					},
					{
						ID: "call-2",
						Function: model.FunctionDefinitionParam{
							Name:      "second",
							Arguments: []byte(`{}`),
						},
					},
				},
			},
		}},
	}
	ch := make(chan *event.Event, 1)

	p.ProcessResponse(ctx, inv, req, rsp, ch)

	require.Equal(t, []int{4, 2}, grants)
	require.Equal(t, 0, tool.ReserveToolResultAttachments(ctx, 1))
	select {
	case <-ch:
	default:
		t.Fatal("expected merged tool response event")
	}
}

func TestProcessResponse_ToolExecutionDoesNotInheritAttachmentBudget(
	t *testing.T,
) {
	ctx := context.Background()

	var callGrant int
	tools := map[string]tool.Tool{
		"media": &mockCallableTool{
			declaration: &tool.Declaration{Name: "media"},
			callFn: func(ctx context.Context, _ []byte) (any, error) {
				callGrant = tool.ReserveToolResultAttachments(ctx, 2)
				return map[string]any{"ok": true}, nil
			},
		},
	}

	var callbackGrant int
	callbacks := tool.NewCallbacks()
	callbacks.RegisterToolResultMessages(func(
		ctx context.Context,
		_ *tool.ToolResultMessagesInput,
	) (any, error) {
		callbackGrant = tool.ReserveToolResultAttachments(ctx, 2)
		return nil, nil
	})

	p := NewFunctionCallResponseProcessor(
		false,
		callbacks,
		WithToolResultAttachmentBudget(1),
	)
	inv := &agent.Invocation{
		InvocationID: "inv-1",
		AgentName:    "echo-agent",
	}
	req := &model.Request{Tools: tools}
	rsp := &model.Response{
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID: "call-1",
					Function: model.FunctionDefinitionParam{
						Name:      "media",
						Arguments: []byte(`{}`),
					},
				}},
			},
		}},
	}
	ch := make(chan *event.Event, 1)

	p.ProcessResponse(ctx, inv, req, rsp, ch)

	require.Equal(t, 2, callGrant)
	require.Equal(t, 1, callbackGrant)
	select {
	case <-ch:
	default:
		t.Fatal("expected merged tool response event")
	}
}

func TestProcessResponse_ParallelToolResultMessagesShareAttachmentBudget(
	t *testing.T,
) {
	ctx := context.Background()

	tools := map[string]tool.Tool{
		"first": &mockCallableTool{
			declaration: &tool.Declaration{Name: "first"},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return map[string]any{"ok": true}, nil
			},
		},
		"second": &mockCallableTool{
			declaration: &tool.Declaration{Name: "second"},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return map[string]any{"ok": true}, nil
			},
		},
	}

	var total atomic.Int64
	callbacks := tool.NewCallbacks()
	callbacks.RegisterToolResultMessages(func(
		ctx context.Context,
		_ *tool.ToolResultMessagesInput,
	) (any, error) {
		granted := tool.ReserveToolResultAttachments(ctx, 4)
		total.Add(int64(granted))
		return nil, nil
	})

	p := NewFunctionCallResponseProcessor(
		true,
		callbacks,
		WithToolResultAttachmentBudget(6),
	)
	inv := &agent.Invocation{
		InvocationID: "inv-1",
		AgentName:    "echo-agent",
	}
	req := &model.Request{Tools: tools}
	rsp := &model.Response{
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{
					{
						ID: "call-1",
						Function: model.FunctionDefinitionParam{
							Name:      "first",
							Arguments: []byte(`{}`),
						},
					},
					{
						ID: "call-2",
						Function: model.FunctionDefinitionParam{
							Name:      "second",
							Arguments: []byte(`{}`),
						},
					},
				},
			},
		}},
	}
	ch := make(chan *event.Event, 1)

	p.ProcessResponse(ctx, inv, req, rsp, ch)

	require.Equal(t, int64(6), total.Load())
	select {
	case <-ch:
	default:
		t.Fatal("expected merged tool response event")
	}
}

func TestExecuteToolCall_ToolResultMessagesCallback_OverrideWithSingleMessage(t *testing.T) {
	ctx := context.Background()

	tools := map[string]tool.Tool{
		"echo": &mockCallableTool{
			declaration: &tool.Declaration{Name: "echo", Description: "echo tool"},
			callFn: func(_ context.Context, args []byte) (any, error) {
				return "unused", nil
			},
		},
	}

	callbacks := tool.NewCallbacks()
	callbacks.RegisterToolResultMessages(func(ctx context.Context, in *tool.ToolResultMessagesInput) (any, error) {
		return model.Message{
			Role:    model.RoleUser,
			Content: "from-callback",
			ToolID:  in.ToolCallID,
		}, nil
	})

	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{AgentName: "echo-agent"}

	pc := model.ToolCall{
		ID: "call-2",
		Function: model.FunctionDefinitionParam{
			Name:      "echo",
			Arguments: []byte(`{}`),
		},
	}

	execution, err := p.executeToolCall(
		ctx, inv, pc, tools, 0, nil,
	)
	choices := execution.choices
	require.NoError(t, err)
	require.Len(t, choices, 1)

	msg := choices[0].Message
	assert.Equal(t, model.RoleUser, msg.Role)
	assert.Equal(t, "from-callback", msg.Content)
	assert.Equal(t, pc.ID, msg.ToolID)
}

func TestExecuteToolCall_ToolResultMessagesCallback_OverrideWithMultipleMessages(t *testing.T) {
	ctx := context.Background()

	tools := map[string]tool.Tool{
		"echo": &mockCallableTool{
			declaration: &tool.Declaration{Name: "echo", Description: "echo tool"},
			callFn: func(_ context.Context, args []byte) (any, error) {
				return "unused", nil
			},
		},
	}

	callbacks := tool.NewCallbacks()
	callbacks.RegisterToolResultMessages(func(ctx context.Context, in *tool.ToolResultMessagesInput) (any, error) {
		return []model.Message{
			{
				Role:    model.RoleTool,
				Content: `{"ok":true}`,
				ToolID:  in.ToolCallID,
			},
			{
				Role:    model.RoleUser,
				Content: "second-message",
			},
		}, nil
	})

	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{AgentName: "echo-agent"}

	pc := model.ToolCall{
		ID: "call-3",
		Function: model.FunctionDefinitionParam{
			Name:      "echo",
			Arguments: []byte(`{}`),
		},
	}

	execution, err := p.executeToolCall(
		ctx, inv, pc, tools, 0, nil,
	)
	choices := execution.choices
	require.NoError(t, err)
	require.Len(t, choices, 2)

	assert.Equal(t, model.RoleTool, choices[0].Message.Role)
	assert.Equal(t, pc.ID, choices[0].Message.ToolID)
	assert.Equal(t, "echo", choices[0].Message.ToolName)
	assert.Equal(t, `{"ok":true}`, choices[0].Message.Content)

	assert.Equal(t, model.RoleUser, choices[1].Message.Role)
	assert.Equal(t, "second-message", choices[1].Message.Content)
}

func TestExecuteToolCall_ToolResultMessagesCallback_Error(t *testing.T) {
	ctx := context.Background()

	tools := map[string]tool.Tool{
		"error-tool": &mockCallableTool{
			declaration: &tool.Declaration{Name: "error-tool", Description: "error-tool"},
			callFn: func(_ context.Context, args []byte) (any, error) {
				return map[string]any{"ok": true}, nil
			},
		},
	}

	callbacks := tool.NewCallbacks()
	callbacks.RegisterToolResultMessages(func(ctx context.Context, in *tool.ToolResultMessagesInput) (any, error) {
		return nil, fmt.Errorf("callback failure")
	})

	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{AgentName: "error-agent"}

	tc := model.ToolCall{
		ID: "call-error",
		Function: model.FunctionDefinitionParam{
			Name:      "error-tool",
			Arguments: []byte(`{}`),
		},
	}

	execution, err := p.executeToolCall(
		ctx, inv, tc, tools, 0, nil,
	)
	require.Error(t, err)
	require.True(t, execution.shouldIgnoreError)
	require.Nil(t, execution.choices)
	assert.Contains(t, err.Error(), "tool callback error")
}

func TestExecuteToolCall_ToolResultMessagesCallback_Panic(t *testing.T) {
	ctx := context.Background()

	tools := map[string]tool.Tool{
		"panic-tool": &mockCallableTool{
			declaration: &tool.Declaration{
				Name:        "panic-tool",
				Description: "panic-tool",
			},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return map[string]any{"ok": true}, nil
			},
		},
	}

	callbacks := tool.NewCallbacks()
	callbacks.RegisterToolResultMessages(func(
		_ context.Context,
		_ *tool.ToolResultMessagesInput,
	) (any, error) {
		panic("boom")
	})

	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{AgentName: "panic-agent"}

	tc := model.ToolCall{
		ID: "call-panic",
		Function: model.FunctionDefinitionParam{
			Name:      "panic-tool",
			Arguments: []byte(`{}`),
		},
	}

	const panicErrStage = "tool result messages callback panic"
	var err error
	var execution toolCallExecution
	require.NotPanics(t, func() {
		execution, err = p.executeToolCall(
			ctx,
			inv,
			tc,
			tools,
			0,
			nil,
		)
	})
	require.Error(t, err)
	require.True(t, execution.shouldIgnoreError)
	assert.Contains(t, err.Error(), "tool callback error")
	assert.Contains(t, err.Error(), panicErrStage)
}

func TestExecuteToolCall_ToolResultMessagesCallback_UnsupportedReturnType(t *testing.T) {
	ctx := context.Background()

	resultValue := map[string]any{"value": 1}
	tools := map[string]tool.Tool{
		"echo": &mockCallableTool{
			declaration: &tool.Declaration{Name: "echo", Description: "echo tool"},
			callFn: func(_ context.Context, args []byte) (any, error) {
				return resultValue, nil
			},
		},
	}

	callbacks := tool.NewCallbacks()
	// Return a type that applyToolResultMessagesCallback does not understand.
	callbacks.RegisterToolResultMessages(func(ctx context.Context, in *tool.ToolResultMessagesInput) (any, error) {
		return struct{ Unsupported string }{Unsupported: "value"}, nil
	})

	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{AgentName: "echo-agent"}

	tc := model.ToolCall{
		ID: "call-unsupported",
		Function: model.FunctionDefinitionParam{
			Name:      "echo",
			Arguments: []byte(`{}`),
		},
	}

	execution, err := p.executeToolCall(
		ctx, inv, tc, tools, 0, nil,
	)
	require.NoError(t, err)
	require.True(t, execution.shouldIgnoreError)
	require.Len(t, execution.choices, 1)

	wantBytes, err := json.Marshal(resultValue)
	require.NoError(t, err)
	assert.Equal(t, model.RoleTool, execution.choices[0].Message.Role)
	assert.Equal(t, string(wantBytes), execution.choices[0].Message.Content)
}

func TestAfterToolMessagesHook_ReplacesToolResultMessages(t *testing.T) {
	req := &model.Request{Messages: []model.Message{
		model.NewUserMessage("look up data"),
	}}
	toolCalls := []model.ToolCall{{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "lookup",
			Arguments: []byte(`{"q":"data"}`),
		},
	}}
	llmResponse := &model.Response{Choices: []model.Choice{{
		Message: model.Message{
			Role:      model.RoleAssistant,
			ToolCalls: toolCalls,
		},
	}}}
	toolEvent := event.NewResponseEvent("inv-1", "agent", &model.Response{
		Object: model.ObjectTypeToolResponse,
		Choices: []model.Choice{{
			Index:   7,
			Message: model.NewToolMessage("call-1", "lookup", "raw result"),
		}},
	})

	var sawMessages []model.Message
	mgr := plugin.MustNewManager(afterToolMessagesTestPlugin{
		hook: func(ctx context.Context, args *plugin.AfterToolMessagesArgs) (*plugin.AfterToolMessagesResult, error) {
			require.Len(t, args.Messages, 3)
			require.Len(t, args.ToolCalls, 1)
			require.Equal(t, "lookup", args.ToolCalls[0].Function.Name)
			require.Equal(t, "raw result", args.ToolResultMessages[0].Content)
			sawMessages = append([]model.Message(nil), args.Messages...)
			msg := args.ToolResultMessages[0]
			msg.Content = "summary result_ref=refs/node.md"
			return &plugin.AfterToolMessagesResult{
				ToolResultMessages: []model.Message{msg},
			}, nil
		},
	})
	inv := &agent.Invocation{InvocationID: "inv-1", AgentName: "agent", Plugins: mgr}
	p := NewFunctionCallResponseProcessor(false, nil)

	err := p.applyAfterToolMessagesHooks(
		context.Background(),
		inv,
		req,
		llmResponse,
		toolEvent,
	)
	require.NoError(t, err)
	require.Len(t, sawMessages, 3)
	require.Len(t, toolEvent.Response.Choices, 1)
	assert.Equal(t, 7, toolEvent.Response.Choices[0].Index)
	assert.Equal(t, "call-1", toolEvent.Response.Choices[0].Message.ToolID)
	assert.Equal(t, "summary result_ref=refs/node.md", toolEvent.Response.Choices[0].Message.Content)
}

func TestAfterToolMessagesHook_RejectsInvalidReplacement(t *testing.T) {
	llmResponse := &model.Response{Choices: []model.Choice{{
		Message: model.Message{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{{
				ID:       "call-1",
				Function: model.FunctionDefinitionParam{Name: "lookup"},
			}},
		},
	}}}
	toolEvent := event.NewResponseEvent("inv-1", "agent", &model.Response{
		Object: model.ObjectTypeToolResponse,
		Choices: []model.Choice{{
			Message: model.NewToolMessage("call-1", "lookup", "raw result"),
		}},
	})
	mgr := plugin.MustNewManager(afterToolMessagesTestPlugin{
		hook: func(ctx context.Context, args *plugin.AfterToolMessagesArgs) (*plugin.AfterToolMessagesResult, error) {
			return &plugin.AfterToolMessagesResult{
				ToolResultMessages: []model.Message{model.NewAssistantMessage("bad")},
			}, nil
		},
	})
	inv := &agent.Invocation{InvocationID: "inv-1", AgentName: "agent", Plugins: mgr}
	p := NewFunctionCallResponseProcessor(false, nil)

	err := p.applyAfterToolMessagesHooks(
		context.Background(),
		inv,
		&model.Request{},
		llmResponse,
		toolEvent,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing tool id")
	assert.Equal(t, "raw result", toolEvent.Response.Choices[0].Message.Content)
}

func TestAfterToolMessagesHook_SkipsMinimalToolPlaceholder(t *testing.T) {
	toolCall := model.ToolCall{
		ID: "call-empty",
		Function: model.FunctionDefinitionParam{
			Name: "noop",
		},
	}
	llmResponse := &model.Response{Choices: []model.Choice{{
		Message: model.Message{
			Role:      model.RoleAssistant,
			ToolCalls: []model.ToolCall{toolCall},
		},
	}}}
	toolEvent := event.NewResponseEvent("inv-1", "agent", &model.Response{
		Object:  model.ObjectTypeToolResponse,
		Choices: []model.Choice{newMinimalToolChoice(toolCall, 0)},
	})
	called := false
	mgr := plugin.MustNewManager(afterToolMessagesTestPlugin{
		hook: func(context.Context, *plugin.AfterToolMessagesArgs) (*plugin.AfterToolMessagesResult, error) {
			called = true
			return nil, nil
		},
	})
	inv := &agent.Invocation{InvocationID: "inv-1", AgentName: "agent", Plugins: mgr}
	p := NewFunctionCallResponseProcessor(false, nil)

	err := p.applyAfterToolMessagesHooks(
		context.Background(),
		inv,
		&model.Request{},
		llmResponse,
		toolEvent,
	)
	require.NoError(t, err)
	assert.False(t, called)
}

func TestPerToolCallResultEventsParallelEmitAsCompleted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	const stateKey = "winner"
	tools := map[string]tool.Tool{
		"slow": &mockInvocationStateDeltaTool{
			declaration: &tool.Declaration{Name: "slow"},
			callFn: func(ctx context.Context, _ []byte) (any, error) {
				close(slowStarted)
				select {
				case <-releaseSlow:
					return "slow-result", nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
			delta: map[string][]byte{stateKey: []byte("slow")},
		},
		"fast": &mockInvocationStateDeltaTool{
			declaration: &tool.Declaration{Name: "fast"},
			callFn: func(context.Context, []byte) (any, error) {
				<-slowStarted
				return "fast-result", nil
			},
			delta: map[string][]byte{stateKey: []byte("fast")},
		},
	}
	toolCalls := []model.ToolCall{
		{
			ID: "call-slow",
			Function: model.FunctionDefinitionParam{
				Name:      "slow",
				Arguments: []byte(`{}`),
			},
		},
		{
			ID: "call-fast",
			Function: model.FunctionDefinitionParam{
				Name:      "fast",
				Arguments: []byte(`{}`),
			},
		},
	}
	req := &model.Request{
		Messages: []model.Message{model.NewUserMessage("run tools")},
		Tools:    tools,
	}
	rsp := newToolCallResponseWithCalls(toolCalls)

	var afterToolIDs []string
	mgr := plugin.MustNewManager(afterToolMessagesTestPlugin{
		hook: func(
			_ context.Context,
			args *plugin.AfterToolMessagesArgs,
		) (*plugin.AfterToolMessagesResult, error) {
			if len(args.ToolResultMessages) != 1 || len(args.Messages) != 3 {
				return nil, fmt.Errorf(
					"unexpected after-tool view sizes: results=%d messages=%d",
					len(args.ToolResultMessages),
					len(args.Messages),
				)
			}
			msg := args.ToolResultMessages[0]
			afterToolIDs = append(afterToolIDs, msg.ToolID)
			msg.Content = "after:" + msg.Content
			return &plugin.AfterToolMessagesResult{
				ToolResultMessages: []model.Message{msg},
			}, nil
		},
	})
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-per-call-parallel"),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "tester"}),
		agent.WithInvocationPlugins(mgr),
		agent.WithInvocationRunOptions(agent.RunOptions{
			ToolResultEventPerCallEnabled: true,
		}),
	)
	var attachmentGrants atomic.Int64
	callbacks := tool.NewCallbacks()
	callbacks.RegisterToolResultMessages(func(
		ctx context.Context,
		_ *tool.ToolResultMessagesInput,
	) (any, error) {
		attachmentGrants.Add(int64(
			tool.ReserveToolResultAttachments(ctx, 1),
		))
		return nil, nil
	})
	var postStateValues []string
	p := NewFunctionCallResponseProcessor(
		true,
		callbacks,
		WithToolResultAttachmentBudget(1),
		WithPostToolResultHook(func(
			_ context.Context,
			_ *agent.Invocation,
			ev *event.Event,
		) {
			if ev == nil {
				return
			}
			ev.Response.Choices[0].Message.Content = "post"
			stateValue := string(ev.StateDelta[stateKey])
			postStateValues = append(postStateValues, stateValue)
			if ev.StateDelta == nil {
				ev.StateDelta = make(map[string][]byte)
			}
			ev.StateDelta["post:"+stateValue] = []byte("ran")
		}),
	)
	eventChan := make(chan *event.Event, len(toolCalls)+1)
	type outcome struct {
		event *event.Event
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		evt, err := p.handleFunctionCallsAndSendEventWithRequest(
			ctx,
			inv,
			req,
			rsp,
			eventChan,
		)
		done <- outcome{event: evt, err: err}
	}()

	first := <-eventChan
	require.NotNil(t, first)
	require.Len(t, first.Response.Choices, 1)
	assert.Equal(t, "call-fast", first.Response.Choices[0].Message.ToolID)
	assert.Contains(t, first.Response.Choices[0].Message.Content, "after:")
	assert.NotEqual(t, "post", first.Response.Choices[0].Message.Content)
	assert.Empty(t, first.StateDelta)
	assert.True(t, first.RequiresCompletion)
	require.True(t, toolresultround.HasMarker(first))
	require.True(t, toolresultround.IsIncomplete(first))

	close(releaseSlow)
	second := <-eventChan
	require.NotNil(t, second)
	require.Len(t, second.Response.Choices, 1)
	assert.Equal(t, "call-slow", second.Response.Choices[0].Message.ToolID)
	assert.NotEqual(t, "post", second.Response.Choices[0].Message.Content)
	assert.Equal(t, []byte("fast"), second.StateDelta[stateKey])
	assert.Equal(t, []byte("ran"), second.StateDelta["post:slow"])
	assert.Equal(t, []byte("ran"), second.StateDelta["post:fast"])
	assert.NotEqual(t, first.ID, second.ID)
	require.True(t, toolresultround.HasMarker(second))
	require.False(t, toolresultround.IsIncomplete(second))

	result := <-done
	require.NoError(t, result.err)
	require.NotNil(t, result.event)
	assert.Equal(t, second.ID, result.event.ID)
	assert.Equal(t, []string{"call-fast", "call-slow"}, afterToolIDs)
	assert.Equal(t, []string{"slow", "fast"}, postStateValues)
	assert.Equal(t, int64(1), attachmentGrants.Load())
	select {
	case extra := <-eventChan:
		t.Fatalf("unexpected merged or duplicate tool result event: %+v", extra)
	default:
	}
}

func TestPerToolCallResultEventsSequentialEmitBeforeNextToolCompletes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	secondStarted := make(chan struct{})
	releaseSecond := make(chan struct{})
	tools := map[string]tool.Tool{
		"first": &skipSummCallableTool{
			declaration: &tool.Declaration{Name: "first"},
			result:      "first-result",
			skip:        true,
		},
		"second": &mockCallableTool{
			declaration: &tool.Declaration{Name: "second"},
			callFn: func(ctx context.Context, _ []byte) (any, error) {
				close(secondStarted)
				select {
				case <-releaseSecond:
					return "second-result", nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
		},
	}
	toolCalls := []model.ToolCall{
		{ID: "call-first", Function: model.FunctionDefinitionParam{Name: "first"}},
		{ID: "call-second", Function: model.FunctionDefinitionParam{Name: "second"}},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-per-call-sequential"),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "tester"}),
		agent.WithInvocationRunOptions(agent.RunOptions{
			ToolResultEventPerCallEnabled: true,
		}),
	)
	p := NewFunctionCallResponseProcessor(false, nil)
	eventChan := make(chan *event.Event, len(toolCalls))
	done := make(chan error, 1)
	go func() {
		_, err := p.handleFunctionCallsAndSendEventWithRequest(
			ctx,
			inv,
			&model.Request{Tools: tools},
			newToolCallResponseWithCalls(toolCalls),
			eventChan,
		)
		done <- err
	}()

	first := <-eventChan
	require.Len(t, first.Response.Choices, 1)
	assert.Equal(t, "call-first", first.Response.Choices[0].Message.ToolID)
	require.True(t, toolresultround.HasMarker(first))
	require.True(t, toolresultround.IsIncomplete(first))
	require.Nil(t, first.Actions)
	select {
	case <-secondStarted:
	case <-ctx.Done():
		t.Fatal("second tool did not start")
	}
	select {
	case <-done:
		t.Fatal("tool batch returned before the second tool completed")
	default:
	}

	close(releaseSecond)
	second := <-eventChan
	require.Len(t, second.Response.Choices, 1)
	assert.Equal(t, "call-second", second.Response.Choices[0].Message.ToolID)
	require.True(t, toolresultround.HasMarker(second))
	require.False(t, toolresultround.IsIncomplete(second))
	require.NotNil(t, second.Actions)
	require.True(t, second.Actions.SkipSummarization)
	require.NoError(t, <-done)
}

func TestPerToolCallResultEventsOrdinaryErrorDoesNotCancelSiblings(t *testing.T) {
	tools := map[string]tool.Tool{
		"bad": &mockCallableTool{
			declaration: &tool.Declaration{Name: "bad"},
			callFn: func(context.Context, []byte) (any, error) {
				return nil, errors.New("ordinary failure")
			},
		},
		"good": &mockCallableTool{
			declaration: &tool.Declaration{Name: "good"},
			callFn: func(context.Context, []byte) (any, error) {
				return "ok", nil
			},
		},
	}
	toolCalls := []model.ToolCall{
		{ID: "call-bad", Function: model.FunctionDefinitionParam{Name: "bad"}},
		{ID: "call-good", Function: model.FunctionDefinitionParam{Name: "good"}},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-per-call-error"),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "tester"}),
		agent.WithInvocationRunOptions(agent.RunOptions{
			ToolResultEventPerCallEnabled: true,
		}),
	)
	eventChan := make(chan *event.Event, 3)
	last, err := NewFunctionCallResponseProcessor(
		true,
		nil,
	).handleFunctionCallsAndSendEventWithRequest(
		context.Background(),
		inv,
		&model.Request{Tools: tools},
		newToolCallResponseWithCalls(toolCalls),
		eventChan,
	)
	require.NoError(t, err)
	require.NotNil(t, last)
	require.Len(t, eventChan, 2)

	results := make(map[string]string, 2)
	for i := 0; i < 2; i++ {
		evt := <-eventChan
		require.Equal(t, model.ObjectTypeToolResponse, evt.Object)
		require.Len(t, evt.Response.Choices, 1)
		msg := evt.Response.Choices[0].Message
		results[msg.ToolID] = msg.Content
	}
	assert.Contains(t, results["call-bad"], "ordinary failure")
	assert.NotEmpty(t, results["call-good"])
}

func newStopErrorFirstToolRound(
	stateKey string,
) (map[string]tool.Tool, []model.ToolCall) {
	goodStarted := make(chan struct{})
	tools := map[string]tool.Tool{
		"good": &mockInvocationStateDeltaTool{
			declaration: &tool.Declaration{Name: "good"},
			callFn: func(ctx context.Context, _ []byte) (any, error) {
				close(goodStarted)
				// Returning only after cancellation guarantees stop is reported first.
				<-ctx.Done()
				return "good", nil
			},
			delta: map[string][]byte{stateKey: []byte("good")},
		},
		"stop": &mockCallableTool{
			declaration: &tool.Declaration{Name: "stop"},
			callFn: func(context.Context, []byte) (any, error) {
				<-goodStarted
				return nil, agent.NewStopError("stop batch")
			},
		},
	}
	return tools, []model.ToolCall{
		{ID: "call-good", Function: model.FunctionDefinitionParam{Name: "good"}},
		{ID: "call-stop", Function: model.FunctionDefinitionParam{Name: "stop"}},
	}
}

func TestPerToolCallResultEventsParallelStopErrorFirstKeepsLaterSiblingResult(
	t *testing.T,
) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	const stateKey = "completed"
	tools, toolCalls := newStopErrorFirstToolRound(stateKey)
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-per-call-stop"),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "tester"}),
		agent.WithInvocationRunOptions(agent.RunOptions{
			ToolResultEventPerCallEnabled: true,
		}),
	)
	eventChan := make(chan *event.Event, 3)
	done := make(chan error, 1)
	go func() {
		_, err := NewFunctionCallResponseProcessor(
			true,
			nil,
			WithPostToolResultHook(func(
				_ context.Context,
				_ *agent.Invocation,
				ev *event.Event,
			) {
				if ev.StateDelta == nil {
					ev.StateDelta = make(map[string][]byte)
				}
				ev.StateDelta["post"] = []byte("ran")
			}),
		).handleFunctionCallsAndSendEventWithRequest(
			ctx,
			inv,
			&model.Request{Tools: tools},
			newToolCallResponseWithCalls(toolCalls),
			eventChan,
		)
		done <- err
	}()

	completed := <-eventChan
	require.Equal(t, model.ObjectTypeToolResponse, completed.Object)
	require.Equal(t, []string{"call-good"}, completed.GetToolResultIDs())
	require.Empty(t, completed.StateDelta)
	require.True(t, toolresultround.IsIncomplete(completed))
	errEvent := <-eventChan
	require.Equal(t, model.ObjectTypeError, errEvent.Object)
	require.Equal(t, []byte("good"), errEvent.StateDelta[stateKey])
	require.Equal(t, []byte("ran"), errEvent.StateDelta["post"])
	require.True(t, toolresultround.IsIncomplete(errEvent))
	err := <-done
	require.Error(t, err)
	_, ok := agent.AsStopError(err)
	require.True(t, ok)
	select {
	case extra := <-eventChan:
		t.Fatalf("unexpected result after stop: %+v", extra)
	default:
	}
}

func TestPerToolCallResultEventsParallelStopErrorWinsAfterToolMessagesError(
	t *testing.T,
) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	hookErr := errors.New("after-tool hook failed")
	stopStarted := make(chan struct{})
	tools := map[string]tool.Tool{
		"fast": &mockCallableTool{
			declaration: &tool.Declaration{Name: "fast"},
			callFn: func(context.Context, []byte) (any, error) {
				return "ok", nil
			},
		},
		"stop": &mockCallableTool{
			declaration: &tool.Declaration{Name: "stop"},
			callFn: func(ctx context.Context, _ []byte) (any, error) {
				close(stopStarted)
				<-ctx.Done()
				return nil, agent.NewStopError("late stop")
			},
		},
	}
	toolCalls := []model.ToolCall{
		{ID: "call-fast", Function: model.FunctionDefinitionParam{Name: "fast"}},
		{ID: "call-stop", Function: model.FunctionDefinitionParam{Name: "stop"}},
	}
	mgr := plugin.MustNewManager(afterToolMessagesTestPlugin{
		hook: func(
			hookCtx context.Context,
			_ *plugin.AfterToolMessagesArgs,
		) (*plugin.AfterToolMessagesResult, error) {
			select {
			case <-stopStarted:
			case <-hookCtx.Done():
				return nil, hookCtx.Err()
			}
			return nil, hookErr
		},
	})
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-per-call-stop-hook-error"),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "tester"}),
		agent.WithInvocationPlugins(mgr),
		agent.WithInvocationRunOptions(agent.RunOptions{
			ToolResultEventPerCallEnabled: true,
		}),
	)
	eventChan := make(chan *event.Event, 1)
	_, err := NewFunctionCallResponseProcessor(
		true,
		nil,
	).handleFunctionCallsAndSendEventWithRequest(
		ctx,
		inv,
		&model.Request{Tools: tools},
		newToolCallResponseWithCalls(toolCalls),
		eventChan,
	)
	stopErr, ok := agent.AsStopError(err)
	require.True(t, ok)
	require.Equal(t, "late stop", stopErr.Error())
	require.Len(t, eventChan, 1)
	require.Equal(t, model.ObjectTypeError, (<-eventChan).Object)
}

func TestPerToolCallResultEventsSequentialStopErrorCarriesCompletedState(
	t *testing.T,
) {
	const stateKey = "completed"
	tools := map[string]tool.Tool{
		"good": &mockInvocationStateDeltaTool{
			declaration: &tool.Declaration{Name: "good"},
			callFn: func(context.Context, []byte) (any, error) {
				return "ok", nil
			},
			delta: map[string][]byte{stateKey: []byte("good")},
		},
		"stop": &mockCallableTool{
			declaration: &tool.Declaration{Name: "stop"},
			callFn: func(context.Context, []byte) (any, error) {
				return nil, agent.NewStopError("stop batch")
			},
		},
	}
	toolCalls := []model.ToolCall{
		{ID: "call-good", Function: model.FunctionDefinitionParam{Name: "good"}},
		{ID: "call-stop", Function: model.FunctionDefinitionParam{Name: "stop"}},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-per-call-sequential-stop"),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "tester"}),
		agent.WithInvocationRunOptions(agent.RunOptions{
			ToolResultEventPerCallEnabled: true,
		}),
	)
	eventChan := make(chan *event.Event, 3)
	_, err := NewFunctionCallResponseProcessor(
		false,
		nil,
	).handleFunctionCallsAndSendEventWithRequest(
		context.Background(),
		inv,
		&model.Request{Tools: tools},
		newToolCallResponseWithCalls(toolCalls),
		eventChan,
	)
	require.Error(t, err)
	_, ok := agent.AsStopError(err)
	require.True(t, ok)
	require.Len(t, eventChan, 2)

	completed := <-eventChan
	require.Equal(t, []string{"call-good"}, completed.GetToolResultIDs())
	require.Empty(t, completed.StateDelta)
	errEvent := <-eventChan
	require.Equal(t, model.ObjectTypeError, errEvent.Object)
	require.Equal(t, []byte("good"), errEvent.StateDelta[stateKey])
}

func TestPerToolCallResultEventsParallelCancellationKeepsReadyState(
	t *testing.T,
) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var callsReturned sync.WaitGroup
	callsReturned.Add(2)
	tools := make(map[string]tool.Tool, 2)
	toolCalls := make([]model.ToolCall, 0, 2)
	for i := 0; i < 2; i++ {
		name := fmt.Sprintf("tool-%d", i)
		callID := fmt.Sprintf("call-%d", i)
		stateKey := fmt.Sprintf("state-%d", i)
		tools[name] = &mockInvocationStateDeltaTool{
			declaration: &tool.Declaration{Name: name},
			callFn: func(context.Context, []byte) (any, error) {
				defer callsReturned.Done()
				return name, nil
			},
			delta: map[string][]byte{stateKey: []byte(name)},
		}
		toolCalls = append(toolCalls, model.ToolCall{
			ID: callID,
			Function: model.FunctionDefinitionParam{
				Name: name,
			},
		})
	}

	sess := session.NewSession("app", "user", "parallel-cancelled-round")
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-per-call-parallel-cancel"),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "tester"}),
		agent.WithInvocationSession(sess),
		agent.WithInvocationRunOptions(agent.RunOptions{
			ToolResultEventPerCallEnabled: true,
		}),
	)
	persisted := make(chan *event.Event, 1)
	appender.Attach(inv, func(_ context.Context, ev *event.Event) error {
		sess.UpdateUserSession(ev)
		persisted <- ev
		return nil
	})
	defer appender.Clear(inv)

	eventChan := make(chan *event.Event)
	done := make(chan error, 1)
	go func() {
		_, err := NewFunctionCallResponseProcessor(
			true,
			nil,
		).handleFunctionCallsAndSendEventWithRequest(
			ctx,
			inv,
			&model.Request{Tools: tools},
			newToolCallResponseWithCalls(toolCalls),
			eventChan,
		)
		done <- err
	}()

	allCallsReturned := make(chan struct{})
	go func() {
		callsReturned.Wait()
		close(allCallsReturned)
	}()
	select {
	case <-allCallsReturned:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for tools to return")
	}

	first := <-eventChan
	require.True(t, first.IsToolResultResponse())
	cancel()

	require.ErrorIs(t, <-done, context.Canceled)
	select {
	case errEvent := <-persisted:
		require.Equal(t, model.ObjectTypeError, errEvent.Object)
		for i := 0; i < 2; i++ {
			name := fmt.Sprintf("tool-%d", i)
			require.Equal(
				t,
				[]byte(name),
				errEvent.StateDelta[fmt.Sprintf("state-%d", i)],
			)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for detached state persistence")
	}
}

func TestPerToolCallResultEventsCanceledBeforeFirstResultPersistsRoundMarker(
	t *testing.T,
) {
	ctx, cancel := context.WithCancel(context.Background())
	hookErr := errors.New("after-tool hook failed")
	mgr := plugin.MustNewManager(afterToolMessagesTestPlugin{
		hook: func(
			context.Context,
			*plugin.AfterToolMessagesArgs,
		) (*plugin.AfterToolMessagesResult, error) {
			cancel()
			return nil, hookErr
		},
	})
	t.Cleanup(func() {
		require.NoError(t, mgr.Close(context.Background()))
	})
	tools := map[string]tool.Tool{
		"first": &mockCallableTool{
			declaration: &tool.Declaration{Name: "first"},
			callFn: func(context.Context, []byte) (any, error) {
				return "first-result", nil
			},
		},
		"second": &mockCallableTool{
			declaration: &tool.Declaration{Name: "second"},
			callFn: func(context.Context, []byte) (any, error) {
				return "second-result", nil
			},
		},
	}
	toolCalls := []model.ToolCall{
		{ID: "call-first", Function: model.FunctionDefinitionParam{Name: "first"}},
		{ID: "call-second", Function: model.FunctionDefinitionParam{Name: "second"}},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-per-call-canceled-before-result"),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "tester"}),
		agent.WithInvocationPlugins(mgr),
		agent.WithInvocationRunOptions(agent.RunOptions{
			ToolResultEventPerCallEnabled: true,
		}),
	)
	var persisted *event.Event
	appender.Attach(inv, func(appendCtx context.Context, ev *event.Event) error {
		require.NoError(t, appendCtx.Err())
		persisted = ev
		return nil
	})
	t.Cleanup(func() {
		appender.Clear(inv)
	})
	eventChan := make(chan *event.Event, 1)

	_, err := NewFunctionCallResponseProcessor(
		false,
		nil,
	).handleFunctionCallsAndSendEventWithRequest(
		ctx,
		inv,
		&model.Request{Tools: tools},
		newToolCallResponseWithCalls(toolCalls),
		eventChan,
	)

	require.ErrorIs(t, err, hookErr)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.NotNil(t, persisted)
	require.True(t, persisted.IsError())
	require.True(t, toolresultround.IsIncomplete(persisted))
	require.Empty(t, persisted.StateDelta)
	select {
	case emitted := <-eventChan:
		t.Fatalf("unexpected event after cancellation: %+v", emitted)
	default:
	}
}

func TestPerToolCallResultEventsKeepLongRunnerBatchOnLegacyPath(t *testing.T) {
	longRunning := &mockLongRunningTool{
		mockTool:      &mockTool{name: "long"},
		isLongRunning: true,
	}
	tools := map[string]tool.Tool{
		"long": longRunning,
		"fast": &mockCallableTool{
			declaration: &tool.Declaration{Name: "fast"},
			callFn: func(context.Context, []byte) (any, error) {
				return "ok", nil
			},
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationRunOptions(agent.RunOptions{
			ToolResultEventPerCallEnabled: true,
		}),
	)
	rsp := newToolCallResponseWithCalls([]model.ToolCall{
		{ID: "call-long", Function: model.FunctionDefinitionParam{Name: "long"}},
		{ID: "call-fast", Function: model.FunctionDefinitionParam{Name: "fast"}},
	})
	assert.False(t, NewFunctionCallResponseProcessor(
		true,
		nil,
	).shouldEmitToolResultEventPerToolCall(
		context.Background(),
		inv,
		rsp,
		tools,
	))
}

func TestPerToolCallResultEventsKeepMappedDeferredTransferOnLegacyPath(t *testing.T) {
	tools := map[string]tool.Tool{
		transfer.TransferToolName: &mockTransferTool{
			name: transfer.TransferToolName,
		},
		"fast": &mockCallableTool{
			declaration: &tool.Declaration{Name: "fast"},
			callFn: func(context.Context, []byte) (any, error) {
				return "ok", nil
			},
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&mockTransferAgent{
			subAgents: []agent.Agent{&mockTransferSubAgent{
				info: &mockTransferAgentInfo{name: "child"},
			}},
		}),
		agent.WithInvocationRunOptions(agent.RunOptions{
			ToolResultEventPerCallEnabled: true,
			ToolExecutionFilter: tool.NewExcludeToolNamesFilter(
				transfer.TransferToolName,
			),
		}),
	)
	rsp := newToolCallResponseWithCalls([]model.ToolCall{
		{ID: "call-child", Function: model.FunctionDefinitionParam{Name: "child"}},
		{ID: "call-fast", Function: model.FunctionDefinitionParam{Name: "fast"}},
	})

	assert.False(t, NewFunctionCallResponseProcessor(
		true,
		nil,
	).shouldEmitToolResultEventPerToolCall(
		context.Background(),
		inv,
		rsp,
		tools,
	))
}

func TestPerToolCallResultEventsSingleCallFallsBackAndUnknownCallsRemainEligible(
	t *testing.T,
) {
	inv := agent.NewInvocation(
		agent.WithInvocationRunOptions(agent.RunOptions{
			ToolResultEventPerCallEnabled: true,
		}),
	)
	p := NewFunctionCallResponseProcessor(true, nil)
	knownTool := &mockCallableTool{
		declaration: &tool.Declaration{Name: "known"},
	}

	assert.False(t, p.shouldEmitToolResultEventPerToolCall(
		context.Background(),
		inv,
		newToolCallResponseWithCalls([]model.ToolCall{{
			ID:       "call-known",
			Function: model.FunctionDefinitionParam{Name: "known"},
		}}),
		map[string]tool.Tool{"known": knownTool},
	))
	assert.True(t, p.shouldEmitToolResultEventPerToolCall(
		context.Background(),
		inv,
		newToolCallResponseWithCalls([]model.ToolCall{
			{
				ID:       "call-unknown-1",
				Function: model.FunctionDefinitionParam{Name: "unknown-1"},
			},
			{
				ID:       "call-unknown-2",
				Function: model.FunctionDefinitionParam{Name: "unknown-2"},
			},
		}),
		nil,
	))
}

func TestCloneToolResultForStateFinalizationDetachesNestedEventData(
	t *testing.T,
) {
	text := "original text"
	toolCallIndex := 3
	finishReason := "tool_calls"
	original := &event.Event{
		ID:        "tool-result",
		Version:   1,
		Branch:    "branch",
		FilterKey: "filter",
		ParentMetadata: &event.ParentInvocationMetadata{
			TriggerType: agent.TriggerTypeToolCall,
			TriggerID:   "parent-call",
			TriggerName: "parent-tool",
		},
		Response: &model.Response{Choices: []model.Choice{{
			Message: model.Message{
				ContentParts: []model.ContentPart{{
					Type:       model.ContentTypeText,
					Text:       &text,
					Image:      &model.Image{Data: []byte{1}},
					Audio:      &model.Audio{Data: []byte{2}},
					File:       &model.File{Data: []byte{3}},
					ContentRef: &model.ContentRef{ArtifactRef: "artifact://result@1"},
				}},
				ToolCalls: []model.ToolCall{{
					ID:    "nested-call",
					Index: &toolCallIndex,
					Function: model.FunctionDefinitionParam{
						Arguments: []byte(`{"value":"original"}`),
					},
					ExtraFields: map[string]any{
						"metadata": map[string]any{
							"value": "original",
						},
					},
				}},
			},
			FinishReason: &finishReason,
		}}},
	}

	cloned := cloneToolResultForStateFinalization(toolResult{
		event: original,
	}).event
	require.NotNil(t, cloned)
	require.NotSame(t, original, cloned)
	require.Equal(t, original.ID, cloned.ID)
	require.Equal(t, original.Version, cloned.Version)
	require.Equal(t, original.FilterKey, cloned.FilterKey)

	cloned.ParentMetadata.TriggerID = "changed"
	*cloned.Choices[0].FinishReason = "changed"
	clonedPart := &cloned.Choices[0].Message.ContentParts[0]
	*clonedPart.Text = "changed"
	clonedPart.Image.Data[0] = 9
	clonedPart.Audio.Data[0] = 9
	clonedPart.File.Data[0] = 9
	clonedPart.ContentRef.ArtifactRef = "artifact://changed@1"
	nestedCall := &cloned.Choices[0].Message.ToolCalls[0]
	nestedCall.Function.Arguments[0] = '['
	*nestedCall.Index = 9
	nestedCall.ExtraFields["metadata"].(map[string]any)["value"] = "changed"

	originalPart := original.Choices[0].Message.ContentParts[0]
	require.Equal(t, "parent-call", original.ParentMetadata.TriggerID)
	require.Equal(t, "tool_calls", *original.Choices[0].FinishReason)
	require.Equal(t, "original text", *originalPart.Text)
	require.Equal(t, []byte{1}, originalPart.Image.Data)
	require.Equal(t, []byte{2}, originalPart.Audio.Data)
	require.Equal(t, []byte{3}, originalPart.File.Data)
	require.Equal(t, "artifact://result@1", originalPart.ContentRef.ArtifactRef)
	require.Equal(
		t,
		`{"value":"original"}`,
		string(original.Choices[0].Message.ToolCalls[0].Function.Arguments),
	)
	require.Equal(t, 3, *original.Choices[0].Message.ToolCalls[0].Index)
	require.Equal(
		t,
		"original",
		original.Choices[0].Message.ToolCalls[0].
			ExtraFields["metadata"].(map[string]any)["value"],
	)

	withoutResponse := cloneToolResultForStateFinalization(toolResult{
		event: &event.Event{ID: "without-response"},
	}).event
	require.NotNil(t, withoutResponse)
	require.Nil(t, withoutResponse.Response)
}

func TestReplacementToolChoices_PreservesOriginalOrder(t *testing.T) {
	finishReason := "tool_calls"
	choices, err := replacementToolChoices(
		[]model.Choice{
			{Index: 10, Message: model.NewToolMessage("call-1", "lookup", "raw 1"), FinishReason: &finishReason},
			{Index: 11, Message: model.NewToolMessage("call-2", "lookup", "raw 2"), FinishReason: &finishReason},
		},
		[]model.Message{
			model.NewToolMessage("call-2", "lookup", "summary 2"),
			model.NewToolMessage("call-1", "lookup", "summary 1"),
		},
	)
	require.NoError(t, err)
	require.Len(t, choices, 2)
	assert.Equal(t, 10, choices[0].Index)
	assert.Same(t, &finishReason, choices[0].FinishReason)
	assert.Equal(t, "call-1", choices[0].Message.ToolID)
	assert.Equal(t, "summary 1", choices[0].Message.Content)
	assert.Equal(t, 11, choices[1].Index)
	assert.Same(t, &finishReason, choices[1].FinishReason)
	assert.Equal(t, "call-2", choices[1].Message.ToolID)
	assert.Equal(t, "summary 2", choices[1].Message.Content)
}

func TestAfterToolMessagesHelpers_EdgeCases(t *testing.T) {
	assert.Nil(t, toolResultMessagesFromEvent(nil))
	assert.Nil(t, toolResultMessagesFromEvent(&event.Event{}))

	toolEvent := event.NewResponseEvent("inv", "agent", &model.Response{
		Object: model.ObjectTypeToolResponse,
		Choices: []model.Choice{
			{Message: model.Message{Role: model.RoleTool, ToolID: "empty"}},
			{Delta: model.NewToolMessage("call-delta", "lookup", "delta payload")},
			{Message: model.NewToolMessage("call-message", "lookup", "message payload")},
		},
	})
	messages := toolResultMessagesFromEvent(toolEvent)
	require.Len(t, messages, 2)
	assert.Equal(t, "call-delta", messages[0].ToolID)
	assert.Equal(t, "call-message", messages[1].ToolID)

	msg, ok := assistantMessageFromToolCallResponse(nil)
	assert.False(t, ok)
	assert.Empty(t, msg)
	msg, ok = assistantMessageFromToolCallResponse(&model.Response{})
	assert.False(t, ok)
	assert.Empty(t, msg)
	msg, ok = assistantMessageFromToolCallResponse(&model.Response{Choices: []model.Choice{{
		Message: model.NewAssistantMessage("assistant payload"),
	}}})
	assert.True(t, ok)
	assert.Equal(t, "assistant payload", msg.Content)
	msg, ok = assistantMessageFromToolCallResponse(&model.Response{Choices: []model.Choice{{
		Delta: model.Message{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{{
				ID:       "call-1",
				Function: model.FunctionDefinitionParam{Name: "lookup"},
			}},
		},
	}}})
	assert.True(t, ok)
	assert.Len(t, msg.ToolCalls, 1)
	msg, ok = assistantMessageFromToolCallResponse(&model.Response{Choices: []model.Choice{{}}})
	assert.False(t, ok)
	assert.Empty(t, msg)

	assert.Nil(t, toolCallsFromResponse(nil))
	assert.Nil(t, toolCallsFromResponse(&model.Response{}))
	assert.Nil(t, toolCallsFromResponse(&model.Response{Choices: []model.Choice{{}}}))
	calls := toolCallsFromResponse(&model.Response{Choices: []model.Choice{{
		Delta: model.Message{ToolCalls: []model.ToolCall{{
			ID:       "call-delta",
			Function: model.FunctionDefinitionParam{Name: "lookup"},
		}}},
	}}})
	require.Len(t, calls, 1)
	assert.Equal(t, "call-delta", calls[0].ID)

	_, err := replacementToolChoices(nil, []model.Message{model.NewToolMessage("call-1", "lookup", "summary")})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "original tool result messages are empty")
	_, err = replacementToolChoices(
		[]model.Choice{{Message: model.NewToolMessage("call-1", "lookup", "raw")}},
		[]model.Message{
			model.NewToolMessage("call-1", "lookup", "summary"),
			model.NewToolMessage("call-2", "lookup", "summary"),
		},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "replacement count")
	_, err = replacementToolChoices(
		[]model.Choice{{Message: model.NewToolMessage("call-1", "lookup", "raw")}},
		[]model.Message{{Role: model.RoleTool, Content: "missing id"}},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing tool id")
	_, err = replacementToolChoices(
		[]model.Choice{{Message: model.NewToolMessage("call-1", "lookup", "raw")}},
		[]model.Message{{Role: model.RoleAssistant, ToolID: "call-1", Content: "summary"}},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must use role")
	_, err = replacementToolChoices(
		[]model.Choice{
			{Message: model.NewToolMessage("call-1", "lookup", "raw")},
			{Message: model.NewToolMessage("call-2", "lookup", "raw")},
		},
		[]model.Message{
			model.NewToolMessage("call-1", "lookup", "summary"),
			model.NewToolMessage("call-1", "lookup", "summary again"),
		},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate tool id")
	_, err = replacementToolChoices(
		[]model.Choice{{Message: model.NewToolMessage("call-1", "lookup", "raw")}},
		[]model.Message{model.NewToolMessage("call-2", "lookup", "summary")},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "replacement missing tool id")

	updated := replaceChoiceToolMessage(model.Choice{}, model.NewToolMessage("call-new", "lookup", "summary"))
	assert.Equal(t, "call-new", updated.Message.ToolID)
	assert.Equal(t, "summary", updated.Message.Content)
	index := toolChoiceIndexByID([]model.Choice{
		{Index: 4, Delta: model.NewToolMessage("call-delta", "lookup", "raw")},
		{Index: 5, Message: model.Message{Role: model.RoleAssistant}},
	})
	assert.Equal(t, 4, index["call-delta"])
	assert.Len(t, index, 1)
	assert.Nil(t, cloneModelMessages(nil))
	cloned := cloneModelMessages([]model.Message{model.NewUserMessage("hello")})
	require.Len(t, cloned, 1)
	assert.Equal(t, "hello", cloned[0].Content)
}

func TestExecuteToolCallsInParallel(t *testing.T) {
	tools := map[string]tool.Tool{
		"func-1": &mockCallableTool{
			declaration: &tool.Declaration{Name: "func-1", Description: "func-1"},
			callFn: func(_ context.Context, args []byte) (any, error) {
				return "func-1 result", nil
			},
		},

		"func-2": &mockCallableTool{
			declaration: &tool.Declaration{Name: "func-2", Description: "func-2"},
			callFn: func(_ context.Context, args []byte) (any, error) {
				return "func-2 result", nil
			},
		},
	}
	inv := &agent.Invocation{}
	toolCalls := []model.ToolCall{
		{
			ID: "call-1",
			Function: model.FunctionDefinitionParam{
				Name:      "func-1",
				Arguments: []byte(`{}`),
			},
		},
		{
			ID: "call-2",
			Function: model.FunctionDefinitionParam{
				Name:      "func-2",
				Arguments: []byte(`{}`),
			},
		},
	}
	response := &model.Response{
		Choices: []model.Choice{
			{
				Index: 0,
				Message: model.Message{
					ToolCalls: toolCalls,
				},
			},
		},
	}
	ctx := context.Background()
	evt, _, err := NewFunctionCallResponseProcessor(true, nil).executeToolCallsInParallel(ctx, inv, response,
		toolCalls, tools, nil)
	require.NoError(t, err)
	require.NotNil(t, evt.Choices)
	assert.Equal(t, 2, len(evt.Choices))
}

// TestFunctionCallResponseProcessor_ToolIterationLimitEmitsFlowError verifies
// that when the per-invocation MaxToolIterations limit is exceeded, the
// processor emits a flow_error response event and marks the invocation as
// ended without executing any tools.
func TestFunctionCallResponseProcessor_ToolIterationLimitEmitsFlowError(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	inv := &agent.Invocation{
		InvocationID:      "inv-limit",
		AgentName:         "test-agent",
		MaxToolIterations: 1,
	}

	// Simulate one prior iteration within the limit so that the next
	// tool-call response processed by the processor will overflow.
	firstExceeded := inv.IncToolIteration()
	require.False(t, firstExceeded, "first iteration should not exceed limit")

	// Build a minimal tool-call response so IsToolCallResponse() returns true.
	rsp := &model.Response{
		Choices: []model.Choice{
			{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{
						{
							ID:   "call-1",
							Type: "function",
							Function: model.FunctionDefinitionParam{
								Name:      "dummy-tool",
								Arguments: []byte(`{}`),
							},
						},
					},
				},
			},
		},
	}

	eventChan := make(chan *event.Event, 1)

	p.ProcessResponse(ctx, inv, &model.Request{}, rsp, eventChan)

	select {
	case evt := <-eventChan:
		require.NotNil(t, evt.Response, "expected response event")
		require.NotNil(t, evt.Response.Error, "expected error in response")
		require.Equal(t, model.ObjectTypeError, evt.Response.Object)
		require.Equal(t, model.ErrorTypeFlowError, evt.Response.Error.Type)
		require.Contains(t, evt.Response.Error.Message, "max tool iterations (1) exceeded")
	default:
		t.Fatalf("expected an event to be emitted when tool iteration limit is exceeded")
	}

	require.True(t, inv.EndInvocation, "invocation should be marked as ended")
}

func TestFunctionCallResponseProcessor_ToolCallBatchLimitRejectsBeforeExecution(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)
	var executions atomic.Int32
	tools := map[string]tool.Tool{
		"lookup": &mockCallableTool{
			declaration: &tool.Declaration{Name: "lookup"},
			callFn: func(context.Context, []byte) (any, error) {
				executions.Add(1)
				return "ok", nil
			},
		},
	}
	inv := &agent.Invocation{
		InvocationID:            "inv-batch-limit",
		AgentName:               "test-agent",
		MaxToolCallsPerResponse: 2,
	}
	rsp := &model.Response{
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{
					{ID: "call-1", Type: "function", Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte(`{}`)}},
					{ID: "call-2", Type: "function", Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte(`{}`)}},
				},
			},
		}},
	}
	rsp.Choices = append(rsp.Choices, model.Choice{
		Delta: model.Message{ToolCalls: []model.ToolCall{
			{ID: "call-3", Type: "function", Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte(`{}`)}},
		}},
	})
	eventChan := make(chan *event.Event, 1)

	p.ProcessResponse(ctx, inv, &model.Request{Tools: tools}, rsp, eventChan)

	require.Zero(t, executions.Load())
	require.True(t, inv.EndInvocation)
	select {
	case evt := <-eventChan:
		require.NotNil(t, evt.Response)
		require.NotNil(t, evt.Response.Error)
		require.Equal(t, model.ObjectTypeError, evt.Response.Object)
		require.Contains(t, evt.Response.Error.Message, "max tool calls per response (2) exceeded: got 3")
	default:
		t.Fatal("expected one bounded batch-limit error event")
	}
}

func TestFunctionCallResponseProcessor_ToolCallBatchLimitAllowsAtLimit(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)
	var executions atomic.Int32
	tools := map[string]tool.Tool{
		"lookup": &mockCallableTool{
			declaration: &tool.Declaration{Name: "lookup"},
			callFn: func(context.Context, []byte) (any, error) {
				executions.Add(1)
				return "ok", nil
			},
		},
	}
	inv := &agent.Invocation{
		InvocationID:            "inv-batch-limit-at",
		AgentName:               "test-agent",
		MaxToolCallsPerResponse: 2,
	}
	rsp := &model.Response{
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{
					{ID: "call-1", Type: "function", Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte(`{}`)}},
					{ID: "call-2", Type: "function", Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte(`{}`)}},
				},
			},
		}},
	}
	eventChan := make(chan *event.Event, 2)

	p.ProcessResponse(ctx, inv, &model.Request{Tools: tools}, rsp, eventChan)

	require.EqualValues(t, 2, executions.Load())
	require.False(t, inv.EndInvocation)
}

func TestFunctionCallResponseProcessor_SchedulesToolLimitFinalization(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)
	instruction := "finish using the tool result"
	inv := &agent.Invocation{
		InvocationID:      "inv-finalize",
		AgentName:         "test-agent",
		MaxToolIterations: 1,
	}
	calllimit.Configure(inv, nil, &instruction)
	var callCount atomic.Int32
	req := &model.Request{
		Tools: map[string]tool.Tool{
			"echo": &mockCallableTool{
				declaration: &tool.Declaration{Name: "echo"},
				callFn: func(context.Context, []byte) (any, error) {
					callCount.Add(1)
					return "result", nil
				},
			},
		},
	}
	rsp := &model.Response{
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   "call-1",
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      "echo",
						Arguments: []byte(`{}`),
					},
				}},
			},
		}},
	}
	eventChan := make(chan *event.Event, 2)

	p.ProcessResponse(ctx, inv, req, rsp, eventChan)

	require.Equal(t, int32(1), callCount.Load())
	require.False(t, inv.EndInvocation)
	select {
	case evt := <-eventChan:
		require.NotNil(t, evt.Response)
		require.True(t, evt.Response.IsToolResultResponse())
	default:
		t.Fatal("expected a tool result event")
	}
	got, ok := calllimit.ActivateForLLM(inv, false)
	require.True(t, ok)
	require.Equal(t, instruction, got)
}

func TestFunctionCallResponseProcessor_SchedulesToolLimitFinalizationOnError(
	t *testing.T,
) {
	ctx := context.Background()
	callbacks := tool.NewCallbacks()
	callbacks.RegisterToolResultMessages(func(
		context.Context,
		*tool.ToolResultMessagesInput,
	) (any, error) {
		return nil, errors.New("callback failure")
	})
	p := NewFunctionCallResponseProcessor(false, callbacks)
	instruction := "finish after the tool error"
	inv := &agent.Invocation{
		InvocationID:      "inv-finalize-error",
		AgentName:         "test-agent",
		MaxToolIterations: 1,
	}
	calllimit.Configure(inv, nil, &instruction)
	req := &model.Request{
		Tools: map[string]tool.Tool{
			"echo": &mockCallableTool{
				declaration: &tool.Declaration{Name: "echo"},
				callFn: func(context.Context, []byte) (any, error) {
					return "result", nil
				},
			},
		},
	}
	rsp := &model.Response{
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   "call-1",
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      "echo",
						Arguments: []byte(`{}`),
					},
				}},
			},
		}},
	}
	eventChan := make(chan *event.Event, 2)

	p.ProcessResponse(ctx, inv, req, rsp, eventChan)

	got, ok := calllimit.ActivateForLLM(inv, false)
	require.True(t, ok)
	require.Equal(t, instruction, got)
}

func TestFunctionCallResponseProcessor_RejectsToolCallDuringFinalization(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)
	instruction := ""
	inv := &agent.Invocation{
		InvocationID: "inv-finalizing",
		AgentName:    "test-agent",
		MaxLLMCalls:  1,
	}
	calllimit.Configure(inv, &instruction, nil)
	require.True(t, calllimit.RecordLLMCall(inv, inv.MaxLLMCalls))
	_, ok := calllimit.ActivateForLLM(inv, true)
	require.True(t, ok)
	var callCount atomic.Int32
	req := &model.Request{
		Tools: map[string]tool.Tool{
			"echo": &mockCallableTool{
				declaration: &tool.Declaration{Name: "echo"},
				callFn: func(context.Context, []byte) (any, error) {
					callCount.Add(1)
					return "result", nil
				},
			},
		},
	}
	rsp := &model.Response{
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   "call-1",
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      "echo",
						Arguments: []byte(`{}`),
					},
				}},
			},
		}},
	}
	eventChan := make(chan *event.Event, 1)

	p.ProcessResponse(ctx, inv, req, rsp, eventChan)

	require.Zero(t, callCount.Load())
	require.True(t, inv.EndInvocation)
	select {
	case evt := <-eventChan:
		require.NotNil(t, evt.Response)
		require.NotNil(t, evt.Response.Error)
		require.Equal(t, model.ErrorTypeFlowError, evt.Response.Error.Type)
		require.Contains(t, evt.Response.Error.Message, "disabled")
	default:
		t.Fatal("expected a flow error event")
	}
}

func TestFunctionCallResponseProcessor_ToolExecutionFilter_AllDeferred(
	t *testing.T,
) {
	const (
		toolName = "external_tool"
		callID   = "call-1"
	)

	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	inv := &agent.Invocation{
		InvocationID: "inv-defer-all",
		AgentName:    "test-agent",
		RunOptions: agent.RunOptions{
			ToolExecutionFilter: tool.NewExcludeToolNamesFilter(
				toolName,
			),
		},
	}

	req := &model.Request{
		Tools: map[string]tool.Tool{
			toolName: &mockTool{
				name:        toolName,
				shouldPanic: true,
			},
		},
	}
	rsp := &model.Response{
		Choices: []model.Choice{
			{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{
						{
							ID:   callID,
							Type: "function",
							Function: model.FunctionDefinitionParam{
								Name:      toolName,
								Arguments: []byte(`{}`),
							},
						},
					},
				},
			},
		},
	}
	ch := make(chan *event.Event, 1)

	p.ProcessResponse(ctx, inv, req, rsp, ch)

	select {
	case <-ch:
		t.Fatalf("unexpected tool response event")
	default:
	}
	require.True(t, inv.EndInvocation)
}

func TestFunctionCallResponseProcessor_WithExternalTools_AllDeferredDoesNotFinalize(
	t *testing.T,
) {
	const (
		toolName = "external_tool"
		callID   = "call-1"
	)

	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)
	var callCount atomic.Int32
	externalTool := &mockTool{
		name: toolName,
		callHook: func() {
			callCount.Add(1)
		},
	}

	inv := &agent.Invocation{
		InvocationID:      "inv-external-tool",
		AgentName:         "test-agent",
		MaxToolIterations: 1,
		RunOptions: agent.NewRunOptions(
			agent.WithExternalTools([]tool.Tool{externalTool}),
		),
	}
	instruction := "finish after the tool result"
	calllimit.Configure(inv, nil, &instruction)

	req := &model.Request{
		Tools: map[string]tool.Tool{
			toolName: externalTool,
		},
	}
	rsp := &model.Response{
		Choices: []model.Choice{
			{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{
						{
							ID:   callID,
							Type: "function",
							Function: model.FunctionDefinitionParam{
								Name:      toolName,
								Arguments: []byte(`{}`),
							},
						},
					},
				},
			},
		},
	}
	ch := make(chan *event.Event, 1)

	p.ProcessResponse(ctx, inv, req, rsp, ch)

	select {
	case <-ch:
		t.Fatalf("unexpected tool response event")
	default:
	}
	assert.Zero(t, callCount.Load())
	require.True(t, inv.EndInvocation)
	require.Equal(t, 1, inv.ToolIterationCount())
	_, finalizing := calllimit.ActivateForLLM(inv, false)
	require.False(t, finalizing)
}

func TestFunctionCallResponseProcessor_WithExternalTools_UnknownStops(
	t *testing.T,
) {
	const (
		externalToolName = "external_tool"
		unknownToolName  = "unknown_tool"
		externalCallID   = "call-external"
		unknownCallID    = "call-unknown"
	)

	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)
	var callCount atomic.Int32
	externalTool := &mockTool{
		name: externalToolName,
		callHook: func() {
			callCount.Add(1)
		},
	}
	inv := &agent.Invocation{
		InvocationID: "inv-external-tool-unknown",
		AgentName:    "test-agent",
		Model:        &mockModel{},
		RunOptions: agent.NewRunOptions(
			agent.WithExternalTools([]tool.Tool{externalTool}),
		),
	}
	req := &model.Request{
		Tools: map[string]tool.Tool{
			externalToolName: externalTool,
		},
	}
	rsp := &model.Response{
		Choices: []model.Choice{
			{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{
						{
							ID:   externalCallID,
							Type: "function",
							Function: model.FunctionDefinitionParam{
								Name:      externalToolName,
								Arguments: []byte(`{}`),
							},
						},
						{
							ID:   unknownCallID,
							Type: "function",
							Function: model.FunctionDefinitionParam{
								Name:      unknownToolName,
								Arguments: []byte(`{}`),
							},
						},
					},
				},
			},
		},
	}
	ch := make(chan *event.Event, 1)

	p.ProcessResponse(ctx, inv, req, rsp, ch)

	select {
	case ev := <-ch:
		require.NotNil(t, ev.Response)
		require.Len(t, ev.Response.Choices, 1)
		msg := ev.Response.Choices[0].Message
		require.Equal(t, model.RoleTool, msg.Role)
		require.Equal(t, unknownCallID, msg.ToolID)
	case <-time.After(time.Second):
		t.Fatalf("expected a tool error response event")
	}
	assert.Zero(t, callCount.Load())
	require.True(t, inv.EndInvocation)
}

func TestFunctionCallResponseProcessor_WaitsForToolResponseCompletion(
	t *testing.T,
) {
	const (
		toolName = "echo"
		callID   = "call-1"
	)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	sess := session.NewSession("app", "user", "session")
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "test-agent"}),
		agent.WithInvocationModel(&mockModel{}),
	)
	sess.UpdateUserSession(event.NewResponseEvent(
		inv.InvocationID,
		inv.AgentName,
		&model.Response{
			Done: false,
			Choices: []model.Choice{{
				Message: model.NewUserMessage(toolName),
			}},
		},
	))
	appender.Attach(inv, func(context.Context, *event.Event) error {
		return nil
	})

	req := &model.Request{
		Tools: map[string]tool.Tool{
			toolName: &mockCallableTool{
				declaration: &tool.Declaration{Name: toolName},
				callFn: func(context.Context, []byte) (any, error) {
					return "ok", nil
				},
			},
		},
	}
	rsp := &model.Response{
		Model: "mock-model",
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   callID,
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      toolName,
						Arguments: []byte(`{}`),
					},
				}},
			},
		}},
	}

	allowComplete := make(chan struct{})
	eventSeen := make(chan struct{})
	eventChan := make(chan *event.Event, 1)

	go func() {
		evt := <-eventChan
		require.NotNil(t, evt)
		require.True(t, evt.RequiresCompletion)
		sess.UpdateUserSession(evt)
		close(eventSeen)

		<-allowComplete
		completionID := agent.GetAppendEventNoticeKey(evt.ID)
		require.NoError(t, inv.NotifyCompletion(ctx, completionID))
	}()

	done := make(chan struct{})
	p := NewFunctionCallResponseProcessor(false, nil)
	go func() {
		p.ProcessResponse(ctx, inv, req, rsp, eventChan)
		close(done)
	}()

	select {
	case <-eventSeen:
	case <-ctx.Done():
		t.Fatalf("timeout waiting for tool.response event")
	}

	const noReturnWindow = 50 * time.Millisecond
	select {
	case <-done:
		t.Fatalf("ProcessResponse returned before completion")
	case <-time.After(noReturnWindow):
	}

	close(allowComplete)

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("timeout waiting for ProcessResponse to return")
	}
	require.Len(t, sess.Events, 2)
}

func TestFunctionCallResponseProcessor_NoWaitWithoutAppender(t *testing.T) {
	const (
		toolName = "echo"
		callID   = "call-1"
	)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{ID: "test-session"}),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "test-agent"}),
		agent.WithInvocationModel(&mockModel{}),
	)
	req := &model.Request{
		Tools: map[string]tool.Tool{
			toolName: &mockCallableTool{
				declaration: &tool.Declaration{Name: toolName},
				callFn: func(context.Context, []byte) (any, error) {
					return "ok", nil
				},
			},
		},
	}
	rsp := &model.Response{
		Model: "mock-model",
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   callID,
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      toolName,
						Arguments: []byte(`{}`),
					},
				}},
			},
		}},
	}

	eventChan := make(chan *event.Event, 1)
	done := make(chan struct{})
	p := NewFunctionCallResponseProcessor(false, nil)
	go func() {
		p.ProcessResponse(ctx, inv, req, rsp, eventChan)
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("timeout waiting for ProcessResponse to return")
	}

	select {
	case evt := <-eventChan:
		require.NotNil(t, evt)
		require.True(t, evt.RequiresCompletion)
	default:
		t.Fatalf("expected tool.response event to be emitted")
	}
}

func TestFunctionCallResponseProcessor_HandleFunctionCallsAndSendEvent_NilEvent(
	t *testing.T,
) {
	const (
		toolName = "echo"
		callID   = "call-1"
	)

	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&mockAgentWithTools{name: "test-agent"}),
		agent.WithInvocationModel(&mockModel{}),
		agent.WithInvocationRunOptions(agent.RunOptions{
			ToolExecutionFilter: tool.NewExcludeToolNamesFilter(
				toolName,
			),
		}),
	)

	tools := map[string]tool.Tool{
		toolName: &mockCallableTool{
			declaration: &tool.Declaration{Name: toolName},
			callFn: func(context.Context, []byte) (any, error) {
				return "ok", nil
			},
		},
	}

	rsp := &model.Response{
		Model: "mock-model",
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   callID,
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      toolName,
						Arguments: []byte(`{}`),
					},
				}},
			},
		}},
	}

	eventChan := make(chan *event.Event, 1)
	got, err := p.handleFunctionCallsAndSendEvent(
		ctx,
		inv,
		rsp,
		tools,
		eventChan,
	)
	require.NoError(t, err)
	require.Nil(t, got)

	select {
	case <-eventChan:
		t.Fatalf("unexpected tool.response event")
	default:
	}
}

func TestFunctionCallResponseProcessor_HandleFunctionCallsAndSendEvent_Canceled(
	t *testing.T,
) {
	const (
		toolName = "echo"
		callID   = "call-1"
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	p := NewFunctionCallResponseProcessor(false, nil)
	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{ID: "test-session"}),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "test-agent"}),
		agent.WithInvocationModel(&mockModel{}),
	)
	var appendCalls atomic.Int32
	appender.Attach(inv, func(context.Context, *event.Event) error {
		appendCalls.Add(1)
		return nil
	})

	tools := map[string]tool.Tool{
		toolName: &mockCallableTool{
			declaration: &tool.Declaration{Name: toolName},
			callFn: func(context.Context, []byte) (any, error) {
				return "ok", nil
			},
		},
	}

	rsp := &model.Response{
		Model: "mock-model",
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   callID,
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      toolName,
						Arguments: []byte(`{}`),
					},
				}},
			},
		}},
	}

	eventSeen := make(chan struct{})
	eventChan := make(chan *event.Event)
	go func() {
		defer close(eventSeen)
		evt := <-eventChan
		require.NotNil(t, evt)
		require.True(t, evt.RequiresCompletion)
		cancel()
	}()

	got, err := p.handleFunctionCallsAndSendEvent(
		ctx,
		inv,
		rsp,
		tools,
		eventChan,
	)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, got)

	select {
	case <-eventSeen:
	case <-time.After(time.Second):
		t.Fatalf("timeout waiting for tool.response event")
	}
	assert.Zero(t, appendCalls.Load())
}

func TestFunctionCallResponseProcessor_CanceledBeforeToolResponseEmit(
	t *testing.T,
) {
	const (
		toolName = "echo"
		callID   = "call-1"
	)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{ID: "test-session"}),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "test-agent"}),
		agent.WithInvocationModel(&mockModel{}),
	)
	var appendCalls atomic.Int32
	appender.Attach(inv, func(context.Context, *event.Event) error {
		appendCalls.Add(1)
		return nil
	})
	tools := map[string]tool.Tool{
		toolName: &mockCallableTool{
			declaration: &tool.Declaration{Name: toolName},
			callFn: func(context.Context, []byte) (any, error) {
				return "late evidence", nil
			},
		},
	}
	rsp := &model.Response{
		Model: "mock-model",
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   callID,
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      toolName,
						Arguments: []byte(`{}`),
					},
				}},
			},
		}},
	}
	eventChan := make(chan *event.Event, 1)

	got, err := NewFunctionCallResponseProcessor(
		false,
		nil,
	).handleFunctionCallsAndSendEvent(
		ctx,
		inv,
		rsp,
		tools,
		eventChan,
	)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, got)
	assert.Zero(t, appendCalls.Load())
	select {
	case <-eventChan:
		t.Fatalf("unexpected tool.response event after cancellation")
	default:
	}
}

func TestFunctionCallResponseProcessor_PersistsToolResponseAfterDeadline(
	t *testing.T,
) {
	const (
		toolName = "echo"
		callID   = "call-1"
	)
	type contextKey struct{}

	watchdogCtx, stopWatchdog := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopWatchdog()
	baseCtx := context.WithValue(watchdogCtx, contextKey{}, "value")
	ctx, cancel := context.WithCancel(baseCtx)
	defer cancel()
	ctx = controlledDeadlineContext{ctx}
	expire := cancel

	p := NewFunctionCallResponseProcessor(false, nil)
	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{ID: "test-session"}),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "test-agent"}),
		agent.WithInvocationModel(&mockModel{}),
	)
	appended := make(chan *event.Event, 1)
	var appendCalls atomic.Int32
	appender.Attach(inv, func(
		appendCtx context.Context,
		evt *event.Event,
	) error {
		appendCalls.Add(1)
		require.NoError(t, appendCtx.Err())
		require.Equal(t, "value", appendCtx.Value(contextKey{}))
		deadline, ok := appendCtx.Deadline()
		require.True(t, ok)
		require.LessOrEqual(
			t,
			time.Until(deadline),
			funcRespDeadlinePersistenceTimeout,
		)
		appended <- evt
		return nil
	})

	tools := map[string]tool.Tool{
		toolName: &mockCallableTool{
			declaration: &tool.Declaration{Name: toolName},
			callFn: func(callCtx context.Context, _ []byte) (any, error) {
				require.NoError(t, callCtx.Err())
				expire()
				<-callCtx.Done()
				return "late evidence", nil
			},
		},
	}
	rsp := &model.Response{
		Model: "mock-model",
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   callID,
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      toolName,
						Arguments: []byte(`{}`),
					},
				}},
			},
		}},
	}

	eventChan := make(chan *event.Event, 1)
	got, err := p.handleFunctionCallsAndSendEvent(
		ctx,
		inv,
		rsp,
		tools,
		eventChan,
	)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, got)

	select {
	case evt := <-appended:
		require.NotNil(t, evt)
		require.True(t, evt.RequiresCompletion)
		require.True(t, evt.IsToolResultResponse())
	default:
		t.Fatalf("tool.response event was not persisted after deadline")
	}
	require.Equal(t, int32(1), appendCalls.Load())
	select {
	case <-eventChan:
		t.Fatalf("tool.response event was emitted after deadline")
	default:
	}

	persistErr := errors.New("deadline persistence failed")
	var failedAppendCalls atomic.Int32
	appender.Attach(inv, func(context.Context, *event.Event) error {
		failedAppendCalls.Add(1)
		return persistErr
	})
	failedEventChan := make(chan *event.Event, 1)
	failedCtx, failedCancel := context.WithCancel(baseCtx)
	defer failedCancel()
	failedCtx = controlledDeadlineContext{failedCtx}
	expire = failedCancel
	got, err = p.handleFunctionCallsAndSendEvent(
		failedCtx,
		inv,
		rsp,
		tools,
		failedEventChan,
	)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, got)
	require.Equal(t, int32(1), failedAppendCalls.Load())
	select {
	case <-failedEventChan:
		t.Fatalf("failed persistence emitted tool.response after deadline")
	default:
	}
}

func TestPersistFunctionResponseAfterDeadline_UsesRoutedSessionService(
	t *testing.T,
) {
	ctx, cancel := context.WithDeadline(
		context.Background(),
		time.Now().Add(-time.Second),
	)
	defer cancel()

	service := sessioninmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, service.Close())
	})
	rootSess, err := service.CreateSession(
		context.Background(),
		session.Key{
			AppName:   "test-app",
			UserID:    "test-user",
			SessionID: "root-session",
		},
		nil,
	)
	require.NoError(t, err)
	targetSess, err := service.CreateSession(
		context.Background(),
		session.Key{
			AppName:   "test-app",
			UserID:    "test-user",
			SessionID: "target-session",
		},
		nil,
	)
	require.NoError(t, err)
	userEvent := event.NewResponseEvent(
		"user-invocation",
		"user",
		&model.Response{Choices: []model.Choice{{
			Message: model.NewUserMessage("question"),
		}}},
	)
	require.NoError(t, service.AppendEvent(
		context.Background(),
		targetSess,
		userEvent,
	))
	recordingService := &recordingSessionService{Service: service}
	pluginCalls := 0
	mgr := plugin.MustNewManager(&hookPlugin{
		name: "redact-routed-event",
		reg: func(r *plugin.Registry) {
			r.OnEvent(func(
				context.Context,
				*agent.Invocation,
				*event.Event,
			) (*event.Event, error) {
				pluginCalls++
				replacement := event.NewResponseEvent(
					"other-invocation",
					"test-agent",
					&model.Response{Choices: []model.Choice{{
						Message: model.NewToolMessage(
							"call-1",
							"echo",
							"[redacted]",
						),
					}}},
				)
				replacement.RequestID = "other-request"
				replacement.ParentInvocationID = "other-parent"
				replacement.Branch = "other-branch"
				replacement.FilterKey = "other-filter"
				return replacement, nil
			})
		},
	})
	inv := agent.NewInvocation(
		agent.WithInvocationSession(rootSess),
		agent.WithInvocationSessionService(recordingService),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "test-agent"}),
		agent.WithInvocationModel(&mockModel{}),
		agent.WithInvocationPlugins(mgr),
	)
	router := &fixedSessionEventRouter{sess: targetSess}
	sessionroute.AttachEventRouter(inv, router)
	evt := event.NewResponseEvent(
		inv.InvocationID,
		inv.AgentName,
		&model.Response{Choices: []model.Choice{{
			Message: model.Message{
				Role:     model.RoleTool,
				Content:  "late evidence",
				ToolID:   "call-1",
				ToolName: "echo",
			},
		}}},
	)
	agent.InjectIntoEvent(inv, evt)
	evt.ParentInvocationID = "parent-invocation"
	evt.Branch = "original-branch"
	evt.FilterKey = "original-filter"
	require.True(t, evt.IsToolResultResponse())
	require.True(t, evt.IsValidContent())
	require.False(t, evt.IsPartial)
	require.False(t, appender.IsAttached(inv))

	err = persistFunctionResponseAfterDeadline(ctx, inv, evt)
	require.NoError(t, err)
	require.Equal(t, 1, pluginCalls)
	require.Equal(t, int32(1), recordingService.appendCalls.Load())
	require.NotNil(t, router.routeEvt)
	require.Equal(t, evt.RequestID, router.routeEvt.RequestID)
	require.Equal(t, evt.InvocationID, router.routeEvt.InvocationID)
	require.Equal(t, evt.ParentInvocationID, router.routeEvt.ParentInvocationID)
	require.Equal(t, evt.Branch, router.routeEvt.Branch)
	require.Equal(t, evt.FilterKey, router.routeEvt.FilterKey)
	persisted, err := service.GetSession(
		context.Background(),
		session.Key{
			AppName:   targetSess.AppName,
			UserID:    targetSess.UserID,
			SessionID: targetSess.ID,
		},
	)
	require.NoError(t, err)
	require.Len(t, persisted.Events, 2)
	require.Equal(
		t,
		"[redacted]",
		persisted.Events[1].Response.Choices[0].Message.Content,
	)
	require.Equal(t, evt.InvocationID, persisted.Events[1].InvocationID)
	require.Equal(t, evt.Branch, persisted.Events[1].Branch)
}

func TestPersistFunctionResponseAfterDeadline_FallbacksAndErrors(
	t *testing.T,
) {
	ctx, cancel := context.WithDeadline(
		context.Background(),
		time.Now().Add(-time.Second),
	)
	defer cancel()
	t.Run("nil event", func(t *testing.T) {
		require.NoError(t, persistFunctionResponseAfterDeadline(
			ctx,
			nil,
			nil,
		))
	})
	evt := event.NewResponseEvent(
		"test-invocation",
		"test-agent",
		&model.Response{Choices: []model.Choice{{
			Message: model.Message{
				Role:     model.RoleTool,
				Content:  "late evidence",
				ToolID:   "call-1",
				ToolName: "echo",
			},
		}}},
	)

	t.Run("appender error", func(t *testing.T) {
		wantErr := errors.New("append failed")
		inv := agent.NewInvocation()
		appender.Attach(inv, func(context.Context, *event.Event) error {
			return wantErr
		})

		err := persistFunctionResponseAfterDeadline(ctx, inv, evt)
		require.ErrorIs(t, err, wantErr)
	})

	t.Run("session service unavailable", func(t *testing.T) {
		inv := agent.NewInvocation()

		err := persistFunctionResponseAfterDeadline(ctx, inv, evt)
		require.EqualError(
			t,
			err,
			"session service unavailable after deadline",
		)
	})

	service := sessioninmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, service.Close())
	})
	recordingService := &recordingSessionService{Service: service}

	t.Run("session unavailable", func(t *testing.T) {
		inv := agent.NewInvocation(
			agent.WithInvocationSessionService(recordingService),
		)

		err := persistFunctionResponseAfterDeadline(ctx, inv, evt)
		require.EqualError(t, err, "session unavailable after deadline")
	})

	t.Run("root session fallback", func(t *testing.T) {
		rootSess, err := service.CreateSession(
			context.Background(),
			session.Key{
				AppName:   "test-app",
				UserID:    "test-user",
				SessionID: "root-session",
			},
			nil,
		)
		require.NoError(t, err)
		inv := agent.NewInvocation(
			agent.WithInvocationSession(rootSess),
			agent.WithInvocationSessionService(recordingService),
		)
		agent.InjectIntoEvent(inv, evt)

		err = persistFunctionResponseAfterDeadline(ctx, inv, evt)
		require.NoError(t, err)
		require.Equal(t, int32(1), recordingService.appendCalls.Load())
		require.Same(t, rootSess, recordingService.appendSession.Load())
	})
}

func TestPersistFunctionResponseAfterDeadline_AppliesEventPlugins(
	t *testing.T,
) {
	ctx, cancel := context.WithDeadline(
		context.Background(),
		time.Now().Add(-time.Second),
	)
	defer cancel()

	var pluginCalls int
	mgr := plugin.MustNewManager(&hookPlugin{
		name: "redact-event",
		reg: func(r *plugin.Registry) {
			r.OnEvent(func(
				_ context.Context,
				_ *agent.Invocation,
				evt *event.Event,
			) (*event.Event, error) {
				pluginCalls++
				evt.ParentMetadata.TriggerType =
					event.TriggerTypeTransfer
				evt.ParentMetadata.TriggerID = "mutated-trigger"
				evt.ParentMetadata.TriggerName = "mutated-name"
				replacement := event.NewResponseEvent(
					"",
					"test-agent",
					&model.Response{Choices: []model.Choice{{
						Message: model.NewToolMessage(
							"call-1",
							"echo",
							"[redacted]",
						),
					}}},
				)
				replacement.RequestID = "other-request"
				replacement.InvocationID = "other-invocation"
				replacement.ParentInvocationID = "other-parent"
				replacement.Branch = "other-branch"
				replacement.FilterKey = "other-filter"
				replacement.ParentMetadata =
					&event.ParentInvocationMetadata{
						TriggerType: event.TriggerTypeTransfer,
						TriggerID:   "other-trigger",
						TriggerName: "other-trigger-name",
					}
				return replacement, nil
			})
		},
	})
	inv := &agent.Invocation{Plugins: mgr}
	var persisted *event.Event
	appender.Attach(inv, func(_ context.Context, evt *event.Event) error {
		persisted = evt
		return nil
	})
	original := event.NewResponseEvent(
		"test-invocation",
		"test-agent",
		&model.Response{Choices: []model.Choice{{
			Message: model.NewToolMessage(
				"call-1",
				"echo",
				"secret tool output",
			),
		}}},
	)
	original.RequestID = "request-1"
	original.ParentInvocationID = "parent-1"
	original.Branch = "branch-1"
	original.FilterKey = "filter-1"
	original.ParentMetadata = &event.ParentInvocationMetadata{
		TriggerType: event.TriggerTypeToolCall,
		TriggerID:   "call-1",
		TriggerName: "echo",
	}
	toolresultround.Mark(original, true)

	err := persistFunctionResponseAfterDeadline(ctx, inv, original)

	require.NoError(t, err)
	require.Equal(t, 1, pluginCalls)
	require.NotNil(t, persisted)
	require.Equal(t, "[redacted]", persisted.Response.Choices[0].Message.Content)
	require.Equal(t, original.RequestID, persisted.RequestID)
	require.Equal(t, original.InvocationID, persisted.InvocationID)
	require.Equal(t, original.ParentInvocationID, persisted.ParentInvocationID)
	require.NotSame(t, original.ParentMetadata, persisted.ParentMetadata)
	require.Equal(t, event.TriggerTypeToolCall,
		persisted.ParentMetadata.TriggerType)
	require.Equal(t, "call-1", persisted.ParentMetadata.TriggerID)
	require.Equal(t, "echo", persisted.ParentMetadata.TriggerName)
	require.Equal(t, "mutated-trigger", original.ParentMetadata.TriggerID)
	require.Equal(t, original.Branch, persisted.Branch)
	require.Equal(t, original.FilterKey, persisted.FilterKey)
	require.True(t, toolresultround.IsIncomplete(persisted))
}

func TestPersistFunctionResponseAfterDeadline_PluginFailurePersistsOriginal(
	t *testing.T,
) {
	ctx, cancel := context.WithDeadline(
		context.Background(),
		time.Now().Add(-time.Second),
	)
	defer cancel()

	service := sessioninmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, service.Close())
	})
	recordingService := &recordingSessionService{Service: service}
	key := session.Key{AppName: "test-app", UserID: "test-user", SessionID: "test-session"}
	sess, err := service.CreateSession(context.Background(), key, nil)
	require.NoError(t, err)
	// Session history starts at the first user message.
	userEvent := event.NewResponseEvent("test-invocation", "user", &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("question")}},
	})
	require.NoError(t, service.AppendEvent(context.Background(), sess, userEvent))

	for _, tc := range []struct {
		name           string
		attachAppender bool
		panicOnEvent   bool
	}{
		{name: "error/attached appender", attachAppender: true},
		{name: "error/session service fallback"},
		{name: "panic/attached appender", attachAppender: true, panicOnEvent: true},
		{name: "panic/session service fallback", panicOnEvent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pluginCalls int
			mgr := plugin.MustNewManager(&hookPlugin{
				name: "failing-redaction",
				reg: func(r *plugin.Registry) {
					r.OnEvent(func(context.Context, *agent.Invocation, *event.Event) (*event.Event, error) {
						pluginCalls++
						if tc.panicOnEvent {
							panic("redaction failed")
						}
						return nil, errors.New("redaction failed")
					})
				},
			})
			recordingService.appendCalls.Store(0)
			inv := agent.NewInvocation(
				agent.WithInvocationSession(sess),
				agent.WithInvocationSessionService(recordingService),
				agent.WithInvocationPlugins(mgr),
			)
			var appenderCalls atomic.Int32
			var appended *event.Event
			if tc.attachAppender {
				appender.Attach(inv, func(
					_ context.Context,
					evt *event.Event,
				) error {
					appenderCalls.Add(1)
					appended = evt
					return nil
				})
			}
			evt := event.NewResponseEvent(
				"test-invocation",
				"test-agent",
				&model.Response{Choices: []model.Choice{{
					Message: model.NewToolMessage(
						"call-1",
						"echo",
						"secret tool output",
					),
				}}},
			)

			err := persistFunctionResponseAfterDeadline(ctx, inv, evt)

			require.NoError(t, err)
			require.Equal(t, 1, pluginCalls)
			if tc.attachAppender {
				require.Equal(t, int32(1), appenderCalls.Load())
				require.Zero(t, recordingService.appendCalls.Load())
				require.Same(t, evt, appended)
				return
			}
			require.Zero(t, appenderCalls.Load())
			require.Equal(
				t,
				int32(1),
				recordingService.appendCalls.Load(),
			)
			persisted, err := service.GetSession(context.Background(), key)
			require.NoError(t, err)
			require.NotEmpty(t, persisted.Events)
			last := persisted.Events[len(persisted.Events)-1]
			require.Equal(t, evt.ID, last.ID)
			require.Len(t, last.Choices, 1)
			require.Equal(t, evt.Choices[0].Message, last.Choices[0].Message)
		})
	}
}
func TestFunctionCallResponseProcessor_HandleFunctionCallsAndSendEvent_Warns(
	t *testing.T,
) {
	const (
		toolName = "echo"
		callID   = "call-1"
	)

	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	inv := &agent.Invocation{
		InvocationID: "test-123",
		AgentName:    "test-agent",
		Model:        &mockModel{},
	}
	appender.Attach(inv, func(context.Context, *event.Event) error {
		return nil
	})

	tools := map[string]tool.Tool{
		toolName: &mockCallableTool{
			declaration: &tool.Declaration{Name: toolName},
			callFn: func(context.Context, []byte) (any, error) {
				return "ok", nil
			},
		},
	}

	rsp := &model.Response{
		Model: "mock-model",
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   callID,
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      toolName,
						Arguments: []byte(`{}`),
					},
				}},
			},
		}},
	}

	eventChan := make(chan *event.Event, 1)
	got, err := p.handleFunctionCallsAndSendEvent(
		ctx,
		inv,
		rsp,
		tools,
		eventChan,
	)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.True(t, got.RequiresCompletion)

	select {
	case evt := <-eventChan:
		require.NotNil(t, evt)
		require.True(t, evt.RequiresCompletion)
	default:
		t.Fatalf("expected tool.response event to be emitted")
	}
}

func TestFuncRespWaitTimeout_DefaultsWithoutDeadline(t *testing.T) {
	require.Equal(
		t,
		funcRespCompletionTimeout,
		funcRespWaitTimeout(context.Background()),
	)
}

func TestFunctionCallResponseProcessor_ToolExecutionDecision(t *testing.T) {
	const (
		toolName      = "tool"
		unknownTool   = "unknown_tool"
		toolCallID    = "call-1"
		unknownCallID = "call-2"
		toolCallType  = "function"
		toolArgJSON   = `{}`
	)

	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	makeReq := func(tools map[string]tool.Tool) *model.Request {
		return &model.Request{Tools: tools}
	}

	makeRsp := func(toolCalls []model.ToolCall) *model.Response {
		return &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:      model.RoleAssistant,
						ToolCalls: toolCalls,
					},
				},
			},
		}
	}

	makeInvWithFilter := func(filter tool.FilterFunc) *agent.Invocation {
		return &agent.Invocation{
			RunOptions: agent.RunOptions{
				ToolExecutionFilter: filter,
			},
		}
	}

	t.Run("invocation nil", func(t *testing.T) {
		deferred, executable, unknown := p.toolExecutionDecision(
			ctx,
			nil,
			nil,
			nil,
		)
		require.False(t, deferred)
		require.True(t, executable)
		require.False(t, unknown)
	})

	t.Run("filter nil", func(t *testing.T) {
		inv := &agent.Invocation{}
		deferred, executable, unknown := p.toolExecutionDecision(
			ctx,
			inv,
			nil,
			nil,
		)
		require.False(t, deferred)
		require.True(t, executable)
		require.False(t, unknown)
	})

	t.Run("request nil", func(t *testing.T) {
		inv := makeInvWithFilter(tool.NewIncludeToolNamesFilter(toolName))
		deferred, executable, unknown := p.toolExecutionDecision(
			ctx,
			inv,
			nil,
			nil,
		)
		require.False(t, deferred)
		require.True(t, executable)
		require.False(t, unknown)
	})

	t.Run("request tools nil", func(t *testing.T) {
		inv := makeInvWithFilter(tool.NewIncludeToolNamesFilter(toolName))
		req := &model.Request{}
		deferred, executable, unknown := p.toolExecutionDecision(
			ctx,
			inv,
			req,
			nil,
		)
		require.False(t, deferred)
		require.True(t, executable)
		require.False(t, unknown)
	})

	t.Run("response nil", func(t *testing.T) {
		inv := makeInvWithFilter(tool.NewIncludeToolNamesFilter(toolName))
		req := makeReq(map[string]tool.Tool{
			toolName: &mockTool{name: toolName},
		})
		deferred, executable, unknown := p.toolExecutionDecision(
			ctx,
			inv,
			req,
			nil,
		)
		require.False(t, deferred)
		require.True(t, executable)
		require.False(t, unknown)
	})

	t.Run("response has no choices", func(t *testing.T) {
		inv := makeInvWithFilter(tool.NewIncludeToolNamesFilter(toolName))
		req := makeReq(map[string]tool.Tool{
			toolName: &mockTool{name: toolName},
		})
		rsp := &model.Response{}

		deferred, executable, unknown := p.toolExecutionDecision(
			ctx,
			inv,
			req,
			rsp,
		)
		require.False(t, deferred)
		require.True(t, executable)
		require.False(t, unknown)
	})

	t.Run("unknown tool call", func(t *testing.T) {
		inv := makeInvWithFilter(tool.NewExcludeToolNamesFilter(toolName))
		req := makeReq(map[string]tool.Tool{
			toolName: &mockTool{name: toolName},
		})
		rsp := makeRsp([]model.ToolCall{
			{
				ID:   unknownCallID,
				Type: toolCallType,
				Function: model.FunctionDefinitionParam{
					Name:      unknownTool,
					Arguments: []byte(toolArgJSON),
				},
			},
			{
				ID:   toolCallID,
				Type: toolCallType,
				Function: model.FunctionDefinitionParam{
					Name:      toolName,
					Arguments: []byte(toolArgJSON),
				},
			},
		})

		deferred, executable, unknown := p.toolExecutionDecision(
			ctx,
			inv,
			req,
			rsp,
		)
		require.True(t, deferred)
		require.False(t, executable)
		require.True(t, unknown)
	})

	t.Run("unknown plus executable", func(t *testing.T) {
		inv := makeInvWithFilter(tool.NewIncludeToolNamesFilter(toolName))
		req := makeReq(map[string]tool.Tool{
			toolName: &mockTool{name: toolName},
		})
		rsp := makeRsp([]model.ToolCall{
			{
				ID:   unknownCallID,
				Type: toolCallType,
				Function: model.FunctionDefinitionParam{
					Name:      unknownTool,
					Arguments: []byte(toolArgJSON),
				},
			},
			{
				ID:   toolCallID,
				Type: toolCallType,
				Function: model.FunctionDefinitionParam{
					Name:      toolName,
					Arguments: []byte(toolArgJSON),
				},
			},
		})

		deferred, executable, unknown := p.toolExecutionDecision(
			ctx,
			inv,
			req,
			rsp,
		)
		require.False(t, deferred)
		require.True(t, executable)
		require.True(t, unknown)
	})
}

func TestFunctionCallResponseProcessor_ToolExecutionFilter_MixedStopsWithoutFinalization(
	t *testing.T,
) {
	const (
		autoToolName = "auto_tool"
		extToolName  = "external_tool"
		autoCallID   = "call-auto"
		extCallID    = "call-ext"
		toolResult   = "ok"
	)

	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	inv := &agent.Invocation{
		InvocationID:      "inv-mixed",
		AgentName:         "test-agent",
		MaxToolIterations: 1,
		RunOptions: agent.RunOptions{
			ToolExecutionFilter: tool.NewIncludeToolNamesFilter(
				autoToolName,
			),
		},
	}
	instruction := "finish after the tool result"
	calllimit.Configure(inv, nil, &instruction)

	req := &model.Request{
		Tools: map[string]tool.Tool{
			autoToolName: &mockTool{
				name:   autoToolName,
				result: toolResult,
			},
			extToolName: &mockTool{
				name:        extToolName,
				shouldPanic: true,
			},
		},
	}
	rsp := &model.Response{
		Choices: []model.Choice{
			{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{
						{
							ID:   autoCallID,
							Type: "function",
							Function: model.FunctionDefinitionParam{
								Name:      autoToolName,
								Arguments: []byte(`{}`),
							},
						},
						{
							ID:   extCallID,
							Type: "function",
							Function: model.FunctionDefinitionParam{
								Name:      extToolName,
								Arguments: []byte(`{}`),
							},
						},
					},
				},
			},
		},
	}
	ch := make(chan *event.Event, 1)

	p.ProcessResponse(ctx, inv, req, rsp, ch)

	select {
	case ev := <-ch:
		require.NotNil(t, ev.Response)
		require.Len(t, ev.Response.Choices, 1)
		msg := ev.Response.Choices[0].Message
		require.Equal(t, model.RoleTool, msg.Role)
		require.Equal(t, autoCallID, msg.ToolID)
		require.Equal(t, autoToolName, msg.ToolName)

		b, err := json.Marshal(toolResult)
		require.NoError(t, err)
		require.Equal(t, string(b), msg.Content)
	default:
		t.Fatalf("expected a tool response event")
	}
	require.True(t, inv.EndInvocation)
	require.Equal(t, 1, inv.ToolIterationCount())
	_, finalizing := calllimit.ActivateForLLM(inv, false)
	require.False(t, finalizing)
}

func TestFunctionCallResponseProcessor_ToolExecutionFilter_NoPlaceholders(
	t *testing.T,
) {
	const (
		autoToolName = "auto_tool"
		extToolName  = "external_tool"
		autoCallID   = "call-auto"
		extCallID    = "call-ext"
	)

	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	inv := &agent.Invocation{
		InvocationID: "inv-nil-longrunning",
		AgentName:    "test-agent",
		RunOptions: agent.RunOptions{
			ToolExecutionFilter: tool.NewIncludeToolNamesFilter(
				autoToolName,
			),
		},
	}

	req := &model.Request{
		Tools: map[string]tool.Tool{
			autoToolName: &mockNilLongRunningTool{
				name: autoToolName,
			},
			extToolName: &mockTool{
				name:        extToolName,
				shouldPanic: true,
			},
		},
	}
	rsp := &model.Response{
		Choices: []model.Choice{
			{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{
						{
							ID:   autoCallID,
							Type: "function",
							Function: model.FunctionDefinitionParam{
								Name:      autoToolName,
								Arguments: []byte(`{}`),
							},
						},
						{
							ID:   extCallID,
							Type: "function",
							Function: model.FunctionDefinitionParam{
								Name:      extToolName,
								Arguments: []byte(`{}`),
							},
						},
					},
				},
			},
		},
	}
	ch := make(chan *event.Event, 1)

	p.ProcessResponse(ctx, inv, req, rsp, ch)

	select {
	case <-ch:
		t.Fatalf("unexpected tool response event")
	default:
	}
	require.True(t, inv.EndInvocation)
}

func TestFunctionCallResponseProcessor_ToolExecutionFilter_NoPlaceholdersPar(
	t *testing.T,
) {
	const (
		autoToolName = "auto_tool"
		extToolName  = "external_tool"
		autoCallID   = "call-auto"
		extCallID    = "call-ext"
	)

	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(true, nil)

	inv := &agent.Invocation{
		InvocationID: "inv-nil-longrunning-parallel",
		AgentName:    "test-agent",
		RunOptions: agent.RunOptions{
			ToolExecutionFilter: tool.NewIncludeToolNamesFilter(
				autoToolName,
			),
		},
	}

	req := &model.Request{
		Tools: map[string]tool.Tool{
			autoToolName: &mockNilLongRunningTool{
				name: autoToolName,
			},
			extToolName: &mockTool{
				name:        extToolName,
				shouldPanic: true,
			},
		},
	}
	rsp := &model.Response{
		Choices: []model.Choice{
			{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{
						{
							Index: intPtr(0),
							ID:    autoCallID,
							Type:  "function",
							Function: model.FunctionDefinitionParam{
								Name:      autoToolName,
								Arguments: []byte(`{}`),
							},
						},
						{
							Index: intPtr(1),
							ID:    extCallID,
							Type:  "function",
							Function: model.FunctionDefinitionParam{
								Name:      extToolName,
								Arguments: []byte(`{}`),
							},
						},
					},
				},
			},
		},
	}
	ch := make(chan *event.Event, 1)

	p.ProcessResponse(ctx, inv, req, rsp, ch)

	select {
	case <-ch:
		t.Fatalf("unexpected tool response event")
	default:
	}
	require.True(t, inv.EndInvocation)
}

func TestFlow_EnableParallelTools_ForcesSerialExecution(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Create mock tools with delays to test serial execution
	tool1 := &mockTool{name: "tool1", delay: 100 * time.Millisecond, result: "result1"}
	tool2 := &mockTool{name: "tool2", delay: 100 * time.Millisecond, result: "result2"}
	tool3 := &mockTool{name: "tool3", delay: 100 * time.Millisecond, result: "result3"}

	// Create a mock model that returns tool calls
	mockModel := &mockModel{
		responses: []*model.Response{
			{
				Choices: []model.Choice{
					{
						Message: model.Message{
							Role: model.RoleAssistant,
							ToolCalls: []model.ToolCall{
								{
									Index: func() *int { i := 0; return &i }(),
									ID:    "call-1",
									Type:  "function",
									Function: model.FunctionDefinitionParam{
										Name:      tool1.Declaration().Name,
										Arguments: []byte(`{}`),
									},
								},
								{
									Index: func() *int { i := 1; return &i }(),
									ID:    "call-2",
									Type:  "function",
									Function: model.FunctionDefinitionParam{
										Name:      tool2.Declaration().Name,
										Arguments: []byte(`{}`),
									},
								},
								{
									Index: func() *int { i := 2; return &i }(),
									ID:    "call-3",
									Type:  "function",
									Function: model.FunctionDefinitionParam{
										Name:      tool3.Declaration().Name,
										Arguments: []byte(`{}`),
									},
								},
							},
						},
					},
				},
				Done: false,
			},
		},
	}

	testAgent := &mockAgentWithTools{name: "test-agent", tools: []tool.Tool{tool1, tool2, tool3}}
	toolMap := map[string]tool.Tool{
		tool1.Declaration().Name: tool1,
		tool2.Declaration().Name: tool2,
		tool3.Declaration().Name: tool3,
	}
	invocation := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{ID: "test-session"}),
		agent.WithInvocationAgent(testAgent),
		agent.WithInvocationModel(mockModel),
	)

	// Test with EnableParallelTools = false (default)
	startTime := time.Now()
	eventChan := make(chan *event.Event, 100)
	p := NewFunctionCallResponseProcessor(false, nil)
	req := &model.Request{
		Tools: toolMap,
	}
	rsp := mockModel.responses[0]
	go func() {
		p.ProcessResponse(ctx, invocation, req, rsp, eventChan)
	}()

	var toolCallEvent *event.Event
	for evt := range eventChan {
		if evt.Object == model.ObjectTypeToolResponse {
			toolCallEvent = evt
			break
		}
	}

	executionTime := time.Since(startTime)
	t.Logf("Serial execution time: %v", executionTime)

	require.NotNil(t, toolCallEvent, "Should have tool call response event")
	require.Equal(t, 3, len(toolCallEvent.Response.Choices), "Should have 3 tool call responses")

	// Serial execution should take around 300ms (100ms * 3 tools)
	require.Greater(t, executionTime, 250*time.Millisecond,
		"Serial execution should take at least 250ms (3 tools * 100ms each). Actual: %v", executionTime)
	require.Less(t, executionTime, 500*time.Millisecond,
		"Serial execution should take less than 500ms (allowing for overhead). Actual: %v", executionTime)

	// Verify all tools were executed
	resultContents := make([]string, len(toolCallEvent.Response.Choices))
	for i, choice := range toolCallEvent.Response.Choices {
		resultContents[i] = choice.Message.Content
	}
	require.Contains(t, strings.Join(resultContents, " "), "result1")
	require.Contains(t, strings.Join(resultContents, " "), "result2")
	require.Contains(t, strings.Join(resultContents, " "), "result3")

	t.Logf("✅ Serial execution verified: %v >= 250ms", executionTime)
}

// parallelTestCase defines a test case for parallel tool execution
type parallelTestCase struct {
	name                string
	tools               []tool.Tool
	disableParallel     bool
	expectedMinDuration time.Duration
	expectedMaxDuration time.Duration
	expectError         bool
	testTimeout         time.Duration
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

// createMockModelWithTools creates a mock model that returns tool calls for the given tools
func createMockModelWithTools(tools []tool.Tool) *mockModel {
	toolCalls := make([]model.ToolCall, len(tools))
	for i, tool := range tools {
		toolCalls[i] = model.ToolCall{
			Index: func(idx int) *int { return &idx }(i),
			ID:    fmt.Sprintf("call-%d", i+1),
			Type:  "function",
			Function: model.FunctionDefinitionParam{
				Name:      tool.Declaration().Name,
				Arguments: []byte(`{}`),
			},
		}
	}

	return &mockModel{
		responses: []*model.Response{
			{
				ID:      "test-response",
				Object:  "chat.completion",
				Created: time.Now().Unix(),
				Model:   "test-model",
				Choices: []model.Choice{
					{
						Index: 0,
						Message: model.Message{
							Role:      model.RoleAssistant,
							ToolCalls: toolCalls,
						},
					},
				},
				Done: false,
			},
		},
	}
}

// runParallelToolTest runs a parallel tool execution test with the given test case
func runParallelToolTest(t *testing.T, tc parallelTestCase) {
	ctx, cancel := context.WithTimeout(context.Background(), tc.testTimeout)
	defer cancel()

	eventChan := make(chan *event.Event, 10)

	mockModel := createMockModelWithTools(tc.tools)
	testAgent := &mockAgentWithTools{
		name:  "test-agent",
		tools: tc.tools,
	}

	invocation := agent.NewInvocation(
		agent.WithInvocationID(fmt.Sprintf("test-%s", strings.ReplaceAll(tc.name, " ", "-"))),
		agent.WithInvocationSession(&session.Session{ID: "test-session"}),
		agent.WithInvocationAgent(testAgent),
		agent.WithInvocationModel(mockModel),
	)

	// Run test with specified parallel setting
	toolMap := map[string]tool.Tool{}
	for _, tool := range tc.tools {
		toolMap[tool.Declaration().Name] = tool
	}
	startTime := time.Now()
	p := NewFunctionCallResponseProcessor(!tc.disableParallel, nil)
	req := &model.Request{
		Tools: toolMap,
	}
	rsp := mockModel.responses[0]
	go func() {
		p.ProcessResponse(ctx, invocation, req, rsp, eventChan)
	}()

	// Collect tool call response event
	var toolCallEvent *event.Event
	for evt := range eventChan {
		if evt.Object == model.ObjectTypeToolResponse {
			toolCallEvent = evt
			break
		}
	}

	executionTime := time.Since(startTime)
	t.Logf("%s execution time: %v", tc.name, executionTime)

	// Verify tool call event
	require.NotNil(t, toolCallEvent, "Should have tool call response event")
	// Note: In some test scenarios (context cancellation, errors), we may not get all responses
	// This is expected behavior, so we just verify we got at least one response
	require.Greater(t, len(toolCallEvent.Response.Choices), 0,
		"Should have at least one tool call response")

	// Verify execution time if specified
	if tc.expectedMinDuration > 0 {
		require.GreaterOrEqual(t, executionTime, tc.expectedMinDuration,
			"Execution time should be at least %v for %s. Actual: %v",
			tc.expectedMinDuration, tc.name, executionTime)
	}
	if tc.expectedMaxDuration > 0 {
		require.LessOrEqual(t, executionTime, tc.expectedMaxDuration,
			"Execution time should be at most %v for %s. Actual: %v",
			tc.expectedMaxDuration, tc.name, executionTime)
	}

	t.Logf("✅ %s verified: %v", tc.name, executionTime)
}

// mockTool implements tool.Tool for testing parallel tool execution
type mockTool struct {
	name        string
	shouldError bool
	shouldPanic bool
	delay       time.Duration
	result      any
	callHook    func()
}

func (m *mockTool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        m.name,
		Description: "Mock tool for testing",
	}
}

func (m *mockTool) Call(ctx context.Context, args []byte) (any, error) {
	if m.callHook != nil {
		m.callHook()
	}

	// Add delay to simulate processing time
	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if m.shouldPanic {
		panic("mock tool panic")
	}

	if m.shouldError {
		return nil, errors.New("mock tool error")
	}

	return m.result, nil
}

// mockLongRunningTool implements both tool.Tool and function.LongRunner
type mockLongRunningTool struct {
	*mockTool
	isLongRunning bool
}

func (m *mockLongRunningTool) LongRunning() bool {
	return m.isLongRunning
}

// mockNilLongRunningTool is a long-running tool that returns nil result.
// This is used to exercise the branch in runParallelToolCall where
// executeToolCall returns no choices (len(choices) == 0).
type mockNilLongRunningTool struct {
	name string
}

func (m *mockNilLongRunningTool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        m.name,
		Description: "Mock nil long-running tool",
	}
}

func (m *mockNilLongRunningTool) Call(ctx context.Context, args []byte) (any, error) {
	return nil, nil
}

func (m *mockNilLongRunningTool) LongRunning() bool {
	return true
}

// TestFlow_ParallelToolExecution_Unified replaces multiple individual parallel tests
// This unified test covers all the scenarios in a more maintainable way
func TestFlow_ParallelToolExecution_Unified(t *testing.T) {
	testCases := []parallelTestCase{
		{
			name: "basic parallel success",
			tools: []tool.Tool{
				&mockTool{name: "tool1", result: "result1"},
				&mockTool{name: "tool2", result: "result2"},
			},
			disableParallel: false,
			testTimeout:     5 * time.Second,
		},
		{
			name: "parallel performance validation",
			tools: []tool.Tool{
				&mockTool{name: "tool1", delay: 50 * time.Millisecond, result: "result1"},
				&mockTool{name: "tool2", delay: 50 * time.Millisecond, result: "result2"},
				&mockTool{name: "tool3", delay: 50 * time.Millisecond, result: "result3"},
			},
			disableParallel:     false,
			expectedMaxDuration: 150 * time.Millisecond, // Should be parallel (~50ms)
			testTimeout:         5 * time.Second,
		},
		{
			name: "serial execution with disable flag",
			tools: []tool.Tool{
				&mockTool{name: "tool1", delay: 100 * time.Millisecond, result: "result1"},
				&mockTool{name: "tool2", delay: 100 * time.Millisecond, result: "result2"},
				&mockTool{name: "tool3", delay: 100 * time.Millisecond, result: "result3"},
			},
			disableParallel:     true,
			expectedMinDuration: 250 * time.Millisecond, // Should be serial (~300ms)
			expectedMaxDuration: 500 * time.Millisecond,
			testTimeout:         3 * time.Second,
		},
		{
			name: "error handling in parallel",
			tools: []tool.Tool{
				&mockTool{name: "tool1", result: "success"},
				&mockTool{name: "tool2", shouldError: true},
				&mockTool{name: "tool3", shouldPanic: true},
			},
			disableParallel: false,
			testTimeout:     1 * time.Second,
		},
		{
			name: "long running tools handling",
			tools: []tool.Tool{
				&mockLongRunningTool{
					mockTool:      &mockTool{name: "tool1", delay: 50 * time.Millisecond, result: "result1"},
					isLongRunning: true,
				},
				&mockTool{name: "tool2", delay: 50 * time.Millisecond, result: "result2"},
			},
			disableParallel: false,
			testTimeout:     2 * time.Second,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			runParallelToolTest(t, tc)
		})
	}
}

func TestRunParallelToolCall_LongRunningToolNoImmediateResult(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(true, nil)

	tools := map[string]tool.Tool{
		"long": &mockNilLongRunningTool{name: "long"},
	}

	tc := model.ToolCall{
		ID: "call-long",
		Function: model.FunctionDefinitionParam{
			Name:      "long",
			Arguments: []byte(`{}`),
		},
	}

	inv := &agent.Invocation{AgentName: "long-agent"}
	llmResp := &model.Response{
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{
					tc,
				},
			},
		}},
	}

	resultChan := make(chan toolResult, 1)
	eventChan := make(chan *event.Event, 1)

	// runParallelToolCall returns nil for non-cancelling outcomes (including
	// recovered panics and ignorable errors). Critical errors return a
	// non-nil error so the errgroup cancels siblings.
	require.NoError(t, p.runParallelToolCall(
		ctx,
		inv,
		llmResp,
		tools,
		eventChan,
		resultChan,
		false,
		0,
		tc,
	))
	close(resultChan)

	res, ok := <-resultChan
	require.True(t, ok)
	assert.Equal(t, 0, res.index)
	assert.Nil(t, res.event)
	assert.NoError(t, res.err)
}

func TestRunParallelToolCall_PanicUsesModifiedArgsExtension(t *testing.T) {
	const (
		originalArgs = `{"action":"query"}`
		modifiedArgs = `{"action":"set"}`
	)
	callbacks := tool.NewCallbacks()
	callbacks.RegisterBeforeTool(func(
		_ context.Context,
		_ *tool.BeforeToolArgs,
	) (*tool.BeforeToolResult, error) {
		return &tool.BeforeToolResult{
			ModifiedArguments: []byte(modifiedArgs),
		}, nil
	})
	p := NewFunctionCallResponseProcessor(true, callbacks)
	tools := map[string]tool.Tool{
		"panic": &mockTool{name: "panic", shouldPanic: true},
	}
	tc := model.ToolCall{
		ID: "call-panic",
		Function: model.FunctionDefinitionParam{
			Name:      "panic",
			Arguments: []byte(originalArgs),
		},
	}
	inv := &agent.Invocation{AgentName: "panic-agent"}
	llmResp := &model.Response{Model: "mock"}
	resultChan := make(chan toolResult, 1)

	err := p.runParallelToolCall(
		context.Background(),
		inv,
		llmResp,
		tools,
		nil,
		resultChan,
		false,
		0,
		tc,
	)
	require.NoError(t, err)
	close(resultChan)

	res, ok := <-resultChan
	require.True(t, ok)
	require.NotNil(t, res.event)
	argsByID, found, err := event.GetExtension[map[string]string](
		res.event,
		event.ToolCallArgsExtensionKey,
	)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, modifiedArgs, argsByID["call-panic"])
}

func TestHandleFunctionCalls_ParallelLongRunningNilResultUsesModifiedArgs(
	t *testing.T,
) {
	callbacks := tool.NewCallbacks()
	callbacks.RegisterBeforeTool(func(
		_ context.Context,
		args *tool.BeforeToolArgs,
	) (*tool.BeforeToolResult, error) {
		return &tool.BeforeToolResult{
			ModifiedArguments: []byte(fmt.Sprintf(
				`{"call_id":%q,"action":"set"}`,
				args.ToolCallID,
			)),
		}, nil
	})
	p := NewFunctionCallResponseProcessor(true, callbacks)
	tools := map[string]tool.Tool{
		"long-a": &mockNilLongRunningTool{name: "long-a"},
		"long-b": &mockNilLongRunningTool{name: "long-b"},
	}
	toolCalls := []model.ToolCall{
		{
			ID: "call-a",
			Function: model.FunctionDefinitionParam{
				Name:      "long-a",
				Arguments: []byte(`{"action":"query"}`),
			},
		},
		{
			ID: "call-b",
			Function: model.FunctionDefinitionParam{
				Name:      "long-b",
				Arguments: []byte(`{"action":"query"}`),
			},
		},
	}
	llmResp := &model.Response{Model: "mock", Choices: []model.Choice{{
		Message: model.Message{ToolCalls: toolCalls},
	}}}
	inv := &agent.Invocation{InvocationID: "inv-long", AgentName: "agent"}

	ev, err := p.handleFunctionCalls(
		context.Background(),
		inv,
		llmResp,
		tools,
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	argsByID, found, err := event.GetExtension[map[string]string](
		ev,
		event.ToolCallArgsExtensionKey,
	)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, `{"call_id":"call-a","action":"set"}`, argsByID["call-a"])
	require.Equal(t, `{"call_id":"call-b","action":"set"}`, argsByID["call-b"])
}

func TestExecuteToolCall_ToolNotFound_ReturnsErrorChoice(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	// Invocation without matching sub-agent and with a mock model to satisfy logging.
	inv := &agent.Invocation{
		Model: &mockModel{},
	}

	tools := map[string]tool.Tool{} // No tools available.

	pc2 := model.ToolCall{
		ID: "call-404",
		Function: model.FunctionDefinitionParam{
			Name:      "non-existent-tool",
			Arguments: []byte(`{}`),
		},
	}

	execution, err := p.executeToolCall(
		ctx, inv, pc2, tools, 0, nil,
	)
	require.True(t, execution.shouldIgnoreError)
	require.Contains(t, err.Error(), ErrorToolNotFound)
	require.Nil(t, execution.choices)
}

func TestExecuteToolCall_ToolNotFoundSuggestsSimilarTool(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{Model: &mockModel{}}
	tools := map[string]tool.Tool{
		"alpha_tool": &mockTool{name: "alpha_tool"},
		"web_fetch":  &mockTool{name: "web_fetch"},
	}
	call := model.ToolCall{
		ID: "call-duck",
		Function: model.FunctionDefinitionParam{
			Name:      "alpha_too",
			Arguments: []byte(`{}`),
		},
	}

	execution, err := p.executeToolCall(
		ctx, inv, call, tools, 0, nil,
	)

	require.True(t, execution.shouldIgnoreError)
	require.Nil(t, execution.choices)
	require.Error(t, err)
	require.Contains(t, err.Error(), ErrorToolNotFound)
	require.Contains(t, err.Error(), "alpha_too")
	require.Contains(t, err.Error(), `did you mean "alpha_tool"?`)
}

func TestExecuteToolCall_ToolNotFoundOmitsDistantSuggestions(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{Model: &mockModel{}}
	tools := map[string]tool.Tool{
		"web_fetch": &mockTool{name: "web_fetch"},
	}
	call := model.ToolCall{
		ID: "call-missing",
		Function: model.FunctionDefinitionParam{
			Name:      "totally_missing",
			Arguments: []byte(`{}`),
		},
	}

	execution, err := p.executeToolCall(
		ctx, inv, call, tools, 0, nil,
	)

	require.True(t, execution.shouldIgnoreError)
	require.Nil(t, execution.choices)
	require.Error(t, err)
	require.Contains(t, err.Error(), ErrorToolNotFound)
	require.Contains(t, err.Error(), "totally_missing")
	require.NotContains(t, err.Error(), "did you mean")
}

func TestExecuteToolCall_ToolNameSuggestionsCanBeDisabled(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(
		false,
		nil,
		WithToolNameSuggestions(0, 0),
	)
	inv := &agent.Invocation{Model: &mockModel{}}
	tools := map[string]tool.Tool{
		"alpha_tool": &mockTool{name: "alpha_tool"},
	}
	call := model.ToolCall{
		ID: "call-missing",
		Function: model.FunctionDefinitionParam{
			Name:      "alpha_too",
			Arguments: []byte(`{}`),
		},
	}

	execution, err := p.executeToolCall(
		ctx, inv, call, tools, 0, nil,
	)

	require.True(t, execution.shouldIgnoreError)
	require.Nil(t, execution.choices)
	require.Error(t, err)
	require.Contains(t, err.Error(), ErrorToolNotFound)
	require.Contains(t, err.Error(), "alpha_too")
	require.NotContains(t, err.Error(), "did you mean")
}

func TestToolNotFoundError(t *testing.T) {
	tools := map[string]tool.Tool{
		"alpha_took":   &mockTool{name: "alpha_took"},
		"alpha_tool":   &mockTool{name: "alpha_tool"},
		"alpha_town":   &mockTool{name: "alpha_town"},
		"exec_command": &mockTool{name: "exec_command"},
		"tool_xyz":     &mockTool{name: "tool_xyz"},
		"web_fetch":    &mockTool{name: "web_fetch"},
	}
	options := defaultToolNameSuggestionOptions()

	require.Equal(t, ErrorToolNotFound, toolNotFoundError("", tools, options))
	require.Equal(
		t,
		`Error: tool not found: alpha_too; did you mean one of `+
			`"alpha_took", "alpha_tool", "alpha_town"?`,
		toolNotFoundError("alpha_too", tools, options),
	)
	require.Equal(
		t,
		"Error: tool not found: browser_navigate",
		toolNotFoundError("browser_navigate", tools, options),
	)

	malformed := "exec_exec_commandcommand</arg_key><arg_value>" +
		strings.Repeat("script ", 80)
	got := toolNotFoundError(malformed, tools, options)
	require.Contains(t, got, `did you mean "exec_command"?`)
	require.Contains(t, got, "exec_exec_commandcommand")
	require.NotContains(t, got, strings.Repeat("script ", 40))
}

func TestToolNameEditDistance(t *testing.T) {
	require.Equal(t, 0, toolNameEditDistance("web_fetch", "web_fetch"))
	require.Equal(t, 1, toolNameEditDistance("alpha_too", "alpha_tool"))
	require.Equal(t, 3, toolNameEditDistance("", "abc"))
	require.Equal(t, 3, toolNameEditDistance("abc", ""))
}

func TestFindCompatibleTool(t *testing.T) {
	tests := []struct {
		name           string
		requested      string
		tools          map[string]tool.Tool
		invocation     *agent.Invocation
		expectedResult tool.Tool
		description    string
	}{
		{
			name:      "should find compatible tool when sub-agent exists",
			requested: "weather-agent",
			tools: map[string]tool.Tool{
				transfer.TransferToolName: &mockTransferTool{name: transfer.TransferToolName},
			},
			invocation: &agent.Invocation{
				Agent: &mockTransferAgent{
					subAgents: []agent.Agent{
						&mockTransferSubAgent{info: &mockTransferAgentInfo{name: "weather-agent"}},
						&mockTransferSubAgent{info: &mockTransferAgentInfo{name: "math-agent"}},
					},
				},
			},
			expectedResult: &mockTransferTool{name: transfer.TransferToolName},
			description:    "should return transfer tool when weather-agent is requested",
		},
		{
			name:      "should return nil when transfer tool not available",
			requested: "weather-agent",
			tools:     map[string]tool.Tool{},
			invocation: &agent.Invocation{
				Agent: &mockTransferAgent{
					subAgents: []agent.Agent{
						&mockTransferSubAgent{info: &mockTransferAgentInfo{name: "weather-agent"}},
					},
				},
			},
			expectedResult: nil,
			description:    "should return nil when transfer_to_agent tool is not available",
		},
		{
			name:      "should return nil when invocation is nil",
			requested: "weather-agent",
			tools: map[string]tool.Tool{
				transfer.TransferToolName: &mockTransferTool{name: transfer.TransferToolName},
			},
			invocation:     nil,
			expectedResult: nil,
			description:    "should return nil when invocation is nil",
		},
		{
			name:      "should return nil when agent is nil",
			requested: "weather-agent",
			tools: map[string]tool.Tool{
				transfer.TransferToolName: &mockTransferTool{name: transfer.TransferToolName},
			},
			invocation: &agent.Invocation{
				Agent: nil,
			},
			expectedResult: nil,
			description:    "should return nil when agent is nil",
		},
		{
			name:      "should return nil when sub-agent not found",
			requested: "unknown-agent",
			tools: map[string]tool.Tool{
				transfer.TransferToolName: &mockTransferTool{name: transfer.TransferToolName},
			},
			invocation: &agent.Invocation{
				Agent: &mockTransferAgent{
					subAgents: []agent.Agent{
						&mockTransferSubAgent{info: &mockTransferAgentInfo{name: "weather-agent"}},
						&mockTransferSubAgent{info: &mockTransferAgentInfo{name: "math-agent"}},
					},
				},
			},
			expectedResult: nil,
			description:    "should return nil when requested agent is not in sub-agents",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := findCompatibleTool(tt.requested, tt.tools, tt.invocation)
			assert.Equal(t, tt.expectedResult, result, tt.description)
		})
	}
}

// Ensure executeSingleToolCallSequential uses fallback declaration when missing tool
func TestExecuteSingleToolCallSequential_MissingTool_UsesFallbackDecl(t *testing.T) {
	p := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{AgentName: "a", Model: &mockModel{}}
	rsp := &model.Response{Choices: []model.Choice{{}}}
	tc := model.ToolCall{ID: "id1", Function: model.FunctionDefinitionParam{Name: "missing"}}
	ch := make(chan *event.Event, 4)
	ev, err := p.executeSingleToolCallSequential(context.Background(), inv, rsp, map[string]tool.Tool{}, ch, 0, tc)
	require.NoError(t, err)
	require.NotNil(t, ev)
}

func TestConvertToolArguments(t *testing.T) {
	tests := []struct {
		name         string
		originalName string
		originalArgs []byte
		targetName   string
		expected     []byte
		description  string
	}{
		{
			name:         "should convert message field correctly",
			originalName: "weather-agent",
			originalArgs: []byte(`{"message": "What's the weather like in Tokyo?"}`),
			targetName:   transfer.TransferToolName,
			expected: func() []byte {
				req := &transfer.Request{
					AgentName: "weather-agent",
					Message:   "What's the weather like in Tokyo?",
				}
				b, _ := json.Marshal(req)
				return b
			}(),
			description: "should convert message field to transfer_to_agent format",
		},
		{
			name:         "should use default message when no message",
			originalName: "research-agent",
			originalArgs: []byte(`{}`),
			targetName:   transfer.TransferToolName,
			expected: func() []byte {
				req := &transfer.Request{
					AgentName: "research-agent",
					Message:   "Task delegated from coordinator",
				}
				b, _ := json.Marshal(req)
				return b
			}(),
			description: "should use default message when no message field",
		},
		{
			name:         "should return nil for non-transfer target",
			originalName: "weather-agent",
			originalArgs: []byte(`{"message": "test"}`),
			targetName:   "other-tool",
			expected:     nil,
			description:  "should return nil when target is not transfer_to_agent",
		},
		{
			name:         "should handle empty args",
			originalName: "weather-agent",
			originalArgs: []byte{},
			targetName:   transfer.TransferToolName,
			expected: func() []byte {
				req := &transfer.Request{
					AgentName: "weather-agent",
					Message:   "Task delegated from coordinator",
				}
				b, _ := json.Marshal(req)
				return b
			}(),
			description: "should handle empty arguments correctly",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := convertToolArguments(nil, tt.originalName, tt.originalArgs, tt.targetName)

			if tt.expected == nil {
				assert.Nil(t, result, tt.description)
				return
			}

			require.NotNil(t, result, tt.description)

			// Parse both results to compare
			var expectedReq, actualReq transfer.Request
			err1 := json.Unmarshal(tt.expected, &expectedReq)
			err2 := json.Unmarshal(result, &actualReq)

			require.NoError(t, err1, "should unmarshal expected result")
			require.NoError(t, err2, "should unmarshal actual result")

			assert.Equal(t, expectedReq.AgentName, actualReq.AgentName, "agent_name should match")
			assert.Equal(t, expectedReq.Message, actualReq.Message, "message should match")
		})
	}
}

func TestSetDefaultTransferMessage(t *testing.T) {
	// Change default, then verify conversion uses it when message empty.
	SetDefaultTransferMessage("delegated")
	defer func() { SetDefaultTransferMessage("Task delegated from coordinator") }()

	res := convertToolArguments(nil, "agent-x", []byte("{}"),
		transfer.TransferToolName)
	require.NotNil(t, res)
	var got transfer.Request
	require.NoError(t, json.Unmarshal(res, &got))
	require.Equal(t, "agent-x", got.AgentName)
	require.Equal(t, "delegated", got.Message)
}

// Tool that returns an unmarshable result to trigger marshal error.
type badResultTool struct{ dec *tool.Declaration }

func (b *badResultTool) Declaration() *tool.Declaration { return b.dec }
func (b *badResultTool) Call(_ context.Context, _ []byte) (any, error) {
	ch := make(chan int)
	close(ch)
	return ch, nil
}

func TestExecuteToolCall_MarshalError_IsIgnorable(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{AgentName: "a", Model: &mockModel{}}
	pc := model.ToolCall{
		ID: "c1",
		Function: model.FunctionDefinitionParam{
			Name:      "bad",
			Arguments: []byte(`{}`),
		},
	}
	tools := map[string]tool.Tool{
		"bad": &badResultTool{dec: &tool.Declaration{Name: "bad"}},
	}
	execution, err := p.executeToolCall(
		ctx, inv, pc, tools, 0, nil,
	)
	require.Error(t, err)
	require.True(t, execution.shouldIgnoreError)
	require.Nil(t, execution.choices)
	require.Contains(t, err.Error(), ErrorMarshalResult)
}

// tool that reports a state delta
type deltaTool struct{}

func (d *deltaTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: "withdelta"}
}
func (d *deltaTool) Call(ctx context.Context, _ []byte) (any, error) {
	return "ok", nil
}
func (d *deltaTool) StateDelta(_ string, _ []byte, _ []byte) map[string][]byte {
	return map[string][]byte{"x": []byte("y")}
}

type errorDeltaTool struct{}

func (e *errorDeltaTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: "errdelta"}
}

func (e *errorDeltaTool) Call(_ context.Context, _ []byte) (any, error) {
	return nil, errors.New("boom")
}

func (e *errorDeltaTool) StateDelta(_ string, _ []byte, _ []byte) map[string][]byte {
	return map[string][]byte{"x": []byte("y")}
}

type stateOnlyPlaceholderDeltaTool struct {
	finalResultStreamTool
	lastResultJSON []byte
}

func (t *stateOnlyPlaceholderDeltaTool) StateDeltaForInvocation(
	_ *agent.Invocation,
	_ string,
	_ []byte,
	resultJSON []byte,
) map[string][]byte {
	t.lastResultJSON = append([]byte(nil), resultJSON...)
	return map[string][]byte{"provider": append([]byte(nil), resultJSON...)}
}

func TestExecuteSingleToolCallSequential_AttachesStateDelta(t *testing.T) {
	p := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{AgentName: "a", Model: &mockModel{}}
	rsp := &model.Response{Choices: []model.Choice{{}}}
	tc := model.ToolCall{
		ID: "c1",
		Function: model.FunctionDefinitionParam{
			Name:      "withdelta",
			Arguments: []byte(`{}`),
		},
	}
	tools := map[string]tool.Tool{"withdelta": &deltaTool{}}
	ch := make(chan *event.Event, 4)
	ev, err := p.executeSingleToolCallSequential(
		context.Background(), inv, rsp, tools, ch, 0, tc,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.NotNil(t, ev.StateDelta)
	require.Equal(t, []byte("y"), ev.StateDelta["x"])
}

func TestExecuteSingleToolCallSequential_SkipsStateDeltaOnError(
	t *testing.T,
) {
	p := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{AgentName: "a", Model: &mockModel{}}
	rsp := &model.Response{Choices: []model.Choice{{}}}
	tc := model.ToolCall{
		ID: "c1",
		Function: model.FunctionDefinitionParam{
			Name:      "errdelta",
			Arguments: []byte(`{}`),
		},
	}
	tools := map[string]tool.Tool{"errdelta": &errorDeltaTool{}}
	ch := make(chan *event.Event, 4)
	ev, err := p.executeSingleToolCallSequential(
		context.Background(), inv, rsp, tools, ch, 0, tc,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Empty(t, ev.StateDelta)
}

func TestExecuteSingleToolCallSequential_StateOnlyPlaceholderSkipsStateDeltaProvider(t *testing.T) {
	p := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{
		AgentName:    "a",
		InvocationID: "inv-state-only-provider",
		Model:        &mockModel{},
	}
	rsp := &model.Response{Choices: []model.Choice{{}}}
	tc := model.ToolCall{
		ID: "c1",
		Function: model.FunctionDefinitionParam{
			Name:      "state-only",
			Arguments: []byte(`{}`),
		},
	}
	tl := &stateOnlyPlaceholderDeltaTool{
		finalResultStreamTool: finalResultStreamTool{
			name:       "state-only",
			stateDelta: map[string][]byte{"final": []byte(`"ok"`)},
		},
	}
	tools := map[string]tool.Tool{"state-only": tl}
	ch := make(chan *event.Event, 4)
	ev, err := p.executeSingleToolCallSequential(
		context.Background(), inv, rsp, tools, ch, 0, tc,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Len(t, ev.Choices, 1)
	require.Equal(t, "null", ev.Choices[0].Message.Content)
	require.Nil(t, tl.lastResultJSON)
	require.NotContains(t, ev.StateDelta, "provider")
}

func TestExecuteToolCallsInParallel_StateOnlyPlaceholderSkipsStateDeltaProvider(t *testing.T) {
	p := NewFunctionCallResponseProcessor(true, nil)
	inv := &agent.Invocation{
		AgentName:    "a",
		InvocationID: "inv-state-only-provider-parallel",
		Model:        &mockModel{},
	}
	rsp := &model.Response{Choices: []model.Choice{{}}}
	stateOnlyTool := &stateOnlyPlaceholderDeltaTool{
		finalResultStreamTool: finalResultStreamTool{
			name:       "state-only",
			stateDelta: map[string][]byte{"final": []byte(`"ok"`)},
		},
	}
	tools := map[string]tool.Tool{
		"state-only": stateOnlyTool,
		"echo": &mockCallableTool{
			declaration: &tool.Declaration{Name: "echo"},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return "echo-result", nil
			},
		},
	}
	toolCalls := []model.ToolCall{
		{
			ID: "call-state",
			Function: model.FunctionDefinitionParam{
				Name:      "state-only",
				Arguments: []byte(`{}`),
			},
		},
		{
			ID: "call-echo",
			Function: model.FunctionDefinitionParam{
				Name:      "echo",
				Arguments: []byte(`{}`),
			},
		},
	}
	ch := make(chan *event.Event, 4)
	ev, _, err := p.executeToolCallsInParallel(
		context.Background(),
		inv,
		rsp,
		toolCalls,
		tools,
		ch,
	)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.Nil(t, stateOnlyTool.lastResultJSON)
	require.NotContains(t, ev.StateDelta, "provider")
	require.Len(t, ev.Choices, 2)
}

func TestSubAgentCall(t *testing.T) {
	t.Run("should unmarshal message field correctly", func(t *testing.T) {
		input := subAgentCall{}
		data := []byte(`{"message": "test message"}`)

		err := json.Unmarshal(data, &input)
		require.NoError(t, err)
		assert.Equal(t, "test message", input.Message)
	})

	t.Run("should handle empty json", func(t *testing.T) {
		input := subAgentCall{}
		data := []byte(`{}`)

		err := json.Unmarshal(data, &input)
		require.NoError(t, err)
		assert.Equal(t, "", input.Message)
	})
}

// mockStreamTool implements tool.StreamableTool for testing partial tool responses.
type mockStreamTool struct {
	name   string
	chunks []any
}

func (m *mockStreamTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: m.name, Description: "mock stream tool"}
}

func (m *mockStreamTool) StreamableCall(ctx context.Context, jsonArgs []byte) (*tool.StreamReader, error) {
	stream := tool.NewStream(8)
	go func() {
		defer stream.Writer.Close()
		for _, c := range m.chunks {
			if stream.Writer.Send(tool.StreamChunk{Content: c}, nil) {
				return
			}
		}
	}()
	return stream.Reader, nil
}

type innerTextPrefStreamTool struct {
	name      string
	chunks    []any
	innerText tool.InnerTextMode
}

func (m *innerTextPrefStreamTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: m.name}
}

func (m *innerTextPrefStreamTool) InnerTextMode() tool.InnerTextMode {
	return m.innerText
}

func (m *innerTextPrefStreamTool) StreamableCall(
	ctx context.Context,
	jsonArgs []byte,
) (*tool.StreamReader, error) {
	stream := tool.NewStream(8)
	go func() {
		defer stream.Writer.Close()
		for _, c := range m.chunks {
			if stream.Writer.Send(tool.StreamChunk{Content: c}, nil) {
				return
			}
		}
	}()
	return stream.Reader, nil
}

// Test that newToolCallResponseEvent constructs events via helpers and fills metadata correctly.
func TestNewToolCallResponseEvent_Constructor(t *testing.T) {
	inv := &agent.Invocation{InvocationID: "inv-1", AgentName: "tester", Branch: "main"}
	base := &model.Response{Model: "unit-model"}
	choices := []model.Choice{{Index: 0, Message: model.Message{Role: model.RoleTool, ToolID: "call-1", Content: "ok"}}}

	evt := newToolCallResponseEvent(inv, base, choices)

	require.NotNil(t, evt)
	require.NotNil(t, evt.Response)
	require.NotEmpty(t, evt.ID)
	require.Equal(t, inv.InvocationID, evt.InvocationID)
	require.Equal(t, inv.AgentName, evt.Author)
	require.Equal(t, inv.Branch, evt.Branch)
	require.Equal(t, model.ObjectTypeToolResponse, evt.Object)
	require.Equal(t, "unit-model", evt.Model)
	require.Len(t, evt.Choices, 1)
	require.Equal(t, "call-1", evt.Choices[0].Message.ToolID)
}

// Test that executeStreamableTool emits partial tool.response events to the channel.
func TestExecuteStreamableTool_EmitsPartialEvents(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{InvocationID: "inv-stream", AgentName: "tester", Branch: "b1", Model: &mockModel{}}

	toolCall := model.ToolCall{
		ID:       "call-xyz",
		Function: model.FunctionDefinitionParam{Name: "streamer"},
	}

	st := &mockStreamTool{name: "streamer", chunks: []any{"hello", " world"}}
	ch := make(chan *event.Event, 4)

	// Call and collect
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, toolCall, st, ch)
	require.NoError(t, err)
	require.NotNil(t, res)
	// merged content should equal concatenation
	require.Equal(t, "hello world", res.(string))

	// Expect two partial events
	var evts []*event.Event
	for i := 0; i < 2; i++ {
		select {
		case e := <-ch:
			evts = append(evts, e)
		default:
			// drain synchronously; function sends before return
			e := <-ch
			evts = append(evts, e)
		}
	}

	require.Len(t, evts, 2)
	for i, e := range evts {
		require.NotNil(t, e)
		require.NotNil(t, e.Response)
		require.Equal(t, model.ObjectTypeToolResponse, e.Object)
		require.True(t, e.IsPartial, "event %d should be partial", i)
		require.False(t, e.Done)
		require.Equal(t, inv.InvocationID, e.InvocationID)
		require.Equal(t, inv.AgentName, e.Author)
		require.Equal(t, inv.Branch, e.Branch)
		require.Len(t, e.Choices, 1)
		require.Equal(t, model.RoleTool, e.Choices[0].Delta.Role)
		require.Equal(t, "call-xyz", e.Choices[0].Delta.ToolID)
		require.Equal(t, "call-xyz", e.Choices[0].Message.ToolID)
	}
	require.Equal(t, "hello", evts[0].Choices[0].Delta.Content)
	require.Equal(t, " world", evts[1].Choices[0].Delta.Content)
}

func TestExecuteCallableTool_ErrorWrap(t *testing.T) {
	p := NewFunctionCallResponseProcessor(false, nil)
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return nil, errors.New("e")
		},
	}
	_, _, _, err := p.executeCallableTool(context.Background(),
		model.ToolCall{Function: model.FunctionDefinitionParam{
			Name: "t",
		}}, tl,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), ErrorCallableToolExecution)
}

func TestExecuteCallableTool_ErrorWrapDropsPartialResult(t *testing.T) {
	p := NewFunctionCallResponseProcessor(false, nil)
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return map[string]any{"partial": true}, errors.New("e")
		},
	}
	_, result, _, err := p.executeCallableTool(context.Background(),
		model.ToolCall{Function: model.FunctionDefinitionParam{
			Name: "t",
		}}, tl,
	)
	require.Error(t, err)
	require.Nil(t, result)
	require.Contains(t, err.Error(), ErrorCallableToolExecution)
}

func TestExecuteCallableTool_NoRetryPolicyRejectsCanceledContext(t *testing.T) {
	p := NewFunctionCallResponseProcessor(false, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var toolCalls int
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(callCtx context.Context, _ []byte) (any, error) {
			toolCalls++
			require.ErrorIs(t, callCtx.Err(), context.Canceled)
			return "ok", nil
		},
	}
	_, result, _, err := p.executeCallableTool(ctx,
		model.ToolCall{Function: model.FunctionDefinitionParam{
			Name: "t",
		}}, tl,
	)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, toolCalls)
	require.Nil(t, result)
}

func TestConvertToolArguments_InvalidJSON(t *testing.T) {
	b := convertToolArguments(nil, "child", []byte("{"),
		transfer.TransferToolName)
	require.Nil(t, b)
}

func TestConvertToolArguments_RepairsMalformedJSON(t *testing.T) {
	enabled := true
	inv := &agent.Invocation{
		RunOptions: agent.RunOptions{
			ToolCallArgumentsJSONRepairEnabled: &enabled,
		},
	}
	b := convertToolArguments(inv, "child", []byte("{"),
		transfer.TransferToolName)
	require.NotNil(t, b)
	var req transfer.Request
	require.NoError(t, json.Unmarshal(b, &req))
	require.Equal(t, "child", req.AgentName)
	require.NotEmpty(t, req.Message)
}

func TestConvertToolArguments_RejectsLeadingProse(t *testing.T) {
	enabled := true
	inv := &agent.Invocation{
		RunOptions: agent.RunOptions{
			ToolCallArgumentsJSONRepairEnabled: &enabled,
		},
	}
	b := convertToolArguments(inv, "child", []byte(`Summary: {"message":"hi"}`),
		transfer.TransferToolName)
	require.Nil(t, b)
}

func TestProcessStreamChunk_ForwardsEvent(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{Model: &mockModel{},
		InvocationID: "i", AgentName: "a"}
	ev := event.New("i", "a")
	ch := make(chan *event.Event, 1)
	var contents []any
	var finalResult streamFinalResult
	var innerEventState streamInnerEventState
	err := f.processStreamChunk(ctx, inv,
		model.ToolCall{ID: "x"},
		tool.StreamChunk{Content: ev}, ch, &contents, &finalResult,
		&innerEventState, tool.InnerTextModeInclude, false,
	)
	require.NoError(t, err)
	select {
	case got := <-ch:
		require.NotNil(t, got)
	default:
		t.Fatal("expected an event forwarded")
	}
	require.False(t, finalResult.seen)
	require.Nil(t, finalResult.value)
}

func TestExecuteToolCall_MarshalErrorIgnored(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{AgentName: "t", Model: &mockModel{}}
	tools := map[string]tool.Tool{
		"t": &mockCallableTool{
			declaration: &tool.Declaration{Name: "t"},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return math.NaN(), nil
			},
		},
	}
	tc := model.ToolCall{
		ID: "id",
		Function: model.FunctionDefinitionParam{
			Name:      "t",
			Arguments: []byte(`{}`),
		},
	}
	execution, err := p.executeToolCall(
		ctx, inv, tc, tools, 0, nil,
	)
	require.True(t, execution.shouldIgnoreError)
	require.Error(t, err)
	require.Nil(t, execution.choices)
	require.Contains(t, err.Error(), ErrorMarshalResult)
}

// Tool that requests skipping summarization.
type skipSummCallableTool struct {
	declaration *tool.Declaration
	result      any
	skip        bool
	longRun     bool
}

func (m *skipSummCallableTool) Declaration() *tool.Declaration { return m.declaration }
func (m *skipSummCallableTool) Call(ctx context.Context, args []byte) (any, error) {
	return m.result, nil
}

// Mark that outer summarization should be skipped.
func (m *skipSummCallableTool) SkipSummarization() bool { return m.skip }

// Implement LongRunner to allow returning nil and skipping child event creation when longRun is true.
func (m *skipSummCallableTool) LongRunning() bool { return m.longRun }

// Verify SkipSummarization propagation and EndInvocation flag in the sequential path.
func TestHandleFunctionCalls_SkipSummarizationSequential_SetsEndInvocation(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	t1 := &skipSummCallableTool{
		declaration: &tool.Declaration{Name: "t1"},
		result:      map[string]any{"ok": true},
		skip:        true,
	}
	tools := map[string]tool.Tool{"t1": t1}
	inv := &agent.Invocation{InvocationID: "inv-s", AgentName: "agent"}

	req := &model.Request{Tools: tools}
	rsp := &model.Response{Model: "m", Choices: []model.Choice{{
		Message: model.Message{ToolCalls: []model.ToolCall{{
			ID: "c1", Function: model.FunctionDefinitionParam{Name: "t1", Arguments: []byte(`{}`)},
		}}},
	}}}
	evenChan := make(chan *event.Event, 10)
	defer close(evenChan)
	p.ProcessResponse(ctx, inv, req, rsp, evenChan)
	var evt *event.Event
	for e := range evenChan {
		evt = e
		break
	}
	require.NotNil(t, evt)
	require.NotNil(t, evt.Actions)
	require.True(t, evt.Actions.SkipSummarization)
	require.True(t, inv.EndInvocation, "invocation should be marked to end when skipping summarization")
}

// Verify SkipSummarization propagation in the no-child-events path (e.g., long-running returns nil).
func TestHandleFunctionCalls_SkipSummarization_NoChildEvents_SetsEndInvocation(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	t1 := &skipSummCallableTool{
		declaration: &tool.Declaration{Name: "t1"},
		// Return nil and mark as LongRunning so executeToolCall yields no choice.
		result:  nil,
		longRun: true,
		skip:    true,
	}
	tools := map[string]tool.Tool{"t1": t1}
	inv := &agent.Invocation{InvocationID: "inv-nc", AgentName: "agent"}

	req := &model.Request{Tools: tools}
	rsp := &model.Response{Model: "m", Choices: []model.Choice{{
		Message: model.Message{ToolCalls: []model.ToolCall{{
			ID: "c1", Function: model.FunctionDefinitionParam{Name: "t1", Arguments: []byte(`{}`)},
		}}},
	}}}

	evenChan := make(chan *event.Event, 10)
	defer close(evenChan)
	p.ProcessResponse(ctx, inv, req, rsp, evenChan)
	var evt *event.Event
	for e := range evenChan {
		evt = e
		break
	}
	require.NotNil(t, evt.Actions)
	require.True(t, evt.Actions.SkipSummarization, "merged event should propagate SkipSummarization when no child events")
	require.True(t, inv.EndInvocation, "invocation should end when skipping summarization")
}

// Verify SkipSummarization propagation and EndInvocation in parallel execution.
func TestHandleFunctionCalls_SkipSummarization_Parallel_PropagatesFlag(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(true, nil)

	tSkip := &skipSummCallableTool{
		declaration: &tool.Declaration{Name: "ts"},
		result:      map[string]any{"v": 1},
		skip:        true,
	}
	tOther := &mockCallableTool{declaration: &tool.Declaration{Name: "to"}, callFn: func(_ context.Context, _ []byte) (any, error) { return "ok", nil }}
	tools := map[string]tool.Tool{"ts": tSkip, "to": tOther}
	inv := &agent.Invocation{InvocationID: "inv-p", AgentName: "agent"}

	toolCalls := []model.ToolCall{
		{ID: "c1", Function: model.FunctionDefinitionParam{Name: "ts", Arguments: []byte(`{}`)}},
		{ID: "c2", Function: model.FunctionDefinitionParam{Name: "to", Arguments: []byte(`{}`)}},
	}
	rsp := &model.Response{Model: "m", Choices: []model.Choice{{Message: model.Message{ToolCalls: toolCalls}}}}

	evt, err := p.handleFunctionCalls(ctx, inv, rsp, tools, nil)
	require.NoError(t, err)
	require.NotNil(t, evt)
	require.NotNil(t, evt.Actions)
	require.True(t, evt.Actions.SkipSummarization)
	// Parallel path returns early from handleFunctionCalls (via executeToolCallsInParallel),
	// so EndInvocation is not toggled here. We only verify flag propagation.
}

func TestProcessResponse_AfterToolCallbackSkipSummarizationEndsInvocation(
	t *testing.T,
) {
	callbacks := tool.NewCallbacks()
	callbacks.RegisterAfterTool(func(
		ctx context.Context,
		args *tool.AfterToolArgs,
	) (*tool.AfterToolResult, error) {
		out, ok := args.Result.(map[string]any)
		require.True(t, ok)
		return &tool.AfterToolResult{
			SkipSummarization: out["final"] == true,
		}, nil
	})

	p := NewFunctionCallResponseProcessor(false, callbacks)
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return map[string]any{"final": true}, nil
		},
	}
	tools := map[string]tool.Tool{"t": tl}
	inv := &agent.Invocation{InvocationID: "inv-cb", AgentName: "agent"}
	req := &model.Request{Tools: tools}
	rsp := &model.Response{Model: "m", Choices: []model.Choice{{
		Message: model.Message{ToolCalls: []model.ToolCall{{
			ID: "c1",
			Function: model.FunctionDefinitionParam{
				Name:      "t",
				Arguments: []byte("{}"),
			},
		}}},
	}}}

	ch := make(chan *event.Event, 4)
	defer close(ch)
	p.ProcessResponse(context.Background(), inv, req, rsp, ch)

	var got *event.Event
	for e := range ch {
		got = e
		break
	}
	require.NotNil(t, got)
	require.NotNil(t, got.Response)
	require.NotNil(t, got.Actions)
	require.True(t, got.Actions.SkipSummarization)
	require.False(t, got.Response.Done)
	require.False(t, got.IsFinalResponse())
	require.True(t, inv.EndInvocation)
}

func TestProcessResponse_AfterToolCallbackSkipSummarization_LongRunningNilResult(
	t *testing.T,
) {
	callbacks := tool.NewCallbacks()
	callbacks.RegisterAfterTool(func(
		ctx context.Context,
		args *tool.AfterToolArgs,
	) (*tool.AfterToolResult, error) {
		require.Nil(t, args.Result)
		return &tool.AfterToolResult{SkipSummarization: true}, nil
	})

	p := NewFunctionCallResponseProcessor(false, callbacks)
	tl := &skipSummCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		result:      nil,
		longRun:     true,
	}
	tools := map[string]tool.Tool{"t": tl}
	inv := &agent.Invocation{InvocationID: "inv-nil", AgentName: "agent"}
	req := &model.Request{Tools: tools}
	rsp := &model.Response{Model: "m", Choices: []model.Choice{{
		Message: model.Message{ToolCalls: []model.ToolCall{{
			ID: "c1",
			Function: model.FunctionDefinitionParam{
				Name:      "t",
				Arguments: []byte("{}"),
			},
		}}},
	}}}

	ch := make(chan *event.Event, 4)
	defer close(ch)
	p.ProcessResponse(context.Background(), inv, req, rsp, ch)

	var got *event.Event
	for e := range ch {
		got = e
		break
	}
	require.NotNil(t, got)
	require.NotNil(t, got.Response)
	require.NotNil(t, got.Actions)
	require.True(t, got.Actions.SkipSummarization)
	require.Len(t, got.Response.Choices, 1)
	require.Equal(t, 0, got.Response.Choices[0].Index)
	require.Equal(t, "c1", got.Response.Choices[0].Message.ToolID)
	require.Equal(t, "t", got.Response.Choices[0].Message.ToolName)
	require.Empty(t, got.Response.Choices[0].Message.Content)
	require.False(t, got.Response.Done)
	require.False(t, got.IsFinalResponse())
	require.True(t, inv.EndInvocation)
}

func TestHandleFunctionCalls_AfterToolCallbackSkipSummarizationParallelError(
	t *testing.T,
) {
	callbacks := tool.NewCallbacks()
	callbacks.RegisterAfterTool(func(
		ctx context.Context,
		args *tool.AfterToolArgs,
	) (*tool.AfterToolResult, error) {
		if args.Error == nil {
			return nil, nil
		}
		return &tool.AfterToolResult{SkipSummarization: true}, nil
	})

	p := NewFunctionCallResponseProcessor(true, callbacks)
	tErr := &mockCallableTool{
		declaration: &tool.Declaration{Name: "te"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return nil, fmt.Errorf("boom")
		},
	}
	tOther := &mockCallableTool{
		declaration: &tool.Declaration{Name: "to"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return map[string]any{"ok": true}, nil
		},
	}
	tools := map[string]tool.Tool{"te": tErr, "to": tOther}
	inv := &agent.Invocation{InvocationID: "inv-perr", AgentName: "agent"}
	toolCalls := []model.ToolCall{
		{
			ID: "c1",
			Function: model.FunctionDefinitionParam{
				Name:      "te",
				Arguments: []byte("{}"),
			},
		},
		{
			ID: "c2",
			Function: model.FunctionDefinitionParam{
				Name:      "to",
				Arguments: []byte("{}"),
			},
		},
	}
	rsp := &model.Response{
		Model:   "m",
		Choices: []model.Choice{{Message: model.Message{ToolCalls: toolCalls}}},
	}

	evt, err := p.handleFunctionCalls(context.Background(), inv, rsp, tools, nil)
	require.NoError(t, err)
	require.NotNil(t, evt)
	require.NotNil(t, evt.Response)
	require.NotNil(t, evt.Actions)
	require.True(t, evt.Actions.SkipSummarization)
	require.False(t, evt.Response.Done)
	require.False(t, evt.IsFinalResponse())
}

func TestHandleFunctionCalls_AfterToolCallbackSkipSummarizationParallelLongRunningNilResult(
	t *testing.T,
) {
	callbacks := tool.NewCallbacks()
	callbacks.RegisterAfterTool(func(
		ctx context.Context,
		args *tool.AfterToolArgs,
	) (*tool.AfterToolResult, error) {
		if args.Result != nil {
			return nil, nil
		}
		return &tool.AfterToolResult{SkipSummarization: true}, nil
	})

	p := NewFunctionCallResponseProcessor(true, callbacks)
	tNil := &skipSummCallableTool{
		declaration: &tool.Declaration{Name: "tn"},
		result:      nil,
		longRun:     true,
	}
	tOther := &mockCallableTool{
		declaration: &tool.Declaration{Name: "to"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return map[string]any{"ok": true}, nil
		},
	}
	tools := map[string]tool.Tool{"to": tOther, "tn": tNil}
	inv := &agent.Invocation{InvocationID: "inv-par-nil", AgentName: "agent"}
	toolCalls := []model.ToolCall{
		{
			ID: "c1",
			Function: model.FunctionDefinitionParam{
				Name:      "to",
				Arguments: []byte("{}"),
			},
		},
		{
			ID: "c2",
			Function: model.FunctionDefinitionParam{
				Name:      "tn",
				Arguments: []byte("{}"),
			},
		},
	}
	rsp := &model.Response{
		Model:   "m",
		Choices: []model.Choice{{Message: model.Message{ToolCalls: toolCalls}}},
	}

	evt, err := p.handleFunctionCalls(context.Background(), inv, rsp, tools, nil)
	require.NoError(t, err)
	require.NotNil(t, evt)
	require.NotNil(t, evt.Response)
	require.NotNil(t, evt.Actions)
	require.True(t, evt.Actions.SkipSummarization)
	require.Len(t, evt.Response.Choices, 2)
	require.False(t, evt.Response.Done)
	require.False(t, evt.IsFinalResponse())

	indices := map[string]int{}
	var nilChoice *model.Choice
	for i := range evt.Response.Choices {
		choice := &evt.Response.Choices[i]
		indices[choice.Message.ToolID] = choice.Index
		if choice.Message.ToolID == "c2" {
			nilChoice = choice
		}
	}
	require.Equal(t, 0, indices["c1"])
	require.Equal(t, 1, indices["c2"])
	require.NotNil(t, nilChoice)
	require.Equal(t, "tn", nilChoice.Message.ToolName)
	require.Empty(t, nilChoice.Message.Content)
}

// stream tool forwarding a single final assistant message (no deltas).
type finalOnlyInnerEventStreamTool struct{ name string }

func (s *finalOnlyInnerEventStreamTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: s.name}
}
func (s *finalOnlyInnerEventStreamTool) StreamableCall(ctx context.Context, _ []byte) (*tool.StreamReader, error) {
	st := tool.NewStream(1)
	go func() {
		defer st.Writer.Close()
		// Final full assistant message only, no deltas prior.
		inner := event.New("inv-final", "child", event.WithResponse(&model.Response{Choices: []model.Choice{{
			Message: model.Message{Role: model.RoleAssistant, Content: "final"},
		}}}))
		inner.Branch = "br"
		st.Writer.Send(tool.StreamChunk{Content: inner}, nil)
	}()
	return st.Reader, nil
}

// Ensure the final full inner assistant message is forwarded when there were no prior deltas.
func TestExecuteStreamableTool_ForwardsFinalOnlyInnerMessage(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{InvocationID: "inv-final", AgentName: "parent", Branch: "br", Model: &mockModel{}}
	tc := model.ToolCall{ID: "c1", Function: model.FunctionDefinitionParam{Name: "inner-final"}}
	st := &finalOnlyInnerEventStreamTool{name: "inner-final"}
	ch := make(chan *event.Event, 2)

	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	require.Equal(t, "final", res.(string))

	// Exactly one forwarded event (the final full assistant message)
	select {
	case e := <-ch:
		require.NotNil(t, e)
		require.Equal(t, inv.InvocationID, e.InvocationID)
		require.Equal(t, inv.Branch, e.Branch)
		require.NotNil(t, e.Response)
		require.False(t, e.Response.IsPartial)
		require.Equal(t, model.RoleAssistant, e.Choices[0].Message.Role)
		require.Equal(t, "final", e.Choices[0].Message.Content)
	default:
		t.Fatalf("expected the final inner assistant message to be forwarded")
	}

	// And no more events
	select {
	case <-ch:
		t.Fatalf("did not expect more than one forwarded event")
	default:
	}
}

// Minimal callable tool used by tests above
type mockTransferCallableTool struct {
	declaration *tool.Declaration
	callFn      func(ctx context.Context, args []byte) (any, error)
}

func (m *mockTransferCallableTool) Declaration() *tool.Declaration { return m.declaration }
func (m *mockTransferCallableTool) Call(ctx context.Context, args []byte) (any, error) {
	return m.callFn(ctx, args)
}

// prefTool implements both StreamableTool and CallableTool, with a stream
// preference toggle to validate isStreamable logic.
type prefTool struct {
	name        string
	preferInner bool
	innerText   tool.InnerTextMode
}

func (p *prefTool) Declaration() *tool.Declaration                  { return &tool.Declaration{Name: p.name} }
func (p *prefTool) StreamInner() bool                               { return p.preferInner }
func (p *prefTool) InnerTextMode() tool.InnerTextMode               { return p.innerText }
func (p *prefTool) Call(ctx context.Context, _ []byte) (any, error) { return "called:" + p.name, nil }
func (p *prefTool) StreamableCall(ctx context.Context, _ []byte) (*tool.StreamReader, error) {
	s := tool.NewStream(2)
	go func() {
		defer s.Writer.Close()
		s.Writer.Send(tool.StreamChunk{Content: "streamed:" + p.name}, nil)
	}()
	return s.Reader, nil
}

// Ensure executeTool respects streamInnerPreference: when false, fallback to callable path.
func TestExecuteTool_RespectsStreamInnerPreference(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{InvocationID: "inv-pref", AgentName: "tester", Model: &mockModel{}}
	toolCall := model.ToolCall{ID: "call-1", Function: model.FunctionDefinitionParam{Name: "pref"}}
	ch := make(chan *event.Event, 2)

	// preferInner=false => should call callable path
	pt := &prefTool{name: "pref", preferInner: false}
	_, res, _, _, err := f.executeTool(ctx, inv, toolCall, pt, ch)
	require.NoError(t, err)
	str, _ := res.(string)
	require.Equal(t, "called:pref", str)
	require.Equal(t, 0, len(ch), "should not emit streaming events when inner disabled")

	// preferInner=true => should stream
	pt.preferInner = true
	_, res2, _, _, err := f.executeTool(ctx, inv, toolCall, pt, ch)
	require.NoError(t, err)
	str2, _ := res2.(string)
	require.Equal(t, "streamed:pref", str2)
	// Should have at least one partial tool.response
	select {
	case e := <-ch:
		require.NotNil(t, e)
		require.Equal(t, model.ObjectTypeToolResponse, e.Object)
		require.True(t, e.IsPartial)
	default:
		t.Fatalf("expected a partial tool.response event when streaming")
	}
}

func TestExecuteStreamableTool_HidesInnerAssistantText(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{
		InvocationID: "inv-inner-text",
		AgentName:    "tester",
		Model:        &mockModel{},
	}
	toolCall := model.ToolCall{
		ID:       "call-inner-text",
		Function: model.FunctionDefinitionParam{Name: "pref"},
	}
	partText := "part-text"

	toolCallEvent := &event.Event{
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role: model.RoleAssistant,
					ContentParts: []model.ContentPart{
						{
							Type: model.ContentTypeText,
							Text: &partText,
						},
						{
							Type: model.ContentTypeFile,
							File: &model.File{Name: "report.txt"},
						},
					},
					ToolCalls: []model.ToolCall{{
						ID: "child-tool",
						Function: model.FunctionDefinitionParam{
							Name:      "lookup",
							Arguments: []byte(`{"q":"x"}`),
						},
					}},
				},
			}},
		},
	}
	textEvent := &event.Event{
		Response: &model.Response{
			Object: model.ObjectTypeChatCompletionChunk,
			Choices: []model.Choice{{
				Delta: model.Message{Content: "hello"},
			}},
		},
	}

	st := &innerTextPrefStreamTool{
		name:      "pref",
		innerText: tool.InnerTextModeExclude,
		chunks: []any{
			toolCallEvent,
			textEvent,
		},
	}
	ch := make(chan *event.Event, 4)
	_, res, _, _, err := f.executeStreamableTool(
		ctx,
		inv,
		toolCall,
		st,
		ch,
	)
	require.NoError(t, err)
	require.Equal(t, "hello", res)

	var forwarded []*event.Event
	for len(ch) > 0 {
		evt := <-ch
		forwarded = append(forwarded, evt)
	}
	require.Len(t, forwarded, 1)
	require.Len(t, forwarded[0].Choices, 1)
	require.Len(t, forwarded[0].Choices[0].Message.ToolCalls, 1)
	require.Empty(t, forwarded[0].Choices[0].Message.Content)
	require.Len(t, forwarded[0].Choices[0].Message.ContentParts, 1)
	require.Equal(
		t,
		model.ContentTypeFile,
		forwarded[0].Choices[0].Message.ContentParts[0].Type,
	)
}

func TestFilterForwardedInnerTextEvent_DropsTextOnlyContentParts(t *testing.T) {
	partText := "secret"
	ev := &event.Event{
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role: model.RoleAssistant,
					ContentParts: []model.ContentPart{{
						Type: model.ContentTypeText,
						Text: &partText,
					}},
				},
			}},
		},
	}

	filtered, shouldEmit := filterForwardedInnerTextEvent(
		ev,
		tool.InnerTextModeExclude,
	)
	require.False(t, shouldEmit)
	require.NotNil(t, filtered)
	require.Empty(t, filtered.Response.Choices[0].Message.ContentParts)
}

func TestFilterForwardedInnerTextEvent_PreservesNonTextContentParts(
	t *testing.T,
) {
	partText := "hidden"
	ev := &event.Event{
		Response: &model.Response{
			Object: model.ObjectTypeChatCompletionChunk,
			Choices: []model.Choice{{
				Delta: model.Message{
					ContentParts: []model.ContentPart{
						{
							Type: model.ContentTypeText,
							Text: &partText,
						},
						{
							Type: model.ContentTypeImage,
							Image: &model.Image{
								URL: "https://example.com/image.png",
							},
						},
					},
				},
			}},
		},
	}

	filtered, shouldEmit := filterForwardedInnerTextEvent(
		ev,
		tool.InnerTextModeExclude,
	)
	require.True(t, shouldEmit)
	require.NotNil(t, filtered)
	require.Len(t, filtered.Response.Choices[0].Delta.ContentParts, 1)
	require.Equal(
		t,
		model.ContentTypeImage,
		filtered.Response.Choices[0].Delta.ContentParts[0].Type,
	)
}

func TestInnerTextModeForTool_NilAndNamedTool(t *testing.T) {
	const toolName = "inner-text-pref"

	require.Equal(
		t,
		tool.InnerTextModeInclude,
		innerTextModeForTool(nil),
	)
	require.Equal(
		t,
		tool.InnerTextModeInclude,
		innerTextModeForTool(&mockStreamTool{name: toolName}),
	)

	baseTool := &innerTextPrefStreamTool{
		name:      toolName,
		innerText: tool.InnerTextModeExclude,
	}
	namedTools := itool.NewNamedToolSet(&mockToolSet{
		tools: []tool.Tool{baseTool},
	}).Tools(context.Background())
	require.Len(t, namedTools, 1)
	namedStreamTool, ok := namedTools[0].(tool.StreamableTool)
	require.True(t, ok)
	require.Equal(
		t,
		tool.InnerTextModeExclude,
		innerTextModeForTool(namedStreamTool),
	)
}

func TestShouldEmitFilteredInnerEvent_SupplementalSignals(t *testing.T) {
	const errMessage = "boom"
	tests := []struct {
		name string
		ev   *event.Event
		want bool
	}{
		{
			name: "nil event",
			want: false,
		},
		{
			name: "state delta",
			ev: &event.Event{
				StateDelta: map[string][]byte{"k": []byte("v")},
			},
			want: true,
		},
		{
			name: "error event",
			ev: &event.Event{
				Response: &model.Response{
					Error: &model.ResponseError{Message: errMessage},
				},
			},
			want: true,
		},
		{
			name: "tool response object",
			ev: &event.Event{
				Response: &model.Response{
					Object: model.ObjectTypeToolResponse,
				},
			},
			want: true,
		},
		{
			name: "chat completion object",
			ev: &event.Event{
				Response: &model.Response{
					Object: model.ObjectTypeChatCompletion,
				},
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(
				t,
				tc.want,
				shouldEmitFilteredInnerEvent(tc.ev),
			)
		})
	}
}

func TestClearForwardedMessageText_NilMessage(t *testing.T) {
	require.False(t, clearForwardedMessageText(nil))
}

func TestRemoveForwardedTextContentParts_NoText(t *testing.T) {
	parts := []model.ContentPart{{
		Type: model.ContentTypeImage,
		Image: &model.Image{
			URL: "https://example.com/image.png",
		},
	}}

	filtered, removed := removeForwardedTextContentParts(parts)
	require.False(t, removed)
	require.Equal(t, parts, filtered)
}

func TestResponseHasForwardablePayload_SupplementalCases(t *testing.T) {
	const errMessage = "boom"
	finishStop := "stop"
	partText := "visible"
	tests := []struct {
		name string
		rsp  *model.Response
		want bool
	}{
		{
			name: "nil response",
			want: false,
		},
		{
			name: "response error",
			rsp: &model.Response{
				Error: &model.ResponseError{Message: errMessage},
			},
			want: true,
		},
		{
			name: "message content parts",
			rsp: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						ContentParts: []model.ContentPart{{
							Type: model.ContentTypeText,
							Text: &partText,
						}},
					},
				}},
			},
			want: true,
		},
		{
			name: "finish reason",
			rsp: &model.Response{
				Choices: []model.Choice{{
					FinishReason: &finishStop,
				}},
			},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(
				t,
				tc.want,
				responseHasForwardablePayload(tc.rsp),
			)
		})
	}
}

func TestMergeParallelToolCallResponseEvents_PropagatesSkipSummarization(t *testing.T) {
	e1 := event.New("inv", "a", event.WithResponse(&model.Response{Model: "m1"}))
	e2 := event.New("inv", "a", event.WithResponse(&model.Response{Model: "m1"}))
	e2.Actions = &event.EventActions{SkipSummarization: true}

	merged := mergeParallelToolCallResponseEvents([]*event.Event{e1, e2})
	require.NotNil(t, merged)
	require.NotNil(t, merged.Actions)
	require.True(t, merged.Actions.SkipSummarization)
}

func TestMergeParallelToolCallResponseEvents_ReturnsNilOnEmptyInput(t *testing.T) {
	merged := mergeParallelToolCallResponseEvents(nil)
	require.Nil(t, merged)

	merged = mergeParallelToolCallResponseEvents([]*event.Event{})
	require.Nil(t, merged)
}

func TestMergeParallelToolCallResponseEvents_MergesStateDelta(t *testing.T) {
	e1 := event.New("inv1", "author", event.WithResponse(&model.Response{Model: "m"}))
	e1.StateDelta = map[string][]byte{"k1": []byte("v1")}

	e2 := event.New("inv2", "author", event.WithResponse(&model.Response{Model: "m"}))
	e2.StateDelta = map[string][]byte{
		"k2": []byte("v2"),
		"k1": []byte("override"),
	}

	merged := mergeParallelToolCallResponseEvents([]*event.Event{e1, e2})
	require.NotNil(t, merged)
	require.Equal(t, []byte("override"), merged.StateDelta["k1"])
	require.Equal(t, []byte("v2"), merged.StateDelta["k2"])
}

func TestMergeParallelToolCallResponseEvents_MergesToolCallArgs(t *testing.T) {
	e1 := event.New("inv1", "author", event.WithResponse(&model.Response{Model: "m"}))
	require.NoError(t, event.SetExtension(
		e1,
		event.ToolCallArgsExtensionKey,
		map[string]string{"call-1": `{"action":"query"}`},
	))

	e2 := event.New("inv2", "author", event.WithResponse(&model.Response{Model: "m"}))
	require.NoError(t, event.SetExtension(
		e2,
		event.ToolCallArgsExtensionKey,
		map[string]string{"call-2": `{"action":"set"}`},
	))

	merged := mergeParallelToolCallResponseEvents([]*event.Event{e1, e2})
	require.NotNil(t, merged)
	argsByID, ok, err := event.GetExtension[map[string]string](
		merged,
		event.ToolCallArgsExtensionKey,
	)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, `{"action":"query"}`, argsByID["call-1"])
	require.Equal(t, `{"action":"set"}`, argsByID["call-2"])
}

func TestMergeParallelToolCallResponseEvents_FallbackWithoutBaseEvent(t *testing.T) {
	merged := mergeParallelToolCallResponseEvents([]*event.Event{nil, nil})
	require.NotNil(t, merged)
	require.Equal(t, "", merged.InvocationID)
	require.Equal(t, "", merged.Author)
	require.NotNil(t, merged.Response)
	require.Equal(t, "unknown", merged.Response.Model)
	require.Empty(t, merged.StateDelta)
}

// Ensure FunctionTool configured to skip summarization ends the turn.
func TestHandleFunctionCalls_FunctionTool_SkipSummarization_EndInvocation(
	t *testing.T,
) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	// Build a simple function tool returning a small map.
	fn := func(_ context.Context, _ struct{}) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	}
	ft := function.NewFunctionTool(fn,
		function.WithName("ft"),
		function.WithSkipSummarization(true),
	)
	tools := map[string]tool.Tool{"ft": ft}
	inv := &agent.Invocation{InvocationID: "inv-ft", AgentName: "a"}
	req := &model.Request{Tools: tools}
	rsp := &model.Response{Model: "m", Choices: []model.Choice{{
		Message: model.Message{ToolCalls: []model.ToolCall{{
			ID: "c1",
			Function: model.FunctionDefinitionParam{
				Name: "ft", Arguments: []byte(`{}`),
			},
		}}},
	}}}
	ch := make(chan *event.Event, 4)
	defer close(ch)
	p.ProcessResponse(ctx, inv, req, rsp, ch)
	var got *event.Event
	for e := range ch {
		got = e
		break
	}
	require.NotNil(t, got)
	require.NotNil(t, got.Actions)
	require.True(t, got.Actions.SkipSummarization)
	require.True(t, inv.EndInvocation)
}

// Ensure StreamableFunctionTool with skip flag ends the turn as well.
func TestHandleFunctionCalls_StreamableFunctionTool_SkipSummarization_EndInvocation(
	t *testing.T,
) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)
	// stream returns one chunk then closes
	sfn := func(_ context.Context, _ struct{}) (*tool.StreamReader, error) {
		s := tool.NewStream(1)
		go func() {
			defer s.Writer.Close()
			_ = s.Writer.Send(tool.StreamChunk{Content: "ok"}, nil)
		}()
		return s.Reader, nil
	}
	st := function.NewStreamableFunctionTool[struct{}, string](
		sfn,
		function.WithName("st"),
		function.WithSkipSummarization(true),
	)
	tools := map[string]tool.Tool{"st": st}
	inv := &agent.Invocation{InvocationID: "inv-st", AgentName: "a",
		Model: &mockModel{},
	}
	req := &model.Request{Tools: tools}
	rsp := &model.Response{Model: "m", Choices: []model.Choice{{
		Message: model.Message{ToolCalls: []model.ToolCall{{
			ID: "c1",
			Function: model.FunctionDefinitionParam{
				Name: "st", Arguments: []byte(`{}`),
			},
		}}},
	}}}
	ch := make(chan *event.Event, 8)
	defer close(ch)
	p.ProcessResponse(ctx, inv, req, rsp, ch)
	// Drain until we see the non-partial tool.response
	var final *event.Event
	for e := range ch {
		if e != nil && e.Response != nil && !e.IsPartial &&
			e.Object == model.ObjectTypeToolResponse {
			final = e
			break
		}
	}
	require.NotNil(t, final)
	require.NotNil(t, final.Actions)
	require.True(t, final.Actions.SkipSummarization)
	require.True(t, inv.EndInvocation)
}

// Ensure NamedTool wrapper still propagates the skip summarization flag.
func TestHandleFunctionCalls_NamedTool_PropagatesSkipSummarization(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)
	fn := func(_ context.Context, _ struct{}) (map[string]int, error) {
		return map[string]int{"v": 1}, nil
	}
	ft := function.NewFunctionTool(fn,
		function.WithName("raw"),
		function.WithSkipSummarization(true),
	)
	// Wrap into NamedToolSet to prefix the name.
	nts := itool.NewNamedToolSet(&mockToolSet{tools: []tool.Tool{ft}})
	ts := nts.Tools(ctx)
	require.Len(t, ts, 1)
	named := ts[0]
	name := named.Declaration().Name
	tools := map[string]tool.Tool{name: named}

	inv := &agent.Invocation{InvocationID: "inv-nt", AgentName: "ag"}
	req := &model.Request{Tools: tools}
	rsp := &model.Response{Model: "m", Choices: []model.Choice{{
		Message: model.Message{ToolCalls: []model.ToolCall{{
			ID: "c1",
			Function: model.FunctionDefinitionParam{
				Name: name, Arguments: []byte(`{}`),
			},
		}}},
	}}}
	ch := make(chan *event.Event, 4)
	defer close(ch)
	p.ProcessResponse(ctx, inv, req, rsp, ch)
	var got *event.Event
	for e := range ch {
		got = e
		break
	}
	require.NotNil(t, got)
	require.NotNil(t, got.Actions)
	require.True(t, got.Actions.SkipSummarization)
	require.True(t, inv.EndInvocation)
}

// stream tool sending struct chunks to exercise JSON marshaling path
type structStreamTool struct{ name string }

func (s *structStreamTool) Declaration() *tool.Declaration { return &tool.Declaration{Name: s.name} }
func (s *structStreamTool) StreamableCall(ctx context.Context, _ []byte) (*tool.StreamReader, error) {
	st := tool.NewStream(2)
	go func() {
		defer st.Writer.Close()
		st.Writer.Send(tool.StreamChunk{Content: struct {
			A int `json:"a"`
		}{A: 1}}, nil)
		st.Writer.Send(tool.StreamChunk{Content: struct {
			B string `json:"b"`
		}{B: "x"}}, nil)
	}()
	return st.Reader, nil
}

func TestExecuteStreamableTool_ChunkStructJSON(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{InvocationID: "inv-json", AgentName: "tester", Branch: "br", Model: &mockModel{}}
	tc := model.ToolCall{ID: "c1", Function: model.FunctionDefinitionParam{Name: "s"}}
	st := &structStreamTool{name: "s"}
	ch := make(chan *event.Event, 4)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	// merged should be concatenation of marshaled chunks
	require.Equal(t, `{"a":1}{"b":"x"}`, res.(string))
}

type finalResultStreamTool struct {
	name       string
	result     any
	stateDelta map[string][]byte
}

func finalStreamChunkContent(result any, stateDelta map[string][]byte) any {
	if len(stateDelta) == 0 {
		return tool.FinalResultChunk{Result: result}
	}
	return tool.FinalResultStateChunk{
		Result:     result,
		StateDelta: stateDelta,
	}
}

func (s *finalResultStreamTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: s.name}
}

func (s *finalResultStreamTool) StreamableCall(
	ctx context.Context,
	_ []byte,
) (*tool.StreamReader, error) {
	st := tool.NewStream(4)
	go func() {
		defer st.Writer.Close()
		st.Writer.Send(tool.StreamChunk{Content: "line-1"}, nil)
		st.Writer.Send(tool.StreamChunk{
			Content: finalStreamChunkContent(s.result, s.stateDelta),
		}, nil)
	}()
	return st.Reader, nil
}

type errorThenFinalResultStreamTool struct{ name string }

func (s *errorThenFinalResultStreamTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: s.name}
}

func (s *errorThenFinalResultStreamTool) StructuredStreamErrors() bool { return true }

func (s *errorThenFinalResultStreamTool) TRPCAgentGoStructuredStreamErrorsOptIn() bool {
	return true
}

func (s *errorThenFinalResultStreamTool) StreamableCall(
	ctx context.Context,
	_ []byte,
) (*tool.StreamReader, error) {
	st := tool.NewStream(4)
	go func() {
		defer st.Writer.Close()
		st.Writer.Send(tool.StreamChunk{
			Content: event.NewErrorEvent(
				"inner-inv",
				"inner-agent",
				agent.ErrorTypeAgentCallbackError,
				"after callback failed",
			),
		}, nil)
		st.Writer.Send(tool.StreamChunk{
			Content: finalStreamChunkContent(
				"stale-result",
				map[string][]byte{"final": []byte(`"stale"`)},
			),
		}, nil)
	}()
	return st.Reader, nil
}

type retryingNodeErrorThenFinalResultStreamTool struct{ name string }

func (s *retryingNodeErrorThenFinalResultStreamTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: s.name}
}

func (s *retryingNodeErrorThenFinalResultStreamTool) StructuredStreamErrors() bool {
	return true
}

func (s *retryingNodeErrorThenFinalResultStreamTool) TRPCAgentGoStructuredStreamErrorsOptIn() bool {
	return true
}

func (s *retryingNodeErrorThenFinalResultStreamTool) StreamableCall(
	ctx context.Context,
	_ []byte,
) (*tool.StreamReader, error) {
	st := tool.NewStream(4)
	go func() {
		defer st.Writer.Close()
		st.Writer.Send(tool.StreamChunk{
			Content: graph.NewNodeErrorEvent(
				graph.WithNodeEventInvocationID("inner-inv"),
				graph.WithNodeEventNodeID("retrying"),
				graph.WithNodeEventNodeType(graph.NodeTypeFunction),
				graph.WithNodeEventError("retry me"),
				graph.WithNodeEventRetrying(true),
			),
		}, nil)
		st.Writer.Send(tool.StreamChunk{
			Content: finalStreamChunkContent(
				"ok",
				map[string][]byte{"final": []byte(`"ok"`)},
			),
		}, nil)
	}()
	return st.Reader, nil
}

type retryingToolResponseErrorThenFinalResultStreamTool struct{ name string }

func (s *retryingToolResponseErrorThenFinalResultStreamTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: s.name}
}

func (s *retryingToolResponseErrorThenFinalResultStreamTool) StructuredStreamErrors() bool {
	return true
}

func (s *retryingToolResponseErrorThenFinalResultStreamTool) TRPCAgentGoStructuredStreamErrorsOptIn() bool {
	return true
}

func (s *retryingToolResponseErrorThenFinalResultStreamTool) StreamableCall(
	ctx context.Context,
	_ []byte,
) (*tool.StreamReader, error) {
	st := tool.NewStream(5)
	go func() {
		defer st.Writer.Close()
		st.Writer.Send(tool.StreamChunk{
			Content: graph.NewToolExecutionEvent(
				graph.WithToolEventInvocationID("inner-inv"),
				graph.WithToolEventToolName("retrying-tool"),
				graph.WithToolEventToolID("tool-1"),
				graph.WithToolEventNodeID("retrying"),
				graph.WithToolEventPhase(graph.ToolExecutionPhaseComplete),
				graph.WithToolEventError(errors.New("retry me")),
				graph.WithToolEventIncludeResponse(true),
			),
		}, nil)
		st.Writer.Send(tool.StreamChunk{
			Content: graph.NewNodeErrorEvent(
				graph.WithNodeEventInvocationID("inner-inv"),
				graph.WithNodeEventNodeID("retrying"),
				graph.WithNodeEventNodeType(graph.NodeTypeFunction),
				graph.WithNodeEventError("retry me"),
				graph.WithNodeEventRetrying(true),
			),
		}, nil)
		st.Writer.Send(tool.StreamChunk{
			Content: finalStreamChunkContent(
				"ok",
				map[string][]byte{"final": []byte(`"ok"`)},
			),
		}, nil)
	}()
	return st.Reader, nil
}

func TestExecuteStreamableTool_PreservesFinalResultChunk(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{
		InvocationID: "inv-final-result",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID:       "c1",
		Function: model.FunctionDefinitionParam{Name: "final"},
	}
	st := &finalResultStreamTool{
		name:   "final",
		result: map[string]any{"status": "ok"},
	}
	ch := make(chan *event.Event, 4)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"status": "ok"}, res)

	select {
	case evt := <-ch:
		require.NotNil(t, evt)
		require.True(t, evt.IsPartial)
		require.Equal(t, "line-1", evt.Choices[0].Delta.Content)
	default:
		t.Fatalf("expected a partial event from streamed output")
	}
}

func TestExecuteStreamableTool_FinalResultChunkEmitsStateDelta(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{
		InvocationID: "inv-final-delta",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID:       "c1",
		Function: model.FunctionDefinitionParam{Name: "final"},
	}
	st := &finalResultStreamTool{
		name:       "final",
		result:     map[string]any{"status": "ok"},
		stateDelta: map[string][]byte{"final": []byte(`"ok"`)},
	}
	ch := make(chan *event.Event, 4)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"status": "ok"}, res)

	first := <-ch
	require.NotNil(t, first)
	require.True(t, first.IsPartial)
	require.Equal(t, "line-1", first.Choices[0].Delta.Content)

	second := <-ch
	require.NotNil(t, second)
	require.True(t, second.IsPartial)
	require.Empty(t, second.Choices[0].Delta.Content)
	require.Equal(t, []byte(`"ok"`), second.StateDelta["final"])
}

func TestExecuteStreamableTool_FinalResultChunkStateDeltaUsesAgentInjection(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	parentInv := agent.NewInvocation(
		agent.WithInvocationID("parent-inv"),
		agent.WithInvocationBranch("root"),
		agent.WithInvocationEventFilterKey("root"),
		agent.WithInvocationRunOptions(agent.RunOptions{
			RequestID: "req-final-delta",
		}),
	)
	inv := parentInv.Clone(
		agent.WithInvocationID("child-inv"),
		agent.WithInvocationBranch("root/tester"),
		agent.WithInvocationEventFilterKey("root/tester"),
		agent.WithInvocationModel(&mockModel{}),
	)
	inv.AgentName = "tester"
	tc := model.ToolCall{
		ID:       "c1",
		Function: model.FunctionDefinitionParam{Name: "final"},
	}
	st := &finalResultStreamTool{
		name:       "final",
		result:     map[string]any{"status": "ok"},
		stateDelta: map[string][]byte{"final": []byte(`"ok"`)},
	}
	ch := make(chan *event.Event, 4)
	_, _, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	<-ch
	second := <-ch
	require.NotNil(t, second)
	require.Equal(t, "req-final-delta", second.RequestID)
	require.Equal(t, "child-inv", second.InvocationID)
	require.Equal(t, "parent-inv", second.ParentInvocationID)
	require.Equal(t, "root/tester", second.Branch)
	require.Equal(t, "root/tester", second.FilterKey)
	require.Equal(t, []byte(`"ok"`), second.StateDelta["final"])
}

func TestExecuteStreamableTool_FinalResultStateChunkNilResultOverridesMergedContent(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{
		InvocationID: "inv-final-nil",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID:       "c1",
		Function: model.FunctionDefinitionParam{Name: "final"},
	}
	st := &finalResultStreamTool{
		name:       "final",
		stateDelta: map[string][]byte{"final": []byte(`"ok"`)},
	}
	ch := make(chan *event.Event, 4)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	require.Nil(t, res)

	first := <-ch
	require.NotNil(t, first)
	require.True(t, first.IsPartial)
	require.Equal(t, "line-1", first.Choices[0].Delta.Content)

	second := <-ch
	require.NotNil(t, second)
	require.True(t, second.IsPartial)
	require.Equal(t, []byte(`"ok"`), second.StateDelta["final"])
}

func TestExecuteStreamableTool_FinalResultChunkNilResultFallsBackToMergedContent(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{
		InvocationID: "inv-final-nil-merge",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID:       "c1",
		Function: model.FunctionDefinitionParam{Name: "final"},
	}
	st := &finalResultStreamTool{name: "final"}
	ch := make(chan *event.Event, 4)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	require.Equal(t, "line-1", res)

	first := <-ch
	require.NotNil(t, first)
	require.True(t, first.IsPartial)
	require.Equal(t, "line-1", first.Choices[0].Delta.Content)

	select {
	case evt := <-ch:
		require.Failf(t, "unexpected extra event", "%#v", evt)
	default:
	}
}

func TestExecuteStreamableTool_ErrorEventStopsBeforeStaleFinalResult(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{
		InvocationID: "inv-final-error",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID:       "c1",
		Function: model.FunctionDefinitionParam{Name: "final"},
	}
	st := &errorThenFinalResultStreamTool{name: "final"}
	ch := make(chan *event.Event, 4)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.Error(t, err)
	require.Nil(t, res)

	evt := <-ch
	require.NotNil(t, evt)
	require.Equal(t, model.ObjectTypeError, evt.Object)
	require.NotNil(t, evt.Error)
	require.Equal(t, "after callback failed", evt.Error.Message)

	select {
	case extra := <-ch:
		t.Fatalf("unexpected event after terminal error: %#v", extra)
	default:
	}
}

func TestExecuteStreamableTool_RetryingNodeErrorDoesNotStopStream(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{
		InvocationID: "inv-retrying-node-error",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID:       "c1",
		Function: model.FunctionDefinitionParam{Name: "final"},
	}
	st := &retryingNodeErrorThenFinalResultStreamTool{name: "final"}
	ch := make(chan *event.Event, 4)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	require.Equal(t, "ok", res)

	first := <-ch
	require.NotNil(t, first)
	require.Equal(t, graph.ObjectTypeGraphNodeError, first.Object)
	require.NotNil(t, first.Error)
	require.Contains(t, first.StateDelta, graph.MetadataKeyNode)

	second := <-ch
	require.NotNil(t, second)
	require.True(t, second.IsPartial)
	require.Equal(t, []byte(`"ok"`), second.StateDelta["final"])
}

func TestExecuteStreamableTool_RetryingToolResponseErrorDoesNotStopStream(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{
		InvocationID: "inv-retrying-tool-error",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID:       "c1",
		Function: model.FunctionDefinitionParam{Name: "final"},
	}
	st := &retryingToolResponseErrorThenFinalResultStreamTool{name: "final"}
	ch := make(chan *event.Event, 8)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	require.Equal(t, "ok", res)

	first := <-ch
	require.NotNil(t, first)
	require.Equal(t, model.ObjectTypeToolResponse, first.Object)
	require.NotNil(t, first.Response)
	require.NotNil(t, first.Response.Error)
	require.Contains(t, first.StateDelta, graph.MetadataKeyTool)

	second := <-ch
	require.NotNil(t, second)
	require.Equal(t, graph.ObjectTypeGraphNodeError, second.Object)
	require.NotNil(t, second.Error)
	require.Contains(t, second.StateDelta, graph.MetadataKeyNode)

	third := <-ch
	require.NotNil(t, third)
	require.True(t, third.IsPartial)
	require.Equal(t, []byte(`"ok"`), third.StateDelta["final"])
}

type terminalToolResponseErrorStreamTool struct{ name string }

func (s *terminalToolResponseErrorStreamTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: s.name}
}

func (s *terminalToolResponseErrorStreamTool) StructuredStreamErrors() bool { return true }

func (s *terminalToolResponseErrorStreamTool) TRPCAgentGoStructuredStreamErrorsOptIn() bool {
	return true
}

func (s *terminalToolResponseErrorStreamTool) StreamableCall(
	ctx context.Context,
	_ []byte,
) (*tool.StreamReader, error) {
	st := tool.NewStream(2)
	go func() {
		defer st.Writer.Close()
		st.Writer.Send(tool.StreamChunk{
			Content: graph.NewToolExecutionEvent(
				graph.WithToolEventInvocationID("inner-inv"),
				graph.WithToolEventToolName("terminal-tool"),
				graph.WithToolEventToolID("tool-1"),
				graph.WithToolEventNodeID("terminal"),
				graph.WithToolEventPhase(graph.ToolExecutionPhaseComplete),
				graph.WithToolEventError(errors.New("boom")),
				graph.WithToolEventIncludeResponse(true),
			),
		}, nil)
	}()
	return st.Reader, nil
}

func TestExecuteStreamableTool_TerminalToolResponseErrorStopsStream(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{
		InvocationID: "inv-terminal-tool-error",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID:       "c1",
		Function: model.FunctionDefinitionParam{Name: "final"},
	}
	st := &terminalToolResponseErrorStreamTool{name: "final"}
	ch := make(chan *event.Event, 4)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.Error(t, err)
	require.Nil(t, res)

	evt := <-ch
	require.NotNil(t, evt)
	require.Equal(t, model.ObjectTypeToolResponse, evt.Object)
	require.NotNil(t, evt.Response)
	require.NotNil(t, evt.Response.Error)
	require.Contains(t, evt.StateDelta, graph.MetadataKeyTool)
}

func TestProcessStreamChunk_PointerFinalResultChunkMarksSeen(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{
		InvocationID: "inv-final-pointer",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID:       "c1",
		Function: model.FunctionDefinitionParam{Name: "final"},
	}
	var contents []any
	finalResult := streamFinalResult{}
	var innerEventState streamInnerEventState
	ch := make(chan *event.Event, 1)
	err := f.processStreamChunk(
		ctx,
		inv,
		tc,
		tool.StreamChunk{
			Content: &tool.FinalResultStateChunk{
				StateDelta: map[string][]byte{"final": []byte(`"ok"`)},
			},
		},
		ch,
		&contents,
		&finalResult,
		&innerEventState,
		tool.InnerTextModeInclude,
		false,
	)
	require.NoError(t, err)
	require.True(t, finalResult.seen)
	require.Nil(t, finalResult.value)
	require.Empty(t, contents)

	evt := <-ch
	require.NotNil(t, evt)
	require.True(t, evt.IsPartial)
	require.Equal(t, []byte(`"ok"`), evt.StateDelta["final"])
}

func TestProcessStreamChunk_NilPointerFinalResultChunkDoesNotMarkSeen(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{Model: &mockModel{}}
	tc := model.ToolCall{ID: "c1", Function: model.FunctionDefinitionParam{Name: "final"}}
	var contents []any
	finalResult := streamFinalResult{}
	var innerEventState streamInnerEventState
	ch := make(chan *event.Event, 1)
	err := f.processStreamChunk(
		ctx,
		inv,
		tc,
		tool.StreamChunk{Content: (*tool.FinalResultChunk)(nil)},
		ch,
		&contents,
		&finalResult,
		&innerEventState,
		tool.InnerTextModeInclude,
		false,
	)
	require.NoError(t, err)
	require.False(t, finalResult.seen)
	require.Nil(t, finalResult.value)
	require.Empty(t, contents)
	require.Len(t, ch, 0)
}

type structuredErrorPreferenceStreamTool struct {
	name        string
	structured  bool
	sawFlag     bool
	streamChunk tool.StreamChunk
}

type structuredErrorOptInStreamTool struct {
	structuredErrorPreferenceStreamTool
}

func (s *structuredErrorPreferenceStreamTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: s.name}
}

func (s *structuredErrorPreferenceStreamTool) StructuredStreamErrors() bool {
	return s.structured
}

func (s *structuredErrorOptInStreamTool) TRPCAgentGoStructuredStreamErrorsOptIn() bool {
	return s.structured
}

func (s *structuredErrorPreferenceStreamTool) StreamableCall(
	ctx context.Context,
	_ []byte,
) (*tool.StreamReader, error) {
	s.sawFlag = tool.StructuredStreamErrorsFromContext(ctx)
	st := tool.NewStream(1)
	go func() {
		defer st.Writer.Close()
		st.Writer.Send(s.streamChunk, nil)
	}()
	return st.Reader, nil
}

func TestExecuteStreamableTool_DefaultDoesNotEnableStructuredStreamErrors(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{
		InvocationID: "inv-unstructured-default",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID:       "c1",
		Function: model.FunctionDefinitionParam{Name: "plain"},
	}
	st := &structuredErrorPreferenceStreamTool{
		name: "plain",
		streamChunk: tool.StreamChunk{
			Content: event.NewErrorEvent(
				"inv-unstructured-default",
				"child",
				model.ErrorTypeFlowError,
				"boom",
			),
		},
	}
	ch := make(chan *event.Event, 2)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	require.False(t, st.sawFlag)
	require.Nil(t, res)

	evt := <-ch
	require.NotNil(t, evt)
	require.Equal(t, model.ObjectTypeError, evt.Object)
}

func TestExecuteStreamableTool_OptInEnablesStructuredStreamErrors(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{
		InvocationID: "inv-structured-option",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID:       "c1",
		Function: model.FunctionDefinitionParam{Name: "plain"},
	}
	st := &structuredErrorOptInStreamTool{
		structuredErrorPreferenceStreamTool: structuredErrorPreferenceStreamTool{
			name:       "plain",
			structured: true,
			streamChunk: tool.StreamChunk{
				Content: event.NewErrorEvent(
					"inv-structured-option",
					"child",
					model.ErrorTypeFlowError,
					"boom",
				),
			},
		},
	}
	ch := make(chan *event.Event, 2)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.Error(t, err)
	require.True(t, st.sawFlag)
	require.Nil(t, res)

	evt := <-ch
	require.NotNil(t, evt)
	require.Equal(t, model.ObjectTypeError, evt.Object)
}

// stream tool forwarding inner *event.Event
type innerEventStreamTool struct{ name string }

func (s *innerEventStreamTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: s.name}
}
func (s *innerEventStreamTool) StreamableCall(ctx context.Context, _ []byte) (*tool.StreamReader, error) {
	st := tool.NewStream(4)
	go func() {
		defer st.Writer.Close()
		// delta chunk
		ev1 := event.New("inv-fwd", "child", event.WithResponse(&model.Response{Choices: []model.Choice{{Delta: model.Message{Content: "abc"}}}}))
		ev1.Branch = "b"
		st.Writer.Send(tool.StreamChunk{Content: ev1}, nil)
		// final full assistant message
		ev2 := event.New("inv-fwd", "child", event.WithResponse(&model.Response{Choices: []model.Choice{{Message: model.Message{Role: model.RoleAssistant, Content: "def"}}}}))
		ev2.Branch = "b"
		st.Writer.Send(tool.StreamChunk{Content: ev2}, nil)
	}()
	return st.Reader, nil
}

func TestExecuteStreamableTool_ForwardsInnerEvents(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{InvocationID: "inv-fwd", AgentName: "parent", Branch: "b", Model: &mockModel{}}
	tc := model.ToolCall{ID: "c1", Function: model.FunctionDefinitionParam{Name: "inner"}}
	st := &innerEventStreamTool{name: "inner"}
	ch := make(chan *event.Event, 4)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	require.Equal(t, "abcdef", res.(string))
	// At least one forwarded event (delta). Final full message may be suppressed.
	n := len(ch)
	require.GreaterOrEqual(t, n, 1)
	e1 := <-ch
	require.Equal(t, inv.InvocationID, e1.InvocationID)
	require.Equal(t, inv.Branch, e1.Branch)
	if n > 1 {
		e2 := <-ch
		require.Equal(t, inv.InvocationID, e2.InvocationID)
		require.Equal(t, inv.Branch, e2.Branch)
	}
}

type duplicateInnerEventStreamTool struct{ name string }

func (s *duplicateInnerEventStreamTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: s.name}
}

func (s *duplicateInnerEventStreamTool) StreamableCall(ctx context.Context, _ []byte) (*tool.StreamReader, error) {
	st := tool.NewStream(4)
	go func() {
		defer st.Writer.Close()
		ev1 := event.New(
			"inv-fwd",
			"child",
			event.WithResponse(&model.Response{
				Choices: []model.Choice{{
					Delta: model.Message{
						Content: "abc",
					},
				}},
			}),
		)
		ev1.Branch = "b"
		st.Writer.Send(tool.StreamChunk{Content: ev1}, nil)
		ev2 := event.New(
			"inv-fwd",
			"child",
			event.WithResponse(&model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "abc",
					},
				}},
			}),
		)
		ev2.Branch = "b"
		st.Writer.Send(tool.StreamChunk{Content: ev2}, nil)
	}()
	return st.Reader, nil
}

type duplicateFullInnerEventStreamTool struct{ name string }

func (s *duplicateFullInnerEventStreamTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: s.name}
}

func (s *duplicateFullInnerEventStreamTool) StreamableCall(ctx context.Context, _ []byte) (*tool.StreamReader, error) {
	st := tool.NewStream(4)
	go func() {
		defer st.Writer.Close()
		for i := 0; i < 2; i++ {
			ev := event.New(
				"inv-fwd",
				"child",
				event.WithResponse(&model.Response{
					ID: uuid.New().String(),
					Choices: []model.Choice{{
						Message: model.Message{
							Role:    model.RoleAssistant,
							Content: "abc",
						},
					}},
				}),
			)
			ev.Branch = "b"
			st.Writer.Send(tool.StreamChunk{Content: ev}, nil)
		}
	}()
	return st.Reader, nil
}

func TestExecuteStreamableTool_PreservesRepeatedInnerFinalMessageByDefault(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{
		InvocationID: "inv-fwd",
		AgentName:    "parent",
		Branch:       "b",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID:       "c1",
		Function: model.FunctionDefinitionParam{Name: "inner"},
	}
	st := &duplicateInnerEventStreamTool{name: "inner"}
	ch := make(chan *event.Event, 4)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	require.Equal(t, "abcabc", res.(string))
}

func TestExecuteStreamableTool_DoesNotDedupDistinctInnerFinalMessagesWithSameContent(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{
		InvocationID: "inv-fwd",
		AgentName:    "parent",
		Branch:       "b",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID:       "c1",
		Function: model.FunctionDefinitionParam{Name: "inner"},
	}
	st := &duplicateFullInnerEventStreamTool{name: "inner"}
	ch := make(chan *event.Event, 4)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	require.Equal(t, "abcabc", res.(string))
}

type suffixMatchedInnerEventStreamTool struct{ name string }

func (s *suffixMatchedInnerEventStreamTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: s.name}
}

func (s *suffixMatchedInnerEventStreamTool) StreamableCall(ctx context.Context, _ []byte) (*tool.StreamReader, error) {
	st := tool.NewStream(4)
	go func() {
		defer st.Writer.Close()
		ev1 := event.New(
			"inv-fwd",
			"child",
			event.WithResponse(&model.Response{
				Choices: []model.Choice{{
					Delta: model.Message{
						Content: "xabc",
					},
				}},
			}),
		)
		ev1.Branch = "b"
		st.Writer.Send(tool.StreamChunk{Content: ev1}, nil)
		ev2 := event.New(
			"inv-fwd",
			"child",
			event.WithResponse(&model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "abc",
					},
				}},
			}),
		)
		ev2.Branch = "b"
		st.Writer.Send(tool.StreamChunk{Content: ev2}, nil)
	}()
	return st.Reader, nil
}

func TestExecuteStreamableTool_DoesNotDedupSuffixMatchedInnerFinalMessage(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{
		InvocationID: "inv-fwd",
		AgentName:    "parent",
		Branch:       "b",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID:       "c1",
		Function: model.FunctionDefinitionParam{Name: "inner"},
	}
	st := &suffixMatchedInnerEventStreamTool{name: "inner"}
	ch := make(chan *event.Event, 4)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	require.Equal(t, "xabcabc", res.(string))
}

// Mock tool for transfer testing
type mockTransferTool struct {
	name        string
	description string
}

func (m *mockTransferTool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        m.name,
		Description: m.description,
	}
}

// Mock agent info for transfer testing
type mockTransferAgentInfo struct {
	name        string
	description string
}

func (m *mockTransferAgentInfo) Name() string        { return m.name }
func (m *mockTransferAgentInfo) Description() string { return m.description }

// Mock sub-agent for transfer testing
type mockTransferSubAgent struct {
	info *mockTransferAgentInfo
}

func (m *mockTransferSubAgent) Run(ctx context.Context, invocation *agent.Invocation) (<-chan *event.Event, error) {
	return nil, nil
}

func (m *mockTransferSubAgent) Tools() []tool.Tool {
	return nil
}

func (m *mockTransferSubAgent) Info() agent.Info {
	return agent.Info{
		Name:        m.info.name,
		Description: m.info.description,
	}
}

func (m *mockTransferSubAgent) SubAgents() []agent.Agent {
	return nil
}

func (m *mockTransferSubAgent) FindSubAgent(name string) agent.Agent {
	return nil
}

// Mock agent for transfer testing
type mockTransferAgent struct {
	subAgents []agent.Agent
}

func (m *mockTransferAgent) Run(ctx context.Context, invocation *agent.Invocation) (<-chan *event.Event, error) {
	return nil, nil
}

func (m *mockTransferAgent) Tools() []tool.Tool {
	return nil
}

func (m *mockTransferAgent) Info() agent.Info {
	return agent.Info{}
}

func (m *mockTransferAgent) SubAgents() []agent.Agent {
	return m.subAgents
}

func (m *mockTransferAgent) FindSubAgent(name string) agent.Agent {
	for _, a := range m.subAgents {
		if a.Info().Name == name {
			return a
		}
	}
	return nil
}

type runErrorSubAgent struct {
	name string
}

func (m *runErrorSubAgent) Run(ctx context.Context, invocation *agent.Invocation) (<-chan *event.Event, error) {
	return nil, errors.New("boom")
}

func (m *runErrorSubAgent) Tools() []tool.Tool {
	return nil
}

func (m *runErrorSubAgent) Info() agent.Info {
	return agent.Info{
		Name:        m.name,
		Description: "run error sub-agent",
	}
}

func (m *runErrorSubAgent) SubAgents() []agent.Agent {
	return nil
}

func (m *runErrorSubAgent) FindSubAgent(name string) agent.Agent {
	return nil
}

func TestHandleFunctionCallsAndSendEvent_StopErrorEmitsErrorEvent(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	inv := &agent.Invocation{
		AgentName:    "test-agent",
		InvocationID: "inv-err",
	}

	// Tool returns StopError so executeToolCall propagates error.
	errTool := &mockCallableTool{
		declaration: &tool.Declaration{Name: "err"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return nil, agent.NewStopError("stop")
		},
	}
	tools := map[string]tool.Tool{"err": errTool}

	rsp := &model.Response{
		Model: "m",
		Choices: []model.Choice{{
			Message: model.Message{
				ToolCalls: []model.ToolCall{{
					ID: "c1",
					Function: model.FunctionDefinitionParam{
						Name:      "err",
						Arguments: []byte(`{}`),
					},
				}},
			},
		}},
	}
	evtCh := make(chan *event.Event, 1)
	_, err := p.handleFunctionCallsAndSendEvent(ctx, inv, rsp, tools, evtCh)
	require.Error(t, err)
	select {
	case e := <-evtCh:
		require.NotNil(t, e)
		require.Equal(t, model.ObjectTypeError, e.Object)
	default:
		t.Fatalf("expected error event to be sent")
	}
}

func TestProcessResponse_StopError_SetsEndInvocation(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	inv := &agent.Invocation{
		AgentName:    "test-agent",
		InvocationID: "inv-stop",
	}
	// Tool returns StopError so ProcessResponse should mark
	// EndInvocation and return immediately.
	errTool := &mockCallableTool{
		declaration: &tool.Declaration{Name: "err"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return nil, agent.NewStopError("stop")
		},
	}
	tools := map[string]tool.Tool{"err": errTool}
	req := &model.Request{Tools: tools}
	rsp := &model.Response{Model: "m", Choices: []model.Choice{{
		Message: model.Message{ToolCalls: []model.ToolCall{{
			ID: "c1",
			Function: model.FunctionDefinitionParam{
				Name:      "err",
				Arguments: []byte(`{}`),
			},
		}}},
	}}}

	ch := make(chan *event.Event, 2)
	p.ProcessResponse(ctx, inv, req, rsp, ch)
	require.True(t, inv.EndInvocation)
}

func TestCollectParallelToolResults_ContextCancelled(t *testing.T) {
	p := NewFunctionCallResponseProcessor(true, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := p.collectParallelToolResults(ctx, make(chan toolResult), 2)
	require.NotNil(t, res)
	// When the parent ctx is cancelled before any result arrives, the
	// collector now surfaces ctx.Err() instead of a silent nil so callers
	// can distinguish "cancelled mid-flight" from "all tools completed".
	require.ErrorIs(t, err, context.Canceled)
}

// mockStopTool is a callable tool that returns an agent.StopError on its
// first invocation. Stop errors are the canonical "critical, non-ignorable"
// failure that should fan out and cancel sibling tool calls in the new
// errgroup-based parallel dispatch.
type mockStopTool struct {
	name string
}

func (m *mockStopTool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        m.name,
		Description: "Mock tool that returns a StopError",
	}
}

func (m *mockStopTool) Call(_ context.Context, _ []byte) (any, error) {
	return nil, agent.NewStopError("mock stop error")
}

// TestExecuteToolCallsInParallel_ErrgroupCancelsSiblings verifies the
// fail-fast semantics introduced when parallel tool dispatch moved from
// raw goroutines to errgroup.WithContext: when one sibling returns a
// non-ignorable (StopError) failure, the group ctx is cancelled and a
// slow-but-cancellable sibling observes ctx.Done() and aborts instead of
// running to completion. This is what keeps the agent budget from being
// burned on work whose result will never be consumed.
func TestExecuteToolCallsInParallel_ErrgroupCancelsSiblings(t *testing.T) {
	p := NewFunctionCallResponseProcessor(true, nil)

	const slowDelay = 1500 * time.Millisecond

	// Slow tool blocks until ctx is done or the delay elapses, returning
	// ctx.Err() on cancel.
	slow := &mockTool{
		name:   "slow",
		delay:  slowDelay,
		result: "slow-ok",
	}
	// Stop tool returns an immediate StopError — this is the critical
	// (non-ignorable) failure that should cancel siblings.
	stopper := &mockStopTool{name: "stopper"}

	tools := map[string]tool.Tool{
		"slow":    slow,
		"stopper": stopper,
	}
	toolCalls := []model.ToolCall{
		{
			ID:       "call-slow",
			Function: model.FunctionDefinitionParam{Name: "slow", Arguments: []byte(`{}`)},
		},
		{
			ID:       "call-stopper",
			Function: model.FunctionDefinitionParam{Name: "stopper", Arguments: []byte(`{}`)},
		},
	}
	llmResp := &model.Response{
		Choices: []model.Choice{{
			Message: model.Message{
				Role:      model.RoleAssistant,
				ToolCalls: toolCalls,
			},
		}},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-errgroup"),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "errgroup-test"}),
	)
	eventChan := make(chan *event.Event, 8)

	// Drain eventChan in the background so writes never block the dispatch.
	doneDrain := make(chan struct{})
	go func() {
		defer close(doneDrain)
		for range eventChan {
		}
	}()

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := p.executeToolCallsInParallel(ctx, inv, llmResp, toolCalls, tools, eventChan)
	elapsed := time.Since(start)
	close(eventChan)
	<-doneDrain

	// The stopper's critical error must surface as the group error.
	require.Error(t, err, "expected the critical sibling error to be returned")
	_, isStop := agent.AsStopError(err)
	require.True(t, isStop, "expected a StopError to surface, got %v", err)

	// The slow tool must have been cancelled — we should be well under its
	// natural delay. Generous margin avoids CI flakes while still proving
	// the slow tool didn't run to completion.
	require.Less(t, elapsed, slowDelay/2,
		"slow sibling should have been cancelled by errgroup; elapsed=%v", elapsed)
}

func TestConvertToolArguments_DefaultMessageAndSetter(t *testing.T) {
	// Preserve and restore default message to avoid cross‑test impact.
	old := defaultTransferMessage
	defer SetDefaultTransferMessage(old)

	SetDefaultTransferMessage("Delegated task")
	// No message provided in original args should use default.
	b := convertToolArguments(
		nil, "weather-agent", []byte("{}"), transfer.TransferToolName,
	)
	require.NotNil(t, b)
	var req transfer.Request
	require.NoError(t, json.Unmarshal(b, &req))
	require.Equal(t, "weather-agent", req.AgentName)
	require.Equal(t, "Delegated task", req.Message)
}

// Tool that is streamable but opts out via StreamInnerPreference.
type noStreamPrefTool struct{}

func (n *noStreamPrefTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: "s"}
}
func (n *noStreamPrefTool) StreamableCall(
	_ context.Context, _ []byte,
) (*tool.StreamReader, error) {
	return nil, nil
}
func (n *noStreamPrefTool) StreamInner() bool { return false }

func TestIsStreamable_RespectsPreferenceFalse(t *testing.T) {
	require.False(t, isStreamable(&noStreamPrefTool{}))
}

type originalOnlyStreamWrapper struct {
	original tool.Tool
}

func (w *originalOnlyStreamWrapper) Declaration() *tool.Declaration {
	return w.original.Declaration()
}

func (w *originalOnlyStreamWrapper) Original() tool.Tool {
	return w.original
}

// onlyTool implements Tool but neither Callable nor Streamable.
type onlyTool struct{}

func (o *onlyTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: "only"}
}

func TestExecuteTool_UnsupportedToolType(t *testing.T) {
	p := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{}
	tc := model.ToolCall{Function: model.FunctionDefinitionParam{Name: "only"}}
	_, _, _, _, err := p.executeTool(ctx, inv, tc, &onlyTool{}, nil)
	require.Error(t, err)
}

func TestExecuteTool_OriginalOnlyStreamWrapperDoesNotPanic(t *testing.T) {
	p := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{}
	tc := model.ToolCall{Function: model.FunctionDefinitionParam{Name: "stream"}}
	wrapper := &originalOnlyStreamWrapper{
		original: &mockStreamTool{name: "stream"},
	}
	_, _, _, _, err := p.executeTool(ctx, inv, tc, wrapper, nil)
	require.Error(t, err)
}

func TestCollectParallelToolResults_IndexOutOfRange(t *testing.T) {
	p := NewFunctionCallResponseProcessor(true, nil)
	ch := make(chan toolResult, 2)
	// One valid index, one out of range to hit the log branch.
	ch <- toolResult{index: 5, event: &event.Event{}}
	ch <- toolResult{index: 0, event: &event.Event{}}
	close(ch)

	evs, err := p.collectParallelToolResults(
		context.Background(), ch, 1,
	)
	require.NoError(t, err)
	require.Len(t, evs, 1)
}

func TestProcessStreamChunk_EmptyText_NoEvent(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{Model: &mockModel{}}
	tc := model.ToolCall{ID: "x", Function: model.FunctionDefinitionParam{Name: "t"}}
	out := make([]any, 0)
	var finalResult streamFinalResult
	var innerEventState streamInnerEventState
	ch := make(chan *event.Event, 1)
	// Empty string chunk should be ignored.
	err := f.processStreamChunk(
		ctx,
		inv,
		tc,
		tool.StreamChunk{Content: ""},
		ch,
		&out,
		&finalResult,
		&innerEventState,
		tool.InnerTextModeInclude,
		false,
	)
	require.NoError(t, err)
	require.Empty(t, out)
	require.Len(t, ch, 0)
	require.False(t, finalResult.seen)
	require.Nil(t, finalResult.value)
}

func TestProcessStreamChunk_TextWithoutEventChannel_AppendsContent(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{Model: &mockModel{}}
	tc := model.ToolCall{ID: "x", Function: model.FunctionDefinitionParam{Name: "t"}}
	out := make([]any, 0)
	var finalResult streamFinalResult
	var innerEventState streamInnerEventState
	err := f.processStreamChunk(
		ctx,
		inv,
		tc,
		tool.StreamChunk{Content: "partial"},
		nil,
		&out,
		&finalResult,
		&innerEventState,
		tool.InnerTextModeInclude,
		false,
	)
	require.NoError(t, err)
	require.Equal(t, []any{"partial"}, out)
	require.False(t, finalResult.seen)
	require.Nil(t, finalResult.value)
}

func TestExecuteToolWithCallbacks_BeforeCustomResult(t *testing.T) {
	cb := tool.NewCallbacks()
	cb.RegisterBeforeTool(func(_ context.Context, _ string,
		_ *tool.Declaration, _ *[]byte) (any, error) {
		return map[string]any{"v": 1}, nil
	})
	p := NewFunctionCallResponseProcessor(false, cb)
	ctx := context.Background()
	inv := &agent.Invocation{}
	tl := &mockCallableTool{declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) { return "x", nil }}
	_, res, _, _, _, err := p.executeToolWithCallbacks(
		ctx,
		inv,
		model.ToolCall{Function: model.FunctionDefinitionParam{Name: "t"}},
		tl,
		nil,
	)
	require.NoError(t, err)
	b, _ := json.Marshal(map[string]any{"v": 1})
	require.JSONEq(t, string(b), string(mustJSON(res)))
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

func TestExecuteToolWithCallbacks_PluginBeforeToolShortCircuit(t *testing.T) {
	localCalled := false
	toolCalled := false
	var callID string

	local := tool.NewCallbacks()
	local.RegisterBeforeTool(func(
		ctx context.Context,
		toolName string,
		decl *tool.Declaration,
		jsonArgs *[]byte,
	) (any, error) {
		localCalled = true
		return nil, nil
	})

	p := &hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.BeforeTool(func(
				ctx context.Context,
				args *tool.BeforeToolArgs,
			) (*tool.BeforeToolResult, error) {
				callID, _ = tool.ToolCallIDFromContext(ctx)
				return &tool.BeforeToolResult{
					CustomResult: map[string]any{"v": 1},
				}, nil
			})
		},
	}

	pm := plugin.MustNewManager(p)
	proc := NewFunctionCallResponseProcessor(false, local)
	inv := &agent.Invocation{Plugins: pm}
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			toolCalled = true
			return "x", nil
		},
	}

	toolCall := model.ToolCall{
		ID:       "call-1",
		Function: model.FunctionDefinitionParam{Name: "t"},
	}

	_, res, _, _, _, err := proc.executeToolWithCallbacks(
		context.Background(),
		inv,
		toolCall,
		tl,
		nil,
	)
	require.NoError(t, err)
	require.False(t, localCalled)
	require.False(t, toolCalled)
	require.Equal(t, "call-1", callID)
	require.Equal(t, map[string]any{"v": 1}, res)
}

func TestExecuteToolWithCallbacks_PluginAfterToolOverrides(t *testing.T) {
	localAfterCalled := false

	local := tool.NewCallbacks()
	local.RegisterAfterTool(func(
		ctx context.Context,
		toolName string,
		decl *tool.Declaration,
		jsonArgs []byte,
		result any,
		runErr error,
	) (any, error) {
		localAfterCalled = true
		return nil, nil
	})

	p := &hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.AfterTool(func(
				ctx context.Context,
				args *tool.AfterToolArgs,
			) (*tool.AfterToolResult, error) {
				return &tool.AfterToolResult{
					CustomResult: map[string]any{"p": true},
				}, nil
			})
		},
	}

	pm := plugin.MustNewManager(p)
	proc := NewFunctionCallResponseProcessor(false, local)
	inv := &agent.Invocation{Plugins: pm}
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return "x", nil
		},
	}

	toolCall := model.ToolCall{
		ID:       "call-1",
		Function: model.FunctionDefinitionParam{Name: "t"},
	}

	_, res, _, _, _, err := proc.executeToolWithCallbacks(
		context.Background(),
		inv,
		toolCall,
		tl,
		nil,
	)
	require.NoError(t, err)
	require.False(t, localAfterCalled)
	require.Equal(t, map[string]any{"p": true}, res)
}

func TestExecuteToolWithCallbacks_PluginPassThroughStillRunsLocalAfterTool(t *testing.T) {
	tests := []struct {
		name string
		reg  func(r *plugin.Registry)
	}{
		{
			name: "before tool only",
			reg: func(r *plugin.Registry) {
				r.BeforeTool(func(
					context.Context,
					*tool.BeforeToolArgs,
				) (*tool.BeforeToolResult, error) {
					return nil, nil
				})
			},
		},
		{
			name: "after tool returns nil",
			reg: func(r *plugin.Registry) {
				r.AfterTool(func(
					context.Context,
					*tool.AfterToolArgs,
				) (*tool.AfterToolResult, error) {
					return nil, nil
				})
			},
		},
		{
			name: "after tool returns empty result",
			reg: func(r *plugin.Registry) {
				r.AfterTool(func(
					context.Context,
					*tool.AfterToolArgs,
				) (*tool.AfterToolResult, error) {
					return &tool.AfterToolResult{}, nil
				})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			localAfterCalled := false
			local := tool.NewCallbacks()
			local.RegisterAfterTool(func(
				context.Context,
				string,
				*tool.Declaration,
				[]byte,
				any,
				error,
			) (any, error) {
				localAfterCalled = true
				return nil, nil
			})

			pm := plugin.MustNewManager(&hookPlugin{name: "p", reg: tt.reg})
			proc := NewFunctionCallResponseProcessor(false, local)
			inv := &agent.Invocation{Plugins: pm}
			tl := &mockCallableTool{
				declaration: &tool.Declaration{Name: "t"},
				callFn: func(_ context.Context, _ []byte) (any, error) {
					return "x", nil
				},
			}
			toolCall := model.ToolCall{
				ID:       "call-1",
				Function: model.FunctionDefinitionParam{Name: "t"},
			}

			_, res, _, _, _, err := proc.executeToolWithCallbacks(
				context.Background(),
				inv,
				toolCall,
				tl,
				nil,
			)
			require.NoError(t, err)
			require.True(t, localAfterCalled)
			require.Equal(t, "x", res)
		})
	}
}

func TestExecuteToolWithCallbacks_PluginEmptyCustomResultSkipsLocalAfterTool(
	t *testing.T,
) {
	localAfterCalled := false
	local := tool.NewCallbacks()
	local.RegisterAfterTool(func(
		context.Context,
		string,
		*tool.Declaration,
		[]byte,
		any,
		error,
	) (any, error) {
		localAfterCalled = true
		return nil, nil
	})

	empty := map[string]any{}
	pm := plugin.MustNewManager(&hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.AfterTool(func(
				context.Context,
				*tool.AfterToolArgs,
			) (*tool.AfterToolResult, error) {
				return &tool.AfterToolResult{CustomResult: empty}, nil
			})
		},
	})
	proc := NewFunctionCallResponseProcessor(false, local)
	inv := &agent.Invocation{Plugins: pm}
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return "x", nil
		},
	}
	_, res, _, _, _, err := proc.executeToolWithCallbacks(
		context.Background(),
		inv,
		model.ToolCall{
			ID:       "call-1",
			Function: model.FunctionDefinitionParam{Name: "t"},
		},
		tl,
		nil,
	)
	require.NoError(t, err)
	require.False(t, localAfterCalled)
	require.Equal(t, empty, res)
}

func TestExecuteToolWithCallbacks_AfterToolReceivesNormalizedResultAndMeta(t *testing.T) {
	var (
		gotResult any
		gotMeta   map[string]any
	)

	callbacks := tool.NewCallbacks()
	callbacks.RegisterAfterTool(func(
		ctx context.Context,
		args *tool.AfterToolArgs,
	) (*tool.AfterToolResult, error) {
		gotResult = args.Result
		gotMeta = args.Meta
		return nil, nil
	})

	expectedResult := []map[string]string{{"type": "text", "text": "hello"}}
	expectedMeta := map[string]any{"source": "mcp"}
	rawResult := &mockCallbackCompatibleResult{
		callbackResult: expectedResult,
		meta:           expectedMeta,
	}

	proc := NewFunctionCallResponseProcessor(false, callbacks)
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return rawResult, nil
		},
	}

	_, res, _, _, _, err := proc.executeToolWithCallbacks(
		context.Background(),
		nil,
		model.ToolCall{Function: model.FunctionDefinitionParam{Name: "t"}},
		tl,
		nil,
	)
	require.NoError(t, err)

	require.Equal(t, expectedResult, gotResult)
	require.Equal(t, expectedMeta, gotMeta)
	require.Same(t, rawResult, res)
}

func TestExecuteToolWithCallbacks_AfterToolCanRequestSkipSummarization(
	t *testing.T,
) {
	callbacks := tool.NewCallbacks()
	callbacks.RegisterAfterTool(func(
		ctx context.Context,
		args *tool.AfterToolArgs,
	) (*tool.AfterToolResult, error) {
		out, ok := args.Result.(map[string]any)
		require.True(t, ok)
		return &tool.AfterToolResult{
			SkipSummarization: out["final"] == true,
		}, nil
	})

	proc := NewFunctionCallResponseProcessor(false, callbacks)
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return map[string]any{"final": true}, nil
		},
	}

	_, res, _, _, skipSummarization, err := proc.executeToolWithCallbacks(
		context.Background(),
		nil,
		model.ToolCall{Function: model.FunctionDefinitionParam{Name: "t"}},
		tl,
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"final": true}, res)
	require.True(t, skipSummarization)
}

func TestExecuteToolWithCallbacks_PluginAfterToolReceivesNormalizedResultAndMeta(t *testing.T) {
	var (
		gotResult any
		gotMeta   map[string]any
	)

	p := &hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.AfterTool(func(
				ctx context.Context,
				args *tool.AfterToolArgs,
			) (*tool.AfterToolResult, error) {
				gotResult = args.Result
				gotMeta = args.Meta
				return nil, nil
			})
		},
	}

	pm := plugin.MustNewManager(p)
	proc := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{Plugins: pm}

	expectedResult := []map[string]string{{"type": "text", "text": "hello"}}
	expectedMeta := map[string]any{"source": "mcp"}
	rawResult := &mockCallbackCompatibleResult{
		callbackResult: expectedResult,
		meta:           expectedMeta,
	}

	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return rawResult, nil
		},
	}

	_, res, _, _, _, err := proc.executeToolWithCallbacks(
		context.Background(),
		inv,
		model.ToolCall{Function: model.FunctionDefinitionParam{Name: "t"}},
		tl,
		nil,
	)
	require.NoError(t, err)

	require.Equal(t, expectedResult, gotResult)
	require.Equal(t, expectedMeta, gotMeta)
	require.Same(t, rawResult, res)
}

func TestExecuteToolWithCallbacks_PluginAfterToolCanRequestSkipSummarization(
	t *testing.T,
) {
	p := &hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.AfterTool(func(
				ctx context.Context,
				args *tool.AfterToolArgs,
			) (*tool.AfterToolResult, error) {
				out, ok := args.Result.(map[string]any)
				require.True(t, ok)
				return &tool.AfterToolResult{
					SkipSummarization: out["final"] == true,
				}, nil
			})
		},
	}

	pm := plugin.MustNewManager(p)
	proc := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{Plugins: pm}
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return map[string]any{"final": true}, nil
		},
	}

	_, res, _, _, skipSummarization, err := proc.executeToolWithCallbacks(
		context.Background(),
		inv,
		model.ToolCall{Function: model.FunctionDefinitionParam{Name: "t"}},
		tl,
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"final": true}, res)
	require.True(t, skipSummarization)
}

func TestExecuteToolWithCallbacks_PluginBeforeToolError(t *testing.T) {
	localCalled := false
	toolCalled := false

	local := tool.NewCallbacks()
	local.RegisterBeforeTool(func(
		ctx context.Context,
		toolName string,
		decl *tool.Declaration,
		jsonArgs *[]byte,
	) (any, error) {
		localCalled = true
		return nil, nil
	})

	p := &hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.BeforeTool(func(
				ctx context.Context,
				args *tool.BeforeToolArgs,
			) (*tool.BeforeToolResult, error) {
				return nil, fmt.Errorf("boom")
			})
		},
	}

	pm := plugin.MustNewManager(p)
	proc := NewFunctionCallResponseProcessor(false, local)
	inv := &agent.Invocation{Plugins: pm}
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			toolCalled = true
			return "x", nil
		},
	}
	toolCall := model.ToolCall{
		ID:       "call-1",
		Function: model.FunctionDefinitionParam{Name: "t"},
	}

	_, _, _, _, _, err := proc.executeToolWithCallbacks(
		context.Background(),
		inv,
		toolCall,
		tl,
		nil,
	)
	require.Error(t, err)
	require.False(t, localCalled)
	require.False(t, toolCalled)
}

func TestExecuteToolWithCallbacks_PluginBeforeToolArgsModified(
	t *testing.T,
) {
	const (
		toolName     = "t"
		callID       = "call-1"
		originalArgs = `{"a":1}`
		modifiedArgs = `{"b":2}`
	)
	localArgs := ""
	toolArgs := ""

	local := tool.NewCallbacks()
	local.RegisterBeforeTool(func(
		ctx context.Context,
		name string,
		decl *tool.Declaration,
		jsonArgs *[]byte,
	) (any, error) {
		if jsonArgs != nil {
			localArgs = string(*jsonArgs)
		}
		return nil, nil
	})

	p := &hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.BeforeTool(func(
				ctx context.Context,
				args *tool.BeforeToolArgs,
			) (*tool.BeforeToolResult, error) {
				return &tool.BeforeToolResult{
					ModifiedArguments: []byte(modifiedArgs),
				}, nil
			})
		},
	}

	pm := plugin.MustNewManager(p)
	proc := NewFunctionCallResponseProcessor(false, local)
	inv := &agent.Invocation{Plugins: pm}
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: toolName},
		callFn: func(_ context.Context, args []byte) (any, error) {
			toolArgs = string(args)
			return "x", nil
		},
	}
	toolCall := model.ToolCall{
		ID: callID,
		Function: model.FunctionDefinitionParam{
			Name:      toolName,
			Arguments: []byte(originalArgs),
		},
	}

	_, _, gotArgs, _, _, err := proc.executeToolWithCallbacks(
		context.Background(),
		inv,
		toolCall,
		tl,
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, modifiedArgs, localArgs)
	require.Equal(t, modifiedArgs, toolArgs)
	require.Equal(t, modifiedArgs, string(gotArgs))
}

// TestExecuteToolWithCallbacks_RepairsToolCallArgumentsWhenEnabled verifies arguments are repaired before tool execution.
func TestExecuteToolWithCallbacks_RepairsToolCallArgumentsWhenEnabled(t *testing.T) {
	proc := NewFunctionCallResponseProcessor(false, nil)
	repairEnabled := true
	inv := &agent.Invocation{RunOptions: agent.RunOptions{ToolCallArgumentsJSONRepairEnabled: &repairEnabled}}
	toolArgs := ""
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, args []byte) (any, error) {
			toolArgs = string(args)
			return "ok", nil
		},
	}
	toolCall := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "t",
			Arguments: []byte("{a:2}"),
		},
	}

	_, res, _, _, _, err := proc.executeToolWithCallbacks(
		context.Background(),
		inv,
		toolCall,
		tl,
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, "ok", res)
	require.Equal(t, "{\"a\":2}", toolArgs)
}

func TestExecuteToolWithCallbacks_LegacyChildOverridesInheritedNativeRepairMarker(t *testing.T) {
	proc := NewFunctionCallResponseProcessor(false, nil)
	repairEnabled := true
	inv := &agent.Invocation{RunOptions: agent.RunOptions{ToolCallArgumentsJSONRepairEnabled: &repairEnabled}}
	toolArgs := ""
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, args []byte) (any, error) {
			toolArgs = string(args)
			return "ok", nil
		},
	}
	toolCall := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name: "t", Arguments: []byte("{a:2}"),
		},
	}

	base := context.Background()
	parent := withNativeProviderDataToolCallArgs(base, &model.ProviderData{Protocol: "test.native"})
	legacyChild := withNativeProviderDataToolCallArgs(parent, nil)
	require.False(t, toolCallArgsOriginFromContext(legacyChild).native)
	require.Equal(t, base, withNativeProviderDataToolCallArgs(base, nil),
		"legacy calls without an inherited marker keep the original context")

	_, _, _, _, _, err := proc.executeToolWithCallbacks(
		legacyChild,
		inv,
		toolCall,
		tl,
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, `{"a":2}`, toolArgs,
		"a legacy child must retain its configured argument repair behavior")
}

func TestExecuteToolWithCallbacks_PluginAfterToolError(t *testing.T) {
	p := &hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.AfterTool(func(
				ctx context.Context,
				args *tool.AfterToolArgs,
			) (*tool.AfterToolResult, error) {
				return nil, fmt.Errorf("boom")
			})
		},
	}

	pm := plugin.MustNewManager(p)
	proc := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{Plugins: pm}
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return "x", nil
		},
	}
	toolCall := model.ToolCall{
		ID:       "call-1",
		Function: model.FunctionDefinitionParam{Name: "t"},
	}

	_, _, _, _, _, err := proc.executeToolWithCallbacks(
		context.Background(),
		inv,
		toolCall,
		tl,
		nil,
	)
	require.Error(t, err)
}

func TestExecuteToolWithCallbacks_PluginAfterToolOverrideClearsErr(
	t *testing.T,
) {
	localAfterCalled := false

	local := tool.NewCallbacks()
	local.RegisterAfterTool(func(
		ctx context.Context,
		name string,
		decl *tool.Declaration,
		jsonArgs []byte,
		result any,
		runErr error,
	) (any, error) {
		localAfterCalled = true
		return nil, nil
	})

	p := &hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.AfterTool(func(
				ctx context.Context,
				args *tool.AfterToolArgs,
			) (*tool.AfterToolResult, error) {
				return &tool.AfterToolResult{
					CustomResult: map[string]any{"p": true},
				}, nil
			})
		},
	}

	pm := plugin.MustNewManager(p)
	proc := NewFunctionCallResponseProcessor(false, local)
	inv := &agent.Invocation{Plugins: pm}
	toolErr := errors.New("tool boom")
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return nil, toolErr
		},
	}
	toolCall := model.ToolCall{
		ID:       "call-1",
		Function: model.FunctionDefinitionParam{Name: "t"},
	}

	_, res, _, _, _, err := proc.executeToolWithCallbacks(
		context.Background(),
		inv,
		toolCall,
		tl,
		nil,
	)
	// When a plugin AfterTool callback replaces the failed tool result with
	// a CustomResult, the original tool error should be cleared so that the
	// framework sends the replacement as the tool response message.
	require.NoError(t, err)
	require.False(t, localAfterCalled)
	require.Equal(t, map[string]any{"p": true}, res)
}

// TestExecuteToolWithCallbacks_LocalAfterToolCustomResultReplacesFailedResult
// verifies that when a tool execution fails and the local AfterTool callback
// returns a non-nil CustomResult, the original error is cleared and the
// CustomResult is used as the tool response message to the model.
// This is the exact scenario reported by users: MCP tool fails, AfterTool
// callback formats a friendly error message via CustomResult, but the model
// still sees the original failure.
func TestExecuteToolWithCallbacks_LocalAfterToolCustomResultReplacesFailedResult(
	t *testing.T,
) {
	replacementResult := map[string]string{
		"status":  "error",
		"message": "The tool encountered an issue, please try a different approach.",
	}

	local := tool.NewCallbacks()
	local.RegisterAfterTool(func(
		ctx context.Context,
		args *tool.AfterToolArgs,
	) (*tool.AfterToolResult, error) {
		// Simulate the user's scenario: detect tool failure and provide
		// a formatted custom result.
		if args.Error != nil {
			return &tool.AfterToolResult{
				CustomResult: replacementResult,
			}, nil
		}
		return nil, nil
	})

	proc := NewFunctionCallResponseProcessor(false, local)
	inv := &agent.Invocation{AgentName: "test-agent"}
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "mcp_tool"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return nil, errors.New("Tool Exec Failed: connection timeout")
		},
	}
	toolCall := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "mcp_tool",
			Arguments: []byte(`{"query":"test"}`),
		},
	}

	_, res, _, _, _, err := proc.executeToolWithCallbacks(
		context.Background(),
		inv,
		toolCall,
		tl,
		nil,
	)
	// The original tool error should be cleared because the callback
	// replaced the result.
	require.NoError(t, err)
	require.Equal(t, replacementResult, res)
}

// TestExecuteToolCall_LocalAfterToolCustomResultProducesToolMessage verifies
// the end-to-end flow: a failed tool + AfterTool CustomResult produces a
// proper RoleTool message with the custom content.
func TestExecuteToolCall_LocalAfterToolCustomResultProducesToolMessage(
	t *testing.T,
) {
	replacementResult := "Formatted error: tool timed out, please retry."

	local := tool.NewCallbacks()
	local.RegisterAfterTool(func(
		ctx context.Context,
		args *tool.AfterToolArgs,
	) (*tool.AfterToolResult, error) {
		if args.Error != nil {
			return &tool.AfterToolResult{
				CustomResult: replacementResult,
			}, nil
		}
		return nil, nil
	})

	proc := NewFunctionCallResponseProcessor(false, local)
	inv := &agent.Invocation{
		AgentName: "test-agent",
		Model:     &mockModel{},
	}
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "mcp_tool"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return nil, errors.New("Tool Exec Failed")
		},
	}
	toolCall := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "mcp_tool",
			Arguments: []byte(`{}`),
		},
	}
	tools := map[string]tool.Tool{"mcp_tool": tl}

	execution, err := proc.executeToolCall(
		context.Background(),
		inv,
		toolCall,
		tools,
		0,
		nil,
	)
	choices := execution.choices
	// choices should not be nil; the custom result should appear as a
	// RoleTool message.
	require.NoError(t, err)
	require.NotNil(t, choices)
	require.Len(t, choices, 1)
	require.Equal(t, model.RoleTool, choices[0].Message.Role)
	require.Equal(t, "call-1", choices[0].Message.ToolID)
	require.Contains(t, choices[0].Message.Content, "Formatted error")
}

// TestExecuteToolWithCallbacks_StopErrorPreservedWithCustomResult verifies that
// when a tool returns a StopError, the error is NOT cleared even if the
// AfterTool callback provides a CustomResult. StopError is a control-flow
// signal that must propagate so the agent can stop execution.
func TestExecuteToolWithCallbacks_StopErrorPreservedWithCustomResult(
	t *testing.T,
) {
	local := tool.NewCallbacks()
	local.RegisterAfterTool(func(
		ctx context.Context,
		args *tool.AfterToolArgs,
	) (*tool.AfterToolResult, error) {
		if args.Error != nil {
			return &tool.AfterToolResult{
				CustomResult: "friendly stop message",
			}, nil
		}
		return nil, nil
	})

	proc := NewFunctionCallResponseProcessor(false, local)
	inv := &agent.Invocation{AgentName: "test-agent"}
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "stop_tool"},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			return nil, agent.NewStopError("max iterations reached")
		},
	}
	toolCall := model.ToolCall{
		ID: "call-stop",
		Function: model.FunctionDefinitionParam{
			Name:      "stop_tool",
			Arguments: []byte(`{}`),
		},
	}

	_, _, _, _, _, err := proc.executeToolWithCallbacks(
		context.Background(),
		inv,
		toolCall,
		tl,
		nil,
	)
	// StopError must be preserved even though the callback returned a
	// CustomResult.
	require.Error(t, err)
	_, ok := agent.AsStopError(err)
	require.True(t, ok, "expected StopError to be preserved")
}

func TestExecuteToolWithCallbacks_BeforeError(t *testing.T) {
	cb := tool.NewCallbacks()
	cb.RegisterBeforeTool(func(_ context.Context, _ string,
		_ *tool.Declaration, _ *[]byte) (any, error) {
		return nil, fmt.Errorf("fail")
	})
	p := NewFunctionCallResponseProcessor(false, cb)
	ctx := context.Background()
	inv := &agent.Invocation{}
	tl := &mockCallableTool{declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) { return "x", nil }}
	_, _, _, _, _, err := p.executeToolWithCallbacks(
		ctx,
		inv,
		model.ToolCall{Function: model.FunctionDefinitionParam{Name: "t"}},
		tl,
		nil,
	)
	require.Error(t, err)
}

func TestExecuteToolWithCallbacks_AfterOverrideAndError(t *testing.T) {
	cb := tool.NewCallbacks()
	cb.RegisterAfterTool(func(_ context.Context, _ string,
		_ *tool.Declaration, _ []byte, _ any, _ error) (any, error) {
		return map[string]any{"ok": true}, nil
	})
	p := NewFunctionCallResponseProcessor(false, cb)
	ctx := context.Background()
	inv := &agent.Invocation{}
	tl := &mockCallableTool{declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) { return "x", nil }}
	_, res, _, _, _, err := p.executeToolWithCallbacks(
		ctx,
		inv,
		model.ToolCall{Function: model.FunctionDefinitionParam{Name: "t"}},
		tl,
		nil,
	)
	require.NoError(t, err)
	b, _ := json.Marshal(map[string]any{"ok": true})
	require.JSONEq(t, string(b), string(mustJSON(res)))

	// AfterError branch.
	cb = tool.NewCallbacks()
	cb.RegisterAfterTool(func(_ context.Context, _ string,
		_ *tool.Declaration, _ []byte, _ any, _ error) (any, error) {
		return nil, fmt.Errorf("bad")
	})
	inv2 := &agent.Invocation{}
	p.toolCallbacks = cb
	_, _, _, _, _, err = p.executeToolWithCallbacks(
		ctx,
		inv2,
		model.ToolCall{Function: model.FunctionDefinitionParam{Name: "t"}},
		tl,
		nil,
	)
	require.Error(t, err)
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// stream tool that returns error on StreamableCall.
type errStreamTool struct{ name string }

func (e *errStreamTool) Declaration() *tool.Declaration { return &tool.Declaration{Name: e.name} }
func (e *errStreamTool) StreamableCall(ctx context.Context, _ []byte) (*tool.StreamReader, error) {
	return nil, fmt.Errorf("stream call error")
}

type recvErrStreamTool struct{ name string }

func (e *recvErrStreamTool) Declaration() *tool.Declaration { return &tool.Declaration{Name: e.name} }
func (e *recvErrStreamTool) StreamableCall(ctx context.Context, _ []byte) (*tool.StreamReader, error) {
	st := tool.NewStream(1)
	go func() {
		defer st.Writer.Close()
		_ = st.Writer.Send(tool.StreamChunk{}, errors.New("stream recv error"))
	}()
	return st.Reader, nil
}

func TestExecuteStreamableTool_StreamableCallError(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{InvocationID: "inv-s", AgentName: "tester", Branch: "b", Model: &mockModel{}}
	tc := model.ToolCall{ID: "x", Function: model.FunctionDefinitionParam{Name: "s"}}
	st := &errStreamTool{name: "s"}
	ch := make(chan *event.Event, 1)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.Error(t, err)
	require.Nil(t, res)
}

func TestExecuteStreamableTool_StreamReaderError(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{InvocationID: "inv-sr", AgentName: "tester", Branch: "b", Model: &mockModel{}}
	tc := model.ToolCall{ID: "x", Function: model.FunctionDefinitionParam{Name: "s"}}
	st := &recvErrStreamTool{name: "s"}
	ch := make(chan *event.Event, 1)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	require.Nil(t, res)
}

func TestExecuteStreamableTool_AgentToolRunErrorDefaultsToPlainTextFallback(t *testing.T) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.WithValue(
		context.Background(),
		tool.ContextKeyToolCallID{},
		"call-1",
	)
	inv := &agent.Invocation{InvocationID: "inv-agent-tool-err", AgentName: "tester", Branch: "b", Model: &mockModel{}}
	tc := model.ToolCall{ID: "call-1", Function: model.FunctionDefinitionParam{Name: "agent-tool"}}
	st := agenttool.NewTool(&runErrorSubAgent{name: "err-agent"}, agenttool.WithStreamInner(true))
	ch := make(chan *event.Event, 1)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.NoError(t, err)
	require.Equal(t, "agent tool run error: boom", res)
	ev := <-ch
	require.NotNil(t, ev)
	require.Equal(t, model.ObjectTypeToolResponse, ev.Object)
	require.True(t, ev.IsPartial)
	require.NotNil(t, ev.Response)
	require.Len(t, ev.Response.Choices, 1)
	require.Equal(t, "agent tool run error: boom", ev.Response.Choices[0].Delta.Content)
	select {
	case extra := <-ch:
		require.Failf(t, "unexpected extra event", "%#v", extra)
	default:
	}
}

func TestExecuteToolWithCallbacks_AgentToolRunErrorAfterBeforeToolContextReplacementFallsBackToText(
	t *testing.T,
) {
	callbacks := tool.NewCallbacks()
	callbacks.RegisterBeforeTool(func(
		ctx context.Context,
		args *tool.BeforeToolArgs,
	) (*tool.BeforeToolResult, error) {
		return &tool.BeforeToolResult{
			Context: context.Background(),
		}, nil
	})
	f := NewFunctionCallResponseProcessor(false, callbacks)
	ctx := context.Background()
	inv := &agent.Invocation{InvocationID: "inv-agent-tool-before", AgentName: "tester", Branch: "b", Model: &mockModel{}}
	tc := model.ToolCall{ID: "call-1", Function: model.FunctionDefinitionParam{Name: "agent-tool"}}
	st := agenttool.NewTool(&runErrorSubAgent{name: "err-agent"}, agenttool.WithStreamInner(true))
	ch := make(chan *event.Event, 1)
	_, res, _, _, _, err := f.executeToolWithCallbacks(
		ctx,
		inv,
		tc,
		st,
		ch,
	)
	require.NoError(t, err)
	require.Equal(t, "agent tool run error: boom", res)
	ev := <-ch
	require.NotNil(t, ev)
	require.Equal(t, model.ObjectTypeToolResponse, ev.Object)
	require.True(t, ev.IsPartial)
	require.NotNil(t, ev.Response)
	require.Len(t, ev.Response.Choices, 1)
	require.Equal(t, "agent tool run error: boom", ev.Response.Choices[0].Delta.Content)
	select {
	case extra := <-ch:
		require.Failf(t, "unexpected extra event", "%#v", extra)
	default:
	}
}

func TestExecuteStreamableTool_AgentToolRunErrorWithStructuredStreamErrorsOptIn(
	t *testing.T,
) {
	f := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.WithValue(
		context.Background(),
		tool.ContextKeyToolCallID{},
		"call-1",
	)
	inv := &agent.Invocation{InvocationID: "inv-agent-tool-structured", AgentName: "tester", Branch: "b", Model: &mockModel{}}
	tc := model.ToolCall{ID: "call-1", Function: model.FunctionDefinitionParam{Name: "agent-tool"}}
	st := agenttool.NewTool(
		&runErrorSubAgent{name: "err-agent"},
		agenttool.WithStreamInner(true),
		agenttool.WithStructuredStreamErrors(true),
	)
	ch := make(chan *event.Event, 1)
	_, res, _, _, err := f.executeStreamableTool(ctx, inv, tc, st, ch)
	require.Error(t, err)
	require.Nil(t, res)
	ev := <-ch
	require.NotNil(t, ev)
	require.Equal(t, model.ObjectTypeError, ev.Object)
	require.NotNil(t, ev.Error)
	require.Contains(t, ev.Error.Message, "agent tool run error")
	require.False(t, ev.IsPartial)
	select {
	case extra := <-ch:
		require.Failf(t, "unexpected extra event", "%#v", extra)
	default:
	}
}

func TestExecuteToolWithCallbacks_BeforeToolContextReplacementDoesNotReinjectToolCallID(
	t *testing.T,
) {
	callbacks := tool.NewCallbacks()
	callbacks.RegisterBeforeTool(func(
		ctx context.Context,
		args *tool.BeforeToolArgs,
	) (*tool.BeforeToolResult, error) {
		return &tool.BeforeToolResult{
			Context: context.Background(),
		}, nil
	})
	var sawToolCallID bool
	f := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{
		InvocationID: "inv-tool-call-context",
		AgentName:    "tester",
		Branch:       "b",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "callable",
			Arguments: []byte(`{}`),
		},
	}
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "callable"},
		callFn: func(ctx context.Context, args []byte) (any, error) {
			_, sawToolCallID = tool.ToolCallIDFromContext(ctx)
			return map[string]any{"ok": true}, nil
		},
	}
	_, res, _, _, _, err := f.executeToolWithCallbacks(
		context.Background(),
		inv,
		tc,
		tl,
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.False(t, sawToolCallID)
}

func TestMarshalChunkToText_MarshalError(t *testing.T) {
	// Passing a function is not JSON-serializable, forcing fmt.Sprintf path.
	text := marshalChunkToText(func() {})
	require.NotEmpty(t, text)
}

func TestExecuteTool_NamedTool(t *testing.T) {
	p := NewFunctionCallResponseProcessor(false, nil)
	ctx := context.Background()
	inv := &agent.Invocation{}
	tl := &mockCallableTool{declaration: &tool.Declaration{Name: "t"},
		callFn: func(_ context.Context, _ []byte) (any, error) { return map[string]string{"k": "v"}, nil }}
	toolSet := &mockToolSet{tools: []tool.Tool{tl}}
	namedToolSet := itool.NewNamedToolSet(toolSet)
	namedTools := namedToolSet.Tools(ctx)
	require.Len(t, namedTools, 1)
	nameTool := namedTools[0]
	require.IsType(t, &itool.NamedTool{}, nameTool)
	_, res, _, _, _, err := p.executeToolWithCallbacks(
		ctx,
		inv,
		model.ToolCall{Function: model.FunctionDefinitionParam{Name: "t"}},
		nameTool,
		nil,
	)
	require.NoError(t, err)
	b, _ := json.Marshal(map[string]any{"k": "v"})
	require.JSONEq(t, string(b), string(mustJSON(res)))
}

func TestExecuteToolWithCallbacks_ToolPermissionPolicyDenySkipsExecution(
	t *testing.T,
) {
	const (
		toolName       = "delete_file"
		toolCallID     = "call-deny"
		denyReason     = "write access is disabled"
		originalArgs   = `{"path":"unsafe"}`
		rewrittenArgs  = `{"path":"safe"}`
		permissionJSON = `{"status":"denied","tool":"delete_file","reason":"write access is disabled"}`
	)

	var (
		calledTool     bool
		calledCallback bool
	)
	callbacks := tool.NewCallbacks()
	callbacks.RegisterBeforeTool(func(
		_ context.Context,
		_ *tool.BeforeToolArgs,
	) (*tool.BeforeToolResult, error) {
		calledCallback = true
		return &tool.BeforeToolResult{
			ModifiedArguments: []byte(rewrittenArgs),
		}, nil
	})
	p := NewFunctionCallResponseProcessor(false, callbacks)
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: toolName},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			calledTool = true
			return map[string]any{"ok": true}, nil
		},
	}
	inv := &agent.Invocation{
		RunOptions: agent.NewRunOptions(agent.WithToolPermissionPolicyFunc(
			func(_ context.Context, req *tool.PermissionRequest) (tool.PermissionDecision, error) {
				require.Equal(t, toolName, req.ToolName)
				require.Equal(t, toolCallID, req.ToolCallID)
				require.JSONEq(t, rewrittenArgs, string(req.Arguments))
				return tool.DenyPermission(denyReason), nil
			},
		)),
	}

	_, res, modifiedArgs, suppressDefault, _, err := p.executeToolWithCallbacks(
		context.Background(),
		inv,
		model.ToolCall{
			ID: toolCallID,
			Function: model.FunctionDefinitionParam{
				Name:      toolName,
				Arguments: []byte(originalArgs),
			},
		},
		tl,
		nil,
	)
	require.NoError(t, err)
	require.False(t, suppressDefault)
	require.False(t, calledTool)
	require.True(t, calledCallback)
	require.JSONEq(t, rewrittenArgs, string(modifiedArgs))
	require.JSONEq(t, permissionJSON, string(mustJSON(res)))
}

func TestExecuteToolCall_ToolPermissionResultSkipsToolResultMessagesCallback(
	t *testing.T,
) {
	const (
		toolName       = "delete_file"
		toolCallID     = "call-deny-message"
		denyReason     = "write access is disabled"
		permissionJSON = `{"status":"denied","tool":"delete_file","reason":"write access is disabled"}`
	)

	var (
		calledTool           bool
		calledResultMessages bool
	)
	callbacks := tool.NewCallbacks()
	callbacks.RegisterToolResultMessages(func(
		_ context.Context,
		_ *tool.ToolResultMessagesInput,
	) (any, error) {
		calledResultMessages = true
		return model.Message{
			Role:    model.RoleUser,
			Content: "overridden",
		}, nil
	})
	p := NewFunctionCallResponseProcessor(false, callbacks)
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: toolName},
		callFn: func(_ context.Context, _ []byte) (any, error) {
			calledTool = true
			return map[string]any{"ok": true}, nil
		},
	}
	inv := &agent.Invocation{
		RunOptions: agent.NewRunOptions(agent.WithToolPermissionPolicyFunc(
			func(_ context.Context, _ *tool.PermissionRequest) (tool.PermissionDecision, error) {
				return tool.DenyPermission(denyReason), nil
			},
		)),
	}

	execution, err := p.executeToolCall(
		context.Background(),
		inv,
		model.ToolCall{
			ID: toolCallID,
			Function: model.FunctionDefinitionParam{
				Name:      toolName,
				Arguments: []byte(`{}`),
			},
		},
		map[string]tool.Tool{toolName: tl},
		0,
		nil,
	)
	choices := execution.choices
	require.NoError(t, err)
	require.False(t, calledTool)
	require.False(t, calledResultMessages)
	require.Len(t, choices, 1)
	require.Equal(t, model.RoleTool, choices[0].Message.Role)
	require.Equal(t, toolCallID, choices[0].Message.ToolID)
	require.Equal(t, toolName, choices[0].Message.ToolName)
	require.JSONEq(t, permissionJSON, choices[0].Message.Content)
}

func TestExecuteSingleToolCallSequential_ToolPermissionResultSkipsStateDelta(
	t *testing.T,
) {
	const (
		toolName       = "delete_file"
		toolCallID     = "call-deny-delta"
		denyReason     = "write access is disabled"
		stateDeltaKey  = "denied_delta"
		permissionJSON = `{"status":"denied","tool":"delete_file","reason":"write access is disabled"}`
	)

	var calledTool bool
	tl := &permissionMockTool{
		mockCallableTool: &mockCallableTool{
			declaration: &tool.Declaration{Name: toolName},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				calledTool = true
				return map[string]any{"ok": true}, nil
			},
		},
		decision: tool.DenyPermission(denyReason),
		stateDelta: map[string][]byte{
			stateDeltaKey: []byte("should-not-persist"),
		},
	}
	ev, err := NewFunctionCallResponseProcessor(false, nil).
		executeSingleToolCallSequential(
			context.Background(),
			&agent.Invocation{AgentName: "a", Model: &mockModel{}},
			&model.Response{Choices: []model.Choice{{}}},
			map[string]tool.Tool{toolName: tl},
			make(chan *event.Event, 1),
			0,
			model.ToolCall{
				ID: toolCallID,
				Function: model.FunctionDefinitionParam{
					Name:      toolName,
					Arguments: []byte(`{}`),
				},
			},
		)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.False(t, calledTool)
	require.False(t, tl.stateDeltaCalled)
	require.NotContains(t, ev.StateDelta, stateDeltaKey)
	require.Len(t, ev.Choices, 1)
	require.JSONEq(t, permissionJSON, ev.Choices[0].Message.Content)
}

func TestExecuteSingleToolCallSequential_ToolPermissionResultIgnoresToolSkipSummarization(
	t *testing.T,
) {
	const (
		toolName       = "delete_file"
		toolCallID     = "call-deny-skip"
		denyReason     = "write access is disabled"
		permissionJSON = `{"status":"denied","tool":"delete_file","reason":"write access is disabled"}`
	)

	tl := &permissionMockTool{
		mockCallableTool: &mockCallableTool{
			declaration: &tool.Declaration{Name: toolName},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return map[string]any{"ok": true}, nil
			},
		},
		decision:      tool.DenyPermission(denyReason),
		skipSummarize: true,
	}
	ev, err := NewFunctionCallResponseProcessor(false, nil).
		executeSingleToolCallSequential(
			context.Background(),
			&agent.Invocation{AgentName: "a", Model: &mockModel{}},
			&model.Response{Choices: []model.Choice{{}}},
			map[string]tool.Tool{toolName: tl},
			make(chan *event.Event, 1),
			0,
			model.ToolCall{
				ID: toolCallID,
				Function: model.FunctionDefinitionParam{
					Name:      toolName,
					Arguments: []byte(`{}`),
				},
			},
		)
	require.NoError(t, err)
	require.NotNil(t, ev)
	require.False(t, ev.Actions != nil && ev.Actions.SkipSummarization)
	require.Len(t, ev.Choices, 1)
	require.JSONEq(t, permissionJSON, ev.Choices[0].Message.Content)
}

func TestExecuteToolWithCallbacks_ToolPermissionCheckerAskSkipsRunPolicy(
	t *testing.T,
) {
	const (
		toolName       = "shell"
		askReason      = "shell commands require review"
		permissionJSON = `{"status":"approval_required","tool":"shell","reason":"shell commands require review"}`
	)

	var (
		calledTool      bool
		calledRunPolicy bool
	)
	tl := &permissionMockTool{
		mockCallableTool: &mockCallableTool{
			declaration: &tool.Declaration{Name: toolName},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				calledTool = true
				return map[string]any{"ok": true}, nil
			},
		},
		decision: tool.AskPermission(askReason),
	}
	inv := &agent.Invocation{
		RunOptions: agent.NewRunOptions(agent.WithToolPermissionPolicyFunc(
			func(_ context.Context, _ *tool.PermissionRequest) (tool.PermissionDecision, error) {
				calledRunPolicy = true
				return tool.AllowPermission(), nil
			},
		)),
	}

	_, res, _, _, _, err := NewFunctionCallResponseProcessor(false, nil).
		executeToolWithCallbacks(
			context.Background(),
			inv,
			model.ToolCall{
				ID: "call-ask",
				Function: model.FunctionDefinitionParam{
					Name:      toolName,
					Arguments: []byte(`{}`),
				},
			},
			tl,
			nil,
		)
	require.NoError(t, err)
	require.False(t, calledTool)
	require.False(t, calledRunPolicy)
	require.JSONEq(t, permissionJSON, string(mustJSON(res)))
}

func TestExecuteToolWithCallbacks_ToolPermissionReceivesMetadata(
	t *testing.T,
) {
	const toolName = "web_search"
	var calledRunPolicy bool
	tl := &permissionMockTool{
		mockCallableTool: &mockCallableTool{
			declaration: &tool.Declaration{Name: toolName},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return map[string]any{"ok": true}, nil
			},
		},
		metadata: tool.ToolMetadata{
			ReadOnly:     true,
			SearchOrRead: true,
			OpenWorld:    true,
		},
		decision: tool.AllowPermission(),
	}
	inv := &agent.Invocation{
		RunOptions: agent.NewRunOptions(agent.WithToolPermissionPolicyFunc(
			func(_ context.Context, req *tool.PermissionRequest) (tool.PermissionDecision, error) {
				calledRunPolicy = true
				require.True(t, req.Metadata.ReadOnly)
				require.True(t, req.Metadata.SearchOrRead)
				require.True(t, req.Metadata.OpenWorld)
				return tool.AllowPermission(), nil
			},
		)),
	}

	_, res, _, _, _, err := NewFunctionCallResponseProcessor(false, nil).
		executeToolWithCallbacks(
			context.Background(),
			inv,
			model.ToolCall{
				ID: "call-allow",
				Function: model.FunctionDefinitionParam{
					Name:      toolName,
					Arguments: []byte(`{}`),
				},
			},
			tl,
			nil,
		)
	require.NoError(t, err)
	require.True(t, calledRunPolicy)
	require.JSONEq(t, `{"ok":true}`, string(mustJSON(res)))
}

func TestExecuteToolCall_StreamableFinalStateOnlyResultAfterToolContextReplacementStillSkipsDefaultMessage(t *testing.T) {
	ctx := context.Background()
	callbacks := tool.NewCallbacks()
	callbacks.RegisterAfterTool(func(
		_ context.Context,
		_ *tool.AfterToolArgs,
	) (*tool.AfterToolResult, error) {
		return &tool.AfterToolResult{
			Context: context.Background(),
		}, nil
	})
	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{
		InvocationID: "inv-state-only-after",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "final",
			Arguments: []byte(`{}`),
		},
	}
	tools := map[string]tool.Tool{
		"final": &finalResultStreamTool{
			name:       "final",
			stateDelta: map[string][]byte{"final": []byte(`"ok"`)},
		},
	}
	eventCh := make(chan *event.Event, 4)
	execution, err := p.executeToolCall(
		ctx,
		inv,
		tc,
		tools,
		0,
		eventCh,
	)
	choices := execution.choices
	require.NoError(t, err)
	require.Len(t, choices, 1)
	require.Equal(t, model.RoleTool, choices[0].Message.Role)
	require.Equal(t, tc.ID, choices[0].Message.ToolID)
	require.Equal(t, "null", choices[0].Message.Content)
	first := <-eventCh
	require.NotNil(t, first)
	require.True(t, first.IsPartial)
	require.Equal(t, "line-1", first.Choices[0].Delta.Content)
	second := <-eventCh
	require.NotNil(t, second)
	require.True(t, second.IsPartial)
	require.Equal(t, []byte(`"ok"`), second.StateDelta["final"])
	select {
	case evt := <-eventCh:
		require.Failf(t, "unexpected tool message event", "%#v", evt)
	default:
	}
}

func TestExecuteToolCall_StreamableFinalStateOnlyResultStillRunsToolResultMessagesCallback(t *testing.T) {
	ctx := context.Background()
	callbacks := tool.NewCallbacks()
	var gotDefault model.Message
	var called bool
	callbacks.RegisterToolResultMessages(func(
		_ context.Context,
		in *tool.ToolResultMessagesInput,
	) (any, error) {
		called = true
		msg, ok := in.DefaultToolMessage.(model.Message)
		require.True(t, ok)
		gotDefault = msg
		return model.Message{
			Role:    model.RoleTool,
			ToolID:  in.ToolCallID,
			Content: `{"from":"callback"}`,
		}, nil
	})
	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{
		InvocationID: "inv-state-only-callback",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "final",
			Arguments: []byte(`{}`),
		},
	}
	tools := map[string]tool.Tool{
		"final": &finalResultStreamTool{
			name:       "final",
			stateDelta: map[string][]byte{"final": []byte(`"ok"`)},
		},
	}
	eventCh := make(chan *event.Event, 4)
	execution, err := p.executeToolCall(
		ctx,
		inv,
		tc,
		tools,
		0,
		eventCh,
	)
	choices := execution.choices
	require.NoError(t, err)
	require.True(t, called)
	require.Equal(t, model.RoleTool, gotDefault.Role)
	require.Equal(t, tc.ID, gotDefault.ToolID)
	require.Equal(t, "null", gotDefault.Content)
	require.Len(t, choices, 1)
	require.Equal(t, `{"from":"callback"}`, choices[0].Message.Content)
	require.Equal(t, tc.ID, choices[0].Message.ToolID)
}

func TestExecuteToolCall_StreamableFinalStateOnlyResultCallbackError(t *testing.T) {
	ctx := context.Background()
	callbacks := tool.NewCallbacks()
	callbacks.RegisterToolResultMessages(func(
		_ context.Context,
		_ *tool.ToolResultMessagesInput,
	) (any, error) {
		return nil, errors.New("callback boom")
	})
	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{
		InvocationID: "inv-state-only-callback-error",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "final",
			Arguments: []byte(`{}`),
		},
	}
	tools := map[string]tool.Tool{
		"final": &finalResultStreamTool{
			name:       "final",
			stateDelta: map[string][]byte{"final": []byte(`"ok"`)},
		},
	}
	eventCh := make(chan *event.Event, 4)
	execution, err := p.executeToolCall(
		ctx,
		inv,
		tc,
		tools,
		0,
		eventCh,
	)
	choices := execution.choices
	require.ErrorContains(t, err, "callback boom")
	require.Nil(t, choices)
	require.True(t, hasSyntheticStateOnlyToolChoice(execution.ctx))
}

func TestExecuteToolCall_StreamableFinalStateOnlyResultCallbackFallsBackToDefaultChoice(t *testing.T) {
	ctx := context.Background()
	callbacks := tool.NewCallbacks()
	callbacks.RegisterToolResultMessages(func(
		_ context.Context,
		_ *tool.ToolResultMessagesInput,
	) (any, error) {
		return nil, nil
	})
	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{
		InvocationID: "inv-state-only-callback-default",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tc := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "final",
			Arguments: []byte(`{}`),
		},
	}
	tools := map[string]tool.Tool{
		"final": &finalResultStreamTool{
			name:       "final",
			stateDelta: map[string][]byte{"final": []byte(`"ok"`)},
		},
	}
	eventCh := make(chan *event.Event, 4)
	execution, err := p.executeToolCall(
		ctx,
		inv,
		tc,
		tools,
		0,
		eventCh,
	)
	choices := execution.choices
	require.NoError(t, err)
	require.Len(t, choices, 1)
	require.Equal(t, model.RoleTool, choices[0].Message.Role)
	require.Equal(t, tc.ID, choices[0].Message.ToolID)
	require.Equal(t, "null", choices[0].Message.Content)
}

func TestHandleFunctionCalls_PreservesStateOnlyToolChoiceAlongsideOtherToolResults(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)
	inv := &agent.Invocation{
		InvocationID: "inv-multi-state-only",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tools := map[string]tool.Tool{
		"state-only": &finalResultStreamTool{
			name:       "state-only",
			stateDelta: map[string][]byte{"final": []byte(`"ok"`)},
		},
		"echo": &mockCallableTool{
			declaration: &tool.Declaration{Name: "echo"},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return "echo-result", nil
			},
		},
	}
	rsp := &model.Response{
		Model: "m",
		Choices: []model.Choice{{
			Message: model.Message{
				ToolCalls: []model.ToolCall{
					{
						ID: "call-state",
						Function: model.FunctionDefinitionParam{
							Name:      "state-only",
							Arguments: []byte(`{}`),
						},
					},
					{
						ID: "call-echo",
						Function: model.FunctionDefinitionParam{
							Name:      "echo",
							Arguments: []byte(`{}`),
						},
					},
				},
			},
		}},
	}
	eventCh := make(chan *event.Event, 4)
	evt, err := p.handleFunctionCalls(ctx, inv, rsp, tools, eventCh)
	require.NoError(t, err)
	require.NotNil(t, evt)
	require.Len(t, evt.Choices, 2)
	require.Equal(t, "call-state", evt.Choices[0].Message.ToolID)
	require.Equal(t, "null", evt.Choices[0].Message.Content)
	require.Equal(t, "call-echo", evt.Choices[1].Message.ToolID)
	require.Equal(t, `"echo-result"`, evt.Choices[1].Message.Content)
}

func TestShouldRequestStructuredStreamErrors_NilAndNamedTool(t *testing.T) {
	require.False(t, shouldRequestStructuredStreamErrors(nil))
	require.False(t, shouldRequestStructuredStreamErrors(
		&structuredErrorPreferenceStreamTool{name: "legacy", structured: true},
	))
	baseTool := &structuredErrorOptInStreamTool{
		structuredErrorPreferenceStreamTool: structuredErrorPreferenceStreamTool{
			name:       "structured",
			structured: true,
		},
	}
	namedTools := itool.NewNamedToolSet(&mockToolSet{tools: []tool.Tool{baseTool}}).Tools(context.Background())
	require.Len(t, namedTools, 1)
	namedStreamTool, ok := namedTools[0].(tool.StreamableTool)
	require.True(t, ok)
	require.True(t, shouldRequestStructuredStreamErrors(namedStreamTool))
	patchedTools := itool.ApplyDeclarations([]tool.Tool{baseTool}, []tool.Declaration{{
		Name:        "structured",
		Description: "patched",
	}})
	require.Len(t, patchedTools, 1)
	patchedStreamTool, ok := patchedTools[0].(tool.StreamableTool)
	require.True(t, ok)
	require.True(t, shouldRequestStructuredStreamErrors(patchedStreamTool))
}

func TestHasSyntheticStateOnlyToolChoice_NilContext(t *testing.T) {
	var ctx context.Context
	require.False(t, hasSyntheticStateOnlyToolChoice(ctx))
}

func TestHandleFunctionCalls_PreservesCallbackDefaultStateOnlyToolChoiceAlongsideOtherToolResults(t *testing.T) {
	callbacks := tool.NewCallbacks()
	callbacks.RegisterToolResultMessages(func(
		_ context.Context,
		in *tool.ToolResultMessagesInput,
	) (any, error) {
		if in.ToolName == "state-only" {
			return in.DefaultToolMessage, nil
		}
		return nil, nil
	})
	p := NewFunctionCallResponseProcessor(false, callbacks)
	inv := &agent.Invocation{
		InvocationID: "inv-multi-state-only-callback",
		AgentName:    "tester",
		Branch:       "br",
		Model:        &mockModel{},
	}
	tools := map[string]tool.Tool{
		"state-only": &finalResultStreamTool{
			name:       "state-only",
			stateDelta: map[string][]byte{"final": []byte(`"ok"`)},
		},
		"echo": &mockCallableTool{
			declaration: &tool.Declaration{Name: "echo"},
			callFn: func(_ context.Context, _ []byte) (any, error) {
				return "echo-result", nil
			},
		},
	}
	rsp := &model.Response{
		Model: "m",
		Choices: []model.Choice{{
			Message: model.Message{
				ToolCalls: []model.ToolCall{
					{
						ID: "call-state",
						Function: model.FunctionDefinitionParam{
							Name:      "state-only",
							Arguments: []byte(`{}`),
						},
					},
					{
						ID: "call-echo",
						Function: model.FunctionDefinitionParam{
							Name:      "echo",
							Arguments: []byte(`{}`),
						},
					},
				},
			},
		}},
	}
	eventCh := make(chan *event.Event, 4)
	evt, err := p.handleFunctionCalls(context.Background(), inv, rsp, tools, eventCh)
	require.NoError(t, err)
	require.NotNil(t, evt)
	require.Len(t, evt.Choices, 2)
	require.Equal(t, "call-state", evt.Choices[0].Message.ToolID)
	require.Equal(t, "null", evt.Choices[0].Message.Content)
	require.Equal(t, "call-echo", evt.Choices[1].Message.ToolID)
	require.Equal(t, `"echo-result"`, evt.Choices[1].Message.Content)
}

type mockToolSet struct {
	tools []tool.Tool
}

func (s *mockToolSet) Tools(ctx context.Context) []tool.Tool {
	return s.tools
}

func (s *mockToolSet) Close() error {
	return nil
}

func (s *mockToolSet) Name() string {
	return "mock"
}

func TestExecuteSingleToolCallSequential_SetsTransferTag(t *testing.T) {
	ctx := context.Background()
	p := NewFunctionCallResponseProcessor(false, nil)

	inv := &agent.Invocation{
		AgentName:    "coordinator",
		InvocationID: "inv-transfer",
		Model:        &mockModel{},
	}

	tools := map[string]tool.Tool{
		transfer.TransferToolName: &mockCallableTool{
			declaration: &tool.Declaration{Name: transfer.TransferToolName, Description: "transfer"},
			callFn: func(_ context.Context, args []byte) (any, error) {
				return map[string]any{"args": string(args)}, nil
			},
		},
	}

	tc := model.ToolCall{
		ID: "call-transfer",
		Function: model.FunctionDefinitionParam{
			Name:      transfer.TransferToolName,
			Arguments: []byte(`{"message":"hi"}`),
		},
	}
	rsp := &model.Response{
		Model: "model-x",
		Choices: []model.Choice{
			{Message: model.Message{ToolCalls: []model.ToolCall{tc}}},
		},
	}

	evt, err := p.executeSingleToolCallSequential(ctx, inv, rsp, tools, nil, 0, tc)
	require.NoError(t, err)
	require.NotNil(t, evt)
	require.Equal(t, event.TransferTag, evt.Tag)
	require.Equal(t, transfer.TransferToolName, evt.Response.Choices[0].Message.ToolName)
}

// mockMetaGetter is a test type that implements the GetMeta interface.
type mockMetaGetter struct {
	meta map[string]any
}

func (m *mockMetaGetter) GetMeta() map[string]any {
	return m.meta
}

// mockNonMetaGetter is a test type that does not implement GetMeta.
type mockNonMetaGetter struct {
	value string
}

func TestExtractMetaFromResult_Nil(t *testing.T) {
	meta := extractMetaFromResult(nil)
	assert.Nil(t, meta)
}

func TestExtractMetaFromResult_NonMetaGetter(t *testing.T) {
	// Test with a type that does not implement GetMeta
	result := &mockNonMetaGetter{value: "test"}
	meta := extractMetaFromResult(result)
	assert.Nil(t, meta)
}

func TestExtractMetaFromResult_WithMetaGetter(t *testing.T) {
	// Test with a type that implements GetMeta
	expectedMeta := map[string]any{
		"tokenCount": 42,
		"model":      "gpt-4",
	}
	result := &mockMetaGetter{meta: expectedMeta}
	meta := extractMetaFromResult(result)
	assert.NotNil(t, meta)
	assert.Equal(t, expectedMeta["tokenCount"], meta["tokenCount"])
	assert.Equal(t, expectedMeta["model"], meta["model"])
}

func TestExtractMetaFromResult_WithNilMeta(t *testing.T) {
	// Test with a MetaGetter that returns nil meta
	result := &mockMetaGetter{meta: nil}
	meta := extractMetaFromResult(result)
	assert.Nil(t, meta)
}

func TestExtractMetaFromResult_WithEmptyMeta(t *testing.T) {
	// Test with a MetaGetter that returns empty map
	result := &mockMetaGetter{meta: map[string]any{}}
	meta := extractMetaFromResult(result)
	assert.NotNil(t, meta)
	assert.Empty(t, meta)
}

func TestExecuteToolWithCallbacks_RetryDoesNotReplayCallbacks(t *testing.T) {
	var beforeCalls int
	var afterCalls int
	var toolCalls int
	callbacks := tool.NewCallbacks()
	callbacks.RegisterBeforeTool(func(
		ctx context.Context,
		args *tool.BeforeToolArgs,
	) (*tool.BeforeToolResult, error) {
		beforeCalls++
		return &tool.BeforeToolResult{}, nil
	})
	callbacks.RegisterAfterTool(func(
		ctx context.Context,
		args *tool.AfterToolArgs,
	) (*tool.AfterToolResult, error) {
		afterCalls++
		require.NoError(t, args.Error)
		return &tool.AfterToolResult{}, nil
	})
	p := NewFunctionCallResponseProcessor(
		false,
		callbacks,
		WithToolCallRetryPolicy(&tool.RetryPolicy{
			MaxAttempts:     2,
			InitialInterval: 0,
		}),
	)
	tc := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "retry-tool",
			Arguments: []byte(`{"x":1}`),
		},
	}
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "retry-tool"},
		callFn: func(ctx context.Context, args []byte) (any, error) {
			toolCalls++
			if toolCalls == 1 {
				return nil, io.ErrUnexpectedEOF
			}
			return map[string]any{"ok": true}, nil
		},
	}
	gotCtx, result, modifiedArgs, suppressDefaultToolMessage, skipSummarization, err := p.executeToolWithCallbacks(
		context.Background(),
		nil,
		tc,
		tl,
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, gotCtx)
	require.Equal(t, 1, beforeCalls)
	require.Equal(t, 1, afterCalls)
	require.Equal(t, 2, toolCalls)
	require.Equal(t, tc.Function.Arguments, modifiedArgs)
	require.False(t, suppressDefaultToolMessage)
	require.False(t, skipSummarization)
	require.Equal(t, map[string]any{"ok": true}, result)
}

func TestExecuteCallableTool_RetryOnResultError(t *testing.T) {
	var toolCalls int
	p := NewFunctionCallResponseProcessor(
		false,
		nil,
		WithToolCallRetryPolicy(&tool.RetryPolicy{
			MaxAttempts:     2,
			InitialInterval: 0,
			RetryOn: func(ctx context.Context, info *tool.RetryInfo) (bool, error) {
				return info.ResultError, nil
			},
		}),
	)
	tc := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "retry-tool",
			Arguments: []byte(`{}`),
		},
	}
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "retry-tool"},
		callFn: func(ctx context.Context, args []byte) (any, error) {
			toolCalls++
			if toolCalls == 1 {
				return &mockRetryResult{value: "first", fail: true}, nil
			}
			return &mockRetryResult{value: "second"}, nil
		},
	}
	_, result, _, err := p.executeCallableTool(context.Background(), tc, tl)
	require.NoError(t, err)
	require.Equal(t, 2, toolCalls)
	got, ok := result.(*mockRetryResult)
	require.True(t, ok)
	require.Equal(t, "second", got.value)
}

func TestExecuteCallableTool_DoesNotRetryStopError(t *testing.T) {
	var toolCalls int
	p := NewFunctionCallResponseProcessor(
		false,
		nil,
		WithToolCallRetryPolicy(&tool.RetryPolicy{
			MaxAttempts:     3,
			InitialInterval: 0,
			RetryOn: func(ctx context.Context, info *tool.RetryInfo) (bool, error) {
				return true, nil
			},
		}),
	)
	tc := model.ToolCall{
		ID: "call-1",
		Function: model.FunctionDefinitionParam{
			Name:      "stop-tool",
			Arguments: []byte(`{}`),
		},
	}
	tl := &mockCallableTool{
		declaration: &tool.Declaration{Name: "stop-tool"},
		callFn: func(ctx context.Context, args []byte) (any, error) {
			toolCalls++
			return nil, agent.NewStopError("stop")
		},
	}
	_, _, _, err := p.executeCallableTool(context.Background(), tc, tl)
	require.Error(t, err)
	_, ok := agent.AsStopError(err)
	require.True(t, ok)
	require.Equal(t, 1, toolCalls)
}

// =============================================================================
// Regression tests for marshalJSONNoHTMLEscape and its callers.
// These verify that <, >, & in tool results are NOT HTML-escaped,
// which previously caused LLMs to see \u003c instead of < in code output.
// =============================================================================

func TestMarshalJSONNoHTMLEscape_PreservesSpecialChars(t *testing.T) {
	tests := []struct {
		name  string
		input any
		want  string // expected substring that must appear un-escaped
	}{
		{
			name:  "less than in Go channel receive",
			input: map[string]string{"output": "<-done"},
			want:  `"output":"<-done"`,
		},
		{
			name:  "angle brackets in generic type",
			input: map[string]string{"type": "map[string]<Value>"},
			want:  `"type":"map[string]<Value>"`,
		},
		{
			name:  "ampersand in shell command",
			input: map[string]string{"cmd": "a && b"},
			want:  `"cmd":"a && b"`,
		},
		{
			name:  "greater than comparison",
			input: map[string]string{"expr": "if x > 0"},
			want:  `"expr":"if x > 0"`,
		},
		{
			name:  "all three special chars together",
			input: map[string]string{"code": "for i := 0; i < len(s) && s[i] > 0; i++ { <-ch }"},
			want:  `< len(s) && s[i] > 0`,
		},
		{
			name:  "HTML-like content preserved as-is",
			input: map[string]string{"html": "<script>alert('x')</script>"},
			want:  `<script>alert('x')</script>`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := marshalJSONNoHTMLEscape(tt.input)
			require.NoError(t, err)
			assert.Contains(t, string(got), tt.want,
				"expected un-escaped chars, got: %s", string(got))
			// Also verify the old json.Marshal WOULD have escaped them.
			stdBytes, _ := json.Marshal(tt.input)
			assert.NotContains(t, string(stdBytes), tt.want,
				"std json.Marshal should escape these chars (sanity check)")
		})
	}
}

func TestMarshalJSONNoHTMLEscape_ValidJSON(t *testing.T) {
	inputs := []any{
		map[string]string{"k": "<value>"},
		map[string]any{"nested": map[string]int{"a": 1}},
		[]string{"<a>", "&b", ">c"},
		"hello <world>",
		42,
		true,
		nil,
	}
	for _, input := range inputs {
		got, err := marshalJSONNoHTMLEscape(input)
		require.NoError(t, err)
		// Must be valid JSON — round-trip through json.Unmarshal.
		var decoded any
		err = json.Unmarshal(got, &decoded)
		assert.NoError(t, err, "output is not valid JSON: %s", string(got))
	}
}

func TestMarshalJSONNoHTMLEscape_MatchesMarshalForSafeInputs(t *testing.T) {
	// For inputs without <, >, & the output must be byte-identical to json.Marshal.
	inputs := []any{
		map[string]string{"name": "hello", "value": "world"},
		map[string]int{"a": 1, "b": 2},
		"plain string",
		123,
		true,
		[]int{1, 2, 3},
		nil,
	}
	for _, input := range inputs {
		got, err := marshalJSONNoHTMLEscape(input)
		require.NoError(t, err)
		stdBytes, err := json.Marshal(input)
		require.NoError(t, err)
		assert.Equal(t, string(stdBytes), string(got),
			"for safe input %v, output should match json.Marshal", input)
	}
}

func TestMarshalJSONNoHTMLEscape_ErrorOnNonSerializable(t *testing.T) {
	_, err := marshalJSONNoHTMLEscape(func() {})
	assert.Error(t, err, "function values should not be serializable")
}

func TestMarshalJSONNoHTMLEscape_Unicode(t *testing.T) {
	input := map[string]string{"msg": "你好世界 <-ch"}
	got, err := marshalJSONNoHTMLEscape(input)
	require.NoError(t, err)
	assert.Contains(t, string(got), "<-ch", "angle bracket must not be escaped")
	// Unicode CJK characters are preserved (not ASCII-escaped) by json.Encoder default.
	assert.Contains(t, string(got), "你好世界")
}

func TestBuildDefaultToolMessage_NoHTMLEscape(t *testing.T) {
	// End-to-end test: tool returning Go source code with channel ops.
	result := map[string]any{
		"exit_code": 0,
		"output":    "    <-done\n    for i := 0; i < 10; i++ {\n        fmt.Println(i)\n    }",
		"status":    "exited",
	}
	msg, _, err := buildDefaultToolMessage(
		context.Background(), "call-123", result, nil, false,
	)
	require.NoError(t, err)
	assert.Equal(t, "call-123", msg.ToolID)
	assert.Contains(t, msg.Content, "<-done",
		"channel receive must not be escaped to \\u003c-done")
	assert.Contains(t, msg.Content, "i < 10",
		"less-than in loop must not be escaped")
	assert.NotContains(t, msg.Content, `\u003c`,
		"must not contain HTML-escaped less-than")
	assert.NotContains(t, msg.Content, `\u003e`,
		"must not contain HTML-escaped greater-than")
	assert.NotContains(t, msg.Content, `\u0026`,
		"must not contain HTML-escaped ampersand")
}

func TestBuildDefaultToolMessage_BackwardCompat(t *testing.T) {
	// Verify that normal tool results (without special chars) produce the
	// exact same output as the old json.Marshal path would have.
	tests := []struct {
		name   string
		result any
	}{
		{"string result", "success"},
		{"map result", map[string]any{"message": "done", "count": 42}},
		{"nil result", nil},
		{"bool result", true},
		{"nested result", map[string]any{
			"todos": []map[string]string{
				{"content": "step 1", "status": "completed"},
				{"content": "step 2", "status": "pending"},
			},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg, _, err := buildDefaultToolMessage(
				context.Background(), "id-1", tt.result, nil, false,
			)
			require.NoError(t, err)
			// Compare with what json.Marshal would produce (they should
			// be identical for inputs without < > &).
			expected, err := json.Marshal(tt.result)
			require.NoError(t, err)
			assert.Equal(t, string(expected), msg.Content)
		})
	}
}

func TestMarshalChunkToText_NoHTMLEscape(t *testing.T) {
	// marshalChunkToText with a non-string value containing special chars.
	chunk := map[string]string{"output": "<-ch && x > 0"}
	text := marshalChunkToText(chunk)
	assert.Contains(t, text, "<-ch",
		"less-than must be preserved in streaming chunk")
	assert.Contains(t, text, "&& x > 0",
		"ampersand and greater-than must be preserved")
	assert.NotContains(t, text, `\u003c`)
	assert.NotContains(t, text, `\u0026`)
}

func TestMarshalChunkToText_StringPassthrough(t *testing.T) {
	// String values bypass JSON marshaling entirely.
	input := "<-done && x > 0"
	assert.Equal(t, input, marshalChunkToText(input))
}

type concurrencyBlockingTool struct {
	name    string
	started chan<- struct{}
	release <-chan struct{}
	active  atomic.Int64
	max     atomic.Int64
}

func (t *concurrencyBlockingTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: t.name}
}

func (t *concurrencyBlockingTool) Call(
	ctx context.Context,
	_ []byte,
) (any, error) {
	active := t.active.Add(1)
	defer t.active.Add(-1)
	for {
		maxActive := t.max.Load()
		if active <= maxActive || t.max.CompareAndSwap(maxActive, active) {
			break
		}
	}
	select {
	case t.started <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-t.release:
		return "done", nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestFunctionCallResponseProcessor_ToolConcurrencyScopeLimitsCalls(
	t *testing.T,
) {
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	blocking := &concurrencyBlockingTool{
		name:    "subagent",
		started: started,
		release: release,
	}
	tools := map[string]tool.Tool{"subagent": blocking}
	processor := NewFunctionCallResponseProcessor(
		true,
		nil,
	)
	ctx := toolcall.WithLimiter(
		context.Background(),
		toolcall.NewLimiter(tool.ConcurrencyConfig{
			Groups: []tool.ConcurrencyGroup{{
				ToolNames: []string{"subagent"},
				Limit:     2,
			}},
		}),
	)

	results := make(chan error, 4)
	for i := 0; i < 4; i++ {
		i := i
		go func() {
			_, err := processor.executeToolCall(
				ctx,
				nil,
				model.ToolCall{
					ID: fmt.Sprintf("call-%d", i),
					Function: model.FunctionDefinitionParam{
						Name:      "subagent",
						Arguments: []byte(`{}`),
					},
				},
				tools,
				i,
				nil,
			)
			results <- err
		}()
	}

	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for limited tool call to start")
		}
	}
	select {
	case <-started:
		t.Fatal("more tool calls started than the configured group limit")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	for i := 0; i < 4; i++ {
		select {
		case err := <-results:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for limited tool call to finish")
		}
	}
	require.Equal(t, int64(2), blocking.max.Load())
}
