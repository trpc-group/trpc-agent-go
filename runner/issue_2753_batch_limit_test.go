//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package runner

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func TestRunner_MaxToolCallsPerResponseBoundsDispatchAndPersistence(t *testing.T) {
	for _, test := range []struct {
		calls          int
		wantExecutions int32
	}{
		{calls: 1, wantExecutions: 1},
		{calls: 2, wantExecutions: 2},
		{calls: 3, wantExecutions: 0},
	} {
		t.Run(fmt.Sprintf("calls=%d", test.calls), func(t *testing.T) {
			modelCalls := make([]model.ToolCall, test.calls)
			for i := range modelCalls {
				modelCalls[i] = model.ToolCall{
					ID:   fmt.Sprintf("call-%d", i),
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      "lookup",
						Arguments: []byte(`{}`),
					},
				}
			}
			responses := []*model.Response{{
				Done: true,
				Choices: []model.Choice{{Message: model.Message{
					Role:      model.RoleAssistant,
					ToolCalls: modelCalls,
				}}},
			}}
			if test.calls <= 2 {
				responses = append(responses, &model.Response{
					Done:    true,
					Choices: []model.Choice{{Message: model.NewAssistantMessage("done")}},
				})
			}
			modelStub := &sequentialModel{
				name:      "batch-limit",
				responses: responses,
			}
			var executions atomic.Int32
			lookup := function.NewFunctionTool(
				func(context.Context, struct{}) (string, error) {
					executions.Add(1)
					return "ok", nil
				},
				function.WithName("lookup"),
			)
			sessionService := sessioninmemory.NewSessionService()
			t.Cleanup(func() {
				require.NoError(t, sessionService.Close())
			})
			r := NewRunner(
				"batch-limit",
				llmagent.New(
					"assistant",
					llmagent.WithModel(modelStub),
					llmagent.WithTools([]tool.Tool{lookup}),
					llmagent.WithMaxToolCallsPerResponse(2),
				),
				WithSessionService(sessionService),
			)
			t.Cleanup(func() {
				require.NoError(t, r.Close())
			})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			events, err := r.Run(
				ctx,
				"user",
				"session",
				model.NewUserMessage("lookup"),
			)
			require.NoError(t, err)
			for range events {
			}
			require.Equal(t, test.wantExecutions, executions.Load())

			sess, err := sessionService.GetSession(ctx, session.Key{
				AppName:   "batch-limit",
				UserID:    "user",
				SessionID: "session",
			})
			require.NoError(t, err)
			require.NotNil(t, sess)
			if test.calls > 2 {
				for _, evt := range sess.GetEvents() {
					if evt.Response == nil {
						continue
					}
					for _, choice := range evt.Response.Choices {
						require.Empty(t, choice.Message.ToolCalls)
						require.Empty(t, choice.Delta.ToolCalls)
					}
				}
			}
		})
	}
}
