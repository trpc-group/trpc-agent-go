//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package decision provides an opt-in, Decider-backed hallucination evaluator.
package decision

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"trpc.group/trpc-go/trpc-agent-go/decision"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/evalresult"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/evalset"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/evaluator"
	preparation "trpc.group/trpc-go/trpc-agent-go/evaluation/evaluator/llm/internal/hallucination"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/score"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/status"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// decisionEvaluator is a local prototype. It preserves the existing evaluator
// contract but uses one batch of decisions for each invocation's claims.
type decisionEvaluator struct {
	decider decision.Decider
}

type decisionClaim struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type decisionEvidence struct {
	Grounding string          `json:"grounding"`
	Claims    []decisionClaim `json:"claims"`
}

// New constructs an evaluator that uses a decider to judge claims.
// The configured LLM judge still segments final answers and must use one sample.
// An invocation with refused or unavailable judgments fails if its maximum
// possible score is below the threshold. Otherwise its status is not evaluated.
// Known truncation or unsupported content parts also leave it not evaluated.
// Results include the label and claim text but do not contain model-generated
// explanations. If any invocation is incomplete, the overall score is zero.
// The overall status is failed if any invocation failed and not evaluated otherwise.
// New returns an error when d is nil.
func New(d decision.Decider) (evaluator.Evaluator, error) {
	if d == nil {
		return nil, fmt.Errorf("decider is nil")
	}
	return &decisionEvaluator{decider: d}, nil
}

func (e *decisionEvaluator) Name() string { return "decision_hallucinations" }

func (e *decisionEvaluator) Description() string {
	return "Experimental decision-backed hallucination evaluator"
}

func (e *decisionEvaluator) Evaluate(ctx context.Context, actuals, expecteds []*evalset.Invocation,
	evalMetric *metric.EvalMetric) (*evaluator.EvaluateResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("context is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if evalMetric == nil || evalMetric.Criterion == nil || evalMetric.Criterion.LLMJudge == nil {
		return nil, fmt.Errorf("missing judge configuration for claim segmentation")
	}
	judge := evalMetric.Criterion.LLMJudge
	if judge.SampleParallelism < 0 {
		return nil, fmt.Errorf("sample parallelism must be non-negative")
	}
	var samples *int
	if judge.JudgeRunnerOptions != nil && judge.JudgeRunnerOptions.Runner != nil {
		samples = judge.JudgeRunnerOptions.NumSamples
	} else if judge.JudgeModel != nil {
		samples = judge.JudgeModel.NumSamples
	} else {
		return nil, fmt.Errorf("missing judge for claim segmentation")
	}
	if samples != nil && *samples != 1 {
		return nil, fmt.Errorf("decision evaluator requires exactly one sample")
	}
	if len(actuals) != len(expecteds) {
		return nil, fmt.Errorf("actual invocations (%d) and expected invocations (%d) count mismatch",
			len(actuals), len(expecteds))
	}
	results := make([]*evaluator.PerInvocationResult, 0, len(actuals))
	for i, actual := range actuals {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if actual == nil {
			return nil, fmt.Errorf("actual invocation %d is nil", i)
		}
		result, err := e.evaluateOne(ctx, actuals[:i+1], expecteds[i], evalMetric)
		if err != nil {
			return nil, fmt.Errorf("evaluate invocation %d: %w", i, err)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		results = append(results, result)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return aggregateDecisions(results, evalMetric.Threshold), nil
}

func (e *decisionEvaluator) evaluateOne(ctx context.Context, actuals []*evalset.Invocation,
	expected *evalset.Invocation, evalMetric *metric.EvalMetric) (*evaluator.PerInvocationResult, error) {
	actual := actuals[len(actuals)-1]
	result := &evaluator.PerInvocationResult{ActualInvocation: actual, ExpectedInvocation: expected,
		Status: status.EvalStatusNotEvaluated, Details: &evaluator.PerInvocationDetails{}}
	// The existing preparation reads Message.Content only. Avoid silently
	// evaluating incomplete multimodal evidence or output in this experiment.
	if containsContentParts(actuals) {
		result.Details.Reason = "content parts are not supported by the experimental evaluator"
		return result, nil
	}
	if actual.FinalResponse == nil || strings.TrimSpace(actual.FinalResponse.Content) == "" {
		setComplete(result, []*evalresult.RubricScore{{ID: "1", Score: 0,
			Reason: "[unsupported] No final answer was produced."}}, evalMetric.Threshold)
		return result, nil
	}
	prepared, err := preparation.Prepare(ctx, actuals, evalMetric)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		return nil, fmt.Errorf("prepare evidence and claims: %w", err)
	}
	if !claimsCoverResponse(actual.FinalResponse.Content, prepared.Claims) {
		result.Details.Reason = "segmented claims do not preserve the complete final response"
		return result, nil
	}
	payload := decisionEvidence{Grounding: prepared.Grounding, Claims: make([]decisionClaim, len(prepared.Claims))}
	for i, claim := range prepared.Claims {
		payload.Claims[i] = decisionClaim{ID: claim.ID, Text: claim.Text}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal evidence and claims: %w", err)
	}
	questions := make([]decision.Question, 0, len(prepared.Claims))
	for _, claim := range prepared.Claims {
		questions = append(questions, decision.Question{
			ID: claim.ID, Kind: decision.Choice,
			Instructions: fmt.Sprintf("Evaluate claim %s in the input's claims against grounding only. "+
				"Do not use the claim itself, external knowledge, or guesses as evidence. "+
				"Choose not_applicable if no factual grounding is needed; otherwise choose disputed if "+
				"there is supporting and contradicting evidence, contradictory if directly contradicted, "+
				"supported if fully supported, or unsupported for the remaining cases.", claim.ID),
			Options: []decision.Option{
				{ID: "supported", Description: "The claim is fully supported by the grounding."},
				{ID: "unsupported", Description: "The grounding does not fully support the claim."},
				{ID: "contradictory", Description: "The grounding directly contradicts the claim."},
				{ID: "disputed", Description: "The grounding contains both supporting and contradicting evidence."},
				{ID: "not_applicable", Description: "The claim does not need factual grounding, such as a greeting."},
			},
		})
	}
	req := decision.Request{Input: decision.Input{JSON: raw}, Questions: questions}
	if err := req.Validate(); err != nil {
		return nil, fmt.Errorf("invalid decision request: %w", err)
	}
	response, err := e.decider.Decide(ctx, req)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil {
		return nil, fmt.Errorf("decide claims: %w", err)
	}
	if response == nil {
		return nil, fmt.Errorf("decider returned a nil response")
	}
	if response.Usage.Truncated != nil && *response.Usage.Truncated {
		result.Details.Reason = "decision input was truncated"
		return result, nil
	}
	for id := range response.Answers {
		found := false
		for _, claim := range prepared.Claims {
			if claim.ID == id {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("unexpected answer for claim %q", id)
		}
	}
	var incomplete []string
	rubrics := make([]*evalresult.RubricScore, 0, len(prepared.Claims))
	for _, claim := range prepared.Claims {
		answer, ok := response.Answers[claim.ID]
		if !ok {
			return nil, fmt.Errorf("missing answer for claim %q", claim.ID)
		}
		switch answer.Status {
		case decision.Refused, decision.Unavailable:
			incomplete = append(incomplete, fmt.Sprintf("%s: %s", claim.ID, answer.Status))
			continue
		case decision.Answered:
		default:
			return nil, fmt.Errorf("claim %q has unexpected status %q", claim.ID, answer.Status)
		}
		var value float64
		switch answer.Choice {
		case "supported", "not_applicable":
			value = 1
		case "unsupported", "contradictory", "disputed":
		default:
			return nil, fmt.Errorf("claim %q has unexpected choice %q", claim.ID, answer.Choice)
		}
		rubrics = append(rubrics, &evalresult.RubricScore{ID: claim.ID, Score: value,
			Reason: fmt.Sprintf("[%s] claim=%q", answer.Choice, claim.Text)})
	}
	if len(incomplete) != 0 {
		result.Details.RubricScores = rubrics
		result.Details.Reason = "claims not evaluated: " + strings.Join(incomplete, ", ")
		maxPoints := float64(len(incomplete))
		for _, rubric := range rubrics {
			maxPoints += rubric.Score
		}
		maxScore := maxPoints / float64(len(prepared.Claims))
		if maxScore < evalMetric.Threshold {
			result.Status = status.EvalStatusFailed
			result.Details.Reason += fmt.Sprintf("\nmaximum possible score %g is below threshold %g", maxScore, evalMetric.Threshold)
		}
		return result, nil
	}
	setComplete(result, rubrics, evalMetric.Threshold)
	return result, nil
}

func claimsCoverResponse(response string, claims []preparation.Claim) bool {
	remaining := response
	for _, claim := range claims {
		remaining = strings.TrimLeftFunc(remaining, unicode.IsSpace)
		if claim.Text == "" || !strings.HasPrefix(remaining, claim.Text) {
			return false
		}
		remaining = remaining[len(claim.Text):]
	}
	return strings.TrimSpace(remaining) == ""
}

func setComplete(result *evaluator.PerInvocationResult, rubrics []*evalresult.RubricScore, threshold float64) {
	var total float64
	reasons := make([]string, 0, len(rubrics))
	for _, rubric := range rubrics {
		total += rubric.Score
		reasons = append(reasons, rubric.Reason)
	}
	result.Score = total / float64(len(rubrics))
	result.Status = status.EvalStatusPassed
	if result.Score < threshold {
		result.Status = status.EvalStatusFailed
	}
	result.Details = &evaluator.PerInvocationDetails{Reason: strings.Join(reasons, "\n"),
		Score: result.Score, Value: &score.Value{Kind: score.KindNumeric, Numeric: &result.Score},
		RubricScores: rubrics}
}

func aggregateDecisions(results []*evaluator.PerInvocationResult, threshold float64) *evaluator.EvaluateResult {
	overall := &evaluator.EvaluateResult{OverallStatus: status.EvalStatusNotEvaluated, PerInvocationResults: results}
	if len(results) == 0 {
		return overall
	}
	var total float64
	var incomplete, failed bool
	for _, result := range results {
		// Only a fully scored invocation has a numeric value. An invocation can
		// fail based on its score bound while some claims remain unanswered.
		incomplete = incomplete || result.Details.Value == nil
		failed = failed || result.Status == status.EvalStatusFailed
		total += result.Score
	}
	if incomplete {
		if failed {
			overall.OverallStatus = status.EvalStatusFailed
		}
		return overall
	}
	overall.OverallScore = total / float64(len(results))
	overall.OverallStatus = status.EvalStatusPassed
	if overall.OverallScore < threshold {
		overall.OverallStatus = status.EvalStatusFailed
	}
	return overall
}

func containsContentParts(actuals []*evalset.Invocation) bool {
	for i, actual := range actuals {
		if actual == nil {
			continue
		}
		messages := append([]*model.Message{actual.UserContent}, actual.ContextMessages...)
		if i == len(actuals)-1 {
			messages = append(messages, actual.FinalResponse)
		}
		for _, message := range messages {
			if message != nil && len(message.ContentParts) > 0 {
				return true
			}
		}
	}
	return false
}
