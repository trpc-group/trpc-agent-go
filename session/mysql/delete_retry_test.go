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
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	storage "trpc.group/trpc-go/trpc-agent-go/storage/mysql"
)

// retryAfterRollback runs the same callback again after a known rollback.
type retryAfterRollback struct{ storage.Client }

func (c retryAfterRollback) Transaction(ctx context.Context, fn storage.TxFunc, opts ...storage.TxOption) error {
	retry := errors.New("force rollback before commit")
	err := c.Client.Transaction(ctx, func(tx *sql.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		return retry
	}, opts...)
	if !errors.Is(err, retry) {
		return err
	}
	return c.Client.Transaction(ctx, fn, opts...)
}

func TestDeleteConversationsRetriedTransaction(t *testing.T) {
	for _, tc := range []string{"partial", "inactive", "begin failure", "scan failure", "commit failure"} {
		t.Run(tc, func(t *testing.T) {
			svc, mock, key := newDeleteTestService(t, true)
			svc.mysqlClient = retryAfterRollback{svc.mysqlClient}
			expectDeleteScan(mock, svc, key).WillReturnRows(requestIDRows(t, "B", "D")).RowsWillBeClosed()
			expectTrimMutation(mock, svc, key, []int{1, 2}).WillReturnResult(sqlmock.NewResult(0, 2))
			mock.ExpectRollback()

			cause := errors.New("second attempt failed")
			switch tc {
			case "begin failure":
				// The rollback and failed restart are invisible to the callback.
				mock.ExpectBegin().WillReturnError(cause)
			case "inactive":
				mock.ExpectBegin()
				expectTrimSession(mock, svc, key).WillReturnRows(sqlmock.NewRows([]string{"created_at", "expires_at"}))
				mock.ExpectCommit()
			case "scan failure":
				expectDeleteScan(mock, svc, key).WillReturnError(cause)
				mock.ExpectRollback()
			default:
				// Another transaction deleted B before the second attempt.
				rows := requestIDRows(t).AddRow(2, "OBJECT", `"D"`)
				expectDeleteScan(mock, svc, key).WillReturnRows(rows).RowsWillBeClosed()
				expectTrimMutation(mock, svc, key, []int{2}).WillReturnResult(sqlmock.NewResult(0, 1))
				commit := mock.ExpectCommit()
				if tc == "commit failure" {
					commit.WillReturnError(cause)
				}
			}
			res, err := svc.DeleteConversations(context.Background(), key, WithRequestIDs([]string{"B", "D", "B"}))
			switch tc {
			case "inactive":
				require.NoError(t, err)
				require.Equal(t, []string{}, res.MatchedRequestIDs)
			case "partial":
				require.NoError(t, err)
				require.Equal(t, []string{"D"}, res.MatchedRequestIDs)
			default:
				require.Nil(t, res)
				require.ErrorIs(t, err, cause)
				require.Equal(t, tc == "begin failure" || tc == "commit failure", errors.Is(err, ErrCommitUnknown))
			}
		})
	}
}
