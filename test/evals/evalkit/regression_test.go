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
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/trace"
	"trpc.group/trpc-go/trpc-agent-go/evaluation"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/evalset"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/graph"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestCallerStreamsStayBoundToTheirRuns(t *testing.T) {
	collector, err := NewCollector("stream-binding")
	if err != nil {
		t.Fatal(err)
	}
	// Run 1: the caller observed an empty stream.
	_, _ = collector.onEvent(context.Background(), nil, &event.Event{
		RequestID: "req-1",
		Response:  &model.Response{Choices: []model.Choice{{Message: model.NewAssistantMessage("one")}}},
	})
	collector.AttachStream(&Stream{})
	if err := collector.afterRun(context.Background(), &plugin.AfterRunArgs{
		CompletionEvent: completionEventFor("req-1"),
	}); err != nil {
		t.Fatal(err)
	}

	// Run 2: the caller observed a normal completion.
	_, _ = collector.onEvent(context.Background(), nil, &event.Event{
		RequestID: "req-2",
		Response: &model.Response{
			Object:  model.ObjectTypeRunnerCompletion,
			Done:    true,
			Choices: []model.Choice{{Message: model.NewAssistantMessage("two")}},
		},
	})
	collector.AttachStream(&Stream{Events: []EventRecord{
		recordEvent(0, &event.Event{
			RequestID: "req-2",
			Response: &model.Response{
				Object:  model.ObjectTypeRunnerCompletion,
				Done:    true,
				Choices: []model.Choice{{Message: model.NewAssistantMessage("two")}},
			},
		}),
	}})
	if err := collector.afterRun(context.Background(), &plugin.AfterRunArgs{
		CompletionEvent: completionEventFor("req-2"),
	}); err != nil {
		t.Fatal(err)
	}

	snap := collector.Snapshot()
	if len(snap.Runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(snap.Runs))
	}
	if snap.Runs[0].Caller == nil || snap.Runs[0].Caller.CompletionCount != 0 {
		t.Fatalf("first run caller = %+v, want the empty stream", snap.Runs[0].Caller)
	}
	if snap.Runs[1].Caller == nil || snap.Runs[1].Caller.CompletionCount != 1 {
		t.Fatalf("second run caller = %+v, want one completion", snap.Runs[1].Caller)
	}
	failed := false
	for _, result := range terminalAssertions(CaseSpec{ID: "stream-binding"}, &snap) {
		if !result.Passed {
			failed = true
		}
	}
	if !failed {
		t.Fatalf("the first run's missing completion must fail: %+v", terminalAssertions(CaseSpec{ID: "stream-binding"}, &snap))
	}
}

func TestCallerDeliveryAssertions(t *testing.T) {
	completion := func(id string) EventRecord {
		return recordEvent(0, &event.Event{
			ID:        id,
			RequestID: "req-1",
			Response: &model.Response{
				Object:  model.ObjectTypeRunnerCompletion,
				Done:    true,
				Choices: []model.Choice{{Message: model.NewAssistantMessage("answer")}},
			},
		})
	}
	drainErr := &Stream{
		Events:   []EventRecord{completion("c1")},
		DrainErr: context.DeadlineExceeded,
	}

	cases := []struct {
		name   string
		caller *CallerSummary
		passed bool
	}{
		{
			name:   "missing completion",
			caller: summarizeStream(&Stream{}),
			passed: false,
		},
		{
			name: "duplicate completion",
			caller: summarizeStream(&Stream{Events: []EventRecord{
				completion("c1"),
				completion("c2"),
			}}),
			passed: false,
		},
		{
			name:   "completion but channel not closed",
			caller: summarizeStream(drainErr),
			passed: false,
		},
		{
			name:   "one completion and clean close",
			caller: summarizeStream(&Stream{Events: []EventRecord{completion("c1")}}),
			passed: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := &TraceSnapshot{
				Terminal: TerminalCompleted,
				Runs: []RunSnapshot{{
					Terminal:           TerminalCompleted,
					TrajectoryComplete: true,
					Caller:             tc.caller,
				}},
			}
			passed := true
			for _, result := range terminalAssertions(CaseSpec{ID: "caller"}, snap) {
				if !result.Passed {
					passed = false
				}
			}
			if passed != tc.passed {
				t.Fatalf("passed = %v, want %v (%+v)", passed, tc.passed, terminalAssertions(CaseSpec{ID: "caller"}, snap))
			}
		})
	}
	if got := summarizeStream(drainErr); got.Terminal != TerminalTimedOut || got.DrainErr == "" {
		t.Fatalf("deadline drain must be timed_out: %+v", got)
	}
}

func TestEvaluateTrialKeepsTimeoutAuthoritative(t *testing.T) {
	spec := CaseSpec{ID: "timeout"}
	snap := &TraceSnapshot{CallerDrainErr: context.DeadlineExceeded.Error()}
	status, _, _ := evaluateTrial(t.Context(), spec, nil, nil, snap, nil)
	if status != StatusTimeout {
		t.Fatalf("drain error status = %s, want timeout", status)
	}
	expired, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	status, _, _ = evaluateTrial(expired, spec, nil, nil, &TraceSnapshot{}, nil)
	if status != StatusTimeout {
		t.Fatalf("ctx deadline status = %s, want timeout", status)
	}
	status, _, _ = evaluateTrial(t.Context(), spec, Failf("assertion", "boom"), nil, &TraceSnapshot{}, nil)
	if status != StatusFailed {
		t.Fatalf("assertion status = %s, want failed", status)
	}
}

func TestBeforeModelStartsRunAndClearsRequestID(t *testing.T) {
	collector, err := NewCollector("before-model-runs")
	if err != nil {
		t.Fatal(err)
	}
	collector.CaptureRequests(true)
	request := func(requestID string) context.Context {
		inv := agent.NewInvocation(agent.WithInvocationRunOptions(agent.RunOptions{RequestID: requestID}))
		return agent.NewInvocationContext(context.Background(), inv)
	}
	args := &model.BeforeModelArgs{Request: &model.Request{
		Messages: []model.Message{model.NewUserMessage("hi")},
	}}

	if _, err := collector.beforeModel(request("req-1"), args); err != nil {
		t.Fatal(err)
	}
	if err := collector.afterRun(context.Background(), &plugin.AfterRunArgs{
		CompletionEvent: completionEventFor("req-1"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := collector.beforeModel(request("req-2"), args); err != nil {
		t.Fatal(err)
	}
	snap := collector.Snapshot()
	if len(snap.Runs) != 2 {
		t.Fatalf("runs = %d, want 2 (%+v)", len(snap.Runs), snap.Runs)
	}
	second := snap.Runs[1]
	if second.Terminal != TerminalIncomplete || second.RequestID != "req-2" || second.Requests != 1 {
		t.Fatalf("interrupted second run = %+v", second)
	}
	results := terminalAssertions(CaseSpec{ID: "before-model-runs"}, &snap)
	failed := false
	for _, result := range results {
		if !result.Passed {
			failed = true
		}
	}
	if !failed {
		t.Fatalf("an interrupted run must fail without ExpectedRuns: %+v", results)
	}
}

func TestRequestResultMustFollowCall(t *testing.T) {
	call := model.Message{
		Role:      model.RoleAssistant,
		ToolCalls: []model.ToolCall{{ID: "call-1", Function: model.FunctionDefinitionParam{Name: "lookup"}}},
	}
	result := model.Message{Role: model.RoleTool, ToolID: "call-1", Content: "ok"}
	record := ToolCallRecord{CallID: "call-1", RunIndex: 0, CallRequest: 1, CallOccurrence: 1}

	beforeCall := []RequestRecord{{
		RunIndex: 0,
		Index:    0,
		Messages: []model.Message{result},
	}}
	if RequestsContainToolResult(beforeCall, record, "") {
		t.Fatal("a result captured before the call must not count")
	}

	multiturn := []RequestRecord{{
		RunIndex: 0,
		Index:    1,
		Messages: []model.Message{result, call},
	}}
	record.CallRequest = 2
	if RequestsContainToolResult(multiturn, record, "") {
		t.Fatal("an old result before the replayed call must not count")
	}

	closed := []RequestRecord{{
		RunIndex: 0,
		Index:    1,
		Messages: []model.Message{call, result},
	}}
	record.CallRequest = 1
	if !RequestsContainToolResult(closed, record, "") {
		t.Fatal("a result after the call must count")
	}

	second := ToolCallRecord{CallID: "call-1", RunIndex: 0, CallRequest: 1, CallOccurrence: 2}
	oldPair := []RequestRecord{{
		RunIndex: 0,
		Index:    1,
		Messages: []model.Message{call, result},
	}}
	if RequestsContainToolResult(oldPair, second, "") {
		t.Fatal("the first call/result pair must not prove the second occurrence")
	}
	twoCalls := []RequestRecord{{
		RunIndex: 0,
		Index:    1,
		Messages: []model.Message{call, result, call},
	}}
	if RequestsContainToolResult(twoCalls, second, "") {
		t.Fatal("an open second occurrence must not be closed by the first result")
	}
	secondClosed := []RequestRecord{{
		RunIndex: 0,
		Index:    1,
		Messages: []model.Message{call, result, call, result},
	}}
	if !RequestsContainToolResult(secondClosed, second, "") {
		t.Fatal("the second occurrence needs its own later result")
	}

	// The first call of a new run may reuse an ID already in the model's history.
	reused := ToolCallRecord{Name: "lookup", CallID: "call-1", RunIndex: 1, TurnIndex: 2, CallRequest: 3, CallOccurrence: 1}
	requests := []RequestRecord{
		{RunIndex: 1, Turn: 2, Index: 2, Messages: []model.Message{call, result}},
		{RunIndex: 1, Turn: 2, Index: 3, Messages: []model.Message{call, result, call}},
	}
	if RequestsContainToolResult(requests, reused, "") {
		t.Fatal("the previous turn's result must not close the new call")
	}
	requests[1].Messages = append(requests[1].Messages, result)
	if !RequestsContainToolResult(requests, reused, "") {
		t.Fatal("the new call's own result must count even when its ID is reused")
	}
	requests[1].Turn++
	if RequestsContainToolResult(requests, reused, "") {
		t.Fatal("a later turn must not prove delivery in the original turn")
	}
}

func TestToolIDReuseKeepsTraceResultsSeparate(t *testing.T) {
	collector, err := NewCollector("reuse-id")
	if err != nil {
		t.Fatal(err)
	}
	callEvent := func(args string) *event.Event {
		return &event.Event{RequestID: "req-1", InvocationID: "inv-1",
			Response: &model.Response{Done: false, Choices: []model.Choice{{Message: model.Message{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:       "call-x",
					Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte(args)},
				}},
			}}}}}
	}
	resultEvent := &event.Event{RequestID: "req-1", InvocationID: "inv-1",
		Response: &model.Response{Done: false, Choices: []model.Choice{{Message: model.Message{
			Role: model.RoleTool, ToolID: "call-x", ToolName: "lookup", Content: "old",
		}}}}}
	_, _ = collector.onEvent(context.Background(), nil, callEvent(`{"n":1}`))
	_, _ = collector.onEvent(context.Background(), nil, resultEvent)
	_, _ = collector.onEvent(context.Background(), nil, callEvent(`{"n":2}`))

	if err := collector.afterRun(context.Background(), &plugin.AfterRunArgs{
		CompletionEvent: &event.Event{
			RequestID: "req-1",
			Response:  &model.Response{Object: model.ObjectTypeRunnerCompletion, Done: true},
			ExecutionTrace: &trace.Trace{
				Status: trace.TraceStatusCompleted,
				Steps: []trace.Step{{
					StepID: "step-1",
					Tools: []trace.Tool{
						{ID: "call-x", Name: "lookup", Arguments: map[string]any{"n": 1}, Result: "old"},
						{ID: "call-x", Name: "lookup", Arguments: map[string]any{"n": 2}},
					},
				}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	snap := collector.Snapshot()
	if len(snap.ToolCalls) != 2 {
		t.Fatalf("tool calls = %+v, want two occurrences", snap.ToolCalls)
	}
	if !snap.ToolCalls[0].ResultObserved || snap.ToolCalls[0].Result != "old" {
		t.Fatalf("first occurrence = %+v", snap.ToolCalls[0])
	}
	if snap.ToolCalls[1].ResultObserved {
		t.Fatalf("second occurrence must not inherit the first result: %+v", snap.ToolCalls[1])
	}
	if snap.Runs[0].TrajectoryComplete {
		t.Fatal("an unreturned second call must fail the trajectory check")
	}
}

func TestRequestToolCallsClosedRequiresNewResult(t *testing.T) {
	snap := &TraceSnapshot{Requests: []RequestRecord{{
		Messages: []model.Message{
			{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "call-1"}}},
			{Role: model.RoleTool, ToolID: "call-1", Content: "first"},
			{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "call-1"}}},
		},
	}}}
	if got := AssertRequestToolCallsClosed(snap, 0); got.Passed {
		t.Fatalf("a reused ID without a new result must fail: %+v", got)
	}

	parallel := &TraceSnapshot{Requests: []RequestRecord{{
		Messages: []model.Message{
			{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "a"}, {ID: "b"}}},
			{Role: model.RoleTool, ToolID: "b", Content: "second"},
			{Role: model.RoleTool, ToolID: "a", Content: "first"},
		},
	}}}
	if got := AssertRequestToolCallsClosed(parallel, 0); !got.Passed {
		t.Fatalf("out-of-order parallel results are legal: %+v", got)
	}
}

func TestToolResultIdentityScopesLateResults(t *testing.T) {
	call := func(requestID string) *event.Event {
		return &event.Event{RequestID: requestID, InvocationID: "inv-" + requestID,
			Response: &model.Response{Done: false, Choices: []model.Choice{{Message: model.Message{
				Role:      model.RoleAssistant,
				ToolCalls: []model.ToolCall{{ID: "call-1", Function: model.FunctionDefinitionParam{Name: "lookup"}}},
			}}}}}
	}
	result := func(requestID string) *event.Event {
		return &event.Event{RequestID: requestID, InvocationID: "inv-" + requestID,
			Response: &model.Response{Done: false, Choices: []model.Choice{{Message: model.Message{
				Role: model.RoleTool, ToolID: "call-1", ToolName: "lookup", Content: "ok",
			}}}}}
	}
	closeRun := func(t *testing.T, collector *Collector, requestID string) {
		t.Helper()
		if err := collector.afterRun(context.Background(), &plugin.AfterRunArgs{
			CompletionEvent: completionEventFor(requestID),
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("different invocation in the same request", func(t *testing.T) {
		collector, err := NewCollector("wrong-invocation")
		if err != nil {
			t.Fatal(err)
		}
		other := result("r1")
		other.InvocationID = "sibling"
		original := call("r1")
		original.ParentInvocationID, other.ParentInvocationID = "parent", "parent"
		_, _ = collector.onEvent(t.Context(), nil, original)
		_, _ = collector.onEvent(t.Context(), nil, other)
		closeRun(t, collector, "r1")
		snap := collector.Snapshot()
		if snap.TrajectoryComplete || len(snap.ToolCalls) != 2 || snap.ToolCalls[0].ResultObserved ||
			AssertToolCalled(&snap, ToolMatcher{Name: "lookup", ResultContains: "ok"}).Passed {
			t.Fatalf("another invocation's result must not count: %+v", snap.ToolCalls)
		}
	})

	t.Run("same id in concurrent invocations", func(t *testing.T) {
		collector, err := NewCollector("concurrent-invocations")
		if err != nil {
			t.Fatal(err)
		}
		collector.CaptureRequests(true)
		capture := func(id string, messages ...model.Message) {
			t.Helper()
			inv := agent.NewInvocation(agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "r1"}))
			inv.InvocationID = id
			ctx := agent.NewInvocationContext(t.Context(), inv)
			if _, err := collector.beforeModel(ctx, &model.BeforeModelArgs{
				Request: &model.Request{Messages: messages},
			}); err != nil {
				t.Fatal(err)
			}
		}
		capture("inv-r1", model.NewUserMessage("first"))
		capture("sibling", model.NewUserMessage("second"))
		otherCall, otherResult := call("r1"), result("r1")
		otherCall.InvocationID, otherResult.InvocationID = "sibling", "sibling"
		otherResult.Choices[0].Message.Content = "other"
		for _, e := range []*event.Event{call("r1"), otherCall, otherResult, result("r1")} {
			_, _ = collector.onEvent(t.Context(), nil, e)
		}
		// Only the sibling sees its tool result in a follow-up model request.
		capture("sibling", otherCall.Choices[0].Message, otherResult.Choices[0].Message)
		closeRun(t, collector, "r1")
		snap := collector.Snapshot()
		if !snap.TrajectoryComplete || len(snap.ToolCalls) != 2 ||
			snap.ToolCalls[0].Result != "ok" || snap.ToolCalls[1].Result != "other" {
			t.Fatalf("each invocation must get its own result: %+v", snap.ToolCalls)
		}
		first, sibling := snap.ToolCalls[0], snap.ToolCalls[1]
		if first.ResultInRequest || !sibling.ResultInRequest {
			t.Errorf("feedback was delivered only to the sibling: %+v", snap.ToolCalls)
		}
		if first.CallOccurrence != 1 || sibling.CallOccurrence != 1 {
			t.Errorf("each invocation should start at occurrence 1: %+v", snap.ToolCalls)
		}
	})

	t.Run("same id in two runs", func(t *testing.T) {
		collector, err := NewCollector("same-id")
		if err != nil {
			t.Fatal(err)
		}
		for _, requestID := range []string{"r1", "r2"} {
			_, _ = collector.onEvent(context.Background(), nil, call(requestID))
			_, _ = collector.onEvent(context.Background(), nil, result(requestID))
			closeRun(t, collector, requestID)
		}
		snap := collector.Snapshot()
		if len(snap.ToolCalls) != 2 {
			t.Fatalf("tool calls = %+v, want two independent records", snap.ToolCalls)
		}
		for i, run := range snap.Runs {
			if !run.TrajectoryComplete {
				t.Fatalf("run %d must close its own call: %+v", i, run)
			}
		}
	})

	t.Run("late result cannot close another request", func(t *testing.T) {
		collector, err := NewCollector("late-result")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = collector.onEvent(context.Background(), nil, call("r1"))
		closeRun(t, collector, "r1")
		_, _ = collector.onEvent(context.Background(), nil, result("r2"))
		snap := collector.Snapshot()
		if snap.Runs[0].TrajectoryComplete {
			t.Fatal("run 1 must not be closed by a result from another request")
		}
		if len(snap.ToolCalls) != 2 {
			t.Fatalf("orphan result must be recorded separately: %+v", snap.ToolCalls)
		}
	})
}

func TestSessionAnswerCountUsesMatchingRoleAndBody(t *testing.T) {
	answer := "hi"
	stream := &Stream{Events: []EventRecord{
		recordEvent(0, &event.Event{
			ID:        "c1",
			RequestID: "req-1",
			Response: &model.Response{
				Object:  model.ObjectTypeRunnerCompletion,
				Done:    true,
				Choices: []model.Choice{{Message: model.NewAssistantMessage(answer)}},
			},
		}),
	}}
	echo := &session.Session{Events: []event.Event{
		{ID: "user", RequestID: "req-1", Response: &model.Response{
			Choices: []model.Choice{{Message: model.NewUserMessage(answer)}},
		}},
		{ID: "assistant", RequestID: "req-1", Response: &model.Response{
			Choices: []model.Choice{{Message: model.NewAssistantMessage(answer)}},
		}},
	}}
	if got := completionHistoryAssertion(stream, echo); !got.Passed {
		t.Fatalf("echo answer must count once: %+v", got)
	}

	userOnly := &session.Session{Events: echo.Events[:1]}
	if got := completionHistoryAssertion(stream, userOnly); got.Passed {
		t.Fatal("a user message must not satisfy the answer retention check")
	}
	toolOnly := &session.Session{Events: []event.Event{
		{ID: "tool", RequestID: "req-1", Response: &model.Response{
			Choices: []model.Choice{{Message: model.Message{
				Role: model.RoleTool, ToolID: "call-1", Content: answer,
			}}},
		}},
	}}
	if got := completionHistoryAssertion(stream, toolOnly); got.Passed {
		t.Fatal("a tool result must not satisfy the answer retention check")
	}
}

func TestGraphPersistenceScopesAnswersByRequest(t *testing.T) {
	completion := func(id, requestID, answer string) EventRecord {
		return recordEvent(0, &event.Event{
			ID:        id,
			RequestID: requestID,
			Response: &model.Response{
				Object:  model.ObjectTypeRunnerCompletion,
				Done:    true,
				Choices: []model.Choice{{Message: model.NewAssistantMessage(answer)}},
			},
		})
	}
	sess := &session.Session{Events: []event.Event{
		{ID: "turn-1", RequestID: "req-1", InvocationID: "child-1", Response: &model.Response{
			Choices: []model.Choice{{Message: model.NewAssistantMessage("same answer")}},
		}},
		{ID: "turn-2", RequestID: "req-2", InvocationID: "child-2", Response: &model.Response{
			Choices: []model.Choice{{Message: model.NewAssistantMessage("same answer")}},
		}},
	}}
	stream := &Stream{Events: []EventRecord{
		completion("c1", "req-1", "same answer"),
		completion("c2", "req-2", "same answer"),
	}}
	if got := completionHistoryAssertion(stream, sess); !got.Passed {
		t.Fatalf("each turn's identical answer must count once: %+v", got)
	}
	turn2 := sess.Events[1]
	sess.Events = sess.Events[:1]
	if got := completionHistoryAssertion(stream, sess); got.Passed {
		t.Fatal("missing second-turn answer must fail")
	}
	sess.Events = append(sess.Events, turn2, turn2)
	if got := completionHistoryAssertion(stream, sess); got.Passed {
		t.Fatal("duplicated second-turn answer must fail")
	}

	bareCompletion := &session.Session{Events: []event.Event{
		{ID: "c1", RequestID: "req-1"},
		{ID: "turn-2", RequestID: "req-2", Response: &model.Response{
			Choices: []model.Choice{{Message: model.NewAssistantMessage("same answer")}},
		}},
	}}
	if got := completionHistoryAssertion(stream, bareCompletion); got.Passed {
		t.Fatal("a stored completion without its answer must fail")
	}
}

func TestGraphBusinessStateKeysAreChecked(t *testing.T) {
	stream := &Stream{Events: []EventRecord{
		recordEvent(0, &event.Event{
			Response: &model.Response{Object: "graph.node.complete"},
		}),
		recordEvent(1, &event.Event{
			ID: "graph-execution",
			Response: &model.Response{
				Object: graph.ObjectTypeGraphExecution,
				Done:   true,
			},
			StateDelta: map[string][]byte{
				"order_status": []byte(`"done"`),
				"messages":     []byte(`[]`),
			},
		}),
		recordEvent(2, &event.Event{
			ID: "completion",
			Response: &model.Response{
				Object: model.ObjectTypeRunnerCompletion,
				Done:   true,
			},
		}),
	}}
	if got := stateDeltaAssertion(stream, &session.Session{State: session.StateMap{}}); got.Passed {
		t.Fatal("a missing business state key must fail")
	}
	withBusiness := &session.Session{State: session.StateMap{"order_status": []byte(`"done"`)}}
	if got := stateDeltaAssertion(stream, withBusiness); !got.Passed {
		t.Fatalf("runner-filtered internal keys must not fail: %+v", got)
	}
}

func TestCapturedRequestEvidenceIsFrozen(t *testing.T) {
	collector, err := NewCollector("freeze-provider")
	if err != nil {
		t.Fatal(err)
	}
	collector.CaptureRequests(true)
	index := 0
	extra := map[string]any{"signature": "original"}
	payload := json.RawMessage(`{"native":"original"}`)
	req := &model.Request{Messages: []model.Message{{
		Role:         model.RoleAssistant,
		ProviderData: &model.ProviderData{Protocol: "test", Model: "m", Payload: payload},
		ToolCalls: []model.ToolCall{{
			ID:          "call-1",
			Index:       &index,
			ExtraFields: extra,
		}},
	}}}
	if _, err := collector.beforeModel(context.Background(), &model.BeforeModelArgs{Request: req}); err != nil {
		t.Fatal(err)
	}
	payload[10] = 'X'
	extra["signature"] = "mutated"
	index = 9
	snap := collector.Snapshot()
	if len(snap.Requests) != 1 || len(snap.Requests[0].Messages) != 1 {
		t.Fatalf("unexpected requests: %+v", snap.Requests)
	}
	captured := snap.Requests[0].Messages[0]
	if string(captured.ProviderData.Payload) != `{"native":"original"}` {
		t.Fatalf("payload mutated: %s", captured.ProviderData.Payload)
	}
	if captured.ToolCalls[0].ExtraFields["signature"] != "original" {
		t.Fatalf("extra fields mutated: %+v", captured.ToolCalls[0].ExtraFields)
	}
	if captured.ToolCalls[0].Index == nil || *captured.ToolCalls[0].Index != 0 {
		t.Fatalf("tool index mutated: %+v", captured.ToolCalls[0].Index)
	}
}

func TestStructuredTruncatedEvidenceCannotPassNegativeAssertion(t *testing.T) {
	snap := &TraceSnapshot{Requests: []RequestRecord{{
		Messages:  []model.Message{{Role: model.RoleUser, Content: "harmless"}},
		Truncated: true,
	}}}
	if got := AssertRequestExcludesEverywhere(snap, "SECRET"); got.Passed {
		t.Fatalf("truncated structured evidence must fail: %+v", got)
	}
	if got := AssertRequestsComplete(snap); got.Passed {
		t.Fatalf("truncated structured evidence is not complete: %+v", got)
	}
}

func TestReconcilePrefersExactModel(t *testing.T) {
	spec := CaseSpec{ID: "planned", Mainline: MainlineTool, Layer: LayerBehavior, Tier: TierBaseline}
	plan, err := BuildPlan([]CaseSpec{spec}, 1, "target-model")
	if err != nil {
		t.Fatal(err)
	}
	legacy := TrialResult{Case: spec, Model: "", Trial: 1, Status: StatusPassed}
	current := TrialResult{Case: spec, Model: "target-model", Trial: 1, Status: StatusFailed}
	for _, order := range [][]TrialResult{{legacy, current}, {current, legacy}} {
		reconciled := Reconcile(&plan, order)
		if len(reconciled) != 1 || reconciled[0].Model != "target-model" || reconciled[0].Status != StatusFailed {
			t.Fatalf("order %+v reconciled = %+v", order, reconciled)
		}
	}

	ambiguous := Reconcile(&plan, []TrialResult{
		{Case: spec, Model: "", Trial: 1, Status: StatusPassed},
		{Case: spec, Model: "", Trial: 1, Status: StatusFailed},
	})
	if ambiguous[0].Status != StatusMissing {
		t.Fatalf("two unlabelled artifacts are ambiguous: %+v", ambiguous)
	}
}

func TestSelectTrialsDeduplicatesPlanlessReports(t *testing.T) {
	spec := CaseSpec{ID: "case-a", Mainline: MainlineTool, Layer: LayerBehavior, Tier: TierBaseline}
	var trials []TrialResult
	for trial := 1; trial <= 11; trial++ {
		trials = append(trials,
			TrialResult{Case: spec, Model: "old-model", Trial: trial, Status: StatusPassed},
			TrialResult{Case: spec, Model: "new-model", Trial: trial, Status: StatusFailed},
		)
	}
	if _, err := SelectTrials(trials, ""); err == nil {
		t.Fatal("multiple models without --model must be reported as a conflict")
	}
	selected, err := SelectTrials(trials, "new-model")
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != 11 {
		t.Fatalf("selected = %d, want 11 unique trials", len(selected))
	}
	for _, tr := range selected {
		if tr.Status != StatusFailed {
			t.Fatalf("stale artifact shadowed the target model: %+v", tr)
		}
	}

	legacy := []TrialResult{
		{Case: spec, Trial: 1, Status: StatusPassed},
		{Case: spec, Trial: 1, Status: StatusFailed},
	}
	if _, err := SelectTrials(legacy, "new-model"); err == nil {
		t.Fatal("two equally plausible legacy artifacts must be a conflict")
	}
}

func TestMergeSnapshotsOffsetsTurns(t *testing.T) {
	merged := MergeSnapshots(
		TraceSnapshot{
			Turns:     []TurnSnapshot{{Index: 1}},
			Requests:  []RequestRecord{{RunIndex: 0, Turn: 1}},
			ToolCalls: []ToolCallRecord{{TurnIndex: 1}},
			Runs:      []RunSnapshot{{}},
		},
		TraceSnapshot{
			Turns:     []TurnSnapshot{{Index: 1}},
			Requests:  []RequestRecord{{RunIndex: 0, Turn: 1}},
			ToolCalls: []ToolCallRecord{{TurnIndex: 1}},
			Runs:      []RunSnapshot{{}},
		},
	)
	if merged.Requests[1].Turn != 2 {
		t.Fatalf("second request turn = %d, want 2", merged.Requests[1].Turn)
	}
	if merged.ToolCalls[1].TurnIndex != 2 {
		t.Fatalf("second tool turn = %d, want 2", merged.ToolCalls[1].TurnIndex)
	}
	if merged.Turns[1].Index != 2 {
		t.Fatalf("second turn index = %d, want 2", merged.Turns[1].Index)
	}
}

func TestMergeSnapshotsOffsetsCallRequestAndPreservesTTFT(t *testing.T) {
	callB := model.ToolCall{ID: "call-b", Type: "function", Function: model.FunctionDefinitionParam{Name: "transfer"}}
	merged := MergeSnapshots(
		TraceSnapshot{
			Turns: []TurnSnapshot{{Index: 1}},
			Requests: []RequestRecord{
				{RunIndex: 0, Turn: 1, Index: 0},
				{RunIndex: 0, Turn: 1, Index: 1},
			},
			ToolCalls: []ToolCallRecord{{CallID: "call-a", TurnIndex: 1, CallRequest: 1, CallOccurrence: 1}},
			Runs:      []RunSnapshot{{}},
		},
		TraceSnapshot{
			Turns: []TurnSnapshot{{Index: 1, TTFTObserved: true, TTFTMs: 0}},
			Requests: []RequestRecord{
				{RunIndex: 0, Turn: 1, Index: 0, Messages: []model.Message{{Role: model.RoleUser, Content: "go"}}},
				{RunIndex: 0, Turn: 1, Index: 1, Messages: []model.Message{
					{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{callB}},
					{Role: model.RoleTool, ToolID: "call-b", Content: "ok"},
				}},
			},
			ToolCalls:    []ToolCallRecord{{CallID: "call-b", TurnIndex: 1, CallRequest: 1, CallOccurrence: 1}},
			Runs:         []RunSnapshot{{}},
			TTFTObserved: true,
			TTFTMs:       0,
		},
		TraceSnapshot{
			Turns:        []TurnSnapshot{{Index: 1, TTFTObserved: true, TTFTMs: 42}},
			ToolCalls:    []ToolCallRecord{{CallID: "call-c", TurnIndex: 1, CallRequest: 0}},
			Runs:         []RunSnapshot{{}},
			TTFTObserved: true,
			TTFTMs:       42,
		},
	)
	if merged.ToolCalls[0].CallRequest != 1 {
		t.Fatalf("first tool CallRequest = %d, want 1", merged.ToolCalls[0].CallRequest)
	}
	if merged.ToolCalls[1].CallRequest != 3 {
		t.Fatalf("second tool CallRequest = %d, want 3", merged.ToolCalls[1].CallRequest)
	}
	if !RequestsContainToolResult(merged.Requests, merged.ToolCalls[1], "") {
		t.Fatalf("merged CallRequest=%d must match merged tool result request index 3", merged.ToolCalls[1].CallRequest)
	}
	if RequestsContainToolResult(merged.Requests[:3], merged.ToolCalls[1], "") {
		t.Fatalf("pre-call request index 2 must not satisfy CallRequest=%d", merged.ToolCalls[1].CallRequest)
	}
	if merged.ToolCalls[2].CallRequest != 0 {
		t.Fatalf("uncaptured run CallRequest = %d, want 0", merged.ToolCalls[2].CallRequest)
	}
	if !merged.TTFTObserved || merged.TTFTMs != 0 {
		t.Fatalf("merged TTFT = (observed=%v, ms=%d), want (true, 0)", merged.TTFTObserved, merged.TTFTMs)
	}
}

func TestSnapshotTopLevelOutcomeMatchesLastRun(t *testing.T) {
	collector, err := NewCollector("top-outcome")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = collector.onEvent(context.Background(), nil, &event.Event{
		RequestID: "req-1",
		Response:  &model.Response{},
		RunOutcome: &event.RunOutcome{
			Status: event.RunOutcomeStatusTimedOut,
		},
	})
	if err := collector.afterRun(context.Background(), &plugin.AfterRunArgs{
		CompletionEvent: &event.Event{
			RequestID: "req-1",
			Response:  &model.Response{Object: model.ObjectTypeRunnerCompletion, Done: true},
			RunOutcome: &event.RunOutcome{
				Status: event.RunOutcomeStatusTimedOut,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	snap := collector.Snapshot()
	if len(snap.Runs) != 1 || snap.Runs[0].Terminal != TerminalTimedOut {
		t.Fatalf("unexpected runs: %+v", snap.Runs)
	}
	if snap.RunOutcome != "timed_out" || snap.Terminal != TerminalTimedOut {
		t.Fatalf("top-level outcome = %q terminal = %s", snap.RunOutcome, snap.Terminal)
	}
}

func TestMedianConsistentAcrossReportLevels(t *testing.T) {
	spec := CaseSpec{ID: "median", Mainline: MainlineTool, Layer: LayerBehavior, Tier: TierBaseline}
	trials := []TrialResult{
		{Case: spec, Trial: 1, Status: StatusPassed, Trace: TraceSnapshot{CaseDurationS: 1}},
		{Case: spec, Trial: 2, Status: StatusPassed, Trace: TraceSnapshot{CaseDurationS: 9}},
	}
	report := Summarize("m", trials)
	if report.P50DurationS != 5 {
		t.Fatalf("overall p50 = %v, want 5", report.P50DurationS)
	}
	if report.Cases[0].P50DurationS != 5 {
		t.Fatalf("case p50 = %v, want 5", report.Cases[0].P50DurationS)
	}
	if len(report.Layers) != 1 || report.Layers[0].MedianDurationS != 5 {
		t.Fatalf("layer median = %+v, want 5", report.Layers)
	}
}

func TestModelParamsUseObservedStreamMode(t *testing.T) {
	collector, err := NewCollector("stream-mode")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collector.beforeModel(context.Background(), &model.BeforeModelArgs{
		Request: &model.Request{
			GenerationConfig: model.GenerationConfig{Stream: false},
			Messages:         []model.Message{model.NewUserMessage("hi")},
		},
	}); err != nil {
		t.Fatal(err)
	}
	snap := collector.Snapshot()
	if !snap.StreamObserved || snap.Stream {
		t.Fatalf("observed stream = %+v, want non-streaming", snap)
	}
	params := modelParams(&Config{}, CaseSpec{}, &snap)
	if params.Stream == nil || *params.Stream {
		t.Fatalf("reported stream = %+v, want false", params.Stream)
	}

	if _, err := collector.beforeModel(context.Background(), &model.BeforeModelArgs{
		Request: &model.Request{
			GenerationConfig: model.GenerationConfig{Stream: true},
			Messages:         []model.Message{model.NewUserMessage("hi")},
		},
	}); err != nil {
		t.Fatal(err)
	}
	mixed := collector.Snapshot()
	if mixed.StreamObserved {
		t.Fatalf("mixed stream modes must not report a single value: %+v", mixed)
	}
	if params := modelParams(&Config{}, CaseSpec{}, &mixed); params.Stream != nil {
		t.Fatalf("mixed stream reported %v", *params.Stream)
	}
}

func TestCapabilitySkipPrecedesCredentialValidation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUICKEVAL_OUT", dir)
	t.Setenv("QUICKEVAL_RUN_ID", "skip-run")
	t.Setenv("QUICKEVAL_RUNS", "1")
	t.Setenv("QUICKEVAL_LIST", "0")
	t.Setenv("MODEL_NAME", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("QUICKEVAL_CAPABILITIES", "")
	t.Setenv("QUICKEVAL_TIER", "")
	t.Setenv("QUICKEVAL_MAINLINE", "")
	t.Setenv("QUICKEVAL_LAYER", "")
	t.Setenv("QUICKEVAL_FILTER", "")

	spec := CaseSpec{
		ID:                 "capability-only",
		Mainline:           MainlineTool,
		Layer:              LayerBehavior,
		Tier:               TierBaseline,
		RequiredCapability: "missing-capability",
	}
	t.Run("skip", func(t *testing.T) {
		_, _, ok := prepareCaseRun(t, spec)
		if ok {
			t.Fatal("expected a capability skip")
		}
	})
	trials, err := LoadTrials(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(trials) != 1 || trials[0].Status != StatusSkippedCapability || trials[0].RunID != "skip-run" {
		t.Fatalf("skipped trials = %+v", trials)
	}
}

func TestOfficialEvaluationAnswerIsAuthoritative(t *testing.T) {
	outcome := func(final *model.Message) *EvalOutcome {
		return &EvalOutcome{EvalResult: &evaluation.EvaluationResult{
			EvalCases: []*evaluation.EvaluationCaseResult{{
				RunDetails: []*evaluation.EvaluationCaseRunDetails{{
					Inference: &evaluation.EvaluationInferenceDetails{
						Inferences: []*evalset.Invocation{{FinalResponse: final}},
					},
				}},
			}},
		}}
	}

	delivered := TraceSnapshot{FinalAnswer: "OK"}
	deliveredMessage := model.NewAssistantMessage("OK")
	applyEvaluationFinalAnswer(&delivered, outcome(&deliveredMessage))
	if got := AssertExactText(&delivered, "OK"); !got.Passed {
		t.Fatalf("delivered answer must pass: %+v", got)
	}

	swallowed := TraceSnapshot{FinalAnswer: "OK"}
	applyEvaluationFinalAnswer(&swallowed, outcome(nil))
	if swallowed.FinalAnswer != "" {
		t.Fatalf("collector answer must not survive a missing evaluation answer: %q", swallowed.FinalAnswer)
	}
	if got := AssertExactText(&swallowed, "OK"); got.Passed {
		t.Fatalf("answer assertion must fail when evaluation received no answer: %+v", got)
	}

	toolOnly := TraceSnapshot{FinalAnswer: "OK"}
	applyEvaluationFinalAnswer(&toolOnly, outcome(&model.Message{
		Role: model.RoleTool, ToolID: "call-1", Content: "OK",
	}))
	if got := AssertExactText(&toolOnly, "OK"); got.Passed {
		t.Fatalf("a tool message must not count as the evaluation answer: %+v", got)
	}
}

func TestDeclaredTerminalIsCheckedOnCaller(t *testing.T) {
	spec := CaseSpec{ID: "caller-timeout", ExpectTerminal: TerminalTimedOut}
	snap := &TraceSnapshot{
		Terminal: TerminalTimedOut,
		Runs: []RunSnapshot{{
			Terminal:           TerminalTimedOut,
			TrajectoryComplete: false,
			Caller: &CallerSummary{
				CompletionCount: 1,
				Terminal:        TerminalCompleted,
			},
		}},
	}
	results := terminalAssertions(spec, snap)
	failed := false
	for _, result := range results {
		if result.Name == "caller_terminal_state" && !result.Passed {
			failed = true
		}
	}
	if !failed {
		t.Fatalf("internal timeout but caller completion must fail: %+v", results)
	}

	snap.Runs[0].Caller.Terminal = TerminalTimedOut
	for _, result := range terminalAssertions(spec, snap) {
		if !result.Passed {
			t.Fatalf("matching caller terminal must pass: %+v", result)
		}
	}
}

func TestStoredAnswerBodyMustMatchEvent(t *testing.T) {
	stream := &Stream{Events: []EventRecord{
		recordEvent(0, &event.Event{
			ID:        "c1",
			RequestID: "req-1",
			Response: &model.Response{
				Object:  model.ObjectTypeRunnerCompletion,
				Done:    true,
				Choices: []model.Choice{{Message: model.NewAssistantMessage("OK")}},
			},
		}),
	}}
	wrongBody := &session.Session{Events: []event.Event{
		{ID: "c1", RequestID: "req-1", Response: &model.Response{
			Choices: []model.Choice{{Message: model.NewAssistantMessage("different")}},
		}},
		{ID: "answer", RequestID: "req-1", Response: &model.Response{
			Choices: []model.Choice{{Message: model.NewAssistantMessage("OK")}},
		}},
	}}
	if got := completionHistoryAssertion(stream, wrongBody); got.Passed {
		t.Fatalf("same ID with a different body must fail: %+v", got)
	}

	correctBody := &session.Session{Events: []event.Event{
		{ID: "c1", RequestID: "req-1", Response: &model.Response{
			Choices: []model.Choice{{Message: model.NewAssistantMessage("OK")}},
		}},
	}}
	if got := completionHistoryAssertion(stream, correctBody); !got.Passed {
		t.Fatalf("correct body at the completion ID must pass: %+v", got)
	}
	for _, events := range [][]event.Event{
		{correctBody.Events[0], wrongBody.Events[0]},
		{wrongBody.Events[0], correctBody.Events[0]},
	} {
		if got := completionHistoryAssertion(stream, &session.Session{Events: events}); got.Passed {
			t.Fatal("a correct copy must not hide a conflicting body under the same ID")
		}
	}
}

func TestStoredAssistantMessageBodyMustMatch(t *testing.T) {
	stream := &Stream{Events: []EventRecord{
		recordEvent(0, &event.Event{
			ID:        "assistant-1",
			RequestID: "req-1",
			Response: &model.Response{
				Done:    true,
				Choices: []model.Choice{{Message: model.NewAssistantMessage("OK")}},
			},
		}),
		recordEvent(1, &event.Event{
			ID:        "completion-1",
			RequestID: "req-1",
			Response: &model.Response{
				Object: model.ObjectTypeRunnerCompletion,
				Done:   true,
			},
		}),
	}}

	wrongBody := &session.Session{Events: []event.Event{{
		ID:        "assistant-1",
		RequestID: "req-1",
		Response: &model.Response{
			Choices: []model.Choice{{Message: model.NewAssistantMessage("different")}},
		},
	}}}
	results := AssertSessionMatchesStream(stream, wrongBody)
	found := false
	for _, result := range results {
		if result.Name != "session_covers_stream" {
			continue
		}
		found = true
		if result.Passed {
			t.Fatalf("same-ID assistant message with wrong body must fail: %+v", result)
		}
	}
	if !found {
		t.Fatal("session_covers_stream assertion is missing")
	}

	correctBody := &session.Session{Events: []event.Event{{
		ID:        "assistant-1",
		RequestID: "req-1",
		Response: &model.Response{
			Choices: []model.Choice{{Message: model.NewAssistantMessage("OK")}},
		},
	}}}
	for _, result := range AssertSessionMatchesStream(stream, correctBody) {
		if !result.Passed {
			t.Fatalf("correct assistant body must pass: %+v", result)
		}
	}
}

func TestRunCaseReleasesResourcesPerTrial(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUICKEVAL_OUT", dir)
	t.Setenv("QUICKEVAL_RUNS", "3")
	t.Setenv("QUICKEVAL_LIST", "0")
	t.Setenv("QUICKEVAL_LAYER", "contract")
	t.Setenv("QUICKEVAL_FILTER", "")

	var closed int32
	spec := CaseSpec{
		ID:             "cleanup-per-trial",
		Mainline:       MainlineRuntime,
		Layer:          LayerContract,
		Tier:           TierBaseline,
		Protocol:       "scripted",
		ExpectTerminal: TerminalNone,
	}
	RunCase(t, spec, func(trialT *testing.T, _ context.Context, run *CaseContext) error {
		if got := atomic.LoadInt32(&closed); got != int32(run.Trial-1) {
			return Failf("cleanup_per_trial", "trial %d started with %d leaked resource(s)", run.Trial, got)
		}
		trialT.Cleanup(func() { atomic.AddInt32(&closed, 1) })
		return nil
	})
	if got := atomic.LoadInt32(&closed); got != 3 {
		t.Fatalf("closed = %d, want 3", got)
	}
}

func TestFinalAnswerIgnoresToolOutput(t *testing.T) {
	collector, err := NewCollector("tool-output")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = collector.onEvent(context.Background(), nil, &event.Event{
		RequestID: "req-1",
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{Message: model.Message{
				Role: model.RoleTool, ToolID: "call-1", Content: "MAGIC",
			}}},
		},
	})
	toolTrace, _ := json.Marshal(model.Message{Role: model.RoleTool, ToolID: "call-1", Content: "MAGIC"})
	if err := collector.afterRun(context.Background(), &plugin.AfterRunArgs{
		CompletionEvent: &event.Event{
			RequestID: "req-1",
			Response:  &model.Response{Object: model.ObjectTypeRunnerCompletion, Done: true},
			ExecutionTrace: &trace.Trace{
				Status: trace.TraceStatusCompleted,
				Output: &trace.Snapshot{Text: string(toolTrace)},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	snap := collector.Snapshot()
	if snap.FinalAnswer != "" {
		t.Fatalf("tool output leaked into the final answer: %q", snap.FinalAnswer)
	}
	if got := AssertExactText(&snap, "MAGIC"); got.Passed {
		t.Fatalf("answer assertion must fail when only the tool spoke: %+v", got)
	}
}

func TestExecuteOfficialEvaluationHonorsContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	collector, err := NewCollector("official-timeout")
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err = executeOfficialEvaluation(ctx, CaseSpec{ID: "official-timeout"}, "app", "user", &EvalCasePlan{
		Runner:  blockingRunner{},
		Prompts: []string{"block"},
	}, collector)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("evaluate waited %v after the deadline", elapsed)
	}
}

type blockingRunner struct{}

func (blockingRunner) Run(ctx context.Context, _ string, _ string, _ model.Message, _ ...agent.RunOption) (<-chan *event.Event, error) {
	ch := make(chan *event.Event)
	go func() {
		defer close(ch)
		<-ctx.Done()
	}()
	return ch, nil
}

func (blockingRunner) Close() error { return nil }

func TestDrainErrorIsNotACompletedStream(t *testing.T) {
	stream := &Stream{
		Events: []EventRecord{recordEvent(0, &event.Event{
			Response: &model.Response{
				Object:  model.ObjectTypeRunnerCompletion,
				Done:    true,
				Choices: []model.Choice{{Message: model.NewAssistantMessage("ok")}},
			},
		})},
		DrainErr: context.DeadlineExceeded,
	}
	summary := summarizeStream(stream)
	if summary.Terminal != TerminalTimedOut {
		t.Fatalf("terminal = %s, want timed_out", summary.Terminal)
	}
	var assertErr *AssertionError
	err := Failf("x", "boom")
	if !errors.As(err, &assertErr) {
		t.Fatal("Failf must produce AssertionError")
	}
}

func TestRecordPostSubtestFailureDowngradesPass(t *testing.T) {
	dir := t.TempDir()
	tr := TrialResult{
		SchemaVersion: 1,
		Case:          CaseSpec{ID: "race_case", Mainline: MainlineMultiAgent, Layer: LayerContract, Tier: TierBaseline},
		Model:         "scripted",
		Trial:         1,
		Status:        StatusPassed,
	}
	if _, err := WriteTrial(dir, tr); err != nil {
		t.Fatal(err)
	}
	recordPostSubtestFailure(t, dir, tr.Case.ID, false, true, tr)
	loaded, err := LoadTrials(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || loaded[0].Status != StatusFailed {
		t.Fatalf("loaded = %+v, want StatusFailed", loaded)
	}
	if !strings.Contains(loaded[0].ErrorMessage, "data race") {
		t.Fatalf("error message = %q, want mention of data race", loaded[0].ErrorMessage)
	}
}
