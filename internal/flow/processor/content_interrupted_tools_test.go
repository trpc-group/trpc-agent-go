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
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

type plainStubModel struct {
	name string
}

func (m *plainStubModel) GenerateContent(context.Context, *model.Request) (<-chan *model.Response, error) {
	return nil, nil
}

func (m *plainStubModel) Info() model.Info {
	return model.Info{Name: m.name}
}

func makeOrdinaryUserEvent(invID, reqID, text string, ts time.Time) event.Event {
	evt := event.NewResponseEvent(invID, "user", &model.Response{
		Done:    true,
		Choices: []model.Choice{{Message: model.NewUserMessage(text)}},
	})
	evt.RequestID = reqID
	evt.FilterKey = "agent"
	evt.Timestamp = ts
	return *evt
}

func makeOrdinaryToolCallEvent(invID, reqID string, ts time.Time, calls ...model.ToolCall) event.Event {
	evt := event.NewResponseEvent(invID, "agent", &model.Response{
		Done: true,
		Choices: []model.Choice{{
			Message: model.Message{
				Role:      model.RoleAssistant,
				ToolCalls: calls,
			},
		}},
	})
	evt.RequestID = reqID
	evt.FilterKey = "agent"
	evt.Branch = "agent"
	evt.Timestamp = ts
	return *evt
}

func makeOrdinaryToolResultEvent(invID, reqID, callID, toolName, content string, ts time.Time) event.Event {
	evt := event.NewResponseEvent(invID, "agent", &model.Response{
		Object: model.ObjectTypeToolResponse,
		Done:   true,
		Choices: []model.Choice{{
			Message: model.NewToolMessage(callID, toolName, content),
		}},
	})
	evt.RequestID = reqID
	evt.FilterKey = "agent"
	evt.Branch = "agent"
	evt.Timestamp = ts
	return *evt
}

func makeToolCall(id, name, args string) model.ToolCall {
	return model.ToolCall{
		ID:   id,
		Type: "function",
		Function: model.FunctionDefinitionParam{
			Name:      name,
			Arguments: []byte(args),
		},
	}
}

func TestContentRequestProcessor_OrdinaryInterruptedToolResults_ProtocolAgnostic(t *testing.T) {
	base := time.Now().Add(-time.Minute)
	makeSession := func() *session.Session {
		sess := session.NewSession("app", "user", "sess-ordinary")
		user1 := makeOrdinaryUserEvent("inv-1", "req-1", "update order", base)
		callEvt := makeOrdinaryToolCallEvent(
			"inv-1", "req-1", base.Add(time.Second),
			makeToolCall("call-1", "update_order", `{"order_id":"ORD-1"}`),
		)
		sess.Events = []event.Event{user1, callEvt}
		return sess
	}

	// Works for any ordinary model adapter (including plain custom wrappers and nil model)
	// with zero model opt-in and zero mutation to Session.Events or Session.State.
	for _, tc := range []struct {
		name string
		mdl  model.Model
	}{
		{name: "plain_custom_model", mdl: &plainStubModel{name: "anthropic-or-custom"}},
		{name: "nil_model", mdl: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := makeSession()
			inv := agent.NewInvocation(
				agent.WithInvocationSession(sess),
				agent.WithInvocationModel(tc.mdl),
				agent.WithInvocationMessage(model.NewUserMessage("what happened?")),
			)
			inv.AgentName = "agent"
			inv.Branch = "agent"
			inv.RunOptions.RequestID = "req-2"
			req := &model.Request{}
			NewContentRequestProcessor().ProcessRequest(context.Background(), inv, req, nil)

			require.Len(t, req.Messages, 4)
			require.Equal(t, model.RoleUser, req.Messages[0].Role)
			require.Equal(t, model.RoleAssistant, req.Messages[1].Role)
			require.Len(t, req.Messages[1].ToolCalls, 1)
			require.Equal(t, model.RoleTool, req.Messages[2].Role)
			require.Equal(t, "call-1", req.Messages[2].ToolID)
			require.Equal(t, "update_order", req.Messages[2].ToolName)
			require.Equal(t, interruptedToolMissingResult, req.Messages[2].Content)
			require.Equal(t, model.RoleUser, req.Messages[3].Role)

			require.Len(t, sess.Events, 2)
			for _, evt := range sess.Events {
				require.False(t, evt.IsToolResultResponse())
			}
			require.Empty(t, sess.SnapshotState())
		})
	}
}

func TestContentRequestProcessor_OrdinaryInterruptedToolResults_ExplicitResumeLeavesLatestPendingUntouched(t *testing.T) {
	base := time.Now().Add(-time.Minute)
	sess := session.NewSession("app", "user", "sess-resume")
	user1 := makeOrdinaryUserEvent("inv-1", "req-1", "run tool", base)
	callEvt := makeOrdinaryToolCallEvent(
		"inv-1", "req-1", base.Add(time.Second),
		makeToolCall("call-pending", "update_order", `{}`),
	)
	sess.Events = []event.Event{user1, callEvt}

	// Empty message resume does not introduce a newer user turn, so the latest
	// pending round is NOT superseded and receives no synthetic placeholder.
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationModel(&plainStubModel{name: "chat"}),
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

func TestContentRequestProcessor_OrdinaryInterruptedToolResults_RealLateResultTakesPrecedence(t *testing.T) {
	base := time.Now().Add(-time.Minute)
	sess := session.NewSession("app", "user", "sess-deadline-late")

	user1 := makeOrdinaryUserEvent("inv-1", "req-1", "run slow tool", base)
	callEvt := makeOrdinaryToolCallEvent(
		"inv-1", "req-1", base.Add(time.Second),
		makeToolCall("call-deadline-1", "fetch_order", `{"id":"ORD-9"}`),
	)
	user2 := makeOrdinaryUserEvent("inv-2", "req-2", "second turn", base.Add(2*time.Second))

	realPayload, _ := json.Marshal(map[string]any{"order_id": "ORD-9", "status": "shipped"})
	lateRealResult := makeOrdinaryToolResultEvent(
		"inv-1", "req-1", "call-deadline-1", "fetch_order", string(realPayload), base.Add(3*time.Second),
	)
	sess.Events = []event.Event{user1, callEvt, user2, lateRealResult}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationModel(&plainStubModel{name: "chat"}),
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

func TestContentRequestProcessor_OrdinaryInterruptedToolResults_PerCallPartialPreservesOrderAndCompleted(t *testing.T) {
	base := time.Now().Add(-time.Minute)
	for _, tc := range []struct {
		name           string
		completedID    string
		completedName  string
		missingID      string
		wantFirstID    string
		wantFirstReal  bool
		wantSecondID   string
		wantSecondReal bool
	}{
		{
			name:           "first_completed_second_interrupted",
			completedID:    "call-a",
			completedName:  "fast_tool",
			missingID:      "call-b",
			wantFirstID:    "call-a",
			wantFirstReal:  true,
			wantSecondID:   "call-b",
			wantSecondReal: false,
		},
		{
			name:           "first_interrupted_second_completed_aligned_to_call_order",
			completedID:    "call-b",
			completedName:  "slow_tool",
			missingID:      "call-a",
			wantFirstID:    "call-a",
			wantFirstReal:  false,
			wantSecondID:   "call-b",
			wantSecondReal: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := session.NewSession("app", "user", "sess-per-call-"+tc.name)
			user1 := makeOrdinaryUserEvent("inv-1", "req-1", "run A and B", base)
			callEvt := makeOrdinaryToolCallEvent(
				"inv-1", "req-1", base.Add(time.Second),
				makeToolCall("call-a", "fast_tool", `{}`),
				makeToolCall("call-b", "slow_tool", `{}`),
			)
			resp := makeOrdinaryToolResultEvent(
				"inv-1", "req-1", tc.completedID, tc.completedName, `{"ok":true}`, base.Add(2*time.Second),
			)
			toolresultround.Mark(&resp, true)
			sess.Events = []event.Event{user1, callEvt, resp}

			inv := agent.NewInvocation(
				agent.WithInvocationSession(sess),
				agent.WithInvocationModel(&plainStubModel{name: "gemini-or-openai"}),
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
			require.Equal(t, tc.wantFirstID, req.Messages[2].ToolID)
			if tc.wantFirstReal {
				require.JSONEq(t, `{"ok":true}`, req.Messages[2].Content)
			} else {
				require.Equal(t, interruptedToolMissingResult, req.Messages[2].Content)
			}

			require.Equal(t, model.RoleTool, req.Messages[3].Role)
			require.Equal(t, tc.wantSecondID, req.Messages[3].ToolID)
			if tc.wantSecondReal {
				require.JSONEq(t, `{"ok":true}`, req.Messages[3].Content)
			} else {
				require.Equal(t, interruptedToolMissingResult, req.Messages[3].Content)
			}

			require.Equal(t, model.RoleUser, req.Messages[4].Role)
		})
	}
}

func TestContentRequestProcessor_OrdinaryInterruptedToolResults_SubAgentChildInvocation(t *testing.T) {
	base := time.Now().Add(-time.Minute)
	sess := session.NewSession("app", "user", "sess-subagent")

	// Turn 1 root invocation delegates through a chain to a leaf LLM invocation
	// (2 levels of ParentInvocationID nesting) whose tool call is interrupted.
	user1 := makeOrdinaryUserEvent("inv-1", "req-1", "run workflow", base)
	chainEvt := event.NewResponseEvent("inv-1-chain", "agent", &model.Response{
		Done:    true,
		Choices: []model.Choice{{Message: model.NewAssistantMessage("starting step")}},
	})
	chainEvt.ParentInvocationID = "inv-1"
	chainEvt.FilterKey = "agent"
	chainEvt.Branch = "agent"
	chainEvt.Timestamp = base.Add(time.Second)

	leafCall := makeOrdinaryToolCallEvent(
		"inv-1-llm", "req-1", base.Add(2*time.Second),
		makeToolCall("call-sub-1", "run_step", `{}`),
	)
	leafCall.ParentInvocationID = "inv-1-chain"

	sess.Events = []event.Event{user1, *chainEvt, leafCall}

	// While still inside the same root turn (inv-1), the leaf call is NOT superseded.
	rootActive := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv-1"),
		agent.WithInvocationModel(&plainStubModel{name: "chat"}),
		agent.WithInvocationMessage(model.NewUserMessage("run workflow")),
	)
	childActive := rootActive.Clone(
		agent.WithInvocationID("inv-1-llm"),
		agent.WithInvocationMessage(model.NewUserMessage("delegated")),
	)
	childActive.AgentName = "agent"
	childActive.Branch = "agent"
	activeReq := &model.Request{}
	NewContentRequestProcessor().ProcessRequest(context.Background(), childActive, activeReq, nil)
	for _, msg := range activeReq.Messages {
		require.NotEqual(t, model.RoleTool, msg.Role)
	}

	// Empty-message resume does not introduce a new user turn -> untouched.
	resumeInv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv-resume"),
		agent.WithInvocationModel(&plainStubModel{name: "chat"}),
		agent.WithInvocationRunOptions(agent.RunOptions{Resume: true}),
	)
	resumeInv.AgentName = "agent"
	resumeInv.Branch = "agent"
	resumeReq := &model.Request{}
	NewContentRequestProcessor().ProcessRequest(context.Background(), resumeInv, resumeReq, nil)
	for _, msg := range resumeReq.Messages {
		require.NotEqual(t, model.RoleTool, msg.Role)
	}

	// Turn 2 introduces a newer user turn -> superseded leaf call gets projected.
	turn2Inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv-2"),
		agent.WithInvocationModel(&plainStubModel{name: "chat"}),
		agent.WithInvocationMessage(model.NewUserMessage("what happened?")),
	)
	turn2Inv.AgentName = "agent"
	turn2Inv.Branch = "agent"
	turn2Req := &model.Request{}
	NewContentRequestProcessor().ProcessRequest(context.Background(), turn2Inv, turn2Req, nil)

	var foundTool bool
	for _, msg := range turn2Req.Messages {
		if msg.Role == model.RoleTool && msg.ToolID == "call-sub-1" {
			foundTool = true
			require.Equal(t, interruptedToolMissingResult, msg.Content)
		}
	}
	require.True(t, foundTool, "expected superseded child invocation tool call to be projected")
}

func TestContentRequestProcessor_OrdinaryInterruptedToolResults_LongRunningWording(t *testing.T) {
	base := time.Now().Add(-time.Minute)
	sess := session.NewSession("app", "user", "sess-long-running")
	user1 := makeOrdinaryUserEvent("inv-1", "req-1", "approve and log", base)
	callEvt := makeOrdinaryToolCallEvent(
		"inv-1", "req-1", base.Add(time.Second),
		makeToolCall("call-lr", "request_approval", `{}`),
		makeToolCall("call-normal", "audit_log", `{}`),
	)
	callEvt.LongRunningToolIDs = map[string]struct{}{"call-lr": {}}
	sess.Events = []event.Event{user1, callEvt}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationModel(&plainStubModel{name: "chat"}),
		agent.WithInvocationMessage(model.NewUserMessage("meanwhile tell me a joke")),
	)
	inv.AgentName = "agent"
	inv.Branch = "agent"
	req := &model.Request{}
	NewContentRequestProcessor().ProcessRequest(context.Background(), inv, req, nil)

	require.Len(t, req.Messages, 5)
	require.Equal(t, model.RoleTool, req.Messages[2].Role)
	require.Equal(t, "call-lr", req.Messages[2].ToolID)
	require.Equal(t, longRunningToolMissingResult, req.Messages[2].Content)
	require.Equal(t, model.RoleTool, req.Messages[3].Role)
	require.Equal(t, "call-normal", req.Messages[3].ToolID)
	require.Equal(t, interruptedToolMissingResult, req.Messages[3].Content)
}

func TestContentRequestProcessor_OrdinaryInterruptedToolResults_MaxHistoryRunsAndMultiTurn(t *testing.T) {
	base := time.Now().Add(-time.Minute)
	sess := session.NewSession("app", "user", "sess-window")
	sess.Events = []event.Event{
		makeOrdinaryUserEvent("inv-1", "req-1", "turn 1", base),
		makeOrdinaryToolCallEvent("inv-1", "req-1", base.Add(time.Second), makeToolCall("call-1", "tool_one", `{}`)),
		makeOrdinaryUserEvent("inv-2", "req-2", "turn 2", base.Add(2*time.Second)),
		makeOrdinaryToolCallEvent("inv-2", "req-2", base.Add(3*time.Second), makeToolCall("call-2", "tool_two", `{}`)),
	}

	// Without window limit, both consecutive interrupted turns receive request-only placeholders.
	invAll := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv-3"),
		agent.WithInvocationModel(&plainStubModel{name: "chat"}),
		agent.WithInvocationMessage(model.NewUserMessage("turn 3")),
	)
	invAll.AgentName = "agent"
	invAll.Branch = "agent"
	reqAll := &model.Request{}
	NewContentRequestProcessor().ProcessRequest(context.Background(), invAll, reqAll, nil)
	require.Len(t, reqAll.Messages, 7)
	require.Equal(t, "call-1", reqAll.Messages[2].ToolID)
	require.Equal(t, "call-2", reqAll.Messages[5].ToolID)

	// With MaxHistoryRuns=3, only Turn 2 + Turn 3 survive windowing, and Turn 2's
	// placeholder is injected after windowing without evicting Turn 2's user message.
	invWindow := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv-3"),
		agent.WithInvocationModel(&plainStubModel{name: "chat"}),
		agent.WithInvocationMessage(model.NewUserMessage("turn 3")),
	)
	invWindow.AgentName = "agent"
	invWindow.Branch = "agent"
	reqWindow := &model.Request{}
	NewContentRequestProcessor(WithMaxHistoryRuns(3)).ProcessRequest(context.Background(), invWindow, reqWindow, nil)
	require.Len(t, reqWindow.Messages, 4)
	require.Equal(t, "turn 2", reqWindow.Messages[0].Content)
	require.Equal(t, model.RoleAssistant, reqWindow.Messages[1].Role)
	require.Equal(t, model.RoleTool, reqWindow.Messages[2].Role)
	require.Equal(t, "call-2", reqWindow.Messages[2].ToolID)
	require.Equal(t, "turn 3", reqWindow.Messages[3].Content)
}

func TestContentRequestProcessor_OrdinaryInterruptedToolResults_SummaryCutoff(t *testing.T) {
	base := time.Now().Add(-time.Hour)
	sess := session.NewSession("app", "user", "sess-summary")
	sess.Events = []event.Event{
		makeOrdinaryUserEvent("inv-1", "req-1", "old turn", base),
		makeOrdinaryToolCallEvent("inv-1", "req-1", base.Add(time.Second), makeToolCall("call-old", "old_tool", `{}`)),
		makeOrdinaryUserEvent("inv-2", "req-2", "recent turn", base.Add(10*time.Minute)),
		makeOrdinaryToolCallEvent("inv-2", "req-2", base.Add(10*time.Minute+time.Second), makeToolCall("call-recent", "recent_tool", `{}`)),
	}
	sess.Summaries = map[string]*session.Summary{
		"agent": {
			Summary:   "summarized old turn",
			UpdatedAt: base.Add(5 * time.Minute),
		},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv-3"),
		agent.WithInvocationModel(&plainStubModel{name: "chat"}),
		agent.WithInvocationMessage(model.NewUserMessage("latest")),
		agent.WithInvocationEventFilterKey("agent"),
	)
	inv.AgentName = "agent"
	inv.Branch = "agent"
	req := &model.Request{}
	NewContentRequestProcessor(WithAddSessionSummary(true)).ProcessRequest(context.Background(), inv, req, nil)

	// Summary message + recent user + recent assistant(call-recent) + request-only tool + latest user.
	require.Len(t, req.Messages, 5)
	require.Equal(t, model.RoleSystem, req.Messages[0].Role)
	require.Contains(t, req.Messages[0].Content, "summarized old turn")
	require.Equal(t, "recent turn", req.Messages[1].Content)
	require.Equal(t, model.RoleAssistant, req.Messages[2].Role)
	require.Equal(t, model.RoleTool, req.Messages[3].Role)
	require.Equal(t, "call-recent", req.Messages[3].ToolID)
	require.Equal(t, interruptedToolMissingResult, req.Messages[3].Content)
	require.Equal(t, "latest", req.Messages[4].Content)
}
