//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acpagent

import (
	"context"
	"testing"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"
)

func TestActiveTurnRegistryClearsOnlyMatchingTurn(t *testing.T) {
	t.Parallel()

	registry := newActiveTurnRegistry()
	first := &activeTurn{ctx: context.Background()}
	second := &activeTurn{ctx: context.Background()}
	registry.set("session-1", first)

	got, ok := registry.get("session-1")
	require.True(t, ok)
	require.Same(t, first, got)

	registry.set("session-1", second)
	registry.clear("session-1", first)
	got, ok = registry.get("session-1")
	require.True(t, ok)
	require.Same(t, second, got)

	registry.clear("session-1", second)
	_, ok = registry.get("session-1")
	require.False(t, ok)
}

func TestProcessTurnRegistriesAreIndependent(t *testing.T) {
	t.Parallel()

	oldProcess := &processConnection{activeTurns: newActiveTurnRegistry()}
	newProcess := &processConnection{activeTurns: newActiveTurnRegistry()}
	oldTurn := newActiveTurn(context.Background(), nil, nil)
	newTurn := newActiveTurn(context.Background(), nil, nil)

	newProcess.activeTurns.set("session-1", newTurn)
	oldProcess.activeTurns.set("session-1", oldTurn)

	gotNew, ok := newProcess.activeTurns.get("session-1")
	require.True(t, ok)
	require.Same(t, newTurn, gotNew)
	gotOld, ok := oldProcess.activeTurns.get("session-1")
	require.True(t, ok)
	require.Same(t, oldTurn, gotOld)

	oldProcess.activeTurns.clear("session-1", oldTurn)
	gotNew, ok = newProcess.activeTurns.get("session-1")
	require.True(t, ok)
	require.Same(t, newTurn, gotNew)
}

func TestActiveTurnQueueOverflowRecordsFailureWithoutCancelingTurn(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	turn := newActiveTurn(ctx, nil, cancel)
	for i := 0; i < defaultSessionUpdateQueueSize; i++ {
		require.NoError(t, turn.enqueue(acpsdk.SessionNotification{}))
	}
	require.ErrorIs(
		t,
		turn.enqueue(acpsdk.SessionNotification{}),
		errSessionUpdateOverflow,
	)
	require.True(t, turn.hasOverflowed())
	require.ErrorIs(t, turn.failureError(), errSessionUpdateOverflow)
	select {
	case <-ctx.Done():
		t.Fatal("overflow canceled the turn context before cancellation was confirmed")
	default:
	}
}
