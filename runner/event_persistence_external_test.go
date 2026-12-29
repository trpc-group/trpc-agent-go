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
