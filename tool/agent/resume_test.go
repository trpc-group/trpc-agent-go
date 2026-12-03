//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package agent

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

// TestTool_RunnerResume_DoesNotReplayParentCallsInChild resumes a turn whose
// pending batch holds an AgentTool call and a write call. Both agents can call
// the write tool, so a child inheriting Resume would run the parent's write
// call a second time.
func TestTool_RunnerResume_DoesNotReplayParentCallsInChild(t *testing.T) {
	const (
		appName   = "resume-agent-tool"
		userID    = "user"
		sessionID = "session"
		writeName = "write_record"
	)
	type input struct {
		Value string `json:"value"`
	}
	tests := []struct {
		name string
		args string
		new  func(write tool.Tool) *Tool
	}{
		{
			name: "NewTool",
			args: `{"request":"do it"}`,
			new: func(write tool.Tool) *Tool {
				child := llmagent.New(
					"child",
					llmagent.WithModel(&fixedResponseModel{response: "done"}),
					llmagent.WithTools([]tool.Tool{write}),
				)
				return NewTool(child, WithStreamInner(true))
			},
		},
		{
			name: "NewDynamicTool",
			args: `{"request":"do it","tools":["write_record"]}`,
			new: func(tool.Tool) *Tool {
				return NewDynamicTool(WithStreamInner(true))
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var writes int32
			write := function.NewFunctionTool(
				func(context.Context, input) (string, error) {
					atomic.AddInt32(&writes, 1)
					return "ok", nil
				},
				function.WithName(writeName),
				function.WithDescription("writes a record"),
			)
			agentTool := tc.new(write)
			agentToolName := agentTool.Declaration().Name
			parent := llmagent.New(
				"parent",
				llmagent.WithModel(&fixedResponseModel{response: "done"}),
				llmagent.WithTools([]tool.Tool{agentTool, write}),
			)

			ctx := context.Background()
			svc := inmemory.NewSessionService()
			t.Cleanup(func() { require.NoError(t, svc.Close()) })
			sess, err := svc.CreateSession(
				ctx,
				session.Key{AppName: appName, UserID: userID, SessionID: sessionID},
				nil,
			)
			require.NoError(t, err)
			pending := func(id string, author string, msg model.Message) {
				evt := event.NewResponseEvent(id, author, &model.Response{
					Done:    true,
					Choices: []model.Choice{{Message: msg}},
				})
				evt.FilterKey = appName
				require.NoError(t, svc.AppendEvent(ctx, sess, evt))
			}
			pending("previous", "user", model.NewUserMessage("start"))
			pending("previous", "parent", model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{
					{
						Type: "function",
						ID:   "call-agent",
						Function: model.FunctionDefinitionParam{
							Name: agentToolName, Arguments: []byte(tc.args),
						},
					},
					{
						Type: "function",
						ID:   "call-write",
						Function: model.FunctionDefinitionParam{
							Name: writeName, Arguments: []byte(`{"value":"x"}`),
						},
					},
				},
			})

			r := runner.NewRunner(appName, parent, runner.WithSessionService(svc))
			t.Cleanup(func() { require.NoError(t, r.Close()) })
			events, err := r.Run(
				ctx, userID, sessionID, model.Message{},
				agent.WithResume(true), agent.WithStream(true),
			)
			require.NoError(t, err)
			childRan := false
			for evt := range events {
				require.Nil(t, evt.Error)
				if evt.Response == nil {
					continue
				}
				for _, choice := range evt.Response.Choices {
					if choice.Message.ToolID == "call-agent" {
						childRan = true
						require.NotContains(t, choice.Message.Content, "Error")
					}
				}
			}
			require.True(t, childRan, "the AgentTool call must be resumed")
			require.EqualValues(t, 1, atomic.LoadInt32(&writes))
		})
	}
}
