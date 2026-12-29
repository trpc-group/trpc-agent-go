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

	roleFilter := makeRoleFilter(req.Roles)
	roleNames := compactRoles(req.Roles)

	anchor, err := s.loadWindowAnchor(
		ctx,
		req.Key,
		anchorEventID,
		roleNames,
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
		roleNames,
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
		roleNames,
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
	roles []string,
	roleFilter map[model.Role]struct{},
) (*persistedWindowEntry, error) {
	baseQuery := fmt.Sprintf(
		`SELECT se.id, se.event, se.created_at
		FROM %s se
		WHERE se.app_name = $1 AND se.user_id = $2
		AND se.session_id = $3
		AND se.deleted_at IS NULL
		AND (se.expires_at IS NULL OR se.expires_at > $5)
		AND se.event->>'id' = $4`,
		s.tableSessionEvents,
	)
	baseArgs := []any{
		key.AppName, key.UserID, key.SessionID,
		anchorEventID, time.Now(),
	}
	query, args := baseQuery+` AND se.content_text <> ''`, baseArgs
	if len(roles) > 0 {
		query += ` AND se.role = ANY($6::varchar[])`
		args = append(args, roles)
	}
	query += ` ORDER BY se.created_at ASC, se.id ASC`
	anchor, err := s.queryWindowAnchor(ctx, query, args, roleFilter, false)
	if err != nil || anchor != nil {
		return anchor, err
	}

	// Older parallel results can lack an index when the first result
	// was empty. Only the requested tool event may fill that gap.
	if len(roleFilter) > 0 {
		if _, ok := roleFilter[model.RoleTool]; !ok {
			return nil, nil
		}
		roleFilter = map[model.Role]struct{}{model.RoleTool: {}}
	}
	query = baseQuery + ` AND se.event->'choices'->1 IS NOT NULL
		ORDER BY se.created_at ASC, se.id ASC`
	return s.queryWindowAnchor(ctx, query, baseArgs, roleFilter, true)
}

func (s *Service) queryWindowAnchor(
	ctx context.Context,
	query string,
	args []any,
	roleFilter map[model.Role]struct{},
	parallelOnly bool,
) (*persistedWindowEntry, error) {
	var anchor *persistedWindowEntry
	var filtered bool
	scan := func(rows *sql.Rows) error {
		for rows.Next() {
			var (
				rowID      int64
				eventBytes []byte
				createdAt  time.Time
			)
			if err := rows.Scan(&rowID, &eventBytes, &createdAt); err != nil {
				return fmt.Errorf("scan event window anchor row: %w", err)
			}

			entry, ok, err := decodeWindowEntry(eventBytes, createdAt, roleFilter)
			if err != nil {
				return err
			}
			if !ok {
				filtered = true
				continue
			}
			if parallelOnly {
				if !hasParallelToolResults(&entry.Event) {
					continue
				}
				// An unfiltered ownership check may also read a caption
				// attached to an otherwise empty tool result.
				if len(roleFilter) == 0 && !sessionwindow.EventAllowed(&entry.Event, nil) {
					continue
				}
			}
			anchor = &persistedWindowEntry{rowID: rowID, entry: entry}
			break
		}
		return nil
	}

	// Only a filtered first row can hide a later indexed event with the same ID.
	if !parallelOnly {
		if err := s.pgClient.Query(ctx, scan, query+" LIMIT 1", args...); err != nil {
			return nil, err
		}
		if !filtered {
			return anchor, nil
		}
	}
	if err := s.pgClient.Query(ctx, scan, query, args...); err != nil {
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
	roles []string,
	roleFilter map[model.Role]struct{},
	before bool,
) ([]session.EventWindowEntry, error) {
	if limit <= 0 {
		return nil, nil
	}

	comparator := `((se.created_at < $4) OR (se.created_at = $4 AND se.id < $5))`
	orderBy := `ORDER BY se.created_at DESC, se.id DESC`
	if !before {
		comparator = `((se.created_at > $4) OR (se.created_at = $4 AND se.id > $5))`
		orderBy = `ORDER BY se.created_at ASC, se.id ASC`
	}

	// A session ID can be reused between reads. Only load neighbors
	// while the original anchor row is still visible.
	query := fmt.Sprintf(
		`SELECT se.event, se.created_at
		FROM %s se
		WHERE se.app_name = $1 AND se.user_id = $2
		AND se.session_id = $3
		AND se.deleted_at IS NULL
		AND (se.expires_at IS NULL OR se.expires_at > $6)
		AND se.content_text <> ''
		AND EXISTS (
			SELECT 1 FROM %s anchor
			WHERE anchor.id = $5 AND anchor.deleted_at IS NULL
		)
		AND %s`,
		s.tableSessionEvents,
		s.tableSessionEvents,
		comparator,
	)

	args := []any{
		key.AppName, key.UserID, key.SessionID,
		anchorCreatedAt, anchorRowID, time.Now(),
	}
	if len(roles) > 0 {
		query += fmt.Sprintf(
			` AND se.role = ANY($%d::varchar[])`,
			len(args)+1,
		)
		args = append(args, roles)
	}
	query += fmt.Sprintf(" %s LIMIT %d", orderBy, limit)

	entries := make([]session.EventWindowEntry, 0, limit)
	err := s.pgClient.Query(
		ctx,
		func(rows *sql.Rows) error {
			for rows.Next() {
				var (
					eventBytes []byte
					createdAt  time.Time
				)
				if err := rows.Scan(&eventBytes, &createdAt); err != nil {
					return fmt.Errorf("scan event window row: %w", err)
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
					continue
				}

				entries = append(entries, entry)
			}
			return nil
		},
		query,
		args...,
	)
	if err != nil {
		return nil, err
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
	if !eventAllowedInWindow(&evt, roleFilter) {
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

func makeRoleFilter(
	roles []model.Role,
) map[model.Role]struct{} {
	if len(roles) == 0 {
		return nil
	}
	filter := make(map[model.Role]struct{}, len(roles))
	for _, role := range roles {
		role = model.Role(strings.TrimSpace(string(role)))
		if role == "" {
			continue
		}
		filter[role] = struct{}{}
	}
	if len(filter) == 0 {
		return nil
	}
	return filter
}

func eventAllowedInWindow(
	evt *event.Event,
	roleFilter map[model.Role]struct{},
) bool {
	if len(roleFilter) == 0 {
		return true
	}
	if _, tool := roleFilter[model.RoleTool]; tool {
		return sessionwindow.EventAllowed(evt, roleFilter)
	}
	// Mixed events may be indexed under their first user or assistant
	// message. Preserve that match for non-tool role filters.
	if hasParallelToolResults(evt) {
		resp := *evt.Response
		resp.Choices = resp.Choices[:1]
		evt = &event.Event{Response: &resp}
	}
	_, role, ok := extractWindowEventText(evt)
	if !ok {
		return false
	}
	_, ok = roleFilter[role]
	return ok
}

func extractWindowEventText(
	evt *event.Event,
) (string, model.Role, bool) {
	return sessionwindow.ExtractEventText(evt)
}
