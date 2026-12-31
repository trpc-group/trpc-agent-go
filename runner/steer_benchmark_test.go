//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package runner

import (
	"context"
	"fmt"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type benchSteerModel struct {
	streamDeltas int
	withTool     bool
}

func (m *benchSteerModel) Info() model.Info { return model.Info{Name: "bench-steer"} }

func (m *benchSteerModel) GenerateContent(
	_ context.Context,
	req *model.Request,
) (<-chan *model.Response, error) {
	ch := make(chan *model.Response, m.streamDeltas+2)
	hasToolResult := false
	for _, msg := range req.Messages {
		if msg.Role == model.RoleTool {
			hasToolResult = true
			break
		}
	}
	if m.withTool && !hasToolResult {
		msg := model.NewAssistantMessage("")
		msg.ToolCalls = []model.ToolCall{{
			ID:       "call-1",
			Type:     "function",
			Function: model.FunctionDefinitionParam{Name: "noop", Arguments: []byte(`{}`)},
		}}
		ch <- &model.Response{
			ID:      "resp-tool",
			Object:  model.ObjectTypeChatCompletion,
			Done:    true,
			Choices: []model.Choice{{Message: msg}},
		}
		close(ch)
		return ch, nil
	}
	for i := 0; i < m.streamDeltas; i++ {
		ch <- &model.Response{
			ID:        "resp-final",
			Object:    model.ObjectTypeChatCompletionChunk,
			IsPartial: true,
			Choices:   []model.Choice{{Delta: model.NewAssistantMessage("chunk ")}},
		}
	}
	ch <- &model.Response{
		ID:      "resp-final",
		Object:  model.ObjectTypeChatCompletion,
		Done:    true,
		Choices: []model.Choice{{Message: model.NewAssistantMessage("done")}},
	}
	close(ch)
	return ch, nil
}

// BenchmarkRunner_ActiveSteeringOverhead measures steady-state Runner+Flow
// framework overhead when WithInterruptOnUserMessage is enabled vs disabled
// without any mid-run user interruption.
func BenchmarkRunner_ActiveSteeringOverhead(b *testing.B) {
	cases := []struct {
		name         string
		streamDeltas int
		withTool     bool
	}{
		{name: "single_turn_20_chunks", streamDeltas: 20, withTool: false},
		{name: "tool_round_20_chunks", streamDeltas: 20, withTool: true},
	}

	for _, tc := range cases {
		for _, active := range []bool{false, true} {
			b.Run(fmt.Sprintf("%s/active=%t", tc.name, active), func(b *testing.B) {
				mdl := &benchSteerModel{
					streamDeltas: tc.streamDeltas,
					withTool:     tc.withTool,
				}
				opts := []llmagent.Option{
					llmagent.WithModel(mdl),
					llmagent.WithInterruptOnUserMessage(active),
				}
				if tc.withTool {
					noop := function.NewFunctionTool(
						func(context.Context, struct{}) (string, error) { return "ok", nil },
						function.WithName("noop"),
						function.WithDescription("No-op benchmark tool"),
					)
					opts = append(opts, llmagent.WithTools([]tool.Tool{noop}))
				}
				svc := inmemory.NewSessionService()
				defer svc.Close()
				r := NewRunner("bench", llmagent.New("agent", opts...), WithSessionService(svc))
				defer r.Close()
				ctx := context.Background()
				input := model.NewUserMessage("hi")

				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					ch, err := r.Run(ctx, "user", fmt.Sprintf("sess-%d", i), input)
					if err != nil {
						b.Fatal(err)
					}
					for range ch {
					}
				}
			})
		}
	}
}

// BenchmarkRunner_WithMessagesHistoryScaling verifies linear O(n) scaling when
// importing large caller-supplied histories via agent.WithMessages across both
// default mode and active steering mode.
func BenchmarkRunner_WithMessagesHistoryScaling(b *testing.B) {
	for _, size := range []int{1000, 5000, 10000} {
		msgs := make([]model.Message, size)
		for i := 0; i < size; i++ {
			if i%2 == 0 {
				msgs[i] = model.NewUserMessage(fmt.Sprintf("user-%d", i))
			} else {
				msgs[i] = model.NewAssistantMessage(fmt.Sprintf("assistant-%d", i))
			}
		}
		for _, active := range []bool{false, true} {
			b.Run(fmt.Sprintf("n=%d/active=%t", size, active), func(b *testing.B) {
				mdl := &benchSteerModel{streamDeltas: 0, withTool: false}
				svc := inmemory.NewSessionService()
				defer svc.Close()
				r := NewRunner(
					"bench-hist",
					llmagent.New(
						"agent",
						llmagent.WithModel(mdl),
						llmagent.WithInterruptOnUserMessage(active),
					),
					WithSessionService(svc),
				)
				defer r.Close()
				ctx := context.Background()
				input := model.NewUserMessage("latest")

				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					ch, err := r.Run(
						ctx,
						"user",
						fmt.Sprintf("hist-%d", i),
						input,
						agent.WithMessages(msgs),
					)
					if err != nil {
						b.Fatal(err)
					}
					for range ch {
					}
				}
			})
		}
	}
}
