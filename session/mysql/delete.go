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
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/session"
)

// ErrCommitUnknown indicates that DeleteConversations finished its transaction
// body but could not confirm the commit. Check with errors.Is before retrying.
var ErrCommitUnknown = errors.New("mysql: transaction commit outcome unknown")

type deleteConversationOptions struct {
	requestIDs []string
}

// DeleteConversationOption configures DeleteConversations.
type DeleteConversationOption func(*deleteConversationOptions)

// WithRequestIDs selects all persisted events whose RequestID exactly matches
// one of the supplied strings. It copies the slice. Only the last WithRequestIDs
// applies and it must contain at least one ID. Empty or whitespace-only IDs
// are invalid. Other IDs are matched without trimming or case folding.
func WithRequestIDs(requestIDs []string) DeleteConversationOption {
	ids := slices.Clone(requestIDs)
	return func(o *deleteConversationOptions) {
		o.requestIDs = ids
	}
}

// DeleteConversationsResult reports which requests had events removed by a committed call.
type DeleteConversationsResult struct {
	// MatchedRequestIDs contains each matching ID once, ordered by its first
	// occurrence in the effective input. It is empty when no events matched.
	MatchedRequestIDs []string
}

// DeleteConversations deletes persisted events selected by WithRequestIDs in
// one transaction, honoring WithSoftDelete. It scans the current session's
// active events independently of read limits and hooks. Missing, deleted or
// expired sessions and unmatched IDs contribute no matches. Success always
// returns a non-nil result. Invalid keys or options, missing WithRequestIDs,
// duplicate session rows and storage failures return a nil result and an error.
//
// Session state, tracks, timestamps, TTLs and loaded sessions are unchanged.
// Existing and in-flight summaries can still expose deleted information.
// Wait for all target events to persist and avoid reusing request IDs. Later
// writes can add events again. If errors.Is(err, ErrCommitUnknown), verify the
// outcome or retry with the same key and IDs under those conditions.
func (s *Service) DeleteConversations(
	ctx context.Context,
	key session.Key,
	options ...DeleteConversationOption,
) (*DeleteConversationsResult, error) {
	if err := key.CheckSessionKey(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var opt deleteConversationOptions
	for _, option := range options {
		if option == nil {
			return nil, errors.New("delete conversations: nil option")
		}
		option(&opt)
	}
	if len(opt.requestIDs) == 0 {
		return nil, errors.New("delete conversations: request IDs required")
	}
	// The map deduplicates targets and records which ones matched the scan.
	targets := make(map[string]bool, len(opt.requestIDs))
	for _, id := range opt.requestIDs {
		if strings.TrimSpace(id) == "" {
			return nil, errors.New("delete conversations: blank request ID")
		}
		targets[id] = false
	}

	// The storage client owns Commit. A failure after a successful callback
	// cannot be assumed to have rolled back the deletion.
	var readyToCommit bool
	err := s.mysqlClient.Transaction(ctx, func(tx *sql.Tx) error {
		createdAt, active, err := s.lockSessionForDeletion(ctx, tx, key)
		if err != nil {
			return err
		}
		if active {
			ids, err := s.matchConversationEvents(ctx, tx, key, createdAt, targets)
			if err != nil {
				return err
			}
			if err := s.deleteConversationEvents(ctx, tx, key, ids, true); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		readyToCommit = true
		return nil
	})
	if err != nil {
		if readyToCommit {
			return nil, fmt.Errorf("delete conversations: %w: %w", ErrCommitUnknown, err)
		}
		return nil, fmt.Errorf("delete conversations: %w", err)
	}

	result := &DeleteConversationsResult{MatchedRequestIDs: []string{}}
	for _, id := range opt.requestIDs {
		if targets[id] {
			result.MatchedRequestIDs = append(result.MatchedRequestIDs, id)
			delete(targets, id)
		}
	}
	return result, nil
}

func (s *Service) lockSessionForDeletion(
	ctx context.Context, tx *sql.Tx, key session.Key,
) (time.Time, bool, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(lockConversationSessionSQL, s.tableSessionStates),
		key.AppName, key.UserID, key.SessionID)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("lock session: %w", err)
	}
	defer rows.Close()
	var createdAt time.Time
	var expiresAt sql.NullTime
	if !rows.Next() {
		return time.Time{}, false, rows.Err()
	}
	if err := rows.Scan(&createdAt, &expiresAt); err != nil {
		return time.Time{}, false, fmt.Errorf("scan session: %w", err)
	}
	// A nullable deleted_at in the unique index permits duplicate active keys.
	if rows.Next() {
		return time.Time{}, false, errors.New("multiple undeleted session rows")
	}
	if err := rows.Err(); err != nil {
		return time.Time{}, false, fmt.Errorf("iterate session rows: %w", err)
	}
	return createdAt, !expiresAt.Valid || expiresAt.Time.After(time.Now()), nil
}

func (s *Service) matchConversationEvents(
	ctx context.Context, tx *sql.Tx, key session.Key, createdAt time.Time, targets map[string]bool,
) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(lockConversationEventsSQL, s.tableSessionEvents),
		key.AppName, key.UserID, key.SessionID, createdAt)
	if err != nil {
		return nil, fmt.Errorf("lock events: %w", err)
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		var payload sql.RawBytes
		if err := rows.Scan(&id, &payload); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		var evt struct {
			RequestID string `json:"requestID"`
		}
		if err := json.Unmarshal(payload, &evt); err != nil {
			return nil, fmt.Errorf("decode event %d: %w", id, err)
		}
		if _, ok := targets[evt.RequestID]; ok {
			targets[evt.RequestID] = true
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate events: %w", err)
	}
	return ids, nil
}
