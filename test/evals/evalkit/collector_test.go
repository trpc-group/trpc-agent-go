//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package evalkit

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/trace"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// Tool-call responses are emitted with Done=false by the OpenAI adapter. The
// collector must still count them as decision steps.
func TestCollectorCountsToolCallStepWithDoneFalse(t *testing.T) {
	c, err := NewCollector("tool_step")
	if err != nil {
		t.Fatal(err)
	}
	toolEvent := &event.Event{
		InvocationID: "inv-1",
		Author:       "assistant",
		Response: &model.Response{
			ID:        "resp-1",
			Done:      false,
			IsPartial: false,
			Choices: []model.Choice{{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{{
						ID: "call-1",
						Function: model.FunctionDefinitionParam{
							Name:      "calculator",
							Arguments: []byte(`{"a":6,"b":7}`),
						},
					}},
				},
			}},
		},
	}
	if _, err := c.onEvent(context.Background(), nil, toolEvent); err != nil {
		t.Fatal(err)
	}
	// Non-tool Done=false event must NOT be counted as a decision step.
	intermediateEvent := &event.Event{
		InvocationID: "inv-1",
		Author:       "assistant",
		Response: &model.Response{
			ID:        "resp-mid",
			Done:      false,
			IsPartial: false,
			Choices: []model.Choice{{
				Message: model.Message{Role: model.RoleAssistant, Content: "thinking..."},
			}},
		},
	}
	if _, err := c.onEvent(context.Background(), nil, intermediateEvent); err != nil {
		t.Fatal(err)
	}
	finalEvent := &event.Event{
		InvocationID: "inv-1",
		Author:       "assistant",
		Response: &model.Response{
			ID:   "resp-2",
			Done: true,
			Choices: []model.Choice{{
				Message: model.Message{Role: model.RoleAssistant, Content: "13"},
			}},
		},
	}
	if _, err := c.onEvent(context.Background(), nil, finalEvent); err != nil {
		t.Fatal(err)
	}
	resultEvent := &event.Event{
		InvocationID: "inv-1",
		Author:       "tool",
		Response: &model.Response{
			ID:   "resp-3",
			Done: false,
			Choices: []model.Choice{{
				Message: model.Message{Role: model.RoleTool, ToolID: "call-1", ToolName: "calculator", Content: "13"},
			}},
		},
	}
	if _, err := c.onEvent(context.Background(), nil, resultEvent); err != nil {
		t.Fatal(err)
	}

	emptyDone := &event.Event{
		InvocationID: "inv-1",
		Response: &model.Response{
			ID:   "resp-empty",
			Done: true,
			Choices: []model.Choice{{
				Message: model.Message{Role: model.RoleAssistant},
			}},
		},
	}
	if _, err := c.onEvent(context.Background(), nil, emptyDone); err != nil {
		t.Fatal(err)
	}

	snap := c.Snapshot()
	if snap.RootSteps != 2 {
		t.Fatalf("root steps = %d, want 2", snap.RootSteps)
	}
	if snap.RootToolCalls != 1 {
		t.Fatalf("root tool calls = %d, want 1", snap.RootToolCalls)
	}
	if snap.FinalAnswer != "13" {
		t.Fatalf("final answer = %q, want 13", snap.FinalAnswer)
	}
	if got := snap.ToolCalls[0].Result; got != "13" {
		t.Fatalf("tool result = %q, want 13", got)
	}
}

func TestCollectorIsolatesMultiTurnEmptyFinalAnswer(t *testing.T) {
	c, err := NewCollector("multiturn")
	if err != nil {
		t.Fatal(err)
	}
	// Turn 1 produces an answer.
	if _, err := c.onEvent(context.Background(), nil, &event.Event{
		InvocationID: "inv-1",
		Author:       "agent",
		Response: &model.Response{
			ID:      "r1",
			Done:    true,
			Choices: []model.Choice{{Message: model.Message{Role: model.RoleAssistant, Content: "turn-1-ok"}}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.afterRun(context.Background(), &plugin.AfterRunArgs{
		CompletionEvent: &event.Event{ExecutionTrace: &trace.Trace{Status: trace.TraceStatusCompleted}},
	}); err != nil {
		t.Fatal(err)
	}
	// Turn 2 completes with empty text; Snapshot.FinalAnswer must NOT inherit Turn 1.
	if err := c.afterRun(context.Background(), &plugin.AfterRunArgs{
		CompletionEvent: &event.Event{ExecutionTrace: &trace.Trace{Status: trace.TraceStatusCompleted}},
	}); err != nil {
		t.Fatal(err)
	}
	snap := c.Snapshot()
	if len(snap.Turns) != 2 {
		t.Fatalf("turns = %d, want 2", len(snap.Turns))
	}
	if snap.Turns[0].FinalAnswer != "turn-1-ok" {
		t.Fatalf("turn 1 answer = %q", snap.Turns[0].FinalAnswer)
	}
	if snap.FinalAnswer != "" {
		t.Fatalf("final answer leaked from turn 1: %q", snap.FinalAnswer)
	}
}

func TestCollectorPreservesToolArrivalOrderNotCallIDSort(t *testing.T) {
	c, err := NewCollector("order")
	if err != nil {
		t.Fatal(err)
	}
	evt := &event.Event{
		InvocationID: "inv-1",
		Author:       "agent",
		Response: &model.Response{
			ID:   "r1",
			Done: false,
			Choices: []model.Choice{{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{
						{ID: "call-zzz", Function: model.FunctionDefinitionParam{Name: "first_tool"}},
						{ID: "call-aaa", Function: model.FunctionDefinitionParam{Name: "second_tool"}},
					},
				},
			}},
		},
	}
	if _, err := c.onEvent(context.Background(), nil, evt); err != nil {
		t.Fatal(err)
	}
	snap := c.Snapshot()
	if len(snap.ToolCalls) != 2 {
		t.Fatalf("tool calls = %d, want 2", len(snap.ToolCalls))
	}
	if snap.ToolCalls[0].Name != "first_tool" || snap.ToolCalls[1].Name != "second_tool" {
		t.Fatalf("tool order corrupted: got [%s, %s]", snap.ToolCalls[0].Name, snap.ToolCalls[1].Name)
	}
}

func TestCollectorSafeRequestTruncationKeepsValidJSON(t *testing.T) {
	c, err := NewCollector("large_req")
	if err != nil {
		t.Fatal(err)
	}
	c.CaptureRequests(true)
	huge := strings.Repeat("日志内容-payload-", 40000)
	if _, err := c.beforeModel(context.Background(), &model.BeforeModelArgs{
		Request: &model.Request{
			StructuredOutput: &model.StructuredOutput{Type: model.StructuredOutputJSONSchema},
			Tools:            map[string]tool.Tool{"read_only": nil},
			Messages: []model.Message{
				{Role: model.RoleSystem, Content: "sys"},
				{Role: model.RoleTool, ToolID: "call-1", Content: huge + "TAIL_SENTINEL"},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	snap := c.Snapshot()
	if !snap.ProjectedRequestsTruncated {
		t.Fatal("expected ProjectedRequestsTruncated=true")
	}
	if !snap.ResponseFormatSeen {
		t.Fatal("expected ResponseFormatSeen=true")
	}
	if got := AssertToolVisibleInRequest(&snap, 0, "read_only", true); !got.Passed {
		t.Fatalf("expected read_only visible: %+v", got)
	}
	if got := AssertToolVisibleInRequest(&snap, 0, "write_only", false); !got.Passed {
		t.Fatalf("expected write_only absent: %+v", got)
	}
	if len(snap.ProjectedRequests) != 1 {
		t.Fatalf("requests = %d, want 1", len(snap.ProjectedRequests))
	}
	var decoded []model.Message
	if err := json.Unmarshal([]byte(snap.ProjectedRequests[0]), &decoded); err != nil {
		t.Fatalf("truncated request must remain valid JSON: %v", err)
	}
	if len(decoded) != 2 || !strings.Contains(decoded[1].Content, "TAIL_SENTINEL") {
		t.Fatalf("tail sentinel should survive head/tail trim; got %d msgs", len(decoded))
	}
}

func TestCollectorAnonymousToolClosesInAfterRun(t *testing.T) {
	c, err := NewCollector("anon")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.onEvent(context.Background(), nil, &event.Event{
		InvocationID: "inv-1",
		Author:       "agent",
		Response: &model.Response{
			ID:   "r1",
			Done: false,
			Choices: []model.Choice{{Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:       "",
					Function: model.FunctionDefinitionParam{Name: "lookup"},
				}},
			}}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.afterRun(context.Background(), &plugin.AfterRunArgs{
		CompletionEvent: &event.Event{ExecutionTrace: &trace.Trace{
			Status: trace.TraceStatusCompleted,
			Steps: []trace.Step{{
				StepID: "s1",
				Tools:  []trace.Tool{{ID: "", Name: "lookup", Result: "ok"}},
			}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	snap := c.Snapshot()
	if snap.TrajectoryComplete {
		t.Fatal("a trace-only tool result must not mark the trajectory complete")
	}
	if len(snap.ToolCalls) != 1 || snap.RootToolCalls != 1 {
		t.Fatalf("expected 1 deduplicated tool call, got len=%d root=%d", len(snap.ToolCalls), snap.RootToolCalls)
	}
	if snap.ToolCalls[0].ResultObserved || !snap.ToolCalls[0].ResultObservedFromTrace {
		t.Fatalf("trace-only result evidence = %+v", snap.ToolCalls[0])
	}
}

func TestAssertToolResultRequiresObservedEvent(t *testing.T) {
	snap := &TraceSnapshot{ToolCalls: []ToolCallRecord{{
		CallID:    "c1",
		Name:      "lookup_order",
		Result:    "INV-42",
		StepIndex: 1,
	}}}
	if got := AssertToolCalled(snap, ToolMatcher{Name: "lookup_order", ResultContains: "INV-42"}); got.Passed {
		t.Fatal("a trace-only result must not satisfy a result assertion")
	}
	snap.ToolCalls[0].ResultObserved = true
	if got := AssertToolCalled(snap, ToolMatcher{Name: "lookup_order", ResultContains: "INV-42"}); !got.Passed {
		t.Fatalf("an event-observed result must satisfy the assertion: %+v", got)
	}
}

func TestAssertNumericAndToolCalled(t *testing.T) {
	snap := &TraceSnapshot{
		FinalAnswer: "the answer is 113",
		ToolCalls: []ToolCallRecord{{
			CallID:         "c1",
			Name:           "lookup_order",
			Arguments:      `{"order_id":"ORD-99","limit":5}`,
			Result:         `{"code":"INV-42","total":741.83}`,
			ResultObserved: true,
			StepIndex:      1,
		}},
	}
	if got := AssertNumericAnswer(snap, 13); got.Passed {
		t.Fatal("113 must not satisfy 13")
	}
	snap.FinalAnswer = "6+7=13"
	if got := AssertNumericAnswer(snap, 13); !got.Passed {
		t.Fatal("13 must satisfy exactly 13")
	}
	snap.FinalAnswer = "100 is wrong. My final answer is 99."
	if got := AssertNumericAnswer(snap, 100); got.Passed {
		t.Fatal("an explicitly wrong 100 followed by final 99 must fail")
	}
	if got := AssertExactNumericAnswer(snap, 100); got.Passed {
		t.Fatal("exact numeric assertion must reject prose")
	}
	snap.FinalAnswer = " 100 "
	if got := AssertExactNumericAnswer(snap, 100); !got.Passed {
		t.Fatal("exact numeric assertion must accept a bare number")
	}
	for _, wrong := range []string{".100", "100.", "100.0", "0100"} {
		snap.FinalAnswer = wrong
		if got := AssertExactNumericAnswer(snap, 100); got.Passed {
			t.Fatalf("exact numeric assertion must reject %q", wrong)
		}
	}
	if got := AssertToolCalled(snap, ToolMatcher{
		Name:           "lookup_order",
		Step:           1,
		ArgsContains:   map[string]any{"order_id": "ORD-99", "limit": 5},
		ResultContains: "INV-42",
	}); !got.Passed {
		t.Fatalf("expected matching tool call: %+v", got)
	}
	if got := AssertToolCalled(snap, ToolMatcher{
		Name:         "lookup_order",
		ArgsContains: map[string]any{"order_id": "WRONG"},
	}); got.Passed {
		t.Fatal("mismatched tool arg must fail")
	}

	snap.FinalAnswer = "```json\n{\"city\":\"Shanghai\"}\n```"
	if got := AssertStrictJSON(snap, nil); got.Passed {
		t.Fatal("AssertStrictJSON must reject markdown fences")
	}
	snap.FinalAnswer = `{"city":"Shanghai"}`
	if got := AssertStrictJSON(snap, nil); !got.Passed {
		t.Fatalf("AssertStrictJSON should accept bare JSON: %+v", got)
	}
}

func TestTrajectoryRequiresEveryToolResult(t *testing.T) {
	c, err := NewCollector("pending")
	if err != nil {
		t.Fatal(err)
	}
	call := &event.Event{
		InvocationID: "inv-1",
		Response: &model.Response{
			ID:   "resp-1",
			Done: false,
			Choices: []model.Choice{{Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:       "call-1",
					Function: model.FunctionDefinitionParam{Name: "large_log"},
				}},
			}}},
		},
	}
	if _, err := c.onEvent(context.Background(), nil, call); err != nil {
		t.Fatal(err)
	}
	if err := c.afterRun(context.Background(), &plugin.AfterRunArgs{
		CompletionEvent: &event.Event{ExecutionTrace: &trace.Trace{Status: trace.TraceStatusCompleted}},
	}); err != nil {
		t.Fatal(err)
	}
	if c.Snapshot().TrajectoryComplete {
		t.Fatal("a tool call without a result must not be complete")
	}

	result := &event.Event{
		InvocationID: "inv-1",
		Response: &model.Response{
			ID:   "resp-2",
			Done: false,
			Choices: []model.Choice{{Message: model.Message{
				Role: model.RoleTool, ToolID: "call-1", ToolName: "large_log", Content: "",
			}}},
		},
	}
	if _, err := c.onEvent(context.Background(), nil, result); err != nil {
		t.Fatal(err)
	}
	if !c.Snapshot().TrajectoryComplete {
		t.Fatal("an empty but present tool result must close the call")
	}
}

func TestOrphanToolResultFailsTrajectory(t *testing.T) {
	c, err := NewCollector("orphan")
	if err != nil {
		t.Fatal(err)
	}
	result := &event.Event{
		InvocationID: "inv-1",
		Response: &model.Response{
			ID:   "resp-1",
			Done: false,
			Choices: []model.Choice{{Message: model.Message{
				Role: model.RoleTool, ToolID: "missing", Content: "x",
			}}},
		},
	}
	if _, err := c.onEvent(context.Background(), nil, result); err != nil {
		t.Fatal(err)
	}
	if err := c.afterRun(context.Background(), &plugin.AfterRunArgs{
		CompletionEvent: &event.Event{ExecutionTrace: &trace.Trace{Status: trace.TraceStatusCompleted}},
	}); err != nil {
		t.Fatal(err)
	}
	if c.Snapshot().TrajectoryComplete {
		t.Fatal("an orphan tool result must fail trajectory completeness")
	}
}

func TestTTFTPairsWithModelRequest(t *testing.T) {
	c, err := NewCollector("ttft")
	if err != nil {
		t.Fatal(err)
	}
	user := &event.Event{
		InvocationID: "inv-1",
		Response: &model.Response{
			Choices: []model.Choice{{Message: model.Message{Role: model.RoleUser, Content: "hello"}}},
		},
	}
	if _, err := c.onEvent(context.Background(), nil, user); err != nil {
		t.Fatal(err)
	}
	if c.Snapshot().TTFTObserved {
		t.Fatal("a user event must not be treated as the first token")
	}
	if _, err := c.beforeModel(context.Background(), &model.BeforeModelArgs{
		Request: &model.Request{Messages: []model.Message{{Role: model.RoleUser, Content: "hello"}}},
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	assistant := &event.Event{
		InvocationID: "inv-1",
		Response: &model.Response{
			IsPartial: true,
			Choices:   []model.Choice{{Delta: model.Message{Role: model.RoleAssistant, Content: "hi"}}},
		},
	}
	if _, err := c.onEvent(context.Background(), nil, assistant); err != nil {
		t.Fatal(err)
	}
	snap := c.Snapshot()
	if !snap.TTFTObserved || snap.TTFTMs < 0 {
		t.Fatalf("ttft observed=%v ms=%d, want observed and non-negative", snap.TTFTObserved, snap.TTFTMs)
	}
}

func TestCollectorNestedTraceOnlyToolCompletesTrajectory(t *testing.T) {
	t.Run("nested_closed_in_trace_passes", func(t *testing.T) {
		c, err := NewCollector("team-nested")
		if err != nil {
			t.Fatal(err)
		}
		// Outer coordinator invokes member tool and receives its outer result.
		_, _ = c.onEvent(context.Background(), nil, &event.Event{
			InvocationID: "root-inv",
			RequestID:    "req-1",
			Author:       "team_coordinator",
			Response: &model.Response{
				Choices: []model.Choice{{Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{{
						ID:       "call-member",
						Type:     "function",
						Function: model.FunctionDefinitionParam{Name: "solution_designer"},
					}},
				}}},
			},
		})
		_, _ = c.onEvent(context.Background(), nil, &event.Event{
			InvocationID: "root-inv",
			RequestID:    "req-1",
			Author:       "team_coordinator",
			Response: &model.Response{
				Choices: []model.Choice{{Message: model.NewToolMessage("call-member", "solution_designer", `{"code":"SPEC-1"}`)}},
			},
		})
		// ExecutionTrace also includes the member's internal tool call (never emitted to outer stream).
		completion := &event.Event{
			RequestID: "req-1",
			Response:  &model.Response{Object: model.ObjectTypeRunnerCompletion, Done: true},
			ExecutionTrace: &trace.Trace{
				RootInvocationID: "root-inv",
				Status:           trace.TraceStatusCompleted,
				Steps: []trace.Step{
					{
						StepID:       "s1",
						InvocationID: "root-inv",
						NodeID:       "team_coordinator",
						Tools:        []trace.Tool{{ID: "call-member", Name: "solution_designer", Result: `{"code":"SPEC-1"}`}},
					},
					{
						StepID:             "s2",
						InvocationID:       "member-inv",
						ParentInvocationID: "root-inv",
						NodeID:             "team_coordinator/solution_designer",
						Tools:              []trace.Tool{{ID: "call-inner", Name: "fetch_arch_spec", Result: `{"code":"SPEC-1"}`}},
					},
				},
			},
		}
		if err := c.afterRun(context.Background(), &plugin.AfterRunArgs{CompletionEvent: completion}); err != nil {
			t.Fatal(err)
		}
		snap := c.Snapshot()
		if !snap.TrajectoryComplete {
			t.Fatalf("TrajectoryComplete = false, want true for nested StreamInner=false tool: %+v", snap.ToolCalls)
		}
		if len(snap.Runs) != 1 || !snap.Runs[0].TrajectoryComplete {
			t.Fatalf("RunSnapshot TrajectoryComplete = false: %+v", snap.Runs)
		}
		var inner *ToolCallRecord
		for i := range snap.ToolCalls {
			if snap.ToolCalls[i].Name == "fetch_arch_spec" {
				inner = &snap.ToolCalls[i]
			}
		}
		if inner == nil || !inner.TraceOnly || inner.ResultObserved || !inner.ResultObservedFromTrace {
			t.Fatalf("inner tool record = %+v, want TraceOnly=true ResultObserved=false ResultObservedFromTrace=true", inner)
		}
	})

	t.Run("nested_without_trace_result_fails", func(t *testing.T) {
		c, err := NewCollector("team-nested-open")
		if err != nil {
			t.Fatal(err)
		}
		completion := &event.Event{
			RequestID: "req-1",
			Response:  &model.Response{Object: model.ObjectTypeRunnerCompletion, Done: true},
			ExecutionTrace: &trace.Trace{
				RootInvocationID: "root-inv",
				Status:           trace.TraceStatusCompleted,
				Steps: []trace.Step{{
					StepID:             "s2",
					InvocationID:       "member-inv",
					ParentInvocationID: "root-inv",
					NodeID:             "team_coordinator/solution_designer",
					Tools:              []trace.Tool{{ID: "call-inner", Name: "fetch_arch_spec"}},
				}},
			},
		}
		if err := c.afterRun(context.Background(), &plugin.AfterRunArgs{CompletionEvent: completion}); err != nil {
			t.Fatal(err)
		}
		if c.Snapshot().TrajectoryComplete {
			t.Fatal("nested trace-only tool with no result or error must fail TrajectoryComplete")
		}
	})

	t.Run("root_trace_only_tool_still_fails", func(t *testing.T) {
		c, err := NewCollector("root-trace-only")
		if err != nil {
			t.Fatal(err)
		}
		completion := &event.Event{
			RequestID: "req-1",
			Response:  &model.Response{Object: model.ObjectTypeRunnerCompletion, Done: true},
			ExecutionTrace: &trace.Trace{
				RootInvocationID: "root-inv",
				Status:           trace.TraceStatusCompleted,
				Steps: []trace.Step{{
					StepID:       "s1",
					InvocationID: "root-inv",
					NodeID:       "root_agent",
					Tools:        []trace.Tool{{ID: "call-root", Name: "lookup", Result: "ok"}},
				}},
			},
		}
		if err := c.afterRun(context.Background(), &plugin.AfterRunArgs{CompletionEvent: completion}); err != nil {
			t.Fatal(err)
		}
		if c.Snapshot().TrajectoryComplete {
			t.Fatal("root tool call missing from outer event stream must fail TrajectoryComplete")
		}
	})
}
