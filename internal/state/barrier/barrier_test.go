//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package barrier

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestEnableAndClone(t *testing.T) {
	inv := agent.NewInvocation()
	require.False(t, Enabled(inv))

	Enable(inv)
	require.True(t, Enabled(inv))

	clone := inv.Clone()
	require.True(t, Enabled(clone))
}

func TestEnableNilInvocation(t *testing.T) {
	Enable(nil)
	require.False(t, Enabled(nil))
}

func TestToolCallPersistenceRequirement(t *testing.T) {
	RequireToolCallPersistence(nil, nil)
	require.False(t, ToolCallPersistenceRequired(nil))
	inv := agent.NewInvocation()
	require.False(t, ToolCallPersistenceRequired(inv))
	RequireToolCallPersistence(inv, nil)
	require.True(t, ToolCallPersistenceRequired(inv))
	require.True(t, ToolCallPersistenceRequired(inv.Clone()))
	require.False(t, Enabled(inv), "requesting synchronization must not advertise a completion consumer")
}

func TestChangedToolCallScope(t *testing.T) {
	inv := agent.NewInvocation(agent.WithInvocationEventFilterKey("a"))
	RequireToolCallPersistence(inv, func(original, processed *event.Event) bool {
		return original == processed
	})
	response := &model.Response{ID: "reused", Choices: []model.Choice{
		{Message: model.Message{ToolCalls: []model.ToolCall{{ID: "auto_call_0"}}}},
	}}
	first := event.NewResponseEvent(inv.InvocationID, "worker", response)
	second := event.NewResponseEvent(inv.InvocationID, "worker", response)
	ctx := context.Background()
	firstBatch := WithToolCallEvent(ctx, first.ID)
	secondBatch := WithToolCallEvent(ctx, second.ID)
	child := inv.Clone()
	RequireToolCallPersistence(child, nil)

	CheckToolCallEvent(inv, first, nil)
	CheckToolCallEvent(inv, second, second)
	// The second event may arrive before all first-batch siblings run.
	require.False(t, ToolCallEventChanged(secondBatch, child))
	require.True(t, ToolCallEventChanged(firstBatch, child))
	require.True(t, ToolCallEventChanged(firstBatch, inv))
	require.False(t, ToolCallEventChanged(ctx, inv))
	require.False(t, ToolCallEventChanged(firstBatch, agent.NewInvocation()))
}
