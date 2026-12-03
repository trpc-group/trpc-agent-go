//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package processor

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/failover"
	"trpc.group/trpc-go/trpc-agent-go/model/hedge"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

type chatCapableStubModel struct {
	name string
}

func (m *chatCapableStubModel) GenerateContent(context.Context, *model.Request) (<-chan *model.Response, error) {
	return nil, nil
}

func (m *chatCapableStubModel) Info() model.Info {
	return model.Info{Name: m.name}
}

func (m *chatCapableStubModel) SupportsInterruptedToolResults() bool {
	return true
}

type plainStubModel struct {
	name string
}

func (m *plainStubModel) GenerateContent(context.Context, *model.Request) (<-chan *model.Response, error) {
	return nil, nil
}

func (m *plainStubModel) Info() model.Info {
	return model.Info{Name: m.name}
}

func TestSupportsInterruptedToolResults_ChatCompletionsAndWrappers(t *testing.T) {
	chatModel := openai.New("gpt-test")
	plainModel := &plainStubModel{name: "anthropic-like"}

	require.True(t, modelrequest.SupportsInterruptedToolResults(chatModel))
	require.False(t, modelrequest.SupportsInterruptedToolResults(plainModel))
	require.False(t, modelrequest.SupportsInterruptedToolResults(nil))

	foAllChat, err := failover.New(failover.WithCandidates(chatModel, &chatCapableStubModel{name: "chat-2"}))
	require.NoError(t, err)
	require.True(t, modelrequest.SupportsInterruptedToolResults(foAllChat))

	foMixed, err := failover.New(failover.WithCandidates(chatModel, plainModel))
	require.NoError(t, err)
	require.False(t, modelrequest.SupportsInterruptedToolResults(foMixed))

	hdAllChat, err := hedge.New(hedge.WithCandidates(chatModel, &chatCapableStubModel{name: "chat-2"}))
	require.NoError(t, err)
	require.True(t, modelrequest.SupportsInterruptedToolResults(hdAllChat))

	hdMixed, err := hedge.New(hedge.WithCandidates(chatModel, plainModel))
	require.NoError(t, err)
	require.False(t, modelrequest.SupportsInterruptedToolResults(hdMixed))
}

func TestContentRequestProcessor_ChatInterruptedToolResults_OptInOnly(t *testing.T) {
	makeSession := func() *session.Session {
		sess := session.NewSession("app", "user", "sess-chat-optin")
		user1 := event.NewResponseEvent("inv-1", "user", &model.Response{
			Choices: []model.Choice{{Message: model.NewUserMessage("update order")}},
		})
		user1.RequestID = "req-1"
		user1.FilterKey = "agent"

		callEvt := event.NewResponseEvent("inv-1", "agent", &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{{
						ID:   "call-1",
						Type: "function",
						Function: model.FunctionDefinitionParam{
							Name:      "update_order",
							Arguments: []byte(`{"order_id":"ORD-1"}`),
						},
					}},
				},
			}},
		})
		callEvt.RequestID = "req-1"
		callEvt.FilterKey = "agent"
		callEvt.Branch = "agent"

		// Pure read-side detection: no runner.completion or Session.State metadata required.
		sess.Events = []event.Event{*user1, *callEvt}
		return sess
	}

	// Chat Completions model gets request-only role=tool without mutating Session.Events.
	chatSess := makeSession()
	invChat := agent.NewInvocation(
		agent.WithInvocationSession(chatSess),
		agent.WithInvocationModel(&chatCapableStubModel{name: "chat"}),
		agent.WithInvocationMessage(model.NewUserMessage("what happened?")),
	)
	invChat.AgentName = "agent"
	invChat.Branch = "agent"
	invChat.RunOptions.RequestID = "req-2"
	reqChat := &model.Request{}
	NewContentRequestProcessor().ProcessRequest(context.Background(), invChat, reqChat, nil)

	require.Len(t, reqChat.Messages, 4)
	require.Equal(t, model.RoleUser, reqChat.Messages[0].Role)
	require.Equal(t, model.RoleAssistant, reqChat.Messages[1].Role)
	require.Len(t, reqChat.Messages[1].ToolCalls, 1)
	require.Equal(t, model.RoleTool, reqChat.Messages[2].Role)
	require.Equal(t, "call-1", reqChat.Messages[2].ToolID)
	require.Equal(t, "update_order", reqChat.Messages[2].ToolName)
	require.Equal(t, interruptedToolMissingResult, reqChat.Messages[2].Content)
	require.Equal(t, model.RoleUser, reqChat.Messages[3].Role)

	// Session.Events and Session.State must remain completely untouched.
	require.Len(t, chatSess.Events, 2)
	for _, evt := range chatSess.Events {
		require.False(t, evt.IsToolResultResponse())
	}

	// Non-Chat-Completions model must NOT receive request-only projection.
	plainSess := makeSession()
	invPlain := agent.NewInvocation(
		agent.WithInvocationSession(plainSess),
		agent.WithInvocationModel(&plainStubModel{name: "non-chat"}),
		agent.WithInvocationMessage(model.NewUserMessage("what happened?")),
	)
	invPlain.AgentName = "agent"
	invPlain.Branch = "agent"
	invPlain.RunOptions.RequestID = "req-2"
	reqPlain := &model.Request{}
	NewContentRequestProcessor().ProcessRequest(context.Background(), invPlain, reqPlain, nil)

	require.Len(t, reqPlain.Messages, 3)
	for _, msg := range reqPlain.Messages {
		require.NotEqual(t, model.RoleTool, msg.Role)
	}
}

func TestContentRequestProcessor_ChatInterruptedToolResults_ExplicitResumeLeavesLatestPendingUntouched(t *testing.T) {
	sess := session.NewSession("app", "user", "sess-resume")
	user1 := event.NewResponseEvent("inv-1", "user", &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("run tool")}},
	})
	user1.FilterKey = "agent"

	callEvt := event.NewResponseEvent("inv-1", "agent", &model.Response{
		Done: true,
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   "call-pending",
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      "update_order",
						Arguments: []byte(`{}`),
					},
				}},
			},
		}},
	})
	callEvt.FilterKey = "agent"
	callEvt.Branch = "agent"
	sess.Events = []event.Event{*user1, *callEvt}

	// Empty message resume does not introduce a newer user turn, so the latest
	// pending round is NOT superseded and receives no synthetic placeholder.
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationModel(&chatCapableStubModel{name: "chat"}),
		agent.WithInvocationRunOptions(agent.RunOptions{Resume: true}),
	)
	inv.AgentName = "agent"
	inv.Branch = "agent"
	req := &model.Request{}
	NewContentRequestProcessor().ProcessRequest(context.Background(), inv, req, nil)

	require.Len(t, req.Messages, 2)
	for _, msg := range req.Messages {
		require.NotEqual(t, model.RoleTool, msg.Role)
	}
}

func TestContentRequestProcessor_ChatInterruptedToolResults_RealLateResultTakesPrecedence(t *testing.T) {
	sess := session.NewSession("app", "user", "sess-deadline-late")

	user1 := event.NewResponseEvent("inv-1", "user", &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("run slow tool")}},
	})
	user1.FilterKey = "agent"

	callEvt := event.NewResponseEvent("inv-1", "agent", &model.Response{
		Done: true,
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   "call-deadline-1",
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      "fetch_order",
						Arguments: []byte(`{"id":"ORD-9"}`),
					},
				}},
			},
		}},
	})
	callEvt.FilterKey = "agent"
	callEvt.Branch = "agent"

	user2 := event.NewResponseEvent("inv-2", "user", &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("second turn")}},
	})
	user2.FilterKey = "agent"

	// Real late deadline result persisted AFTER Turn 2 started.
	realPayload, _ := json.Marshal(map[string]any{"order_id": "ORD-9", "status": "shipped"})
	lateRealResult := event.NewResponseEvent("inv-1", "agent", &model.Response{
		Object: model.ObjectTypeToolResponse,
		Done:   true,
		Choices: []model.Choice{{
			Message: model.NewToolMessage("call-deadline-1", "fetch_order", string(realPayload)),
		}},
	})
	lateRealResult.FilterKey = "agent"
	lateRealResult.Branch = "agent"

	sess.Events = []event.Event{*user1, *callEvt, *user2, *lateRealResult}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationModel(&chatCapableStubModel{name: "chat"}),
		agent.WithInvocationMessage(model.NewUserMessage("third turn")),
	)
	inv.AgentName = "agent"
	inv.Branch = "agent"
	req := &model.Request{}
	NewContentRequestProcessor().ProcessRequest(context.Background(), inv, req, nil)

	var toolMsgs []model.Message
	for _, msg := range req.Messages {
		if msg.Role == model.RoleTool {
			toolMsgs = append(toolMsgs, msg)
		}
	}
	require.Len(t, toolMsgs, 1)
	require.Equal(t, "call-deadline-1", toolMsgs[0].ToolID)
	require.JSONEq(t, `{"order_id":"ORD-9","status":"shipped"}`, toolMsgs[0].Content)
}

func TestContentRequestProcessor_ChatInterruptedToolResults_PerCallPartialPreservesCompleted(t *testing.T) {
	sess := session.NewSession("app", "user", "sess-per-call")

	user1 := event.NewResponseEvent("inv-1", "user", &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("run A and B")}},
	})
	user1.FilterKey = "agent"

	callEvt := event.NewResponseEvent("inv-1", "agent", &model.Response{
		Done: true,
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{
					{
						ID:   "call-a",
						Type: "function",
						Function: model.FunctionDefinitionParam{
							Name:      "fast_tool",
							Arguments: []byte(`{}`),
						},
					},
					{
						ID:   "call-b",
						Type: "function",
						Function: model.FunctionDefinitionParam{
							Name:      "slow_tool",
							Arguments: []byte(`{}`),
						},
					},
				},
			},
		}},
	})
	callEvt.FilterKey = "agent"
	callEvt.Branch = "agent"

	respA := event.NewResponseEvent("inv-1", "agent", &model.Response{
		Object: model.ObjectTypeToolResponse,
		Done:   true,
		Choices: []model.Choice{{
			Message: model.NewToolMessage("call-a", "fast_tool", `{"ok":true}`),
		}},
	})
	respA.FilterKey = "agent"
	respA.Branch = "agent"
	toolresultround.Mark(respA, true)

	sess.Events = []event.Event{*user1, *callEvt, *respA}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationModel(&chatCapableStubModel{name: "chat"}),
		agent.WithInvocationMessage(model.NewUserMessage("continue")),
	)
	inv.AgentName = "agent"
	inv.Branch = "agent"
	req := &model.Request{}
	NewContentRequestProcessor().ProcessRequest(context.Background(), inv, req, nil)

	require.Len(t, req.Messages, 5)
	require.Equal(t, model.RoleAssistant, req.Messages[1].Role)
	require.Len(t, req.Messages[1].ToolCalls, 2)
	require.Equal(t, model.RoleTool, req.Messages[2].Role)
	require.Equal(t, "call-a", req.Messages[2].ToolID)
	require.JSONEq(t, `{"ok":true}`, req.Messages[2].Content)
	require.Equal(t, model.RoleTool, req.Messages[3].Role)
	require.Equal(t, "call-b", req.Messages[3].ToolID)
	require.Equal(t, interruptedToolMissingResult, req.Messages[3].Content)
	require.Equal(t, model.RoleUser, req.Messages[4].Role)
}
