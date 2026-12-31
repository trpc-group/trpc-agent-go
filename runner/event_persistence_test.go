//
// Tencent is pleased to support the open source community by making trpc-agent-go
// available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/graph"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/dynamicworkflow"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type persistReliabilityModel struct {
	name     string
	calls    atomic.Int32
	generate func(ctx context.Context, call int, req *model.Request) (<-chan *model.Response, error)
}

func (m *persistReliabilityModel) Info() model.Info { return model.Info{Name: m.name} }

func (m *persistReliabilityModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	return m.generate(ctx, int(m.calls.Add(1)), req)
}

type persistReliabilityPlugin struct {
	name string
	fn   func(context.Context, *agent.Invocation, *event.Event) (*event.Event, error)
}

func (p *persistReliabilityPlugin) Name() string { return p.name }

func (p *persistReliabilityPlugin) Register(r *plugin.Registry) {
	r.OnEvent(p.fn)
}

// ctxCheckingSessionService wraps a SessionService and rejects AppendEvent when
// ctx is already expired, matching network-backed stores (Postgres/MySQL/Redis).
type ctxCheckingSessionService struct {
	session.Service
	onAppend func(ctx context.Context, sess *session.Session, evt *event.Event, next func() error) error
}

func (s *ctxCheckingSessionService) AppendEvent(
	ctx context.Context,
	sess *session.Session,
	evt *event.Event,
	opts ...session.Option,
) error {
	next := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return s.Service.AppendEvent(ctx, sess, evt, opts...)
	}
	if s.onAppend != nil {
		return s.onAppend(ctx, sess, evt, next)
	}
	return next()
}

func TestRunner_SlowClientQueuedToolResultPersistsOnceAtDeadline(t *testing.T) {
	toolDone := make(chan struct{})
	work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		defer close(toolDone)
		return "secret-tool-output", nil
	}, function.WithName("work"))

	mdl := &persistReliabilityModel{
		name: "slow-client-dl",
		generate: func(_ context.Context, call int, _ *model.Request) (<-chan *model.Response, error) {
			ch := make(chan *model.Response, 4)
			if call == 1 {
				ch <- &model.Response{
					ID:        "r1",
					Object:    model.ObjectTypeChatCompletionChunk,
					IsPartial: true,
					Choices:   []model.Choice{{Delta: model.NewAssistantMessage("thinking-1")}},
				}
				ch <- &model.Response{
					ID:        "r1",
					Object:    model.ObjectTypeChatCompletionChunk,
					IsPartial: true,
					Choices:   []model.Choice{{Delta: model.NewAssistantMessage("thinking-2")}},
				}
				msg := model.NewAssistantMessage("")
				msg.ToolCalls = []model.ToolCall{{
					ID:       "call-1",
					Type:     "function",
					Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
				}}
				ch <- &model.Response{
					ID:      "r1",
					Object:  model.ObjectTypeChatCompletion,
					Done:    true,
					Choices: []model.Choice{{Message: msg}},
				}
			} else {
				ch <- &model.Response{
					ID:      "r2",
					Object:  model.ObjectTypeChatCompletion,
					Done:    true,
					Choices: []model.Choice{{Message: model.NewAssistantMessage("final")}},
				}
			}
			close(ch)
			return ch, nil
		},
	}

	var (
		pluginCalls atomic.Int32
		appendCalls atomic.Int32
		mu          sync.Mutex
		savedBody   string
		pluginID    string
		savedID     string
	)
	baseSvc := inmemory.NewSessionService()
	defer baseSvc.Close()
	svc := &ctxCheckingSessionService{
		Service: baseSvc,
		onAppend: func(_ context.Context, _ *session.Session, evt *event.Event, next func() error) error {
			err := next()
			if err == nil && evt != nil && evt.IsToolResultResponse() {
				appendCalls.Add(1)
				mu.Lock()
				savedBody = evt.Choices[0].Message.Content
				savedID = evt.ID
				mu.Unlock()
			}
			return err
		},
	}
	plug := &persistReliabilityPlugin{
		name: "redact",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e != nil && e.IsToolResultResponse() {
				pluginCalls.Add(1)
				mu.Lock()
				pluginID = e.ID
				mu.Unlock()
				e.Choices[0].Message.Content = "[redacted]"
			}
			return e, nil
		},
	}

	// Buffer size 4 lets the 3 preprocessing events + 1st chunk fill
	// processedEventCh, stalls Runner on the 2nd chunk, and leaves the tool
	// call and tool result buffered directly in loop.agentEventCh.
	ag := llmagent.New(
		"agent",
		llmagent.WithModel(mdl),
		llmagent.WithTools([]tool.Tool{work}),
		llmagent.WithChannelBufferSize(4),
	)
	r := NewRunner("app-slow-dl", ag, WithSessionService(svc), WithPlugins(plug))
	defer r.Close()

	runCtx, cancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
	defer cancel()

	ch, err := r.Run(runCtx, "u1", "s1", model.NewUserMessage("go"))
	require.NoError(t, err)

	// Wait until the tool finishes while NEVER reading ch, so Runner stalls on
	// processedEventCh and the tool result stays buffered in agentEventCh until
	// runCtx expires and Runner drains it in runEventLoop's defer.
	<-toolDone
	<-runCtx.Done()
	for range ch {
	}

	require.EqualValues(t, 1, pluginCalls.Load(), "OnEvent must run exactly once")
	require.EqualValues(t, 1, appendCalls.Load(), "tool result must be persisted exactly once")
	mu.Lock()
	require.Equal(t, "[redacted]", savedBody)
	require.NotEmpty(t, pluginID)
	require.Equal(t, pluginID, savedID, "drained event must preserve original event ID")
	mu.Unlock()
}

func TestRunner_InFlightOnEventPersistsRewrittenIDAtDeadline(t *testing.T) {
	work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		return "raw-sensitive", nil
	}, function.WithName("work"))

	mdl := &persistReliabilityModel{
		name: "inflight-plugin-dl",
		generate: func(_ context.Context, _ int, _ *model.Request) (<-chan *model.Response, error) {
			ch := make(chan *model.Response, 1)
			msg := model.NewAssistantMessage("")
			msg.ToolCalls = []model.ToolCall{{
				ID:       "call-1",
				Type:     "function",
				Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
			}}
			ch <- &model.Response{
				ID:      "r1",
				Object:  model.ObjectTypeChatCompletion,
				Done:    true,
				Choices: []model.Choice{{Message: msg}},
			}
			close(ch)
			return ch, nil
		},
	}

	runCtx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	var (
		pluginCalls atomic.Int32
		appendCalls atomic.Int32
		mu          sync.Mutex
		savedEvent  *event.Event
	)
	baseSvc := inmemory.NewSessionService()
	defer baseSvc.Close()
	svc := &ctxCheckingSessionService{
		Service: baseSvc,
		onAppend: func(_ context.Context, _ *session.Session, evt *event.Event, next func() error) error {
			if evt != nil && evt.IsToolResultResponse() {
				appendCalls.Add(1)
			}
			if err := next(); err != nil {
				return err
			}
			if evt != nil && evt.IsToolResultResponse() {
				mu.Lock()
				savedEvent = evt
				mu.Unlock()
			}
			return nil
		},
	}
	plug := &persistReliabilityPlugin{
		name: "slow-redact-rewrite-id",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e != nil && e.IsToolResultResponse() {
				pluginCalls.Add(1)
				<-runCtx.Done()
				time.Sleep(40 * time.Millisecond)
				e.ID = "rewritten-tool-id"
				e.Choices[0].Message.Content = "[redacted]"
			}
			return e, nil
		},
	}

	ag := llmagent.New("agent", llmagent.WithModel(mdl), llmagent.WithTools([]tool.Tool{work}))
	r := NewRunner("app-inflight-dl", ag, WithSessionService(svc), WithPlugins(plug))
	defer r.Close()

	ch, err := r.Run(runCtx, "u1", "s1", model.NewUserMessage("go"))
	require.NoError(t, err)
	for range ch {
	}

	require.EqualValues(t, 1, pluginCalls.Load(), "OnEvent must run exactly once")
	require.EqualValues(t, 1, appendCalls.Load(), "AppendEvent must run exactly once with live WithoutCancel ctx")
	mu.Lock()
	defer mu.Unlock()
	require.NotNil(t, savedEvent)
	require.Equal(t, "rewritten-tool-id", savedEvent.ID)
	require.Equal(t, "[redacted]", savedEvent.Choices[0].Message.Content)
}

func TestRunner_SlowToolFinishingAfterRunnerClearUsesRetainedAppender(t *testing.T) {
	runCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()

	work := function.NewFunctionTool(func(ctx context.Context, _ struct{}) (string, error) {
		<-ctx.Done()
		time.Sleep(80 * time.Millisecond)
		return "late-result", nil
	}, function.WithName("work"))

	mdl := &persistReliabilityModel{
		name: "late-tool",
		generate: func(_ context.Context, _ int, _ *model.Request) (<-chan *model.Response, error) {
			ch := make(chan *model.Response, 1)
			msg := model.NewAssistantMessage("")
			msg.ToolCalls = []model.ToolCall{{
				ID:       "call-1",
				Type:     "function",
				Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
			}}
			ch <- &model.Response{
				ID:      "r1",
				Object:  model.ObjectTypeChatCompletion,
				Done:    true,
				Choices: []model.Choice{{Message: msg}},
			}
			close(ch)
			return ch, nil
		},
	}

	var pluginCalls, appendCalls atomic.Int32
	baseSvc := inmemory.NewSessionService()
	defer baseSvc.Close()
	svc := &ctxCheckingSessionService{
		Service: baseSvc,
		onAppend: func(_ context.Context, _ *session.Session, evt *event.Event, next func() error) error {
			if err := next(); err != nil {
				return err
			}
			if evt != nil && evt.IsToolResultResponse() {
				appendCalls.Add(1)
			}
			return nil
		},
	}
	plug := &persistReliabilityPlugin{
		name: "redact",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e != nil && e.IsToolResultResponse() {
				pluginCalls.Add(1)
				e.Choices[0].Message.Content = "late-redacted"
			}
			return e, nil
		},
	}

	ag := llmagent.New("agent", llmagent.WithModel(mdl), llmagent.WithTools([]tool.Tool{work}))
	r := NewRunner("app-late-tool", ag, WithSessionService(svc), WithPlugins(plug))
	defer r.Close()

	ch, err := r.Run(runCtx, "u1", "s1", model.NewUserMessage("go"))
	require.NoError(t, err)
	for range ch {
	}

	require.Eventually(t, func() bool {
		return appendCalls.Load() == 1
	}, 3*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 1, pluginCalls.Load())
	require.EqualValues(t, 1, appendCalls.Load())
}

func TestRunner_ParallelPerCallCompletedToolsAllPersistedAtDeadline(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(2)
	toolA := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		wg.Done()
		wg.Wait()
		return "raw-A", nil
	}, function.WithName("toolA"))
	toolB := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		wg.Done()
		wg.Wait()
		return "raw-B", nil
	}, function.WithName("toolB"))

	mdl := &persistReliabilityModel{
		name: "parallel-dl",
		generate: func(_ context.Context, call int, _ *model.Request) (<-chan *model.Response, error) {
			ch := make(chan *model.Response, 1)
			if call == 1 {
				msg := model.NewAssistantMessage("")
				msg.ToolCalls = []model.ToolCall{
					{
						ID:       "call-A",
						Type:     "function",
						Function: model.FunctionDefinitionParam{Name: "toolA", Arguments: []byte(`{}`)},
					},
					{
						ID:       "call-B",
						Type:     "function",
						Function: model.FunctionDefinitionParam{Name: "toolB", Arguments: []byte(`{}`)},
					},
				}
				ch <- &model.Response{
					ID:      "r1",
					Object:  model.ObjectTypeChatCompletion,
					Done:    true,
					Choices: []model.Choice{{Message: msg}},
				}
			} else {
				ch <- &model.Response{
					ID:      "r2",
					Object:  model.ObjectTypeChatCompletion,
					Done:    true,
					Choices: []model.Choice{{Message: model.NewAssistantMessage("done")}},
				}
			}
			close(ch)
			return ch, nil
		},
	}

	runCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	var (
		mu             sync.Mutex
		appendedByTool = map[string]int{}
		appendedBodies = map[string]string{}
		pluginByTool   = map[string]int{}
		firstStalled   atomic.Bool
	)
	baseSvc := inmemory.NewSessionService()
	defer baseSvc.Close()
	svc := &ctxCheckingSessionService{
		Service: baseSvc,
		onAppend: func(_ context.Context, _ *session.Session, evt *event.Event, next func() error) error {
			if err := next(); err != nil {
				return err
			}
			if evt != nil && evt.IsToolResultResponse() {
				mu.Lock()
				for _, ch := range evt.Choices {
					if ch.Message.ToolID != "" {
						appendedByTool[ch.Message.ToolID]++
						appendedBodies[ch.Message.ToolID] = ch.Message.Content
					}
				}
				mu.Unlock()
			}
			return nil
		},
	}
	plug := &persistReliabilityPlugin{
		name: "stall-first-redact",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e == nil || !e.IsToolResultResponse() {
				return e, nil
			}
			toolID := e.Choices[0].Message.ToolID
			mu.Lock()
			pluginByTool[toolID]++
			mu.Unlock()
			if firstStalled.CompareAndSwap(false, true) {
				<-runCtx.Done()
			}
			e.Choices[0].Message.Content = "redacted-" + toolID
			return e, nil
		},
	}

	ag := llmagent.New(
		"parallel-agent",
		llmagent.WithModel(mdl),
		llmagent.WithTools([]tool.Tool{toolA, toolB}),
		llmagent.WithEnableParallelTools(true),
	)
	r := NewRunner("app-parallel-dl", ag, WithSessionService(svc), WithPlugins(plug))
	defer r.Close()

	ch, err := r.Run(
		runCtx,
		"u1",
		"s1",
		model.NewUserMessage("run both"),
		agent.WithToolResultEventPerCallEnabled(true),
	)
	require.NoError(t, err)
	for range ch {
	}

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return appendedByTool["call-A"] == 1 && appendedByTool["call-B"] == 1
	}, 3*time.Second, 10*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, appendedByTool["call-A"])
	require.Equal(t, 1, appendedByTool["call-B"])
	require.Equal(t, "redacted-call-A", appendedBodies["call-A"])
	require.Equal(t, "redacted-call-B", appendedBodies["call-B"])
	require.Equal(t, 1, pluginByTool["call-A"])
	require.Equal(t, 1, pluginByTool["call-B"])
}

func TestRunner_PartialStreamingAndToolChunksDoNotRetainDeduperState(t *testing.T) {
	sess, inv, _ := newPersistenceDedupTestInput()
	service := &mockSessionService{}
	r := &runner{sessionService: service}
	d := &eventPersistenceDeduper{}
	loop := &eventLoopContext{
		sess:                  sess,
		invocation:            inv,
		sharedPersistedEvents: d,
		processedEventCh:      make(chan *event.Event, 1),
		streamFilter:          graph.NewStreamModeFilter(false, nil),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for i := 0; i < 5000; i++ {
		chatChunk := event.NewResponseEvent(inv.InvocationID, "a", &model.Response{
			IsPartial: true,
			Object:    model.ObjectTypeChatCompletionChunk,
			Choices:   []model.Choice{{Delta: model.NewAssistantMessage("token")}},
		})
		require.NoError(t, r.processSingleAgentEvent(ctx, loop, chatChunk))
		<-loop.processedEventCh

		toolChunk := event.NewResponseEvent(inv.InvocationID, "a", &model.Response{
			IsPartial: true,
			Object:    model.ObjectTypeToolResponse,
			Choices: []model.Choice{{
				Message: model.Message{Role: model.RoleTool, ToolID: "call"},
				Delta:   model.Message{Role: model.RoleTool, ToolID: "call", Content: "chunk"},
			}},
		})
		require.NoError(t, r.processSingleAgentEvent(ctx, loop, toolChunk))
		<-loop.processedEventCh
	}
	require.Empty(t, service.appendEventCalls)
	require.Empty(t, d.records)
	require.Empty(t, d.toolResultRecords)
}

func TestRunner_DirectAppenderUsesImmutableEventIDAcrossHookMutation(t *testing.T) {
	svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
		c.Event.ID = "reassigned"
		return next()
	}))
	defer svc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	sess, err := svc.CreateSession(ctx, session.Key{AppName: "app-stable-key", UserID: "u", SessionID: "s"}, nil)
	require.NoError(t, err)

	r := &runner{sessionService: svc}
	d := &eventPersistenceDeduper{}
	inv := agent.NewInvocation(agent.WithInvocationSession(sess))
	r.attachSessionAppenderWithDeduper(inv, sess, d)

	makeEvent := func() *event.Event {
		ev := event.NewResponseEvent(inv.InvocationID, "child", &model.Response{
			Object:  model.ObjectTypeToolResponse,
			Choices: []model.Choice{{Message: model.NewToolMessage("call", "work", "data")}},
		})
		ev.ID = "original"
		return ev
	}

	attached, err := appender.Invoke(ctx, inv, makeEvent())
	require.True(t, attached)
	require.NoError(t, err)
	require.True(t, d.isToolResultPersisted("original"))
	require.False(t, d.isPersisted("original"))

	retryCtx, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	attached, err = appender.Invoke(retryCtx, inv, makeEvent())
	require.True(t, attached)
	require.NoError(t, err)
}

type redeliveryToolAgent struct{ *mockAgent }

func (a *redeliveryToolAgent) Run(_ context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	ch := make(chan *event.Event, 2)
	for i := 0; i < 2; i++ {
		e := event.NewResponseEvent(inv.InvocationID, a.name, &model.Response{
			Object:  model.ObjectTypeToolResponse,
			Choices: []model.Choice{{Message: model.NewToolMessage("call-1", "work", "private")}},
		})
		e.ID = "stable-tool-result"
		e.RequiresCompletion = true
		agent.InjectIntoEvent(inv, e)
		ch <- e
	}
	close(ch)
	return ch, nil
}

func TestRunner_RedeliveredToolResultNeverBypassesPluginRedaction(t *testing.T) {
	for _, mode := range []string{"success", "retry"} {
		t.Run(mode, func(t *testing.T) {
			var attempts, client []string
			svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				if c.Event.IsToolResultResponse() {
					attempts = append(attempts, c.Event.Choices[0].Message.Content)
					if mode == "retry" && len(attempts) == 1 {
						return errors.New("transient write failure")
					}
				}
				return next()
			}))
			defer svc.Close()

			plug := &persistReliabilityPlugin{
				name: "mask",
				fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if e.IsToolResultResponse() {
						e.Choices[0].Message.Content = "masked"
					}
					return e, nil
				},
			}
			ag := &redeliveryToolAgent{&mockAgent{name: "source"}}
			r := NewRunner("app-redeliver", ag, WithPlugins(plug), WithSessionService(svc))
			defer r.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			stream, err := r.Run(ctx, "user", "session", model.NewUserMessage("go"))
			require.NoError(t, err)
			for e := range stream {
				if e.IsToolResultResponse() {
					client = append(client, e.Choices[0].Message.Content)
				}
			}
			if mode == "retry" {
				require.Equal(t, []string{"masked", "masked"}, attempts)
			} else {
				require.Equal(t, []string{"masked"}, attempts)
			}
			require.NotContains(t, client, "private")
		})
	}
}

func newSingleToolSubDeadlineAgent(t *testing.T, subTimeout time.Duration) *llmagent.LLMAgent {
	t.Helper()
	msg := model.NewAssistantMessage("")
	msg.ToolCalls = []model.ToolCall{{
		ID:       "call",
		Type:     "function",
		Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte("{}")},
	}}
	mdl := &persistReliabilityModel{
		name: "one-call",
		generate: func(_ context.Context, call int, _ *model.Request) (<-chan *model.Response, error) {
			ch := make(chan *model.Response, 1)
			if call == 1 {
				ch <- &model.Response{ID: "r1", Object: model.ObjectTypeChatCompletion, Done: true, Choices: []model.Choice{{Message: msg}}}
			} else {
				ch <- &model.Response{ID: "r2", Object: model.ObjectTypeChatCompletion, Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("done")}}}
			}
			close(ch)
			return ch, nil
		},
	}
	work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		return "private", nil
	}, function.WithName("work"))
	cb := agent.NewCallbacks()
	if subTimeout > 0 {
		cb.RegisterBeforeAgent(func(ctx context.Context, _ *agent.BeforeAgentArgs) (*agent.BeforeAgentResult, error) {
			sub, cancel := context.WithTimeout(ctx, subTimeout)
			t.Cleanup(cancel)
			return &agent.BeforeAgentResult{Context: sub}, nil
		})
	}
	return llmagent.New("worker", llmagent.WithModel(mdl), llmagent.WithTools([]tool.Tool{work}), llmagent.WithAgentCallbacks(cb))
}

func TestRunner_EarlierSubDeadlineWithAppendErrorDoesNotDoubleAppend(t *testing.T) {
	var writes atomic.Int32
	var firstID atomic.Value
	svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
		if !c.Event.IsToolResultResponse() {
			return next()
		}
		if writes.Add(1) == 1 {
			firstID.Store(c.Event.ID)
			if err := next(); err != nil {
				return err
			}
			return errors.New("write committed, acknowledgement lost")
		}
		return next()
	}))
	defer svc.Close()

	plug := &persistReliabilityPlugin{
		name: "stall-previous",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e.IsToolCallResponse() {
				time.Sleep(250 * time.Millisecond)
			}
			return e, nil
		},
	}
	r := NewRunner("app-subdl-err", newSingleToolSubDeadlineAgent(t, 100*time.Millisecond), WithSessionService(svc), WithPlugins(plug))
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stream, err := r.Run(ctx, "user", "session", model.NewUserMessage("go"))
	require.NoError(t, err)
	var forwarded int
	for e := range stream {
		if e.IsToolResultResponse() {
			forwarded++
		}
	}
	require.Equal(t, 1, forwarded)
	require.EqualValues(t, 1, writes.Load())

	s, err := svc.GetSession(ctx, session.Key{AppName: "app-subdl-err", UserID: "user", SessionID: "session"})
	require.NoError(t, err)
	var committed int
	for _, e := range s.Events {
		if e.IsToolResultResponse() && e.ID == firstID.Load() {
			committed++
		}
	}
	require.Equal(t, 1, committed)
}

func TestRunner_EarlierSubDeadlineForwardsAppendHookMutationsToClient(t *testing.T) {
	var writes atomic.Int32
	svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
		if c.Event.IsToolResultResponse() {
			c.Event.Choices[0].Message.Content = "masked-by-store"
			writes.Add(1)
		}
		return next()
	}))
	defer svc.Close()

	plug := &persistReliabilityPlugin{
		name: "slow-call",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e.IsToolCallResponse() {
				time.Sleep(250 * time.Millisecond)
			}
			return e, nil
		},
	}
	r := NewRunner("app-hook-forward", newSingleToolSubDeadlineAgent(t, 100*time.Millisecond), WithSessionService(svc), WithPlugins(plug))
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stream, err := r.Run(ctx, "user", "session", model.NewUserMessage("go"))
	require.NoError(t, err)
	var got string
	for e := range stream {
		if e.IsToolResultResponse() {
			got = e.Choices[0].Message.Content
		}
	}
	require.EqualValues(t, 1, writes.Load())

	s, err := svc.GetSession(ctx, session.Key{AppName: "app-hook-forward", UserID: "user", SessionID: "session"})
	require.NoError(t, err)
	var stored string
	for _, e := range s.Events {
		if e.IsToolResultResponse() {
			stored = e.Choices[0].Message.Content
		}
	}
	require.Equal(t, "masked-by-store", stored)
	require.Equal(t, stored, got)
}

func TestRunner_SlowOnEventExceedingOneSecondStillPersistsOnce(t *testing.T) {
	var writes, pluginCalls atomic.Int32
	baseSvc := inmemory.NewSessionService()
	defer baseSvc.Close()
	svc := &ctxCheckingSessionService{
		Service: baseSvc,
		onAppend: func(_ context.Context, _ *session.Session, evt *event.Event, next func() error) error {
			err := next()
			if err == nil && evt != nil && evt.IsToolResultResponse() {
				writes.Add(1)
			}
			return err
		},
	}
	plug := &persistReliabilityPlugin{
		name: "slow-on-event",
		fn: func(ctx context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e.IsToolResultResponse() {
				pluginCalls.Add(1)
				<-ctx.Done()
				time.Sleep(1200 * time.Millisecond)
				e.Choices[0].Message.Content = "masked"
			}
			return e, nil
		},
	}
	r := NewRunner("app-slow-plugin", newSingleToolSubDeadlineAgent(t, 0), WithSessionService(svc), WithPlugins(plug))
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	stream, err := r.Run(ctx, "user", "session", model.NewUserMessage("go"))
	require.NoError(t, err)
	for range stream {
	}

	require.EqualValues(t, 1, pluginCalls.Load())
	require.EqualValues(t, 1, writes.Load())

	s, err := baseSvc.GetSession(context.Background(), session.Key{AppName: "app-slow-plugin", UserID: "user", SessionID: "session"})
	require.NoError(t, err)
	var stored string
	for _, e := range s.Events {
		if e.IsToolResultResponse() {
			stored = e.Choices[0].Message.Content
		}
	}
	require.Equal(t, "masked", stored)
}

func TestEventPersistenceUnitEdgeCases(t *testing.T) {
	// Nil loop and nil deduper guards.
	var nilLoop *eventLoopContext
	require.Nil(t, nilLoop.persistenceDeduper())
	var nilDeduper *eventPersistenceDeduper
	require.False(t, nilDeduper.isPersisted("x"))
	var emptyDeduper eventPersistenceDeduper
	require.False(t, emptyDeduper.isPersisted("x"))
	require.False(t, emptyDeduper.isPersisted(""))

	// isPersistableToolResultEvent guards.
	require.False(t, isPersistableToolResultEvent(nil))
	require.False(t, isPersistableToolResultEvent(event.NewResponseEvent("inv", "a", &model.Response{
		IsPartial: true,
		Object:    model.ObjectTypeToolResponse,
		Choices:   []model.Choice{{Delta: model.NewToolMessage("c1", "w", "chunk")}},
	})))
	toolEvt := event.NewResponseEvent("inv", "a", &model.Response{
		Object:  model.ObjectTypeToolResponse,
		Done:    true,
		Choices: []model.Choice{{Message: model.NewToolMessage("c1", "w", "ok")}},
	})
	toolEvt.ParentMetadata = &event.ParentInvocationMetadata{TriggerName: "w"}
	require.True(t, isPersistableToolResultEvent(toolEvt))

	// snapshotFallbackEventMetadata / restoreFallbackRoutingMetadata.
	meta := snapshotFallbackEventMetadata(toolEvt)
	require.NotNil(t, meta.parentMetadata)
	restoreFallbackRoutingMetadata(nil, meta)
	dst := event.New("other", "a")
	restoreFallbackRoutingMetadata(dst, fallbackEventMetadata{
		routeEvent:                &event.Event{RequestID: "req-1", InvocationID: "inv-1", ParentInvocationID: "p-1", Branch: "b-1", FilterKey: "f-1"},
		parentMetadata:            &event.ParentInvocationMetadata{TriggerName: "t"},
		hasToolResultRoundMarker:  true,
		toolResultRoundIncomplete: true,
	})
	require.Equal(t, "req-1", dst.RequestID)
	require.Equal(t, "f-1", dst.FilterKey)
	require.Equal(t, "t", dst.ParentMetadata.TriggerName)
	require.True(t, toolresultround.IsIncomplete(dst))

	// attachSessionAppenderWithDeduper: nil event, duplicate, canceled in-flight.
	svc := inmemory.NewSessionService()
	defer svc.Close()
	r := NewRunner("app-u", llmagent.New("a"), WithSessionService(svc)).(*runner)
	defer r.Close()
	sess, err := svc.CreateSession(context.Background(), session.Key{AppName: "app-u", UserID: "u", SessionID: "s"}, nil)
	require.NoError(t, err)
	inv := agent.NewInvocation(agent.WithInvocationSession(sess))
	var d eventPersistenceDeduper
	r.attachSessionAppenderWithDeduper(inv, sess, &d)

	attached, err := appender.Invoke(context.Background(), inv, nil)
	require.True(t, attached)
	require.NoError(t, err)

	plain := event.NewResponseEvent(inv.InvocationID, "user", &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("hi")}},
	})
	attached, err = appender.Invoke(context.Background(), inv, plain)
	require.True(t, attached)
	require.NoError(t, err)
	attached, err = appender.Invoke(context.Background(), inv, plain)
	require.True(t, attached)
	require.NoError(t, err)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	inFlightRec, ok := d.start(context.Background(), "ev-inflight")
	require.True(t, ok)
	inFlightEvt := plain.Clone()
	inFlightEvt.ID = "ev-inflight"
	attached, err = appender.Invoke(canceledCtx, inv, inFlightEvt)
	require.True(t, attached)
	require.ErrorIs(t, err, context.Canceled)
	d.finish("ev-inflight", inFlightRec, false)

	// notifyEventCompletion for tool results notifies only originalID (never the
	// rewritten evt.ID alias), while non-tool events keep baseline evt.ID semantics.
	chOrig := inv.AddNoticeChannel(context.Background(), agent.GetAppendEventNoticeKey("orig-1"))
	chNew := inv.AddNoticeChannel(context.Background(), agent.GetAppendEventNoticeKey("new-1"))
	rewritten := event.New(inv.InvocationID, "a")
	rewritten.ID = "new-1"
	notifyEventCompletion(context.Background(), inv, "orig-1", false, true, rewritten)
	select {
	case <-chOrig:
		t.Fatal("should not notify when requiresCompletion is false")
	default:
	}
	notifyEventCompletion(context.Background(), inv, "orig-1", true, true, rewritten)
	<-chOrig
	select {
	case <-chNew:
		t.Fatal("rewritten tool-result ID alias must not be notified")
	default:
	}
	// Empty originalID falls back to evt.ID for tool results.
	notifyEventCompletion(context.Background(), inv, "", true, true, rewritten)
	<-chNew

	// Non-tool events notify on evt.ID when RequiresCompletion is true.
	chNonTool := inv.AddNoticeChannel(context.Background(), agent.GetAppendEventNoticeKey("non-tool-1"))
	nonToolEvt := event.New(inv.InvocationID, "a")
	nonToolEvt.ID = "non-tool-1"
	nonToolEvt.RequiresCompletion = true
	notifyEventCompletion(context.Background(), inv, "orig-non-tool", false, false, nonToolEvt)
	<-chNonTool

	// handleEventPersistenceOnce nil guard.
	require.False(t, r.handleEventPersistenceOnce(context.Background(), inv, sess, sess, nil, &d))

	// persistToolResultAfterDeadline nil guards & drainToolResultsAfterDeadline edge cases.
	r.persistToolResultAfterDeadline(context.Background(), nil, sess, "k", toolEvt, meta)
	r.drainToolResultsAfterDeadline(context.Background(), nil)

	dlCtx, dlCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer dlCancel()

	// Draining buffered channel events skips non-tool events, persists tool
	// results with plugin transformations, and safeDrain recovers panics.
	redactPlug := &persistReliabilityPlugin{
		name: "redact-drained",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e != nil && e.IsToolResultResponse() {
				e.Choices[0].Message.Content = "drained-masked"
			}
			return e, nil
		},
	}
	rDrain := NewRunner("app-drain", llmagent.New("a"), WithSessionService(svc), WithPlugins(redactPlug)).(*runner)
	defer rDrain.Close()
	invDrain := agent.NewInvocation(agent.WithInvocationSession(sess), agent.WithInvocationPlugins(rDrain.pluginManager))
	drainDeduper := &eventPersistenceDeduper{}

	chBuf := make(chan *event.Event, 2)
	chBuf <- plain
	keepEvt := toolEvt.Clone()
	keepEvt.ID = "keep-me"
	chBuf <- keepEvt
	close(chBuf)

	drainLoop := &eventLoopContext{
		sess:                  sess,
		invocation:            invDrain,
		agentEventCh:          chBuf,
		sharedPersistedEvents: drainDeduper,
	}
	rDrain.safeDrainToolResultsAfterDeadline(dlCtx, drainLoop)
	require.True(t, drainLoop.persistenceDeduper().isToolResultPersisted("keep-me"))
	require.False(t, drainLoop.persistenceDeduper().isPersisted("keep-me"))
	require.False(t, drainLoop.persistenceDeduper().isPersisted(plain.ID))

	// Exercise handlePrePluginToolResultState already-expired direct path.
	preExpiredEvt := toolEvt.Clone()
	preExpiredEvt.ID = "pre-expired-evt"
	handled, preErr := rDrain.handlePrePluginToolResultState(
		dlCtx,
		drainLoop,
		preExpiredEvt,
		preExpiredEvt.ID,
		true,
		true,
	)
	require.True(t, handled)
	require.ErrorIs(t, preErr, context.DeadlineExceeded)
	require.True(t, drainLoop.persistenceDeduper().isToolResultPersisted("pre-expired-evt"))

	// Exercise persistLoopEvent pre-persistence deadline guard and explicit cancel
	// (non-deadline) wait interruption.
	prePersistEvt := toolEvt.Clone()
	prePersistEvt.ID = "pre-persist-dl"
	_, doneDL, errDL := rDrain.persistLoopEvent(
		dlCtx,
		drainLoop,
		sess,
		prePersistEvt.ID,
		true,
		true,
		prePersistEvt,
		snapshotFallbackEventMetadata(prePersistEvt),
	)
	require.True(t, doneDL)
	require.ErrorIs(t, errDL, context.DeadlineExceeded)
	require.True(t, drainLoop.persistenceDeduper().isToolResultPersisted("pre-persist-dl"))

	inFlightToolRec, status := drainLoop.persistenceDeduper().startInNamespace(
		context.Background(),
		true,
		"inflight-cancel-tool",
	)
	require.Equal(t, persistenceStartAcquired, status)
	cancelWaitEvt := toolEvt.Clone()
	cancelWaitEvt.ID = "inflight-cancel-tool"
	persistedCancel, doneCancel, errCancel := rDrain.persistLoopEvent(
		canceledCtx,
		drainLoop,
		sess,
		cancelWaitEvt.ID,
		true,
		true,
		cancelWaitEvt,
		snapshotFallbackEventMetadata(cancelWaitEvt),
	)
	require.False(t, persistedCancel)
	require.False(t, doneCancel)
	require.NoError(t, errCancel)
	drainLoop.persistenceDeduper().finishInNamespace(true, "inflight-cancel-tool", inFlightToolRec, false)

	// Exercise open-channel default exit and panic recovery inside safeDrain.
	openCh := make(chan *event.Event, 1)
	rDrain.safeDrainToolResultsAfterDeadline(dlCtx, &eventLoopContext{
		sess:                  sess,
		invocation:            invDrain,
		agentEventCh:          openCh,
		sharedPersistedEvents: &eventPersistenceDeduper{},
	})

	panicSvc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
		if c.Event != nil && c.Event.IsToolResultResponse() {
			panic("storage hook panic during drain")
		}
		return next()
	}))
	defer panicSvc.Close()
	panicSess, err := panicSvc.CreateSession(context.Background(), session.Key{AppName: "app-panic", UserID: "u", SessionID: "s"}, nil)
	require.NoError(t, err)
	rPanic := NewRunner("app-panic", llmagent.New("a"), WithSessionService(panicSvc)).(*runner)
	defer rPanic.Close()
	panicCh := make(chan *event.Event, 1)
	panicEvt := toolEvt.Clone()
	panicEvt.ID = "panic-evt"
	panicCh <- panicEvt
	close(panicCh)
	require.NotPanics(t, func() {
		rPanic.safeDrainToolResultsAfterDeadline(dlCtx, &eventLoopContext{
			sess:                  panicSess,
			invocation:            agent.NewInvocation(agent.WithInvocationSession(panicSess)),
			agentEventCh:          panicCh,
			sharedPersistedEvents: &eventPersistenceDeduper{},
		})
	})
}

// TestRunner_RetainedAppenderPanicDoesNotMarkPersisted verifies that when
// AppendEvent panics before committing inside attachSessionAppenderWithDeduper,
// the deduper record is released (not marked persisted) so a subsequent retry
// succeeds.
func TestRunner_RetainedAppenderPanicDoesNotMarkPersisted(t *testing.T) {
	for _, mode := range []string{"error", "panic"} {
		t.Run(mode, func(t *testing.T) {
			attempts, stored := 0, 0
			svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				if !c.Event.IsToolResultResponse() {
					return next()
				}
				attempts++
				if attempts == 1 {
					if mode == "panic" {
						panic("failure before commit")
					}
					return errors.New("failure before commit")
				}
				err := next()
				if err == nil {
					stored++
				}
				return err
			}))
			defer svc.Close()

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			sess, err := svc.CreateSession(ctx, session.Key{AppName: "app-r7-panic", UserID: "u", SessionID: "s"}, nil)
			require.NoError(t, err)
			userEvt := event.NewResponseEvent("inv-user", "user", &model.Response{
				Done:    true,
				Choices: []model.Choice{{Message: model.NewUserMessage("go")}},
			})
			require.NoError(t, svc.AppendEvent(ctx, sess, userEvt))

			inv := agent.NewInvocation(agent.WithInvocationSession(sess))
			d := &eventPersistenceDeduper{}
			r := &runner{sessionService: svc}
			r.attachSessionAppenderWithDeduper(inv, sess, d)
			retained := appender.Retain(ctx, inv)
			appender.Clear(inv)

			appendOnce := func() error {
				e := event.NewResponseEvent(inv.InvocationID, "worker", &model.Response{
					Object:  model.ObjectTypeToolResponse,
					Done:    true,
					Choices: []model.Choice{{Message: model.NewToolMessage("call", "work", "result")}},
				})
				e.ID = "same"
				attached, err := appender.Invoke(retained, inv, e)
				require.True(t, attached)
				return err
			}

			if mode == "panic" {
				require.Panics(t, func() { _ = appendOnce() })
			} else {
				require.Error(t, appendOnce())
			}
			require.False(t, d.isToolResultPersisted("same"), "failed/panicked attempt must not mark persisted")
			require.NoError(t, appendOnce())
			require.True(t, d.isToolResultPersisted("same"))
			require.Equal(t, 1, stored)
			require.Equal(t, 2, attempts)
		})
	}
}

type pauseOnDoneCtx struct {
	context.Context
	once   sync.Once
	arrive func()
}

func (c *pauseOnDoneCtx) Done() <-chan struct{} {
	done := c.Context.Done()
	c.once.Do(c.arrive)
	return done
}

// TestRunner_DeduperWaitAndContextReadyTogether verifies that when an in-flight
// deduper record finishes with failure at the exact moment ctx.Done() closes
// (so select can choose <-done instead of <-ctx.Done()), startInNamespace
// re-checks ctx.Err() before acquiring tool-result ownership:
//   - "deadline": delegates to bounded WithoutCancel fallback and persists 32/32;
//   - "cancel": never calls AppendEvent after explicit cancellation (0/32).
func TestRunner_DeduperWaitAndContextReadyTogether(t *testing.T) {
	for _, mode := range []string{"deadline", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			var late, live, commits, waits int
			const runs = 32
			for i := 0; i < runs; i++ {
				sess, inv, e := newPersistenceDedupTestInput()
				e.Response = &model.Response{
					Object:  model.ObjectTypeToolResponse,
					Done:    true,
					Choices: []model.Choice{{Message: model.NewToolMessage("call", "work", "answer")}},
				}
				loop := &eventLoopContext{invocation: inv, sess: sess}
				d := loop.persistenceDeduper()
				first, status := d.startInNamespace(context.Background(), true, e.ID)
				require.Equal(t, persistenceStartAcquired, status)

				svc := &ctxCheckingSessionService{
					Service: &mockSessionService{},
					onAppend: func(c context.Context, _ *session.Session, _ *event.Event, next func() error) error {
						if c.Err() != nil {
							late++
						} else {
							live++
						}
						return next()
					},
				}
				r := &runner{sessionService: svc}
				parent, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
				ctx := &pauseOnDoneCtx{Context: parent}
				ctx.arrive = func() {
					waits++
					if mode == "cancel" {
						cancel()
					} else {
						<-parent.Done()
					}
					d.finishInNamespace(true, e.ID, first, false)
				}
				r.persistLoopEvent(ctx, loop, sess, e.ID, true, true, e, snapshotFallbackEventMetadata(e))
				if d.isToolResultPersisted(e.ID) {
					commits++
				}
				cancel()
			}
			require.Equal(t, runs, waits)
			if mode == "deadline" {
				require.Equal(t, runs, commits)
				require.Equal(t, runs, live)
			} else {
				require.Zero(t, commits)
				require.Zero(t, live)
			}
			require.Zero(t, late)
		})
	}
}

// TestRunner_DirectAppenderDeadlineFallbackAndBoundaries verifies that
// attachSessionAppenderWithDeduper uses a single bounded WithoutCancel context
// when a direct tool-result caller (such as AgentTool) encounters
// DeadlineExceeded before acquiring deduper ownership, while preserving:
//   - no write on explicit context.Canceled,
//   - no duplicate write when already persisted or when an in-flight write succeeds,
//   - takeover persistence when an in-flight write fails,
//   - no second budget allocation for Flow fallback calls carrying WithDedupeKey.
func TestRunner_DirectAppenderDeadlineFallbackAndBoundaries(t *testing.T) {
	newToolEvent := func(invID, id string) *event.Event {
		e := event.NewResponseEvent(invID, "child", &model.Response{
			Object:  model.ObjectTypeToolResponse,
			Done:    true,
			Choices: []model.Choice{{Message: model.NewToolMessage("call-1", "work", "answer")}},
		})
		e.ID = id
		return e
	}

	expiredDeadlineCtx := func() (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		return ctx, cancel
	}

	t.Run("deadline_first_write_uses_live_context", func(t *testing.T) {
		var appends, expired int
		svc := &ctxCheckingSessionService{
			Service: &mockSessionService{},
			onAppend: func(c context.Context, _ *session.Session, _ *event.Event, next func() error) error {
				appends++
				if c.Err() != nil {
					expired++
				}
				return next()
			},
		}
		r := &runner{sessionService: svc}
		sess := session.NewSession("app", "u", "s")
		inv := agent.NewInvocation(agent.WithInvocationSession(sess))
		d := &eventPersistenceDeduper{}
		r.attachSessionAppenderWithDeduper(inv, sess, d)

		ctx, cancel := expiredDeadlineCtx()
		defer cancel()
		evt := newToolEvent(inv.InvocationID, "tool-deadline-1")
		attached, err := appender.Invoke(ctx, inv, evt)
		require.True(t, attached)
		require.NoError(t, err)
		require.Equal(t, 1, appends)
		require.Zero(t, expired)
		require.True(t, d.isToolResultPersisted("tool-deadline-1"))
	})

	t.Run("explicit_cancel_skips_write", func(t *testing.T) {
		var appends int
		svc := &ctxCheckingSessionService{
			Service: &mockSessionService{},
			onAppend: func(_ context.Context, _ *session.Session, _ *event.Event, next func() error) error {
				appends++
				return next()
			},
		}
		r := &runner{sessionService: svc}
		sess := session.NewSession("app", "u", "s")
		inv := agent.NewInvocation(agent.WithInvocationSession(sess))
		d := &eventPersistenceDeduper{}
		r.attachSessionAppenderWithDeduper(inv, sess, d)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		evt := newToolEvent(inv.InvocationID, "tool-cancel-1")
		attached, err := appender.Invoke(ctx, inv, evt)
		require.True(t, attached)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, appends)
		require.False(t, d.isToolResultPersisted("tool-cancel-1"))
	})

	t.Run("already_persisted_skips_duplicate", func(t *testing.T) {
		var appends int
		svc := &ctxCheckingSessionService{
			Service: &mockSessionService{},
			onAppend: func(_ context.Context, _ *session.Session, _ *event.Event, next func() error) error {
				appends++
				return next()
			},
		}
		r := &runner{sessionService: svc}
		sess := session.NewSession("app", "u", "s")
		inv := agent.NewInvocation(agent.WithInvocationSession(sess))
		d := &eventPersistenceDeduper{}
		r.attachSessionAppenderWithDeduper(inv, sess, d)

		rec, status := d.startInNamespace(context.Background(), true, "tool-dup-1")
		require.Equal(t, persistenceStartAcquired, status)
		d.finishInNamespace(true, "tool-dup-1", rec, true)

		ctx, cancel := expiredDeadlineCtx()
		defer cancel()
		evt := newToolEvent(inv.InvocationID, "tool-dup-1")
		attached, err := appender.Invoke(ctx, inv, evt)
		require.True(t, attached)
		require.NoError(t, err)
		require.Zero(t, appends)
	})

	t.Run("in_flight_succeeds_no_duplicate", func(t *testing.T) {
		var appends int
		svc := &ctxCheckingSessionService{
			Service: &mockSessionService{},
			onAppend: func(_ context.Context, _ *session.Session, _ *event.Event, next func() error) error {
				appends++
				return next()
			},
		}
		r := &runner{sessionService: svc}
		sess := session.NewSession("app", "u", "s")
		inv := agent.NewInvocation(agent.WithInvocationSession(sess))
		d := &eventPersistenceDeduper{}
		r.attachSessionAppenderWithDeduper(inv, sess, d)

		rec, status := d.startInNamespace(context.Background(), true, "tool-inflight-ok")
		require.Equal(t, persistenceStartAcquired, status)
		go func() {
			time.Sleep(20 * time.Millisecond)
			d.finishInNamespace(true, "tool-inflight-ok", rec, true)
		}()

		ctx, cancel := expiredDeadlineCtx()
		defer cancel()
		evt := newToolEvent(inv.InvocationID, "tool-inflight-ok")
		attached, err := appender.Invoke(ctx, inv, evt)
		require.True(t, attached)
		require.NoError(t, err)
		require.Zero(t, appends)
	})

	t.Run("in_flight_fails_takes_over_with_live_context", func(t *testing.T) {
		var appends, expired int
		svc := &ctxCheckingSessionService{
			Service: &mockSessionService{},
			onAppend: func(c context.Context, _ *session.Session, _ *event.Event, next func() error) error {
				appends++
				if c.Err() != nil {
					expired++
				}
				return next()
			},
		}
		r := &runner{sessionService: svc}
		sess := session.NewSession("app", "u", "s")
		inv := agent.NewInvocation(agent.WithInvocationSession(sess))
		d := &eventPersistenceDeduper{}
		r.attachSessionAppenderWithDeduper(inv, sess, d)

		rec, status := d.startInNamespace(context.Background(), true, "tool-inflight-fail")
		require.Equal(t, persistenceStartAcquired, status)
		go func() {
			time.Sleep(20 * time.Millisecond)
			d.finishInNamespace(true, "tool-inflight-fail", rec, false)
		}()

		ctx, cancel := expiredDeadlineCtx()
		defer cancel()
		evt := newToolEvent(inv.InvocationID, "tool-inflight-fail")
		attached, err := appender.Invoke(ctx, inv, evt)
		require.True(t, attached)
		require.NoError(t, err)
		require.Equal(t, 1, appends)
		require.Zero(t, expired)
		require.True(t, d.isToolResultPersisted("tool-inflight-fail"))
	})

	t.Run("flow_fallback_with_dedupe_key_does_not_reallocate_budget", func(t *testing.T) {
		var appends int
		svc := &ctxCheckingSessionService{
			Service: &mockSessionService{},
			onAppend: func(_ context.Context, _ *session.Session, _ *event.Event, next func() error) error {
				appends++
				return next()
			},
		}
		r := &runner{sessionService: svc}
		sess := session.NewSession("app", "u", "s")
		inv := agent.NewInvocation(agent.WithInvocationSession(sess))
		d := &eventPersistenceDeduper{}
		r.attachSessionAppenderWithDeduper(inv, sess, d)

		ctx, cancel := expiredDeadlineCtx()
		defer cancel()
		ctx = appender.WithDedupeKey(ctx, inv, "tool-flow-budget")
		evt := newToolEvent(inv.InvocationID, "tool-flow-budget")
		attached, err := appender.Invoke(ctx, inv, evt)
		require.True(t, attached)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Zero(t, appends)
		require.False(t, d.isToolResultPersisted("tool-flow-budget"))
	})

	t.Run("nil_deduper_passes_through", func(t *testing.T) {
		var appends int
		svc := &ctxCheckingSessionService{
			Service: &mockSessionService{},
			onAppend: func(_ context.Context, _ *session.Session, _ *event.Event, next func() error) error {
				appends++
				return next()
			},
		}
		r := &runner{sessionService: svc}
		sess := session.NewSession("app", "u", "s")
		inv := agent.NewInvocation(agent.WithInvocationSession(sess))
		r.attachSessionAppenderWithDeduper(inv, sess, nil)

		evt := newToolEvent(inv.InvocationID, "tool-nil-deduper")
		attached, err := appender.Invoke(context.Background(), inv, evt)
		require.True(t, attached)
		require.NoError(t, err)
		require.Equal(t, 1, appends)
	})
}

type directAppenderWorkflowRuntime struct{}

func (directAppenderWorkflowRuntime) ExecuteWorkflow(
	ctx context.Context,
	_ dynamicworkflow.Request,
	h dynamicworkflow.CallHandler,
) (dynamicworkflow.Result, error) {
	v, err := h.HandleWorkflowCall(ctx, dynamicworkflow.Call{
		ID:   "child-1",
		Kind: dynamicworkflow.CallKindAgent,
		Args: json.RawMessage(`{"input":"test"}`),
	})
	return dynamicworkflow.Result{Value: v}, err
}

type directAppenderStreamModel int

func (directAppenderStreamModel) Info() model.Info { return model.Info{Name: "r13-stream"} }

func (m directAppenderStreamModel) GenerateContent(
	context.Context,
	*model.Request,
) (<-chan *model.Response, error) {
	c := make(chan *model.Response, int(m)+1)
	for i := 0; i < int(m); i++ {
		c <- &model.Response{
			ID:        "response",
			Object:    model.ObjectTypeChatCompletionChunk,
			IsPartial: true,
			Choices:   []model.Choice{{Delta: model.NewAssistantMessage("abc")}},
		}
	}
	c <- &model.Response{
		ID:      "response",
		Object:  model.ObjectTypeChatCompletion,
		Done:    true,
		Choices: []model.Choice{{Message: model.NewAssistantMessage("done")}},
	}
	close(c)
	return c, nil
}

// TestRunner_DirectAppenderDynamicWorkflowPartialsDoNotLeakDeduper verifies
// that streaming partial chunks forwarded through attachSessionAppenderWithDeduper
// (such as dynamicworkflow.Call) retain zero deduper entries while preserving
// AppendEvent/hook invocation semantics and still deduplicating partial events
// carrying non-empty StateDelta.
func TestRunner_DirectAppenderDynamicWorkflowPartialsDoNotLeakDeduper(t *testing.T) {
	t.Run("dynamicworkflow_partials_not_tracked_in_deduper", func(t *testing.T) {
		const count = 10000
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var partialIDs []string
		svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
			if e := c.Event; e.Response != nil && e.IsPartial && len(e.StateDelta) == 0 {
				partialIDs = append(partialIDs, e.ID)
			}
			return next()
		}))
		defer svc.Close()

		key := session.Key{AppName: "app-r13-dw", UserID: "u", SessionID: "s"}
		sess, err := svc.CreateSession(ctx, key, nil)
		require.NoError(t, err)

		root := llmagent.New("root", llmagent.WithModel(directAppenderStreamModel(0)))
		child := llmagent.New("child", llmagent.WithModel(directAppenderStreamModel(count)))
		workflow, err := dynamicworkflow.NewTool(directAppenderWorkflowRuntime{}, []agent.Agent{child})
		require.NoError(t, err)

		inv := agent.NewInvocation(agent.WithInvocationAgent(root), agent.WithInvocationSession(sess))
		inv.SessionService = svc
		d := &eventPersistenceDeduper{}
		r := &runner{sessionService: svc}
		r.attachSessionAppenderWithDeduper(inv, sess, d)

		_, err = workflow.Call(agent.NewInvocationContext(ctx, inv), []byte(`{"code":"return None"}`))
		require.NoError(t, err)

		stored, err := svc.GetSession(ctx, key)
		require.NoError(t, err)
		require.Len(t, stored.GetEvents(), 2)
		require.Len(t, partialIDs, count)
		for _, id := range partialIDs {
			require.False(t, d.isPersisted(id))
			require.False(t, d.isToolResultPersisted(id))
		}
		require.Equal(t, 2, len(d.records)+len(d.toolResultRecords))
	})

	t.Run("partial_with_state_delta_still_deduplicated", func(t *testing.T) {
		var appends int
		svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
			appends++
			return next()
		}))
		defer svc.Close()

		key := session.Key{AppName: "app-r13-delta", UserID: "u", SessionID: "s"}
		sess, err := svc.CreateSession(context.Background(), key, nil)
		require.NoError(t, err)
		inv := agent.NewInvocation(agent.WithInvocationSession(sess))
		d := &eventPersistenceDeduper{}
		r := &runner{sessionService: svc}
		r.attachSessionAppenderWithDeduper(inv, sess, d)

		deltaEvt := event.NewResponseEvent(inv.InvocationID, "child", &model.Response{
			Object:    model.ObjectTypeChatCompletionChunk,
			IsPartial: true,
			Choices:   []model.Choice{{Delta: model.NewAssistantMessage("chunk")}},
		})
		deltaEvt.ID = "partial-delta-1"
		deltaEvt.StateDelta = map[string][]byte{"k": []byte("v")}

		attached, err := appender.Invoke(context.Background(), inv, deltaEvt)
		require.True(t, attached)
		require.NoError(t, err)
		attached, err = appender.Invoke(context.Background(), inv, deltaEvt)
		require.True(t, attached)
		require.NoError(t, err)
		require.Equal(t, 1, appends)
		require.True(t, d.isPersisted("partial-delta-1"))
	})

	t.Run("isPersistableToolResultEvent_branches", func(t *testing.T) {
		require.False(t, isPersistableToolResultEvent(nil))
		require.False(t, isPersistableToolResultEvent(&event.Event{}))
		require.False(t, isPersistableToolResultEvent(&event.Event{
			Response: &model.Response{
				Object:    model.ObjectTypeToolResponse,
				IsPartial: true,
				Choices:   []model.Choice{{Message: model.Message{Role: model.RoleTool, Content: "chunk"}}},
			},
		}))
		require.False(t, isPersistableToolResultEvent(&event.Event{
			Response: &model.Response{
				Object:  model.ObjectTypeChatCompletion,
				Choices: []model.Choice{{Message: model.NewAssistantMessage("hi")}},
			},
		}))
		require.False(t, isPersistableToolResultEvent(&event.Event{
			Response: &model.Response{
				Object:  model.ObjectTypeToolResponse,
				Choices: []model.Choice{{Message: model.NewAssistantMessage("not-tool-role")}},
			},
		}))
		require.True(t, isPersistableToolResultEvent(&event.Event{
			Response: &model.Response{
				Object:  model.ObjectTypeToolResponse,
				Choices: []model.Choice{{Message: model.Message{Role: model.RoleTool, Content: "answer"}}},
			},
		}))
		require.True(t, isPersistableToolResultEvent(&event.Event{
			Response: &model.Response{
				Choices: []model.Choice{{Message: model.NewToolMessage("call-1", "work", "answer")}},
			},
		}))
	})
}
