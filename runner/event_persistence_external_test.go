//
// Tencent is pleased to support the open source community by making trpc-agent-go
// available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package runner_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow/processor"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	agenttool "trpc.group/trpc-go/trpc-agent-go/tool/agent"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type extPersistModel struct {
	name     string
	calls    atomic.Int32
	generate func(ctx context.Context, call int, req *model.Request) (<-chan *model.Response, error)
}

func (m *extPersistModel) Info() model.Info { return model.Info{Name: m.name} }

func (m *extPersistModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	return m.generate(ctx, int(m.calls.Add(1)), req)
}

type extPersistPlugin struct {
	name string
	fn   func(context.Context, *agent.Invocation, *event.Event) (*event.Event, error)
}

func (p *extPersistPlugin) Name() string { return p.name }

func (p *extPersistPlugin) Register(r *plugin.Registry) {
	r.OnEvent(p.fn)
}

type extCtxSessionService struct {
	session.Service
	onAppend func(ctx context.Context, sess *session.Session, evt *event.Event, next func() error) error
}

func (s *extCtxSessionService) AppendEvent(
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

func extToolHistory(t *testing.T, svc session.Service, app, user, sessionID, toolID string) []event.Event {
	t.Helper()
	sess, err := svc.GetSession(context.Background(), session.Key{AppName: app, UserID: user, SessionID: sessionID})
	require.NoError(t, err)
	var out []event.Event
	for _, e := range sess.Events {
		if e.IsToolResultResponse() && len(e.Choices) > 0 && e.Choices[0].Message.ToolID == toolID {
			out = append(out, e)
		}
	}
	return out
}

func extSingleToolAgent(t *testing.T, subTimeout time.Duration, delayAfterCancel time.Duration) *llmagent.LLMAgent {
	t.Helper()
	msg := model.NewAssistantMessage("")
	msg.ToolCalls = []model.ToolCall{{
		ID:       "call",
		Type:     "function",
		Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte("{}")},
	}}
	responses := []*model.Response{
		{ID: "r1", Object: model.ObjectTypeChatCompletion, Done: true, Choices: []model.Choice{{Message: msg}}},
		{ID: "r2", Object: model.ObjectTypeChatCompletion, Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("done")}}},
	}
	mdl := &extPersistModel{
		name: "one-call",
		generate: func(_ context.Context, call int, _ *model.Request) (<-chan *model.Response, error) {
			ch := make(chan *model.Response, 1)
			if call <= len(responses) {
				ch <- responses[call-1]
			}
			close(ch)
			return ch, nil
		},
	}
	work := function.NewFunctionTool(func(ctx context.Context, _ struct{}) (string, error) {
		if delayAfterCancel > 0 {
			<-ctx.Done()
			time.Sleep(delayAfterCancel)
		}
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

// TestRunner_EarlierAgentDeadlineForwardsRedactedSnapshotToClient verifies that
// when an agent sub-deadline expires after the tool result already entered
// agentEventCh, the still-live outer Runner owns the event and runs OnEvent and
// AppendEvent once, forwarding the redacted event and rewritten ID to clients.
func TestRunner_EarlierAgentDeadlineForwardsRedactedSnapshotToClient(t *testing.T) {
	var (
		pluginCalls atomic.Int32
		appendCalls atomic.Int32
		mu          sync.Mutex
		savedBody   string
	)
	baseSvc := inmemory.NewSessionService()
	defer baseSvc.Close()
	svc := &extCtxSessionService{
		Service: baseSvc,
		onAppend: func(_ context.Context, _ *session.Session, evt *event.Event, next func() error) error {
			err := next()
			if err == nil && evt != nil && evt.IsToolResultResponse() {
				appendCalls.Add(1)
				mu.Lock()
				savedBody = evt.Choices[0].Message.Content
				mu.Unlock()
			}
			return err
		},
	}
	plug := &extPersistPlugin{
		name: "redact-and-rewrite-id",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e != nil && e.IsToolCallResponse() {
				time.Sleep(220 * time.Millisecond)
			}
			if e != nil && e.IsToolResultResponse() {
				pluginCalls.Add(1)
				e.Choices[0].Message.Content = "[redacted]"
				e.ID = "public-id"
			}
			return e, nil
		},
	}

	ag := extSingleToolAgent(t, 100*time.Millisecond, 0)
	r := runner.NewRunner("app-earlier-dl", ag, runner.WithSessionService(svc), runner.WithPlugins(plug))
	defer r.Close()

	runCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ch, err := r.Run(runCtx, "u1", "s1", model.NewUserMessage("go"))
	require.NoError(t, err)

	var clientBody, clientID string
	for ev := range ch {
		if ev.IsToolResultResponse() {
			clientBody = ev.Choices[0].Message.Content
			clientID = ev.ID
		}
	}
	require.Equal(t, "[redacted]", clientBody)
	require.Equal(t, "public-id", clientID)
	require.EqualValues(t, 1, pluginCalls.Load())
	require.EqualValues(t, 1, appendCalls.Load())
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, "[redacted]", savedBody)
}

// TestRunner_OnEventReplacementEventPersistsAtDeadline verifies that when an
// OnEvent plugin returns a fresh replacement event (RequiresCompletion=false)
// as the Run deadline expires, Runner still persists it once with a bounded
// WithoutCancel context and restores original routing metadata.
func TestRunner_OnEventReplacementEventPersistsAtDeadline(t *testing.T) {
	runCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()

	var (
		pluginCalls atomic.Int32
		appendCalls atomic.Int32
		mu          sync.Mutex
		savedEvent  *event.Event
		origFilter  string
	)
	baseSvc := inmemory.NewSessionService()
	defer baseSvc.Close()
	svc := &extCtxSessionService{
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
	plug := &extPersistPlugin{
		name: "slow-replacement",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e != nil && e.IsToolResultResponse() {
				pluginCalls.Add(1)
				mu.Lock()
				origFilter = e.FilterKey
				mu.Unlock()
				<-runCtx.Done()
				replaced := event.NewResponseEvent(e.InvocationID, e.Author, e.Response.Clone())
				replaced.ID = "public-rewritten-id"
				replaced.FilterKey = "other-branch"
				replaced.Choices[0].Message.Content = "masked-replacement"
				return replaced, nil
			}
			return e, nil
		},
	}

	r := runner.NewRunner("app-replacement-dl", extSingleToolAgent(t, 0, 0), runner.WithSessionService(svc), runner.WithPlugins(plug))
	defer r.Close()

	ch, err := r.Run(runCtx, "u1", "s1", model.NewUserMessage("go"))
	require.NoError(t, err)
	for range ch {
	}

	require.EqualValues(t, 1, pluginCalls.Load())
	require.EqualValues(t, 1, appendCalls.Load())
	mu.Lock()
	defer mu.Unlock()
	require.NotNil(t, savedEvent)
	require.Equal(t, "public-rewritten-id", savedEvent.ID)
	require.Equal(t, "masked-replacement", savedEvent.Choices[0].Message.Content)
	require.NotEmpty(t, origFilter)
	require.Equal(t, origFilter, savedEvent.FilterKey)
}

// TestRunner_DeadlineRoutingMetadataConsistentAcrossFlowAndRunner verifies that
// Flow's EmitEvent-failed deadline fallback and Runner's in-flight/drained
// deadline persistence both restore the original FilterKey when OnEvent returns
// a replacement event.
func TestRunner_DeadlineRoutingMetadataConsistentAcrossFlowAndRunner(t *testing.T) {
	for _, owner := range []string{"flow", "runner"} {
		t.Run(owner, func(t *testing.T) {
			var (
				mu       sync.Mutex
				original string
			)
			svc := inmemory.NewSessionService()
			defer svc.Close()
			plug := &extPersistPlugin{
				name: "replace-routing",
				fn: func(ctx context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if e.IsToolResultResponse() {
						mu.Lock()
						original = e.FilterKey
						mu.Unlock()
						if owner == "runner" {
							<-ctx.Done()
						}
						replacement := event.NewResponseEvent(e.InvocationID, e.Author, e.Response.Clone())
						replacement.FilterKey = "other-branch"
						return replacement, nil
					}
					return e, nil
				},
			}

			var delay time.Duration
			if owner == "flow" {
				// Tool finishes after Run deadline so EmitEvent fails and Flow persists.
				delay = 30 * time.Millisecond
			}
			r := runner.NewRunner("app-routing", extSingleToolAgent(t, 0, delay), runner.WithSessionService(svc), runner.WithPlugins(plug))
			defer r.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
			defer cancel()
			ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
			require.NoError(t, err)
			for range ch {
			}

			require.Eventually(t, func() bool {
				return len(extToolHistory(t, svc, "app-routing", "u", "s", "call")) == 1
			}, 2*time.Second, 10*time.Millisecond)
			events := extToolHistory(t, svc, "app-routing", "u", "s", "call")
			require.Len(t, events, 1)
			mu.Lock()
			defer mu.Unlock()
			require.NotEmpty(t, original)
			require.Equal(t, original, events[0].FilterKey)
		})
	}
}

func extAgentToolRoot(delayChild bool) *llmagent.LLMAgent {
	makeModel := func(name string) model.Model {
		return &extPersistModel{
			name: name,
			generate: func(_ context.Context, call int, _ *model.Request) (<-chan *model.Response, error) {
				ch := make(chan *model.Response, 1)
				msg := model.NewAssistantMessage("done")
				if call == 1 {
					msg = model.NewAssistantMessage("")
					msg.ToolCalls = []model.ToolCall{{
						ID:   name + "-id",
						Type: "function",
						Function: model.FunctionDefinitionParam{
							Name:      "work-" + name,
							Arguments: []byte("{}"),
						},
					}}
				}
				ch <- &model.Response{
					ID:      fmt.Sprintf("%s-r%d", name, call),
					Object:  model.ObjectTypeChatCompletion,
					Done:    true,
					Choices: []model.Choice{{Message: msg}},
				}
				close(ch)
				return ch, nil
			},
		}
	}
	worker := function.NewFunctionTool(func(ctx context.Context, _ struct{}) (string, error) {
		if delayChild {
			<-ctx.Done()
			time.Sleep(20 * time.Millisecond)
		}
		return "answer", nil
	}, function.WithName("work-child"))
	child := llmagent.New("child", llmagent.WithModel(makeModel("child")), llmagent.WithTools([]tool.Tool{worker}))
	at := agenttool.NewTool(child)
	delegate := function.NewFunctionTool(func(ctx context.Context, _ struct{}) (string, error) {
		subctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		defer cancel()
		_, err := at.Call(subctx, []byte("{}"))
		return "delegated", err
	}, function.WithName("work-root"))
	return llmagent.New("root", llmagent.WithModel(makeModel("root")), llmagent.WithTools([]tool.Tool{delegate}))
}

// TestRunner_AgentToolSubInvocationDoesNotDoubleAppendAtDeadline verifies that
// AgentTool child tool results emitted before subctx deadline are owned solely
// by AgentTool and never double-appended by a post-notice fallback.
func TestRunner_AgentToolSubInvocationDoesNotDoubleAppendAtDeadline(t *testing.T) {
	var calls atomic.Int32
	svc0 := inmemory.NewSessionService()
	defer svc0.Close()
	svc := &extCtxSessionService{
		Service: svc0,
		onAppend: func(ctx context.Context, _ *session.Session, e *event.Event, next func() error) error {
			if e == nil || !e.IsToolResultResponse() || len(e.Choices) == 0 || e.Choices[0].Message.ToolID != "child-id" {
				return next()
			}
			if calls.Add(1) == 1 {
				if err := next(); err != nil {
					return err
				}
				<-ctx.Done()
				time.Sleep(40 * time.Millisecond)
				return nil
			}
			return next()
		},
	}

	r := runner.NewRunner("app-agenttool-dedup", extAgentToolRoot(false), runner.WithSessionService(svc))
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("go"))
	require.NoError(t, err)
	for range ch {
	}
	require.EqualValues(t, 1, calls.Load())
}

// TestRunner_AgentToolFallbackPreservesChildInvocationForPlugins verifies that
// when an AgentTool child tool finishes after its sub-deadline, Flow runs
// applyEventPluginsAfterDeadline locally with the child Invocation so
// child-scoped redaction applies before persisting via the retained appender.
func TestRunner_AgentToolFallbackPreservesChildInvocationForPlugins(t *testing.T) {
	var (
		mu     sync.Mutex
		author string
		caller string
	)
	svc := inmemory.NewSessionService()
	defer svc.Close()
	plug := &extPersistPlugin{
		name: "child-only-redact",
		fn: func(_ context.Context, inv *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e != nil && e.IsToolResultResponse() && len(e.Choices) > 0 && e.Choices[0].Message.ToolID == "child-id" {
				mu.Lock()
				author = e.Author
				caller = inv.AgentName
				mu.Unlock()
				if inv.AgentName == "child" {
					e.Choices[0].Message.Content = "masked"
				}
			}
			return e, nil
		},
	}

	r := runner.NewRunner("app-child-inv", extAgentToolRoot(true), runner.WithSessionService(svc), runner.WithPlugins(plug))
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	stream, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
	require.NoError(t, err)
	for range stream {
	}

	events := extToolHistory(t, svc, "app-child-inv", "u", "s", "child-id")
	require.Len(t, events, 1)
	require.Equal(t, "masked", events[0].Choices[0].Message.Content)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, "child", author)
	require.Equal(t, "child", caller)
}

// TestRunner_FlowFallbackSlowPluginPersistsWithFreshBudget verifies that when
// Flow owns deadline fallback (EmitEvent failed after deadline) and OnEvent
// takes > 1s, AppendEvent still receives a fresh bounded WithoutCancel context.
func TestRunner_FlowFallbackSlowPluginPersistsWithFreshBudget(t *testing.T) {
	var calls, expired, stored atomic.Int32
	svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
		if !c.Event.IsToolResultResponse() {
			return next()
		}
		calls.Add(1)
		if err := c.Context.Err(); err != nil {
			expired.Add(1)
			return err
		}
		err := next()
		if err == nil {
			stored.Add(1)
		}
		return err
	}))
	defer svc.Close()

	plug := &extPersistPlugin{
		name: "slow-fallback-plugin",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e.IsToolResultResponse() {
				time.Sleep(1100 * time.Millisecond)
				e.Choices[0].Message.Content = "masked"
			}
			return e, nil
		},
	}

	r := runner.NewRunner("app-slow-fb", extSingleToolAgent(t, 0, 20*time.Millisecond), runner.WithSessionService(svc), runner.WithPlugins(plug))
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
	require.NoError(t, err)
	for range ch {
	}

	require.Eventually(t, func() bool {
		return stored.Load() == 1
	}, 3*time.Second, 20*time.Millisecond)
	require.Zero(t, expired.Load())
	require.EqualValues(t, 1, calls.Load())
	events := extToolHistory(t, svc, "app-slow-fb", "u", "s", "call")
	require.Len(t, events, 1)
	require.Equal(t, "masked", events[0].Choices[0].Message.Content)
}

type localToolSinkWrapper struct {
	agent.Agent
	notified chan error
	done     chan struct{}
}

func (a *localToolSinkWrapper) Run(ctx context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	src, err := a.Agent.Run(ctx, inv)
	if err != nil {
		return nil, err
	}
	out := make(chan *event.Event, 16)
	go func() {
		defer close(a.done)
		defer close(out)
		for e := range src {
			if e.IsToolResultResponse() && e.RequiresCompletion {
				id := e.ID
				err := inv.SessionService.AppendEvent(ctx, inv.Session, e)
				if err == nil {
					err = inv.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(id))
				}
				a.notified <- err
				continue
			}
			select {
			case out <- e:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// TestRunner_PublicNotifyCompletionUnblocksCustomWrapper verifies full
// compatibility with custom Agent wrappers that consume tool results locally
// and signal completion via the public Invocation.NotifyCompletion API.
func TestRunner_PublicNotifyCompletionUnblocksCustomWrapper(t *testing.T) {
	for _, mode := range []string{"forward", "local-deadline", "local-no-deadline"} {
		t.Run(mode, func(t *testing.T) {
			svc := inmemory.NewSessionService()
			defer svc.Close()

			var ag agent.Agent = extSingleToolAgent(t, 0, 0)
			wrapper := &localToolSinkWrapper{
				Agent:    ag,
				notified: make(chan error, 2),
				done:     make(chan struct{}),
			}
			if mode != "forward" {
				ag = wrapper
			}
			r := runner.NewRunner("app-public-notice", ag, runner.WithSessionService(svc))
			defer r.Close()

			var (
				ctx    context.Context
				cancel context.CancelFunc
			)
			if mode == "local-no-deadline" {
				ctx, cancel = context.WithCancel(context.Background())
				watchdog := time.AfterFunc(3*time.Second, cancel)
				defer watchdog.Stop()
			} else {
				ctx, cancel = context.WithTimeout(context.Background(), 550*time.Millisecond)
			}
			defer cancel()

			stream, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
			require.NoError(t, err)
			var final string
			for e := range stream {
				if e.Response != nil && len(e.Choices) > 0 && e.Choices[0].Message.Content == "done" {
					final = "done"
				}
			}
			if mode != "forward" {
				select {
				case notifyErr := <-wrapper.notified:
					require.NoError(t, notifyErr)
				case <-time.After(time.Second):
					t.Fatal("wrapper did not notify completion")
				}
				select {
				case <-wrapper.done:
				case <-time.After(2 * time.Second):
					t.Fatal("wrapper producer was not released")
				}
			}
			events := extToolHistory(t, svc, "app-public-notice", "u", "s", "call")
			require.Equal(t, "done", final)
			require.NoError(t, ctx.Err())
			require.Len(t, events, 1)
		})
	}
}

type extRedeliveryAgent struct{ agent.Agent }

func (a *extRedeliveryAgent) Run(_ context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	out := make(chan *event.Event, 2)
	for i := 0; i < 2; i++ {
		ev := event.NewResponseEvent(inv.InvocationID, "worker", &model.Response{
			Object:  model.ObjectTypeToolResponse,
			Choices: []model.Choice{{Message: model.NewToolMessage("call", "work", "private")}},
		})
		ev.ID = "same-logical-event"
		ev.RequiresCompletion = true
		agent.InjectIntoEvent(inv, ev)
		out <- ev
	}
	close(out)
	return out, nil
}

// TestRunner_RedeliveredPersistedEventMatchesStoredContent verifies that
// redelivering a tool result with an ID-rewriting OnEvent plugin and mutating
// AppendEventHook never exposes unmasked content to clients.
func TestRunner_RedeliveredPersistedEventMatchesStoredContent(t *testing.T) {
	var pluginCalls, writes atomic.Int32
	svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
		if c.Event.IsToolResultResponse() {
			writes.Add(1)
			c.Event.Choices[0].Message.Content = "masked"
		}
		return next()
	}))
	defer svc.Close()

	plug := &extPersistPlugin{
		name: "assign-public-id",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e.IsToolResultResponse() {
				e.ID = fmt.Sprintf("public-%d", pluginCalls.Add(1))
			}
			return e, nil
		},
	}

	r := runner.NewRunner("app-r4-redeliver", &extRedeliveryAgent{extSingleToolAgent(t, 0, 0)}, runner.WithSessionService(svc), runner.WithPlugins(plug))
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stream, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
	require.NoError(t, err)
	var client, stored []string
	for e := range stream {
		if e.IsToolResultResponse() {
			client = append(client, e.ID+"/"+e.Choices[0].Message.Content)
		}
	}
	for _, e := range extToolHistory(t, svc, "app-r4-redeliver", "u", "s", "call") {
		stored = append(stored, e.ID+"/"+e.Choices[0].Message.Content)
	}
	require.NotEmpty(t, client)
	for _, delivered := range client {
		require.Contains(t, stored, delivered)
	}
	require.NotContains(t, client, "public-2/private")
}

type pauseAfterEmitCtx struct {
	context.Context
	events chan *event.Event
	queued chan struct{}
	resume chan struct{}
	ready  atomic.Bool
}

func (p *pauseAfterEmitCtx) Done() <-chan struct{} {
	if len(p.events) > 0 && p.ready.CompareAndSwap(false, true) {
		close(p.queued)
		select {
		case <-p.resume:
		case <-time.After(2 * time.Second):
		}
	}
	return p.Context.Done()
}

type customSinkPauseAgent struct {
	agent.Agent
	start    chan struct{}
	notified chan error
	done     chan struct{}
	resume   chan struct{}
}

func (s *customSinkPauseAgent) Run(ctx context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	out := make(chan *event.Event)
	local := make(chan *event.Event, 4)
	pause := &pauseAfterEmitCtx{Context: ctx, events: local, queued: make(chan struct{}), resume: s.resume}
	work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) { return "answer", nil }, function.WithName("work"))
	req := &model.Request{Tools: map[string]tool.Tool{"work": work}}
	msg := model.NewAssistantMessage("")
	msg.ToolCalls = []model.ToolCall{{ID: "call", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte("{}")}}}
	rsp := &model.Response{Object: model.ObjectTypeChatCompletion, Done: true, Choices: []model.Choice{{Message: msg}}}
	go func() {
		defer close(s.done)
		defer close(out)
		select {
		case <-s.start:
		case <-ctx.Done():
			return
		}
		processor.NewFunctionCallResponseProcessor(false, nil).ProcessResponse(pause, inv, req, rsp, local)
	}()
	go func() {
		select {
		case <-pause.queued:
		case <-ctx.Done():
			s.notified <- ctx.Err()
			return
		}
		e := <-local
		if err := inv.SessionService.AppendEvent(ctx, inv.Session, e); err != nil {
			s.notified <- err
			return
		}
		if err := inv.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(e.ID)); err != nil {
			s.notified <- err
			return
		}
		s.notified <- ctx.Err()
	}()
	return out, nil
}

// TestRunner_CustomWrapperConfirmedBeforeTeardownDoesNotDoubleWrite verifies
// that when a custom wrapper consumes and persists an emitted tool result and
// notifies completion before deadline, a delayed producer resuming after Run
// teardown never triggers a duplicate fallback write.
func TestRunner_CustomWrapperConfirmedBeforeTeardownDoesNotDoubleWrite(t *testing.T) {
	for _, mode := range []string{"prompt", "confirmed-before-teardown"} {
		t.Run(mode, func(t *testing.T) {
			var n atomic.Int32
			svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				if c.Event.IsToolResultResponse() {
					n.Add(1)
				}
				return next()
			}))
			defer svc.Close()

			sink := &customSinkPauseAgent{
				Agent:    llmagent.New("worker"),
				start:    make(chan struct{}),
				notified: make(chan error, 1),
				done:     make(chan struct{}),
				resume:   make(chan struct{}),
			}
			r := runner.NewRunner("app-r5-sink", sink, runner.WithSessionService(svc))
			defer r.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			stream, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
			require.NoError(t, err)
			close(sink.start)
			select {
			case err := <-sink.notified:
				require.NoError(t, err)
			case <-time.After(time.Second):
				t.Fatal("consumer stuck")
			}
			if mode == "prompt" {
				close(sink.resume)
			}
			for range stream {
			}
			if mode != "prompt" {
				close(sink.resume)
			}
			select {
			case <-sink.done:
			case <-time.After(time.Second):
				t.Fatal("producer stuck")
			}
			events := extToolHistory(t, svc, "app-r5-sink", "u", "s", "call")
			require.Len(t, events, 1)
			require.EqualValues(t, 1, n.Load())
		})
	}
}
