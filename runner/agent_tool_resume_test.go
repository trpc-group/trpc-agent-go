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
)

// Resuming a parent AgentTool call starts the child's own task. The child
// must not treat the parent's pending call as its own and execute it again.
func TestResumeAgentToolStartsChildTask(t *testing.T) {
	for _, streamInner := range []bool{false, true} {
		t.Run(fmt.Sprintf("streamInner=%t", streamInner), func(t *testing.T) {
			testResumeAgentToolStartsChildTask(t, streamInner)
		})
	}
}

func testResumeAgentToolStartsChildTask(t *testing.T, streamInner bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	svc := inmemory.NewSessionService()
	defer svc.Close()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
	s, err := svc.CreateSession(ctx, key, session.StateMap{})
	require.NoError(t, err)

	user := event.NewResponseEvent("original", "user", &model.Response{
		Choices: []model.Choice{{Message: model.NewUserMessage("delegate the task")}},
	})
	user.RequestID = "initial"
	require.NoError(t, svc.AppendEvent(ctx, s, user))
	call := model.NewAssistantMessage("")
	call.ToolCalls = []model.ToolCall{{
		ID:   "call-1",
		Type: "function",
		Function: model.FunctionDefinitionParam{
			Name:      "child",
			Arguments: []byte(`{"request":"child task"}`),
		},
	}}
	pending := event.NewResponseEvent("original", "parent", &model.Response{
		Done:    true,
		Choices: []model.Choice{{Message: call}},
	})
	pending.RequestID = "initial"
	require.NoError(t, svc.AppendEvent(ctx, s, pending))

	childModel := &replayTestModel{info: model.Info{Name: "child-model"}, answer: "child result"}
	child := llmagent.New("child", llmagent.WithModel(childModel))
	parentModel := &replayTestModel{info: model.Info{Name: "parent-model"}, answer: "done"}
	parent := llmagent.New("parent",
		llmagent.WithModel(parentModel),
		llmagent.WithTools([]tool.Tool{agenttool.NewTool(child, agenttool.WithStreamInner(streamInner))}),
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
	require.Equal(t, model.RoleUser, msgs[len(msgs)-1].Role)
	require.Contains(t, msgs[len(msgs)-1].Content, "child task")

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
