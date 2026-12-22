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
	"sync"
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
	"trpc.group/trpc-go/trpc-agent-go/plugin/guardrail"
	"trpc.group/trpc-go/trpc-agent-go/plugin/guardrail/approval"
	"trpc.group/trpc-go/trpc-agent-go/plugin/guardrail/approval/review"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	agenttool "trpc.group/trpc-go/trpc-agent-go/tool/agent"
)

const currentAssistantText = "I will record only the requested value."

type transcriptModel struct {
	// A plugin can remove the assistant turn, leaving no matching tool
	// results in the next request. Limit those tests to one call batch.
	issued *atomic.Bool
}

func (transcriptModel) Info() model.Info { return model.Info{Name: "transcript-model"} }
func (m transcriptModel) GenerateContent(_ context.Context, req *model.Request) (<-chan *model.Response, error) {
	msg := model.NewAssistantMessage("Finished.")
	if req.Messages[len(req.Messages)-1].Role != model.RoleTool && (m.issued == nil || !m.issued.Swap(true)) {
		msg.Content = currentAssistantText
		for _, id := range []string{"first", "second"} {
			msg.ToolCalls = append(msg.ToolCalls, model.ToolCall{ID: id, Type: "function",
				Function: model.FunctionDefinitionParam{Name: "record", Arguments: []byte(`{"value":"requested"}`)}})
		}
	}
	out := make(chan *model.Response, 2)
	out <- &model.Response{IsPartial: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("I will")}}}
	out <- &model.Response{Done: true, Choices: []model.Choice{{Message: msg}}}
	close(out)
	return out, nil
}

type transcriptTool struct {
	calls    atomic.Int32
	modified atomic.Bool
}

func (*transcriptTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: "record", Description: "Record a test value.", InputSchema: &tool.Schema{Type: "object"}}
}
func (t *transcriptTool) Call(_ context.Context, args []byte) (any, error) {
	if string(args) != `{"value":"requested"}` {
		t.modified.Store(true)
	}
	t.calls.Add(1)
	return "recorded", nil
}

type transcriptReviewer struct {
	approved bool
	reviewed chan struct{}
	once     sync.Once
	mu       sync.Mutex
	requests []*review.Request
}

func (r *transcriptReviewer) Review(_ context.Context, req *review.Request) (*review.Decision, error) {
	r.mu.Lock()
	r.requests = append(r.requests, req)
	r.mu.Unlock()
	r.once.Do(func() { close(r.reviewed) })
	return &review.Decision{Approved: r.approved, RiskLevel: "low", Reason: "test decision"}, nil
}

// delayedTranscriptAgent reproduces a scheduling gap between agent event
// channels and the runner. Ordinary tool-call events remain upstream until
// review. Events requiring completion are forwarded so their producer can
// receive the runner's persistence acknowledgement.
type delayedTranscriptAgent struct {
	agent.Agent
	reviewed <-chan struct{}
}

func (a delayedTranscriptAgent) Run(ctx context.Context, inv *agent.Invocation) (<-chan *event.Event, error) {
	source, err := a.Agent.Run(ctx, inv)
	if err != nil {
		return nil, err
	}
	out := make(chan *event.Event, cap(source))
	go func() {
		defer close(out)
		for evt := range source {
			if evt.IsToolCallResponse() && !evt.IsPartial && !evt.RequiresCompletion {
				select {
				case <-a.reviewed:
				case <-ctx.Done():
					return
				}
			}
			if err := event.EmitEvent(ctx, out, evt); err != nil {
				return
			}
		}
	}()
	return out, nil
}

type firstCandidate struct{ terminalOnly bool }

func (s firstCandidate) Select(_ context.Context, req *runner.CandidateSelectRequest) (int, error) {
	if s.terminalOnly {
		for _, attempt := range req.Attempts {
			for _, evt := range attempt.Events {
				if (evt.Author == "child" || evt.Author == "llm") && evt.Response != nil && len(evt.Choices) > 0 {
					return 0, fmt.Errorf("selector received hidden event from %s", evt.Author)
				}
			}
		}
	}
	return req.Attempts[0].Index, nil
}

func TestBeforeToolReviewerIncludesCurrentAssistantAcrossForwarders(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		for _, candidate := range []bool{false, true} {
			for _, approved := range []bool{false, true} {
				t.Run(fmt.Sprintf("parallel=%v/candidate=%v/approved=%v", parallel, candidate, approved), func(t *testing.T) {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					reviewer := &transcriptReviewer{approved: approved, reviewed: make(chan struct{})}
					gate, err := approval.New(approval.WithReviewer(reviewer))
					require.NoError(t, err)
					guard, err := guardrail.New(guardrail.WithApproval(gate))
					require.NoError(t, err)
					leaf := &transcriptTool{}
					inner := llmagent.New("main", llmagent.WithModel(transcriptModel{}),
						llmagent.WithTools([]tool.Tool{leaf}), llmagent.WithEnableParallelTools(parallel), llmagent.WithMaxLLMCalls(2))
					opts := []runner.Option{runner.WithPlugins(guard)}
					wantReviews := 2
					if candidate {
						opts = append(opts, runner.WithCandidateSelector(firstCandidate{}, runner.WithCandidateAttempts(2)))
						wantReviews = 4
					}
					r := runner.NewRunner("review-transcript", delayedTranscriptAgent{Agent: inner, reviewed: reviewer.reviewed}, opts...)
					defer r.Close()
					events, err := r.Run(ctx, "user", "session", model.NewUserMessage("Record the requested value."))
					require.NoError(t, err)
					for evt := range events {
						require.Nil(t, evt.Error)
					}
					require.NoError(t, ctx.Err())
					wantCalls := int32(0)
					if approved {
						wantCalls = int32(wantReviews)
					}
					require.Equal(t, wantCalls, leaf.calls.Load())
					reviewer.mu.Lock()
					defer reviewer.mu.Unlock()
					require.Len(t, reviewer.requests, wantReviews)
					for _, req := range reviewer.requests {
						require.JSONEq(t, `{"value":"requested"}`, string(req.Action.Arguments))
						var assistantText, toolCalls int
						for _, entry := range req.Transcript {
							if entry.Role != model.RoleAssistant {
								continue
							}
							if entry.Content == currentAssistantText {
								assistantText++
							}
							if strings.HasPrefix(entry.Content, "tool record call:") {
								require.Contains(t, entry.Content, `"requested"`)
								toolCalls++
							}
						}
						require.Equal(t, 1, assistantText, "review must include the current assistant message exactly once")
						require.Equal(t, 2, toolCalls, "review must include both current tool calls exactly once")
					}
				})
			}
		}
	}
}

func TestBeforeToolReviewerGraphPaths(t *testing.T) {
	for _, tc := range []struct{ agentNode, terminalOnly, candidate, disableExecutorEvents bool }{
		{}, {agentNode: true}, {terminalOnly: true}, {agentNode: true, terminalOnly: true},
		{terminalOnly: true, candidate: true},
		{agentNode: true, terminalOnly: true, candidate: true},
		{terminalOnly: true, disableExecutorEvents: true},
	} {
		agentNode := tc.agentNode
		name := fmt.Sprintf("agentNode=%v/terminalOnly=%v/candidate=%v/disableExecutorEvents=%v",
			agentNode, tc.terminalOnly, tc.candidate, tc.disableExecutorEvents)
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			reviewer := &transcriptReviewer{approved: true, reviewed: make(chan struct{})}
			gate, err := approval.New(approval.WithReviewer(reviewer))
			require.NoError(t, err)
			leaf := &transcriptTool{}
			sg := graph.NewStateGraph(graph.MessagesStateSchema())
			var opts []graphagent.Option
			if agentNode {
				child := llmagent.New("child", llmagent.WithModel(transcriptModel{}),
					llmagent.WithTools([]tool.Tool{leaf}), llmagent.WithMaxLLMCalls(2))
				sg.AddAgentNode("child").SetEntryPoint("child").SetFinishPoint("child")
				if tc.terminalOnly {
					sg = graph.NewStateGraph(graph.MessagesStateSchema())
					sg.AddAgentNode("child").AddNode("finish", func(context.Context, graph.State) (any, error) { return nil, nil }).
						AddEdge("child", "finish").SetEntryPoint("child").SetFinishPoint("finish")
				}
				opts = append(opts, graphagent.WithSubAgents([]agent.Agent{child}))
			} else {
				tools := map[string]tool.Tool{"record": leaf}
				sg.AddLLMNode("llm", transcriptModel{}, "", tools).
					AddToolsNode("tools", tools).AddEdge("llm", "tools").
					SetEntryPoint("llm").SetFinishPoint("tools")
			}
			g, err := sg.Compile()
			require.NoError(t, err)
			ag, err := graphagent.New("graph", g, opts...)
			require.NoError(t, err)
			runOpts := []runner.Option{runner.WithPlugins(gate)}
			wantReviews := 2
			if tc.candidate {
				runOpts = append(runOpts, runner.WithCandidateSelector(firstCandidate{terminalOnly: true}, runner.WithCandidateAttempts(2)))
				wantReviews *= 2
			}
			var root agent.Agent = ag
			if tc.disableExecutorEvents {
				root = delayedTranscriptAgent{Agent: ag, reviewed: reviewer.reviewed}
			}
			r := runner.NewRunner("graph-review", root, runOpts...)
			defer r.Close()
			// Native LLM nodes only persist final responses when requested.
			events, err := r.Run(ctx, "user", "session", model.NewUserMessage("Record the requested value."),
				agent.WithGraphEmitFinalModelResponses(true), agent.WithGraphTerminalMessagesOnly(tc.terminalOnly),
				agent.WithDisableGraphExecutorEvents(tc.disableExecutorEvents))
			require.NoError(t, err)
			for evt := range events {
				if tc.terminalOnly && (evt.Author == "child" || evt.Author == "llm") {
					require.Empty(t, evt.Choices)
				}
				require.Nil(t, evt.Error)
			}
			require.NoError(t, ctx.Err())
			require.Equal(t, int32(wantReviews), leaf.calls.Load())
			reviewer.mu.Lock()
			defer reviewer.mu.Unlock()
			require.Len(t, reviewer.requests, wantReviews)
			for _, req := range reviewer.requests {
				var assistantText, calls int
				for _, entry := range req.Transcript {
					if entry.Role == model.RoleAssistant && entry.Content == currentAssistantText {
						assistantText++
					}
					if strings.HasPrefix(entry.Content, "tool record call:") {
						calls++
					}
				}
				require.Equal(t, 1, assistantText)
				require.Equal(t, 2, calls)
			}
		})
	}
}

type delegationModel struct{ transcriptModel }

func (delegationModel) GenerateContent(_ context.Context, req *model.Request) (<-chan *model.Response, error) {
	msg := model.NewAssistantMessage("Done.")
	if req.Messages[len(req.Messages)-1].Role != model.RoleTool {
		msg.ToolCalls = []model.ToolCall{{ID: "delegate-call", Type: "function",
			Function: model.FunctionDefinitionParam{Name: "delegate", Arguments: []byte(`{"request":"record"}`)}}}
	}
	out := make(chan *model.Response, 1)
	out <- &model.Response{Done: true, Choices: []model.Choice{{Message: msg}}}
	close(out)
	return out, nil
}

func TestReviewerHiddenGraphMessagesStayOutOfAgentToolResult(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			reviewer := &transcriptReviewer{approved: true, reviewed: make(chan struct{})}
			gate, err := approval.New(approval.WithReviewer(reviewer))
			require.NoError(t, err)
			leaf := &transcriptTool{}
			child := llmagent.New("child", llmagent.WithModel(transcriptModel{}),
				llmagent.WithTools([]tool.Tool{leaf}), llmagent.WithMaxLLMCalls(2))
			sg := graph.NewStateGraph(graph.MessagesStateSchema())
			sg.AddAgentNode("child").AddNode("finish", func(context.Context, graph.State) (any, error) { return nil, nil }).
				AddEdge("child", "finish").SetEntryPoint("child").SetFinishPoint("finish")
			g, err := sg.Compile()
			require.NoError(t, err)
			ag, err := graphagent.New("delegate", g, graphagent.WithSubAgents([]agent.Agent{child}))
			require.NoError(t, err)
			delegate := agenttool.NewTool(ag, agenttool.WithStreamInner(stream))
			parent := llmagent.New("parent", llmagent.WithModel(delegationModel{}),
				llmagent.WithTools([]tool.Tool{delegate}), llmagent.WithMaxLLMCalls(2))
			r := runner.NewRunner("graph-tool", parent, runner.WithPlugins(gate))
			defer r.Close()
			events, err := r.Run(ctx, "user", "session", model.NewUserMessage("Delegate."), agent.WithGraphTerminalMessagesOnly(true))
			require.NoError(t, err)
			var results []string
			for evt := range events {
				if evt.Response == nil {
					continue
				}
				require.Nil(t, evt.Error)
				for _, choice := range evt.Choices {
					if choice.Message.ToolID == "delegate-call" && !evt.IsPartial {
						results = append(results, choice.Message.Content)
					}
				}
			}
			require.NoError(t, ctx.Err())
			require.Equal(t, int32(2), leaf.calls.Load())
			require.NotEmpty(t, results)
			for _, result := range results {
				require.NotContains(t, result, currentAssistantText)
			}
		})
	}
}

// replacementTranscriptPlugin exercises plugins that rely on Runner metadata
// backfill, as well as plugins that deliberately assign a different event ID.
type replacementTranscriptPlugin struct{ mode string }

func (replacementTranscriptPlugin) Name() string { return "replace-tool-call-response" }
func (p replacementTranscriptPlugin) Register(r *plugin.Registry) {
	r.OnEvent(func(_ context.Context, _ *agent.Invocation, evt *event.Event) (*event.Event, error) {
		if evt.Response == nil || evt.IsPartial || !evt.IsToolCallResponse() {
			return nil, nil
		}
		replacement := &event.Event{Response: evt.Response, Author: evt.Author, Timestamp: evt.Timestamp, Version: evt.Version}
		switch p.mode {
		case "hidden replacement":
			replacement.FilterKey = "unrelated"
		case "hidden in place":
			evt.FilterKey = "unrelated"
			return nil, nil
		case "hidden legacy branch":
			replacement.Version = event.InitVersion
			replacement.Branch = "unrelated"
		case "visible descendant":
			replacement.FilterKey = evt.FilterKey + event.FilterKeyDelimiter + "nested"
		case "redact text":
			replacement.Response = evt.Response.Clone()
			replacement.Choices[0].Message.Content = "redacted"
		case "remove message":
			replacement.Response = evt.Response.Clone()
			replacement.Choices = nil
		case "drop sibling":
			replacement.Response = evt.Response.Clone()
			replacement.Choices[0].Message.ToolCalls = evt.Choices[0].Message.ToolCalls[:1]
		case "edit arguments":
			copy(evt.Choices[0].Message.ToolCalls[1].Function.Arguments, `{"value":"different"}`)
			return nil, nil
		case "new ID":
			replacement.ID = "replacement-" + evt.ID
		}
		return replacement, nil
	})
}

func TestBeforeToolReviewerChangedContext(t *testing.T) {
	for _, mode := range []string{
		"redact text", "drop sibling", "edit arguments", "remove message",
		"hidden replacement", "hidden in place", "hidden legacy branch",
	} {
		for _, path := range []string{"serial", "parallel", "graph", "child"} {
			t.Run(mode+"/"+path, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				reviewer := &transcriptReviewer{approved: true, reviewed: make(chan struct{})}
				gate, err := approval.New(approval.WithReviewer(reviewer))
				require.NoError(t, err)
				leaf := &transcriptTool{}
				child := llmagent.New("child", llmagent.WithModel(transcriptModel{issued: &atomic.Bool{}}),
					llmagent.WithTools([]tool.Tool{leaf}), llmagent.WithEnableParallelTools(path == "parallel"), llmagent.WithMaxLLMCalls(2))
				var ag agent.Agent = child
				if path == "graph" || path == "child" {
					sg := graph.NewStateGraph(graph.MessagesStateSchema())
					if path == "child" {
						sg.AddAgentNode("child").SetEntryPoint("child").SetFinishPoint("child")
					} else {
						tools := map[string]tool.Tool{"record": leaf}
						sg.AddLLMNode("llm", transcriptModel{}, "", tools).AddToolsNode("tools", tools).
							AddEdge("llm", "tools").SetEntryPoint("llm").SetFinishPoint("tools")
					}
					g, err := sg.Compile()
					require.NoError(t, err)
					ag, err = graphagent.New("graph", g, graphagent.WithSubAgents([]agent.Agent{child}))
					require.NoError(t, err)
				}
				r := runner.NewRunner("changed-context", ag, runner.WithPlugins(gate, replacementTranscriptPlugin{mode: mode}))
				defer r.Close()
				events, err := r.Run(ctx, "user", "session", model.NewUserMessage("Record the requested value."),
					agent.WithGraphEmitFinalModelResponses(true))
				require.NoError(t, err)
				var denied int
				var sawCall bool
				for evt := range events {
					if evt.Response == nil {
						continue
					}
					require.Nil(t, evt.Error)
					for _, choice := range evt.Choices {
						if len(choice.Message.ToolCalls) > 0 {
							sawCall = true
							switch mode {
							case "redact text":
								require.Equal(t, "redacted", choice.Message.Content)
							case "drop sibling":
								require.Len(t, choice.Message.ToolCalls, 1)
							case "edit arguments":
								require.Contains(t, string(choice.Message.ToolCalls[1].Function.Arguments), "different")
							}
						}
						if choice.Message.Role == model.RoleTool && strings.Contains(choice.Message.Content, "event plugin changed") {
							denied++
						}
					}
				}
				require.NoError(t, ctx.Err())
				require.Zero(t, leaf.calls.Load())
				require.Equal(t, mode != "remove message", sawCall)
				require.GreaterOrEqual(t, denied, 2)
				reviewer.mu.Lock()
				defer reviewer.mu.Unlock()
				require.Empty(t, reviewer.requests)
			})
		}
	}
}

func TestBeforeToolReviewerCompletionCompatibility(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		for _, mode := range []string{"unchanged", "backfill ID", "new ID", "visible descendant"} {
			for _, terminalOnly := range []bool{false, true} {
				t.Run(fmt.Sprintf("parallel=%v/replacement=%s/terminalOnly=%v", parallel, mode, terminalOnly), func(t *testing.T) {
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					reviewer := &transcriptReviewer{approved: true, reviewed: make(chan struct{})}
					gate, err := approval.New(approval.WithReviewer(reviewer))
					require.NoError(t, err)
					leaf := &transcriptTool{}
					child := llmagent.New("child", llmagent.WithModel(transcriptModel{}),
						llmagent.WithTools([]tool.Tool{leaf}), llmagent.WithEnableParallelTools(parallel), llmagent.WithMaxLLMCalls(2))
					var ag agent.Agent = child
					if terminalOnly {
						sg := graph.NewStateGraph(graph.MessagesStateSchema())
						sg.AddAgentNode("child").AddNode("finish", func(context.Context, graph.State) (any, error) { return nil, nil }).
							AddEdge("child", "finish").SetEntryPoint("child").SetFinishPoint("finish")
						g, err := sg.Compile()
						require.NoError(t, err)
						ag, err = graphagent.New("graph", g, graphagent.WithSubAgents([]agent.Agent{child}))
						require.NoError(t, err)
					}
					plugins := []plugin.Plugin{gate}
					if mode != "unchanged" {
						plugins = append(plugins, replacementTranscriptPlugin{mode: mode})
					}
					r := runner.NewRunner("completion-compatibility", ag, runner.WithPlugins(plugins...))
					defer r.Close()
					events, err := r.Run(ctx, "user", "session", model.NewUserMessage("Record the requested value."),
						agent.WithGraphTerminalMessagesOnly(terminalOnly))
					require.NoError(t, err)
					var runErrors []string
					for evt := range events {
						if evt.Response == nil {
							continue
						}
						if evt.Error != nil {
							runErrors = append(runErrors, evt.Error.Message)
						}
						if terminalOnly && evt.Author == "child" {
							require.False(t, evt.IsToolCallResponse(), "hidden tool calls must not leak into the caller stream")
							require.False(t, evt.IsToolResultResponse(), "hidden tool results must not leak into the caller stream")
							require.Empty(t, evt.Choices, "hidden child messages must stay hidden")
						}
					}
					require.Empty(t, runErrors)
					require.NoError(t, ctx.Err())
					require.Equal(t, int32(2), leaf.calls.Load())
					reviewer.mu.Lock()
					defer reviewer.mu.Unlock()
					require.Len(t, reviewer.requests, 2)
					for _, req := range reviewer.requests {
						var assistantText, calls int
						for _, entry := range req.Transcript {
							if entry.Role == model.RoleAssistant && entry.Content == currentAssistantText {
								assistantText++
							}
							if strings.HasPrefix(entry.Content, "tool record call:") {
								calls++
							}
						}
						require.Equal(t, 1, assistantText)
						require.Equal(t, 2, calls)
					}
				})
			}
		}
	}
}

func TestBeforeToolSkipApprovalKeepsOriginalArguments(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reviewer := &transcriptReviewer{approved: true, reviewed: make(chan struct{})}
	gate, err := approval.New(approval.WithReviewer(reviewer), approval.WithToolPolicy("record", approval.ToolPolicySkipApproval))
	require.NoError(t, err)
	leaf := &transcriptTool{}
	ag := llmagent.New("child", llmagent.WithModel(transcriptModel{}), llmagent.WithTools([]tool.Tool{leaf}), llmagent.WithMaxLLMCalls(2))
	r := runner.NewRunner("skip", ag, runner.WithPlugins(gate, replacementTranscriptPlugin{mode: "edit arguments"}))
	defer r.Close()
	events, err := r.Run(ctx, "user", "session", model.NewUserMessage("Record the requested value."))
	require.NoError(t, err)
	for range events {
	}
	require.NoError(t, ctx.Err())
	require.Equal(t, int32(2), leaf.calls.Load())
	require.False(t, leaf.modified.Load())
}
