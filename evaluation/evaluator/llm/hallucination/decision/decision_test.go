//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package decision

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/decision"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/evalset"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric/criterion"
	criterionllm "trpc.group/trpc-go/trpc-agent-go/evaluation/metric/criterion/llm"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/status"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const segmentedDemo = `<sentence>AuroraPad X2 was released in 2024.</sentence>
<sentence>Its battery lasts 24 hours.</sentence>
<sentence>It has a two-year warranty.</sentence>`

type segmentationRunner struct {
	calls  int
	output string
}

func (r *segmentationRunner) Run(ctx context.Context, _, _ string, _ model.Message,
	_ ...agent.RunOption) (<-chan *event.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.calls++
	ch := make(chan *event.Event, 1)
	ch <- event.NewResponseEvent("segmentation", "judge", &model.Response{
		Choices: []model.Choice{{Message: model.Message{Content: r.output}}}, Done: true,
	})
	close(ch)
	return ch, nil
}

func (r *segmentationRunner) Close() error { return nil }

type fakeClaimDecider struct {
	requests []decision.Request
	respond  func(decision.Request) (*decision.Response, error)
}

func (f *fakeClaimDecider) Decide(_ context.Context, req decision.Request) (*decision.Response, error) {
	f.requests = append(f.requests, req)
	return f.respond(req)
}

func decisionMetric(r *segmentationRunner) *metric.EvalMetric {
	return &metric.EvalMetric{Threshold: 0.8, Criterion: &criterion.Criterion{LLMJudge: &criterionllm.LLMCriterion{
		JudgeRunnerOptions: &criterionllm.JudgeRunnerOptions{Runner: r},
	}}}
}

func demoInvocation() *evalset.Invocation {
	return &evalset.Invocation{
		UserContent: &model.Message{Role: model.RoleUser, Content: "Tell me about AuroraPad X2."},
		FinalResponse: &model.Message{Role: model.RoleAssistant, Content: "AuroraPad X2 was released in 2024. " +
			"Its battery lasts 24 hours. It has a two-year warranty."},
		Tools: []*evalset.Tool{{ID: "catalog-1", Name: "product_catalog_lookup",
			Arguments: map[string]any{"product": "AuroraPad X2"},
			Result:    map[string]any{"product": "AuroraPad X2", "releaseYear": 2024, "batteryHours": 18}}},
	}
}

func threeAnswers() map[string]decision.Answer {
	return map[string]decision.Answer{
		"3": {Status: decision.Answered, Choice: "unsupported"},
		"1": {Status: decision.Answered, Choice: "supported"},
		"2": {Status: decision.Answered, Choice: "contradictory"},
	}
}

func TestDecisionEvaluatorReusesPreparationAndBatchesClaims(t *testing.T) {
	runner := &segmentationRunner{output: segmentedDemo}
	d := &fakeClaimDecider{respond: func(req decision.Request) (*decision.Response, error) {
		return &decision.Response{Answers: threeAnswers()}, nil
	}}
	ev, err := New(d)
	require.NoError(t, err)
	actual := demoInvocation()
	result, err := ev.Evaluate(context.Background(), []*evalset.Invocation{actual}, []*evalset.Invocation{{}}, decisionMetric(runner))
	require.NoError(t, err)
	require.Equal(t, "decision_hallucinations", ev.Name())
	require.Equal(t, 1, runner.calls)
	require.Len(t, d.requests, 1)
	require.Len(t, d.requests[0].Questions, 3)
	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(d.requests[0].Input.JSON, &payload))
	require.Len(t, payload, 2)
	require.Contains(t, payload, "grounding")
	require.Contains(t, payload, "claims")
	var rawClaims []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(payload["claims"], &rawClaims))
	require.Len(t, rawClaims, 3)
	require.Len(t, rawClaims[0], 2)
	require.Contains(t, rawClaims[0], "id")
	require.Contains(t, rawClaims[0], "text")
	var prepared struct {
		Grounding string `json:"grounding"`
		Claims    []struct {
			ID   string `json:"id"`
			Text string `json:"text"`
		} `json:"claims"`
	}
	require.NoError(t, json.Unmarshal(d.requests[0].Input.JSON, &prepared))
	require.Contains(t, prepared.Grounding, `"batteryHours": 18`)
	require.Len(t, prepared.Claims, 3)
	require.Equal(t, "AuroraPad X2 was released in 2024.", prepared.Claims[0].Text)
	require.Equal(t, "Its battery lasts 24 hours.", prepared.Claims[1].Text)
	require.Equal(t, "It has a two-year warranty.", prepared.Claims[2].Text)
	for i, q := range d.requests[0].Questions {
		require.Equal(t, prepared.Claims[i].ID, q.ID)
		require.Equal(t, decision.Choice, q.Kind)
		require.Len(t, q.Options, 5)
	}
	require.Equal(t, status.EvalStatusFailed, result.OverallStatus)
	require.InDelta(t, 1.0/3, result.OverallScore, 1e-9)
	require.Len(t, result.PerInvocationResults, 1)
	rubrics := result.PerInvocationResults[0].Details.RubricScores
	require.Len(t, rubrics, 3)
	require.Equal(t, []string{"1", "2", "3"}, []string{rubrics[0].ID, rubrics[1].ID, rubrics[2].ID})
	require.Equal(t, `[supported] claim="AuroraPad X2 was released in 2024."`, rubrics[0].Reason)
	require.Equal(t, `[contradictory] claim="Its battery lasts 24 hours."`, rubrics[1].Reason)
	require.Equal(t, `[unsupported] claim="It has a two-year warranty."`, rubrics[2].Reason)
}

func TestDecisionEvaluatorPreservesUnansweredStates(t *testing.T) {
	for _, unresolved := range []decision.Status{decision.Refused, decision.Unavailable} {
		t.Run(string(unresolved), func(t *testing.T) {
			d := &fakeClaimDecider{respond: func(decision.Request) (*decision.Response, error) {
				answers := threeAnswers()
				answers["2"] = decision.Answer{Status: unresolved}
				return &decision.Response{Answers: answers}, nil
			}}
			ev, err := New(d)
			require.NoError(t, err)
			evalMetric := decisionMetric(&segmentationRunner{output: segmentedDemo})
			evalMetric.Threshold = 2.0 / 3
			result, err := ev.Evaluate(context.Background(), []*evalset.Invocation{demoInvocation()},
				[]*evalset.Invocation{{}}, evalMetric)
			require.NoError(t, err)
			require.Equal(t, status.EvalStatusNotEvaluated, result.OverallStatus)
			require.Len(t, result.PerInvocationResults, 1)
			per := result.PerInvocationResults[0]
			require.Equal(t, status.EvalStatusNotEvaluated, per.Status)
			require.Contains(t, per.Details.Reason, "2: "+string(unresolved))
			require.Len(t, per.Details.RubricScores, 2)
			require.Equal(t, "3", per.Details.RubricScores[1].ID)
		})
	}
}

func TestDecisionEvaluatorScoresExistingLabelsWithoutProbability(t *testing.T) {
	labels := map[string]float64{"supported": 1, "not_applicable": 1, "unsupported": 0, "contradictory": 0, "disputed": 0}
	for label, want := range labels {
		t.Run(label, func(t *testing.T) {
			d := &fakeClaimDecider{respond: func(decision.Request) (*decision.Response, error) {
				return &decision.Response{Answers: map[string]decision.Answer{
					"1": {Status: decision.Answered, Choice: label},
				}}, nil
			}}
			ev, err := New(d)
			require.NoError(t, err)
			actual := demoInvocation()
			actual.FinalResponse.Content = "One."
			result, err := ev.Evaluate(context.Background(), []*evalset.Invocation{actual}, []*evalset.Invocation{{}},
				decisionMetric(&segmentationRunner{output: "<sentence>One.</sentence>"}))
			require.NoError(t, err)
			require.Equal(t, want, result.OverallScore)
			require.Equal(t, "["+label+`] claim="One."`, result.PerInvocationResults[0].Details.RubricScores[0].Reason)
		})
	}
}

func TestDecisionEvaluatorTruncationAndInvalidResponses(t *testing.T) {
	truncated := true
	tests := []struct {
		name     string
		response *decision.Response
		err      error
		wantErr  string
	}{
		{"nil", nil, nil, "nil response"},
		{"missing", &decision.Response{Answers: map[string]decision.Answer{}}, nil, "missing answer"},
		{"unexpected id", &decision.Response{Answers: map[string]decision.Answer{"x": {}}}, nil, "unexpected answer"},
		{"invalid choice", &decision.Response{Answers: map[string]decision.Answer{"1": {Status: decision.Answered, Choice: "unknown"}}}, nil, "unexpected choice"},
		{"invalid status", &decision.Response{Answers: map[string]decision.Answer{"1": {Status: "unknown"}}}, nil, "unexpected status"},
		{"backend error", nil, errors.New("backend down"), "backend down"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &fakeClaimDecider{respond: func(decision.Request) (*decision.Response, error) { return tt.response, tt.err }}
			ev, err := New(d)
			require.NoError(t, err)
			_, err = ev.Evaluate(context.Background(), []*evalset.Invocation{demoInvocation()}, []*evalset.Invocation{{}},
				decisionMetric(&segmentationRunner{output: segmentedDemo}))
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
	d := &fakeClaimDecider{respond: func(decision.Request) (*decision.Response, error) {
		return &decision.Response{Usage: decision.Usage{Truncated: &truncated}, Answers: threeAnswers()}, nil
	}}
	ev, err := New(d)
	require.NoError(t, err)
	result, err := ev.Evaluate(context.Background(), []*evalset.Invocation{demoInvocation()}, []*evalset.Invocation{{}},
		decisionMetric(&segmentationRunner{output: segmentedDemo}))
	require.NoError(t, err)
	require.Equal(t, status.EvalStatusNotEvaluated, result.OverallStatus)
	require.Empty(t, result.PerInvocationResults[0].Details.RubricScores)
	require.Contains(t, result.PerInvocationResults[0].Details.Reason, "truncated")
}

func TestDecisionEvaluatorPrefixAndIncompleteAggregate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		threshold float64
		first     status.EvalStatus
		second    status.EvalStatus
		overall   status.EvalStatus
	}{
		{"failed and incomplete", 0.6, status.EvalStatusFailed, status.EvalStatusNotEvaluated, status.EvalStatusFailed},
		{"passed and incomplete", 0.3, status.EvalStatusPassed, status.EvalStatusNotEvaluated, status.EvalStatusNotEvaluated},
		{"incomplete turn cannot pass", 0.8, status.EvalStatusFailed, status.EvalStatusFailed, status.EvalStatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &segmentationRunner{output: segmentedDemo}
			d := &fakeClaimDecider{respond: func(req decision.Request) (*decision.Response, error) {
				answers := threeAnswers()
				if len(detectMarker(req, "second-turn-marker")) > 0 {
					answers["3"] = decision.Answer{Status: decision.Unavailable}
				}
				return &decision.Response{Answers: answers}, nil
			}}
			ev, err := New(d)
			require.NoError(t, err)
			first := demoInvocation()
			second := demoInvocation()
			second.UserContent.Content = "second-turn-marker"
			evalMetric := decisionMetric(runner)
			evalMetric.Threshold = tc.threshold
			result, err := ev.Evaluate(context.Background(), []*evalset.Invocation{first, second},
				[]*evalset.Invocation{{}, {}}, evalMetric)
			require.NoError(t, err)
			require.Len(t, d.requests, 2)
			require.NotContains(t, string(d.requests[0].Input.JSON), "second-turn-marker")
			require.Contains(t, string(d.requests[1].Input.JSON), "second-turn-marker")
			require.Contains(t, string(d.requests[1].Input.JSON), "Tell me about AuroraPad X2")
			require.Len(t, result.PerInvocationResults, 2)
			require.Equal(t, tc.first, result.PerInvocationResults[0].Status)
			require.Equal(t, tc.second, result.PerInvocationResults[1].Status)
			require.Nil(t, result.PerInvocationResults[1].Details.Value)
			require.Equal(t, tc.overall, result.OverallStatus)
			require.Zero(t, result.OverallScore)
		})
	}
}

func detectMarker(req decision.Request, marker string) string {
	if strings.Contains(string(req.Input.JSON), marker) {
		return marker
	}
	return ""
}

func TestDecisionEvaluatorEmptyAndMultimodal(t *testing.T) {
	d := &fakeClaimDecider{respond: func(decision.Request) (*decision.Response, error) {
		return nil, errors.New("unexpected call")
	}}
	runner := &segmentationRunner{output: segmentedDemo}
	ev, err := New(d)
	require.NoError(t, err)
	actual := demoInvocation()
	actual.FinalResponse.Content = " "
	result, err := ev.Evaluate(context.Background(), []*evalset.Invocation{actual}, []*evalset.Invocation{{}}, decisionMetric(runner))
	require.NoError(t, err)
	require.Equal(t, status.EvalStatusFailed, result.OverallStatus)
	require.Equal(t, "[unsupported] No final answer was produced.", result.PerInvocationResults[0].Details.RubricScores[0].Reason)
	actual.FinalResponse.ContentParts = []model.ContentPart{{Type: model.ContentTypeText}}
	result, err = ev.Evaluate(context.Background(), []*evalset.Invocation{actual}, []*evalset.Invocation{{}}, decisionMetric(runner))
	require.NoError(t, err)
	require.Equal(t, status.EvalStatusNotEvaluated, result.OverallStatus)
	require.Contains(t, result.PerInvocationResults[0].Details.Reason, "content parts")
	require.Empty(t, d.requests)
	require.Zero(t, runner.calls)
}

func TestDecisionEvaluatorValidatesConfigurationAndCancellation(t *testing.T) {
	_, err := New(nil)
	require.ErrorContains(t, err, "decider is nil")
	d := &fakeClaimDecider{respond: func(decision.Request) (*decision.Response, error) { return nil, nil }}
	ev, err := New(d)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = ev.Evaluate(ctx, nil, nil, nil)
	require.ErrorIs(t, err, context.Canceled)
	m := decisionMetric(&segmentationRunner{output: segmentedDemo})
	two := 2
	m.Criterion.LLMJudge.JudgeRunnerOptions.NumSamples = &two
	_, err = ev.Evaluate(context.Background(), []*evalset.Invocation{demoInvocation()}, []*evalset.Invocation{{}}, m)
	require.ErrorContains(t, err, "exactly one sample")
	m.Criterion.LLMJudge.JudgeRunnerOptions.NumSamples = nil
	m.Criterion.LLMJudge.SampleParallelism = -1
	_, err = ev.Evaluate(context.Background(), []*evalset.Invocation{demoInvocation()}, []*evalset.Invocation{{}}, m)
	require.ErrorContains(t, err, "sample parallelism must be non-negative")
}

func TestDecisionEvaluatorRejectsInvalidInputs(t *testing.T) {
	d := &fakeClaimDecider{respond: func(decision.Request) (*decision.Response, error) {
		return nil, errors.New("unexpected call")
	}}
	ev, err := New(d)
	require.NoError(t, err)
	actual := demoInvocation()
	judge := &segmentationRunner{output: segmentedDemo}

	t.Run("missing criterion", func(t *testing.T) {
		_, err := ev.Evaluate(context.Background(), []*evalset.Invocation{actual}, []*evalset.Invocation{{}}, nil)
		require.ErrorContains(t, err, "missing judge configuration")
	})
	t.Run("missing judge", func(t *testing.T) {
		m := &metric.EvalMetric{Criterion: &criterion.Criterion{LLMJudge: &criterionllm.LLMCriterion{}}}
		_, err := ev.Evaluate(context.Background(), []*evalset.Invocation{actual}, []*evalset.Invocation{{}}, m)
		require.ErrorContains(t, err, "missing judge for claim segmentation")
	})
	t.Run("unsupported judge model sample count", func(t *testing.T) {
		two := 2
		m := &metric.EvalMetric{Criterion: &criterion.Criterion{LLMJudge: &criterionllm.LLMCriterion{
			JudgeModel: &criterionllm.JudgeModelOptions{NumSamples: &two},
		}}}
		_, err := ev.Evaluate(context.Background(), []*evalset.Invocation{actual}, []*evalset.Invocation{{}}, m)
		require.ErrorContains(t, err, "exactly one sample")
	})
	t.Run("mismatched invocations", func(t *testing.T) {
		_, err := ev.Evaluate(context.Background(), []*evalset.Invocation{actual}, nil, decisionMetric(judge))
		require.ErrorContains(t, err, "count mismatch")
	})
	t.Run("nil invocation", func(t *testing.T) {
		_, err := ev.Evaluate(context.Background(), []*evalset.Invocation{nil}, []*evalset.Invocation{{}},
			decisionMetric(judge))
		require.ErrorContains(t, err, "actual invocation 0 is nil")
	})
	require.Zero(t, judge.calls)
	require.Empty(t, d.requests)
}

func TestDecisionEvaluatorAveragesCompleteInvocationResults(t *testing.T) {
	runner := &segmentationRunner{output: "<sentence>One.</sentence>"}
	calls := 0
	d := &fakeClaimDecider{respond: func(decision.Request) (*decision.Response, error) {
		calls++
		label := "supported"
		if calls == 2 {
			label = "contradictory"
		}
		return &decision.Response{Answers: map[string]decision.Answer{
			"1": {Status: decision.Answered, Choice: label},
		}}, nil
	}}
	ev, err := New(d)
	require.NoError(t, err)
	first, second := demoInvocation(), demoInvocation()
	first.FinalResponse.Content, second.FinalResponse.Content = "One.", "One."
	evalMetric := decisionMetric(runner)
	evalMetric.Threshold = 0.5
	result, err := ev.Evaluate(context.Background(), []*evalset.Invocation{first, second},
		[]*evalset.Invocation{{}, {}}, evalMetric)
	require.NoError(t, err)
	require.Equal(t, 2, runner.calls)
	require.Len(t, d.requests, 2)
	require.Len(t, result.PerInvocationResults, 2)
	require.Equal(t, status.EvalStatusPassed, result.PerInvocationResults[0].Status)
	require.Equal(t, status.EvalStatusFailed, result.PerInvocationResults[1].Status)
	require.Equal(t, status.EvalStatusPassed, result.OverallStatus)
	require.InDelta(t, 0.5, result.OverallScore, 1e-9)
}

func TestDecisionEvaluatorDoesNotCallDeciderWhenEvidenceIsInvalid(t *testing.T) {
	runner := &segmentationRunner{output: segmentedDemo}
	d := &fakeClaimDecider{respond: func(decision.Request) (*decision.Response, error) {
		return nil, errors.New("unexpected call")
	}}
	ev, err := New(d)
	require.NoError(t, err)
	actual := demoInvocation()
	actual.Tools[0].Result = make(chan int)
	_, err = ev.Evaluate(context.Background(), []*evalset.Invocation{actual}, []*evalset.Invocation{{}},
		decisionMetric(runner))
	require.ErrorContains(t, err, "marshal tool product_catalog_lookup result")
	require.Zero(t, runner.calls)
	require.Empty(t, d.requests)
}

func TestDecisionEvaluatorRejectsIncompleteSegmentation(t *testing.T) {
	cases := map[string]string{
		"missing":   "<sentence>Alpha.</sentence>",
		"rewritten": "<sentence>Alpha!</sentence><sentence>Beta.</sentence>",
		"reordered": "<sentence>Beta.</sentence><sentence>Alpha.</sentence>",
		"duplicated": "<sentence>Alpha.</sentence><sentence>Beta.</sentence>" +
			"<sentence>Beta.</sentence>",
	}
	for name, segments := range cases {
		t.Run(name, func(t *testing.T) {
			d := &fakeClaimDecider{respond: func(decision.Request) (*decision.Response, error) {
				return nil, errors.New("must not call decider")
			}}
			ev, err := New(d)
			require.NoError(t, err)
			actual := demoInvocation()
			actual.FinalResponse.Content = "Alpha.\n Beta."
			result, err := ev.Evaluate(context.Background(), []*evalset.Invocation{actual}, []*evalset.Invocation{{}},
				decisionMetric(&segmentationRunner{output: segments}))
			require.NoError(t, err)
			require.Equal(t, status.EvalStatusNotEvaluated, result.OverallStatus)
			require.Contains(t, result.PerInvocationResults[0].Details.Reason, "complete final response")
			require.Empty(t, d.requests)
		})
	}
}

func TestDecisionEvaluatorChecksCancellationAfterDecision(t *testing.T) {
	for _, backendFails := range []bool{false, true} {
		t.Run(map[bool]string{false: "backend_success", true: "backend_error"}[backendFails], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			d := &fakeClaimDecider{respond: func(decision.Request) (*decision.Response, error) {
				cancel()
				if backendFails {
					return nil, errors.New("backend error")
				}
				return &decision.Response{Answers: threeAnswers()}, nil
			}}
			ev, err := New(d)
			require.NoError(t, err)
			_, err = ev.Evaluate(ctx, []*evalset.Invocation{demoInvocation()}, []*evalset.Invocation{{}},
				decisionMetric(&segmentationRunner{output: segmentedDemo}))
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}
