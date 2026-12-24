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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
)

func TestEmitAndWaitOutcomes(t *testing.T) {
	for _, outcome := range []string{"success", "failure", "timeout", "cancel", "deadline", "clear"} {
		outcome := outcome
		t.Run(outcome, func(t *testing.T) {
			inv := agent.NewInvocation()
			tracker := NewTracker()
			Attach(inv, tracker)
			require.True(t, IsAttached(inv))

			out := make(chan *event.Event, 1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			timeout := 30 * time.Millisecond
			if outcome == "deadline" {
				ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
				defer cancel()
				timeout = 20 * time.Millisecond
			}
			evt := event.New(inv.InvocationID, "agent")
			done := make(chan error, 1)
			go func() {
				done <- EmitAndWait(ctx, inv, out, evt, timeout)
			}()
			sent := <-out
			require.Same(t, evt, sent)
			require.True(t, sent.RequiresCompletion)

			cause := errors.New("storage unavailable")
			switch outcome {
			case "success":
				Acknowledge(inv, evt.ID, nil)
			case "failure":
				Acknowledge(inv, evt.ID, cause)
			case "cancel":
				cancel()
			case "clear":
				Clear(inv)
			}

			err := <-done
			switch outcome {
			case "success":
				require.NoError(t, err)
			case "failure":
				require.ErrorIs(t, err, cause)
			case "timeout":
				require.ErrorContains(t, err, "timed out")
			case "cancel":
				require.ErrorIs(t, err, context.Canceled)
			case "deadline":
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case "clear":
				require.ErrorIs(t, err, ErrTrackerClosed)
			}

			tracker.mu.Lock()
			require.Empty(t, tracker.waiters)
			tracker.mu.Unlock()
			// Late / duplicate acknowledgements must never block or panic.
			Acknowledge(inv, evt.ID, nil)
			tracker.Acknowledge(evt.ID, nil)
		})
	}
}

func TestEmitAndWaitErrorsAndNilSafety(t *testing.T) {
	require.False(t, IsAttached(nil))
	Attach(nil, NewTracker())
	Clear(nil)
	Acknowledge(nil, "id", nil)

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
