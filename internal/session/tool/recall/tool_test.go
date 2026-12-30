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

	// A later event may reuse the ID and even the text of the last hidden event.
	visibleEvent.ID = hiddenEvent.ID
	nextInvocation, nextRequest := hiddenEvent, hiddenEvent
	nextInvocation.InvocationID = "next"
	nextRequest.RequestID = "next"
	for _, tc := range []struct {
		name string
		evt  event.Event
	}{
		{"different text", visibleEvent},
		{"different invocation", nextInvocation},
		{"different request", nextRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current.Events[1] = tc.evt
			svc.searchResults[0].Event = tc.evt
			svc.searchResults[0].Text = tc.evt.Choices[0].Message.Content
			out, err := NewSearchTool().Call(ctx, args)
			require.NoError(t, err)
			hits := out.(*SearchSessionResponse).Results
			require.Len(t, hits, 1)
			assert.Equal(t, 0.8, hits[0].Score)
			assert.Contains(t, hits[0].Snippet, "hidden budget detail")
		})
	}
}

func TestSearchTool_CurrentHiddenBoundaryAtLaterOccurrence(t *testing.T) {
	first := historyEvent("x", model.NewUserMessage("earlier"))
	middle := historyEvent("y", model.NewUserMessage("budget"))
	last := historyEvent("x", model.NewUserMessage("later"))
	last.Timestamp = time.Date(2025, 4, 7, 10, 0, 0, 0, time.UTC)
	first.Timestamp = last.Timestamp.Add(-time.Minute)
	middle.Timestamp = last.Timestamp.Add(-time.Second)
	sess := session.NewSession("app", "user", "sess", session.WithSessionSummaries(map[string]*session.Summary{
		"": {Summary: "summary", Boundary: session.NewSummaryBoundaryWithEventID("", last.Timestamp, last.ID)},
	}))
	sess.Events = []event.Event{first, middle, last}
	svc := &mockSessionService{
		getSessionFunc: func(session.Key, ...session.Option) (*session.Session, error) { return sess, nil },
	}
	ctx := agent.NewInvocationContext(context.Background(), &agent.Invocation{Session: sess, SessionService: svc})
	svc.searchResults = []session.EventSearchResult{{
		SessionKey: session.Key{AppName: "app", UserID: "user", SessionID: "sess"},
		Event:      middle, EventCreatedAt: middle.Timestamp, Text: "budget", Score: 0.8,
	}}
	args := []byte(`{"scope":"current_hidden","query":"budget"}`)
	out, err := NewSearchTool().Call(ctx, args)
	require.NoError(t, err)
	hits := out.(*SearchSessionResponse).Results
	require.Len(t, hits, 1)
	assert.Equal(t, 0.8, hits[0].Score)

	// The local scan must use the same boundary as the indexed search.
	svc.searchResults = nil
	out, err = NewSearchTool().Call(ctx, args)
	require.NoError(t, err)
	hits = out.(*SearchSessionResponse).Results
	require.Len(t, hits, 1)
	assert.Equal(t, middle.ID, hits[0].EventID)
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

func historyEvent(id string, messages ...model.Message) event.Event {
	evt := event.Event{ID: id, Response: &model.Response{Done: true}}
	for _, msg := range messages {
		evt.Choices = append(evt.Choices, model.Choice{Message: msg})
	}
	return evt
}

func historyContext(t *testing.T, events ...event.Event) (context.Context, *mockSessionService) {
	t.Helper()
	ctx := context.Background()
	svc := sessioninmemory.NewSessionService()
	t.Cleanup(func() { require.NoError(t, svc.Close()) })
	sess, err := svc.CreateSession(ctx, session.Key{AppName: "app", UserID: "user", SessionID: "sess"}, nil)
	require.NoError(t, err)
	for i := range events {
		require.NoError(t, svc.AppendEvent(ctx, sess, &events[i]))
	}
	mock := &mockSessionService{
		Service: svc,
		windowFunc: func(req session.EventWindowRequest) (*session.EventWindow, error) {
			return svc.GetEventWindow(ctx, req)
		},
	}
	return agent.NewInvocationContext(ctx, &agent.Invocation{Session: sess, SessionService: mock}), mock
}

func loadHistory(t *testing.T, ctx context.Context, req LoadSessionRequest) []LoadedSessionMessage {
	t.Helper()
	args, err := json.Marshal(req)
	require.NoError(t, err)
	result, err := NewLoadTool().Call(ctx, args)
	require.NoError(t, err)
	return result.(*LoadSessionResponse).Messages
}

func searchHistory(t *testing.T, ctx context.Context, query string, topK int) []SearchSessionHit {
	t.Helper()
	args, err := json.Marshal(SearchSessionRequest{Scope: ScopeCurrentSession, Query: query, TopK: topK})
	require.NoError(t, err)
	result, err := NewSearchTool().Call(ctx, args)
	require.NoError(t, err)
	return result.(*SearchSessionResponse).Results
}

func TestLoadTool_ParallelToolResults(t *testing.T) {
	ctx, _ := historyContext(t,
		historyEvent("question", model.NewUserMessage("run both")),
		historyEvent("tools",
			model.NewToolMessage("a", "first", "alpha"),
			model.NewToolMessage("b", "second", "0123456789"),
		),
	)
	all := loadHistory(t, ctx, LoadSessionRequest{EventID: "tools", After: 1})
	require.Len(t, all, 2)
	assert.Equal(t, "first: alpha", all[0].Content)
	assert.Equal(t, "a", all[0].ToolCallID)
	assert.Equal(t, "second: 0123456789", all[1].Content)
	assert.Equal(t, "b", all[1].ToolCallID)

	for _, id := range []string{"tools", ""} {
		got := loadHistory(t, ctx, LoadSessionRequest{
			EventID: id, ToolCallID: "b", After: 1, ContentOffset: 3, ContentLimit: 4,
		})
		require.Len(t, got, 1)
		assert.Equal(t, "tools", got[0].EventID)
		assert.Equal(t, "3456", got[0].Content)
		assert.Equal(t, 10, got[0].ContentBytes)
		assert.Equal(t, 4, got[0].ReturnedBytes)
		assert.True(t, got[0].ContentTruncated)
	}

	hits := searchHistory(t, ctx, "0123456789", 1)
	require.Len(t, hits, 1)
	hit := hits[0]
	assert.Equal(t, model.RoleTool, hit.Role)
	assert.Empty(t, hit.ToolCallID)
	assert.Empty(t, hit.ToolName)
	assert.Equal(t, 15, hit.ContentBytes)
	assert.Contains(t, hit.Snippet, "[match] tool: first: alpha\n[match] tool: second: 0123456789")
	require.Len(t, hit.Context, 3)
	assert.Equal(t, all, hit.Context[1:])
}

func TestSearchTool_SameIDWithDifferentResults(t *testing.T) {
	hit := func(body string, score float64) session.EventSearchResult {
		return session.EventSearchResult{
			SessionKey: session.Key{AppName: "app", UserID: "user", SessionID: "other"},
			Event:      historyEvent("tools", model.NewToolMessage("b", "lookup", body)),
			Score:      score,
		}
	}
	first, second := hit("beta", 0.9), hit("betZ", 0.8)
	ctx, svc := historyContext(t)
	entries := []session.EventWindowEntry{{Event: first.Event}, {Event: second.Event}}
	svc.windowFunc = nil
	search := func(n int, results ...session.EventSearchResult) []SearchSessionHit {
		t.Helper()
		svc.searchResults = results
		svc.window = &session.EventWindow{AnchorEventID: "tools", Entries: entries[:n]}
		out, err := NewSearchTool().Call(ctx, []byte(`{"query":"beta","scope":"all_sessions"}`))
		require.NoError(t, err)
		return out.(*SearchSessionResponse).Results
	}
	hits := search(2, first, second, hit("beta", 0.7))
	require.Len(t, hits, 2)
	assert.Equal(t, 0.9, hits[0].Score)
	assert.Equal(t, "lookup: beta", hits[0].Snippet)
	assert.Equal(t, "lookup: betZ", hits[1].Snippet)

	// A window can include both versions or only the older one.
	for _, n := range []int{1, 2} {
		hits = search(n, second)
		require.Len(t, hits, 1)
		assert.Equal(t, "lookup: betZ", hits[0].Snippet)
		assert.Empty(t, hits[0].Context)
	}

	// With just an ID, only an unambiguous window can supply the context.
	idOnly := first
	idOnly.Event.Response = nil
	idOnly.Text = "index text"
	hits = search(1, idOnly)
	require.Len(t, hits, 1)
	require.Len(t, hits[0].Context, 1)
	hits = search(2, idOnly)
	require.Len(t, hits, 1)
	assert.Empty(t, hits[0].Context)
	assert.Equal(t, "index text", hits[0].Snippet)

	// A text window keeps the reference while the hit may have loaded the image.
	hydrated := hit("beta", 0.9)
	hydrated.Event.Choices[0].Message.ContentParts = []model.ContentPart{{
		Type: model.ContentTypeImage, Image: &model.Image{Data: []byte("png")},
	}}
	entries[0].Event.Choices[0].Message.ContentParts = []model.ContentPart{{
		Type: model.ContentTypeImage, ContentRef: &model.ContentRef{ArtifactName: "picture"},
	}}
	hits = search(1, hydrated)
	require.Len(t, hits, 1)
	assert.Len(t, hits[0].Context, 1)
	hydrated.Event.Timestamp = time.Unix(1, 0)
	hits = search(1, hydrated)
	require.Len(t, hits, 1)
	assert.Empty(t, hits[0].Context)
}

func TestLoadTool_ReplayedToolResult(t *testing.T) {
	b := model.NewToolMessage("b", "report", "x你好!")
	tools := historyEvent("tools", model.NewToolMessage("a", "first", "alpha"), b)
	req := LoadSessionRequest{EventID: "tools", ToolCallID: "b", ContentOffset: 1, ContentLimit: len("你好")}
	for _, first := range []string{"alpha", ""} {
		ctx, _ := historyContext(t,
			historyEvent("question", model.NewUserMessage("run both")),
			historyEvent("tools", model.NewToolMessage("a", "first", first), b),
			tools,
		)
		got := loadHistory(t, ctx, req)
		require.Len(t, got, 2)
		assert.Equal(t, "question", got[0].EventID)
		assert.Equal(t, "你好", got[1].Content)
		assert.Equal(t, len(b.Content), got[1].ContentBytes)
		assert.Equal(t, len("你好"), got[1].ReturnedBytes)
	}

	req.After = 2
	args, err := json.Marshal(req)
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		last event.Event
	}{
		{"same slice, different body", historyEvent("tools", model.NewToolMessage("b", "report", "x你好?"))},
		{"different tool name", historyEvent("tools", model.NewToolMessage("b", "other", b.Content))},
		{"duplicate within one entry", historyEvent("tools", b, b)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := historyContext(t, tools, tools, tc.last)
			_, err := NewLoadTool().Call(ctx, args)
			require.ErrorContains(t, err, "ambiguous")
		})
	}
}

func TestLoadTool_AmbiguousContinuation(t *testing.T) {
	ctx, _ := historyContext(t, historyEvent("tools",
		model.NewToolMessage("a", "report", "abcdefghij"),
		model.NewToolMessage("a", "report", "0123456789"),
	))
	preview := loadHistory(t, ctx, LoadSessionRequest{EventID: "tools", ContentLimit: 8})
	require.Len(t, preview, 2)
	assert.Equal(t, "abcd", preview[0].Content)
	assert.Equal(t, "0123", preview[1].Content)
	_, err := NewLoadTool().Call(ctx, []byte(`{"event_id":"tools","tool_call_id":"a","content_offset":4}`))
	require.ErrorContains(t, err, "ambiguous")
}

func TestLoadAndSearchTool_ImageCaption(t *testing.T) {
	caption := model.Message{Role: model.RoleUser, ToolID: "a", Content: "Image sample"}
	ctx, _ := historyContext(t,
		historyEvent("question", model.NewUserMessage("run both")),
		historyEvent("tools", caption,
			model.NewToolMessage("a", "image", "abcdefghij"),
			model.NewToolMessage("b", "other", ""),
			model.Message{Role: model.RoleUser, ToolID: "b", Content: "unavailable"}),
	)
	hits := searchHistory(t, ctx, "sample", 1)
	require.Len(t, hits, 1)
	hit := hits[0]
	assert.Equal(t, "a", hit.ToolCallID)
	assert.Equal(t, 10, hit.ContentBytes)
	assert.NotContains(t, hit.Snippet, "sample")
	require.Len(t, hit.Context, 2)
	assert.Equal(t, "image: abcdefghij", hit.Context[1].Content)
	assert.Empty(t, searchHistory(t, ctx, "unavailable", 1))

	preview := loadHistory(t, ctx, LoadSessionRequest{EventID: hit.EventID, After: 1, ContentLimit: 4})
	require.Len(t, preview, 1)
	assert.Equal(t, "abcd", preview[0].Content)
	next := loadHistory(t, ctx, LoadSessionRequest{
		EventID: hit.EventID, ToolCallID: preview[0].ToolCallID, Before: 1,
		ContentOffset: preview[0].ReturnedBytes, ContentLimit: 4,
	})
	require.Len(t, next, 2)
	assert.Equal(t, "question", next[0].EventID)
	assert.Equal(t, "efgh", next[1].Content)
	assert.Equal(t, preview[0].ContentBytes, next[1].ContentBytes)

	_, err := NewLoadTool().Call(ctx, []byte(`{"event_id":"tools","tool_call_id":"b","before":1}`))
	require.ErrorContains(t, err, `tool_call_id "b"`)
	assert.ErrorContains(t, err, "tools")
}

func TestLoadTool_SkipsEmptyToolNeighborsWithCaptions(t *testing.T) {
	ctx, svc := historyContext(t,
		historyEvent("question", model.NewUserMessage("What is in the picture?")),
		historyEvent("empty", model.NewToolMessage("a", "image", ""),
			model.Message{Role: model.RoleUser, ToolID: "a", Content: "Image sample"}),
		historyEvent("answer", model.NewAssistantMessage("A cat.")),
	)
	read := svc.windowFunc
	var calls int
	svc.windowFunc = func(req session.EventWindowRequest) (*session.EventWindow, error) {
		calls++
		return read(req)
	}
	for _, req := range []LoadSessionRequest{{EventID: "question", After: 1}, {EventID: "answer", Before: 1}} {
		calls = 0
		got := loadHistory(t, ctx, req)
		require.Len(t, got, 2)
		assert.Equal(t, "question", got[0].EventID)
		assert.Equal(t, "answer", got[1].EventID)
		assert.Equal(t, 1, calls)
	}
	calls = 0
	hits := searchHistory(t, ctx, "cat", 1)
	require.Len(t, hits, 1)
	require.Len(t, hits[0].Context, 2)
	assert.Equal(t, 1, calls)
	assert.Contains(t, hits[0].Snippet, "What is in the picture?")
	_, err := NewLoadTool().Call(ctx, []byte(`{"event_id":"empty","before":1}`))
	require.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)
}

func TestLoadAndSearchTool_AlternativeAnswers(t *testing.T) {
	for _, second := range []model.Message{
		model.NewAssistantMessage("alternative"),
		model.NewToolMessage("a", "image", " "),
	} {
		ctx, _ := historyContext(t, historyEvent("question", model.NewUserMessage("reply")),
			historyEvent("answer", model.NewAssistantMessage("original"), second))
		messages := loadHistory(t, ctx, LoadSessionRequest{EventID: "answer", After: 1})
		require.Len(t, messages, 1)
		assert.Equal(t, model.RoleAssistant, messages[0].Role)
		assert.Equal(t, "original", messages[0].Content)
		assert.Empty(t, searchHistory(t, ctx, "alternative", 1))
		hits := searchHistory(t, ctx, "original", 1)
		require.Len(t, hits, 1)
		require.Len(t, hits[0].Context, 2)
		assert.Equal(t, messages[0], hits[0].Context[1])
		assert.Equal(t, "user: reply\n[match] assistant: original", hits[0].Snippet)
	}
}

func TestSearchTool_ParallelToolResultsWithoutWindow(t *testing.T) {
	ctx, svc := historyContext(t)
	for i, id := range []string{"one", "two", "three"} {
		svc.searchResults = append(svc.searchResults, session.EventSearchResult{
			Event: historyEvent(id, model.NewToolMessage("a", "first", "alpha"),
				model.NewToolMessage("b", "second", "beta")),
			Text: "alpha", Score: 1 - float64(i)/10,
		})
	}
	var windows []string
	svc.windowFunc = func(req session.EventWindowRequest) (*session.EventWindow, error) {
		windows = append(windows, req.AnchorEventID)
		return nil, session.ErrEventWindowAnchorNotFound
	}
	hits := searchHistory(t, ctx, "alpha", 3)
	require.Len(t, hits, 3)
	assert.Equal(t, []string{"one", "two"}, windows)
	for _, hit := range hits {
		assert.Empty(t, hit.Context)
		assert.Equal(t, "[match] tool: first: alpha\n[match] tool: second: beta", hit.Snippet)
		assert.False(t, hit.ContentTruncated)
	}
}

func TestSearchTool_SkipsIndexedCaptionWithoutToolBody(t *testing.T) {
	ctx, svc := historyContext(t, historyEvent("question", model.NewUserMessage("find image")),
		historyEvent("valid", model.NewToolMessage("b", "other", "sample payload")))
	part1, part2 := "Image", "sample"
	caption := model.Message{Role: model.RoleUser, ToolID: "a", ContentParts: []model.ContentPart{
		{Type: model.ContentTypeText, Text: &part1}, {Type: model.ContentTypeText, Text: &part2},
	}}
	for _, tc := range []struct {
		body, sibling, indexed, want string
	}{
		{"", "bravo", "Image sample", "valid"},
		{"", "Image sample", "Image sample", "indexed"},
		{"", "bravo", "other: bravo", "indexed"},
		{"payload", "bravo", "Image sample", "indexed"},
	} {
		svc.searchResults = []session.EventSearchResult{{
			Event: historyEvent("indexed", caption, model.NewToolMessage("a", "image", tc.body),
				model.NewToolMessage("b", "other", tc.sibling)),
			Text: tc.indexed, Role: model.RoleTool,
		}}
		hits := searchHistory(t, ctx, "sample", 1)
		require.Len(t, hits, 1)
		assert.Equal(t, tc.want, hits[0].EventID)
	}

	imageOnly := model.Message{Role: model.RoleUser, ToolID: "a", ContentParts: []model.ContentPart{
		{Type: model.ContentTypeImage, Image: &model.Image{Format: "png", Data: []byte("png")}},
	}}
	svc.searchResults = []session.EventSearchResult{{
		Event: historyEvent("indexed-empty-text", imageOnly, model.NewToolMessage("a", "image", ""),
			model.NewToolMessage("b", "other", "bravo")),
		Role: model.RoleTool,
	}}
	hits := searchHistory(t, ctx, "bravo", 1)
	require.Len(t, hits, 1)
	assert.Equal(t, "indexed-empty-text", hits[0].EventID)
}

func TestParallelToolBudgets(t *testing.T) {
	large := model.NewToolMessage("a", "report", strings.Repeat("x", 1<<20))
	short := model.NewToolMessage("b", "note", "ok")
	for _, pair := range [][]model.Message{{large, short}, {short, large}} {
		ctx, _ := historyContext(t,
			historyEvent("pair", pair...),
			historyEvent("target", model.NewToolMessage("c", "result", strings.Repeat("z", 8192))),
		)
		got := loadHistory(t, ctx, LoadSessionRequest{
			EventID: "target", ToolCallID: "c", Before: 1, ContentOffset: 20, ContentLimit: 6000,
		})
		require.Len(t, got, 3)
		assert.Equal(t, 6000, got[2].ReturnedBytes)
		assert.Equal(t, 20, got[2].ContentOffset)
		assert.Equal(t, toolPreviewBudget, got[0].ReturnedBytes+got[1].ReturnedBytes)

		preview := loadHistory(t, ctx, LoadSessionRequest{EventID: "pair", Before: 1, ContentLimit: 8})
		require.Len(t, preview, 2)
		for i, msg := range pair {
			assert.Equal(t, msg.ToolID, preview[i].ToolCallID)
			assert.Equal(t, len(msg.Content), preview[i].ContentBytes)
			if msg.ToolID == "b" {
				assert.Equal(t, "note: ok", preview[i].Content)
				assert.Equal(t, 2, preview[i].ReturnedBytes)
			} else {
				assert.Equal(t, "xxxxxx", preview[i].Content)
				assert.True(t, preview[i].ContentTruncated)
			}
		}
	}

	window := &session.EventWindow{AnchorEventID: "pair", Entries: []session.EventWindowEntry{
		{Event: historyEvent("previous", large)},
		{Event: historyEvent("pair", short, large)},
		{Event: historyEvent("answer", model.NewAssistantMessage("done"))},
	}}
	ctxMessages := searchResultContext(window)
	require.Len(t, ctxMessages, 4)
	assert.Equal(t, toolPreviewBudget, ctxMessages[0].ReturnedBytes+ctxMessages[1].ReturnedBytes+ctxMessages[2].ReturnedBytes)
	assert.Equal(t, "note: ok", ctxMessages[1].Content)
	assert.Equal(t, "done", ctxMessages[3].Content)

	window.Entries = []session.EventWindowEntry{{Event: historyEvent("pair",
		model.NewToolMessage("a", "one", "中文"), model.NewToolMessage("b", "two", "X"))}}
	tiny := loadedMessagesFromWindow(window, loadContentWindow{AnchorEventID: "pair", Limit: 2})
	require.Len(t, tiny, 2)
	assert.Empty(t, tiny[0].Content)
	assert.True(t, tiny[0].ContentTruncated)
	assert.Equal(t, "two: X", tiny[1].Content)
}

func TestSearchTool_SnippetReservesSpaceForMatch(t *testing.T) {
	body := strings.Repeat("工具输出", 100)
	window := &session.EventWindow{AnchorEventID: "answer", Entries: []session.EventWindowEntry{
		{Event: historyEvent("previous", model.NewToolMessage("a", "first", body),
			model.NewToolMessage("b", "second", body), model.NewToolMessage("c", "third", body))},
		{Event: historyEvent("answer", model.NewAssistantMessage("target answer"))},
	}}
	snippet, truncated := windowSnippetWithTruncation(window)
	assert.True(t, truncated)
	assert.True(t, utf8.ValidString(snippet))
	assert.LessOrEqual(t, utf8.RuneCountInString(snippet), maxSnippetLength)
	assert.True(t, strings.HasPrefix(snippet, "tool: first: "))
	assert.True(t, strings.HasSuffix(snippet, "[match] assistant: target answer"))
}

func TestLoadTool_SchemaDescribesToolCallIDSelection(t *testing.T) {
	decl := NewLoadTool().Declaration()
	assert.Contains(t, decl.Description, "event_id and tool_call_id")
	assert.Contains(t, decl.InputSchema.Properties["event_id"].Description, "tool_call_id")
	assert.Contains(t, decl.InputSchema.Properties["tool_call_id"].Description, "select a specific tool result")
}

func TestLoadTool_MissingNeighborImage(t *testing.T) {
	ctx := context.Background()
	inner := sessioninmemory.NewSessionService()
	t.Cleanup(func() { require.NoError(t, inner.Close()) })
	artifacts := artifactinmemory.NewService()
	svc := sessionext.Wrap(inner, artifacts, sessionext.Config{Enabled: true})
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	sess, err := svc.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	caption := "What is this?"
	for _, evt := range []event.Event{
		historyEvent("picture", model.Message{Role: model.RoleUser, ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText, Text: &caption},
			{Type: model.ContentTypeImage, Image: &model.Image{Format: "png", Data: []byte("png")}},
		}}),
		historyEvent("empty", model.NewToolMessage("a", "image", ""),
			model.Message{Role: model.RoleUser, ToolID: "a", Content: "Image sample"}),
		historyEvent("target", model.NewToolMessage("b", "report", "abcdefgh")),
	} {
		require.NoError(t, svc.AppendEvent(ctx, sess, &evt))
	}
	info := artifact.SessionInfo{AppName: key.AppName, UserID: key.UserID, SessionID: key.SessionID}
	names, err := artifacts.ListArtifactKeys(ctx, info)
	require.NoError(t, err)
	require.Len(t, names, 1)
	require.NoError(t, artifacts.DeleteArtifact(ctx, info, names[0]))

	_, err = svc.(session.WindowService).GetEventWindow(ctx, session.EventWindowRequest{
		Key: key, AnchorEventID: "picture",
	})
	require.Error(t, err)
	ctx = agent.NewInvocationContext(ctx, &agent.Invocation{Session: sess, SessionService: svc})
	got := loadHistory(t, ctx, LoadSessionRequest{EventID: "target", ToolCallID: "b", Before: 1, ContentLimit: 4})
	require.Len(t, got, 2)
	assert.Equal(t, caption, got[0].Content)
	assert.Equal(t, "abcd", got[1].Content)
}

func TestLoadTool_DoesNotRedirectAnExplicitResult(t *testing.T) {
	ctx, _ := historyContext(t,
		historyEvent("question", model.NewUserMessage("run")),
		historyEvent("empty", model.NewToolMessage("a", "image", ""),
			model.Message{Role: model.RoleUser, ToolID: "a", Content: "caption"}),
		historyEvent("later", model.NewToolMessage("a", "other", "unrelated")),
	)
	for _, id := range []string{"empty", "stale"} {
		args, err := json.Marshal(LoadSessionRequest{EventID: id, ToolCallID: "a"})
		require.NoError(t, err)
		_, err = NewLoadTool().Call(ctx, args)
		require.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)
	}
}

func TestLoadTool_FilteredAnchorWithLimitedHistory(t *testing.T) {
	tool := model.NewToolMessage("a", "image", "")
	caption := model.Message{Role: model.RoleUser, ToolID: "a", Content: "caption"}
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	for _, pair := range [][]model.Message{{tool, caption}, {caption, tool}} {
		ctx, svc := historyContext(t,
			historyEvent("question", model.NewUserMessage("run")),
			historyEvent("empty", pair...),
			historyEvent("follow-up", model.NewUserMessage("next")),
			historyEvent("later", model.NewToolMessage("a", "other", "unrelated")),
		)
		for _, n := range []int{4, 2} {
			sess, err := svc.GetSession(ctx, key, session.WithEventNum(n))
			require.NoError(t, err)
			require.Len(t, sess.Events, n)
			invCtx := agent.NewInvocationContext(ctx, &agent.Invocation{Session: sess, SessionService: svc})
			_, err = NewLoadTool().Call(invCtx, []byte(`{"event_id":"empty","tool_call_id":"a"}`))
			require.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound, "first role %s, history length %d", pair[0].Role, n)
			got := loadHistory(t, invCtx, LoadSessionRequest{ToolCallID: "a", After: 1})
			require.Len(t, got, 1)
			assert.Equal(t, "later", got[0].EventID)
		}
	}
}

func TestAppendToolCaptionText(t *testing.T) {
	evt := historyEvent("tools",
		model.NewToolMessage("a", "image", "alpha"),
		model.Message{Role: model.RoleUser, ToolID: "a", Content: "first"},
		model.Message{Role: model.RoleUser, ToolID: "a", Content: "  "},
		model.NewToolMessage("b", "image", ""),
		model.Message{Role: model.RoleUser, ToolID: "b", Content: "ignore"},
		model.NewToolMessage("c", "image", "charlie"),
		model.Message{Role: model.RoleUser, ToolID: "c", Content: "last"},
	)
	const text = "image: alpha\nimage: charlie"
	assert.Equal(t, text+"\nfirst\nlast", appendToolCaptionText(text, model.RoleTool, evt.Choices))
	assert.Equal(t, text, appendToolCaptionText(text, model.RoleTool, evt.Choices[2:5]))
}

func TestSearchTool_UnexpandedToolSnippet(t *testing.T) {
	t.Run("restores full parallel tool results when total fits within budget", func(t *testing.T) {
		firstBody := strings.Repeat("a", 112) + "KEYWORD"
		secondBody := strings.Repeat("b", 30)
		evt := historyEvent("evt-fit",
			model.NewToolMessage("c1", "first", firstBody),
			model.NewToolMessage("c2", "second", secondBody),
		)
		snippet, truncated := resultSnippetWithTruncation(session.EventSearchResult{Event: evt}, nil)
		assert.False(t, truncated)
		assert.Equal(t, "[match] tool: first: "+firstBody+"\n[match] tool: second: "+secondBody, snippet)
		assert.LessOrEqual(t, utf8Len(snippet), maxSnippetLength)
	})

	t.Run("restores exact 280 rune parallel boundary without truncation", func(t *testing.T) {
		// 14 ("[match] tool: ") + 3 ("a: ") + 120 = 137; +1 ("\n") + 14 + 3 ("b: ") + 125 = 280.
		firstBody := strings.Repeat("a", 120)
		secondBody := strings.Repeat("b", 125)
		evt := historyEvent("evt-exact",
			model.NewToolMessage("c1", "a", firstBody),
			model.NewToolMessage("c2", "b", secondBody),
		)
		snippet, truncated := resultSnippetWithTruncation(session.EventSearchResult{Event: evt}, nil)
		assert.False(t, truncated)
		assert.Equal(t, maxSnippetLength, utf8Len(snippet))
		assert.Equal(t, "[match] tool: a: "+firstBody+"\n[match] tool: b: "+secondBody, snippet)
	})

	t.Run("keeps existing multi-line truncation when parallel tools exceed budget", func(t *testing.T) {
		evt := historyEvent("evt-over",
			model.NewToolMessage("c1", "first", strings.Repeat("a", 250)),
			model.NewToolMessage("c2", "second", strings.Repeat("b", 30)),
		)
		snippet, truncated := resultSnippetWithTruncation(session.EventSearchResult{Event: evt}, nil)
		want, wantTrunc := windowSnippetWithTruncation(&session.EventWindow{
			AnchorEventID: evt.ID,
			Entries:       []session.EventWindowEntry{{Event: evt}},
		})
		assert.True(t, truncated)
		assert.Equal(t, wantTrunc, truncated)
		assert.Equal(t, want, snippet)
		assert.Contains(t, snippet, "second: "+strings.Repeat("b", 30))
	})

	t.Run("does not restore earlier line when a later sibling was dropped", func(t *testing.T) {
		// Line 0 capped at 96 (110 runes, full would be 114), line 1 is 96 (110),
		// line 2 is 35 (49) leaving remaining=8>0, line 3 dropped because 8-14<=0.
		evt := historyEvent("evt-dropped",
			model.NewToolMessage("c1", "", strings.Repeat("a", 100)),
			model.NewToolMessage("c2", "", strings.Repeat("b", 96)),
			model.NewToolMessage("c3", "", strings.Repeat("c", 35)),
			model.NewToolMessage("c4", "", strings.Repeat("d", 20)),
		)
		snippet, truncated := resultSnippetWithTruncation(session.EventSearchResult{Event: evt}, nil)
		want, wantTrunc := windowSnippetWithTruncation(&session.EventWindow{
			AnchorEventID: evt.ID,
			Entries:       []session.EventWindowEntry{{Event: evt}},
		})
		assert.True(t, truncated)
		assert.Equal(t, wantTrunc, truncated)
		assert.Equal(t, want, snippet)
	})

	t.Run("single readable tool with caption uses full 280 rune budget", func(t *testing.T) {
		caption := model.Message{Role: model.RoleUser, ToolID: "c1", Content: "image caption"}
		body200 := strings.Repeat("x", 200)
		evt200 := historyEvent("evt-cap-200", caption, model.NewToolMessage("c1", "image", body200))
		snippet, truncated := resultSnippetWithTruncation(session.EventSearchResult{Event: evt200}, nil)
		assert.False(t, truncated)
		assert.Equal(t, "[match] tool: image: "+body200, snippet)
		assert.NotContains(t, snippet, "image caption")

		body500 := strings.Repeat("y", 500)
		evt500 := historyEvent("evt-cap-500", caption, model.NewToolMessage("c1", "image", body500))
		snippet, truncated = resultSnippetWithTruncation(session.EventSearchResult{Event: evt500}, nil)
		assert.True(t, truncated)
		assert.Equal(t, maxSnippetLength, utf8Len(snippet))
		assert.True(t, strings.HasPrefix(snippet, "[match] tool: image: "+strings.Repeat("y", 200)))
		assert.True(t, strings.HasSuffix(snippet, "..."))
		assert.NotContains(t, snippet, "image caption")
	})

	t.Run("preserves UTF-8 boundaries for CJK parallel tools", func(t *testing.T) {
		fit := historyEvent("evt-cjk-fit",
			model.NewToolMessage("c1", "甲", strings.Repeat("汉", 120)),
			model.NewToolMessage("c2", "乙", strings.Repeat("字", 30)),
		)
		snippet, truncated := resultSnippetWithTruncation(session.EventSearchResult{Event: fit}, nil)
		assert.False(t, truncated)
		assert.True(t, utf8.ValidString(snippet))
		assert.Contains(t, snippet, strings.Repeat("汉", 120))

		over := historyEvent("evt-cjk-over",
			model.NewToolMessage("c1", "甲", strings.Repeat("汉", 200)),
			model.NewToolMessage("c2", "乙", strings.Repeat("字", 200)),
		)
		snippet, truncated = resultSnippetWithTruncation(session.EventSearchResult{Event: over}, nil)
		assert.True(t, truncated)
		assert.True(t, utf8.ValidString(snippet))
		assert.LessOrEqual(t, utf8Len(snippet), maxSnippetLength)
	})

	t.Run("keeps the per-line limit for non-tool messages", func(t *testing.T) {
		body := strings.Repeat("m", 150)
		for _, msg := range []model.Message{model.NewAssistantMessage(body), model.NewUserMessage(body)} {
			mixed := historyEvent("evt-mixed", msg, model.NewToolMessage("c1", "image", " "))
			snippet, truncated := resultSnippetWithTruncation(session.EventSearchResult{Event: mixed}, nil)
			assert.True(t, truncated)
			assert.Equal(t, "[match] "+string(msg.Role)+": "+body[:maxSnippetLine-3]+"...", snippet)
		}
	})

	t.Run("preserves empty fallback for multi-choice events", func(t *testing.T) {
		empty := historyEvent("evt-empty",
			model.NewToolMessage("c1", "image", ""),
			model.Message{Role: model.RoleUser, ToolID: "c1", Content: "caption only"},
		)
		snippet, truncated := resultSnippetWithTruncation(session.EventSearchResult{
			Event: empty,
			Text:  "caption only",
		}, nil)
		assert.False(t, truncated)
		assert.Equal(t, "<empty>", snippet)
	})
}
