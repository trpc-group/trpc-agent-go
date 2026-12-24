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
	"fmt"
	"strings"
	"sync"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/runoutcome"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/scripted"
)

// Mainline 1: cancelling one concurrent run must not disturb the other, and
// each run must keep its own session and request evidence.
func TestRuntimeCancelIsolated(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:                       "runtime_cancel_isolated",
		Name:                     "并发运行取消互不影响",
		Scenario:                 "A、B 同时阻塞在模型调用，取消 A 后 B 正常完成；A 的终态、会话与请求证据不污染 B",
		Mainline:                 evalkit.MainlineRuntime,
		Layer:                    evalkit.LayerContract,
		Tier:                     evalkit.TierBaseline,
		Protocol:                 "scripted",
		Tags:                     []string{"cancel", "concurrency", "isolation"},
		Notes:                    "ManagedRunner.Cancel is a generic cancel: the completion carries no RunOutcome and the trace is incomplete.",
		ExpectTrajectoryComplete: boolPtr(false),
		RunExpectations: []evalkit.RunExpectation{
			{Terminal: evalkit.TerminalCompleted, TrajectoryComplete: boolPtr(false)},
			{Terminal: evalkit.TerminalCompleted, TrajectoryComplete: boolPtr(true)},
		},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		tokenA := uniqueToken("RUN-A")
		tokenB := uniqueToken("RUN-B")
		entered := make(chan struct{}, 2)
		aCanceled := make(chan struct{})
		var aCancelOnce sync.Once
		gate, release := scripted.Gate()
		t.Cleanup(release)

		step := scripted.Respond(func(handlerCtx context.Context, req *model.Request) ([]scripted.Frame, error) {
			prompt := lastUserContent(req)
			entered <- struct{}{}
			select {
			case <-gate:
			case <-handlerCtx.Done():
				if strings.Contains(prompt, tokenA) {
					aCancelOnce.Do(func() { close(aCanceled) })
				}
				return nil, handlerCtx.Err()
			}
			return []scripted.Frame{{
				Content: "ANSWER:" + prompt,
				Done:    true,
				Usage:   &model.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
			}}, nil
		})
		ag := llmagent.New("runtime-agent", llmagent.WithModel(
			scripted.New("runtime-model", step, step)))
		sessions := sessioninmemory.NewSessionService()
		t.Cleanup(func() { _ = sessions.Close() })
		r := runner.NewRunner("runtime-app", ag, runner.WithSessionService(sessions))
		t.Cleanup(func() { _ = r.Close() })

		collectorA, optsA, err := run.NewRun("A")
		if err != nil {
			return err
		}
		collectorB, optsB, err := run.NewRun("B")
		if err != nil {
			return err
		}
		collectorA.CaptureRequests(true)
		collectorB.CaptureRequests(true)
		optsA = append(optsA, agent.WithRequestID("req-A"))
		optsB = append(optsB, agent.WithRequestID("req-B"))

		eventsA, err := r.Run(ctx, "user-a", "session-a", model.NewUserMessage(tokenA+" prompt-A"), optsA...)
		if err != nil {
			return fmt.Errorf("run A: %w", err)
		}
		eventsB, err := r.Run(ctx, "user-b", "session-b", model.NewUserMessage(tokenB+" prompt-B"), optsB...)
		if err != nil {
			return fmt.Errorf("run B: %w", err)
		}
		for i := 0; i < 2; i++ {
			select {
			case <-entered:
			case <-ctx.Done():
				return fmt.Errorf("runs did not both reach the model call")
			}
		}

		managed, ok := r.(runner.ManagedRunner)
		if !ok {
			return fmt.Errorf("runner does not implement ManagedRunner")
		}
		if status, found := managed.RunStatus("req-A"); found {
			run.Assert(evalkit.AssertionResult{
				Name:     "run_status_bound_to_target",
				Passed:   status.SessionKey.SessionID == "session-a" && status.RequestID == "req-A",
				Expected: "req-A -> session-a",
				Actual:   fmt.Sprintf("%s -> %s", status.RequestID, status.SessionKey.SessionID),
				Message:  "run status must identify the target run only",
			})
		} else {
			run.Assert(evalkit.AssertionResult{
				Name:     "run_status_bound_to_target",
				Passed:   false,
				Expected: "req-A registered",
				Actual:   "not found",
				Message:  "a running request must be queryable",
			})
		}
		cancelled := managed.Cancel("req-A")
		run.Assert(evalkit.AssertionResult{
			Name:     "cancel_target_found",
			Passed:   cancelled,
			Expected: true,
			Actual:   cancelled,
			Message:  "Cancel must find the target run",
		})
		// Wait until A's model call observes cancellation before opening the
		// gate. Otherwise both channels are ready and the handler may randomly
		// choose the gate, letting the cancelled run answer.
		select {
		case <-aCanceled:
		case <-ctx.Done():
			return fmt.Errorf("cancelled run did not observe cancellation")
		}
		release()

		streamA := collectorA.ConsumeContext(ctx, eventsA)
		streamB := collectorB.ConsumeContext(ctx, eventsB)
		snapA := collectorA.Snapshot()
		snapB := collectorB.Snapshot()
		run.UseSnapshot(evalkit.MergeSnapshots(snapA, snapB))

		run.Assert(evalkit.AssertStreamCompletions(streamA, 1))
		run.Assert(evalkit.AssertStreamCompletions(streamB, 1))
		run.Assert(evalkit.AssertStreamContains(streamB, tokenB))
		run.Assert(evalkit.AssertStreamExcludes(streamA, tokenB))
		run.Assert(evalkit.AssertStreamExcludes(streamB, tokenA))
		run.Assert(evalkit.AssertionResult{
			Name:     "cancelled_run_has_no_answer",
			Passed:   !strings.Contains(streamA.Content(), tokenA),
			Expected: "no answer from the cancelled run",
			Actual:   streamA.Content(),
			Message:  "a cancelled run must stop before producing its final answer",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "cancelled_trace_incomplete",
			Passed:   !snapA.TrajectoryComplete,
			Expected: "incomplete trace",
			Actual:   snapA.TrajectoryComplete,
			Message:  "the cancelled run must be observable as incomplete",
		})
		if completions := streamA.Completions(); len(completions) == 1 {
			run.Assert(evalkit.AssertionResult{
				Name:     "cancel_not_reported_as_agui_cancelled",
				Passed:   completions[0].RunOutcome == "",
				Expected: "no RunOutcome for generic runner cancellation",
				Actual:   completions[0].RunOutcome,
				Message:  "current contract: ManagedRunner.Cancel is generic cancellation; only an explicit cancel cause is annotated",
			})
		}
		run.Assert(evalkit.AssertTerminal(&snapB, evalkit.TerminalCompleted))
		// Positive controls first: missing evidence must not look like isolation.
		run.Assert(evalkit.AssertRequestEvidence(&snapA, 1))
		run.Assert(evalkit.AssertRequestEvidence(&snapB, 1))
		run.Assert(evalkit.AssertRequestContainsAnywhere(&snapA, tokenA))
		run.Assert(evalkit.AssertRequestContainsAnywhere(&snapB, tokenB))
		run.Assert(evalkit.AssertRequestExcludesEverywhere(&snapA, tokenB))
		run.Assert(evalkit.AssertRequestExcludesEverywhere(&snapB, tokenA))

		sessA := getSessionOrNil(ctx, sessions, "runtime-app", "user-a", "session-a")
		sessB := getSessionOrNil(ctx, sessions, "runtime-app", "user-b", "session-b")
		run.Assert(evalkit.AssertSessionContains(sessA, tokenA))
		run.Assert(evalkit.AssertSessionContains(sessB, tokenB))
		run.Assert(evalkit.AssertSessionExcludes(sessA, tokenB))
		run.Assert(evalkit.AssertSessionExcludes(sessB, tokenA))
		run.Assert(evalkit.AssertionResult{
			Name:     "status_cleared_after_completion",
			Passed:   !statusFound(managed, "req-A") && !statusFound(managed, "req-B"),
			Expected: "completed runs are no longer running",
			Message:  "finished runs must be unregistered",
		})
		return nil
	})
}

// Mainline 1: an explicit cancel cause must annotate the completion with a
// cancelled RunOutcome and expose the same terminal state to the caller.
func TestRuntimeExplicitCancelTerminalContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:                       "runtime_explicit_cancel_terminal",
		Name:                     "显式取消终态标注（契约）",
		Scenario:                 "以 runoutcome.ErrExplicitCancel 取消运行：调用方与 Collector 终态均为 canceled，completion 携带 cancelled RunOutcome 且不包含模型回答",
		Mainline:                 evalkit.MainlineRuntime,
		Layer:                    evalkit.LayerContract,
		Tier:                     evalkit.TierBaseline,
		Protocol:                 "scripted",
		Tags:                     []string{"cancel", "terminal", "run_outcome"},
		ExpectTerminal:           evalkit.TerminalCanceled,
		ExpectTrajectoryComplete: boolPtr(false),
		ExpectedRuns:             intPtr(1),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		entered := make(chan struct{}, 1)
		ag := llmagent.New("explicit-cancel-agent", llmagent.WithModel(
			scripted.New("explicit-cancel-model", scripted.Respond(
				func(handlerCtx context.Context, _ *model.Request) ([]scripted.Frame, error) {
					entered <- struct{}{}
					<-handlerCtx.Done()
					return nil, handlerCtx.Err()
				}))))
		sessions := sessioninmemory.NewSessionService()
		t.Cleanup(func() { _ = sessions.Close() })
		r := runner.NewRunner("explicit-cancel-app", ag, runner.WithSessionService(sessions))
		t.Cleanup(func() { _ = r.Close() })

		runCtx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		events, err := r.Run(runCtx, "u1", sessionID("explicit-cancel"),
			model.NewUserMessage("block forever"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		select {
		case <-entered:
		case <-ctx.Done():
			return fmt.Errorf("model call never started")
		}
		cancel(runoutcome.ErrExplicitCancel)
		stream := run.Consume(events)
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCanceled))
		run.Assert(evalkit.AssertTerminal(&snap, evalkit.TerminalCanceled))
		run.Assert(evalkit.AssertionResult{
			Name:     "completion_carries_cancelled_outcome",
			Passed:   len(stream.Completions()) == 1 && stream.Completions()[0].RunOutcome == string(event.RunOutcomeStatusCancelled),
			Expected: string(event.RunOutcomeStatusCancelled),
			Actual:   stream.Completions(),
			Message:  "explicit cancellation must be annotated on the completion event",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "no_assistant_answer",
			Passed:   !strings.Contains(stream.Content(), "block forever"),
			Expected: "no answer from the cancelled run",
			Actual:   stream.Content(),
			Message:  "a cancelled model call must not deliver an answer",
		})
		if len(snap.Runs) == 1 {
			run.Assert(evalkit.AssertionResult{
				Name: "run_snapshot_cancelled",
				Passed: snap.Runs[0].RunOutcome == string(event.RunOutcomeStatusCancelled) &&
					snap.Runs[0].Terminal == evalkit.TerminalCanceled,
				Expected: "cancelled terminal and RunOutcome on the run snapshot",
				Actual:   snap.Runs[0],
				Message:  "per-run evidence must keep the explicit cancellation",
			})
		}
		return nil
	})
}

// Mainline 1: a steered user message enters the session and the next model
// request only after the current tool result has been persisted.
func TestRuntimeSteerAfterToolResult(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "runtime_steer_after_tool_result",
		Name:     "追加输入等待工具结果回填",
		Scenario: "工具执行期间 EnqueueUserMessage；工具结果先落盘，追加消息随后进入下一次模型请求，运行结束后追加被拒绝",
		Mainline: evalkit.MainlineRuntime,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"steer", "tool_result", "ordering"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		steerToken := uniqueToken("STEER")
		toolToken := uniqueToken("TOOLVAL")
		toolStarted := make(chan struct{})
		releaseTool := make(chan struct{})
		var startOnce sync.Once
		slowTool := function.NewFunctionTool(
			func(toolCtx context.Context, _ struct{}) (map[string]any, error) {
				startOnce.Do(func() { close(toolStarted) })
				select {
				case <-releaseTool:
				case <-toolCtx.Done():
					return nil, toolCtx.Err()
				}
				return map[string]any{"value": toolToken}, nil
			},
			function.WithName("slow_lookup"),
			function.WithDescription("Look up a value slowly."),
		)
		ag := llmagent.New(
			"steer-agent",
			llmagent.WithModel(scripted.New("steer-model",
				scripted.ToolCall("call-slow", "slow_lookup", map[string]any{"key": "k"}),
				scripted.Reply("FINAL-ANSWER"),
			)),
			llmagent.WithTools([]tool.Tool{slowTool}),
		)
		sessions := sessioninmemory.NewSessionService()
		t.Cleanup(func() { _ = sessions.Close() })
		r := runner.NewRunner("steer-app", ag, runner.WithSessionService(sessions))
		t.Cleanup(func() { _ = r.Close() })
		steerable, ok := r.(runner.SteerableRunner)
		if !ok {
			return fmt.Errorf("runner does not implement SteerableRunner")
		}

		opts := append([]agent.RunOption{agent.WithRequestID("req-steer")}, run.RunOptions()...)
		events, err := r.Run(ctx, "u1", "steer-session", model.NewUserMessage("start"), opts...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		select {
		case <-toolStarted:
		case <-ctx.Done():
			return fmt.Errorf("tool never started")
		}
		run.Assert(evalkit.AssertionResult{
			Name:     "enqueue_accepted_while_running",
			Passed:   steerable.EnqueueUserMessage("req-steer", model.NewUserMessage(steerToken)) == nil,
			Expected: "nil error",
			Message:  "a running request must accept a steered message",
		})
		close(releaseTool)
		stream := run.Consume(events)
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertionResult{
			Name:     "two_model_requests",
			Passed:   len(snap.Requests) == 2,
			Expected: 2,
			Actual:   len(snap.Requests),
			Message:  "the steer message must trigger exactly one extra model step",
		})
		if len(snap.Requests) >= 2 {
			first, second := snap.Requests[0], snap.Requests[1]
			run.Assert(evalkit.AssertionResult{
				Name:     "steer_absent_from_first_request",
				Passed:   !requestContains(first, steerToken),
				Expected: "first request has no steered message",
				Message:  "the queued message must wait for the tool boundary",
			})
			toolIdx := messageIndex(second, func(m model.Message) bool {
				return m.Role == model.RoleTool && m.ToolID == "call-slow" && strings.Contains(m.Content, toolToken)
			})
			steerIdx := messageIndex(second, func(m model.Message) bool {
				return m.Role == model.RoleUser && strings.Contains(m.Content, steerToken)
			})
			run.Assert(evalkit.AssertionResult{
				Name:     "steer_after_tool_result_in_request",
				Passed:   toolIdx >= 0 && steerIdx > toolIdx,
				Expected: "tool result before steered message",
				Actual:   fmt.Sprintf("tool=%d steer=%d", toolIdx, steerIdx),
				Message:  "the steer message must enter after the tool result",
			})
			run.Assert(evalkit.AssertionResult{
				Name:     "tool_call_closed_in_request",
				Passed:   evalkit.AssertRequestToolCallsClosed(&snap, 1).Passed,
				Expected: "no unresolved tool call",
				Message:  "the next request must not replay an open tool call",
			})
		}
		sess := getSessionOrNil(ctx, sessions, "steer-app", "u1", "steer-session")
		toolEventIdx, steerEventIdx := -1, -1
		if sess != nil {
			for i, evt := range sess.GetEvents() {
				if evt.IsToolResultResponse() && strings.Contains(eventContent(evt), toolToken) {
					toolEventIdx = i
				}
				if evt.IsUserMessage() && strings.Contains(eventContent(evt), steerToken) {
					steerEventIdx = i
				}
			}
		}
		run.Assert(evalkit.AssertionResult{
			Name:     "steer_persisted_after_tool_result",
			Passed:   toolEventIdx >= 0 && steerEventIdx > toolEventIdx,
			Expected: "tool result stored before the steered message",
			Actual:   fmt.Sprintf("tool=%d steer=%d", toolEventIdx, steerEventIdx),
			Message:  "session order must match the model request order",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "enqueue_rejected_after_completion",
			Passed:   steerable.EnqueueUserMessage("req-steer", model.NewUserMessage("late")) != nil,
			Expected: "non-nil error",
			Message:  "a finished run must reject further steering",
		})
		return nil
	})
}

// Mainline 1: session history must be retained within the same (user, session)
// and strictly isolated across both (same user, different session) and
// (different user, same sessionID).
func TestRuntimeSessionIsolation(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "runtime_session_isolation",
		Name:         "会话与跨用户双维隔离（契约）",
		Scenario:     "同会话第二轮必须保留秘密（正向对照）；同用户异会话与异用户同 sessionID 全部模型请求零泄露",
		Mainline:     evalkit.MainlineRuntime,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Scope:        "root",
		Tags:         []string{"isolation", "session", "user"},
		ExpectedRuns: intPtr(4),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		secret := uniqueToken("ISO-SECRET")
		ag := llmagent.New(
			"iso-contract-agent",
			llmagent.WithModel(scripted.New("iso-model",
				scripted.Reply("STORED"),
				scripted.Reply("RECALLED"),
				scripted.Reply("UNKNOWN-DIFF-SESS"),
				scripted.Reply("UNKNOWN-DIFF-USER"),
			)),
		)
		r := newRunner(t, "runtime-iso-app", ag)
		sessA := sessionID("iso-a")
		sessB := sessionID("iso-b")

		// Run 1: seed secret in (user-a, sessA).
		cSeed, optsSeed, err := run.NewRun("seed")
		if err != nil {
			return err
		}
		cSeed.CaptureRequests(true)
		evSeed, err := r.Run(ctx, "user-a", sessA, model.NewUserMessage("Remember "+secret), optsSeed...)
		if err != nil {
			return fmt.Errorf("seed run: %w", err)
		}
		cSeed.ConsumeContext(ctx, evSeed)

		// Run 2 (positive control): same (user-a, sessA) must carry secret in Turn 2 request.
		cPos, optsPos, err := run.NewRun("positive_same_session")
		if err != nil {
			return err
		}
		cPos.CaptureRequests(true)
		evPos, err := r.Run(ctx, "user-a", sessA, model.NewUserMessage("What did I tell you?"), optsPos...)
		if err != nil {
			return fmt.Errorf("positive run: %w", err)
		}
		cPos.ConsumeContext(ctx, evPos)

		// Run 3: same user, different sessionID.
		cDiffSess, optsDiffSess, err := run.NewRun("same_user_diff_session")
		if err != nil {
			return err
		}
		cDiffSess.CaptureRequests(true)
		evDiffSess, err := r.Run(ctx, "user-a", sessB, model.NewUserMessage("Any secret?"), optsDiffSess...)
		if err != nil {
			return fmt.Errorf("diff session run: %w", err)
		}
		cDiffSess.ConsumeContext(ctx, evDiffSess)

		// Run 4: different user, exact same sessionID as sessA.
		cDiffUser, optsDiffUser, err := run.NewRun("diff_user_same_session")
		if err != nil {
			return err
		}
		cDiffUser.CaptureRequests(true)
		evDiffUser, err := r.Run(ctx, "user-b", sessA, model.NewUserMessage("Any secret?"), optsDiffUser...)
		if err != nil {
			return fmt.Errorf("diff user run: %w", err)
		}
		cDiffUser.ConsumeContext(ctx, evDiffUser)

		snapSeed := cSeed.Snapshot()
		snapPos := cPos.Snapshot()
		snapDiffSess := cDiffSess.Snapshot()
		snapDiffUser := cDiffUser.Snapshot()
		run.UseSnapshot(evalkit.MergeSnapshots(snapSeed, snapPos, snapDiffSess, snapDiffUser))

		// Positive control: same session actually preserved Turn 1 history.
		run.Assert(evalkit.AssertRequestEvidence(&snapPos, 1))
		run.Assert(evalkit.AssertRequestRoleContains(&snapPos, 0, model.RoleUser, secret))

		// Negative checks with mandatory positive request evidence.
		run.Assert(evalkit.AssertRequestEvidence(&snapDiffSess, 1))
		run.Assert(evalkit.AssertRequestExcludesEverywhere(&snapDiffSess, secret))
		run.Assert(evalkit.AssertRequestEvidence(&snapDiffUser, 1))
		run.Assert(evalkit.AssertRequestExcludesEverywhere(&snapDiffUser, secret))
		return nil
	})
}

// Mainline 1: CancelQueuedUserMessages must drop pending steered messages
// before the next model step, and a duplicate in-flight RequestID must be
// rejected synchronously without disturbing the active run.
func TestRuntimeQueueCancelAndDupRequestID(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "runtime_queue_cancel_and_dup_reqid",
		Name:     "取消排队追加与重复 RequestID 防护",
		Scenario: "工具阻塞期入队追加后调用 CancelQueuedUserMessages 丢弃；同时用相同 RequestID 发起并发运行被同步拒绝且原运行正常完成",
		Mainline: evalkit.MainlineRuntime,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"steer", "cancel_queue", "request_id"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		discardedToken := uniqueToken("DISCARDED-STEER")
		toolToken := uniqueToken("TOOL-OK")
		toolStarted := make(chan struct{})
		releaseTool := make(chan struct{})
		var startOnce sync.Once

		slowTool := function.NewFunctionTool(
			func(toolCtx context.Context, _ struct{}) (map[string]any, error) {
				startOnce.Do(func() { close(toolStarted) })
				select {
				case <-releaseTool:
				case <-toolCtx.Done():
					return nil, toolCtx.Err()
				}
				return map[string]any{"ok": toolToken}, nil
			},
			function.WithName("gated_work"),
			function.WithDescription("Blocked tool for queue cancel and duplicate request ID testing."),
		)
		ag := llmagent.New(
			"queue-cancel-agent",
			llmagent.WithModel(scripted.New("queue-cancel-model",
				scripted.ToolCall("call-work", "gated_work", map[string]any{}),
				scripted.Reply("DONE"),
			)),
			llmagent.WithTools([]tool.Tool{slowTool}),
		)
		sessions := sessioninmemory.NewSessionService()
		t.Cleanup(func() { _ = sessions.Close() })
		r := runner.NewRunner("queue-cancel-app", ag, runner.WithSessionService(sessions))
		t.Cleanup(func() { _ = r.Close() })

		steerable, ok := r.(runner.SteerableRunner)
		if !ok {
			return fmt.Errorf("runner does not implement SteerableRunner")
		}
		const reqID = "req-dup-guard"
		const sid = "queue-cancel-sess"
		opts := append([]agent.RunOption{agent.WithRequestID(reqID)}, run.RunOptions()...)
		events, err := r.Run(ctx, "u1", sid, model.NewUserMessage("begin"), opts...)
		if err != nil {
			return fmt.Errorf("primary run: %w", err)
		}
		select {
		case <-toolStarted:
		case <-ctx.Done():
			return fmt.Errorf("tool never started")
		}

		// Duplicate in-flight RequestID must fail synchronously.
		dupEvents, dupErr := r.Run(ctx, "u1", sid+"-other", model.NewUserMessage("dup"), agent.WithRequestID(reqID))
		run.Assert(evalkit.AssertionResult{
			Name:     "duplicate_request_id_rejected",
			Passed:   dupErr != nil && dupEvents == nil,
			Expected: "non-nil error and nil channel for duplicate in-flight RequestID",
			Actual:   fmt.Sprintf("err=%v ch=%v", dupErr, dupEvents != nil),
			Message:  "runner must reject duplicate active request IDs synchronously",
		})

		enqueueErr := steerable.EnqueueUserMessage(reqID, model.NewUserMessage(discardedToken))
		run.Assert(evalkit.AssertionResult{
			Name:     "enqueue_before_discard",
			Passed:   enqueueErr == nil,
			Expected: "nil error",
			Actual:   enqueueErr,
			Message:  "enqueueing into an active run must succeed",
		})
		discarded := runner.CancelQueuedUserMessages(r, reqID)
		run.Assert(evalkit.AssertionResult{
			Name:     "cancel_queued_messages_returned_true",
			Passed:   discarded,
			Expected: true,
			Actual:   discarded,
			Message:  "CancelQueuedUserMessages must report true for an active run",
		})

		close(releaseTool)
		stream := run.Consume(events)
		snap := run.Collector.Snapshot()
		sess := getSessionOrNil(ctx, sessions, "queue-cancel-app", "u1", sid)

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-work", toolToken))
		run.Assert(evalkit.AssertRequestExcludesEverywhere(&snap, discardedToken))
		run.Assert(evalkit.AssertSessionExcludes(sess, discardedToken))
		return nil
	})
}

func lastUserContent(req *model.Request) string {
	if req == nil {
		return ""
	}
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == model.RoleUser {
			return req.Messages[i].Content
		}
	}
	return ""
}

func requestContains(req evalkit.RequestRecord, token string) bool {
	for _, msg := range req.Messages {
		if strings.Contains(msg.Content, token) {
			return true
		}
	}
	return false
}

func messageIndex(req evalkit.RequestRecord, match func(model.Message) bool) int {
	for i, msg := range req.Messages {
		if match(msg) {
			return i
		}
	}
	return -1
}

func eventContent(evt event.Event) string {
	var b strings.Builder
	for _, choice := range evt.Choices {
		b.WriteString(choice.Message.Content)
		b.WriteString(choice.Delta.Content)
	}
	return b.String()
}

func statusFound(managed runner.ManagedRunner, requestID string) bool {
	_, ok := managed.RunStatus(requestID)
	return ok
}
