// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.

package summaryview

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestAsyncPreTailoringSnapshotOnlyAdmitsExactScopedHistory(t *testing.T) {
	for _, mode := range []string{"root", "preserved-after-next-tool-iteration", "normalized-only", "no-budget-proof", "child", "foreign-event", "orphaned-tool", "tool-callback-rewrite", "text-callback-rewrite"} {
		t.Run(mode, func(t *testing.T) {
			inv := agent.NewInvocation()
			inv.Session = &session.Session{ID: "session", AppName: "app"}
			inv.AgentName, inv.Branch = "agent", "agent"
			msgs := []model.Message{
				model.NewUserMessage("old"),
				{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "call"}}},
				{Role: model.RoleTool, ToolID: "call", Content: "authorized result"},
				model.NewAssistantMessage("old answer"),
				model.NewUserMessage("latest remains raw"),
			}
			if mode == "child" {
				inv.ParentMetadata = &agent.ParentInvocationMetadata{}
			}
			v := &View{SessionID: "session", FilterKey: "app", ContentRequestLength: len(msgs)}
			for i, m := range msgs {
				e := event.New("test", "agent")
				e.Timestamp = time.Unix(int64(i+1), 0)
				e.FilterKey, e.Branch = "app", "agent"
				if mode == "foreign-event" && i == 2 {
					e.Branch = "agent/child"
				}
				e.Response = &model.Response{Choices: []model.Choice{{Message: m}}}
				if mode == "orphaned-tool" && i == 1 {
					m.ToolCalls = nil
					e.Choices[0].Message = m
					msgs[i] = m
				}
				v.Items = append(v.Items, Item{Message: m, EffectiveEvent: *e, Boundary: Boundary{EventID: e.ID, Timestamp: e.Timestamp}, RequestIndex: i})
			}
			AttachProjection(inv, v)
			if mode == "tool-callback-rewrite" {
				msgs[2].Content = "rewritten but same tool id"
			}
			if mode == "text-callback-rewrite" {
				msgs[0].Content = "redacted"
			}
			Finalize(inv, &model.Request{Messages: msgs}, 100)
			if mode == "normalized-only" {
				RetainAfterNormalization(inv)
			} else {
				if mode != "no-budget-proof" {
					RetainForAsyncRecovery(inv, 0)
				}
				InvalidateBinding(inv)
			}
			if mode == "preserved-after-next-tool-iteration" {
				// The next tool/model pass rebuilds the ordinary request.
				Clear(inv)
				AttachProjection(inv, v)
				Finalize(inv, &model.Request{Messages: msgs}, 100)
				RetainAfterNormalization(inv)
			}
			normal, ok := Snapshot(inv)
			require.True(t, ok)
			require.False(t, normal.Bound)
			async, ok := SnapshotForAsyncSummary(inv)
			require.True(t, ok)
			recovery := mode == "root" || mode == "preserved-after-next-tool-iteration"
			require.Equal(t, recovery, IsPreTailoring(ContextWithView(context.Background(), async)))
			if mode == "normalized-only" {
				require.True(t, async.Bound)
				require.Len(t, async.Items, 5)
			}
			if recovery {
				require.Len(t, async.Items, 4)
				require.Equal(t, "authorized result", async.Items[2].EffectiveEvent.Choices[0].Message.Content)
				require.Equal(t, v.Items[3].Boundary, async.Items[3].Boundary)
				async.Items[2].EffectiveEvent.Choices[0].Message.Content = "mutated snapshot"
				again, _ := SnapshotForAsyncSummary(inv)
				require.Equal(t, "authorized result", again.Items[2].EffectiveEvent.Choices[0].Message.Content)
				if mode == "preserved-after-next-tool-iteration" {
					MarkPreTailoringRejected(inv)
					kept, ok := SnapshotForAsyncSummary(inv)
					require.True(t, ok, "later request rejection cannot erase proven earlier history")
					require.True(t, IsPreTailoring(ContextWithView(context.Background(), kept)))
					inv.Session.UserID = "different user"
					_, ok = SnapshotForAsyncSummary(inv)
					require.False(t, ok, "frozen candidate cannot cross scope")
				}
			}
		})
	}
}

func TestPreTailoringRequiresAnExactRootRequestAndKeepsRejectionLocal(t *testing.T) {
	inv := agent.NewInvocation()
	MarkPreTailoringRejected(nil)
	MarkPreTailoringRejected(inv)
	require.False(t, PreTailoringRejected(nil))
	require.False(t, PreTailoringRejected(inv))
	require.False(t, HasPreTailoringBindingMismatch(inv))

	inv.Session = &session.Session{ID: "session", AppName: "app"}
	inv.AgentName, inv.Branch = "agent", "agent"
	msg := model.NewUserMessage("approved")
	view := &View{SessionID: "session", FilterKey: "app", ContentRequestLength: 1, Items: []Item{{Message: msg}}}
	req := &model.Request{Messages: []model.Message{msg}}
	AttachProjection(inv, view)
	require.True(t, HasPreTailoringBindingMismatch(inv))
	require.False(t, MatchesPreTailoringRequest(inv, nil))
	Finalize(inv, req, 100)
	require.True(t, MatchesPreTailoringRequest(inv, req))
	require.False(t, MatchesPreTailoringRequest(inv, &model.Request{}))
	require.False(t, MatchesPreTailoringRequest(inv, &model.Request{Messages: []model.Message{model.NewUserMessage("rewrite")}}))

	MarkPreTailoringRejected(inv)
	MarkPreTailoringRejected(inv)
	require.True(t, PreTailoringRejected(inv))
	require.False(t, PreTailoringRejected(agent.NewInvocation()))

	// Even a valid, exact root request cannot recover the latest user turn itself.
	AttachProjection(inv, view)
	Finalize(inv, req, 100)
	RetainForAsyncRecovery(inv, 3)
	InvalidateBinding(inv)
	async, ok := SnapshotForAsyncSummary(inv)
	require.True(t, ok)
	require.False(t, IsPreTailoring(ContextWithView(context.Background(), async)))
	require.Zero(t, async.PreTailoringSummaryMaxCalls())
	require.False(t, IsPreTailoring(nil))

	for _, invalid := range []*View{
		{SessionID: "other", FilterKey: "app"},
		{SessionID: "session", FilterKey: "foreign"},
		{SessionID: "session", FilterKey: "app", PreviousSummaryInItems: true},
	} {
		AttachProjection(inv, invalid)
		require.False(t, CanRetainPreTailoring(inv))
		require.False(t, HasPreTailoringBindingMismatch(inv))
	}
}

func TestPreTailoringRequiresClosedToolGroups(t *testing.T) {
	call := Item{Message: model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "call"}}}}
	reply := Item{Message: model.Message{Role: model.RoleTool, ToolID: "call"}}
	newTurn := Item{Message: model.NewUserMessage("next turn")}
	require.True(t, completeToolPairs([]Item{call, reply, newTurn}))
	require.False(t, completeToolPairs([]Item{call, newTurn, reply}))
	require.False(t, completeToolPairs([]Item{call, reply, call, reply}))
	require.False(t, completeToolPairs([]Item{call}))
	wrongRole := call
	wrongRole.Message.Role = model.RoleUser
	require.False(t, completeToolPairs([]Item{wrongRole, reply}))
}

func TestPreTailoringIgnoresOnlyProvenCoveredUserAnchor(t *testing.T) {
	for _, mode := range []string{"covered", "unmarked", "foreign", "no prior", "non-user"} {
		t.Run(mode, func(t *testing.T) {
			inv := agent.NewInvocation()
			inv.Session = &session.Session{ID: "session", AppName: "app"}
			inv.AgentName, inv.Branch = "agent", "agent"
			v := &View{SessionID: "session", FilterKey: "app", PreviousSummary: "committed checkpoint"}
			if mode == "no prior" {
				v.PreviousSummary = ""
			}
			msgs := []model.Message{model.NewUserMessage("already summarized"), model.NewAssistantMessage("unsummarized"), model.NewUserMessage("latest")}
			if mode == "non-user" {
				msgs[0].Role = model.RoleAssistant
			}
			for i, m := range msgs {
				e := event.New("fixture", "agent")
				e.Timestamp = time.Unix(int64(i+1), 0)
				e.FilterKey, e.Branch = "app", "agent"
				e.Response = &model.Response{Choices: []model.Choice{{Message: m}}}
				item := Item{Message: m, EffectiveEvent: *e, Boundary: Boundary{EventID: e.ID, Timestamp: e.Timestamp}, RequestIndex: i}
				if i == 0 {
					item.CoveredUserAnchor = mode != "unmarked"
					item.Boundary = Boundary{}
					if mode == "foreign" {
						item.EffectiveEvent.Branch = "foreign"
					}
				}
				v.Items = append(v.Items, item)
			}
			AttachProjection(inv, v)
			Finalize(inv, &model.Request{Messages: msgs}, 100)
			result := RetainForAsyncRecovery(inv, 0)
			InvalidateBinding(inv)
			if mode != "covered" {
				want := map[string]string{"unmarked": "zero_boundary", "foreign": "branch_mismatch",
					"no prior": "unproven_covered_user_anchor", "non-user": "unproven_covered_user_anchor"}
				require.Equal(t, "historical_scope_mismatch:"+want[mode], result)
				return
			}
			require.Empty(t, result)
			view, ok := SnapshotForAsyncSummary(inv)
			require.True(t, ok)
			require.Len(t, view.Items, 1)
			require.Equal(t, v.Items[1].Boundary, view.Items[0].Boundary)
			require.Equal(t, msgs[1], view.Items[0].Message)
			require.Equal(t, "already summarized", msgs[0].Content, "main model input was not modified by recovery")
		})
	}
}

func TestHistoricalScopeRejectionDetails(t *testing.T) {
	now := time.Unix(5, 0)
	e := event.New("fixture", "root")
	e.ID, e.Timestamp, e.FilterKey, e.Branch = "event", now, "app", "root"
	base := Item{Boundary: Boundary{EventID: "event", Timestamp: now}, EffectiveEvent: *e}
	for _, tc := range []struct {
		want   string
		mutate func(*Item)
	}{
		{"", func(*Item) {}},
		{"event_id_mismatch", func(i *Item) { i.Boundary.EventID = "other" }},
		{"timestamp_mismatch", func(i *Item) { i.Boundary.Timestamp = now.Add(time.Second) }},
		{"filter_key_mismatch", func(i *Item) { i.EffectiveEvent.FilterKey = "other" }},
		{"branch_mismatch", func(i *Item) { i.EffectiveEvent.Branch = "other" }},
		{"parent_metadata_present", func(i *Item) { i.EffectiveEvent.ParentMetadata = &event.ParentInvocationMetadata{} }},
		{"parent_invocation_present", func(i *Item) { i.EffectiveEvent.ParentInvocationID = "parent" }},
	} {
		item := base
		tc.mutate(&item)
		require.Equal(t, tc.want, historicalScopeRejection(item, "app", "root"))
	}
}
