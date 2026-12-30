//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package recall

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/util/message"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func anchorEventNotFoundErr(anchorEventID string) error {
	return fmt.Errorf("%w: %s", session.ErrEventWindowAnchorNotFound, anchorEventID)
}

func TestSupportChecks(t *testing.T) {
	require.False(t, SupportsSearch(nil))
	require.False(t, SupportsLoad(nil))
	require.False(t, SupportsOnDemandSession(nil))

	loadOnlyInv := agent.NewInvocation(
		agent.WithInvocationSession(session.NewSession("app", "user", "sess")),
		agent.WithInvocationSessionService(sessioninmemory.NewSessionService()),
	)
	require.False(t, SupportsSearch(loadOnlyInv))
	require.True(t, SupportsLoad(loadOnlyInv))
	require.True(t, SupportsOnDemandSession(loadOnlyInv))

	inv := agent.NewInvocation(
		agent.WithInvocationSession(session.NewSession("app", "user", "sess")),
		agent.WithInvocationSessionService(&mockSessionService{
			Service: sessioninmemory.NewSessionService(),
		}),
	)
	require.True(t, SupportsSearch(inv))
	require.True(t, SupportsLoad(inv))
	require.True(t, SupportsOnDemandSession(inv))
}

func TestInvocationHelpers(t *testing.T) {
	_, err := invocationFromContext(context.Background())
	require.ErrorIs(t, err, errInvocationContextRequired)

	inv := agent.NewInvocation(
		agent.WithInvocationSession(session.NewSession("app", "user", "sess")),
	)
	ctx := agent.NewInvocationContext(context.Background(), inv)

	_, _, err = searchableServiceFromContext(ctx)
	require.ErrorIs(t, err, errSearchUnavailable)
	_, _, err = windowServiceFromContext(ctx)
	require.ErrorIs(t, err, errWindowUnavailable)
	assert.Nil(t, optionalWindowServiceFromInvocation(nil))

	userKey, err := currentUserKey(inv)
	require.NoError(t, err)
	assert.Equal(t, "app", userKey.AppName)

	sessionKey, err := currentSessionKey(inv, "")
	require.NoError(t, err)
	assert.Equal(t, "sess", sessionKey.SessionID)
	sessionKey, err = currentSessionKey(inv, "other")
	require.NoError(t, err)
	assert.Equal(t, "other", sessionKey.SessionID)

	_, err = currentUserKey(nil)
	require.Error(t, err)
	_, err = currentSessionKey(nil, "")
	require.Error(t, err)
}

func TestCurrentSummaryCutoff_StateAndSummaryFallbacks(t *testing.T) {
	require.True(t, currentSummaryCutoff(nil).IsZero())

	updatedAt := time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC)
	childUpdatedAt := updatedAt.Add(2 * time.Minute)
	fullCutoff := updatedAt.Add(-2 * time.Minute)
	earliestChildCutoff := updatedAt.Add(-time.Minute)
	childCutoff := updatedAt.Add(time.Minute)
	sess := session.NewSession(
		"app",
		"user",
		"sess",
		session.WithSessionSummaries(map[string]*session.Summary{
			"team/child": {
				Summary:   "team child summary",
				UpdatedAt: childUpdatedAt,
				Boundary: session.NewSummaryBoundary(
					"team/child",
					childCutoff,
				),
			},
			"team/earlier": {
				Summary:   "team earlier summary",
				UpdatedAt: childUpdatedAt,
				Boundary: session.NewSummaryBoundary(
					"team/earlier",
					earliestChildCutoff,
				),
			},
			session.SummaryFilterKeyAllContents: {
				Summary:   "full summary",
				UpdatedAt: updatedAt,
				Boundary: session.NewSummaryBoundary(
					session.SummaryFilterKeyAllContents,
					fullCutoff,
				),
			},
		}),
	)
	sess.SetState(summaryLastIncludedTsKey, []byte("not-a-timestamp"))

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationEventFilterKey("team"),
	)
	assert.Equal(t, earliestChildCutoff, currentSummaryCutoff(inv))

	otherInv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationEventFilterKey("other"),
	)
	assert.Equal(t, fullCutoff, currentSummaryCutoff(otherInv))

	exactUpdatedAt := updatedAt.Add(4 * time.Minute)
	exactCutoff := updatedAt.Add(3 * time.Minute)
	sess.Summaries["team"] = &session.Summary{
		Summary:   "team summary",
		UpdatedAt: exactUpdatedAt,
		Boundary: session.NewSummaryBoundary(
			"team",
			exactCutoff,
		),
	}
	assert.Equal(t, exactCutoff, currentSummaryCutoff(inv))

	lastIncludedAt := updatedAt.Add(-time.Minute)
	sess.SetState(
		summaryLastIncludedTsKey,
		[]byte(lastIncludedAt.Format(time.RFC3339Nano)),
	)
	assert.Equal(t, exactCutoff, currentSummaryCutoff(inv))

	stateOnly := session.NewSession("app", "user", "state-only")
	stateOnly.SetState(
		summaryLastIncludedTsKey,
		[]byte(lastIncludedAt.Format(time.RFC3339Nano)),
	)
	stateOnlyInv := agent.NewInvocation(
		agent.WithInvocationSession(stateOnly),
		agent.WithInvocationEventFilterKey("team"),
	)
	assert.Equal(t, lastIncludedAt, currentSummaryCutoff(stateOnlyInv))
}

func TestCurrentSummaryCutoff_PrefixMissingCutoff(t *testing.T) {
	updatedAt := time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC)
	sess := session.NewSession(
		"app",
		"user",
		"sess",
		session.WithSessionSummaries(map[string]*session.Summary{
			"team/a": {
				Summary: "team a summary",
				Boundary: session.NewSummaryBoundary(
					"team/a",
					updatedAt,
				),
			},
			"team/b": {
				Summary: "team b summary",
			},
		}),
	)
	sess.SetState(
		summaryLastIncludedTsKey,
		[]byte(updatedAt.Format(time.RFC3339Nano)),
	)
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationEventFilterKey("team"),
	)

	assert.True(t, currentSummaryCutoff(inv).IsZero())
}

func TestExtractSessionMessageText(t *testing.T) {
	toolText, toolRole, ok := extractSessionMessageText(event.Event{
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role:     model.RoleTool,
					ToolID:   "call-1",
					ToolName: "web_fetch",
					Content:  "HTTP 200",
				},
			}},
		},
	})
	require.True(t, ok)
	assert.Equal(t, model.RoleTool, toolRole)
	assert.Equal(t, "web_fetch: HTTP 200", toolText)

	part1 := "alpha"
	part2 := "beta"
	text, role, ok := extractSessionMessageText(event.Event{
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					ContentParts: []model.ContentPart{
						{Text: &part1},
						{Text: &part2},
					},
				},
			}},
		},
	})
	require.True(t, ok)
	assert.Equal(t, model.RoleAssistant, role)
	assert.Equal(t, "alpha\nbeta", text)

	_, _, ok = extractSessionMessageText(event.Event{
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

	_, _, ok = extractSessionMessageText(event.Event{
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{
						{ID: "call-1", Type: "function"},
					},
				},
			}},
		},
	})
	assert.False(t, ok)
}

func TestLoadedMessagesFromWindow_SkipsUnusableEntries(t *testing.T) {
	require.Nil(t, loadedMessagesFromWindow(nil, loadContentWindow{}))

	window := &session.EventWindow{
		Entries: []session.EventWindowEntry{
			{
				Event: event.Event{
					ID: "evt-user",
					Response: &model.Response{
						Choices: []model.Choice{{
							Message: model.Message{
								Role:    model.RoleUser,
								Content: "hello",
							},
						}},
					},
				},
				CreatedAt: time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC),
			},
			{
				Event: event.Event{
					ID: "evt-toolcall",
					Response: &model.Response{
						Choices: []model.Choice{{
							Message: model.Message{
								ToolCalls: []model.ToolCall{
									{ID: "call-1", Type: "function"},
								},
							},
						}},
					},
				},
				CreatedAt: time.Date(2025, 4, 7, 11, 1, 0, 0, time.UTC),
			},
		},
	}

	messages := loadedMessagesFromWindow(window, loadContentWindow{})
	require.Len(t, messages, 1)
	assert.Equal(t, "evt-user", messages[0].EventID)
	assert.Equal(t, "hello", messages[0].Content)
}

func TestLoadToolResolvesToolCallIDFromSessionService(t *testing.T) {
	sess := session.NewSession("app", "user", "sess")
	sess.Events = []event.Event{
		{
			ID: "evt-tool-result",
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleTool,
						ToolID:  "call-1",
						Content: "tool result",
					},
				}},
			},
		},
	}
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		getSessionFunc: func(
			key session.Key,
			_ ...session.Option,
		) (*session.Session, error) {
			assert.Equal(t, "sess", key.SessionID)
			return sess, nil
		},
		window: &session.EventWindow{
			AnchorEventID: "evt-tool-result",
			Entries: []session.EventWindowEntry{{
				Event:     sess.Events[0],
				CreatedAt: time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC),
			}},
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(session.NewSession("app", "user", "sess")),
		agent.WithInvocationSessionService(svc),
	)
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&LoadSessionRequest{ToolCallID: " call-1 "})
	require.NoError(t, err)
	result, err := NewLoadTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*LoadSessionResponse)
	require.True(t, ok)
	assert.Equal(t, "evt-tool-result", resp.EventID)
	assert.Equal(t, "evt-tool-result", svc.lastWindowReq.AnchorEventID)
}

func TestLoadToolEventIDSelectsMatchingToolCallID(t *testing.T) {
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		window: &session.EventWindow{
			AnchorEventID: "evt-anchor",
			Entries: []session.EventWindowEntry{{
				Event: event.Event{
					ID: "evt-anchor",
					Response: &model.Response{
						Choices: []model.Choice{
							{
								Message: model.Message{
									Role:    model.RoleTool,
									ToolID:  "call-other",
									Content: "wrong-tool-result",
								},
							},
							{
								Message: model.Message{
									Role:    model.RoleTool,
									ToolID:  "call-anchor",
									Content: "0123456789",
								},
							},
						},
					},
				},
			}},
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(session.NewSession("app", "user", "sess")),
		agent.WithInvocationSessionService(svc),
	)
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&LoadSessionRequest{
		EventID:       "evt-anchor",
		ToolCallID:    "call-anchor",
		ContentOffset: 2,
		ContentLimit:  3,
	})
	require.NoError(t, err)
	result, err := NewLoadTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*LoadSessionResponse)
	require.True(t, ok)
	require.Len(t, resp.Messages, 1)
	assert.Equal(t, "234", resp.Messages[0].Content)
	assert.Equal(t, 2, resp.Messages[0].ContentOffset)
}

func TestLoadToolFallsBackToToolCallIDWhenEventIDIsStale(t *testing.T) {
	sess := session.NewSession("app", "user", "sess")
	sess.Events = []event.Event{
		{
			ID: "evt-tool-result",
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-1",
						ToolName: "lookup",
						Content:  "fresh result",
					},
				}},
			},
		},
	}

	var anchors []string
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		windowFunc: func(
			req session.EventWindowRequest,
		) (*session.EventWindow, error) {
			anchors = append(anchors, req.AnchorEventID)
			if req.AnchorEventID == "stale-event" {
				return nil, anchorEventNotFoundErr("stale-event")
			}
			return &session.EventWindow{
				AnchorEventID: req.AnchorEventID,
				Entries: []session.EventWindowEntry{{
					Event:     sess.Events[0],
					CreatedAt: time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC),
				}},
			}, nil
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(svc),
	)
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&LoadSessionRequest{
		EventID:    "stale-event",
		ToolCallID: "call-1",
	})
	require.NoError(t, err)
	result, err := NewLoadTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*LoadSessionResponse)
	require.True(t, ok)
	assert.Equal(t, "evt-tool-result", resp.EventID)
	assert.Equal(t, []string{"stale-event", "stale-event", "evt-tool-result"}, anchors)
	require.Len(t, resp.Messages, 1)
	assert.Equal(t, "lookup: fresh result", resp.Messages[0].Content)
}

func TestLoadToolKeepsStaleEventErrorWhenToolCallIDMissing(t *testing.T) {
	var anchors []string
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		windowFunc: func(
			req session.EventWindowRequest,
		) (*session.EventWindow, error) {
			anchors = append(anchors, req.AnchorEventID)
			return nil, anchorEventNotFoundErr("stale-event")
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(session.NewSession("app", "user", "sess")),
		agent.WithInvocationSessionService(svc),
	)
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&LoadSessionRequest{
		EventID:    "stale-event",
		ToolCallID: "missing-call",
	})
	require.NoError(t, err)
	_, err = NewLoadTool().Call(ctx, args)
	require.Error(t, err)
	assert.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)
	assert.Equal(t, []string{"stale-event"}, anchors)
}

func TestLoadToolKeepsStaleEventErrorWhenFallbackLookupFails(t *testing.T) {
	var anchors []string
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		windowFunc: func(
			req session.EventWindowRequest,
		) (*session.EventWindow, error) {
			anchors = append(anchors, req.AnchorEventID)
			return nil, anchorEventNotFoundErr("stale-event")
		},
		getSessionFunc: func(
			session.Key,
			...session.Option,
		) (*session.Session, error) {
			return nil, assert.AnError
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(session.NewSession("app", "user", "sess")),
		agent.WithInvocationSessionService(svc),
	)
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&LoadSessionRequest{
		EventID:    "stale-event",
		ToolCallID: "call-1",
	})
	require.NoError(t, err)
	_, err = NewLoadTool().Call(ctx, args)
	require.Error(t, err)
	assert.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)
	assert.NotErrorIs(t, err, assert.AnError)
	assert.Equal(t, []string{"stale-event"}, anchors)
}

func TestLoadToolKeepsStaleEventErrorWhenFallbackMatchesAnchor(t *testing.T) {
	sess := session.NewSession("app", "user", "sess")
	sess.Events = []event.Event{{
		ID: "stale-event",
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role:   model.RoleTool,
					ToolID: "call-1",
				},
			}},
		},
	}}

	var anchors []string
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		windowFunc: func(
			req session.EventWindowRequest,
		) (*session.EventWindow, error) {
			anchors = append(anchors, req.AnchorEventID)
			return nil, anchorEventNotFoundErr("stale-event")
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(svc),
	)
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&LoadSessionRequest{
		EventID:    "stale-event",
		ToolCallID: "call-1",
	})
	require.NoError(t, err)
	_, err = NewLoadTool().Call(ctx, args)
	require.Error(t, err)
	assert.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)
	assert.Equal(t, []string{"stale-event"}, anchors)
}

func TestLoadToolReturnsFallbackWindowError(t *testing.T) {
	sess := session.NewSession("app", "user", "sess")
	sess.Events = []event.Event{{
		ID: "evt-tool-result",
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role:   model.RoleTool,
					ToolID: "call-1",
				},
			}},
		},
	}}

	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		windowFunc: func(
			req session.EventWindowRequest,
		) (*session.EventWindow, error) {
			if req.AnchorEventID == "stale-event" {
				return nil, anchorEventNotFoundErr("stale-event")
			}
			return nil, assert.AnError
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(svc),
	)
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&LoadSessionRequest{
		EventID:    "stale-event",
		ToolCallID: "call-1",
	})
	require.NoError(t, err)
	_, err = NewLoadTool().Call(ctx, args)
	require.ErrorIs(t, err, assert.AnError)
}

func TestLoadToolReturnsSessionServiceFallbackError(t *testing.T) {
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		getSessionFunc: func(
			session.Key,
			...session.Option,
		) (*session.Session, error) {
			return nil, assert.AnError
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(session.NewSession("app", "user", "sess")),
		agent.WithInvocationSessionService(svc),
	)
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&LoadSessionRequest{ToolCallID: "call-1"})
	require.NoError(t, err)
	_, err = NewLoadTool().Call(ctx, args)
	require.ErrorIs(t, err, assert.AnError)
}

func TestToolCallIDLookupAndContentWindowBoundaries(t *testing.T) {
	id, err := toolResultEventIDByToolCallID(nil, &LoadSessionRequest{ToolCallID: "call-1"})
	require.NoError(t, err)
	assert.Empty(t, id)

	id, err = toolResultEventIDByToolCallID(session.NewSession("app", "user", "sess"), nil)
	require.NoError(t, err)
	assert.Empty(t, id)

	id, err = toolResultEventIDByToolCallID(session.NewSession("app", "user", "sess"), &LoadSessionRequest{})
	require.NoError(t, err)
	assert.Empty(t, id)

	partial := historyEvent("partial", model.NewToolMessage("call-1", "report", "unfinished"))
	partial.IsPartial = true
	id, err = toolResultEventIDByToolCallID(&session.Session{Events: []event.Event{partial}}, &LoadSessionRequest{ToolCallID: "call-1"})
	require.NoError(t, err)
	assert.Empty(t, id)

	offset, limit := normalizeContentWindow(-10, maxContentLimit+1)
	assert.Equal(t, 0, offset)
	assert.Equal(t, maxContentLimit, limit)
}

func TestLoadedMessagesContentPartsAndSlicingEdges(t *testing.T) {
	load := func(id string, created time.Time, msg model.Message, req loadContentWindow) (LoadedSessionMessage, bool) {
		req.AnchorEventID = id
		window := &session.EventWindow{Entries: []session.EventWindowEntry{{
			Event:     historyEvent(id, msg),
			CreatedAt: created,
		}}}
		messages := loadedMessagesFromWindow(window, req)
		if len(messages) == 0 {
			return LoadedSessionMessage{}, false
		}
		return messages[0], true
	}
	part1 := "  "
	part2 := "alpha"
	part3 := "beta"
	loaded, ok := load(
		"evt-parts",
		time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC),
		model.Message{
			ContentParts: []model.ContentPart{
				{},
				{Text: &part1},
				{Text: &part2},
				{Text: &part3},
			},
		},
		loadContentWindow{},
	)
	require.True(t, ok)
	assert.Equal(t, model.RoleAssistant, loaded.Role)
	assert.Equal(t, "alpha\nbeta", loaded.Content)

	_, ok = load(
		"evt-empty",
		time.Time{},
		model.Message{ContentParts: []model.ContentPart{{Text: &part1}}},
		loadContentWindow{},
	)
	assert.False(t, ok)

	_, ok = load(
		"evt-system",
		time.Time{},
		model.Message{Role: model.RoleSystem, Content: "system"},
		loadContentWindow{},
	)
	assert.False(t, ok)

	loaded, ok = load(
		"evt-tool",
		time.Time{},
		model.Message{
			Role:    model.RoleTool,
			ToolID:  "call-1",
			Content: "short",
		},
		loadContentWindow{AnchorEventID: "evt-tool", Limit: maxContentLimit},
	)
	require.True(t, ok)
	assert.Equal(t, "short", loaded.Content)
	assert.Equal(t, 5, loaded.ReturnedBytes)
	assert.False(t, loaded.ContentTruncated)

	loaded, ok = load(
		"evt-tool-parts",
		time.Time{},
		model.Message{
			Role: model.RoleTool,
			ContentParts: []model.ContentPart{
				{Text: &part2},
				{Text: &part3},
			},
			ToolID:   "call-parts",
			ToolName: "parts_tool",
		},
		loadContentWindow{AnchorEventID: "evt-tool-parts", Limit: 64},
	)
	require.True(t, ok)
	assert.Equal(t, "parts_tool: alpha\nbeta", loaded.Content)
	assert.Equal(t, len("alpha\nbeta"), loaded.ContentBytes)

	loaded, ok = load(
		"evt-slice",
		time.Time{},
		model.Message{
			Role:    model.RoleTool,
			ToolID:  "call-slice",
			Content: "0123456789",
		},
		loadContentWindow{ToolCallID: "call-slice", Offset: 3, Limit: 4},
	)
	require.True(t, ok)
	assert.Equal(t, "3456", loaded.Content)
	assert.Equal(t, 3, loaded.ContentOffset)
	assert.Equal(t, 4, loaded.ReturnedBytes)
	assert.True(t, loaded.ContentTruncated)

	sliced, start, returned, truncated := sliceContentByBytes("你好", 100, 3)
	assert.Empty(t, sliced)
	assert.Equal(t, len("你好"), start)
	assert.Equal(t, 0, returned)
	assert.True(t, truncated)

	sliced, start, returned, truncated = sliceContentByBytes("你a", 2, 1)
	assert.Equal(t, "你", sliced)
	assert.Equal(t, 0, start)
	assert.Equal(t, len("你"), returned)
	assert.True(t, truncated)
}

func TestToolResultSnippetTruncationFollowsVisibleSnippet(t *testing.T) {
	content := strings.Repeat("你", maxSnippetLength)
	result := session.EventSearchResult{
		Event: event.Event{
			ID: "evt-tool",
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleTool,
						ToolID:  "call-1",
						Content: content,
					},
				}},
			},
		},
	}

	_, _, contentBytes, isTool := toolResultMetadata(result.Event)
	require.True(t, isTool)
	require.Greater(t, contentBytes, maxSnippetLength)
	snippet, truncated := resultSnippetWithTruncation(result, nil)
	assert.Equal(t, content, snippet)
	assert.False(t, truncated)

	longResult := result
	longResult.Event.Response.Choices[0].Message.Content += "超"
	snippet, truncated = resultSnippetWithTruncation(longResult, nil)
	assert.True(t, strings.HasSuffix(snippet, "..."))
	assert.True(t, truncated)
}

func TestSearchHelperFunctions(t *testing.T) {
	assert.Equal(t, ScopeCurrentHidden, normalizeScope("unknown"))
	assert.Equal(t, ScopeCurrentSession, normalizeScope(" current_session "))
	assert.Equal(t, session.SearchModeHybrid, normalizeSearchMode(""))
	assert.Equal(t, session.SearchModeDense, normalizeSearchMode(session.SearchModeDense))
	assert.Equal(t, defaultSearchTopK, normalizeTopK(0))
	assert.Equal(t, maxSearchTopK, normalizeTopK(maxSearchTopK+3))

	queries := searchQueries("What did Alice say about budgets, timeline and risks?")
	require.NotEmpty(t, queries)
	assert.Contains(t, queries, "What did Alice say about budgets, timeline and risks?")
	assert.Contains(t, queries, "Alice say about budgets")

	assert.True(t, shouldBroadenSearch(
		"Alice and Bob",
		[]session.EventSearchResult{{Score: 0.9}},
		3,
	))
	assert.False(t, shouldBroadenSearch(
		"Alice",
		[]session.EventSearchResult{{Score: 0.9}, {Score: 0.8}},
		2,
	))
	assert.True(t, hasCompoundSearchIntent("Alice, Bob and Carol"))
	clauses := splitSearchClauses("Alice, Bob and Carol")
	require.Len(t, clauses, 3)
	assert.Equal(t, "Alice", clauses[0])
	assert.Equal(t, "Bob", trimSearchLeadIn(clauses[1]))
	assert.Equal(t, "Carol", clauses[2])
	assert.Equal(
		t,
		"Alice say about budgets",
		trimSearchLeadIn("What did Alice say about budgets"),
	)
	assert.NotEmpty(t, fallbackSearchQueries("What did Alice say about budget planning for April?"))
	assert.Equal(t, "budget planning april", keywordSearchQuery("budget planning for April"))
	assert.Equal(t, []string{"roadmap", "2025"}, keywordTokens("the roadmap for 2025"))
	assert.Equal(t, []string{"Budget", "2025"}, tokenizeSearchQuery("Budget/2025"))
	assert.True(t, containsDigit("v2"))
	assert.False(t, containsDigit("beta"))
	assert.Equal(t, 2, utf8Len("你好"))
	assert.Equal(t, []string{"alpha", "beta"}, dedupeStrings([]string{" alpha ", "beta", "alpha"}))
}

func TestSearchResultHelpers(t *testing.T) {
	inv := agent.NewInvocation(
		agent.WithInvocationSession(session.NewSession("app", "user", "sess")),
	)
	assert.Equal(t, ScopeCurrentHidden, resultScope(
		session.EventSearchResult{
			SessionKey: session.Key{SessionID: "sess"},
		},
		inv,
		ScopeCurrentHidden,
	))
	assert.Equal(t, ScopeOtherSessions, resultScope(
		session.EventSearchResult{
			SessionKey: session.Key{SessionID: "other"},
		},
		inv,
		ScopeCurrentHidden,
	))

	window := &session.EventWindow{
		AnchorEventID: "evt-2",
		Entries: []session.EventWindowEntry{
			{
				Event: event.Event{
					ID: "evt-1",
					Response: &model.Response{
						Choices: []model.Choice{{
							Message: model.Message{
								Role:    model.RoleUser,
								Content: "first line",
							},
						}},
					},
				},
			},
			{
				Event: event.Event{
					ID: "evt-2",
					Response: &model.Response{
						Choices: []model.Choice{{
							Message: model.Message{
								Role:    model.RoleAssistant,
								Content: "second line",
							},
						}},
					},
				},
			},
		},
	}
	assert.Contains(t, windowSnippet(window), "[match] assistant: second line")
	assert.Equal(t, "a...", compactSnippetText("abcdef", 4))
	assert.Empty(t, compactSnippetText("abcdef", 0))

	result := session.EventSearchResult{
		Event: event.Event{
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "fallback text",
					},
				}},
			},
		},
	}
	assert.Equal(t, "fallback text", resultSnippet(result, nil))
	assert.Equal(t, "<empty>", resultSnippet(session.EventSearchResult{}, nil))

	contextMessages := searchResultContext(window)
	require.Len(t, contextMessages, 2)
	assert.Equal(t, "evt-2", contextMessages[1].EventID)

	windowSvc := &mockSessionService{
		window: &session.EventWindow{
			AnchorEventID: "evt-2",
			Entries:       window.Entries,
		},
	}
	searchWindow := searchResultWindow(
		context.Background(),
		windowSvc,
		session.EventSearchResult{
			SessionKey: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			Event: event.Event{ID: "evt-2"},
		},
		0,
	)
	require.NotNil(t, searchWindow)
	assert.Equal(t, "evt-2", searchWindow.AnchorEventID)
	assert.Nil(t, searchResultWindow(
		context.Background(),
		windowSvc,
		session.EventSearchResult{},
		searchExpandedHits,
	))

	windowSvc.windowErr = assert.AnError
	assert.Nil(t, searchResultWindow(
		context.Background(),
		windowSvc,
		session.EventSearchResult{
			SessionKey: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			Event: event.Event{ID: "evt-2"},
		},
		0,
	))
}

func TestMergeSearchResultsAndLexicalScore(t *testing.T) {
	current := []session.EventSearchResult{
		{
			SessionKey:     session.Key{SessionID: "sess-a"},
			Event:          event.Event{ID: "evt-1"},
			Score:          0.6,
			EventCreatedAt: time.Date(2025, 4, 7, 10, 0, 0, 0, time.UTC),
		},
	}
	incoming := []session.EventSearchResult{
		{
			SessionKey:     session.Key{SessionID: "sess-a"},
			Event:          event.Event{ID: "evt-1"},
			Score:          0.9,
			EventCreatedAt: time.Date(2025, 4, 7, 10, 1, 0, 0, time.UTC),
		},
		{
			SessionKey:     session.Key{SessionID: "sess-b"},
			Event:          event.Event{ID: "evt-2"},
			Score:          0.7,
			EventCreatedAt: time.Date(2025, 4, 7, 10, 2, 0, 0, time.UTC),
		},
	}
	merged := mergeSearchResults(current, incoming, session.SearchModeHybrid)
	require.Len(t, merged, 2)
	assert.Equal(t, "sess-a", merged[0].SessionKey.SessionID)
	assert.Equal(t, 0.9, merged[0].Score)
	assert.Greater(t, lexicalEventScore(
		"budget planning",
		[]string{"budget", "planning"},
		"The budget planning discussion moved to Friday.",
	), 0.0)
	assert.Zero(t, lexicalEventScore(
		"budget planning",
		[]string{"budget", "planning"},
		"Unrelated topic",
	))
}

func TestSearchWithFallback_UsesSecondaryQueries(t *testing.T) {
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		searchFunc: func(
			req session.EventSearchRequest,
		) ([]session.EventSearchResult, error) {
			if req.Query == "alice budget planning april" {
				return []session.EventSearchResult{{
					SessionKey: session.Key{SessionID: "sess-a"},
					Event:      event.Event{ID: "evt-1"},
					Score:      0.9,
				}}, nil
			}
			return nil, nil
		},
	}

	results, err := searchWithFallback(
		context.Background(),
		svc,
		session.EventSearchRequest{
			Query:      "What did Alice say about budget planning for April?",
			MaxResults: 5,
		},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.GreaterOrEqual(t, len(svc.searchReqs), 2)
}

func TestLexicalScanSessionEvents_HonorsCutoffAndTopK(t *testing.T) {
	base := time.Date(2025, 4, 7, 9, 0, 0, 0, time.UTC)
	sess := session.NewSession("app", "user", "sess")
	sess.Events = []event.Event{
		{
			ID:        "evt-1",
			Timestamp: base,
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "Budget planning moved to Friday.",
					},
				}},
			},
		},
		{
			ID:        "evt-2",
			Timestamp: base.Add(time.Minute),
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "Budget planning moved to Thursday.",
					},
				}},
			},
		},
		{
			ID:        "evt-3",
			Timestamp: base.Add(2 * time.Minute),
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "Unrelated topic.",
					},
				}},
			},
		},
	}

	results := lexicalScanSessionEvents(
		sess,
		session.Key{
			AppName:   "app",
			UserID:    "user",
			SessionID: "sess",
		},
		"budget planning friday",
		"",
		session.NewSummaryBoundary("", base.Add(90*time.Second)),
		1,
	)
	require.Len(t, results, 1)
	assert.Equal(t, "evt-1", results[0].Event.ID)
}

func TestLexicalScanSessionEvents_HonorsFilterKey(t *testing.T) {
	base := time.Date(2025, 4, 7, 9, 0, 0, 0, time.UTC)
	sess := session.NewSession("app", "user", "sess")
	sess.Events = []event.Event{
		{
			ID:        "evt-branch-a",
			Timestamp: base,
			FilterKey: "branch/a",
			Version:   event.CurrentVersion,
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "Budget planning moved to Friday.",
					},
				}},
			},
		},
		{
			ID:        "evt-branch-b",
			Timestamp: base.Add(time.Minute),
			FilterKey: "branch/b",
			Version:   event.CurrentVersion,
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "Budget planning moved to Monday.",
					},
				}},
			},
		},
	}

	results := lexicalScanSessionEvents(
		sess,
		session.Key{AppName: "app", UserID: "user", SessionID: "sess"},
		"budget planning",
		"branch/a",
		nil,
		5,
	)
	require.Len(t, results, 1)
	assert.Equal(t, "evt-branch-a", results[0].Event.ID)
}

func TestSearchCurrentSession_UsesBackendResults(t *testing.T) {
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		searchResults: []session.EventSearchResult{{
			SessionKey: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			Event:          event.Event{ID: "evt-1"},
			EventCreatedAt: time.Date(2025, 4, 7, 9, 0, 0, 0, time.UTC),
			Score:          0.9,
		}},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(session.NewSession("app", "user", "sess")),
		agent.WithInvocationSessionService(svc),
		agent.WithInvocationEventFilterKey("branch/a"),
	)

	results, err := searchCurrentSession(
		context.Background(),
		svc,
		inv,
		&SearchSessionRequest{
			Query:      "budget planning",
			TopK:       3,
			SearchMode: session.SearchModeDense,
		},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, session.SearchModeDense, svc.lastSearchReq.SearchMode)
	assert.Equal(t, "branch/a", svc.lastSearchReq.FilterKey)
}

func TestSearchCurrentSession_FallsBackToScan(t *testing.T) {
	createdAt := time.Date(2025, 4, 7, 9, 0, 0, 0, time.UTC)
	storedSession := session.NewSession("app", "user", "sess")
	storedSession.Events = []event.Event{
		{
			ID:        "evt-scan",
			Timestamp: createdAt,
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "Budget planning moved to Friday.",
					},
				}},
			},
		},
	}
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		searchFunc: func(
			req session.EventSearchRequest,
		) ([]session.EventSearchResult, error) {
			return nil, nil
		},
		getSessionFunc: func(
			key session.Key,
			_ ...session.Option,
		) (*session.Session, error) {
			return storedSession, nil
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(session.NewSession("app", "user", "sess")),
		agent.WithInvocationSessionService(svc),
	)

	results, err := searchCurrentSession(
		context.Background(),
		svc,
		inv,
		&SearchSessionRequest{Query: "budget planning friday"},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "evt-scan", results[0].Event.ID)
}

func TestSearchCurrentHidden_WithoutSummaryReturnsNil(t *testing.T) {
	svc := &mockSessionService{Service: sessioninmemory.NewSessionService()}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(session.NewSession("app", "user", "sess")),
		agent.WithInvocationSessionService(svc),
	)
	results, err := searchCurrentHidden(
		context.Background(),
		svc,
		inv,
		&SearchSessionRequest{Query: "budget planning"},
	)
	require.NoError(t, err)
	assert.Nil(t, results)
	assert.Empty(t, svc.searchReqs)
}

func TestSearchAllSessions_DedupesAndRespectsTopK(t *testing.T) {
	summaryUpdatedAt := time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC)
	sess := session.NewSession(
		"app",
		"user",
		"sess",
		session.WithSessionSummaries(map[string]*session.Summary{
			"": {Summary: "summary", UpdatedAt: summaryUpdatedAt},
		}),
	)
	sess.SetState(
		summaryLastIncludedTsKey,
		[]byte(summaryUpdatedAt.Add(-time.Minute).Format(time.RFC3339Nano)),
	)
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		searchFunc: func(
			req session.EventSearchRequest,
		) ([]session.EventSearchResult, error) {
			if len(req.ExcludeSessionIDs) > 0 {
				return []session.EventSearchResult{
					{
						SessionKey: session.Key{SessionID: "sess"},
						Event:      event.Event{ID: "evt-dup"},
						Score:      0.91,
					},
					{
						SessionKey: session.Key{SessionID: "other"},
						Event:      event.Event{ID: "evt-other"},
						Score:      0.89,
					},
				}, nil
			}
			return []session.EventSearchResult{{
				SessionKey: session.Key{SessionID: "sess"},
				Event:      event.Event{ID: "evt-dup"},
				Score:      0.95,
			}}, nil
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(svc),
	)

	results, err := searchAllSessions(
		context.Background(),
		svc,
		inv,
		&SearchSessionRequest{
			Query: "budget planning",
			TopK:  1,
		},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "evt-dup", results[0].Event.ID)
}

func TestSearchCurrentSessionByScanAndAllSessions(t *testing.T) {
	summaryUpdatedAt := time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC)
	hiddenCreatedAt := summaryUpdatedAt.Add(-time.Minute)
	otherCreatedAt := summaryUpdatedAt.Add(-2 * time.Minute)

	storedSession := session.NewSession("app", "user", "sess")
	storedSession.Events = []event.Event{
		{
			ID:        "evt-hidden",
			Timestamp: hiddenCreatedAt,
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "Budget planning moved to Friday.",
					},
				}},
			},
		},
	}

	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		searchFunc: func(
			req session.EventSearchRequest,
		) ([]session.EventSearchResult, error) {
			if len(req.ExcludeSessionIDs) > 0 {
				return []session.EventSearchResult{{
					SessionKey: session.Key{
						AppName:   "app",
						UserID:    "user",
						SessionID: "other-sess",
					},
					EventCreatedAt: otherCreatedAt,
					Event:          event.Event{ID: "evt-other"},
					Score:          0.82,
				}}, nil
			}
			return nil, nil
		},
		getSessionFunc: func(
			key session.Key,
			_ ...session.Option,
		) (*session.Session, error) {
			require.Equal(t, "sess", key.SessionID)
			return storedSession, nil
		},
	}

	currentSession := session.NewSession(
		"app",
		"user",
		"sess",
		session.WithSessionSummaries(map[string]*session.Summary{
			"": {
				Summary:   "summary",
				UpdatedAt: summaryUpdatedAt,
			},
		}),
	)
	inv := agent.NewInvocation(
		agent.WithInvocationSession(currentSession),
		agent.WithInvocationSessionService(svc),
	)

	currentResults, err := searchCurrentSessionByScan(
		context.Background(),
		inv,
		&SearchSessionRequest{
			Query: "budget planning friday",
			TopK:  2,
		},
	)
	require.NoError(t, err)
	require.Len(t, currentResults, 1)
	assert.Equal(t, "evt-hidden", currentResults[0].Event.ID)

	allResults, err := searchAllSessions(
		context.Background(),
		svc,
		inv,
		&SearchSessionRequest{
			Query: "budget planning friday",
			TopK:  3,
		},
	)
	require.NoError(t, err)
	require.Len(t, allResults, 2)
	assert.ElementsMatch(
		t,
		[]string{"sess", "other-sess"},
		[]string{
			allResults[0].SessionKey.SessionID,
			allResults[1].SessionKey.SessionID,
		},
	)
}

func TestSearchHelpers_EdgeBranches(t *testing.T) {
	assert.Equal(t, session.SearchModeHybrid, normalizeSearchMode("invalid"))
	assert.Equal(t, "current_hidden", normalizeScope(""))
	assert.Equal(t, []string{"alpha", "beta"}, dedupeStrings([]string{"", "alpha", "beta", "alpha"}))
	assert.Nil(t, dedupeStrings(nil))

	before, after := normalizeWindowSize(-2, -3)
	assert.Equal(t, defaultWindowBefore, before)
	assert.Equal(t, defaultWindowAfter, after)

	before, after = normalizeWindowSize(4, 4)
	assert.Equal(t, 2, before)
	assert.Equal(t, 2, after)

	assert.Nil(t, searchQueries(""))
	assert.Nil(t, fallbackSearchQueries("the and or"))
	assert.NotEmpty(
		t,
		fallbackSearchQueries("alpha beta gamma delta epsilon zeta eta theta iota"),
	)
	assert.Empty(t, keywordSearchQuery("the and or"))
	assert.Nil(t, keywordTokens("the and or"))

	assert.Nil(t, lexicalScanSessionEvents(nil, session.Key{}, "alpha", "", nil, 1))
	assert.Nil(t, lexicalScanSessionEvents(session.NewSession("app", "user", "sess"), session.Key{}, "", "", nil, 1))

	assert.Zero(
		t,
		lexicalEventScore(
			"alpha beta gamma",
			[]string{"alpha", "beta", "gamma"},
			"alpha only",
		),
	)

	assert.Equal(t, "", compactSnippetText("abcdef", -1))
	assert.Equal(t, "abc", compactSnippetText("abcdef", 3))
	assert.Equal(t, "", windowSnippet(nil))
	assert.Equal(t, "", windowSnippet(&session.EventWindow{}))
}

func TestSearchSessionHistory_AndScanErrorBranches(t *testing.T) {
	summaryUpdatedAt := time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC)
	sess := session.NewSession(
		"app",
		"user",
		"sess",
		session.WithSessionSummaries(map[string]*session.Summary{
			"": {Summary: "summary", UpdatedAt: summaryUpdatedAt},
		}),
	)
	sess.SetState(
		summaryLastIncludedTsKey,
		[]byte(summaryUpdatedAt.Add(-time.Minute).Format(time.RFC3339Nano)),
	)

	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		searchFunc: func(
			req session.EventSearchRequest,
		) ([]session.EventSearchResult, error) {
			switch {
			case len(req.SessionIDs) > 0:
				return []session.EventSearchResult{{
					SessionKey: session.Key{SessionID: req.SessionIDs[0]},
					Event:      event.Event{ID: "evt-current"},
					Score:      0.9,
				}}, nil
			case len(req.ExcludeSessionIDs) > 0:
				return []session.EventSearchResult{{
					SessionKey: session.Key{SessionID: "evt-other-sess"},
					Event:      event.Event{ID: "evt-other"},
					Score:      0.8,
				}}, nil
			default:
				return nil, assert.AnError
			}
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationSessionService(svc),
	)

	results, err := searchSessionHistory(
		context.Background(),
		svc,
		inv,
		ScopeCurrentSession,
		&SearchSessionRequest{Query: "alpha"},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "evt-current", results[0].Event.ID)

	results, err = searchSessionHistory(
		context.Background(),
		svc,
		inv,
		ScopeOtherSessions,
		&SearchSessionRequest{Query: "alpha"},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "evt-other", results[0].Event.ID)

	results, err = searchSessionHistory(
		context.Background(),
		svc,
		inv,
		ScopeAllSessions,
		&SearchSessionRequest{Query: "alpha", TopK: 2},
	)
	require.NoError(t, err)
	require.Len(t, results, 2)

	_, err = searchAllSessions(
		context.Background(),
		svc,
		agent.NewInvocation(
			agent.WithInvocationSession(session.NewSession("", "user", "sess")),
		),
		&SearchSessionRequest{Query: "alpha"},
	)
	require.Error(t, err)

	_, err = searchCurrentSession(
		context.Background(),
		svc,
		nil,
		&SearchSessionRequest{Query: "alpha"},
	)
	require.Error(t, err)

	_, err = searchCurrentSessionScan(
		context.Background(),
		&agent.Invocation{
			Session: session.NewSession("", "user", "sess"),
			SessionService: &mockSessionService{
				Service: sessioninmemory.NewSessionService(),
			},
		},
		&SearchSessionRequest{Query: "alpha"},
		nil,
	)
	require.Error(t, err)

	_, err = searchCurrentSessionScan(
		context.Background(),
		&agent.Invocation{
			Session: session.NewSession("app", "user", "sess"),
			SessionService: &mockSessionService{
				Service: sessioninmemory.NewSessionService(),
				getSessionFunc: func(
					session.Key,
					...session.Option,
				) (*session.Session, error) {
					return nil, assert.AnError
				},
			},
		},
		&SearchSessionRequest{Query: "alpha"},
		nil,
	)
	require.Error(t, err)

	results, err = searchCurrentSessionScan(
		context.Background(),
		&agent.Invocation{
			Session: session.NewSession("app", "user", "sess"),
			SessionService: &mockSessionService{
				Service: sessioninmemory.NewSessionService(),
				getSessionFunc: func(
					session.Key,
					...session.Option,
				) (*session.Session, error) {
					return nil, nil
				},
			},
		},
		&SearchSessionRequest{Query: "alpha"},
		nil,
	)
	require.NoError(t, err)
	assert.Nil(t, results)
}

func TestNewSearchAndLoadTool_NilPayloads(t *testing.T) {
	inv := &agent.Invocation{
		Session: session.NewSession("app", "user", "sess"),
		SessionService: &mockSessionService{
			Service: sessioninmemory.NewSessionService(),
			window:  &session.EventWindow{},
		},
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	searchResult, err := NewSearchTool().Call(ctx, []byte("null"))
	require.NoError(t, err)
	searchResp, ok := searchResult.(*SearchSessionResponse)
	require.True(t, ok)
	assert.Empty(t, searchResp.Query)
	assert.Empty(t, searchResp.Results)

	_, err = NewLoadTool().Call(ctx, []byte("null"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "event_id is required")
}

func TestLoadTool_ErrorPaths(t *testing.T) {
	inv := &agent.Invocation{
		Session:        session.NewSession("app", "user", "sess"),
		SessionService: &mockSessionService{Service: sessioninmemory.NewSessionService()},
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&LoadSessionRequest{})
	require.NoError(t, err)
	_, err = NewLoadTool().Call(ctx, args)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "event_id is required")

	svc := &mockSessionService{
		Service:   sessioninmemory.NewSessionService(),
		windowErr: assert.AnError,
	}
	ctx = agent.NewInvocationContext(context.Background(), &agent.Invocation{
		Session:        session.NewSession("app", "user", "sess"),
		SessionService: svc,
	})
	args, err = json.Marshal(&LoadSessionRequest{EventID: "evt-1"})
	require.NoError(t, err)
	_, err = NewLoadTool().Call(ctx, args)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "session load tool")

	args, err = json.Marshal(&LoadSessionRequest{ToolCallID: "missing-call"})
	require.NoError(t, err)
	_, err = NewLoadTool().Call(ctx, args)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tool_call_id")
	assert.Contains(t, err.Error(), "not found")
}

func TestLoadedMessagesFromWindowSkipsUnmatchedToolResultContentParts(t *testing.T) {
	part1 := strings.Repeat("a", 1024)
	part2 := strings.Repeat("b", 1024)
	measure := func(unrelatedCount int) float64 {
		msgs := make([]model.Message, 0, unrelatedCount+1)
		msgs = append(msgs, model.NewToolMessage("target", "lookup", "0123456789"))
		for i := 0; i < unrelatedCount; i++ {
			msgs = append(msgs, model.Message{
				Role:     model.RoleTool,
				ToolID:   fmt.Sprintf("other-%d", i),
				ToolName: "large_tool",
				ContentParts: []model.ContentPart{
					{Type: model.ContentTypeText, Text: &part1},
					{Type: model.ContentTypeText, Text: &part2},
				},
			})
		}
		window := &session.EventWindow{
			AnchorEventID: "evt-parallel",
			Entries: []session.EventWindowEntry{{
				Event: historyEvent("evt-parallel", msgs...),
			}},
		}
		req := loadContentWindow{
			AnchorEventID: "evt-parallel",
			ToolCallID:    "target",
			Limit:         4,
		}
		var loaded []LoadedSessionMessage
		allocs := testing.AllocsPerRun(10, func() {
			loaded = loadedMessagesFromWindow(window, req)
		})
		require.Len(t, loaded, 1)
		assert.Equal(t, "0123", loaded[0].Content)
		assert.Equal(t, "target", loaded[0].ToolCallID)
		return allocs
	}

	small, large := measure(1), measure(32)
	assert.LessOrEqual(t, large, small, "unrelated multi-part tool results must not add allocations")
}

func TestLoadToolBoundsMultipartNeighborAllocations(t *testing.T) {
	left, right := strings.Repeat("a", 512<<10), strings.Repeat("b", 512<<10)
	neighbors := []model.Message{model.NewToolMessage("short", "", "head")}
	for i := 0; i < 15; i++ {
		neighbors = append(neighbors, model.Message{
			Role: model.RoleTool, ToolID: fmt.Sprintf("large-%d", i),
			ContentParts: []model.ContentPart{
				{Type: model.ContentTypeText, Text: &left},
				{Type: model.ContentTypeImage},
				{Type: model.ContentTypeText, Text: &right},
			},
		})
	}
	ctx, _ := historyContext(t,
		historyEvent("before", neighbors...),
		historyEvent("anchor", model.NewToolMessage("target", "", "0123456789")),
	)
	req := LoadSessionRequest{EventID: "anchor", ToolCallID: "target", ContentLimit: 4}
	// A single full join already costs more than 1 MiB. Allocation counts
	// alone cannot distinguish that join from a short preview.
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got := loadHistory(t, ctx, req)
	runtime.ReadMemStats(&after)
	require.Len(t, got, len(neighbors)+1)
	assert.Equal(t, "head", got[0].Content)
	for i, msg := range got[1:len(neighbors)] {
		assert.Equal(t, neighbors[i+1].ToolID, msg.ToolCallID)
		assert.Equal(t, "aaaa", msg.Content)
		assert.Equal(t, len(left)+1+len(right), msg.ContentBytes)
		assert.Equal(t, 4, msg.ReturnedBytes)
		assert.True(t, msg.ContentTruncated)
	}
	assert.Equal(t, "0123", got[len(neighbors)].Content)
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20))
}

func TestSearchResultContextBoundsMultipartAllocations(t *testing.T) {
	first, last := "head", strings.Repeat("x", 1<<20)
	match := model.Message{
		Role: model.RoleTool, ToolID: "match",
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText, Text: &first},
			{Type: model.ContentTypeText, Text: &last},
		},
	}
	window := &session.EventWindow{
		AnchorEventID: "hit",
		Entries: []session.EventWindowEntry{
			{Event: historyEvent("hit", match)},
			{Event: historyEvent("after", model.NewToolMessage("short", "", "ok"))},
		},
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got := searchResultContext(window)
	runtime.ReadMemStats(&after)

	require.Len(t, got, 2)
	// The search hit shares the preview budget with its neighbors.
	want := toolPreviewBudget - len("ok")
	assert.Equal(t, first+"\n"+last[:want-len(first)-1], got[0].Content)
	assert.Equal(t, len(first)+1+len(last), got[0].ContentBytes)
	assert.Equal(t, want, got[0].ReturnedBytes)
	assert.True(t, got[0].ContentTruncated)
	assert.Equal(t, "ok", got[1].Content)
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(len(last)))
}

func TestSearchToolBoundsMultipartToolResultAllocations(t *testing.T) {
	left, right := strings.Repeat("a", 512<<10), strings.Repeat("b", 512<<10)
	joined := left + "\n" + right
	multipartMsgs := []model.Message{model.NewToolMessage("short", "first", "head")}
	singleMsgs := []model.Message{model.NewToolMessage("short", "first", "head")}
	for i := 0; i < 15; i++ {
		toolID := fmt.Sprintf("large-%d", i)
		toolName := fmt.Sprintf("tool_%d", i)
		multipartMsgs = append(multipartMsgs, model.Message{
			Role:     model.RoleTool,
			ToolID:   toolID,
			ToolName: toolName,
			ContentParts: []model.ContentPart{
				{Type: model.ContentTypeText, Text: &left},
				{Type: model.ContentTypeImage},
				{Type: model.ContentTypeText, Text: &right},
			},
		})
		singleMsgs = append(singleMsgs, model.NewToolMessage(toolID, toolName, joined))
	}

	multipartEvt := historyEvent("evt-hit", multipartMsgs...)
	singleEvt := historyEvent("evt-hit", singleMsgs...)
	caption := model.Message{Role: model.RoleUser, ToolID: multipartMsgs[1].ToolID, Content: "image caption"}
	captionEvt := historyEvent("evt-hit", append(multipartMsgs, caption)...)

	// toolResultMetadata should compute exact byte length with zero allocations.
	_, _, wantBytes, wantOK := toolResultMetadata(singleEvt)
	var gotBytes int
	var gotOK bool
	metaAllocs := testing.AllocsPerRun(10, func() {
		_, _, gotBytes, gotOK = toolResultMetadata(multipartEvt)
	})
	assert.True(t, wantOK)
	assert.Equal(t, wantOK, gotOK)
	assert.Equal(t, wantBytes, gotBytes)
	assert.Equal(t, 0.0, metaAllocs)

	runSearch := func(evt event.Event, withWindow bool) (*SearchSessionResponse, uint64) {
		key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
		svc := &mockSessionService{
			Service: sessioninmemory.NewSessionService(),
			searchResults: []session.EventSearchResult{{
				SessionKey: key,
				Event:      evt,
				Role:       model.RoleTool,
				Text:       "first: head",
				Score:      0.9,
			}},
		}
		if withWindow {
			svc.window = &session.EventWindow{
				SessionKey:    key,
				AnchorEventID: evt.ID,
				Entries:       []session.EventWindowEntry{{Event: evt}},
			}
		} else {
			svc.windowErr = session.ErrEventWindowAnchorNotFound
		}
		ctx := agent.NewInvocationContext(context.Background(), &agent.Invocation{
			Session:        session.NewSession("app", "user", "sess"),
			SessionService: svc,
		})
		args, err := json.Marshal(&SearchSessionRequest{Query: "head", Scope: ScopeCurrentSession})
		require.NoError(t, err)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		res, err := NewSearchTool().Call(ctx, args)
		runtime.ReadMemStats(&after)
		require.NoError(t, err)
		return res.(*SearchSessionResponse), after.TotalAlloc - before.TotalAlloc
	}

	for _, withWindow := range []bool{true, false} {
		wantResp, _ := runSearch(singleEvt, withWindow)
		for _, evt := range []event.Event{multipartEvt, captionEvt} {
			gotResp, allocBytes := runSearch(evt, withWindow)
			assert.Equal(t, wantResp, gotResp)
			assert.Less(t, allocBytes, uint64(1<<20))
		}
	}
}

func TestCompactSnippetMessageMatchesHistoryText(t *testing.T) {
	blank := "   \t\n  "
	p1 := "  alpha\tbeta  "
	p2 := "  中文\n内容  "
	p3 := "tail"
	msgs := []model.Message{
		{Role: model.RoleTool, Content: "  hello   world  "},
		{Role: model.RoleTool, ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText, Text: &blank},
			{Type: model.ContentTypeImage},
			{Type: model.ContentTypeText, Text: &p1},
			{Type: model.ContentTypeText, Text: &blank},
			{Type: model.ContentTypeText, Text: &p2},
			{Type: model.ContentTypeText, Text: &p3},
			{Type: model.ContentTypeText, Text: &blank},
		}},
		{Role: model.RoleTool, ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText, Text: &blank},
		}},
		{Role: model.RoleAssistant, Content: "ignored", ToolCalls: []model.ToolCall{{ID: "c1"}}},
	}
	for _, prefix := range []string{"", "read: "} {
		for _, msg := range msgs {
			joined := message.HistoryText(&msg)
			for _, limit := range []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 12, 16, 24, 96} {
				wantBody, wantCut := compactSnippetWithPrefix(prefix, joined, limit)
				gotBody, gotCut := compactSnippetMessage(prefix, &msg, limit)
				if len(msg.ToolCalls) > 0 {
					assert.Empty(t, gotBody)
					assert.False(t, gotCut)
					continue
				}
				assert.Equal(t, wantBody, gotBody, "prefix=%q limit=%d", prefix, limit)
				assert.Equal(t, wantCut, gotCut, "prefix=%q limit=%d", prefix, limit)
			}
		}
	}
}

func TestLoadToolMultipartNeighborBoundaries(t *testing.T) {
	first, blank, last := " ab ", "  ", " 中文 "
	neighbor := model.Message{
		Role: model.RoleTool, ToolID: "neighbor", ToolName: "read",
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText, Text: &first},
			{Type: model.ContentTypeText, Text: &blank},
			{Type: model.ContentTypeImage},
			{Type: model.ContentTypeText, Text: &last},
		},
	}
	ctx, _ := historyContext(t,
		historyEvent("anchor", model.NewToolMessage("target", "", "0123456789")),
		// The shorter result gets its budget first, but the preview must stay in place.
		historyEvent("after", neighbor, model.NewToolMessage("short", "", "x")),
	)
	for _, tc := range []struct {
		limit int
		want  string
	}{
		{2, "ab"},
		{3, "ab\n"},
		{5, "ab\n"},
		{6, "ab\n中"},
		{9, "read: ab\n中文"},
	} {
		got := loadHistory(t, ctx, LoadSessionRequest{EventID: "anchor", ContentOffset: 1, ContentLimit: tc.limit})
		require.Len(t, got, 3)
		assert.Equal(t, tc.want, got[1].Content)
		assert.Equal(t, len("ab\n中文"), got[1].ContentBytes)
		assert.Equal(t, len(strings.TrimPrefix(tc.want, "read: ")), got[1].ReturnedBytes)
		assert.Zero(t, got[1].ContentOffset)
		assert.Equal(t, tc.limit < len("ab\n中文"), got[1].ContentTruncated)
		assert.Equal(t, "x", got[2].Content)
	}
}

func TestToolResultEventIDByToolCallID_ZeroCopyAndConcurrent(t *testing.T) {
	sess := session.NewSession("app", "user", "sess")
	events := make([]event.Event, 0, 1000)
	for i := 0; i < 999; i++ {
		events = append(events, historyEvent(
			fmt.Sprintf("evt-%d", i),
			model.NewUserMessage("msg"),
		))
	}
	events = append(events, historyEvent(
		"evt-latest",
		model.NewToolMessage("call-latest", "lookup", "ok"),
	))
	sess.Events = events

	req := &LoadSessionRequest{ToolCallID: "call-latest"}
	var gotID string
	var gotErr error
	allocs := testing.AllocsPerRun(10, func() {
		gotID, gotErr = toolResultEventIDByToolCallID(sess, req)
	})
	require.NoError(t, gotErr)
	assert.Equal(t, "evt-latest", gotID)
	assert.Equal(t, 0.0, allocs, "lookup should scan under RLock without copying Events")

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			evt := historyEvent(
				fmt.Sprintf("evt-live-%d", i),
				model.NewToolMessage(fmt.Sprintf("call-live-%d", i), "lookup", "ok"),
			)
			sess.EventMu.Lock()
			sess.Events = append(sess.Events, evt)
			sess.EventMu.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			id, err := toolResultEventIDByToolCallID(sess, req)
			assert.NoError(t, err)
			assert.Equal(t, "evt-latest", id)
		}
	}()
	go func() {
		defer wg.Done()
		staleReq := &LoadSessionRequest{EventID: "evt-stale", ToolCallID: "call-latest"}
		for i := 0; i < 200; i++ {
			id, err := toolResultEventIDByToolCallID(sess, staleReq)
			assert.NoError(t, err)
			assert.Equal(t, "evt-latest", id)
		}
	}()
	wg.Wait()
}
