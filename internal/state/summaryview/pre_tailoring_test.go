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
					RetainForAsyncRecovery(inv)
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

func TestPreTailoringCoordinatorSurvivesInvocationView(t *testing.T) {
	inv := agent.NewInvocation()
	inv.Session = &session.Session{ID: "session", AppName: "app", UserID: "user"}
	inv.AgentName, inv.Branch = "agent", "agent"
	StartPreTailoringRun(inv)
	msgs := []model.Message{model.NewUserMessage("old"), model.NewAssistantMessage("answer"), model.NewUserMessage("latest")}
	projection := &View{SessionID: inv.Session.ID, FilterKey: inv.Session.AppName, ContentRequestLength: len(msgs)}
	for i, msg := range msgs {
		e := event.New("test", inv.AgentName)
		e.Response = &model.Response{Choices: []model.Choice{{Message: msg}}}
		e.Timestamp = time.Unix(int64(i+1), 0)
		e.FilterKey, e.Branch = inv.Session.AppName, inv.Branch
		projection.Items = append(projection.Items, Item{
			Message: msg, EffectiveEvent: *e, RequestIndex: i,
			Boundary: Boundary{EventID: e.ID, Timestamp: e.Timestamp},
		})
	}
	AttachProjection(inv, projection)
	Finalize(inv, &model.Request{Messages: msgs}, 100)
	reason, _ := RetainForAsyncRecovery(inv)
	require.Empty(t, reason)
	snapshot, ok := SnapshotForAsyncSummary(inv)
	require.True(t, ok)
	coordinator := snapshot.PreTailoringRun()
	require.NotNil(t, coordinator)

	// Tool invocation views must not wait on the background worker's lock.
	// Re-freeze after each clone so the coordinator is read from the cloned
	// invocation state, rather than from the original frozen candidate.
	coordinator.Lock()
	defer coordinator.Unlock()
	reached := make(chan *PreTailoringRun, 1)
	go func() {
		for i := 0; i < 128; i++ {
			toolView := inv.View()
			reason, _ := RetainForAsyncRecovery(toolView)
			dispatched, ok := FromContext(ContextForAsyncSummary(context.Background(), toolView))
			if reason != "" || !ok || dispatched.PreTailoringRun() != coordinator {
				reached <- nil
				return
			}
		}
		reached <- coordinator
	}()
	for i := 0; i < 128; i++ {
		coordinator.FilterKey = inv.Session.AppName
	}
	select {
	case got := <-reached:
		require.Same(t, coordinator, got, "the async worker must receive the same coordinator")
	case <-time.After(5 * time.Second):
		t.Fatal("creating an invocation view blocked on the worker's lock")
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
	RetainForAsyncRecovery(inv)
	InvalidateBinding(inv)
	async, ok := SnapshotForAsyncSummary(inv)
	require.True(t, ok)
	require.False(t, IsPreTailoring(ContextWithView(context.Background(), async)))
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
	call := Item{Message: model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "a"}}}}
	parallel := Item{Message: model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "a"}, {ID: "b"}}}}
	reply := Item{Message: model.NewToolMessage("a", "lookup", "result a")}
	replyB := Item{Message: model.NewToolMessage("b", "lookup", "result b")}
	orphan := Item{Message: model.NewToolMessage("other", "lookup", "result without call")}
	newTurn := Item{Message: model.NewUserMessage("next turn")}
	wrongRole := call
	wrongRole.Message.Role = model.RoleUser
	emptyID := Item{Message: model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{}}}}

	detail, rejected := toolPairRejection([]Item{parallel, replyB, reply, newTurn})
	require.Empty(t, detail)
	require.Nil(t, rejected)

	for _, tc := range []struct {
		name, detail string
		items        []Item
		index        int
		role         model.Role
		pending      int
	}{
		{"missing before user", "missing_tool_result", []Item{parallel, reply, newTurn, replyB}, 2, model.RoleUser, 1},
		{"missing at end", "missing_tool_result", []Item{parallel}, -1, "", 2},
		{"orphan result", "unmatched_tool_result", []Item{orphan}, 0, model.RoleTool, 0},
		{"duplicate result", "unmatched_tool_result", []Item{call, reply, reply}, 2, model.RoleTool, 0},
		{"duplicate call", "duplicate_tool_call", []Item{call, reply, call, reply}, 2, model.RoleAssistant, 0},
		{"call on wrong role", "invalid_tool_call", []Item{wrongRole, reply}, 0, model.RoleUser, 0},
		{"call with empty ID", "invalid_tool_call", []Item{emptyID}, 0, model.RoleAssistant, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detail, rejected := toolPairRejection(tc.items)
			require.Equal(t, tc.detail, detail)
			require.NotNil(t, rejected)
			require.Equal(t, tc.index, rejected.Index)
			require.Equal(t, string(tc.role), rejected.Role)
			require.NotNil(t, rejected.PendingToolCalls)
			require.Equal(t, tc.pending, *rejected.PendingToolCalls)
		})
	}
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
			result, rejected := RetainForAsyncRecovery(inv)
			InvalidateBinding(inv)
			if mode != "covered" {
				want := map[string]string{"unmarked": "zero_boundary", "foreign": "branch_mismatch",
					"no prior": "unproven_covered_user_anchor", "non-user": "unproven_covered_user_anchor"}
				require.Equal(t, "historical_scope_mismatch:"+want[mode], result)
				require.NotNil(t, rejected)
				require.Zero(t, rejected.Index)
				require.Equal(t, string(msgs[0].Role), rejected.Role)
				require.False(t, rejected.FilterKeyEmpty)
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

func TestPreTailoringUsesLastChoiceOfStoredEventAsBoundary(t *testing.T) {
	inv := agent.NewInvocation()
	inv.Session = &session.Session{ID: "session", AppName: "app", UserID: "user"}
	inv.AgentName, inv.Branch = "agent", "agent"
	call := model.NewAssistantMessage("")
	call.ToolCalls = []model.ToolCall{{ID: "one"}, {ID: "two"}}
	messages := []model.Message{
		model.NewUserMessage("old"), call,
		model.NewToolMessage("one", "lookup", "first"), model.NewToolMessage("two", "lookup", "second"),
		model.NewAssistantMessage("same stored event"), model.NewAssistantMessage("later stored event"),
		model.NewUserMessage("latest"),
	}
	view := &View{SessionID: inv.Session.ID, FilterKey: inv.Session.AppName, ContentRequestLength: len(messages)}
	for i, message := range messages {
		e := event.New("test", inv.AgentName)
		e.Response = &model.Response{Choices: []model.Choice{{Message: message}}}
		e.FilterKey, e.Branch = inv.Session.AppName, inv.Branch
		e.Timestamp = time.Unix(int64(i+1), 0)
		if i >= 2 && i <= 5 {
			e.Timestamp = time.Unix(3, 0)
		}
		if i >= 2 && i <= 4 {
			e.ID = "shared-event"
		}
		view.Items = append(view.Items, Item{
			Message: message, EffectiveEvent: *e, RequestIndex: i,
			Boundary: Boundary{EventID: e.ID, Timestamp: e.Timestamp},
		})
	}
	AttachProjection(inv, view)
	Finalize(inv, &model.Request{Messages: messages}, 100)
	reason, _ := RetainForAsyncRecovery(inv)
	require.Empty(t, reason)
	recovered, ok := SnapshotForAsyncSummary(inv)
	require.True(t, ok)
	require.Len(t, recovered.Items, 6)
	require.True(t, recovered.Items[2].Boundary.IsZero())
	require.True(t, recovered.Items[3].Boundary.IsZero())
	require.Equal(t, view.Items[4].Boundary, recovered.Items[4].Boundary)
	require.Equal(t, view.Items[5].Boundary, recovered.Items[5].Boundary)
	ordinary, ok := Snapshot(inv)
	require.True(t, ok)
	require.Equal(t, view.Items[2].Boundary, ordinary.Items[2].Boundary)
	require.Equal(t, messages[2], recovered.Items[2].Message)
	require.Equal(t, messages[3], recovered.Items[3].Message)
}
