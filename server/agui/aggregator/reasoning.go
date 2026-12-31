//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package aggregator

import (
	"container/list"
	"strings"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
)

// Moving a message to the back on each delta keeps last-occurrence order
// without retaining a slot for every input fragment.
type reasoningBatch struct {
	seen        map[string]bool // Message IDs introduced in the current run, across flushes.
	lastChunkID string
	messages    map[string]*list.Element
	order       list.List
}

type reasoningMessage struct {
	event *aguievents.ReasoningMessageContentEvent
	text  strings.Builder
}

func newReasoningBatch() *reasoningBatch {
	return &reasoningBatch{messages: make(map[string]*list.Element)}
}

func (b *reasoningBatch) observe(event aguievents.Event) {
	switch e := event.(type) {
	case *aguievents.RunStartedEvent:
		b.seen = make(map[string]bool)
		b.lastChunkID = ""
	case *aguievents.RunFinishedEvent, *aguievents.RunErrorEvent:
		b.seen = nil
		b.lastChunkID = ""
	case *aguievents.ReasoningMessageStartEvent:
		if b.seen != nil {
			b.seen[e.MessageID] = true
		}
	case *aguievents.ReasoningMessageEndEvent:
		delete(b.seen, e.MessageID)
		if e.MessageID == b.lastChunkID {
			b.lastChunkID = ""
		}
	case *aguievents.ReasoningMessageChunkEvent:
		// As in the history reducer, chunks may omit the previous ID
		// and an empty delta ends that message.
		if e.MessageID != nil && *e.MessageID != "" {
			b.lastChunkID = *e.MessageID
		}
		if b.seen == nil || b.lastChunkID == "" || e.Delta == nil {
			return
		}
		if *e.Delta == "" {
			delete(b.seen, b.lastChunkID)
			b.lastChunkID = ""
		} else {
			b.seen[b.lastChunkID] = true
		}
	}
}

func (a *aggregator) handleInterleavedReasoning(e *aguievents.ReasoningMessageContentEvent) []aguievents.Event {
	// Do not drop source metadata or combine unrelated or malformed deltas.
	if e == nil || e.BaseEvent == nil || e.RawEvent != nil ||
		e.EventType != aguievents.EventTypeReasoningMessageContent || e.MessageID == "" || e.Delta == "" {
		return append(a.flush(), e)
	}
	// A strict history reader stops at the first content event without
	// a matching start. Keep that first occurrence at its original position
	// so a valid message cannot move across the error boundary.
	batch := a.interleaved
	if batch.seen != nil && !batch.seen[e.MessageID] {
		batch.seen[e.MessageID] = true
		return append(a.flush(), e)
	}
	var out []aguievents.Event
	if a.lastType != bufferTypeReasoning {
		out = a.flush()
		a.lastType = bufferTypeReasoning
	}
	elem := batch.messages[e.MessageID]
	if elem == nil {
		elem = batch.order.PushBack(&reasoningMessage{
			event: aguievents.NewReasoningMessageContentEvent(e.MessageID, ""),
		})
		batch.messages[e.MessageID] = elem
	} else {
		batch.order.MoveToBack(elem)
	}
	m := elem.Value.(*reasoningMessage)
	m.text.WriteString(e.Delta)
	// The caller can mutate both the input and its timestamp after Append.
	m.event.TimestampMs = nil
	if e.TimestampMs != nil {
		m.event.SetTimestamp(*e.TimestampMs)
	}
	return out
}

func (b *reasoningBatch) drain() []aguievents.Event {
	events := make([]aguievents.Event, 0, b.order.Len())
	for el := b.order.Front(); el != nil; el = el.Next() {
		m := el.Value.(*reasoningMessage)
		m.event.Delta = m.text.String()
		events = append(events, m.event)
	}
	b.order.Init()
	clear(b.messages)
	return events
}
