//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package processor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/internal/toolcall"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestReplayInterruptedCalls(t *testing.T) {
	call := func(id string, ids ...string) event.Event {
		return toolTranscriptTestEvent(id, id, testCallMessage(t, false, "", ids...), "")
	}
	res := func(run, id, text string) event.Event {
		return toolTranscriptTestEvent(run, run, model.NewToolMessage(id, "lookup", text), model.ObjectTypeToolResponse)
	}
	user := func(run string) event.Event {
		u := toolTranscriptTestEvent(run, run, model.NewUserMessage(run), "")
		u.Author = "user"
		return u
	}
	read := func(t *testing.T, evs []event.Event, cut int, invID string, opts ...ContentOption) []string {
		t.Helper()
		evs = timedTestEvents(time.Unix(1700000000, 0), evs...)
		inv := testInvocation(persistTestEvents(t, evs), invID, invID, model.NewUserMessage(invID))
		if cut >= 0 {
			inv.Session.Summaries = map[string]*session.Summary{"": {
				Summary:   "summarized first turn",
				UpdatedAt: evs[cut].Timestamp,
				Boundary: &session.SummaryBoundary{
					LastEventID: evs[cut].ID, CutoffAt: evs[cut].Timestamp,
				},
			}}
		}
		req := &model.Request{}
		opts = append(opts, WithAddSessionSummary(cut >= 0))
		NewContentRequestProcessor(opts...).ProcessRequest(context.Background(), inv, req, nil)
		var values []string
		for _, m := range req.Messages {
			if m.Role == model.RoleTool {
				values = append(values, m.Content)
			}
		}
		return values
	}
	t.Run("unmarked results in reverse order", func(t *testing.T) {
		evs := []event.Event{
			user("A"), call("A", "x", "y"), res("external-y", "y", "Y"), user("C"),
			res("external-x", "x", "X"), user("status"),
		}
		evs[2].Author, evs[4].Author = "user", "user"
		partial := read(t, evs[:4], -1, "C")
		final := read(t, evs, -1, "status")
		require.Len(t, partial, 2)
		require.Contains(t, partial[0], "outcome is unknown")
		require.Equal(t, "Y", partial[1])
		require.Equal(t, []string{"X", "Y"}, final)
	})
	t.Run("a summary cannot disambiguate a result", func(t *testing.T) {
		evs := []event.Event{
			user("A"), call("A", "x"), user("C"), call("C", "x"),
			res("legacy-resume", "x", "A-only"), user("status"),
		}
		full := read(t, evs, -1, "status")
		cut := read(t, evs, 1, "status")
		require.Len(t, full, 2)
		require.Contains(t, full[0], "outcome is unknown")
		require.Contains(t, full[1], "outcome is unknown")
		require.Len(t, cut, 1)
		require.Contains(t, cut[0], "outcome is unknown")
	})
	t.Run("late independent completion", func(t *testing.T) {
		evs := []event.Event{
			user("A"), call("A", "x", "y"), user("C"), call("C", "z"),
			res("A", "y", "A-only"), res("C", "z", "C-only"),
		}
		current := read(t, evs, -1, "C")
		followup := read(t, evs, -1, "status")
		require.Contains(t, followup, "A-only")
		require.Contains(t, current, "A-only")
		require.Equal(t, followup, current)
	})
	t.Run("omitting a completed call retains sibling choices", func(t *testing.T) {
		both := res("external", "x", "X")
		both.Choices = append(both.Choices, res("external", "y", "Y").Choices[0])
		evs := []event.Event{user("A"), call("A", "x"), user("C"), call("C", "y", "z"), both, user("status")}
		got := read(t, evs, -1, "status", WithToolTranscriptMode(ToolTranscriptModeOmitPreviousCompleted))
		require.Len(t, got, 2)
		require.Equal(t, "Y", got[0])
		require.Contains(t, got[1], "outcome is unknown")
	})
	t.Run("a hidden branch cannot compete for a result", func(t *testing.T) {
		evs := []event.Event{user("A"), call("A", "x"), user("C"), call("C", "x"), res("external", "x", "C only"), user("status")}
		evs[1].FilterKey = "other"
		require.Equal(t, []string{"C only"}, read(t, evs, 1, "status", WithBranchFilterMode(BranchFilterModeExact)))
	})
	t.Run("a saved empty result is complete", func(t *testing.T) {
		evs := []event.Event{user("A"), call("A", "x", "y", "z"), res("A", "y", ""), res("A", "z", "Z"), user("status")}
		toolresultround.Mark(&evs[2], true)
		toolresultround.Mark(&evs[3], true)
		got := read(t, evs, -1, "status")
		require.Len(t, got, 3)
		require.Contains(t, got[0], "outcome is unknown")
		require.Equal(t, []string{"", "Z"}, got[1:])
	})
	t.Run("late output cannot summarize the newer turn", func(t *testing.T) {
		evs := timedTestEvents(time.Unix(1700000000, 0), user("A"), call("A", "x", "y"), user("C"), res("A", "x", "late"))
		before := persistTestEvents(t, evs)
		inv := testInvocation(evs, "C", "C", model.NewUserMessage("C"))
		h := NewContentRequestProcessor().getIncrementHistoryAfterCutoff(inv, nil, summaryHistoryCutoff{})
		require.Len(t, h.items, 5)
		require.Equal(t, "late", h.items[2].Message.Content)
		require.True(t, h.items[2].Boundary.IsZero())
		require.True(t, h.items[3].Boundary.IsZero())
		require.Equal(t, evs[2].ID, h.items[4].Boundary.EventID)
		require.Equal(t, "C", h.messages[4].Content)
		require.Equal(t, before, persistTestEvents(t, inv.Session.Events))
	})
	t.Run("legacy result waits for direct evidence", func(t *testing.T) {
		evs := []event.Event{user("A"), call("A", "x"), user("C"), call("C", "x"), res("worker", "x", "A"), res("C", "x", "C"), user("status")}
		require.Equal(t, []string{"A", "C"}, read(t, evs, -1, "status"))
	})
	t.Run("unknown resume source does not fall back to a reused ID", func(t *testing.T) {
		retry := res("retry", "x", "A")
		toolresultround.MarkResume(toolresultround.WithResumeSource(context.Background(), "retry", "filtered"), &retry)
		evs := []event.Event{user("C"), call("C", "x"), retry, user("status")}
		got := read(t, evs, -1, "status")
		require.Len(t, got, 1)
		require.Contains(t, got[0], "outcome is unknown")
	})
	t.Run("child input does not interrupt the parent", func(t *testing.T) {
		child := user("child")
		child.ParentInvocationID = "A"
		evs := timedTestEvents(time.Unix(1700000000, 0), user("A"), call("A", "x"), child)
		inv := testInvocation(evs, "resume", "resume", model.Message{})
		h := NewContentRequestProcessor().getIncrementHistoryAfterCutoff(inv, nil, summaryHistoryCutoff{})
		for _, m := range h.messages {
			require.NotEqual(t, model.RoleTool, m.Role)
		}
	})
}

func TestCurrentLateToolResult(t *testing.T) {
	user := func(run, text string) event.Event {
		e := toolTranscriptTestEvent(run, run, model.NewUserMessage(text), "")
		e.Author = "user"
		return e
	}
	call := toolTranscriptTestEvent("i1", "i1", testCallMessage(t, false, "", "a"), "")
	call.LongRunningToolIDs = map[string]struct{}{"a": {}}
	input := model.NewToolMessage("a", "lookup", "late value")
	late := toolTranscriptTestEvent("i3", "i3", input, model.ObjectTypeToolResponse)
	late.Author = "user"
	base := timedTestEvents(time.Unix(1700000000, 0),
		user("i1", "q1"), call, user("i2", "q2"),
		toolTranscriptTestEvent("i2", "i2", model.NewAssistantMessage("a2"), ""), late)
	noCallEventID := append([]event.Event(nil), base...)
	noCallEventID[1].ID = ""
	withExtraTurn := timedTestEvents(time.Unix(1700000000, 0),
		base[0], call, user("extra", "older question"),
		toolTranscriptTestEvent("extra", "extra", model.NewAssistantMessage("older answer"), ""),
		base[2], base[3], late)
	for _, tc := range []struct {
		name   string
		events []event.Event
		limit  int
	}{
		{"persisted input", base, 0},
		{"unique call without an event ID", noCallEventID, 0},
		{"input not yet stored", base[:4], 0},
		{"only the active batch crosses the window boundary", withExtraTurn, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := persistTestEvents(t, tc.events)
			inv := testInvocation(events, "i3", "i3", input)
			p := NewContentRequestProcessor(WithMaxHistoryRuns(tc.limit))
			req := &model.Request{}
			p.ProcessRequest(context.Background(), inv, req, nil)
			msgs := toolcall.SanitizeMessagesWithTools(context.Background(), req.Messages, nil)
			if tc.limit == 0 {
				require.Equal(t, "q1", msgs[0].Content)
				msgs = msgs[1:]
			}
			require.Len(t, msgs, 5)
			require.Equal(t, call.Choices[0].Message, msgs[0])
			require.Equal(t, input, msgs[1])
			require.Equal(t, model.NewUserMessage("q2"), msgs[2])
			require.Equal(t, model.NewAssistantMessage("a2"), msgs[3])
			require.Equal(t, model.RoleUser, msgs[4].Role)
			require.Contains(t, msgs[4].Content, "arrived")
			require.NotContains(t, msgs[4].Content, input.Content)
			require.Equal(t, persistTestEvents(t, tc.events), inv.Session.Events)
			summaryview.Finalize(inv, req, 0)
			view, ok := summaryview.Snapshot(inv)
			require.True(t, ok)
			require.True(t, view.Bound)
			require.Len(t, view.Items, len(req.Messages))
			tail := view.Items[len(view.Items)-1]
			require.True(t, tail.Boundary.IsZero())
			require.Empty(t, tail.EffectiveEvent.ID)
		})
	}
	t.Run("merged result with a sibling saved earlier", func(t *testing.T) {
		batch := toolTranscriptTestEvent("i1", "i1", testCallMessage(t, false, "", "b", "a"), "")
		sibling := toolTranscriptTestEvent("i1", "i1", model.NewToolMessage("b", "lookup", "saved"), model.ObjectTypeToolResponse)
		events := timedTestEvents(time.Unix(1700000000, 0), base[0], batch, sibling, base[2], base[3], late)
		inv := testInvocation(events, "i3", "i3", input)
		h := NewContentRequestProcessor().getIncrementHistoryAfterCutoff(inv, nil, summaryHistoryCutoff{})
		require.Len(t, h.messages, 7)
		require.Equal(t, sibling.Choices[0].Message, h.messages[2])
		require.Equal(t, input, h.messages[3])
		require.Contains(t, h.messages[6].Content, "arrived")
	})
	t.Run("later model step has its own input", func(t *testing.T) {
		next := toolTranscriptTestEvent("i3", "i3", testCallMessage(t, false, "", "b"), "")
		answer := model.NewToolMessage("b", "lookup", "new value")
		result := toolTranscriptTestEvent("i3", "i3", answer, model.ObjectTypeToolResponse)
		inv := testInvocation(append(base, next, result), "i3", "i3", input)
		h := NewContentRequestProcessor().getIncrementHistoryAfterCutoff(inv, nil, summaryHistoryCutoff{})
		require.Len(t, h.messages, 7)
		require.Equal(t, answer, h.messages[6])
	})
	t.Run("adjacent result needs no notification", func(t *testing.T) {
		inv := testInvocation([]event.Event{base[0], base[1], base[4]}, "i3", "i3", input)
		h := NewContentRequestProcessor().getIncrementHistoryAfterCutoff(inv, nil, summaryHistoryCutoff{})
		require.Len(t, h.messages, 3)
		require.Equal(t, input, h.messages[2])
	})
	t.Run("later turn does not repeat the notification", func(t *testing.T) {
		next := model.NewUserMessage("status")
		inv := testInvocation(base, "i4", "i4", next)
		h := NewContentRequestProcessor().getIncrementHistoryAfterCutoff(inv, nil, summaryHistoryCutoff{})
		require.Len(t, h.messages, 6)
		require.Equal(t, input, h.messages[2])
		require.Equal(t, next, h.messages[5])
	})
}

func TestRepeatedIDInOneExecution(t *testing.T) {
	first := testCallMessage(t, false, "", "x")
	first.Content = "first lookup"
	second := testCallMessage(t, false, "", "x")
	second.Content = "second lookup"
	result := model.NewToolMessage("x", "lookup", "second result")
	events := timedTestEvents(time.Unix(1700000000, 0),
		toolTranscriptTestEvent("r", "i", first, ""),
		toolTranscriptTestEvent("r", "i", second, ""),
		toolTranscriptTestEvent("r", "i", result, model.ObjectTypeToolResponse),
	)
	t.Run("latest call gets the direct result", func(t *testing.T) {
		inv := testInvocation(events, "i", "r", model.Message{})
		req := &model.Request{}
		NewContentRequestProcessor().ProcessRequest(context.Background(), inv, req, nil)
		msgs := toolcall.SanitizeMessagesWithTools(context.Background(), req.Messages, nil)
		require.GreaterOrEqual(t, len(msgs), 2)
		require.Equal(t, []model.Message{second, result}, msgs[len(msgs)-2:])
	})
	t.Run("another direct result cannot spill into an older call", func(t *testing.T) {
		bound := toolResponseMatchesByCallEvent(append(events, events[2]))
		require.NotContains(t, bound, 0)
		require.Len(t, bound[1], 1)
		require.Equal(t, 2, bound[1][0].eventIndex)
	})
	t.Run("an explicit resume can still answer the earlier call", func(t *testing.T) {
		retry := toolTranscriptTestEvent("rr", "other", model.NewToolMessage("x", "lookup", "first result"), model.ObjectTypeToolResponse)
		toolresultround.MarkResume(toolresultround.WithResumeSource(context.Background(), "other", events[0].ID), &retry)
		bound := toolResponseMatchesByCallEvent(append(events, retry))
		require.Len(t, bound[0], 1)
		require.Equal(t, 3, bound[0][0].eventIndex)
		require.Len(t, bound[1], 1)
		require.Equal(t, 2, bound[1][0].eventIndex)
	})
}
