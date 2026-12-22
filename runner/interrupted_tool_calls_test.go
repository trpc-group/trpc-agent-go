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
			var source string
			for _, e := range sess.GetEvents() {
				if e.Response != nil && e.IsToolCallResponse() {
					source = toolresultround.CallSource(&e)
				}
				if e.Response != nil && e.IsToolResultResponse() {
					id, marked := toolresultround.Source(&e)
					require.True(t, marked)
					require.NotEmpty(t, source)
					require.Equal(t, source, id)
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
	resumed := run("resume", model.Message{}, agent.WithResume(true))
	wait("resume")
	newer := start("new")
	close(release["resume"])
	<-drainChannel(resumed)
	check := func(id, want string) {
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
		require.Contains(t, values[0], "resume value")
		require.Contains(t, values[1], want)
	}
	check("early", "outcome is unknown")
	close(release["new"])
	<-drainChannel(newer)
	check("final", "new value")
}

// A was canceled without a result. Only C ran twice. Both attempts must stay
// with C even if the original tool returns after its deadline and the resume.
func TestResumeAfterDeadlineWithDuplicateResults(t *testing.T) {
	for _, first := range []string{"original", "resume"} {
		t.Run(first+" first", func(t *testing.T) {
			checkResumeAfterDeadline(t, first)
		})
	}
}

func checkResumeAfterDeadline(t *testing.T, first string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	svc := inmemory.NewSessionService()
	defer svc.Close()
	call := func(order string) *model.Response {
		msg := model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{
			ID: "shared", Type: "function",
			Function: model.FunctionDefinitionParam{
				Name: "lookup", Arguments: []byte(`{"order":"` + order + `"}`),
			},
		}}}
		return &model.Response{Done: true, Choices: []model.Choice{{Message: msg}}}
	}
	answer := func() *model.Response {
		return &model.Response{Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("done")}}}
	}
	mdl := &sequentialModel{name: "ordinary", responses: []*model.Response{
		call("A"), call("C"), answer(), answer(), answer(),
	}}
	type query struct {
		Order string `json:"order"`
	}
	started := make(chan string, 4)
	original := make(chan struct{})
	resume := make(chan struct{})
	lookup := function.NewFunctionTool(func(tc context.Context, q query) (string, error) {
		inv, _ := agent.InvocationFromContext(tc)
		id := inv.RunOptions.RequestID
		started <- id + "/" + q.Order
		switch id {
		case "A":
			<-tc.Done()
			return "", tc.Err()
		case "C":
			// Model a tool that keeps working after the runner has timed out.
			select {
			case <-original:
				return "late C value", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		default:
			select {
			case <-resume:
				return "resumed C value", nil
			case <-tc.Done():
				return "", tc.Err()
			}
		}
	}, function.WithName("lookup"), function.WithDescription("Look up one order."))
	ag := llmagent.New("ordinary", llmagent.WithModel(mdl), llmagent.WithTools([]tool.Tool{lookup}))
	r := NewRunner("app", ag, WithSessionService(svc))
	defer r.Close()
	defer cancel()
	run := func(id string, msg model.Message, opts ...agent.RunOption) <-chan *event.Event {
		t.Helper()
		ch, err := r.Run(ctx, "u", "s", msg, append(opts, agent.WithRequestID(id))...)
		require.NoError(t, err)
		return ch
	}
	wait := func(want string) {
		t.Helper()
		select {
		case got := <-started:
			require.Equal(t, want, got)
		case <-ctx.Done():
			t.Fatalf("tool did not start for %s", want)
		}
	}
	start := func(id string, opts ...agent.RunOption) <-chan *event.Event {
		t.Helper()
		ch := run(id, model.NewUserMessage(id), opts...)
		for e := range ch {
			if e.Response != nil && e.IsToolCallResponse() {
				wait(id + "/" + id)
				return ch
			}
		}
		t.Fatalf("missing call for %s", id)
		return nil
	}
	initial := start("A")
	require.True(t, r.(ManagedRunner).Cancel("A"))
	<-drainChannel(initial)
	<-drainChannel(start("C", agent.WithMaxRunDuration(200*time.Millisecond)))
	require.NoError(t, ctx.Err())
	resumed := run("resume", model.Message{}, agent.WithResume(true))
	wait("resume/C")
	key := session.Key{AppName: "app", UserID: "u", SessionID: "s"}
	finishOriginal := func() {
		close(original)
		require.Eventually(t, func() bool {
			sess, err := svc.GetSession(ctx, key)
			if err != nil || sess == nil {
				return false
			}
			for _, e := range sess.GetEvents() {
				if e.RequestID == "C" && e.IsToolResultResponse() {
					return true
				}
			}
			return false
		}, time.Second, 2*time.Millisecond)
	}
	if first == "original" {
		finishOriginal()
	}
	close(resume)
	<-drainChannel(resumed)
	if first == "resume" {
		finishOriginal()
	}
	sess, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	var stored []string
	var source string
	for _, e := range sess.GetEvents() {
		if e.RequestID == "C" && e.IsToolCallResponse() {
			source = toolresultround.CallSource(&e)
		}
		if e.IsToolResultResponse() {
			id, marked := toolresultround.Source(&e)
			require.True(t, marked)
			require.NotEmpty(t, source)
			require.Equal(t, source, id)
			stored = append(stored, e.RequestID)
		}
	}
	require.ElementsMatch(t, []string{"C", "resume"}, stored)
	<-drainChannel(run("status", model.NewUserMessage("status")))
	require.NoError(t, ctx.Err())
	requests := mdl.Requests()
	require.NotEmpty(t, requests)
	var values []string
	for _, msg := range requests[len(requests)-1].messages {
		if msg.Role == model.RoleTool {
			values = append(values, msg.Content)
		}
	}
	require.Len(t, values, 2)
	require.Contains(t, values[0], "outcome is unknown")
	if first == "original" {
		require.Equal(t, "C", stored[0])
		require.Contains(t, values[1], "late C value")
	} else {
		require.Equal(t, "resume", stored[0])
		require.Contains(t, values[1], "resumed C value")
	}
}
