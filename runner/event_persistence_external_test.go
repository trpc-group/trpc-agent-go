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
	"errors"
	"fmt"
	"os"
	"os/exec"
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
	require.Equal(t, []string{"public-1/masked"}, client)
	require.Equal(t, []string{"public-1/masked"}, stored)
	require.EqualValues(t, 1, pluginCalls.Load())
	require.EqualValues(t, 1, writes.Load())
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

type extInFlightCustomWrapper struct {
	agent.Agent
	sourceID  chan string
	completed chan error
	done      chan struct{}
}

func (w *extInFlightCustomWrapper) Run(ctx context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	src, err := w.Agent.Run(ctx, inv)
	if err != nil {
		return nil, err
	}
	out := make(chan *event.Event, 8)
	go func() {
		defer close(w.done)
		defer close(out)
		for e := range src {
			if !e.IsToolResultResponse() {
				out <- e
				continue
			}
			id := e.ID
			w.sourceID <- id
			err := inv.SessionService.AppendEvent(ctx, inv.Session, e)
			if err == nil {
				err = inv.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(id))
			}
			w.completed <- err
		}
	}()
	return out, nil
}

// TestRunner_CustomWrapperInFlightAppendDoesNotDoubleWriteAtDeadline verifies
// that when a custom Agent wrapper consumes a tool result and commits it via
// SessionService.AppendEvent before deadline (with AppendEventHook still
// in-flight across Run deadline teardown), Runner never replays or double-writes
// the intercepted event.
func TestRunner_CustomWrapperInFlightAppendDoesNotDoubleWriteAtDeadline(t *testing.T) {
	var writes atomic.Int32
	release := make(chan struct{})
	committed := make(chan error, 1)
	svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
		if !c.Event.IsToolResultResponse() {
			return next()
		}
		n := writes.Add(1)
		err := next()
		if n == 1 && err == nil {
			committed <- c.Context.Err()
			select {
			case <-release:
			case <-time.After(600 * time.Millisecond):
			}
		}
		return err
	}))
	defer svc.Close()

	w := &extInFlightCustomWrapper{
		Agent:     extSingleToolAgent(t, 0, 0),
		sourceID:  make(chan string, 1),
		completed: make(chan error, 1),
		done:      make(chan struct{}),
	}
	r := runner.NewRunner("app-r6-inflight", w, runner.WithSessionService(svc))
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
	defer cancel()
	stream, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
	require.NoError(t, err)

	var id string
	select {
	case id = <-w.sourceID:
	case <-ctx.Done():
		t.Fatal("source never produced tool result")
	}
	select {
	case err := <-committed:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("missing pre-deadline commit")
	}
	for range stream {
	}
	close(release)
	select {
	case <-w.done:
	case <-time.After(2 * time.Second):
		t.Fatal("wrapper did not exit")
	}
	require.NoError(t, <-w.completed)

	events := extToolHistory(t, svc, "app-r6-inflight", "u", "s", "call")
	require.Len(t, events, 1)
	require.Equal(t, id, events[0].ID)
	require.EqualValues(t, 1, writes.Load())
}

// TestRunner_DrainAfterDeadlineRecoversStoragePanic verifies in an isolated
// subprocess that a panic inside AppendEventHook during Runner's deadline drain
// is recovered cleanly without crashing the process or leaving stream unclosed.
func TestRunner_DrainAfterDeadlineRecoversStoragePanic(t *testing.T) {
	if os.Getenv("TRPC_RUN_DRAIN_PANIC_CHILD") == "1" {
		runDrainPanicChild(t)
		return
	}
	cmd := exec.Command(
		os.Args[0],
		"-test.run=^TestRunner_DrainAfterDeadlineRecoversStoragePanic$",
		"-test.timeout=5s",
		"-test.v",
	)
	cmd.Env = append(os.Environ(), "TRPC_RUN_DRAIN_PANIC_CHILD=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func runDrainPanicChild(t *testing.T) {
	t.Helper()
	var panicked atomic.Bool
	svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
		if c.Event != nil && c.Event.IsToolResultResponse() {
			panicked.Store(true)
			panic("storage hook panic during deadline drain")
		}
		return next()
	}))
	defer svc.Close()

	toolDone := make(chan struct{})
	work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		defer close(toolDone)
		return "output", nil
	}, function.WithName("work"))
	mdl := &extPersistModel{
		name: "panic-drain",
		generate: func(_ context.Context, call int, _ *model.Request) (<-chan *model.Response, error) {
			ch := make(chan *model.Response, 4)
			if call == 1 {
				ch <- &model.Response{ID: "r1", Object: model.ObjectTypeChatCompletionChunk, IsPartial: true, Choices: []model.Choice{{Delta: model.NewAssistantMessage("c1")}}}
				ch <- &model.Response{ID: "r1", Object: model.ObjectTypeChatCompletionChunk, IsPartial: true, Choices: []model.Choice{{Delta: model.NewAssistantMessage("c2")}}}
				msg := model.NewAssistantMessage("")
				msg.ToolCalls = []model.ToolCall{{ID: "call", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte("{}")}}}
				ch <- &model.Response{ID: "r1", Object: model.ObjectTypeChatCompletion, Done: true, Choices: []model.Choice{{Message: msg}}}
			}
			close(ch)
			return ch, nil
		},
	}
	ag := llmagent.New("worker", llmagent.WithModel(mdl), llmagent.WithTools([]tool.Tool{work}), llmagent.WithChannelBufferSize(4))
	r := runner.NewRunner("app-r6-panic", ag, runner.WithSessionService(svc))
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
	defer cancel()
	stream, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
	require.NoError(t, err)
	<-toolDone
	<-ctx.Done()
	for range stream {
	}
	require.True(t, panicked.Load(), "drain path must have triggered the storage panic")
}

type extRetryIDPlugin struct {
	stable bool
	seen   atomic.Int32
}

func (p *extRetryIDPlugin) Name() string { return "retry-ids" }

func (p *extRetryIDPlugin) Register(r *plugin.Registry) {
	r.AfterToolMessages(func(_ context.Context, args *plugin.AfterToolMessagesArgs) (*plugin.AfterToolMessagesResult, error) {
		if p.seen.Add(1) == 1 || p.stable {
			args.ToolResultEvent.ID = "logical-1"
		} else {
			args.ToolResultEvent.ID = "logical-2"
		}
		return nil, nil
	})
}

// TestRunner_SameIDRetryQueuedInAgentEventChPersistsAtDeadline verifies that
// after a transient AppendEvent failure on the first attempt, a retried tool
// result reusing the same event ID buffered in loop.agentEventCh at Run
// deadline is still persisted once with its exact original event ID.
func TestRunner_SameIDRetryQueuedInAgentEventChPersistsAtDeadline(t *testing.T) {
	for _, mode := range []string{"fresh", "same"} {
		t.Run(mode, func(t *testing.T) {
			var attempts atomic.Int32
			secondToolDone := make(chan struct{})
			svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				if c.Event != nil && c.Event.IsToolResultResponse() && attempts.Add(1) == 1 {
					return errors.New("transient write failure")
				}
				return next()
			}))
			defer svc.Close()

			var toolCalls atomic.Int32
			work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
				if toolCalls.Add(1) == 2 {
					defer close(secondToolDone)
				}
				return "result", nil
			}, function.WithName("work"))

			mdl := &extPersistModel{
				name: "retry-drain",
				generate: func(_ context.Context, call int, _ *model.Request) (<-chan *model.Response, error) {
					ch := make(chan *model.Response, 6)
					msg := model.NewAssistantMessage("done")
					if call < 3 {
						if call == 2 {
							// Emit enough chunks to fill processedEventCh (cap 6) while
							// leaving room in loop.agentEventCh so Runner blocks on
							// output and the 2nd tool result stays buffered in
							// loop.agentEventCh until deadline.
							for i := 0; i < 4; i++ {
								ch <- &model.Response{ID: "r2", Object: model.ObjectTypeChatCompletionChunk, IsPartial: true, Choices: []model.Choice{{Delta: model.NewAssistantMessage("chunk")}}}
							}
						}
						msg = model.NewAssistantMessage("")
						msg.ToolCalls = []model.ToolCall{{ID: "call", Type: "function", Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte("{}")}}}
					}
					ch <- &model.Response{ID: fmt.Sprintf("r%d", call), Object: model.ObjectTypeChatCompletion, Done: true, Choices: []model.Choice{{Message: msg}}}
					close(ch)
					return ch, nil
				},
			}

			ag := llmagent.New("worker", llmagent.WithModel(mdl), llmagent.WithTools([]tool.Tool{work}), llmagent.WithChannelBufferSize(6))
			r := runner.NewRunner("app-r6-retry", ag, runner.WithSessionService(svc), runner.WithPlugins(&extRetryIDPlugin{stable: mode == "same"}))
			defer r.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 220*time.Millisecond)
			defer cancel()
			stream, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
			require.NoError(t, err)

			// Drain call 1's events through the first (failed-persist) tool
			// result so processedEventCh starts empty for call 2, then stop
			// reading stream so call 2's chunks fill processedEventCh and the
			// 2nd tool result stays buffered in loop.agentEventCh until deadline.
		drainFirst:
			for {
				select {
				case ev, ok := <-stream:
					if !ok {
						break drainFirst
					}
					if ev != nil && ev.IsToolResultResponse() {
						break drainFirst
					}
				case <-ctx.Done():
					t.Fatal("first tool result never arrived on stream")
				}
			}

			select {
			case <-secondToolDone:
			case <-ctx.Done():
				t.Fatal("second tool never ran")
			}
			<-ctx.Done()
			for range stream {
			}

			events := extToolHistory(t, svc, "app-r6-retry", "u", "s", "call")
			require.Len(t, events, 1)
			require.EqualValues(t, 2, attempts.Load())
			wantID := "logical-2"
			if mode == "same" {
				wantID = "logical-1"
			}
			require.Equal(t, wantID, events[0].ID)
		})
	}
}

type extDirectBufferedSource struct {
	agent.Agent
	ids       []string
	withChunk bool
}

func (s *extDirectBufferedSource) Run(ctx context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	out := make(chan *event.Event, len(s.ids)+1)
	if s.withChunk {
		e := event.NewResponseEvent(inv.InvocationID, "worker", &model.Response{
			Object:    model.ObjectTypeChatCompletionChunk,
			IsPartial: true,
			Choices:   []model.Choice{{Delta: model.NewAssistantMessage("starting")}},
		})
		e.ID = "previous-chunk"
		agent.InjectIntoEvent(inv, e)
		out <- e
	}
	for _, id := range s.ids {
		e := event.NewResponseEvent(inv.InvocationID, "worker", &model.Response{
			Object:  model.ObjectTypeToolResponse,
			Done:    true,
			Choices: []model.Choice{{Message: model.NewToolMessage(id, "work", "raw")}},
		})
		e.ID = id
		e.RequiresCompletion = true
		agent.InjectIntoEvent(inv, e)
		out <- e
	}
	close(out)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func runDirectBufferedSourceAtDeadline(
	t *testing.T,
	ids []string,
	svc session.Service,
	plug *extPersistPlugin,
	withChunk bool,
) []event.Event {
	t.Helper()
	source := &extDirectBufferedSource{Agent: llmagent.New("worker"), ids: ids, withChunk: withChunk}
	r := runner.NewRunner("app-r7", source, runner.WithSessionService(svc), runner.WithPlugins(plug))
	defer r.Close()
	delay := 90 * time.Millisecond
	var opts []agent.RunOption
	if withChunk {
		delay = 30 * time.Millisecond
		opts = append(opts, agent.WithStreamMode(agent.StreamModeCustom))
	}
	ctx, cancel := context.WithTimeout(context.Background(), delay)
	defer cancel()
	stream, err := r.Run(ctx, "user", "session", model.NewUserMessage("go"), opts...)
	require.NoError(t, err)
	for range stream {
	}
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	sess, err := svc.GetSession(context.Background(), session.Key{AppName: "app-r7", UserID: "user", SessionID: "session"})
	require.NoError(t, err)
	var results []event.Event
	for _, e := range sess.Events {
		if e.IsToolResultResponse() {
			results = append(results, e)
		}
	}
	return results
}

// TestRunner_AlreadyExpiredDeadlineRunsPluginWithLiveContext verifies that when
// ctx.Done() and a buffered tool result in loop.agentEventCh are simultaneously
// ready, context-aware redaction plugins always receive a live bounded
// WithoutCancel context and never fail open to persist raw unredacted content.
func TestRunner_AlreadyExpiredDeadlineRunsPluginWithLiveContext(t *testing.T) {
	for _, strictStore := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%t", strictStore), func(t *testing.T) {
			var expiredAtEntry atomic.Int32
			plug := &extPersistPlugin{
				name: "ctx-aware-mask",
				fn: func(ctx context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if e.ID == "previous-chunk" {
						<-ctx.Done()
					}
					if e.IsToolResultResponse() {
						if err := ctx.Err(); err != nil {
							expiredAtEntry.Add(1)
							return nil, err
						}
						e.Choices[0].Message.Content = "masked"
					}
					return e, nil
				},
			}
			for i := 0; i < 24; i++ {
				baseSvc := inmemory.NewSessionService()
				var svc session.Service = baseSvc
				if strictStore {
					svc = &extCtxSessionService{Service: baseSvc}
				}
				results := runDirectBufferedSourceAtDeadline(t, []string{"queued"}, svc, plug, true)
				baseSvc.Close()
				require.Len(t, results, 1)
				require.Equal(t, "masked", results[0].Choices[0].Message.Content)
			}
			require.Zero(t, expiredAtEntry.Load())
		})
	}
}

// TestRunner_ReplacementEventDedupsAcrossNormalAndDeadlineDrain verifies that
// when OnEvent returns a fresh replacement event (with a new UUID), normal loop
// persistence and deadline draining still deduplicate on the original logical
// event ID.
func TestRunner_ReplacementEventDedupsAcrossNormalAndDeadlineDrain(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replacement=%t", replace), func(t *testing.T) {
			svc := inmemory.NewSessionService()
			defer svc.Close()
			plug := &extPersistPlugin{
				name: "replace-event",
				fn: func(ctx context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if e.ID == "gate" {
						<-ctx.Done()
					}
					if e.ID == "same" && replace {
						return event.NewResponseEvent(e.InvocationID, e.Author, e.Response.Clone()), nil
					}
					return e, nil
				},
			}
			results := runDirectBufferedSourceAtDeadline(t, []string{"same", "gate", "same"}, svc, plug, false)
			var sameIDs []string
			for _, e := range results {
				if e.Choices[0].Message.ToolID == "same" {
					sameIDs = append(sameIDs, e.ID)
				}
			}
			require.Len(t, sameIDs, 1)
		})
	}
}

// TestRunner_DrainContinuesAfterSingleEventPanic verifies that when one drained
// tool-result event panics inside AppendEventHook during deadline teardown,
// remaining buffered tool results in loop.agentEventCh still persist cleanly.
func TestRunner_DrainContinuesAfterSingleEventPanic(t *testing.T) {
	for _, mode := range []string{"error", "panic"} {
		t.Run(mode, func(t *testing.T) {
			var mu sync.Mutex
			var attempts []string
			svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				if !c.Event.IsToolResultResponse() {
					return next()
				}
				mu.Lock()
				attempts = append(attempts, c.Event.ID)
				mu.Unlock()
				if c.Event.ID == "bad" {
					if mode == "panic" {
						panic("bad record")
					}
					return errors.New("bad record")
				}
				return next()
			}))
			defer svc.Close()

			plug := &extPersistPlugin{
				name: "gate",
				fn: func(ctx context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if e.ID == "gate" {
						<-ctx.Done()
					}
					return e, nil
				},
			}
			results := runDirectBufferedSourceAtDeadline(t, []string{"gate", "bad", "good-1", "good-2"}, svc, plug, false)
			var stored []string
			for _, e := range results {
				stored = append(stored, e.ID)
			}
			mu.Lock()
			require.Equal(t, []string{"gate", "bad", "good-1", "good-2"}, attempts)
			mu.Unlock()
			require.Equal(t, []string{"gate", "good-1", "good-2"}, stored)
		})
	}
}

type extLateFlowCallsAgent struct {
	agent.Agent
	late     chan struct{}
	release  chan struct{}
	finished chan struct{}
	distinct bool
}

func (s *extLateFlowCallsAgent) Run(ctx context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	out := make(chan *event.Event, 8)
	var n atomic.Int32
	work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		if n.Add(1) == 2 {
			close(s.late)
			select {
			case <-s.release:
			case <-time.After(2 * time.Second):
			}
		}
		return "result", nil
	}, function.WithName("work"), function.WithDescription("Run work"))
	req := &model.Request{Tools: map[string]tool.Tool{"work": work}}
	proc := processor.NewFunctionCallResponseProcessor(false, nil)
	go func() {
		defer close(s.finished)
		defer close(out)
		for i := 0; i < 2; i++ {
			id := "call-1"
			if i == 1 && s.distinct {
				id = "call-2"
			}
			msg := model.NewAssistantMessage("")
			msg.ToolCalls = []model.ToolCall{{
				ID:       id,
				Type:     "function",
				Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte("{}")},
			}}
			rsp := &model.Response{Object: model.ObjectTypeChatCompletion, Done: true, Choices: []model.Choice{{Message: msg}}}
			proc.ProcessResponse(ctx, inv, req, rsp, out)
		}
	}()
	return out, nil
}

type extRewriteIDPlugin struct{ mode string }

func (p *extRewriteIDPlugin) Name() string { return "r8-rewrite-ids" }

func (p *extRewriteIDPlugin) Register(reg *plugin.Registry) {
	reg.AfterToolMessages(func(_ context.Context, a *plugin.AfterToolMessagesArgs) (*plugin.AfterToolMessagesResult, error) {
		a.ToolResultEvent.ID = a.ToolResultEvent.Choices[0].Message.ToolID
		return nil, nil
	})
	reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
		if !e.IsToolResultResponse() {
			return e, nil
		}
		switch p.mode {
		case "prefix":
			e.ID = "public-" + e.ID
		case "replacement":
			return event.NewResponseEvent(e.InvocationID, e.Author, e.Response.Clone()), nil
		case "distinct":
			if e.ID == "call-1" {
				e.ID = "call-2"
			} else {
				e.ID = "call-1"
			}
		}
		return e, nil
	})
}

// TestRunner_FlowFallbackUsesOriginalLogicalDedupeKey verifies that Flow's
// retained-appender deadline fallback deduplicates on the same pre-plugin
// logical event ID as Runner's normal loop, avoiding both duplicate writes when
// OnEvent rewrites/replaces IDs and false collisions under bijective ID swaps.
func TestRunner_FlowFallbackUsesOriginalLogicalDedupeKey(t *testing.T) {
	for _, mode := range []string{"unchanged", "prefix", "replacement", "distinct"} {
		t.Run(mode, func(t *testing.T) {
			var mu sync.Mutex
			var writes []string
			svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				if c.Event.IsToolResultResponse() {
					mu.Lock()
					writes = append(writes, c.Event.ID)
					mu.Unlock()
				}
				return next()
			}))
			defer svc.Close()

			source := &extLateFlowCallsAgent{
				Agent:    llmagent.New("worker"),
				late:     make(chan struct{}),
				release:  make(chan struct{}),
				finished: make(chan struct{}),
				distinct: mode == "distinct",
			}
			r := runner.NewRunner("app-r8-key", source, runner.WithSessionService(svc), runner.WithPlugins(&extRewriteIDPlugin{mode: mode}))
			defer r.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			stream, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
			require.NoError(t, err)
			select {
			case <-source.late:
			case <-ctx.Done():
				t.Fatal("second tool did not start before deadline")
			}
			for range stream {
			}
			require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
			close(source.release)
			select {
			case <-source.finished:
			case <-time.After(time.Second):
				t.Fatal("late processor did not finish")
			}

			sess, err := svc.GetSession(context.Background(), session.Key{AppName: "app-r8-key", UserID: "u", SessionID: "s"})
			require.NoError(t, err)
			var ids, tools []string
			for _, e := range sess.Events {
				if e.IsToolResultResponse() {
					ids = append(ids, e.ID)
					tools = append(tools, e.Choices[0].Message.ToolID)
				}
			}
			if source.distinct {
				require.Equal(t, []string{"call-1", "call-2"}, tools)
				require.Equal(t, []string{"call-2", "call-1"}, ids)
			} else {
				require.Equal(t, []string{"call-1"}, tools)
				mu.Lock()
				require.Len(t, writes, 1)
				mu.Unlock()
			}
		})
	}
}

type extDuplicateAssistantAgent struct{ agent.Agent }

func (a *extDuplicateAssistantAgent) Run(_ context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	ch := make(chan *event.Event, 2)
	for i := 0; i < 2; i++ {
		e := event.NewResponseEvent(inv.InvocationID, "worker", &model.Response{
			ID:      "provider-response",
			Object:  model.ObjectTypeChatCompletion,
			Done:    true,
			Choices: []model.Choice{{Message: model.NewAssistantMessage("answer")}},
		})
		agent.InjectIntoEvent(inv, e)
		ch <- e
	}
	close(ch)
	return ch, nil
}

type extCanonicalAssistantIDPlugin struct{}

func (*extCanonicalAssistantIDPlugin) Name() string { return "r8-canonical-assistant" }

func (*extCanonicalAssistantIDPlugin) Register(reg *plugin.Registry) {
	reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
		if e.Response != nil && e.Response.ID == "provider-response" {
			e.ID = "assistant-" + e.Response.ID
		}
		return e, nil
	})
}

// TestRunner_NonToolCanonicalEventIDPreservesBaselineDedupe verifies that
// non-tool assistant events canonicalized to a shared event ID by OnEvent
// continue to deduplicate on their post-plugin ID as on main.
func TestRunner_NonToolCanonicalEventIDPreservesBaselineDedupe(t *testing.T) {
	svc := inmemory.NewSessionService()
	defer svc.Close()
	r := runner.NewRunner(
		"app-r8-assistant",
		&extDuplicateAssistantAgent{llmagent.New("worker")},
		runner.WithSessionService(svc),
		runner.WithPlugins(&extCanonicalAssistantIDPlugin{}),
	)
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
	require.NoError(t, err)
	for range ch {
	}
	require.NoError(t, ctx.Err())

	sess, err := svc.GetSession(ctx, session.Key{AppName: "app-r8-assistant", UserID: "u", SessionID: "s"})
	require.NoError(t, err)
	var stored []string
	for _, e := range sess.Events {
		if e.ID == "assistant-provider-response" {
			stored = append(stored, e.ID)
		}
	}
	require.Len(t, stored, 1)
}

type extMixedEventKeysSource struct {
	agent.Agent
	stall bool
}

func (a *extMixedEventKeysSource) Run(_ context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	ch := make(chan *event.Event, 3)
	send := func(id string, resp *model.Response) {
		e := event.NewResponseEvent(inv.InvocationID, "worker", resp)
		e.ID = id
		e.RequiresCompletion = e.IsToolResultResponse()
		agent.InjectIntoEvent(inv, e)
		ch <- e
	}
	msg := model.NewAssistantMessage("")
	msg.ToolCalls = []model.ToolCall{{
		ID:       "call-1",
		Type:     "function",
		Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte("{}")},
	}}
	send("request-1", &model.Response{
		Object:  model.ObjectTypeChatCompletion,
		Done:    true,
		Choices: []model.Choice{{Message: msg}},
	})
	if a.stall {
		send("gate", &model.Response{
			Object:  model.ObjectTypeToolResponse,
			Done:    true,
			Choices: []model.Choice{{Message: model.NewToolMessage("gate", "work", "gate")}},
		})
	}
	send("call-1", &model.Response{
		Object:  model.ObjectTypeToolResponse,
		Done:    true,
		Choices: []model.Choice{{Message: model.NewToolMessage("call-1", "work", "answer")}},
	})
	close(ch)
	return ch, nil
}

type extMixedCanonicalPlugin struct{ overlap bool }

func (*extMixedCanonicalPlugin) Name() string { return "r9-mixed-keys" }

func (p *extMixedCanonicalPlugin) Register(reg *plugin.Registry) {
	reg.OnEvent(func(ctx context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
		switch e.ID {
		case "request-1":
			if p.overlap {
				e.ID = e.Choices[0].Message.ToolCalls[0].ID
			}
		case "gate":
			<-ctx.Done()
		case "call-1":
			e.ID = "result-" + e.ID
		}
		return e, nil
	})
}

// TestRunner_MixedEventTypeKeysDoNotCollide verifies that tool-result logical
// dedupe keys are isolated from non-tool public event IDs so a tool-call
// request canonicalized to "call-1" never suppresses a subsequent tool result
// whose pre-plugin ID is "call-1".
func TestRunner_MixedEventTypeKeysDoNotCollide(t *testing.T) {
	for _, drain := range []bool{false, true} {
		for _, overlap := range []bool{false, true} {
			t.Run(fmt.Sprintf("drain=%t/overlap=%t", drain, overlap), func(t *testing.T) {
				svc := inmemory.NewSessionService()
				defer svc.Close()
				src := &extMixedEventKeysSource{Agent: llmagent.New("worker"), stall: drain}
				r := runner.NewRunner(
					"app-r9-mixed",
					src,
					runner.WithSessionService(svc),
					runner.WithPlugins(&extMixedCanonicalPlugin{overlap: overlap}),
				)
				defer r.Close()

				ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
				defer cancel()
				stream, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
				require.NoError(t, err)
				var client []string
				for e := range stream {
					if e.IsToolResultResponse() {
						client = append(client, e.ID)
					}
				}
				if drain {
					require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
				} else {
					require.NoError(t, ctx.Err())
				}

				sess, err := svc.GetSession(context.Background(), session.Key{AppName: "app-r9-mixed", UserID: "u", SessionID: "s"})
				require.NoError(t, err)
				var stored []string
				for _, e := range sess.Events {
					if e.IsToolResultResponse() || e.IsToolCallResponse() {
						stored = append(stored, e.ID)
					}
				}
				require.Contains(t, stored, "result-call-1")
				if !drain {
					require.Contains(t, client, "result-call-1")
				}
			})
		}
	}
}

// TestRunner_NestedRunInAppendHookDoesNotInheritOuterDedupeKey verifies that
// launching an independent nested Runner (including AgentTool) from inside an
// AppendEventHook using c.Context never inherits an outer Flow fallback's
// logical dedupe key.
func TestRunner_NestedRunInAppendHookDoesNotInheritOuterDedupeKey(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("late=%t", late), func(t *testing.T) {
			nestedSvc := inmemory.NewSessionService()
			defer nestedSvc.Close()
			nested := runner.NewRunner("nested", extAgentToolRoot(false), runner.WithSessionService(nestedSvc))
			defer nested.Close()

			done := make(chan error, 1)
			svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				if err := next(); err != nil {
					return err
				}
				if !c.Event.IsToolResultResponse() {
					return nil
				}
				events, err := nested.Run(c.Context, "u", "inner", model.NewUserMessage("evaluate"))
				if err == nil {
					for range events {
					}
					err = c.Context.Err()
				}
				done <- err
				return err
			}))
			defer svc.Close()

			timeout, delay := 2*time.Second, time.Duration(0)
			if late {
				timeout = 140 * time.Millisecond
				delay = 20 * time.Millisecond
			}
			outer := runner.NewRunner("outer", extSingleToolAgent(t, 0, delay), runner.WithSessionService(svc))
			defer outer.Close()

			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			stream, err := outer.Run(ctx, "u", "outer", model.NewUserMessage("work"))
			require.NoError(t, err)
			for range stream {
			}

			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(3 * time.Second):
				t.Fatal("hook did not return")
			}

			children := extToolHistory(t, nestedSvc, "nested", "u", "inner", "child-id")
			roots := extToolHistory(t, nestedSvc, "nested", "u", "inner", "root-id")
			require.Len(t, roots, 1)
			require.Len(t, children, 1)
		})
	}
}

type extCrossSwapNoticePlugin struct {
	swap  bool
	early atomic.Bool
}

func (*extCrossSwapNoticePlugin) Name() string { return "r9-cross-swap-notice" }

func (p *extCrossSwapNoticePlugin) Register(reg *plugin.Registry) {
	reg.AfterToolMessages(func(_ context.Context, a *plugin.AfterToolMessagesArgs) (*plugin.AfterToolMessagesResult, error) {
		a.ToolResultEvent.ID = a.ToolResultEvent.Choices[0].Message.ToolID
		return nil, nil
	})
	reg.OnEvent(func(ctx context.Context, inv *agent.Invocation, e *event.Event) (*event.Event, error) {
		if !e.IsToolResultResponse() {
			return e, nil
		}
		id := e.ID
		if p.swap {
			if id == "call-1" {
				e.ID = "call-2"
			} else {
				e.ID = "call-1"
			}
		}
		if id == "call-2" {
			ch := inv.AddNoticeChannel(ctx, agent.GetAppendEventNoticeKey(id))
			select {
			case <-ch:
				p.early.Store(true)
			default:
			}
			time.Sleep(60 * time.Millisecond)
			e.Actions = &event.EventActions{SkipSummarization: true}
		}
		return e, nil
	})
}

// TestRunner_DistinctToolCrossSwapCompletionNoticeDoesNotCloseEarly verifies
// that when OnEvent swaps public IDs across two distinct tool results
// (call-1 -> call-2, call-2 -> call-1), notifying completion of the first tool
// result does not prematurely close the second tool result's completion notice.
func TestRunner_DistinctToolCrossSwapCompletionNoticeDoesNotCloseEarly(t *testing.T) {
	for _, swap := range []bool{false, true} {
		t.Run(fmt.Sprintf("swap=%t", swap), func(t *testing.T) {
			p := &extCrossSwapNoticePlugin{swap: swap}
			mdl := &extPersistModel{
				name: "two-calls-r9",
				generate: func(_ context.Context, n int, _ *model.Request) (<-chan *model.Response, error) {
					ch := make(chan *model.Response, 1)
					msg := model.NewAssistantMessage("done")
					if n < 3 {
						msg = model.NewAssistantMessage("")
						msg.ToolCalls = []model.ToolCall{{
							ID:       fmt.Sprintf("call-%d", n),
							Type:     "function",
							Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte("{}")},
						}}
					}
					ch <- &model.Response{Object: model.ObjectTypeChatCompletion, Done: true, Choices: []model.Choice{{Message: msg}}}
					close(ch)
					return ch, nil
				},
			}
			work := function.NewFunctionTool(
				func(context.Context, struct{}) (string, error) { return "result", nil },
				function.WithName("work"),
				function.WithDescription("Run work"),
			)
			ag := llmagent.New("worker", llmagent.WithModel(mdl), llmagent.WithTools([]tool.Tool{work}))
			svc := inmemory.NewSessionService()
			defer svc.Close()

			r := runner.NewRunner("app-r9-notice", ag, runner.WithSessionService(svc), runner.WithPlugins(p))
			defer r.Close()

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			stream, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
			require.NoError(t, err)
			for range stream {
			}

			require.NoError(t, ctx.Err())
			require.Len(t, extToolHistory(t, svc, "app-r9-notice", "u", "s", "call-1"), 1)
			require.Len(t, extToolHistory(t, svc, "app-r9-notice", "u", "s", "call-2"), 1)
			require.EqualValues(t, 2, mdl.calls.Load())
			require.False(t, p.early.Load())
		})
	}
}

type extInterruptedStreamAgent struct {
	agent.Agent
	chunkID string
}

func (a *extInterruptedStreamAgent) Run(ctx context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	ch := make(chan *event.Event, 2)
	for _, resp := range []*model.Response{
		{
			ID:        a.chunkID,
			Object:    model.ObjectTypeChatCompletionChunk,
			IsPartial: true,
			Choices:   []model.Choice{{Delta: model.NewAssistantMessage("answer")}},
		},
		{
			ID:      "provider",
			Object:  model.ObjectTypeChatCompletion,
			Done:    true,
			Choices: []model.Choice{{Message: model.NewAssistantMessage("answer")}},
		},
	} {
		e := event.NewResponseEvent(inv.InvocationID, inv.AgentName, resp)
		agent.InjectIntoEvent(inv, e)
		ch <- e
	}
	go func() { <-ctx.Done(); close(ch) }()
	return ch, nil
}

type extCanonicalInterruptedPlugin struct{}

func (*extCanonicalInterruptedPlugin) Name() string { return "r10-canonical-interrupted" }

func (*extCanonicalInterruptedPlugin) Register(reg *plugin.Registry) {
	reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
		if e.Response != nil && !e.IsPartial && len(e.Choices) > 0 && e.Choices[0].Message.Role == model.RoleAssistant {
			e.ID = "assistant-" + e.InvocationID + "-" + e.Choices[0].Message.Content
		}
		return e, nil
	})
}

// TestRunner_InterruptedAssistantSharesRunnerDeduper verifies that
// persistInterruptedAssistant uses loop.persistenceDeduper() so a canonicalized
// completed assistant response is not appended a second time as an interrupted
// assistant on deadline expiry when streaming chunks had no Response ID.
func TestRunner_InterruptedAssistantSharesRunnerDeduper(t *testing.T) {
	for _, chunkID := range []string{"provider", ""} {
		t.Run("chunkID="+chunkID, func(t *testing.T) {
			svc := inmemory.NewSessionService()
			defer svc.Close()
			r := runner.NewRunner(
				"app-r10-interrupted",
				&extInterruptedStreamAgent{Agent: llmagent.New("worker"), chunkID: chunkID},
				runner.WithSessionService(svc),
				runner.WithPlugins(&extCanonicalInterruptedPlugin{}),
				runner.WithPersistInterruptedAssistant(true),
			)
			defer r.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Millisecond)
			defer cancel()
			ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
			require.NoError(t, err)
			var clientID string
			for e := range ch {
				if e.Response != nil && e.Response.ID == "provider" && !e.IsPartial {
					clientID = e.ID
				}
			}
			require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
			require.NotEmpty(t, clientID)

			sess, err := svc.GetSession(context.Background(), session.Key{AppName: "app-r10-interrupted", UserID: "u", SessionID: "s"})
			require.NoError(t, err)
			var ids []string
			for _, e := range sess.Events {
				if e.ID == clientID {
					ids = append(ids, e.ID)
				}
			}
			require.Len(t, ids, 1)
		})
	}
}

type extConcurrentOverlapAgent struct {
	agent.Agent
	firstWrite    chan struct{}
	retryAtPlugin chan struct{}
	seen          atomic.Int32
	finished      chan struct{}
}

func (s *extConcurrentOverlapAgent) Run(ctx context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	out := make(chan *event.Event, 4)
	invoke := func(c context.Context, view *agent.Invocation, late bool) {
		work := function.NewFunctionTool(func(c context.Context, _ struct{}) (string, error) {
			if late {
				<-c.Done()
			}
			return "original", nil
		}, function.WithName("work"), function.WithDescription("Run work"))
		req := &model.Request{Tools: map[string]tool.Tool{"work": work}}
		msg := model.NewAssistantMessage("")
		msg.ToolCalls = []model.ToolCall{{
			ID:       "call-1",
			Type:     "function",
			Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte("{}")},
		}}
		rsp := &model.Response{Object: model.ObjectTypeChatCompletion, Done: true, Choices: []model.Choice{{Message: msg}}}
		processor.NewFunctionCallResponseProcessor(false, nil).ProcessResponse(c, view, req, rsp, out)
	}
	first, second := inv.View(), inv.View()
	go func() {
		defer close(s.finished)
		defer close(out)
		sub, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); invoke(sub, first, true) }()
		select {
		case <-s.firstWrite:
			invoke(ctx, second, false)
		case <-ctx.Done():
		}
		<-done
	}()
	return out, nil
}

type extConcurrentOverlapPlugin struct{ s *extConcurrentOverlapAgent }

func (*extConcurrentOverlapPlugin) Name() string { return "r10-stable-id" }

func (p *extConcurrentOverlapPlugin) Register(reg *plugin.Registry) {
	reg.AfterToolMessages(func(_ context.Context, a *plugin.AfterToolMessagesArgs) (*plugin.AfterToolMessagesResult, error) {
		a.ToolResultEvent.ID = "logical-1"
		return nil, nil
	})
	reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
		if e.IsToolResultResponse() && p.s.seen.Add(1) == 2 {
			close(p.s.retryAtPlugin)
		}
		return e, nil
	})
}

// TestRunner_ConcurrentRedeliveryInFlightOverlap verifies both in-flight
// deduplication outcomes when a redelivered logical tool result overlaps with
// an in-flight Flow fallback write:
//   - "success": once the first hooked write succeeds, Runner suppresses
//     forwarding the un-hooked duplicate to clients;
//   - "retry": when the first write fails before deadline, Runner retries and
//     forwards the hooked result;
//   - "retry-across-deadline": when Run deadline fires while Runner is waiting
//     on the first write and that write subsequently fails, Runner finishes
//     waiting with a bounded WithoutCancel context and persists the retry once.
func TestRunner_ConcurrentRedeliveryInFlightOverlap(t *testing.T) {
	for _, mode := range []string{"retry", "success", "retry-across-deadline"} {
		t.Run(mode, func(t *testing.T) {
			budget := 2 * time.Second
			if mode == "retry-across-deadline" {
				budget = 200 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), budget)
			defer cancel()

			s := &extConcurrentOverlapAgent{
				Agent:         llmagent.New("worker"),
				firstWrite:    make(chan struct{}),
				retryAtPlugin: make(chan struct{}),
				finished:      make(chan struct{}),
			}
			var writes atomic.Int32
			svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				if !c.Event.IsToolResultResponse() {
					return next()
				}
				if writes.Add(1) == 1 {
					close(s.firstWrite)
					select {
					case <-s.retryAtPlugin:
					case <-time.After(300 * time.Millisecond):
					}
					if mode == "retry-across-deadline" {
						<-ctx.Done()
						time.Sleep(30 * time.Millisecond)
						return errors.New("transient")
					}
					if mode == "retry" {
						return errors.New("transient")
					}
				}
				c.Event.Choices[0].Message.Content = "masked"
				return next()
			}))
			defer svc.Close()

			r := runner.NewRunner("app-r10-overlap", s, runner.WithSessionService(svc), runner.WithPlugins(&extConcurrentOverlapPlugin{s: s}))
			defer r.Close()

			ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
			require.NoError(t, err)
			var client, stored []string
			for e := range ch {
				if e.IsToolResultResponse() {
					client = append(client, e.Choices[0].Message.Content)
				}
			}
			if mode == "retry-across-deadline" {
				require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
			} else {
				require.NoError(t, ctx.Err())
			}
			select {
			case <-s.finished:
			case <-time.After(2 * time.Second):
				t.Fatal("flow did not return")
			}

			sess, err := svc.GetSession(context.Background(), session.Key{AppName: "app-r10-overlap", UserID: "u", SessionID: "s"})
			require.NoError(t, err)
			for _, e := range sess.Events {
				if e.IsToolResultResponse() {
					stored = append(stored, e.Choices[0].Message.Content)
				}
			}
			for _, body := range client {
				require.Equal(t, "masked", body)
			}
			require.Equal(t, []string{"masked"}, stored)
			if mode == "success" {
				require.EqualValues(t, 1, writes.Load())
			}
			if mode == "retry" {
				require.Equal(t, []string{"masked"}, client)
			}
		})
	}
}

type extParallelThreeCallsModel struct{}

func (extParallelThreeCallsModel) Info() model.Info { return model.Info{Name: "r11-parallel"} }

func (extParallelThreeCallsModel) GenerateContent(_ context.Context, _ *model.Request) (<-chan *model.Response, error) {
	c := make(chan *model.Response, 1)
	m := model.NewAssistantMessage("")
	for _, id := range []string{"a", "b", "c"} {
		m.ToolCalls = append(m.ToolCalls, model.ToolCall{
			ID:       id,
			Type:     "function",
			Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte("{}")},
		})
	}
	c <- &model.Response{ID: "response", Object: model.ObjectTypeChatCompletion, Done: true, Choices: []model.Choice{{Message: m}}}
	close(c)
	return c, nil
}

type extStateDeltaTool struct{ tool.CallableTool }

func (*extStateDeltaTool) StateDelta(id string, _, _ []byte) map[string][]byte {
	return map[string][]byte{"done-" + id: []byte("yes")}
}

type extParallelFirstGatePlugin struct {
	mu       sync.Mutex
	first    string
	failed   string
	attempts []string
}

func (*extParallelFirstGatePlugin) Name() string { return "r11-stall-first" }

func (g *extParallelFirstGatePlugin) Register(reg *plugin.Registry) {
	reg.AfterToolMessages(func(ctx context.Context, args *plugin.AfterToolMessagesArgs) (*plugin.AfterToolMessagesResult, error) {
		g.mu.Lock()
		first := g.first == ""
		if first {
			g.first = args.ToolResultEvent.Choices[0].Message.ToolID
		}
		g.mu.Unlock()
		if first {
			<-ctx.Done()
		}
		return nil, nil
	})
}

// TestRunner_ParallelPerCallDeadlineIsolatesSingleSiblingPanic verifies that
// when three parallel per-call tools finish before deadline and one sibling's
// deadline fallback panics inside AppendEventHook, the panic is isolated so the
// remaining sibling result and the full tool round's accumulated StateDelta are
// still persisted.
func TestRunner_ParallelPerCallDeadlineIsolatesSingleSiblingPanic(t *testing.T) {
	for _, mode := range []string{"error", "panic"} {
		t.Run(mode, func(t *testing.T) {
			gate := &extParallelFirstGatePlugin{}
			var returned atomic.Int32
			work := &extStateDeltaTool{function.NewFunctionTool(func(ctx context.Context, _ struct{}) (string, error) {
				if ctx.Err() == nil {
					returned.Add(1)
				}
				return "ok", nil
			}, function.WithName("work"), function.WithDescription("Record completion"))}
			done := make(chan struct{})
			cb := agent.NewCallbacks()
			cb.RegisterAfterAgent(func(context.Context, *agent.AfterAgentArgs) (*agent.AfterAgentResult, error) {
				close(done)
				return nil, nil
			})
			ag := llmagent.New(
				"worker",
				llmagent.WithModel(extParallelThreeCallsModel{}),
				llmagent.WithAgentCallbacks(cb),
				llmagent.WithTools([]tool.Tool{work}),
				llmagent.WithEnableParallelTools(true),
			)
			svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				if c.Event.IsToolResultResponse() {
					id := c.Event.Choices[0].Message.ToolID
					gate.mu.Lock()
					gate.attempts = append(gate.attempts, id)
					fail := id != gate.first && gate.failed == ""
					if fail {
						gate.failed = id
					}
					gate.mu.Unlock()
					if fail {
						if mode == "panic" {
							panic("one failed tool-result append")
						}
						return errors.New("one failed tool-result append")
					}
				}
				return next()
			}))
			defer svc.Close()

			r := runner.NewRunner("app-r11-par", ag, runner.WithSessionService(svc), runner.WithPlugins(gate))
			defer r.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"), agent.WithToolResultEventPerCallEnabled(true))
			require.NoError(t, err)
			for range ch {
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("flow did not finish")
			}

			require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
			require.EqualValues(t, 3, returned.Load())

			sess, err := svc.GetSession(context.Background(), session.Key{AppName: "app-r11-par", UserID: "u", SessionID: "s"})
			require.NoError(t, err)
			var ids, deltas []string
			for _, e := range sess.Events {
				if e.IsToolResultResponse() {
					ids = append(ids, e.Choices[0].Message.ToolID)
				}
			}
			state := sess.SnapshotState()
			for _, id := range []string{"a", "b", "c"} {
				if string(state["done-"+id]) == "yes" {
					deltas = append(deltas, id)
				}
			}
			gate.mu.Lock()
			defer gate.mu.Unlock()
			require.ElementsMatch(t, []string{"a", "b", "c"}, deltas)
			require.NotEmpty(t, gate.failed)
			require.NotContains(t, ids, gate.failed)
			require.Len(t, ids, 2)
		})
	}
}

type extChildDeadlineModel struct {
	name  string
	calls atomic.Int32
}

func (m *extChildDeadlineModel) Info() model.Info { return model.Info{Name: m.name} }

func (m *extChildDeadlineModel) GenerateContent(
	_ context.Context,
	_ *model.Request,
) (<-chan *model.Response, error) {
	c := make(chan *model.Response, 1)
	msg := model.NewAssistantMessage("done")
	if m.calls.Add(1) == 1 {
		msg = model.NewAssistantMessage("")
		msg.ToolCalls = []model.ToolCall{{
			ID:   m.name + "-id",
			Type: "function",
			Function: model.FunctionDefinitionParam{
				Name:      "work-" + m.name,
				Arguments: []byte("{}"),
			},
		}}
	}
	c <- &model.Response{
		Object:  model.ObjectTypeChatCompletion,
		Done:    true,
		Choices: []model.Choice{{Message: msg}},
	}
	close(c)
	return c, nil
}

// TestRunner_AgentToolChildDeadlinePersistsCompletedToolResult verifies that
// when a parent Run stays healthy while a child AgentTool call has a shorter
// independent deadline, and a slow append of the child's tool-call request
// causes the child context to expire before AgentTool appends the already
// completed child tool result, attachSessionAppenderWithDeduper still persists
// the completed child tool result once with a live bounded context.
func TestRunner_AgentToolChildDeadlinePersistsCompletedToolResult(t *testing.T) {
	for _, mode := range []string{"fast", "subdeadline"} {
		t.Run(mode, func(t *testing.T) {
			var completed, delayed atomic.Bool
			var childAttempts, childExpired atomic.Int32

			work := function.NewFunctionTool(func(ctx context.Context, _ struct{}) (string, error) {
				completed.Store(ctx.Err() == nil)
				return "answer", nil
			}, function.WithName("work-child"), function.WithDescription("Child work"))
			child := llmagent.New(
				"child",
				llmagent.WithModel(&extChildDeadlineModel{name: "child"}),
				llmagent.WithTools([]tool.Tool{work}),
			)
			at := agenttool.NewTool(child)
			delegate := function.NewFunctionTool(func(ctx context.Context, _ struct{}) (string, error) {
				subCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
				defer cancel()
				_, err := at.Call(subCtx, []byte("{}"))
				return "delegated", err
			}, function.WithName("work-root"), function.WithDescription("Delegate to child"))
			root := llmagent.New(
				"root",
				llmagent.WithModel(&extChildDeadlineModel{name: "root"}),
				llmagent.WithTools([]tool.Tool{delegate}),
			)

			svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				e := c.Event
				if e.IsToolCallResponse() &&
					len(e.Choices) > 0 &&
					len(e.Choices[0].Message.ToolCalls) > 0 &&
					e.Choices[0].Message.ToolCalls[0].ID == "child-id" &&
					mode == "subdeadline" {
					err := next()
					<-c.Context.Done()
					delayed.Store(errors.Is(c.Context.Err(), context.DeadlineExceeded))
					return err
				}
				if e.IsToolResultResponse() &&
					len(e.Choices) > 0 &&
					e.Choices[0].Message.ToolID == "child-id" {
					childAttempts.Add(1)
					if c.Context.Err() != nil {
						childExpired.Add(1)
						return c.Context.Err()
					}
				}
				return next()
			}))
			defer svc.Close()

			r := runner.NewRunner("app-r12-child", root, runner.WithSessionService(svc))
			defer r.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
			require.NoError(t, err)
			for range ch {
			}
			require.NoError(t, ctx.Err())

			sess, err := svc.GetSession(ctx, session.Key{
				AppName:   "app-r12-child",
				UserID:    "u",
				SessionID: "s",
			})
			require.NoError(t, err)

			stored := map[string]int{}
			for _, e := range sess.GetEvents() {
				if e.IsToolResultResponse() && len(e.Choices) > 0 {
					stored[e.Choices[0].Message.ToolID]++
				}
			}
			require.Equal(t, mode == "subdeadline", delayed.Load())
			require.True(t, completed.Load())
			require.EqualValues(t, 1, childAttempts.Load())
			require.Zero(t, childExpired.Load())
			require.Equal(t, 1, stored["root-id"])
			require.Equal(t, 1, stored["child-id"])
		})
	}
}

type extPostCommitSummaryPanicService struct {
	session.Service
	panicked atomic.Bool
}

func (s *extPostCommitSummaryPanicService) EnqueueSummaryJob(
	_ context.Context,
	sess *session.Session,
	_ string,
	_ bool,
) error {
	for _, e := range sess.GetEvents() {
		if e.ID == "retry" && s.panicked.CompareAndSwap(false, true) {
			panic("summary enqueue after successful append")
		}
	}
	return nil
}

// TestRunner_DrainPostCommitSummaryPanicDoesNotDuplicate verifies that once
// AppendEvent returns nil inside handleEventPersistenceOnceWithKey, a panic in
// subsequent EnqueueSummaryJob does not clear the deduper record, so a
// redelivered duplicate tool result in deadline drain is not persisted twice.
func TestRunner_DrainPostCommitSummaryPanicDoesNotDuplicate(t *testing.T) {
	var retrySuccesses atomic.Int32
	svc := &extPostCommitSummaryPanicService{
		Service: inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
			err := next()
			if c.Event.ID == "retry" && err == nil {
				retrySuccesses.Add(1)
			}
			return err
		})),
	}
	defer svc.Close()

	plug := &extPersistPlugin{
		name: "gate",
		fn: func(ctx context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e.ID == "gate" {
				<-ctx.Done()
			}
			return e, nil
		},
	}

	results := runDirectBufferedSourceAtDeadline(
		t,
		[]string{"gate", "retry", "retry", "tail"},
		svc,
		plug,
		false,
	)
	var ids []string
	for _, e := range results {
		ids = append(ids, e.ID)
	}
	require.True(t, svc.panicked.Load())
	require.Equal(t, []string{"gate", "retry", "tail"}, ids)
	require.EqualValues(t, 1, retrySuccesses.Load())
}

type extEmptyToolCallIDModel struct {
	toolID string
	turns  atomic.Int32
}

func (m *extEmptyToolCallIDModel) Info() model.Info { return model.Info{Name: "r14-empty-tid"} }

func (m *extEmptyToolCallIDModel) GenerateContent(
	_ context.Context,
	_ *model.Request,
) (<-chan *model.Response, error) {
	c := make(chan *model.Response, 1)
	msg := model.NewAssistantMessage("done")
	if m.turns.Add(1) == 1 {
		msg = model.NewAssistantMessage("")
		msg.ToolCalls = []model.ToolCall{{
			Type: "function",
			ID:   m.toolID,
			Function: model.FunctionDefinitionParam{
				Name:      "work",
				Arguments: []byte("{}"),
			},
		}}
	}
	c <- &model.Response{
		Object:  model.ObjectTypeChatCompletion,
		Done:    true,
		Choices: []model.Choice{{Message: msg}},
	}
	close(c)
	return c, nil
}

func isExtToolResultEvent(e *event.Event) bool {
	return e != nil &&
		e.Response != nil &&
		e.Object == model.ObjectTypeToolResponse &&
		!e.IsPartial &&
		len(e.Choices) > 0 &&
		e.Choices[0].Message.Role == model.RoleTool
}

type extEmptyToolCallIDPlugin struct{ mode string }

func (p extEmptyToolCallIDPlugin) Name() string { return "r14-plugin" }

func (p extEmptyToolCallIDPlugin) Register(r *plugin.Registry) {
	r.OnEvent(func(ctx context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
		if p.mode == "buffered" && e.IsToolCallResponse() {
			<-ctx.Done()
		}
		if isExtToolResultEvent(e) {
			switch p.mode {
			case "deadline":
				<-ctx.Done()
			case "rewrite":
				e.ID = "public-result"
			}
		}
		return e, nil
	})
}

// TestRunner_EmptyToolCallIDToolResultPersistenceAndNotice verifies that
// complete tool results whose provider omitted ToolCall.ID (ToolID == "") still
// receive full deadline drain, in-flight OnEvent deadline persistence, and
// original-ID completion notice behavior identical to non-empty ToolCall.ID.
func TestRunner_EmptyToolCallIDToolResultPersistenceAndNotice(t *testing.T) {
	for _, id := range []string{"call-1", ""} {
		for _, mode := range []string{"normal", "deadline", "rewrite", "buffered"} {
			t.Run("id="+id+"/"+mode, func(t *testing.T) {
				var finished, expired atomic.Int32
				work := function.NewFunctionTool(func(ctx context.Context, _ struct{}) (string, error) {
					if ctx.Err() == nil {
						finished.Add(1)
					}
					return "answer", nil
				}, function.WithName("work"), function.WithDescription("Work tool"))
				m := &extEmptyToolCallIDModel{toolID: id}
				a := llmagent.New("child", llmagent.WithModel(m), llmagent.WithTools([]tool.Tool{work}))
				svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
					if isExtToolResultEvent(c.Event) && c.Context.Err() != nil {
						expired.Add(1)
						return c.Context.Err()
					}
					return next()
				}))
				defer svc.Close()

				r := runner.NewRunner(
					"app-r14",
					a,
					runner.WithSessionService(svc),
					runner.WithPlugins(extEmptyToolCallIDPlugin{mode: mode}),
				)
				defer r.Close()

				ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
				defer cancel()
				ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
				require.NoError(t, err)
				for range ch {
				}

				sess, err := svc.GetSession(context.Background(), session.Key{
					AppName:   "app-r14",
					UserID:    "u",
					SessionID: "s",
				})
				require.NoError(t, err)
				results := 0
				for _, e := range sess.GetEvents() {
					if isExtToolResultEvent(&e) {
						results++
					}
				}
				require.EqualValues(t, 1, finished.Load())
				require.Zero(t, expired.Load())
				require.Equal(t, 1, results)
				if mode != "deadline" && mode != "buffered" {
					require.EqualValues(t, 2, m.turns.Load())
					require.NoError(t, ctx.Err())
				}
			})
		}
	}
}
