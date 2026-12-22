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
	s, mock, db := newTestService(t, nil)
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
		[]string{"id", "event", "created_at"},
	).AddRow(
		int64(1), makeEventBytes("evt-1", model.RoleUser, "first"),
		base,
	)
	afterRows := sqlmock.NewRows(
		[]string{"id", "event", "created_at"},
	).AddRow(
		int64(33), makeEventBytes("evt-3", model.RoleUser, "third"),
		base.Add(3*time.Minute),
	)

	mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", "evt-2", timeArg{}).
		WillReturnRows(anchorRows)
	mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", base.Add(2*time.Minute), int64(22), timeArg{}, 8).
		WillReturnRows(beforeRows)
	mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", base.Add(2*time.Minute), int64(22), timeArg{}, 8).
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
	s, mock, db := newTestService(t, nil)
	defer db.Close()

	rows := sqlmock.NewRows(
		[]string{"id", "event", "created_at"},
	)

	mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", "evt-tool", timeArg{}).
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
	s, mock, db := newTestService(t, nil)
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
		[]string{"id", "event", "created_at"},
	).AddRow(
		int64(1), makeEventBytes("evt-1", model.RoleUser, "first"),
		base,
	)
	afterRows := sqlmock.NewRows(
		[]string{"id", "event", "created_at"},
	).AddRow(
		int64(22), makeEventBytes("evt-2", model.RoleAssistant, "second"),
		base.Add(2*time.Minute),
	)

	mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", "evt-tool", timeArg{}).
		WillReturnRows(anchorRows)
	mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", base.Add(time.Minute), int64(11), timeArg{}, 8).
		WillReturnRows(beforeRows)
	mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", base.Add(time.Minute), int64(11), timeArg{}, 8).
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
	require.Error(t, err)
	assert.Contains(t, err.Error(), "load event window")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestWindowUsesRawParallelResults(t *testing.T) {
	s, mock, db := newTestService(t, nil)
	defer db.Close()
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	now := time.Now().UTC()
	rows := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "event", "created_at"})
	}
	raw := func(name string, msgs ...model.Message) []byte {
		evt := event.Event{ID: name, Response: &model.Response{}}
		for _, msg := range msgs {
			evt.Choices = append(evt.Choices, model.Choice{Message: msg})
		}
		b, err := json.Marshal(evt)
		require.NoError(t, err)
		return b
	}
	empty := model.NewToolMessage("a", "first", "")
	valid := model.NewToolMessage("b", "second", "beta")
	caption := model.Message{Role: model.RoleUser, ToolID: "a", Content: "caption"}
	// All rows have the same timestamp. Skipped rows must still advance
	// the ID cursor across a full first page without consuming neighbor slots.
	mock.ExpectQuery(`AND \(se\.expires_at IS NULL OR se\.expires_at > \$5\) AND se\.event->>'id' = \$4`).
		WithArgs("app", "user", "sess", "target", timeArg{}).
		WillReturnRows(rows().AddRow(10, raw("target", empty, valid), now))
	const before = `AND \(se\.created_at, se\.id\) < \(\$4, \$5\) ORDER BY se\.created_at DESC, se\.id DESC LIMIT \$7`
	firstBeforePage := rows().AddRow(9, raw("previous", empty, valid), now)
	for id := int64(8); id >= 2; id-- {
		firstBeforePage.AddRow(id, raw("skip", caption, empty), now)
	}
	mock.ExpectQuery(before).
		WithArgs("app", "user", "sess", now, int64(10), timeArg{}, 8).
		WillReturnRows(firstBeforePage)
	mock.ExpectQuery(before).
		WithArgs("app", "user", "sess", now, int64(2), timeArg{}, 64).
		WillReturnRows(rows().AddRow(1, raw("first", valid), now))
	mock.ExpectQuery(`AND \(se\.created_at, se\.id\) > \(\$4, \$5\) ORDER BY se\.created_at ASC, se\.id ASC`).
		WithArgs("app", "user", "sess", now, int64(10), timeArg{}, 8).
		WillReturnRows(rows().AddRow(11, raw("next", valid), now))
	window, err := s.GetEventWindow(context.Background(), session.EventWindowRequest{
		Key: key, AnchorEventID: "target", Before: 2, After: 1, Roles: []model.Role{" tool "},
	})
	require.NoError(t, err)
	require.Len(t, window.Entries, 4)
	for i, id := range []string{"first", "previous", "target", "next"} {
		require.Equal(t, id, window.Entries[i].Event.ID)
	}
	choices := window.Entries[2].Event.Choices
	require.Len(t, choices, 2)
	require.Equal(t, "b", choices[1].Message.ToolID)
	require.Equal(t, "beta", choices[1].Message.Content)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGetEventWindow_CaptionOnlyAnchorRoleFiltering(t *testing.T) {
	s, mock, db := newTestService(t, nil)
	defer db.Close()

	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	now := time.Date(2025, 4, 7, 9, 0, 0, 0, time.UTC)
	caption := model.Message{
		Role:    model.RoleUser,
		ToolID:  "a",
		Content: "caption",
	}
	empty := model.NewToolMessage("a", "image", "")
	evtBytes, err := json.Marshal(event.Event{
		ID: "evt-caption-only",
		Response: &model.Response{
			Choices: []model.Choice{
				{Message: caption},
				{Message: empty},
			},
		},
	})
	require.NoError(t, err)

	mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", "evt-caption-only", timeArg{}).
		WillReturnRows(sqlmock.NewRows([]string{"id", "event", "created_at"}).
			AddRow(int64(7), evtBytes, now))

	_, err = s.GetEventWindow(context.Background(), session.EventWindowRequest{
		Key:           key,
		AnchorEventID: "evt-caption-only",
		Before:        1,
		After:         1,
		Roles: []model.Role{
			model.RoleUser,
			model.RoleAssistant,
			model.RoleTool,
		},
	})
	require.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)

	mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
		WithArgs("app", "user", "sess", "evt-caption-only", timeArg{}).
		WillReturnRows(sqlmock.NewRows([]string{"id", "event", "created_at"}).
			AddRow(int64(7), evtBytes, now))

	window, err := s.GetEventWindow(context.Background(), session.EventWindowRequest{
		Key:           key,
		AnchorEventID: "evt-caption-only",
	})
	require.NoError(t, err)
	require.NotNil(t, window)
	require.Len(t, window.Entries, 1)
	assert.Equal(t, "evt-caption-only", window.Entries[0].Event.ID)
	require.Len(t, window.Entries[0].Event.Choices, 2)
	assert.Equal(t, "caption", window.Entries[0].Event.Choices[0].Message.Content)
	assert.Equal(t, "a", window.Entries[0].Event.Choices[1].Message.ToolID)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestDecodeWindowEntry(t *testing.T) {
	_, ok, err := decodeWindowEntry([]byte("not-json"), time.Now(), nil)
	require.Error(t, err)
	require.False(t, ok)

	text := "result"
	caption := model.Message{Role: model.RoleUser, ToolID: "a", Content: "caption"}
	empty := model.NewToolMessage("a", "image", "")
	tool := model.NewToolMessage("b", "lookup", "")
	tool.ContentParts = []model.ContentPart{{Text: &text}}
	for _, tc := range []struct {
		name    string
		msgs    []model.Message
		role    model.Role
		partial bool
		want    bool
	}{
		{"content parts", []model.Message{empty, tool}, model.RoleTool, false, true},
		{"wrong role", []model.Message{empty, tool}, model.RoleUser, false, false},
		{"partial", []model.Message{tool}, model.RoleTool, true, false},
		{"tool call", []model.Message{{ToolCalls: []model.ToolCall{{ID: "a"}}}}, model.RoleAssistant, false, false},
		{"default role", []model.Message{{Content: "answer"}}, model.RoleAssistant, false, true},
		{"system", []model.Message{{Role: model.RoleSystem, Content: "hidden"}}, model.RoleAssistant, false, false},
		{"empty", []model.Message{empty}, model.RoleTool, false, false},
		{"raw caption owns its ID", []model.Message{caption, empty}, "", false, true},
		{"caption cannot be loaded", []model.Message{caption, empty}, model.RoleTool, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evt := event.Event{ID: "evt", Response: &model.Response{IsPartial: tc.partial}}
			for _, msg := range tc.msgs {
				evt.Choices = append(evt.Choices, model.Choice{Message: msg})
			}
			raw, err := json.Marshal(evt)
			require.NoError(t, err)
			var filter map[model.Role]struct{}
			if tc.role != "" {
				filter = map[model.Role]struct{}{tc.role: {}}
			}
			_, ok, err := decodeWindowEntry(raw, time.Now(), filter)
			require.NoError(t, err)
			require.Equal(t, tc.want, ok)
		})
	}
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
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unmarshal event window row")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGetEventWindow_ErrorPropagation(t *testing.T) {
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	now := time.Date(2025, 4, 7, 9, 0, 0, 0, time.UTC)
	validAnchorBytes, err := json.Marshal(event.Event{
		ID: "evt-anchor",
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.NewUserMessage("anchor"),
			}},
		},
	})
	require.NoError(t, err)

	cols := []string{"id", "event", "created_at"}
	anchorRows := func() *sqlmock.Rows {
		return sqlmock.NewRows(cols).AddRow(int64(10), validAnchorBytes, now)
	}

	t.Run("anchor scan error", func(t *testing.T) {
		s, mock, db := newTestService(t, nil)
		defer db.Close()

		mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
			WithArgs("app", "user", "sess", "evt-anchor", timeArg{}).
			WillReturnRows(sqlmock.NewRows(cols).AddRow("not-int", validAnchorBytes, now))

		_, err := s.GetEventWindow(context.Background(), session.EventWindowRequest{
			Key:           key,
			AnchorEventID: "evt-anchor",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "scan event window anchor row")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("before neighbor query error", func(t *testing.T) {
		s, mock, db := newTestService(t, nil)
		defer db.Close()

		mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
			WithArgs("app", "user", "sess", "evt-anchor", timeArg{}).
			WillReturnRows(anchorRows())
		mock.ExpectQuery(`AND \(se\.created_at, se\.id\) < \(\$4, \$5\)`).
			WithArgs("app", "user", "sess", now, int64(10), timeArg{}, 8).
			WillReturnError(assert.AnError)

		_, err := s.GetEventWindow(context.Background(), session.EventWindowRequest{
			Key:           key,
			AnchorEventID: "evt-anchor",
			Before:        1,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "load event window")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("after neighbor query error", func(t *testing.T) {
		s, mock, db := newTestService(t, nil)
		defer db.Close()

		mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
			WithArgs("app", "user", "sess", "evt-anchor", timeArg{}).
			WillReturnRows(anchorRows())
		mock.ExpectQuery(`AND \(se\.created_at, se\.id\) > \(\$4, \$5\)`).
			WithArgs("app", "user", "sess", now, int64(10), timeArg{}, 8).
			WillReturnError(assert.AnError)

		_, err := s.GetEventWindow(context.Background(), session.EventWindowRequest{
			Key:           key,
			AnchorEventID: "evt-anchor",
			After:         1,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "load event window")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("neighbor scan error", func(t *testing.T) {
		s, mock, db := newTestService(t, nil)
		defer db.Close()

		mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
			WithArgs("app", "user", "sess", "evt-anchor", timeArg{}).
			WillReturnRows(anchorRows())
		mock.ExpectQuery(`AND \(se\.created_at, se\.id\) < \(\$4, \$5\)`).
			WithArgs("app", "user", "sess", now, int64(10), timeArg{}, 8).
			WillReturnRows(sqlmock.NewRows(cols).AddRow("not-int", validAnchorBytes, now))

		_, err := s.GetEventWindow(context.Background(), session.EventWindowRequest{
			Key:           key,
			AnchorEventID: "evt-anchor",
			Before:        1,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "scan event window row")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("neighbor malformed json error", func(t *testing.T) {
		s, mock, db := newTestService(t, nil)
		defer db.Close()

		mock.ExpectQuery(`SELECT se\.id, se\.event, se\.created_at`).
			WithArgs("app", "user", "sess", "evt-anchor", timeArg{}).
			WillReturnRows(anchorRows())
		mock.ExpectQuery(`AND \(se\.created_at, se\.id\) > \(\$4, \$5\)`).
			WithArgs("app", "user", "sess", now, int64(10), timeArg{}, 8).
			WillReturnRows(sqlmock.NewRows(cols).AddRow(int64(11), []byte("not-json"), now))

		_, err := s.GetEventWindow(context.Background(), session.EventWindowRequest{
			Key:           key,
			AnchorEventID: "evt-anchor",
			After:         1,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unmarshal event window row")
		require.NoError(t, mock.ExpectationsWereMet())
	})
}
