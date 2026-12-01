//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package llmflow

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/errorcontent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestStrictToolResume_LegacyRequiresEvidence(t *testing.T) {
	s := session.NewSession("a", "u", "s")
	source := event.NewResponseEvent("old", "agent", &model.Response{Choices: []model.Choice{{Message: model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "call", Function: model.FunctionDefinitionParam{Name: "write"}}}}}}})
	s.Events = []event.Event{*source}
	inv := agent.NewInvocation(agent.WithInvocationSession(s), agent.WithInvocationRunOptions(agent.RunOptions{Resume: true, StrictToolResume: true}))
	_, err := preparePendingToolCalls(context.Background(), inv)
	require.ErrorContains(t, err, "without execution evidence")
	inv.RunOptions.StrictToolResume = false
	pending, err := preparePendingToolCalls(context.Background(), inv)
	require.NoError(t, err)
	require.Same(t, source.Response, pending)
	// A newly persisted prompt is a turn boundary, not permission to replay.
	s.Events = append(s.Events, *event.NewResponseEvent("new", "user", &model.Response{Choices: []model.Choice{{Message: model.NewUserMessage("continue")}}}))
	pending, err = preparePendingToolCalls(context.Background(), inv)
	require.NoError(t, err)
	require.Nil(t, pending)
}

func TestPreparePendingToolCalls_ProviderActionAcrossRetryRequestIDs(t *testing.T) {
	record := model.NewAssistantMessage("")
	record.ProviderData = &model.ProviderData{
		Protocol: "test.native",
		Model:    "native-model",
		Payload:  json.RawMessage(`[{"type":"action","id":"a1"},{"type":"action","id":"a2"}]`),
	}
	pendingEvt := event.NewResponseEvent("inv-1", "agent", &model.Response{
		Choices: []model.Choice{{Message: record}},
	})
	pendingEvt.RequestID = "req-1"
	firstResult := event.NewResponseEvent("inv-1", "agent", &model.Response{
		Done:    true,
		Choices: []model.Choice{{Message: savedActionResult("a1")}},
	})
	firstResult.RequestID = "req-1"
	retryFailure := event.NewErrorEvent("inv-2", "agent", model.ErrorTypeFlowError, "action interrupted")
	retryFailure.RequestID = "req-2"
	retryFailure.Choices = []model.Choice{{Message: model.NewAssistantMessage(errorcontent.FallbackMessage)}}
	errorcontent.MarkSynthetic(retryFailure)

	sess := session.NewSession("a", "u", "s")
	sess.Events = []event.Event{*pendingEvt, *firstResult, *retryFailure}

	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&mockAgentWithTools{name: "agent"}),
		agent.WithInvocationSession(sess),
		agent.WithInvocationRunOptions(agent.RunOptions{Resume: true}),
	)
	pending, err := preparePendingToolCalls(context.Background(), inv)
	require.NoError(t, err)
	require.Same(t, pendingEvt.Response, pending)

	inv.RunOptions.StrictToolResume = true
	pending, err = preparePendingToolCalls(context.Background(), inv)
	require.ErrorContains(t, err, "without execution evidence")
	require.Nil(t, pending)
}

func TestPreparePendingToolCalls_StrictToolResumeIgnoresNonPendingProviderAction(t *testing.T) {
	record := model.NewAssistantMessage("")
	record.ProviderData = savedActionResult("a1").ProviderData
	pendingEvt := event.NewResponseEvent("inv-1", "agent", &model.Response{
		Choices: []model.Choice{{Message: record}},
	})
	pendingEvt.RequestID = "req-1"
	ordinaryResult := event.NewResponseEvent("inv-1", "agent", &model.Response{
		Done:    true,
		Choices: []model.Choice{{Message: model.Message{Role: model.RoleTool, ToolID: "a1"}}},
	})
	ordinaryResult.RequestID = "req-1"

	sess := session.NewSession("a", "u", "s")
	sess.Events = []event.Event{*pendingEvt, *ordinaryResult}

	inv := agent.NewInvocation(
		agent.WithInvocationAgent(&mockAgentWithTools{name: "agent"}),
		agent.WithInvocationSession(sess),
		agent.WithInvocationRunOptions(agent.RunOptions{Resume: true, StrictToolResume: true}),
	)
	pending, err := preparePendingToolCalls(context.Background(), inv)
	require.NoError(t, err)
	require.Nil(t, pending)
}
