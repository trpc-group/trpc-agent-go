//
// Tencent is pleased to support the open source community by making trpc-agent-go
// available.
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
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func TestCloneEventPreservingID(t *testing.T) {
	require.Nil(t, cloneEventPreservingID(nil))
	orig := event.NewResponseEvent("inv-1", "agent", &model.Response{
		ID:      "resp-1",
		Done:    true,
		Choices: []model.Choice{{Message: model.NewToolMessage("c1", "echo", "ok")}},
	})
	orig.ID = "stable-id"
	orig.FilterKey = "custom-filter"
	orig.ParentMetadata = &event.ParentInvocationMetadata{
		TriggerType: event.TriggerTypeToolCall,
		TriggerID:   "c1",
		TriggerName: "echo",
	}
	cloned := cloneEventPreservingID(orig)
	require.Equal(t, orig.ID, cloned.ID)
	require.Equal(t, orig.FilterKey, cloned.FilterKey)
	require.Equal(t, orig.Version, cloned.Version)
	require.NotSame(t, orig.ParentMetadata, cloned.ParentMetadata)
	require.Equal(t, *orig.ParentMetadata, *cloned.ParentMetadata)
}

type deadlineHintCtx struct {
	context.Context
	deadline time.Time
}

func (c deadlineHintCtx) Deadline() (time.Time, bool) { return c.deadline, true }

func TestEmitFunctionResponseEventAndWait_ReceiptTwoPhaseAndDeadlineFallback(t *testing.T) {
	makeEvt := func(invID, id string) *event.Event {
		e := event.NewResponseEvent(invID, "agent", &model.Response{
			ID:      "resp-" + id,
			Done:    true,
			Choices: []model.Choice{{Message: model.NewToolMessage(id, "work", "out-"+id)}},
		})
		e.ID = id
		return e
	}

	t.Run("receipt_happy_path_and_slow_client_phase1", func(t *testing.T) {
		inv := agent.NewInvocation(agent.WithInvocationID("inv-slow"))
		tracker := receipt.NewTracker()
		receipt.Attach(inv, tracker)
		ch := make(chan *event.Event, 1)

		done := make(chan error, 1)
		evt := makeEvt("inv-slow", "evt-slow")
		// Deadline hint yields a 40ms processing timeout while ctx itself stays live.
		hintCtx := deadlineHintCtx{Context: context.Background(), deadline: time.Now().Add(40 * time.Millisecond)}
		go func() {
			_, err := emitFunctionResponseEventAndWait(hintCtx, inv, ch, evt)
			done <- err
		}()

		got := <-ch
		// Exceed the 40ms processing timeout before Claim; Phase 1 must NOT time out.
		time.Sleep(90 * time.Millisecond)
		select {
		case err := <-done:
			t.Fatalf("expected waiter to remain pending before Claim; got %v", err)
		default:
		}
		require.True(t, tracker.Claim(got.ID))
		tracker.Acknowledge(got.ID, nil)
		require.NoError(t, <-done)
	})

	t.Run("phase2_processing_timeout_is_fail_open_like_default", func(t *testing.T) {
		inv := agent.NewInvocation(agent.WithInvocationID("inv-p2"))
		tracker := receipt.NewTracker()
		receipt.Attach(inv, tracker)
		ch := make(chan *event.Event, 1)
		evt := makeEvt("inv-p2", "evt-p2")

		done := make(chan *event.Event, 1)
		errCh := make(chan error, 1)
		hintCtx := deadlineHintCtx{Context: context.Background(), deadline: time.Now().Add(25 * time.Millisecond)}
		go func() {
			res, err := emitFunctionResponseEventAndWait(hintCtx, inv, ch, evt)
			done <- res
			errCh <- err
		}()
		got := <-ch
		require.True(t, tracker.Claim(got.ID))
		// Do not Acknowledge -> Phase 2 expires with ErrWaitTimeout -> logged and fail-open.
		require.NoError(t, <-errCh)
		require.Same(t, evt, <-done)
	})

	t.Run("queued_event_at_run_deadline_persists_via_retained_coordinated_appender", func(t *testing.T) {
		inv := agent.NewInvocation(agent.WithInvocationID("inv-dl"))
		tracker := receipt.NewTracker()
		receipt.Attach(inv, tracker)

		var (
			fallbackCalls atomic.Int32
			gotKey        string
			gotContent    string
		)
		appender.AttachWithPlugins(inv, func(ctx context.Context, e *event.Event) error {
			fallbackCalls.Add(1)
			gotKey, _ = appender.DedupeKey(ctx)
			gotContent = e.Choices[0].Message.Content
			return nil
		})

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		ch := make(chan *event.Event, 1)
		evt := makeEvt("inv-dl", "evt-queued-dl")

		done := make(chan error, 1)
		go func() {
			_, err := emitFunctionResponseEventAndWait(ctx, inv, ch, evt)
			done <- err
		}()

		// Event entered buffered channel; simulate Runner exiting on deadline
		// and clearing appender without ever claiming evt.
		<-ch
		<-ctx.Done()
		appender.Clear(inv)
		tracker.Close(receipt.ErrTrackerClosed)

		err := <-done
		require.True(t, errors.Is(err, context.DeadlineExceeded) || errors.Is(err, receipt.ErrTrackerClosed))
		require.EqualValues(t, 1, fallbackCalls.Load())
		require.Equal(t, "evt-queued-dl", gotKey)
		require.Equal(t, "out-evt-queued-dl", gotContent)
	})

	t.Run("explicit_cancel_does_not_trigger_deadline_fallback", func(t *testing.T) {
		inv := agent.NewInvocation(agent.WithInvocationID("inv-cancel"))
		tracker := receipt.NewTracker()
		receipt.Attach(inv, tracker)
		var fallbackCalls atomic.Int32
		appender.AttachWithPlugins(inv, func(context.Context, *event.Event) error {
			fallbackCalls.Add(1)
			return nil
		})

		ctx, cancel := context.WithCancel(context.Background())
		ch := make(chan *event.Event, 1)
		evt := makeEvt("inv-cancel", "evt-cancel")
		done := make(chan error, 1)
		go func() {
			_, err := emitFunctionResponseEventAndWait(ctx, inv, ch, evt)
			done <- err
		}()
		<-ch
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		require.Zero(t, fallbackCalls.Load())
	})

	t.Run("legacy_notice_wait_deadline_triggers_fallback_only_with_coordinated_appender", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			coordinated bool
			failPersist bool
			wantCalls   int32
		}{
			{name: "coordinated_ok", coordinated: true, failPersist: false, wantCalls: 1},
			{name: "coordinated_err", coordinated: true, failPersist: true, wantCalls: 1},
			{name: "raw_uncoordinated_skips_fallback", coordinated: false, failPersist: false, wantCalls: 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				inv := agent.NewInvocation(agent.WithInvocationID("inv-legacy-dl"))
				var fallbackCalls atomic.Int32
				fn := func(context.Context, *event.Event) error {
					fallbackCalls.Add(1)
					if tc.failPersist {
						return errors.New("persist failed")
					}
					return nil
				}
				if tc.coordinated {
					appender.AttachWithPlugins(inv, fn)
				} else {
					appender.Attach(inv, fn)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
				ch := make(chan *event.Event, 1)
				evt := makeEvt("inv-legacy-dl", "evt-legacy-dl")
				_, err := emitFunctionResponseEventAndWait(ctx, inv, ch, evt)
				cancel()
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Equal(t, tc.wantCalls, fallbackCalls.Load())
			})
		}
	})

	t.Run("receipt_deadline_fallback_logs_persist_error", func(t *testing.T) {
		inv := agent.NewInvocation(agent.WithInvocationID("inv-dl-err"))
		tracker := receipt.NewTracker()
		receipt.Attach(inv, tracker)
		appender.AttachWithPlugins(inv, func(context.Context, *event.Event) error {
			return errors.New("storage error")
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		ch := make(chan *event.Event, 1)
		evt := makeEvt("inv-dl-err", "evt-dl-err")
		_, err := emitFunctionResponseEventAndWait(ctx, inv, ch, evt)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestPersistFunctionResponseAfterDeadline_CoordinatedAppenderSkipsLocalPluginRun(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	var localPluginCalls atomic.Int32
	pm, err := plugin.NewManager(&hookPlugin{
		name: "p",
		reg: func(r *plugin.Registry) {
			r.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
				localPluginCalls.Add(1)
				return e, nil
			})
		},
	})
	require.NoError(t, err)

	inv := agent.NewInvocation(
		agent.WithInvocationID("inv-coord"),
		agent.WithInvocationPlugins(pm),
	)
	var (
		appenderCalls atomic.Int32
		gotKey        string
	)
	appender.AttachWithPlugins(inv, func(callCtx context.Context, _ *event.Event) error {
		appenderCalls.Add(1)
		gotKey, _ = appender.DedupeKey(callCtx)
		return nil
	})
	evt := event.NewResponseEvent("inv-coord", "agent", &model.Response{
		Done:    true,
		Choices: []model.Choice{{Message: model.NewToolMessage("c1", "echo", "raw")}},
	})
	evt.ID = "orig-coord-id"

	require.NoError(t, persistFunctionResponseAfterDeadline(ctx, inv, evt))
	require.EqualValues(t, 1, appenderCalls.Load())
	require.Zero(t, localPluginCalls.Load(), "coordinated Runner appender must own single-flight OnEvent")
	require.Equal(t, "orig-coord-id", gotKey)
}

func TestParallelPerCallDeadlineFallbackHelpers(t *testing.T) {
	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	makeResult := func(id string) toolResult {
		ev := event.NewResponseEvent("inv-p", "agent", &model.Response{
			ID:      "r-" + id,
			Done:    true,
			Choices: []model.Choice{{Message: model.NewToolMessage(id, "tool", "out-"+id)}},
		})
		ev.ID = "ev-" + id
		return toolResult{index: 0, event: ev, toolName: "tool"}
	}

	require.False(t, shouldPersistParallelPerCallResultAfterDeadline(expiredCtx, context.DeadlineExceeded, toolResult{unstarted: true, event: makeResult("u").event}))
	require.False(t, shouldPersistParallelPerCallResultAfterDeadline(expiredCtx, context.DeadlineExceeded, toolResult{}))
	require.False(t, shouldPersistParallelPerCallResultAfterDeadline(expiredCtx, errors.New("other"), makeResult("o")))
	require.False(t, shouldPersistParallelPerCallResultAfterDeadline(context.Background(), context.DeadlineExceeded, makeResult("live")))
	require.True(t, shouldPersistParallelPerCallResultAfterDeadline(expiredCtx, context.DeadlineExceeded, makeResult("dl")))
	require.True(t, shouldPersistParallelPerCallResultAfterDeadline(expiredCtx, receipt.ErrTrackerClosed, makeResult("closed")))

	proc := NewFunctionCallResponseProcessor(true, nil)

	// 1. AfterToolMessages hook rejection skips persistence.
	var appenderCalled atomic.Int32
	pmReject, err := plugin.NewManager(&hookPlugin{
		name: "reject-after-tool",
		reg: func(r *plugin.Registry) {
			r.AfterToolMessages(func(context.Context, *plugin.AfterToolMessagesArgs) (*plugin.AfterToolMessagesResult, error) {
				return nil, errors.New("after-tool rejected")
			})
		},
	})
	require.NoError(t, err)
	invReject := agent.NewInvocation(agent.WithInvocationID("inv-rej"), agent.WithInvocationPlugins(pmReject))
	appender.AttachWithPlugins(invReject, func(context.Context, *event.Event) error {
		appenderCalled.Add(1)
		return nil
	})
	proc.persistParallelPerCallResultAfterDeadline(expiredCtx, invReject, &model.Request{}, &model.Response{}, makeResult("rej"))
	require.Zero(t, appenderCalled.Load())

	// 2. Normal fallback invokes retained appender (covering both nil and error paths).
	var persisted []*event.Event
	invOK := agent.NewInvocation(agent.WithInvocationID("inv-ok"))
	appender.AttachWithPlugins(invOK, func(_ context.Context, e *event.Event) error {
		persisted = append(persisted, e)
		if e.ID == "ev-fail" {
			return errors.New("storage down")
		}
		return nil
	})
	retained := appender.Retain(expiredCtx, invOK)
	appender.Clear(invOK)
	proc.persistParallelPerCallResultAfterDeadline(retained, invOK, &model.Request{}, &model.Response{}, makeResult("ok"))
	proc.persistParallelPerCallResultAfterDeadline(retained, invOK, &model.Request{}, &model.Response{}, makeResult("fail"))
	require.Len(t, persisted, 2)
	require.True(t, toolresultround.IsIncomplete(persisted[0]))
}

func TestTransferInvocationBorrowsReceiptTracker(t *testing.T) {
	svc := inmemory.NewSessionService()
	defer svc.Close()
	parent := agent.NewInvocation(agent.WithInvocationID("parent"), agent.WithInvocationSessionService(svc))
	tracker := receipt.NewTracker()
	receipt.Attach(parent, tracker)
	parent.TransferInfo = &agent.TransferInfo{
		TargetAgentName: "child",
		Message:         "handoff",
	}
	target := &dummySubAgent{name: "child"}
	targetInv, _, err := prepareTransferTargetInvocation(
		context.Background(),
		parent,
		target,
		parent.TransferInfo,
		nil,
	)
	require.NoError(t, err)
	require.Same(t, tracker, receipt.FromInvocation(targetInv))
	// Clearing child's borrowed attachment must not close parent's tracker.
	receipt.Clear(targetInv)
	require.Same(t, tracker, receipt.FromInvocation(parent))
	require.NoError(t, tracker.EmitAndWait(context.Background(), parent, func() chan *event.Event {
		ch := make(chan *event.Event, 1)
		go func() {
			e := <-ch
			tracker.Claim(e.ID)
			tracker.Acknowledge(e.ID, nil)
		}()
		return ch
	}(), event.New("parent", "a"), time.Second))
}

type dummySubAgent struct{ name string }

func (a *dummySubAgent) Info() agent.Info { return agent.Info{Name: a.name} }
func (a *dummySubAgent) Run(context.Context, *agent.Invocation) (<-chan *event.Event, error) {
	ch := make(chan *event.Event)
	close(ch)
	return ch, nil
}
func (a *dummySubAgent) Tools() []tool.Tool              { return nil }
func (a *dummySubAgent) SubAgents() []agent.Agent        { return nil }
func (a *dummySubAgent) FindSubAgent(string) agent.Agent { return nil }
