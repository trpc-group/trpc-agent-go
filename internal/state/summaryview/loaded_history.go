//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package summaryview

import (
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/session/hook"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

const loadedHistoryStateKey = "trpc_agent.summary.loaded_history"

// The opaque holder keeps invocation views from deep-copying the snapshot.
type loadedHistoryState struct {
	history *hook.LoadedHistory
}

// AttachLoadedHistory stores the immutable source of the root session read.
func AttachLoadedHistory(inv *agent.Invocation, history *hook.LoadedHistory) {
	if history != nil {
		inv.SetState(loadedHistoryStateKey, &loadedHistoryState{history: history})
	}
}

func recoverableLoadedHistory(inv *agent.Invocation, view *View, input []Item, loaded *hook.LoadedHistory) ([]Item, string) {
	if loaded.Key != recoveryScope(inv) || !loaded.Generation.Equal(inv.Session.CreatedAt) {
		return nil, "no_persisted_anchor"
	}
	items := make([]Item, 0, len(input))
	for _, item := range input {
		if item.CoveredUserAnchor && item.Boundary.IsZero() && view.PreviousSummary != "" {
			continue
		}
		item.Boundary = Boundary{}
		items = append(items, item)
	}
	order, startOrdinal := projectedLoadedOrder(items, loaded.Events, view.PreviousBoundary)

	// A restore or projection can reorder events. A prefix must not advance
	// past a durable event still represented later in the projected history.
	right := make([]int, len(items)+1)
	right[len(items)] = len(loaded.Events) + 1
	for i := len(items) - 1; i >= 0; i-- {
		right[i] = right[i+1]
		if order[i] != 0 && order[i] < right[i] {
			right[i] = order[i]
		}
	}

	maxOrdinal, anchorOrdinal, lastOrdinal, lastEnd := 0, 0, 0, -1
	for i := range items {
		ordinal := order[i]
		maxOrdinal = max(maxOrdinal, ordinal)
		// All stored rows preserve ordering, but only a stored root event
		// can advance the root cursor. Other rows remain summary context.
		if ordinal > anchorOrdinal && loaded.Events[ordinal-1].AnchorBranch == inv.Branch {
			anchorOrdinal = ordinal
		}
		if anchorOrdinal == 0 || maxOrdinal >= right[i+1] {
			continue
		}
		e := loaded.Events[anchorOrdinal-1]
		if !afterLoadedCheckpoint(e.Timestamp, anchorOrdinal, view.PreviousBoundary.Timestamp, startOrdinal) {
			continue
		}
		// The same durable boundary may cover several projected items, such
		// as a call followed by a read-hook result and closing assistant
		// message. Attach it once, after the last of those items, so the
		// worker's next segment starts after the whole group.
		if lastOrdinal == anchorOrdinal {
			items[lastEnd].Boundary = Boundary{}
		}
		items[i].Boundary = Boundary{EventID: e.ID, Timestamp: e.Timestamp}
		lastOrdinal, lastEnd = anchorOrdinal, i
	}
	if lastEnd == -1 {
		return nil, "no_persisted_anchor"
	}
	return items, ""
}

// The predecessor is normally absent from the projected delta. Only its
// unique position in the original read can break a timestamp tie.
func afterLoadedCheckpoint(at time.Time, ordinal int, since time.Time, startOrdinal int) bool {
	if at.Equal(since) {
		return startOrdinal > 0 && ordinal > startOrdinal
	}
	return at.After(since)
}

func projectedLoadedOrder(items []Item, loaded []hook.LoadedEvent, start Boundary) ([]int, int) {
	// The input was already bound to the model request. Loaded events prove
	// write positions, not what the read hook may include in that request.
	ordinals := make(map[string]int, len(loaded))
	for i, evt := range loaded {
		if _, duplicate := ordinals[evt.ID]; duplicate {
			ordinals[evt.ID] = 0
		} else {
			ordinals[evt.ID] = i + 1
		}
	}

	position := func(b Boundary) int {
		ordinal := ordinals[b.EventID]
		if b.EventID == "" || ordinal == 0 || b.Timestamp.IsZero() || !loaded[ordinal-1].Timestamp.Equal(b.Timestamp) {
			return 0
		}
		return ordinal
	}
	order := make([]int, len(items))
	for i, item := range items {
		e := item.EffectiveEvent
		order[i] = position(Boundary{EventID: e.ID, Timestamp: e.Timestamp})
	}
	return order, position(start)
}

// FollowsAtSameTime checks two exact anchors against the original read order.
// With read hooks the session may have been reordered, so only the captured
// pre-hook identities are authoritative. Without hooks use the worker's copy.
func (v *View) FollowsAtSameTime(events []event.Event, old, next *session.SummaryBoundary) bool {
	if old == nil || next == nil || !old.CutoffAt.Equal(next.CutoffAt) ||
		old.LastEventID == "" || next.LastEventID == "" || old.LastEventID == next.LastEventID {
		return false
	}
	n := len(events)
	at := func(i int) Boundary {
		return Boundary{EventID: events[i].ID, Timestamp: events[i].Timestamp}
	}
	if v.loadedHistory != nil {
		loaded := v.loadedHistory.history.Events
		n = len(loaded)
		at = func(i int) Boundary {
			return Boundary{EventID: loaded[i].ID, Timestamp: loaded[i].Timestamp}
		}
	}
	before, after := -1, -1
	for i := 0; i < n; i++ {
		b := at(i)
		switch b.EventID {
		case old.LastEventID:
			if before >= 0 || !b.Timestamp.Equal(old.CutoffAt) {
				return false
			}
			before = i
		case next.LastEventID:
			if after >= 0 || !b.Timestamp.Equal(next.CutoffAt) {
				return false
			}
			after = i
		}
	}
	return before >= 0 && after > before
}
