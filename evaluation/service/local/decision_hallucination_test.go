//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package local

import (
	"bytes"
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/decision"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/evalset"
	evalsetinmemory "trpc.group/trpc-go/trpc-agent-go/evaluation/evalset/inmemory"
	decisionhallucination "trpc.group/trpc-go/trpc-agent-go/evaluation/evaluator/llm/hallucination/decision"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/evaluator/registry"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric/criterion"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric/criterion/finalresponse"
	criterionllm "trpc.group/trpc-go/trpc-agent-go/evaluation/metric/criterion/llm"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric/criterion/text"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/service"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/status"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

type decisionServiceRunner struct{}

func (decisionServiceRunner) Run(_ context.Context, _, _ string, _ model.Message,
	_ ...agent.RunOption) (<-chan *event.Event, error) {
	ch := make(chan *event.Event, 1)
	ch <- event.NewResponseEvent("segment", "judge", &model.Response{
		Choices: []model.Choice{{Message: model.Message{Content: "<sentence>First.</sentence><sentence>Second.</sentence>"}}},
		Done:    true,
	})
	close(ch)
	return ch, nil
}

func (decisionServiceRunner) Close() error { return nil }

type decisionServiceDecider struct {
	allRefused      bool
	contradictFirst bool
	complete        bool
	refuseForPrompt string
}

func (d decisionServiceDecider) Decide(_ context.Context, req decision.Request) (*decision.Response, error) {
	first := decision.Answer{Status: decision.Answered, Choice: "supported"}
	if d.contradictFirst {
		first.Choice = "contradictory"
	}
	if d.allRefused {
		first = decision.Answer{Status: decision.Refused}
	}
	second := decision.Answer{Status: decision.Unavailable}
	if d.complete {
		second = decision.Answer{Status: decision.Answered, Choice: "contradictory"}
	}
	if d.refuseForPrompt != "" && bytes.Contains(req.Input.JSON, []byte(d.refuseForPrompt)) {
		second = decision.Answer{Status: decision.Refused}
	}
	return &decision.Response{Answers: map[string]decision.Answer{"1": first, "2": second}}, nil
}

func TestDecisionHallucinationFailureSurvivesIncompleteEvaluation(t *testing.T) {
	const answer = "First. Second."
	const firstPrompt = "Ask about the first item."
	const secondPrompt = "Ask about the second item."
	for _, tc := range []struct {
		name     string
		prompts  []string
		decider  decisionServiceDecider
		statuses []status.EvalStatus
	}{
		{
			name:     "across turns",
			prompts:  []string{firstPrompt, secondPrompt},
			decider:  decisionServiceDecider{complete: true, refuseForPrompt: secondPrompt},
			statuses: []status.EvalStatus{status.EvalStatusFailed, status.EvalStatusNotEvaluated},
		},
		{
			name:     "within one turn",
			prompts:  []string{firstPrompt},
			decider:  decisionServiceDecider{contradictFirst: true, refuseForPrompt: firstPrompt},
			statuses: []status.EvalStatus{status.EvalStatusFailed},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			mgr := evalsetinmemory.New()
			_, err := mgr.Create(ctx, "app", "set")
			require.NoError(t, err)
			evalCase := makeEvalCase("app", "case", firstPrompt)
			evalCase.Conversation = make([]*evalset.Invocation, 0, len(tc.prompts))
			actuals := make([]*evalset.Invocation, 0, len(tc.prompts))
			for i, prompt := range tc.prompts {
				turnID := strconv.Itoa(i + 1)
				evalCase.Conversation = append(evalCase.Conversation, makeActualInvocation("case-"+turnID, prompt, answer))
				actuals = append(actuals, makeActualInvocation("actual-"+turnID, prompt, answer))
			}
			require.NoError(t, mgr.AddCase(ctx, "app", "set", evalCase))
			ev, err := decisionhallucination.New(tc.decider)
			require.NoError(t, err)
			reg := registry.New()
			require.NoError(t, reg.Register(ev.Name(), ev))
			svc := newLocalService(t, &fakeRunner{}, mgr, reg, "session")
			inference := makeInferenceResult("app", "set", "case", "session", actuals)
			result, err := svc.Evaluate(ctx, &service.EvaluateRequest{
				AppName: "app", EvalSetID: "set", InferenceResults: []*service.InferenceResult{inference},
				EvaluateConfig: &service.EvaluateConfig{EvalMetrics: []*metric.EvalMetric{
					{
						MetricName: "semantic-check", EvaluatorName: ev.Name(), Threshold: 0.8,
						Criterion: &criterion.Criterion{LLMJudge: &criterionllm.LLMCriterion{
							JudgeRunnerOptions: &criterionllm.JudgeRunnerOptions{Runner: decisionServiceRunner{}},
						}},
					},
					{
						MetricName: "final_response_avg_score", Threshold: 1,
						Criterion: &criterion.Criterion{FinalResponse: &finalresponse.FinalResponseCriterion{
							Text: &text.TextCriterion{},
						}},
					},
				}},
			})
			require.NoError(t, err)
			require.Len(t, result.EvalCaseResults, 1)
			caseResult := result.EvalCaseResults[0]
			require.Empty(t, caseResult.ErrorMessage)
			require.Len(t, caseResult.OverallEvalMetricResults, 2)
			require.Equal(t, status.EvalStatusPassed, caseResult.OverallEvalMetricResults[1].EvalStatus)
			require.Equal(t, status.EvalStatusFailed, caseResult.FinalEvalStatus)
			require.Equal(t, status.EvalStatusFailed, caseResult.OverallEvalMetricResults[0].EvalStatus)
			require.Zero(t, caseResult.Score)
			require.Len(t, caseResult.EvalMetricResultPerInvocation, len(tc.statuses))
			for i, want := range tc.statuses {
				perMetric := caseResult.EvalMetricResultPerInvocation[i].EvalMetricResults
				require.Len(t, perMetric, 2)
				require.Equal(t, "semantic-check", perMetric[0].MetricName)
				require.Equal(t, want, perMetric[0].EvalStatus)
			}
			last := caseResult.EvalMetricResultPerInvocation[len(tc.statuses)-1].EvalMetricResults[0]
			require.Contains(t, last.Details.Reason, "2: refused")
		})
	}
}

func TestDecisionHallucinationScoresReachLocalService(t *testing.T) {
	ctx := context.Background()
	mgr := evalsetinmemory.New()
	_, err := mgr.Create(ctx, "app", "set")
	require.NoError(t, err)
	require.NoError(t, mgr.AddCase(ctx, "app", "set", makeEvalCase("app", "case", "prompt")))
	ev, err := decisionhallucination.New(decisionServiceDecider{complete: true})
	require.NoError(t, err)
	reg := registry.New()
	require.NoError(t, reg.Register(ev.Name(), ev))
	svc := newLocalService(t, &fakeRunner{}, mgr, reg, "session")
	actual := makeActualInvocation("actual", "prompt", "First. Second.")
	inference := makeInferenceResult("app", "set", "case", "session", []*evalset.Invocation{actual})
	result, err := svc.Evaluate(ctx, &service.EvaluateRequest{
		AppName: "app", EvalSetID: "set", InferenceResults: []*service.InferenceResult{inference},
		EvaluateConfig: &service.EvaluateConfig{EvalMetrics: []*metric.EvalMetric{{
			MetricName: "semantic-check", EvaluatorName: ev.Name(), Threshold: 0.8,
			Criterion: &criterion.Criterion{LLMJudge: &criterionllm.LLMCriterion{
				JudgeRunnerOptions: &criterionllm.JudgeRunnerOptions{Runner: decisionServiceRunner{}},
			}},
		}}},
	})
	require.NoError(t, err)
	require.Len(t, result.EvalCaseResults, 1)
	caseResult := result.EvalCaseResults[0]
	require.Empty(t, caseResult.ErrorMessage)
	require.Len(t, caseResult.OverallEvalMetricResults, 1)
	require.Equal(t, status.EvalStatusFailed, caseResult.OverallEvalMetricResults[0].EvalStatus)
	require.InDelta(t, 0.5, caseResult.OverallEvalMetricResults[0].Score, 1e-9)
	require.Len(t, caseResult.EvalMetricResultPerInvocation, 1)
	perMetric := caseResult.EvalMetricResultPerInvocation[0].EvalMetricResults
	require.Len(t, perMetric, 1)
	require.Equal(t, status.EvalStatusFailed, perMetric[0].EvalStatus)
	require.Len(t, perMetric[0].Details.RubricScores, 2)
	require.Contains(t, perMetric[0].Details.RubricScores[1].Reason, "[contradictory]")
}

func TestDecisionHallucinationUnansweredResultsReachLocalService(t *testing.T) {
	for _, allRefused := range []bool{false, true} {
		t.Run(map[bool]string{false: "partial", true: "all_unanswered"}[allRefused], func(t *testing.T) {
			ctx := context.Background()
			mgr := evalsetinmemory.New()
			_, err := mgr.Create(ctx, "app", "set")
			require.NoError(t, err)
			require.NoError(t, mgr.AddCase(ctx, "app", "set", makeEvalCase("app", "case", "prompt")))
			ev, err := decisionhallucination.New(decisionServiceDecider{allRefused: allRefused})
			require.NoError(t, err)
			reg := registry.New()
			require.NoError(t, reg.Register(ev.Name(), ev))
			svc := newLocalService(t, &fakeRunner{}, mgr, reg, "session")
			actual := makeActualInvocation("actual", "prompt", "First. Second.")
			inference := makeInferenceResult("app", "set", "case", "session", []*evalset.Invocation{actual})
			result, err := svc.Evaluate(ctx, &service.EvaluateRequest{
				AppName: "app", EvalSetID: "set", InferenceResults: []*service.InferenceResult{inference},
				EvaluateConfig: &service.EvaluateConfig{EvalMetrics: []*metric.EvalMetric{{
					MetricName: "semantic-check", EvaluatorName: ev.Name(), Threshold: 0.8,
					Criterion: &criterion.Criterion{LLMJudge: &criterionllm.LLMCriterion{
						JudgeRunnerOptions: &criterionllm.JudgeRunnerOptions{Runner: decisionServiceRunner{}},
					}},
				}}},
			})
			require.NoError(t, err)
			require.Len(t, result.EvalCaseResults, 1)
			caseResult := result.EvalCaseResults[0]
			require.Empty(t, caseResult.ErrorMessage)
			require.Len(t, caseResult.OverallEvalMetricResults, 1)
			require.Equal(t, status.EvalStatusNotEvaluated, caseResult.OverallEvalMetricResults[0].EvalStatus)
			require.Len(t, caseResult.EvalMetricResultPerInvocation, 1)
			perMetric := caseResult.EvalMetricResultPerInvocation[0].EvalMetricResults
			require.Len(t, perMetric, 1)
			require.Equal(t, status.EvalStatusNotEvaluated, perMetric[0].EvalStatus)
			require.Contains(t, perMetric[0].Details.Reason, "2: unavailable")
			if allRefused {
				require.Empty(t, perMetric[0].Details.RubricScores)
			} else {
				require.Len(t, perMetric[0].Details.RubricScores, 1)
			}
		})
	}
}
