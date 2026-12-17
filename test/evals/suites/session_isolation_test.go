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
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
)

func TestSessionSummaryInjection(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:            "sess_summary_injection",
		Name:          "会话摘要生成与注入",
		Scenario:      "session/summary 生成会话摘要并推进边界后，Turn 2 仅通过 system 摘要注入（不含原始 Turn 1 历史）回答动态事实",
		Mainline:      evalkit.MainlineContext,
		Layer:         evalkit.LayerBehavior,
		Tags:          []string{"summary"},
		Tier:          evalkit.TierBaseline,
		Protocol:      "chat_completions",
		ExpectedSteps: intPtr(2),
		ExpectedTools: intPtr(0),
		SourceExample: "examples/summary",
		Notes:         "Verifies real session/summary.NewSummarizer persists summary and injects it into Turn 2 request.",
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		cfg := config(t)
		projCode := uniqueToken("SUMPROJ")
		budget := "84200"

		llm := newModel(cfg)
		sum := summary.NewSummarizer(
			llm,
			summary.WithChecksAny(summary.CheckEventThreshold(1)),
		)
		sessSvc := sessioninmemory.NewSessionService(
			sessioninmemory.WithSummarizer(sum),
			sessioninmemory.WithAsyncSummaryNum(1),
			sessioninmemory.WithSummaryJobTimeout(30*time.Second),
		)
		t.Cleanup(func() { _ = sessSvc.Close() })

		ag := llmagent.New(
			"quickeval-summary-agent",
			llmagent.WithModel(llm),
			llmagent.WithDescription("Project tracker assistant."),
			llmagent.WithInstruction("Use any provided conversation summary to answer accurately with exact codes and numbers."),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
			llmagent.WithAddSessionSummary(true),
		)
		appName := "quickeval-summary"
		userID := "quickeval-user"
		r := runner.NewRunner(appName, ag, runner.WithSessionService(sessSvc))
		t.Cleanup(func() { _ = r.Close() })

		sid := sessionID("summary")
		run.Collector.BeginTurn("turn1_facts")
		if err := runOnce(t, ctx, run, r, userID, sid,
			fmt.Sprintf("Record these exact project facts: project code is %s and approved budget is %s USD. Confirm by repeating both.", projCode, budget),
			run.RunOptions()...); err != nil {
			return err
		}

		sess, err := sessSvc.GetSession(ctx, session.Key{AppName: appName, UserID: userID, SessionID: sid})
		if err != nil || sess == nil {
			return fmt.Errorf("load session before summary: %w", err)
		}
		// Summarize the runner's branch filterKey so ContentRequestProcessor
		// (default BranchFilterModePrefix) injects this summary and drops
		// covered Turn 1 events on Turn 2.
		if err := sessSvc.CreateSessionSummary(ctx, sess, appName, true); err != nil {
			return fmt.Errorf("create session summary: %w", err)
		}
		sess, err = sessSvc.GetSession(ctx, session.Key{AppName: appName, UserID: userID, SessionID: sid})
		if err != nil || sess == nil {
			return fmt.Errorf("reload session after summary: %w", err)
		}
		sumText, ok := sessSvc.GetSessionSummaryText(ctx, sess, session.WithSummaryFilterKey(appName))
		summaryHasBudget := containsAmount(sumText, budget)
		run.Assert(evalkit.AssertionResult{
			Name:     "summary_generated",
			Passed:   ok && strings.TrimSpace(sumText) != "" && strings.Contains(sumText, projCode) && summaryHasBudget,
			Expected: fmt.Sprintf("non-empty session summary mentioning %s and %s", projCode, budget),
			Actual:   sumText,
			Message:  "verifies real session/summary generated and stored summary text with both facts",
		})

		run.Collector.BeginTurn("turn2_from_summary")
		run.Collector.CaptureRequests(true)
		if err := runOnce(t, ctx, run, r, userID, sid,
			"What are the exact project code and approved budget in USD from our conversation?",
			run.RunOptions()...); err != nil {
			return err
		}
		snap := run.Collector.Snapshot()
		for _, result := range checkSummaryInjectionTurn2(&snap, projCode, budget) {
			run.Assert(result)
		}
		return nil
	})
}

func checkSummaryInjectionTurn2(snap *evalkit.TraceSnapshot, projCode, budget string) []evalkit.AssertionResult {
	budgetInRole := func(role model.Role) bool {
		if len(snap.Requests) == 0 || snap.Requests[0].Truncated {
			return false
		}
		for _, msg := range snap.Requests[0].Messages {
			if msg.Role != role {
				continue
			}
			if containsAmount(msg.Content, budget) {
				return true
			}
			for _, part := range msg.ContentParts {
				if part.Text != nil && containsAmount(*part.Text, budget) {
					return true
				}
			}
		}
		return false
	}
	return []evalkit.AssertionResult{
		evalkit.AssertRequestEvidence(snap, 1),
		evalkit.AssertRequestRoleContains(snap, 0, model.RoleSystem, projCode),
		{
			Name:     "request_0_role_system_contains_budget",
			Passed:   budgetInRole(model.RoleSystem),
			Expected: budget,
			Message:  "the summary injected into role=system must carry the budget fact",
		},
		evalkit.AssertTurnMessages(snap, 0, model.RoleUser, 1),
		evalkit.AssertTurnMessages(snap, 0, model.RoleAssistant, 0),
		evalkit.AssertRequestRoleExcludes(snap, 0, model.RoleUser, projCode),
		{
			Name:     "request_0_role_user_excludes_budget",
			Passed:   !budgetInRole(model.RoleUser),
			Expected: "no budget in the question",
			Message:  "the budget must come from the summary",
		},
		evalkit.AssertContainsTokens(snap, projCode),
		assertAmount(snap.FinalAnswer, budget),
	}
}
