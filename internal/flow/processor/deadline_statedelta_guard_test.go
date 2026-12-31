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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func TestPersistFunctionResponseAfterDeadline_StripsStaleStateDeltaWhenSupersededByNewerTurn(t *testing.T) {
	svc := sessioninmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, svc.Close())
	})

	key := session.Key{
		AppName:   "test-app",
		UserID:    "test-user",
		SessionID: "sess-superseded",
	}
	sessTurn1, err := svc.CreateSession(context.Background(), key, nil)
	require.NoError(t, err)

	// Turn 1 persists its user message and assistant tool_call.
	t1User := event.NewResponseEvent("inv-1", "user", &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("pay ORD-1")}},
	})
	t1Call := event.NewResponseEvent("inv-1", "agent", &model.Response{
		Done: true,
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   "call-1",
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      "update_order",
						Arguments: []byte(`{"action":"paid"}`),
					},
				}},
			},
		}},
	})
	require.NoError(t, svc.AppendEvent(context.Background(), sessTurn1, t1User))
	require.NoError(t, svc.AppendEvent(context.Background(), sessTurn1, t1Call))

	// Turn 2 loads a fresh session clone, starts, and commits order_status="refunded".
	sessTurn2, err := svc.GetSession(context.Background(), key)
	require.NoError(t, err)
	t2User := event.NewResponseEvent("inv-2", "user", &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("refund ORD-1")}},
	})
	t2Result := event.NewResponseEvent("inv-2", "agent", &model.Response{
		Object: model.ObjectTypeToolResponse,
		Done:   true,
		Choices: []model.Choice{{
			Message: model.NewToolMessage("call-2", "update_order", `"refunded"`),
		}},
	})
	t2Result.StateDelta = map[string][]byte{"order_status": []byte(`"refunded"`)}
	require.NoError(t, svc.AppendEvent(context.Background(), sessTurn2, t2User))
	require.NoError(t, svc.AppendEvent(context.Background(), sessTurn2, t2Result))

	// Turn 1's slow tool finishes AFTER deadline with stale StateDelta {"order_status": "paid"}.
	// Note that sessTurn1 is Turn 1's stale in-memory clone; GetSession must detect Turn 2.
	inv1 := agent.NewInvocation(
		agent.WithInvocationID("inv-1"),
		agent.WithInvocationSession(sessTurn1),
		agent.WithInvocationSessionService(svc),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "agent"}),
		agent.WithInvocationModel(&mockModel{}),
	)
	lateEvt := event.NewResponseEvent("inv-1", "agent", &model.Response{
		Object: model.ObjectTypeToolResponse,
		Done:   true,
		Choices: []model.Choice{{
			Message: model.NewToolMessage("call-1", "update_order", `"paid"`),
		}},
	})
	lateEvt.StateDelta = map[string][]byte{"order_status": []byte(`"paid"`)}

	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	require.NoError(t, persistFunctionResponseAfterDeadline(expiredCtx, inv1, lateEvt))

	// Real tool response evidence is still persisted, but Turn 2's order_status is NOT overwritten!
	latest, err := svc.GetSession(context.Background(), key)
	require.NoError(t, err)
	stateVal, ok := latest.GetState("order_status")
	require.True(t, ok)
	require.Equal(t, `"refunded"`, string(stateVal))

	var foundLateResp bool
	latest.EventMu.RLock()
	for _, e := range latest.Events {
		if e.IsToolResultResponse() && e.InvocationID == "inv-1" {
			foundLateResp = true
			require.Empty(t, e.StateDelta)
			require.Equal(t, `"paid"`, e.Choices[0].Message.Content)
		}
	}
	latest.EventMu.RUnlock()
	require.True(t, foundLateResp)
}

func TestPersistFunctionResponseAfterDeadline_PreservesStateDeltaWhenNotSuperseded(t *testing.T) {
	svc := sessioninmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, svc.Close())
	})

	key := session.Key{
		AppName:   "test-app",
		UserID:    "test-user",
		SessionID: "sess-same-turn",
	}
	sess, err := svc.CreateSession(context.Background(), key, nil)
	require.NoError(t, err)

	// Earlier Turn 0 exists BEFORE Turn 1 — must NOT be mistaken for superseding Turn 1!
	t0User := event.NewResponseEvent("inv-0", "user", &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("hi")}},
	})
	t0Reply := event.NewResponseEvent("inv-0", "agent", &model.Response{
		Done:    true,
		Choices: []model.Choice{{Message: model.NewAssistantMessage("hello")}},
	})
	t1User := event.NewResponseEvent("inv-1", "user", &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("pay ORD-2")}},
	})
	require.NoError(t, svc.AppendEvent(context.Background(), sess, t0User))
	require.NoError(t, svc.AppendEvent(context.Background(), sess, t0Reply))
	require.NoError(t, svc.AppendEvent(context.Background(), sess, t1User))

	inv1 := agent.NewInvocation(
		agent.WithInvocationID("inv-1"),
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(svc),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "agent"}),
		agent.WithInvocationModel(&mockModel{}),
	)
	lateEvt := event.NewResponseEvent("inv-1", "agent", &model.Response{
		Object: model.ObjectTypeToolResponse,
		Done:   true,
		Choices: []model.Choice{{
			Message: model.NewToolMessage("call-1", "update_order", `"paid"`),
		}},
	})
	lateEvt.StateDelta = map[string][]byte{"order_status": []byte(`"paid"`)}

	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	require.NoError(t, persistFunctionResponseAfterDeadline(expiredCtx, inv1, lateEvt))

	latest, err := svc.GetSession(context.Background(), key)
	require.NoError(t, err)
	stateVal, ok := latest.GetState("order_status")
	require.True(t, ok)
	require.Equal(t, `"paid"`, string(stateVal))
}

func TestPersistFunctionResponseAfterDeadline_SubagentSameTurnPreservesAndNewerTurnStrips(t *testing.T) {
	svc := sessioninmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, svc.Close())
	})

	key := session.Key{
		AppName:   "test-app",
		UserID:    "test-user",
		SessionID: "sess-subagent",
	}
	sess, err := svc.CreateSession(context.Background(), key, nil)
	require.NoError(t, err)

	// Root Turn 1 and its child subagent share the session.
	rootUser := event.NewResponseEvent("root-1", "user", &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("delegate")}},
	})
	subCall := event.NewResponseEvent("sub-1", "sub-agent", &model.Response{
		Done: true,
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   "sub-call-1",
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      "work",
						Arguments: []byte(`{}`),
					},
				}},
			},
		}},
	})
	subCall.ParentInvocationID = "root-1"
	require.NoError(t, svc.AppendEvent(context.Background(), sess, rootUser))
	require.NoError(t, svc.AppendEvent(context.Background(), sess, subCall))

	rootInv := agent.NewInvocation(
		agent.WithInvocationID("root-1"),
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(svc),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "root"}),
		agent.WithInvocationModel(&mockModel{}),
	)
	subInv := rootInv.Clone(
		agent.WithInvocationID("sub-1"),
		agent.WithInvocationAgent(&mockAgentWithTools{name: "sub-agent"}),
	)

	// Sibling subagent event in the same root-1 turn must NOT be treated as superseding sub-1.
	siblingEvt := event.NewResponseEvent("sub-2", "sibling-agent", &model.Response{
		Done:    true,
		Choices: []model.Choice{{Message: model.NewAssistantMessage("sibling done")}},
	})
	siblingEvt.ParentInvocationID = "root-1"
	require.NoError(t, svc.AppendEvent(context.Background(), sess, siblingEvt))

	lateSubEvt := event.NewResponseEvent("sub-1", "sub-agent", &model.Response{
		Object: model.ObjectTypeToolResponse,
		Done:   true,
		Choices: []model.Choice{{
			Message: model.NewToolMessage("sub-call-1", "work", `"ok"`),
		}},
	})
	lateSubEvt.ParentInvocationID = "root-1"
	lateSubEvt.StateDelta = map[string][]byte{"step": []byte(`"from-sub-1"`)}

	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	require.NoError(t, persistFunctionResponseAfterDeadline(expiredCtx, subInv, lateSubEvt))
	latest, err := svc.GetSession(context.Background(), key)
	require.NoError(t, err)
	val, ok := latest.GetState("step")
	require.True(t, ok)
	require.Equal(t, `"from-sub-1"`, string(val))

	// Now root-2 starts and updates state; a subsequent late event from sub-1 must have StateDelta stripped.
	root2User := event.NewResponseEvent("root-2", "user", &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("next turn")}},
	})
	root2User.StateDelta = map[string][]byte{"step": []byte(`"from-root-2"`)}
	require.NoError(t, svc.AppendEvent(context.Background(), latest, root2User))

	lateSubEvt2 := event.NewResponseEvent("sub-1", "sub-agent", &model.Response{
		Object: model.ObjectTypeToolResponse,
		Done:   true,
		Choices: []model.Choice{{
			Message: model.NewToolMessage("sub-call-2", "work", `"late"`),
		}},
	})
	lateSubEvt2.ParentInvocationID = "root-1"
	lateSubEvt2.StateDelta = map[string][]byte{"step": []byte(`"stale-from-sub-1"`)}

	require.NoError(t, persistFunctionResponseAfterDeadline(expiredCtx, subInv, lateSubEvt2))
	latest, err = svc.GetSession(context.Background(), key)
	require.NoError(t, err)
	val, ok = latest.GetState("step")
	require.True(t, ok)
	require.Equal(t, `"from-root-2"`, string(val))
}
