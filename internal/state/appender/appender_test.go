//
// Tencent is pleased to support the open source community by making trpc-agent-go
// available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package appender

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
)

func TestAppender_Attach_Invoke_Clear(t *testing.T) {
	ctx := context.Background()
	inv := agent.NewInvocation()

	var gotID string
	Attach(inv, func(ctx context.Context, e *event.Event) error {
		if e != nil {
			gotID = e.ID
		}
		return nil
	})

	require.True(t, IsAttached(inv))

	evt := event.New(inv.InvocationID, "author")
	ok, err := Invoke(ctx, inv, evt)
	require.True(t, ok)
	require.NoError(t, err)
	require.Equal(t, evt.ID, gotID)

	clone := inv.Clone()
	require.True(t, IsAttached(clone))

	Clear(inv)
	require.False(t, IsAttached(inv))
	require.False(t, IsAttached(clone))

	ok, err = Invoke(ctx, clone, evt)
	require.False(t, ok)
	require.NoError(t, err)
}

func TestAppender_Attach_ReplacesFunc(t *testing.T) {
	ctx := context.Background()
	inv := agent.NewInvocation()

	var got string
	Attach(inv, func(ctx context.Context, e *event.Event) error {
		got = "first"
		return nil
	})
	Attach(inv, func(ctx context.Context, e *event.Event) error {
		got = "second"
		return nil
	})

	evt := event.New(inv.InvocationID, "author")
	ok, err := Invoke(ctx, inv, evt)
	require.True(t, ok)
	require.NoError(t, err)
	require.Equal(t, "second", got)
}

func TestAppender_NilAndEmptyCases(t *testing.T) {
	ctx := context.Background()
	evt := &event.Event{}

	require.False(t, IsAttached(nil))
	Attach(nil, func(ctx context.Context, e *event.Event) error { return nil })
	Clear(nil)

	ok, err := Invoke(ctx, nil, evt)
	require.False(t, ok)
	require.NoError(t, err)

	inv := agent.NewInvocation()
	ok, err = Invoke(ctx, inv, evt)
	require.False(t, ok)
	require.NoError(t, err)

	Clear(inv)
	require.False(t, IsAttached(inv))
}

func TestAppender_RetainSurvivesClearAndScopesToInvocation(t *testing.T) {
	ctx := context.Background()
	inv := agent.NewInvocation()
	other := agent.NewInvocation()

	var nilCtx context.Context
	require.Equal(t, ctx, Retain(ctx, nil))
	require.Equal(t, ctx, Retain(ctx, inv))
	require.Nil(t, Retain(nilCtx, inv))

	var calls int
	Attach(inv, func(context.Context, *event.Event) error {
		calls++
		return nil
	})
	retained := Retain(ctx, inv)

	Clear(inv)
	require.False(t, IsAttached(inv))

	// Retained appender still invokes for the original invocation after Clear.
	invoked, err := Invoke(retained, inv, event.New("inv", "a"))
	require.True(t, invoked)
	require.NoError(t, err)
	require.Equal(t, 1, calls)

	// Retained appender is scoped strictly to the original invocation.
	invoked, err = Invoke(retained, other, event.New("other", "a"))
	require.False(t, invoked)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
}

func TestAppender_PendingToolResultTrackingAndDrain(t *testing.T) {
	inv := agent.NewInvocation()
	evt1 := event.New("inv", "a")
	evt1.ID = "ev-1"
	evt2 := event.New("inv", "a")
	evt2.ID = "ev-2"

	// Guards when no holder is attached.
	require.False(t, TrackPendingToolResult(nil, "ev-1", evt1))
	require.False(t, TrackPendingToolResult(inv, "ev-1", evt1))
	require.False(t, ClaimPendingToolResult(nil, "ev-1"))
	require.False(t, ClaimPendingToolResult(inv, "ev-1"))
	require.Nil(t, DrainPendingToolResults(nil))
	require.Nil(t, DrainPendingToolResults(inv))

	Attach(inv, func(context.Context, *event.Event) error { return nil })

	// Empty ID or nil event cannot be tracked.
	require.False(t, TrackPendingToolResult(inv, "", evt1))
	require.False(t, TrackPendingToolResult(inv, "ev-1", nil))
	require.False(t, ClaimPendingToolResult(inv, ""))
	require.False(t, ClaimPendingToolResult(inv, "missing"))

	// Track across root and cloned child invocation; claim one, drain remaining in FIFO order.
	child := inv.Clone()
	require.True(t, TrackPendingToolResult(inv, evt1.ID, evt1))
	require.True(t, TrackPendingToolResult(child, evt2.ID, evt2))
	require.True(t, TrackPendingToolResult(child, evt2.ID, evt2)) // idempotent overwrite

	require.True(t, ClaimPendingToolResult(inv, evt1.ID))
	require.False(t, ClaimPendingToolResult(inv, evt1.ID))
	require.False(t, ClaimPendingToolResult(inv, "unknown"))

	drained := DrainPendingToolResults(inv)
	require.Len(t, drained, 1)
	require.Equal(t, evt2.ID, drained[0].EventID)
	require.Equal(t, child, drained[0].Invocation)

	// Draining again returns nil, and further tracking is closed until re-attached.
	require.Nil(t, DrainPendingToolResults(inv))
	require.False(t, TrackPendingToolResult(inv, "ev-3", event.New("inv", "a")))

	// Re-attaching reopens tracking and Clear releases any untracked entries.
	Attach(inv, func(context.Context, *event.Event) error { return nil })
	require.True(t, TrackPendingToolResult(inv, evt1.ID, evt1))
	Clear(inv)
	require.False(t, TrackPendingToolResult(inv, evt1.ID, evt1))
}
