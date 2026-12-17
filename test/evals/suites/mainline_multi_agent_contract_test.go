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

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/chainagent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/agent/parallelagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	agenttool "trpc.group/trpc-go/trpc-agent-go/tool/agent"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit/scripted"
)

// Mainline 5: transfer_to_agent routes strictly to the named sub-agent (index 1
// to prevent first-child false positives), leaves sibling untouched, ends the
// coordinator invocation after handoff, and rejects unknown target names cleanly.
func TestMultiAgentTransferRoutingContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "ma_transfer_routing_contract",
		Name:         "子 Agent 转交路由与非法目标拒绝（契约）",
		Scenario:     "合法转交索引 1 的 sales-agent 时兄弟 0 调用且原 coordinator 结束；非法目标名被拒绝且不误调任何子 Agent",
		Mainline:     evalkit.MainlineMultiAgent,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Scope:        "tree",
		Tags:         []string{"transfer", "routing"},
		ExpectedRuns: intPtr(2),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		salesToken := uniqueToken("SALES-OK")

		// Run 1: valid transfer to index-1 sub-agent sales-agent.
		billingModel1 := scripted.New("billing-1", scripted.Reply("BILLING-UNUSED"))
		salesModel1 := scripted.New("sales-1", scripted.Reply("QUOTE:"+salesToken))
		coordModel1 := scripted.New("coord-1",
			scripted.ToolCall("call-xfer-sales", "transfer_to_agent", map[string]any{
				"agent_name": "sales-agent",
				"message":    "handle enterprise pricing",
			}),
			scripted.Reply("COORDINATOR-SHOULD-NOT-CONTINUE"),
		)
		billing1 := llmagent.New("billing-agent", llmagent.WithModel(billingModel1))
		sales1 := llmagent.New("sales-agent", llmagent.WithModel(salesModel1))
		coord1 := llmagent.New("coordinator-agent",
			llmagent.WithModel(coordModel1),
			llmagent.WithSubAgents([]agent.Agent{billing1, sales1}),
		)
		r1 := newRunner(t, "ma-xfer-valid-app", coord1)
		c1, opts1, err := run.NewRun("valid_transfer")
		if err != nil {
			return err
		}
		c1.CaptureRequests(true)
		ev1, err := r1.Run(ctx, "u1", sessionID("xfer1"), model.NewUserMessage("need pricing"), opts1...)
		if err != nil {
			return fmt.Errorf("valid transfer run: %w", err)
		}
		st1 := c1.ConsumeContext(ctx, ev1)

		// Run 2: invalid target name must be rejected without calling any sub-agent.
		billingModel2 := scripted.New("billing-2", scripted.Reply("BILLING-UNUSED"))
		salesModel2 := scripted.New("sales-2", scripted.Reply("SALES-UNUSED"))
		coordModel2 := scripted.New("coord-2",
			scripted.ToolCall("call-xfer-bad", "transfer_to_agent", map[string]any{
				"agent_name": "nonexistent-specialist",
				"message":    "route nowhere",
			}),
			scripted.Reply("FALLBACK-COORDINATOR"),
		)
		billing2 := llmagent.New("billing-agent", llmagent.WithModel(billingModel2))
		sales2 := llmagent.New("sales-agent", llmagent.WithModel(salesModel2))
		coord2 := llmagent.New("coordinator-agent",
			llmagent.WithModel(coordModel2),
			llmagent.WithSubAgents([]agent.Agent{billing2, sales2}),
		)
		r2 := newRunner(t, "ma-xfer-invalid-app", coord2)
		c2, opts2, err := run.NewRun("invalid_transfer")
		if err != nil {
			return err
		}
		c2.CaptureRequests(true)
		ev2, err := r2.Run(ctx, "u1", sessionID("xfer2"), model.NewUserMessage("route bad"), opts2...)
		if err != nil {
			return fmt.Errorf("invalid transfer run: %w", err)
		}
		st2 := c2.ConsumeContext(ctx, ev2)

		snap1, snap2 := c1.Snapshot(), c2.Snapshot()
		run.UseSnapshot(evalkit.MergeSnapshots(snap1, snap2))

		run.Assert(evalkit.AssertStreamContains(st1, salesToken))
		run.Assert(evalkit.AssertStreamExcludes(st1, "COORDINATOR-SHOULD-NOT-CONTINUE"))
		run.Assert(evalkit.AssertFinalAuthor(&snap1, "sales-agent"))
		run.Assert(evalkit.AssertAuthorsExclude(&snap1, "billing-agent"))
		run.Assert(evalkit.AssertionResult{
			Name:     "transfer_message_reaches_target",
			Passed:   len(salesModel1.Requests()) == 1 && modelRequestContains(salesModel1.Requests()[0], "handle enterprise pricing"),
			Expected: "sales-agent request contains the transfer message",
			Actual:   len(salesModel1.Requests()),
			Message:  "the handoff message must be projected into the target agent request",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "valid_transfer_invocation_counts",
			Passed:   coordModel1.RequestCount() == 1 && salesModel1.RequestCount() == 1 && billingModel1.RequestCount() == 0,
			Expected: "coord=1 sales=1 billing=0",
			Actual:   fmt.Sprintf("coord=%d sales=%d billing=%d", coordModel1.RequestCount(), salesModel1.RequestCount(), billingModel1.RequestCount()),
			Message:  "after transfer, target runs once, sibling runs zero times, and coordinator stops",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "invalid_transfer_blocks_subagents",
			Passed:   billingModel2.RequestCount() == 0 && salesModel2.RequestCount() == 0 && coordModel2.RequestCount() == 2,
			Expected: "billing=0 sales=0 coord=2",
			Actual:   fmt.Sprintf("billing=%d sales=%d coord=%d", billingModel2.RequestCount(), salesModel2.RequestCount(), coordModel2.RequestCount()),
			Message:  "unknown transfer target must not invoke any sub-agent and must return control to coordinator",
		})
		run.Assert(evalkit.AssertStreamContains(st2, "FALLBACK-COORDINATOR"))
		run.Assert(evalkit.AssertionResult{
			Name:     "invalid_transfer_error_fed_back",
			Passed:   len(snap2.Requests) > 1 && requestToolMessageContains(snap2.Requests[1], "call-xfer-bad", "not found"),
			Expected: "second coordinator request carries the invalid-target tool result",
			Actual:   lastToolMessages(snap2),
			Message:  "the rejected target must be reported back under the originating call_id",
		})
		return nil
	})
}

// Mainline 5: AgentTool HistoryScopeIsolated must hide parent conversation
// secrets from the child model request, whereas HistoryScopeParentBranch must
// project them; in both modes the parent resumes after child completion.
func TestMultiAgentAgentToolHistoryScopeContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "ma_agenttool_history_scope",
		Name:         "AgentTool 历史作用域隔离与继承（契约）",
		Scenario:     "Isolated 模式下子 Agent 请求不含父历史秘密，ParentBranch 模式下包含父历史秘密；两者子完成后父均继续发模型请求",
		Mainline:     evalkit.MainlineMultiAgent,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Scope:        "tree",
		Tags:         []string{"agent_tool", "isolation", "history_scope"},
		ExpectedRuns: intPtr(4),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		runScopeCase := func(label string, scope agenttool.HistoryScope) (*scripted.Model, *scripted.Model, *evalkit.Collector, string, string, string, error) {
			parentSecret := uniqueToken("PARENT-HIST")
			childQuery := uniqueToken("CHILD-REQ")
			childInstruction := uniqueToken("CHILD-INSTR")
			childModel := scripted.New("child-"+label, scripted.Reply("CHILD-DONE-"+label))
			parentModel := scripted.New("parent-"+label,
				scripted.Reply("SEED-ACK"),
				scripted.ToolCall("call-child-"+label, "specialist", map[string]any{"request": childQuery}),
				scripted.Reply("PARENT-FINAL-"+label),
			)
			child := llmagent.New("specialist",
				llmagent.WithModel(childModel),
				llmagent.WithInstruction("Child private instruction "+childInstruction),
			)
			parent := llmagent.New("parent-agent",
				llmagent.WithModel(parentModel),
				llmagent.WithTools([]tool.Tool{agenttool.NewTool(child, agenttool.WithHistoryScope(scope))}),
			)
			r := newRunner(t, "ma-scope-"+label, parent)
			c, opts, err := run.NewRun(label)
			if err != nil {
				return nil, nil, nil, "", "", "", err
			}
			sid := sessionID("scope-" + label)
			// Turn 1: seed private parent secret.
			ev1, err := r.Run(ctx, "u1", sid, model.NewUserMessage("Parent private note: "+parentSecret), opts...)
			if err != nil {
				return nil, nil, nil, "", "", "", fmt.Errorf("%s seed: %w", label, err)
			}
			c.ConsumeContext(ctx, ev1)
			// Turn 2: delegate to AgentTool.
			ev2, err := r.Run(ctx, "u1", sid, model.NewUserMessage("Delegate task now"), opts...)
			if err != nil {
				return nil, nil, nil, "", "", "", fmt.Errorf("%s delegate: %w", label, err)
			}
			c.ConsumeContext(ctx, ev2)
			return parentModel, childModel, c, parentSecret, childQuery, childInstruction, nil
		}

		pIso, cIso, colIso, secretIso, queryIso, instrIso, err := runScopeCase("isolated", agenttool.HistoryScopeIsolated)
		if err != nil {
			return err
		}
		pBr, cBr, colBr, secretBr, queryBr, instrBr, err := runScopeCase("parent_branch", agenttool.HistoryScopeParentBranch)
		if err != nil {
			return err
		}
		run.UseSnapshot(evalkit.MergeSnapshots(colIso.Snapshot(), colBr.Snapshot()))

		isoReqs := cIso.Requests()
		brReqs := cBr.Requests()
		run.Assert(evalkit.AssertionResult{
			Name:     "isolated_child_receives_query_without_parent_secret",
			Passed:   len(isoReqs) == 1 && modelRequestContains(isoReqs[0], queryIso) && !modelRequestContains(isoReqs[0], secretIso),
			Expected: "child request contains query and omits parent secret",
			Actual:   fmt.Sprintf("reqs=%d hasQuery=%v hasSecret=%v", len(isoReqs), len(isoReqs) > 0 && modelRequestContains(isoReqs[0], queryIso), len(isoReqs) > 0 && modelRequestContains(isoReqs[0], secretIso)),
			Message:  "HistoryScopeIsolated must isolate parent session history from child agent",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "parent_branch_child_inherits_parent_secret",
			Passed:   len(brReqs) == 1 && modelRequestContains(brReqs[0], queryBr) && modelRequestContains(brReqs[0], secretBr),
			Expected: "child request contains both query and inherited parent secret",
			Actual:   fmt.Sprintf("reqs=%d hasQuery=%v hasSecret=%v", len(brReqs), len(brReqs) > 0 && modelRequestContains(brReqs[0], queryBr), len(brReqs) > 0 && modelRequestContains(brReqs[0], secretBr)),
			Message:  "HistoryScopeParentBranch must project parent history into child agent",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "parents_continued_after_child",
			Passed:   pIso.RequestCount() == 3 && pBr.RequestCount() == 3,
			Expected: "3 parent model requests each (seed + delegate + finalize)",
			Actual:   fmt.Sprintf("iso=%d branch=%d", pIso.RequestCount(), pBr.RequestCount()),
			Message:  "parent must invoke a follow-up model step after child AgentTool completes",
		})
		run.Assert(evalkit.AssertionResult{
			Name:     "child_instruction_does_not_leak_to_parent",
			Passed:   !anyModelRequestContains(pIso.Requests(), instrIso) && !anyModelRequestContains(pBr.Requests(), instrBr),
			Expected: "parent requests omit the child-only instruction",
			Actual:   fmt.Sprintf("isoLeak=%v branchLeak=%v", anyModelRequestContains(pIso.Requests(), instrIso), anyModelRequestContains(pBr.Requests(), instrBr)),
			Message:  "child-internal prompt text must not contaminate the parent conversation",
		})
		return nil
	})
}

// Mainline 5: ChainAgent writes upstream OutputKey into session state and
// injects it into downstream instruction via placeholder.
func TestMultiAgentChainOutputKeyContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:       "ma_chain_outputkey_contract",
		Name:     "ChainAgent + OutputKey 状态传递（契约）",
		Scenario: "上游写 OutputKey 落盘 Session.State，下游指令通过 {research_findings} 在 RoleSystem 中精确读到上游输出",
		Mainline: evalkit.MainlineMultiAgent,
		Layer:    evalkit.LayerContract,
		Tier:     evalkit.TierBaseline,
		Protocol: "scripted",
		Scope:    "tree",
		Tags:     []string{"chain", "output_key"},
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		run.Collector.CaptureRequests(true)
		factCode := uniqueToken("FACT")
		upstreamOutput := "Finding code is " + factCode

		research := llmagent.New("research-agent",
			llmagent.WithModel(scripted.New("research-model", scripted.Reply(upstreamOutput))),
			llmagent.WithOutputKey("research_findings"),
		)
		writer := llmagent.New("writer-agent",
			llmagent.WithModel(scripted.New("writer-model", scripted.Reply("BRIEF:"+factCode))),
			llmagent.WithInstruction("Executive brief based on: {research_findings}"),
		)
		chain := chainagent.New("chain-contract", chainagent.WithSubAgents([]agent.Agent{research, writer}))
		const appName = "chain-contract-app"
		r, sessions := newRunnerWithSessions(t, appName, chain)
		sid := sessionID("chain")

		ev, err := r.Run(ctx, "u1", sid, model.NewUserMessage("produce brief"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(ev)
		snap := run.Collector.Snapshot()
		sess := getSessionOrNil(ctx, sessions, appName, "u1", sid)

		var stateVal string
		if sess != nil {
			if raw, ok := sess.GetState("research_findings"); ok {
				stateVal = string(raw)
			}
		}
		run.Assert(evalkit.AssertAuthorsInclude(&snap, "research-agent", "writer-agent"))
		run.Assert(evalkit.AssertFinalAuthor(&snap, "writer-agent"))
		run.Assert(evalkit.AssertionResult{
			Name:     "output_key_equals_upstream_output",
			Passed:   strings.TrimSpace(stateVal) == upstreamOutput,
			Expected: upstreamOutput,
			Actual:   stateVal,
			Message:  "Session.State[research_findings] must match upstream agent output",
		})
		run.Assert(evalkit.AssertRequestRoleContains(&snap, -1, model.RoleSystem, factCode))
		run.Assert(evalkit.AssertStreamContains(stream, factCode))
		return nil
	})
}

// Mainline 5: ParallelAgent must genuinely overlap branch executions (proven
// via cross-waiting gates that deadlock if serialized), keep sibling requests
// isolated, and deliver both branch outputs to the caller.
func TestMultiAgentParallelTrueConcurrencyContract(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:           "ma_parallel_true_concurrency",
		Name:         "ParallelAgent 真并发重叠与分支隔离（契约）",
		Scenario:     "双分支脚本模型通过双向门闩互等（串行必超时）；兄弟分支请求不含对方标记，双份结果均交付调用方",
		Mainline:     evalkit.MainlineMultiAgent,
		Layer:        evalkit.LayerContract,
		Tier:         evalkit.TierBaseline,
		Protocol:     "scripted",
		Scope:        "tree",
		Tags:         []string{"parallel", "concurrency", "isolation"},
		Timeout:      "15s",
		ExpectedRuns: intPtr(2),
	}
	evalkit.RunCase(t, spec, func(t *testing.T, ctx context.Context, run *evalkit.CaseContext) error {
		secTag := uniqueToken("SEC-BRANCH")
		costTag := uniqueToken("COST-BRANCH")
		secHistory := uniqueToken("SEC-HISTORY")
		costHistory := uniqueToken("COST-HISTORY")
		secEntered, markSecEntered := scripted.Gate()
		costEntered, markCostEntered := scripted.Gate()
		t.Cleanup(markSecEntered)
		t.Cleanup(markCostEntered)

		secModel := scripted.New("sec-model",
			scripted.Respond(func(hCtx context.Context, _ *model.Request) ([]scripted.Frame, error) {
				markSecEntered()
				select {
				case <-costEntered:
				case <-hCtx.Done():
					return nil, fmt.Errorf("cost branch never overlapped with security branch: %w", hCtx.Err())
				}
				return []scripted.Frame{{
					Content: "SECURITY:" + secHistory,
					Done:    true,
					Usage:   &model.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
				}}, nil
			}),
			scripted.Reply("SECOND-SECURITY:"+secHistory),
		)
		costModel := scripted.New("cost-model",
			scripted.Respond(func(hCtx context.Context, _ *model.Request) ([]scripted.Frame, error) {
				markCostEntered()
				select {
				case <-secEntered:
				case <-hCtx.Done():
					return nil, fmt.Errorf("security branch never overlapped with cost branch: %w", hCtx.Err())
				}
				return []scripted.Frame{{
					Content: "COST:" + costHistory,
					Done:    true,
					Usage:   &model.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
				}}, nil
			}),
			scripted.Reply("SECOND-COST:"+costHistory),
		)

		secAgent := llmagent.New("security-analyst",
			llmagent.WithModel(secModel),
			llmagent.WithInstruction("Security private instruction "+secTag),
		)
		costAgent := llmagent.New("cost-analyst",
			llmagent.WithModel(costModel),
			llmagent.WithInstruction("Cost private instruction "+costTag),
		)
		parallel := parallelagent.New("parallel-contract", parallelagent.WithSubAgents([]agent.Agent{secAgent, costAgent}))
		r := newRunner(t, "parallel-contract-app", parallel)

		sid := sessionID("par")
		ev, err := r.Run(ctx, "u1", sid, model.NewUserMessage("evaluate migration"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("run: %w", err)
		}
		stream := run.Consume(ev)

		// Second turn: each branch must keep only its own history, proving the
		// parallel branches do not share session events.
		ev2, err := r.Run(ctx, "u1", sid, model.NewUserMessage("repeat"), run.RunOptions()...)
		if err != nil {
			return fmt.Errorf("second run: %w", err)
		}
		stream2 := run.Consume(ev2)
		snap := run.Collector.Snapshot()

		secReqs := secModel.Requests()
		costReqs := costModel.Requests()
		run.Assert(evalkit.AssertStreamTerminal(stream, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertStreamTerminal(stream2, evalkit.TerminalCompleted))
		run.Assert(evalkit.AssertAuthorsInclude(&snap, "security-analyst", "cost-analyst"))
		run.Assert(evalkit.AssertStreamContains(stream, secHistory))
		run.Assert(evalkit.AssertStreamContains(stream, costHistory))
		run.Assert(evalkit.AssertionResult{
			Name:     "sibling_requests_isolated",
			Passed:   len(secReqs) == 2 && len(costReqs) == 2 && !modelRequestContains(secReqs[0], costTag) && !modelRequestContains(costReqs[0], secTag),
			Expected: "security request omits costTag and cost request omits secTag",
			Actual:   fmt.Sprintf("secReqs=%d costReqs=%d", len(secReqs), len(costReqs)),
			Message:  "parallel branches must not leak instructions into sibling requests",
		})
		run.Assert(evalkit.AssertionResult{
			Name: "branch_history_isolated_on_turn_two",
			Passed: len(secReqs) == 2 && len(costReqs) == 2 &&
				modelRequestContains(secReqs[1], secHistory) && !modelRequestContains(secReqs[1], costHistory) &&
				modelRequestContains(costReqs[1], costHistory) && !modelRequestContains(costReqs[1], secHistory),
			Expected: "each branch sees only its own first-turn answer",
			Actual:   fmt.Sprintf("sec2=%v cost2=%v", reqSummary(secReqs), reqSummary(costReqs)),
			Message:  "parallel branch histories must not cross-contaminate on the next turn",
		})
		return nil
	})
}

func modelRequestContains(req *model.Request, token string) bool {
	if req == nil || token == "" {
		return false
	}
	for _, msg := range req.Messages {
		if strings.Contains(msg.Content, token) {
			return true
		}
	}
	return false
}

func anyModelRequestContains(requests []*model.Request, token string) bool {
	for _, req := range requests {
		if modelRequestContains(req, token) {
			return true
		}
	}
	return false
}

func reqSummary(requests []*model.Request) []string {
	var out []string
	for i, req := range requests {
		var parts []string
		for _, msg := range req.Messages {
			parts = append(parts, string(msg.Role)+":"+truncateText(msg.Content, 24))
		}
		out = append(out, fmt.Sprintf("req%d[%s]", i, strings.Join(parts, "|")))
	}
	return out
}
