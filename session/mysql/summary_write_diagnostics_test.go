//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
)

func captureSummaryWriteDiagnostics(t *testing.T) func() string {
	t.Helper()
	var mu sync.Mutex
	var lines []string
	capture := func(level string) func(context.Context, string, ...any) {
		return func(_ context.Context, format string, args ...any) {
			if !strings.HasPrefix(format, "Session summary") &&
				!strings.HasPrefix(format, "summary worker failed") {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, level+": "+fmt.Sprintf(format, args...))
		}
	}
	debug, info, warn := log.DebugfContext, log.InfofContext, log.WarnfContext
	log.DebugfContext, log.InfofContext, log.WarnfContext = capture("DEBUG"), capture("INFO"), capture("WARN")
	t.Cleanup(func() {
		log.DebugfContext, log.InfofContext, log.WarnfContext = debug, info, warn
	})
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(lines, "\n")
	}
}

func TestSummaryWriteDiagnosticsDistinguishMissingSessionFromReadFailure(t *testing.T) {
	for _, c := range []struct {
		name, outcome string
		queryError    error
	}{
		{name: "no active row", outcome: "not_stored"},
		{name: "query error", outcome: "persistence_error", queryError: errors.New("synthetic read failure")},
		{name: "query timeout", outcome: "context_error", queryError: context.DeadlineExceeded},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := captureSummaryWriteDiagnostics(t)
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			svc := createTestService(t, db, WithSummarizer(&fakeSummarizer{allow: true, out: "summary"}))
			sess := &session.Session{AppName: "app", UserID: "user", ID: "session"}
			mock.ExpectBegin()
			query := mock.ExpectQuery(regexp.QuoteMeta("SELECT id FROM session_states")).
				WithArgs(sess.AppName, sess.UserID, sess.ID)
			cause := c.queryError
			if cause == nil {
				query.WillReturnRows(sqlmock.NewRows([]string{"id"}))
				cause = errSessionNotFound
			} else {
				query.WillReturnError(cause)
			}
			mock.ExpectRollback()

			err = svc.CreateSessionSummary(context.Background(), sess, "", true)
			require.ErrorIs(t, err, cause)
			require.NoError(t, mock.ExpectationsWereMet(), "do not query for a deletion marker or retry")
			require.Contains(t, got(), "outcome="+c.outcome+",")
			if c.queryError == nil {
				require.EqualError(t, err, "upsert summary failed: session not found")
				require.Contains(t, got(), "INFO: Session summary result:")
				require.Contains(t, got(), "persist_result=not_stored,")
				require.Contains(t, got(), "persist_reason=active_session_missing")
			} else {
				require.Contains(t, got(), "WARN: Session summary result:")
				require.Contains(t, got(), "persist_result=error,")
				require.NotContains(t, got(), "active_session_missing")
			}
		})
	}
}

func TestAsyncSummaryWriteAfterSessionDeletionIntegration(t *testing.T) {
	dsn := mysqlIntegrationDSN(t)
	for _, mode := range []struct {
		name string
		soft bool
	}{{"soft delete", true}, {"hard delete", false}} {
		t.Run(mode.name, func(t *testing.T) {
			got := captureSummaryWriteDiagnostics(t)
			ctx := summaryIntegrationContext(t)
			db, err := sql.Open("mysql", dsn)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			prefix := prepareSummaryIntegrationSchema(t, db, dsn)
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			primary, summarization := make(chan []model.Message, 2), make(chan []model.Message, 2)
			server := minimalAsyncSummaryStrictHTTP(t, primary, summarization, release, 4000, 4000)
			t.Cleanup(func() { unblock(); server.Close() })
			newModel := func(name string) model.Model {
				return openai.New(name, openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL))
			}
			svc, err := NewService(WithMySQLClientDSN(dsn), WithTablePrefix(prefix), WithSoftDelete(mode.soft),
				WithSummarizer(summary.NewSummarizer(newModel("gpt-4o"), summary.WithEventThreshold(1))))
			require.NoError(t, err)
			t.Cleanup(func() { unblock(); require.NoError(t, svc.Close()) })

			key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
			sess, err := svc.CreateSession(ctx, key, nil)
			require.NoError(t, err)
			for _, msg := range []model.Message{model.NewUserMessage("OLD QUESTION"), model.NewAssistantMessage("OLD ANSWER")} {
				e := event.New("seed", "agent")
				e.FilterKey, e.Branch, e.RequestID = key.AppName, "agent", "seed"
				e.Response = &model.Response{ID: e.ID, Done: true, Choices: []model.Choice{{Message: msg}}}
				require.NoError(t, svc.AppendEvent(ctx, sess, e))
			}

			ag := llmagent.New("agent", llmagent.WithModel(newModel("gpt-4o-mini")), llmagent.WithInstruction("answer"))
			r := runner.NewRunner(key.AppName, ag, runner.WithSessionService(svc))
			runBoundedMySQLTurn(t, ctx, r, key, "new question")
			select {
			case <-summarization:
			case <-ctx.Done():
				t.Fatal("ordinary async summary must call the model while the session exists")
			}
			require.NoError(t, svc.DeleteSession(ctx, key))
			unblock()
			svc.asyncWorker.Stop()

			lines := got()
			require.Contains(t, lines, "INFO: Session summary result: schema_version=1, outcome=not_stored, dispatch=async, target_kind=branch")
			require.Contains(t, lines, "input_source=model_visible")
			require.Contains(t, lines, "model_call_status=called, updated=true, boundary_advanced=true, persist_result=not_stored,")
			require.Contains(t, lines, "persist_reason=active_session_missing")
			require.Contains(t, lines, "DEBUG: Session summary cascade result: schema_version=1, outcome=not_stored")
			require.NotContains(t, lines, "summary worker failed")
			require.NotContains(t, lines, "persistence_error")
			require.NotContains(t, lines, "deleted")

			for _, table := range []string{svc.tableSessionSummaries, svc.tableSessionStates, svc.tableSessionEvents} {
				var active int
				require.NoError(t, db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE deleted_at IS NULL", table)).Scan(&active))
				require.Zero(t, active, "a late summary must not revive the session or write its checkpoint")
			}
			var summaryRows int
			require.NoError(t, db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", svc.tableSessionSummaries)).Scan(&summaryRows))
			require.Zero(t, summaryRows)
		})
	}
}

func TestEnqueueRecoveryOnlyReportsUnavailableWhenConfigured(t *testing.T) {
	sess := session.NewSession("app", "user", "session")
	inv := agent.NewInvocation(agent.WithInvocationSession(sess), agent.WithInvocationBranch("root"))
	inv.AgentName = "root"
	messages := []model.Message{model.NewUserMessage("question"), model.NewAssistantMessage("answer"), model.NewUserMessage("latest")}
	view := &summaryview.View{SessionID: sess.ID, FilterKey: sess.AppName, ContentRequestLength: len(messages)}
	for i, msg := range messages {
		e := event.New("seed", "root")
		e.FilterKey, e.Branch = sess.AppName, inv.Branch
		e.Timestamp = time.Unix(int64(i+1), 0)
		e.Response = &model.Response{Choices: []model.Choice{{Message: msg}}}
		view.Items = append(view.Items, summaryview.Item{
			Message: msg, EffectiveEvent: *e, RequestIndex: i,
			Boundary: summaryview.Boundary{EventID: e.ID, Timestamp: e.Timestamp},
		})
	}
	summaryview.AttachProjection(inv, view)
	summaryview.Finalize(inv, &model.Request{Messages: messages}, 100)
	reason, _ := summaryview.RetainForAsyncRecovery(inv)
	require.Empty(t, reason)
	ctx := summaryview.ContextForAsyncSummary(context.Background(), inv)
	require.True(t, summaryview.IsPreTailoring(ctx))

	readLogs := captureSummaryWriteDiagnostics(t)
	var svc Service
	require.NoError(t, svc.EnqueueSummaryJob(ctx, sess, sess.AppName, false))
	require.NotContains(t, readLogs(), "Session summary recovery result:")

	// The same request should still report a skip if a summarizer is
	// configured but a worker is actually unavailable.
	svc.opts.summarizer = &fakeSummarizer{}
	require.NoError(t, svc.EnqueueSummaryJob(ctx, sess, sess.AppName, false))
	require.Contains(t, readLogs(), "reason=worker_unavailable")
}
