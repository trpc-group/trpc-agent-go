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
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses/toolsearch"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/deferred"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
)

func TestResponsesNativeToolUse(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:            "model_responses_native_tool_use",
		Name:          "Responses 协议两跳工具依赖链",
		Scenario:      "responses.New 执行两跳不可心算依赖链：lookup_ticket→动态 CODE-*→redeem_code→WIN-*",
		Mainline:      evalkit.MainlineModel,
		Layer:         evalkit.LayerBehavior,
		Tags:          []string{"protocol"},
		Tier:          evalkit.TierBaseline,
		Protocol:      "responses",
		ExpectedSteps: intPtr(3),
		ExpectedTools: intPtr(2),
		SourceExample: "examples/openairesponses/tools",
		Notes:         "Non-mental-math two-hop chain proving Responses function_call -> function_call_output roundtrip.",
	}
	evalkit.RunEvalCase(t, spec, func(t *testing.T, _ context.Context, _ int) (*evalkit.EvalCasePlan, error) {
		cfg := config(t)
		ticketID := "TKT-904"
		unlockCode := uniqueToken("CODE")
		finalSecret := uniqueToken("WIN")

		lookupTicket := function.NewFunctionTool(
			func(_ context.Context, args struct {
				TicketID string `json:"ticket_id" description:"Ticket identifier such as TKT-904"`
			}) (map[string]any, error) {
				if strings.TrimSpace(args.TicketID) != ticketID {
					return nil, fmt.Errorf("unknown ticket_id %q", args.TicketID)
				}
				return map[string]any{"ticket_id": ticketID, "unlock_code": unlockCode}, nil
			},
			function.WithName("lookup_ticket"),
			function.WithDescription("Step 1: look up a ticket_id to retrieve its dynamic unlock_code."),
		)
		redeemCode := function.NewFunctionTool(
			func(_ context.Context, args struct {
				UnlockCode string `json:"unlock_code" description:"Exact unlock_code returned by lookup_ticket"`
			}) (map[string]any, error) {
				if strings.TrimSpace(args.UnlockCode) != unlockCode {
					return nil, fmt.Errorf("invalid unlock_code %q", args.UnlockCode)
				}
				return map[string]any{"final_secret": finalSecret}, nil
			},
			function.WithName("redeem_code"),
			function.WithDescription("Step 2: redeem the exact unlock_code from lookup_ticket to obtain the final_secret."),
		)

		var opts []responses.Option
		if cfg.BaseURL != "" {
			opts = append(opts, responses.WithBaseURL(cfg.BaseURL))
		}
		ag := llmagent.New(
			"quickeval-responses-tools",
			llmagent.WithModel(responses.New(cfg.Model, opts...)),
			llmagent.WithDescription("Ticket redemption assistant using the OpenAI Responses API."),
			llmagent.WithInstruction("First call lookup_ticket, then pass its unlock_code into redeem_code, then reply with the exact final_secret."),
			llmagent.WithGenerationConfig(model.GenerationConfig{
				Stream:      true,
				Temperature: floatPtr(cfg.Temperature),
				MaxTokens:   intPtr(cfg.MaxTokens),
			}),
			llmagent.WithTools([]tool.Tool{lookupTicket, redeemCode}),
		)
		r := newRunner(t, spec.ID, ag)
		return &evalkit.EvalCasePlan{
			AppName: spec.ID,
			Runner:  r,
			Prompts: []string{"Redeem ticket TKT-904 by first looking up its unlock code and then redeeming that code. Reply with the exact final secret."},
			PostCheck: func(_ context.Context, s *evalkit.TraceSnapshot, _ *evalkit.EvalOutcome) []evalkit.AssertionResult {
				return checkResponsesTwoHopChain(s, ticketID, unlockCode, finalSecret)
			},
		}, nil
	})
}

func checkResponsesTwoHopChain(s *evalkit.TraceSnapshot, ticketID, unlockCode, finalSecret string) []evalkit.AssertionResult {
	results := evalkit.AssertToolSubset(s, "lookup_ticket", "redeem_code")
	results = append(results,
		evalkit.AssertToolCalled(s, evalkit.ToolMatcher{
			Name:           "lookup_ticket",
			ArgsContains:   map[string]any{"ticket_id": ticketID},
			ResultContains: unlockCode,
		}),
		evalkit.AssertToolCalled(s, evalkit.ToolMatcher{
			Name:           "redeem_code",
			ArgsContains:   map[string]any{"unlock_code": unlockCode},
			ResultContains: finalSecret,
		}),
		assertResponsesChainedOrder(s, unlockCode),
		evalkit.AssertContainsTokens(s, finalSecret),
	)
	return results
}

func assertResponsesChainedOrder(s *evalkit.TraceSnapshot, unlockCode string) evalkit.AssertionResult {
	lookupIdx, redeemIdx := -1, -1
	redeemPassedCode := false
	for i, tc := range s.ToolCalls {
		if tc.Name == "lookup_ticket" && lookupIdx == -1 {
			lookupIdx = i
		}
		if tc.Name == "redeem_code" {
			redeemIdx = i
			var args struct {
				UnlockCode string `json:"unlock_code"`
			}
			if err := json.Unmarshal([]byte(tc.Arguments), &args); err == nil && args.UnlockCode == unlockCode {
				redeemPassedCode = true
			}
		}
	}
	passed := lookupIdx >= 0 && redeemIdx > lookupIdx && redeemPassedCode
	return evalkit.AssertionResult{
		Name:     "responses_two_hop_dependency",
		Passed:   passed,
		Expected: "lookup_ticket precedes redeem_code with unlock_code=" + unlockCode,
		Actual:   fmt.Sprintf("lookupIdx=%d redeemIdx=%d codeMatched=%v", lookupIdx, redeemIdx, redeemPassedCode),
		Message:  "verifies dependent argument forwarding across Responses function_call_output",
	}
}

func TestResponsesClientToolSearch(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:                 "model_responses_client_tool_search",
		Name:               "Responses 客户端 Tool Search 延迟加载",
		Scenario:           "responses.WithClientToolSearch(Keyword) + deferred.Tool 按需发现并调用延迟注册工具",
		Mainline:           evalkit.MainlineModel,
		Layer:              evalkit.LayerBehavior,
		Tags:               []string{"protocol", "tool_search"},
		Tier:               evalkit.TierHillclimb,
		Protocol:           "responses",
		RequiredCapability: "responses_tool_search",
		ExpectedSteps:      intPtr(3),
		ExpectedTools:      intPtr(2),
		SourceExample:      "examples/openairesponses/toolsearch",
		Notes:              "Capability-gated Responses client-side keyword tool_search with deferred.Tool.",
	}
	evalkit.RunEvalCase(t, spec, func(t *testing.T, _ context.Context, _ int) (*evalkit.EvalCasePlan, error) {
		cfg := config(t)
		etaToken := uniqueToken("ETA")

		shippingTool := function.NewFunctionTool(
			func(_ context.Context, args struct {
				ShipmentID string `json:"shipment_id"`
			}) (map[string]any, error) {
				return map[string]any{"shipment_id": args.ShipmentID, "eta_code": etaToken}, nil
			},
			function.WithName("get_shipping_eta"),
			function.WithDescription("Look up shipping delivery ETA code for a shipment_id."),
		)
		timeTool := function.NewFunctionTool(
			func(_ context.Context, _ struct{}) (map[string]any, error) {
				return map[string]any{"time": "2026-12-03T00:00:00Z"}, nil
			},
			function.WithName("current_time"),
			function.WithDescription("Return current UTC time."),
		)

		opts := []responses.Option{
			responses.WithClientToolSearch(toolsearch.NewKeyword()),
		}
		if cfg.BaseURL != "" {
			opts = append(opts, responses.WithBaseURL(cfg.BaseURL))
		}
		ag := llmagent.New(
			"quickeval-responses-toolsearch",
			llmagent.WithModel(responses.New(cfg.Model, opts...)),
			llmagent.WithDescription("Support assistant with deferred shipping tools."),
			llmagent.WithInstruction("Load deferred tools via tool search when needed, then report the exact eta_code."),
			llmagent.WithGenerationConfig(model.GenerationConfig{
				Stream:      true,
				Temperature: floatPtr(cfg.Temperature),
				MaxTokens:   intPtr(cfg.MaxTokens),
			}),
			llmagent.WithTools([]tool.Tool{
				timeTool,
				deferred.Tool(shippingTool),
			}),
		)
		r := newRunner(t, spec.ID, ag)
		return &evalkit.EvalCasePlan{
			AppName: spec.ID,
			Runner:  r,
			Prompts: []string{"Find and report the exact shipping ETA code for shipment SHP-301."},
			PostCheck: func(_ context.Context, s *evalkit.TraceSnapshot, _ *evalkit.EvalOutcome) []evalkit.AssertionResult {
				return []evalkit.AssertionResult{
					evalkit.AssertToolSearchCalls(s, 1),
					evalkit.AssertToolCalled(s, evalkit.ToolMatcher{
						Name:           "get_shipping_eta",
						ArgsContains:   map[string]any{"shipment_id": "SHP-301"},
						ResultContains: etaToken,
					}),
					evalkit.AssertContainsTokens(s, etaToken),
				}
			},
		}, nil
	})
}
