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
	"encoding/json"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestGetEventWindow_InvalidRequest(t *testing.T) {
	s, _, db := newTestService(t, nil)
	defer db.Close()

	_, err := s.GetEventWindow(
		context.Background(),
		session.EventWindowRequest{
			Key:           session.Key{AppName: "app", UserID: "user"},
			AnchorEventID: "evt-1",
		},
	)
	require.Error(t, err)

	_, err = s.GetEventWindow(
		context.Background(),
		session.EventWindowRequest{
			Key: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
		},
	)
	require.Error(t, err)

	_, err = s.GetEventWindow(
		context.Background(),
		session.EventWindowRequest{
			Key: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			AnchorEventID: "evt-1",
			Before:        -1,
		},
	)
	require.Error(t, err)
}

func TestGetEventWindow_Success(t *testing.T) {
	s, mock, db := newTestServiceWithSliceSupport(t, nil)
	defer db.Close()

	makeEventBytes := func(
		id string,
		role model.Role,
		content string,
	) []byte {
		evt := event.Event{
			ID: id,
			Response: &model.Response{
				Choices: []model.Choice{
					{
						Message: model.Message{
							Role:    role,
							Content: content,
						},
					},
				},
			},
		}
		b, err := json.Marshal(evt)
		require.NoError(t, err)
		return b
	}

	base := time.Date(2025, 4, 7, 9, 0, 0, 0, time.UTC)
	anchorRows := sqlmock.NewRows(
		[]string{"id", "event", "created_at"},
	).AddRow(
		int64(22),
		makeEventBytes("evt-2", model.RoleAssistant, "second"),
		base.Add(2*time.Minute),
	)
	beforeRows := sqlmock.NewRows(
		[]string{"event", "created_at"},
	).AddRow(
		makeEventBytes("evt-1", model.RoleUser, "first"),
		base,
	)
	afterRows := sqlmock.NewRows(
		[]string{"event", "created_at"},
	).AddRow(
		makeEventBytes("evt-3", model.RoleUser, "third"),
		base.Add(3*time.Minute),
	)

	mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", "evt-2", timeArg{}, []string{"user", "assistant"}).
		WillReturnRows(anchorRows)
	mock.ExpectQuery(`SELECT se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", base.Add(2*time.Minute), int64(22), timeArg{}, []string{"user", "assistant"}).
		WillReturnRows(beforeRows)
	mock.ExpectQuery(`SELECT se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", base.Add(2*time.Minute), int64(22), timeArg{}, []string{"user", "assistant"}).
		WillReturnRows(afterRows)

	window, err := s.GetEventWindow(
		context.Background(),
		session.EventWindowRequest{
			Key: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			AnchorEventID: "evt-2",
			Before:        1,
			After:         1,
			Roles: []model.Role{
				model.RoleUser,
				model.RoleAssistant,
			},
		},
	)
	require.NoError(t, err)
	require.NotNil(t, window)
	require.Len(t, window.Entries, 3)
	assert.Equal(t, "evt-1", window.Entries[0].Event.ID)
	assert.Equal(t, "evt-2", window.Entries[1].Event.ID)
	assert.Equal(t, "evt-3", window.Entries[2].Event.ID)
	assert.Equal(t, base.Add(2*time.Minute), window.Entries[1].CreatedAt)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGetEventWindow_AnchorNotFound(t *testing.T) {
	s, mock, db := newTestServiceWithSliceSupport(t, nil)
	defer db.Close()

	rows := sqlmock.NewRows(
		[]string{"id", "event", "created_at"},
	)

	mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", "evt-tool", timeArg{}, []string{"user", "assistant"}).
		WillReturnRows(rows)

	_, err := s.GetEventWindow(
		context.Background(),
		session.EventWindowRequest{
			Key: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			AnchorEventID: "evt-tool",
			Before:        1,
			After:         1,
			Roles: []model.Role{
				model.RoleUser,
				model.RoleAssistant,
			},
		},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "anchor event not found")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGetEventWindow_IncludesToolResultsWhenRequested(t *testing.T) {
	s, mock, db := newTestServiceWithSliceSupport(t, nil)
	defer db.Close()

	makeEventBytes := func(id string, role model.Role, content string) []byte {
		evt := event.Event{
			ID: id,
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    role,
						Content: content,
					},
				}},
			},
		}
		b, err := json.Marshal(evt)
		require.NoError(t, err)
		return b
	}

	makeToolEventBytes := func(id string) []byte {
		evt := event.Event{
			ID: id,
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-1",
						ToolName: "db_query",
						Content:  "row_count=42",
					},
				}},
			},
		}
		b, err := json.Marshal(evt)
		require.NoError(t, err)
		return b
	}

	base := time.Date(2025, 4, 7, 9, 0, 0, 0, time.UTC)
	anchorRows := sqlmock.NewRows(
		[]string{"id", "event", "created_at"},
	).AddRow(
		int64(11),
		makeToolEventBytes("evt-tool"),
		base.Add(time.Minute),
	)
	beforeRows := sqlmock.NewRows(
		[]string{"event", "created_at"},
	).AddRow(
		makeEventBytes("evt-1", model.RoleUser, "first"),
		base,
	)
	afterRows := sqlmock.NewRows(
		[]string{"event", "created_at"},
	).AddRow(
		makeEventBytes("evt-2", model.RoleAssistant, "second"),
		base.Add(2*time.Minute),
	)

	mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", "evt-tool", timeArg{}, []string{"user", "assistant", "tool"}).
		WillReturnRows(anchorRows)
	mock.ExpectQuery(`SELECT se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", base.Add(time.Minute), int64(11), timeArg{}, []string{"user", "assistant", "tool"}).
		WillReturnRows(beforeRows)
	mock.ExpectQuery(`SELECT se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", base.Add(time.Minute), int64(11), timeArg{}, []string{"user", "assistant", "tool"}).
		WillReturnRows(afterRows)

	window, err := s.GetEventWindow(
		context.Background(),
		session.EventWindowRequest{
			Key: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			AnchorEventID: "evt-tool",
			Before:        1,
			After:         1,
			Roles: []model.Role{
				model.RoleUser,
				model.RoleAssistant,
				model.RoleTool,
			},
		},
	)
	require.NoError(t, err)
	require.Len(t, window.Entries, 3)
	assert.Equal(t, "evt-tool", window.Entries[1].Event.ID)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGetEventWindow_ParallelToolAnchor(t *testing.T) {
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	now := time.Now().UTC()
	raw := func(msgs ...model.Message) []byte {
		evt := event.Event{ID: "tools", Response: &model.Response{}}
		for _, msg := range msgs {
			evt.Choices = append(evt.Choices, model.Choice{Message: msg})
		}
		b, err := json.Marshal(evt)
		require.NoError(t, err)
		return b
	}
	rows := func(events ...[]byte) *sqlmock.Rows {
		r := sqlmock.NewRows([]string{"id", "event", "created_at"})
		for i, b := range events {
			r.AddRow(i+1, b, now)
		}
		return r
	}
	empty := model.NewToolMessage("a", "first", "")
	single := raw(model.NewToolMessage("a", "first", "beta"))
	result := raw(empty, model.NewToolMessage("b", "second", "beta"))
	replacement := raw(empty, model.Message{Role: model.RoleUser, ToolID: "b", Content: "updated"})
	caption := raw(model.Message{Role: model.RoleUser, ToolID: "a", Content: "caption"}, empty)
	ordinary := raw(model.NewAssistantMessage("one"), model.NewAssistantMessage("two"))
	mixed := raw(model.NewUserMessage("intro"), model.NewToolMessage("b", "second", "beta"))
	system := raw(model.NewSystemMessage("instructions"))
	roles := []model.Role{model.RoleUser, model.RoleAssistant, model.RoleTool}
	const recheck = `se\.event->>'id' = \$4 AND se\.content_text <> '' ` +
		`AND se\.role = ANY\(\$6::varchar\[\]\) ORDER BY se\.created_at ASC, se\.id ASC$`
	const fallback = `se\.app_name = \$1 AND se\.user_id = \$2 AND se\.session_id = \$3 ` +
		`AND se\.deleted_at IS NULL AND \(se\.expires_at IS NULL OR se\.expires_at > \$5\) ` +
		`AND se\.event->>'id' = \$4 AND se\.event->'choices'->1 IS NOT NULL ` +
		`ORDER BY se\.created_at ASC, se\.id ASC$`

	for _, tc := range []struct {
		name    string
		roles   []model.Role
		indexed *sqlmock.Rows
		recheck *sqlmock.Rows
		stored  *sqlmock.Rows
		want    []byte
	}{
		{"indexed result", roles, rows(result), nil, nil, result},
		{"empty first, tool only", []model.Role{model.RoleTool}, rows(result), nil, nil, result},
		{"empty first, tool only by ID", []model.Role{model.RoleTool}, rows(), nil, rows(result), result},
		{"non-tool filter skips fallback", []model.Role{model.RoleUser}, rows(), nil, nil, nil},
		{"legacy user role", []model.Role{model.RoleUser}, rows(mixed), nil, nil, mixed},
		{"legacy tool by ID", []model.Role{model.RoleTool}, rows(), nil, rows(mixed), mixed},
		{"indexed system without role filter", nil, rows(system), nil, nil, system},
		{"pending or legacy result", roles, rows(), nil, rows(result), result},
		{"first eligible indexed replay", roles, rows(caption), rows(caption, single, result), nil, single},
		{"skip filtered replay", roles, rows(caption), rows(caption), rows(caption, replacement), replacement},
		{"caption alone", roles, rows(), nil, rows(caption), nil},
		{"raw caption owns its ID", nil, rows(), nil, rows(caption), caption},
		{"ordinary candidates", nil, rows(), nil, rows(ordinary), nil},
		{"empty results", nil, rows(), nil, rows(raw(empty, empty)), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, mock, db := newTestServiceWithSliceSupport(t, nil)
			defer db.Close()
			q := mock.ExpectQuery(`se\.content_text <> ''.*ORDER BY se\.created_at ASC, se\.id ASC LIMIT 1`)
			if len(tc.roles) == 0 {
				q.WithArgs("app", "user", "sess", "tools", timeArg{})
			} else {
				q.WithArgs("app", "user", "sess", "tools", timeArg{}, compactRoles(tc.roles))
			}
			q.WillReturnRows(tc.indexed)
			if tc.recheck != nil {
				mock.ExpectQuery(recheck).
					WithArgs("app", "user", "sess", "tools", timeArg{}, compactRoles(tc.roles)).
					WillReturnRows(tc.recheck)
			}
			if tc.stored != nil {
				mock.ExpectQuery(fallback).
					WithArgs("app", "user", "sess", "tools", timeArg{}).
					WillReturnRows(tc.stored)
			}
			w, err := s.GetEventWindow(context.Background(), session.EventWindowRequest{
				Key: key, AnchorEventID: "tools", Roles: tc.roles,
			})
			require.NoError(t, mock.ExpectationsWereMet())
			if tc.want == nil {
				require.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)
				return
			}
			require.NoError(t, err)
			require.Len(t, w.Entries, 1)
			var want event.Event
			require.NoError(t, json.Unmarshal(tc.want, &want))
			require.Equal(t, want, w.Entries[0].Event)
		})
	}

	t.Run("deleted anchor excludes neighbors from a recreated session", func(t *testing.T) {
		s, mock, db := newTestServiceWithSliceSupport(t, nil)
		defer db.Close()
		mock.ExpectQuery(`se\.content_text <> ''.* LIMIT 1$`).WillReturnRows(rows())
		mock.ExpectQuery(fallback).WillReturnRows(rows(result))
		const liveAnchor = `AND EXISTS \( SELECT 1 FROM session_events anchor ` +
			`WHERE anchor\.id = \$5 AND anchor\.deleted_at IS NULL \)`
		for _, order := range []string{"DESC", "ASC"} {
			mock.ExpectQuery(liveAnchor+`.*ORDER BY se\.created_at `+order).
				WithArgs("app", "user", "sess", now, int64(1), timeArg{}, compactRoles(roles)).
				WillReturnRows(sqlmock.NewRows([]string{"event", "created_at"}))
		}

		w, err := s.GetEventWindow(context.Background(), session.EventWindowRequest{
			Key: key, AnchorEventID: "tools", Roles: roles, Before: 1, After: 1,
		})
		require.NoError(t, err)
		require.Len(t, w.Entries, 1)
		require.Equal(t, "tools", w.Entries[0].Event.ID)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("indexed replay query error", func(t *testing.T) {
		s, mock, db := newTestServiceWithSliceSupport(t, nil)
		defer db.Close()
		mock.ExpectQuery(`se\.content_text <> ''.* LIMIT 1$`).WillReturnRows(rows(caption))
		mock.ExpectQuery(recheck).WillReturnError(assert.AnError)
		_, err := s.GetEventWindow(context.Background(), session.EventWindowRequest{
			Key: key, AnchorEventID: "tools", Roles: roles,
		})
		require.ErrorIs(t, err, assert.AnError)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestGetEventWindow_QueryError(t *testing.T) {
	s, mock, db := newTestService(t, nil)
	defer db.Close()

	mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", "evt-1", timeArg{}).
		WillReturnError(assert.AnError)

	_, err := s.GetEventWindow(
		context.Background(),
		session.EventWindowRequest{
			Key: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			AnchorEventID: "evt-1",
		},
	)
	require.ErrorIs(t, err, assert.AnError)
	assert.Contains(t, err.Error(), "load event window")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestExtractWindowEventText_UsesContentParts(t *testing.T) {
	text1 := "first"
	text2 := "second"
	text, role, ok := extractWindowEventText(&event.Event{
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role: model.RoleAssistant,
					ContentParts: []model.ContentPart{
						{Text: &text1},
						{Text: &text2},
					},
				},
			}},
		},
	})
	require.True(t, ok)
	assert.Equal(t, model.RoleAssistant, role)
	assert.Equal(t, "first\nsecond", text)
}

func TestExtractWindowEventText_RejectsPartialResponses(t *testing.T) {
	_, _, ok := extractWindowEventText(&event.Event{
		Response: &model.Response{
			IsPartial: true,
			Choices: []model.Choice{{
				Message: model.Message{
					Role:    model.RoleAssistant,
					Content: "partial",
				},
			}},
		},
	})
	assert.False(t, ok)
}

func TestWindowHelpers(t *testing.T) {
	filter := makeRoleFilter([]model.Role{"", " user ", model.RoleAssistant})
	require.Len(t, filter, 2)
	assert.Nil(t, makeRoleFilter(nil))
	assert.Nil(t, makeRoleFilter([]model.Role{""}))

	assert.True(t, eventAllowedInWindow(nil, nil))
	assert.False(t, eventAllowedInWindow(&event.Event{}, filter))

	entries := []session.EventWindowEntry{
		{Event: event.Event{ID: "evt-1"}},
		{Event: event.Event{ID: "evt-2"}},
		{Event: event.Event{ID: "evt-3"}},
	}
	reverseWindowEntries(entries)
	assert.Equal(t, []string{"evt-3", "evt-2", "evt-1"}, []string{
		entries[0].Event.ID,
		entries[1].Event.ID,
		entries[2].Event.ID,
	})
}

func TestDecodeWindowEntry_AndExtractWindowEventText_EdgeBranches(t *testing.T) {
	_, ok, err := decodeWindowEntry([]byte("not-json"), time.Now(), nil)
	require.Error(t, err)
	assert.False(t, ok)

	toolCallEvent := event.Event{
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					ToolCalls: []model.ToolCall{{ID: "call-1", Type: "function"}},
				},
			}},
		},
	}
	bytes, err := json.Marshal(toolCallEvent)
	require.NoError(t, err)

	_, ok, err = decodeWindowEntry(bytes, time.Now(), map[model.Role]struct{}{
		model.RoleAssistant: {},
	})
	require.NoError(t, err)
	assert.False(t, ok)

	text, role, ok := extractWindowEventText(&event.Event{
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Content: "assistant default role",
				},
			}},
		},
	})
	require.True(t, ok)
	assert.Equal(t, model.RoleAssistant, role)
	assert.Equal(t, "assistant default role", text)

	text, role, ok = extractWindowEventText(&event.Event{
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role:     model.RoleTool,
					ToolID:   "call-1",
					ToolName: "db_query",
					Content:  "row_count=42",
				},
			}},
		},
	})
	require.True(t, ok)
	assert.Equal(t, model.RoleTool, role)
	assert.Equal(t, "db_query: row_count=42", text)

	_, _, ok = extractWindowEventText(&event.Event{
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role:    model.RoleSystem,
					Content: "system message",
				},
			}},
		},
	})
	assert.False(t, ok)

	_, _, ok = extractWindowEventText(&event.Event{
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role: model.RoleAssistant,
				},
			}},
		},
	})
	assert.False(t, ok)
}

func TestLoadWindowHelpers_EdgeBranches(t *testing.T) {
	s, mock, db := newTestService(t, nil)
	defer db.Close()

	entries, err := s.loadWindowNeighbors(
		context.Background(),
		session.Key{
			AppName:   "app",
			UserID:    "user",
			SessionID: "sess",
		},
		time.Now(),
		12,
		0,
		nil,
		nil,
		true,
	)
	require.NoError(t, err)
	assert.Nil(t, entries)

	anchorRows := sqlmock.NewRows(
		[]string{"id", "event", "created_at"},
	).AddRow(
		int64(22),
		[]byte("not-json"),
		time.Date(2025, 4, 7, 9, 0, 0, 0, time.UTC),
	)

	mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", "evt-1", timeArg{}).
		WillReturnRows(anchorRows)

	_, err = s.loadWindowAnchor(
		context.Background(),
		session.Key{
			AppName:   "app",
			UserID:    "user",
			SessionID: "sess",
		},
		"evt-1",
		nil,
		nil,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unmarshal event window row")
	require.NoError(t, mock.ExpectationsWereMet())
}
