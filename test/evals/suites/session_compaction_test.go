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
	"slices"
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
)

type largeLogArgs struct {
	Lines int `json:"lines" description:"Number of synthetic log lines to generate"`
}

type largeLogResult struct {
	Summary string `json:"summary"`
	Log     string `json:"log"`
}

func TestSessionCompactionAndRecovery(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:            "sess_compaction_and_recovery",
		Name:          "上下文压缩与按需恢复（2 轮）",
		Scenario:      "Turn 1 大日志被压成 [elided]+event_id 占位符，Turn 2 不重调原工具经 session_load 恢复动态哨兵",
		Mainline:      evalkit.MainlineContext,
		Layer:         evalkit.LayerBehavior,
		Tags:          []string{"compaction", "recovery"},
		Tier:          evalkit.TierBaseline,
		Protocol:      "chat_completions",
		ExpectedSteps: intPtr(4),
		ExpectedTools: intPtr(2),
		SourceExample: "examples/context_compaction_recovery",
		Notes:         "Two-turn compaction and on-demand session_load recovery with dynamic sentinel.",
		Timeout:       "5m",
	}
	evalkit.RunEvalCase(t, spec, func(t *testing.T, _ context.Context, _ int) (*evalkit.EvalCasePlan, error) {
		cfg := config(t)
		sentinel := uniqueToken("TAIL_SENTINEL")
		ag := newCompactionAgent(cfg, "quickeval-compaction-2t", sentinel)
		r := newRunner(t, "quickeval-compaction-2t", ag)
		return &evalkit.EvalCasePlan{
			AppName:         "quickeval-compaction-2t",
			Runner:          r,
			CaptureRequests: true,
			Prompts: []string{
				"Call the large_log tool with lines=240. Reply only that the logs were generated.",
				"What was the last line of the previous large_log result? " +
					"If the raw result was compacted, recover it using the hints in the placeholder, then answer with the exact last line. " +
					"Do not call large_log again.",
			},
			PostCheck: func(_ context.Context, s *evalkit.TraceSnapshot, _ *evalkit.EvalOutcome) []evalkit.AssertionResult {
				return checkCompactionAndRecovery(s, sentinel)
			},
		}, nil
	})
}

func newCompactionAgent(cfg *evalkit.Config, name, sentinel string) *llmagent.LLMAgent {
	return llmagent.New(
		name,
		llmagent.WithModel(newModel(cfg)),
		llmagent.WithDescription("Compaction and recovery assistant."),
		llmagent.WithInstruction(
			"Call large_log once when asked to collect logs. When a later question refers to a compacted tool result, "+
				"use session_load with the identifier shown in the placeholder. Never call large_log again.",
		),
		llmagent.WithGenerationConfig(generationConfig(cfg)),
		llmagent.WithTools([]tool.Tool{largeLogTool(sentinel)}),
		llmagent.WithEnableContextCompaction(true),
		llmagent.WithContextCompactionKeepRecentRequests(0),
		llmagent.WithContextCompactionToolResultMaxTokens(80),
		llmagent.WithEnableOnDemandSession(true),
	)
}

func largeLogTool(sentinel string) tool.Tool {
	const maxLines = 240
	return function.NewFunctionTool(
		func(ctx context.Context, args largeLogArgs) (largeLogResult, error) {
			lines := args.Lines
			if lines <= 0 {
				lines = maxLines
			}
			if lines > maxLines {
				return largeLogResult{}, fmt.Errorf("large_log: lines must not exceed %d", maxLines)
			}
			var b strings.Builder
			for i := 0; i < lines; i++ {
				if err := ctx.Err(); err != nil {
					return largeLogResult{}, err
				}
				fmt.Fprintf(&b, "line %04d service=payment shard=%02d level=INFO request_id=req-%04d message=\"synthetic diagnostic payload\"\n", i, i%16, i)
			}
			fmt.Fprintf(&b, "%s\n", sentinel)
			return largeLogResult{
				Summary: fmt.Sprintf("generated %d synthetic log lines", lines),
				Log:     b.String(),
			}, nil
		},
		function.WithName("large_log"),
		function.WithDescription("Return a large synthetic diagnostic log. Use when the user asks for logs."),
	)
}

type sessionLoadArguments struct {
	EventID    string `json:"event_id"`
	ToolCallID string `json:"tool_call_id"`
	Before     int    `json:"before"`
	After      int    `json:"after"`
}

func checkCompactionAndRecovery(s *evalkit.TraceSnapshot, sentinel string) []evalkit.AssertionResult {
	results := evalkit.AssertToolSubset(s, "large_log", "session_load")
	results = append(results, evalkit.AssertToolCount(s, "large_log", 1))
	results = append(results, evalkit.AssertContainsTokens(s, sentinel))

	var largeLog *evalkit.ToolCallRecord
	for i := range s.ToolCalls {
		if s.ToolCalls[i].Name == "large_log" {
			largeLog = &s.ToolCalls[i]
			break
		}
	}
	if largeLog == nil || largeLog.TurnIndex != 1 || largeLog.CallID == "" || !largeLog.ResultObserved {
		return append(results, evalkit.AssertionResult{
			Name:    "compaction_evidence",
			Passed:  false,
			Message: "turn 1 must produce a large_log result with a call ID",
		})
	}

	first := slices.IndexFunc(s.Requests, func(req evalkit.RequestRecord) bool {
		return req.Turn == 2
	})
	if first < 0 {
		return append(results, evalkit.AssertionResult{
			Name:    "compaction_evidence",
			Message: "missing the first model request of turn 2",
		})
	}
	req := s.Requests[first]
	placeholder, eventID := findPlaceholderForTool(messagesOf(req), largeLog.CallID)
	results = append(results, evalkit.AssertionResult{
		Name:     "placeholder_text",
		Passed:   strings.Contains(placeholder, "[elided]") && eventID != "",
		Expected: "turn 2 starts with a large_log placeholder and event_id",
		Actual:   placeholder,
	})
	removed := evalkit.AssertRequestExcludes(s, first, sentinel)
	removed.Name = "original_payload_removed"
	results = append(results, removed)

	// Recovery can span multiple pages. The page containing the sentinel
	// must reach the model under that same session_load call ID.
	var target sessionLoadArguments
	var recovered, delivered bool
	for _, load := range s.ToolCalls {
		if load.Name != "session_load" || load.TurnIndex != 2 || load.RunIndex != req.RunIndex ||
			load.CallRequest <= req.Index || load.CallID == "" {
			continue
		}
		var args sessionLoadArguments
		if err := json.Unmarshal([]byte(load.Arguments), &args); err != nil ||
			args.EventID == "" || args.EventID != eventID ||
			(args.ToolCallID != "" && args.ToolCallID != largeLog.CallID) {
			continue
		}
		target = args
		if !load.ResultObserved || !strings.Contains(load.Result, sentinel) {
			continue
		}
		recovered = true
		delivered = slices.ContainsFunc(s.Requests[first+1:], func(next evalkit.RequestRecord) bool {
			return next.Turn == 2 && next.RunIndex == load.RunIndex && next.Index >= load.CallRequest &&
				!next.Truncated && requestToolContains(next, load.CallID, sentinel)
		})
		if delivered {
			break
		}
	}
	return append(results, evalkit.AssertionResult{
		Name:     "session_load_target",
		Passed:   target.EventID != "",
		Expected: "turn 2 session_load targets the large_log event " + eventID,
		Actual:   target,
	}, evalkit.AssertionResult{
		Name:     "session_load_recovered",
		Passed:   recovered,
		Expected: "an observed session_load result contains " + sentinel,
	}, evalkit.AssertionResult{
		Name:     "session_load_result_in_request",
		Passed:   delivered,
		Expected: "a later turn 2 request carries that session_load result and sentinel",
	})
}

func extractEventID(content string) string {
	for _, marker := range []string{"event_id:", "event_id="} {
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
