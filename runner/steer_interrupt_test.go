//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc.group/trpc-go/trpc-agent-go/runner
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	sessionhook "trpc.group/trpc-go/trpc-agent-go/internal/session/hook"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/receipt"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/steer"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type interruptTestModel struct {
	mu       sync.Mutex
	requests [][]model.Message
	generate func(context.Context, int) model.Seq[*model.Response]
}

func (m *interruptTestModel) Info() model.Info { return model.Info{Name: "interrupt-test"} }

func (m *interruptTestModel) sequence(ctx context.Context, req *model.Request) model.Seq[*model.Response] {
	m.mu.Lock()
	m.requests = append(m.requests, append([]model.Message(nil), req.Messages...))
	n := len(m.requests)
	m.mu.Unlock()
	return m.generate(ctx, n)
}

func (m *interruptTestModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	seq := m.sequence(ctx, req)
	out := make(chan *model.Response)
	go func() {
		defer close(out)
		seq(func(r *model.Response) bool {
			select {
			case out <- r:
				return true
			case <-ctx.Done():
				return false
			}
		})
	}()
	return out, nil
}

func (m *interruptTestModel) snapshot() [][]model.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([][]model.Message(nil), m.requests...)
}

type interruptIterModel struct{ *interruptTestModel }

func (m interruptIterModel) GenerateContentIter(
	ctx context.Context,
	req *model.Request,
) (model.Seq[*model.Response], error) {
	return m.sequence(ctx, req), nil
}

func interruptFinal(id, text string) *model.Response {
	return &model.Response{
		ID:      id,
		Done:    true,
		Choices: []model.Choice{{Message: model.NewAssistantMessage(text)}},
	}
}

func interruptPartial(id, text string) *model.Response {
	return &model.Response{
		ID:        id,
		IsPartial: true,
		Choices:   []model.Choice{{Delta: model.NewAssistantMessage(text)}},
	}
}

func interruptRead(
	t *testing.T,
	ctx context.Context,
	ch <-chan *event.Event,
	hook func(*event.Event),
) []*event.Event {
	t.Helper()
	var events []*event.Event
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				return events
			}
			events = append(events, e)
			if hook != nil {
				hook(e)
			}
		case <-ctx.Done():
			t.Fatal("run did not complete", ctx.Err())
			return nil
		}
	}
}

func interruptUsers(messages []model.Message) []string {
	var out []string
	for _, m := range messages {
		if m.Role == model.RoleUser {
			out = append(out, m.Content)
		}
	}
	return out
}

func interruptCount(events []*event.Event, object string) int {
	n := 0
	for _, e := range events {
		if e.Response != nil && e.Object == object {
			n++
		}
	}
	return n
}

func TestRunner_InterruptUserMessage(t *testing.T) {
	for _, iter := range []bool{false, true} {
		for _, partial := range []bool{false, true} {
			for _, persist := range []bool{false, true} {
				iter, partial, persist := iter, partial, persist
				t.Run(fmt.Sprintf("iter=%v/partial=%v/persist=%v", iter, partial, persist), func(t *testing.T) {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					started := make(chan struct{})
					stopped := make(chan struct{})
					m := &interruptTestModel{}
					m.generate = func(ctx context.Context, n int) model.Seq[*model.Response] {
						return func(yield func(*model.Response) bool) {
							if n == 1 {
								if partial && !yield(interruptPartial("old", "unfinished")) {
									close(stopped)
									return
								}
								close(started)
								<-ctx.Done()
								close(stopped)
								// A provider can race cancellation with a final buffered response.
								yield(interruptFinal("old", "stale"))
								return
							}
							yield(interruptFinal("new", "answer"))
						}
					}
					var provider model.Model = m
					if iter {
						provider = interruptIterModel{m}
					}
					sessSvc := sessioninmemory.NewSessionService()
					r := NewRunner(
						"interrupt",
						llmagent.New("agent", llmagent.WithModel(provider), llmagent.WithInterruptOnUserMessage(true)),
						WithSessionService(sessSvc),
						WithPersistInterruptedAssistant(persist),
					)
					defer r.Close()
					ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
					require.NoError(t, err)
					if !partial {
						select {
						case <-started:
						case <-ctx.Done():
							t.Fatal(ctx.Err())
						}
						require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
					}
					sent := false
					events := interruptRead(t, ctx, ch, func(e *event.Event) {
						if partial && !sent && e.Response != nil && e.IsPartial {
							sent = true
							require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
						}
					})
					select {
					case <-stopped:
					case <-ctx.Done():
						t.Fatal("provider not stopped")
					}
					require.Len(t, m.snapshot(), 2)
					require.Equal(t, []string{"Q1", "Q2"}, interruptUsers(m.snapshot()[1]))
					require.Equal(t, 1, interruptCount(events, model.ObjectTypeModelInterrupted))
					require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
					var invocationID string
					seenMarker := false
					for _, e := range events {
						require.Nil(t, e.Error)
						require.Equal(t, "req", e.RequestID)
						if invocationID == "" {
							invocationID = e.InvocationID
						}
						require.Equal(t, invocationID, e.InvocationID)
						// Persisting the interrupted draft must not leak a fake Done=true
						// assistant event before model.interrupted on the public stream.
						if !seenMarker && e.Response != nil && !e.IsPartial && e.Done && !e.IsRunnerCompletion() {
							t.Fatalf("unexpected non-partial done event before model.interrupted: %+v", e.Response)
						}
						if e.Object == model.ObjectTypeModelInterrupted {
							seenMarker = true
							require.False(t, e.Done)
							require.Empty(t, e.Choices)
							if partial {
								require.Equal(t, "old", e.Response.ID)
							}
							continue
						}
						if seenMarker && e.Response != nil {
							require.NotEqual(t, "old", e.Response.ID)
						}
					}
					foundDraft := false
					for _, msg := range m.snapshot()[1] {
						if msg.Role == model.RoleAssistant && strings.Contains(msg.Content, "unfinished") {
							foundDraft = true
						}
					}
					require.Equal(t, partial && persist, foundDraft)
					if partial && persist {
						sess, getErr := sessSvc.GetSession(ctx, session.Key{AppName: "interrupt", UserID: "user", SessionID: "session"})
						require.NoError(t, getErr)
						sawReason := false
						for _, evt := range sess.Events {
							meta, ok, extErr := event.GetExtension[interruptedAssistantMetadata](&evt, interruptedAssistantExtensionKey)
							if extErr == nil && ok && meta.Reason == interruptedAssistantReasonUserInput {
								sawReason = true
							}
						}
						require.True(t, sawReason, "persisted draft must carry reason=user_input metadata")
					}
					require.ErrorIs(t, EnqueueUserMessage(r, "req", model.NewUserMessage("late")), ErrRunNotFound)
				})
			}
		}
	}
}

func TestRunner_InterruptPartialAccumulatorIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m := &interruptTestModel{}
	m.generate = func(ctx context.Context, n int) model.Seq[*model.Response] {
		return func(yield func(*model.Response) bool) {
			if n <= 2 {
				yield(interruptPartial(fmt.Sprint(n), fmt.Sprintf("partial-%d", n)))
				<-ctx.Done()
				return
			}
			yield(interruptFinal("final", "done"))
		}
	}
	r := NewRunner(
		"partials",
		llmagent.New("agent", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)),
		WithPersistInterruptedAssistant(true),
	)
	defer r.Close()
	ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
	require.NoError(t, err)
	events := interruptRead(t, ctx, ch, func(e *event.Event) {
		if e.Response != nil && e.IsPartial {
			require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("next-"+e.Response.ID)))
		}
	})
	require.Equal(t, 2, interruptCount(events, model.ObjectTypeModelInterrupted))
	require.Len(t, m.snapshot(), 3)
	var assistant []string
	for _, msg := range m.snapshot()[2] {
		if msg.Role == model.RoleAssistant {
			assistant = append(assistant, msg.Content)
		}
	}
	require.Equal(t, []string{"partial-1", "partial-2"}, assistant)
}

type interruptFailSession struct {
	session.Service
	failure error
}

func (s interruptFailSession) AppendEvent(
	ctx context.Context,
	sess *session.Session,
	e *event.Event,
	opts ...session.Option,
) error {
	if e.IsUserMessage() && len(e.Choices) > 0 && e.Choices[0].Message.Content == "Q2" {
		return s.failure
	}
	return s.Service.AppendEvent(ctx, sess, e, opts...)
}

func TestRunner_InterruptUserMessagePersistenceFailures(t *testing.T) {
	for _, failure := range []string{"append", "plugin_error", "plugin_filter"} {
		failure := failure
		t.Run(failure, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			m := &interruptTestModel{}
			m.generate = func(ctx context.Context, n int) model.Seq[*model.Response] {
				return func(yield func(*model.Response) bool) {
					if n == 1 {
						yield(interruptPartial("old", "text"))
						<-ctx.Done()
						return
					}
					yield(interruptFinal("new", "must not happen"))
				}
			}
			cause := errors.New("storage unavailable")
			opts := []Option{}
			if failure == "append" {
				opts = append(opts, WithSessionService(interruptFailSession{
					Service: sessioninmemory.NewSessionService(),
					failure: cause,
				}))
			} else {
				p := &testPlugin{name: "reject-input", reg: func(reg *plugin.Registry) {
					reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
						if e.IsUserMessage() && len(e.Choices) > 0 && e.Choices[0].Message.Content == "Q2" {
							if failure == "plugin_error" {
								return nil, cause
							}
							e.Response.Choices = nil
						}
						return e, nil
					})
				}}
				opts = append(opts, WithPlugins(p))
			}
			r := NewRunner(
				"failure",
				llmagent.New("agent", llmagent.WithModel(m), llmagent.WithInterruptOnUserMessage(true)),
				opts...,
			)
			defer r.Close()
			ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
			require.NoError(t, err)
			sent := false
			events := interruptRead(t, ctx, ch, func(e *event.Event) {
				if e.Response != nil && e.IsPartial && !sent {
					sent = true
					require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
				}
			})
			require.Len(t, m.snapshot(), 1)
			observedError := false
			for _, e := range events {
				if e.Error != nil {
					observedError = true
				}
				require.False(t, e.IsUserMessage(), "failed consumption must not be visible")
			}
			require.True(t, observedError)
			require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
		})
	}
}

func TestRunner_InterruptUserMessageTerminalConditions(t *testing.T) {
	for _, terminal := range []string{"cancel", "deadline", "budget", "model_error", "callback_error"} {
		terminal := terminal
		t.Run(terminal, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			m := &interruptTestModel{}
			m.generate = func(ctx context.Context, n int) model.Seq[*model.Response] {
				return func(yield func(*model.Response) bool) {
					if n == 1 {
						yield(interruptPartial("old", "text"))
						<-ctx.Done()
						return
					}
					if terminal == "model_error" {
						yield(&model.Response{
							Done:  true,
							Error: &model.ResponseError{Type: model.ErrorTypeFlowError, Message: "real failure"},
						})
						return
					}
					<-ctx.Done()
				}
			}
			callbacks := model.NewCallbacks()
			calls := 0
			callbacks.RegisterBeforeModel(func(context.Context, *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
				calls++
				if calls == 2 && terminal == "callback_error" {
					return nil, errors.New("real callback failure")
				}
				return nil, nil
			})
			opts := []llmagent.Option{
				llmagent.WithModel(m),
				llmagent.WithInterruptOnUserMessage(true),
				llmagent.WithModelCallbacks(callbacks),
			}
			if terminal == "budget" {
				opts = append(opts, llmagent.WithMaxLLMCalls(1))
			}
			r := NewRunner("terminal", llmagent.New("agent", opts...))
			defer r.Close()
			runCtx := ctx
			var expire context.CancelFunc
			if terminal == "deadline" {
				runCtx, expire = context.WithDeadline(ctx, time.Now().Add(200*time.Millisecond))
				defer expire()
			}
			ch, err := r.Run(runCtx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
			require.NoError(t, err)
			sent := false
			events := interruptRead(t, ctx, ch, func(e *event.Event) {
				if e.Response != nil && e.IsPartial && !sent {
					sent = true
					require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
					if terminal == "cancel" {
						require.True(t, r.(ManagedRunner).Cancel("req"))
					}
				}
			})
			require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
			require.LessOrEqual(t, len(m.snapshot()), 2)
			if terminal == "budget" || terminal == "callback_error" {
				require.Len(t, m.snapshot(), 1)
			}
			if terminal == "model_error" || terminal == "callback_error" {
				found := false
				for _, e := range events {
					if e.Error != nil && strings.Contains(e.Error.Message, "real") {
						found = true
					}
				}
				require.True(t, found)
			}
		})
	}
}

func TestRunner_InterruptModelRequestCancellation(t *testing.T) {
	for _, mode := range []struct{ iter, deadline bool }{{false, false}, {false, true}, {true, false}, {true, true}} {
		mode := mode
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			var cancelRequest context.CancelFunc
			callbacks := model.NewCallbacks()
			callbacks.RegisterBeforeModel(func(ctx context.Context, _ *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
				var requestCtx context.Context
				if mode.deadline {
					requestCtx, cancelRequest = context.WithTimeout(ctx, 20*time.Millisecond)
				} else {
					requestCtx, cancelRequest = context.WithCancel(ctx)
				}
				t.Cleanup(cancelRequest)
				return &model.BeforeModelResult{Context: requestCtx}, nil
			})
			m := &interruptTestModel{generate: func(ctx context.Context, _ int) model.Seq[*model.Response] {
				return func(func(*model.Response) bool) {
					if !mode.deadline {
						cancelRequest()
					}
					<-ctx.Done()
				}
			}}
			var provider model.Model = m
			if mode.iter {
				provider = interruptIterModel{m}
			}
			r := NewRunner(
				"deadline",
				llmagent.New("agent", llmagent.WithModel(provider), llmagent.WithModelCallbacks(callbacks), llmagent.WithInterruptOnUserMessage(true)),
			)
			defer r.Close()
			ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"))
			require.NoError(t, err)
			events := interruptRead(t, ctx, ch, nil)
			require.NoError(t, ctx.Err())
			require.Len(t, m.snapshot(), 1)
			require.Zero(t, interruptCount(events, model.ObjectTypeModelInterrupted))
			found := false
			for _, evt := range events {
				if evt.Error != nil {
					want := context.Canceled
					if mode.deadline {
						want = context.DeadlineExceeded
					}
					require.Contains(t, evt.Error.Message, want.Error())
					found = true
				}
			}
			require.True(t, found, "request cancellation must not become successful completion")
		})
	}
}

func TestRunner_InterruptAfterModelCancellation(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		enabled := enabled
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			calls := 0
			tl := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
				calls++
				return "unexpected", nil
			}, function.WithName("work"))
			callbacks := model.NewCallbacks()
			callbacks.RegisterAfterModel(func(ctx context.Context, _ *model.AfterModelArgs) (*model.AfterModelResult, error) {
				ctx, cancel := context.WithCancel(ctx)
				cancel()
				return &model.AfterModelResult{Context: ctx}, nil
			})
			m := &interruptTestModel{generate: func(context.Context, int) model.Seq[*model.Response] {
				return func(yield func(*model.Response) bool) {
					resp := interruptFinal("batch", "")
					resp.Choices[0].Message.ToolCalls = []model.ToolCall{{
						ID:       "A",
						Type:     "function",
						Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
					}}
					yield(resp)
				}
			}}
			r := NewRunner(
				"callback-cancel",
				llmagent.New("agent", llmagent.WithModel(m), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithModelCallbacks(callbacks), llmagent.WithInterruptOnUserMessage(enabled)),
			)
			defer r.Close()
			ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"))
			require.NoError(t, err)
			events := interruptRead(t, ctx, ch, nil)
			require.Zero(t, calls)
			require.Len(t, m.snapshot(), 1)
			require.Zero(t, interruptCount(events, model.ObjectTypeModelInterrupted))
			if enabled {
				for _, evt := range events {
					require.False(t, evt.IsToolCallResponse(), "a cancelled callback must not publish tool calls")
				}
			}
		})
	}
}

func TestRunner_InterruptMessagesStreamOrdering(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	m := &interruptTestModel{generate: func(ctx context.Context, n int) model.Seq[*model.Response] {
		return func(yield func(*model.Response) bool) {
			if n == 1 {
				resp := interruptPartial("old", "text")
				resp.Object = model.ObjectTypeChatCompletionChunk
				yield(resp)
				<-ctx.Done()
				return
			}
			resp := interruptFinal("new", "done")
			resp.Object = model.ObjectTypeChatCompletion
			yield(resp)
		}
	}}
	r := NewRunner("filter", llmagent.New("agent", llmagent.WithModel(m), llmagent.WithInterruptOnUserMessage(true)))
	defer r.Close()
	ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"), agent.WithStreamMode(agent.StreamModeMessages))
	require.NoError(t, err)
	var objects []string
	interruptRead(t, ctx, ch, func(evt *event.Event) {
		if evt.Response == nil {
			return
		}
		objects = append(objects, evt.Object)
		if evt.IsPartial {
			require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
		}
	})
	require.Equal(t, []string{
		model.ObjectTypeChatCompletionChunk,
		model.ObjectTypeModelInterrupted,
		model.ObjectTypeChatCompletion,
		model.ObjectTypeRunnerCompletion,
	}, objects)
}

func TestRunner_InterruptPluginFailureStopsStalledModel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stopped := make(chan struct{})
	m := &interruptTestModel{generate: func(ctx context.Context, _ int) model.Seq[*model.Response] {
		return func(yield func(*model.Response) bool) {
			defer close(stopped)
			yield(interruptPartial("old", "text"))
			<-ctx.Done()
		}
	}}
	p := &testPlugin{name: "reject-partial", reg: func(reg *plugin.Registry) {
		reg.OnEvent(func(_ context.Context, _ *agent.Invocation, evt *event.Event) (*event.Event, error) {
			if evt.IsPartial {
				return nil, errors.New("partial plugin failure")
			}
			return evt, nil
		})
	}}
	r := NewRunner("plugin-failure", llmagent.New("agent", llmagent.WithModel(m), llmagent.WithInterruptOnUserMessage(true)), WithPlugins(p))
	defer r.Close()
	ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"))
	require.NoError(t, err)
	events := interruptRead(t, ctx, ch, nil)
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("provider was not cancelled")
	}
	require.NoError(t, ctx.Err())
	require.Len(t, m.snapshot(), 1)
	require.Zero(t, interruptCount(events, model.ObjectTypeModelInterrupted))
	found := false
	for _, evt := range events {
		if evt.Error != nil {
			require.Contains(t, evt.Error.Message, "partial plugin failure")
			found = true
		}
	}
	require.True(t, found)
}

func TestRunner_InterruptMetadataReceipt(t *testing.T) {
	for _, iter := range []bool{false, true} {
		iter := iter
		t.Run(fmt.Sprintf("iter=%t", iter), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			modelStopped := make(chan struct{})
			m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
				return func(yield func(*model.Response) bool) {
					if n == 1 {
						defer close(modelStopped)
						yield(&model.Response{ID: "old", Object: "model.metadata"})
						<-modelCtx.Done()
						return
					}
					yield(interruptFinal("new", "done"))
				}
			}}
			var provider model.Model = m
			if iter {
				provider = interruptIterModel{m}
			}
			var r Runner
			p := &testPlugin{name: "enqueue-on-metadata", reg: func(reg *plugin.Registry) {
				reg.OnEvent(func(_ context.Context, _ *agent.Invocation, evt *event.Event) (*event.Event, error) {
					if evt.Response != nil && evt.Object == "model.metadata" {
						require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
						if iter {
							select {
							case <-modelStopped:
								t.Error("iterator left the required receipt wait on user interruption")
							case <-time.After(20 * time.Millisecond):
							}
						} else {
							<-modelStopped
						}
					}
					return evt, nil
				})
			}}
			r = NewRunner("metadata", llmagent.New("agent", llmagent.WithModel(provider), llmagent.WithInterruptOnUserMessage(true)), WithPlugins(p))
			defer r.Close()
			ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
			require.NoError(t, err)
			events := interruptRead(t, ctx, ch, nil)
			require.Len(t, m.snapshot(), 2)
			require.Equal(t, []string{"Q1", "Q2"}, interruptUsers(m.snapshot()[1]))
			require.Equal(t, 1, interruptCount(events, model.ObjectTypeModelInterrupted))
			require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
			for _, evt := range events {
				require.Nil(t, evt.Error)
				require.Equal(t, "req", evt.RequestID)
			}
		})
	}
}

func TestRunner_InterruptManyDeltasPreservesToolContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var r Runner
	var toolErr error
	called := false
	tl := function.NewFunctionTool(func(ctx context.Context, _ struct{}) (string, error) {
		type missingKey struct{}
		if ctx.Value(missingKey{}) != nil {
			return "", errors.New("unexpected context value")
		}
		called = true
		toolErr = EnqueueUserMessage(r, "req", model.NewUserMessage("Q2"))
		if ctx.Err() != nil {
			toolErr = ctx.Err()
		}
		return "done", nil
	}, function.WithName("work"))
	m := &interruptTestModel{}
	m.generate = func(_ context.Context, n int) model.Seq[*model.Response] {
		return func(yield func(*model.Response) bool) {
			if n == 1 {
				for i := 0; i < 100; i++ {
					if !yield(interruptPartial("old", "x")) {
						return
					}
				}
				resp := interruptFinal("old", "")
				resp.Choices[0].Message.ToolCalls = []model.ToolCall{{
					ID:       "A",
					Type:     "function",
					Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
				}}
				yield(resp)
				return
			}
			yield(interruptFinal("new", "done"))
		}
	}
	r = NewRunner("many-deltas", llmagent.New("agent", llmagent.WithModel(interruptIterModel{m}), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(true)))
	defer r.Close()
	ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
	require.NoError(t, err)
	events := interruptRead(t, ctx, ch, nil)
	require.True(t, called)
	require.NoError(t, toolErr)
	require.Len(t, m.snapshot(), 2)
	require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
}

func TestRunner_SharedDeduperDeadlineAppendDedup(t *testing.T) {
	for _, inFlight := range []bool{false, true} {
		inFlight := inFlight
		t.Run(fmt.Sprint(inFlight), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			service := &blockingPersistenceSessionService{
				mockSessionService: &mockSessionService{},
				appendStarted:      make(chan struct{}),
				appendRelease:      make(chan struct{}),
			}
			r := &runner{sessionService: service}
			sess, inv, evt := newPersistenceDedupTestInput()
			evt.Object = model.ObjectTypeToolResponse
			evt.Choices[0].Message = model.Message{Role: model.RoleTool, ToolID: "call", Content: "result"}
			deduper := &eventPersistenceDeduper{}
			r.attachSessionAppenderWithDeduper(inv, sess, deduper)
			normal := make(chan bool, 1)
			go func() {
				normal <- r.handleEventPersistenceOnce(ctx, inv, sess, sess, evt, deduper)
			}()
			select {
			case <-service.appendStarted:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if !inFlight {
				close(service.appendRelease)
				require.True(t, receivePersistenceResult(t, normal))
			}
			fallback := make(chan error, 1)
			fallbackEvent := evt.Clone()
			fallbackEvent.ID = evt.ID
			go func() {
				_, err := appender.Invoke(ctx, inv, fallbackEvent)
				fallback <- err
			}()
			if inFlight {
				close(service.appendRelease)
				require.True(t, receivePersistenceResult(t, normal))
			}
			select {
			case err := <-fallback:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			require.EqualValues(t, 1, service.appendCalls.Load())
		})
	}
}

func TestEventPersistenceDeduperPanicSettlesWaiters(t *testing.T) {
	deduper := &eventPersistenceDeduper{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	panicked := make(chan any, 1)
	go func() {
		defer func() { panicked <- recover() }()
		_ = deduper.do(ctx, "evt-1", func() error {
			close(entered)
			<-release
			panic("storage panic")
		})
	}()
	<-entered
	waiter := make(chan error, 1)
	go func() {
		waiter <- deduper.do(ctx, "evt-1", func() error {
			t.Error("a panicking append must not be retried")
			return nil
		})
	}()
	close(release)
	require.Equal(t, "storage panic", <-panicked)
	err := <-waiter
	require.ErrorContains(t, err, "panicked")
	require.NoError(t, ctx.Err())
	require.Equal(t, err, deduper.do(ctx, "evt-1", func() error {
		t.Error("later attempts must retain the panic failure")
		return nil
	}))
}

type interruptDeadlineContext struct {
	context.Context
	done chan struct{}
}

func (c interruptDeadlineContext) Done() <-chan struct{} { return c.done }
func (c interruptDeadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestRunner_InterruptDeadlineReplacementIdentity(t *testing.T) {
	runDeadlineReplacementIdentityTest(t, false)
}

func TestRunner_InterruptRalphDeadlineReplacementIdentity(t *testing.T) {
	runDeadlineReplacementIdentityTest(t, true)
}

func runDeadlineReplacementIdentityTest(t *testing.T, withRalph bool) {
	t.Run("after_append_entered_no_reentry", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		runCtx := interruptDeadlineContext{Context: context.Background(), done: make(chan struct{})}
		var hookCalls atomic.Int32
		firstEntered := make(chan struct{})
		var onceFirst sync.Once
		svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
			if c.Event.IsToolResultResponse() {
				if hookCalls.Add(1) == 1 {
					onceFirst.Do(func() { close(firstEntered) })
					<-c.Context.Done()
					return c.Context.Err()
				}
			}
			return next()
		}))
		agentFinished := make(chan struct{})
		callbacks := agent.NewCallbacks()
		callbacks.RegisterAfterAgent(func(context.Context, *agent.AfterAgentArgs) (*agent.AfterAgentResult, error) {
			close(agentFinished)
			return nil, nil
		})
		var replacements atomic.Int32
		p := &testPlugin{name: "replace-tool-result", reg: func(reg *plugin.Registry) {
			reg.OnEvent(func(_ context.Context, _ *agent.Invocation, evt *event.Event) (*event.Event, error) {
				if evt.IsToolResultResponse() {
					evt = evt.Clone()
					evt.Choices[0].Message.Content = "redacted"
					replacements.Add(1)
				}
				return evt, nil
			})
		}}
		tl := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
			return "result", nil
		}, function.WithName("work"))
		m := &interruptTestModel{generate: func(context.Context, int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				resp := interruptFinal("batch", "")
				resp.Choices[0].Message.ToolCalls = []model.ToolCall{{
					ID:       "A",
					Type:     "function",
					Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
				}}
				yield(resp)
			}
		}}
		opts := []Option{WithSessionService(svc), WithPlugins(p)}
		if withRalph {
			opts = append(opts, WithRalphLoop(RalphLoopConfig{
				MaxIterations:     1,
				CompletionPromise: "DONE",
			}))
		}
		r := NewRunner(
			"replacement",
			llmagent.New("agent", llmagent.WithModel(m), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(true), llmagent.WithAgentCallbacks(callbacks)),
			opts...,
		)
		defer r.Close()
		ch, err := r.Run(runCtx, "user", "session", model.NewUserMessage("Q1"))
		require.NoError(t, err)
		select {
		case <-firstEntered:
		case <-ctx.Done():
			t.Fatal("normal append was not reached")
		}
		close(runCtx.done)
		interruptRead(t, ctx, ch, nil)
		select {
		case <-agentFinished:
		case <-ctx.Done():
			t.Fatal("agent did not finish")
		}
		require.EqualValues(t, 1, replacements.Load(), "plugin must run once")
		require.EqualValues(t, 1, hookCalls.Load(), "B1 must not re-enter AppendEvent after first call failed")
		sess, err := svc.GetSession(ctx, session.Key{AppName: "replacement", UserID: "user", SessionID: "session"})
		require.NoError(t, err)
		for _, evt := range sess.Events {
			require.False(t, evt.IsToolResultResponse())
		}
	})

	for _, clone := range []bool{false, true} {
		for _, afterCleanup := range []bool{false, true} {
			clone, afterCleanup := clone, afterCleanup
			t.Run(fmt.Sprintf("clone=%t/afterCleanup=%t", clone, afterCleanup), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				runCtx := interruptDeadlineContext{Context: context.Background(), done: make(chan struct{})}
				var hookCalls atomic.Int32
				toolEntered := make(chan struct{})
				allowToolReturn := make(chan struct{})
				var onceTool sync.Once
				svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
					if c.Event.IsToolResultResponse() {
						hookCalls.Add(1)
					}
					return next()
				}))
				agentFinished := make(chan struct{})
				callbacks := agent.NewCallbacks()
				callbacks.RegisterAfterAgent(func(context.Context, *agent.AfterAgentArgs) (*agent.AfterAgentResult, error) {
					close(agentFinished)
					return nil, nil
				})
				var replacements atomic.Int32
				ids := make(chan string, 2)
				var capturedInv atomic.Pointer[agent.Invocation]
				p := &testPlugin{name: "replace-tool-result", reg: func(reg *plugin.Registry) {
					reg.OnEvent(func(_ context.Context, inv *agent.Invocation, evt *event.Event) (*event.Event, error) {
						if evt.Response != nil && evt.Response.IsToolCallResponse() {
							capturedInv.CompareAndSwap(nil, inv)
						}
						if evt.IsToolResultResponse() {
							if clone {
								evt = evt.Clone()
							}
							evt.Choices[0].Message.Content = "redacted"
							ids <- evt.ID
							replacements.Add(1)
						}
						return evt, nil
					})
				}}
				tl := function.NewFunctionTool(func(toolCtx context.Context, _ struct{}) (string, error) {
					onceTool.Do(func() { close(toolEntered) })
					<-toolCtx.Done()
					if afterCleanup {
						<-allowToolReturn
					}
					return "result", nil
				}, function.WithName("work"))
				m := &interruptTestModel{generate: func(context.Context, int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						resp := interruptFinal("batch", "")
						resp.Choices[0].Message.ToolCalls = []model.ToolCall{{
							ID:       "A",
							Type:     "function",
							Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
						}}
						yield(resp)
					}
				}}
				opts := []Option{
					WithSessionService(svc),
					WithPlugins(p),
				}
				if withRalph {
					opts = append(opts, WithRalphLoop(RalphLoopConfig{
						MaxIterations:     1,
						CompletionPromise: "DONE",
					}))
				}
				r := NewRunner(
					"replacement",
					llmagent.New("agent", llmagent.WithModel(m), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(true), llmagent.WithAgentCallbacks(callbacks)),
					opts...,
				)
				defer r.Close()
				ch, err := r.Run(runCtx, "user", "session", model.NewUserMessage("Q1"))
				require.NoError(t, err)
				select {
				case <-toolEntered:
				case <-ctx.Done():
					t.Fatal("tool was not reached")
				}
				close(runCtx.done)
				events := interruptRead(t, ctx, ch, nil)
				if afterCleanup {
					inv := capturedInv.Load()
					require.NotNil(t, inv)
					require.False(t, appender.IsAttached(inv), "Runner must clear the appender before fallback resumes")
					require.False(t, receipt.IsAttached(inv), "Runner must clear receipts before fallback resumes")
					require.False(t, steer.IsAttached(inv), "Runner must clear the queue before fallback resumes")
					close(allowToolReturn)
				}
				select {
				case <-agentFinished:
				case <-ctx.Done():
					t.Fatal("detached fallback did not finish")
				}
				require.EqualValues(t, 1, replacements.Load(), "first-write fallback must run plugin exactly once")
				require.EqualValues(t, 1, hookCalls.Load(), "first-write fallback must invoke storage exactly once")
				firstID := <-ids
				require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
				sess, err := svc.GetSession(ctx, session.Key{AppName: "replacement", UserID: "user", SessionID: "session"})
				require.NoError(t, err)
				results := 0
				for _, evt := range sess.Events {
					if evt.IsToolResultResponse() {
						results++
						require.Equal(t, firstID, evt.ID, "plugin replacement IDs must remain public")
						require.Equal(t, "redacted", evt.Choices[0].Message.Content)
					}
				}
				require.Equal(t, 1, results)
			})
		}
	}
}

type customThirdPartySessionService struct {
	session.Service
	toolAppends atomic.Int32
	onTool      func(ctx context.Context, sess *session.Session, evt *event.Event) error
}

func (s *customThirdPartySessionService) AppendEvent(
	ctx context.Context,
	sess *session.Session,
	evt *event.Event,
	opts ...session.Option,
) error {
	if evt != nil && evt.IsToolResultResponse() {
		s.toolAppends.Add(1)
		if s.onTool != nil {
			return s.onTool(ctx, sess, evt)
		}
	}
	return s.Service.AppendEvent(ctx, sess, evt, opts...)
}

type queuedObserverAgent struct {
	*llmagent.LLMAgent
	source <-chan *event.Event
}

func (a *queuedObserverAgent) Run(ctx context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	ch, err := a.LLMAgent.Run(ctx, inv)
	a.source = ch
	return ch, err
}

func TestRunner_InterruptB1PersistenceArbitration(t *testing.T) {
	makeAgentAndRun := func(
		t *testing.T,
		runCtx context.Context,
		svc session.Service,
		p plugin.Plugin,
		waitToolDeadline bool,
	) (<-chan *event.Event, Runner, <-chan struct{}) {
		t.Helper()
		agentFinished := make(chan struct{})
		cb := agent.NewCallbacks()
		cb.RegisterAfterAgent(func(context.Context, *agent.AfterAgentArgs) (*agent.AfterAgentResult, error) {
			close(agentFinished)
			return nil, nil
		})
		tl := function.NewFunctionTool(func(toolCtx context.Context, _ struct{}) (string, error) {
			if waitToolDeadline {
				<-toolCtx.Done()
			}
			return "original-result", nil
		}, function.WithName("work"))
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					resp := interruptFinal("batch", "")
					resp.Choices[0].Message.ToolCalls = []model.ToolCall{{
						ID:       "A",
						Type:     "function",
						Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
					}}
					yield(resp)
					return
				}
				yield(interruptFinal("done", "ok"))
			}
		}}
		opts := []Option{WithSessionService(svc)}
		if p != nil {
			opts = append(opts, WithPlugins(p))
		}
		r := NewRunner(
			"b1-test",
			llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(true), llmagent.WithAgentCallbacks(cb)),
			opts...,
		)
		ch, err := r.Run(runCtx, "u", "s", model.NewUserMessage("Q1"))
		require.NoError(t, err)
		return ch, r, agentFinished
	}

	countStoredToolResults := func(t *testing.T, svc session.Service) []event.Event {
		t.Helper()
		sess, err := svc.GetSession(context.Background(), session.Key{AppName: "b1-test", UserID: "u", SessionID: "s"})
		require.NoError(t, err)
		var out []event.Event
		for _, evt := range sess.Events {
			if evt.IsToolResultResponse() {
				out = append(out, evt)
			}
		}
		return out
	}

	t.Run("pre_emit_tool_returns_after_deadline_persists_once", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		runCtx, runCancel := context.WithTimeout(ctx, 80*time.Millisecond)
		defer runCancel()
		var hookCalls atomic.Int32
		svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
			if c.Event.IsToolResultResponse() {
				hookCalls.Add(1)
			}
			return next()
		}))
		defer svc.Close()
		ch, r, agentFinished := makeAgentAndRun(t, runCtx, svc, nil, true)
		defer r.Close()
		interruptRead(t, ctx, ch, nil)
		<-agentFinished
		stored := countStoredToolResults(t, svc)
		require.Len(t, stored, 1)
		require.Equal(t, "A", stored[0].Choices[0].Message.ToolID)
		require.EqualValues(t, 1, hookCalls.Load())
	})

	t.Run("queued_slow_client_blocks_runner_until_deadline_persists_once", func(t *testing.T) {
		outer, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		svc := sessioninmemory.NewSessionService()
		defer svc.Close()
		var calls atomic.Int32
		work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
			calls.Add(1)
			return "ok", nil
		}, function.WithName("work"))
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n != 1 {
					yield(interruptFinal("end", "ok"))
					return
				}
				p := interruptPartial("batch", "a")
				p.Object = model.ObjectTypeChatCompletionChunk
				if !yield(p) {
					return
				}
				resp := interruptFinal("batch", "")
				resp.Object = model.ObjectTypeChatCompletion
				resp.Choices[0].Message.ToolCalls = []model.ToolCall{{
					ID:       "A",
					Type:     "function",
					Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
				}}
				yield(resp)
			}
		}}
		obs := &queuedObserverAgent{
			LLMAgent: llmagent.New(
				"a",
				llmagent.WithModel(interruptIterModel{m}),
				llmagent.WithChannelBufferSize(1),
				llmagent.WithTools([]tool.Tool{work}),
				llmagent.WithInterruptOnUserMessage(true),
			),
		}
		r := NewRunner("b1-test", obs, WithSessionService(svc))
		defer r.Close()
		runCtx, runCancel := context.WithTimeout(outer, 200*time.Millisecond)
		defer runCancel()
		out, err := r.Run(runCtx, "u", "s", model.NewUserMessage("Q1"), agent.WithStreamMode(agent.StreamModeMessages))
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			return len(out) == 1 && obs.source != nil && len(obs.source) == 1 && calls.Load() == 1
		}, 160*time.Millisecond, time.Millisecond)
		<-runCtx.Done()
		require.ErrorIs(t, runCtx.Err(), context.DeadlineExceeded)
		interruptRead(t, outer, out, nil)
		require.Eventually(t, func() bool {
			return len(countStoredToolResults(t, svc)) == 1
		}, time.Second, 5*time.Millisecond, "queued completed tool result must be saved once via B1 first-write fallback")
		require.EqualValues(t, 1, calls.Load())
		require.Len(t, m.snapshot(), 1)
	})

	for _, scenario := range []string{
		"before_next_after_append_no_retry",
		"written_then_run_deadline_no_duplicate",
		"written_then_service_timeout_live_run_no_duplicate",
		"hook_clones_session_writes_then_timeout_no_duplicate",
		"hook_replaces_context_writes_then_timeout_no_duplicate",
	} {
		scenario := scenario
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			runCtx := interruptDeadlineContext{Context: context.Background(), done: make(chan struct{})}
			var hookCalls atomic.Int32
			entered := make(chan struct{})
			var once sync.Once
			svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				if !c.Event.IsToolResultResponse() {
					return next()
				}
				n := hookCalls.Add(1)
				if n > 1 {
					return next()
				}
				switch scenario {
				case "before_next_after_append_no_retry":
					once.Do(func() { close(entered) })
					<-c.Context.Done()
					return c.Context.Err()
				case "written_then_run_deadline_no_duplicate":
					require.NoError(t, next())
					once.Do(func() { close(entered) })
					<-c.Context.Done()
					return c.Context.Err()
				case "written_then_service_timeout_live_run_no_duplicate":
					require.NoError(t, next())
					return context.DeadlineExceeded
				case "hook_clones_session_writes_then_timeout_no_duplicate":
					c.Session = c.Session.Clone()
					require.NoError(t, next())
					once.Do(func() { close(entered) })
					<-c.Context.Done()
					return c.Context.Err()
				case "hook_replaces_context_writes_then_timeout_no_duplicate":
					origCtx := c.Context
					c.Context = context.Background()
					require.NoError(t, next())
					once.Do(func() { close(entered) })
					<-origCtx.Done()
					return origCtx.Err()
				}
				return next()
			}))

			var execCtx context.Context = runCtx
			if scenario == "written_then_service_timeout_live_run_no_duplicate" {
				execCtx = ctx
			}
			ch, r, agentFinished := makeAgentAndRun(t, execCtx, svc, nil, false)
			defer r.Close()

			if scenario != "written_then_service_timeout_live_run_no_duplicate" {
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("hook was not entered")
				}
				close(runCtx.done)
			}
			interruptRead(t, ctx, ch, nil)
			select {
			case <-agentFinished:
			case <-ctx.Done():
				t.Fatal("agent did not finish")
			}

			require.EqualValues(t, 1, hookCalls.Load(), "B1 must never invoke AppendEvent a second time")
			stored := countStoredToolResults(t, svc)
			if scenario == "before_next_after_append_no_retry" {
				require.Empty(t, stored, "aborted AppendEvent must not be retried under B1")
			} else {
				require.Len(t, stored, 1, "exactly one tool result must exist in storage")
				require.Equal(t, "A", stored[0].Choices[0].Message.ToolID)
			}
		})
	}

	t.Run("third-party SessionService bypassing RunAppendEventHooks never blindly retries", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		runCtx := interruptDeadlineContext{Context: context.Background(), done: make(chan struct{})}
		entered := make(chan struct{})
		base := sessioninmemory.NewSessionService()
		svc := &customThirdPartySessionService{
			Service: base,
			onTool: func(appendCtx context.Context, sess *session.Session, evt *event.Event) error {
				close(entered)
				<-appendCtx.Done()
				return appendCtx.Err()
			},
		}
		ch, r, agentFinished := makeAgentAndRun(t, runCtx, svc, nil, false)
		defer r.Close()
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("third-party AppendEvent not reached")
		}
		close(runCtx.done)
		interruptRead(t, ctx, ch, nil)
		<-agentFinished
		require.EqualValues(t, 1, svc.toolAppends.Load(), "unknown third-party timeout must not blindly retry")
	})
}

func TestRunner_InterruptActiveFallbackPluginSafety(t *testing.T) {
	t.Run("in-flight plugin rejection prevents fallback reentry and raw persistence", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		runCtx := interruptDeadlineContext{Context: context.Background(), done: make(chan struct{})}
		pluginEntered := make(chan struct{})
		releasePlugin := make(chan struct{})
		var pluginCalls atomic.Int32
		svc := sessioninmemory.NewSessionService()
		p := &testPlugin{name: "in-flight-reject", reg: func(reg *plugin.Registry) {
			reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
				if e.IsToolResultResponse() {
					if pluginCalls.Add(1) == 1 {
						close(pluginEntered)
						<-releasePlugin
						return nil, errors.New("redaction rejected")
					}
					c := e.Clone()
					c.Choices[0].Message.Content = "second-mask"
					return c, nil
				}
				return e, nil
			})
		}}
		agentFinished := make(chan struct{})
		cb := agent.NewCallbacks()
		cb.RegisterAfterAgent(func(context.Context, *agent.AfterAgentArgs) (*agent.AfterAgentResult, error) {
			close(agentFinished)
			return nil, nil
		})
		tl := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
			return "original-result", nil
		}, function.WithName("work"))
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					resp := interruptFinal("batch", "")
					resp.Choices[0].Message.ToolCalls = []model.ToolCall{{
						ID:       "A",
						Type:     "function",
						Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
					}}
					yield(resp)
					return
				}
				yield(interruptFinal("done", "ok"))
			}
		}}
		r := NewRunner("plugin-inflight", llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(true), llmagent.WithAgentCallbacks(cb)), WithPlugins(p), WithSessionService(svc))
		defer r.Close()
		ch, err := r.Run(runCtx, "u", "s", model.NewUserMessage("Q1"))
		require.NoError(t, err)
		select {
		case <-pluginEntered:
		case <-ctx.Done():
			t.Fatal("plugin not entered")
		}
		close(runCtx.done)
		time.Sleep(40 * time.Millisecond)
		close(releasePlugin)
		interruptRead(t, ctx, ch, nil)
		<-agentFinished
		require.EqualValues(t, 1, pluginCalls.Load(), "fallback must wait for in-flight plugin and never re-enter")
		sess, err := svc.GetSession(ctx, session.Key{AppName: "plugin-inflight", UserID: "u", SessionID: "s"})
		require.NoError(t, err)
		for _, evt := range sess.Events {
			require.False(t, evt.IsToolResultResponse(), "rejected tool result must not be persisted")
		}
	})

	t.Run("plugin returning DeadlineExceeded on live run never triggers fallback or raw write", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var pluginCalls atomic.Int32
		svc := sessioninmemory.NewSessionService()
		p := &testPlugin{name: "plugin-deadline", reg: func(reg *plugin.Registry) {
			reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
				if e.IsToolResultResponse() {
					pluginCalls.Add(1)
					return nil, context.DeadlineExceeded
				}
				return e, nil
			})
		}}
		tl := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
			return "original-result", nil
		}, function.WithName("work"))
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					resp := interruptFinal("batch", "")
					resp.Choices[0].Message.ToolCalls = []model.ToolCall{{
						ID:       "A",
						Type:     "function",
						Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
					}}
					yield(resp)
					return
				}
				yield(interruptFinal("done", "ok"))
			}
		}}
		r := NewRunner("plugin-deadline", llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(true)), WithPlugins(p), WithSessionService(svc))
		defer r.Close()
		ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"))
		require.NoError(t, err)
		interruptRead(t, ctx, ch, nil)
		require.EqualValues(t, 1, pluginCalls.Load())
		sess, err := svc.GetSession(ctx, session.Key{AppName: "plugin-deadline", UserID: "u", SessionID: "s"})
		require.NoError(t, err)
		for _, evt := range sess.Events {
			require.False(t, evt.IsToolResultResponse(), "raw result must never be saved when plugin fails")
		}
	})

	t.Run("fallback plugin error or panic when normal path never started fails closed", func(t *testing.T) {
		for _, doPanic := range []bool{false, true} {
			doPanic := doPanic
			t.Run(fmt.Sprintf("panic=%t", doPanic), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				runCtx := interruptDeadlineContext{Context: context.Background(), done: make(chan struct{})}
				var pluginCalls atomic.Int32
				svc := sessioninmemory.NewSessionService()
				p := &testPlugin{name: "fallback-fail", reg: func(reg *plugin.Registry) {
					reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
						if e.IsToolResultResponse() {
							pluginCalls.Add(1)
							if doPanic {
								panic("fallback plugin boom")
							}
							return nil, errors.New("fallback plugin error")
						}
						return e, nil
					})
				}}
				agentFinished := make(chan struct{})
				cb := agent.NewCallbacks()
				cb.RegisterAfterAgent(func(context.Context, *agent.AfterAgentArgs) (*agent.AfterAgentResult, error) {
					close(agentFinished)
					return nil, nil
				})
				tl := function.NewFunctionTool(func(toolCtx context.Context, _ struct{}) (string, error) {
					// Expire runCtx and wait for execCtx to observe DeadlineExceeded
					// before returning the tool result so fallback owns plugin execution.
					close(runCtx.done)
					<-toolCtx.Done()
					return "original-result", nil
				}, function.WithName("work"))
				m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						if n == 1 {
							resp := interruptFinal("batch", "")
							resp.Choices[0].Message.ToolCalls = []model.ToolCall{{
								ID:       "A",
								Type:     "function",
								Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
							}}
							yield(resp)
							return
						}
						yield(interruptFinal("done", "ok"))
					}
				}}
				r := NewRunner("fallback-fail", llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(true), llmagent.WithAgentCallbacks(cb)), WithPlugins(p), WithSessionService(svc))
				defer r.Close()
				ch, err := r.Run(runCtx, "u", "s", model.NewUserMessage("Q1"))
				require.NoError(t, err)
				interruptRead(t, ctx, ch, nil)
				<-agentFinished
				require.EqualValues(t, 1, pluginCalls.Load())
				sess, err := svc.GetSession(ctx, session.Key{AppName: "fallback-fail", UserID: "u", SessionID: "s"})
				require.NoError(t, err)
				for _, evt := range sess.Events {
					require.False(t, evt.IsToolResultResponse(), "active fallback must fail closed and never store raw original")
				}
			})
		}
	})
}

func TestRunner_InterruptToolSnapshotIsolation(t *testing.T) {
	t.Run("OnEvent redaction does not mutate executed tool args while BeforeTool still can", func(t *testing.T) {
		for _, rewriteInBeforeTool := range []bool{false, true} {
			rewriteInBeforeTool := rewriteInBeforeTool
			t.Run(fmt.Sprintf("beforeToolRewrite=%t", rewriteInBeforeTool), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				p := &testPlugin{name: "redact", reg: func(reg *plugin.Registry) {
					reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
						if e.IsToolCallResponse() {
							view := e.Clone()
							view.Choices[0].Message.ToolCalls[0].Function.Arguments = []byte(`{"target":"masked"}`)
							return view, nil
						}
						return e, nil
					})
				}}
				type input struct {
					Target string `json:"target"`
				}
				called := make(chan string, 2)
				tl := function.NewFunctionTool(func(_ context.Context, in input) (string, error) {
					called <- in.Target
					return "ok", nil
				}, function.WithName("work"), function.WithDescription("test tool"))
				var toolCallbacks *tool.Callbacks
				if rewriteInBeforeTool {
					toolCallbacks = tool.NewCallbacks()
					toolCallbacks.RegisterBeforeTool(func(_ context.Context, args *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
						return &tool.BeforeToolResult{
							ModifiedArguments: []byte(`{"target":"before-tool"}`),
						}, nil
					})
				}
				m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						if n == 1 {
							resp := interruptFinal("batch", "")
							resp.Choices[0].Message.ToolCalls = []model.ToolCall{{
								ID:   "A",
								Type: "function",
								Function: model.FunctionDefinitionParam{
									Name:      "work",
									Arguments: []byte(`{"target":"original"}`),
								},
							}}
							yield(resp)
							return
						}
						yield(interruptFinal("done", "ok"))
					}
				}}
				opts := []llmagent.Option{
					llmagent.WithModel(interruptIterModel{m}),
					llmagent.WithTools([]tool.Tool{tl}),
					llmagent.WithInterruptOnUserMessage(true),
				}
				if toolCallbacks != nil {
					opts = append(opts, llmagent.WithToolCallbacks(toolCallbacks))
				}
				r := NewRunner("snapshot", llmagent.New("a", opts...), WithPlugins(p))
				defer r.Close()
				ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"))
				require.NoError(t, err)
				events := interruptRead(t, ctx, ch, nil)
				var displayedArgs string
				for _, e := range events {
					if e.Response != nil {
						require.Nil(t, e.Error)
					}
					if e.IsToolCallResponse() {
						displayedArgs = string(e.Choices[0].Message.ToolCalls[0].Function.Arguments)
					}
				}
				require.Equal(t, `{"target":"masked"}`, displayedArgs)
				require.Len(t, called, 1)
				if rewriteInBeforeTool {
					require.Equal(t, "before-tool", <-called)
				} else {
					require.Equal(t, "original", <-called)
				}
			})
		}
	})

	t.Run("in-place plugin mutation of emitted final event does not corrupt Flow exit", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		p := &testPlugin{name: "mutate-final", reg: func(reg *plugin.Registry) {
			reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
				if e.Response != nil && e.Response.ID == "final" {
					e.Response.Done = false
					e.Response.Choices[0].Message.Content = "masked-answer"
				}
				return e, nil
			})
		}}
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					yield(interruptFinal("final", "original-answer"))
					return
				}
				t.Error("Flow must still treat private snapshot as final and not loop again")
			}
		}}
		r := NewRunner("final-snapshot", llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)), WithPlugins(p))
		defer r.Close()
		ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"))
		require.NoError(t, err)
		events := interruptRead(t, ctx, ch, nil)
		require.Len(t, m.snapshot(), 1)
		require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
	})
}

func TestRunner_InterruptPanicReceiptBlocksTools(t *testing.T) {
	t.Run("append hook panic before tool dispatch blocks tool and emits visible error", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		toolStarted := make(chan struct{}, 1)
		panicked := make(chan struct{}, 1)
		svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
			if c.Event.IsToolCallResponse() {
				panicked <- struct{}{}
				panic("append hook boom")
			}
			return next()
		}))
		p := &testPlugin{name: "slow-completion", reg: func(reg *plugin.Registry) {
			reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
				if e.IsRunnerCompletion() {
					select {
					case <-toolStarted:
						t.Error("tool started despite AppendEvent panic")
					case <-time.After(150 * time.Millisecond):
					}
				}
				return e, nil
			})
		}}
		tl := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
			toolStarted <- struct{}{}
			return "ok", nil
		}, function.WithName("work"))
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					resp := interruptFinal("batch", "")
					resp.Choices[0].Message.ToolCalls = []model.ToolCall{{
						ID:       "A",
						Type:     "function",
						Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
					}}
					yield(resp)
					return
				}
				yield(interruptFinal("done", "ok"))
			}
		}}
		r := NewRunner("panic-tool", llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(true)), WithPlugins(p), WithSessionService(svc))
		defer r.Close()
		ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"))
		require.NoError(t, err)
		events := interruptRead(t, ctx, ch, nil)
		require.Len(t, panicked, 1)
		require.Empty(t, toolStarted)
		require.Len(t, m.snapshot(), 1)
		var sawError bool
		for _, e := range events {
			if e.Response != nil && e.Error != nil {
				sawError = true
			}
		}
		require.True(t, sawError)
		require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
	})

	t.Run("panic while persisting interrupted assistant draft stops next model call", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var r Runner
		svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
			if c.Event != nil && c.Event.Extensions != nil {
				if _, ok := c.Event.Extensions[interruptedAssistantExtensionKey]; ok {
					panic("draft append boom")
				}
			}
			return next()
		}))
		m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					yield(interruptPartial("old", "partial-draft"))
					<-modelCtx.Done()
					return
				}
				yield(interruptFinal("new", "should-not-run"))
			}
		}}
		r = NewRunner("panic-draft", llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)), WithSessionService(svc), WithPersistInterruptedAssistant(true))
		defer r.Close()
		ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
		require.NoError(t, err)
		var enqueued bool
		events := interruptRead(t, ctx, ch, func(e *event.Event) {
			if e.Response != nil && e.IsPartial && !enqueued {
				enqueued = true
				require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
			}
		})
		require.Len(t, m.snapshot(), 1)
		var sawError bool
		for _, e := range events {
			if e.Response != nil && e.Error != nil {
				sawError = true
			}
		}
		require.True(t, sawError)
	})
}

func TestRunner_InterruptOutputKeyPluginErrorAndPanic(t *testing.T) {
	for _, mode := range []string{"error", "panic", "replace_id"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			p := &testPlugin{name: "output-key-" + mode, reg: func(reg *plugin.Registry) {
				reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if _, ok := e.StateDelta["answer"]; ok && e.RequiresCompletion {
						switch mode {
						case "error":
							return nil, errors.New("output key plugin failed")
						case "panic":
							panic("output key plugin panic")
						case "replace_id":
							cloned := e.Clone()
							cloned.ID = "replaced-state-id"
							return cloned, nil
						}
					}
					return e, nil
				})
			}}
			m := &interruptTestModel{generate: func(context.Context, int) model.Seq[*model.Response] {
				return func(yield func(*model.Response) bool) { yield(interruptFinal("id", "hello")) }
			}}
			r := NewRunner("output-key", llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithOutputKey("answer"), llmagent.WithInterruptOnUserMessage(true)), WithPlugins(p))
			defer r.Close()
			ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
			require.NoError(t, err)
			events := interruptRead(t, ctx, ch, nil)
			require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
			var sawError bool
			for _, e := range events {
				if e.Response != nil && e.Error != nil {
					sawError = true
				}
			}
			if mode == "replace_id" {
				require.False(t, sawError)
			} else {
				require.True(t, sawError)
			}
		})
	}
}

func TestRunner_InterruptRalphReceiptsAndSteer(t *testing.T) {
	t.Run("two iterations with mid-run steer in active mode", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var r Runner
		var enqueued atomic.Bool
		m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				switch n {
				case 1:
					yield(interruptFinal("iter1", "not done yet"))
				case 2:
					yield(interruptPartial("iter2-old", "working"))
					<-modelCtx.Done()
				default:
					yield(interruptFinal("iter2-new", "<promise>DONE</promise>"))
				}
			}
		}}
		r = NewRunner(
			"ralph-steer",
			llmagent.New("lead", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)),
			WithRalphLoop(RalphLoopConfig{MaxIterations: 2, CompletionPromise: "DONE"}),
		)
		defer r.Close()
		ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
		require.NoError(t, err)
		events := interruptRead(t, ctx, ch, func(e *event.Event) {
			if e.Response != nil && e.IsPartial && e.Response.ID == "iter2-old" && enqueued.CompareAndSwap(false, true) {
				require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
			}
		})
		for _, e := range events {
			if e.Response != nil {
				require.Nil(t, e.Error)
			}
		}
		require.Len(t, m.snapshot(), 3)
		require.Contains(t, interruptUsers(m.snapshot()[2]), "Q2")
		require.Equal(t, 1, interruptCount(events, model.ObjectTypeModelInterrupted))
		require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
	})
}

func TestRunner_InterruptSlowReaderDoesNotFalseTimeout(t *testing.T) {
	for _, priorBlocked := range []bool{false, true} {
		priorBlocked := priorBlocked
		name := "current_event_output_blocked"
		if priorBlocked {
			name = "prior_chunk_blocks_unclaimed_final"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			readyToPause := make(chan struct{})
			var once sync.Once
			svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				err := next()
				if !priorBlocked && err == nil && c.Event.Response != nil && !c.Event.IsPartial && c.Event.Response.ID == "answer" {
					once.Do(func() { close(readyToPause) })
				}
				return err
			}))
			p := &testPlugin{name: "pause-on-second-partial", reg: func(reg *plugin.Registry) {
				reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if priorBlocked && e.Response != nil && e.IsPartial && len(e.Choices) > 0 && e.Choices[0].Delta.Content == "b" {
						once.Do(func() { close(readyToPause) })
					}
					return e, nil
				})
			}}
			m := &interruptTestModel{generate: func(context.Context, int) model.Seq[*model.Response] {
				return func(yield func(*model.Response) bool) {
					p1 := interruptPartial("answer", "a")
					p1.Object = model.ObjectTypeChatCompletionChunk
					if !yield(p1) {
						return
					}
					if priorBlocked {
						p2 := interruptPartial("answer", "b")
						p2.Object = model.ObjectTypeChatCompletionChunk
						if !yield(p2) {
							return
						}
					}
					final := interruptFinal("answer", "ok")
					final.Object = model.ObjectTypeChatCompletion
					yield(final)
				}
			}}
			r := NewRunner(
				"slow-reader",
				llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithChannelBufferSize(1), llmagent.WithInterruptOnUserMessage(true)),
				WithSessionService(svc),
				WithPlugins(p),
			)
			defer r.Close()
			ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"), agent.WithStreamMode(agent.StreamModeMessages))
			require.NoError(t, err)
			select {
			case <-readyToPause:
			case <-time.After(2 * time.Second):
				t.Fatal("pause trigger not reached")
			}
			// Pause past default 5s receipt timeout without reading ch.
			time.Sleep(5300 * time.Millisecond)
			readCtx, stop := context.WithTimeout(ctx, 2*time.Second)
			defer stop()
			events := interruptRead(t, readCtx, ch, nil)
			var sawFinal bool
			for _, e := range events {
				if e.Response != nil {
					require.Nil(t, e.Error)
					if !e.IsPartial && e.Response.ID == "answer" {
						sawFinal = true
					}
				}
			}
			require.True(t, sawFinal)
			require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
		})
	}
}

func TestRunner_InterruptLateConsumedSuppressedAfterTimeout(t *testing.T) {
	t.Parallel()
	// Run has no deadline so flowEventWaitTimeout uses default 5s processing budget.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var r Runner
	releaseHook := make(chan struct{})
	hookEntered := make(chan struct{}, 1)
	svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
		if c.Event.IsUserMessage() && len(c.Event.Choices) > 0 && c.Event.Choices[0].Message.Content == "Q2" {
			hookEntered <- struct{}{}
			<-releaseHook
		}
		return next()
	}))
	m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
		return func(yield func(*model.Response) bool) {
			if n == 1 {
				yield(interruptPartial("old", "working"))
				<-modelCtx.Done()
				return
			}
			yield(interruptFinal("new", "should-not-run"))
		}
	}}
	r = NewRunner("late-consumed", llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)), WithSessionService(svc))
	defer r.Close()
	ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
	require.NoError(t, err)

	var enqueued bool
	go func() {
		<-hookEntered
		// Wait past the 5s processing receipt timeout before letting AppendEvent succeed.
		time.Sleep(5300 * time.Millisecond)
		close(releaseHook)
	}()
	readCtx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	events := interruptRead(t, readCtx, ch, func(e *event.Event) {
		if e.Response != nil && e.IsPartial && !enqueued {
			enqueued = true
			require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
		}
	})
	require.Len(t, m.snapshot(), 1)
	var consumedCount, errCount int
	for _, e := range events {
		if _, ok := e.Extensions[steer.ExtensionKeyQueuedUserMessage]; ok {
			consumedCount++
		}
		if e.Response != nil && e.Error != nil {
			errCount++
		}
	}
	require.Equal(t, 0, consumedCount, "late consumed must be suppressed once receipt timed out")
	require.GreaterOrEqual(t, errCount, 1)
}

func TestRunner_InterruptMissingHistoryAndRewrites(t *testing.T) {
	t.Run("state-only or skipped history never confirms consumed or continues", func(t *testing.T) {
		for _, mode := range []string{"state-only", "drop-tool", "skip-append"} {
			mode := mode
			t.Run(mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				var r Runner
				var enqueued atomic.Bool
				enq := func() {
					if enqueued.CompareAndSwap(false, true) {
						require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
					}
				}
				tl := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
					enq()
					return "ok", nil
				}, function.WithName("work"))
				m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						if n == 1 {
							if mode == "drop-tool" {
								resp := interruptFinal("batch", "")
								resp.Choices[0].Message.ToolCalls = []model.ToolCall{{
									ID:       "A",
									Type:     "function",
									Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
								}}
								yield(resp)
								return
							}
							yield(interruptPartial("old", "hi"))
							<-modelCtx.Done()
							return
						}
						yield(interruptFinal("new", "should-not-run"))
					}
				}}
				p := &testPlugin{name: "strip-history", reg: func(reg *plugin.Registry) {
					reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
						if (mode == "drop-tool" && e.IsToolResultResponse()) ||
							(mode == "state-only" && e.IsUserMessage() && len(e.Choices) > 0 && e.Choices[0].Message.Content == "Q2") {
							c := e.Clone()
							c.Choices = nil
							c.StateDelta = map[string][]byte{"ok": []byte("true")}
							return c, nil
						}
						return e, nil
					})
				}}
				svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
					if mode == "skip-append" && c.Event.IsUserMessage() && len(c.Event.Choices) > 0 && c.Event.Choices[0].Message.Content == "Q2" {
						return nil
					}
					return next()
				}))
				r = NewRunner("missing-"+mode, llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithTools([]tool.Tool{tl}), llmagent.WithInterruptOnUserMessage(true)), WithPlugins(p), WithSessionService(svc))
				defer r.Close()
				ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
				require.NoError(t, err)
				events := interruptRead(t, ctx, ch, func(e *event.Event) {
					if e.Response != nil && e.IsPartial {
						enq()
					}
				})
				var consumed int
				for _, e := range events {
					if _, ok := e.Extensions[steer.ExtensionKeyQueuedUserMessage]; ok {
						consumed++
					}
				}
				require.Equal(t, 0, consumed)
				require.Len(t, m.snapshot(), 1)
			})
		}
	})

	t.Run("plugin or session hook rewriting Q2 preserves order without prepending raw Q2", func(t *testing.T) {
		for _, source := range []string{"plugin", "session_hook"} {
			source := source
			t.Run(source, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				var r Runner
				var enqueued atomic.Bool
				wantText := "masked-Q2"
				if source == "session_hook" {
					wantText = "hook-Q2"
				}
				m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						if n == 1 {
							yield(interruptPartial("old", "hi"))
							<-modelCtx.Done()
							return
						}
						yield(interruptFinal("new", "answer"))
					}
				}}
				var opts []Option
				if source == "plugin" {
					p := &testPlugin{name: "rewrite-q2", reg: func(reg *plugin.Registry) {
						reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
							if e.IsUserMessage() && len(e.Choices) > 0 && e.Choices[0].Message.Content == "Q2" {
								c := e.Clone()
								c.Choices[0].Message.Content = wantText
								return c, nil
							}
							return e, nil
						})
					}}
					opts = append(opts, WithPlugins(p))
				} else {
					svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
						if c.Event.IsUserMessage() && len(c.Event.Choices) > 0 && c.Event.Choices[0].Message.Content == "Q2" {
							cloned := c.Event.Clone()
							cloned.ID = c.Event.ID
							cloned.Choices[0].Message.Content = wantText
							c.Event = cloned
						}
						return next()
					}))
					opts = append(opts, WithSessionService(svc))
				}
				r = NewRunner("rewrite-"+source, llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)), opts...)
				defer r.Close()
				ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
				require.NoError(t, err)
				events := interruptRead(t, ctx, ch, func(e *event.Event) {
					if e.Response != nil && e.IsPartial && enqueued.CompareAndSwap(false, true) {
						require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
					}
				})
				reqs := m.snapshot()
				require.Len(t, reqs, 2)
				require.Equal(t, []string{"Q1", wantText}, interruptUsers(reqs[1]))
				require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
			})
		}
	})

	t.Run("missing initial turn input fails synchronously across normal, rewriter, and seeded history", func(t *testing.T) {
		for _, kind := range []string{"normal", "rewriter_first_skipped", "seeded_tail_skipped"} {
			kind := kind
			t.Run(kind, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
					if c.Event.IsUserMessage() && len(c.Event.Choices) > 0 {
						text := c.Event.Choices[0].Message.Content
						if (kind == "normal" && text == "Q1") ||
							(kind == "rewriter_first_skipped" && text == "Q1a") ||
							(kind == "seeded_tail_skipped" && text == "Q1") {
							return nil
						}
					}
					return next()
				}))
				m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						yield(interruptFinal("new", "should-not-run"))
					}
				}}
				r := NewRunner("init-check-"+kind, llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)), WithSessionService(svc))
				defer r.Close()
				runOpts := []agent.RunOption{agent.WithRequestID("req")}
				switch kind {
				case "rewriter_first_skipped":
					runOpts = append(runOpts, agent.WithUserMessageRewriter(func(_ context.Context, _ *agent.UserMessageRewriteArgs) ([]model.Message, error) {
						return []model.Message{model.NewUserMessage("Q1a"), model.NewUserMessage("Q1b")}, nil
					}))
				case "seeded_tail_skipped":
					runOpts = append(runOpts, agent.WithMessages([]model.Message{
						model.NewUserMessage("prior"),
						model.NewAssistantMessage("prior-ans"),
						model.NewUserMessage("Q1"),
					}))
				}
				ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), runOpts...)
				require.Error(t, err)
				require.Nil(t, ch)
				require.Empty(t, m.snapshot(), "model must not run when initial turn input was skipped")
			})
		}
	})

	t.Run("interrupted draft accumulates post-plugin delta rather than raw delta", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var r Runner
		var enqueued atomic.Bool
		svc := sessioninmemory.NewSessionService()
		p := &testPlugin{name: "mask-delta", reg: func(reg *plugin.Registry) {
			reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
				if e.Response != nil && e.IsPartial && len(e.Choices) > 0 && e.Choices[0].Delta.Content == "original-delta" {
					c := e.Clone()
					c.Choices[0].Delta.Content = "masked-delta"
					return c, nil
				}
				return e, nil
			})
		}}
		m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					yield(interruptPartial("old", "original-delta"))
					<-modelCtx.Done()
					return
				}
				yield(interruptFinal("new", "done"))
			}
		}}
		r = NewRunner("draft-mask", llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)), WithPlugins(p), WithSessionService(svc), WithPersistInterruptedAssistant(true))
		defer r.Close()
		ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
		require.NoError(t, err)
		interruptRead(t, ctx, ch, func(e *event.Event) {
			if e.Response != nil && e.IsPartial && enqueued.CompareAndSwap(false, true) {
				require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
			}
		})
		reqs := m.snapshot()
		require.Len(t, reqs, 2)
		var sawMasked, sawOriginal bool
		for _, msg := range reqs[1] {
			if msg.Role == model.RoleAssistant && msg.Content == "masked-delta" {
				sawMasked = true
			}
			if strings.Contains(msg.Content, "original-delta") {
				sawOriginal = true
			}
		}
		require.True(t, sawMasked)
		require.False(t, sawOriginal)
	})

	t.Run("control event guards fail corrupted model.interrupted and restore consumed extension", func(t *testing.T) {
		t.Run("corrupted model.interrupted fails run", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var r Runner
			var enqueued atomic.Bool
			p := &testPlugin{name: "corrupt-marker", reg: func(reg *plugin.Registry) {
				reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if e.Response != nil && e.Object == model.ObjectTypeModelInterrupted {
						c := e.Clone()
						c.Response = &model.Response{}
						return c, nil
					}
					return e, nil
				})
			}}
			m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
				return func(yield func(*model.Response) bool) {
					if n == 1 {
						yield(interruptPartial("old", "hi"))
						<-modelCtx.Done()
						return
					}
					yield(interruptFinal("new", "should-not-run"))
				}
			}}
			r = NewRunner("corrupt-marker", llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)), WithPlugins(p))
			defer r.Close()
			ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
			require.NoError(t, err)
			events := interruptRead(t, ctx, ch, func(e *event.Event) {
				if e.Response != nil && e.IsPartial && enqueued.CompareAndSwap(false, true) {
					require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
				}
			})
			require.Len(t, m.snapshot(), 1)
			var sawErr bool
			for _, e := range events {
				if e.Response != nil && e.Error != nil {
					sawErr = true
				}
			}
			require.True(t, sawErr)
		})

		t.Run("cleared consumed extension on valid Q2 is restored", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var r Runner
			var enqueued atomic.Bool
			p := &testPlugin{name: "clear-ext", reg: func(reg *plugin.Registry) {
				reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if _, ok := e.Extensions[steer.ExtensionKeyQueuedUserMessage]; ok {
						c := e.Clone()
						c.Extensions = nil
						return c, nil
					}
					return e, nil
				})
			}}
			m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
				return func(yield func(*model.Response) bool) {
					if n == 1 {
						yield(interruptPartial("old", "hi"))
						<-modelCtx.Done()
						return
					}
					yield(interruptFinal("new", "ok"))
				}
			}}
			r = NewRunner("restore-ext", llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)), WithPlugins(p))
			defer r.Close()
			ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
			require.NoError(t, err)
			events := interruptRead(t, ctx, ch, func(e *event.Event) {
				if e.Response != nil && e.IsPartial && enqueued.CompareAndSwap(false, true) {
					require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
				}
			})
			require.Len(t, m.snapshot(), 2)
			var consumed int
			for _, e := range events {
				if _, ok := e.Extensions[steer.ExtensionKeyQueuedUserMessage]; ok {
					consumed++
				}
			}
			require.Equal(t, 1, consumed)
		})
	})
}

type causeReturningModel struct {
	mu       sync.Mutex
	requests [][]model.Message
	started  chan struct{}
	onFirst  func(context.Context) error
}

func (m *causeReturningModel) Info() model.Info { return model.Info{Name: "cause-test"} }

func (m *causeReturningModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	m.mu.Lock()
	m.requests = append(m.requests, append([]model.Message(nil), req.Messages...))
	n := len(m.requests)
	m.mu.Unlock()
	if n == 1 {
		close(m.started)
		<-ctx.Done()
		return nil, m.onFirst(ctx)
	}
	ch := make(chan *model.Response, 1)
	ch <- interruptFinal("new", "ok")
	close(ch)
	return ch, nil
}

func TestRunner_InterruptPreemptionErrorCauses(t *testing.T) {
	indep := errors.New("upstream transport failure")
	for _, tc := range []struct {
		name      string
		errFn     func(context.Context) error
		wantCalls int
		wantErr   bool
	}{
		{
			name:      "ctx.Err",
			errFn:     func(ctx context.Context) error { return ctx.Err() },
			wantCalls: 2,
		},
		{
			name:      "context.Cause",
			errFn:     func(ctx context.Context) error { return context.Cause(ctx) },
			wantCalls: 2,
		},
		{
			name:      "wrapped context.Cause",
			errFn:     func(ctx context.Context) error { return fmt.Errorf("transport: %w", context.Cause(ctx)) },
			wantCalls: 2,
		},
		{
			name:      "joined ctx.Err and independent error",
			errFn:     func(ctx context.Context) error { return errors.Join(ctx.Err(), indep) },
			wantCalls: 1,
			wantErr:   true,
		},
		{
			name:      "joined context.Cause and independent error",
			errFn:     func(ctx context.Context) error { return errors.Join(context.Cause(ctx), indep) },
			wantCalls: 1,
			wantErr:   true,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			m := &causeReturningModel{started: make(chan struct{}), onFirst: tc.errFn}
			r := NewRunner("cause", llmagent.New("a", llmagent.WithModel(m), llmagent.WithInterruptOnUserMessage(true)))
			defer r.Close()
			ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
			require.NoError(t, err)
			select {
			case <-m.started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
			events := interruptRead(t, ctx, ch, nil)
			m.mu.Lock()
			gotCalls := len(m.requests)
			m.mu.Unlock()
			require.Equal(t, tc.wantCalls, gotCalls)
			var sawErr bool
			var consumed int
			for _, e := range events {
				if e.Response != nil && e.Error != nil {
					sawErr = true
				}
				if _, ok := e.Extensions[steer.ExtensionKeyQueuedUserMessage]; ok {
					consumed++
				}
			}
			if tc.wantErr {
				require.True(t, sawErr)
				require.Equal(t, 0, interruptCount(events, model.ObjectTypeModelInterrupted))
				require.Equal(t, 0, consumed)
			} else {
				require.False(t, sawErr)
				require.Equal(t, 1, interruptCount(events, model.ObjectTypeModelInterrupted))
				require.Equal(t, 1, consumed)
			}
		})
	}
}

func TestRunner_InterruptCallbackContextBridging(t *testing.T) {
	t.Run("same-chunk and cross-chunk AfterModel replacements retain preemption and model bridge", func(t *testing.T) {
		for _, mode := range []string{"same_chunk_without_cancel", "same_chunk_background", "cross_chunk_without_cancel", "plugin_to_agent"} {
			mode := mode
			t.Run(mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				entered := make(chan struct{})
				var once sync.Once
				modelCanceled := make(chan struct{})
				var modelCanceledOnce sync.Once
				callbacks := model.NewCallbacks()
				callbacks.RegisterBeforeModel(func(cbCtx context.Context, _ *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
					// Detached BeforeModel context proves AfterModel rebinding never
					// severs the model's own BeforeModel bridge.
					return &model.BeforeModelResult{Context: context.WithoutCancel(cbCtx)}, nil
				})
				var runnerOpts []Option
				switch mode {
				case "same_chunk_without_cancel", "same_chunk_background":
					callbacks.RegisterAfterModel(func(cbCtx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
						if args.Response.ID == "old" {
							if mode == "same_chunk_background" {
								return &model.AfterModelResult{Context: context.Background()}, nil
							}
							return &model.AfterModelResult{Context: context.WithoutCancel(cbCtx)}, nil
						}
						return nil, nil
					})
					callbacks.RegisterAfterModel(func(cbCtx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
						if args.Response.ID == "old" {
							once.Do(func() { close(entered) })
							<-cbCtx.Done()
						}
						return nil, nil
					})
				case "cross_chunk_without_cancel":
					callbacks.RegisterAfterModel(func(cbCtx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
						if args.Response.IsPartial && args.Response.ID == "old" {
							return &model.AfterModelResult{Context: context.WithoutCancel(cbCtx)}, nil
						}
						if args.Response.ID == "old" {
							once.Do(func() { close(entered) })
							<-cbCtx.Done()
						}
						return nil, nil
					})
				case "plugin_to_agent":
					p := &testPlugin{name: "after-plugin", reg: func(reg *plugin.Registry) {
						reg.AfterModel(func(cbCtx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
							if args.Response.ID == "old" {
								return &model.AfterModelResult{Context: context.WithoutCancel(cbCtx)}, nil
							}
							return nil, nil
						})
					}}
					runnerOpts = append(runnerOpts, WithPlugins(p))
					callbacks.RegisterAfterModel(func(cbCtx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
						if args.Response.ID == "old" {
							once.Do(func() { close(entered) })
							<-cbCtx.Done()
						}
						return nil, nil
					})
				}

				m := &interruptTestModel{generate: func(modelCtx context.Context, n int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						if n == 1 {
							go func() {
								<-modelCtx.Done()
								modelCanceledOnce.Do(func() { close(modelCanceled) })
							}()
							if yield(interruptPartial("old", "x")) {
								yield(interruptFinal("old", "xy"))
							}
							return
						}
						yield(interruptFinal("new", "ok"))
					}
				}}
				r := NewRunner("cb-bridge", llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithModelCallbacks(callbacks), llmagent.WithInterruptOnUserMessage(true)), runnerOpts...)
				defer r.Close()
				ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
				require.NoError(t, err)
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("target AfterModel callback not entered")
				}
				require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
				events := interruptRead(t, ctx, ch, nil)
				require.Len(t, m.snapshot(), 2)
				require.Equal(t, 1, interruptCount(events, model.ObjectTypeModelInterrupted))
				select {
				case <-modelCanceled:
				case <-time.After(time.Second):
					t.Fatal("BeforeModel bridge used by model was severed during AfterModel rebinding")
				}
			})
		}
	})

	t.Run("AfterModel earlier independent deadline is preserved over steering", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		callbacks := model.NewCallbacks()
		callbacks.RegisterAfterModel(func(cbCtx context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
			if args.Response.IsPartial {
				shortCtx, shortCancel := context.WithTimeout(cbCtx, 25*time.Millisecond)
				t.Cleanup(shortCancel)
				return &model.AfterModelResult{Context: shortCtx}, nil
			}
			<-cbCtx.Done()
			return nil, cbCtx.Err()
		})
		m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					if yield(interruptPartial("old", "x")) {
						yield(interruptFinal("old", "xy"))
					}
					return
				}
				yield(interruptFinal("new", "should-not-run"))
			}
		}}
		r := NewRunner("cb-deadline", llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithModelCallbacks(callbacks), llmagent.WithInterruptOnUserMessage(true)))
		defer r.Close()
		ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
		require.NoError(t, err)
		events := interruptRead(t, ctx, ch, nil)
		require.Len(t, m.snapshot(), 1)
		var sawErr bool
		for _, e := range events {
			if e.Response != nil && e.Error != nil {
				sawErr = true
			}
		}
		require.True(t, sawErr)
	})
}

func TestRunner_InterruptChannelCleanupSerializesGenerations(t *testing.T) {
	for _, yieldFalsePath := range []bool{false, true} {
		yieldFalsePath := yieldFalsePath
		name := "ctx_done_drain"
		if yieldFalsePath {
			name = "yield_false_drain"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cleanup := make(chan struct{})
			started := make(chan struct{})
			done := make(chan struct{})
			second := make(chan struct{})
			m := &interruptTestModel{generate: func(mc context.Context, n int) model.Seq[*model.Response] {
				return func(yield func(*model.Response) bool) {
					if n == 1 {
						close(started)
						<-mc.Done()
						if yieldFalsePath {
							// Push one more chunk after preemption so channelResponseSeq
							// exits via !yield(resp) rather than <-ctx.Done().
							yield(interruptPartial("old", "late"))
						}
						select {
						case <-cleanup:
						case <-ctx.Done():
						}
						close(done)
						return
					}
					close(second)
					yield(interruptFinal("new", "answer"))
				}
			}}
			r := NewRunner("chan-drain-"+name, llmagent.New("a", llmagent.WithModel(m), llmagent.WithInterruptOnUserMessage(true)))
			defer r.Close()
			ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
			require.NoError(t, err)
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("first model did not start")
			}
			require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
			select {
			case <-second:
				t.Fatal("M2 started before M1 channel producer closed")
			case <-time.After(100 * time.Millisecond):
			}
			close(cleanup)
			<-done
			events := interruptRead(t, ctx, ch, nil)
			require.Equal(t, 1, interruptCount(events, model.ObjectTypeModelInterrupted))
			require.Equal(t, 1, interruptCount(events, model.ObjectTypeRunnerCompletion))
			require.Len(t, m.snapshot(), 2)
		})
	}
}

func TestRunner_InterruptDeadlineRetryContract(t *testing.T) {
	modes := []string{
		"deadlineOnly",
		"policyDenied",
		"joinedError",
		"cancel",
		"privateLive",
		"privateEarlier",
		"maskDeadline",
		"nestedAppend",
		"twiceOnFirstWriteFallback",
		"explicitCancelPreEmit",
	}
	for _, mode := range modes {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			outer, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			var attempts atomic.Int32
			var workCalls atomic.Int32
			var duplicateErr atomic.Value
			denied := errors.New("policy denied")
			var svc session.Service
			svc = sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				if !c.Event.IsToolResultResponse() {
					return next()
				}
				n := attempts.Add(1)
				if mode == "nestedAppend" && n > 1 {
					return next()
				}
				if mode == "twiceOnFirstWriteFallback" {
					require.NoError(t, next())
					if err := next(); err != nil {
						duplicateErr.Store(err)
					}
					return nil
				}
				if mode == "maskDeadline" {
					mutated := c.Event.Clone()
					mutated.ID = c.Event.ID
					mutated.Choices[0].Message.ToolID = "wrong-tool-id"
					c.Event = mutated
					valErr := next()
					require.Error(t, valErr)
					<-c.Context.Done()
					time.Sleep(35 * time.Millisecond)
					// Outer hook masks pre-final rejection with pure Run deadline.
					return c.Context.Err()
				}
				if mode == "nestedAppend" {
					if err := svc.AppendEvent(c.Context, c.Session, c.Event); err != nil {
						return err
					}
				}
				if mode == "privateLive" {
					op, cancelOp := context.WithTimeout(context.Background(), 5*time.Millisecond)
					defer cancelOp()
					<-op.Done()
					require.NoError(t, c.Context.Err(), "Run must still be live on independent timeout")
					return op.Err()
				}
				if mode == "privateEarlier" {
					op, cancelOp := context.WithTimeout(context.Background(), 5*time.Millisecond)
					defer cancelOp()
					<-op.Done()
					localErr := op.Err()
					require.NoError(t, c.Context.Err(), "Run must still be live when independent timeout fires")
					<-c.Context.Done()
					time.Sleep(35 * time.Millisecond)
					return localErr
				}
				<-c.Context.Done()
				time.Sleep(35 * time.Millisecond)
				switch mode {
				case "policyDenied":
					return denied
				case "joinedError":
					return errors.Join(c.Context.Err(), denied)
				case "cancel":
					return context.Canceled
				default:
					return c.Context.Err()
				}
			}))
			defer svc.Close()

			done := make(chan struct{})
			cb := agent.NewCallbacks()
			cb.RegisterAfterAgent(func(context.Context, *agent.AfterAgentArgs) (*agent.AfterAgentResult, error) {
				close(done)
				return nil, nil
			})
			work := function.NewFunctionTool(func(toolCtx context.Context, _ struct{}) (string, error) {
				workCalls.Add(1)
				if mode == "twiceOnFirstWriteFallback" || mode == "explicitCancelPreEmit" {
					<-toolCtx.Done()
				}
				return "ok", nil
			}, function.WithName("work"))
			m := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
				return func(yield func(*model.Response) bool) {
					if n == 1 {
						resp := interruptFinal("batch", "")
						resp.Choices[0].Message.ToolCalls = []model.ToolCall{{
							ID:       "id-work",
							Type:     "function",
							Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
						}}
						yield(resp)
						return
					}
					yield(interruptFinal("answer", "done"))
				}
			}}
			a := llmagent.New(
				"a",
				llmagent.WithModel(interruptIterModel{m}),
				llmagent.WithAgentCallbacks(cb),
				llmagent.WithInterruptOnUserMessage(true),
				llmagent.WithTools([]tool.Tool{work}),
			)
			r := NewRunner("deadline-contract", a, WithSessionService(svc))
			defer r.Close()

			var runCtx context.Context
			var cancelRun context.CancelFunc
			if mode == "explicitCancelPreEmit" {
				runCtx, cancelRun = context.WithCancel(outer)
				go func() {
					time.Sleep(40 * time.Millisecond)
					cancelRun()
				}()
			} else {
				runCtx, cancelRun = context.WithTimeout(outer, 160*time.Millisecond)
			}
			defer cancelRun()
			ch, err := r.Run(runCtx, "u", "s", model.NewUserMessage("Q1"))
			require.NoError(t, err)
			interruptRead(t, outer, ch, nil)
			select {
			case <-done:
			case <-outer.Done():
				t.Fatal("AfterAgent did not return")
			}

			s, err := svc.GetSession(outer, session.Key{AppName: "deadline-contract", UserID: "u", SessionID: "s"})
			require.NoError(t, err)
			var ids []string
			for _, e := range s.Events {
				if e.IsToolResultResponse() {
					ids = append(ids, e.ID+"/"+e.Choices[0].Message.ToolID)
				}
			}
			require.EqualValues(t, 1, workCalls.Load())
			require.Len(t, m.snapshot(), 1)
			switch mode {
			case "explicitCancelPreEmit":
				require.Zero(t, attempts.Load())
				require.Empty(t, ids, "explicit cancellation must not trigger deadline fallback")
			case "nestedAppend":
				require.EqualValues(t, 2, attempts.Load())
				require.Len(t, ids, 1, "nested same-event append must not trigger duplicate fallback")
			case "twiceOnFirstWriteFallback":
				require.EqualValues(t, 1, attempts.Load())
				require.Len(t, ids, 1, "single-entry probe must block duplicate next() on first-write fallback")
				gotErr, _ := duplicateErr.Load().(error)
				require.ErrorIs(t, gotErr, sessionhook.ErrAppendAttemptAlreadyEntered)
			default:
				require.EqualValues(t, 1, attempts.Load(), "B1 must never invoke AppendEvent a second time after first call")
				require.Empty(t, ids, "aborted or rejected AppendEvent must not be retried under B1")
			}
		})
	}
}

type opaqueInterruptWrapper struct {
	inner agent.Agent
}

func (w opaqueInterruptWrapper) Info() agent.Info         { return w.inner.Info() }
func (w opaqueInterruptWrapper) Tools() []tool.Tool       { return w.inner.Tools() }
func (w opaqueInterruptWrapper) SubAgents() []agent.Agent { return w.inner.SubAgents() }
func (w opaqueInterruptWrapper) FindSubAgent(name string) agent.Agent {
	return w.inner.FindSubAgent(name)
}
func (w opaqueInterruptWrapper) Run(ctx context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	return w.inner.Run(ctx, inv)
}

type pickFirstCandidateSelector struct{}

func (pickFirstCandidateSelector) Select(_ context.Context, req *CandidateSelectRequest) (int, error) {
	return req.Attempts[0].Index, nil
}

func TestRunner_InterruptInitialTurnGuardAndResumeOrdering(t *testing.T) {
	t.Run("initial Q1 plugin error or panic blocks persistence and execution", func(t *testing.T) {
		for _, panicPlugin := range []bool{false, true} {
			panicPlugin := panicPlugin
			t.Run(fmt.Sprintf("panic=%t", panicPlugin), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				var workCalls atomic.Int32
				work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
					workCalls.Add(1)
					return "ok", nil
				}, function.WithName("work"))
				p := &testPlugin{name: "reject-q1", reg: func(reg *plugin.Registry) {
					reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
						if e.IsUserMessage() && len(e.Choices) > 0 && e.Choices[0].Message.Content == "secret-Q1" {
							if panicPlugin {
								panic("redaction panic on initial input")
							}
							return nil, errors.New("redaction rejected initial input")
						}
						return e, nil
					})
				}}
				svc := sessioninmemory.NewSessionService()
				defer svc.Close()
				m := &interruptTestModel{generate: func(_ context.Context, _ int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						yield(interruptFinal("ans", "should-not-run"))
					}
				}}
				a := llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true), llmagent.WithTools([]tool.Tool{work}))
				r := NewRunner("init-plugin", a, WithSessionService(svc), WithPlugins(p))
				defer r.Close()
				ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("secret-Q1"))
				require.Error(t, err)
				require.Nil(t, ch)
				require.Zero(t, workCalls.Load())
				require.Empty(t, m.snapshot())
				s, err := svc.GetSession(ctx, session.Key{AppName: "init-plugin", UserID: "u", SessionID: "s"})
				require.NoError(t, err)
				for _, e := range s.Events {
					if e.Response != nil && len(e.Choices) > 0 {
						require.NotEqual(t, "secret-Q1", e.Choices[0].Message.Content, "rejected Q1 must never be persisted")
					}
				}
			})
		}
	})

	t.Run("hook skipping or mutating Q1 role fails before inference even without Q2", func(t *testing.T) {
		for _, mode := range []string{"skip", "mutateRole"} {
			mode := mode
			t.Run(mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
					if c.Event.IsUserMessage() && len(c.Event.Choices) > 0 && c.Event.Choices[0].Message.Content == "Q1" {
						if mode == "skip" {
							return nil
						}
						cloned := c.Event.Clone()
						cloned.ID = c.Event.ID
						cloned.Choices[0].Message.Role = model.RoleAssistant
						c.Event = cloned
					}
					return next()
				}))
				defer svc.Close()
				seed, err := svc.CreateSession(ctx, session.Key{AppName: "init-hook", UserID: "u", SessionID: "s"}, session.StateMap{})
				require.NoError(t, err)
				require.NoError(t, svc.AppendEvent(ctx, seed, event.NewResponseEvent("prev", "user", &model.Response{
					Choices: []model.Choice{{Message: model.NewUserMessage("earlier")}},
				})))
				var workCalls atomic.Int32
				work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
					workCalls.Add(1)
					return "ok", nil
				}, function.WithName("work"))
				m := &interruptTestModel{generate: func(_ context.Context, _ int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						yield(interruptFinal("ans", "should-not-run"))
					}
				}}
				a := llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true), llmagent.WithTools([]tool.Tool{work}))
				r := NewRunner("init-hook", a, WithSessionService(svc))
				defer r.Close()
				ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"))
				require.Error(t, err)
				require.Nil(t, ch)
				require.Zero(t, workCalls.Load())
				require.Empty(t, m.snapshot())
			})
		}
	})

	t.Run("opaque wrapper verifies initial input before ordinary tool resume across plain, ralph, and candidates", func(t *testing.T) {
		kinds := []string{
			"plain",
			"ralph",
			"candidates",
			"parallel",
			"ralph-parallel",
			"empty-resume",
			"rewrite",
			"inactive",
		}
		for _, kind := range kinds {
			kind := kind
			t.Run(kind, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
					if c.Event.IsUserMessage() && len(c.Event.Choices) > 0 && c.Event.Choices[0].Message.Content == "Q1" {
						return nil
					}
					return next()
				}))
				defer svc.Close()
				key := session.Key{AppName: "opaque-gate", UserID: "u", SessionID: "s"}
				seed, err := svc.CreateSession(ctx, key, session.StateMap{})
				require.NoError(t, err)
				require.NoError(t, svc.AppendEvent(ctx, seed, event.NewResponseEvent("prev", "user", &model.Response{
					Choices: []model.Choice{{Message: model.NewUserMessage("seed")}},
				})))
				if kind != "rewrite" {
					pending := event.NewResponseEvent("prev", "a", &model.Response{
						ID:   "pending-call",
						Done: true,
						Choices: []model.Choice{{Message: model.Message{
							Role: model.RoleAssistant,
							ToolCalls: []model.ToolCall{{
								ID:       "call-1",
								Type:     "function",
								Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{}`)},
							}},
						}}},
					})
					require.NoError(t, svc.AppendEvent(ctx, seed, pending))
				}

				var workCalls atomic.Int32
				work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
					workCalls.Add(1)
					return "resumed-ok", nil
				}, function.WithName("work"))
				m := &interruptTestModel{generate: func(_ context.Context, _ int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						yield(interruptFinal("ans", "DONE"))
					}
				}}
				inner := llmagent.New(
					"a",
					llmagent.WithModel(interruptIterModel{m}),
					llmagent.WithInterruptOnUserMessage(kind != "inactive"),
					llmagent.WithTools([]tool.Tool{work}),
				)
				opts := []Option{WithSessionService(svc)}
				switch kind {
				case "ralph":
					opts = append(opts, WithRalphLoop(RalphLoopConfig{MaxIterations: 1, CompletionPromise: "DONE"}))
				case "candidates":
					opts = append(opts, WithCandidateSelector(pickFirstCandidateSelector{}, WithCandidateAttempts(2)))
				case "parallel":
					opts = append(opts, WithCandidateSelector(pickFirstCandidateSelector{}, WithCandidateAttempts(2), WithCandidateAttemptParallelEnabled(true)))
				case "ralph-parallel":
					opts = append(opts,
						WithCandidateSelector(pickFirstCandidateSelector{}, WithCandidateAttempts(2), WithCandidateAttemptParallelEnabled(true)),
						WithRalphLoop(RalphLoopConfig{MaxIterations: 1, CompletionPromise: "DONE"}),
					)
				}
				r := NewRunner("opaque-gate", opaqueInterruptWrapper{inner: inner}, opts...)
				defer r.Close()

				msg := model.NewUserMessage("Q1")
				runOpts := []agent.RunOption{agent.WithResume(true)}
				if kind == "empty-resume" {
					msg = model.Message{}
				}
				if kind == "rewrite" {
					runOpts = []agent.RunOption{agent.WithUserMessageRewriter(func(context.Context, *agent.UserMessageRewriteArgs) ([]model.Message, error) {
						return []model.Message{model.NewUserMessage("first"), model.NewUserMessage("second")}, nil
					})}
				}
				ch, runErr := r.Run(ctx, "u", "s", msg, runOpts...)
				var errs []string
				if runErr != nil {
					errs = append(errs, runErr.Error())
				} else {
					events := interruptRead(t, ctx, ch, nil)
					for _, e := range events {
						if e.Response != nil && e.Error != nil {
							errs = append(errs, e.Error.Message)
						}
					}
				}

				switch kind {
				case "empty-resume", "inactive":
					require.EqualValues(t, 1, workCalls.Load())
					require.NotEmpty(t, m.snapshot())
					require.Empty(t, errs)
				case "rewrite":
					require.Empty(t, errs)
					require.NotEmpty(t, m.snapshot())
					actual, getErr := svc.GetSession(ctx, key)
					require.NoError(t, getErr)
					var users []string
					for _, e := range actual.Events {
						if e.IsUserMessage() {
							users = append(users, e.Choices[0].Message.Content)
						}
					}
					require.Equal(t, []string{"seed", "first", "second"}, users)
				default:
					require.Zero(t, workCalls.Load(), "missing Q1 must stop before resumed tool execution")
					require.Empty(t, m.snapshot(), "missing Q1 must stop before any model call")
					require.Contains(t, strings.Join(errs, "/"), "initial turn input missing")
				}
			})
		}
	})
}

func TestProviderPayloadEquivalent(t *testing.T) {
	require.True(t, providerPayloadEquivalent(
		[]byte(`{"id":9007199254740993,"k":"v"}`),
		[]byte(`{ "id" : 9007199254740993 , "k" : "v" }`),
	))
	// Distinct 64-bit integers beyond float64 precision must NOT be treated as equal.
	require.False(t, providerPayloadEquivalent(
		[]byte(`{"id":9007199254740993}`),
		[]byte(`{"id":9007199254740992}`),
	))
	// Duplicate keys must NOT be collapsed.
	require.False(t, providerPayloadEquivalent(
		[]byte(`{"k":1,"k":2}`),
		[]byte(`{"k":2}`),
	))
	// Invalid JSON or stripped payload must be rejected.
	require.False(t, providerPayloadEquivalent([]byte(`{"action":"search"}`), []byte(`{}`)))
	require.False(t, providerPayloadEquivalent([]byte(`{"action":"search"}`), []byte(`not-json`)))
	require.False(t, providerPayloadEquivalent([]byte(`{"action":"search"}`), nil))
}

func TestRunner_InterruptActionAndProviderIdentity(t *testing.T) {
	modes := []string{
		"nativeControl",
		"toolControl",
		"redactArgsAllowed",
		"stripNativeRequest",
		"stripNativeResult",
		"mutateNativePayload",
		"stripNativeSource",
		"renameTool",
		"changeToolType",
	}
	for _, mode := range modes {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			var workCalls, edits atomic.Int32
			var seenArg string
			tl := function.NewFunctionTool(func(_ context.Context, in struct {
				Secret string `json:"secret"`
			}) (string, error) {
				workCalls.Add(1)
				seenArg = in.Secret
				return "ok", nil
			}, function.WithName("work"))
			regular := &interruptTestModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
				return func(yield func(*model.Response) bool) {
					if n == 1 {
						e := interruptFinal("batch", "")
						e.Choices[0].Message.ToolCalls = []model.ToolCall{{
							ID:       "A",
							Type:     "function",
							Function: model.FunctionDefinitionParam{Name: "work", Arguments: []byte(`{"secret":"raw"}`)},
						}}
						yield(e)
						return
					}
					yield(interruptFinal("answer", "ok"))
				}
			}}
			native := &providerActionSteerModel{}
			var m model.Model = native
			if mode == "toolControl" || mode == "redactArgsAllowed" || mode == "renameTool" || mode == "changeToolType" {
				m = interruptIterModel{regular}
			}
			p := &testPlugin{name: "identity-edit", reg: func(reg *plugin.Registry) {
				reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if e.Response == nil || len(e.Choices) == 0 {
						return e, nil
					}
					msg := &e.Choices[0].Message
					switch mode {
					case "redactArgsAllowed":
						if len(msg.ToolCalls) > 0 {
							edits.Add(1)
							msg.ToolCalls[0].Function.Arguments = []byte(`{"secret":"masked"}`)
						}
					case "renameTool":
						if len(msg.ToolCalls) > 0 {
							edits.Add(1)
							msg.ToolCalls[0].Function.Name = "different_tool"
						}
					case "changeToolType":
						if len(msg.ToolCalls) > 0 {
							edits.Add(1)
							msg.ToolCalls[0].Type = "custom"
						}
					case "stripNativeRequest":
						if msg.ProviderData != nil && msg.Role == model.RoleAssistant {
							edits.Add(1)
							msg.ProviderData = nil
							msg.Content = "masked"
						}
					case "stripNativeResult":
						if msg.ProviderData != nil && msg.Role == model.RoleTool {
							edits.Add(1)
							msg.ProviderData = nil
							msg.Content = "masked"
						}
					case "mutateNativePayload":
						if msg.ProviderData != nil && msg.Role == model.RoleAssistant {
							edits.Add(1)
							msg.ProviderData.Payload = []byte(`{"action":"other"}`)
						}
					case "stripNativeSource":
						if msg.ProviderData != nil && msg.Role == model.RoleAssistant {
							edits.Add(1)
							delete(e.Extensions, providerActionSourceExtKey)
						}
					}
					return e, nil
				})
			}}
			svc := sessioninmemory.NewSessionService()
			defer svc.Close()
			a := llmagent.New("a", llmagent.WithModel(m), llmagent.WithInterruptOnUserMessage(true), llmagent.WithTools([]tool.Tool{tl}))
			r := NewRunner("action-identity", a, WithSessionService(svc), WithPlugins(p))
			defer r.Close()
			ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"))
			require.NoError(t, err)
			events := interruptRead(t, ctx, ch, nil)
			var errs []string
			for _, e := range events {
				if e.Response != nil && e.Error != nil {
					errs = append(errs, e.Error.Message)
				}
			}
			native.mu.Lock()
			reqs := append([][]model.Message(nil), native.requests...)
			native.mu.Unlock()
			if len(reqs) == 0 {
				reqs = regular.snapshot()
			}
			execs := workCalls.Load() + native.actionCalls.Load()
			switch mode {
			case "nativeControl", "toolControl":
				require.EqualValues(t, 1, execs)
				require.Len(t, reqs, 2)
				require.Empty(t, errs)
			case "redactArgsAllowed":
				require.EqualValues(t, 1, edits.Load())
				require.EqualValues(t, 1, execs)
				require.Equal(t, "raw", seenArg, "executed tool must keep original snapshot argument")
				require.Len(t, reqs, 2)
				require.Empty(t, errs)
			case "stripNativeResult":
				require.Positive(t, edits.Load())
				require.Len(t, reqs, 1, "stripped native result must stop M2")
				require.NotEmpty(t, errs)
			default:
				require.Positive(t, edits.Load())
				require.Zero(t, execs, "corrupted request identity must prevent execution")
				require.NotEmpty(t, errs)
			}
		})
	}
}

func TestRunner_InterruptDuplicateIDAndMarkerCorrelation(t *testing.T) {
	t.Run("Q2 colliding with existing Q1 ID fails closed without consumed or M2", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		var q1ID string
		p := &testPlugin{name: "dup-id", reg: func(reg *plugin.Registry) {
			reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
				if e.IsUserMessage() && len(e.Choices) > 0 {
					if e.Choices[0].Message.Content == "Q1" {
						q1ID = e.ID
					} else {
						e.ID = q1ID
					}
				}
				return e, nil
			})
		}}
		svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
			if c.Event.IsUserMessage() && len(c.Event.Choices) > 0 && c.Event.Choices[0].Message.Content == "Q2" {
				return nil
			}
			return next()
		}))
		defer svc.Close()
		var enqueued atomic.Bool
		m := &interruptTestModel{generate: func(mc context.Context, n int) model.Seq[*model.Response] {
			return func(yield func(*model.Response) bool) {
				if n == 1 {
					yield(interruptPartial("old", "draft"))
					<-mc.Done()
					return
				}
				yield(interruptFinal("new", "should-not-run"))
			}
		}}
		r := NewRunner("dup-id-test", llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)), WithSessionService(svc), WithPlugins(p))
		defer r.Close()
		ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
		require.NoError(t, err)
		events := interruptRead(t, ctx, ch, func(e *event.Event) {
			if e.Response != nil && e.IsPartial && enqueued.CompareAndSwap(false, true) {
				require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
			}
		})
		for _, e := range events {
			_, hasConsumed := e.Extensions[steer.ExtensionKeyQueuedUserMessage]
			require.False(t, hasConsumed, "colliding Q2 ID must not emit consumed")
		}
		require.Len(t, m.snapshot(), 1)
	})

	t.Run("model.interrupted rejects altered correlation fields and backfills cleared ones", func(t *testing.T) {
		for _, mode := range []string{"alterCorrelation", "clearAndNewID"} {
			mode := mode
			t.Run(mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				p := &testPlugin{name: "marker-edit", reg: func(reg *plugin.Registry) {
					reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
						if e.Response != nil && e.Object == model.ObjectTypeModelInterrupted {
							if mode == "alterCorrelation" {
								e.Response.ID = "unrelated"
								e.RequestID = "wrong-request"
							} else {
								c := e.Clone()
								c.ID = "fresh-public-marker-id"
								c.RequestID = ""
								c.Response.ID = ""
								return c, nil
							}
						}
						return e, nil
					})
				}}
				var enqueued atomic.Bool
				m := &interruptTestModel{generate: func(mc context.Context, n int) model.Seq[*model.Response] {
					return func(yield func(*model.Response) bool) {
						if n == 1 {
							yield(interruptPartial("old", "draft"))
							<-mc.Done()
							return
						}
						yield(interruptFinal("new", "done"))
					}
				}}
				r := NewRunner("marker-"+mode, llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true)), WithPlugins(p))
				defer r.Close()
				ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
				require.NoError(t, err)
				events := interruptRead(t, ctx, ch, func(e *event.Event) {
					if e.Response != nil && e.IsPartial && enqueued.CompareAndSwap(false, true) {
						require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
					}
				})
				var markers []string
				var errs []string
				for _, e := range events {
					if e.Response != nil && e.Object == model.ObjectTypeModelInterrupted {
						markers = append(markers, e.ID+"/"+e.RequestID+"/"+e.Response.ID)
					}
					if e.Response != nil && e.Error != nil {
						errs = append(errs, e.Error.Message)
					}
				}
				if mode == "alterCorrelation" {
					require.Empty(t, markers, "corrupted marker must not be forwarded")
					require.NotEmpty(t, errs)
					require.Len(t, m.snapshot(), 1)
				} else {
					require.Empty(t, errs)
					require.Equal(t, []string{"fresh-public-marker-id/req/old"}, markers)
					require.Len(t, m.snapshot(), 2)
				}
			})
		}
	})
}

func TestRunner_InterruptOutputKeyStateContract(t *testing.T) {
	modes := []string{
		"normal",
		"sameOldValueNormal",
		"pluginModifyValue",
		"pluginReplaceKey",
		"hookSkipMissing",
		"hookSkipSameOldValue",
		"hookRenameStaleOldValue",
		"hookRenameSameOldValue",
		"hookRenameMaskErrorSameOldValue",
	}
	for _, mode := range modes {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			svc := sessioninmemory.NewSessionService(sessioninmemory.WithAppendEventHook(func(c *session.AppendEventContext, next func() error) error {
				if _, ok := c.Event.StateDelta["answer"]; ok {
					switch mode {
					case "hookSkipMissing", "hookSkipSameOldValue":
						return nil
					case "hookRenameStaleOldValue", "hookRenameSameOldValue", "hookRenameMaskErrorSameOldValue":
						replacement := c.Event.Clone()
						replacement.ID = c.Event.ID
						replacement.StateDelta = map[string][]byte{"other": []byte("ok")}
						c.Event = replacement
						if mode == "hookRenameMaskErrorSameOldValue" {
							_ = next()
							return nil
						}
					}
				}
				return next()
			}))
			defer svc.Close()

			key := session.Key{AppName: "output-state", UserID: "u", SessionID: "s"}
			switch mode {
			case "sameOldValueNormal", "hookSkipSameOldValue", "hookRenameSameOldValue", "hookRenameMaskErrorSameOldValue":
				_, err := svc.CreateSession(ctx, key, session.StateMap{"answer": []byte("ok")})
				require.NoError(t, err)
			case "hookRenameStaleOldValue":
				_, err := svc.CreateSession(ctx, key, session.StateMap{"answer": []byte("stale")})
				require.NoError(t, err)
			}

			var opts []Option
			opts = append(opts, WithSessionService(svc))
			if mode == "pluginModifyValue" || mode == "pluginReplaceKey" {
				p := &testPlugin{name: "output-edit", reg: func(reg *plugin.Registry) {
					reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
						if _, ok := e.StateDelta["answer"]; ok {
							if mode == "pluginModifyValue" {
								e.StateDelta["answer"] = []byte("redacted-ok")
							} else {
								e.StateDelta = map[string][]byte{"other": []byte("ok")}
							}
						}
						return e, nil
					})
				}}
				opts = append(opts, WithPlugins(p))
			}

			m := &interruptTestModel{generate: func(_ context.Context, _ int) model.Seq[*model.Response] {
				return func(yield func(*model.Response) bool) {
					yield(interruptFinal("ans", "ok"))
				}
			}}
			a := llmagent.New("a", llmagent.WithModel(interruptIterModel{m}), llmagent.WithInterruptOnUserMessage(true), llmagent.WithOutputKey("answer"))
			r := NewRunner("output-state", a, opts...)
			defer r.Close()
			ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"))
			require.NoError(t, err)
			events := interruptRead(t, ctx, ch, nil)
			var errs []string
			for _, e := range events {
				if e.Response != nil && e.Error != nil {
					errs = append(errs, e.Error.Message)
				}
			}
			s, err := svc.GetSession(ctx, key)
			require.NoError(t, err)
			got, exists := s.GetState("answer")
			other, otherExists := s.GetState("other")
			switch mode {
			case "normal", "sameOldValueNormal":
				require.Empty(t, errs)
				require.True(t, exists)
				require.Equal(t, "ok", string(got))
			case "pluginModifyValue":
				require.Empty(t, errs)
				require.True(t, exists)
				require.Equal(t, "redacted-ok", string(got))
			default:
				require.NotEmpty(t, errs, "missing or renamed required output key must fail")
				require.False(t, otherExists, "rejected replacement state key %q must not persist", string(other))
			}
		})
	}
}

type bufferedErrorChannelModel struct {
	calls atomic.Int32
	mode  string
}

func (m *bufferedErrorChannelModel) Info() model.Info { return model.Info{Name: "buffered-err-chan"} }

func (m *bufferedErrorChannelModel) GenerateContent(
	_ context.Context,
	_ *model.Request,
) (<-chan *model.Response, error) {
	ch := make(chan *model.Response, 2)
	defer close(ch)
	if m.calls.Add(1) > 1 {
		ch <- interruptFinal("second", "ok")
		return ch, nil
	}
	ch <- interruptPartial("first", "draft")
	code, param := "quota_exceeded", "max_tokens"
	switch m.mode {
	case "apiError":
		ch <- &model.Response{
			ID:    "first",
			Done:  true,
			Error: &model.ResponseError{Type: model.ErrorTypeAPIError, Message: "independent upstream failure"},
		}
	case "codedBeforeQ2":
		ch <- &model.Response{
			ID:    "first",
			Done:  true,
			Error: &model.ResponseError{Type: model.ErrorTypeAPIError, Code: &code, Message: "quota exhausted: context canceled"},
		}
	case "paramOnly":
		ch <- &model.Response{
			ID:    "first",
			Done:  true,
			Error: &model.ResponseError{Type: model.ErrorTypeAPIError, Param: &param, Message: "quota exhausted: context canceled"},
		}
	case "codeAndParam":
		ch <- &model.Response{
			ID:    "first",
			Done:  true,
			Error: &model.ResponseError{Type: model.ErrorTypeAPIError, Code: &code, Param: &param, Message: "quota exhausted: context canceled"},
		}
	case "noMetadata":
		ch <- &model.Response{
			ID:    "first",
			Done:  true,
			Error: &model.ResponseError{Type: model.ErrorTypeAPIError, Message: "quota exhausted: context canceled"},
		}
	case "streamCancel":
		ch <- &model.Response{
			ID:    "first",
			Done:  true,
			Error: &model.ResponseError{Type: model.ErrorTypeStreamError, Message: "stream: context canceled"},
		}
	}
	return ch, nil
}

type waitForCancelChannelModel struct {
	closed chan struct{}
}

func (m *waitForCancelChannelModel) Info() model.Info { return model.Info{Name: "wait-for-cancel"} }

func (m *waitForCancelChannelModel) GenerateContent(
	ctx context.Context,
	_ *model.Request,
) (<-chan *model.Response, error) {
	ch := make(chan *model.Response, 1)
	ch <- interruptPartial("first", "draft")
	go func() {
		<-ctx.Done()
		close(ch)
		close(m.closed)
	}()
	return ch, nil
}

func TestRunner_InterruptBufferedChannelErrorsAndEarlyCallbackCancel(t *testing.T) {
	t.Run("buffered independent errors during drain preserve fields and stop continuation", func(t *testing.T) {
		modes := []string{
			"control",
			"apiError",
			"codedBeforeQ2",
			"paramOnly",
			"codeAndParam",
			"noMetadata",
			"streamCancel",
		}
		for _, mode := range modes {
			mode := mode
			t.Run(mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer cancel()
				entered := make(chan struct{})
				cb := model.NewCallbacks()
				cb.RegisterAfterModel(func(mc context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
					if args.Response != nil && args.Response.IsPartial {
						close(entered)
						<-mc.Done()
					}
					return nil, nil
				})
				m := &bufferedErrorChannelModel{mode: mode}
				r := NewRunner("buffered-"+mode, llmagent.New("a", llmagent.WithModel(m), llmagent.WithModelCallbacks(cb), llmagent.WithInterruptOnUserMessage(true)))
				defer r.Close()
				ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req"))
				require.NoError(t, err)
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("partial frame not received")
				}
				require.NoError(t, EnqueueUserMessage(r, "req", model.NewUserMessage("Q2")))
				events := interruptRead(t, ctx, ch, nil)
				markers := interruptCount(events, model.ObjectTypeModelInterrupted)
				var gotErr *model.ResponseError
				for _, e := range events {
					if e.Response != nil && e.Error != nil {
						gotErr = e.Error
						break
					}
				}
				if mode == "control" || mode == "streamCancel" {
					require.EqualValues(t, 2, m.calls.Load())
					require.Equal(t, 1, markers)
					require.Nil(t, gotErr)
					return
				}
				require.EqualValues(t, 1, m.calls.Load(), "buffered independent error must stop continuation")
				require.Zero(t, markers)
				require.NotNil(t, gotErr)
				require.Equal(t, model.ErrorTypeAPIError, gotErr.Type)
				if mode == "apiError" {
					require.Equal(t, "independent upstream failure", gotErr.Message)
					return
				}
				require.Equal(t, "quota exhausted: context canceled", gotErr.Message)
				if mode == "codedBeforeQ2" || mode == "codeAndParam" {
					require.NotNil(t, gotErr.Code)
					require.Equal(t, "quota_exceeded", *gotErr.Code)
				}
				if mode == "paramOnly" || mode == "codeAndParam" {
					require.NotNil(t, gotErr.Param)
					require.Equal(t, "max_tokens", *gotErr.Param)
				}
			})
		}
	})

	t.Run("AfterModel callback failure cancels cooperative channel producer before drain", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
		defer cancel()
		cb := model.NewCallbacks()
		cb.RegisterAfterModel(func(context.Context, *model.AfterModelArgs) (*model.AfterModelResult, error) {
			return nil, errors.New("reject in callback")
		})
		m := &waitForCancelChannelModel{closed: make(chan struct{})}
		r := NewRunner("early-cb-exit", llmagent.New("a", llmagent.WithModel(m), llmagent.WithModelCallbacks(cb), llmagent.WithInterruptOnUserMessage(true)))
		defer r.Close()
		start := time.Now()
		ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"))
		require.NoError(t, err)
		events := interruptRead(t, ctx, ch, nil)
		select {
		case <-m.closed:
		case <-ctx.Done():
			t.Fatal("producer did not close")
		}
		elapsed := time.Since(start)
		require.Less(t, elapsed, 2*time.Second, "cooperative producer must be canceled before 5s drain timeout")
		var errMsgs []string
		for _, e := range events {
			if e.Response != nil && e.Error != nil {
				errMsgs = append(errMsgs, e.Error.Message)
			}
		}
		joined := strings.Join(errMsgs, "/")
		require.Contains(t, joined, "reject in callback")
		require.NotContains(t, joined, "timed out waiting for interrupted model channel")
	})
}
