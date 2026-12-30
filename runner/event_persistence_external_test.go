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

// TestRunner_EarlierAgentDeadlineForwardsRedactedSnapshotToClient verifies that
// when an agent sub-deadline persists a redacted tool result via fallback before
// an outer still-live Runner consumes the queued event, Runner still forwards
// the redacted snapshot (including any plugin-rewritten ID) to clients rather
// than leaking the raw pre-plugin event.
func TestRunner_EarlierAgentDeadlineForwardsRedactedSnapshotToClient(t *testing.T) {
	toolDone := make(chan struct{})
	work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		defer close(toolDone)
		return "secret-tool-output", nil
	}, function.WithName("work"))

	mdl := &extPersistModel{
		name: "earlier-agent-deadline",
		generate: func(_ context.Context, call int, _ *model.Request) (<-chan *model.Response, error) {
			ch := make(chan *model.Response, 2)
			if call == 1 {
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

	ready := make(chan struct{})
	plug := &extPersistPlugin{
		name: "redact-and-rewrite-id",
		fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e != nil && e.IsToolCallResponse() {
				select {
				case <-ready:
				case <-time.After(time.Second):
				}
			}
			if e != nil && e.IsToolResultResponse() {
				pluginCalls.Add(1)
				e.Choices[0].Message.Content = "[redacted]"
				e.ID = "public-id"
			}
			return e, nil
		},
	}

	cb := agent.NewCallbacks()
	cb.RegisterBeforeAgent(func(ctx context.Context, _ *agent.BeforeAgentArgs) (*agent.BeforeAgentResult, error) {
		subctx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
		t.Cleanup(cancel)
		return &agent.BeforeAgentResult{Context: subctx}, nil
	})
	ag := llmagent.New(
		"agent",
		llmagent.WithModel(mdl),
		llmagent.WithTools([]tool.Tool{work}),
		llmagent.WithAgentCallbacks(cb),
	)
	r := runner.NewRunner("app-earlier-dl", ag, runner.WithSessionService(svc), runner.WithPlugins(plug))
	defer r.Close()

	runCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ch, err := r.Run(runCtx, "u1", "s1", model.NewUserMessage("go"))
	require.NoError(t, err)

	select {
	case <-toolDone:
	case <-runCtx.Done():
		t.Fatal("tool did not finish")
	}
	// Wait until fallback has persisted under the shorter agent deadline,
	// then release Runner to consume the queued tool result while runCtx is live.
	require.Eventually(t, func() bool {
		return appendCalls.Load() == 1
	}, 2*time.Second, 10*time.Millisecond)
	close(ready)

	var (
		clientBody string
		clientID   string
	)
	for ev := range ch {
		if ev.IsToolResultResponse() {
			clientBody = ev.Choices[0].Message.Content
			clientID = ev.ID
		}
	}
	require.Equal(t, "[redacted]", clientBody, "client must receive redacted snapshot, never raw pre-plugin output")
	require.Equal(t, "public-id", clientID, "client must receive plugin-rewritten public ID")
	require.EqualValues(t, 1, pluginCalls.Load(), "OnEvent must run exactly once")
	require.EqualValues(t, 1, appendCalls.Load(), "tool result must be persisted exactly once")
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, "[redacted]", savedBody)
}

// TestRunner_OnEventReplacementEventHandsOffAtDeadline verifies that when an
// OnEvent plugin returns a fresh replacement event (whose RequiresCompletion
// defaults to false), Runner still recognizes the original event's completion
// semantics and hands off cleanly to the bounded deadline fallback.
func TestRunner_OnEventReplacementEventHandsOffAtDeadline(t *testing.T) {
	work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		return "raw-sensitive", nil
	}, function.WithName("work"))

	mdl := &extPersistModel{
		name: "replacement-plugin-dl",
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

	runCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()

	var (
		pluginCalls atomic.Int32
		appendCalls atomic.Int32
		mu          sync.Mutex
		savedEvent  *event.Event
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
				<-runCtx.Done()
				replaced := event.NewResponseEvent(e.InvocationID, e.Author, e.Response.Clone())
				replaced.ID = "public-rewritten-id"
				replaced.Choices[0].Message.Content = "masked-replacement"
				return replaced, nil
			}
			return e, nil
		},
	}

	ag := llmagent.New("agent", llmagent.WithModel(mdl), llmagent.WithTools([]tool.Tool{work}))
	r := runner.NewRunner("app-replacement-dl", ag, runner.WithSessionService(svc), runner.WithPlugins(plug))
	defer r.Close()

	ch, err := r.Run(runCtx, "u1", "s1", model.NewUserMessage("go"))
	require.NoError(t, err)
	for range ch {
	}

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return savedEvent != nil
	}, 2*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 1, pluginCalls.Load(), "in-flight OnEvent must execute only once")
	require.EqualValues(t, 1, appendCalls.Load(), "AppendEvent must execute only once with live fallback ctx")
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, "public-rewritten-id", savedEvent.ID)
	require.Equal(t, "masked-replacement", savedEvent.Choices[0].Message.Content)
}

// TestRunner_AgentToolSubInvocationDoesNotDoubleAppendAtDeadline verifies that
// AgentTool child invocations sharing Runner's appender do not double-write a
// tool result when the child's normal appender write completes across a subctx
// deadline while the legacy notice wait times out.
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
			n := calls.Add(1)
			if n == 1 {
				if err := next(); err != nil {
					return err
				}
				<-ctx.Done()
				time.Sleep(50 * time.Millisecond)
				return nil
			}
			return next()
		},
	}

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

	worker := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
		return "answer", nil
	}, function.WithName("work-child"))
	child := llmagent.New("child", llmagent.WithModel(makeModel("child")), llmagent.WithTools([]tool.Tool{worker}))
	at := agenttool.NewTool(child)
	delegate := function.NewFunctionTool(func(ctx context.Context, _ struct{}) (string, error) {
		subctx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
		defer cancel()
		_, err := at.Call(subctx, []byte("{}"))
		return "delegated", err
	}, function.WithName("work-root"))
	root := llmagent.New("root", llmagent.WithModel(makeModel("root")), llmagent.WithTools([]tool.Tool{delegate}))

	r := runner.NewRunner("app-agenttool-dedup", root, runner.WithSessionService(svc))
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("go"))
	require.NoError(t, err)
	for range ch {
	}
	require.EqualValues(t, 1, calls.Load(), "AgentTool child tool result must be appended at most once")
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

func extSingleToolAgent(t *testing.T, subTimeout time.Duration) *llmagent.LLMAgent {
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

// TestRunner_AgentToolFallbackPreservesChildInvocationForPlugins verifies that
// when an AgentTool child tool completes after its own sub-deadline, the
// coordinated deadline fallback passes the child Invocation (not root Runner's)
// to OnEvent plugins so agent-scoped redaction and auditing still apply.
func TestRunner_AgentToolFallbackPreservesChildInvocationForPlugins(t *testing.T) {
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
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond)
		return "answer", nil
	}, function.WithName("work-child"))
	child := llmagent.New("child", llmagent.WithModel(makeModel("child")), llmagent.WithTools([]tool.Tool{worker}))
	at := agenttool.NewTool(child)
	delegate := function.NewFunctionTool(func(ctx context.Context, _ struct{}) (string, error) {
		subctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		_, err := at.Call(subctx, []byte("{}"))
		return "delegated", err
	}, function.WithName("work-root"))
	root := llmagent.New("root", llmagent.WithModel(makeModel("root")), llmagent.WithTools([]tool.Tool{delegate}))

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

	r := runner.NewRunner("app-child-inv", root, runner.WithSessionService(svc), runner.WithPlugins(plug))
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

// TestRunner_FallbackOwnsSlowPluginPersistsWithFreshBudget verifies that when
// deadline fallback owns a slow OnEvent plugin that exceeds the initial 1s
// fallback budget, storage AppendEvent still receives a fresh bounded context
// and persists once without poisoning fallbackAttempted.
func TestRunner_FallbackOwnsSlowPluginPersistsWithFreshBudget(t *testing.T) {
	var calls, expired, stored atomic.Int32
	attempted := make(chan struct{})
	svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
		if !c.Event.IsToolResultResponse() {
			return next()
		}
		if calls.Add(1) == 1 {
			defer close(attempted)
		}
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
			if e.IsToolCallResponse() {
				select {
				case <-attempted:
				case <-time.After(1600 * time.Millisecond):
				}
			}
			if e.IsToolResultResponse() {
				time.Sleep(1100 * time.Millisecond)
				e.Choices[0].Message.Content = "masked"
			}
			return e, nil
		},
	}

	r := runner.NewRunner("app-slow-fb", extSingleToolAgent(t, 150*time.Millisecond), runner.WithSessionService(svc), runner.WithPlugins(plug))
	defer r.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
	require.NoError(t, err)
	var seen string
	for e := range ch {
		if e.IsToolResultResponse() {
			seen = e.Choices[0].Message.Content
		}
	}
	require.NoError(t, ctx.Err())
	require.Equal(t, "masked", seen)
	require.Zero(t, expired.Load())
	require.EqualValues(t, 1, calls.Load())
	require.EqualValues(t, 1, stored.Load())
	require.Len(t, extToolHistory(t, svc, "app-slow-fb", "u", "s", "call"), 1)
}

// TestRunner_DeadlineRoutingMetadataConsistentAcrossFlowAndRunner verifies that
// Flow's deadline fallback and Runner's deadline handoff restore identical
// routing metadata (such as FilterKey) when OnEvent returns a replacement event.
func TestRunner_DeadlineRoutingMetadataConsistentAcrossFlowAndRunner(t *testing.T) {
	for _, owner := range []string{"flow", "runner"} {
		t.Run(owner, func(t *testing.T) {
			var (
				mu       sync.Mutex
				original string
			)
			svc := inmemory.NewSessionService()
			defer svc.Close()
			signal := make(chan struct{})
			plug := &extPersistPlugin{
				name: "replace-routing",
				fn: func(ctx context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if e.IsToolCallResponse() && owner == "flow" {
						select {
						case <-signal:
							time.Sleep(40 * time.Millisecond)
						case <-time.After(600 * time.Millisecond):
						}
					}
					if e.IsToolResultResponse() {
						mu.Lock()
						original = e.FilterKey
						mu.Unlock()
						if owner == "runner" {
							<-ctx.Done()
							time.Sleep(1100 * time.Millisecond)
						} else {
							select {
							case <-signal:
							default:
								close(signal)
							}
						}
						replacement := event.NewResponseEvent(e.InvocationID, e.Author, e.Response.Clone())
						replacement.FilterKey = "other-branch"
						return replacement, nil
					}
					return e, nil
				},
			}

			sub, outer := time.Duration(0), 150*time.Millisecond
			if owner == "flow" {
				sub, outer = 150*time.Millisecond, 3*time.Second
			}
			r := runner.NewRunner("app-routing", extSingleToolAgent(t, sub), runner.WithSessionService(svc), runner.WithPlugins(plug))
			defer r.Close()

			ctx, cancel := context.WithTimeout(context.Background(), outer)
			defer cancel()
			ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("go"))
			require.NoError(t, err)
			for range ch {
			}

			events := extToolHistory(t, svc, "app-routing", "u", "s", "call")
			require.Len(t, events, 1)
			mu.Lock()
			defer mu.Unlock()
			require.NotEmpty(t, original)
			require.Equal(t, original, events[0].FilterKey)
		})
	}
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

// TestRunner_PublicNotifyCompletionUnblocksCustomWrapper verifies that the
// two-phase Receipt tracker remains compatible with the public
// Invocation.NotifyCompletion protocol when a custom Agent wrapper consumes and
// persists tool results locally (with or without a Run deadline).
func TestRunner_PublicNotifyCompletionUnblocksCustomWrapper(t *testing.T) {
	for _, mode := range []string{"forward", "local-deadline", "local-no-deadline"} {
		t.Run(mode, func(t *testing.T) {
			svc := inmemory.NewSessionService()
			defer svc.Close()

			var ag agent.Agent = extSingleToolAgent(t, 0)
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

// TestRunner_RedeliveredPersistedEventNeverExposesUnhookedContent verifies that
// redelivering an already-persisted logical tool-result event neither re-runs
// OnEvent to fabricate a new unpersisted public ID nor forwards content that
// bypassed AppendEventHook redaction.
func TestRunner_RedeliveredPersistedEventNeverExposesUnhookedContent(t *testing.T) {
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

	r := runner.NewRunner("app-r4-redeliver", &extRedeliveryAgent{extSingleToolAgent(t, 0)}, runner.WithSessionService(svc), runner.WithPlugins(plug))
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
	require.EqualValues(t, 1, pluginCalls.Load())
	require.EqualValues(t, 1, writes.Load())
	require.Equal(t, []string{"public-1/masked"}, stored)
	require.Equal(t, []string{"public-1/masked"}, client)
}
