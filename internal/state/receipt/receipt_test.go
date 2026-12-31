//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package receipt

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
)

func TestEmitAndWaitOutcomes(t *testing.T) {
	for _, outcomeName := range []string{
		"success",
		"success_value",
		"failure",
		"claimed_timeout",
		"unclaimed_cancel",
		"unclaimed_clear",
		"claimed_cancel",
		"deadline",
	} {
		outcomeName := outcomeName
		t.Run(outcomeName, func(t *testing.T) {
			inv := agent.NewInvocation()
			tracker := NewTracker()
			Attach(inv, tracker)
			require.True(t, IsAttached(inv))

			out := make(chan *event.Event, 1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			timeout := 30 * time.Millisecond
			if outcomeName == "deadline" {
				ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
				defer cancel()
				timeout = 20 * time.Millisecond
			}
			evt := event.New(inv.InvocationID, "agent")
			origID := evt.ID
			type result struct {
				val any
				err error
			}
			done := make(chan result, 1)
			go func() {
				val, err := EmitAndWaitValue(ctx, inv, out, evt, timeout)
				done <- result{val: val, err: err}
			}()
			sent := <-out
			require.Same(t, evt, sent)
			require.True(t, sent.RequiresCompletion)

			cause := errors.New("storage unavailable")
			switch outcomeName {
			case "success":
				require.True(t, Claim(inv, origID))
				require.True(t, Acknowledge(inv, origID, nil))
			case "success_value":
				require.True(t, Claim(inv, origID))
				require.True(t, AcknowledgeValue(inv, origID, "verified-payload", nil))
			case "failure":
				require.True(t, Claim(inv, origID))
				require.True(t, Acknowledge(inv, origID, cause))
			case "claimed_timeout":
				require.True(t, Claim(inv, origID))
			case "unclaimed_cancel":
				// Sleep past timeout without Claim to confirm Phase 1 does not
				// consume the post-claim processing budget.
				time.Sleep(50 * time.Millisecond)
				select {
				case r := <-done:
					t.Fatalf("unclaimed waiter must not time out early, got %+v", r)
				default:
				}
				cancel()
			case "unclaimed_clear":
				Clear(inv)
			case "claimed_cancel":
				require.True(t, Claim(inv, origID))
				cancel()
			case "deadline":
				require.True(t, Claim(inv, origID))
			}

			res := <-done
			switch outcomeName {
			case "success":
				require.NoError(t, res.err)
				require.Nil(t, res.val)
			case "success_value":
				require.NoError(t, res.err)
				require.Equal(t, "verified-payload", res.val)
			case "failure":
				require.ErrorIs(t, res.err, cause)
			case "claimed_timeout":
				require.ErrorContains(t, res.err, "timed out")
				require.False(t, Acknowledge(inv, origID, nil), "late ack after timeout must lose single-settlement race")
			case "unclaimed_cancel", "claimed_cancel":
				require.ErrorIs(t, res.err, context.Canceled)
			case "unclaimed_clear":
				require.ErrorIs(t, res.err, ErrTrackerClosed)
			case "deadline":
				require.ErrorIs(t, res.err, context.DeadlineExceeded)
			}

			tracker.mu.Lock()
			require.Empty(t, tracker.waiters)
			tracker.mu.Unlock()
			// Late / duplicate acknowledgements must return false and never block.
			require.False(t, Acknowledge(inv, origID, nil))
			require.False(t, tracker.Acknowledge(origID, nil))
		})
	}
}

func TestEmitAndWaitCloseAbortsBlockedEmit(t *testing.T) {
	inv := agent.NewInvocation()
	tracker := NewTracker()
	Attach(inv, tracker)

	// Unbuffered channel with no receiver blocks EmitEvent until Tracker.Close.
	out := make(chan *event.Event)
	evt := event.New(inv.InvocationID, "agent")
	done := make(chan error, 1)
	go func() {
		done <- EmitAndWait(context.Background(), inv, out, evt, 30*time.Millisecond)
	}()

	require.Eventually(t, func() bool {
		tracker.mu.Lock()
		defer tracker.mu.Unlock()
		return len(tracker.waiters) == 1
	}, time.Second, time.Millisecond)

	tracker.Close(nil)
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrTrackerClosed)
	case <-time.After(time.Second):
		t.Fatal("Tracker.Close must abort blocked EmitAndWait send")
	}
	tracker.mu.Lock()
	require.Empty(t, tracker.waiters)
	tracker.mu.Unlock()
}

func TestEmitAndWaitRejectsDuplicatePendingID(t *testing.T) {
	inv := agent.NewInvocation()
	tracker := NewTracker()
	Attach(inv, tracker)

	out := make(chan *event.Event, 2)
	evt1 := event.New(inv.InvocationID, "agent")
	evt2 := event.New(inv.InvocationID, "agent")
	evt2.ID = evt1.ID

	done := make(chan error, 1)
	go func() {
		done <- EmitAndWait(context.Background(), inv, out, evt1, time.Second)
	}()
	<-out

	err := EmitAndWait(context.Background(), inv, out, evt2, time.Second)
	require.ErrorContains(t, err, "duplicate pending event receipt")

	require.True(t, Acknowledge(inv, evt1.ID, nil))
	require.NoError(t, <-done)
}

func TestEmitAndWaitIDMutationRaceSafe(t *testing.T) {
	for i := 0; i < 30; i++ {
		inv := agent.NewInvocation()
		tracker := NewTracker()
		Attach(inv, tracker)

		out := make(chan *event.Event, 1)
		ctx, cancel := context.WithCancel(context.Background())
		evt := event.New(inv.InvocationID, "agent")
		origID := evt.ID
		done := make(chan error, 1)
		go func() {
			done <- EmitAndWait(ctx, inv, out, evt, 10*time.Millisecond)
		}()
		sent := <-out
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			sent.ID = "mutated-by-plugin"
		}()
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				cancel()
			} else {
				Claim(inv, origID)
			}
		}()
		err := <-done
		wg.Wait()
		cancel()
		require.Error(t, err)
		tracker.mu.Lock()
		require.Empty(t, tracker.waiters)
		tracker.mu.Unlock()
	}
}

func TestAttachBorrowedLeavesOwnerTrackerOpen(t *testing.T) {
	root := agent.NewInvocation()
	inner := agent.NewInvocation()
	tracker := NewTracker()
	Attach(root, tracker)
	AttachBorrowed(inner, tracker)
	require.Same(t, tracker, FromInvocation(inner))

	// Clearing or closing the borrowed attachment must leave the root tracker open.
	Close(inner, errors.New("inner close"))
	Clear(inner)
	require.False(t, IsAttached(inner))
	require.True(t, IsAttached(root))

	out := make(chan *event.Event, 1)
	evt := event.New(root.InvocationID, "agent")
	done := make(chan error, 1)
	go func() {
		done <- EmitAndWait(context.Background(), root, out, evt, time.Second)
	}()
	<-out
	require.True(t, Acknowledge(root, evt.ID, nil))
	require.NoError(t, <-done)

	// Clearing the owning invocation closes the tracker.
	Clear(root)
	require.False(t, IsAttached(root))
	require.ErrorIs(t, tracker.registerErrForTest("after-clear"), ErrTrackerClosed)
}

func (t *Tracker) registerErrForTest(id string) error {
	_, _, err := t.register(id, nil)
	return err
}

func TestEmitStateAndWaitRequiredKeys(t *testing.T) {
	inv := agent.NewInvocation()
	Attach(inv, NewTracker())
	out := make(chan *event.Event, 1)
	evt := event.New(inv.InvocationID, "agent")
	done := make(chan error, 1)
	go func() {
		done <- EmitStateAndWait(context.Background(), inv, out, evt, time.Second, "answer", "", "extra")
	}()
	received := <-out
	require.Equal(t, []string{"answer", "extra"}, RequiredStateKeys(inv, received.ID))
	require.Nil(t, RequiredStateKeys(nil, received.ID))
	require.True(t, Claim(inv, received.ID))
	require.True(t, Acknowledge(inv, received.ID, nil))
	require.NoError(t, <-done)
	require.Nil(t, RequiredStateKeys(inv, received.ID))
}

func TestEmitAndWaitErrorsAndNilSafety(t *testing.T) {
	require.False(t, IsAttached(nil))
	Attach(nil, NewTracker())
	AttachBorrowed(nil, NewTracker())
	Clear(nil)
	Close(nil, nil)
	require.False(t, Claim(nil, "id"))
	require.False(t, Acknowledge(nil, "id", nil))

	inv := agent.NewInvocation()
	evt := event.New(inv.InvocationID, "agent")
	require.NoError(t, EmitAndWait(context.Background(), inv, nil, nil, time.Second))
	require.ErrorContains(t, EmitAndWait(context.Background(), inv, make(chan *event.Event, 1), evt, time.Second), "not attached")

	tracker := NewTracker()
	Attach(inv, tracker)
	emptyEvt := &event.Event{}
	require.ErrorContains(t, EmitAndWait(context.Background(), inv, make(chan *event.Event, 1), emptyEvt, time.Second), "non-empty event ID")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, EmitAndWait(ctx, inv, make(chan *event.Event), evt, time.Second), context.Canceled)

	tracker.Close(nil)
	require.ErrorIs(t, EmitAndWait(context.Background(), inv, make(chan *event.Event, 1), evt, time.Second), ErrTrackerClosed)
}

func TestTracker_CapturedEmitAndWaitAfterClear(t *testing.T) {
	inv := agent.NewInvocation()
	tracker := NewTracker()
	Attach(inv, tracker)

	// Capture tracker once, then clear from invocation concurrently.
	captured := FromInvocation(inv)
	require.Same(t, tracker, captured)
	Clear(inv)
	require.False(t, IsAttached(inv))

	evt := event.New(inv.InvocationID, "agent")
	err := captured.EmitAndWait(context.Background(), inv, make(chan *event.Event, 1), evt, time.Second)
	require.ErrorIs(t, err, ErrTrackerClosed)

	err = captured.EmitStateAndWait(context.Background(), inv, make(chan *event.Event, 1), evt, time.Second, "answer")
	require.ErrorIs(t, err, ErrTrackerClosed)
}

func TestTracker_ZeroValueAndEdgeBranches(t *testing.T) {
	// Nil receiver guards.
	var nilTracker *Tracker
	nilTracker.Close(nil)
	require.Nil(t, nilTracker.RequiredStateKeys("id"))
	require.False(t, nilTracker.Claim("id"))
	require.False(t, nilTracker.Acknowledge("id", nil))
	require.False(t, nilTracker.AcknowledgeValue("id", nil, nil))

	// Zero-value Tracker (lazy ensureInitLocked), double Close, empty eventID, and duplicate register.
	var zero Tracker
	zero.Close(nil)
	zero.Close(errors.New("second"))

	inv := agent.NewInvocation()
	var tr Tracker
	Attach(inv, &tr)
	evt := event.New(inv.InvocationID, "agent")
	w, closeCtx, err := tr.register(evt.ID, []string{"k1"})
	require.NoError(t, err)
	require.NotNil(t, w)
	require.NotNil(t, closeCtx)
	_, _, dupErr := tr.register(evt.ID, nil)
	require.ErrorContains(t, dupErr, "duplicate pending event receipt")

	// Emit with already-closed closeCtx.
	closedCtx, cancelClose := context.WithCancelCause(context.Background())
	cancelClose(ErrTrackerClosed)
	require.ErrorIs(t, tr.emitWithClose(context.Background(), closedCtx, inv, make(chan *event.Event, 1), evt), ErrTrackerClosed)

	// waitForSettlement with non-positive timeout (live ctx and canceled ctx).
	res := tr.waitForSettlement(context.Background(), evt.ID, w, 0)
	require.ErrorContains(t, res.err, "timed out waiting for event receipt")

	w2, _, err := tr.register("evt-2", nil)
	require.NoError(t, err)
	cCtx, cCancel := context.WithCancel(context.Background())
	cCancel()
	res2 := tr.waitForSettlement(cCtx, "evt-2", w2, 0)
	require.ErrorIs(t, res2.err, context.Canceled)

	// waitForSettlement when ctx.Deadline() <= timeout and w.done closes first.
	w3, _, err := tr.register("evt-3", nil)
	require.NoError(t, err)
	dlCtx, dlCancel := context.WithTimeout(context.Background(), time.Second)
	defer dlCancel()
	go func() {
		tr.AcknowledgeValue("evt-3", "ok", nil)
	}()
	res3 := tr.waitForSettlement(dlCtx, "evt-3", w3, 2*time.Second)
	require.NoError(t, res3.err)
	require.Equal(t, "ok", res3.value)
}
