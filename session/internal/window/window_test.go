//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package window

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestEventWindowFromOrderedEvents(t *testing.T) {
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess",
	}
	events := []event.Event{
		testEvent("u1", model.RoleUser, "one"),
		testToolCallEvent("tool-call-only"),
		testEvent("a1", model.RoleAssistant, "two"),
		testPartialEvent("partial"),
		testToolEvent("t1", "calc", "three"),
		testEvent("u2", model.RoleUser, "four"),
	}

	got, err := EventWindowFromOrderedEvents(
		key,
		events,
		session.EventWindowRequest{
			Key:           key,
			AnchorEventID: "t1",
			Before:        2,
			After:         1,
			Roles: []model.Role{
				model.RoleUser,
				model.RoleAssistant,
				model.RoleTool,
			},
		},
	)
	require.NoError(t, err)
	require.Equal(t, []string{"u1", "a1", "t1", "u2"}, windowEventIDs(got))
	require.Equal(t, "t1", got.AnchorEventID)
}

func TestEventWindowFromOrderedEventsRoleFilter(t *testing.T) {
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess",
	}
	events := []event.Event{
		testEvent("u1", model.RoleUser, "one"),
		testEvent("a1", model.RoleAssistant, "two"),
		testToolEvent("t1", "calc", "three"),
		testEvent("u2", model.RoleUser, "four"),
	}

	got, err := EventWindowFromOrderedEvents(
		key,
		events,
		session.EventWindowRequest{
			Key:           key,
			AnchorEventID: "u2",
			Before:        2,
			Roles:         []model.Role{model.RoleUser},
		},
	)
	require.NoError(t, err)
	require.Equal(t, []string{"u1", "u2"}, windowEventIDs(got))

	_, err = EventWindowFromOrderedEvents(
		key,
		events,
		session.EventWindowRequest{
			Key:           key,
			AnchorEventID: "t1",
			Roles:         []model.Role{model.RoleUser},
		},
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "anchor event not found")
}

func TestEventWindowFromOrderedEventsValidation(t *testing.T) {
	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess",
	}

	_, err := EventWindowFromOrderedEvents(
		key,
		nil,
		session.EventWindowRequest{
			Key:           session.Key{UserID: "user", SessionID: "sess"},
			AnchorEventID: "anchor",
		},
	)
	require.Error(t, err)

	_, err = EventWindowFromOrderedEvents(
		key,
		nil,
		session.EventWindowRequest{Key: key},
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "anchor event id is required")

	_, err = EventWindowFromOrderedEvents(
		key,
		nil,
		session.EventWindowRequest{
			Key:           key,
			AnchorEventID: "missing",
			Before:        -1,
		},
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "before >= 0")
}

func TestEventWindowFromOrderedEntriesUsesRequestKeyAndTrimmedAnchor(t *testing.T) {
	inputKey := session.Key{AppName: "ignored", UserID: "ignored", SessionID: "ignored"}
	reqKey := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	entries := []session.EventWindowEntry{{
		Event:     testEvent("anchor", model.RoleUser, "hello"),
		CreatedAt: time.Unix(1, 0).UTC(),
	}}

	got, err := EventWindowFromOrderedEntries(inputKey, entries, session.EventWindowRequest{
		Key:           reqKey,
		AnchorEventID: " anchor ",
	})
	require.NoError(t, err)
	require.Equal(t, reqKey, got.SessionKey)
	require.Equal(t, "anchor", got.AnchorEventID)
}

func TestMakeRoleFilterAndExtractEventText(t *testing.T) {
	require.Nil(t, MakeRoleFilter(nil))
	require.Nil(t, MakeRoleFilter([]model.Role{" ", ""}))
	require.Equal(t, map[model.Role]struct{}{model.RoleUser: {}},
		MakeRoleFilter([]model.Role{" user ", model.RoleUser}))

	_, _, ok := ExtractEventText(nil)
	require.False(t, ok)
	_, _, ok = ExtractEventText(&event.Event{})
	require.False(t, ok)

	evt := testEvent("assistant-default", "", " hi ")
	text, role, ok := ExtractEventText(&evt)
	require.True(t, ok)
	require.Equal(t, "hi", text)
	require.Equal(t, model.RoleAssistant, role)

	part1 := " first "
	part2 := "second"
	evt = testEvent("parts", model.RoleUser, " ")
	evt.Response.Choices[0].Message.ContentParts = []model.ContentPart{
		{Type: model.ContentTypeText},
		{Type: model.ContentTypeText, Text: &part1},
		{Type: model.ContentTypeText, Text: &part2},
	}
	text, role, ok = ExtractEventText(&evt)
	require.True(t, ok)
	require.Equal(t, "first\nsecond", text)
	require.Equal(t, model.RoleUser, role)

	evt = testEvent("tool", "", "result")
	evt.Response.Choices[0].Message.ToolID = "call-tool"
	text, role, ok = ExtractEventText(&evt)
	require.True(t, ok)
	require.Equal(t, "result", text)
	require.Equal(t, model.RoleTool, role)

	evt = testEvent("bad-role", model.Role("system"), "hidden")
	_, _, ok = ExtractEventText(&evt)
	require.False(t, ok)

	evt = testEvent("empty-parts", model.RoleUser, " ")
	evt.Response.Choices[0].Message.ContentParts = []model.ContentPart{
		{Type: model.ContentTypeText},
	}
	_, _, ok = ExtractEventText(&evt)
	require.False(t, ok)

	parallelEvt := event.Event{
		ID:        "parallel-tool",
		Timestamp: time.Unix(10, 0).UTC(),
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-a",
						ToolName: "tool_a",
						Content:  " ",
					},
				},
				{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-b",
						ToolName: "tool_b",
						Content:  "result B",
					},
				},
			},
		},
	}
	text, role, ok = ExtractEventText(&parallelEvt)
	require.True(t, ok)
	require.Equal(t, "tool_b: result B", text)
	require.Equal(t, model.RoleTool, role)
	require.True(t, EventAllowed(&parallelEvt, MakeRoleFilter([]model.Role{model.RoleTool})))

	parallelEvt.Response.Choices[0].Message.Content = "result A"
	text, role, ok = ExtractEventText(&parallelEvt)
	require.True(t, ok)
	require.Equal(t, "tool_a: result A\ntool_b: result B", text)
	require.Equal(t, model.RoleTool, role)

	multiAssistantEvt := event.Event{
		ID:        "multi-assistant",
		Timestamp: time.Unix(11, 0).UTC(),
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "candidate one",
					},
				},
				{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "candidate two",
					},
				},
			},
		},
	}
	text, role, ok = ExtractEventText(&multiAssistantEvt)
	require.True(t, ok)
	require.Equal(t, "candidate one", text)
	require.Equal(t, model.RoleAssistant, role)

	mixedToolEvt := event.Event{
		ID:        "mixed-tool",
		Timestamp: time.Unix(12, 0).UTC(),
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "ignored non-tool choice",
					},
				},
				{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-only",
						ToolName: "lookup",
						Content:  "tool payload",
					},
				},
			},
		},
	}
	text, role, ok = ExtractEventText(&mixedToolEvt)
	require.True(t, ok)
	require.Equal(t, "lookup: tool payload", text)
	require.Equal(t, model.RoleTool, role)

	emptyToolsEvt := event.Event{
		ID:        "empty-tools",
		Timestamp: time.Unix(13, 0).UTC(),
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:   model.RoleTool,
						ToolID: "call-empty-1",
					},
				},
				{
					Message: model.Message{
						Role:    model.RoleTool,
						ToolID:  "call-empty-2",
						Content: "   ",
					},
				},
			},
		},
	}
	_, _, ok = ExtractEventText(&emptyToolsEvt)
	require.False(t, ok)
	require.False(t, EventAllowed(&emptyToolsEvt, nil))
	require.True(t, EventAllowed(&mixedToolEvt, MakeRoleFilter([]model.Role{model.RoleTool})))
	require.False(t, EventAllowed(nil, nil))

	partText := "from parts"
	partsEvt := event.Event{
		ID: "parts-allowed",
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role: model.RoleUser,
					ContentParts: []model.ContentPart{
						{Type: model.ContentTypeText},
						{Type: model.ContentTypeText, Text: &partText},
					},
				},
			}},
		},
	}
	require.True(t, EventAllowed(&partsEvt, MakeRoleFilter([]model.Role{model.RoleUser})))
	require.False(t, EventAllowed(&evt, nil))
}

func testEvent(id string, role model.Role, content string) event.Event {
	return event.Event{
		ID:        id,
		Timestamp: time.Unix(int64(len(id)), 0).UTC(),
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role:    role,
					Content: content,
				},
			}},
		},
	}
}

func testToolEvent(id, name, content string) event.Event {
	evt := testEvent(id, model.RoleTool, content)
	evt.Response.Choices[0].Message.ToolID = "call-" + id
	evt.Response.Choices[0].Message.ToolName = name
	return evt
}

func testToolCallEvent(id string) event.Event {
	evt := testEvent(id, model.RoleAssistant, "")
	evt.Response.Choices[0].Message.ToolCalls = []model.ToolCall{{
		ID: "call-" + id,
	}}
	return evt
}

func testPartialEvent(id string) event.Event {
	evt := testEvent(id, model.RoleAssistant, "partial")
	evt.Response.IsPartial = true
	return evt
}

func windowEventIDs(window *session.EventWindow) []string {
	ids := make([]string, 0, len(window.Entries))
	for _, entry := range window.Entries {
		ids = append(ids, entry.Event.ID)
	}
	return ids
}
