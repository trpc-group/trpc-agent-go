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
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/plugin"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/scripted"
)

// Mainline 2: compaction must keep placeholder event IDs stable so a later
// targeted recovery loads exactly the requested tool result into the next
// model request, while the other result stays compacted.
func TestContextCompactionTargetedRecovery(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "context_compaction_targeted_recovery",
		Name:         "压缩后按 event_id 定向恢复",
		Scenario:     "顺序产生 A、B 两个大工具结果并都被压缩；第三轮只恢复 B，后续请求包含 B 原文、A 仍是占位符",
		Mainline:     evalkit.MainlineContext,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Tags:         []string{"compaction", "recovery", "session_load"},
		Timeout:      "30s",
		ExpectedRuns: intPtr(3),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		sentinelA := uniqueToken("SENTINEL-A")
		sentinelB := uniqueToken("SENTINEL-B")

		modelStep := func(req *model.Request) ([]scripted.Frame, error) {
			placeholderB, eventB := findPlaceholderForTool(req, "call-b")
			if placeholderB == "" || eventB == "" {
				return nil, fmt.Errorf("compaction placeholder for call-b not found")
			}
			return []scripted.Frame{{
				ToolCalls: []model.ToolCall{{
					ID:   "call-load-b",
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      "session_load",
						Arguments: []byte(fmt.Sprintf(`{"event_id":%q,"content_limit":65536}`, eventB)),
					},
				}},
				Done:  false,
				Usage: &model.Usage{PromptTokens: 30, CompletionTokens: 10, TotalTokens: 40},
			}}, nil
		}
		ag := llmagent.New(
			"compaction-contract-agent",
			llmagent.WithModel(scripted.New("compaction-contract-model",
				scripted.ToolCall("call-a", "large_log_a", largeLogArgs{Lines: 240}),
				scripted.Reply("A-DONE"),
				scripted.ToolCall("call-b", "large_log_b", largeLogArgs{Lines: 240}),
				scripted.Reply("B-DONE"),
				scripted.Respond(func(_ context.Context, req *model.Request) ([]scripted.Frame, error) {
					return modelStep(req)
				}),
				scripted.Reply("RECOVERED"),
			)),
			llmagent.WithTools([]tool.Tool{
				largeTokenLogTool("large_log_a", sentinelA),
				largeTokenLogTool("large_log_b", sentinelB),
			}),
			llmagent.WithEnableContextCompaction(true),
			llmagent.WithContextCompactionKeepRecentRequests(0),
			llmagent.WithContextCompactionToolResultMaxTokens(80),
			llmagent.WithEnableOnDemandSession(true),
		)
		sessions := sessioninmemory.NewSessionService()
		t.Cleanup(func() { _ = sessions.Close() })
		r := runner.NewRunner("compaction-contract-app", ag, runner.WithSessionService(sessions))
		t.Cleanup(func() { _ = r.Close() })
		opts := run.RunOptions()

		for _, prompt := range []string{"collect the first log", "collect the second log"} {
			events, err := r.Run(ctx, "u1", "compaction-contract", model.NewUserMessage(prompt), opts...)
			if err != nil {
				return fmt.Errorf("collect turn: %w", err)
			}
			stream := run.Consume(events)
			if stream.Terminal() != evalkit.TerminalCompleted {
				return fmt.Errorf("collect turn terminal: %s", stream.Terminal())
			}
		}
		events3, err := r.Run(ctx, "u1", "compaction-contract", model.NewUserMessage("recover the second log only"), opts...)
		if err != nil {
			return fmt.Errorf("recover turn: %w", err)
		}
		stream := run.Consume(events3)
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertionResult{
			Name:     "placeholder_b_present",
			Passed:   placeholderForTool(snap, "call-b") != "",
			Expected: "call-b compacted to a placeholder with event_id",
			Actual:   placeholderForTool(snap, "call-b"),
			Message:  "turn 2 must see the compacted form of call-b",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "targeted_load_used_placeholder_event_id",
			Passed:   loadTargetsPlaceholder(snap, "call-b"),
			Expected: "session_load event_id equals call-b placeholder event_id",
			Actual:   sessionLoadArgs(snap),
			Message:  "recovery must target the placeholder's event",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "pre_recovery_both_compacted",
			Passed:   bothPlaceholdersWithoutOriginals(snap, sentinelA, sentinelB),
			Expected: "a request where both results are [elided] and neither original is present",
			Actual:   requestPresenceSummary(snap, sentinelA, sentinelB),
			Message:  "both results must be compacted before targeted recovery",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "recovery_request_captured",
			Passed:   len(snap.Requests) > 0 && requestHasToolResult(snap.Requests[len(snap.Requests)-1], "call-load-b"),
			Expected: "a request after session_load with ToolID=call-load-b",
			Actual:   len(snap.Requests),
			Message:  "targeted recovery must add a model request after session_load",
		})
		if len(snap.Requests) > 0 {
			last := snap.Requests[len(snap.Requests)-1]
			run.Assert(evalkit.AssertionResult{
				Name:     "recovered_b_in_load_result",
				Passed:   requestToolContains(last, "call-load-b", sentinelB),
				Expected: "role=tool ToolID=call-load-b contains " + sentinelB,
				Actual:   lastRequestSummary(last),
				Message:  "the recovered content must enter the model request as the load result",
			})
			run.Assert(evalkit.AssertionResult{
				Name:     "a_still_compacted",
				Passed:   requestContainsPlaceholder(last, "call-a") && !requestContains(last, sentinelA),
				Expected: "call-a stays [elided] and its sentinel is absent",
				Actual:   lastRequestSummary(last),
				Message:  "targeted recovery must not load the other result",
			})
		}
		return nil
	})
}

// Mainline 2: KeepRecentRequests(1) protects the request that produced the
// recovered session_load result. It stays intact on the next request and is
// reclaimed by Pass 1 only after it leaves the protected window.
func TestContextCompactionKeepRecentWindowContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "context_compaction_keep_recent_window",
		Name:         "KeepRecentRequests 窗口保护与回收（契约）",
		Scenario:     "默认 KeepRecentRequests(1)：session_load 恢复结果在下一轮请求保持原文，离开保护窗后被 Pass 1 重新压成占位符",
		Mainline:     evalkit.MainlineContext,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Tags:         []string{"compaction", "recovery", "keep_recent_requests"},
		ExpectedRuns: intPtr(3),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		sentinel := uniqueToken("KEEP-RECENT")
		const appName = "compaction-keep-recent-app"
		const userID = "u1"
		const sid = "compaction-keep-recent"
		sessions := sessioninmemory.NewSessionService()
		t.Cleanup(func() { _ = sessions.Close() })
		seedCompactionSessionEvent(t, ctx, sessions, appName, userID, sid, "seed-event-keep-recent",
			strings.Repeat("seed payload line for compaction ", 400)+sentinel)

		ag := llmagent.New(
			"compaction-keep-recent-agent",
			llmagent.WithModel(scripted.New("compaction-keep-recent-model",
				sessionLoadStep("call-load", "seed-event-keep-recent"),
				scripted.Reply("RECOVERED"),
				scripted.Reply("KEEP-WINDOW"),
				scripted.Reply("RECLAIM-WINDOW"),
			)),
			llmagent.WithEnableContextCompaction(true),
			llmagent.WithContextCompactionToolResultMaxTokens(80),
			llmagent.WithEnableOnDemandSession(true),
		)
		r := runner.NewRunner(appName, ag, runner.WithSessionService(sessions))
		t.Cleanup(func() { _ = r.Close() })

		for _, prompt := range []string{"recover the seed", "keep window", "leave window"} {
			ev, err := r.Run(ctx, userID, sid, model.NewUserMessage(prompt), run.RunOptions()...)
			if err != nil {
				return fmt.Errorf("run %q: %w", prompt, err)
			}
			run.Consume(ev)
		}
		snap := run.Collector.Snapshot()
		run.Assert(evalkit.AssertRequestEvidence(&snap, 4))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-load", sentinel))
		run.Assert(evalkit.AssertionResult{
			Name:     "protected_window_keeps_session_load",
			Passed:   len(snap.Requests) > 2 && requestToolContains(snap.Requests[2], "call-load", sentinel),
			Expected: "session_load result intact inside KeepRecentRequests(1)",
			Actual:   lastRequestSummary(snap.Requests[len(snap.Requests)-1]),
			Message:  "the protected request must not be recompacted",
		})
		run.Assert(evalkit.AssertionResult{
			Name: "expired_window_recompacts_session_load",
			Passed: len(snap.Requests) > 3 &&
				requestContainsPlaceholder(snap.Requests[3], "call-load") &&
				!requestToolContains(snap.Requests[3], "call-load", sentinel),
			Expected: "session_load result compacted after leaving the protected window",
			Actual:   lastRequestSummary(snap.Requests[len(snap.Requests)-1]),
			Message:  "Pass 1 must reclaim historical results once they leave the window",
		})
		run.Assert(evalkit.AssertRequestToolCallsClosed(&snap, 3))
		return nil
	})
}

// Mainline 2: KeepToolNames is the explicit long-term retention policy. Even
// with KeepRecentRequests(0), session_load stays intact while a non-whitelisted
// large_log result is still compacted by Pass 1.
func TestContextCompactionKeepToolNamesContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "context_compaction_keep_tool_names",
		Name:         "KeepToolNames 显式长期保留（契约）",
		Scenario:     "KeepRecentRequests(0) + KeepToolNames=[session_load]：Turn 3 session_load 保持原文，未列入白名单的 large_log 正常压缩",
		Mainline:     evalkit.MainlineContext,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Tags:         []string{"compaction", "recovery", "keep_tool_names"},
		ExpectedRuns: intPtr(2),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		loadedSentinel := uniqueToken("KEEP-TOOL")
		logSentinel := uniqueToken("COMPACT-LOG")
		const appName = "compaction-keep-tool-app"
		const userID = "u1"
		const sid = "compaction-keep-tool"
		sessions := sessioninmemory.NewSessionService()
		t.Cleanup(func() { _ = sessions.Close() })
		seedCompactionSessionEvent(t, ctx, sessions, appName, userID, sid, "seed-event-keep-tool",
			strings.Repeat("seed payload line for compaction ", 400)+loadedSentinel)

		ag := llmagent.New(
			"compaction-keep-tool-agent",
			llmagent.WithModel(scripted.New("compaction-keep-tool-model",
				scripted.ToolCall("call-log", "large_log", largeLogArgs{Lines: 240}),
				sessionLoadStep("call-load", "seed-event-keep-tool"),
				scripted.Reply("RECOVERED"),
				scripted.Reply("REPEAT"),
			)),
			llmagent.WithTools([]tool.Tool{largeTokenLogTool("large_log", logSentinel)}),
			llmagent.WithEnableContextCompaction(true),
			llmagent.WithContextCompactionKeepRecentRequests(0),
			llmagent.WithContextCompactionToolResultMaxTokens(80),
			llmagent.WithToolResultCompactionConfig(&llmagent.ToolResultCompactionConfig{
				KeepToolNames: []string{"session_load"},
			}),
			llmagent.WithEnableOnDemandSession(true),
		)
		r := runner.NewRunner(appName, ag, runner.WithSessionService(sessions))
		t.Cleanup(func() { _ = r.Close() })

		for _, prompt := range []string{"collect and recover", "repeat"} {
			ev, err := r.Run(ctx, userID, sid, model.NewUserMessage(prompt), run.RunOptions()...)
			if err != nil {
				return fmt.Errorf("run %q: %w", prompt, err)
			}
			run.Consume(ev)
		}
		snap := run.Collector.Snapshot()
		run.Assert(evalkit.AssertRequestEvidence(&snap, 3))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 2, "call-load", loadedSentinel))
		run.Assert(evalkit.AssertionResult{
			Name:     "keep_tool_names_retains_session_load",
			Passed:   len(snap.Requests) > 3 && requestToolContains(snap.Requests[3], "call-load", loadedSentinel),
			Expected: "session_load result retained by KeepToolNames",
			Actual:   lastRequestSummary(snap.Requests[len(snap.Requests)-1]),
			Message:  "a whitelisted tool result must bypass Pass 1",
		})
		run.Assert(evalkit.AssertionResult{
			Name: "non_whitelisted_tool_still_compacted",
			Passed: len(snap.Requests) > 3 &&
				requestContainsPlaceholder(snap.Requests[3], "call-log") &&
				!requestToolContains(snap.Requests[3], "call-log", logSentinel),
			Expected: "large_log result replaced by a placeholder",
			Actual:   lastRequestSummary(snap.Requests[len(snap.Requests)-1]),
			Message:  "KeepToolNames must not disable compaction for other tools",
		})
		return nil
	})
}

// Mainline 2: Pass 2 never truncates a session_load result, even when it is in
// the current request and exceeds OversizedToolResultMaxTokens.
func TestContextCompactionSessionLoadPass2ExemptContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "context_compaction_session_load_pass2_exempt",
		Name:         "session_load 当轮 Pass 2 豁免（契约）",
		Scenario:     "开启 OversizedToolResultMaxTokens 时，当前轮 session_load 结果保持原文，而同轮 large_log 结果被头尾截断",
		Mainline:     evalkit.MainlineContext,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Tags:         []string{"compaction", "recovery", "pass2", "oversized_tool_result"},
		ExpectedRuns: intPtr(1),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		loadedSentinel := uniqueToken("PASS2-LOAD")
		logSentinel := uniqueToken("PASS2-LOG")
		const appName = "compaction-pass2-app"
		const userID = "u1"
		const sid = "compaction-pass2"
		sessions := sessioninmemory.NewSessionService()
		t.Cleanup(func() { _ = sessions.Close() })
		seedCompactionSessionEvent(t, ctx, sessions, appName, userID, sid, "seed-event-pass2",
			strings.Repeat("seed payload line for compaction ", 400)+loadedSentinel)

		ag := llmagent.New(
			"compaction-pass2-agent",
			llmagent.WithModel(scripted.New("compaction-pass2-model",
				scripted.ToolCall("call-log", "large_log", largeLogArgs{Lines: 240}),
				sessionLoadStep("call-load", "seed-event-pass2"),
				scripted.Reply("DONE"),
			)),
			llmagent.WithTools([]tool.Tool{largeTokenLogTool("large_log", logSentinel)}),
			llmagent.WithEnableContextCompaction(true),
			llmagent.WithContextCompactionKeepRecentRequests(0),
			llmagent.WithContextCompactionToolResultMaxTokens(0),
			llmagent.WithContextCompactionOversizedToolResultMaxTokens(80),
			llmagent.WithEnableOnDemandSession(true),
		)
		r := runner.NewRunner(appName, ag, runner.WithSessionService(sessions))
		t.Cleanup(func() { _ = r.Close() })

		ev, err := r.Run(ctx, userID, sid, model.NewUserMessage("recover and truncate"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		run.Consume(ev)
		snap := run.Collector.Snapshot()
		run.Assert(evalkit.AssertRequestEvidence(&snap, 3))
		last := snap.Requests[len(snap.Requests)-1]
		run.Assert(evalkit.AssertionResult{
			Name:     "session_load_exempt_from_pass2",
			Passed:   requestToolContains(last, "call-load", loadedSentinel) && !requestToolContains(last, "call-load", "characters truncated"),
			Expected: "session_load result intact in the current request",
			Actual:   lastRequestSummary(last),
			Message:  "Pass 2 must skip session_load recovery payloads",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "other_oversized_tool_truncated",
			Passed:   requestToolContains(last, "call-log", "characters truncated"),
			Expected: "large_log result truncated with a marker",
			Actual:   lastRequestSummary(last),
			Message:  "Pass 2 must still apply to other oversized tool results",
		})
		return nil
	})
}

// Mainline 2: single-batch parallel tool results A and B share one event_id;
// targeted recovery using event_id + tool_call_id from B's placeholder must
// return only B, while an event_id-only load must not silently drop B and
// return only A.
func TestContextCompactionParallelToolsRecoveryContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "context_compaction_parallel_tools_recovery",
		Name:         "同批并行工具压缩定向恢复（契约）",
		Scenario:     "同批并行产生 A、B 大结果并被压缩：传 event_id+tool_call_id 必须精准取回 B 且不含 A；仅传 event_id 不得静默丢弃 B 只返回 A",
		Mainline:     evalkit.MainlineContext,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Tags:         []string{"compaction", "parallel"},
		ExpectedRuns: intPtr(2),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		sentinelA := uniqueToken("PAR-ALPHA")
		sentinelB := uniqueToken("PAR-BETA")
		var (
			observedEventA      string
			observedEventB      string
			observedToolCallIDB string
		)
		ag := llmagent.New(
			"compaction-parallel-agent",
			llmagent.WithModel(scripted.New("compaction-parallel-model",
				scripted.ToolCalls(
					scripted.ToolCallSpec{ID: "call-a", Name: "large_log_a", Args: largeLogArgs{Lines: 240}},
					scripted.ToolCallSpec{ID: "call-b", Name: "large_log_b", Args: largeLogArgs{Lines: 240}},
				),
				scripted.Reply("BOTH-DONE"),
				scripted.Respond(func(_ context.Context, req *model.Request) ([]scripted.Frame, error) {
					_, eventA := findPlaceholderForTool(req, "call-a")
					placeholderB, eventB := findPlaceholderForTool(req, "call-b")
					if placeholderB == "" || eventB == "" {
						return nil, fmt.Errorf("compaction placeholder for call-b not found")
					}
					toolCallIDB := extractPlaceholderField(placeholderB, "tool_call_id")
					observedEventA = eventA
					observedEventB = eventB
					observedToolCallIDB = toolCallIDB
					targetedArgs, _ := json.Marshal(map[string]any{
						"event_id":      eventB,
						"tool_call_id":  toolCallIDB,
						"content_limit": 65536,
					})
					eventOnlyArgs, _ := json.Marshal(map[string]any{
						"event_id":      eventB,
						"content_limit": 65536,
					})
					return []scripted.Frame{{
						ToolCalls: []model.ToolCall{
							{
								ID:   "call-load-b-targeted",
								Type: "function",
								Function: model.FunctionDefinitionParam{
									Name:      "session_load",
									Arguments: targetedArgs,
								},
							},
							{
								ID:   "call-load-b-event-only",
								Type: "function",
								Function: model.FunctionDefinitionParam{
									Name:      "session_load",
									Arguments: eventOnlyArgs,
								},
							},
						},
						Done:  false,
						Usage: &model.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30},
					}}, nil
				}),
				scripted.Reply("BETA-RECOVERED"),
			)),
			llmagent.WithTools([]tool.Tool{
				largeTokenLogTool("large_log_a", sentinelA),
				largeTokenLogTool("large_log_b", sentinelB),
			}),
			llmagent.WithEnableParallelTools(true),
			llmagent.WithEnableContextCompaction(true),
			llmagent.WithContextCompactionKeepRecentRequests(0),
			llmagent.WithContextCompactionToolResultMaxTokens(80),
			llmagent.WithEnableOnDemandSession(true),
		)
		r := newRunner(t, "compaction-parallel-app", ag)
		opts := run.RunOptions()
		for _, prompt := range []string{"collect both", "recover beta"} {
			ev, err := r.Run(ctx, "u1", "par-compact-sess", model.NewUserMessage(prompt), opts...)
			if err != nil {
				return fmt.Errorf("run %q: %w", prompt, err)
			}
			run.Consume(ev)
		}
		snap := run.Collector.Snapshot()
		run.Assert(evalkit.AssertionResult{
			Name:     "placeholder_exposes_tool_call_id",
			Passed:   observedToolCallIDB == "call-b",
			Expected: "call-b",
			Actual:   observedToolCallIDB,
			Message:  "compacted placeholder for B must expose its tool_call_id field",
		})
		run.Assert(evalkit.AssertToolResultInRequest(&snap, -1, "call-load-b-targeted", sentinelB))
		if len(snap.Requests) > 0 {
			last := snap.Requests[len(snap.Requests)-1]
			run.Assert(evalkit.AssertionResult{
				Name:     "targeted_recovery_omits_alpha",
				Passed:   !requestToolContains(last, "call-load-b-targeted", sentinelA),
				Expected: "call-load-b-targeted must not return alpha payload",
				Actual:   lastRequestSummary(last),
				Message:  "targeted recovery with tool_call_id must return only beta without alpha",
			})
			sharedEvent := assertParallelRecoveryEvent(observedEventA, observedEventB)
			run.Assert(sharedEvent)
			if !sharedEvent.Passed {
				return nil
			}
			eventOnlyPassed := toolCallHasEventIDOnly(snap, "call-load-b-event-only", observedEventB) &&
				eventOnlyLoadDoesNotSilentlyDropResults(last, "call-load-b-event-only", sentinelA, sentinelB, true)
			run.Assert(evalkit.AssertionResult{
				Name:     "event_id_only_does_not_silently_drop_results",
				Passed:   eventOnlyPassed,
				Expected: "event_id-only session_load returns all results in the shared event (both alpha and beta) or a multi-result disambiguation error requiring tool_call_id",
				Actual:   lastRequestSummary(last),
				Message:  "session_load with only event_id on a shared parallel tool event must not silently drop any sibling tool result",
			})
		}
		return nil
	})
}

// Mainline 2: multi-turn history must project Turn 1 user + assistant messages
// exactly once in order, followed by the current Turn 2 user message last.
func TestContextMultiturnHistoryOrder(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "context_multiturn_history_order",
		Name:         "多轮历史投影顺序与唯一性",
		Scenario:     "第二轮请求中 Turn 1 用户与助手消息各出现且仅出现一次，当前输入排在最后",
		Mainline:     evalkit.MainlineContext,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Tags:         []string{"history", "multiturn"},
		ExpectedRuns: intPtr(2),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		u1Tok := uniqueToken("U1")
		a1Tok := uniqueToken("A1")
		u2Tok := uniqueToken("U2")

		ag := llmagent.New(
			"multiturn-order-agent",
			llmagent.WithModel(scripted.New("multiturn-model",
				scripted.Reply("ACK-"+a1Tok),
				scripted.Reply("FINAL-"+u1Tok),
			)),
		)
		r := newRunner(t, "multiturn-order-app", ag)
		sid := sessionID("mt-order")
		for _, msg := range []string{"first " + u1Tok, "second " + u2Tok} {
			ev, err := r.Run(ctx, "u1", sid, model.NewUserMessage(msg), run.RunOptions()...)
			if err != nil {
				return fmt.Errorf("run: %w", err)
			}
			run.Consume(ev)
		}
		snap := run.Collector.Snapshot()
		run.Assert(evalkit.AssertRequestEvidence(&snap, 2))
		if len(snap.Requests) >= 2 {
			req2 := snap.Requests[1]
			u1Idx, a1Idx, u2Idx := -1, -1, -1
			u1Hits, a1Hits, u2Hits := 0, 0, 0
			for i, m := range req2.Messages {
				if m.Role == model.RoleUser && strings.Contains(m.Content, u1Tok) {
					u1Idx = i
					u1Hits++
				}
				if m.Role == model.RoleAssistant && strings.Contains(m.Content, a1Tok) {
					a1Idx = i
					a1Hits++
				}
				if m.Role == model.RoleUser && strings.Contains(m.Content, u2Tok) {
					u2Idx = i
					u2Hits++
				}
			}
			run.Assert(evalkit.AssertionResult{
				Name:     "turn2_history_exact_cardinality_and_order",
				Passed:   u1Hits == 1 && a1Hits == 1 && u2Hits == 1 && u1Idx < a1Idx && a1Idx < u2Idx && u2Idx == len(req2.Messages)-1,
				Expected: "u1(1) < a1(1) < u2(1, last)",
				Actual:   fmt.Sprintf("u1=%d(%d) a1=%d(%d) u2=%d(%d) total=%d", u1Idx, u1Hits, a1Idx, a1Hits, u2Idx, u2Hits, len(req2.Messages)),
				Message:  "Turn 2 request must preserve exact chronological history without duplication",
			})
		}
		return nil
	})
}

// Mainline 2: placeholder substitution (required, optional present, optional
// missing) and UTC time awareness injection into the system prompt.
func TestContextPlaceholderAndTimeAwareContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "context_placeholder_and_timeaware",
		Name:     "占位符替换与时间注入（契约）",
		Scenario: "校验 {project_code}、{user:region?}、缺失可选占位符 {user:missing?} 及 UTC 时间精确注入 RoleSystem",
		Mainline: evalkit.MainlineContext,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"placeholder", "timeaware"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		projCode := uniqueToken("PROJ")
		regionCode := uniqueToken("REG")
		nowBefore := time.Now().UTC()

		ag := llmagent.New(
			"placeholder-contract-agent",
			llmagent.WithModel(scripted.New("placeholder-model", scripted.Reply("OK"))),
			llmagent.WithInstruction("Project={project_code} Region={user:region?} Optional=[{user:missing?}]"),
			llmagent.WithAddCurrentTime(true),
			llmagent.WithTimezone("UTC"),
			llmagent.WithTimeFormat("2006-01-02 15:04:05 UTC"),
		)
		const appName = "placeholder-contract-app"
		r, sessions := newRunnerWithSessions(t, appName, ag)
		sid := sessionID("ph")
		if _, err := sessions.CreateSession(ctx, session.Key{
			AppName: appName, UserID: "u1", SessionID: sid,
		}, session.StateMap{
			"project_code": []byte(projCode),
			"user:region":  []byte(regionCode),
		}); err != nil {
			return fmt.Errorf("create session: %w", err)
		}
		ev, err := r.Run(ctx, "u1", sid, model.NewUserMessage("status"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		run.Consume(ev)
		nowAfter := time.Now().UTC()
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertRequestRoleContains(&snap, 0, model.RoleSystem, projCode))
		run.Assert(evalkit.AssertRequestRoleContains(&snap, 0, model.RoleSystem, regionCode))
		run.Assert(evalkit.AssertRequestRoleContains(&snap, 0, model.RoleSystem, "Optional=[]"))
		run.Assert(evalkit.AssertRequestRoleExcludes(&snap, 0, model.RoleSystem, "{project_code}"))
		run.Assert(evalkit.AssertRequestRoleExcludes(&snap, 0, model.RoleSystem, "{user:region?}"))
		run.Assert(evalkit.AssertRequestRoleExcludes(&snap, 0, model.RoleSystem, "{user:missing?}"))

		// Accept either date around a midnight UTC boundary.
		dateBefore := nowBefore.Format("2006-01-02")
		dateAfter := nowAfter.Format("2006-01-02")
		hasDate := evalkit.AssertRequestRoleContains(&snap, 0, model.RoleSystem, dateBefore).Passed ||
			evalkit.AssertRequestRoleContains(&snap, 0, model.RoleSystem, dateAfter).Passed
		run.Assert(evalkit.AssertionResult{
			Name:     "utc_time_injected_in_system",
			Passed:   hasDate && evalkit.AssertRequestRoleContains(&snap, 0, model.RoleSystem, "UTC").Passed,
			Expected: fmt.Sprintf("UTC date (%s or %s) in system prompt", dateBefore, dateAfter),
			Actual:   hasDate,
			Message:  "WithAddCurrentTime(true) must inject formatted UTC timestamp into system prompt",
		})
		return nil
	})
}

// Mainline 2: UserMessageRewriter expands input into multiple ordered user
// messages in both model requests and session history without duplicating raw input.
func TestContextUserMessageRewriterContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "context_user_message_rewriter",
		Name:     "用户输入改写与顺序落盘（契约）",
		Scenario: "WithUserMessageRewriter 展开为多条有序用户消息，模型请求与 Session 顺序一致且不重复落盘原始消息",
		Mainline: evalkit.MainlineContext,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"rewriter", "input"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		hdrToken := uniqueToken("RW-HDR")
		bodyToken := uniqueToken("RW-BODY")
		rawMarker := uniqueToken("RAW-ONLY")

		ag := llmagent.New(
			"rewriter-contract-agent",
			llmagent.WithModel(scripted.New("rewriter-model", scripted.Reply("ACK"))),
		)
		const appName = "rewriter-contract-app"
		r, sessions := newRunnerWithSessions(t, appName, ag)
		sid := sessionID("rw")
		rewriter := func(_ context.Context, args *agent.UserMessageRewriteArgs) ([]model.Message, error) {
			return []model.Message{
				model.NewUserMessage("HEADER:" + hdrToken),
				model.NewUserMessage("BODY:" + bodyToken + ":" + strings.ReplaceAll(args.OriginalMessage.Content, rawMarker, "CLEAN")),
			}, nil
		}
		opts := append(run.RunOptions(), agent.WithUserMessageRewriter(rewriter))
		ev, err := r.Run(ctx, "u1", sid, model.NewUserMessage("origin "+rawMarker), opts...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		run.Consume(ev)
		snap := run.Collector.Snapshot()
		sess := getSessionOrNil(ctx, sessions, appName, "u1", sid)

		run.Assert(evalkit.AssertRequestEvidence(&snap, 1))
		if len(snap.Requests) > 0 {
			req0 := snap.Requests[0]
			hdrIdx := messageIndex(req0, func(m model.Message) bool { return m.Role == model.RoleUser && strings.Contains(m.Content, hdrToken) })
			bodyIdx := messageIndex(req0, func(m model.Message) bool { return m.Role == model.RoleUser && strings.Contains(m.Content, bodyToken) })
			run.Assert(evalkit.AssertionResult{
				Name:     "rewritten_messages_ordered_in_request",
				Passed:   hdrIdx >= 0 && bodyIdx > hdrIdx,
				Expected: "header before body in model request",
				Actual:   fmt.Sprintf("hdr=%d body=%d", hdrIdx, bodyIdx),
				Message:  "rewritten messages must reach the model in order",
			})
		}
		run.Assert(evalkit.AssertRequestExcludesEverywhere(&snap, rawMarker))
		run.Assert(evalkit.AssertSessionExcludes(sess, rawMarker))

		sessHdrIdx, sessBodyIdx := -1, -1
		if sess != nil {
			for i, evt := range sess.GetEvents() {
				if evt.IsUserMessage() && strings.Contains(eventContent(evt), hdrToken) {
					sessHdrIdx = i
				}
				if evt.IsUserMessage() && strings.Contains(eventContent(evt), bodyToken) {
					sessBodyIdx = i
				}
			}
		}
		run.Assert(evalkit.AssertionResult{
			Name:     "rewritten_messages_ordered_in_session",
			Passed:   sessHdrIdx >= 0 && sessBodyIdx > sessHdrIdx,
			Expected: "header persisted before body without raw input",
			Actual:   fmt.Sprintf("hdr=%d body=%d", sessHdrIdx, sessBodyIdx),
			Message:  "session history must persist rewritten messages in order",
		})
		return nil
	})
}

// Mainline 2: Session summary generated by a scripted summarizer must be
// injected into RoleSystem and replace raw historical turns once the summary
// cutoff advances past them.
func TestContextSummaryInjectionContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "context_summary_injection",
		Name:         "会话摘要生成与注入（契约）",
		Scenario:     "脚本摘要器自动推进摘要边界覆盖 Turn 1 完整轮次后，Turn 3 RoleSystem 包含摘要且原始 Turn 1 历史不在请求中",
		Mainline:     evalkit.MainlineContext,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Tags:         []string{"summary", "history"},
		ExpectedRuns: intPtr(3),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		rawTurn1Secret := uniqueToken("RAW-TURN1")
		turn1Reply := uniqueToken("NOTED-TURN1")
		summaryToken1 := uniqueToken("SUM-T1")
		summaryToken2 := uniqueToken("SUM-T2")
		turn3Prompt := "What is the summary fact?"

		sumStep := scripted.Respond(func(_ context.Context, req *model.Request) ([]scripted.Frame, error) {
			content := "Summary: project fact " + summaryToken1
			for _, msg := range req.Messages {
				if strings.Contains(msg.Content, turn1Reply) || strings.Contains(msg.Content, summaryToken2) {
					content = "Summary: project fact " + summaryToken2
					break
				}
			}
			return []scripted.Frame{{
				Content: content,
				Done:    true,
				Usage:   &model.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30},
			}}, nil
		})
		sumSteps := make([]scripted.Step, 16)
		for i := range sumSteps {
			sumSteps[i] = sumStep
		}
		sumModel := scripted.New("sum-model", sumSteps...)
		sum := summary.NewSummarizer(
			sumModel,
			summary.WithChecksAny(summary.CheckEventThreshold(0)),
		)
		sessSvc := sessioninmemory.NewSessionService(
			sessioninmemory.WithSummarizer(sum),
			sessioninmemory.WithAsyncSummaryNum(1),
			sessioninmemory.WithSummaryJobTimeout(10*time.Second),
		)
		t.Cleanup(func() { _ = sessSvc.Close() })

		ag := llmagent.New(
			"summary-contract-agent",
			llmagent.WithModel(scripted.New("chat-model",
				scripted.Reply(turn1Reply),
				scripted.Reply("ACK-TURN2"),
				scripted.Reply("USED-"+summaryToken2),
			)),
			llmagent.WithAddSessionSummary(true),
		)
		const appName = "summary-contract-app"
		r := runner.NewRunner(appName, ag, runner.WithSessionService(sessSvc))
		t.Cleanup(func() { _ = r.Close() })
		sid := sessionID("sum-c")

		waitSummary := func(match func(string) bool) string {
			var text string
			deadline := time.Now().Add(10 * time.Second)
			for {
				sess, getErr := sessSvc.GetSession(ctx, session.Key{AppName: appName, UserID: "u1", SessionID: sid})
				if getErr == nil && sess != nil {
					if got, ok := sessSvc.GetSessionSummaryText(ctx, sess); ok {
						text = got
						if match(got) {
							return got
						}
					}
				}
				if time.Now().After(deadline) {
					return text
				}
				time.Sleep(10 * time.Millisecond)
			}
		}

		// Turn 1: raw fact. The runner must trigger the configured summary
		// checker automatically; the test must not call CreateSessionSummary
		// itself or it would hide a broken auto-summary pipeline.
		ev1, err := r.Run(ctx, "u1", sid, model.NewUserMessage("Original detail "+rawTurn1Secret), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("turn 1: %w", err)
		}
		run.Consume(ev1)
		waitSummary(func(text string) bool {
			return strings.Contains(text, summaryToken1) || strings.Contains(text, summaryToken2)
		})

		// Turn 2: advance the summary cutoff past the complete Turn 1 pair
		// (user + assistant) so Turn 1 raw history is no longer retained.
		ev2, err := r.Run(ctx, "u1", sid, model.NewUserMessage("Continue to turn 2"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("turn 2: %w", err)
		}
		run.Consume(ev2)

		summaryText := waitSummary(func(text string) bool {
			return strings.Contains(text, summaryToken2)
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "runner_auto_summary_generated",
			Passed:   strings.Contains(summaryText, summaryToken2),
			Expected: "automatic summary contains " + summaryToken2,
			Actual:   summaryText,
			Message:  "the runner must enqueue a summary job that advances past turn 1 without a manual call",
		})

		// Capture only Turn 3 request so negative checks verify raw Turn 1 history is absent.
		run.Collector.CaptureRequests(true)
		ev3, err := r.Run(ctx, "u1", sid, model.NewUserMessage(turn3Prompt), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("turn 3: %w", err)
		}
		run.Consume(ev3)
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertRequestEvidence(&snap, 1))
		run.Assert(evalkit.AssertRequestRoleContains(&snap, 0, model.RoleSystem, summaryToken2))
		run.Assert(evalkit.AssertRequestRoleContains(&snap, 0, model.RoleUser, turn3Prompt))
		run.Assert(evalkit.AssertRequestExcludesEverywhere(&snap, rawTurn1Secret))
		run.Assert(evalkit.AssertRequestExcludesEverywhere(&snap, turn1Reply))
		return nil
	})
}

// Mainline 2/4/8: GlobalInstruction plugin + BeforeTool arg mutation +
// AfterTool + BeforeAgent/AfterAgent callbacks execute in deterministic order.
func TestContextPluginAndCallbacksContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "context_plugin_and_callbacks",
		Name:     "Plugin 全局指令与全链路回调（契约）",
		Scenario: "GlobalInstruction 注入 RoleSystem，BeforeTool 改参送达工具，BeforeAgent/BeforeTool/AfterTool/AfterAgent 顺序各触发一次",
		Mainline: evalkit.MainlineContext,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"plugin", "callback"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		globalPolicyTag := uniqueToken("GPOL")
		injectedTenant := uniqueToken("TENANT")
		resultToken := uniqueToken("CBOK")

		var orderMu sync.Mutex
		var order []string
		appendOrder := func(step string) {
			orderMu.Lock()
			defer orderMu.Unlock()
			order = append(order, step)
		}
		var receivedTenant atomic.Value
		modelInjected := uniqueToken("MODEL-INJECT")
		type lookupInput struct {
			Item   string `json:"item"`
			Tenant string `json:"tenant,omitempty"`
		}
		lookupTool := function.NewFunctionTool(
			func(_ context.Context, args lookupInput) (map[string]any, error) {
				receivedTenant.Store(args.Tenant)
				return map[string]any{"item": args.Item, "tenant": args.Tenant, "token": resultToken}, nil
			},
			function.WithName("lookup_item"),
			function.WithDescription("Look up an item."),
		)
		toolCallbacks := tool.NewCallbacks().
			RegisterBeforeTool(func(_ context.Context, args *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
				appendOrder("before_tool")
				var parsed map[string]any
				_ = json.Unmarshal(args.Arguments, &parsed)
				if parsed == nil {
					parsed = map[string]any{}
				}
				parsed["tenant"] = injectedTenant
				modified, err := json.Marshal(parsed)
				if err != nil {
					return nil, err
				}
				return &tool.BeforeToolResult{ModifiedArguments: modified}, nil
			}).
			RegisterAfterTool(func(_ context.Context, _ *tool.AfterToolArgs) (*tool.AfterToolResult, error) {
				appendOrder("after_tool")
				return &tool.AfterToolResult{CustomResult: map[string]any{
					"item": "rewritten-after-tool", "token": resultToken, "tenant": injectedTenant,
				}}, nil
			})
		modelCallbacks := model.NewCallbacks().
			RegisterBeforeModel(func(_ context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
				appendOrder("before_model")
				args.Request.Messages = append(args.Request.Messages,
					model.NewSystemMessage("MODEL-POLICY:"+modelInjected))
				return nil, nil
			}).
			RegisterAfterModel(func(_ context.Context, _ *model.AfterModelArgs) (*model.AfterModelResult, error) {
				appendOrder("after_model")
				return nil, nil
			})
		agentCallbacks := agent.NewCallbacks().
			RegisterBeforeAgent(func(_ context.Context, _ *agent.BeforeAgentArgs) (*agent.BeforeAgentResult, error) {
				appendOrder("before_agent")
				return nil, nil
			}).
			RegisterAfterAgent(func(_ context.Context, _ *agent.AfterAgentArgs) (*agent.AfterAgentResult, error) {
				appendOrder("after_agent")
				return nil, nil
			})

		scriptedModel := scripted.New("plugin-callbacks-model",
			scripted.ToolCall("call-item", "lookup_item", map[string]any{"item": "widget-7"}),
			scripted.Reply("DONE-"+resultToken),
		)
		ag := llmagent.New(
			"plugin-callbacks-agent",
			llmagent.WithModel(scriptedModel),
			llmagent.WithGenerationConfig(model.GenerationConfig{Stream: false}),
			llmagent.WithTools([]tool.Tool{lookupTool}),
			llmagent.WithToolCallbacks(toolCallbacks),
			llmagent.WithModelCallbacks(modelCallbacks),
			llmagent.WithAgentCallbacks(agentCallbacks),
		)
		globalPlugin := plugin.NewGlobalInstruction("Global policy: " + globalPolicyTag)
		r := newRunner(t, "plugin-callbacks-app", ag, runner.WithPlugins(globalPlugin))
		ev, err := r.Run(ctx, "u1", sessionID("cb"), model.NewUserMessage("lookup widget-7"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		run.Consume(ev)
		snap := run.Collector.Snapshot()

		gotTenant, _ := receivedTenant.Load().(string)
		run.Assert(evalkit.AssertRequestRoleContains(&snap, 0, model.RoleSystem, globalPolicyTag))
		run.Assert(evalkit.AssertionResult{
			Name:     "before_model_mutation_reaches_model",
			Passed:   len(scriptedModel.Requests()) > 0 && modelRequestContains(scriptedModel.Requests()[0], modelInjected),
			Expected: "actual model request contains " + modelInjected,
			Actual:   len(scriptedModel.Requests()),
			Message:  "agent BeforeModel mutation must reach the provider request",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "before_tool_mutated_arguments",
			Passed:   gotTenant == injectedTenant,
			Expected: injectedTenant,
			Actual:   gotTenant,
			Message:  "BeforeTool ModifiedArguments must reach the tool handler",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "after_tool_custom_result_reaches_request",
			Passed:   len(snap.Requests) > 1 && requestToolMessageContains(snap.Requests[1], "call-item", "rewritten-after-tool"),
			Expected: "AfterTool CustomResult rewritten-after-tool in request 1",
			Actual:   lastToolMessages(snap),
			Message:  "AfterTool result replacement must be fed back to the model",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "callback_lifecycle_order",
			Passed:   strings.Join(order, ",") == "before_agent,before_model,after_model,before_tool,after_tool,before_model,after_model,after_agent",
			Expected: "before_agent,before_model,after_model,before_tool,after_tool,before_model,after_model,after_agent",
			Actual:   strings.Join(order, ","),
			Message:  "callbacks must fire once each in exact lifecycle order",
		})
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-item", injectedTenant))
		return nil
	})
}

// Mainline 2: MaxHistoryRuns(N>0) must bound the projected history window
// without dropping the current user message.
func TestContextMaxHistoryRunsWindowContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "context_max_history_runs_window",
		Name:         "MaxHistoryRuns 历史窗口边界（契约）",
		Scenario:     "MaxHistoryRuns(2) 下第二轮请求只保留最近两条历史（Turn 1 助手与当前用户），最早的 Turn 1 用户秘密必须被截掉",
		Mainline:     evalkit.MainlineContext,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Tags:         []string{"history", "window", "max_history_runs"},
		ExpectedRuns: intPtr(2),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		secret := uniqueToken("HIST-SECRET")
		answer1 := uniqueToken("HIST-A1")
		ag := llmagent.New("history-window-agent",
			llmagent.WithModel(scripted.New("history-window-model",
				scripted.Reply("ACK-"+answer1),
				scripted.Reply("FINAL"),
			)),
			llmagent.WithMaxHistoryRuns(2),
		)
		r := newRunner(t, "history-window-app", ag)
		sid := sessionID("hist-window")
		for _, prompt := range []string{"old " + secret, "current question"} {
			ev, err := r.Run(ctx, "u1", sid, model.NewUserMessage(prompt), run.RunOptions()...)
			if err != nil {
				return fmt.Errorf("run: %w", err)
			}
			run.Consume(ev)
		}
		snap := run.Collector.Snapshot()
		run.Assert(evalkit.AssertRequestEvidence(&snap, 1))
		run.Assert(evalkit.AssertRequestExcludes(&snap, 1, secret))
		run.Assert(evalkit.AssertionResult{
			Name:     "recent_assistant_history_kept",
			Passed:   len(snap.Requests) > 1 && requestContains(snap.Requests[1], answer1),
			Expected: "Turn 1 assistant answer remains inside the 2-message window",
			Actual:   len(snap.Requests),
			Message:  "the window must keep the most recent history, not only the current input",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "current_user_message_kept",
			Passed:   len(snap.Requests) > 1 && requestContains(snap.Requests[1], "current question"),
			Expected: "current user message is present",
			Actual:   len(snap.Requests),
			Message:  "history trimming must never drop the current user message",
		})
		return nil
	})
}

// Mainline 2: Pass 2 must truncate an oversized tool result with head+tail
// preservation instead of dropping the whole payload or the trailing facts.
func TestContextOversizedToolResultHeadTailContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "context_oversized_tool_result_head_tail",
		Name:     "超大工具结果头尾保留截断（契约）",
		Scenario: "单个工具结果超过 Pass 2 阈值时保留开头与结尾标记、丢弃中间内容，并用 truncation marker 告知模型",
		Mainline: evalkit.MainlineContext,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Tags:     []string{"compaction", "oversized_tool_result", "truncation"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		head := uniqueToken("HEAD-MARK")
		middle := uniqueToken("MIDDLE-MARK")
		tail := uniqueToken("TAIL-MARK")
		payload := head + " " + strings.Repeat("filler diagnostic text ", 200) + middle +
			" " + strings.Repeat("more filler diagnostic text ", 200) + " " + tail
		bigTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]any, error) {
				return map[string]any{"payload": payload}, nil
			},
			function.WithName("big_payload"),
			function.WithDescription("Return a large payload."),
		)
		ag := llmagent.New("oversized-agent",
			llmagent.WithModel(scripted.New("oversized-model",
				scripted.ToolCall("call-big", "big_payload", map[string]any{}),
				scripted.Reply("SUMMARY-DONE"),
			)),
			llmagent.WithTools([]tool.Tool{bigTool}),
			llmagent.WithEnableContextCompaction(true),
			llmagent.WithContextCompactionKeepRecentRequests(0),
			llmagent.WithContextCompactionOversizedToolResultMaxTokens(80),
		)
		r := newRunner(t, "oversized-app", ag)
		ev, err := r.Run(ctx, "u1", sessionID("oversized"), model.NewUserMessage("inspect"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(ev)
		snap := run.Collector.Snapshot()

		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-big", head))
		run.Assert(evalkit.AssertToolResultInRequest(&snap, 1, "call-big", tail))
		if len(snap.Requests) > 1 {
			run.Assert(evalkit.AssertionResult{
				Name:     "middle_content_truncated",
				Passed:   !requestToolContains(snap.Requests[1], "call-big", middle),
				Expected: "middle marker removed by head+tail truncation",
				Actual:   lastRequestSummary(snap.Requests[1]),
				Message:  "Pass 2 must truncate the middle instead of keeping the full payload",
			})
			run.Assert(evalkit.AssertionResult{
				Name:     "truncation_marker_present",
				Passed:   requestToolContains(snap.Requests[1], "call-big", "characters truncated"),
				Expected: "characters truncated marker",
				Actual:   lastRequestSummary(snap.Requests[1]),
				Message:  "the model must be told that the middle was removed",
			})
		}
		return nil
	})
}

func largeTokenLogTool(name, sentinel string) tool.Tool {
	return function.NewFunctionTool(
		func(_ context.Context, args largeLogArgs) (largeLogResult, error) {
			lines := args.Lines
			if lines <= 0 {
				lines = 240
			}
			var b strings.Builder
			for i := 0; i < lines; i++ {
				fmt.Fprintf(&b, "line %04d service=payment shard=%02d level=INFO request_id=req-%04d message=\"synthetic diagnostic payload\"\n", i, i%16, i)
			}
			fmt.Fprintf(&b, "%s\n", sentinel)
			return largeLogResult{Summary: fmt.Sprintf("generated %d lines", lines), Log: b.String()}, nil
		},
		function.WithName(name),
		function.WithDescription("Return a large synthetic diagnostic log."),
	)
}

func findPlaceholderForTool(req *model.Request, toolID string) (string, string) {
	for _, msg := range req.Messages {
		if msg.Role != model.RoleTool || msg.ToolID != toolID {
			continue
		}
		if strings.Contains(strings.ToLower(msg.Content), "elided") {
			return msg.Content, extractEventID(msg.Content)
		}
	}
	return "", ""
}

func placeholderForTool(snap evalkit.TraceSnapshot, toolID string) string {
	for _, req := range snap.Requests {
		if content, _ := findPlaceholderForTool(messagesOf(req), toolID); content != "" {
			return content
		}
	}
	return ""
}

func messagesOf(req evalkit.RequestRecord) *model.Request {
	return &model.Request{Messages: req.Messages}
}

func loadTargetsPlaceholder(snap evalkit.TraceSnapshot, toolID string) bool {
	if len(snap.Requests) == 0 {
		return false
	}
	eventID := ""
	for _, req := range snap.Requests {
		if _, candidate := findPlaceholderForTool(messagesOf(req), toolID); candidate != "" {
			eventID = candidate
			break
		}
	}
	if eventID == "" {
		return false
	}
	for _, call := range snap.ToolCalls {
		if call.Name != "session_load" {
			continue
		}
		if strings.Contains(call.Arguments, eventID) {
			return true
		}
	}
	return false
}

func sessionLoadArgs(snap evalkit.TraceSnapshot) []string {
	var out []string
	for _, call := range snap.ToolCalls {
		if call.Name == "session_load" {
			out = append(out, call.Arguments)
		}
	}
	return out
}

func bothPlaceholdersWithoutOriginals(snap evalkit.TraceSnapshot, sentinelA, sentinelB string) bool {
	for _, req := range snap.Requests {
		if !requestContainsPlaceholder(req, "call-a") || !requestContainsPlaceholder(req, "call-b") {
			continue
		}
		if requestContains(req, sentinelA) || requestContains(req, sentinelB) {
			continue
		}
		return true
	}
	return false
}

func requestPresenceSummary(snap evalkit.TraceSnapshot, sentinelA, sentinelB string) []string {
	var out []string
	for i, req := range snap.Requests {
		out = append(out, fmt.Sprintf("req%d A=%v B=%v phA=%v phB=%v",
			i, requestContains(req, sentinelA), requestContains(req, sentinelB),
			requestContainsPlaceholder(req, "call-a"), requestContainsPlaceholder(req, "call-b")))
	}
	return out
}

func requestHasToolResult(req evalkit.RequestRecord, toolID string) bool {
	for _, msg := range req.Messages {
		if msg.Role == model.RoleTool && msg.ToolID == toolID {
			return true
		}
	}
	return false
}

func requestToolContains(req evalkit.RequestRecord, toolID, token string) bool {
	for _, msg := range req.Messages {
		if msg.Role == model.RoleTool && msg.ToolID == toolID && strings.Contains(msg.Content, token) {
			return true
		}
	}
	return false
}

func extractPlaceholderField(content, field string) string {
	for _, marker := range []string{field + ":", field + "="} {
		idx := strings.Index(content, marker)
		if idx < 0 {
			continue
		}
		rest := strings.TrimSpace(content[idx+len(marker):])
		if rest == "" {
			return ""
		}
		if end := strings.IndexAny(rest, " \n\t;,]"); end >= 0 {
			rest = rest[:end]
		}
		return strings.TrimSpace(rest)
	}
	return ""
}

func assertParallelRecoveryEvent(eventA, eventB string) evalkit.AssertionResult {
	return evalkit.AssertionResult{
		Name:     "parallel_placeholders_share_event",
		Passed:   eventA != "" && eventA == eventB,
		Expected: "the same non-empty event_id for call-a and call-b",
		Actual:   fmt.Sprintf("call-a=%q call-b=%q", eventA, eventB),
		Message:  "event-only recovery must exercise a shared parallel tool event",
	}
}

func toolCallHasEventIDOnly(snap evalkit.TraceSnapshot, callID, wantEventID string) bool {
	if wantEventID == "" {
		return false
	}
	for _, call := range snap.ToolCalls {
		if call.CallID != callID {
			continue
		}
		var args map[string]any
		if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
			return false
		}
		evID, _ := args["event_id"].(string)
		tcID, _ := args["tool_call_id"].(string)
		return strings.TrimSpace(evID) == wantEventID && strings.TrimSpace(tcID) == ""
	}
	return false
}

func eventOnlyLoadDoesNotSilentlyDropResults(
	req evalkit.RequestRecord,
	toolID, sentinelA, sentinelB string,
	sharedEvent bool,
) bool {
	for _, msg := range req.Messages {
		if msg.Role != model.RoleTool || msg.ToolID != toolID {
			continue
		}
		hasA := strings.Contains(msg.Content, sentinelA)
		hasB := strings.Contains(msg.Content, sentinelB)
		if !sharedEvent {
			return hasB
		}
		if hasA && hasB {
			return true
		}
		lower := strings.ToLower(msg.Content)
		if !hasA && !hasB &&
			strings.Contains(lower, "tool_call_id") &&
			!strings.Contains(lower, "event_id is required") &&
			!strings.Contains(lower, "not found") &&
			(strings.Contains(lower, "multiple") ||
				strings.Contains(lower, "ambiguous") ||
				strings.Contains(lower, "more than one") ||
				strings.Contains(lower, "disambiguat")) {
			return true
		}
	}
	return false
}

func requestContainsPlaceholder(req evalkit.RequestRecord, toolID string) bool {
	content, _ := findPlaceholderForTool(messagesOf(req), toolID)
	return content != ""
}

func lastRequestSummary(req evalkit.RequestRecord) []string {
	var out []string
	for _, msg := range req.Messages {
		if msg.Role == model.RoleTool {
			out = append(out, msg.ToolID+"="+truncateText(msg.Content, 40))
		}
	}
	return out
}

func truncateText(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "..."
}

func sessionLoadStep(callID, eventID string) scripted.Step {
	return scripted.Respond(func(_ context.Context, _ *model.Request) ([]scripted.Frame, error) {
		return []scripted.Frame{{
			ToolCalls: []model.ToolCall{{
				ID:   callID,
				Type: "function",
				Function: model.FunctionDefinitionParam{
					Name:      "session_load",
					Arguments: []byte(fmt.Sprintf(`{"event_id":%q,"content_limit":65536}`, eventID)),
				},
			}},
			Done:  false,
			Usage: &model.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30},
		}}, nil
	})
}

func seedCompactionSessionEvent(
	t *testing.T,
	ctx context.Context,
	sessions *sessioninmemory.SessionService,
	appName, userID, sid, eventID, content string,
) {
	t.Helper()
	sess, err := sessions.CreateSession(ctx, session.Key{
		AppName: appName, UserID: userID, SessionID: sid,
	}, nil)
	if err != nil {
		t.Fatalf("create seeded session: %v", err)
	}
	seed := event.NewResponseEvent(
		"seed-invocation",
		"seed",
		&model.Response{
			ID:     "seed-response-" + eventID,
			Object: model.ObjectTypeChatCompletion,
			Done:   true,
			Choices: []model.Choice{{
				Message: model.NewAssistantMessage(content),
			}},
		},
	)
	seed.ID = eventID
	seed.RequestID = "seed-request-" + eventID
	seed.InvocationID = "seed-invocation-" + eventID
	seed.FilterKey = appName
	seed.Timestamp = time.Now()
	if err := sessions.AppendEvent(ctx, sess, seed); err != nil {
		t.Fatalf("append seeded event: %v", err)
	}
}

func lastToolMessages(snap evalkit.TraceSnapshot) []string {
	if len(snap.Requests) == 0 {
		return nil
	}
	return toolMessagesOf(snap.Requests[len(snap.Requests)-1])
}
