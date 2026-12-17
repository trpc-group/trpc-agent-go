//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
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
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestContentRequestProcessorCapturesProjectedSummaryView(t *testing.T) {
	now := time.Now()
	sess := &session.Session{
		ID: "session",
		Events: []event.Event{
			{
				ID:        "event-1",
				Author:    "user",
				Timestamp: now,
				Response: &model.Response{Choices: []model.Choice{{
					Message: model.NewUserMessage("goal"),
				}}},
			},
			{
				ID:        "event-2",
				Author:    "assistant",
				Timestamp: now.Add(time.Second),
				Response: &model.Response{Choices: []model.Choice{{
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{{
							ID: "call-1",
							Function: model.FunctionDefinitionParam{
								Name: "lookup",
							},
						}},
					},
				}}},
			},
			{
				ID:        "event-3",
				Author:    "tool",
				Timestamp: now.Add(2 * time.Second),
				Response: &model.Response{Choices: []model.Choice{{
					Message: model.NewToolMessage(
						"call-1",
						"lookup",
						"large raw result",
					),
				}}},
			},
		},
	}
	processor := NewContentRequestProcessor(
		WithEventMessageProjector(func(
			_ *agent.Invocation,
			_ event.Event,
			message model.Message,
		) model.Message {
			if message.ToolID != "" {
				message.Content = "projected tool result"
			}
			return message
		}),
	)
	invocation := agent.NewInvocation(
		agent.WithInvocationSession(sess),
	)
	request := &model.Request{}

	processor.ProcessRequest(
		context.Background(),
		invocation,
		request,
		nil,
	)

	view, ok := summaryview.Snapshot(invocation)
	require.True(t, ok)
	require.Equal(t, sess.ID, view.SessionID)
	require.Len(t, view.Items, 3)
	require.Equal(t, "event-1", view.Items[0].Boundary.EventID)
	require.Equal(t, "event-2", view.Items[1].Boundary.EventID)
	require.Equal(t, "event-3", view.Items[2].Boundary.EventID)
	require.Equal(t, "projected tool result", view.Items[2].Message.Content)
	require.Equal(
		t,
		"projected tool result",
		view.Items[2].EffectiveEvent.Response.Choices[0].Message.Content,
	)
	require.Equal(t, request.Messages, []model.Message{
		view.Items[0].Message,
		view.Items[1].Message,
		view.Items[2].Message,
	})
}

func TestContentRequestProcessorSummaryViewFollowsMaxHistoryRuns(t *testing.T) {
	now := time.Now()
	sess := &session.Session{ID: "session"}
	for i, content := range []string{"old", "middle", "recent"} {
		sess.Events = append(sess.Events, event.Event{
			ID:        "event-" + content,
			Author:    "user",
			Timestamp: now.Add(time.Duration(i) * time.Second),
			Response: &model.Response{Choices: []model.Choice{{
				Message: model.NewUserMessage(content),
			}}},
		})
	}
	processor := NewContentRequestProcessor(
		WithAddContextPrefix(false),
		WithMaxHistoryRuns(2),
	)
	invocation := agent.NewInvocation(agent.WithInvocationSession(sess))
	request := &model.Request{}

	processor.ProcessRequest(context.Background(), invocation, request, nil)

	view, ok := summaryview.Snapshot(invocation)
	require.True(t, ok)
	require.Len(t, view.Items, 2)
	require.Equal(t, "event-middle", view.Items[0].Boundary.EventID)
	require.Equal(t, "event-recent", view.Items[1].Boundary.EventID)
	require.Equal(t, "middle", view.Items[0].Message.Content)
	require.Equal(t, "recent", view.Items[1].Message.Content)
}

func TestContentRequestProcessorSummaryViewSkipsOrphanedToolResult(t *testing.T) {
	now := time.Now()
	sess := &session.Session{ID: "session", Events: []event.Event{
		{
			ID:        "event-call",
			Author:    "assistant",
			Timestamp: now,
			Response: &model.Response{Choices: []model.Choice{{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{{
						ID: "call-1",
						Function: model.FunctionDefinitionParam{
							Name: "lookup",
						},
					}},
				},
			}}},
		},
		{
			ID:        "event-result",
			Author:    "tool",
			Timestamp: now.Add(time.Second),
			Response: &model.Response{Choices: []model.Choice{{
				Message: model.NewToolMessage("call-1", "lookup", "orphaned"),
			}}},
		},
		{
			ID:        "event-user",
			Author:    "user",
			Timestamp: now.Add(2 * time.Second),
			Response: &model.Response{Choices: []model.Choice{{
				Message: model.NewUserMessage("retained"),
			}}},
		},
	}}
	processor := NewContentRequestProcessor(
		WithAddContextPrefix(false),
		WithMaxHistoryRuns(2),
	)
	invocation := agent.NewInvocation(agent.WithInvocationSession(sess))
	request := &model.Request{}

	processor.ProcessRequest(context.Background(), invocation, request, nil)

	require.Len(t, request.Messages, 1)
	require.Equal(t, "retained", request.Messages[0].Content)
	view, ok := summaryview.Snapshot(invocation)
	require.True(t, ok)
	require.Len(t, view.Items, 1)
	require.Equal(t, "event-user", view.Items[0].Boundary.EventID)
	require.Equal(t, request.Messages[0], view.Items[0].Message)
}

func TestContentRequestProcessorSummaryViewSupportsIsolatedHistory(t *testing.T) {
	now := time.Now()
	sess := &session.Session{ID: "session"}
	invocation := agent.NewInvocation(agent.WithInvocationSession(sess))
	invocation.RunOptions.RuntimeState = map[string]any{
		"include_contents": "none",
	}
	sess.Events = []event.Event{
		{
			ID:           "event-user",
			InvocationID: invocation.InvocationID,
			Author:       "user",
			Timestamp:    now,
			Response: &model.Response{Choices: []model.Choice{{
				Message: model.NewUserMessage("isolated goal"),
			}}},
		},
		{
			ID:           "event-answer",
			InvocationID: invocation.InvocationID,
			Author:       "assistant",
			Timestamp:    now.Add(time.Second),
			Response: &model.Response{Choices: []model.Choice{{
				Message: model.NewAssistantMessage("isolated answer"),
			}}},
		},
	}
	request := &model.Request{}

	NewContentRequestProcessor().ProcessRequest(
		context.Background(),
		invocation,
		request,
		nil,
	)

	view, ok := summaryview.Snapshot(invocation)
	require.True(t, ok)
	require.Len(t, view.Items, 2)
	require.Equal(t, "event-user", view.Items[0].Boundary.EventID)
	require.Equal(t, "event-answer", view.Items[1].Boundary.EventID)
	require.Equal(t, request.Messages[0], view.Items[0].Message)
	require.Equal(t, request.Messages[1], view.Items[1].Message)
}

func TestContentRequestProcessorSummaryViewOmitsPreCutoffResumeTailWhenPostCutoffRetained(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	userMsg := model.NewUserMessage("verify truncation")
	toolCall1 := model.Message{
		Role: model.RoleAssistant,
		ToolCalls: []model.ToolCall{{
			Type: "function",
			ID:   "call_1",
			Function: model.FunctionDefinitionParam{
				Name:      "search",
				Arguments: []byte(`{"q":"old"}`),
			},
		}},
	}
	toolResult1 := model.NewToolMessage("call_1", "search", "covered large payload")
	toolCall2 := model.Message{
		Role: model.RoleAssistant,
		ToolCalls: []model.ToolCall{{
			Type: "function",
			ID:   "call_2",
			Function: model.FunctionDefinitionParam{
				Name:      "search",
				Arguments: []byte(`{"q":"recent"}`),
			},
		}},
	}
	toolResult2 := model.NewToolMessage("call_2", "search", "recent payload")

	sess := &session.Session{
		ID: "session-resume-tail-view",
		Summaries: map[string]*session.Summary{
			"agent": {
				Summary:   "covered round 1 summary",
				UpdatedAt: baseTime.Add(2 * time.Second),
				Boundary: session.NewSummaryBoundaryWithEventID(
					"agent",
					baseTime.Add(2*time.Second),
					"evt-res-1",
				),
			},
		},
		Events: []event.Event{
			{
				ID:           "evt-user",
				Author:       "user",
				RequestID:    "req1",
				InvocationID: "inv1",
				FilterKey:    "agent",
				Timestamp:    baseTime,
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Choices: []model.Choice{{Message: userMsg}},
				},
			},
			{
				ID:           "evt-call-1",
				Author:       "agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				FilterKey:    "agent",
				Timestamp:    baseTime.Add(time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Choices: []model.Choice{{Message: toolCall1}},
				},
			},
			{
				ID:           "evt-res-1",
				Author:       "agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				FilterKey:    "agent",
				Timestamp:    baseTime.Add(2 * time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Object:  model.ObjectTypeToolResponse,
					Choices: []model.Choice{{Message: toolResult1}},
				},
			},
			{
				ID:           "evt-call-2",
				Author:       "agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				FilterKey:    "agent",
				Timestamp:    baseTime.Add(3 * time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Choices: []model.Choice{{Message: toolCall2}},
				},
			},
			{
				ID:           "evt-res-2",
				Author:       "agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				FilterKey:    "agent",
				Timestamp:    baseTime.Add(4 * time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Object:  model.ObjectTypeToolResponse,
					Choices: []model.Choice{{Message: toolResult2}},
				},
			},
		},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv1"),
		agent.WithInvocationEventFilterKey("agent"),
		agent.WithInvocationMessage(userMsg),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req1"}),
	)
	inv.AgentName = "agent"

	req := &model.Request{
		Messages: []model.Message{model.NewSystemMessage("sys")},
	}
	NewContentRequestProcessor(
		WithAddSessionSummary(true),
		WithSessionSummaryInjectionMode(SessionSummaryInjectionUser),
	).ProcessRequest(context.Background(), inv, req, nil)

	view, ok := summaryview.Snapshot(inv)
	require.True(t, ok)
	// Only the covered user anchor has a zero boundary; the covered round
	// (evt-call-1/evt-res-1) is not re-injected ahead of the retained
	// post-cutoff round (evt-call-2/evt-res-2).
	require.Len(t, view.Items, 3)
	require.True(t, view.Items[0].Boundary.IsZero())
	require.Equal(t, model.RoleUser, view.Items[0].Message.Role)
	require.Contains(t, view.Items[0].Message.Content, userMsg.Content)
	require.Equal(t, "evt-call-2", view.Items[1].Boundary.EventID)
	require.Equal(t, "evt-res-2", view.Items[2].Boundary.EventID)
}
