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
	"encoding/json"
	"fmt"
	"testing"
	"time"

	drivermysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestDeleteConversationsIntegration(t *testing.T) {
	runConversationIntegration(t, func(t *testing.T, svc *Service, db *sql.DB, soft bool) {
		t.Run("exact request ID field", func(t *testing.T) { testDeleteRequestIDPath(t, svc, db) })
		t.Run("scope and retry", func(t *testing.T) { testDeleteScope(t, svc, db, soft) })
		t.Run("concurrent deletes", func(t *testing.T) { testConcurrentDeletes(t, svc) })
		t.Run("in-flight summary", func(t *testing.T) { testDeleteDuringSummary(t, svc) })
	})
}

func testDeleteRequestIDPath(t *testing.T, svc *Service, db *sql.DB) {
	ctx := summaryIntegrationContext(t)
	key := session.Key{AppName: "app", UserID: "user", SessionID: "json-path"}
	sess, err := svc.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	// Use the session's clock so a slower database clock cannot put these
	// events before the start of the session.
	for _, payload := range []string{
		`{"requestId":"B"}`, `{"RequestID":"B"}`, `{"request_id":"B"}`,
		`{"response":{"requestID":"B"}}`, `{"requestID":null}`, `null`,
		`{"requestID":"D","requestId":"B"}`, `{"requestID":"null"}`,
		`{"requestID":"123"}`, `{"requestID":"a\n\"文"}`,
	} {
		_, err = db.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s
			(app_name, user_id, session_id, event, created_at) VALUES (?, ?, ?, ?, ?)`, svc.tableSessionEvents),
			key.AppName, key.UserID, key.SessionID, payload, sess.CreatedAt)
		require.NoError(t, err)
	}
	result, err := svc.DeleteConversations(ctx, key, WithRequestIDs([]string{"B"}))
	require.NoError(t, err)
	require.Empty(t, result.MatchedRequestIDs)

	ids := []string{"D", "123", "null", "a\n\"文"}
	result, err = svc.DeleteConversations(ctx, key, WithRequestIDs(ids))
	require.NoError(t, err)
	require.Equal(t, ids, result.MatchedRequestIDs)
	var active int
	err = db.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s
		WHERE app_name = ? AND user_id = ? AND session_id = ? AND deleted_at IS NULL`, svc.tableSessionEvents),
		key.AppName, key.UserID, key.SessionID).Scan(&active)
	require.NoError(t, err)
	require.Equal(t, 6, active)
}

func testDeleteScope(t *testing.T, svc *Service, db *sql.DB, soft bool) {
	ctx := summaryIntegrationContext(t)
	key := session.Key{AppName: "app", UserID: "user", SessionID: "scope"}
	sess, events := seedTrimIntegrationSession(t, ctx, svc, key, "A", "B", "C", "B", "D", "", "b", " B ")
	others := []session.Key{
		{AppName: "other", UserID: key.UserID, SessionID: key.SessionID},
		{AppName: key.AppName, UserID: "other", SessionID: key.SessionID},
		{AppName: key.AppName, UserID: key.UserID, SessionID: "other"},
	}
	for _, other := range others {
		seedTrimIntegrationSession(t, ctx, svc, other, "B")
	}
	require.NoError(t, svc.AppendTrackEvent(ctx, sess, &session.TrackEvent{
		Track: "agui", Payload: json.RawMessage(`{"message":"keep"}`), Timestamp: time.Now().UTC(),
	}))
	end := events[3]
	for _, fk := range []string{"", "app/search"} {
		sum := session.Summary{
			Summary:   "A and B for " + fk,
			UpdatedAt: end.Timestamp,
			Boundary:  session.NewSummaryBoundaryWithEventID(fk, end.Timestamp, end.ID),
		}
		payload, err := json.Marshal(sum)
		require.NoError(t, err)
		_, err = svc.upsertSessionSummary(ctx, key, fk, payload, sum.UpdatedAt)
		require.NoError(t, err)
	}
	expiry := func() time.Time {
		var expires time.Time
		err := db.QueryRowContext(ctx, fmt.Sprintf(`SELECT expires_at FROM %s
			WHERE app_name = ? AND user_id = ? AND session_id = ?`, svc.tableSessionStates),
			key.AppName, key.UserID, key.SessionID).Scan(&expires)
		require.NoError(t, err)
		return expires
	}
	expires := expiry()
	before, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	require.Len(t, before.Summaries, 2)
	// A previous lifecycle used the same request ID.
	_, err = db.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s
		(app_name, user_id, session_id, event, created_at) VALUES (?, ?, ?, ?, ?)`, svc.tableSessionEvents),
		key.AppName, key.UserID, key.SessionID, `{"requestID":"B"}`, before.CreatedAt.Add(-time.Second))
	require.NoError(t, err)
	limited, err := svc.GetSession(ctx, key, session.WithEventNum(1))
	require.NoError(t, err)
	require.Equal(t, events[7:], limited.Events)
	res, err := svc.DeleteConversations(ctx, key, WithRequestIDs([]string{"B"}))
	require.NoError(t, err)
	require.Equal(t, []string{"B"}, res.MatchedRequestIDs)
	after, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	require.Equal(t, []event.Event{events[0], events[2], events[4], events[5], events[6], events[7]}, after.Events)
	require.Equal(t, events, before.Events)
	require.Equal(t, before.State, after.State)
	require.NotEmpty(t, before.Tracks)
	require.Equal(t, before.Tracks, after.Tracks)
	require.Equal(t, before.Summaries, after.Summaries)
	require.Equal(t, before.CreatedAt, after.CreatedAt)
	require.Equal(t, before.UpdatedAt, after.UpdatedAt)
	require.Equal(t, expires, expiry())
	var total, active int
	err = db.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*), SUM(deleted_at IS NULL) FROM %s
		WHERE app_name = ? AND user_id = ? AND session_id = ?`, svc.tableSessionEvents),
		key.AppName, key.UserID, key.SessionID).Scan(&total, &active)
	require.NoError(t, err)
	require.Equal(t, 7, active, "six retained events plus one older row")
	if soft {
		require.Equal(t, 9, total)
	} else {
		require.Equal(t, 7, total)
	}
	for _, other := range others {
		kept, err := svc.GetSession(ctx, other)
		require.NoError(t, err)
		require.Len(t, kept.Events, 1)
		require.Equal(t, "B", kept.Events[0].RequestID)
	}
	targets := WithRequestIDs([]string{"B", "D", "D"})
	res, err = svc.DeleteConversations(ctx, key, targets)
	require.NoError(t, err)
	require.Equal(t, []string{"D"}, res.MatchedRequestIDs)
	next := trimTestEvent("next", "E", time.Now().UTC().Add(time.Minute))
	require.NoError(t, svc.AppendEvent(ctx, after, &next))
	res, err = svc.DeleteConversations(ctx, key, targets)
	require.NoError(t, err)
	require.Empty(t, res.MatchedRequestIDs)
	reloaded, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	require.Equal(t, []event.Event{events[0], events[2], events[5], events[6], events[7], next}, reloaded.Events)
}

func testConcurrentDeletes(t *testing.T, svc *Service) {
	ctx := summaryIntegrationContext(t)
	key := session.Key{AppName: "app", UserID: "user", SessionID: "concurrent"}
	_, events := seedTrimIntegrationSession(t, ctx, svc, key, "A", "B", "D", "C", "B")
	type result struct {
		res *DeleteConversationsResult
		err error
	}
	done := make(chan result, 2)
	start := make(chan struct{})
	targets := WithRequestIDs([]string{"D", "B", "D"})
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			res, err := svc.DeleteConversations(ctx, key, targets)
			done <- result{res, err}
		}()
	}
	close(start)
	first, second := <-done, <-done
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.ElementsMatch(t, [][]string{{"D", "B"}, {}}, [][]string{first.res.MatchedRequestIDs, second.res.MatchedRequestIDs})
	kept, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	require.Equal(t, []event.Event{events[0], events[3]}, kept.Events)
}

type pausedSummarizer struct {
	fakeSummarizer
	started chan []event.Event
	resume  chan struct{}
}

func (m *pausedSummarizer) Summarize(ctx context.Context, sess *session.Session) (string, error) {
	select {
	case m.started <- sess.GetEvents():
	case <-ctx.Done():
		return "", ctx.Err()
	}
	select {
	case <-m.resume:
		return "B and D", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func testDeleteDuringSummary(t *testing.T, svc *Service) {
	ctx := summaryIntegrationContext(t)
	key := session.Key{AppName: "app", UserID: "user", SessionID: "summary"}
	sess, events := seedTrimIntegrationSession(t, ctx, svc, key, "B", "D")
	m := &pausedSummarizer{started: make(chan []event.Event, 1), resume: make(chan struct{})}
	svc.opts.summarizer = m
	t.Cleanup(func() { svc.opts.summarizer = nil })
	// With no worker, EnqueueSummaryJob runs the cascade synchronously.
	done := make(chan error, 1)
	go func() { done <- svc.EnqueueSummaryJob(ctx, sess, "app/search", true) }()
	var input []event.Event
	select {
	case input = <-m.started:
	case err := <-done:
		t.Fatalf("summary stopped before reading events: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	res, err := svc.DeleteConversations(ctx, key, WithRequestIDs([]string{"B", "D"}))
	close(m.resume)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.NoError(t, err)
	require.Equal(t, events, input)
	require.Equal(t, []string{"B", "D"}, res.MatchedRequestIDs)
	require.Empty(t, m.started, "the branch summary should be copied to the global key")
	empty, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	require.NotNil(t, empty)
	require.Empty(t, empty.Events)
	// A standard read can skip loading summaries when there are no events.
	for _, fk := range []string{"", "app/search"} {
		text, ok := svc.GetSessionSummaryText(ctx, empty, session.WithSummaryFilterKey(fk))
		require.True(t, ok)
		require.Equal(t, "B and D", text)
	}
	next := trimTestEvent("next", "E", time.Now().UTC().Add(time.Minute))
	require.NoError(t, svc.AppendEvent(ctx, empty, &next))
	after, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	require.Equal(t, []event.Event{next}, after.Events)
	require.Len(t, after.Summaries, 2)
	for _, fk := range []string{"", "app/search"} {
		sum := after.Summaries[fk]
		require.NotNil(t, sum)
		require.Equal(t, "B and D", sum.Summary)
		require.NotNil(t, sum.Boundary)
		require.Equal(t, events[1].ID, sum.Boundary.LastEventID)
		require.Equal(t, fk, sum.Boundary.FilterKey)
	}
}

func TestDeleteConversationsResultCharsetIntegration(t *testing.T) {
	cfg, err := drivermysql.ParseDSN(mysqlIntegrationDSN(t))
	require.NoError(t, err)
	delete(cfg.Params, "character_set_results")
	require.NoError(t, cfg.Apply(drivermysql.Charset("utf8mb4", "")))
	narrow := cfg.Clone()
	require.NoError(t, narrow.Apply(drivermysql.Charset("utf8", "")))
	for _, soft := range []bool{true, false} {
		t.Run(fmt.Sprintf("soft=%t", soft), func(t *testing.T) {
			// Seed and verify through utf8mb4 so the test can distinguish the IDs.
			writer, _ := newTrimIntegrationService(t, cfg.FormatDSN(), false, soft)
			deleter, err := NewService(WithMySQLClientDSN(narrow.FormatDSN()),
				WithSkipDBInit(true), WithTablePrefix(writer.opts.tablePrefix), WithSoftDelete(soft))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, deleter.Close()) })
			ctx := summaryIntegrationContext(t)
			key := session.Key{AppName: "app", UserID: "user", SessionID: "charset"}
			_, events := seedTrimIntegrationSession(t, ctx, writer, key, "req-🌲", "req-?", "control")

			result, err := deleter.DeleteConversations(ctx, key, WithRequestIDs([]string{"req-?"}))
			require.NoError(t, err)
			require.Equal(t, []string{"req-?"}, result.MatchedRequestIDs)
			kept, err := writer.GetSession(ctx, key)
			require.NoError(t, err)
			require.Equal(t, []event.Event{events[0], events[2]}, kept.Events)

			result, err = deleter.DeleteConversations(ctx, key, WithRequestIDs([]string{"req-?"}))
			require.NoError(t, err)
			require.Empty(t, result.MatchedRequestIDs)

			result, err = deleter.DeleteConversations(ctx, key, WithRequestIDs([]string{"req-🌲"}))
			require.NoError(t, err)
			require.Equal(t, []string{"req-🌲"}, result.MatchedRequestIDs)
			kept, err = writer.GetSession(ctx, key)
			require.NoError(t, err)
			require.Equal(t, events[2:], kept.Events)
		})
	}
}
