//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package runner_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	agenttool "trpc.group/trpc-go/trpc-agent-go/tool/agent"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func TestResumeOrdinaryToolCallScope(t *testing.T) {
	for _, tc := range []struct {
		name        string
		author      string
		filterKey   string
		triggerType string
		legacy      bool
		resumeKey   string
		wantCalls   int
	}{
		{name: "isolated AgentTool child", author: "child", filterKey: "child/run", triggerType: event.TriggerTypeToolCall},
		{name: "legacy isolated child", author: "child", filterKey: "child/run", legacy: true},
		{name: "legacy parent named branch", author: "parent", filterKey: "parent", legacy: true, wantCalls: 1},
		{name: "legacy parent in another scope", author: "parent", filterKey: "parent", legacy: true, resumeKey: "other"},
		{name: "legacy child with parent named branch", author: "child", filterKey: "parent", legacy: true},
		{name: "legacy AgentTool with parent name", author: "parent", filterKey: "parent", triggerType: event.TriggerTypeToolCall, legacy: true},
		{name: "child inheriting parent history", author: "child", filterKey: "app/child", triggerType: event.TriggerTypeToolCall},
		{name: "AgentTool with matching filter key", author: "parent", filterKey: "app", triggerType: event.TriggerTypeToolCall},
		{name: "handoff in the current scope", author: "handoff", filterKey: "app", triggerType: event.TriggerTypeTransfer, wantCalls: 1},
		{name: "parent call in the current scope", author: "parent", filterKey: "app", wantCalls: 1},
		{name: "parent call without a scope", author: "parent", wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			svc := inmemory.NewSessionService()
			defer svc.Close()
			key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
			sess, err := svc.CreateSession(ctx, key, session.StateMap{})
			require.NoError(t, err)

			user := event.NewResponseEvent("original", "user", &model.Response{
				Choices: []model.Choice{{Message: model.NewUserMessage("record a value")}},
			})
			user.FilterKey = key.AppName
			require.NoError(t, svc.AppendEvent(ctx, sess, user))

			message := model.NewAssistantMessage("")
			message.ToolCalls = []model.ToolCall{{
				ID:   "pending-record",
				Type: "function",
				Function: model.FunctionDefinitionParam{
					Name:      "record_value",
					Arguments: []byte(`{"value":"pending"}`),
				},
			}}
			pending := event.NewResponseEvent("previous", tc.author, &model.Response{
				Done:    true,
				Choices: []model.Choice{{Message: message}},
			})
			if tc.legacy {
				pending.Version = event.InitVersion
				pending.Branch = tc.filterKey
			} else {
				pending.FilterKey = tc.filterKey
			}
			if tc.author != "parent" || tc.triggerType != "" {
				pending.ParentInvocationID = "original"
			}
			if tc.triggerType != "" {
				pending.ParentMetadata = &event.ParentInvocationMetadata{
					TriggerType: tc.triggerType,
					TriggerID:   "previous-delegation",
				}
			}
			require.NoError(t, svc.AppendEvent(ctx, sess, pending))

			var calls []string
			recordTool := function.NewFunctionTool(func(_ context.Context, input struct {
				Value string `json:"value"`
			}) (string, error) {
				calls = append(calls, input.Value)
				return "recorded", nil
			}, function.WithName("record_value"), function.WithDescription("Records a value."))
			parentModel := &replayTestModel{info: model.Info{Name: "parent-model"}, answer: "done"}
			parent := llmagent.New("parent", llmagent.WithModel(parentModel), llmagent.WithTools([]tool.Tool{recordTool}))
			r := runner.NewRunner(key.AppName, parent, runner.WithSessionService(svc))
			defer r.Close()

			out, err := r.Run(ctx, key.UserID, key.SessionID, model.Message{},
				agent.WithResume(true), agent.WithEventFilterKey(tc.resumeKey))
			require.NoError(t, err)
			for e := range out {
				if e.IsError() {
					t.Errorf("resume: %v", e.Error)
				}
			}
			require.NoError(t, ctx.Err())
			require.Len(t, calls, tc.wantCalls)
			require.Len(t, parentModel.recorded(), 1)
		})
	}
}

// Resuming a parent AgentTool call starts the child's own task. The child
// must not treat the parent's pending call as its own and execute it again.
func TestResumeAgentToolStartsChildTask(t *testing.T) {
	for _, dynamic := range []bool{false, true} {
		for _, streamInner := range []bool{false, true} {
			name := fmt.Sprintf("dynamic=%t/streamInner=%t", dynamic, streamInner)
			t.Run(name, func(t *testing.T) {
				testResumeAgentToolStartsChildTask(t, dynamic, streamInner)
			})
		}
	}
}

func testResumeAgentToolStartsChildTask(t *testing.T, dynamic, streamInner bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	svc := inmemory.NewSessionService()
	defer svc.Close()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
	s, err := svc.CreateSession(ctx, key, session.StateMap{})
	require.NoError(t, err)

	childModel := &replayTestModel{info: model.Info{Name: "child-model"}, answer: "child result"}
	child := llmagent.New("child", llmagent.WithModel(childModel))
	var delegate tool.Tool
	toolName, wantInput := "child", `{"request":"child task"}`
	if dynamic {
		delegate = agenttool.NewDynamicTool(
			agenttool.WithTemplateAgent(child),
			agenttool.WithStreamInner(streamInner),
		)
		toolName, wantInput = agenttool.DefaultDynamicToolName, "child task"
	} else {
		delegate = agenttool.NewTool(child, agenttool.WithStreamInner(streamInner))
	}

	// Seed the parent's branch so the child's isolated history cannot
	// contain the call arguments and mask a missing child input.
	user := event.NewResponseEvent("original", "user", &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("delegate the task")}},
	})
	user.RequestID = "initial"
	user.FilterKey = key.AppName
	require.NoError(t, svc.AppendEvent(ctx, s, user))
	call := model.NewAssistantMessage("")
	call.ToolCalls = []model.ToolCall{{
		ID:   "call-1",
		Type: "function",
		Function: model.FunctionDefinitionParam{
			Name:      toolName,
			Arguments: []byte(`{"request":"child task"}`),
		},
	}}
	pending := event.NewResponseEvent("original", "parent", &model.Response{
		Done:    true,
		Choices: []model.Choice{{Message: call}},
	})
	pending.RequestID = "initial"
	pending.FilterKey = key.AppName
	require.NoError(t, svc.AppendEvent(ctx, s, pending))

	parentModel := &replayTestModel{info: model.Info{Name: "parent-model"}, answer: "done"}
	parent := llmagent.New("parent",
		llmagent.WithModel(parentModel),
		llmagent.WithTools([]tool.Tool{delegate}),
	)
	r := runner.NewRunner(key.AppName, parent, runner.WithSessionService(svc))
	defer r.Close()

	out, err := r.Run(ctx, key.UserID, key.SessionID, model.Message{}, agent.WithResume(true))
	require.NoError(t, err)
	for e := range out {
		if e.IsError() {
			t.Errorf("resume: %v", e.Error)
		}
	}
	require.NoError(t, ctx.Err())

	childRequests := childModel.recorded()
	require.Len(t, childRequests, 1, "the child must run its own task")
	msgs := childRequests[0].Messages
	require.NotEmpty(t, msgs)
	last := msgs[len(msgs)-1]
	require.Equal(t, model.RoleUser, last.Role)
	if dynamic {
		require.Equal(t, wantInput, last.Content)
	} else {
		require.JSONEq(t, wantInput, last.Content)
	}

	// The parent's next request carries the child's output as the single
	// result for its call. The child's branch stays out of this request.
	parentRequests := parentModel.recorded()
	require.Len(t, parentRequests, 1)
	var answers []model.Message
	for _, msg := range parentRequests[0].Messages {
		require.NotContains(t, msg.Content, "orphan_tool_result")
		if msg.Role == model.RoleTool {
			answers = append(answers, msg)
		}
	}
	require.Len(t, answers, 1)
	require.Equal(t, "call-1", answers[0].ToolID)
	require.Contains(t, answers[0].Content, "child result")

	s, err = svc.GetSession(ctx, key)
	require.NoError(t, err)
	var results []string
	for _, e := range s.GetEvents() {
		if !e.IsToolResultResponse() {
			continue
		}
		for _, id := range e.GetToolResultIDs() {
			results = append(results, e.Author+":"+id)
		}
	}
	require.Equal(t, []string{"parent:call-1"}, results,
		"only the parent may answer its pending call")
}
