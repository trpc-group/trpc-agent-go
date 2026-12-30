//
// Tencent is pleased to support the open source community by making trpc-agent-go
// available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package receipt

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
)

func TestTracker_AttachBorrowCloseClearAndNilGuards(t *testing.T) {
	// Nil guards.
	Attach(nil, NewTracker())
	Attach(agent.NewInvocation(), nil)
	AttachBorrowed(nil, NewTracker())
	AttachBorrowed(agent.NewInvocation(), nil)
	Close(nil, nil)
	Clear(nil)
	require.Nil(t, FromInvocation(nil))
	require.False(t, IsAttached(nil))
	require.False(t, Claim(nil, "id"))
	Acknowledge(nil, "id", nil)

	var nilTracker *Tracker
	nilTracker.Close(nil)
	require.False(t, nilTracker.Claim("id"))
	nilTracker.Acknowledge("id", nil)
	_, err := nilTracker.register("id")
	require.ErrorContains(t, err, "nil")
	nilTracker.unregister("id", nil)

	// Owned vs borrowed attachment semantics.
	root := agent.NewInvocation(agent.WithInvocationID("root"))
	child := root.Clone()
	// Must NOT be inherited automatically by Invocation.Clone.
	tracker := NewTracker()
	Attach(root, tracker)
	require.True(t, IsAttached(root))
	require.False(t, IsAttached(child))
	require.False(t, IsAttached(root.Clone()))

	AttachBorrowed(child, tracker)
	require.True(t, IsAttached(child))
	// Borrowed Close/Clear must NOT close the owning tracker.
	Close(child, errors.New("ignored"))
	Clear(child)
	require.False(t, IsAttached(child))
	require.True(t, IsAttached(root))

	// Tracker must still be open for root.
	out := make(chan *event.Event, 1)
	evt := event.New("root", "agent")
	done := make(chan error, 1)
	go func() {
		done <- tracker.EmitAndWait(context.Background(), root, out, evt, time.Second)
	}()
	got := <-out
	require.True(t, Claim(root, got.ID))
	Acknowledge(root, got.ID, nil)
	require.NoError(t, <-done)

	// Owned Clear closes the tracker.
	Clear(root)
	require.False(t, IsAttached(root))
	require.ErrorIs(t, tracker.EmitAndWait(context.Background(), root, out, event.New("root", "agent"), time.Second), ErrTrackerClosed)
}

func TestTracker_TwoPhaseSlowClientDoesNotFalseTimeout(t *testing.T) {
	inv := agent.NewInvocation(agent.WithInvocationID("inv-slow"))
	tracker := NewTracker()
	Attach(inv, tracker)

	out := make(chan *event.Event, 1)
	evt := event.New("inv-slow", "agent")
	done := make(chan error, 1)
	// Processing timeout is 40ms, but Runner does not Claim until 100ms later
	// (simulating a slow downstream client stalling Runner's output channel).
	go func() {
		done <- tracker.EmitAndWait(context.Background(), inv, out, evt, 40*time.Millisecond)
	}()

	got := <-out
	select {
	case err := <-done:
		t.Fatalf("EmitAndWait must not time out before Claim; got %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	require.True(t, tracker.Claim(got.ID))
	// Duplicate Claim is a safe idempotent true.
	require.True(t, tracker.Claim(got.ID))
	tracker.Acknowledge(got.ID, nil)
	// Duplicate Acknowledge is a safe no-op.
	tracker.Acknowledge(got.ID, errors.New("ignored"))
	require.NoError(t, <-done)
}

func TestTracker_Phase2ProcessingTimeoutAndNoTimeout(t *testing.T) {
	t.Run("phase2_processing_timeout", func(t *testing.T) {
		inv := agent.NewInvocation(agent.WithInvocationID("inv-p2-timeout"))
		tracker := NewTracker()
		out := make(chan *event.Event, 1)
		evt := event.New("inv-p2-timeout", "agent")
		done := make(chan error, 1)
		go func() {
			done <- tracker.EmitAndWait(context.Background(), inv, out, evt, 30*time.Millisecond)
		}()

		got := <-out
		require.True(t, tracker.Claim(got.ID))
		err := <-done
		require.ErrorIs(t, err, ErrWaitTimeout)
	})

	t.Run("phase2_no_timeout_honors_ack_and_ctx_cancel", func(t *testing.T) {
		inv := agent.NewInvocation(agent.WithInvocationID("inv-p2-notimeout"))
		tracker := NewTracker()
		out := make(chan *event.Event, 1)

		evt1 := event.New("inv-p2-notimeout", "agent")
		done1 := make(chan error, 1)
		go func() {
			done1 <- tracker.EmitAndWait(context.Background(), inv, out, evt1, 0)
		}()
		got1 := <-out
		require.True(t, tracker.Claim(got1.ID))
		tracker.Acknowledge(got1.ID, nil)
		require.NoError(t, <-done1)

		ctx2, cancel2 := context.WithCancel(context.Background())
		evt2 := event.New("inv-p2-notimeout", "agent")
		done2 := make(chan error, 1)
		go func() {
			done2 <- tracker.EmitAndWait(ctx2, inv, out, evt2, 0)
		}()
		got2 := <-out
		require.True(t, tracker.Claim(got2.ID))
		cancel2()
		require.ErrorIs(t, <-done2, context.Canceled)
	})
}

func TestTracker_CloseUnblocksBlockedEmitAndWaiters(t *testing.T) {
	t.Run("blocked_emit_unblocks_on_close", func(t *testing.T) {
		inv := agent.NewInvocation(agent.WithInvocationID("inv-blocked"))
		tracker := NewTracker()
		// Unbuffered channel with no reader blocks send until Close fires.
		out := make(chan *event.Event)
		evt := event.New("inv-blocked", "agent")
		done := make(chan error, 1)
		go func() {
			done <- tracker.EmitAndWait(context.Background(), inv, out, evt, time.Second)
		}()

		time.Sleep(15 * time.Millisecond)
		tracker.Close(nil)
		// Second Close is a no-op.
		tracker.Close(errors.New("second"))
		require.ErrorIs(t, <-done, ErrTrackerClosed)
	})

	t.Run("close_wakes_phase1_waiter_and_prefers_ctx_err", func(t *testing.T) {
		inv := agent.NewInvocation(agent.WithInvocationID("inv-close-p1"))
		tracker := NewTracker()
		out := make(chan *event.Event, 1)
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(40*time.Millisecond))
		defer cancel()

		evt := event.New("inv-close-p1", "agent")
		done := make(chan error, 1)
		go func() {
			done <- tracker.EmitAndWait(ctx, inv, out, evt, time.Second)
		}()
		<-out
		<-ctx.Done()
		tracker.Close(ErrTrackerClosed)
		require.ErrorIs(t, <-done, context.DeadlineExceeded)
	})

	t.Run("phase1_cancel_and_edge_cases", func(t *testing.T) {
		var zero Tracker
		inv := agent.NewInvocation(agent.WithInvocationID("inv-zero"))
		require.NoError(t, zero.EmitAndWait(context.TODO(), inv, make(chan *event.Event, 1), nil, time.Second))
		require.ErrorContains(t, zero.EmitAndWait(context.Background(), inv, nil, event.New("inv-zero", "a"), time.Second), "channel is nil")

		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		require.ErrorIs(t, zero.EmitAndWait(canceled, inv, make(chan *event.Event, 1), event.New("inv-zero", "a"), time.Second), context.Canceled)

		// Empty ID guard.
		_, err := zero.register("")
		require.ErrorContains(t, err, "empty")
		require.False(t, zero.Claim(""))
		require.False(t, zero.Claim("unknown"))
		zero.Acknowledge("", nil)
		zero.Acknowledge("unknown", nil)

		// Duplicate register returns existing waiter.
		w1, err := zero.register("dup")
		require.NoError(t, err)
		w2, err := zero.register("dup")
		require.NoError(t, err)
		require.Same(t, w1, w2)
		zero.unregister("dup", w1)

		// Phase 2 ctx cancel with positive timeout.
		ctxP2, cancelP2 := context.WithCancel(context.Background())
		out := make(chan *event.Event, 1)
		evt := event.New("inv-zero", "a")
		done := make(chan error, 1)
		go func() {
			done <- zero.EmitAndWait(ctxP2, inv, out, evt, time.Second)
		}()
		got := <-out
		require.True(t, zero.Claim(got.ID))
		cancelP2()
		require.ErrorIs(t, <-done, context.Canceled)

		// Custom close error propagation.
		customErr := errors.New("custom shutdown")
		t2 := NewTracker()
		out2 := make(chan *event.Event, 1)
		evt2 := event.New("inv-zero", "a")
		done2 := make(chan error, 1)
		go func() {
			done2 <- t2.EmitAndWait(context.Background(), inv, out2, evt2, time.Second)
		}()
		<-out2
		t2.Close(customErr)
		require.ErrorIs(t, <-done2, customErr)
	})

	t.Run("public_notify_completion_unblocks_and_ignores_cleanup_after_close", func(t *testing.T) {
		// Phase 1 wakeup via public Invocation.NotifyCompletion without Claim/Acknowledge.
		t1 := NewTracker()
		inv1 := agent.NewInvocation(agent.WithInvocationID("inv-notice-p1"))
		out1 := make(chan *event.Event, 1)
		evt1 := event.New("inv-notice-p1", "a")
		done1 := make(chan error, 1)
		go func() {
			done1 <- t1.EmitAndWait(context.Background(), inv1, out1, evt1, time.Second)
		}()
		got1 := <-out1
		require.NoError(t, inv1.NotifyCompletion(context.Background(), agent.GetAppendEventNoticeKey(got1.ID)))
		require.NoError(t, <-done1)

		// Phase 2 wakeup via public Invocation.NotifyCompletion (both timer and no-timeout).
		for _, timeout := range []time.Duration{0, time.Second} {
			t2 := NewTracker()
			inv2 := agent.NewInvocation(agent.WithInvocationID("inv-notice-p2"))
			out2 := make(chan *event.Event, 1)
			evt2 := event.New("inv-notice-p2", "a")
			done2 := make(chan error, 1)
			go func() {
				done2 <- t2.EmitAndWait(context.Background(), inv2, out2, evt2, timeout)
			}()
			got2 := <-out2
			require.True(t, t2.Claim(got2.ID))
			require.NoError(t, inv2.NotifyCompletion(context.Background(), agent.GetAppendEventNoticeKey(got2.ID)))
			require.NoError(t, <-done2)
		}

		// Close followed by CleanupNotice must never return nil success.
		for i := 0; i < 40; i++ {
			t3 := NewTracker()
			inv3 := agent.NewInvocation(agent.WithInvocationID("inv-cleanup"))
			out3 := make(chan *event.Event, 1)
			evt3 := event.New("inv-cleanup", "a")
			ctx3, cancel3 := context.WithTimeout(context.Background(), time.Second)
			done3 := make(chan error, 1)
			go func() {
				done3 <- t3.EmitAndWait(ctx3, inv3, out3, evt3, time.Second)
			}()
			<-out3
			t3.Close(ErrTrackerClosed)
			inv3.CleanupNotice(ctx3)
			err3 := <-done3
			cancel3()
			require.ErrorIs(t, err3, ErrTrackerClosed)
		}

		// noticeOutcome direct edge cases when tracker is closed with unsettled waiter.
		t4 := NewTracker()
		wUnsettled := &waiter{done: make(chan struct{}), claimed: make(chan struct{})}
		t4.Close(nil)
		require.ErrorIs(t, t4.noticeOutcome(context.Background(), wUnsettled), ErrTrackerClosed)
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		require.ErrorIs(t, t4.noticeOutcome(canceledCtx, wUnsettled), context.Canceled)
		t5 := NewTracker()
		customErr := errors.New("tracker closed custom")
		t5.Close(customErr)
		require.ErrorIs(t, t5.noticeOutcome(context.Background(), wUnsettled), customErr)
	})
}
