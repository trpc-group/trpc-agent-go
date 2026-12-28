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
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/internal/summarydiag"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/internal/summarycontext"
)

func asyncApprovedJob(t *testing.T) (*summaryJob, *summaryview.View) {
	t.Helper()
	return asyncApprovedJobWithPrior(t, nil)
}

func asyncApprovedJobWithPrior(t *testing.T, prior *session.Summary) (*summaryJob, *summaryview.View) {
	t.Helper()
	live := &session.Session{ID: "scope", AppName: "app", UserID: "user"}
	inv := agent.NewInvocation()
	inv.Session, inv.AgentName, inv.Branch = live, "root", "root"
	summaryview.StartPreTailoringRun(inv)
	history := &summaryview.View{SessionID: live.ID, FilterKey: "app"}
	if prior != nil {
		live.Summaries = map[string]*session.Summary{"app": prior}
		history.PreviousSummary = prior.Summary
		history.PreviousBoundary = summaryview.Boundary{EventID: prior.Boundary.LastEventID, Timestamp: prior.Boundary.CutoffAt}
	}
	var messages []model.Message
	for i := 0; i < 7; i++ {
		message := model.NewUserMessage(fmt.Sprintf("question %d", i/2))
		if i%2 != 0 {
			message = model.NewAssistantMessage(fmt.Sprintf("answer %d", i/2))
		}
		e := event.New("fixture", "root")
		e.FilterKey, e.Branch = "app", "root"
		e.Timestamp = time.Unix(int64(i+1), 0)
		e.Response = &model.Response{Choices: []model.Choice{{Message: message}}}
		history.Items = append(history.Items, summaryview.Item{
			Message: message, EffectiveEvent: *e, RequestIndex: i,
			Boundary: summaryview.Boundary{EventID: e.ID, Timestamp: e.Timestamp},
		})
		messages = append(messages, message)
	}
	history.ContentRequestLength = len(messages)
	summaryview.AttachProjection(inv, history)
	summaryview.Finalize(inv, &model.Request{Messages: messages}, 8200)
	summaryview.RetainForAsyncRecovery(inv)
	summaryview.InvalidateBinding(inv)
	view, ok := summaryview.SnapshotForAsyncSummary(inv)
	require.True(t, ok)
	require.Len(t, view.Items, 6)
	ctx := summaryview.ContextWithView(agent.NewInvocationContext(context.Background(), inv), view)
	require.True(t, summaryview.IsPreTailoring(ctx))
	return &summaryJob{ctx: ctx, filterKey: "app", session: live}, view
}

func TestPreTailoringJobRejectsChangedCutoffWithUnchangedText(t *testing.T) {
	at := time.Unix(1, 0)
	prior := &session.Summary{Summary: "unchanged", UpdatedAt: at,
		Boundary: session.NewSummaryBoundaryWithEventID("app", at, "previous")}
	job, view := asyncApprovedJobWithPrior(t, prior)
	calls := 0
	worker := NewAsyncSummaryWorker(AsyncSummaryConfig{
		PreTailoringWrites: true,
		CreateSummaryFunc: func(context.Context, *session.Session, string, bool) error {
			calls++
			return nil
		},
	})
	require.NoError(t, worker.runJob(job))
	require.Equal(t, 1, calls)
	// A synchronous write consumed the first frozen item while the job was queued.
	next := prior.Clone()
	next.Boundary.LastEventID = view.Items[0].Boundary.EventID
	job.session.Summaries[job.filterKey] = next
	require.NoError(t, worker.runJob(job))
	require.Equal(t, 1, calls, "a stale range must not trigger a second model attempt")
}

func TestAdvancePreTailoringViewConsumesWholeProjectedGroup(t *testing.T) {
	at := time.Unix(100, 0)
	first := summaryview.Boundary{EventID: "A", Timestamp: at}
	second := summaryview.Boundary{EventID: "B", Timestamp: at.Add(time.Second)}
	view := &summaryview.View{FilterKey: "scope", Items: []summaryview.Item{
		{Message: model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "call"}}}},
		{Message: model.NewToolMessage("call", "lookup", "cancelled")},
		{Message: model.NewAssistantMessage("stopped"), Boundary: first},
		{Message: model.NewAssistantMessage("next group"), Boundary: second},
	}}
	stored := &session.Summary{Summary: "committed", Boundary: session.NewSummaryBoundaryWithEventID("scope", at, "A")}
	require.True(t, advancePreTailoringView(view, stored))
	require.Len(t, view.Items, 1)
	require.Equal(t, second, view.Items[0].Boundary)
	require.Equal(t, stored.Summary, view.PreviousSummary)
	require.Equal(t, first, view.PreviousBoundary)
}

func TestPreTailoringJobContinuesOnlyFromConfirmedCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name        string
		want        int
		repeatFirst bool
		outcomes    []PersistResult
		failAt      int
	}{
		{"default two", 2, false, []PersistResult{PersistStored, PersistStored}, 0},
		{"first retry consumes default budget", 1, true, []PersistResult{PersistStored}, 0},
		{"stale first stops", 1, false, []PersistResult{PersistStale}, 0},
		{"unknown first stops", 1, false, []PersistResult{PersistUnknown}, 0},
		{"confirmed first, unknown second stops", 2, false, []PersistResult{PersistStored, PersistUnknown}, 0},
		{"confirmed first, stale second stops", 2, false, []PersistResult{PersistStored, PersistStale}, 0},
		{"failed second stops", 2, false, []PersistResult{PersistStored, PersistError}, 2},
		{"no update stops", 1, false, []PersistResult{PersistNotAttempted}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, original := asyncApprovedJob(t)
			calls := 0
			var durable *session.Summary
			jobErr := errors.New("fixture write ACK lost")
			w := NewAsyncSummaryWorker(AsyncSummaryConfig{
				PreTailoringWrites: true,
				CreateSummaryFunc: func(ctx context.Context, sess *session.Session, key string, force bool) error {
					calls++
					require.NotSame(t, job.session, sess)
					require.Empty(t, sess.Events)
					require.Equal(t, "app", key)
					require.True(t, force)
					expected, ok := PreTailoringExpectedSummary(ctx)
					require.True(t, ok)
					require.Equal(t, durable, expected)
					view, ok := summaryview.FromContext(ctx)
					require.True(t, ok)
					require.Len(t, view.Items, 6-(calls-1)*2)
					if expected != nil {
						require.Equal(t, expected.Summary, view.PreviousSummary)
					}
					require.Equal(t, original.Items[(calls-1)*2].Boundary, view.Items[0].Boundary)
					inv, ok := agent.InvocationFromContext(ctx)
					require.True(t, ok)
					require.Nil(t, inv.Session)
					require.True(t, summarycontext.ReserveModelCall(ctx))
					if calls == 1 && tc.repeatFirst {
						require.True(t, summarycontext.ReserveModelCall(ctx))
					}
					item := view.Items[1]
					next := &session.Summary{Summary: fmt.Sprintf("summary %d", calls),
						UpdatedAt: item.Boundary.Timestamp, Boundary: session.NewSummaryBoundaryWithEventID(key, item.Boundary.Timestamp, item.Boundary.EventID)}
					sess.Summaries = map[string]*session.Summary{key: next}
					ctx, att := BeginAttempt(ctx, sess, key)
					if tc.outcomes[calls-1] != PersistNotAttempted {
						att.Persisted(tc.outcomes[calls-1])
					}
					if tc.failAt == calls {
						return jobErr
					}
					if tc.outcomes[calls-1] == PersistStored {
						durable = next.Clone()
					}
					return nil
				},
			})
			err := w.runJob(job)
			if tc.failAt != 0 {
				require.ErrorIs(t, err, jobErr)
				require.Equal(t, "summary 1", durable.Summary)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, calls)
			require.Empty(t, job.session.Summaries)
		})
	}
}

func TestPreTailoringDoesNotCommitUnmappedSummary(t *testing.T) {
	job, view := asyncApprovedJob(t)
	m := &fakeSummarizer{allow: true, out: "not attested to a source prefix"}
	updated, err := SummarizeSession(job.ctx, m, job.session, job.filterKey, true)
	require.NoError(t, err)
	require.False(t, updated)
	require.Empty(t, job.session.Summaries)
	// An event ID with another timestamp is not an exact source position.
	first := view.Items[0].Boundary
	second := session.NewSummaryBoundaryWithEventID(view.FilterKey, first.Timestamp.Add(time.Second), first.EventID)
	require.Equal(t, -1, preTailoringBoundaryIndex(view, second))
}

func TestPreTailoringJobTerminalDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name, stop, outcome, reason, level string
		segments, remaining, calls, max    int
	}{
		{"successful full completion is quiet", "full", "", "", "", 0, 0, 0, 2},
		{"bounded backlog reaches model-call limit", "normal", "bounded_backlog", "budget_exhausted", "warn", 2, 2, 2, 2},
		{"bounded backlog reaches segment limit without model calls", "segments", "bounded_backlog", "budget_exhausted", "warn", 2, 2, 0, 2},
		{"no update first", "no_update", "no_progress", "no_update", "debug", 0, 6, 1, 2},
		{"expired job before model", "canceled", "failed", "context_error", "warn", 0, 6, 0, 2},
		{"worker panic is redacted", "panic", "failed", "worker_panic", "warn", 0, 6, 0, 2},
		{"budget refused a model call", "budget", "bounded_backlog", "budget_exhausted", "warn", 0, 6, 0, 2},
		{"persistence failed", "persist_error", "failed", "persistence_error", "warn", 0, 6, 1, 2},
		{"unmapped stored checkpoint", "unmapped", "partial_failure", "unmapped_boundary", "warn", 1, 6, 1, 2},
		{"model fails first", "first_fail", "failed", "summary_error", "warn", 0, 6, 1, 2},
		{"second fails", "second_fail", "partial_failure", "summary_error", "warn", 1, 4, 2, 2},
		{"first fails before model with token evidence", "input_budget", "failed", "summary_input_unavailable", "warn", 0, 6, 0, 2},
		{"retry build fails with token evidence", "retry_input_budget", "failed", "summary_error", "warn", 0, 6, 1, 2},
		{"second fails before model", "second_preflight", "partial_failure", "summary_input_unavailable", "warn", 1, 4, 1, 2},
		{"unknown success ACK", "unknown", "partial_failure", "unknown_write", "warn", 1, 4, 2, 2},
		{"competing checkpoint", "stale", "partial_failure", "stale_checkpoint", "debug", 1, 4, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			job, _ := asyncApprovedJob(t)
			if tc.stop == "canceled" {
				ctx, cancel := context.WithCancel(job.ctx)
				cancel()
				job.ctx = ctx
			}
			calls := 0
			w := NewAsyncSummaryWorker(AsyncSummaryConfig{PreTailoringWrites: true,
				CreateSummaryFunc: func(ctx context.Context, sess *session.Session, filter string, _ bool) error {
					calls++
					switch tc.stop {
					case "input_budget", "retry_input_budget":
						if tc.stop == "retry_input_budget" {
							require.True(t, summarycontext.ReserveModelCall(ctx))
						}
						return &summarydiag.PreTailoringInputError{Detail: "minimum_prefix_over_budget", InputBudget: 100,
							FixedPromptTokens: 52, MinGroupPromptTokens: 5000, ProjectedGroupPromptTokens: 101, Cause: errors.New(secretErrorText)}
					case "panic":
						panic(secretErrorText)
					case "budget":
						return summarycontext.ErrModelCallBudgetExhausted
					}
					ctx, att := BeginAttempt(ctx, sess, filter)
					defer att.Report() // legacy per-attempt diagnostics must stay silent here.
					view, _ := summaryview.FromContext(ctx)
					if tc.stop == "second_preflight" && calls == 2 {
						return errors.New(secretErrorText)
					}
					if tc.stop != "segments" {
						require.True(t, summarycontext.ReserveModelCall(ctx))
					}
					if tc.stop == "persist_error" {
						att.Persisted(PersistError)
						return errors.New(secretErrorText)
					}
					if tc.stop == "no_update" {
						return nil
					}
					if (tc.stop == "first_fail" && calls == 1) || (tc.stop == "second_fail" && calls == 2) {
						return errors.New(secretErrorText)
					}
					pos := 1
					if tc.stop == "full" {
						pos = len(view.Items) - 1
					}
					b := view.Items[pos].Boundary
					if tc.stop == "unmapped" {
						b.EventID = "not in the approved view"
					}
					sess.Summaries = map[string]*session.Summary{filter: {Summary: secretSummaryText, UpdatedAt: b.Timestamp,
						Boundary: session.NewSummaryBoundaryWithEventID(filter, b.Timestamp, b.EventID)}}
					p := PersistStored
					if calls == 2 {
						switch tc.stop {
						case "stale":
							p = PersistStale
						case "unknown":
							p = PersistUnknown
						}
					}
					att.Persisted(p)
					return nil
				},
			})
			w.processJob(job)
			debug, info, warn := logs.snapshot()
			require.Empty(t, info)
			if tc.outcome == "" {
				require.Empty(t, debug)
				require.Empty(t, warn)
				return
			}
			require.Len(t, append(append([]string{}, debug...), warn...), 1)
			if tc.level == "debug" {
				require.Len(t, debug, 1)
			} else {
				require.Len(t, warn, 1)
			}
			line := logs.all()
			for _, field := range []string{
				"Session summary recovery result: schema_version=1", "stage=worker", "outcome=" + tc.outcome, "reason=" + tc.reason,
				fmt.Sprintf("committed_segments=%d", tc.segments), fmt.Sprintf("remaining_events=%d", tc.remaining),
				fmt.Sprintf("model_calls=%d", tc.calls), fmt.Sprintf("model_call_limit=%d", tc.max),
			} {
				require.Contains(t, line, field)
			}
			switch tc.stop {
			case "input_budget", "retry_input_budget":
				require.Contains(t, line, "detail=minimum_prefix_over_budget, input_budget=100, fixed_prompt_tokens=52, min_group_prompt_tokens=5000, projected_group_prompt_tokens=101")
			case "normal", "budget":
				require.Contains(t, line, "detail=model_call_limit")
			case "segments":
				require.Contains(t, line, "detail=segment_limit")
			}
			require.NotContains(t, line, secretSummaryText)
			require.NotContains(t, line, secretErrorText)
			require.NotContains(t, line, "filter_key=")
		})
	}
}

func TestPreTailoringQueueAndWorkerFailuresAreDistinct(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%t", full), func(t *testing.T) {
			logs := captureLogs(t)
			job, _ := asyncApprovedJob(t)
			w := NewAsyncSummaryWorker(AsyncSummaryConfig{
				PreTailoringWrites: true, Summarizer: &fakeSummarizer{allow: true},
			})
			reason := "worker_unavailable"
			if full {
				w.started = true
				ch := make(chan *summaryJob, 1)
				ch <- job
				w.jobChans = []chan *summaryJob{ch}
				reason = "queue_full"
			}
			require.NoError(t, w.EnqueueJob(job.ctx, job.session, job.filterKey, false))
			debug, info, warn := logs.snapshot()
			require.Empty(t, debug)
			require.Empty(t, info)
			require.Len(t, warn, 1)
			require.Contains(t, warn[0], "stage=dispatch, outcome=skipped, reason="+reason)
			require.Contains(t, warn[0], "committed_segments=0, remaining_events=6, model_calls=0")
		})
	}
}

func TestPreTailoringRunSkipsOnlySupersededRange(t *testing.T) {
	job, original := asyncApprovedJob(t)
	var starts []summaryview.Boundary
	var expectedTexts []string
	temporary := errors.New("temporary summary failure")
	worker := NewAsyncSummaryWorker(AsyncSummaryConfig{
		PreTailoringWrites: true,
		CreateSummaryFunc: func(ctx context.Context, sess *session.Session, filter string, _ bool) error {
			view, ok := summaryview.FromContext(ctx)
			require.True(t, ok)
			starts = append(starts, view.Items[0].Boundary)
			require.True(t, summarycontext.ReserveModelCall(ctx))
			prior, ok := PreTailoringExpectedSummary(ctx)
			require.True(t, ok)
			text := ""
			if prior != nil {
				text = prior.Summary
			}
			expectedTexts = append(expectedTexts, text)
			require.Equal(t, text, view.PreviousSummary)
			if len(starts) == 1 {
				return temporary
			}
			end := view.Items[1].Boundary
			sess.Summaries = map[string]*session.Summary{filter: {
				Summary: fmt.Sprintf("checkpoint-%d", len(starts)), UpdatedAt: end.Timestamp,
				Boundary: session.NewSummaryBoundaryWithEventID(filter, end.Timestamp, end.EventID),
			}}
			_, attempt := BeginAttempt(ctx, sess, filter)
			attempt.Persisted(PersistStored)
			return nil
		},
	})
	withEnd := func(n int, sess *session.Session) *summaryJob {
		view := *original
		view.Items = view.Items[:n]
		return &summaryJob{ctx: summaryview.ContextWithView(job.ctx, &view), session: sess, filterKey: job.filterKey}
	}

	require.ErrorIs(t, worker.runJob(withEnd(2, job.session)), temporary)
	// An initial failure cannot supersede the old checkpoint. Retry before
	// skipping the identical job.
	require.NoError(t, worker.runJob(withEnd(2, job.session)))
	require.NoError(t, worker.runJob(withEnd(2, job.session)))
	require.Len(t, starts, 2)

	// A different range may advance. Even a partial write invalidates
	// later jobs for the identical range with the same old checkpoint.
	require.NoError(t, worker.runJob(withEnd(6, job.session)))
	require.NoError(t, worker.runJob(withEnd(6, job.session)))
	require.Len(t, starts, 4)
	require.Equal(t, original.Items[0].Boundary, starts[2])
	require.Empty(t, expectedTexts[2])

	// Neither a recreated session nor a different scope inherits this proof.
	recreated := job.session.Clone()
	recreated.CreatedAt = recreated.CreatedAt.Add(time.Second)
	require.NoError(t, worker.runJob(withEnd(2, recreated)))
	require.Equal(t, original.Items[0].Boundary, starts[4])
	require.Empty(t, expectedTexts[4])
	other := recreated.Clone()
	other.UserID = "another user"
	require.NoError(t, worker.runJob(withEnd(2, other)))
	require.Equal(t, original.Items[0].Boundary, starts[5])
	require.Empty(t, expectedTexts[5])
}

func TestPreTailoringWorkerRefusesUnavailableOrMissingProof(t *testing.T) {
	job, _ := asyncApprovedJob(t)
	call := func(context.Context, *session.Session, string, bool) error {
		t.Fatal("no summary call should be dispatched")
		return nil
	}
	disabled := NewAsyncSummaryWorker(AsyncSummaryConfig{CreateSummaryFunc: call})
	require.NoError(t, disabled.runPreTailoringJob(job.ctx, job))

	active := NewAsyncSummaryWorker(AsyncSummaryConfig{PreTailoringWrites: true, CreateSummaryFunc: call})
	require.NoError(t, active.runPreTailoringJob(context.Background(), job))
	_, exists := PreTailoringExpectedSummary(nil)
	require.False(t, exists)
}
