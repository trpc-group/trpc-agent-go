//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package approval_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/graphagent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/graph"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/plugin/guardrail/approval"
	"trpc.group/trpc-go/trpc-agent-go/plugin/guardrail/approval/review"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type reusedIDModel struct {
	round            atomic.Int32
	firstBatchDenied atomic.Int32
}

func (*reusedIDModel) Info() model.Info { return model.Info{Name: "reused-id-model"} }

func (m *reusedIDModel) GenerateContent(_ context.Context, req *model.Request) (<-chan *model.Response, error) {
	round := m.round.Add(1)
	// The next model request contains the tool results even when a graph
	// suppresses executor events on the runner's output stream.
	if round == 2 {
		for _, msg := range req.Messages {
			if msg.Role == model.RoleTool && strings.Contains(msg.Content, "event plugin changed") {
				m.firstBatchDenied.Add(1)
			}
		}
	}
	msg := model.NewAssistantMessage("Finished.")
	// Providers without call IDs can produce the same synthesized IDs and
	// arguments in successive responses of one invocation.
	if round <= 2 {
		msg.Content = currentAssistantText
		for _, id := range []string{"auto_call_0", "auto_call_1"} {
			msg.ToolCalls = append(msg.ToolCalls, model.ToolCall{ID: id, Type: "function",
				Function: model.FunctionDefinitionParam{Name: "record", Arguments: []byte(`{"value":"requested"}`)}})
		}
	}
	out := make(chan *model.Response, 1)
	out <- &model.Response{Done: true, Choices: []model.Choice{{Message: msg}}}
	close(out)
	return out, nil
}

type redactFirstResponse struct{ redacted atomic.Bool }

func (*redactFirstResponse) Name() string { return "redact-first-response" }

func (p *redactFirstResponse) Register(r *plugin.Registry) {
	r.OnEvent(func(_ context.Context, _ *agent.Invocation, evt *event.Event) (*event.Event, error) {
		if evt.IsToolCallResponse() && !evt.IsPartial && !p.redacted.Swap(true) {
			evt.Choices[0].Message.Content = "redacted"
		}
		return nil, nil
	})
}

func TestBeforeToolReviewerReusedToolCallIDs(t *testing.T) {
	for _, path := range []string{"llm", "graph", "graph without executor events"} {
		for _, parallel := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/parallel=%v", path, parallel), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				reviewer := &transcriptReviewer{approved: true, reviewed: make(chan struct{})}
				gate, err := approval.New(approval.WithReviewer(reviewer))
				require.NoError(t, err)
				leaf := &transcriptTool{}
				llm := &reusedIDModel{}
				var ag agent.Agent
				if path == "llm" {
					ag = llmagent.New("worker", llmagent.WithModel(llm),
						llmagent.WithTools([]tool.Tool{leaf}), llmagent.WithEnableParallelTools(parallel), llmagent.WithMaxLLMCalls(3))
				} else {
					tools := map[string]tool.Tool{"record": leaf}
					sg := graph.NewStateGraph(graph.MessagesStateSchema())
					sg.AddLLMNode("llm", llm, "", tools).
						AddToolsNode("tools", tools, graph.WithEnableParallelTools(parallel)).
						AddToolsConditionalEdges("llm", "tools", graph.End).
						AddEdge("tools", "llm").SetEntryPoint("llm")
					g, err := sg.Compile()
					require.NoError(t, err)
					ag, err = graphagent.New("worker", g)
					require.NoError(t, err)
				}
				r := runner.NewRunner("reused-ids", ag, runner.WithPlugins(gate, &redactFirstResponse{}))
				defer r.Close()
				events, err := r.Run(ctx, "user", "session", model.NewUserMessage("Record the requested value."),
					agent.WithGraphEmitFinalModelResponses(true),
					agent.WithDisableGraphExecutorEvents(path == "graph without executor events"))
				require.NoError(t, err)
				for evt := range events {
					if evt.Response != nil {
						require.Nil(t, evt.Error)
					}
				}
				require.NoError(t, ctx.Err())
				require.Equal(t, int32(2), llm.firstBatchDenied.Load(), "both calls in the first response should be denied")
				require.Equal(t, int32(2), leaf.calls.Load())
				reviewer.mu.Lock()
				defer reviewer.mu.Unlock()
				require.Len(t, reviewer.requests, 2)
				for _, req := range reviewer.requests {
					require.Contains(t, req.Transcript, review.TranscriptEntry{Role: model.RoleAssistant, Content: currentAssistantText},
						"only the second response has unredacted assistant text")
				}
			})
		}
	}
}
