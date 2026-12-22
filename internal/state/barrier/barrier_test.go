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
	RequireToolCallPersistence(inv, func(_, _ *event.Event) bool { return false })
	original := &event.Event{FilterKey: "a", Response: &model.Response{Choices: []model.Choice{
		{Message: model.Message{ToolCalls: []model.ToolCall{{ID: "first"}, {ID: "second"}}}},
	}}}
	CheckToolCallEvent(inv, original, nil)
	child := inv.Clone()
	RequireToolCallPersistence(child, nil)
	require.True(t, ToolCallEventChanged(child, "first"))
	require.True(t, ToolCallEventChanged(child, "second"))
	require.False(t, ToolCallEventChanged(child, "other"))
	require.False(t, ToolCallEventChanged(inv.Clone(agent.WithInvocationEventFilterKey("b")), "first"))
	next := agent.NewInvocation(agent.WithInvocationEventFilterKey("a"))
	RequireToolCallPersistence(next, nil)
	require.False(t, ToolCallEventChanged(next, "first"))
}
