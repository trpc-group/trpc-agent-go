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
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/team"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	agenttool "trpc.group/trpc-go/trpc-agent-go/tool/agent"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/scripted"
)

type scriptedReplyModel struct {
	replies []string
	idx     int
}

func (m *scriptedReplyModel) Info() model.Info {
	return model.Info{Name: "scripted-evalkit-model"}
}

func (m *scriptedReplyModel) GenerateContent(_ context.Context, _ *model.Request) (<-chan *model.Response, error) {
	ch := make(chan *model.Response, 1)
	reply := "ok"
	if m.idx < len(m.replies) {
		reply = m.replies[m.idx]
	}
	m.idx++
	ch <- &model.Response{
		ID:     "resp-scripted",
		Object: model.ObjectTypeChatCompletion,
		Done:   true,
		Usage:  &model.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30},
		Choices: []model.Choice{{
			Index:   0,
			Message: model.NewAssistantMessage(reply),
		}},
	}
	close(ch)
	return ch, nil
}

func TestExecuteOfficialEvaluationCollectsTraceAndStats(t *testing.T) {
	ctx := context.Background()
	sessions := sessioninmemory.NewSessionService()
	defer sessions.Close()

	ag := llmagent.New(
		"scripted-agent",
		llmagent.WithModel(&scriptedReplyModel{replies: []string{"ALPHA-123"}}),
		llmagent.WithInstruction("Reply concisely."),
	)
	r := runner.NewRunner("scripted-app", ag, runner.WithSessionService(sessions))
	defer r.Close()

	collector, err := NewCollector("official_eval_smoke")
	if err != nil {
		t.Fatal(err)
	}
	collector.CaptureRequests(true)

	var seenSessionID string
	plan := &EvalCasePlan{
		AppName:         "scripted-app",
		UserID:          "u1",
		Runner:          r,
		Prompts:         []string{"Say ALPHA-123"},
		CaptureRequests: true,
		OnBeforeCase: func(_ context.Context, sid string) error {
			seenSessionID = sid
			return nil
		},
	}
	outcome, err := executeOfficialEvaluation(ctx, CaseSpec{ID: "official_eval_smoke"}, "scripted-app", "u1", plan, collector)
	if err != nil {
		t.Fatalf("executeOfficialEvaluation: %v", err)
	}
	if outcome == nil || outcome.SessionID == "" || outcome.SessionID != seenSessionID {
		t.Fatalf("unexpected outcome session ID: outcome=%+v seen=%q", outcome, seenSessionID)
	}
	snap := collector.Snapshot()
	if !snap.TrajectoryComplete {
		t.Fatal("expected TrajectoryComplete=true via evaluation.New")
	}
	if snap.RootSteps != 1 || snap.FinalAnswer != "ALPHA-123" {
		t.Fatalf("unexpected snapshot: steps=%d answer=%q", snap.RootSteps, snap.FinalAnswer)
	}
	if snap.TotalTokens != 30 {
		t.Fatalf("tokens = %d, want 30", snap.TotalTokens)
	}
	if len(snap.ProjectedRequests) == 0 {
		t.Fatal("expected BeforeModel request captured through BeforeInferenceCase")
	}
}

func TestEvaluateTrialDeadlineDuringCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		snap := &TraceSnapshot{Terminal: TerminalCompleted, TrajectoryComplete: true}
		runtimeAssertions := []AssertionResult{{Name: "runtime", Passed: true}}
		check := func(*TraceSnapshot) []AssertionResult {
			<-ctx.Done()
			return []AssertionResult{{Name: "slow_check", Passed: true}}
		}
		status, message, assertions := evaluateTrial(ctx, CaseSpec{}, nil, runtimeAssertions, snap, []Check{check})
		if status != StatusTimeout || !strings.Contains(message, context.DeadlineExceeded.Error()) {
			t.Fatalf("status = %s, message = %q, want trial timeout", status, message)
		}
		passed := make(map[string]bool)
		for _, assertion := range assertions {
			passed[assertion.Name] = assertion.Passed
		}
		if !passed["runtime"] || !passed["slow_check"] {
			t.Fatalf("expected successful checks to survive timeout, got %+v", assertions)
		}
	})
}

func TestAssertionErrorIsRecognized(t *testing.T) {
	err := Failf("side_effect_before_approval", "ran %d times", 1)
	var assertErr *AssertionError
	if !errors.As(err, &assertErr) {
		t.Fatalf("expected AssertionError, got %T", err)
	}
	if assertErr.Assertion.Name != "side_effect_before_approval" || assertErr.Assertion.Passed {
		t.Fatalf("unexpected assertion payload: %+v", assertErr.Assertion)
	}
}

// TestCollectorTeamAndAgentToolDefaultStreamInnerComplete reproduces the real
// Team and AgentTool delegation flows with StreamInner=false (framework default)
// where the child/member invokes its own internal tool. TrajectoryComplete must
// stay true when the outer run completes cleanly.
func TestCollectorTeamAndAgentToolDefaultStreamInnerComplete(t *testing.T) {
	ctx := context.Background()

	t.Run("team_coordinator_member_inner_tool", func(t *testing.T) {
		var innerCalls atomic.Int32
		specTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]any, error) {
				innerCalls.Add(1)
				return map[string]any{"architecture_code": "SPEC-77", "sla": "99.99%"}, nil
			},
			function.WithName("fetch_arch_spec"),
			function.WithDescription("Fetch spec."),
		)
		member := llmagent.New(
			"solution_designer",
			llmagent.WithModel(scripted.New("member-model",
				scripted.ToolCall("call-inner-spec", "fetch_arch_spec", map[string]any{}),
				scripted.Reply("SPEC-77 99.99%"),
			)),
			llmagent.WithTools([]tool.Tool{specTool}),
		)
		coordinator := llmagent.New(
			"team_coordinator",
			llmagent.WithModel(scripted.New("coord-model",
				scripted.Respond(func(_ context.Context, req *model.Request) ([]scripted.Frame, error) {
					var memberTool string
					for name := range req.Tools {
						if strings.Contains(name, "solution_designer") {
							memberTool = name
							break
						}
					}
					if memberTool == "" {
						return nil, fmt.Errorf("solution_designer member tool not found in %v", req.Tools)
					}
					return []scripted.Frame{{
						ToolCalls: []model.ToolCall{{
							ID:   "call-member",
							Type: "function",
							Function: model.FunctionDefinitionParam{
								Name:      memberTool,
								Arguments: []byte(`{"request":"spec"}`),
							},
						}},
						Usage: &model.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
					}}, nil
				}),
				scripted.Reply("FINAL: SPEC-77 99.99%"),
			)),
		)
		memberCfg := team.DefaultMemberToolConfig()
		memberCfg.HistoryScope = team.HistoryScopeIsolated
		tm, err := team.New(coordinator, []agent.Agent{member}, team.WithMemberToolConfig(memberCfg))
		if err != nil {
			t.Fatalf("team.New: %v", err)
		}
		sessions := sessioninmemory.NewSessionService()
		defer sessions.Close()
		r := runner.NewRunner("team-stream-inner-test", tm, runner.WithSessionService(sessions))
		defer r.Close()

		collector, err := NewCollector("team_stream_inner")
		if err != nil {
			t.Fatal(err)
		}
		events, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("get spec"), collector.RunOptions()...)
		if err != nil {
			t.Fatalf("r.Run: %v", err)
		}
		collector.ConsumeContext(ctx, events)

		if got := innerCalls.Load(); got != 1 {
			t.Fatalf("inner fetch_arch_spec calls = %d, want 1", got)
		}
		snap := collector.Snapshot()
		if !snap.TrajectoryComplete {
			t.Fatalf("TrajectoryComplete = false for Team with default StreamInner=false; calls=%+v runs=%+v", snap.ToolCalls, snap.Runs)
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
			t.Fatalf("inner fetch_arch_spec record = %+v, want TraceOnly=true ResultObserved=false ResultObservedFromTrace=true", inner)
		}
	})

	t.Run("agenttool_child_inner_tool", func(t *testing.T) {
		var innerCalls atomic.Int32
		priceTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]any, error) {
				innerCalls.Add(1)
				return map[string]any{"quote_code": "QUOTE-88"}, nil
			},
			function.WithName("secret_pricing_lookup"),
			function.WithDescription("Fetch quote."),
		)
		child := llmagent.New(
			"pricing-agent",
			llmagent.WithModel(scripted.New("child-model",
				scripted.ToolCall("call-inner-price", "secret_pricing_lookup", map[string]any{}),
				scripted.Reply("QUOTE-88"),
			)),
			llmagent.WithTools([]tool.Tool{priceTool}),
		)
		parent := llmagent.New(
			"parent-agent",
			llmagent.WithModel(scripted.New("parent-model",
				scripted.ToolCall("call-child", "pricing-agent", map[string]any{"request": "price"}),
				scripted.Reply("FINAL: QUOTE-88"),
			)),
			llmagent.WithTools([]tool.Tool{agenttool.NewTool(child)}),
		)
		sessions := sessioninmemory.NewSessionService()
		defer sessions.Close()
		r := runner.NewRunner("agenttool-stream-inner-test", parent, runner.WithSessionService(sessions))
		defer r.Close()

		collector, err := NewCollector("agenttool_stream_inner")
		if err != nil {
			t.Fatal(err)
		}
		events, err := r.Run(ctx, "u1", "s1", model.NewUserMessage("get price"), collector.RunOptions()...)
		if err != nil {
			t.Fatalf("r.Run: %v", err)
		}
		collector.ConsumeContext(ctx, events)

		if got := innerCalls.Load(); got != 1 {
			t.Fatalf("inner secret_pricing_lookup calls = %d, want 1", got)
		}
		snap := collector.Snapshot()
		if !snap.TrajectoryComplete {
			t.Fatalf("TrajectoryComplete = false for AgentTool with default StreamInner=false; calls=%+v runs=%+v", snap.ToolCalls, snap.Runs)
		}
		if len(snap.Runs) != 1 || !snap.Runs[0].TrajectoryComplete {
			t.Fatalf("RunSnapshot TrajectoryComplete = false: %+v", snap.Runs)
		}
		for i := range snap.ToolCalls {
			if snap.ToolCalls[i].Name == "secret_pricing_lookup" {
				inner := &snap.ToolCalls[i]
				if !inner.TraceOnly || inner.ResultObserved || !inner.ResultObservedFromTrace {
					t.Fatalf("inner secret_pricing_lookup record = %+v, want TraceOnly=true ResultObserved=false ResultObservedFromTrace=true", inner)
				}
			}
		}
	})
}
