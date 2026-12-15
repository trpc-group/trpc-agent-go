//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package summary

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/model"
	isummarycontext "trpc.group/trpc-go/trpc-agent-go/session/internal/summarycontext"
)

func TestSummaryJobModelBudgetCountsOverflowAndNotLocalProjection(t *testing.T) {
	for _, tc := range []struct {
		name             string
		limit, wantCalls int
	}{
		{name: "zero calls", limit: 0, wantCalls: 0},
		{name: "overflow with no retry budget", limit: 1, wantCalls: 1},
		{name: "exactly enough for retry", limit: 2, wantCalls: 2},
		{name: "retry leaves one for next batch", limit: 3, wantCalls: 2},
		{name: "no budget attached keeps default retry", limit: -1, wantCalls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, ctx := scopedToolProjectionFixture(t, strings.Repeat("large result ", 6000))
			var budget *isummarycontext.ModelCallBudget
			if tc.limit >= 0 {
				ctx, budget = isummarycontext.WithModelCallBudget(ctx, tc.limit)
			}
			overflow := &model.Response{Done: true, Error: &model.ResponseError{
				Type: "context_length_exceeded", Message: "this gateway reports model context length exceeded",
			}}
			capture := &retrySummaryModel{contextWindow: 100_000, responses: []*model.Response{
				overflow, {Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("compacted")}}},
			}}
			s := NewSummarizer(capture, WithRequestInputTokenBudget(2000))
			got, err := s.Summarize(ctx, sess)
			require.Len(t, capture.requests, tc.wantCalls)
			if budget != nil {
				require.Equal(t, tc.limit-tc.wantCalls, budget.Remaining())
			}
			if tc.limit == 0 || tc.limit == 1 {
				require.ErrorIs(t, err, isummarycontext.ErrModelCallBudgetExhausted)
				require.Empty(t, sess.State[lastIncludedEventIDKey])
				return
			}
			require.NoError(t, err)
			require.Equal(t, "compacted", got)
			require.Equal(t, "final", string(sess.State[lastIncludedEventIDKey]))
			if tc.limit == 3 {
				// A continuation uses the same context instead of receiving a
				// fresh allowance, even after the previous batch returned.
				capture.responses = []*model.Response{{Done: true, Choices: []model.Choice{{
					Message: model.NewAssistantMessage("last batch"),
				}}}}
				_, err = s.Summarize(ctx, sess)
				require.NoError(t, err)
				require.Len(t, capture.requests, 3)
				require.Zero(t, budget.Remaining())
				_, err = s.Summarize(ctx, sess)
				require.ErrorIs(t, err, isummarycontext.ErrModelCallBudgetExhausted)
				require.Len(t, capture.requests, 3)
			}
		})
	}
}

func TestSummaryJobModelBudgetSurvivesCallbackContext(t *testing.T) {
	sess, _ := scopedToolProjectionFixture(t, "short result")
	ctx, budget := isummarycontext.WithModelCallBudget(context.Background(), 1)
	foreignCtx, foreign := isummarycontext.WithModelCallBudget(context.Background(), 3)
	overflow := &model.Response{Done: true, Error: &model.ResponseError{Type: "context_length_exceeded"}}
	capture := &retrySummaryModel{contextWindow: 100_000, responses: []*model.Response{overflow}}
	s := NewSummarizer(capture, WithModelCallbacks(&model.Callbacks{BeforeModel: []model.BeforeModelCallbackStructured{
		func(context.Context, *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
			return &model.BeforeModelResult{Context: foreignCtx}, nil
		},
	}}))
	_, err := s.Summarize(ctx, sess)
	require.ErrorIs(t, err, isummarycontext.ErrModelCallBudgetExhausted)
	require.Len(t, capture.requests, 1)
	require.Zero(t, budget.Remaining())
	require.Equal(t, 3, foreign.Remaining())
}
