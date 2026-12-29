//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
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
	"time"

	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/session"
	isummary "trpc.group/trpc-go/trpc-agent-go/session/internal/summary"
)

// CreateSessionSummary is the internal implementation that returns the summary.
func (s *Service) CreateSessionSummary(
	ctx context.Context,
	sess *session.Session,
	filterKey string,
	force bool,
) error {
	if !isummary.HasSummarizer(s.opts.summarizer) {
		return nil
	}

	if sess == nil {
		return session.ErrNilSession
	}

	key := session.Key{AppName: sess.AppName, UserID: sess.UserID, SessionID: sess.ID}
	if err := key.CheckSessionKey(); err != nil {
		return fmt.Errorf("check session key failed: %w", err)
	}
	if !isummary.NewSummaryDispatchPolicy(
		s.opts.summaryFilterAllowlist,
		s.opts.shouldCascadeFullSessionSummary(),
	).AllowsFilterKey(filterKey) {
		return nil
	}

	ctx, att := isummary.BeginAttempt(ctx, sess, filterKey)
	defer att.Report()

	var expectedGeneration []time.Time
	var checkpoint *summaryCheckpointGuard
	if summaryview.IsPreTailoring(ctx) {
		expected, ok := isummary.PreTailoringExpectedSummary(ctx)
		if !ok {
			att.Persisted(isummary.PersistStale)
			return nil
		}
		expectedGeneration = []time.Time{sess.CreatedAt}
		checkpoint = &summaryCheckpointGuard{prior: expected}
	}

	updated, err := isummary.SummarizeSession(ctx, s.opts.summarizer, sess, filterKey, force)
	att.Summarized(updated, err)
	if err != nil || !updated {
		return err
	}

	sess.SummariesMu.RLock()
	sum := sess.Summaries[filterKey]
	sess.SummariesMu.RUnlock()
	if sum == nil {
		att.Persisted(isummary.PersistNoSummary)
		return nil
	}

	summaryBytes, err := json.Marshal(sum)
	if err != nil {
		return att.RecordWrite(fmt.Errorf("marshal summary failed: %w", err))
	}
	result, err := s.upsertSessionSummaryWithCheckpoint(
		ctx,
		key,
		filterKey,
		summaryBytes,
		sum.UpdatedAt,
		checkpoint,
		expectedGeneration...,
	)
	if err != nil {
		// An empty active-session lock on the ordinary path proves only
		// that no active write target exists, not deletion or expiry.
		if checkpoint == nil && errors.Is(err, errSessionNotFound) {
			return att.RecordMissingActiveSession(err)
		}
		return att.RecordWrite(err)
	}
	att.Persisted(result)
	return nil
}

// upsertSessionSummary serializes summary persistence through the parent
// session row. This keeps writes correct for both the current four-column
// unique index and legacy schemas whose nullable deleted_at column does not
// prevent duplicate active summaries. It reports whether the write was
// applied or deliberately skipped as stale.
func (s *Service) upsertSessionSummary(
	ctx context.Context,
	key session.Key,
	filterKey string,
	summaryBytes []byte,
	updatedAt time.Time,
	expectedGeneration ...time.Time,
) (isummary.PersistResult, error) {
	return s.upsertSessionSummaryWithCheckpoint(ctx, key, filterKey, summaryBytes, updatedAt, nil, expectedGeneration...)
}

// A non-nil guard whose prior is nil expects that no active summary exists.
type summaryCheckpointGuard struct {
	prior *session.Summary
}

// Only the recovery worker proves prefix order before submitting a guarded
// write. After comparing its predecessor, reject replays of the same event.
func (g *summaryCheckpointGuard) advancesAtSameTime(raw []byte, at time.Time) bool {
	if g == nil || g.prior == nil {
		return false
	}
	old := g.prior.CutoffBoundary()
	var next struct {
		Boundary *session.SummaryBoundary `json:"boundary"`
	}
	return old != nil && old.LastEventID != "" && old.CutoffAt.Equal(at) &&
		json.Unmarshal(raw, &next) == nil && next.Boundary != nil && next.Boundary.CutoffAt.Equal(at) &&
		next.Boundary.LastEventID != "" && next.Boundary.LastEventID != old.LastEventID
}

func (s *Service) upsertSessionSummaryWithCheckpoint(
	ctx context.Context,
	key session.Key,
	filterKey string,
	summaryBytes []byte,
	updatedAt time.Time,
	checkpoint *summaryCheckpointGuard,
	expectedGeneration ...time.Time,
) (isummary.PersistResult, error) {
	result := isummary.PersistStored
	err := s.mysqlClient.Transaction(ctx, func(tx *sql.Tx) error {
		if err := s.lockActiveSessionForSummary(ctx, tx, key, expectedGeneration...); err != nil {
			if len(expectedGeneration) > 0 && errors.Is(err, errSessionNotFound) {
				result = isummary.PersistStale
				return nil
			}
			return err
		}

		var persistedUpdatedAt time.Time
		var exists bool
		protected := checkpoint != nil
		var err error
		if checkpoint != nil {
			var matches bool
			persistedUpdatedAt, exists, matches, err = s.checkSummaryCheckpointForUpdate(ctx, tx, key, filterKey, checkpoint.prior)
			if err == nil && !matches {
				result = isummary.PersistStale
				return nil
			}
		} else {
			persistedUpdatedAt, exists, protected, err = s.latestActiveSummaryUpdatedAtForUpdate(ctx, tx, key, filterKey)
		}
		if err != nil {
			return err
		}
		// Unprotected ordinary regeneration may still replace an equal cutoff.
		strict := protected || len(expectedGeneration) > 0
		if exists && (persistedUpdatedAt.After(updatedAt) ||
			(strict && persistedUpdatedAt.Equal(updatedAt) && !checkpoint.advancesAtSameTime(summaryBytes, updatedAt))) {
			result = isummary.PersistStale
			return nil
		}
		if protected {
			summaryBytes, err = markRecoveryProtected(summaryBytes)
			if err != nil {
				return err
			}
		}
		if exists {
			// Update every active copy so reads remain consistent while legacy
			// duplicate rows are being cleaned up online.
			_, err = tx.ExecContext(ctx,
				fmt.Sprintf(`UPDATE %s
					SET summary = ?, updated_at = ?, expires_at = NULL
					WHERE app_name = ? AND user_id = ? AND session_id = ? AND filter_key = ?
					AND deleted_at IS NULL`, s.tableSessionSummaries),
				string(summaryBytes), updatedAt,
				key.AppName, key.UserID, key.SessionID, filterKey)
			if err != nil {
				return fmt.Errorf("update active summaries failed: %w", err)
			}
			return nil
		}

		// Keep ON DUPLICATE KEY UPDATE for the current schema: when only a
		// soft-deleted row exists, its four-column unique key must be revived.
		// Legacy indexes do not conflict with that row and insert a new active
		// summary instead.
		_, err = tx.ExecContext(ctx,
			fmt.Sprintf(`INSERT INTO %s
					(app_name, user_id, session_id, filter_key, summary, updated_at, expires_at, deleted_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, NULL)
				ON DUPLICATE KEY UPDATE
					summary = VALUES(summary),
					updated_at = VALUES(updated_at),
					expires_at = VALUES(expires_at),
					deleted_at = NULL`, s.tableSessionSummaries),
			key.AppName, key.UserID, key.SessionID, filterKey,
			string(summaryBytes), updatedAt, nil)
		if err != nil {
			return fmt.Errorf("insert or revive summary failed: %w", err)
		}
		return nil
	})
	if err != nil {
		return isummary.PersistError, fmt.Errorf("upsert summary failed: %w", err)
	}
	return result, nil
}

func (s *Service) lockActiveSessionForSummary(
	ctx context.Context,
	tx *sql.Tx,
	key session.Key,
	expectedGeneration ...time.Time,
) error {
	fields := "id"
	guarded := len(expectedGeneration) > 0
	if guarded {
		fields += " , created_at"
	}
	rows, err := tx.QueryContext(ctx,
		fmt.Sprintf(`SELECT %s FROM %s
			WHERE app_name = ? AND user_id = ? AND session_id = ?
			AND deleted_at IS NULL
			FOR UPDATE`, fields, s.tableSessionStates),
		key.AppName, key.UserID, key.SessionID)
	if err != nil {
		return fmt.Errorf("lock session for summary failed: %w", err)
	}
	defer rows.Close()

	found := false
	for rows.Next() {
		var id int64
		var createdAt time.Time
		args := []any{&id}
		if guarded {
			args = append(args, &createdAt)
		}
		if err := rows.Scan(args...); err != nil {
			return fmt.Errorf("scan session lock row failed: %w", err)
		}
		if guarded && (expectedGeneration[0].IsZero() || !createdAt.Equal(expectedGeneration[0])) {
			continue
		}
		found = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate session lock rows failed: %w", err)
	}
	if !found {
		return errSessionNotFound
	}
	return nil
}

// The marker belongs to the stored branch checkpoint, not to the public
// summary payload. It survives later ordinary writes in the same session.
func markRecoveryProtected(raw []byte) ([]byte, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("decode summary for recovery protection: %w", err)
	}
	if payload == nil {
		return nil, errors.New("missing summary for recovery protection")
	}
	payload["pre_tailoring_protected"] = json.RawMessage("true")
	return json.Marshal(payload)
}

func (s *Service) latestActiveSummaryUpdatedAtForUpdate(
	ctx context.Context,
	tx *sql.Tx,
	key session.Key,
	filterKey string,
) (time.Time, bool, bool, error) {
	var updatedAt time.Time
	var protectedCutoff sql.NullString
	err := tx.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT updated_at,
			IF(JSON_VALID(summary), IF(JSON_UNQUOTE(JSON_EXTRACT(summary, '$.pre_tailoring_protected')) = 'true',
				COALESCE(JSON_UNQUOTE(JSON_EXTRACT(summary, '$.updated_at')), ''), NULL), NULL)
			FROM %s
			WHERE app_name = ? AND user_id = ? AND session_id = ? AND filter_key = ?
			AND deleted_at IS NULL
			ORDER BY updated_at DESC, id DESC
			LIMIT 1
			FOR UPDATE`, s.tableSessionSummaries),
		key.AppName, key.UserID, key.SessionID, filterKey).Scan(&updatedAt, &protectedCutoff)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, false, nil
	}
	if err != nil {
		return time.Time{}, false, false, fmt.Errorf("lock active summaries failed: %w", err)
	}
	if !protectedCutoff.Valid {
		return updatedAt, true, false, nil
	}
	// The SQL timestamp column may have rounded off sub-microsecond
	// precision. A protected comparison uses the original stored cutoff.
	precise, err := time.Parse(time.RFC3339Nano, protectedCutoff.String)
	if err != nil {
		return time.Time{}, false, false, fmt.Errorf("decode recovery-protected summary cutoff: %w", err)
	}
	return precise, true, true, nil
}

// checkSummaryCheckpointForUpdate reads the same most recent active row as
// the ordinary path, including its payload only for a guarded async write.
func (s *Service) checkSummaryCheckpointForUpdate(
	ctx context.Context, tx *sql.Tx, key session.Key, filterKey string, expected *session.Summary,
) (updatedAt time.Time, exists bool, matches bool, err error) {
	var raw []byte
	err = tx.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT updated_at, summary FROM %s
			WHERE app_name = ? AND user_id = ? AND session_id = ? AND filter_key = ?
			AND deleted_at IS NULL
			ORDER BY updated_at DESC, id DESC
			LIMIT 1
			FOR UPDATE`, s.tableSessionSummaries),
		key.AppName, key.UserID, key.SessionID, filterKey,
	).Scan(&updatedAt, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, expected == nil, nil
	}
	if err != nil {
		return time.Time{}, false, false, fmt.Errorf("lock active summary checkpoint failed: %w", err)
	}
	if expected == nil {
		return updatedAt, true, false, nil
	}
	var actual *session.Summary
	if err := json.Unmarshal(raw, &actual); err != nil || actual == nil {
		return updatedAt, true, false, nil
	}
	if actual.Summary != expected.Summary || !actual.UpdatedAt.Equal(expected.UpdatedAt) ||
		!slices.Equal(actual.Topics, expected.Topics) || !slices.Equal(actual.VideoRefs, expected.VideoRefs) {
		return updatedAt, true, false, nil
	}
	// For a matching guarded predecessor, use its full stored precision
	// rather than the potentially rounded MySQL column.
	if !actual.UpdatedAt.IsZero() {
		updatedAt = actual.UpdatedAt
	}
	actualBoundary, expectedBoundary := actual.CutoffBoundary(), expected.CutoffBoundary()
	if actualBoundary == nil || expectedBoundary == nil {
		return updatedAt, true, actualBoundary == nil && expectedBoundary == nil, nil
	}
	return updatedAt, true, actualBoundary.Version == expectedBoundary.Version &&
		actualBoundary.FilterKey == expectedBoundary.FilterKey &&
		actualBoundary.LastEventID == expectedBoundary.LastEventID &&
		actualBoundary.CutoffAt.Equal(expectedBoundary.CutoffAt), nil
}

// EnqueueSummaryJob enqueues a summary job for asynchronous processing.
func (s *Service) EnqueueSummaryJob(ctx context.Context, sess *session.Session, filterKey string, force bool) error {
	if !isummary.HasSummarizer(s.opts.summarizer) {
		return nil
	}

	if sess == nil {
		return session.ErrNilSession
	}

	key := session.Key{AppName: sess.AppName, UserID: sess.UserID, SessionID: sess.ID}
	if err := key.CheckSessionKey(); err != nil {
		return fmt.Errorf("check session key failed: %w", err)
	}

	if s.asyncWorker != nil {
		return s.asyncWorker.EnqueueJob(ctx, sess, filterKey, force)
	}
	// Fallback to synchronous processing with the same detached context that
	// async workers use.
	return isummary.CreateSessionSummaryWithCascade(
		isummary.DetachContext(ctx),
		sess,
		filterKey,
		force,
		isummary.NewSummaryDispatchPolicy(
			s.opts.summaryFilterAllowlist,
			s.opts.shouldCascadeFullSessionSummary(),
		),
		s.CreateSessionSummary,
	)
}

// GetSessionSummaryText gets the summary text for a session.
// When no options are provided, returns the full-session summary (SummaryFilterKeyAllContents).
// Use session.WithSummaryFilterKey to specify a different filter key.
func (s *Service) GetSessionSummaryText(
	ctx context.Context,
	sess *session.Session,
	opts ...session.SummaryOption,
) (string, bool) {
	// Check session validity.
	if sess == nil {
		return "", false
	}

	key := session.Key{AppName: sess.AppName, UserID: sess.UserID, SessionID: sess.ID}
	if err := key.CheckSessionKey(); err != nil {
		return "", false
	}

	// Try in-memory summaries first.
	if text, ok := isummary.GetSummaryTextFromSession(sess, opts...); ok {
		return text, true
	}

	// Query database with specified filterKey.
	filterKey := isummary.GetFilterKeyFromOptions(opts...)

	var summaryText string
	err := s.mysqlClient.Query(ctx, func(rows *sql.Rows) error {
		// rows.Next() is already called by the Query loop.
		var summaryBytes []byte
		if err := rows.Scan(&summaryBytes); err != nil {
			return err
		}
		var sum session.Summary
		if err := json.Unmarshal(summaryBytes, &sum); err != nil {
			return fmt.Errorf("unmarshal summary failed: %w", err)
		}
		summaryText = sum.Summary
		return nil
	}, fmt.Sprintf(`SELECT summary FROM %s
		WHERE app_name = ? AND user_id = ? AND session_id = ? AND filter_key = ?
		AND (expires_at IS NULL OR expires_at > ?)
		AND updated_at >= ?
		AND deleted_at IS NULL
		ORDER BY updated_at DESC, id DESC
		LIMIT 1`, s.tableSessionSummaries),
		key.AppName, key.UserID, key.SessionID, filterKey, time.Now(), sess.CreatedAt)

	if err != nil {
		return "", false
	}

	if summaryText != "" {
		return summaryText, true
	}

	// If requested filterKey not found, try fallback to full-session summary.
	if filterKey != session.SummaryFilterKeyAllContents {
		err = s.mysqlClient.Query(ctx, func(rows *sql.Rows) error {
			// rows.Next() is already called by the Query loop.
			var summaryBytes []byte
			if err := rows.Scan(&summaryBytes); err != nil {
				return err
			}
			var sum session.Summary
			if err := json.Unmarshal(summaryBytes, &sum); err != nil {
				return fmt.Errorf("unmarshal summary failed: %w", err)
			}
			summaryText = sum.Summary
			return nil
		}, fmt.Sprintf(`SELECT summary FROM %s
			WHERE app_name = ? AND user_id = ? AND session_id = ? AND filter_key = ?
			AND (expires_at IS NULL OR expires_at > ?)
			AND updated_at >= ?
			AND deleted_at IS NULL
			ORDER BY updated_at DESC, id DESC
			LIMIT 1`, s.tableSessionSummaries),
			key.AppName, key.UserID, key.SessionID, session.SummaryFilterKeyAllContents, time.Now(), sess.CreatedAt)

		if err == nil && summaryText != "" {
			return summaryText, true
		}
	}

	return "", false
}
