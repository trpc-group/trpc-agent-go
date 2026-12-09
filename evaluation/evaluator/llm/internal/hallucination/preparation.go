//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package hallucination prepares evidence and claims for hallucination evaluators.
package hallucination

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"strings"
	"text/template"

	"trpc.group/trpc-go/trpc-agent-go/evaluation/evalset"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/evaluator/llm/internal/judger"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const noValidationContext = "No validation context was captured."

const segmentationPrompt = `
# Mission

Segment the final answer into sentence-level or bullet-level claims.
You must preserve the original wording and punctuation exactly.

# Rules

1. Output one claim per line using the exact format <sentence>...</sentence>.
2. Cover the whole final answer in order.
3. Split bullet items and numbered items into separate claims when they carry separate meaning.
4. Keep short stylistic or process-only statements as their own claims if they appear in the final answer.
5. Do not add explanations, numbering, or any text outside <sentence> tags.
6. If the final answer is empty, output exactly:
<sentence>[EMPTY_RESPONSE]</sentence>

# Input

<final_answer>
{{.FinalResponse}}
</final_answer>
`

var (
	segmentationPromptTemplate = template.Must(template.New("segmentationPrompt").Parse(segmentationPrompt))
	sentenceRegex              = regexp.MustCompile(`(?s)<sentence>(.*?)</sentence>`)
)

// Claim is a numbered statement extracted from an agent's final answer.
type Claim struct {
	ID   string
	Text string
}

// Prepared contains the evidence and claims used for hallucination evaluation.
type Prepared struct {
	Grounding string
	Claims    []Claim
}

// Prepare extracts evidence and uses the configured judge to split the final
// response of the last actual invocation into claims.
func Prepare(ctx context.Context, actuals []*evalset.Invocation, evalMetric *metric.EvalMetric) (Prepared, error) {
	if len(actuals) == 0 {
		return Prepared{}, fmt.Errorf("actuals is empty")
	}
	actual := actuals[len(actuals)-1]
	if actual == nil {
		return Prepared{}, fmt.Errorf("last actual is nil")
	}
	groundingContext, err := buildValidationContext(actuals)
	if err != nil {
		return Prepared{}, fmt.Errorf("extract grounding context: %w", err)
	}
	claims, err := segmentClaims(ctx, messageText(actual.FinalResponse), evalMetric)
	if err != nil {
		return Prepared{}, fmt.Errorf("build segmented sentences: %w", err)
	}
	return Prepared{Grounding: groundingContext, Claims: claims}, nil
}

func messageText(message *model.Message) string {
	if message == nil {
		return ""
	}
	return message.Content
}

func buildValidationContext(actuals []*evalset.Invocation) (string, error) {
	contexts := make([]string, 0, len(actuals))
	for i, actual := range actuals {
		groundingContext, err := extractGroundingContext(actual)
		if err != nil {
			return "", fmt.Errorf("actual %d: %w", i, err)
		}
		if groundingContext == noValidationContext {
			continue
		}
		contexts = append(contexts, groundingContext)
	}
	if len(contexts) == 0 {
		return noValidationContext, nil
	}
	return strings.Join(contexts, "\n\n"), nil
}

func segmentClaims(ctx context.Context, finalResponse string, evalMetric *metric.EvalMetric) ([]Claim, error) {
	var buf bytes.Buffer
	data := struct{ FinalResponse string }{FinalResponse: finalResponse}
	if err := segmentationPromptTemplate.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("execute segmentation prompt template: %w", err)
	}
	response, err := judger.Judge(ctx, []model.Message{{
		Role:    model.RoleUser,
		Content: buf.String(),
	}}, evalMetric)
	if err != nil {
		return nil, fmt.Errorf("execute segmentation judge: %w", err)
	}
	if response == nil || len(response.Choices) == 0 {
		return nil, fmt.Errorf("segmentation response is empty")
	}
	matches := sentenceRegex.FindAllStringSubmatch(response.Choices[0].Message.Content, -1)
	if len(matches) == 0 {
		return nil, fmt.Errorf("no segmented sentences found in response")
	}
	claims := make([]Claim, 0, len(matches))
	for i, match := range matches {
		sentence := strings.TrimSpace(match[1])
		if sentence == "" {
			continue
		}
		claims = append(claims, Claim{ID: fmt.Sprintf("%d", i+1), Text: sentence})
	}
	if len(claims) == 0 {
		return nil, fmt.Errorf("no non-empty segmented sentences found in response")
	}
	return claims, nil
}
