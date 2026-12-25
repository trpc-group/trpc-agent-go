//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package runner_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	agenttool "trpc.group/trpc-go/trpc-agent-go/tool/agent"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type nestedSteerModel struct {
	mu       sync.Mutex
	requests [][]model.Message
	generate func(context.Context, int) model.Seq[*model.Response]
}

func (m *nestedSteerModel) Info() model.Info { return model.Info{Name: "nested-steer-test"} }

func (m *nestedSteerModel) GenerateContent(
	ctx context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	seq, err := m.GenerateContentIter(ctx, req)
	if err != nil {
		return nil, err
	}
	out := make(chan *model.Response)
	go func() {
		defer close(out)
		seq(func(r *model.Response) bool {
			select {
			case out <- r:
				return true
			case <-ctx.Done():
				return false
			}
		})
	}()
	return out, nil
}

func (m *nestedSteerModel) GenerateContentIter(
	ctx context.Context,
	req *model.Request,
) (model.Seq[*model.Response], error) {
	m.mu.Lock()
	m.requests = append(m.requests, append([]model.Message(nil), req.Messages...))
	n := len(m.requests)
	m.mu.Unlock()
	return m.generate(ctx, n), nil
}

func (m *nestedSteerModel) snapshot() [][]model.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([][]model.Message(nil), m.requests...)
}

func nestedToolCallResp(name, args string) *model.Response {
	return &model.Response{
		ID:   "call-" + name,
		Done: true,
		Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   "id-" + name,
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      name,
						Arguments: []byte(args),
					},
				}},
			},
		}},
	}
}

func nestedFinalResp(id, text string) *model.Response {
	return &model.Response{
		ID:      id,
		Done:    true,
		Choices: []model.Choice{{Message: model.NewAssistantMessage(text)}},
	}
}

func formatNestedMessages(messages []model.Message) []string {
	var out []string
	for _, msg := range messages {
		if msg.Role != model.RoleSystem {
			out = append(out, fmt.Sprintf("%s/%s/%s", msg.Role, msg.ToolID, msg.Content))
		}
	}
	return out
}

func TestRunner_InterruptNestedAgentToolIsolation(t *testing.T) {
	for _, parentActive := range []bool{false, true} {
		for _, streamInner := range []bool{false, true} {
			for _, childToolErr := range []bool{false, true} {
				parentActive, streamInner, childToolErr := parentActive, streamInner, childToolErr
				name := fmt.Sprintf("active=%t/stream=%t/toolErr=%t", parentActive, streamInner, childToolErr)
				t.Run(name, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
					defer cancel()
					var calls atomic.Int32
					childStarted := make(chan struct{})
					work := function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
						if calls.Add(1) == 1 {
							close(childStarted)
						}
						if childToolErr {
							return "", fmt.Errorf("child-work-error")
						}
						return "child-work-result", nil
					}, function.WithName("work"))
					childModel := &nestedSteerModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
						return func(yield func(*model.Response) bool) {
							if n == 1 {
								yield(nestedToolCallResp("work", "{}"))
								return
							}
							yield(nestedFinalResp("child-answer", "child-done"))
						}
					}}
					child := llmagent.New(
						"child",
						llmagent.WithModel(childModel),
						llmagent.WithTools([]tool.Tool{work}),
					)
					parentModel := &nestedSteerModel{generate: func(_ context.Context, n int) model.Seq[*model.Response] {
						return func(yield func(*model.Response) bool) {
							if n == 1 {
								yield(nestedToolCallResp("child", `{"request":"task"}`))
								return
							}
							yield(nestedFinalResp("parent-answer", "parent-done"))
						}
					}}
					parent := llmagent.New(
						"parent",
						llmagent.WithModel(parentModel),
						llmagent.WithInterruptOnUserMessage(parentActive),
						llmagent.WithTools([]tool.Tool{
							agenttool.NewTool(child, agenttool.WithStreamInner(streamInner)),
						}),
					)
					r := runner.NewRunner("nested-isolation", parent)
					defer r.Close()

					ch, err := r.Run(ctx, "u", "s", model.NewUserMessage("Q1"), agent.WithRequestID("req-nested"))
					require.NoError(t, err)

					// Queue a steering message while child tool runs; parent (not child) must consume it.
					enqueued := make(chan error, 1)
					go func() {
						select {
						case <-childStarted:
							enqueued <- runner.EnqueueUserMessage(r, "req-nested", model.NewUserMessage("parent-Q2"))
						case <-ctx.Done():
							enqueued <- ctx.Err()
						}
					}()

					var events []*event.Event
					for {
						select {
						case evt, ok := <-ch:
							if !ok {
								goto done
							}
							events = append(events, evt)
						case <-ctx.Done():
							t.Fatal("run timed out")
						}
					}
				done:
					require.NoError(t, <-enqueued)
					for _, evt := range events {
						if evt.Response != nil && evt.Error != nil {
							t.Fatalf("unexpected error event: %v", evt.Error)
						}
					}
					require.EqualValues(t, 1, calls.Load())
					childReqs := childModel.snapshot()
					require.Len(t, childReqs, 2)
					childM2 := fmt.Sprint(formatNestedMessages(childReqs[1]))
					expected := "child-work-result"
					if childToolErr {
						expected = "child-work-error"
					}
					require.Contains(t, childM2, expected)
					require.Contains(t, childM2, "tool/id-work/")
					require.NotContains(t, childM2, "orphan_tool_call")
					require.NotContains(t, childM2, "parent-Q2", "child must never consume parent steering queue")

					parentReqs := parentModel.snapshot()
					require.GreaterOrEqual(t, len(parentReqs), 2)
					allParentMsgs := fmt.Sprint(formatNestedMessages(parentReqs[len(parentReqs)-1]))
					require.Contains(t, allParentMsgs, "parent-Q2", "parent must consume its queued steering input")
				})
			}
		}
	}
}
