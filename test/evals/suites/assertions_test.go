//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package suites

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
	"trpc.group/trpc-go/trpc-agent-go/tool"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/scripted"
)

func TestCheckParseStrictGraphRouteRejectsNonExact(t *testing.T) {
	skipHelperUnitTest(t)
	for _, invalid := range []string{"BANANA", "", "TECH SALES", "I choose TECH", "The answer is SALES"} {
		if _, err := parseStrictGraphRoute(invalid); err == nil {
			t.Fatalf("parseStrictGraphRoute(%q) accepted invalid label", invalid)
		}
	}
	for raw, want := range map[string]string{"TECH": "tech", "sales": "sales", " TECH. ": "tech"} {
		got, err := parseStrictGraphRoute(raw)
		if err != nil || got != want {
			t.Fatalf("parseStrictGraphRoute(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
}

func TestLargeLogToolBoundsAndCancellation(t *testing.T) {
	skipHelperUnitTest(t)
	logTool := largeLogTool("END").(tool.CallableTool)
	for _, args := range []string{`{"lines":0}`, `{"lines":240}`} {
		got, err := logTool.Call(t.Context(), []byte(args))
		if err != nil {
			t.Fatalf("%s: %v", args, err)
		}
		log := got.(largeLogResult).Log
		if strings.Count(log, "\n") != 241 || !strings.HasSuffix(log, "END\n") {
			t.Fatalf("%s: expected 240 log lines followed by the sentinel", args)
		}
	}
	if _, err := logTool.Call(t.Context(), []byte(`{"lines":241}`)); err == nil {
		t.Fatal("large_log accepted more than 240 lines")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := logTool.Call(ctx, []byte(`{"lines":240}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("large_log on canceled context: got %v, want context.Canceled", err)
	}
}

func TestCheckCompactionAndRecoveryPositiveAndNegative(t *testing.T) {
	skipHelperUnitTest(t)
	const sentinel = "SENTINEL-X9"
	call := func(id string) model.Message {
		return model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{
			{ID: id, Function: model.FunctionDefinitionParam{Name: "session_load"}},
		}}
	}
	snapshot := func() *evalkit.TraceSnapshot {
		placeholder := model.NewToolMessage("call-log", "large_log", "[elided] event_id: evt-1 tool_call_id: call-log")
		return &evalkit.TraceSnapshot{
			FinalAnswer: sentinel,
			ToolCalls: []evalkit.ToolCallRecord{
				{CallID: "call-log", Name: "large_log", TurnIndex: 1, ResultObserved: true, Result: "full log " + sentinel},
				{CallID: "page-1", Name: "session_load", TurnIndex: 2, RunIndex: 1, CallRequest: 2, CallOccurrence: 1,
					Arguments: `{"event_id":"evt-1"}`, ResultObserved: true, Result: "first page"},
				{CallID: "page-2", Name: "session_load", TurnIndex: 2, RunIndex: 1, CallRequest: 3, CallOccurrence: 1,
					Arguments: `{"event_id":"evt-1","tool_call_id":"call-log"}`, ResultObserved: true, Result: sentinel},
			},
			Requests: []evalkit.RequestRecord{
				{Index: 0, Turn: 1, Messages: []model.Message{model.NewToolMessage("call-log", "large_log", sentinel)}},
				{Index: 1, Turn: 2, RunIndex: 1, Messages: []model.Message{placeholder}},
				{Index: 2, Turn: 2, RunIndex: 1, Messages: []model.Message{placeholder, call("page-1"), model.NewToolMessage("page-1", "session_load", "first page")}},
				{Index: 3, Turn: 2, RunIndex: 1, Messages: []model.Message{placeholder, call("page-2"), model.NewToolMessage("page-2", "session_load", sentinel)}},
			},
		}
	}
	if got := checkCompactionAndRecovery(snapshot(), sentinel); !evalkit.AllPassed(got) {
		t.Fatalf("recovery on a later page must pass: %+v", got)
	}
	t.Run("reused load ID", func(t *testing.T) {
		s := snapshot()
		// An earlier load returned the token for a different target.
		s.ToolCalls[1].Arguments = `{"event_id":"other"}`
		s.ToolCalls[1].Result = sentinel
		s.Requests[2].Messages[2].Content = sentinel
		s.ToolCalls[2].CallID, s.ToolCalls[2].CallOccurrence = "page-1", 2
		req := &s.Requests[3]
		req.Messages = append(s.Requests[2].Messages, call("page-1"))
		if evalkit.AllPassed(checkCompactionAndRecovery(s, sentinel)) {
			t.Fatal("the earlier result must not prove delivery of the new load")
		}
		req.Messages = append(req.Messages, model.NewToolMessage("page-1", "session_load", "[elided]"))
		if evalkit.AllPassed(checkCompactionAndRecovery(s, sentinel)) {
			t.Fatal("the token must be present in the new result itself")
		}
		req.Messages[len(req.Messages)-1].Content = sentinel
		if got := checkCompactionAndRecovery(s, sentinel); !evalkit.AllPassed(got) {
			t.Fatalf("the new load delivered its own token: %+v", got)
		}
	})
	for name, change := range map[string]func(*evalkit.TraceSnapshot){
		"load in first turn": func(s *evalkit.TraceSnapshot) {
			s.ToolCalls[2].TurnIndex, s.ToolCalls[2].RunIndex = 1, 0
		},
		"raw log before recovery": func(s *evalkit.TraceSnapshot) {
			s.Requests[1].Messages = append(s.Requests[1].Messages, model.NewAssistantMessage(sentinel))
		},
		"placeholder only after load": func(s *evalkit.TraceSnapshot) {
			s.Requests[1].Messages = nil
		},
		"wrong event": func(s *evalkit.TraceSnapshot) {
			s.ToolCalls[2].Arguments = `{"event_id":"other"}`
		},
		"wrong original tool": func(s *evalkit.TraceSnapshot) {
			s.ToolCalls[2].Arguments = `{"event_id":"evt-1","tool_call_id":"other"}`
		},
		"trace only": func(s *evalkit.TraceSnapshot) {
			s.ToolCalls[2].ResultObserved = false
		},
		"no request after load": func(s *evalkit.TraceSnapshot) {
			s.Requests = s.Requests[:3]
		},
		"result before load": func(s *evalkit.TraceSnapshot) {
			s.Requests[2].Messages = s.Requests[3].Messages
			s.Requests = s.Requests[:3]
		},
		"wrong result ID": func(s *evalkit.TraceSnapshot) {
			s.Requests[3].Messages[2].ToolID = "other"
		},
		"result in another turn": func(s *evalkit.TraceSnapshot) {
			s.Requests[3].Turn = 3
		},
		"recompressed result": func(s *evalkit.TraceSnapshot) {
			s.Requests[3].Messages[2].Content = "[elided] event_id: evt-2"
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := snapshot()
			change(s)
			if evalkit.AllPassed(checkCompactionAndRecovery(s, sentinel)) {
				t.Fatal("the final answer alone must not prove recovery")
			}
		})
	}
}

func TestCheckResponsesTwoHopChainPositiveAndNegative(t *testing.T) {
	skipHelperUnitTest(t)
	goodSnap := &evalkit.TraceSnapshot{
		FinalAnswer: "Your final secret is WIN-99",
		ToolCalls: []evalkit.ToolCallRecord{
			{CallID: "c1", Name: "lookup_ticket", Arguments: `{"ticket_id":"TKT-904"}`, Result: `{"unlock_code":"CODE-77"}`, ResultObserved: true},
			{CallID: "c2", Name: "redeem_code", Arguments: `{"unlock_code":"CODE-77"}`, Result: `{"final_secret":"WIN-99"}`, ResultObserved: true},
		},
	}
	if !evalkit.AllPassed(checkResponsesTwoHopChain(goodSnap, "TKT-904", "CODE-77", "WIN-99")) {
		t.Fatalf("valid two-hop Responses trace must pass: %+v", checkResponsesTwoHopChain(goodSnap, "TKT-904", "CODE-77", "WIN-99"))
	}

	// Negative: redeem_code called with wrong unlock_code.
	badArgs := *goodSnap
	badArgs.ToolCalls = []evalkit.ToolCallRecord{
		goodSnap.ToolCalls[0],
		{CallID: "c2", Name: "redeem_code", Arguments: `{"unlock_code":"WRONG"}`, Result: `{"final_secret":"WIN-99"}`},
	}
	if evalkit.AllPassed(checkResponsesTwoHopChain(&badArgs, "TKT-904", "CODE-77", "WIN-99")) {
		t.Fatal("wrong unlock_code must fail two-hop checker")
	}
}

func TestExactAmount(t *testing.T) {
	skipHelperUnitTest(t)
	for _, tc := range []struct {
		answer, amount string
		pass           bool
	}{
		{"INV-42 USD 741.83", "741.83", true},
		{"99 741.83", "741.83", true},
		{"99, $741.83", "741.83", true},
		{"99 1,741.83", "741.83", false},
		{"99 -741.83", "741.83", false},
		{"Total: $741.83. Invoice INV-42", "741.83", true},
		{"INV-42 USD 1741.83", "741.83", false},
		{"INV-42 USD 1,741.83", "741.83", false},
		{"INV-42 USD 741.831", "741.83", false},
		{"INV-42 USD -741.83", "741.83", false},
		{"QUOTE-12-1 USD 19400", "19400", true},
		{"QUOTE-12-1 $19,400.00", "19400", true},
		{"QUOTE-12-1 USD 119400", "19400", false},
		{"QUOTE-12-1 USD 19,400.01", "19400", false},
		{"QUOTE-12-1 USD 19,400.01k", "19400", false},
		{"QUOTE-19400-1 USD 99", "19400", false},
		{"SUMPROJ-84200-1", "84200", false},
	} {
		if got := assertAmount(tc.answer, tc.amount); got.Passed != tc.pass {
			t.Errorf("assertAmount(%q, %q) = %t, want %t", tc.answer, tc.amount, got.Passed, tc.pass)
		}
	}
}

func TestCheckSummaryInjectionTurn2PositiveAndNegative(t *testing.T) {
	skipHelperUnitTest(t)
	const (
		projCode = "SUMPROJ-123"
		budget   = "84200"
	)

	// Positive: Turn 2 carries facts only in RoleSystem summary, with Turn 1 raw history dropped.
	goodSnap := &evalkit.TraceSnapshot{
		FinalAnswer: "Project " + projCode + " has budget 84,200 USD.",
		Requests: []evalkit.RequestRecord{{
			Messages: []model.Message{
				{Role: model.RoleSystem, Content: "<summary_of_previous_interactions>Project " + projCode + ", budget 84,200 USD.</summary_of_previous_interactions>"},
				{Role: model.RoleUser, Content: "What are the exact project code and approved budget?"},
			},
		}},
	}
	if results := checkSummaryInjectionTurn2(goodSnap, projCode, budget); !evalkit.AllPassed(results) {
		t.Fatalf("valid summary-only Turn 2 request must pass: %+v", results)
	}

	for _, tc := range []struct {
		name, system, user, answer string
	}{
		{"wrong injected budget", "184,200", "", "84200"},
		{"wrong answer", "84200", "", "184200"},
		{"budget leaked in question", "84200", "84,200", "84200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := &evalkit.TraceSnapshot{
				FinalAnswer: projCode + " USD " + tc.answer,
				Requests: []evalkit.RequestRecord{{Messages: []model.Message{
					{Role: model.RoleSystem, Content: projCode + " budget " + tc.system},
					{Role: model.RoleUser, Content: "What is the budget? " + tc.user},
				}}},
			}
			if evalkit.AllPassed(checkSummaryInjectionTurn2(snap, projCode, budget)) {
				t.Fatal("invalid summary evidence passed")
			}
		})
	}

	// Negative 1: Summary missing from RoleSystem while Turn 1 raw history stays in request.
	rawOnlySnap := &evalkit.TraceSnapshot{
		FinalAnswer: "Project " + projCode + " has budget 84200 USD.",
		Requests: []evalkit.RequestRecord{{
			Messages: []model.Message{
				{Role: model.RoleSystem, Content: "Use any provided conversation summary."},
				{Role: model.RoleUser, Content: "Record project code " + projCode + " and budget " + budget},
				{Role: model.RoleAssistant, Content: "Confirmed " + projCode + " and " + budget},
				{Role: model.RoleUser, Content: "What are the exact project code and approved budget?"},
			},
		}},
	}
	if evalkit.AllPassed(checkSummaryInjectionTurn2(rawOnlySnap, projCode, budget)) {
		t.Fatal("Turn 2 without system summary must fail even when raw history holds the facts")
	}

	// Negative 2: System summary present, but raw Turn 1 history was not dropped.
	bothSnap := &evalkit.TraceSnapshot{
		FinalAnswer: "Project " + projCode + " has budget 84200 USD.",
		Requests: []evalkit.RequestRecord{{
			Messages: []model.Message{
				{Role: model.RoleSystem, Content: "<summary_of_previous_interactions>" + projCode + " " + budget + "</summary_of_previous_interactions>"},
				{Role: model.RoleUser, Content: "Record project code " + projCode + " and budget " + budget},
				{Role: model.RoleAssistant, Content: "Confirmed " + projCode + " and " + budget},
				{Role: model.RoleUser, Content: "What are the exact project code and approved budget?"},
			},
		}},
	}
	if evalkit.AllPassed(checkSummaryInjectionTurn2(bothSnap, projCode, budget)) {
		t.Fatal("Turn 2 retaining raw Turn 1 history alongside summary must fail")
	}

	// End-to-end verification of the branch-scoped CreateSessionSummary path used by TestSessionSummaryInjection.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sumReply := scripted.Reply("Summary: code " + projCode + " budget 84,200 USD")
	sumModel := scripted.New("sum-unit-model", sumReply, sumReply, sumReply, sumReply)
	chatModel := scripted.New("chat-unit-model",
		scripted.Reply("Confirmed "+projCode+" and "+budget),
		scripted.Reply("Code "+projCode+", budget 84,200 USD"),
	)
	sum := summary.NewSummarizer(sumModel, summary.WithChecksAny(summary.CheckEventThreshold(1)))
	sessSvc := sessioninmemory.NewSessionService(
		sessioninmemory.WithSummarizer(sum),
		sessioninmemory.WithAsyncSummaryNum(1),
		sessioninmemory.WithSummaryJobTimeout(5*time.Second),
	)
	t.Cleanup(func() { _ = sessSvc.Close() })

	const (
		appName = "quickeval-summary-unit"
		userID  = "u1"
		sid     = "s1"
	)
	ag := llmagent.New("summary-unit-agent", llmagent.WithModel(chatModel), llmagent.WithAddSessionSummary(true))
	r := runner.NewRunner(appName, ag, runner.WithSessionService(sessSvc))
	t.Cleanup(func() { _ = r.Close() })

	col, err := evalkit.NewCollector("summary-unit")
	if err != nil {
		t.Fatal(err)
	}
	ev1, err := r.Run(ctx, userID, sid, model.NewUserMessage("Record "+projCode+" and "+budget), col.RunOptions()...)
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	col.ConsumeContext(ctx, ev1)

	sess, err := sessSvc.GetSession(ctx, session.Key{AppName: appName, UserID: userID, SessionID: sid})
	if err != nil || sess == nil {
		t.Fatalf("get session: %v", err)
	}
	if err := sessSvc.CreateSessionSummary(ctx, sess, appName, true); err != nil {
		t.Fatalf("create summary: %v", err)
	}
	sess, err = sessSvc.GetSession(ctx, session.Key{AppName: appName, UserID: userID, SessionID: sid})
	if err != nil || sess == nil {
		t.Fatalf("reload session: %v", err)
	}
	if text, ok := sessSvc.GetSessionSummaryText(ctx, sess, session.WithSummaryFilterKey(appName)); !ok || text == "" {
		t.Fatalf("branch summary not persisted: ok=%v text=%q", ok, text)
	}

	col.CaptureRequests(true)
	ev2, err := r.Run(ctx, userID, sid, model.NewUserMessage("What are the facts?"), col.RunOptions()...)
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	col.ConsumeContext(ctx, ev2)
	snap := col.Snapshot()
	if results := checkSummaryInjectionTurn2(&snap, projCode, budget); !evalkit.AllPassed(results) {
		t.Fatalf("branch-scoped manual summary injection failed Turn 2 checks: %+v", results)
	}
}

func TestCallerStreamSnapshotRecordsCompletedAndTimeoutRuns(t *testing.T) {
	skipHelperUnitTest(t)
	completed := &evalkit.Stream{
		Events: []evalkit.EventRecord{
			{Seq: 0, RequestID: "req-1", Author: "agent-a", Object: "chat.completion", IsPartial: true, ValidContent: true, Role: string(model.RoleAssistant), Content: "HE"},
			{Seq: 1, RequestID: "req-1", Author: "agent-a", Object: "chat.completion", Done: true, ValidContent: true, Role: string(model.RoleAssistant), Content: "HELLO"},
			{Seq: 2, RequestID: "req-1", Author: "app-a", Object: "runner.completion", Done: true, IsCompletion: true},
		},
	}
	snap := callerStreamSnapshot("default_fast_path", completed)
	if len(snap.Runs) != 1 || snap.Runs[0].Terminal != evalkit.TerminalCompleted || snap.Terminal != evalkit.TerminalCompleted {
		t.Fatalf("expected 1 completed run, got terminal=%s runs=%+v", snap.Terminal, snap.Runs)
	}
	if snap.CompletionCount != 1 || snap.FinalAnswer != "HELLO" || snap.FinalAuthor != "agent-a" || len(snap.CallerEvents) != 3 {
		t.Fatalf("unexpected completed snapshot: %+v", snap)
	}
	if snap.Runs[0].Caller == nil || snap.Runs[0].Caller.CompletionCount != 1 || snap.Runs[0].Caller.Terminal != evalkit.TerminalCompleted {
		t.Fatalf("unexpected caller summary: %+v", snap.Runs[0].Caller)
	}

	timedOut := &evalkit.Stream{DrainErr: context.DeadlineExceeded}
	timeoutSnap := callerStreamSnapshot("default_fast_path", timedOut)
	if timeoutSnap.Terminal != evalkit.TerminalTimedOut || timeoutSnap.CallerDrainErr == "" {
		t.Fatalf("expected timed_out snapshot with drain error, got %+v", timeoutSnap)
	}
}

func TestCheckMaxToolIterationsFinalizationPositiveAndNegative(t *testing.T) {
	skipHelperUnitTest(t)
	good := &evalkit.TraceSnapshot{
		FinalAnswer: "Completed steps 1 and 2 before hitting the iteration cap.",
		RequestTools: [][]string{
			{"advance_step"},
			{"advance_step"},
			nil,
		},
	}
	if results := checkMaxToolIterationsFinalization(good, 2); !evalkit.AllPassed(results) {
		t.Fatalf("valid capped finalization must pass: %+v", results)
	}

	// Negative 1: model stopped after only 1 tool call without hitting the cap.
	oneCall := &evalkit.TraceSnapshot{
		FinalAnswer: "stopped after one step",
		RequestTools: [][]string{
			{"advance_step"},
			{"advance_step"},
		},
	}
	if evalkit.AllPassed(checkMaxToolIterationsFinalization(oneCall, 1)) {
		t.Fatal("stopping after 1 tool call must fail the MaxToolIterations(2) check")
	}

	// Negative 2: 2 tool calls happened, but the finalization request still exposed tools.
	toolsNotStripped := &evalkit.TraceSnapshot{
		FinalAnswer: "Done.",
		RequestTools: [][]string{
			{"advance_step"},
			{"advance_step"},
			{"advance_step"},
		},
	}
	if evalkit.AllPassed(checkMaxToolIterationsFinalization(toolsNotStripped, 2)) {
		t.Fatal("finalization request that still exposes tools must fail")
	}
}

func TestParallelRecoveryHelpers(t *testing.T) {
	skipHelperUnitTest(t)
	if !assertParallelRecoveryEvent("evt-1", "evt-1").Passed {
		t.Fatal("shared non-empty event IDs must pass")
	}
	for _, ids := range [][2]string{{"", ""}, {"", "evt-1"}, {"evt-1", ""}, {"evt-1", "evt-2"}} {
		if assertParallelRecoveryEvent(ids[0], ids[1]).Passed {
			t.Fatalf("missing or distinct event IDs %q must fail the parallel recovery case", ids)
		}
	}
	ph := "[elided] Previous tool call succeeded\nevent_id: evt-1\ntool_call_id: call-b\ntool_name: large_log_b"
	if got := extractPlaceholderField(ph, "tool_call_id"); got != "call-b" {
		t.Fatalf("extractPlaceholderField(tool_call_id) = %q, want call-b", got)
	}
	if got := extractPlaceholderField("[... event_id=evt-2; tool_call_id=call-z; session_load]", "tool_call_id"); got != "call-z" {
		t.Fatalf("extractPlaceholderField(= form) = %q, want call-z", got)
	}

	// Verify event_id-only argument verification rejects missing or mismatched event_id.
	snapGoodArgs := evalkit.TraceSnapshot{ToolCalls: []evalkit.ToolCallRecord{
		{CallID: "load-ev", Arguments: `{"event_id":"evt-1","content_limit":65536}`},
	}}
	if !toolCallHasEventIDOnly(snapGoodArgs, "load-ev", "evt-1") {
		t.Fatal("valid event_id-only call must pass argument check")
	}
	snapEmptyEventID := evalkit.TraceSnapshot{ToolCalls: []evalkit.ToolCallRecord{
		{CallID: "load-ev", Arguments: `{"event_id":"","content_limit":65536}`},
	}}
	if toolCallHasEventIDOnly(snapEmptyEventID, "load-ev", "evt-1") {
		t.Fatal("empty event_id call must fail argument check")
	}
	snapWithToolCallID := evalkit.TraceSnapshot{ToolCalls: []evalkit.ToolCallRecord{
		{CallID: "load-ev", Arguments: `{"event_id":"evt-1","tool_call_id":"call-b"}`},
	}}
	if toolCallHasEventIDOnly(snapWithToolCallID, "load-ev", "evt-1") {
		t.Fatal("call carrying tool_call_id must fail event_id-only argument check")
	}

	const (
		sentinelA = "PAR-ALPHA"
		sentinelB = "PAR-BETA"
	)
	// Shared event_id: dropping B (only A returned) OR dropping A (only B returned) must both fail.
	onlyA := evalkit.RequestRecord{Messages: []model.Message{
		{Role: model.RoleTool, ToolID: "load-ev", Content: `{"messages":[{"tool_call_id":"call-a","content":"` + sentinelA + `"}]}`},
	}}
	if eventOnlyLoadDoesNotSilentlyDropResults(onlyA, "load-ev", sentinelA, sentinelB, true) {
		t.Fatal("silently returning only alpha on a shared event must fail")
	}
	onlyB := evalkit.RequestRecord{Messages: []model.Message{
		{Role: model.RoleTool, ToolID: "load-ev", Content: `{"messages":[{"tool_call_id":"call-b","content":"` + sentinelB + `"}]}`},
	}}
	if eventOnlyLoadDoesNotSilentlyDropResults(onlyB, "load-ev", sentinelA, sentinelB, true) {
		t.Fatal("silently returning only beta on a shared event must also fail (symmetric to dropping beta)")
	}
	// Distinct event_ids (not shared): returning B alone is valid.
	if !eventOnlyLoadDoesNotSilentlyDropResults(onlyB, "load-ev", sentinelA, sentinelB, false) {
		t.Fatal("returning beta when event_ids are distinct must pass")
	}
	// Standard fix 1: returning all choices (both A and B) passes.
	bothAB := evalkit.RequestRecord{Messages: []model.Message{
		{Role: model.RoleTool, ToolID: "load-ev", Content: `{"messages":[{"content":"` + sentinelA + `"},{"content":"` + sentinelB + `"}]}`},
	}}
	if !eventOnlyLoadDoesNotSilentlyDropResults(bothAB, "load-ev", sentinelA, sentinelB, true) {
		t.Fatal("returning both alpha and beta for a shared event_id-only load must pass")
	}
	// Standard fix 2: explicit multi-result disambiguation error requiring tool_call_id passes.
	explicitErr := evalkit.RequestRecord{Messages: []model.Message{
		{Role: model.RoleTool, ToolID: "load-ev", Content: "Error: event contains multiple tool results; specify tool_call_id"},
	}}
	if !eventOnlyLoadDoesNotSilentlyDropResults(explicitErr, "load-ev", sentinelA, sentinelB, true) {
		t.Fatal("explicit disambiguation error asking for tool_call_id must pass")
	}
	// Missing-argument error must NOT pass as disambiguation.
	missingEventIDErr := evalkit.RequestRecord{Messages: []model.Message{
		{Role: model.RoleTool, ToolID: "load-ev", Content: "Error: session load tool: event_id is required unless tool_call_id is provided"},
	}}
	if eventOnlyLoadDoesNotSilentlyDropResults(missingEventIDErr, "load-ev", sentinelA, sentinelB, true) {
		t.Fatal("missing event_id validation error must not pass")
	}
	// Not-found error mentioning tool_call_id must NOT pass as disambiguation.
	notFoundErr := evalkit.RequestRecord{Messages: []model.Message{
		{Role: model.RoleTool, ToolID: "load-ev", Content: `Error: session load tool: tool_call_id "call-b" not found in session`},
	}}
	if eventOnlyLoadDoesNotSilentlyDropResults(notFoundErr, "load-ev", sentinelA, sentinelB, true) {
		t.Fatal("tool_call_id not-found error must not pass")
	}
	// Unrelated error without mentioning tool_call_id must still fail.
	unrelatedErr := evalkit.RequestRecord{Messages: []model.Message{
		{Role: model.RoleTool, ToolID: "load-ev", Content: "Error: session not found"},
	}}
	if eventOnlyLoadDoesNotSilentlyDropResults(unrelatedErr, "load-ev", sentinelA, sentinelB, true) {
		t.Fatal("unrelated error must not pass")
	}
}
