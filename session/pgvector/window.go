//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package pgvector

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessionwindow "trpc.group/trpc-go/trpc-agent-go/session/internal/window"
)

var _ session.WindowService = (*Service)(nil)

type persistedWindowEntry struct {
	rowID int64
	entry session.EventWindowEntry
}

// GetEventWindow loads a small ordered event window around one anchor event.
func (s *Service) GetEventWindow(
	ctx context.Context,
	req session.EventWindowRequest,
) (*session.EventWindow, error) {
	if err := req.Key.CheckSessionKey(); err != nil {
		return nil, err
	}

	anchorEventID := strings.TrimSpace(req.AnchorEventID)
	if anchorEventID == "" {
		return nil, fmt.Errorf("anchor event id is required")
	}
	if req.Before < 0 || req.After < 0 {
		return nil, fmt.Errorf(
			"event window requires before >= 0 and after >= 0",
		)
	}

	roleFilter := sessionwindow.MakeRoleFilter(req.Roles)

	anchor, err := s.loadWindowAnchor(
		ctx,
		req.Key,
		anchorEventID,
		roleFilter,
	)
	if err != nil {
		return nil, fmt.Errorf("load event window: %w", err)
	}
	if anchor == nil {
		return nil, fmt.Errorf(
			"%w: %s",
			session.ErrEventWindowAnchorNotFound,
			anchorEventID,
		)
	}

	beforeEntries, err := s.loadWindowNeighbors(
		ctx,
		req.Key,
		anchor.entry.CreatedAt,
		anchor.rowID,
		req.Before,
		roleFilter,
		true,
	)
	if err != nil {
		return nil, fmt.Errorf("load event window: %w", err)
	}
	afterEntries, err := s.loadWindowNeighbors(
		ctx,
		req.Key,
		anchor.entry.CreatedAt,
		anchor.rowID,
		req.After,
		roleFilter,
		false,
	)
	if err != nil {
		return nil, fmt.Errorf("load event window: %w", err)
	}
	reverseWindowEntries(beforeEntries)

	entries := make([]session.EventWindowEntry, 0, len(beforeEntries)+1+len(afterEntries))
	entries = append(entries, beforeEntries...)
	entries = append(entries, anchor.entry)
	entries = append(entries, afterEntries...)

	return &session.EventWindow{
		SessionKey:    req.Key,
		AnchorEventID: anchorEventID,
		Entries:       entries,
	}, nil
}

func (s *Service) loadWindowAnchor(
	ctx context.Context,
	key session.Key,
	anchorEventID string,
	roleFilter map[model.Role]struct{},
) (*persistedWindowEntry, error) {
	query := fmt.Sprintf(
		`SELECT se.id, se.event, se.created_at
		FROM %s se
		WHERE se.app_name = $1 AND se.user_id = $2
		AND se.session_id = $3
		AND se.deleted_at IS NULL
		AND (se.expires_at IS NULL OR se.expires_at > $5)
		AND se.event->>'id' = $4
		ORDER BY se.created_at ASC, se.id ASC LIMIT 1`,
		s.tableSessionEvents,
	)

	// Indexing can be pending, skipped or incomplete on older rows. Resolve
	// the exact event first, then apply the requested roles to its payload.
	var anchor *persistedWindowEntry
	err := s.pgClient.Query(
		ctx,
		func(rows *sql.Rows) error {
			if !rows.Next() {
				return nil
			}

			var (
				rowID      int64
				eventBytes []byte
				createdAt  time.Time
			)
			if err := rows.Scan(&rowID, &eventBytes, &createdAt); err != nil {
				return fmt.Errorf("scan event window anchor row: %w", err)
			}

			entry, ok, err := decodeWindowEntry(
				eventBytes,
				createdAt,
				roleFilter,
			)
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}

			anchor = &persistedWindowEntry{
				rowID: rowID,
				entry: entry,
			}
			return nil
		},
		query,
		key.AppName, key.UserID, key.SessionID, anchorEventID, time.Now(),
	)
	if err != nil {
		return nil, err
	}
	return anchor, nil
}

func (s *Service) loadWindowNeighbors(
	ctx context.Context,
	key session.Key,
	anchorCreatedAt time.Time,
	anchorRowID int64,
	limit int,
	roleFilter map[model.Role]struct{},
	before bool,
) ([]session.EventWindowEntry, error) {
	if limit <= 0 {
		return nil, nil
	}

	comparator, order := ">", "ASC"
	if before {
		comparator, order = "<", "DESC"
	}
	query := fmt.Sprintf(
		`SELECT se.id, se.event, se.created_at
		FROM %s se
		WHERE se.app_name = $1 AND se.user_id = $2
		AND se.session_id = $3
		AND se.deleted_at IS NULL
		AND (se.expires_at IS NULL OR se.expires_at > $6)
		AND (se.created_at, se.id) %s ($4, $5)
		ORDER BY se.created_at %s, se.id %s LIMIT $7`,
		s.tableSessionEvents, comparator, order, order,
	)

	// A filtered row advances the cursor without using up a window slot.
	// Prefetch a small first page to absorb nearby filtered rows, then scan
	// ahead in bounded pages.
	const (
		minPageSize = 8
		batchSize   = 64
	)
	pageSize := min(max(limit, minPageSize), batchSize)
	entries := make([]session.EventWindowEntry, 0, limit)
	cursorTime, cursorID := anchorCreatedAt, anchorRowID
	now := time.Now()
	for len(entries) < limit {
		read := 0
		err := s.pgClient.Query(ctx, func(rows *sql.Rows) error {
			for len(entries) < limit && rows.Next() {
				var eventBytes []byte
				if err := rows.Scan(&cursorID, &eventBytes, &cursorTime); err != nil {
					return fmt.Errorf("scan event window row: %w", err)
				}
				read++
				entry, ok, err := decodeWindowEntry(eventBytes, cursorTime, roleFilter)
				if err != nil {
					return err
				}
				if ok {
					entries = append(entries, entry)
				}
			}
			return nil
		}, query, key.AppName, key.UserID, key.SessionID, cursorTime, cursorID, now, pageSize)
		if err != nil {
			return nil, err
		}
		if read < pageSize {
			break
		}
		pageSize = batchSize
	}
	return entries, nil
}

func decodeWindowEntry(
	eventBytes []byte,
	createdAt time.Time,
	roleFilter map[model.Role]struct{},
) (session.EventWindowEntry, bool, error) {
	var evt event.Event
	if err := json.Unmarshal(eventBytes, &evt); err != nil {
		return session.EventWindowEntry{}, false, fmt.Errorf(
			"unmarshal event window row: %w",
			err,
		)
	}
	if !sessionwindow.EventAllowed(&evt, roleFilter) {
		return session.EventWindowEntry{}, false, nil
	}
	return session.EventWindowEntry{
		Event:     evt,
		CreatedAt: createdAt,
	}, true, nil
}

func reverseWindowEntries(entries []session.EventWindowEntry) {
	for left, right := 0, len(entries)-1; left < right; left, right = left+1, right-1 {
		entries[left], entries[right] = entries[right], entries[left]
	}
}
