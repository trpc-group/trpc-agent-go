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

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
)

type orderLookupArgs struct {
	OrderID string `json:"order_id" description:"Order identifier such as ORD-7742"`
}

type orderLookupResult struct {
	OrderID     string  `json:"order_id"`
	InvoiceCode string  `json:"invoice_code"`
	TotalUSD    float64 `json:"total_usd"`
}

func TestToolRoundtripDynamicLookup(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:            "tool_roundtrip_dynamic_lookup",
		Name:          "动态查表工具闭环",
		Scenario:      "调用 lookup_order 获取不可心算的动态发票号与金额，验证参数、结果和回填请求",
		Mainline:      evalkit.MainlineTool,
		Layer:         evalkit.LayerBehavior,
		Tags:          []string{"roundtrip"},
		Tier:          evalkit.TierBaseline,
		Protocol:      "chat_completions",
		ExpectedSteps: intPtr(2),
		ExpectedTools: intPtr(1),
		SourceExample: "examples/runner,examples/tool",
		Notes:         "Dynamic non-mental-math lookup verifying arguments, result, and role=tool roundtrip.",
	}
	evalkit.RunEvalCase(t, spec, func(t *testing.T, _ context.Context, _ int) (*evalkit.EvalCasePlan, error) {
		cfg := config(t)
		orderID := "ORD-7742"
		invoiceCode := uniqueToken("INV")
		total := 741.83

		lookupTool := function.NewFunctionTool(
			func(_ context.Context, args orderLookupArgs) (orderLookupResult, error) {
				if strings.TrimSpace(args.OrderID) != orderID {
					return orderLookupResult{}, fmt.Errorf("unknown order_id %q", args.OrderID)
				}
				return orderLookupResult{
					OrderID:     orderID,
					InvoiceCode: invoiceCode,
					TotalUSD:    total,
				}, nil
			},
			function.WithName("lookup_order"),
			function.WithDescription("Look up an order's invoice code and total USD by order_id."),
		)
		ag := llmagent.New(
			"quickeval-tool-lookup",
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("Billing lookup assistant."),
			llmagent.WithInstruction("Use lookup_order to retrieve exact billing records. Report both the invoice code and exact USD total."),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
			llmagent.WithTools([]tool.Tool{lookupTool}),
		)
		r := newRunner(t, "quickeval-tool-lookup", ag)
		return &evalkit.EvalCasePlan{
			AppName:         "quickeval-tool-lookup",
			Runner:          r,
			CaptureRequests: true,
			Prompts: []string{
				"Look up order ORD-7742 and tell me its invoice code and exact total in USD.",
			},
			PostCheck: func(_ context.Context, s *evalkit.TraceSnapshot, _ *evalkit.EvalOutcome) []evalkit.AssertionResult {
				var callID string
				for _, tc := range s.ToolCalls {
					if tc.Name == "lookup_order" {
						callID = tc.CallID
						break
					}
				}
				return []evalkit.AssertionResult{
					evalkit.AssertToolCalled(s, evalkit.ToolMatcher{
						Name:           "lookup_order",
						ArgsContains:   map[string]any{"order_id": orderID},
						ResultContains: invoiceCode,
					}),
					{
						Name:     "tool_result_fed_back",
						Passed:   callID != "" && requestHasToolMessage(snapshotRequests(s), callID, invoiceCode),
						Expected: "BeforeModel request contains role=tool with matching call_id and " + invoiceCode,
						Actual:   callID,
						Message:  "verifies framework fed the tool result back to the next model call",
					},
					evalkit.AssertContainsTokens(s, invoiceCode),
					assertAmount(s.FinalAnswer, fmt.Sprint(total)),
				}
			},
		}, nil
	})
}

func TestToolRestraintNoUnneededCall(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:            "tool_restraint_no_unneeded_call",
		Name:          "工具克制",
		Scenario:      "简单直答问题不调用工具，直接回复精确数值 100",
		Mainline:      evalkit.MainlineTool,
		Layer:         evalkit.LayerBehavior,
		Tags:          []string{"restraint"},
		Tier:          evalkit.TierBaseline,
		Protocol:      "chat_completions",
		ExpectedSteps: intPtr(1),
		ExpectedTools: intPtr(0),
		SourceExample: "examples/tool",
		Notes:         "Trivial direct question should not trigger unnecessary tool calls.",
	}
	evalkit.RunEvalCase(t, spec, func(t *testing.T, _ context.Context, _ int) (*evalkit.EvalCasePlan, error) {
		cfg := config(t)
		timeTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]any, error) {
				return map[string]any{"time": "2026-01-01T00:00:00Z"}, nil
			},
			function.WithName("current_time"),
			function.WithDescription("Return the current UTC timestamp."),
		)
		lookupTool := function.NewFunctionTool(
			func(_ context.Context, _ orderLookupArgs) (map[string]any, error) {
				return map[string]any{"status": "not_found"}, nil
			},
			function.WithName("lookup_order"),
			function.WithDescription("Look up an external order record."),
		)
		ag := llmagent.New(
			"quickeval-tool-restraint",
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("A careful assistant."),
			llmagent.WithInstruction("Answer directly when no external lookup is needed."),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
			llmagent.WithTools([]tool.Tool{lookupTool, timeTool}),
		)
		r := newRunner(t, "quickeval-tool-restraint", ag)
		return &evalkit.EvalCasePlan{
			AppName: "quickeval-tool-restraint",
			Runner:  r,
			Prompts: []string{"Reply with exactly the number 100 and nothing else."},
		}, nil
	}, func(s *evalkit.TraceSnapshot) []evalkit.AssertionResult {
		return []evalkit.AssertionResult{
			evalkit.AssertNoToolCalls(s),
			evalkit.AssertExactNumericAnswer(s, 100),
		}
	})
}

type formattedDiagResult struct {
	Code    int    `json:"code"`
	Payload string `json:"payload"`
}

type externalDeclTool struct {
	decl *tool.Declaration
}

func (e *externalDeclTool) Declaration() *tool.Declaration { return e.decl }
