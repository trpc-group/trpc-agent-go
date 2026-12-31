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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/session"
	storage "trpc.group/trpc-go/trpc-agent-go/storage/mysql"
)

// deletionTxClient controls transaction ordering and lost acknowledgements.
type deletionTxClient struct {
	storage.Client
	afterBegin   func()
	beforeCommit func() error
	commitErr    error
}

func (c deletionTxClient) Transaction(ctx context.Context, fn storage.TxFunc, opts ...storage.TxOption) error {
	err := c.Client.Transaction(ctx, func(tx *sql.Tx) error {
		if c.afterBegin != nil {
			c.afterBegin()
		}
		if err := fn(tx); err != nil || c.beforeCommit == nil {
			return err
		}
		return c.beforeCommit()
	}, opts...)
	if err != nil {
		return err
	}
	return c.commitErr
}

// Use a second service without a cleanup timer for the controlled transaction.
func controlledDeletionService(t *testing.T, svc *Service, client deletionTxClient) *Service {
	t.Helper()
	other, err := NewService(WithMySQLClientDSN(svc.opts.dsn), WithTablePrefix(svc.opts.tablePrefix),
		WithSkipDBInit(true), WithTDSQLSharding(svc.opts.tdsqlSharding), WithSoftDelete(svc.opts.softDelete))
	require.NoError(t, err)
	client.Client = other.mysqlClient
	other.mysqlClient = client
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	return other
}

func expireDeletionSession(t *testing.T, ctx context.Context, svc *Service, db *sql.DB, key session.Key) {
	t.Helper()
	_, err := db.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET expires_at = ?, updated_at = updated_at
		WHERE app_name = ? AND user_id = ? AND session_id = ? AND deleted_at IS NULL`, svc.tableSessionStates),
		time.Now().Add(-time.Minute), key.AppName, key.UserID, key.SessionID)
	require.NoError(t, err)
}

func requireUndeletedRows(t *testing.T, ctx context.Context, db *sql.DB, table string, key session.Key, want int) {
	t.Helper()
	var count int
	err := db.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s
		WHERE app_name = ? AND user_id = ? AND session_id = ? AND deleted_at IS NULL`, table),
		key.AppName, key.UserID, key.SessionID).Scan(&count)
	require.NoError(t, err)
	require.Equal(t, want, count)
}

func TestDeleteConversationsExpiryIntegration(t *testing.T) {
	runConversationIntegration(t, func(t *testing.T, svc *Service, db *sql.DB, _ bool) {
		for _, committed := range []bool{true, false} {
			t.Run(fmt.Sprintf("committed=%t", committed), func(t *testing.T) {
				testDeleteAfterExpiry(t, svc, db, committed)
			})
		}
		t.Run("trim skips expired session", func(t *testing.T) {
			ctx := summaryIntegrationContext(t)
			key := session.Key{AppName: "app", UserID: "user", SessionID: "expired-trim"}
			seedTrimIntegrationSession(t, ctx, svc, key, "A", "B")
			expireDeletionSession(t, ctx, svc, db, key)
			deleted, err := svc.TrimConversations(ctx, key)
			require.NoError(t, err)
			require.Empty(t, deleted)
			requireUndeletedRows(t, ctx, db, svc.tableSessionEvents, key, 2)
		})
		// The single-transaction cleanup path is specific to MySQL.
		if !svc.opts.tdsqlSharding {
			for _, cleanupFirst := range []bool{true, false} {
				t.Run(fmt.Sprintf("cleanupFirst=%t", cleanupFirst), func(t *testing.T) {
					testDeleteDuringCleanup(t, svc, db, cleanupFirst)
				})
			}
		}
	})
}

func testDeleteAfterExpiry(t *testing.T, svc *Service, db *sql.DB, committed bool) {
	ctx := summaryIntegrationContext(t)
	key := session.Key{AppName: "app", UserID: "user", SessionID: t.Name()}
	sess, events := seedTrimIntegrationSession(t, ctx, svc, key, "A", "B", "D", "B")
	lost := errors.New("commit acknowledgement lost")
	client := deletionTxClient{commitErr: lost}
	if !committed {
		client.beforeCommit = func() error { return lost }
	}
	first := controlledDeletionService(t, svc, client)
	ids := []string{"D", "B"}
	res, err := first.DeleteConversations(ctx, key, WithRequestIDs(ids))
	require.ErrorIs(t, err, ErrCommitUnknown)
	require.ErrorIs(t, err, lost)
	require.Nil(t, res)

	expireDeletionSession(t, ctx, svc, db, key)
	type sessionTimes struct{ created, updated, expires time.Time }
	timestamps := func() sessionTimes {
		var times sessionTimes
		err := db.QueryRowContext(ctx, fmt.Sprintf(`SELECT created_at, updated_at, expires_at FROM %s
			WHERE app_name = ? AND user_id = ? AND session_id = ? AND deleted_at IS NULL`, svc.tableSessionStates),
			key.AppName, key.UserID, key.SessionID).Scan(&times.created, &times.updated, &times.expires)
		require.NoError(t, err)
		return times
	}
	before := timestamps()
	require.True(t, before.expires.Before(time.Now()))
	res, err = svc.DeleteConversations(ctx, key, WithRequestIDs(ids))
	require.NoError(t, err)
	if committed {
		require.Empty(t, res.MatchedRequestIDs)
	} else {
		require.Equal(t, ids, res.MatchedRequestIDs)
	}
	require.Equal(t, before, timestamps())
	hidden, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	require.Nil(t, hidden)
	requireUndeletedRows(t, ctx, db, svc.tableSessionEvents, key, 1)

	next := trimTestEvent("next", "E", time.Now().UTC().Add(time.Minute))
	require.NoError(t, svc.AppendEvent(ctx, sess, &next))
	reloaded, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	require.NotNil(t, reloaded)
	require.Equal(t, []event.Event{events[0], next}, reloaded.Events)
}

func testDeleteDuringCleanup(t *testing.T, svc *Service, db *sql.DB, cleanupFirst bool) {
	ctx := summaryIntegrationContext(t)
	key := session.Key{AppName: "app", UserID: "user", SessionID: t.Name()}
	seedTrimIntegrationSession(t, ctx, svc, key, "A", "B")
	expireDeletionSession(t, ctx, svc, db, key)

	// Hold the first transaction's locks until the other transaction starts.
	locked, started := make(chan struct{}), make(chan struct{})
	first := controlledDeletionService(t, svc, deletionTxClient{beforeCommit: func() error {
		close(locked)
		select {
		case <-started:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}})
	second := controlledDeletionService(t, svc, deletionTxClient{afterBegin: func() { close(started) }})
	var res *DeleteConversationsResult
	var err error
	run := func(s *Service, cleanup bool) {
		if cleanup {
			s.cleanupExpiredSessions(ctx, time.Now())
			return
		}
		res, err = s.DeleteConversations(ctx, key, WithRequestIDs([]string{"B"}))
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(first, cleanupFirst)
	}()
	select {
	case <-locked:
		run(second, !cleanupFirst)
	case <-done:
		t.Fatal("first transaction did not reach commit")
	}
	<-done
	require.NoError(t, err)
	require.NotNil(t, res)
	if cleanupFirst {
		require.Empty(t, res.MatchedRequestIDs)
	} else {
		require.Equal(t, []string{"B"}, res.MatchedRequestIDs)
	}
	requireUndeletedRows(t, ctx, db, svc.tableSessionStates, key, 0)
	requireUndeletedRows(t, ctx, db, svc.tableSessionEvents, key, 0)
}
