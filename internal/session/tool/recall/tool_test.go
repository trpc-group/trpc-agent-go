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
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/artifact"
	artifactinmemory "trpc.group/trpc-go/trpc-agent-go/artifact/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/event"
	sessionext "trpc.group/trpc-go/trpc-agent-go/internal/session/externalization"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	sessioninmemory "trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

type mockSessionService struct {
	session.Service
	searchResults  []session.EventSearchResult
	searchErr      error
	searchFunc     func(session.EventSearchRequest) ([]session.EventSearchResult, error)
	searchReqs     []session.EventSearchRequest
	getSessionFunc func(session.Key, ...session.Option) (*session.Session, error)
	lastSearchReq  session.EventSearchRequest
	window         *session.EventWindow
	windowErr      error
	windowFunc     func(session.EventWindowRequest) (*session.EventWindow, error)
	lastWindowReq  session.EventWindowRequest
}

func (m *mockSessionService) SearchEvents(
	_ context.Context,
	req session.EventSearchRequest,
) ([]session.EventSearchResult, error) {
	m.searchReqs = append(m.searchReqs, req)
	m.lastSearchReq = req
	if m.searchFunc != nil {
		return m.searchFunc(req)
	}
	return m.searchResults, m.searchErr
}

func (m *mockSessionService) GetSession(
	_ context.Context,
	key session.Key,
	opts ...session.Option,
) (*session.Session, error) {
	if m.getSessionFunc != nil {
		return m.getSessionFunc(key, opts...)
	}
	return m.Service.GetSession(context.Background(), key, opts...)
}

func (m *mockSessionService) GetEventWindow(
	_ context.Context,
	req session.EventWindowRequest,
) (*session.EventWindow, error) {
	m.lastWindowReq = req
	if m.windowFunc != nil {
		return m.windowFunc(req)
	}
	return m.window, m.windowErr
}

func TestSearchTool_CurrentHidden(t *testing.T) {
	summaryUpdatedAt := time.Date(2025, 4, 7, 10, 0, 0, 0, time.UTC)
	createdAt := summaryUpdatedAt.Add(-time.Minute)
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		searchResults: []session.EventSearchResult{
			{
				SessionKey: session.Key{
					AppName:   "app",
					UserID:    "user",
					SessionID: "sess",
				},
				EventCreatedAt: createdAt,
				Event: event.Event{
					ID: "evt-1",
					Response: &model.Response{
						Choices: []model.Choice{
							{
								Message: model.Message{
									Role:    model.RoleAssistant,
									Content: "remembered detail",
								},
							},
						},
					},
				},
				Role:  model.RoleAssistant,
				Text:  "assistant: remembered detail",
				Score: 0.91,
			},
		},
		window: &session.EventWindow{
			SessionKey: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			AnchorEventID: "evt-1",
			Entries: []session.EventWindowEntry{
				{
					Event: event.Event{
						ID: "evt-0",
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										Role:    model.RoleUser,
										Content: "what happened earlier?",
									},
								},
							},
						},
					},
					CreatedAt: createdAt.Add(-time.Minute),
				},
				{
					Event: event.Event{
						ID: "evt-1",
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										Role:    model.RoleAssistant,
										Content: "remembered detail",
									},
								},
							},
						},
					},
					CreatedAt: createdAt,
				},
				{
					Event: event.Event{
						ID: "evt-2",
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										Role:    model.RoleUser,
										Content: "thanks, that helps",
									},
								},
							},
						},
					},
					CreatedAt: createdAt.Add(time.Minute),
				},
			},
		},
	}

	inv := &agent.Invocation{
		Session: session.NewSession(
			"app",
			"user",
			"sess",
			session.WithSessionSummaries(map[string]*session.Summary{
				"": {
					Summary:   "summary",
					UpdatedAt: summaryUpdatedAt,
				},
			}),
		),
		SessionService: svc,
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&SearchSessionRequest{
		Query: "remembered detail",
		Scope: ScopeCurrentHidden,
	})
	require.NoError(t, err)

	result, err := NewSearchTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*SearchSessionResponse)
	require.True(t, ok)
	require.Len(t, resp.Results, 1)
	assert.Equal(t, "evt-1", resp.Results[0].EventID)
	assert.Equal(t, ScopeCurrentHidden, resp.Results[0].Scope)
	assert.Equal(
		t,
		"user: what happened earlier?\n[match] assistant: remembered detail\nuser: thanks, that helps",
		resp.Results[0].Snippet,
	)
	require.Len(t, resp.Results[0].Context, 3)
	assert.Equal(t, "evt-0", resp.Results[0].Context[0].EventID)
	assert.Equal(t, model.RoleAssistant, resp.Results[0].Context[1].Role)
	assert.Equal(t, "remembered detail", resp.Results[0].Context[1].Content)
	assert.Equal(t, session.SearchModeHybrid, svc.lastSearchReq.SearchMode)
	assert.Equal(t, []string{"sess"}, svc.lastSearchReq.SessionIDs)
	require.NotNil(t, svc.lastSearchReq.CreatedBefore)
	assert.Equal(t, summaryUpdatedAt, *svc.lastSearchReq.CreatedBefore)
	assert.Equal(t, "evt-1", svc.lastWindowReq.AnchorEventID)
	assert.Equal(t, 2, svc.lastWindowReq.Before)
	assert.Equal(t, 2, svc.lastWindowReq.After)
	assert.ElementsMatch(
		t,
		[]model.Role{model.RoleUser, model.RoleAssistant, model.RoleTool},
		svc.lastSearchReq.Roles,
	)
}

func TestSearchTool_CurrentHiddenPrefersSummaryCutoff(
	t *testing.T,
) {
	summaryUpdatedAt := time.Date(2025, 4, 7, 10, 0, 0, 0, time.UTC)
	summaryCutoff := summaryUpdatedAt.Add(-2 * time.Minute)
	lastIncludedAt := summaryUpdatedAt.Add(-3 * time.Minute)
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		searchResults: []session.EventSearchResult{
			{
				SessionKey: session.Key{
					AppName:   "app",
					UserID:    "user",
					SessionID: "sess",
				},
				EventCreatedAt: lastIncludedAt.Add(-time.Minute),
				Event: event.Event{
					ID: "evt-1",
					Response: &model.Response{
						Choices: []model.Choice{{
							Message: model.Message{
								Role:    model.RoleAssistant,
								Content: "remembered detail",
							},
						}},
					},
				},
				Role:  model.RoleAssistant,
				Text:  "remembered detail",
				Score: 0.91,
			},
		},
	}

	sess := session.NewSession(
		"app",
		"user",
		"sess",
		session.WithSessionSummaries(map[string]*session.Summary{
			"": {
				Summary:   "summary",
				UpdatedAt: summaryUpdatedAt,
				Boundary:  session.NewSummaryBoundary("", summaryCutoff),
			},
		}),
	)
	sess.SetState(summaryLastIncludedTsKey, []byte(lastIncludedAt.Format(time.RFC3339Nano)))

	inv := &agent.Invocation{
		Session:        sess,
		SessionService: svc,
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&SearchSessionRequest{
		Query: "remembered detail",
		Scope: ScopeCurrentHidden,
	})
	require.NoError(t, err)

	result, err := NewSearchTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*SearchSessionResponse)
	require.True(t, ok)
	require.Len(t, resp.Results, 1)
	require.NotNil(t, svc.lastSearchReq.CreatedBefore)
	assert.Equal(t, summaryCutoff, *svc.lastSearchReq.CreatedBefore)
}

func TestSearchTool_CurrentHiddenFiltersSameTimestampAfterBoundary(
	t *testing.T,
) {
	cutoff := time.Date(2025, 4, 7, 10, 0, 0, 0, time.UTC)
	hiddenEvent := event.Event{
		ID:        "covered",
		Timestamp: cutoff,
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role:    model.RoleUser,
					Content: "hidden budget detail",
				},
			}},
		},
	}
	visibleEvent := event.Event{
		ID:        "visible",
		Timestamp: cutoff,
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role:    model.RoleUser,
					Content: "visible budget detail",
				},
			}},
		},
	}
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	current := session.NewSession(
		"app",
		"user",
		"sess",
		session.WithSessionSummaries(map[string]*session.Summary{
			"": {
				Summary: "summary",
				Boundary: session.NewSummaryBoundaryWithEventID(
					"",
					cutoff,
					"covered",
				),
			},
		}),
	)
	current.Events = []event.Event{hiddenEvent, visibleEvent}
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		searchResults: []session.EventSearchResult{
			{
				SessionKey:       key,
				EventCreatedAt:   cutoff,
				Event:            visibleEvent,
				Role:             model.RoleUser,
				Text:             "visible budget detail",
				Score:            0.9,
				SessionCreatedAt: current.CreatedAt,
			},
			{
				SessionKey:       key,
				EventCreatedAt:   cutoff,
				Event:            hiddenEvent,
				Role:             model.RoleUser,
				Text:             "hidden budget detail",
				Score:            0.8,
				SessionCreatedAt: current.CreatedAt,
			},
		},
		window: &session.EventWindow{
			SessionKey:    key,
			AnchorEventID: "covered",
			Entries: []session.EventWindowEntry{
				{
					Event:     hiddenEvent,
					CreatedAt: cutoff,
				},
			},
		},
	}
	inv := &agent.Invocation{Session: current, SessionService: svc}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&SearchSessionRequest{
		Query: "budget detail",
		Scope: ScopeCurrentHidden,
	})
	require.NoError(t, err)

	result, err := NewSearchTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*SearchSessionResponse)
	require.True(t, ok)
	require.Len(t, resp.Results, 1)
	assert.Equal(t, "covered", resp.Results[0].EventID)
}

func TestSearchTool_CurrentHiddenStateFallbackKeepsEventBoundary(
	t *testing.T,
) {
	cutoff := time.Date(2025, 4, 7, 10, 0, 0, 0, time.UTC)
	hiddenEvent := event.Event{
		ID:        "covered",
		Timestamp: cutoff,
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role:    model.RoleUser,
					Content: "hidden state detail",
				},
			}},
		},
	}
	visibleEvent := event.Event{
		ID:        "visible",
		Timestamp: cutoff,
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role:    model.RoleUser,
					Content: "visible state detail",
				},
			}},
		},
	}
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	current := session.NewSession("app", "user", "sess")
	current.Events = []event.Event{hiddenEvent, visibleEvent}
	current.SetState(
		summaryLastIncludedTsKey,
		[]byte(cutoff.Format(time.RFC3339Nano)),
	)
	current.SetState(summaryLastIncludedEventIDKey, []byte("covered"))
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		searchResults: []session.EventSearchResult{
			{
				SessionKey:       key,
				EventCreatedAt:   cutoff,
				Event:            visibleEvent,
				Role:             model.RoleUser,
				Text:             "visible state detail",
				Score:            0.9,
				SessionCreatedAt: current.CreatedAt,
			},
			{
				SessionKey:       key,
				EventCreatedAt:   cutoff,
				Event:            hiddenEvent,
				Role:             model.RoleUser,
				Text:             "hidden state detail",
				Score:            0.8,
				SessionCreatedAt: current.CreatedAt,
			},
		},
	}
	inv := &agent.Invocation{Session: current, SessionService: svc}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&SearchSessionRequest{
		Query: "state detail",
		Scope: ScopeCurrentHidden,
	})
	require.NoError(t, err)

	result, err := NewSearchTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*SearchSessionResponse)
	require.True(t, ok)
	require.Len(t, resp.Results, 1)
	assert.Equal(t, "covered", resp.Results[0].EventID)
}

func TestSummaryCutoffForFilterIgnoresWhitespaceSummaries(t *testing.T) {
	updatedAt := time.Date(2025, 4, 7, 10, 0, 0, 0, time.UTC)
	sess := session.NewSession(
		"app",
		"user",
		"sess",
		session.WithSessionSummaries(map[string]*session.Summary{
			"branch": {
				Summary:   " \t\n",
				UpdatedAt: updatedAt,
			},
			session.SummaryFilterKeyAllContents: {
				Summary:   "   ",
				UpdatedAt: updatedAt,
			},
		}),
	)

	cutoff, ok := summaryCutoffForFilter(sess, "branch")
	assert.False(t, ok)
	assert.True(t, cutoff.IsZero())
}

func TestSearchTool_FallbackQuery(t *testing.T) {
	const originalQuery = "What did Alice say about budget planning for April?"
	const fallbackQuery = "alice budget planning april"

	createdAt := time.Date(2025, 4, 7, 10, 30, 0, 0, time.UTC)
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		searchFunc: func(
			req session.EventSearchRequest,
		) ([]session.EventSearchResult, error) {
			switch req.Query {
			case originalQuery:
				return nil, nil
			case fallbackQuery:
				return []session.EventSearchResult{
					{
						SessionKey: session.Key{
							AppName:   "app",
							UserID:    "user",
							SessionID: "sess-old",
						},
						EventCreatedAt: createdAt,
						Event: event.Event{
							ID: "evt-budget",
							Response: &model.Response{
								Choices: []model.Choice{
									{
										Message: model.Message{
											Role:    model.RoleAssistant,
											Content: "Alice said the April budget review had to move up by one week.",
										},
									},
								},
							},
						},
						Role:  model.RoleAssistant,
						Score: 0.88,
					},
				}, nil
			default:
				return nil, nil
			}
		},
	}

	inv := &agent.Invocation{
		Session:        session.NewSession("app", "user", "sess-now"),
		SessionService: svc,
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&SearchSessionRequest{
		Query: originalQuery,
		Scope: ScopeOtherSessions,
	})
	require.NoError(t, err)

	result, err := NewSearchTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*SearchSessionResponse)
	require.True(t, ok)
	require.Len(t, resp.Results, 1)
	assert.Equal(t, fallbackQuery, svc.searchReqs[1].Query)
	assert.Equal(t, "sess-old", resp.Results[0].SessionID)
	assert.Len(t, svc.searchReqs, 2)
}

func TestSearchTool_CurrentHiddenSessionScanFallback(t *testing.T) {
	summaryUpdatedAt := time.Date(2025, 4, 7, 10, 0, 0, 0, time.UTC)
	createdAt := summaryUpdatedAt.Add(-2 * time.Minute)

	hiddenSession := session.NewSession("app", "user", "sess")
	hiddenSession.Events = []event.Event{
		{
			ID:        "evt-before",
			Timestamp: createdAt,
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleUser,
						Content: "[Turn 031] David Hopkins: I agree the new Act will put more pressure on schools.",
					},
				}},
			},
		},
		{
			ID:        "evt-after",
			Timestamp: summaryUpdatedAt.Add(time.Minute),
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleUser,
						Content: "[Turn 220] Later speaker: unrelated follow-up",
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
			return hiddenSession, nil
		},
		window: &session.EventWindow{
			SessionKey: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			AnchorEventID: "evt-before",
			Entries: []session.EventWindowEntry{
				{
					Event:     hiddenSession.Events[0],
					CreatedAt: createdAt,
				},
			},
		},
	}

	inv := &agent.Invocation{
		Session: session.NewSession(
			"app",
			"user",
			"sess",
			session.WithSessionSummaries(map[string]*session.Summary{
				"": {
					Summary:   "summary",
					UpdatedAt: summaryUpdatedAt,
				},
			}),
		),
		SessionService: svc,
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&SearchSessionRequest{
		Query: "What did David Hopkins think of the new Act?",
		Scope: ScopeCurrentHidden,
	})
	require.NoError(t, err)

	result, err := NewSearchTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*SearchSessionResponse)
	require.True(t, ok)
	require.Len(t, resp.Results, 1)
	assert.Equal(t, "evt-before", resp.Results[0].EventID)
	assert.Contains(t, resp.Results[0].Snippet, "David Hopkins")
	assert.GreaterOrEqual(t, len(svc.searchReqs), 2)
}

func TestSearchTool_CurrentHiddenScanKeepsSameTimestampBoundary(
	t *testing.T,
) {
	cutoff := time.Date(2025, 4, 7, 10, 0, 0, 0, time.UTC)
	hiddenSession := session.NewSession("app", "user", "sess")
	hiddenSession.Events = []event.Event{
		{
			ID:        "covered",
			Timestamp: cutoff,
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleUser,
						Content: "covered budget detail",
					},
				}},
			},
		},
		{
			ID:        "visible",
			Timestamp: cutoff,
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:    model.RoleUser,
						Content: "visible budget detail",
					},
				}},
			},
		},
	}
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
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
			return hiddenSession, nil
		},
		window: &session.EventWindow{
			SessionKey:    key,
			AnchorEventID: "covered",
			Entries: []session.EventWindowEntry{
				{
					Event:     hiddenSession.Events[0],
					CreatedAt: cutoff,
				},
			},
		},
	}
	inv := &agent.Invocation{
		Session: session.NewSession(
			"app",
			"user",
			"sess",
			session.WithSessionSummaries(map[string]*session.Summary{
				"": {
					Summary: "summary",
					Boundary: session.NewSummaryBoundaryWithEventID(
						"",
						cutoff,
						"covered",
					),
				},
			}),
		),
		SessionService: svc,
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&SearchSessionRequest{
		Query: "budget detail",
		Scope: ScopeCurrentHidden,
	})
	require.NoError(t, err)

	result, err := NewSearchTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*SearchSessionResponse)
	require.True(t, ok)
	require.Len(t, resp.Results, 1)
	assert.Equal(t, "covered", resp.Results[0].EventID)
}

func TestSearchTool_BroadensSparsePrimaryResults(t *testing.T) {
	const originalQuery = "What did David Hopkins think of the new Act?"
	const fallbackQuery = "david hopkins think new act"

	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		searchFunc: func(
			req session.EventSearchRequest,
		) ([]session.EventSearchResult, error) {
			switch req.Query {
			case originalQuery:
				return []session.EventSearchResult{
					{
						SessionKey: session.Key{
							AppName:   "app",
							UserID:    "user",
							SessionID: "sess-a",
						},
						Event: event.Event{ID: "evt-a"},
						Score: 0.60,
					},
				}, nil
			case fallbackQuery:
				return []session.EventSearchResult{
					{
						SessionKey: session.Key{
							AppName:   "app",
							UserID:    "user",
							SessionID: "sess-b",
						},
						Event: event.Event{ID: "evt-b"},
						Score: 0.83,
					},
				}, nil
			default:
				return nil, nil
			}
		},
	}

	inv := &agent.Invocation{
		Session:        session.NewSession("app", "user", "sess-now"),
		SessionService: svc,
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&SearchSessionRequest{
		Query: originalQuery,
		Scope: ScopeOtherSessions,
	})
	require.NoError(t, err)

	result, err := NewSearchTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*SearchSessionResponse)
	require.True(t, ok)
	require.Len(t, resp.Results, 2)
	assert.Equal(t, fallbackQuery, svc.searchReqs[1].Query)
	assert.Equal(t, "evt-b", resp.Results[0].EventID)
	assert.Equal(t, "evt-a", resp.Results[1].EventID)
}

func TestSearchTool_CurrentSessionIncludesToolResults(
	t *testing.T,
) {
	createdAt := time.Date(2025, 4, 7, 10, 30, 0, 0, time.UTC)
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		searchResults: []session.EventSearchResult{
			{
				SessionKey: session.Key{
					AppName:   "app",
					UserID:    "user",
					SessionID: "sess",
				},
				EventCreatedAt: createdAt,
				Event: event.Event{
					ID: "evt-tool",
					Response: &model.Response{
						Choices: []model.Choice{{
							Message: model.Message{
								Role:     model.RoleTool,
								ToolID:   "call-1",
								ToolName: "web_fetch",
								Content:  "HTTP 200 with product details",
							},
						}},
					},
				},
				Role:  model.RoleTool,
				Text:  "web_fetch: HTTP 200 with product details",
				Score: 0.88,
			},
		},
		window: &session.EventWindow{
			SessionKey: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			AnchorEventID: "evt-tool",
			Entries: []session.EventWindowEntry{
				{
					Event: event.Event{
						ID: "evt-user",
						Response: &model.Response{
							Choices: []model.Choice{{
								Message: model.Message{
									Role:    model.RoleUser,
									Content: "fetch the product page",
								},
							}},
						},
					},
					CreatedAt: createdAt.Add(-time.Minute),
				},
				{
					Event: event.Event{
						ID: "evt-tool",
						Response: &model.Response{
							Choices: []model.Choice{{
								Message: model.Message{
									Role:     model.RoleTool,
									ToolID:   "call-1",
									ToolName: "web_fetch",
									Content:  "HTTP 200 with product details",
								},
							}},
						},
					},
					CreatedAt: createdAt,
				},
			},
		},
	}

	inv := &agent.Invocation{
		Session:        session.NewSession("app", "user", "sess"),
		SessionService: svc,
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&SearchSessionRequest{
		Query: "product details",
		Scope: ScopeCurrentSession,
	})
	require.NoError(t, err)

	result, err := NewSearchTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*SearchSessionResponse)
	require.True(t, ok)
	require.Len(t, resp.Results, 1)
	assert.Equal(t, ScopeCurrentSession, resp.Results[0].Scope)
	assert.Equal(t, model.RoleTool, resp.Results[0].Role)
	assert.Contains(t, resp.Results[0].Snippet, "tool: web_fetch: HTTP 200 with product details")
	assert.Equal(t, "call-1", resp.Results[0].ToolCallID)
	assert.Equal(t, "web_fetch", resp.Results[0].ToolName)
	assert.Equal(t, len("HTTP 200 with product details"), resp.Results[0].ContentBytes)
	assert.False(t, resp.Results[0].ContentTruncated)
	require.Len(t, resp.Results[0].Context, 2)
	assert.Equal(t, model.RoleTool, resp.Results[0].Context[1].Role)
	assert.Equal(t, "web_fetch: HTTP 200 with product details", resp.Results[0].Context[1].Content)
	assert.Nil(t, svc.lastSearchReq.CreatedBefore)
	assert.ElementsMatch(
		t,
		[]model.Role{model.RoleUser, model.RoleAssistant, model.RoleTool},
		svc.lastSearchReq.Roles,
	)
}

func TestLoadTool(t *testing.T) {
	createdAt := time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC)
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		window: &session.EventWindow{
			SessionKey: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			AnchorEventID: "evt-2",
			Entries: []session.EventWindowEntry{
				{
					Event: event.Event{
						ID: "evt-1",
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										Role:    model.RoleUser,
										Content: "first question",
									},
								},
							},
						},
					},
					CreatedAt: createdAt,
				},
				{
					Event: event.Event{
						ID: "evt-2",
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										Role:    model.RoleAssistant,
										Content: "second answer",
									},
								},
							},
						},
					},
					CreatedAt: createdAt.Add(time.Minute),
				},
			},
		},
	}

	inv := &agent.Invocation{
		Session:        session.NewSession("app", "user", "sess"),
		SessionService: svc,
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&LoadSessionRequest{
		EventID: "evt-2",
		Before:  4,
		After:   4,
	})
	require.NoError(t, err)

	result, err := NewLoadTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*LoadSessionResponse)
	require.True(t, ok)
	assert.Equal(t, "sess", resp.SessionID)
	assert.Equal(t, "evt-2", resp.EventID)
	assert.Equal(t, 2, resp.Before)
	assert.Equal(t, 2, resp.After)
	assert.Equal(t, loadContextNote, resp.Note)
	require.Len(t, resp.Messages, 2)
	assert.Equal(t, "evt-1", resp.Messages[0].EventID)
	assert.Equal(t, model.RoleUser, resp.Messages[0].Role)
	assert.Equal(t, "first question", resp.Messages[0].Content)
	assert.Equal(t, "sess", svc.lastWindowReq.Key.SessionID)
	assert.Equal(t, "evt-2", svc.lastWindowReq.AnchorEventID)
	assert.ElementsMatch(
		t,
		[]model.Role{model.RoleUser, model.RoleAssistant, model.RoleTool},
		svc.lastWindowReq.Roles,
	)
}

func TestLoadTool_IncludesToolResults(t *testing.T) {
	createdAt := time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC)
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		window: &session.EventWindow{
			SessionKey: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			AnchorEventID: "evt-tool",
			Entries: []session.EventWindowEntry{
				{
					Event: event.Event{
						ID: "evt-user",
						Response: &model.Response{
							Choices: []model.Choice{{
								Message: model.Message{
									Role:    model.RoleUser,
									Content: "run the lookup",
								},
							}},
						},
					},
					CreatedAt: createdAt,
				},
				{
					Event: event.Event{
						ID: "evt-tool",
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
					},
					CreatedAt: createdAt.Add(time.Minute),
				},
			},
		},
	}

	inv := &agent.Invocation{
		Session:        session.NewSession("app", "user", "sess"),
		SessionService: svc,
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&LoadSessionRequest{
		EventID: "evt-tool",
		Before:  1,
		After:   0,
	})
	require.NoError(t, err)

	result, err := NewLoadTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*LoadSessionResponse)
	require.True(t, ok)
	require.Len(t, resp.Messages, 2)
	assert.Equal(t, model.RoleTool, resp.Messages[1].Role)
	assert.Equal(t, "db_query: row_count=42", resp.Messages[1].Content)
	assert.Equal(t, "call-1", resp.Messages[1].ToolCallID)
	assert.Equal(t, "db_query", resp.Messages[1].ToolName)
	assert.Equal(t, len("row_count=42"), resp.Messages[1].ContentBytes)
	assert.Equal(t, len("row_count=42"), resp.Messages[1].ReturnedBytes)
	assert.False(t, resp.Messages[1].ContentTruncated)
}

func TestLoadTool_LoadsToolResultByToolCallIDWithContentWindow(t *testing.T) {
	createdAt := time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC)
	toolEvent := event.Event{
		ID: "evt-tool",
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role:     model.RoleTool,
					ToolID:   "call-1",
					ToolName: "db_query",
					Content:  "0123456789abcdefghij",
				},
			}},
		},
	}
	sess := session.NewSession("app", "user", "sess")
	sess.Events = []event.Event{toolEvent}
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		windowFunc: func(req session.EventWindowRequest) (*session.EventWindow, error) {
			require.Equal(t, "evt-tool", req.AnchorEventID)
			require.Equal(t, "sess", req.Key.SessionID)
			return &session.EventWindow{
				SessionKey:    req.Key,
				AnchorEventID: req.AnchorEventID,
				Entries: []session.EventWindowEntry{{
					Event:     toolEvent,
					CreatedAt: createdAt,
				}},
			}, nil
		},
	}
	inv := &agent.Invocation{
		Session:        sess,
		SessionService: svc,
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&LoadSessionRequest{
		ToolCallID:    "call-1",
		ContentOffset: 10,
		ContentLimit:  4,
	})
	require.NoError(t, err)

	result, err := NewLoadTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*LoadSessionResponse)
	require.True(t, ok)
	assert.Equal(t, "evt-tool", resp.EventID)
	require.Len(t, resp.Messages, 1)
	got := resp.Messages[0]
	assert.Equal(t, "evt-tool", got.EventID)
	assert.Equal(t, "call-1", got.ToolCallID)
	assert.Equal(t, "db_query", got.ToolName)
	assert.Equal(t, "abcd", got.Content)
	assert.Equal(t, 10, got.ContentOffset)
	assert.Equal(t, 20, got.ContentBytes)
	assert.Equal(t, 4, got.ReturnedBytes)
	assert.True(t, got.ContentTruncated)
}

func TestLoadTool_CapsNeighborToolResultsWithContentLimit(t *testing.T) {
	createdAt := time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC)
	makeToolEvent := func(eventID, toolID, content string) event.Event {
		return event.Event{
			ID: eventID,
			Response: &model.Response{
				Choices: []model.Choice{{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   toolID,
						ToolName: "db_query",
						Content:  content,
					},
				}},
			},
		}
	}
	beforeEvent := makeToolEvent("evt-before", "call-before", "before0123456789")
	anchorEvent := makeToolEvent("evt-anchor", "call-anchor", "0123456789abcdefghij")
	afterEvent := makeToolEvent("evt-after", "call-after", "next0123456789")
	svc := &mockSessionService{
		Service: sessioninmemory.NewSessionService(),
		window: &session.EventWindow{
			SessionKey: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			AnchorEventID: "evt-anchor",
			Entries: []session.EventWindowEntry{
				{Event: beforeEvent, CreatedAt: createdAt},
				{Event: anchorEvent, CreatedAt: createdAt.Add(time.Minute)},
				{Event: afterEvent, CreatedAt: createdAt.Add(2 * time.Minute)},
			},
		},
	}
	inv := &agent.Invocation{
		Session:        session.NewSession("app", "user", "sess"),
		SessionService: svc,
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&LoadSessionRequest{
		EventID:       "evt-anchor",
		Before:        1,
		After:         1,
		ContentOffset: 10,
		ContentLimit:  4,
	})
	require.NoError(t, err)

	result, err := NewLoadTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*LoadSessionResponse)
	require.True(t, ok)
	require.Len(t, resp.Messages, 3)
	assert.Equal(t, "befo", resp.Messages[0].Content)
	assert.Equal(t, 0, resp.Messages[0].ContentOffset)
	assert.Equal(t, 4, resp.Messages[0].ReturnedBytes)
	assert.True(t, resp.Messages[0].ContentTruncated)
	assert.Equal(t, "abcd", resp.Messages[1].Content)
	assert.Equal(t, 10, resp.Messages[1].ContentOffset)
	assert.Equal(t, 4, resp.Messages[1].ReturnedBytes)
	assert.True(t, resp.Messages[1].ContentTruncated)
	assert.Equal(t, "next", resp.Messages[2].Content)
	assert.Equal(t, 0, resp.Messages[2].ContentOffset)
	assert.Equal(t, 4, resp.Messages[2].ReturnedBytes)
	assert.True(t, resp.Messages[2].ContentTruncated)
}

func TestLoadToolDescriptionIsSearchNeutral(t *testing.T) {
	desc := NewLoadTool().Declaration().Description
	assert.Contains(t, desc, "anchor event_id")
	assert.Contains(t, desc, "whether it came from session_search")
	assert.NotContains(t, desc, "only after session_search")
	assert.NotContains(t, desc, "session_search result")
}

func TestSearchToolDescriptionIsLoadNeutral(t *testing.T) {
	desc := NewSearchTool().Declaration().Description
	assert.Contains(t, desc, "Search relevant historical conversation details")
	assert.NotContains(t, desc, "session_load")
}

func TestNormalizeWindowSize_PreservesExplicitZeroSide(t *testing.T) {
	before, after := normalizeWindowSize(0, 3)
	assert.Equal(t, 0, before)
	assert.Equal(t, 3, after)

	before, after = normalizeWindowSize(3, 0)
	assert.Equal(t, 3, before)
	assert.Equal(t, 0, after)
}

func TestLoadTool_ParallelToolResults(t *testing.T) {
	createdAt := time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC)
	svc := sessioninmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, svc.Close())
	})

	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess",
	}
	sess, err := svc.CreateSession(context.Background(), key, nil)
	require.NoError(t, err)

	userEvent := event.Event{
		ID:        "evt-user",
		Timestamp: createdAt,
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.Message{
					Role:    model.RoleUser,
					Content: "run both lookups",
				},
			}},
		},
	}
	parallelToolEvent := event.Event{
		ID:        "evt-parallel",
		Timestamp: createdAt.Add(time.Minute),
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-a",
						ToolName: "tool_a",
						Content:  "result-A-0123456789",
					},
				},
				{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-b",
						ToolName: "tool_b",
						Content:  "result-B-abcdefghij",
					},
				},
			},
		},
	}
	require.NoError(t, svc.AppendEvent(context.Background(), sess, &userEvent))
	require.NoError(t, svc.AppendEvent(context.Background(), sess, &parallelToolEvent))

	storedSess, err := svc.GetSession(context.Background(), key)
	require.NoError(t, err)
	inv := &agent.Invocation{
		Session:        storedSess,
		SessionService: svc,
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	t.Run("event_id only returns all parallel tool results", func(t *testing.T) {
		args, err := json.Marshal(&LoadSessionRequest{
			EventID: "evt-parallel",
			Before:  0,
			After:   1,
		})
		require.NoError(t, err)

		result, err := NewLoadTool().Call(ctx, args)
		require.NoError(t, err)

		resp, ok := result.(*LoadSessionResponse)
		require.True(t, ok)
		assert.Equal(t, "evt-parallel", resp.EventID)
		assert.Equal(t, 2, resp.Count)
		require.Len(t, resp.Messages, 2)
		assert.Equal(t, "evt-parallel", resp.Messages[0].EventID)
		assert.Equal(t, "call-a", resp.Messages[0].ToolCallID)
		assert.Equal(t, "tool_a", resp.Messages[0].ToolName)
		assert.Equal(t, "tool_a: result-A-0123456789", resp.Messages[0].Content)
		assert.Equal(t, "evt-parallel", resp.Messages[1].EventID)
		assert.Equal(t, "call-b", resp.Messages[1].ToolCallID)
		assert.Equal(t, "tool_b", resp.Messages[1].ToolName)
		assert.Equal(t, "tool_b: result-B-abcdefghij", resp.Messages[1].Content)
	})

	t.Run("event_id and tool_call_id selects target tool result", func(t *testing.T) {
		args, err := json.Marshal(&LoadSessionRequest{
			EventID:       "evt-parallel",
			ToolCallID:    "call-b",
			Before:        0,
			After:         1,
			ContentOffset: 9,
			ContentLimit:  4,
		})
		require.NoError(t, err)

		result, err := NewLoadTool().Call(ctx, args)
		require.NoError(t, err)

		resp, ok := result.(*LoadSessionResponse)
		require.True(t, ok)
		assert.Equal(t, 1, resp.Count)
		require.Len(t, resp.Messages, 1)
		assert.Equal(t, "call-b", resp.Messages[0].ToolCallID)
		assert.Equal(t, "tool_b", resp.Messages[0].ToolName)
		assert.Equal(t, "abcd", resp.Messages[0].Content)
		assert.Equal(t, 9, resp.Messages[0].ContentOffset)
		assert.Equal(t, 4, resp.Messages[0].ReturnedBytes)
		assert.True(t, resp.Messages[0].ContentTruncated)
	})

	t.Run("tool_call_id only resolves and selects target tool result", func(t *testing.T) {
		args, err := json.Marshal(&LoadSessionRequest{
			ToolCallID: "call-b",
			Before:     0,
			After:      1,
		})
		require.NoError(t, err)

		result, err := NewLoadTool().Call(ctx, args)
		require.NoError(t, err)

		resp, ok := result.(*LoadSessionResponse)
		require.True(t, ok)
		assert.Equal(t, "evt-parallel", resp.EventID)
		assert.Equal(t, 1, resp.Count)
		require.Len(t, resp.Messages, 1)
		assert.Equal(t, "call-b", resp.Messages[0].ToolCallID)
		assert.Equal(t, "tool_b: result-B-abcdefghij", resp.Messages[0].Content)
	})

	t.Run("neighbor parallel tool event expands all choices within limit", func(t *testing.T) {
		args, err := json.Marshal(&LoadSessionRequest{
			EventID:      "evt-user",
			Before:       0,
			After:        1,
			ContentLimit: 8,
		})
		require.NoError(t, err)

		result, err := NewLoadTool().Call(ctx, args)
		require.NoError(t, err)

		resp, ok := result.(*LoadSessionResponse)
		require.True(t, ok)
		assert.Equal(t, 3, resp.Count)
		require.Len(t, resp.Messages, 3)
		assert.Equal(t, "evt-user", resp.Messages[0].EventID)
		assert.Equal(t, "call-a", resp.Messages[1].ToolCallID)
		assert.Equal(t, "result-A", resp.Messages[1].Content)
		assert.True(t, resp.Messages[1].ContentTruncated)
		assert.Equal(t, "call-b", resp.Messages[2].ToolCallID)
		assert.Equal(t, "result-B", resp.Messages[2].Content)
		assert.True(t, resp.Messages[2].ContentTruncated)
	})
}

func TestLoadTool_ExplicitToolResult(t *testing.T) {
	svc := sessioninmemory.NewSessionService()
	t.Cleanup(func() { require.NoError(t, svc.Close()) })
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	sess, err := svc.CreateSession(context.Background(), key, nil)
	require.NoError(t, err)
	ctx := agent.NewInvocationContext(context.Background(), &agent.Invocation{
		Session:        sess,
		SessionService: svc,
	})
	require.NoError(t, svc.AppendEvent(ctx, sess, &event.Event{
		ID: "evt-user",
		Response: &model.Response{Done: true, Choices: []model.Choice{
			{Message: model.NewUserMessage("run both tools")},
		}},
	}))
	caption := "Image sample."
	require.NoError(t, svc.AppendEvent(ctx, sess, &event.Event{
		ID: "evt-tools",
		Response: &model.Response{Done: true, Choices: []model.Choice{
			{Message: model.Message{Role: model.RoleUser, ToolID: "call-a", Content: "Empty image"}},
			{Message: model.NewToolMessage("call-a", "empty", "")},
			{Message: model.NewToolMessage("call-b", "image", "abcdefghij")},
			{Message: model.Message{
				Role:   model.RoleUser,
				ToolID: "call-b",
				ContentParts: []model.ContentPart{
					{Type: model.ContentTypeText, Text: &caption},
					{Type: model.ContentTypeImage, Image: &model.Image{Format: "png", Data: []byte{1}}},
				},
			}},
		}},
	}))

	t.Run("callback message does not share the requested slice", func(t *testing.T) {
		args, err := json.Marshal(LoadSessionRequest{
			EventID: "evt-tools", ToolCallID: "call-b", Before: 1, ContentLimit: 4,
		})
		require.NoError(t, err)
		result, err := NewLoadTool().Call(ctx, args)
		require.NoError(t, err)
		messages := result.(*LoadSessionResponse).Messages
		require.Len(t, messages, 2)
		assert.Equal(t, "evt-user", messages[0].EventID)
		assert.Equal(t, "call-b", messages[1].ToolCallID)
		assert.Equal(t, "abcd", messages[1].Content)
		assert.Equal(t, 4, messages[1].ReturnedBytes)
	})

	t.Run("bare preview and continuation read the same body", func(t *testing.T) {
		load := func(req LoadSessionRequest) LoadedSessionMessage {
			t.Helper()
			args, err := json.Marshal(req)
			require.NoError(t, err)
			result, err := NewLoadTool().Call(ctx, args)
			require.NoError(t, err)
			messages := result.(*LoadSessionResponse).Messages
			require.Len(t, messages, 1)
			return messages[0]
		}
		preview := load(LoadSessionRequest{EventID: "evt-tools", After: 1, ContentLimit: 4})
		require.Equal(t, "call-b", preview.ToolCallID)
		require.Equal(t, "abcd", preview.Content)
		require.Equal(t, 10, preview.ContentBytes)
		next := load(LoadSessionRequest{
			EventID:       preview.EventID,
			ToolCallID:    preview.ToolCallID,
			After:         1,
			ContentOffset: preview.ContentOffset + preview.ReturnedBytes,
			ContentLimit:  4,
		})
		assert.Equal(t, "efgh", next.Content)
		assert.Equal(t, preview.ContentBytes, next.ContentBytes)
	})

	t.Run("caption and neighbor cannot satisfy an empty target", func(t *testing.T) {
		args, err := json.Marshal(LoadSessionRequest{
			EventID: "evt-tools", ToolCallID: "call-a", Before: 1,
		})
		require.NoError(t, err)
		_, err = NewLoadTool().Call(ctx, args)
		require.ErrorContains(t, err, `tool_call_id "call-a"`)
		assert.ErrorContains(t, err, "evt-tools")
	})

	t.Run("bare load cannot return only a neighbor", func(t *testing.T) {
		require.NoError(t, svc.AppendEvent(ctx, sess, &event.Event{
			ID: "evt-empty",
			Response: &model.Response{Done: true, Choices: []model.Choice{
				{Message: model.NewToolMessage("call-c", "image", "")},
				{Message: model.Message{Role: model.RoleUser, ToolID: "call-c", Content: caption}},
			}},
		}))
		// The shared window still exposes the raw event, including its caption.
		window, err := svc.GetEventWindow(ctx, session.EventWindowRequest{
			Key: key, AnchorEventID: "evt-empty", Before: 1,
		})
		require.NoError(t, err)
		require.Len(t, window.Entries, 2)
		require.Equal(t, caption, window.Entries[1].Event.Choices[1].Message.Content)
		_, err = NewLoadTool().Call(ctx, []byte(`{"event_id":"evt-empty","before":1}`))
		require.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)
	})
}

func TestLoadTool_SkipsEmptyToolNeighborsWithCaptions(t *testing.T) {
	svc := sessioninmemory.NewSessionService()
	t.Cleanup(func() { require.NoError(t, svc.Close()) })
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	sess, err := svc.CreateSession(context.Background(), key, nil)
	require.NoError(t, err)
	ctx := agent.NewInvocationContext(context.Background(), &agent.Invocation{
		Session: sess, SessionService: svc,
	})
	appendEvent := func(id string, messages ...model.Message) {
		t.Helper()
		evt := &event.Event{ID: id, Response: &model.Response{Done: true}}
		for _, msg := range messages {
			evt.Choices = append(evt.Choices, model.Choice{Message: msg})
		}
		require.NoError(t, svc.AppendEvent(ctx, sess, evt))
	}
	earlierText := "Earlier question."
	appendEvent("earlier", model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText, Text: &earlierText},
		},
	})
	appendEvent("question", model.NewUserMessage("What is in the image?"))
	appendEvent("first", model.NewToolMessage("a", "image", ""),
		model.Message{Role: model.RoleUser, ToolID: "a", Content: "First image."})
	appendEvent("second", model.Message{Role: model.RoleUser, ToolID: "b", Content: "Second image."},
		model.NewToolMessage("b", "image", " "))
	appendEvent("answer", model.NewAssistantMessage("A cat."))
	appendEvent("followup", model.NewUserMessage("Thanks."))

	// The raw window service still exposes caption neighbors untouched.
	rawWindow, err := svc.GetEventWindow(ctx, session.EventWindowRequest{
		Key: key, AnchorEventID: "answer", Before: 1,
	})
	require.NoError(t, err)
	require.Len(t, rawWindow.Entries, 2)
	assert.Equal(t, "second", rawWindow.Entries[0].Event.ID)

	for _, tc := range []struct {
		name    string
		req     LoadSessionRequest
		wantIDs []string
	}{
		{
			name:    "before skips captions and trims over-fetch",
			req:     LoadSessionRequest{EventID: "answer", Before: 1},
			wantIDs: []string{"question", "answer"},
		},
		{
			name:    "after skips captions and trims over-fetch",
			req:     LoadSessionRequest{EventID: "question", After: 1},
			wantIDs: []string{"question", "answer"},
		},
		{
			name:    "before collects multiple readable neighbors",
			req:     LoadSessionRequest{EventID: "answer", Before: 2},
			wantIDs: []string{"earlier", "question", "answer"},
		},
		{
			name:    "after collects multiple readable neighbors",
			req:     LoadSessionRequest{EventID: "question", After: 2},
			wantIDs: []string{"question", "answer", "followup"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := json.Marshal(tc.req)
			require.NoError(t, err)
			result, err := NewLoadTool().Call(ctx, args)
			require.NoError(t, err)
			messages := result.(*LoadSessionResponse).Messages
			gotIDs := make([]string, len(messages))
			for i, msg := range messages {
				gotIDs[i] = msg.EventID
			}
			assert.Equal(t, tc.wantIDs, gotIDs)
		})
	}

	// session_search context windows share the same backfill behavior.
	searchSvc := &mockSessionService{
		Service: svc,
		windowFunc: func(req session.EventWindowRequest) (*session.EventWindow, error) {
			return svc.GetEventWindow(ctx, req)
		},
	}
	searchCtx := agent.NewInvocationContext(context.Background(), &agent.Invocation{
		Session: sess, SessionService: searchSvc,
	})
	searchArgs, err := json.Marshal(SearchSessionRequest{
		Query: "cat",
		Scope: ScopeCurrentSession,
		TopK:  1,
	})
	require.NoError(t, err)
	searchResult, err := NewSearchTool().Call(searchCtx, searchArgs)
	require.NoError(t, err)
	hits := searchResult.(*SearchSessionResponse).Results
	require.Len(t, hits, 1)
	assert.Equal(t, "answer", hits[0].EventID)
	assert.Contains(t, hits[0].Snippet, "What is in the image?")
	require.Len(t, hits[0].Context, 4)
	assert.Equal(t, "earlier", hits[0].Context[0].EventID)
	assert.Equal(t, "question", hits[0].Context[1].EventID)
	assert.Equal(t, "answer", hits[0].Context[2].EventID)
	assert.Equal(t, "followup", hits[0].Context[3].EventID)

	t.Run("bounded retries stop when captions exceed backfill cap", func(t *testing.T) {
		capKey := session.Key{AppName: "app", UserID: "user", SessionID: "sess-cap"}
		capSess, err := svc.CreateSession(context.Background(), capKey, nil)
		require.NoError(t, err)
		for i := 0; i < maxWindowBackfillRetries+2; i++ {
			id := fmt.Sprintf("empty-%d", i)
			require.NoError(t, svc.AppendEvent(ctx, capSess, &event.Event{
				ID: id,
				Response: &model.Response{Done: true, Choices: []model.Choice{
					{Message: model.NewToolMessage(id, "image", "")},
					{Message: model.Message{Role: model.RoleUser, ToolID: id, Content: "Caption."}},
				}},
			}))
		}
		require.NoError(t, svc.AppendEvent(ctx, capSess, &event.Event{
			ID:       "tail",
			Response: &model.Response{Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("Done.")}}},
		}))

		calls := 0
		wrapped := &mockSessionService{
			Service: svc,
			windowFunc: func(req session.EventWindowRequest) (*session.EventWindow, error) {
				calls++
				return svc.GetEventWindow(ctx, req)
			},
		}
		capCtx := agent.NewInvocationContext(context.Background(), &agent.Invocation{
			Session: capSess, SessionService: wrapped,
		})
		args, err := json.Marshal(LoadSessionRequest{EventID: "tail", Before: 1})
		require.NoError(t, err)
		result, err := NewLoadTool().Call(capCtx, args)
		require.NoError(t, err)
		messages := result.(*LoadSessionResponse).Messages
		require.Len(t, messages, 1)
		assert.Equal(t, "tail", messages[0].EventID)
		assert.Equal(t, maxWindowBackfillRetries+1, calls)
	})

	t.Run("exact shortfall avoids untouched broken older events and search keeps last window on backfill error", func(t *testing.T) {
		errKey := session.Key{AppName: "app", UserID: "user", SessionID: "sess-broken-old"}
		errSess, err := svc.CreateSession(context.Background(), errKey, nil)
		require.NoError(t, err)
		for _, evt := range []*event.Event{
			{ID: "broken-old", Response: &model.Response{Done: true, Choices: []model.Choice{{Message: model.NewUserMessage("old image")}}}},
			{ID: "q", Response: &model.Response{Done: true, Choices: []model.Choice{{Message: model.NewUserMessage("What is in the image?")}}}},
			{ID: "empty-caption", Response: &model.Response{Done: true, Choices: []model.Choice{
				{Message: model.NewToolMessage("call-a", "image", "")},
				{Message: model.Message{Role: model.RoleUser, ToolID: "call-a", Content: "Image sample."}},
			}}},
			{ID: "a", Response: &model.Response{Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("A cat.")}}}},
			{ID: "next", Response: &model.Response{Done: true, Choices: []model.Choice{{Message: model.NewUserMessage("Thanks.")}}}},
		} {
			require.NoError(t, svc.AppendEvent(ctx, errSess, evt))
		}

		var requestedBefore []int
		guardedSvc := &mockSessionService{
			Service: svc,
			windowFunc: func(req session.EventWindowRequest) (*session.EventWindow, error) {
				requestedBefore = append(requestedBefore, req.Before)
				if req.Before >= 3 {
					return nil, fmt.Errorf("artifact not found")
				}
				return svc.GetEventWindow(ctx, req)
			},
		}
		guardedCtx := agent.NewInvocationContext(context.Background(), &agent.Invocation{
			Session: errSess, SessionService: guardedSvc,
		})

		// session_load with before=1 expands 1 -> 2 (exact shortfall), never reaching broken-old at before=3.
		args, err := json.Marshal(LoadSessionRequest{EventID: "a", Before: 1})
		require.NoError(t, err)
		result, err := NewLoadTool().Call(guardedCtx, args)
		require.NoError(t, err)
		messages := result.(*LoadSessionResponse).Messages
		require.Len(t, messages, 2)
		assert.Equal(t, "q", messages[0].EventID)
		assert.Equal(t, "a", messages[1].EventID)
		assert.Equal(t, []int{1, 2}, requestedBefore)

		// session_search requests before=2 (succeeds with q + empty-caption), then backfill before=3 errors;
		// the last successful window is retained instead of losing context.
		requestedBefore = nil
		searchArgs, err := json.Marshal(SearchSessionRequest{
			Query: "cat",
			Scope: ScopeCurrentSession,
			TopK:  1,
		})
		require.NoError(t, err)
		searchResult, err := NewSearchTool().Call(guardedCtx, searchArgs)
		require.NoError(t, err)
		hits := searchResult.(*SearchSessionResponse).Results
		require.Len(t, hits, 1)
		assert.Equal(t, "a", hits[0].EventID)
		assert.Contains(t, hits[0].Snippet, "What is in the image?")
		require.Len(t, hits[0].Context, 3)
		assert.Equal(t, "q", hits[0].Context[0].EventID)
		assert.Equal(t, "a", hits[0].Context[1].EventID)
		assert.Equal(t, "next", hits[0].Context[2].EventID)
		assert.Equal(t, []int{2, 3}, requestedBefore)
	})

	t.Run("custom window service backfills unreadable non-tool neighbors and stops on missing anchor", func(t *testing.T) {
		entries := []session.EventWindowEntry{
			{Event: event.Event{ID: "q", Response: &model.Response{Done: true, Choices: []model.Choice{{Message: model.NewUserMessage("hi")}}}}},
			{Event: event.Event{ID: "nil-resp"}},
			{Event: event.Event{ID: "sys", Response: &model.Response{Done: true, Choices: []model.Choice{{Message: model.NewSystemMessage("meta")}}}}},
			{Event: event.Event{ID: "a", Response: &model.Response{Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("hello")}}}}},
		}
		calls := 0
		customSvc := &mockSessionService{
			Service: svc,
			windowFunc: func(req session.EventWindowRequest) (*session.EventWindow, error) {
				calls++
				if req.AnchorEventID == "missing-anchor" {
					return &session.EventWindow{
						SessionKey:    req.Key,
						AnchorEventID: req.AnchorEventID,
						Entries:       entries[:1],
					}, nil
				}
				start := max(0, len(entries)-1-req.Before)
				return &session.EventWindow{
					SessionKey:    req.Key,
					AnchorEventID: req.AnchorEventID,
					Entries:       entries[start:],
				}, nil
			},
		}
		customCtx := agent.NewInvocationContext(context.Background(), &agent.Invocation{
			Session: sess, SessionService: customSvc,
		})
		args, err := json.Marshal(LoadSessionRequest{EventID: "a", Before: 1})
		require.NoError(t, err)
		result, err := NewLoadTool().Call(customCtx, args)
		require.NoError(t, err)
		messages := result.(*LoadSessionResponse).Messages
		require.Len(t, messages, 2)
		assert.Equal(t, "q", messages[0].EventID)
		assert.Equal(t, "a", messages[1].EventID)
		assert.Equal(t, 3, calls)

		calls = 0
		args, err = json.Marshal(LoadSessionRequest{EventID: "missing-anchor", Before: 1})
		require.NoError(t, err)
		_, err = NewLoadTool().Call(customCtx, args)
		require.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)
		assert.Equal(t, 1, calls)
	})
}

func TestLoadTool_KeepsAnchorWhenEvictedDuringBackfill(t *testing.T) {
	for _, explicitTargetSession := range []bool{false, true} {
		name := "current session"
		if explicitTargetSession {
			name = "explicit target session"
		}
		t.Run(name, func(t *testing.T) {
			svc := sessioninmemory.NewSessionService(sessioninmemory.WithSessionEventLimit(3))
			t.Cleanup(func() { require.NoError(t, svc.Close()) })
			bg := context.Background()
			targetKey := session.Key{AppName: "app", UserID: "user", SessionID: "target-sess"}
			targetSess, err := svc.CreateSession(bg, targetKey, nil)
			require.NoError(t, err)
			appendEvt := func(id string, msgs ...model.Message) {
				t.Helper()
				evt := &event.Event{ID: id, Response: &model.Response{Done: true}}
				for _, msg := range msgs {
					evt.Choices = append(evt.Choices, model.Choice{Message: msg})
				}
				require.NoError(t, svc.AppendEvent(bg, targetSess, evt))
			}
			appendEvt("u0", model.NewUserMessage("start"))
			appendEvt("first", model.NewToolMessage("auto_call_0", "report", "first payload"))
			appendEvt(
				"caption-only",
				model.NewToolMessage("img-call", "image", ""),
				model.Message{Role: model.RoleUser, ToolID: "img-call", Content: "Image sample."},
			)

			activeSess := targetSess
			req := LoadSessionRequest{
				EventID:    "first",
				ToolCallID: "auto_call_0",
				After:      1,
			}
			if explicitTargetSession {
				otherKey := session.Key{AppName: "app", UserID: "user", SessionID: "current-sess"}
				activeSess, err = svc.CreateSession(bg, otherKey, nil)
				require.NoError(t, err)
				req.SessionID = targetKey.SessionID
			}

			evicted := false
			var requestedAfter []int
			var retryErr error
			wrapped := &mockSessionService{
				Service: svc,
				windowFunc: func(wreq session.EventWindowRequest) (*session.EventWindow, error) {
					requestedAfter = append(requestedAfter, wreq.After)
					if wreq.After > 1 && !evicted {
						evicted = true
						// With limit=3, appending a new user turn and a reused-ID tool
						// result evicts u0 and first so only the new turn and second remain.
						appendEvt("u1", model.NewUserMessage("next"))
						appendEvt("second", model.NewToolMessage("auto_call_0", "report", "second payload"))
						if !explicitTargetSession {
							refreshed, gerr := svc.GetSession(bg, targetKey)
							require.NoError(t, gerr)
							activeSess.Events = refreshed.Events
						}
						win, err := svc.GetEventWindow(bg, wreq)
						retryErr = err
						return win, err
					}
					return svc.GetEventWindow(bg, wreq)
				},
			}
			inv := &agent.Invocation{
				Session:        activeSess,
				SessionService: wrapped,
			}
			ctx := agent.NewInvocationContext(bg, inv)
			args, err := json.Marshal(req)
			require.NoError(t, err)
			result, err := NewLoadTool().Call(ctx, args)
			require.NoError(t, err)
			require.ErrorIs(t, retryErr, session.ErrEventWindowAnchorNotFound)
			resp := result.(*LoadSessionResponse)
			assert.Equal(t, "first", resp.EventID)
			require.Len(t, resp.Messages, 1)
			assert.Equal(t, "first", resp.Messages[0].EventID)
			assert.Equal(t, "report: first payload", resp.Messages[0].Content)
			assert.Equal(t, []int{1, 2}, requestedAfter)
			// Verify the post-eviction history really made "second" look unique,
			// confirming only the initial-miss guard kept the anchor pinned to "first".
			postEvictionFallback, fbErr := resolveFallbackAnchorEventIDByToolCallID(
				bg, svc, inv, targetKey, "first", "auto_call_0",
			)
			require.NoError(t, fbErr)
			assert.Equal(t, "second", postEvictionFallback)
		})
	}
}

func TestLoadTool_PreservesTargetWhenBackfillHitsDeletedArtifactOrCancellation(t *testing.T) {
	bg := context.Background()
	inner := sessioninmemory.NewSessionService()
	t.Cleanup(func() { require.NoError(t, inner.Close()) })
	artifacts := artifactinmemory.NewService()
	extSvc := sessionext.Wrap(inner, artifacts, sessionext.Config{Enabled: true})

	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess-ext"}
	sess, err := extSvc.CreateSession(bg, key, nil)
	require.NoError(t, err)

	imgCaption := "old image"
	imgEvt := &event.Event{
		ID: "old-img",
		Response: &model.Response{Done: true, Choices: []model.Choice{{
			Message: model.Message{
				Role: model.RoleUser,
				ContentParts: []model.ContentPart{
					{Type: model.ContentTypeText, Text: &imgCaption},
					{Type: model.ContentTypeImage, Image: &model.Image{Format: "png", Data: []byte("png-bytes")}},
				},
			},
		}}},
	}
	emptyCaptionEvt := &event.Event{
		ID: "empty-caption",
		Response: &model.Response{Done: true, Choices: []model.Choice{
			{Message: model.NewToolMessage("call-img", "image", "")},
			{Message: model.Message{Role: model.RoleUser, ToolID: "call-img", Content: "Image sample."}},
		}},
	}
	targetEvt := &event.Event{
		ID: "target",
		Response: &model.Response{Done: true, Choices: []model.Choice{
			{Message: model.NewToolMessage("call-target", "report", "abcdefgh")},
		}},
	}
	for _, evt := range []*event.Event{imgEvt, emptyCaptionEvt, targetEvt} {
		require.NoError(t, extSvc.AppendEvent(bg, sess, evt))
	}

	info := artifact.SessionInfo{AppName: key.AppName, UserID: key.UserID, SessionID: key.SessionID}
	names, err := artifacts.ListArtifactKeys(bg, info)
	require.NoError(t, err)
	require.NotEmpty(t, names)
	for _, name := range names {
		require.NoError(t, artifacts.DeleteArtifact(bg, info, name))
	}

	// Confirm expanding to before=2 fails during artifact hydration.
	windowSvc := extSvc.(session.WindowService)
	_, err = windowSvc.GetEventWindow(bg, session.EventWindowRequest{
		Key: key, AnchorEventID: "target", Before: 2,
	})
	require.Error(t, err)

	ctx := agent.NewInvocationContext(bg, &agent.Invocation{
		Session:        sess,
		SessionService: extSvc,
	})
	args, err := json.Marshal(LoadSessionRequest{
		EventID:      "target",
		ToolCallID:   "call-target",
		Before:       1,
		ContentLimit: 4,
	})
	require.NoError(t, err)
	result, err := NewLoadTool().Call(ctx, args)
	require.NoError(t, err)
	resp := result.(*LoadSessionResponse)
	assert.Equal(t, "target", resp.EventID)
	require.Len(t, resp.Messages, 1)
	assert.Equal(t, "target", resp.Messages[0].EventID)
	assert.Equal(t, "abcd", resp.Messages[0].Content)

	// Initial read errors still propagate.
	initArgs, err := json.Marshal(LoadSessionRequest{
		EventID:      "target",
		ToolCallID:   "call-target",
		Before:       2,
		ContentLimit: 4,
	})
	require.NoError(t, err)
	_, err = NewLoadTool().Call(ctx, initArgs)
	require.Error(t, err)

	// Cancellation and deadlines during neighbor backfill propagate rather than
	// swallowing errors or triggering anchor fallback.
	for _, tc := range []struct {
		name    string
		backErr error
	}{
		{name: "canceled", backErr: context.Canceled},
		{name: "deadline exceeded", backErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := &mockSessionService{
				Service: inner,
				windowFunc: func(req session.EventWindowRequest) (*session.EventWindow, error) {
					if req.Before > 1 {
						return nil, tc.backErr
					}
					return inner.GetEventWindow(bg, req)
				},
			}
			cancelCtx := agent.NewInvocationContext(bg, &agent.Invocation{
				Session:        sess,
				SessionService: wrapped,
			})
			_, err := NewLoadTool().Call(cancelCtx, args)
			require.ErrorIs(t, err, tc.backErr)

			// session_search also stops instead of returning a canceled window.
			searchWin := searchResultWindow(cancelCtx, wrapped, session.EventSearchResult{
				SessionKey: key,
				Event:      *targetEvt,
			}, 0)
			assert.Nil(t, searchWin)
		})
	}
}

func TestLoadTool_SchemaDescribesToolCallIDSelection(t *testing.T) {
	decl := NewLoadTool().Declaration()
	require.NotNil(t, decl)
	require.NotNil(t, decl.InputSchema)

	assert.Contains(t, decl.Description, "event_id and tool_call_id")

	eventProp := decl.InputSchema.Properties["event_id"]
	require.NotNil(t, eventProp)
	assert.Contains(t, eventProp.Description, "tool_call_id")

	toolCallProp := decl.InputSchema.Properties["tool_call_id"]
	require.NotNil(t, toolCallProp)
	assert.Contains(t, toolCallProp.Description, "select a specific tool result")
	assert.Contains(t, toolCallProp.Description, "event_id")
	assert.Contains(t, toolCallProp.Description, "fallback when event_id is unavailable")
}

func TestSearchTool_ParallelToolResultsExpanded(t *testing.T) {
	createdAt := time.Date(2025, 4, 7, 10, 30, 0, 0, time.UTC)
	parallelEvent := event.Event{
		ID:        "evt-parallel",
		Timestamp: createdAt,
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-a",
						ToolName: "tool_a",
						Content:  "alpha metric value",
					},
				},
				{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-b",
						ToolName: "tool_b",
						Content:  "beta secret token",
					},
				},
			},
		},
	}

	storedSession := session.NewSession("app", "user", "sess")
	storedSession.Events = []event.Event{parallelEvent}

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
		window: &session.EventWindow{
			SessionKey: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			AnchorEventID: "evt-parallel",
			Entries: []session.EventWindowEntry{{
				Event:     parallelEvent,
				CreatedAt: createdAt,
			}},
		},
	}

	inv := &agent.Invocation{
		Session:        storedSession,
		SessionService: svc,
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(&SearchSessionRequest{
		Query: "beta secret token",
		Scope: ScopeCurrentSession,
	})
	require.NoError(t, err)

	result, err := NewSearchTool().Call(ctx, args)
	require.NoError(t, err)

	resp, ok := result.(*SearchSessionResponse)
	require.True(t, ok)
	require.Len(t, resp.Results, 1)

	hit := resp.Results[0]
	assert.Equal(t, "evt-parallel", hit.EventID)
	assert.Equal(t, model.RoleTool, hit.Role)
	assert.Empty(t, hit.ToolCallID)
	assert.Empty(t, hit.ToolName)
	assert.Equal(
		t,
		len("alpha metric value")+len("beta secret token"),
		hit.ContentBytes,
	)
	assert.Contains(t, hit.Snippet, "[match] tool: tool_a: alpha metric value")
	assert.Contains(t, hit.Snippet, "[match] tool: tool_b: beta secret token")
	require.Len(t, hit.Context, 2)
	assert.Equal(t, "call-a", hit.Context[0].ToolCallID)
	assert.Equal(t, "tool_a: alpha metric value", hit.Context[0].Content)
	assert.Equal(t, "call-b", hit.Context[1].ToolCallID)
	assert.Equal(t, "tool_b: beta secret token", hit.Context[1].Content)
}

func TestSearchTool_MatchesToolResultCaptionWithoutPreviewingIt(t *testing.T) {
	caption := "Image sample."
	evt := event.Event{
		ID: "evt-image",
		Response: &model.Response{Done: true, Choices: []model.Choice{
			{Message: model.Message{
				Role: model.RoleUser, ToolID: "call-a",
				ContentParts: []model.ContentPart{{Type: model.ContentTypeText, Text: &caption}},
			}},
			{Message: model.NewToolMessage("call-a", "image", "abcdefghij")},
		}},
	}
	sess := session.NewSession("app", "user", "sess")
	sess.Events = []event.Event{evt}
	svc := &mockSessionService{
		getSessionFunc: func(session.Key, ...session.Option) (*session.Session, error) {
			return sess, nil
		},
		window: &session.EventWindow{
			AnchorEventID: evt.ID,
			Entries:       []session.EventWindowEntry{{Event: evt}},
		},
	}
	ctx := agent.NewInvocationContext(context.Background(), &agent.Invocation{
		Session: sess, SessionService: svc,
	})
	search := func(query string) []SearchSessionHit {
		t.Helper()
		args, err := json.Marshal(SearchSessionRequest{Query: query, Scope: ScopeCurrentSession})
		require.NoError(t, err)
		result, err := NewSearchTool().Call(ctx, args)
		require.NoError(t, err)
		return result.(*SearchSessionResponse).Results
	}
	hits := search("sample")
	require.Len(t, hits, 1)
	hit := hits[0]
	assert.Equal(t, evt.ID, hit.EventID)
	assert.Equal(t, "call-a", hit.ToolCallID)
	assert.Equal(t, "image", hit.ToolName)
	assert.Equal(t, 10, hit.ContentBytes)
	assert.Equal(t, "[match] tool: image: abcdefghij", hit.Snippet)
	require.Len(t, hit.Context, 1)
	assert.Equal(t, "image: abcdefghij", hit.Context[0].Content)
	require.Len(t, search("abcdefghij"), 1)

	args, err := json.Marshal(LoadSessionRequest{
		EventID: hit.EventID, ToolCallID: hit.ToolCallID, ContentOffset: 4, ContentLimit: 4,
	})
	require.NoError(t, err)
	result, err := NewLoadTool().Call(ctx, args)
	require.NoError(t, err)
	messages := result.(*LoadSessionResponse).Messages
	require.Len(t, messages, 1)
	assert.Equal(t, "efgh", messages[0].Content)

	indexed := session.EventSearchResult{Event: evt, Text: caption}
	assert.Equal(t, hit.Snippet, resultSnippet(indexed, nil))
	evt.Choices[1].Message.Content = ""
	assert.Empty(t, search("sample"))
	assert.Equal(t, "<empty>", resultSnippet(indexed, nil))
	assert.Equal(t, "<empty>", resultSnippet(indexed, svc.window))

	// A different call's payload cannot make an empty result's caption searchable.
	evt.Choices = append(evt.Choices, model.Choice{Message: model.NewToolMessage("call-b", "other", "bravo")})
	assert.Empty(t, search("sample"))
	require.Len(t, search("bravo"), 1)

	// A local match comes from the readable bodies, even when their joined
	// text happens to equal the excluded caption.
	evt.Choices = append(evt.Choices, model.Choice{Message: model.NewToolMessage("call-c", "last", "charlie")})
	caption = "other: bravo\nlast: charlie"
	require.Len(t, search("charlie"), 1)

	// A callback that replaces the original entirely is still a readable result.
	caption = "Image sample."
	evt.Choices = evt.Choices[:1]
	hits = search("sample")
	require.Len(t, hits, 1)
	require.Len(t, hits[0].Context, 1)
	assert.Equal(t, caption, hits[0].Context[0].Content)
}

func TestSearchTool_SkipsIndexedCaptionWithoutToolBody(t *testing.T) {
	const caption = "Image sample."
	target := event.Event{ID: "empty", Response: &model.Response{Done: true, Choices: []model.Choice{
		{Message: model.Message{Role: model.RoleUser, ToolID: "call-a", Content: caption}},
		{Message: model.NewToolMessage("call-a", "image", "")},
	}}}
	neighbor := event.Event{ID: "neighbor", Response: &model.Response{Done: true, Choices: []model.Choice{
		{Message: model.NewUserMessage("unrelated question")},
	}}}
	sess := session.NewSession("app", "user", "sess")
	sess.Events = []event.Event{neighbor, target}
	svc := &mockSessionService{
		searchResults: []session.EventSearchResult{{
			SessionKey: session.Key{AppName: sess.AppName, UserID: sess.UserID, SessionID: sess.ID},
			Event:      target,
			Role:       model.RoleTool,
			Text:       caption,
		}},
		getSessionFunc: func(session.Key, ...session.Option) (*session.Session, error) {
			return sess, nil
		},
		window: &session.EventWindow{
			AnchorEventID: target.ID,
			Entries:       []session.EventWindowEntry{{Event: neighbor}, {Event: target}},
		},
	}
	ctx := agent.NewInvocationContext(context.Background(), &agent.Invocation{
		Session: sess, SessionService: svc,
	})
	search := func(query string) []SearchSessionHit {
		t.Helper()
		args, err := json.Marshal(SearchSessionRequest{Query: query, Scope: ScopeCurrentSession, TopK: 1})
		require.NoError(t, err)
		result, err := NewSearchTool().Call(ctx, args)
		require.NoError(t, err)
		return result.(*SearchSessionResponse).Results
	}

	// An indexed caption cannot make the neighbor or an empty snippet a hit.
	assert.Empty(t, search("sample"))
	svc.window = nil
	assert.Empty(t, search("sample"))
	assert.Empty(t, svc.lastWindowReq.AnchorEventID)

	// The invalid candidate must not consume the only slot or block local scanning.
	valid := event.Event{ID: "valid", Response: &model.Response{Done: true, Choices: []model.Choice{
		{Message: model.NewToolMessage("call-b", "other", "sample payload")},
	}}}
	sess.Events = append(sess.Events, valid)
	hits := search("sample")
	require.Len(t, hits, 1)
	assert.Equal(t, valid.ID, hits[0].EventID)

	svc.searchReqs = nil
	search("What is sample?")
	require.Len(t, svc.searchReqs, 2)
	assert.Equal(t, "sample", svc.searchReqs[1].Query)

	// The indexed text belongs to call-a. The readable body of call-b
	// cannot make that caption a match.
	target.Choices = append(target.Choices, model.Choice{Message: model.NewToolMessage("call-b", "other", "bravo")})
	hits = search("sample")
	require.Len(t, hits, 1)
	assert.Equal(t, valid.ID, hits[0].EventID)

	// Only the indexed hit can satisfy these checks.
	sess.Events = nil
	svc.searchResults[0].Text = "other: bravo"
	hits = search("bravo")
	require.Len(t, hits, 1)
	assert.Equal(t, target.ID, hits[0].EventID)
	assert.Equal(t, "[match] tool: other: bravo", hits[0].Snippet)

	// A readable sibling may have the same text as the invalid caption.
	svc.searchResults[0].Text = caption
	target.Choices[2].Message.Content = caption
	hits = search("sample")
	require.Len(t, hits, 1)
	assert.Equal(t, target.ID, hits[0].EventID)

	// The backend may also return custom text that identifies no single choice.
	svc.searchResults[0].Text = "image sample with context"
	target.Choices[2].Message.Content = "bravo"
	hits = search("sample")
	require.Len(t, hits, 1)
	assert.Equal(t, target.ID, hits[0].EventID)

	// A caption whose own tool result has readable text remains a valid hit.
	svc.searchResults[0].Text = caption
	target.Choices[1].Message.Content = "image payload"
	hits = search("sample")
	require.Len(t, hits, 1)
	assert.Equal(t, target.ID, hits[0].EventID)

	// Multi-part captions joined with spaces by an indexer (such as pgvector)
	// still match recall's newline-joined parts in both keep and discard cases.
	partOne, partTwo := "Image", "sample."
	splitParts := []model.ContentPart{
		{Type: model.ContentTypeText, Text: &partOne},
		{Type: model.ContentTypeText, Text: &partTwo},
	}
	// Case 1: valid caption split across parts, invalid caption single-part with same words -> keep.
	target.Choices = []model.Choice{
		{Message: model.Message{Role: model.RoleUser, ToolID: "call-a", Content: caption}},
		{Message: model.NewToolMessage("call-a", "image", "")},
		{Message: model.Message{Role: model.RoleUser, ToolID: "call-b", ContentParts: splitParts}},
		{Message: model.NewToolMessage("call-b", "other", "bravo")},
	}
	svc.searchResults[0].Text = caption
	hits = search("sample")
	require.Len(t, hits, 1)
	assert.Equal(t, target.ID, hits[0].EventID)

	// Case 2: invalid caption split across parts, unrelated valid sibling -> discard.
	target.Choices = []model.Choice{
		{Message: model.Message{Role: model.RoleUser, ToolID: "call-a", ContentParts: splitParts}},
		{Message: model.NewToolMessage("call-a", "image", "")},
		{Message: model.NewToolMessage("call-b", "other", "bravo")},
	}
	svc.searchResults[0].Text = caption
	assert.Empty(t, search("sample"))

	// Case 3: valid tool result split across parts with tool name prefix -> keep.
	target.Choices[0].Message.Content = "other: " + caption
	target.Choices[2].Message.Content = ""
	target.Choices[2].Message.ContentParts = splitParts
	svc.searchResults[0].Text = "other: " + caption
	hits = search("sample")
	require.Len(t, hits, 1)
	assert.Equal(t, target.ID, hits[0].EventID)

	// A partial event carrying an attachment is discarded.
	target.Response.IsPartial = true
	assert.Empty(t, search("sample"))
}

func TestSearchTool_ParallelToolResultsWithoutWindow(t *testing.T) {
	response := &model.Response{Done: true, Choices: []model.Choice{
		{Message: model.NewToolMessage("call-a", "tool_a", "alpha")},
		{Message: model.NewToolMessage("call-b", "tool_b", "beta")},
	}}
	svc := &mockSessionService{Service: sessioninmemory.NewSessionService()}
	t.Cleanup(func() { require.NoError(t, svc.Close()) })
	for i, id := range []string{"first", "second", "third"} {
		svc.searchResults = append(svc.searchResults, session.EventSearchResult{
			SessionKey: session.Key{AppName: "app", UserID: "user", SessionID: "sess"},
			Event:      event.Event{ID: id, Response: response},
			Role:       model.RoleTool,
			Text:       "alpha",
			Score:      1 - float64(i)/10,
		})
	}
	var windows []string
	svc.windowFunc = func(req session.EventWindowRequest) (*session.EventWindow, error) {
		windows = append(windows, req.AnchorEventID)
		return &session.EventWindow{
			AnchorEventID: req.AnchorEventID,
			Entries: []session.EventWindowEntry{{
				Event: event.Event{ID: req.AnchorEventID, Response: response},
			}},
		}, nil
	}
	ctx := agent.NewInvocationContext(context.Background(), &agent.Invocation{
		Session:        session.NewSession("app", "user", "sess"),
		SessionService: svc,
	})
	args, err := json.Marshal(SearchSessionRequest{
		Query: "alpha", Scope: ScopeCurrentSession, TopK: 3,
	})
	require.NoError(t, err)
	result, err := NewSearchTool().Call(ctx, args)
	require.NoError(t, err)
	hits := result.(*SearchSessionResponse).Results
	require.Len(t, hits, 3)
	assert.Equal(t, []string{"first", "second"}, windows)
	assert.Empty(t, hits[2].Context)
	assert.Equal(t, "[match] tool: tool_a: alpha\n[match] tool: tool_b: beta", hits[2].Snippet)
	assert.Equal(t, len("alpha")+len("beta"), hits[2].ContentBytes)
	assert.False(t, hits[2].ContentTruncated)
}

func TestSearchTool_ContextCapsToolResultPreviewBudget(t *testing.T) {
	createdAt := time.Date(2025, 4, 7, 10, 30, 0, 0, time.UTC)
	shortBody := strings.Repeat("s", 30)
	largeBody := strings.Repeat("L", 1024*1024)

	runSearchWithChoices := func(
		t *testing.T,
		choices []model.Choice,
	) *SearchSessionResponse {
		t.Helper()
		evt := event.Event{
			ID:        "evt-parallel",
			Timestamp: createdAt,
			Response: &model.Response{
				Done:    true,
				Choices: choices,
			},
		}
		sess := session.NewSession("app", "user", "sess")
		sess.Events = []event.Event{evt}
		svc := &mockSessionService{
			Service: sessioninmemory.NewSessionService(),
			searchResults: []session.EventSearchResult{{
				SessionKey: session.Key{
					AppName:   "app",
					UserID:    "user",
					SessionID: "sess",
				},
				EventCreatedAt: createdAt,
				Event:          evt,
				Role:           model.RoleTool,
				Score:          0.95,
			}},
			window: &session.EventWindow{
				SessionKey: session.Key{
					AppName:   "app",
					UserID:    "user",
					SessionID: "sess",
				},
				AnchorEventID: "evt-parallel",
				Entries: []session.EventWindowEntry{{
					Event:     evt,
					CreatedAt: createdAt,
				}},
			},
		}
		inv := &agent.Invocation{
			Session:        sess,
			SessionService: svc,
		}
		ctx := agent.NewInvocationContext(context.Background(), inv)
		args, err := json.Marshal(&SearchSessionRequest{
			Query: "parallel result",
			Scope: ScopeCurrentSession,
		})
		require.NoError(t, err)
		result, err := NewSearchTool().Call(ctx, args)
		require.NoError(t, err)
		resp, ok := result.(*SearchSessionResponse)
		require.True(t, ok)
		return resp
	}

	t.Run("short then 1 MiB stays within 4 KiB budget", func(t *testing.T) {
		resp := runSearchWithChoices(t, []model.Choice{
			{
				Message: model.Message{
					Role:     model.RoleTool,
					ToolID:   "call-short",
					ToolName: "tool_short",
					Content:  shortBody,
				},
			},
			{
				Message: model.Message{
					Role:     model.RoleTool,
					ToolID:   "call-large",
					ToolName: "tool_large",
					Content:  largeBody,
				},
			},
		})
		require.Len(t, resp.Results, 1)
		hit := resp.Results[0]
		require.Len(t, hit.Context, 2)

		assert.Equal(t, "call-short", hit.Context[0].ToolCallID)
		assert.Equal(t, "tool_short: "+shortBody, hit.Context[0].Content)
		assert.Equal(t, len(shortBody), hit.Context[0].ContentBytes)
		assert.Equal(t, len(shortBody), hit.Context[0].ReturnedBytes)
		assert.False(t, hit.Context[0].ContentTruncated)

		wantLargeReturned := searchContextToolBudget - len(shortBody)
		assert.Equal(t, "call-large", hit.Context[1].ToolCallID)
		assert.Equal(t, "tool_large", hit.Context[1].ToolName)
		assert.Equal(t, len(largeBody), hit.Context[1].ContentBytes)
		assert.Equal(t, wantLargeReturned, hit.Context[1].ReturnedBytes)
		assert.Equal(t, largeBody[:wantLargeReturned], hit.Context[1].Content)
		assert.True(t, hit.Context[1].ContentTruncated)
		assert.LessOrEqual(
			t,
			hit.Context[0].ReturnedBytes+hit.Context[1].ReturnedBytes,
			searchContextToolBudget,
		)
	})

	t.Run("1 MiB then short preserves short fairly and keeps order", func(t *testing.T) {
		resp := runSearchWithChoices(t, []model.Choice{
			{
				Message: model.Message{
					Role:     model.RoleTool,
					ToolID:   "call-large",
					ToolName: "tool_large",
					Content:  largeBody,
				},
			},
			{
				Message: model.Message{
					Role:     model.RoleTool,
					ToolID:   "call-short",
					ToolName: "tool_short",
					Content:  shortBody,
				},
			},
		})
		require.Len(t, resp.Results, 1)
		hit := resp.Results[0]
		require.Len(t, hit.Context, 2)

		wantLargeReturned := searchContextToolBudget - len(shortBody)
		assert.Equal(t, "call-large", hit.Context[0].ToolCallID)
		assert.Equal(t, len(largeBody), hit.Context[0].ContentBytes)
		assert.Equal(t, wantLargeReturned, hit.Context[0].ReturnedBytes)
		assert.True(t, hit.Context[0].ContentTruncated)

		assert.Equal(t, "call-short", hit.Context[1].ToolCallID)
		assert.Equal(t, "tool_short: "+shortBody, hit.Context[1].Content)
		assert.Equal(t, len(shortBody), hit.Context[1].ContentBytes)
		assert.Equal(t, len(shortBody), hit.Context[1].ReturnedBytes)
		assert.False(t, hit.Context[1].ContentTruncated)
	})

	t.Run("anchor and neighbor tool results share 4 KiB budget without capping assistant", func(t *testing.T) {
		bigTool := strings.Repeat("T", 10*1024)
		bigAssistant := strings.Repeat("A", 5*1024)
		window := &session.EventWindow{
			AnchorEventID: "evt-anchor",
			Entries: []session.EventWindowEntry{
				{
					Event: event.Event{
						ID: "evt-before",
						Response: &model.Response{
							Choices: []model.Choice{{
								Message: model.Message{
									Role:     model.RoleTool,
									ToolID:   "call-before",
									ToolName: "prev_tool",
									Content:  bigTool,
								},
							}},
						},
					},
					CreatedAt: createdAt.Add(-time.Minute),
				},
				{
					Event: event.Event{
						ID: "evt-anchor",
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										Role:     model.RoleTool,
										ToolID:   "call-a",
										ToolName: "tool_a",
										Content:  bigTool,
									},
								},
								{
									Message: model.Message{
										Role:     model.RoleTool,
										ToolID:   "call-b",
										ToolName: "tool_b",
										Content:  bigTool,
									},
								},
							},
						},
					},
					CreatedAt: createdAt,
				},
				{
					Event: event.Event{
						ID: "evt-after",
						Response: &model.Response{
							Choices: []model.Choice{{
								Message: model.Message{
									Role:    model.RoleAssistant,
									Content: bigAssistant,
								},
							}},
						},
					},
					CreatedAt: createdAt.Add(time.Minute),
				},
			},
		}

		msgs := searchResultContext(window)
		require.Len(t, msgs, 4)

		totalToolBytes := 0
		for _, idx := range []int{0, 1, 2} {
			assert.Equal(t, model.RoleTool, msgs[idx].Role)
			assert.NotEmpty(t, msgs[idx].ToolCallID)
			assert.Equal(t, len(bigTool), msgs[idx].ContentBytes)
			assert.True(t, msgs[idx].ContentTruncated)
			assert.Equal(t, len(msgs[idx].Content), msgs[idx].ReturnedBytes)
			totalToolBytes += msgs[idx].ReturnedBytes
		}
		assert.Equal(t, "call-before", msgs[0].ToolCallID)
		assert.Equal(t, "call-a", msgs[1].ToolCallID)
		assert.Equal(t, "call-b", msgs[2].ToolCallID)
		assert.LessOrEqual(t, totalToolBytes, searchContextToolBudget)
		assert.Equal(t, model.RoleAssistant, msgs[3].Role)
		assert.Equal(t, bigAssistant, msgs[3].Content)
	})

	t.Run("2-byte budget keeps ASCII short result and clamps leading CJK to empty", func(t *testing.T) {
		window := &session.EventWindow{
			AnchorEventID: "evt-utf8",
			Entries: []session.EventWindowEntry{{
				Event: event.Event{
					ID: "evt-utf8",
					Response: &model.Response{
						Choices: []model.Choice{
							{
								Message: model.Message{
									Role:     model.RoleTool,
									ToolID:   "call-zh",
									ToolName: "tool_zh",
									Content:  "中文正文",
								},
							},
							{
								Message: model.Message{
									Role:     model.RoleTool,
									ToolID:   "call-ascii",
									ToolName: "tool_ascii",
									Content:  "a",
								},
							},
						},
					},
				},
				CreatedAt: createdAt,
			}},
		}

		msgs := searchResultContextWithBudget(window, 2)
		require.Len(t, msgs, 2)

		assert.Equal(t, "call-zh", msgs[0].ToolCallID)
		assert.Equal(t, "tool_zh", msgs[0].ToolName)
		assert.Empty(t, msgs[0].Content)
		assert.True(t, utf8.ValidString(msgs[0].Content))
		assert.Equal(t, len("中文正文"), msgs[0].ContentBytes)
		assert.Equal(t, 0, msgs[0].ReturnedBytes)
		assert.True(t, msgs[0].ContentTruncated)

		assert.Equal(t, "call-ascii", msgs[1].ToolCallID)
		assert.Equal(t, "tool_ascii: a", msgs[1].Content)
		assert.Equal(t, 1, msgs[1].ContentBytes)
		assert.Equal(t, 1, msgs[1].ReturnedBytes)
		assert.False(t, msgs[1].ContentTruncated)
		assert.LessOrEqual(t, msgs[0].ReturnedBytes+msgs[1].ReturnedBytes, 2)
	})

	t.Run("zero budget and tool_name prefix exclusion", func(t *testing.T) {
		window := &session.EventWindow{
			AnchorEventID: "evt-prefix",
			Entries: []session.EventWindowEntry{{
				Event: event.Event{
					ID: "evt-prefix",
					Response: &model.Response{
						Choices: []model.Choice{{
							Message: model.Message{
								Role:     model.RoleTool,
								ToolID:   "call-prefix",
								ToolName: "very_long_tool_name_prefix",
								Content:  "0123456789",
							},
						}},
					},
				},
				CreatedAt: createdAt,
			}},
		}

		exact := searchResultContextWithBudget(window, 10)
		require.Len(t, exact, 1)
		assert.Equal(t, "very_long_tool_name_prefix: 0123456789", exact[0].Content)
		assert.Equal(t, 10, exact[0].ContentBytes)
		assert.Equal(t, 10, exact[0].ReturnedBytes)
		assert.False(t, exact[0].ContentTruncated)

		zero := searchResultContextWithBudget(window, 0)
		require.Len(t, zero, 1)
		assert.Equal(t, "call-prefix", zero[0].ToolCallID)
		assert.Equal(t, "very_long_tool_name_prefix", zero[0].ToolName)
		assert.Empty(t, zero[0].Content)
		assert.Equal(t, 10, zero[0].ContentBytes)
		assert.Equal(t, 0, zero[0].ReturnedBytes)
		assert.True(t, zero[0].ContentTruncated)
	})
}

func TestLoadAndSearchTool_MultiCandidateAssistantKeepsFirstChoice(t *testing.T) {
	createdAt := time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC)
	assistantEvent := event.Event{
		ID:        "evt-assist",
		Timestamp: createdAt,
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "primary candidate answer",
					},
				},
				{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "secondary draft reply",
					},
				},
			},
		},
	}

	storedSession := session.NewSession("app", "user", "sess")
	storedSession.Events = []event.Event{assistantEvent}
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
		window: &session.EventWindow{
			SessionKey: session.Key{
				AppName:   "app",
				UserID:    "user",
				SessionID: "sess",
			},
			AnchorEventID: "evt-assist",
			Entries: []session.EventWindowEntry{{
				Event:     assistantEvent,
				CreatedAt: createdAt,
			}},
		},
	}
	inv := &agent.Invocation{
		Session:        storedSession,
		SessionService: svc,
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	loadArgs, err := json.Marshal(&LoadSessionRequest{
		EventID: "evt-assist",
		Before:  0,
		After:   1,
	})
	require.NoError(t, err)
	loadResult, err := NewLoadTool().Call(ctx, loadArgs)
	require.NoError(t, err)
	loadResp, ok := loadResult.(*LoadSessionResponse)
	require.True(t, ok)
	assert.Equal(t, 1, loadResp.Count)
	require.Len(t, loadResp.Messages, 1)
	assert.Equal(t, "primary candidate answer", loadResp.Messages[0].Content)

	searchArgs, err := json.Marshal(&SearchSessionRequest{
		Query: "primary candidate answer",
		Scope: ScopeCurrentSession,
	})
	require.NoError(t, err)
	searchResult, err := NewSearchTool().Call(ctx, searchArgs)
	require.NoError(t, err)
	searchResp, ok := searchResult.(*SearchSessionResponse)
	require.True(t, ok)
	require.Len(t, searchResp.Results, 1)
	assert.Contains(t, searchResp.Results[0].Snippet, "primary candidate answer")
	assert.NotContains(t, searchResp.Results[0].Snippet, "secondary draft reply")
	require.Len(t, searchResp.Results[0].Context, 1)
	assert.Equal(t, "primary candidate answer", searchResp.Results[0].Context[0].Content)

	altArgs, err := json.Marshal(&SearchSessionRequest{
		Query: "secondary draft reply",
		Scope: ScopeCurrentSession,
	})
	require.NoError(t, err)
	altResult, err := NewSearchTool().Call(ctx, altArgs)
	require.NoError(t, err)
	altResp, ok := altResult.(*SearchSessionResponse)
	require.True(t, ok)
	assert.Empty(t, altResp.Results)
}

func TestSearchTool_SnippetReservesSpaceForMatchWithPrecedingParallelTools(
	t *testing.T,
) {
	createdAt := time.Date(2025, 4, 7, 10, 30, 0, 0, time.UTC)
	prevEvent := event.Event{
		ID:        "evt-prev",
		Timestamp: createdAt.Add(-time.Minute),
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-1",
						ToolName: "tool_1",
						Content:  strings.Repeat("alpha-", 30),
					},
				},
				{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-2",
						ToolName: "tool_2",
						Content:  strings.Repeat("beta-", 30),
					},
				},
				{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-3",
						ToolName: "tool_3",
						Content:  strings.Repeat("gamma-", 30),
					},
				},
			},
		},
	}
	matchEvent := event.Event{
		ID:        "evt-match",
		Timestamp: createdAt,
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.Message{
					Role:    model.RoleAssistant,
					Content: "target match answer",
				},
			}},
		},
	}
	nextEvent := event.Event{
		ID:        "evt-next",
		Timestamp: createdAt.Add(time.Minute),
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.Message{
					Role:    model.RoleUser,
					Content: "follow up question",
				},
			}},
		},
	}
	window := &session.EventWindow{
		SessionKey: session.Key{
			AppName:   "app",
			UserID:    "user",
			SessionID: "sess",
		},
		AnchorEventID: "evt-match",
		Entries: []session.EventWindowEntry{
			{Event: prevEvent, CreatedAt: prevEvent.Timestamp},
			{Event: matchEvent, CreatedAt: matchEvent.Timestamp},
			{Event: nextEvent, CreatedAt: nextEvent.Timestamp},
		},
	}

	snippet, truncated := windowSnippetWithTruncation(window)
	assert.True(t, truncated)
	assert.LessOrEqual(t, utf8.RuneCountInString(snippet), maxSnippetLength)
	assert.Contains(t, snippet, "[match] assistant: target match answer")
	prevIdx := strings.Index(snippet, "tool: tool_1:")
	matchIdx := strings.Index(snippet, "[match] assistant: target match answer")
	require.GreaterOrEqual(t, prevIdx, 0, "preceding tool line should be present")
	require.GreaterOrEqual(t, matchIdx, 0, "match line should be present")
	assert.Less(t, prevIdx, matchIdx, "preceding context should remain before the match line")

	// Verify CJK preceding parallel results also keep the match line and valid UTF-8.
	cjkPrev := prevEvent
	cjkPrev.Response = prevEvent.Response.Clone()
	for i := range cjkPrev.Response.Choices {
		cjkPrev.Response.Choices[i].Message.Content = strings.Repeat("中文日志内容", 25)
	}
	cjkWindow := &session.EventWindow{
		SessionKey:    window.SessionKey,
		AnchorEventID: "evt-match",
		Entries: []session.EventWindowEntry{
			{Event: cjkPrev, CreatedAt: cjkPrev.Timestamp},
			{Event: matchEvent, CreatedAt: matchEvent.Timestamp},
		},
	}
	cjkSnippet, cjkTruncated := windowSnippetWithTruncation(cjkWindow)
	assert.True(t, cjkTruncated)
	assert.True(t, utf8.ValidString(cjkSnippet))
	assert.LessOrEqual(t, utf8.RuneCountInString(cjkSnippet), maxSnippetLength)
	assert.Contains(t, cjkSnippet, "[match] assistant: target match answer")
}

func TestLoadTool_CapsParallelNeighborAndAnchorToolResults(t *testing.T) {
	createdAt := time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC)
	largePayload := strings.Repeat("N", 20*1024)
	neighborChoices := make([]model.Choice, 16)
	for i := range neighborChoices {
		neighborChoices[i] = model.Choice{
			Message: model.Message{
				Role:     model.RoleTool,
				ToolID:   fmt.Sprintf("call-prev-%d", i),
				ToolName: fmt.Sprintf("prev_tool_%d", i),
				Content:  largePayload,
			},
		}
	}
	prevEvent := event.Event{
		ID:        "evt-prev",
		Timestamp: createdAt,
		Response: &model.Response{
			Done:    true,
			Choices: neighborChoices,
		},
	}

	t.Run("exact target with 16 large parallel neighbors stays within 4 KiB neighbor budget", func(t *testing.T) {
		targetEvent := event.Event{
			ID:        "evt-target",
			Timestamp: createdAt.Add(time.Minute),
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{
					{
						Message: model.Message{
							Role:     model.RoleTool,
							ToolID:   "call-sibling",
							ToolName: "sibling_tool",
							Content:  largePayload,
						},
					},
					{
						Message: model.Message{
							Role:     model.RoleTool,
							ToolID:   "call-target",
							ToolName: "target_tool",
							Content:  "ok",
						},
					},
				},
			},
		}
		svc := &mockSessionService{
			Service: sessioninmemory.NewSessionService(),
			window: &session.EventWindow{
				SessionKey: session.Key{
					AppName:   "app",
					UserID:    "user",
					SessionID: "sess",
				},
				AnchorEventID: "evt-target",
				Entries: []session.EventWindowEntry{
					{Event: prevEvent, CreatedAt: prevEvent.Timestamp},
					{Event: targetEvent, CreatedAt: targetEvent.Timestamp},
				},
			},
		}
		inv := &agent.Invocation{
			Session:        session.NewSession("app", "user", "sess"),
			SessionService: svc,
		}
		ctx := agent.NewInvocationContext(context.Background(), inv)

		args, err := json.Marshal(&LoadSessionRequest{
			EventID:    "evt-target",
			ToolCallID: "call-target",
		})
		require.NoError(t, err)

		result, err := NewLoadTool().Call(ctx, args)
		require.NoError(t, err)
		resp, ok := result.(*LoadSessionResponse)
		require.True(t, ok)

		require.Len(t, resp.Messages, 17)
		neighborReturned := 0
		for i := 0; i < 16; i++ {
			msg := resp.Messages[i]
			assert.Equal(t, "evt-prev", msg.EventID)
			assert.Equal(t, fmt.Sprintf("call-prev-%d", i), msg.ToolCallID)
			assert.Equal(t, len(largePayload), msg.ContentBytes)
			assert.True(t, msg.ContentTruncated)
			assert.Equal(t, len(msg.Content), msg.ReturnedBytes)
			neighborReturned += msg.ReturnedBytes
		}
		assert.LessOrEqual(t, neighborReturned, loadNeighborToolBudget)

		target := resp.Messages[16]
		assert.Equal(t, "evt-target", target.EventID)
		assert.Equal(t, "call-target", target.ToolCallID)
		assert.Equal(t, "target_tool: ok", target.Content)
		assert.Equal(t, 2, target.ContentBytes)
		assert.Equal(t, 2, target.ReturnedBytes)
		assert.False(t, target.ContentTruncated)
	})

	t.Run("large target gets full requested slice while neighbors share 4 KiB", func(t *testing.T) {
		targetPayload := strings.Repeat("X", 40*1024)
		targetEvent := event.Event{
			ID:        "evt-target",
			Timestamp: createdAt.Add(time.Minute),
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-target",
						ToolName: "target_tool",
						Content:  targetPayload,
					},
				}},
			},
		}
		svc := &mockSessionService{
			Service: sessioninmemory.NewSessionService(),
			window: &session.EventWindow{
				SessionKey: session.Key{
					AppName:   "app",
					UserID:    "user",
					SessionID: "sess",
				},
				AnchorEventID: "evt-target",
				Entries: []session.EventWindowEntry{
					{Event: prevEvent, CreatedAt: prevEvent.Timestamp},
					{Event: targetEvent, CreatedAt: targetEvent.Timestamp},
				},
			},
		}
		inv := &agent.Invocation{
			Session:        session.NewSession("app", "user", "sess"),
			SessionService: svc,
		}
		ctx := agent.NewInvocationContext(context.Background(), inv)

		args, err := json.Marshal(&LoadSessionRequest{
			EventID:       "evt-target",
			ToolCallID:    "call-target",
			ContentOffset: 100,
			ContentLimit:  32 * 1024,
		})
		require.NoError(t, err)

		result, err := NewLoadTool().Call(ctx, args)
		require.NoError(t, err)
		resp, ok := result.(*LoadSessionResponse)
		require.True(t, ok)
		require.Len(t, resp.Messages, 17)

		neighborReturned := 0
		for i := 0; i < 16; i++ {
			neighborReturned += resp.Messages[i].ReturnedBytes
		}
		assert.LessOrEqual(t, neighborReturned, loadNeighborToolBudget)

		target := resp.Messages[16]
		assert.Equal(t, "call-target", target.ToolCallID)
		assert.Equal(t, 100, target.ContentOffset)
		assert.Equal(t, 32*1024, target.ReturnedBytes)
		assert.Equal(t, len(targetPayload), target.ContentBytes)
		assert.True(t, target.ContentTruncated)
	})

	t.Run("event_id only on 16 parallel large anchor results shares content_limit fairly", func(t *testing.T) {
		anchorChoices := make([]model.Choice, 16)
		shortPayload := strings.Repeat("s", 30)
		anchorChoices[0] = model.Choice{
			Message: model.Message{
				Role:     model.RoleTool,
				ToolID:   "call-anchor-short",
				ToolName: "short_tool",
				Content:  shortPayload,
			},
		}
		for i := 1; i < 16; i++ {
			anchorChoices[i] = model.Choice{
				Message: model.Message{
					Role:     model.RoleTool,
					ToolID:   fmt.Sprintf("call-anchor-%d", i),
					ToolName: fmt.Sprintf("anchor_tool_%d", i),
					Content:  largePayload,
				},
			}
		}
		anchorEvent := event.Event{
			ID:        "evt-parallel-anchor",
			Timestamp: createdAt,
			Response: &model.Response{
				Done:    true,
				Choices: anchorChoices,
			},
		}
		svc := &mockSessionService{
			Service: sessioninmemory.NewSessionService(),
			window: &session.EventWindow{
				SessionKey: session.Key{
					AppName:   "app",
					UserID:    "user",
					SessionID: "sess",
				},
				AnchorEventID: "evt-parallel-anchor",
				Entries: []session.EventWindowEntry{{
					Event:     anchorEvent,
					CreatedAt: anchorEvent.Timestamp,
				}},
			},
		}
		inv := &agent.Invocation{
			Session:        session.NewSession("app", "user", "sess"),
			SessionService: svc,
		}
		ctx := agent.NewInvocationContext(context.Background(), inv)

		args, err := json.Marshal(&LoadSessionRequest{
			EventID: "evt-parallel-anchor",
			Before:  0,
			After:   1,
		})
		require.NoError(t, err)

		result, err := NewLoadTool().Call(ctx, args)
		require.NoError(t, err)
		resp, ok := result.(*LoadSessionResponse)
		require.True(t, ok)
		require.Len(t, resp.Messages, 16)

		assert.Equal(t, "call-anchor-short", resp.Messages[0].ToolCallID)
		assert.Equal(t, "short_tool: "+shortPayload, resp.Messages[0].Content)
		assert.Equal(t, 30, resp.Messages[0].ReturnedBytes)
		assert.False(t, resp.Messages[0].ContentTruncated)

		totalReturned := resp.Messages[0].ReturnedBytes
		for i := 1; i < 16; i++ {
			msg := resp.Messages[i]
			assert.Equal(t, fmt.Sprintf("call-anchor-%d", i), msg.ToolCallID)
			assert.Equal(t, len(largePayload), msg.ContentBytes)
			assert.True(t, msg.ContentTruncated)
			assert.Equal(t, len(msg.Content), msg.ReturnedBytes)
			totalReturned += msg.ReturnedBytes
		}
		assert.LessOrEqual(t, totalReturned, defaultContentLimit)
	})
}
