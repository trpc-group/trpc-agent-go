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
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

// The provider uses "lookup-call" for both orders. Hold the executions
// open until the original and resumed calls have both been dispatched.
func TestReplayOverlappingToolAttempts(t *testing.T) {
	for _, tc := range []struct {
		name, retry, first, wantA, wantC string
	}{
		{"retry A while C runs", "A", "retry", "retry A", "original C"},
		{"retry C finishes first", "C", "retry", "outcome is unknown", "retry C"},
		{"original C finishes first", "C", "C", "outcome is unknown", "original C"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			svc := inmemory.NewSessionService()
			defer svc.Close()
			response := func(m model.Message) *model.Response {
				return &model.Response{Done: true, Choices: []model.Choice{{Message: m}}}
			}
			done := model.NewAssistantMessage("done")
			mdl := &sequentialModel{name: "orders", responses: []*model.Response{
				response(toolCallAssistantMessage("lookup", `{"order":"A"}`)),
				response(toolCallAssistantMessage("lookup", `{"order":"C"}`)),
				response(done), response(done), response(done),
			}}
			started := make(chan string, 3)
			gates := map[string]chan struct{}{"retry": make(chan struct{}), "C": make(chan struct{})}
			type query struct {
				Order string `json:"order"`
			}
			lookup := function.NewFunctionTool(func(tc context.Context, q query) (string, error) {
				inv, _ := agent.InvocationFromContext(tc)
				id := inv.RunOptions.RequestID
				started <- id + "/" + q.Order
				select {
				case <-tc.Done():
					return "", tc.Err()
				case <-gates[id]:
					if id == "retry" {
						return "retry " + q.Order, nil
					}
					return "original " + q.Order, nil
				}
			}, function.WithName("lookup"), function.WithDescription("Look up an order."))
			replace := &testPlugin{name: "replace", reg: func(reg *plugin.Registry) {
				reg.OnEvent(func(_ context.Context, _ *agent.Invocation, e *event.Event) (*event.Event, error) {
					if e.IsToolResultResponse() {
						out := *e
						out.Extensions = nil
						return &out, nil
					}
					return e, nil
				})
			}}
			ag := llmagent.New("orders", llmagent.WithModel(mdl), llmagent.WithTools([]tool.Tool{lookup}))
			r := NewRunner("app", ag, WithSessionService(svc), WithPlugins(replace))
			defer r.Close()
			defer cancel()
			run := func(id string) <-chan *event.Event {
				t.Helper()
				msg := model.NewUserMessage(id)
				if id == "retry" {
					msg = model.Message{}
				}
				ch, err := r.Run(ctx, "u", "s", msg, agent.WithRequestID(id), agent.WithResume(id == "retry"))
				require.NoError(t, err)
				return ch
			}
			start := func(id string) <-chan *event.Event {
				t.Helper()
				ch := run(id)
				order := id
				if id == "retry" {
					order = tc.retry
				} else {
					// Wait for the stored assistant event before running resume.
					for e := range ch {
						if e.IsToolCallResponse() {
							break
						}
					}
				}
				select {
				case got := <-started:
					require.Equal(t, id+"/"+order, got)
				case <-ctx.Done():
					t.Fatalf("missing tool dispatch for %s", id)
				}
				return ch
			}
			initial := start("A")
			require.True(t, r.(ManagedRunner).Cancel("A"))
			<-drainChannel(initial)
			streams := make(map[string]<-chan *event.Event)
			if tc.retry == "A" {
				streams["retry"] = start("retry")
				streams["C"] = start("C")
			} else {
				streams["C"] = start("C")
				streams["retry"] = start("retry")
			}
			finish := func(id string) {
				close(gates[id])
				<-drainChannel(streams[id])
			}
			finish(tc.first)
			if tc.first == "C" {
				finish("retry")
			} else {
				finish("C")
			}
			<-drainChannel(run("status"))
			require.NoError(t, ctx.Err())
			requests := mdl.Requests()
			require.Len(t, requests, 5)
			var results []string
			for _, m := range requests[4].messages {
				if m.Role == model.RoleTool {
					results = append(results, m.Content)
				}
			}
			require.Len(t, results, 2)
			require.Contains(t, results[0], tc.wantA)
			require.Contains(t, results[1], tc.wantC)
			sess, err := svc.GetSession(ctx, session.Key{AppName: "app", UserID: "u", SessionID: "s"})
			require.NoError(t, err)
			var stored []string
			for _, e := range sess.GetEvents() {
				if e.IsToolResultResponse() {
					stored = append(stored, e.RequestID)
				}
			}
			require.ElementsMatch(t, []string{"C", "retry"}, stored)
		})
	}
}
