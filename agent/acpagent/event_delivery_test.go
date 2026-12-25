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
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestPromptDeliveryPreservesPredecessorsDuringCompletion(t *testing.T) {
	t.Parallel()
	for iteration := 0; iteration < 20000; iteration++ {
		out := make(chan *event.Event, 8)
		delivery := newPromptDelivery(
			&ACPAgent{config: processConfig{Name: "test-agent"}},
			context.Background(), &agent.Invocation{InvocationID: "invocation-1"},
			&acpSession{}, out, nil,
		)
		if iteration%2 == 0 {
			runtime.Gosched()
		}
		partial := deliveryTestEvent("partial", false)
		toolCall := deliveryToolCallTestEvent()
		toolResult := deliveryToolResultTestEvent()
		final := deliveryTestEvent("final", true)
		delivery.update(partial)
		delivery.update(toolCall)
		delivery.update(toolResult)
		delivery.complete(final)
		got := collectEventsBounded(t, out)
		require.Equal(t, []*event.Event{partial, toolCall, toolResult, final}, got, "iteration %d", iteration)
		require.Zero(t, delivery.dropped.Load())
	}
}

func TestPromptDeliveryFinishDuringIdleCheckDrainsEvents(t *testing.T) {
	for _, terminal := range []string{"final", "error", "close"} {
		t.Run(terminal, func(t *testing.T) {
			ctx := &pausedDeliveryContext{
				Context: context.Background(),
				entered: make(chan struct{}),
				release: make(chan struct{}),
			}
			defer close(ctx.release)
			out := make(chan *event.Event, 8)
			delivery := newPromptDelivery(
				&ACPAgent{config: processConfig{Name: "test-agent"}},
				ctx, &agent.Invocation{InvocationID: "invocation-1"},
				&acpSession{}, out, nil,
			)
			select {
			case <-ctx.entered:
			case <-time.After(time.Second):
				t.Fatal("delivery did not reach the idle check")
			}
			partial := deliveryTestEvent("partial", false)
			tool := deliveryToolResultTestEvent()
			delivery.update(partial)
			delivery.update(tool)
			final := deliveryTestEvent("final", true)
			switch terminal {
			case "final":
				delivery.complete(final)
			case "error":
				delivery.fail(errors.New("prompt failed"))
			case "close":
				delivery.close()
			}
			ctx.release <- struct{}{}
			got := collectEventsBounded(t, out)
			wantLen := 3
			if terminal == "close" {
				wantLen = 2
			}
			require.Len(t, got, wantLen)
			require.Same(t, partial, got[0])
			require.Same(t, tool, got[1])
			if terminal == "final" {
				require.Same(t, final, got[2])
			} else if terminal == "error" {
				require.True(t, got[2].IsError())
				require.Equal(t, "prompt failed", got[2].Error.Message)
			}
		})
	}
}

type pausedDeliveryContext struct {
	context.Context
	once             sync.Once
	entered, release chan struct{}
}

func (c *pausedDeliveryContext) Err() error {
	c.once.Do(func() {
		close(c.entered)
		<-c.release
	})
	return c.Context.Err()
}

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
