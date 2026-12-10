// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.

package summary

import (
	"context"
	"slices"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/internal/summarycontext"
)

const (
	// DefaultPreTailoringSummaryMaxCalls bounds usual jobs to one pass plus a continuation.
	DefaultPreTailoringSummaryMaxCalls = 2
	maxPreTailoringSummaryCalls        = 4
)

type preTailoringAttemptKey struct{}

type preTailoringAttempt struct {
	expected *session.Summary
	result   PersistResult
}

func preTailoringAttemptFromContext(ctx context.Context) *preTailoringAttempt {
	if ctx == nil {
		return nil
	}
	a, _ := ctx.Value(preTailoringAttemptKey{}).(*preTailoringAttempt)
	return a
}

// PreTailoringExpectedSummary returns the exact previous checkpoint against
// which this worker attempt must commit. A nil checkpoint with ok=true
// requires the branch summary to still be absent.
func PreTailoringExpectedSummary(ctx context.Context) (*session.Summary, bool) {
	if a := preTailoringAttemptFromContext(ctx); a != nil {
		return a.expected.Clone(), true
	}
	return nil, false
}

func preTailoringMaxCalls(n int) int {
	if n <= 0 {
		return DefaultPreTailoringSummaryMaxCalls
	}
	return min(n, maxPreTailoringSummaryCalls)
}

func (w *AsyncSummaryWorker) runPreTailoringJob(ctx context.Context, job *summaryJob) error {
	if !w.config.PreTailoringWrites || !w.config.SummaryDispatchPolicy.AllowsFilterKey(job.filterKey) {
		return nil
	}
	view, ok := summaryview.FromContext(ctx)
	if !ok || !view.Bound || len(view.Items) == 0 {
		return nil
	}
	// Work against a private write object. Failed or unconfirmed backend writes
	// cannot publish through the live primary invocation. The source remains
	// the frozen approved view, never this session object's raw events.
	writeSession := job.session.Clone()
	writeSession.Events = nil
	ctx = contextWithAsyncSummaryDispatch(agent.NewInvocationContext(ctx, agent.NewInvocation()))
	limit := preTailoringMaxCalls(w.config.PreTailoringMaxCalls)
	ctx, budget := summarycontext.WithModelCallBudget(ctx, limit)
	for batch := 0; batch < limit && budget.Remaining() > 0; batch++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		attempt := &preTailoringAttempt{expected: writeSession.Summaries[job.filterKey].Clone(), result: PersistNotAttempted}
		attemptCtx := context.WithValue(summaryview.ContextWithView(ctx, view), preTailoringAttemptKey{}, attempt)
		if err := w.config.CreateSummaryFunc(attemptCtx, writeSession, job.filterKey, true); err != nil {
			return err
		}
		if attempt.result != PersistStored {
			return nil
		}
		next := writeSession.Summaries[job.filterKey]
		if !advancePreTailoringView(view, next) {
			return nil
		}
	}
	return nil
}

// advancePreTailoringView never moves beyond the original authorized range,
// nor continues from an estimated cutoff or one absent from that range.
func advancePreTailoringView(view *summaryview.View, stored *session.Summary) bool {
	i := preTailoringBoundaryIndex(view, stored.CutoffBoundary())
	if i < 0 || i+1 >= len(view.Items) {
		return false
	}
	view.Items = view.Items[i+1:]
	view.PreviousSummary = stored.Summary
	return true
}

func preTailoringBoundaryIndex(view *summaryview.View, boundary *session.SummaryBoundary) int {
	if view == nil || boundary == nil || boundary.LastEventID == "" || boundary.FilterKey != view.FilterKey {
		return -1
	}
	return slices.IndexFunc(view.Items, func(x summaryview.Item) bool {
		return x.Boundary.EventID == boundary.LastEventID && x.Boundary.Timestamp.Equal(boundary.CutoffAt)
	})
}
