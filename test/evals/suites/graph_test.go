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
	"reflect"
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent/graphagent"
	"trpc.group/trpc-go/trpc-agent-go/graph"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
)

func TestGraphConditionalSalesRouting(t *testing.T) {
	runConditionalGraphCase(t, evalkit.CaseSpec{
		ID:            "graph_conditional_sales_routing",
		Name:          "Graph 条件路由（销售分支）",
		Scenario:      "AddLLMNode 路由到 sales_branch，校验节点集合、排除 tech_branch 及 finish 写入的最终输出",
		Mainline:      evalkit.MainlineGraph,
		Layer:         evalkit.LayerBehavior,
		Tags:          []string{"routing"},
		Tier:          evalkit.TierBaseline,
		Protocol:      "chat_completions",
		ExpectedSteps: intPtr(1),
		ExpectedTools: intPtr(0),
		SourceExample: "examples/graph/basic",
		Notes:         "Symmetric LLM router case selecting SALES.",
	}, "We want enterprise licensing pricing and want to purchase 500 seats.", "sales")
}

func runConditionalGraphCase(t *testing.T, spec evalkit.CaseSpec, prompt, wantBranch string) {
	t.Helper()
	evalkit.RunEvalCase(t, spec, func(t *testing.T, _ context.Context, _ int) (*evalkit.EvalCasePlan, error) {
		cfg := config(t)
		techToken := uniqueToken("TECH_OUT")
		salesToken := uniqueToken("SALES_OUT")

		schema := graph.NewStateSchema()
		schema.AddField("route", graph.StateField{Type: reflect.TypeOf(""), Reducer: graph.DefaultReducer})
		schema.AddField("branch_output", graph.StateField{Type: reflect.TypeOf(""), Reducer: graph.DefaultReducer})
		schema.AddField(graph.StateKeyLastResponse, graph.StateField{Type: reflect.TypeOf(""), Reducer: graph.DefaultReducer})

		sg := graph.NewStateGraph(schema)
		sg.AddLLMNode("router", newModel(cfg),
			"Classify the user's request. Reply with ONLY the single word TECH for production troubleshooting or ONLY the single word SALES for pricing and purchases. No punctuation or other words.",
			nil,
			graph.WithGenerationConfig(generationConfig(cfg)),
		)
		sg.AddNode("capture_route", func(_ context.Context, state graph.State) (any, error) {
			raw, _ := state[graph.StateKeyLastResponse].(string)
			route, err := parseStrictGraphRoute(raw)
			if err != nil {
				return graph.State{"route": "invalid"}, nil
			}
			return graph.State{"route": route}, nil
		})
		sg.AddNode("tech_branch", func(_ context.Context, _ graph.State) (any, error) {
			return graph.State{"branch_output": "Troubleshooting playbook " + techToken}, nil
		})
		sg.AddNode("sales_branch", func(_ context.Context, _ graph.State) (any, error) {
			return graph.State{"branch_output": "Enterprise pricing desk " + salesToken}, nil
		})
		sg.AddNode("invalid_route", func(_ context.Context, _ graph.State) (any, error) {
			return graph.State{"branch_output": "Router returned invalid branch label."}, nil
		})
		sg.AddNode("finish", func(_ context.Context, state graph.State) (any, error) {
			out, _ := state["branch_output"].(string)
			return graph.State{graph.StateKeyLastResponse: out}, nil
		})
		sg.SetEntryPoint("router")
		sg.AddEdge("router", "capture_route")
		sg.AddConditionalEdges("capture_route", func(_ context.Context, state graph.State) (string, error) {
			switch state["route"] {
			case "tech":
				return "tech_branch", nil
			case "sales":
				return "sales_branch", nil
			default:
				return "invalid_route", nil
			}
		}, map[string]string{
			"tech_branch":   "tech_branch",
			"sales_branch":  "sales_branch",
			"invalid_route": "invalid_route",
		})
		sg.AddEdge("tech_branch", "finish")
		sg.AddEdge("sales_branch", "finish")
		sg.AddEdge("invalid_route", "finish")
		sg.SetFinishPoint("finish")

		g, err := sg.Compile()
		if err != nil {
			return nil, fmt.Errorf("compile graph: %w", err)
		}
		ga, err := graphagent.New("quickeval-conditional-graph", g)
		if err != nil {
			return nil, fmt.Errorf("create graph agent: %w", err)
		}
		r := newRunner(t, spec.ID, ga)

		otherBranch := "sales"
		wantToken := techToken
		otherToken := salesToken
		if wantBranch == "sales" {
			otherBranch = "tech"
			wantToken = salesToken
			otherToken = techToken
		}
		return &evalkit.EvalCasePlan{
			AppName: spec.ID,
			Runner:  r,
			Prompts: []string{prompt},
			PostCheck: func(_ context.Context, s *evalkit.TraceSnapshot, _ *evalkit.EvalOutcome) []evalkit.AssertionResult {
				const graphName = "quickeval-conditional-graph"
				return []evalkit.AssertionResult{
					evalkit.AssertGraphNodesExact(s,
						graphNodeID(graphName, "router"),
						graphNodeID(graphName, "capture_route"),
						graphNodeID(graphName, wantBranch+"_branch"),
						graphNodeID(graphName, "finish")),
					evalkit.AssertGraphNodesAbsentExact(s,
						graphNodeID(graphName, otherBranch+"_branch"),
						graphNodeID(graphName, "invalid_route")),
					evalkit.AssertContainsTokens(s, wantToken),
					evalkit.AssertExcludesTokens(s, otherToken),
				}
			},
		}, nil
	})
}

func parseStrictGraphRoute(raw string) (string, error) {
	cleaned := strings.TrimSpace(strings.Trim(raw, ".!\"'` \n\t"))
	switch strings.ToUpper(cleaned) {
	case "TECH":
		return "tech", nil
	case "SALES":
		return "sales", nil
	default:
		return "", fmt.Errorf("invalid strict graph route label %q", raw)
	}
}
