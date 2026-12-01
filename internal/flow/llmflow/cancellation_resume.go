//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package llmflow

import (
	"context"
	"errors"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/tooljournal"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const resumeSourceKey = "__resume_source_event__"

func preparePendingToolCalls(ctx context.Context, inv *agent.Invocation) (*model.Response, error) {
	if inv == nil || !inv.RunOptions.Resume || inv.Session == nil {
		return nil, nil
	}
	records, err := tooljournal.Index(inv.Session)
	if err != nil {
		return nil, err
	}
	inv.Session.EventMu.RLock()
	events := append([]event.Event(nil), inv.Session.Events...)
	inv.Session.EventMu.RUnlock()
	if recorded, ok := findRecordedPendingRound(events, records); ok {
		return tooljournal.PrepareResume(ctx, inv, recorded.event, recorded.record)
	}
	return prepareLegacyPendingToolCalls(inv, events)
}

type recordedPendingRound struct {
	event  event.Event
	record tooljournal.Record
}

func findRecordedPendingRound(
	events []event.Event,
	records map[string]tooljournal.Record,
) (recordedPendingRound, bool) {
	if len(records) == 0 {
		return recordedPendingRound{}, false
	}
	var tailRequest string
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.Response == nil || e.IsPartial || !e.IsValidContent() {
			continue
		}
		if tailRequest == "" {
			tailRequest = e.RequestID
		} else if e.RequestID != "" && e.RequestID != tailRequest {
			return recordedPendingRound{}, false
		}
		if e.IsToolCallResponse() || isProviderActionResponse(e.Response) {
			record, ok := records[e.ID]
			if !ok {
				return recordedPendingRound{}, false
			}
			return recordedPendingRound{event: e, record: record}, true
		}
		if e.IsToolResultResponse() || e.IsError() {
			continue
		}
		return recordedPendingRound{}, false
	}
	return recordedPendingRound{}, false
}

func prepareLegacyPendingToolCalls(inv *agent.Invocation, events []event.Event) (*model.Response, error) {
	pending := pendingToolCallResponse(inv)
	if pending == nil {
		return nil, nil
	}
	if inv.RunOptions.StrictToolResume {
		return nil, errors.New("cannot resume legacy tool calls without execution evidence")
	}
	if len(events) > 0 {
		last := events[len(events)-1]
		if last.Response == pending && last.IsToolCallResponse() {
			inv.SetState(resumeSourceKey, last.ID)
		}
	}
	return pending, nil
}
