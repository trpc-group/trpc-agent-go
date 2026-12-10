// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.

package summary

import (
	"context"
	"errors"
	"slices"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/internal/summarydiag"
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

// ReportPreTailoringQueueUnavailable reports a skipped opt-in dispatch without
// treating it as a primary request error or logging unknown business context.
func ReportPreTailoringQueueUnavailable(ctx context.Context, reason string) {
	if !summaryview.IsPreTailoring(ctx) {
		return
	}
	summarydiag.PreTailoringResult{Stage: "dispatch", Outcome: "skipped", Reason: reason,
		RemainingEvents: summaryview.BindingFromContext(ctx).Items}.Report(ctx)
}

var errPreTailoringWorkerPanic = errors.New("pre-tailoring summary worker panic")

func (w *AsyncSummaryWorker) runPreTailoringJob(ctx context.Context, job *summaryJob) (err error) {
	if !w.config.PreTailoringWrites || !w.config.SummaryDispatchPolicy.AllowsFilterKey(job.filterKey) {
		ReportPreTailoringQueueUnavailable(ctx, "worker_unavailable")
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
	limit := preTailoringMaxCalls(view.PreTailoringSummaryMaxCalls())
	ctx, budget := summarycontext.WithModelCallBudget(ctx, limit)
	result := summarydiag.PreTailoringResult{Stage: "worker", ModelCallLimit: limit}
	defer func() {
		if recovered := recover(); recovered != nil {
			err = errPreTailoringWorkerPanic
			result.Reason = "worker_panic"
		}
		result.RemainingEvents = len(view.Items)
		result.ModelCalls = limit - budget.Remaining()
		result.Outcome = preTailoringOutcome(result.Reason, result.CommittedSegments)
		result.Report(ctx)
	}()
	for batch := 0; batch < limit && budget.Remaining() > 0; batch++ {
		if err := ctx.Err(); err != nil {
			result.Reason = "context_error"
			return err
		}
		attempt := &preTailoringAttempt{expected: writeSession.Summaries[job.filterKey].Clone(), result: PersistNotAttempted}
		attemptCtx := context.WithValue(summaryview.ContextWithView(ctx, view), preTailoringAttemptKey{}, attempt)
		availableBefore := budget.Remaining()
		if err := w.config.CreateSummaryFunc(attemptCtx, writeSession, job.filterKey, true); err != nil {
			result.Reason = preTailoringFailure(err, attempt.result, availableBefore-budget.Remaining())
			return err
		}
		if attempt.result != PersistStored {
			result.Reason = preTailoringWriteStop(attempt.result)
			return nil
		}
		result.CommittedSegments++
		next := writeSession.Summaries[job.filterKey]
		if !advancePreTailoringView(view, next) {
			result.Reason = "unmapped_boundary"
			return nil
		}
		if len(view.Items) == 0 {
			return nil
		}
	}
	result.Reason = "budget_exhausted"
	return nil
}

func preTailoringFailure(err error, persist PersistResult, calls int) string {
	switch {
	case errors.Is(err, summarycontext.ErrModelCallBudgetExhausted):
		return "budget_exhausted"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "context_error"
	case persist == PersistError:
		return "persistence_error"
	case calls == 0:
		return "summary_input_unavailable"
	default:
		return "summary_error"
	}
}

func preTailoringWriteStop(persist PersistResult) string {
	switch persist {
	case PersistStale:
		return "stale_checkpoint"
	case PersistUnknown:
		return "unknown_write"
	default:
		return "no_update"
	}
}

func preTailoringOutcome(reason string, segments int) string {
	switch {
	case reason == "":
		return ""
	case reason == "budget_exhausted":
		return "bounded_backlog"
	case segments > 0:
		return "partial_failure"
	case reason == "no_update" || reason == "stale_checkpoint":
		return "no_progress"
	default:
		return "failed"
	}
}

// advancePreTailoringView never moves beyond the original authorized range,
// nor continues from an estimated cutoff or one absent from that range.
func advancePreTailoringView(view *summaryview.View, stored *session.Summary) bool {
	i := preTailoringBoundaryIndex(view, stored.CutoffBoundary())
	if i < 0 {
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
