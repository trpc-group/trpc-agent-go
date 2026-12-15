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
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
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
				return checkCompactionAndRecovery(s, sentinel, false)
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

func checkCompactionAndRecovery(s *evalkit.TraceSnapshot, sentinel string, requireTurn3NotRecompressed bool) []evalkit.AssertionResult {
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
	if largeLog == nil || largeLog.CallID == "" {
		return append(results, evalkit.AssertionResult{
			Name:    "compaction_evidence",
			Passed:  false,
			Message: "large_log call ID is missing",
		})
	}

	placeholder, placeholderEventID := findCompactionPlaceholder(snapshotRequests(s), largeLog.CallID)
	results = append(results, evalkit.AssertionResult{
		Name:     "placeholder_text",
		Passed:   placeholder != "" && strings.Contains(placeholder, "[elided]") && strings.Contains(placeholder, "event_id:"),
		Expected: "[elided] ... event_id:",
		Actual:   placeholder,
		Message:  "matches the current framework placeholder",
	})
	results = append(results, evalkit.AssertionResult{
		Name:     "original_payload_removed",
		Passed:   placeholder != "" && !strings.Contains(placeholder, sentinel),
		Expected: "original sentinel absent from compacted message",
		Message:  "checks the exact tool message",
	})

	var loads []*evalkit.ToolCallRecord
	var loadArgs sessionLoadArguments
	for i := range s.ToolCalls {
		if s.ToolCalls[i].Name != "session_load" {
			continue
		}
		var args sessionLoadArguments
		if err := json.Unmarshal([]byte(s.ToolCalls[i].Arguments), &args); err != nil {
			continue
		}
		if placeholderEventID != "" && args.EventID == placeholderEventID {
			loads = append(loads, &s.ToolCalls[i])
			loadArgs = args
		}
	}
	results = append(results, evalkit.AssertionResult{
		Name:     "session_load_target",
		Passed:   len(loads) > 0,
		Expected: "session_load event_id matches placeholder event_id " + placeholderEventID,
		Actual:   loadArgs,
		Message:  "checks recovery targets the same event",
	})

	var recoveredLoad *evalkit.ToolCallRecord
	for _, load := range loads {
		if strings.Contains(load.Result, sentinel) {
			recoveredLoad = load
			break
		}
	}
	results = append(results, evalkit.AssertionResult{
		Name:     "session_load_recovered",
		Passed:   recoveredLoad != nil,
		Expected: "a session_load result contains " + sentinel,
		Message:  "checks the recovered payload",
	})

	if requireTurn3NotRecompressed {
		kept := recoveredLoad != nil && lastRequestHasToolResult(snapshotRequests(s), recoveredLoad.CallID, sentinel)
		results = append(results, evalkit.AssertionResult{
			Name:     "session_load_not_self_compressed",
			Passed:   kept,
			Expected: "Turn 3 request still contains the recovered session_load result, not a placeholder",
			Actual:   kept,
			Message:  "exposes Pass 1 re-compacting the recovery result",
		})
	}
	return results
}

func findCompactionPlaceholder(requests []string, toolID string) (content, eventID string) {
	for _, raw := range requests {
		var messages []model.Message
		if err := json.Unmarshal([]byte(raw), &messages); err != nil {
			continue
		}
		for _, message := range messages {
			if message.Role != model.RoleTool || message.ToolID != toolID {
				continue
			}
			if strings.Contains(strings.ToLower(message.Content), "elided") {
				return message.Content, extractEventID(message.Content)
			}
		}
	}
	return "", ""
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

func lastRequestHasToolResult(requests []string, toolID, sentinel string) bool {
	if len(requests) == 0 {
		return false
	}
	var messages []model.Message
	if err := json.Unmarshal([]byte(requests[len(requests)-1]), &messages); err != nil {
		return false
	}
	for _, message := range messages {
		if message.Role == model.RoleTool && message.ToolID == toolID {
			return strings.Contains(message.Content, sentinel)
		}
	}
	return false
}
