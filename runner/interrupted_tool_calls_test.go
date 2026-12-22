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
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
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

func TestResumeToolCallWithReusedID(t *testing.T) {
	for _, tc := range []struct {
		name         string
		resumeLatest bool
		first        string
	}{
		{"resume earlier call", false, "resume"},
		{"resume latest call finishes first", true, "resume"},
		{"original latest call finishes first", true, "new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testResumeToolCallWithReusedID(t, tc.resumeLatest, tc.first)
		})
	}
}

func testResumeToolCallWithReusedID(t *testing.T, resumeLatest bool, firstResult string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	svc := inmemory.NewSessionService()
	defer svc.Close()
	call := func() *model.Response {
		msg := model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{
			ID: "shared", Type: "function",
			Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte("{}")},
		}}}
		return &model.Response{Done: true, Choices: []model.Choice{{Message: msg}}}
	}
	answer := func() *model.Response {
		return &model.Response{Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("done")}}}
	}
	mdl := &sequentialModel{name: "ordinary", responses: []*model.Response{
		call(), call(), answer(), answer(), answer(), answer(),
	}}
	// Both executions use the same tool, arguments and wire ID.
	started := make(chan string, 3)
	release := map[string]chan struct{}{"resume": make(chan struct{}), "new": make(chan struct{})}
	lookup := function.NewFunctionTool(func(tc context.Context, _ struct{}) (string, error) {
		inv, _ := agent.InvocationFromContext(tc)
		id := inv.RunOptions.RequestID
		started <- id
		select {
		case <-tc.Done():
			return "", tc.Err()
		case <-release[id]:
			return id + " value", nil
		}
	}, function.WithName("lookup"), function.WithDescription("Get the current value."))
	ag := llmagent.New("ordinary", llmagent.WithModel(mdl), llmagent.WithTools([]tool.Tool{lookup}))
	replace := &testPlugin{name: "replace-result", reg: func(reg *plugin.Registry) {
		reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
			if e.Response != nil && e.IsToolResultResponse() {
				replacement := *e
				replacement.Extensions = nil
				return &replacement, nil
			}
			return e, nil
		})
	}}
	r := NewRunner("app", ag, WithSessionService(svc), WithPlugins(replace))
	defer r.Close()
	run := func(id string, msg model.Message, opts ...agent.RunOption) <-chan *event.Event {
		t.Helper()
		ch, err := r.Run(ctx, "u", "s", msg, append(opts, agent.WithRequestID(id))...)
		require.NoError(t, err)
		return ch
	}
	wait := func(id string) {
		t.Helper()
		select {
		case got := <-started:
			require.Equal(t, id, got)
		case <-ctx.Done():
			t.Fatalf("tool did not start for %s", id)
		}
	}
	// Wait for both the stored call and dispatch before advancing the next run.
	start := func(id string) <-chan *event.Event {
		t.Helper()
		ch := run(id, model.NewUserMessage(id))
		for e := range ch {
			if e.Response != nil && e.IsToolCallResponse() {
				wait(id)
				return ch
			}
		}
		t.Fatalf("missing tool call for %s", id)
		return nil
	}
	first := start("initial")
	require.True(t, r.(ManagedRunner).Cancel("initial"))
	<-drainChannel(first)
	// Start the newer call on either side of resume to control which call
	// it executes. Gate both attempts independently of wall-clock deadlines.
	var newer <-chan *event.Event
	if resumeLatest {
		newer = start("new")
	}
	resumed := run("resume", model.Message{}, agent.WithResume(true))
	wait("resume")
	if !resumeLatest {
		newer = start("new")
	}
	check := func(id, wantInitial, wantNew string) {
		t.Helper()
		<-drainChannel(run(id, model.NewUserMessage("status")))
		require.NoError(t, ctx.Err())
		requests := mdl.Requests()
		var values []string
		for _, msg := range requests[len(requests)-1].messages {
			if msg.Role == model.RoleTool {
				values = append(values, msg.Content)
			}
		}
		require.Len(t, values, 2)
		require.Contains(t, values[0], wantInitial)
		require.Contains(t, values[1], wantNew)
	}
	finish := func(id string) {
		close(release[id])
		if id == "resume" {
			<-drainChannel(resumed)
		} else {
			<-drainChannel(newer)
		}
	}
	finish(firstResult)
	if resumeLatest {
		check("early", "outcome is unknown", firstResult+" value")
	} else {
		check("early", "resume value", "outcome is unknown")
	}
	if firstResult == "resume" {
		finish("new")
	} else {
		finish("resume")
	}
	if resumeLatest {
		check("final", "outcome is unknown", firstResult+" value")
	} else {
		check("final", "resume value", "new value")
	}

	// The plugin replaced both events. Their original call sources must
	// still be available to future readers of the persisted session.
	sess, err := svc.GetSession(ctx, session.Key{AppName: "app", UserID: "u", SessionID: "s"})
	require.NoError(t, err)
	calls, results := make(map[string]string), make(map[string]string)
	for _, e := range sess.GetEvents() {
		if e.IsToolCallResponse() {
			calls[e.RequestID] = toolresultround.CallSource(&e)
		} else if e.IsToolResultResponse() {
			source, ok := toolresultround.Source(&e)
			require.True(t, ok)
			results[e.RequestID] = source
		}
	}
	require.Len(t, calls, 2)
	require.NotEqual(t, calls["initial"], calls["new"])
	wantResume := calls["initial"]
	if resumeLatest {
		wantResume = calls["new"]
	}
	require.Equal(t, map[string]string{"resume": wantResume, "new": calls["new"]}, results)
}
