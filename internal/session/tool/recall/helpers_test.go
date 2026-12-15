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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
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
	assert.Equal(t, []string{"stale-event", "evt-tool-result"}, anchors)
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

func TestLoadToolDualIDFallbackRejectsExistingEmptyAmbiguousAndTruncated(t *testing.T) {
	newToolEvent := func(id string, msgs ...model.Message) event.Event {
		choices := make([]model.Choice, len(msgs))
		for i, msg := range msgs {
			choices[i] = model.Choice{Message: msg}
		}
		return event.Event{
			ID:       id,
			Response: &model.Response{Done: true, Choices: choices},
		}
	}

	t.Run("does not redirect when requested event exists with empty body", func(t *testing.T) {
		svc := sessioninmemory.NewSessionService()
		t.Cleanup(func() { require.NoError(t, svc.Close()) })
		key := session.Key{AppName: "app", UserID: "user", SessionID: "sess-empty"}
		sess, err := svc.CreateSession(context.Background(), key, nil)
		require.NoError(t, err)
		ctx := agent.NewInvocationContext(context.Background(), &agent.Invocation{
			Session: sess, SessionService: svc,
		})
		for _, evt := range []event.Event{
			newToolEvent("u1", model.NewUserMessage("first")),
			newToolEvent("evt-a", model.NewToolMessage("call-0", "tool_a", "")),
			newToolEvent("u2", model.NewUserMessage("second")),
			newToolEvent("evt-b", model.NewToolMessage("call-0", "tool_b", "valid body")),
		} {
			evt := evt
			require.NoError(t, svc.AppendEvent(ctx, sess, &evt))
		}

		args, err := json.Marshal(&LoadSessionRequest{
			EventID:    "evt-a",
			ToolCallID: "call-0",
		})
		require.NoError(t, err)
		_, err = NewLoadTool().Call(ctx, args)
		require.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)
	})

	t.Run("rejects stale event fallback when tool_call_id is ambiguous", func(t *testing.T) {
		svc := sessioninmemory.NewSessionService()
		t.Cleanup(func() { require.NoError(t, svc.Close()) })
		key := session.Key{AppName: "app", UserID: "user", SessionID: "sess-ambiguous"}
		sess, err := svc.CreateSession(context.Background(), key, nil)
		require.NoError(t, err)
		ctx := agent.NewInvocationContext(context.Background(), &agent.Invocation{
			Session: sess, SessionService: svc,
		})
		for _, evt := range []event.Event{
			newToolEvent("u1", model.NewUserMessage("first")),
			newToolEvent("evt-a", model.NewToolMessage("call-0", "tool_a", "alpha")),
			newToolEvent("evt-b", model.NewToolMessage("call-0", "tool_b", "beta")),
		} {
			evt := evt
			require.NoError(t, svc.AppendEvent(ctx, sess, &evt))
		}

		args, err := json.Marshal(&LoadSessionRequest{
			EventID:    "stale-event",
			ToolCallID: "call-0",
		})
		require.NoError(t, err)
		_, err = NewLoadTool().Call(ctx, args)
		require.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)
	})

	t.Run("allows stale event fallback for unique event with same-ID callback caption", func(t *testing.T) {
		svc := sessioninmemory.NewSessionService()
		t.Cleanup(func() { require.NoError(t, svc.Close()) })
		key := session.Key{AppName: "app", UserID: "user", SessionID: "sess-unique-caption"}
		sess, err := svc.CreateSession(context.Background(), key, nil)
		require.NoError(t, err)
		ctx := agent.NewInvocationContext(context.Background(), &agent.Invocation{
			Session: sess, SessionService: svc,
		})
		for _, evt := range []event.Event{
			newToolEvent("u1", model.NewUserMessage("first")),
			{
				ID: "evt-partial",
				Response: &model.Response{
					IsPartial: true,
					Choices:   []model.Choice{{Message: model.NewToolMessage("call-1", "image", "partial")}},
				},
			},
			newToolEvent(
				"evt-img",
				model.NewToolMessage("call-1", "image", "image body"),
				model.Message{Role: model.RoleUser, ToolID: "call-1", Content: "Image sample."},
			),
		} {
			evt := evt
			require.NoError(t, svc.AppendEvent(ctx, sess, &evt))
		}

		args, err := json.Marshal(&LoadSessionRequest{
			EventID:    "stale-event",
			ToolCallID: "call-1",
		})
		require.NoError(t, err)
		result, err := NewLoadTool().Call(ctx, args)
		require.NoError(t, err)
		resp := result.(*LoadSessionResponse)
		assert.Equal(t, "evt-img", resp.EventID)
		require.Len(t, resp.Messages, 2)
		assert.Equal(t, "image: image body", resp.Messages[1].Content)
	})

	t.Run("rejects fallback when persisted history is truncated below scan cap", func(t *testing.T) {
		u1 := newToolEvent("u1", model.NewUserMessage("first"))
		evtA := newToolEvent("evt-a", model.NewToolMessage("call-0", "tool_a", ""))
		u2 := newToolEvent("u2", model.NewUserMessage("second"))
		evtB := newToolEvent("evt-b", model.NewToolMessage("call-0", "tool_b", "valid body"))
		truncatedSess := session.NewSession("app", "user", "sess-trunc")
		truncatedSess.Events = []event.Event{u2, evtB}

		var gotEventNum int
		var probedBefore int
		svc := &mockSessionService{
			Service: sessioninmemory.NewSessionService(),
			getSessionFunc: func(_ session.Key, opts ...session.Option) (*session.Session, error) {
				var opt session.Options
				for _, fn := range opts {
					fn(&opt)
				}
				gotEventNum = opt.EventNum
				return truncatedSess, nil
			},
			windowFunc: func(req session.EventWindowRequest) (*session.EventWindow, error) {
				switch req.AnchorEventID {
				case evtA.ID:
					return nil, anchorEventNotFoundErr(evtA.ID)
				case u2.ID:
					probedBefore = req.Before
					return &session.EventWindow{
						AnchorEventID: u2.ID,
						Entries: []session.EventWindowEntry{
							{Event: u1},
							{Event: u2},
						},
					}, nil
				default:
					return &session.EventWindow{
						AnchorEventID: req.AnchorEventID,
						Entries:       []session.EventWindowEntry{{Event: evtB}},
					}, nil
				}
			},
		}
		inv := agent.NewInvocation(
			agent.WithInvocationSession(truncatedSess),
			agent.WithInvocationSessionService(svc),
		)
		ctx := agent.NewInvocationContext(context.Background(), inv)

		args, err := json.Marshal(&LoadSessionRequest{
			EventID:    evtA.ID,
			ToolCallID: "call-0",
		})
		require.NoError(t, err)
		_, err = NewLoadTool().Call(ctx, args)
		require.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)
		assert.Equal(t, maxSessionScanEvents, gotEventNum)
		assert.Equal(t, 1, probedBefore)

		// When the live session only holds the recent tail [u2, evt-b],
		// GetSession(WithEventNum(maxSessionScanEvents)) sees evt-a and blocks fallback.
		fullSess := session.NewSession("app", "user", "sess-trunc")
		fullSess.Events = []event.Event{u1, evtA, u2, evtB}
		svc.getSessionFunc = func(_ session.Key, opts ...session.Option) (*session.Session, error) {
			var opt session.Options
			for _, fn := range opts {
				fn(&opt)
			}
			gotEventNum = opt.EventNum
			return fullSess, nil
		}
		gotEventNum = 0
		probedBefore = 0
		_, err = NewLoadTool().Call(ctx, args)
		require.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)
		assert.Equal(t, maxSessionScanEvents, gotEventNum)
		assert.Equal(t, 0, probedBefore)
	})

	t.Run("rejects fallback when truncation probe fails or history hits scan cap", func(t *testing.T) {
		u1 := newToolEvent("u1", model.NewUserMessage("first"))
		evtB := newToolEvent("evt-b", model.NewToolMessage("call-0", "tool_b", "valid body"))
		persisted := session.NewSession("app", "user", "sess-probe-err")
		persisted.Events = []event.Event{u1, evtB}

		svc := &mockSessionService{
			Service: sessioninmemory.NewSessionService(),
			getSessionFunc: func(session.Key, ...session.Option) (*session.Session, error) {
				return persisted, nil
			},
			windowFunc: func(req session.EventWindowRequest) (*session.EventWindow, error) {
				if req.AnchorEventID == "stale-event" {
					return nil, anchorEventNotFoundErr("stale-event")
				}
				return nil, assert.AnError
			},
		}
		inv := agent.NewInvocation(
			agent.WithInvocationSession(session.NewSession("app", "user", "sess-probe-err")),
			agent.WithInvocationSessionService(svc),
		)
		ctx := agent.NewInvocationContext(context.Background(), inv)
		args, err := json.Marshal(&LoadSessionRequest{
			EventID:    "stale-event",
			ToolCallID: "call-0",
		})
		require.NoError(t, err)
		_, err = NewLoadTool().Call(ctx, args)
		require.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)

		// History at the scan cap is rejected immediately without probing.
		capped := make([]event.Event, maxSessionScanEvents)
		capped[0] = u1
		capped[len(capped)-1] = evtB
		persisted.Events = capped
		probeCalled := false
		svc.windowFunc = func(req session.EventWindowRequest) (*session.EventWindow, error) {
			if req.AnchorEventID == "stale-event" {
				return nil, anchorEventNotFoundErr("stale-event")
			}
			probeCalled = true
			return nil, nil
		}
		_, err = NewLoadTool().Call(ctx, args)
		require.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)
		assert.False(t, probeCalled)

		// Persisted history with only unidentifiable events cannot prove completeness.
		persisted.Events = []event.Event{{Response: &model.Response{Done: true}}}
		inv.Session.Events = []event.Event{evtB}
		_, err = NewLoadTool().Call(ctx, args)
		require.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)
		assert.False(t, probeCalled)

		// Live session already at the scan cap is rejected before hitting GetSession.
		inv.Session.Events = capped
		_, err = NewLoadTool().Call(ctx, args)
		require.ErrorIs(t, err, session.ErrEventWindowAnchorNotFound)
		assert.False(t, probeCalled)
	})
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
	assert.Empty(t, toolResultEventIDByToolCallID(nil, " "))
	assert.Empty(t, toolResultEventIDByToolCallID([]event.Event{
		{
			ID: "evt-partial",
			Response: &model.Response{
				IsPartial: true,
				Choices: []model.Choice{{
					Message: model.Message{
						Role:   model.RoleTool,
						ToolID: "call-1",
					},
				}},
			},
		},
	}, "call-1"))

	offset, limit := normalizeContentWindow(-10, maxContentLimit+1)
	assert.Equal(t, 0, offset)
	assert.Equal(t, maxContentLimit, limit)

	offset, limit, apply := contentWindowForToolResult(
		"evt-neighbor",
		"call-neighbor",
		loadContentWindow{ToolCallID: "call-anchor", Limit: 4},
	)
	assert.False(t, apply)
	assert.Equal(t, 0, offset)
	assert.Equal(t, 0, limit)

	assert.False(t, isAnchorToolResult(
		"evt-anchor",
		"call-other",
		loadContentWindow{ToolCallID: "call-anchor"},
	))
}

func TestLoadedMessageFromModelMessageContentPartsAndSlicingEdges(t *testing.T) {
	part1 := "  "
	part2 := "alpha"
	part3 := "beta"
	loaded, ok := loadedMessageFromModelMessage(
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

	_, ok = loadedMessageFromModelMessage(
		"evt-empty",
		time.Time{},
		model.Message{ContentParts: []model.ContentPart{{Text: &part1}}},
		loadContentWindow{},
	)
	assert.False(t, ok)

	_, ok = loadedMessageFromModelMessage(
		"evt-system",
		time.Time{},
		model.Message{Role: model.RoleSystem, Content: "system"},
		loadContentWindow{},
	)
	assert.False(t, ok)

	loaded, ok = loadedMessageFromModelMessage(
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

	loaded, ok = loadedMessageFromModelMessage(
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

	loaded, ok = loadedMessageFromModelMessage(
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

func TestSnippetPrefixSharesLineLimit(t *testing.T) {
	const prefix = "查找: "
	bodyLimit := maxSnippetLine - utf8Len(prefix)
	body := strings.Repeat("字", bodyLimit)
	text, truncated := compactSnippetWithPrefix(prefix, body, maxSnippetLine)
	assert.Equal(t, prefix+body, text)
	assert.False(t, truncated)

	text, truncated = compactSnippetWithPrefix(prefix, body+"多", maxSnippetLine)
	assert.Equal(t, prefix+strings.Repeat("字", bodyLimit-3)+"...", text)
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
	merged := mergeSearchResults(current, incoming)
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

func TestParallelToolAndSnippetEdgeBranches(t *testing.T) {
	createdAt := time.Date(2025, 4, 7, 11, 0, 0, 0, time.UTC)

	// Mixed non-tool + empty tool + valid tool choices extract only valid tool results.
	mixedToolEvt := event.Event{
		ID: "evt-mixed",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "ignored assistant choice",
					},
				},
				{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-empty",
						ToolName: "empty_tool",
						Content:  "   ",
					},
				},
				{
					Message: model.Message{
						Role:     model.RoleTool,
						ToolID:   "call-ok",
						ToolName: "ok_tool",
						Content:  "value",
					},
				},
			},
		},
	}
	text, role, ok := extractSessionMessageText(mixedToolEvt)
	require.True(t, ok)
	assert.Equal(t, model.RoleTool, role)
	assert.Equal(t, "ok_tool: value", text)

	// Tool-result event with only empty choices produces no message.
	emptyToolEvt := event.Event{
		ID: "evt-empty-tool",
		Response: &model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role:   model.RoleTool,
					ToolID: "call-empty",
				},
			}},
		},
	}
	_, _, ok = extractSessionMessageText(emptyToolEvt)
	assert.False(t, ok)
	assert.Nil(t, loadedEntriesFromEvent(emptyToolEvt, createdAt, loadContentWindow{}))
	assert.Nil(t, loadedEntriesFromEvent(event.Event{
		ID:       "evt-partial",
		Response: &model.Response{IsPartial: true},
	}, createdAt, loadContentWindow{}))

	// loadedMessagesFromWindow with empty contentWindow and tool_call_id-only window.
	toolWindow := &session.EventWindow{
		AnchorEventID: "evt-mixed",
		Entries: []session.EventWindowEntry{
			{Event: mixedToolEvt, CreatedAt: createdAt},
			{
				Event: event.Event{
					ID: "evt-other",
					Response: &model.Response{
						Choices: []model.Choice{{
							Message: model.Message{
								Role:     model.RoleTool,
								ToolID:   "call-neighbor",
								ToolName: "neighbor_tool",
								Content:  "neighbor",
							},
						}},
					},
				},
				CreatedAt: createdAt.Add(time.Minute),
			},
		},
	}
	unbounded := loadedMessagesFromWindow(toolWindow, loadContentWindow{})
	require.Len(t, unbounded, 2)
	assert.Equal(t, "ok_tool: value", unbounded[0].Content)
	assert.Equal(t, "neighbor_tool: neighbor", unbounded[1].Content)

	toolIDOnly := loadedMessagesFromWindow(toolWindow, loadContentWindow{
		ToolCallID: "call-ok",
		Limit:      4,
	})
	require.Len(t, toolIDOnly, 2)
	assert.Equal(t, "value"[:4], toolIDOnly[0].Content)
	assert.Equal(t, "neighbor_tool: neighbor", toolIDOnly[1].Content)

	// loadedMessageFromModelMessage without contentWindow prefixes ToolName.
	loaded, ok := loadedMessageFromModelMessage(
		"evt-1",
		createdAt,
		model.Message{
			Role:     model.RoleTool,
			ToolID:   "call-1",
			ToolName: "lookup",
			Content:  "payload",
		},
		loadContentWindow{},
	)
	require.True(t, ok)
	assert.Equal(t, "lookup: payload", loaded.Content)

	// Multi-tool anchor with offset past EOF on short choice and valid offset on long choice.
	offsetWindow := &session.EventWindow{
		AnchorEventID: "evt-offset",
		Entries: []session.EventWindowEntry{{
			Event: event.Event{
				ID: "evt-offset",
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								Role:     model.RoleTool,
								ToolID:   "call-short",
								ToolName: "short_tool",
								Content:  "12345",
							},
						},
						{
							Message: model.Message{
								Role:     model.RoleTool,
								ToolID:   "call-long",
								ToolName: "long_tool",
								Content:  "0123456789abcdefghij",
							},
						},
					},
				},
			},
			CreatedAt: createdAt,
		}},
	}
	offsetMsgs := loadedMessagesFromWindow(offsetWindow, loadContentWindow{
		AnchorEventID: "evt-offset",
		Offset:        10,
		Limit:         4,
	})
	require.Len(t, offsetMsgs, 2)
	assert.Empty(t, offsetMsgs[0].Content)
	assert.Equal(t, 5, offsetMsgs[0].ContentOffset)
	assert.Equal(t, 0, offsetMsgs[0].ReturnedBytes)
	assert.True(t, offsetMsgs[0].ContentTruncated)
	assert.Equal(t, "abcd", offsetMsgs[1].Content)
	assert.Equal(t, 10, offsetMsgs[1].ContentOffset)
	assert.Equal(t, 4, offsetMsgs[1].ReturnedBytes)
	assert.True(t, offsetMsgs[1].ContentTruncated)

	// Negative budget and negative/past-EOF offsets are clamped cleanly.
	negBudget := searchResultContextWithBudget(toolWindow, -5)
	require.Len(t, negBudget, 2)
	assert.Empty(t, negBudget[0].Content)
	assert.True(t, negBudget[0].ContentTruncated)

	sliced, start, returned, trunc := truncatePreviewByBytesFromOffset("abcdef", -3, 2)
	assert.Equal(t, "ab", sliced)
	assert.Equal(t, 0, start)
	assert.Equal(t, 2, returned)
	assert.True(t, trunc)

	// Unusable window entries yield nil search context.
	unusableWindow := &session.EventWindow{
		AnchorEventID: "evt-empty-tool",
		Entries: []session.EventWindowEntry{{
			Event:     emptyToolEvt,
			CreatedAt: createdAt,
		}},
	}
	assert.Nil(t, searchResultContext(unusableWindow))

	// Anchor lines filling maxSnippetLength exhaust budget for remaining anchor and neighbor lines.
	fullAnchorWindow := &session.EventWindow{
		AnchorEventID: "evt-full-anchor",
		Entries: []session.EventWindowEntry{
			{
				Event: event.Event{
					ID: "evt-before",
					Response: &model.Response{
						Choices: []model.Choice{{
							Message: model.Message{
								Role:    model.RoleUser,
								Content: "before question",
							},
						}},
					},
				},
				CreatedAt: createdAt,
			},
			{
				Event: event.Event{
					ID: "evt-full-anchor",
					Response: &model.Response{
						Choices: []model.Choice{
							{
								Message: model.Message{
									Role:     model.RoleTool,
									ToolID:   "call-1",
									ToolName: "tool_1",
									Content:  strings.Repeat("a", 120),
								},
							},
							{
								Message: model.Message{
									Role:     model.RoleTool,
									ToolID:   "call-2",
									ToolName: "tool_2",
									Content:  strings.Repeat("b", 120),
								},
							},
							{
								Message: model.Message{
									Role:     model.RoleTool,
									ToolID:   "call-3",
									ToolName: "tool_3",
									Content:  strings.Repeat("c", 120),
								},
							},
							{
								Message: model.Message{
									Role:     model.RoleTool,
									ToolID:   "call-4",
									ToolName: "tool_4",
									Content:  strings.Repeat("d", 120),
								},
							},
						},
					},
				},
				CreatedAt: createdAt.Add(time.Minute),
			},
		},
	}
	fullSnippet, fullTruncated := windowSnippetWithTruncation(fullAnchorWindow)
	assert.True(t, fullTruncated)
	assert.LessOrEqual(t, utf8Len(fullSnippet), maxSnippetLength)
	assert.Contains(t, fullSnippet, "[match] tool: tool_1:")
	assert.NotContains(t, fullSnippet, "before question")

	// Tiny remaining space (<= 3 runes) skips partial non-anchor stub cleanly.
	// Anchor line: "[match] assistant: " (19) + 80 = 99 runes.
	// Before-1: "user: " (6) + 84 = 90 runes (+1 sep -> 190).
	// Before-2: "user: " (6) + 81 = 87 runes (+1 sep -> 278; leaving 1 rune after sep for Before-3).
	tinyRemWindow := &session.EventWindow{
		AnchorEventID: "evt-anchor",
		Entries: []session.EventWindowEntry{
			{
				Event: event.Event{
					ID: "evt-b1",
					Response: &model.Response{
						Choices: []model.Choice{{
							Message: model.Message{
								Role:    model.RoleUser,
								Content: strings.Repeat("x", 84),
							},
						}},
					},
				},
			},
			{
				Event: event.Event{
					ID: "evt-b2",
					Response: &model.Response{
						Choices: []model.Choice{{
							Message: model.Message{
								Role:    model.RoleUser,
								Content: strings.Repeat("y", 81),
							},
						}},
					},
				},
			},
			{
				Event: event.Event{
					ID: "evt-b3",
					Response: &model.Response{
						Choices: []model.Choice{{
							Message: model.Message{
								Role:    model.RoleUser,
								Content: "skipped neighbor",
							},
						}},
					},
				},
			},
			{
				Event: event.Event{
					ID: "evt-anchor",
					Response: &model.Response{
						Choices: []model.Choice{{
							Message: model.Message{
								Role:    model.RoleAssistant,
								Content: strings.Repeat("z", 80),
							},
						}},
					},
				},
			},
		},
	}
	tinySnippet, tinyTruncated := windowSnippetWithTruncation(tinyRemWindow)
	assert.True(t, tinyTruncated)
	assert.LessOrEqual(t, utf8Len(tinySnippet), maxSnippetLength)
	assert.Contains(t, tinySnippet, "[match] assistant: "+strings.Repeat("z", 80))
	assert.NotContains(t, tinySnippet, "skipped")
	assert.Equal(t, 2, strings.Count(tinySnippet, "\n"))

	// Verify streaming snippet compaction matches whitespace collapsing and truncation edges.
	out, trunc := compactSnippetTextWithTruncation("   \t\n  ", 10)
	assert.Empty(t, out)
	assert.False(t, trunc)

	out, trunc = compactSnippetTextWithTruncation("  hello\t\nworld   ", 11)
	assert.Equal(t, "hello world", out)
	assert.False(t, trunc)

	out, trunc = compactSnippetTextWithTruncation("abcd   ef", 4)
	assert.Equal(t, "a...", out)
	assert.True(t, trunc)

	out, trunc = compactSnippetTextWithTruncation("ab   cd", 3)
	assert.Equal(t, "ab ", out)
	assert.True(t, trunc)

	out, trunc = compactSnippetTextWithTruncation("你\t好  世\n界", 5)
	assert.Equal(t, "你 ...", out)
	assert.True(t, trunc)
}
