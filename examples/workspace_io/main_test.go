//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func assistantEvent(content string, done bool) *event.Event {
	return &event.Event{
		Response: &model.Response{
			Done: done,
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: content,
					},
				},
			},
		},
	}
}

// TestDrainEventsReadsPastDone makes sure a done event does not end the drain:
// the runner emits it before AfterAgent mirrors the workspace files.
func TestDrainEventsReadsPastDone(t *testing.T) {
	events := make(chan *event.Event, 2)
	events <- assistantEvent("first", true)
	events <- assistantEvent("after done", false)
	close(events)

	require.NoError(t, drainEvents(events))
	// Returning on the first done event would leave the second one buffered.
	require.Zero(t, len(events))
}

func TestDrainEventsReturnsAgentError(t *testing.T) {
	events := make(chan *event.Event, 2)
	events <- &event.Event{
		Response: &model.Response{
			Error: &model.ResponseError{Message: "boom"},
		},
	}
	events <- assistantEvent("late", true)
	close(events)

	err := drainEvents(events)
	require.Error(t, err)
	require.Contains(t, err.Error(), "boom")
	// The stream is drained even when the first event carries an error.
	require.Zero(t, len(events))
}

// TestDrainEventsToleratesEventsWithoutResponse covers events that carry no
// model response, where reading the promoted Error field would panic.
func TestDrainEventsToleratesEventsWithoutResponse(t *testing.T) {
	events := make(chan *event.Event, 2)
	events <- &event.Event{}
	events <- nil
	close(events)

	require.NoError(t, drainEvents(events))
	require.Zero(t, len(events))
}
