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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/internal/summarycontext"
)

func asyncApprovedJob(t *testing.T) (*summaryJob, *summaryview.View) {
	t.Helper()
	live := &session.Session{ID: "scope", AppName: "app", UserID: "user"}
	inv := agent.NewInvocation()
	inv.Session, inv.AgentName, inv.Branch = live, "root", "root"
	history := &summaryview.View{SessionID: live.ID, FilterKey: "app"}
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
	summaryview.InvalidateAfterTailoring(inv, true)
	view, ok := summaryview.SnapshotForAsyncSummary(inv)
	require.True(t, ok)
	require.Len(t, view.Items, 6)
	ctx := summaryview.ContextWithView(agent.NewInvocationContext(context.Background(), inv), view)
	require.True(t, summaryview.IsPreTailoring(ctx))
	return &summaryJob{ctx: ctx, filterKey: "app", session: live}, view
}

func TestPreTailoringJobContinuesOnlyFromConfirmedCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name        string
		max, want   int
		repeatFirst bool
		outcomes    []PersistResult
		failAt      int
	}{
		{"default two", 0, 2, false, []PersistResult{PersistStored, PersistStored}, 0},
		{"one", 1, 1, false, []PersistResult{PersistStored}, 0},
		{"three", 3, 3, false, []PersistResult{PersistStored, PersistStored, PersistStored}, 0},
		{"first retry consumes default budget", 0, 1, true, []PersistResult{PersistStored}, 0},
		{"stale first stops", 3, 1, false, []PersistResult{PersistStale}, 0},
		{"unknown first stops", 3, 1, false, []PersistResult{PersistUnknown}, 0},
		{"confirmed first, unknown second stops", 3, 2, false, []PersistResult{PersistStored, PersistUnknown}, 0},
		{"confirmed first, stale second stops", 3, 2, false, []PersistResult{PersistStored, PersistStale}, 0},
		{"failed second stops", 3, 2, false, []PersistResult{PersistStored, PersistError}, 2},
		{"no update stops", 3, 1, false, []PersistResult{PersistNotAttempted}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, original := asyncApprovedJob(t)
			calls := 0
			var durable *session.Summary
			jobErr := errors.New("fixture write ACK lost")
			w := NewAsyncSummaryWorker(AsyncSummaryConfig{
				PreTailoringWrites:   true,
				PreTailoringMaxCalls: tc.max,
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
