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
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestPromptDeliveryPreservesFinalWithSmallBuffer(t *testing.T) {
	t.Parallel()

	out := make(chan *event.Event, 2)
	delivery := newPromptDelivery(
		&ACPAgent{config: processConfig{Name: "test-agent"}},
		context.Background(),
		&agent.Invocation{InvocationID: "invocation-1"},
		&acpSession{},
		out,
		nil,
	)
	first := deliveryTestEvent("first", false)
	second := deliveryTestEvent("second", false)
	final := deliveryTestEvent("final", true)

	delivery.update(first)
	delivery.update(second)
	delivery.complete(final)

	var got []*event.Event
	for evt := range out {
		got = append(got, evt)
	}
	require.NotEmpty(t, got)
	require.Same(t, final, got[len(got)-1])
}

func TestPromptDeliveryPreservesDurableToolEventsWithSmallBuffer(t *testing.T) {
	t.Parallel()

	out := make(chan *event.Event, 2)
	delivery := newPromptDelivery(
		&ACPAgent{config: processConfig{Name: "test-agent"}},
		context.Background(),
		&agent.Invocation{InvocationID: "invocation-1"},
		&acpSession{},
		out,
		nil,
	)
	partial := deliveryTestEvent("partial", false)
	toolCall := deliveryToolCallTestEvent()
	toolResult := deliveryToolResultTestEvent()
	final := deliveryTestEvent("final", true)

	delivery.update(partial)
	delivery.update(toolCall)
	delivery.update(toolResult)
	delivery.complete(final)

	require.Eventually(t, func() bool {
		return len(out) == cap(out)
	}, time.Second, time.Millisecond)

	var got []*event.Event
	for evt := range out {
		got = append(got, evt)
	}
	require.Contains(t, got, toolCall)
	require.Contains(t, got, toolResult)
	require.Same(t, toolCall, got[len(got)-3])
	require.Same(t, toolResult, got[len(got)-2])
	require.Same(t, final, got[len(got)-1])
}

func TestPromptDeliveryReportsLostDurableToolEvents(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := make(chan *event.Event, 4)
	delivery := newPromptDelivery(
		&ACPAgent{config: processConfig{Name: "test-agent"}},
		ctx,
		&agent.Invocation{InvocationID: "invocation-1"},
		&acpSession{},
		out,
		nil,
	)
	delivery.update(deliveryToolCallTestEvent())
	delivery.complete(deliveryTestEvent("final", true))

	var got []*event.Event
	for evt := range out {
		got = append(got, evt)
	}
	require.Len(t, got, 1)
	require.True(t, got[0].IsError())
	require.Contains(t, got[0].Error.Message, "durable tool events were lost")
}

func deliveryTestEvent(content string, done bool) *event.Event {
	return event.New(
		"invocation-1",
		"test-agent",
		event.WithResponse(&model.Response{
			Object:    model.ObjectTypeChatCompletionChunk,
			Done:      done,
			IsPartial: !done,
			Choices: []model.Choice{{
				Message: model.Message{Content: content},
			}},
		}),
	)
}

func deliveryToolCallTestEvent() *event.Event {
	return event.NewResponseEvent(
		"invocation-1",
		"test-agent",
		&model.Response{
			Object: model.ObjectTypeChatCompletion,
			Choices: []model.Choice{{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{{
						ID: "tool-1",
						Function: model.FunctionDefinitionParam{
							Name:      "read_file",
							Arguments: []byte(`{"path":"README.md"}`),
						},
					}},
				},
			}},
		},
	)
}

func deliveryToolResultTestEvent() *event.Event {
	return event.NewResponseEvent(
		"invocation-1",
		"test-agent",
		&model.Response{
			Object: model.ObjectTypeToolResponse,
			Choices: []model.Choice{{
				Message: model.Message{
					Role:     model.RoleTool,
					ToolID:   "tool-1",
					ToolName: "read_file",
					Content:  "contents",
				},
			}},
		},
	)
}
