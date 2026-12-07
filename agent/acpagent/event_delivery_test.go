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
