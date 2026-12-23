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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/session/hook"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestLoadedHistoryGroupsAdvanceFromDurableEventsOnly(t *testing.T) {
	at := time.Unix(100, 0).UTC()
	live := session.NewSession("app", "user", "session")
	inv := agent.NewInvocation(agent.WithInvocationSession(live))
	inv.AgentName, inv.Branch = "root", "root"
	view := &View{SessionID: live.ID, FilterKey: "app"}
	item := func(id string, timestamp time.Time, m model.Message) Item {
		return Item{Message: m, EffectiveEvent: event.Event{ID: id, Timestamp: timestamp}}
	}
	a := item("A", at, model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "call"}}})
	b := item("B", at.Add(time.Second), model.NewAssistantMessage("another real event"))
	r := item("temporary", time.Time{}, model.NewToolMessage("call", "lookup", "cancelled"))
	stop := item("closing", time.Time{}, model.NewAssistantMessage("stopped"))
	foreign := item("foreign", b.EffectiveEvent.Timestamp.Add(time.Second), model.NewAssistantMessage("extra projected text"))
	loaded := &hook.LoadedHistory{Key: recoveryScope(inv), Generation: live.CreatedAt, Events: []hook.LoadedEvent{
		{ID: a.EffectiveEvent.ID, Timestamp: a.EffectiveEvent.Timestamp, AnchorBranch: "root"},
		{ID: b.EffectiveEvent.ID, Timestamp: b.EffectiveEvent.Timestamp, AnchorBranch: "root"},
		{ID: foreign.EffectiveEvent.ID, Timestamp: foreign.EffectiveEvent.Timestamp, AnchorBranch: "root/child"},
	}}

	// Attach the boundary to the end of the selected group, not to the call.
	items, reason := recoverableLoadedHistory(inv, view, []Item{a, r, stop, b}, loaded)
	require.Empty(t, reason)
	detail, rejected := toolPairRejection(items)
	require.Empty(t, detail)
	require.Nil(t, rejected)
	require.True(t, items[0].Boundary.IsZero())
	require.True(t, items[1].Boundary.IsZero())
	require.Equal(t, "A", items[2].Boundary.EventID)
	require.Equal(t, "B", items[3].Boundary.EventID)

	view.PreviousBoundary = Boundary{Timestamp: at, EventID: "A"}
	_, reason = recoverableLoadedHistory(inv, view, []Item{a, r, stop, foreign}, loaded)
	require.Equal(t, "no_persisted_anchor", reason, "visible durable child history cannot advance a root checkpoint")
	items, reason = recoverableLoadedHistory(inv, view, []Item{a, r, stop, b, foreign}, loaded)
	require.Empty(t, reason)
	require.True(t, items[2].Boundary.IsZero(), "replayed old group cannot nominate the old cutoff")
	require.Equal(t, foreign.Message, items[4].Message)
	require.Equal(t, "B", items[4].Boundary.EventID, "visible child history never becomes a root cursor")

	// Seeing B before A must not allow a checkpoint that skips A.
	view.PreviousBoundary = Boundary{}
	items, reason = recoverableLoadedHistory(inv, view, []Item{b, a, r}, loaded)
	require.Empty(t, reason)
	require.True(t, items[0].Boundary.IsZero())
	require.Equal(t, "B", items[2].Boundary.EventID)

	loaded.Key.UserID = "different"
	_, reason = recoverableLoadedHistory(inv, view, []Item{a, r, b}, loaded)
	require.Equal(t, "no_persisted_anchor", reason)
	loaded.Key.UserID = live.UserID
	loaded.Generation = loaded.Generation.Add(time.Second)
	_, reason = recoverableLoadedHistory(inv, view, []Item{a, r, b}, loaded)
	require.Equal(t, "no_persisted_anchor", reason)
}

func TestLoadedHistorySameTimestampRequiresLaterStoredPosition(t *testing.T) {
	at := time.Unix(100, 0).UTC()
	live := session.NewSession("app", "user", "session")
	inv := agent.NewInvocation(agent.WithInvocationSession(live))
	inv.AgentName, inv.Branch = "root", "root"
	view := &View{SessionID: live.ID, FilterKey: "app"}
	// ID order deliberately disagrees with the storage read.
	loaded := &hook.LoadedHistory{Key: recoveryScope(inv), Generation: live.CreatedAt}
	for _, id := range []string{"z", "m", "a"} {
		loaded.Events = append(loaded.Events, hook.LoadedEvent{ID: id, Timestamp: at, AnchorBranch: inv.Branch})
	}
	item := func(id string) Item { return Item{EffectiveEvent: event.Event{ID: id, Timestamp: at}} }
	view.PreviousBoundary = Boundary{Timestamp: at, EventID: "m"}
	items, reason := recoverableLoadedHistory(inv, view, []Item{item("z"), item("m"), item("a")}, loaded)
	require.Empty(t, reason)
	require.True(t, items[0].Boundary.IsZero())
	require.True(t, items[1].Boundary.IsZero())
	require.Equal(t, "a", items[2].Boundary.EventID)

	// A projected position alone cannot authorize a tie.
	for _, id := range []string{"", "missing", "a"} {
		view.PreviousBoundary.EventID = id
		_, reason = recoverableLoadedHistory(inv, view, []Item{item("a")}, loaded)
		require.Equal(t, "no_persisted_anchor", reason)
	}
	view.PreviousBoundary.EventID = "m"
	loaded.Events = append(loaded.Events, loaded.Events[1])
	_, reason = recoverableLoadedHistory(inv, view, []Item{item("a")}, loaded)
	require.Equal(t, "no_persisted_anchor", reason)
}

func TestSameTimeRecoveryChecksWorkerReadOrder(t *testing.T) {
	at := time.Unix(100, 0).UTC()
	old := session.NewSummaryBoundaryWithEventID("app", at, "z")
	next := session.NewSummaryBoundaryWithEventID("app", at, "a")
	z := event.Event{ID: "z", Timestamp: at}
	a := event.Event{ID: "a", Timestamp: at}
	view := &View{}
	require.True(t, view.FollowsAtSameTime([]event.Event{z, a}, old, next))
	require.False(t, view.FollowsAtSameTime([]event.Event{a, z}, old, next))
	require.False(t, view.FollowsAtSameTime([]event.Event{a}, old, next))
	require.False(t, view.FollowsAtSameTime([]event.Event{z, a, z}, old, next))
	require.False(t, view.FollowsAtSameTime([]event.Event{z, a, a}, old, next))
	require.False(t, view.FollowsAtSameTime([]event.Event{z, a}, old, old))
	older := session.NewSummaryBoundaryWithEventID("app", at.Add(-time.Second), "a")
	require.False(t, view.FollowsAtSameTime([]event.Event{z, a}, old, older))
	a.Timestamp = at.Add(time.Nanosecond)
	require.False(t, view.FollowsAtSameTime([]event.Event{z, a}, old, next))
}
