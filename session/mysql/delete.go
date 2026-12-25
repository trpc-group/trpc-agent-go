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

// Return JSON bytes without character_set_results conversion. A lossy
// conversion can collapse distinct request IDs before Go compares them.
const lockConversationRequestIDsSQL = `SELECT id, JSON_TYPE(event), CAST(JSON_EXTRACT(event, '$.requestID') AS BINARY)` +
	lockConversationEventsFromSQL

// ErrCommitUnknown indicates that the last transaction callback returned nil
// but the storage client returned an error. DeleteConversations cannot tell
// whether the transaction committed. Check with errors.Is before retrying.
//
// A custom client may roll back a successful callback and fail to begin its
// next attempt. The service cannot observe that rollback and reports the same
// uncertainty. The returned error also wraps the storage error.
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
// undeleted events independently of read limits and hooks. An expired session
// remains eligible until cleanup or recreation. Deletion does not renew it.
// Missing or deleted sessions and unmatched IDs contribute no matches. Success
// returns a non-nil result. Invalid keys or options, missing WithRequestIDs,
// duplicate session rows and storage failures return a nil result and an error.
//
// Only the exact top-level JSON field "requestID" identifies a request.
// Missing or null IDs are ignored. A non-string, non-null ID or a non-object,
// non-null event aborts the entire operation.
//
// Session state, tracks, timestamps, TTLs and loaded sessions are unchanged.
// Existing and in-flight summaries can still expose deleted information.
// Wait for all target events to persist and avoid reusing request IDs. Later
// writes can add events again. If errors.Is(err, ErrCommitUnknown), verify the
// outcome or retry with the same key and IDs in the same session lifecycle.
// An empty result does not establish whether a previous attempt committed.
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
	// Targets are read-only and shared by all attempts.
	targets := make(map[string]struct{}, len(opt.requestIDs))
	for _, id := range opt.requestIDs {
		if strings.TrimSpace(id) == "" {
			return nil, errors.New("delete conversations: blank request ID")
		}
		targets[id] = struct{}{}
	}

	// The storage client owns Commit. A failure after a successful callback
	// cannot be assumed to have rolled back the deletion.
	var candidate map[string]struct{}
	err := s.mysqlClient.Transaction(ctx, func(tx *sql.Tx) error {
		// A storage client may retry after a confirmed rollback. Even an
		// absent session or an error must supersede the prior attempt.
		candidate = nil
		matched := make(map[string]struct{})
		createdAt, found, err := s.lockSessionForDeletion(ctx, tx, key)
		if err != nil {
			return err
		}
		if found {
			ids, err := s.matchConversationEvents(ctx, tx, key, createdAt, targets, matched)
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
		// A non-nil candidate marks a successful callback, including no hits.
		candidate = matched
		return nil
	})
	if err != nil {
		if candidate != nil {
			return nil, fmt.Errorf("delete conversations: %w: %w", ErrCommitUnknown, err)
		}
		return nil, fmt.Errorf("delete conversations: %w", err)
	}

	result := &DeleteConversationsResult{MatchedRequestIDs: []string{}}
	for _, id := range opt.requestIDs {
		if _, ok := candidate[id]; ok {
			result.MatchedRequestIDs = append(result.MatchedRequestIDs, id)
			delete(candidate, id)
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
	if !rows.Next() {
		return time.Time{}, false, rows.Err()
	}
	// Ignore the expiry column shared with TrimConversations. AppendEvent can
	// renew this row without changing the creation time that bounds its history.
	if err := rows.Scan(&createdAt, new(sql.NullTime)); err != nil {
		return time.Time{}, false, fmt.Errorf("scan session: %w", err)
	}
	// A nullable deleted_at in the unique index permits duplicate active keys.
	if rows.Next() {
		return time.Time{}, false, errors.New("multiple undeleted session rows")
	}
	if err := rows.Err(); err != nil {
		return time.Time{}, false, fmt.Errorf("iterate session rows: %w", err)
	}
	return createdAt, true, nil
}

func (s *Service) matchConversationEvents(
	ctx context.Context, tx *sql.Tx, key session.Key, createdAt time.Time, targets, matched map[string]struct{},
) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(lockConversationRequestIDsSQL, s.tableSessionEvents),
		key.AppName, key.UserID, key.SessionID, createdAt)
	if err != nil {
		return nil, fmt.Errorf("lock events: %w", err)
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		var rootType string
		var raw sql.RawBytes
		if err := rows.Scan(&id, &rootType, &raw); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		if rootType == "NULL" {
			continue
		}
		if rootType != "OBJECT" {
			return nil, fmt.Errorf("invalid event %d type: %s", id, rootType)
		}
		// A missing path yields SQL NULL. JSON null and the string "null"
		// remain distinct because JSON_EXTRACT preserves JSON types.
		if raw == nil || string(raw) == "null" {
			continue
		}
		var requestID string
		if err := json.Unmarshal(raw, &requestID); err != nil {
			return nil, fmt.Errorf("decode request ID for event %d: %w", id, err)
		}
		if _, ok := targets[requestID]; ok {
			matched[requestID] = struct{}{}
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate events: %w", err)
	}
	return ids, nil
}
