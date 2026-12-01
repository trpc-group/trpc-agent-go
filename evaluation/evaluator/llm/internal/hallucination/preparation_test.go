//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package hallucination

import (
	"context"
	"testing"
	"text/template"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/evalset"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric/criterion"
	criterionllm "trpc.group/trpc-go/trpc-agent-go/evaluation/metric/criterion/llm"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

type preparationRunner struct {
	output  string
	calls   int
	message model.Message
}

func (r *preparationRunner) Run(_ context.Context, _, _ string, message model.Message,
	_ ...agent.RunOption) (<-chan *event.Event, error) {
	r.calls++
	r.message = message
	ch := make(chan *event.Event, 1)
	ch <- event.NewResponseEvent("segment", "judge", &model.Response{
		Choices: []model.Choice{{Message: model.Message{Content: r.output}}}, Done: true,
	})
	close(ch)
	return ch, nil
}

func (r *preparationRunner) Close() error { return nil }

func preparationMetric(judge *preparationRunner) *metric.EvalMetric {
	return &metric.EvalMetric{Criterion: &criterion.Criterion{LLMJudge: &criterionllm.LLMCriterion{
		JudgeRunnerOptions: &criterionllm.JudgeRunnerOptions{Runner: judge},
	}}}
}

func TestPrepareCollectsEvidenceAndSegmentsFinalAnswer(t *testing.T) {
	judge := &preparationRunner{output: "<sentence>First.</sentence><sentence>Second.</sentence>"}
	actuals := []*evalset.Invocation{
		{UserContent: &model.Message{Content: "Find the order."}, Tools: []*evalset.Tool{{
			Name: "lookup", Result: map[string]any{"arrival": "Friday"},
		}}},
		{UserContent: &model.Message{Content: "Summarize it."}, FinalResponse: &model.Message{Content: "First. Second."}},
	}
	prepared, err := Prepare(context.Background(), actuals, preparationMetric(judge))
	require.NoError(t, err)
	require.Equal(t, 1, judge.calls)
	require.Contains(t, judge.message.Content, "First. Second.")
	require.Contains(t, prepared.Grounding, "Find the order.")
	require.Contains(t, prepared.Grounding, `"arrival": "Friday"`)
	require.Contains(t, prepared.Grounding, "Summarize it.")
	require.Equal(t, []Claim{{ID: "1", Text: "First."}, {ID: "2", Text: "Second."}}, prepared.Claims)
}

func TestPrepareRejectsMissingActuals(t *testing.T) {
	judge := &preparationRunner{}
	_, err := Prepare(context.Background(), nil, preparationMetric(judge))
	require.ErrorContains(t, err, "actuals is empty")
	_, err = Prepare(context.Background(), []*evalset.Invocation{nil}, preparationMetric(judge))
	require.ErrorContains(t, err, "last actual is nil")
	require.Zero(t, judge.calls)
}

func TestPrepareWithoutEvidenceUsesEmptyGrounding(t *testing.T) {
	judge := &preparationRunner{output: "<sentence>Hi.</sentence>"}
	actual := &evalset.Invocation{FinalResponse: &model.Message{Content: "Hi."}}
	prepared, err := Prepare(context.Background(), []*evalset.Invocation{actual}, preparationMetric(judge))
	require.NoError(t, err)
	require.Equal(t, "No validation context was captured.", prepared.Grounding)
	require.Equal(t, []Claim{{ID: "1", Text: "Hi."}}, prepared.Claims)
}

func TestPrepareRejectsUnusableInput(t *testing.T) {
	t.Run("invalid tool output", func(t *testing.T) {
		judge := &preparationRunner{output: "<sentence>Hi.</sentence>"}
		actual := &evalset.Invocation{FinalResponse: &model.Message{Content: "Hi."},
			Tools: []*evalset.Tool{{Name: "lookup", Result: make(chan int)}}}
		_, err := Prepare(context.Background(), []*evalset.Invocation{actual}, preparationMetric(judge))
		require.ErrorContains(t, err, "marshal tool lookup result")
		require.Zero(t, judge.calls)
	})
	for _, tc := range []struct {
		name, response, expectedError string
	}{
		{name: "missing tags", response: "Hi.", expectedError: "no segmented sentences"},
		{name: "empty claims", response: "<sentence> </sentence>", expectedError: "no non-empty segmented sentences"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			judge := &preparationRunner{output: tc.response}
			actual := &evalset.Invocation{FinalResponse: &model.Message{Content: "Hi."}}
			_, err := Prepare(context.Background(), []*evalset.Invocation{actual}, preparationMetric(judge))
			require.ErrorContains(t, err, tc.expectedError)
			require.Equal(t, 1, judge.calls)
		})
	}
}

func TestSegmentClaimsTemplateError(t *testing.T) {
	original := segmentationPromptTemplate
	segmentationPromptTemplate = template.Must(template.New("segmentationPrompt").Funcs(template.FuncMap{
		"boom": func() (string, error) {
			return "", assert.AnError
		},
	}).Parse(`{{boom}}`))
	t.Cleanup(func() {
		segmentationPromptTemplate = original
	})
	_, err := segmentClaims(context.Background(), "hello", &metric.EvalMetric{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "execute segmentation prompt template")
}
