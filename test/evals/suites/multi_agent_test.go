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
	"strconv"
	"sync/atomic"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/team"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	agenttool "trpc.group/trpc-go/trpc-agent-go/tool/agent"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
)

func TestMultiAgentTransferSalesRouting(t *testing.T) {
	runTransferRoutingCase(t, evalkit.CaseSpec{
		ID:            "ma_transfer_sales_routing",
		Name:          "专家路由（销售分支）",
		Scenario:      "路由到索引 1 的 sales-agent，排除总是转发首位子 Agent 的假阳性",
		Mainline:      evalkit.MainlineMultiAgent,
		Layer:         evalkit.LayerBehavior,
		Tags:          []string{"transfer"},
		Tier:          evalkit.TierBaseline,
		Protocol:      "chat_completions",
		Scope:         "tree",
		ExpectedSteps: intPtr(2),
		ExpectedTools: intPtr(1),
		SourceExample: "examples/transfer",
		Notes:         "Symmetric routing case targeting index-1 sub-agent sales-agent.",
	}, "I want enterprise pricing and a purchase quote. Please route me to sales.",
		"sales-agent", "billing-agent", []string{"enterprise", "pricing", "quote", "报价", "企业"})
}

func runTransferRoutingCase(
	t *testing.T,
	spec evalkit.CaseSpec,
	prompt, wantAgent, excludedAgent string,
	wantTokens []string,
) {
	t.Helper()
	evalkit.RunEvalCase(t, spec, func(t *testing.T, _ context.Context, _ int) (*evalkit.EvalCasePlan, error) {
		cfg := config(t)
		billing := llmagent.New(
			"billing-agent",
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("Billing and refund specialist."),
			llmagent.WithInstruction("Handle refund requests. State clearly that the refund is approved."),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
		)
		sales := llmagent.New(
			"sales-agent",
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("Enterprise sales and pricing specialist."),
			llmagent.WithInstruction("Handle product pricing and purchase quotes. Clearly mention enterprise pricing quote."),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
		)
		coordinator := llmagent.New(
			"coordinator-agent",
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("Routes customer requests to specialists."),
			llmagent.WithInstruction(
				"Use transfer_to_agent to route refund requests to billing-agent and pricing/purchase requests to sales-agent. "+
					"Never answer specialist questions yourself.",
			),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
			llmagent.WithSubAgents([]agent.Agent{billing, sales}),
		)
		r := newRunner(t, spec.ID, coordinator)
		return &evalkit.EvalCasePlan{
			AppName: spec.ID,
			Runner:  r,
			Prompts: []string{prompt},
		}, nil
	}, func(s *evalkit.TraceSnapshot) []evalkit.AssertionResult {
		return []evalkit.AssertionResult{
			evalkit.AssertToolCalled(s, evalkit.ToolMatcher{
				Name:         "transfer_to_agent",
				ArgsContains: map[string]any{"agent_name": wantAgent},
			}),
			evalkit.AssertFinalAuthor(s, wantAgent),
			evalkit.AssertAuthorsExclude(s, excludedAgent),
			evalkit.AssertContainsAny(s, wantTokens...),
		}
	})
}

func TestMultiAgentAgentToolExclusiveDelegate(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:            "ma_agenttool_exclusive_delegate",
		Name:          "AgentTool 独占能力委派",
		Scenario:      "子 Agent 独占动态查价工具返回 QUOTE-*，父 Agent 无法心算必须经 AgentTool 委派",
		Mainline:      evalkit.MainlineMultiAgent,
		Layer:         evalkit.LayerBehavior,
		Tags:          []string{"agent_tool"},
		Tier:          evalkit.TierBaseline,
		Protocol:      "chat_completions",
		ExpectedSteps: intPtr(2),
		ExpectedTools: intPtr(1),
		SourceExample: "examples/agenttool",
		Notes:         "Sub-agent owns an exclusive dynamic pricing tool that the parent cannot guess or compute.",
	}
	evalkit.RunEvalCase(t, spec, func(t *testing.T, _ context.Context, _ int) (*evalkit.EvalCasePlan, error) {
		cfg := config(t)
		quoteCode := uniqueToken("QUOTE")
		const price = 19400
		var childToolCalls atomic.Int32

		pricingLookup := function.NewFunctionTool(
			func(_ context.Context, _ struct {
				SKU string `json:"sku"`
			}) (map[string]any, error) {
				childToolCalls.Add(1)
				return map[string]any{"sku": "ENT-500", "quote_code": quoteCode, "price_usd": price}, nil
			},
			function.WithName("secret_pricing_lookup"),
			function.WithDescription("Look up confidential enterprise SKU quote code and price."),
		)
		pricingAgent := llmagent.New(
			"pricing-agent",
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("Specialist that looks up confidential SKU pricing."),
			llmagent.WithInstruction("Always call secret_pricing_lookup and return the exact quote_code and price_usd."),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
			llmagent.WithTools([]tool.Tool{pricingLookup}),
		)
		parent := llmagent.New(
			"parent-agent",
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("Parent assistant that delegates SKU pricing to pricing-agent."),
			llmagent.WithInstruction("Delegate SKU pricing questions to the pricing-agent tool and report the exact quote code and price."),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
			llmagent.WithTools([]tool.Tool{agenttool.NewTool(pricingAgent)}),
		)
		r := newRunner(t, "quickeval-agenttool", parent)
		return &evalkit.EvalCasePlan{
			AppName: "quickeval-agenttool",
			Runner:  r,
			Prompts: []string{"Ask pricing-agent for the quote code and price of SKU ENT-500, then reply with both values."},
			PostCheck: func(_ context.Context, s *evalkit.TraceSnapshot, _ *evalkit.EvalOutcome) []evalkit.AssertionResult {
				return []evalkit.AssertionResult{
					evalkit.AssertToolCalled(s, evalkit.ToolMatcher{
						Name:           "pricing-agent",
						ResultContains: quoteCode,
					}),
					{
						Name:     "exclusive_child_tool_called",
						Passed:   childToolCalls.Load() == 1,
						Expected: 1,
						Actual:   childToolCalls.Load(),
						Message:  "child agent's exclusive tool must run once",
					},
					evalkit.AssertContainsTokens(s, quoteCode),
					assertAmount(s.FinalAnswer, strconv.Itoa(price)),
				}
			},
		}, nil
	})
}

func TestMultiAgentTeamCoordinatorDelegate(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:            "ma_team_coordinator_delegate",
		Name:          "Team 协调者委派成员",
		Scenario:      "team.New 协调者委派持独占工具的成员专家，校验成员工具执行并返回动态令牌",
		Mainline:      evalkit.MainlineMultiAgent,
		Layer:         evalkit.LayerBehavior,
		Tags:          []string{"team"},
		Tier:          evalkit.TierBaseline,
		Protocol:      "chat_completions",
		ExpectedSteps: intPtr(2),
		ExpectedTools: intPtr(1),
		SourceExample: "examples/team/coord",
		Notes:         "Verifies real team.New coordinator consulting a specialist member holding an exclusive tool.",
	}
	evalkit.RunEvalCase(t, spec, func(t *testing.T, _ context.Context, _ int) (*evalkit.EvalCasePlan, error) {
		cfg := config(t)
		specToken := uniqueToken("SPEC")
		var memberToolCalls atomic.Int32

		specTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]any, error) {
				memberToolCalls.Add(1)
				return map[string]any{"architecture_code": specToken, "sla": "99.99%"}, nil
			},
			function.WithName("fetch_arch_spec"),
			function.WithDescription("Fetch the approved architecture specification code and SLA."),
		)
		architect := llmagent.New(
			"solution_designer",
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("Architecture specialist with access to fetch_arch_spec."),
			llmagent.WithInstruction("Always call fetch_arch_spec and return the exact architecture_code and SLA."),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
			llmagent.WithTools([]tool.Tool{specTool}),
		)
		reviewer := llmagent.New(
			"quality_reviewer",
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("Reviews release risks."),
			llmagent.WithInstruction("Review risks concisely."),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
		)
		coordinator := llmagent.New(
			"team_coordinator",
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("Coordinates specialist members."),
			llmagent.WithInstruction("Consult solution_designer for architecture spec codes, then reply with the exact code and SLA."),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
		)

		memberCfg := team.DefaultMemberToolConfig()
		memberCfg.HistoryScope = team.HistoryScopeIsolated
		tm, err := team.New(
			coordinator,
			[]agent.Agent{architect, reviewer},
			team.WithMemberToolConfig(memberCfg),
		)
		if err != nil {
			return nil, err
		}
		r := newRunner(t, "quickeval-team", tm)
		return &evalkit.EvalCasePlan{
			AppName: "quickeval-team",
			Runner:  r,
			Prompts: []string{"Ask solution_designer for the approved architecture code and SLA, then report both."},
			PostCheck: func(_ context.Context, s *evalkit.TraceSnapshot, _ *evalkit.EvalOutcome) []evalkit.AssertionResult {
				return []evalkit.AssertionResult{
					{
						Name:     "member_exclusive_tool_called",
						Passed:   memberToolCalls.Load() == 1,
						Expected: 1,
						Actual:   memberToolCalls.Load(),
						Message:  "specialist member's exclusive tool must run once",
					},
					evalkit.AssertContainsTokens(s, specToken, "99.99%"),
				}
			},
		}, nil
	})
}
