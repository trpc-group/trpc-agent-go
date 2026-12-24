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
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"

	"trpc.group/trpc-go/trpc-agent-go/test/evals/evalkit"
)

type placeRecommendation struct {
	Name       string  `json:"name"`
	Address    string  `json:"address"`
	City       string  `json:"city"`
	Category   string  `json:"category"`
	Rating     float64 `json:"rating"`
	PriceLevel string  `json:"price_level"`
	Notes      string  `json:"notes"`
}

func TestStructuredJSONSemantic(t *testing.T) {
	spec := evalkit.CaseSpec{
		ID:            "model_structured_json_semantic",
		Name:          "结构化输出 Schema 与反序列化",
		Scenario:      "WithStructuredOutputJSON 下发 JSON Schema 并校验 Event.StructuredOutput 非空、严格 JSON、全必填字段和上海语义",
		Mainline:      evalkit.MainlineModel,
		Layer:         evalkit.LayerBehavior,
		Tags:          []string{"structured_output"},
		Tier:          evalkit.TierBaseline,
		Protocol:      "chat_completions",
		ExpectedSteps: intPtr(1),
		ExpectedTools: intPtr(0),
		SourceExample: "examples/structuredoutput",
		Notes:         "Verifies framework ResponseFormat + Event.StructuredOutput + strict JSON without fence stripping.",
	}
	evalkit.RunEvalCase(t, spec, func(t *testing.T, _ context.Context, _ int) (*evalkit.EvalCasePlan, error) {
		cfg := config(t)
		ag := llmagent.New(
			"quickeval-structured",
			llmagent.WithModel(newModel(cfg)),
			llmagent.WithDescription("Recommends one place."),
			llmagent.WithInstruction("Return exactly one place recommendation in Shanghai with realistic rating (1-5), category, price_level, and notes."),
			llmagent.WithGenerationConfig(generationConfig(cfg)),
			llmagent.WithStructuredOutputJSON(new(placeRecommendation), true, "A single place recommendation."),
		)
		r := newRunner(t, spec.ID, ag)
		return &evalkit.EvalCasePlan{
			AppName: spec.ID,
			Runner:  r,
			Prompts: []string{"Recommend one notable place to visit in Shanghai. Return only the structured result."},
		}, nil
	}, func(s *evalkit.TraceSnapshot) []evalkit.AssertionResult {
		frameworkRes := evalkit.AssertStructuredOutputReceived(s)
		var got placeRecommendation
		jsonRes := evalkit.AssertStrictJSON(s, &got)
		if !jsonRes.Passed {
			return []evalkit.AssertionResult{frameworkRes, jsonRes}
		}
		city := strings.ToLower(strings.TrimSpace(got.City))
		cityOK := city == "shanghai" || strings.Contains(got.City, "上海")
		allRequired := got.Name != "" && got.Address != "" && got.City != "" &&
			got.Category != "" && got.Rating > 0 && got.Rating <= 5 && got.PriceLevel != "" && got.Notes != ""
		return []evalkit.AssertionResult{
			frameworkRes,
			jsonRes,
			{
				Name:     "city_semantic",
				Passed:   cityOK,
				Expected: "Shanghai",
				Actual:   got.City,
				Message:  "normalized city comparison",
			},
			{
				Name:     "required_fields_complete",
				Passed:   allRequired,
				Expected: "non-empty name/address/city/category/price_level/notes and rating in (0,5]",
				Actual:   got,
				Message:  "checks full schema fields",
			},
		}
	})
}
