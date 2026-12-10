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
	for _, mode := range []string{"root", "no-budget-proof", "child", "foreign-event", "orphaned-tool", "tool-callback-rewrite", "text-callback-rewrite"} {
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
			InvalidateAfterTailoring(inv, mode != "no-budget-proof", 0)
			normal, ok := Snapshot(inv)
			require.True(t, ok)
			require.False(t, normal.Bound)
			async, ok := SnapshotForAsyncSummary(inv)
			require.True(t, ok)
			require.Equal(t, mode == "root", IsPreTailoring(ContextWithView(context.Background(), async)))
			if mode == "root" {
				require.Len(t, async.Items, 4)
				require.Equal(t, "authorized result", async.Items[2].EffectiveEvent.Choices[0].Message.Content)
				require.Equal(t, v.Items[3].Boundary, async.Items[3].Boundary)
				async.Items[2].EffectiveEvent.Choices[0].Message.Content = "mutated snapshot"
				again, _ := SnapshotForAsyncSummary(inv)
				require.Equal(t, "authorized result", again.Items[2].EffectiveEvent.Choices[0].Message.Content)
			}
		})
	}
}
