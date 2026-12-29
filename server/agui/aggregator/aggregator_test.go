//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package aggregator

import (
	"context"
	"strings"
	"testing"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"github.com/stretchr/testify/require"
)

func TestAggregatorMergesSameMessage(t *testing.T) {
	ctx := context.Background()
	agg := New(ctx)

	events, err := agg.Append(ctx, aguievents.NewTextMessageContentEvent("msg", "hello"))
	require.NoError(t, err)
	require.Nil(t, events)

	events, err = agg.Append(ctx, aguievents.NewTextMessageContentEvent("msg", "world"))
	require.NoError(t, err)
	require.Nil(t, events)

	flushed, err := agg.Flush(ctx)
	require.NoError(t, err)
	require.Len(t, flushed, 1)
	content, ok := flushed[0].(*aguievents.TextMessageContentEvent)
	require.True(t, ok)
	require.Equal(t, "helloworld", content.Delta)

	flushed, err = agg.Flush(ctx)
	require.NoError(t, err)
	require.Nil(t, flushed)
}

func TestAggregatorFlushOnMessageChange(t *testing.T) {
	ctx := context.Background()
	agg := New(ctx)
	firstFlush, err := agg.Append(ctx, aguievents.NewTextMessageContentEvent("first", "hi"))
	require.NoError(t, err)
	require.Nil(t, firstFlush)
	flushed, err := agg.Append(ctx, aguievents.NewTextMessageContentEvent("second", "there"))
	require.NoError(t, err)
	require.Len(t, flushed, 1)
	first, ok := flushed[0].(*aguievents.TextMessageContentEvent)
	require.True(t, ok)
	require.Equal(t, "hi", first.Delta)
	rest, err := agg.Flush(ctx)
	require.NoError(t, err)
	require.Len(t, rest, 1)
	second, ok := rest[0].(*aguievents.TextMessageContentEvent)
	require.True(t, ok)
	require.Equal(t, "there", second.Delta)
}

func TestAggregatorPreservesInterleavedMessageOrder(t *testing.T) {
	ctx := context.Background()
	agg := New(ctx)
	events, err := agg.Append(ctx, aguievents.NewTextMessageContentEvent("msg-a", "a1"))
	require.NoError(t, err)
	require.Nil(t, events)
	events, err = agg.Append(ctx, aguievents.NewTextMessageContentEvent("msg-b", "b1"))
	require.NoError(t, err)
	requireTextContent(t, events, "msg-a", "a1")
	events, err = agg.Append(ctx, aguievents.NewTextMessageContentEvent("msg-a", "a2"))
	require.NoError(t, err)
	requireTextContent(t, events, "msg-b", "b1")
	events, err = agg.Append(ctx, aguievents.NewTextMessageContentEvent("msg-b", "b2"))
	require.NoError(t, err)
	requireTextContent(t, events, "msg-a", "a2")
	flushed, err := agg.Flush(ctx)
	require.NoError(t, err)
	requireTextContent(t, flushed, "msg-b", "b2")
}

func requireTextContent(t *testing.T, events []aguievents.Event, messageID, delta string) {
	t.Helper()
	require.Len(t, events, 1)
	content, ok := events[0].(*aguievents.TextMessageContentEvent)
	require.True(t, ok)
	require.Equal(t, messageID, content.MessageID)
	require.Equal(t, delta, content.Delta)
}

func TestAggregatorMergesReasoningSameMessage(t *testing.T) {
	ctx := context.Background()
	agg := New(ctx)
	events, err := agg.Append(ctx, aguievents.NewReasoningMessageContentEvent("msg", "think"))
	require.NoError(t, err)
	require.Nil(t, events)
	events, err = agg.Append(ctx, aguievents.NewReasoningMessageContentEvent("msg", "ing"))
	require.NoError(t, err)
	require.Nil(t, events)
	flushed, err := agg.Flush(ctx)
	require.NoError(t, err)
	require.Len(t, flushed, 1)
	content, ok := flushed[0].(*aguievents.ReasoningMessageContentEvent)
	require.True(t, ok)
	require.Equal(t, "thinking", content.Delta)
}

func TestAggregatorMergesToolArgsSameToolCall(t *testing.T) {
	ctx := context.Background()
	agg := New(ctx)
	events, err := agg.Append(ctx, aguievents.NewToolCallArgsEvent("call-1", `{"content":"12`))
	require.NoError(t, err)
	require.Nil(t, events)
	events, err = agg.Append(ctx, aguievents.NewToolCallArgsEvent("call-1", `34"}`))
	require.NoError(t, err)
	require.Nil(t, events)
	flushed, err := agg.Flush(ctx)
	require.NoError(t, err)
	require.Len(t, flushed, 1)
	args, ok := flushed[0].(*aguievents.ToolCallArgsEvent)
	require.True(t, ok)
	require.Equal(t, "call-1", args.ToolCallID)
	require.Equal(t, `{"content":"1234"}`, args.Delta)
}

func TestAggregatorFlushesToolArgsOnToolCallChange(t *testing.T) {
	ctx := context.Background()
	agg := New(ctx)
	events, err := agg.Append(ctx, aguievents.NewToolCallArgsEvent("call-1", `{"first":`))
	require.NoError(t, err)
	require.Nil(t, events)
	events, err = agg.Append(ctx, aguievents.NewToolCallArgsEvent("call-2", `{"second":`))
	require.NoError(t, err)
	require.Len(t, events, 1)
	first, ok := events[0].(*aguievents.ToolCallArgsEvent)
	require.True(t, ok)
	require.Equal(t, "call-1", first.ToolCallID)
	require.Equal(t, `{"first":`, first.Delta)
	rest, err := agg.Flush(ctx)
	require.NoError(t, err)
	require.Len(t, rest, 1)
	second, ok := rest[0].(*aguievents.ToolCallArgsEvent)
	require.True(t, ok)
	require.Equal(t, "call-2", second.ToolCallID)
	require.Equal(t, `{"second":`, second.Delta)
}

func TestAggregatorDoesNotMergeAcrossNonContentBarrier(t *testing.T) {
	ctx := context.Background()
	agg := New(ctx)
	events, err := agg.Append(ctx, aguievents.NewToolCallArgsEvent("call-1", `{"content":"12`))
	require.NoError(t, err)
	require.Nil(t, events)
	custom := aguievents.NewCustomEvent("progress", aguievents.WithValue("interrupted"))
	events, err = agg.Append(ctx, custom)
	require.NoError(t, err)
	require.Len(t, events, 2)
	first, ok := events[0].(*aguievents.ToolCallArgsEvent)
	require.True(t, ok)
	require.Equal(t, "call-1", first.ToolCallID)
	require.Equal(t, `{"content":"12`, first.Delta)
	require.Same(t, custom, events[1])
	events, err = agg.Append(ctx, aguievents.NewToolCallArgsEvent("call-1", `34"}`))
	require.NoError(t, err)
	require.Nil(t, events)
	rest, err := agg.Flush(ctx)
	require.NoError(t, err)
	require.Len(t, rest, 1)
	second, ok := rest[0].(*aguievents.ToolCallArgsEvent)
	require.True(t, ok)
	require.Equal(t, "call-1", second.ToolCallID)
	require.Equal(t, `34"}`, second.Delta)
}

func TestAggregatorFlushIncludesNonTextEvent(t *testing.T) {
	ctx := context.Background()
	agg := New(ctx)
	_, err := agg.Append(ctx, aguievents.NewTextMessageContentEvent("msg", "abc"))
	require.NoError(t, err)
	runStarted := aguievents.NewRunStartedEvent("thread", "run")
	events, err := agg.Append(ctx, runStarted)
	require.NoError(t, err)
	require.Len(t, events, 2)
	content, ok := events[0].(*aguievents.TextMessageContentEvent)
	require.True(t, ok)
	require.Equal(t, "abc", content.Delta)
	require.Same(t, runStarted, events[1])
	flushed, err := agg.Flush(ctx)
	require.NoError(t, err)
	require.Nil(t, flushed)
}

func TestAggregatorFlushesOnContentTypeChange(t *testing.T) {
	ctx := context.Background()
	agg := New(ctx)
	_, err := agg.Append(ctx, aguievents.NewReasoningMessageContentEvent("msg", "a"))
	require.NoError(t, err)
	events, err := agg.Append(ctx, aguievents.NewTextMessageContentEvent("msg", "b"))
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.IsType(t, (*aguievents.ReasoningMessageContentEvent)(nil), events[0])
	flushed, err := agg.Flush(ctx)
	require.NoError(t, err)
	require.Len(t, flushed, 1)
	require.IsType(t, (*aguievents.TextMessageContentEvent)(nil), flushed[0])
}

func TestAggregatorDoesNotMergeAfterEnd(t *testing.T) {
	ctx := context.Background()
	agg := New(ctx)
	events, err := agg.Append(ctx, aguievents.NewTextMessageContentEvent("msg", "before"))
	require.NoError(t, err)
	require.Nil(t, events)
	end := aguievents.NewTextMessageEndEvent("msg")
	events, err = agg.Append(ctx, end)
	require.NoError(t, err)
	require.Len(t, events, 2)
	first, ok := events[0].(*aguievents.TextMessageContentEvent)
	require.True(t, ok)
	require.Equal(t, "before", first.Delta)
	require.Same(t, end, events[1])
	events, err = agg.Append(ctx, aguievents.NewTextMessageContentEvent("msg", "after"))
	require.NoError(t, err)
	require.Nil(t, events)
	flushed, err := agg.Flush(ctx)
	require.NoError(t, err)
	require.Len(t, flushed, 1)
	second, ok := flushed[0].(*aguievents.TextMessageContentEvent)
	require.True(t, ok)
	require.Equal(t, "after", second.Delta)
}

func TestAggregatorDisabledPassThrough(t *testing.T) {
	ctx := context.Background()
	content := aguievents.NewTextMessageContentEvent("msg", "data")
	agg := New(ctx, WithEnabled(false))

	events, err := agg.Append(ctx, content)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Same(t, content, events[0])

	flushed, err := agg.Flush(ctx)
	require.NoError(t, err)
	require.Nil(t, flushed)
}

func TestInterleavedReasoningLastOccurrenceAndOwnership(t *testing.T) {
	ctx := context.Background()
	agg := New(ctx, WithInterleavedReasoning(true))
	for i, id := range []string{"a", "b", "c", "b", "a"} {
		event := aguievents.NewReasoningMessageContentEvent(id, string(rune('1'+i)))
		event.SetTimestamp(int64(i + 1))
		if i == 3 {
			event.TimestampMs = nil
		}
		out, err := agg.Append(ctx, event)
		require.NoError(t, err)
		require.Empty(t, out)
		// Events handed to the live stream may be reused or changed by its caller.
		event.Delta = "changed"
		event.MessageID = "changed"
		if event.TimestampMs != nil {
			*event.TimestampMs = 99
		}
	}
	out, err := agg.Flush(ctx)
	require.NoError(t, err)
	require.Len(t, out, 3)
	for i, want := range []struct {
		id, text string
		ms       int64
	}{{"c", "3", 3}, {"b", "24", 0}, {"a", "15", 5}} {
		got := out[i].(*aguievents.ReasoningMessageContentEvent)
		require.Equal(t, want.id, got.MessageID)
		require.Equal(t, want.text, got.Delta)
		if want.ms == 0 {
			require.Nil(t, got.TimestampMs)
		} else {
			require.Equal(t, &want.ms, got.TimestampMs)
		}
	}
	out, err = agg.Flush(ctx)
	require.NoError(t, err)
	require.Empty(t, out)
}

func TestInterleavedReasoningBoundaries(t *testing.T) {
	ctx := context.Background()
	decorated := aguievents.NewReasoningMessageContentEvent("a", "raw")
	decorated.RawEvent = map[string]any{"source": "child"}
	for _, boundary := range []aguievents.Event{
		decorated,
		aguievents.NewReasoningMessageContentEvent("", "missing id"),
		aguievents.NewReasoningMessageContentEvent("a", ""),
		aguievents.NewReasoningMessageEndEvent("a"),
		aguievents.NewCustomEvent("progress"),
		aguievents.NewRunFinishedEvent("thread", "run"),
	} {
		agg := New(ctx, WithInterleavedReasoning(true))
		appendEvent := func(event aguievents.Event) []aguievents.Event {
			out, err := agg.Append(ctx, event)
			require.NoError(t, err)
			return out
		}
		require.Empty(t, appendEvent(aguievents.NewReasoningMessageContentEvent("a", "before")))
		out := appendEvent(boundary)
		require.Len(t, out, 2)
		require.Equal(t, "before", out[0].(*aguievents.ReasoningMessageContentEvent).Delta)
		require.Same(t, boundary, out[1])
		require.Empty(t, appendEvent(aguievents.NewReasoningMessageContentEvent("a", "after")))
		out = appendEvent(aguievents.NewTextMessageContentEvent("a", "text"))
		require.Len(t, out, 1)
		require.Equal(t, "after", out[0].(*aguievents.ReasoningMessageContentEvent).Delta)
		out = appendEvent(aguievents.NewToolCallArgsEvent("tool", "{}"))
		requireTextContent(t, out, "a", "text")
		out = appendEvent(aguievents.NewReasoningMessageContentEvent("a", "next"))
		require.Len(t, out, 1)
		require.Equal(t, "{}", out[0].(*aguievents.ToolCallArgsEvent).Delta)
		out, err := agg.Flush(ctx)
		require.NoError(t, err)
		require.Len(t, out, 1)
		require.Equal(t, "next", out[0].(*aguievents.ReasoningMessageContentEvent).Delta)
	}
}

func TestInterleavedReasoningIsOptIn(t *testing.T) {
	ctx := context.Background()
	for _, agg := range []Aggregator{New(ctx), New(ctx, WithInterleavedReasoning(false))} {
		_, err := agg.Append(ctx, aguievents.NewReasoningMessageContentEvent("a", "one"))
		require.NoError(t, err)
		out, err := agg.Append(ctx, aguievents.NewReasoningMessageContentEvent("b", "two"))
		require.NoError(t, err)
		require.Len(t, out, 1)
		require.Equal(t, "one", out[0].(*aguievents.ReasoningMessageContentEvent).Delta)
	}
	agg := New(ctx, WithEnabled(false), WithInterleavedReasoning(true))
	original := aguievents.NewReasoningMessageContentEvent("a", "one")
	out, err := agg.Append(ctx, original)
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.Same(t, original, out[0])
}

func TestInterleavedReasoningFlushSeparatesBatchesWithoutTruncation(t *testing.T) {
	ctx := context.Background()
	agg := New(ctx, WithInterleavedReasoning(true))
	for _, text := range []string{strings.Repeat("思", 2048), "next"} {
		for _, e := range []*aguievents.ReasoningMessageContentEvent{
			aguievents.NewReasoningMessageContentEvent("a", text),
			aguievents.NewReasoningMessageContentEvent("b", "other"),
			aguievents.NewReasoningMessageContentEvent("a", "!"),
		} {
			out, err := agg.Append(ctx, e)
			require.NoError(t, err)
			require.Empty(t, out)
		}
		out, err := agg.Flush(ctx)
		require.NoError(t, err)
		require.Len(t, out, 2)
		require.Equal(t, "other", out[0].(*aguievents.ReasoningMessageContentEvent).Delta)
		require.Equal(t, text+"!", out[1].(*aguievents.ReasoningMessageContentEvent).Delta)
	}
}

func TestInterleavedReasoningRetainsPrefixBeforeMissingStart(t *testing.T) {
	ctx := context.Background()
	agg := New(ctx, WithInterleavedReasoning(true))
	add := func(e aguievents.Event) []aguievents.Event {
		out, err := agg.Append(ctx, e)
		require.NoError(t, err)
		return out
	}
	add(aguievents.NewRunStartedEvent("thread", "run"))
	add(aguievents.NewReasoningMessageStartEvent("valid", "reasoning"))
	add(aguievents.NewReasoningMessageContentEvent("valid", "first"))
	_, err := agg.Flush(ctx)
	require.NoError(t, err)
	require.Empty(t, add(aguievents.NewReasoningMessageContentEvent("valid", "before")))
	orphan := aguievents.NewReasoningMessageContentEvent("orphan", "missing start")
	out := add(orphan)
	require.Len(t, out, 2)
	require.Equal(t, "before", out[0].(*aguievents.ReasoningMessageContentEvent).Delta)
	require.Same(t, orphan, out[1])
	require.Empty(t, add(aguievents.NewReasoningMessageContentEvent("valid", "after")))
	add(aguievents.NewReasoningMessageEndEvent("valid"))
	add(aguievents.NewRunStartedEvent("thread", "new"))
	require.Same(t, orphan, add(orphan)[0])
}

func TestInterleavedReasoningRetainsPrefixAfterChunkEnd(t *testing.T) {
	ctx := context.Background()
	id, delta, end := "b", "text", ""
	for _, endID := range []*string{&id, nil} {
		agg := New(ctx, WithInterleavedReasoning(true))
		var deltas []string
		for _, e := range []aguievents.Event{
			aguievents.NewRunStartedEvent("thread", "run"),
			aguievents.NewReasoningMessageStartEvent("a", "reasoning"),
			aguievents.NewReasoningMessageStartEvent(id, "reasoning"),
			aguievents.NewReasoningMessageChunkEvent(&id, &delta),
			aguievents.NewReasoningMessageChunkEvent(endID, &end),
			aguievents.NewReasoningMessageContentEvent("a", "before"),
			aguievents.NewReasoningMessageContentEvent(id, "after end"),
			aguievents.NewReasoningMessageContentEvent("a", "after"),
			aguievents.NewReasoningMessageEndEvent("a"),
		} {
			out, err := agg.Append(ctx, e)
			require.NoError(t, err)
			for _, event := range out {
				if content, ok := event.(*aguievents.ReasoningMessageContentEvent); ok {
					deltas = append(deltas, content.Delta)
				}
			}
		}
		// Strict replay stops at the invalid content for b.
		require.Equal(t, []string{"before", "after end", "after"}, deltas)
	}
}
