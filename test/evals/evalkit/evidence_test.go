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
	"errors"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/agent/trace"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/scripted"
)

func TestCollectorSplitsSequentialRuns(t *testing.T) {
	collector, err := NewCollector("split")
	if err != nil {
		t.Fatal(err)
	}
	collector.CaptureRequests(true)
	ag := llmagent.New("split-agent", llmagent.WithModel(
		scripted.New("split-model", scripted.Reply("one"), scripted.Reply("two"))))
	sessions := sessioninmemory.NewSessionService()
	defer func() { _ = sessions.Close() }()
	r := runner.NewRunner("split-app", ag, runner.WithSessionService(sessions))
	defer func() { _ = r.Close() }()

	for _, requestID := range []string{"req-1", "req-2"} {
		events, err := r.Run(context.Background(), "u", "s", model.NewUserMessage("hi"),
			append(collector.RunOptions(), agent.WithRequestID(requestID))...)
		if err != nil {
			t.Fatalf("run %s: %v", requestID, err)
		}
		collector.AttachStream(Consume(events))
	}

	snap := collector.Snapshot()
	if len(snap.Runs) != 2 {
		t.Fatalf("runs = %d, want 2 (%+v)", len(snap.Runs), snap.Runs)
	}
	for i, want := range []string{"req-1", "req-2"} {
		run := snap.Runs[i]
		if run.RequestID != want || run.CompletionCount != 1 || run.Requests != 1 {
			t.Fatalf("run %d = %+v, want requestID=%s completions=1 requests=1", i, run, want)
		}
		if run.Caller == nil || run.Caller.CompletionCount != 1 || run.Caller.Terminal != TerminalCompleted {
			t.Fatalf("run %d caller summary = %+v", i, run.Caller)
		}
	}
	if snap.CompletionCount != 2 {
		t.Fatalf("merged completion count = %d, want 2", snap.CompletionCount)
	}
}

func TestTraceWithoutResultKeepsToolOpen(t *testing.T) {
	cases := []struct {
		name       string
		result     any
		errText    string
		wantClosed bool
	}{
		{name: "trace only", wantClosed: false},
		{name: "trace with result", result: "ok", wantClosed: false},
		{name: "trace with error", errText: "boom", wantClosed: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			collector, err := NewCollector("tool-trace")
			if err != nil {
				t.Fatal(err)
			}
			_, _ = collector.onEvent(context.Background(), nil, &event.Event{
				InvocationID: "inv-1",
				Response: &model.Response{
					Done: false,
					Choices: []model.Choice{{Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{{
							ID:       "call-1",
							Type:     "function",
							Function: model.FunctionDefinitionParam{Name: "lookup"},
						}},
					}}},
				},
			})
			completion := &event.Event{
				RequestID: "req-1",
				Response: &model.Response{
					Object: model.ObjectTypeRunnerCompletion,
					Done:   true,
				},
				ExecutionTrace: &trace.Trace{
					Status: trace.TraceStatusCompleted,
					Steps: []trace.Step{{
						StepID: "step-1",
						Tools: []trace.Tool{{
							ID:     "call-1",
							Name:   "lookup",
							Result: tc.result,
							Error:  tc.errText,
						}},
					}},
				},
			}
			if err := collector.afterRun(context.Background(), &plugin.AfterRunArgs{
				CompletionEvent: completion,
			}); err != nil {
				t.Fatal(err)
			}
			snap := collector.Snapshot()
			if snap.TrajectoryComplete != tc.wantClosed {
				t.Fatalf("TrajectoryComplete = %v, want %v", snap.TrajectoryComplete, tc.wantClosed)
			}
			var record *ToolCallRecord
			for i := range snap.ToolCalls {
				if snap.ToolCalls[i].CallID == "call-1" {
					record = &snap.ToolCalls[i]
				}
			}
			if record == nil {
				t.Fatal("tool call record missing")
			}
			if record.ResultObserved != tc.wantClosed {
				t.Fatalf("ResultObserved = %v, want %v", record.ResultObserved, tc.wantClosed)
			}
			wantTrace := tc.result != nil || tc.errText != ""
			if record.ResultObservedFromTrace != wantTrace {
				t.Fatalf("ResultObservedFromTrace = %v, want %v", record.ResultObservedFromTrace, wantTrace)
			}
		})
	}
}

func TestToolResultEventClosesCallWithCompleteTrace(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		late, matches bool
	}{
		{name: "delivered", content: `{"code":"INV-42"}`, matches: true},
		{name: "empty"},
		{name: "different", content: "WRONG"},
		{name: "empty after trace", late: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := toolResultSnapshot(t, tc.content, tc.late)
			if len(snap.ToolCalls) != 1 {
				t.Fatalf("expected one call, got %+v", snap.ToolCalls)
			}
			call := snap.ToolCalls[0]
			if !call.ResultObserved || call.ResultObservedFromTrace || call.Result != tc.content {
				t.Fatalf("expected observed content %q, got %+v", tc.content, call)
			}
			if !tc.late && !snap.TrajectoryComplete {
				t.Fatal("an empty result event still closes the call")
			}
			got := AssertToolCalled(&snap, ToolMatcher{Name: "lookup", ResultContains: "INV-42"})
			if got.Passed != tc.matches {
				t.Fatalf("result match = %t, want %t", got.Passed, tc.matches)
			}
		})
	}
}

func toolResultSnapshot(t *testing.T, content string, late bool) TraceSnapshot {
	t.Helper()
	collector, err := NewCollector("tool-event-result")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = collector.onEvent(t.Context(), nil, &event.Event{
		InvocationID: "inv-1",
		RequestID:    "req-1",
		Response: &model.Response{
			Done: false,
			Choices: []model.Choice{{Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:       "call-1",
					Type:     "function",
					Function: model.FunctionDefinitionParam{Name: "lookup"},
				}},
			}}},
		},
	})
	result := &event.Event{
		InvocationID: "inv-1",
		RequestID:    "req-1",
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{Message: model.Message{
				Role:    model.RoleTool,
				ToolID:  "call-1",
				Content: content,
			}}},
		},
	}
	if !late {
		_, _ = collector.onEvent(t.Context(), nil, result)
	}
	completion := &event.Event{
		RequestID: "req-1",
		Response: &model.Response{
			Object: model.ObjectTypeRunnerCompletion,
			Done:   true,
		},
		ExecutionTrace: &trace.Trace{
			Status: trace.TraceStatusCompleted,
			Steps: []trace.Step{{
				StepID: "step-1",
				Tools: []trace.Tool{{
					ID:     "call-1",
					Name:   "lookup",
					Result: "INV-42",
				}},
			}},
		},
	}
	if err := collector.afterRun(t.Context(), &plugin.AfterRunArgs{
		CompletionEvent: completion,
	}); err != nil {
		t.Fatal(err)
	}
	if late {
		_, _ = collector.onEvent(t.Context(), nil, result)
	}
	return collector.Snapshot()
}

func TestRequestAssertionsUseStructuredEvidence(t *testing.T) {
	secret := "SECRET-TOKEN"
	structured := TraceSnapshot{
		Requests: []RequestRecord{{
			Messages: []model.Message{{Role: model.RoleUser, Content: secret}},
		}},
		ProjectedRequests:          []string{`{"truncated":true}`},
		ProjectedRequestsTruncated: true,
	}
	if got := AssertRequestExcludes(&structured, -1, secret); got.Passed {
		t.Fatal("structured evidence contains the secret; assertion must fail")
	}
	if got := AssertRequestsComplete(&structured); !got.Passed {
		t.Fatalf("structured evidence is complete despite display truncation: %+v", got)
	}

	clean := structured
	clean.Requests = []RequestRecord{{Messages: []model.Message{{Role: model.RoleUser, Content: "harmless"}}}}
	if got := AssertRequestExcludes(&clean, -1, secret); !got.Passed {
		t.Fatalf("structured evidence is complete and clean: %+v", got)
	}
	if got := AssertRequestExcludesEverywhere(&clean, secret); !got.Passed {
		t.Fatalf("everywhere assertion must pass on clean structured evidence: %+v", got)
	}

	truncatedOnly := TraceSnapshot{
		ProjectedRequests:          []string{`{"truncated":true}`},
		ProjectedRequestsTruncated: true,
	}
	if got := AssertRequestExcludes(&truncatedOnly, -1, secret); got.Passed {
		t.Fatal("truncated-only evidence must not be treated as a clean scan")
	}
	if got := AssertRequestExcludesEverywhere(&truncatedOnly, secret); got.Passed {
		t.Fatal("truncated-only evidence must fail the everywhere assertion")
	}
}

func TestStateDeltaUsesLastWrite(t *testing.T) {
	sess := &session.Session{
		State: session.StateMap{
			"status": []byte(`"done"`),
		},
	}
	stream := &Stream{Events: []EventRecord{
		recordEvent(0, &event.Event{
			ID:         "write-running",
			Response:   &model.Response{},
			StateDelta: map[string][]byte{"status": []byte(`"running"`)},
		}),
		recordEvent(1, &event.Event{
			ID:         "write-done",
			Response:   &model.Response{},
			StateDelta: map[string][]byte{"status": []byte(`"done"`)},
		}),
	}}
	if got := stateDeltaAssertion(stream, sess); !got.Passed {
		t.Fatalf("last write must be compared, got %+v", got)
	}
}

func TestTerminalAssertionsCheckEveryRun(t *testing.T) {
	snap := &TraceSnapshot{
		Terminal:        TerminalCompleted,
		CompletionCount: 2,
		Runs: []RunSnapshot{
			{Terminal: TerminalTimedOut, TrajectoryComplete: false},
			{Terminal: TerminalCompleted, TrajectoryComplete: true},
		},
	}
	results := terminalAssertions(CaseSpec{ID: "multi-run"}, snap)
	failed := 0
	for _, result := range results {
		if !result.Passed {
			failed++
		}
	}
	if failed < 2 {
		t.Fatalf("first run's timeout and missing trace must both fail: %+v", results)
	}
}

func TestMergeKeepsLastEmptyAnswer(t *testing.T) {
	merged := MergeSnapshots(
		TraceSnapshot{FinalAnswer: "first", FinalAuthor: "a"},
		TraceSnapshot{FinalAnswer: "", FinalAuthor: "b"},
	)
	if merged.FinalAnswer != "" || merged.FinalAuthor != "b" {
		t.Fatalf("merged answer = %q author = %q, want empty answer and last author", merged.FinalAnswer, merged.FinalAuthor)
	}
}

func TestRecordEventCapturesStateWithoutResponse(t *testing.T) {
	rec := recordEvent(0, &event.Event{
		ID:         "state-only",
		StateDelta: map[string][]byte{"k": []byte(`"v"`)},
	})
	if len(rec.StateDelta) != 1 || rec.StateDelta["k"] != `"v"` {
		t.Fatalf("state delta lost without a response: %+v", rec)
	}
	if got := stateDeltaAssertion(&Stream{Events: []EventRecord{rec}}, &session.Session{}); got.Passed {
		t.Fatal("missing state must fail instead of reporting no deltas")
	}
}

func TestRequestToolCallsClosedChecksOrder(t *testing.T) {
	snap := &TraceSnapshot{Requests: []RequestRecord{{
		Messages: []model.Message{
			{Role: model.RoleTool, ToolID: "call-1", Content: "result"},
			{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "call-1"}}},
		},
	}}}
	if got := AssertRequestToolCallsClosed(snap, 0); got.Passed {
		t.Fatalf("tool result before its call must fail: %+v", got)
	}
}

func TestSafeCheckRecoversPanic(t *testing.T) {
	results := safeCheck(func(*TraceSnapshot) []AssertionResult {
		panic("boom")
	}, &TraceSnapshot{})
	if len(results) != 1 || results[0].Passed || results[0].Name != "panic:check" {
		t.Fatalf("unexpected recovery result: %+v", results)
	}
}

func TestSafeSetupRecoversPanic(t *testing.T) {
	_, err := safeSetup(t, context.Background(), 1, func(*testing.T, context.Context, int) (*EvalCasePlan, error) {
		panic("setup boom")
	})
	var assertion *AssertionError
	if !errors.As(err, &assertion) || assertion.Assertion.Name != "panic:setup" {
		t.Fatalf("setup panic must become a failed assertion, got %v", err)
	}
}

func TestSummarizeSeparatesLayers(t *testing.T) {
	trials := []TrialResult{
		{
			Case:   CaseSpec{ID: "contract-1", Mainline: MainlineDelivery, Layer: LayerContract},
			Model:  "scripted",
			Status: StatusPassed,
			Trace:  TraceSnapshot{CaseDurationS: 0.01},
		},
		{
			Case:   CaseSpec{ID: "behavior-1", Mainline: MainlineTool, Layer: LayerBehavior},
			Model:  "live-model",
			Status: StatusPassed,
			Trace:  TraceSnapshot{CaseDurationS: 2.5},
		},
		{
			Case:   CaseSpec{ID: "behavior-2", Mainline: MainlineTool, Layer: LayerBehavior},
			Model:  "live-model",
			Status: StatusFailed,
			Trace:  TraceSnapshot{CaseDurationS: 3.5},
		},
	}
	report := Summarize("live-model", trials)
	if len(report.Layers) != 2 {
		t.Fatalf("layers = %+v, want contract and behavior", report.Layers)
	}
	byName := make(map[Layer]LayerSummary)
	for _, layer := range report.Layers {
		byName[layer.Name] = layer
	}
	if got := byName[LayerContract]; got.Passed != 1 || got.MedianDurationS != 0.01 || len(got.Models) != 1 || got.Models[0] != "scripted" {
		t.Fatalf("contract layer = %+v", got)
	}
	if got := byName[LayerBehavior]; got.Passed != 1 || got.Failed != 1 || got.MedianDurationS != 3.0 {
		t.Fatalf("behavior layer = %+v", got)
	}
	if report.Model != "mixed" {
		t.Fatalf("report model = %q, want mixed", report.Model)
	}
}

func TestCompletionHistoryAllowsGraphDedup(t *testing.T) {
	answer := "final answer"
	completion := &event.Event{
		ID: "completion",
		Response: &model.Response{
			Object: model.ObjectTypeRunnerCompletion,
			Done:   true,
			Choices: []model.Choice{{
				Message: model.NewAssistantMessage(answer),
			}},
		},
	}
	stream := &Stream{Events: []EventRecord{recordEvent(0, completion)}}
	deduped := &session.Session{Events: []event.Event{{
		ID:       "assistant-answer",
		Response: &model.Response{Choices: []model.Choice{{Message: model.NewAssistantMessage(answer)}}},
	}}}
	if got := completionHistoryAssertion(stream, deduped); !got.Passed {
		t.Fatalf("Graph-style dedup must pass: %+v", got)
	}
	duplicated := &session.Session{Events: []event.Event{
		{ID: "a1", Response: &model.Response{Choices: []model.Choice{{Message: model.NewAssistantMessage(answer)}}}},
		{ID: "a2", Response: &model.Response{Choices: []model.Choice{{Message: model.NewAssistantMessage(answer)}}}},
	}}
	if got := completionHistoryAssertion(stream, duplicated); got.Passed {
		t.Fatalf("duplicate answer must fail: %+v", got)
	}
}

func TestSafeCleanupRecoversPanic(t *testing.T) {
	err := safeCleanup(&EvalCasePlan{Cleanup: func() { panic("cleanup boom") }})
	var assertion *AssertionError
	if !errors.As(err, &assertion) || assertion.Assertion.Name != "panic:cleanup" {
		t.Fatalf("cleanup panic must become a failed assertion, got %v", err)
	}
}

func TestUnfinishedRunRecordedIncomplete(t *testing.T) {
	collector, err := NewCollector("unfinished")
	if err != nil {
		t.Fatal(err)
	}
	// First run completes.
	_, _ = collector.onEvent(context.Background(), nil, &event.Event{RequestID: "req-1", Response: &model.Response{}})
	_ = collector.afterRun(context.Background(), &plugin.AfterRunArgs{
		CompletionEvent: completionEventFor("req-1"),
	})
	// Second run starts but never completes.
	_, _ = collector.onEvent(context.Background(), nil, &event.Event{RequestID: "req-2", Response: &model.Response{}})
	snap := collector.Snapshot()
	if len(snap.Runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(snap.Runs))
	}
	if snap.Runs[1].Terminal != TerminalIncomplete {
		t.Fatalf("unfinished run terminal = %s, want incomplete", snap.Runs[1].Terminal)
	}
	two := 2
	spec := CaseSpec{ID: "unfinished", ExpectedRuns: &two}
	results := terminalAssertions(spec, &snap)
	failed := false
	for _, result := range results {
		if !result.Passed {
			failed = true
		}
	}
	if !failed {
		t.Fatalf("unfinished run must fail terminal assertions: %+v", results)
	}
}

func TestSameToolIDAcrossRunsIsolated(t *testing.T) {
	collector, err := NewCollector("tool-runs")
	if err != nil {
		t.Fatal(err)
	}
	toolCall := func(requestID string) *event.Event {
		return &event.Event{
			RequestID:    requestID,
			InvocationID: "inv-" + requestID,
			Response: &model.Response{
				Done: false,
				Choices: []model.Choice{{Message: model.Message{
					Role:      model.RoleAssistant,
					ToolCalls: []model.ToolCall{{ID: "call-1", Function: model.FunctionDefinitionParam{Name: "lookup"}}},
				}}},
			},
		}
	}
	toolResult := func(requestID string) *event.Event {
		return &event.Event{
			RequestID:    requestID,
			InvocationID: "inv-" + requestID,
			Response: &model.Response{
				Done: false,
				Choices: []model.Choice{{Message: model.Message{
					Role: model.RoleTool, ToolID: "call-1", ToolName: "lookup", Content: "ok",
				}}},
			},
		}
	}
	_, _ = collector.onEvent(context.Background(), nil, toolCall("r1"))
	_, _ = collector.onEvent(context.Background(), nil, toolResult("r1"))
	_ = collector.afterRun(context.Background(), &plugin.AfterRunArgs{
		CompletionEvent: completionEventFor("r1"),
	})
	_, _ = collector.onEvent(context.Background(), nil, toolCall("r2"))
	_ = collector.afterRun(context.Background(), &plugin.AfterRunArgs{
		CompletionEvent: completionEventFor("r2"),
	})
	snap := collector.Snapshot()
	if len(snap.ToolCalls) != 2 {
		t.Fatalf("tool calls = %+v, want one record per run", snap.ToolCalls)
	}
	if !snap.Runs[0].TrajectoryComplete {
		t.Fatal("first run must complete its tool call")
	}
	if snap.Runs[1].TrajectoryComplete {
		t.Fatal("second run must not borrow the first run's result")
	}
}

func TestTrialStatsCountsSkippedAsPlanned(t *testing.T) {
	stats := buildTrialStats([]TrialResult{
		{Trial: 1, Status: StatusPassed},
		{Trial: 1, Status: StatusSkippedCapability},
	})
	if stats.Correctness.Mean != 0.5 {
		t.Fatalf("correctness = %v, want skipped counted as planned", stats.Correctness.Mean)
	}
}

func completionEventFor(requestID string) *event.Event {
	return &event.Event{
		RequestID: requestID,
		Response: &model.Response{
			Object: model.ObjectTypeRunnerCompletion,
			Done:   true,
		},
		ExecutionTrace: &trace.Trace{Status: trace.TraceStatusCompleted},
	}
}

func TestStreamContentExcludesToolText(t *testing.T) {
	stream := &Stream{Events: []EventRecord{
		recordEvent(0, &event.Event{Response: &model.Response{
			Done:    true,
			Choices: []model.Choice{{Message: model.NewAssistantMessage("final answer")}},
		}}),
		recordEvent(1, &event.Event{Response: &model.Response{
			Done: false,
			Choices: []model.Choice{{Message: model.Message{
				Role: model.RoleTool, ToolID: "call-1", Content: "tool payload",
			}}},
		}}),
	}}
	if got := stream.Content(); got != "final answer" {
		t.Fatalf("content = %q, want only assistant output", got)
	}
}

func TestMergeOffsetsRequestRunIndex(t *testing.T) {
	merged := MergeSnapshots(
		TraceSnapshot{Requests: []RequestRecord{{RunIndex: 0, Messages: []model.Message{{Content: "first"}}}}},
		TraceSnapshot{Requests: []RequestRecord{{RunIndex: 0, Messages: []model.Message{{Content: "second"}}}}},
	)
	if got := merged.Requests[1].RunIndex; got != 1 {
		t.Fatalf("second request run index = %d, want 1", got)
	}
}

func TestCaptureRequestsFreezesMultimodalText(t *testing.T) {
	collector, err := NewCollector("freeze")
	if err != nil {
		t.Fatal(err)
	}
	collector.CaptureRequests(true)
	text := "original"
	req := &model.Request{Messages: []model.Message{{
		Role:         model.RoleUser,
		ContentParts: []model.ContentPart{{Type: "text", Text: &text}},
	}}}
	if _, err := collector.beforeModel(context.Background(), &model.BeforeModelArgs{Request: req}); err != nil {
		t.Fatal(err)
	}
	text = "mutated"
	snap := collector.Snapshot()
	if len(snap.Requests) != 1 || len(snap.Requests[0].Messages) != 1 {
		t.Fatalf("unexpected requests: %+v", snap.Requests)
	}
	part := snap.Requests[0].Messages[0].ContentParts[0]
	if part.Text == nil || *part.Text != "original" {
		t.Fatalf("captured text = %v, want frozen original", part.Text)
	}
}
