//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package local

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/decision"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/evalset"
	evalsetinmemory "trpc.group/trpc-go/trpc-agent-go/evaluation/evalset/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/evaluator/llm/hallucination"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/evaluator/registry"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric/criterion"
	criterionllm "trpc.group/trpc-go/trpc-agent-go/evaluation/metric/criterion/llm"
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
	allRefused bool
	complete   bool
}

func (d decisionServiceDecider) Decide(_ context.Context, _ decision.Request) (*decision.Response, error) {
	first := decision.Answer{Status: decision.Answered, Choice: "supported"}
	if d.allRefused {
		first = decision.Answer{Status: decision.Refused}
	}
	second := decision.Answer{Status: decision.Unavailable}
	if d.complete {
		second = decision.Answer{Status: decision.Answered, Choice: "contradictory"}
	}
	return &decision.Response{Answers: map[string]decision.Answer{"1": first, "2": second}}, nil
}

func TestDecisionHallucinationScoresReachLocalService(t *testing.T) {
	ctx := context.Background()
	mgr := evalsetinmemory.New()
	_, err := mgr.Create(ctx, "app", "set")
	require.NoError(t, err)
	require.NoError(t, mgr.AddCase(ctx, "app", "set", makeEvalCase("app", "case", "prompt")))
	ev, err := hallucination.NewDecision(decisionServiceDecider{complete: true})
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
			ev, err := hallucination.NewDecision(decisionServiceDecider{allRefused: allRefused})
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
