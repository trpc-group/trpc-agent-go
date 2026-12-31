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

func TestAppender_RetainAndDedupeKey(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inv := agent.NewInvocation()

	var seenKeys []string
	Attach(inv, func(appendCtx context.Context, e *event.Event) error {
		seenKeys = append(seenKeys, DedupeKey(appendCtx, e.ID))
		return nil
	})

	retained := Retain(ctx, inv)
	Clear(inv)
	require.False(t, IsAttached(inv))

	evt := event.New(inv.InvocationID, "author")
	replaced := evt.Clone()
	fallbackCtx := WithDedupeKey(retained, replaced.ID, evt.ID)

	// Same invocation view still reaches retained appender after Clear.
	ok, err := Invoke(fallbackCtx, inv.View(), replaced)
	require.True(t, ok)
	require.NoError(t, err)
	require.Equal(t, []string{evt.ID}, seenKeys)

	// Unrelated event sharing the same context uses its own ID.
	otherEvt := event.New(inv.InvocationID, "author")
	ok, err = Invoke(fallbackCtx, inv, otherEvt)
	require.True(t, ok)
	require.NoError(t, err)
	require.Equal(t, []string{evt.ID, otherEvt.ID}, seenKeys)

	// Retained appender never leaks across invocations.
	otherInv := agent.NewInvocation()
	ok, err = Invoke(fallbackCtx, otherInv, replaced)
	require.False(t, ok)
	require.NoError(t, err)

	// Cancellation propagates through Retain.
	cancel()
	require.ErrorIs(t, retained.Err(), context.Canceled)

	// Nil / unattached cases leave context unchanged.
	base, baseCancel := context.WithCancel(context.Background())
	defer baseCancel()
	require.Same(t, base, Retain(base, nil))
	require.Same(t, base, Retain(base, agent.NewInvocation()))
	require.Equal(t, "plain", DedupeKey(nil, "plain"))
	require.False(t, IsActiveFallback(nil, inv))
	require.False(t, IsActiveFallback(base, inv))
	require.False(t, IsActiveFallback(WithActiveFallback(base, nil), inv))
	require.False(t, IsActiveFallback(WithActiveFallback(base, inv), nil))
	require.True(t, IsActiveFallback(WithActiveFallback(base, inv), inv))
	require.True(t, IsActiveFallback(WithActiveFallback(nil, inv), inv))
	// Different invocation (e.g. AgentTool child) never inherits parent active fallback.
	childInv := agent.NewInvocation()
	parentFallbackCtx := WithActiveFallback(base, inv)
	require.False(t, IsActiveFallback(parentFallbackCtx, childInv))
	require.False(t, IsActiveDispatch(nil))
	require.False(t, IsActiveDispatch(parentFallbackCtx))

	// Invoke resolves authorization per caller invocation so:
	// 1. Cloned invocations (e.g. Ralph inner iteration) sharing the root appender
	//    still authorize when WithActiveFallback was bound to the inner invocation.
	// 2. Child invocations inheriting a parent's context explicitly resolve false.
	rootInv := agent.NewInvocation()
	var dispatches []bool
	Attach(rootInv, func(callCtx context.Context, _ *event.Event) error {
		dispatches = append(dispatches, IsActiveDispatch(callCtx))
		return nil
	})
	ralphInner := rootInv.Clone()
	ralphCtx := WithActiveFallback(Retain(base, ralphInner), ralphInner)
	ok, err = Invoke(ralphCtx, ralphInner, event.New(ralphInner.InvocationID, "author"))
	require.True(t, ok)
	require.NoError(t, err)
	// Child invocation carrying parent's already-resolved context must overwrite to false.
	parentDispatchedCtx := context.WithValue(ralphCtx, activeDispatchKey{}, true)
	unrelatedChild := agent.NewInvocation()
	Attach(unrelatedChild, func(callCtx context.Context, _ *event.Event) error {
		dispatches = append(dispatches, IsActiveDispatch(callCtx))
		return nil
	})
	ok, err = Invoke(parentDispatchedCtx, unrelatedChild, event.New(unrelatedChild.InvocationID, "author"))
	require.True(t, ok)
	require.NoError(t, err)
	require.Equal(t, []bool{true, false}, dispatches)
}
