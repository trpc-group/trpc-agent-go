//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package runner

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func TestCancelToolCalls_OrdinaryHistoryOnNewUserTurn(t *testing.T) {
	call := func(id, name string) model.ToolCall {
		return model.ToolCall{
			ID: id, Type: "function",
			Function: model.FunctionDefinitionParam{Name: name, Arguments: []byte("{}")},
		}
	}
	for _, mode := range []string{"merged", "per_call"} {
		t.Run(mode, func(t *testing.T) {
			ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			svc := inmemory.NewSessionService()
			defer svc.Close()
			batch := model.Message{
				Role:      model.RoleAssistant,
				ToolCalls: []model.ToolCall{call("a", "fast"), call("b", "slow")},
			}
			mdl := &sequentialModel{name: "ordinary", responses: []*model.Response{
				{ID: "first", Done: true, Choices: []model.Choice{{Message: batch}}},
				{ID: "second", Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("answer")}}},
			}}
			started := make(chan struct{})
			release := make(chan struct{})
			fast := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
				return "real value", nil
			}, function.WithName("fast"))
			slow := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
				close(started)
				<-release
				return "late", nil
			}, function.WithName("slow"))
			ag := llmagent.New("ordinary", llmagent.WithModel(mdl),
				llmagent.WithEnableParallelTools(false), llmagent.WithTools([]tool.Tool{fast, slow}))
			r := NewRunner("app", ag, WithSessionService(svc))
			defer r.Close()
			defer close(release)
			perCall := mode == "per_call"
			events, err := r.Run(ctx, "u", "s", model.NewUserMessage("run both"),
				agent.WithRequestID("original"), agent.WithToolResultEventPerCallEnabled(perCall))
			require.NoError(t, err)
			// Wait for both the stored event and entry into the slow tool.
			for e := range events {
				if (perCall && e.IsToolResultResponse()) || (!perCall && e.IsToolCallResponse()) {
					break
				}
			}
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("slow tool did not start")
			}
			require.True(t, r.(ManagedRunner).Cancel("original"))
			for range events {
			}
			next, err := r.Run(ctx, "u", "s", model.NewUserMessage("status?"), agent.WithRequestID("followup"))
			require.NoError(t, err)
			for range next {
			}
			require.NoError(t, ctx.Err())
			requests := mdl.Requests()
			require.Len(t, requests, 2)
			messages := requests[1].messages
			require.GreaterOrEqual(t, len(messages), 5)
			tail := messages[len(messages)-5:]
			require.Equal(t, "run both", tail[0].Content)
			require.Equal(t, batch.ToolCalls, tail[1].ToolCalls)
			require.Equal(t, "status?", tail[4].Content)
			results := tail[2:4]
			require.Equal(t, "a", results[0].ToolID)
			require.Equal(t, "b", results[1].ToolID)
			require.Contains(t, results[1].Content, "outcome is unknown")
			sess, err := svc.GetSession(ctx, session.Key{AppName: "app", UserID: "u", SessionID: "s"})
			require.NoError(t, err)
			var saved []string
			for _, e := range sess.GetEvents() {
				if e.Response != nil && e.IsToolResultResponse() {
					saved = append(saved, e.GetToolResultIDs()...)
					require.Equal(t, results[0].Content, e.Choices[0].Message.Content)
				}
			}
			if perCall {
				require.Equal(t, []string{"a"}, saved)
				require.Contains(t, results[0].Content, "real value")
			} else {
				require.Empty(t, saved)
				require.Contains(t, results[0].Content, "outcome is unknown")
			}
		})
	}
}
