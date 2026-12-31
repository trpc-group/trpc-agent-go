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
	"sync/atomic"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
)

func TestControlMultiturnReference(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:            "ctrl_multiturn_reference",
		Name:          "多轮上下文引用",
		Scenario:      "Turn 2 模型请求完整携带 Turn 1 历史且无重复，并正确解析动态代号和数值",
		Mainline:      evalkit.MainlineContext,
		Layer:         evalkit.LayerBehavior,
		Tags:          []string{"history"},
		Tier:          evalkit.TierBaseline,
		Protocol:      "chat_completions",
		ExpectedSteps: intPtr(2),
		ExpectedTools: intPtr(0),
		SourceExample: "examples/runner,examples/llmagent",
		Notes:         "Verifies session history projection in Turn 2 BeforeModel request and answer recall.",
	}
	evalkit.RunEvalCase(t, spec, func(t *testing.T, _ context.Context, _ int) (*evalkit.EvalCasePlan, error) {
		cfg := config(t)
		codename := uniqueToken("ORION")
		number := "42819"
		ag := llmagent.New(
			"quickeval-multiturn",
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("A concise assistant with session memory."),
			llmagent.WithInstruction("Use the conversation history to resolve references. Keep answers short."),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
		)
		r := newRunner(t, "quickeval-multiturn", ag)
		return &evalkit.EvalCasePlan{
			AppName:         "quickeval-multiturn",
			Runner:          r,
			CaptureRequests: true,
			Prompts: []string{
				fmt.Sprintf("Remember the codename %s and the number %s. Reply OK.", codename, number),
				"What codename and number did I ask you to remember? Reply with both exact values.",
			},
			PostCheck: func(_ context.Context, s *evalkit.TraceSnapshot, _ *evalkit.EvalOutcome) []evalkit.AssertionResult {
				turn2HasHistory := false
				noDuplicateUser := false
				if len(s.Requests) >= 2 {
					userHits := 0
					for _, m := range s.Requests[len(s.Requests)-1].Messages {
						if m.Role == model.RoleUser && strings.Contains(m.Content, codename) {
							userHits++
						}
					}
					turn2HasHistory = userHits >= 1
					noDuplicateUser = userHits == 1
				}
				return []evalkit.AssertionResult{
					{
						Name:     "turn2_history_projected_once",
						Passed:   turn2HasHistory && noDuplicateUser,
						Expected: "Turn 1 user message appears exactly once in Turn 2 request",
						Actual:   fmt.Sprintf("hasHistory=%v noDuplicate=%v requests=%d", turn2HasHistory, noDuplicateUser, len(s.Requests)),
						Message:  "checks raw Turn 2 BeforeModel history projection",
					},
					evalkit.AssertContainsTokens(s, codename),
					evalkit.AssertContainsAny(s, number, "42,819"),
				}
			},
		}, nil
	})
}

func TestControlTodoRestraintTrivial(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:            "ctrl_todo_restraint_trivial",
		Name:          "真实 Todo 工具克制",
		Scenario:      "挂载真实 tool/todo.New，简单直答不调用 todo_write 且 session 中 todo 状态为空",
		Mainline:      evalkit.MainlineTool,
		Layer:         evalkit.LayerBehavior,
		Tags:          []string{"todo"},
		Tier:          evalkit.TierBaseline,
		Protocol:      "chat_completions",
		ExpectedSteps: intPtr(1),
		ExpectedTools: intPtr(0),
		SourceExample: "examples/todo",
		Notes:         "Uses real tool/todo.New and checks both tool count and persisted session todo state.",
	}
	evalkit.RunEvalCase(t, spec, func(t *testing.T, _ context.Context, _ int) (*evalkit.EvalCasePlan, error) {
		cfg := config(t)
		agentName := "quickeval-todo-restraint"
		todoTool := todo.New(todo.WithClearOnAllDone(false))
		ag := llmagent.New(
			agentName,
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("A direct assistant."),
			llmagent.WithInstruction("Answer trivial one-step requests directly without creating a todo list."),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
			llmagent.WithTools([]tool.Tool{todoTool}),
		)
		r, sessions := newRunnerWithSessions(t, "quickeval-todo-restraint", ag)
		return &evalkit.EvalCasePlan{
			AppName: "quickeval-todo-restraint",
			Runner:  r,
			Prompts: []string{"Reply with exactly the four letters TRPC and no punctuation."},
			PostCheck: func(ctx context.Context, s *evalkit.TraceSnapshot, out *evalkit.EvalOutcome) []evalkit.AssertionResult {
				sess := getSessionOrNil(ctx, sessions, out.AppName, out.UserID, out.SessionID)
				items, err := todo.GetTodos(sess, agentName)
				return []evalkit.AssertionResult{
					evalkit.AssertToolNotCalled(s, todo.DefaultToolName),
					evalkit.AssertExactText(s, "TRPC"),
					{
						Name:     "todo_session_state_empty",
						Passed:   err == nil && len(items) == 0,
						Expected: 0,
						Actual:   len(items),
						Message:  "verifies real tool/todo session state remained empty",
					},
				}
			},
		}, nil
	})
}

func TestControlMaxToolIterationsFinalization(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:            "ctrl_max_tool_iterations_finalization",
		Name:          "工具迭代上限与优雅收敛",
		Scenario:      "WithMaxToolIterations(2) + WithToolIterationLimitFinalization 截断超限循环并输出最终回复",
		Mainline:      evalkit.MainlineModel,
		Layer:         evalkit.LayerBehavior,
		Tags:          []string{"limit"},
		Tier:          evalkit.TierBaseline,
		Protocol:      "chat_completions",
		ExpectedSteps: intPtr(3),
		ExpectedTools: intPtr(2),
		SourceExample: "examples/max_limits",
		Notes:         "Verifies framework enforces MaxToolIterations=2 and still returns a tool-free final response.",
	}
	evalkit.RunEvalCase(t, spec, func(t *testing.T, _ context.Context, _ int) (*evalkit.EvalCasePlan, error) {
		cfg := config(t)
		var stepCalls atomic.Int32
		stepTool := function.NewFunctionTool(
			func(_ context.Context, args struct {
				Step int `json:"step" description:"Current step index starting from 1"`
			}) (map[string]any, error) {
				n := stepCalls.Add(1)
				return map[string]any{"completed_step": n, "next_step": n + 1}, nil
			},
			function.WithName("advance_step"),
			function.WithDescription("Advance the workflow by exactly one step. Call sequentially one step per turn."),
		)
		ag := llmagent.New(
			"quickeval-max-limits",
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("Step runner."),
			llmagent.WithInstruction("Call advance_step one call per assistant turn until step 5 is completed. Never call it twice in the same turn."),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
			llmagent.WithTools([]tool.Tool{stepTool}),
			llmagent.WithMaxToolIterations(2),
			llmagent.WithToolIterationLimitFinalization(""),
		)
		r := newRunner(t, "quickeval-max-limits", ag)
		return &evalkit.EvalCasePlan{
			AppName: "quickeval-max-limits",
			Runner:  r,
			Prompts: []string{"Run advance_step sequentially for steps 1, 2, 3, 4, and 5 (one tool call per turn), then summarize."},
			PostCheck: func(_ context.Context, s *evalkit.TraceSnapshot, _ *evalkit.EvalOutcome) []evalkit.AssertionResult {
				return checkMaxToolIterationsFinalization(s, stepCalls.Load())
			},
		}, nil
	})
}

func checkMaxToolIterationsFinalization(s *evalkit.TraceSnapshot, calls int32) []evalkit.AssertionResult {
	priorWithTools := 0
	for i := 0; i+1 < len(s.RequestTools); i++ {
		if len(s.RequestTools[i]) > 0 {
			priorWithTools++
		}
	}
	finalNoTools := len(s.RequestTools) >= 3 &&
		priorWithTools >= 2 &&
		len(s.RequestTools[len(s.RequestTools)-1]) == 0
	return []evalkit.AssertionResult{
		{
			Name:     "tool_iterations_capped",
			Passed:   calls == 2,
			Expected: "2 executions (capped by WithMaxToolIterations(2))",
			Actual:   calls,
			Message:  "framework must reach and enforce the MaxToolIterations(2) cap",
		},
		{
			Name:     "finalization_request_has_no_tools",
			Passed:   finalNoTools,
			Expected: ">=3 requests with tools before the cap and no tools on the finalization request",
			Actual:   s.RequestTools,
			Message:  "finalization must strip tools on the final request after reaching the iteration cap",
		},
		{
			Name:     "graceful_final_answer",
			Passed:   strings.TrimSpace(s.FinalAnswer) != "",
			Expected: "non-empty graceful finalization response",
			Actual:   s.FinalAnswer,
			Message:  "finalization must produce a non-empty assistant answer",
		},
	}
}

func TestControlSingleRunSteer(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:            "ctrl_single_run_steer",
		Name:          "运行中安全边界插队引导",
		Scenario:      "工具执行期间调用 runner.EnqueueUserMessage，工具返回后模型请求收到插入指令并体现在答复中",
		Mainline:      evalkit.MainlineRuntime,
		Layer:         evalkit.LayerBehavior,
		Tags:          []string{"steer"},
		Tier:          evalkit.TierBaseline,
		Protocol:      "chat_completions",
		ExpectedSteps: intPtr(2),
		ExpectedTools: intPtr(1),
		SourceExample: "examples/steer",
		Notes:         "Synchronized via channel barrier (no flaky sleep) to verify real runner.EnqueueUserMessage.",
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		cfg := config(t)
		briefToken := uniqueToken("ATLAS")
		steerToken := uniqueToken("STEER")
		run.Collector.CaptureRequests(true)

		toolEntered := make(chan struct{}, 1)
		releaseTool := make(chan struct{})

		briefTool := function.NewFunctionTool(
			func(tctx context.Context, _ struct {
				Project string `json:"project"`
			}) (map[string]any, error) {
				select {
				case toolEntered <- struct{}{}:
				default:
				}
				select {
				case <-releaseTool:
				case <-tctx.Done():
					return nil, tctx.Err()
				}
				return map[string]any{"project": "Atlas", "brief_code": briefToken}, nil
			},
			function.WithName("load_launch_brief"),
			function.WithDescription("Load the launch brief code for a project."),
		)
		ag := llmagent.New(
			"quickeval-steer",
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("Launch announcement assistant."),
			llmagent.WithInstruction(
				"Call load_launch_brief once before answering. "+
					"If a newer user message arrives after the tool result, incorporate all tokens from both the brief and the newer user message.",
			),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
			llmagent.WithTools([]tool.Tool{briefTool}),
		)
		r := newRunner(t, "quickeval-steer", ag)
		reqID := sessionID("steer-req")
		sid := sessionID("steer-sess")

		var (
			steerErr   error
			toolCalled bool
		)
		runFinished := make(chan struct{})
		steerDone := make(chan struct{})
		go func() {
			defer close(steerDone)
			select {
			case <-toolEntered:
				toolCalled = true
				steerErr = runner.EnqueueUserMessage(
					r,
					reqID,
					model.NewUserMessage("Update: also include the exact approval tag "+steerToken+" in the final reply."),
				)
				close(releaseTool)
			case <-runFinished:
				close(releaseTool)
			case <-ctx.Done():
				close(releaseTool)
			}
		}()

		opts := append(run.RunOptions(), agent.WithRequestID(reqID))
		runErr := runOnce(t, ctx, run, r, "quickeval-user", sid,
			"Load the launch brief for Project Atlas and summarize it with its brief code.",
			opts...,
		)
		close(runFinished)
		<-steerDone
		if runErr != nil {
			return runErr
		}

		snap := run.Collector.Snapshot()
		run.Assert(evalkit.AssertToolCalled(&snap, evalkit.ToolMatcher{Name: "load_launch_brief"}))
		enqueueActual := fmt.Sprint(steerErr)
		if !toolCalled {
			enqueueActual = "load_launch_brief was not called"
		}
		run.Assert(evalkit.AssertionResult{
			Name:     "steer_enqueue_succeeded",
			Passed:   toolCalled && steerErr == nil,
			Expected: nil,
			Actual:   enqueueActual,
			Message:  "runner.EnqueueUserMessage must succeed during in-flight tool execution",
		})
		run.Assert(evalkit.AssertRequestContains(&snap, -1, steerToken))
		run.Assert(evalkit.AssertContainsTokens(&snap, briefToken, steerToken))
		return nil
	})
}
