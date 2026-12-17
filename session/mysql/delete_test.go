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
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestDeleteConversationsValidation(t *testing.T) {
	// An invalid call must return before accessing the storage client.
	svc := &Service{}
	ctx := context.Background()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
	valid := WithRequestIDs([]string{"B"})
	for _, opts := range [][]DeleteConversationOption{
		nil, {nil, valid}, {valid, nil}, {WithRequestIDs(nil)},
		{valid, WithRequestIDs([]string{})}, {WithRequestIDs([]string{"B", ""})},
		{WithRequestIDs([]string{"B", " \t\u3000", "D"})},
	} {
		res, err := svc.DeleteConversations(ctx, key, opts...)
		require.Error(t, err)
		require.Nil(t, res)
	}
	for _, invalid := range []session.Key{
		{UserID: "user", SessionID: "session"}, {AppName: "app", SessionID: "session"}, {AppName: "app", UserID: "user"},
	} {
		res, err := svc.DeleteConversations(ctx, invalid, valid)
		require.ErrorIs(t, err, invalid.CheckSessionKey())
		require.Nil(t, res)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	res, err := svc.DeleteConversations(canceled, key, valid)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, res)
}

func newDeleteTestService(t *testing.T, soft bool) (*Service, sqlmock.Sqlmock, session.Key) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	t.Cleanup(func() {
		defer db.Close()
		require.NoError(t, mock.ExpectationsWereMet())
	})
	svc := createTestService(t, db, WithSoftDelete(soft), WithTDSQLSharding(true), WithSessionEventLimit(1),
		WithGetSessionHook(func(*session.GetSessionContext, func() (*session.Session, error)) (*session.Session, error) {
			t.Fatal("deletion must bypass read hooks")
			return nil, nil
		}))
	svc.tableSessionStates = "tenant_session_states"
	svc.tableSessionEvents = "tenant_session_events"
	return svc, mock, session.Key{AppName: "app", UserID: "user", SessionID: "session"}
}

func expectDeleteScan(mock sqlmock.Sqlmock, svc *Service, key session.Key) *sqlmock.ExpectedQuery {
	createdAt := time.Now().UTC()
	mock.ExpectBegin()
	expectTrimSession(mock, svc, key).WillReturnRows(sqlmock.NewRows([]string{"created_at", "expires_at"}).
		AddRow(createdAt, nil)).RowsWillBeClosed()
	return expectDeleteEventScan(mock, svc, key, createdAt)
}

func expectDeleteEventScan(mock sqlmock.Sqlmock, svc *Service, key session.Key, createdAt time.Time) *sqlmock.ExpectedQuery {
	return mock.ExpectQuery(fmt.Sprintf(`SELECT id, JSON_TYPE(event), CAST(JSON_EXTRACT(event, '$.requestID') AS BINARY) FROM %s
		WHERE app_name = ? AND user_id = ? AND session_id = ?
		AND created_at >= ? AND deleted_at IS NULL FOR UPDATE`, svc.tableSessionEvents)).
		WithArgs(key.AppName, key.UserID, key.SessionID, createdAt)
}

func requestIDRows(t *testing.T, requestIDs ...string) *sqlmock.Rows {
	t.Helper()
	rows := sqlmock.NewRows([]string{"id", "root_type", "request_id"})
	for i, requestID := range requestIDs {
		if requestID == "" {
			rows.AddRow(i+1, "OBJECT", nil)
			continue
		}
		raw, err := json.Marshal(requestID)
		require.NoError(t, err)
		rows.AddRow(i+1, "OBJECT", raw)
	}
	return rows
}

func TestDeleteConversations(t *testing.T) {
	ids := []string{"D", "missing", "B", "D"}
	batch := WithRequestIDs(ids)
	onlyB := WithRequestIDs([]string{"B"})
	onlyD := WithRequestIDs([]string{"D"})
	ids[0] = "C"
	for _, tc := range []struct {
		name    string
		options []DeleteConversationOption
		rows    []int
		matched []string
	}{
		{"interleaved", []DeleteConversationOption{onlyB}, []int{2, 5}, []string{"B"}},
		{"input order and partial match", []DeleteConversationOption{batch}, []int{2, 4, 5}, []string{"D", "B"}},
		{"last wins", []DeleteConversationOption{batch, onlyD}, []int{4}, []string{"D"}},
		{"ignore earlier empty", []DeleteConversationOption{WithRequestIDs(nil), onlyD}, []int{4}, []string{"D"}},
		{"literal whitespace", []DeleteConversationOption{WithRequestIDs([]string{" B "})}, []int{8}, []string{" B "}},
		{"no match", []DeleteConversationOption{WithRequestIDs([]string{"missing"})}, nil, []string{}},
	} {
		for _, soft := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/soft=%t", tc.name, soft), func(t *testing.T) {
				svc, mock, key := newDeleteTestService(t, soft)
				rows := requestIDRows(t, "A", "B", "C", "D", "B", "", "b", " B ")
				expectDeleteScan(mock, svc, key).WillReturnRows(rows).RowsWillBeClosed()
				if len(tc.rows) > 0 {
					expectTrimMutation(mock, svc, key, tc.rows).WillReturnResult(sqlmock.NewResult(0, int64(len(tc.rows))))
				}
				mock.ExpectCommit()
				res, err := svc.DeleteConversations(context.Background(), key, tc.options...)
				require.NoError(t, err)
				require.Equal(t, &DeleteConversationsResult{MatchedRequestIDs: tc.matched}, res)
			})
		}
	}
}

func TestDeleteConversationsSessionLock(t *testing.T) {
	for _, state := range []string{"missing", "duplicate", "scan error", "iteration error"} {
		t.Run(state, func(t *testing.T) {
			svc, mock, key := newDeleteTestService(t, true)
			rows := sqlmock.NewRows([]string{"created_at", "expires_at"})
			now := time.Now()
			switch state {
			case "duplicate":
				rows.AddRow(now.Add(-time.Hour), now.Add(-time.Minute)).AddRow(now, nil)
			case "scan error":
				rows.AddRow("invalid", nil)
			case "iteration error":
				rows.AddRow(now, nil).AddRow(now, nil).RowError(1, errors.New("lost connection"))
			}
			mock.ExpectBegin()
			expectTrimSession(mock, svc, key).WillReturnRows(rows).RowsWillBeClosed()
			if state == "missing" {
				mock.ExpectCommit()
			} else {
				mock.ExpectRollback()
			}
			res, err := svc.DeleteConversations(context.Background(), key, WithRequestIDs([]string{"B"}))
			if state == "missing" {
				require.NoError(t, err)
				require.Equal(t, []string{}, res.MatchedRequestIDs)
			} else {
				require.Error(t, err)
				require.NotErrorIs(t, err, ErrCommitUnknown)
				require.Nil(t, res)
			}
		})
	}
}

func TestDeleteConversationsExpiredSession(t *testing.T) {
	svc, mock, key := newDeleteTestService(t, true)
	createdAt := time.Now().UTC().Add(-time.Hour)
	mock.ExpectBegin()
	expectTrimSession(mock, svc, key).WillReturnRows(sqlmock.NewRows([]string{"created_at", "expires_at"}).
		AddRow(createdAt, createdAt.Add(time.Minute))).RowsWillBeClosed()
	expectDeleteEventScan(mock, svc, key, createdAt).WillReturnRows(requestIDRows(t, "A", "B")).RowsWillBeClosed()
	expectTrimMutation(mock, svc, key, []int{2}).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	res, err := svc.DeleteConversations(context.Background(), key, WithRequestIDs([]string{"B"}))
	require.NoError(t, err)
	require.Equal(t, []string{"B"}, res.MatchedRequestIDs)
}

func TestDeleteConversationsFailures(t *testing.T) {
	cause := errors.New("storage failure")
	for _, stage := range []string{"begin", "lock", "read", "scan", "decode", "iterate", "commit"} {
		t.Run(stage, func(t *testing.T) {
			svc, mock, key := newDeleteTestService(t, true)
			switch stage {
			case "begin":
				mock.ExpectBegin().WillReturnError(cause)
			case "lock":
				mock.ExpectBegin()
				expectTrimSession(mock, svc, key).WillReturnError(cause)
			case "read":
				expectDeleteScan(mock, svc, key).WillReturnError(cause)
			default:
				rows := requestIDRows(t, "B")
				switch stage {
				case "scan":
					rows.AddRow("invalid", "OBJECT", nil)
				case "decode":
					rows.AddRow(2, "OBJECT", "123")
				case "iterate":
					rows.AddRow(2, "OBJECT", nil).RowError(1, cause)
				}
				expectDeleteScan(mock, svc, key).WillReturnRows(rows).RowsWillBeClosed()
			}
			if stage == "commit" {
				expectTrimMutation(mock, svc, key, []int{1}).WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectCommit().WillReturnError(cause)
			} else if stage != "begin" {
				mock.ExpectRollback()
			}
			res, err := svc.DeleteConversations(context.Background(), key, WithRequestIDs([]string{"B"}))
			require.Nil(t, res)
			require.Error(t, err)
			require.Equal(t, stage == "commit", errors.Is(err, ErrCommitUnknown))
			if stage != "scan" && stage != "decode" {
				require.ErrorIs(t, err, cause)
			}
		})
	}
}

func TestDeleteConversationsProjectedTypes(t *testing.T) {
	t.Run("missing and null IDs", func(t *testing.T) {
		svc, mock, key := newDeleteTestService(t, true)
		rows := requestIDRows(t, "null", "123", "true", "").
			AddRow(5, "OBJECT", "null").
			AddRow(6, "NULL", nil)
		expectDeleteScan(mock, svc, key).WillReturnRows(rows).RowsWillBeClosed()
		expectTrimMutation(mock, svc, key, []int{1, 2, 3}).WillReturnResult(sqlmock.NewResult(0, 3))
		mock.ExpectCommit()
		ids := []string{"true", "123", "null"}
		res, err := svc.DeleteConversations(context.Background(), key, WithRequestIDs(ids))
		require.NoError(t, err)
		require.Equal(t, ids, res.MatchedRequestIDs)
	})

	for _, tc := range []struct{ root, raw string }{
		{"ARRAY", ""}, {"STRING", ""}, {"INTEGER", ""}, {"BOOLEAN", ""},
		{"OBJECT", "true"}, {"OBJECT", "123"}, {"OBJECT", `["B"]`}, {"OBJECT", "{}"},
	} {
		t.Run(tc.root+"/"+tc.raw, func(t *testing.T) {
			svc, mock, key := newDeleteTestService(t, true)
			rows := requestIDRows(t, "B")
			if tc.raw == "" {
				rows.AddRow(2, tc.root, nil)
			} else {
				rows.AddRow(2, tc.root, tc.raw)
			}
			expectDeleteScan(mock, svc, key).WillReturnRows(rows).RowsWillBeClosed()
			mock.ExpectRollback()
			res, err := svc.DeleteConversations(context.Background(), key, WithRequestIDs([]string{"B"}))
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrCommitUnknown)
			require.Nil(t, res)
		})
	}
}

func TestDeleteConversationsSecondBatch(t *testing.T) {
	for _, soft := range []bool{true, false} {
		for _, stage := range []string{"exec error", "count error", "count mismatch", "success"} {
			t.Run(fmt.Sprintf("soft=%t/%s", soft, stage), func(t *testing.T) {
				svc, mock, key := newDeleteTestService(t, soft)
				rows := requestIDRows(t)
				ids := make([]int, 500)
				for i := range ids {
					ids[i] = i + 1
					rows.AddRow(ids[i], "OBJECT", `"B"`)
				}
				rows.AddRow(501, "OBJECT", `"D"`)
				expectDeleteScan(mock, svc, key).WillReturnRows(rows).RowsWillBeClosed()
				expectTrimMutation(mock, svc, key, ids).WillReturnResult(sqlmock.NewResult(0, 500))
				last := expectTrimMutation(mock, svc, key, []int{501})
				cause := errors.New("second batch failed")
				switch stage {
				case "exec error":
					last.WillReturnError(cause)
				case "count error":
					last.WillReturnResult(sqlmock.NewErrorResult(cause))
				case "count mismatch":
					last.WillReturnResult(sqlmock.NewResult(0, 0))
				case "success":
					last.WillReturnResult(sqlmock.NewResult(0, 1))
				}
				if stage == "success" {
					mock.ExpectCommit()
				} else {
					mock.ExpectRollback()
				}
				res, err := svc.DeleteConversations(context.Background(), key, WithRequestIDs([]string{"D", "B"}))
				if stage == "success" {
					require.NoError(t, err)
					require.Equal(t, []string{"D", "B"}, res.MatchedRequestIDs)
					return
				}
				require.Nil(t, res)
				require.NotErrorIs(t, err, ErrCommitUnknown)
				if stage == "count mismatch" {
					require.ErrorContains(t, err, "deleted 0 events, expected 1")
				} else {
					require.ErrorIs(t, err, cause)
				}
			})
		}
	}
}

type cancelAfterDeleteResult struct {
	driver.Result
	cancel context.CancelFunc
}

func (r cancelAfterDeleteResult) RowsAffected() (int64, error) {
	n, err := r.Result.RowsAffected()
	r.cancel()
	return n, err
}

func TestDeleteConversationsCanceledAfterLastBatch(t *testing.T) {
	svc, mock, key := newDeleteTestService(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	expectDeleteScan(mock, svc, key).WillReturnRows(requestIDRows(t, "B")).RowsWillBeClosed()
	expectTrimMutation(mock, svc, key, []int{1}).WillReturnResult(cancelAfterDeleteResult{
		Result: sqlmock.NewResult(0, 1),
		cancel: cancel,
	})
	mock.ExpectRollback()

	res, err := svc.DeleteConversations(ctx, key, WithRequestIDs([]string{"B"}))
	require.Nil(t, res)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrCommitUnknown)
	// database/sql may finish the automatic rollback asynchronously.
	require.Eventually(t, func() bool { return mock.ExpectationsWereMet() == nil }, time.Second, time.Millisecond)
}
