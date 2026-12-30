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

func TestAppender_RetainHandlesPluginsAndDedupeKey(t *testing.T) {
	ctx := context.Background()
	inv := agent.NewInvocation()
	other := agent.NewInvocation()

	// Nil / empty guards.
	var nilCtx context.Context
	require.Equal(t, ctx, Retain(ctx, nil))
	require.Equal(t, ctx, Retain(ctx, inv))
	require.Nil(t, Retain(nilCtx, inv))
	require.Equal(t, ctx, WithDedupeKey(ctx, ""))
	_, ok := DedupeKey(ctx)
	require.False(t, ok)
	_, ok = DedupeKey(nilCtx)
	require.False(t, ok)
	require.False(t, HandlesPlugins(ctx, inv))
	require.Nil(t, Invocation(ctx))
	require.Nil(t, Invocation(nilCtx))

	// Plain Attach reports HandlesPlugins == false.
	Attach(inv, func(context.Context, *event.Event) error { return nil })
	require.False(t, HandlesPlugins(ctx, inv))

	// AttachWithPlugins reports HandlesPlugins == true, propagates caller
	// invocation (including cloned child invocations), and survives Clear via Retain.
	var gotKey string
	var gotInv *agent.Invocation
	var calls int
	AttachWithPlugins(inv, func(callCtx context.Context, _ *event.Event) error {
		calls++
		gotKey, _ = DedupeKey(callCtx)
		gotInv = Invocation(callCtx)
		return nil
	})
	require.True(t, HandlesPlugins(ctx, inv))

	child := inv.Clone()
	child.AgentName = "child"
	invoked, err := Invoke(ctx, child, event.New("child", "child"))
	require.True(t, invoked)
	require.NoError(t, err)
	require.Same(t, child, gotInv)

	retained := Retain(ctx, inv)
	Clear(inv)
	require.False(t, IsAttached(inv))
	require.False(t, HandlesPlugins(ctx, inv))
	require.True(t, HandlesPlugins(retained, inv))
	// Retained appender is scoped strictly to the original invocation.
	require.False(t, HandlesPlugins(retained, other))

	dedupeCtx := WithDedupeKey(retained, "logical-evt-1")
	invoked, err = Invoke(dedupeCtx, inv, event.New("inv", "a"))
	require.True(t, invoked)
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Equal(t, "logical-evt-1", gotKey)
	require.Same(t, inv, gotInv)

	// Other invocation cannot invoke retained appender.
	invoked, err = Invoke(dedupeCtx, other, event.New("other", "a"))
	require.False(t, invoked)
	require.NoError(t, err)
}
