//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package processor

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/receipt"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/steer"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

type trackerHandoffDeadlineCtx struct {
	context.Context
	onDeadline func()
	fired      atomic.Bool
}

func (c *trackerHandoffDeadlineCtx) Deadline() (time.Time, bool) {
	if c.onDeadline != nil && c.fired.CompareAndSwap(false, true) {
		c.onDeadline()
	}
	return c.Context.Deadline()
}

func TestEmitFunctionResponseEventAndWait_TrackerClearHandoff(t *testing.T) {
	cases := []struct {
		name          string
		ctxMode       string // "expired", "canceled", "live"
		clearPhase    string // "before", "closed", "during"
		wantFallback  int32
		wantErrTarget error
	}{
		{
			name:          "cleared-before-entry-on-deadline",
			ctxMode:       "expired",
			clearPhase:    "before",
			wantFallback:  1,
			wantErrTarget: receipt.ErrTrackerClosed,
		},
		{
			name:          "closed-not-cleared-on-deadline",
			ctxMode:       "expired",
			clearPhase:    "closed",
			wantFallback:  1,
			wantErrTarget: receipt.ErrTrackerClosed,
		},
		{
			name:          "cleared-during-timeout-calc-on-deadline",
			ctxMode:       "expired",
			clearPhase:    "during",
			wantFallback:  1,
			wantErrTarget: receipt.ErrTrackerClosed,
		},
		{
			name:          "cleared-during-timeout-calc-on-explicit-cancel",
			ctxMode:       "canceled",
			clearPhase:    "during",
			wantFallback:  0,
			wantErrTarget: receipt.ErrTrackerClosed,
		},
		{
			name:          "cleared-during-timeout-calc-while-run-live",
			ctxMode:       "live",
			clearPhase:    "during",
			wantFallback:  0,
			wantErrTarget: receipt.ErrTrackerClosed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv := agent.NewInvocation(
				agent.WithInvocationID("inv-handoff"),
			)
			inv.AgentName = "assistant"
			steer.Attach(inv, steer.NewQueue())
			steer.EnableInterrupt(inv)
			tracker := receipt.NewTracker()
			receipt.Attach(inv, tracker)

			var fallbackCalls atomic.Int32
			appender.Attach(inv, func(ctx context.Context, evt *event.Event) error {
				require.True(t, appender.IsActiveDispatch(ctx), "fallback must dispatch with active policy")
				fallbackCalls.Add(1)
				return nil
			})

			var baseCtx context.Context
			var cancel context.CancelFunc
			switch tc.ctxMode {
			case "expired":
				baseCtx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			case "canceled":
				baseCtx, cancel = context.WithTimeout(context.Background(), time.Minute)
				cancel()
			case "live":
				baseCtx, cancel = context.WithTimeout(context.Background(), time.Minute)
			default:
				t.Fatalf("unknown ctxMode %q", tc.ctxMode)
			}
			defer cancel()

			runCtx := appender.WithActiveFallback(baseCtx, inv)
			switch tc.clearPhase {
			case "before":
				receipt.Clear(inv)
			case "closed":
				receipt.Close(inv, receipt.ErrTrackerClosed)
			case "during":
				runCtx = &trackerHandoffDeadlineCtx{
					Context: runCtx,
					onDeadline: func() {
						receipt.Clear(inv)
					},
				}
			default:
				t.Fatalf("unknown clearPhase %q", tc.clearPhase)
			}

			evt := event.NewResponseEvent(
				inv.InvocationID,
				inv.AgentName,
				&model.Response{
					Done: false,
					Choices: []model.Choice{{
						Index: 0,
						Message: model.Message{
							Role:     model.RoleTool,
							ToolID:   "call-1",
							ToolName: "work",
							Content:  `{"ok":true}`,
						},
					}},
				},
			)
			ch := make(chan *event.Event, 1)
			got, err := emitFunctionResponseEventAndWait(runCtx, inv, ch, evt)
			require.Nil(t, got)
			require.ErrorIs(t, err, tc.wantErrTarget)
			require.Equal(t, tc.wantFallback, fallbackCalls.Load())
		})
	}
}

type steerTestPlugin struct {
	name string
	fn   func(context.Context, *agent.Invocation, *event.Event) (*event.Event, error)
}

func (p *steerTestPlugin) Name() string { return p.name }

func (p *steerTestPlugin) Register(r *plugin.Registry) {
	r.OnEvent(p.fn)
}

func TestOutputResponseProcessor_ActiveSteeringReceipt(t *testing.T) {
	for _, ackErr := range []error{nil, errors.New("state persist failed")} {
		name := "ack-ok"
		if ackErr != nil {
			name = "ack-fail"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			inv := agent.NewInvocation(agent.WithInvocationID("inv-out"))
			inv.AgentName = "agent"
			steer.Attach(inv, steer.NewQueue())
			steer.EnableInterrupt(inv)
			tracker := receipt.NewTracker()
			receipt.Attach(inv, tracker)

			ch := make(chan *event.Event, 2)
			done := make(chan struct{})
			go func() {
				defer close(done)
				evt := <-ch
				ok := tracker.Claim(evt.ID)
				require.True(t, ok)
				tracker.Acknowledge(evt.ID, ackErr)
			}()

			p := NewOutputResponseProcessor("result_key", nil)
			p.ProcessResponse(ctx, inv, &model.Request{}, &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewAssistantMessage("final answer"),
				}},
			}, ch)
			<-done
			if ackErr != nil {
				require.ErrorIs(t, steer.Err(inv), ackErr)
			} else {
				require.NoError(t, steer.Err(inv))
			}
		})
	}
}

func TestPersistFunctionResponseAfterDeadline_DirectActiveFallbackAndStrictPlugins(t *testing.T) {
	ctx := context.Background()
	require.NoError(t, persistFunctionResponseAfterDeadline(ctx, agent.NewInvocation(), nil))

	makeToolEvt := func(invID string) *event.Event {
		evt := event.NewResponseEvent(invID, "agent", &model.Response{
			Object: model.ObjectTypeToolResponse,
			Done:   true,
			Choices: []model.Choice{{
				Message: model.NewToolMessage("call-1", "work", "raw"),
			}},
		})
		evt.ParentMetadata = &event.ParentInvocationMetadata{TriggerName: "parent"}
		toolresultround.Mark(evt, true)
		return evt
	}

	t.Run("active fallback direct append missing session service and session", func(t *testing.T) {
		inv := agent.NewInvocation(agent.WithInvocationID("inv-no-svc"))
		inv.AgentName = "agent"
		activeCtx := appender.WithActiveFallback(ctx, inv)
		err := persistFunctionResponseAfterDeadline(activeCtx, inv, makeToolEvt(inv.InvocationID))
		require.ErrorContains(t, err, "session service unavailable")

		svc := inmemory.NewSessionService()
		defer svc.Close()
		inv.SessionService = svc
		err = persistFunctionResponseAfterDeadline(activeCtx, inv, makeToolEvt(inv.InvocationID))
		require.ErrorContains(t, err, "session unavailable")
	})

	t.Run("active fallback direct append with strict plugin modes", func(t *testing.T) {
		for _, mode := range []string{"modify", "nil-passthrough", "error", "panic"} {
			t.Run(mode, func(t *testing.T) {
				var appended []*event.Event
				svc := inmemory.NewSessionService(inmemory.WithAppendEventHook(
					func(c *session.AppendEventContext, next func() error) error {
						appended = append(appended, c.Event)
						return next()
					},
				))
				defer svc.Close()
				sess, err := svc.CreateSession(ctx, session.Key{AppName: "app", UserID: "u", SessionID: "s-" + mode}, nil)
				require.NoError(t, err)
				pm, err := plugin.NewManager(&steerTestPlugin{
					name: "p",
					fn: func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
						switch mode {
						case "modify":
							e.Choices[0].Message.Content = "masked"
							return e, nil
						case "nil-passthrough":
							return nil, nil
						case "error":
							return nil, errors.New("plugin failed")
						case "panic":
							panic("plugin boom")
						}
						return e, nil
					},
				})
				require.NoError(t, err)
				inv := agent.NewInvocation(
					agent.WithInvocationID("inv-"+mode),
					agent.WithInvocationSession(sess),
					agent.WithInvocationSessionService(svc),
					agent.WithInvocationPlugins(pm),
				)
				inv.AgentName = "agent"
				activeCtx := appender.WithActiveFallback(ctx, inv)
				err = persistFunctionResponseAfterDeadline(activeCtx, inv, makeToolEvt(inv.InvocationID))
				switch mode {
				case "modify":
					require.NoError(t, err)
					require.Len(t, appended, 1)
					require.Equal(t, "masked", appended[0].Choices[0].Message.Content)
				case "nil-passthrough":
					require.NoError(t, err)
					require.Len(t, appended, 1)
					require.Equal(t, "raw", appended[0].Choices[0].Message.Content)
				case "error":
					require.ErrorContains(t, err, "plugin failed")
					require.Empty(t, appended)
				case "panic":
					require.ErrorContains(t, err, "event plugin panicked")
					require.Empty(t, appended)
				}
			})
		}
	})
}

type steerAfterToolMessagesPlugin struct {
	name string
	fn   func(context.Context, *plugin.AfterToolMessagesArgs) (*plugin.AfterToolMessagesResult, error)
}

func (p *steerAfterToolMessagesPlugin) Name() string { return p.name }

func (p *steerAfterToolMessagesPlugin) Register(r *plugin.Registry) {
	r.AfterToolMessages(p.fn)
}

func TestParallelPerCallDeadlineFallbackHelpers(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	makeResult := func(id string) toolResult {
		ev := event.NewResponseEvent("inv-p", "agent", &model.Response{
			ID:   "r-" + id,
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewToolMessage(id, "tool", "out-"+id),
			}},
		})
		ev.ID = "ev-" + id
		return toolResult{index: 0, event: ev, toolName: "tool"}
	}

	inv := agent.NewInvocation(agent.WithInvocationID("inv-p"))
	steer.Attach(inv, steer.NewQueue())
	// Non-active mode returns false.
	require.False(t, shouldPersistParallelPerCallResultAfterDeadline(ctx, inv, context.DeadlineExceeded, makeResult("a")))

	steer.EnableInterrupt(inv)
	require.False(t, shouldPersistParallelPerCallResultAfterDeadline(ctx, inv, context.DeadlineExceeded, toolResult{unstarted: true, event: makeResult("u").event}))
	require.False(t, shouldPersistParallelPerCallResultAfterDeadline(ctx, inv, errors.New("other"), makeResult("o")))
	require.False(t, shouldPersistParallelPerCallResultAfterDeadline(context.Background(), inv, context.DeadlineExceeded, makeResult("live")))
	require.True(t, shouldPersistParallelPerCallResultAfterDeadline(ctx, inv, context.DeadlineExceeded, makeResult("dl")))
	require.True(t, shouldPersistParallelPerCallResultAfterDeadline(ctx, inv, receipt.ErrTrackerClosed, makeResult("closed")))

	proc := NewFunctionCallResponseProcessor(true, nil)

	// 1. AfterToolMessages rejection stops persistence (fail-closed).
	var appenderCalled atomic.Int32
	pmReject, err := plugin.NewManager(&steerAfterToolMessagesPlugin{
		name: "reject-after-tool",
		fn: func(context.Context, *plugin.AfterToolMessagesArgs) (*plugin.AfterToolMessagesResult, error) {
			return nil, errors.New("after-tool rejected")
		},
	})
	require.NoError(t, err)
	invReject := agent.NewInvocation(agent.WithInvocationID("inv-rej"), agent.WithInvocationPlugins(pmReject))
	steer.Attach(invReject, steer.NewQueue())
	steer.EnableInterrupt(invReject)
	appender.Attach(invReject, func(context.Context, *event.Event) error {
		appenderCalled.Add(1)
		return nil
	})
	proc.persistParallelPerCallResultAfterDeadline(ctx, invReject, &model.Request{}, &model.Response{}, makeResult("rej"))
	require.Zero(t, appenderCalled.Load())

	// 2. Normal active fallback invokes retained appender (including error log path).
	var persisted []*event.Event
	invOK := agent.NewInvocation(agent.WithInvocationID("inv-ok"))
	steer.Attach(invOK, steer.NewQueue())
	steer.EnableInterrupt(invOK)
	appender.Attach(invOK, func(_ context.Context, e *event.Event) error {
		persisted = append(persisted, e)
		if e.ID == "ev-fail" {
			return errors.New("storage down")
		}
		return nil
	})
	proc.persistParallelPerCallResultAfterDeadline(ctx, invOK, &model.Request{}, &model.Response{}, makeResult("ok"))
	proc.persistParallelPerCallResultAfterDeadline(ctx, invOK, &model.Request{}, &model.Response{}, makeResult("fail"))
	require.Len(t, persisted, 2)
	require.True(t, toolresultround.IsIncomplete(persisted[0]))
}
