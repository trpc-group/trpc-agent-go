//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package processor

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/session/tool/recall"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type contextCompactionTestTool struct {
	name string
}

func (t contextCompactionTestTool) Declaration() *tool.Declaration {
	return &tool.Declaration{Name: t.name}
}

type sequenceTokenCounter struct {
	counts []int
	errs   []error
	calls  int
}

func (c *sequenceTokenCounter) CountTokens(
	_ context.Context,
	_ model.Message,
) (int, error) {
	idx := c.calls
	c.calls++
	if idx < len(c.errs) && c.errs[idx] != nil {
		return 0, c.errs[idx]
	}
	if idx < len(c.counts) {
		return c.counts[idx], nil
	}
	if len(c.counts) == 0 {
		return 0, nil
	}
	return c.counts[len(c.counts)-1], nil
}

func (c *sequenceTokenCounter) CountTokensRange(
	context.Context,
	[]model.Message,
	int,
	int,
) (int, error) {
	return 0, nil
}

func TestRecoveryRefLinesKeepToolCallIDWithoutEventID(t *testing.T) {
	placeholder := recoverableToolResultPlaceholder(
		toolResultRecoveryRef{
			ToolCallID: "call-1",
			ToolName:   "worker",
			Reason:     "policy",
		},
	)
	require.Contains(t, placeholder, "tool_call_id: call-1")
	require.Contains(t, placeholder, "tool_name: worker")
	require.NotContains(t, placeholder, "recoverable: false")
	require.NotContains(t, placeholder, "Use session_load")
	require.Contains(t, placeholder, "read-only or idempotent")
	require.Contains(t, placeholder, "do not repeat side-effecting")

	withLoad := recoverableToolResultPlaceholder(
		toolResultRecoveryRef{
			ToolCallID:           "call-1",
			ToolName:             "worker",
			Reason:               "policy",
			SessionLoadAvailable: true,
		},
	)
	require.Contains(t, withLoad, "Use session_load with tool_call_id and content_offset/content_limit")

	withEventOnly := recoverableToolResultPlaceholder(toolResultRecoveryRef{
		EventID: "evt-1", SessionLoadAvailable: true,
	})
	require.Contains(t, withEventOnly, "Use session_load with event_id and content_offset/content_limit")

	marker := recoverableTruncationMarker(
		toolResultRecoveryRef{ToolCallID: "call-1", ToolName: "worker"},
		42,
	)
	require.Contains(t, marker, "tool_call_id=call-1")
	require.Contains(t, marker, "tool_name=worker")
	require.NotContains(t, marker, "session_load")
}

func TestCompactIncrementEvents_PreservesCurrentAndRecentRequests(t *testing.T) {
	makeToolEvent := func(requestID, invocationID, content string, done bool) event.Event {
		return event.Event{
			RequestID:    requestID,
			InvocationID: invocationID,
			FilterKey:    "test-agent",
			Response: &model.Response{
				Done: done,
				Choices: []model.Choice{{
					Message: model.NewToolMessage("tool-call-"+requestID, "worker", content),
				}},
			},
		}
	}

	oldContent := strings.Repeat("old-result ", 64)
	recentContent := strings.Repeat("recent-result ", 64)
	currentContent := strings.Repeat("current-result ", 64)

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{
			makeToolEvent("req-old", "inv-old", oldContent, true),
			makeToolEvent("req-recent", "inv-recent", recentContent, true),
			makeToolEvent("req-current", "inv-current", currentContent, true),
		},
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled:             true,
			KeepRecentRequests:  1,
			ToolResultMaxTokens: 10,
		},
	)

	require.Len(t, compacted, 3)
	require.Contains(t,
		compacted[0].Response.Choices[0].Message.Content,
		historicalToolResultPlaceholder)
	require.Equal(t, "tool-call-req-old",
		compacted[0].Response.Choices[0].Message.ToolID)
	require.Equal(t, recentContent,
		compacted[1].Response.Choices[0].Message.Content)
	require.Equal(t, currentContent,
		compacted[2].Response.Choices[0].Message.Content)
	require.Equal(t, 1, stats.ToolResultsCompacted)
	require.Greater(t, stats.EstimatedTokensSaved, 0)
}

func TestCompactIncrementEvents_AddsRecoverablePlaceholderRef(t *testing.T) {
	content := strings.Repeat("old-result ", 64)
	evt := event.Event{
		ID:           "evt-tool",
		RequestID:    "req-old",
		InvocationID: "inv-old",
		FilterKey:    "test-agent",
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{
				{Message: model.NewToolMessage("tool-call-old", "worker", content)},
				{Message: model.NewToolMessage("call-b", "other", content)},
			},
		},
	}

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{
			evt,
			{
				ID:           "evt-current",
				RequestID:    "req-current",
				InvocationID: "inv-current",
				FilterKey:    "test-agent",
				Response: &model.Response{
					Done: true,
					Choices: []model.Choice{{
						Message: model.NewToolMessage("tool-call-current", "worker", "ok"),
					}},
				},
			},
		},
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled:                    true,
			KeepRecentRequests:         0,
			ToolResultMaxTokens:        10,
			SessionLoadRecoveryEnabled: true,
		},
	)

	require.Equal(t, 2, stats.ToolResultsCompacted)
	for i, id := range []string{"tool-call-old", "call-b"} {
		content := compacted[0].Choices[i].Message.Content
		require.Contains(t, content, "event_id: evt-tool")
		require.Contains(t, content, "tool_call_id: "+id)
		require.Contains(t, content, "Use session_load with event_id, tool_call_id, and content_offset/content_limit")
	}
	got := compacted[0].Response.Choices[0].Message
	require.Contains(t, got.Content, historicalToolResultPlaceholder)
	require.Contains(t, got.Content, "tool_name: worker")
	require.Contains(t, got.Content, "reason: historical_compaction")
}

func TestCompactIncrementEvents_SkipsWhenCurrentUnitIsMissing(t *testing.T) {
	evt := event.Event{
		RequestID:    "req-old",
		InvocationID: "inv-old",
		FilterKey:    "test-agent",
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewToolMessage(
					"tool-call-req-old",
					"worker",
					strings.Repeat("old-result ", 64),
				),
			}},
		},
	}

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{evt},
		"",
		"",
		ContextCompactionConfig{
			Enabled:             true,
			KeepRecentRequests:  1,
			ToolResultMaxTokens: 10,
		},
	)

	require.Equal(t, evt.Response.Choices[0].Message.Content,
		compacted[0].Response.Choices[0].Message.Content)
	require.Equal(t, 0, stats.ToolResultsCompacted)
}

func TestCompactIncrementEvents_UsesInvocationFallbackWhenRequestIDMissing(t *testing.T) {
	makeToolEvent := func(invocationID, content string) event.Event {
		return event.Event{
			InvocationID: invocationID,
			FilterKey:    "test-agent",
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewToolMessage("tool-call-"+invocationID, "worker", content),
				}},
			},
		}
	}

	oldContent := strings.Repeat("old-result ", 64)
	currentContent := strings.Repeat("current-result ", 64)

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{
			makeToolEvent("inv-old", oldContent),
			makeToolEvent("inv-current", currentContent),
		},
		"",
		"inv-current",
		ContextCompactionConfig{
			Enabled:             true,
			KeepRecentRequests:  0,
			ToolResultMaxTokens: 10,
		},
	)

	require.Contains(t,
		compacted[0].Response.Choices[0].Message.Content,
		historicalToolResultPlaceholder)
	require.Equal(t, currentContent,
		compacted[1].Response.Choices[0].Message.Content)
	require.Equal(t, 1, stats.ToolResultsCompacted)
}

func TestCompactIncrementEvents_KeepRecentCompletedRequestsOnly(t *testing.T) {
	makeToolEvent := func(requestID, content string, done bool) event.Event {
		return event.Event{
			RequestID: requestID,
			FilterKey: "test-agent",
			Response: &model.Response{
				Done: done,
				Choices: []model.Choice{{
					Message: model.NewToolMessage("tool-call-"+requestID, "worker", content),
				}},
			},
		}
	}

	completedContent := strings.Repeat("completed ", 64)
	interruptedContent := strings.Repeat("interrupted ", 64)
	currentContent := strings.Repeat("current ", 64)

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{
			makeToolEvent("req-completed", completedContent, true),
			makeToolEvent("req-interrupted", interruptedContent, false),
			makeToolEvent("req-current", currentContent, true),
		},
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled:             true,
			KeepRecentRequests:  1,
			ToolResultMaxTokens: 10,
		},
	)

	require.Equal(t, completedContent,
		compacted[0].Response.Choices[0].Message.Content)
	require.Contains(t,
		compacted[1].Response.Choices[0].Message.Content,
		historicalToolResultPlaceholder)
	require.Equal(t, currentContent,
		compacted[2].Response.Choices[0].Message.Content)
	require.Equal(t, 1, stats.ToolResultsCompacted)
}

func TestCompactIncrementEvents_SkipRecentFuncProtectsHistoricalPass(t *testing.T) {
	makeToolEvent := func(requestID, content string) event.Event {
		return event.Event{
			RequestID:    requestID,
			InvocationID: "inv-" + requestID,
			FilterKey:    "test-agent",
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewToolMessage("tool-call-"+requestID, "worker", content),
				}},
			},
		}
	}

	oldContent := strings.Repeat("old-result ", 64)
	recentContent := strings.Repeat("recent-result ", 64)
	currentContent := strings.Repeat("current-result ", 64)

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{
			makeToolEvent("req-old", oldContent),
			makeToolEvent("req-recent", recentContent),
			makeToolEvent("req-current", currentContent),
		},
		"req-current",
		"inv-req-current",
		ContextCompactionConfig{
			Enabled:             true,
			KeepRecentRequests:  0,
			ToolResultMaxTokens: 10,
			SkipRecentFunc: func([]event.Event) int {
				return 2
			},
		},
	)

	require.Contains(t,
		compacted[0].Response.Choices[0].Message.Content,
		historicalToolResultPlaceholder)
	require.Equal(t, recentContent,
		compacted[1].Response.Choices[0].Message.Content)
	require.Equal(t, currentContent,
		compacted[2].Response.Choices[0].Message.Content)
	require.Equal(t, 1, stats.ToolResultsCompacted)
}

func TestCompactIncrementEvents_SkipRecentFuncDoesNotDisableOversizedPass(t *testing.T) {
	makeToolEvent := func(requestID, content string) event.Event {
		return event.Event{
			RequestID:    requestID,
			InvocationID: "inv-" + requestID,
			FilterKey:    "test-agent",
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewToolMessage("tool-call-"+requestID, "worker", content),
				}},
			},
		}
	}

	oldContent := strings.Repeat("old-result ", 64)
	recentContent := "HEAD-" + strings.Repeat("recent-middle-", 400) + "-TAIL"
	currentContent := "current"

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{
			makeToolEvent("req-old", oldContent),
			makeToolEvent("req-recent", recentContent),
			makeToolEvent("req-current", currentContent),
		},
		"req-current",
		"inv-req-current",
		ContextCompactionConfig{
			Enabled:                      true,
			KeepRecentRequests:           0,
			ToolResultMaxTokens:          10,
			OversizedToolResultMaxTokens: 32,
			SkipRecentFunc: func([]event.Event) int {
				return 2
			},
		},
	)

	require.Contains(t,
		compacted[0].Response.Choices[0].Message.Content,
		historicalToolResultPlaceholder)
	gotRecent := compacted[1].Response.Choices[0].Message.Content
	require.NotEqual(t, recentContent, gotRecent)
	require.Contains(t, gotRecent, "[... ")
	require.Contains(t, gotRecent, "tool_call_id=tool-call-req-recent")
	require.Equal(t, currentContent,
		compacted[2].Response.Choices[0].Message.Content)
	require.Equal(t, 2, stats.ToolResultsCompacted)
}

func TestCompactHistoricalToolResultMessage_SkipsWhenPlaceholderIsNotSmaller(t *testing.T) {
	msg := model.NewToolMessage("tool-call-short", "worker", "shorter")

	compacted, changed, savedTokens := compactHistoricalToolResultMessage(
		context.Background(),
		msg,
		1,
	)

	require.False(t, changed)
	require.Zero(t, savedTokens)
	require.Equal(t, msg, compacted)
}

func TestCompactIncrementEvents_ForceCleansOnlyUnprotectedToolNames(t *testing.T) {
	makeToolEvent := func(requestID, invocationID, toolCallID, content string) event.Event {
		return event.Event{
			RequestID:    requestID,
			InvocationID: invocationID,
			FilterKey:    "test-agent",
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewToolMessage(toolCallID, "shell", content),
				}},
			},
		}
	}
	events := []event.Event{
		makeToolEvent("req-old", "inv-old", "tool-call-old", "old result"),
		makeToolEvent("req-recent", "inv-recent", "tool-call-recent", "recent result"),
		makeToolEvent("req-skip", "inv-skip", "tool-call-skip", "skip result"),
		makeToolEvent("req-current", "inv-current", "tool-call-current", "current result"),
	}

	compacted, stats := compactIncrementEvents(
		context.Background(),
		events,
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled:            true,
			KeepRecentRequests: 1,
			SkipRecentFunc: func([]event.Event) int {
				return 2
			},
			toolResultCompactionRules: toolResultCompactionRules{
				forceCleanToolNames: toolNameSet([]string{"shell"}),
			},
		},
	)

	require.Len(t, compacted, 4)
	require.Equal(t, policyToolResultPlaceholder,
		compacted[0].Response.Choices[0].Message.Content)
	require.Equal(t, "recent result",
		compacted[1].Response.Choices[0].Message.Content)
	require.Equal(t, "skip result",
		compacted[2].Response.Choices[0].Message.Content)
	require.Equal(t, "current result",
		compacted[3].Response.Choices[0].Message.Content)
	require.Equal(t, 1, stats.ToolResultsCompacted)
}

func TestCompactIncrementEvents_MissingToolNameDoesNotForceClean(t *testing.T) {
	toolCall := event.Event{
		RequestID:    "req-current",
		InvocationID: "inv-current",
		FilterKey:    "test-agent",
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{{
						ID: "tool-call-current",
						Function: model.FunctionDefinitionParam{
							Name:      "shell",
							Arguments: []byte(`{}`),
						},
					}},
				},
			}},
		},
	}
	toolResult := event.Event{
		RequestID:    "req-current",
		InvocationID: "inv-current",
		FilterKey:    "test-agent",
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewToolMessage("tool-call-current", "", "short result"),
			}},
		},
	}

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{toolCall, toolResult},
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled: true,
			toolResultCompactionRules: toolResultCompactionRules{
				forceCleanToolNames: toolNameSet([]string{"shell"}),
			},
		},
	)

	require.Len(t, compacted, 2)
	got := compacted[1].Response.Choices[0].Message
	require.Equal(t, "short result", got.Content)
	require.Equal(t, "tool-call-current", got.ToolID)
	require.Empty(t, got.ToolName)
	require.Zero(t, stats.ToolResultsCompacted)
}

func TestCompactIncrementEvents_KeepToolNameSkipsCompaction(t *testing.T) {
	keptContent := "HEAD-" + strings.Repeat("keep-", 400) + "-TAIL"
	compactedContent := strings.Repeat("compact-", 400)
	currentContent := "current"
	events := []event.Event{
		{
			RequestID:    "req-keep",
			InvocationID: "inv-keep",
			FilterKey:    "test-agent",
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewToolMessage("tool-call-keep", "session_load", keptContent),
				}},
			},
		},
		{
			RequestID:    "req-compact",
			InvocationID: "inv-compact",
			FilterKey:    "test-agent",
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewToolMessage("tool-call-compact", "shell", compactedContent),
				}},
			},
		},
		{
			RequestID:    "req-current",
			InvocationID: "inv-current",
			FilterKey:    "test-agent",
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewToolMessage("tool-call-current", "worker", currentContent),
				}},
			},
		},
	}

	compacted, stats := compactIncrementEvents(
		context.Background(),
		events,
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled:                      true,
			KeepRecentRequests:           0,
			ToolResultMaxTokens:          10,
			OversizedToolResultMaxTokens: 32,
			toolResultCompactionRules: toolResultCompactionRules{
				keepToolNames: toolNameSet([]string{"session_load"}),
			},
		},
	)

	require.Equal(t, keptContent, compacted[0].Response.Choices[0].Message.Content)
	require.Contains(t,
		compacted[1].Response.Choices[0].Message.Content,
		historicalToolResultPlaceholder)
	require.Equal(t, currentContent, compacted[2].Response.Choices[0].Message.Content)
	require.Equal(t, 1, stats.ToolResultsCompacted)
}

func TestCompactIncrementEvents_KeepToolNameWinsOverForceClean(t *testing.T) {
	content := strings.Repeat("result-", 100)
	evt := event.Event{
		RequestID:    "req-current",
		InvocationID: "inv-current",
		FilterKey:    "test-agent",
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewToolMessage("tool-call-current", "session_load", content),
			}},
		},
	}

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{evt},
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled: true,
			toolResultCompactionRules: toolResultCompactionRules{
				forceCleanToolNames: toolNameSet([]string{"session_load"}),
				keepToolNames:       toolNameSet([]string{"session_load"}),
			},
		},
	)

	require.Equal(t, content, compacted[0].Response.Choices[0].Message.Content)
	require.Zero(t, stats.ToolResultsCompacted)
}

func TestSessionEventsSnapshot(t *testing.T) {
	require.Nil(t, sessionEventsSnapshot(nil))

	sess := &session.Session{
		Events: []event.Event{{
			RequestID: "req1",
		}},
	}
	events := sessionEventsSnapshot(sess)

	require.Len(t, events, 1)
	require.Equal(t, "req1", events[0].RequestID)

	events[0].RequestID = "changed"
	require.Equal(t, "req1", sess.Events[0].RequestID)
}

func TestSessionEventsSnapshot_ExcludesMaskedEvents(t *testing.T) {
	sess := session.NewSession("app", "user", "snapshot-mask")
	sess.Events = []event.Event{
		{ID: "e1", RequestID: "req1"},
		{ID: "e2", RequestID: "req2"},
	}
	sess.MaskEvents("e2")

	events := sessionEventsSnapshot(sess)
	require.Len(t, events, 1)
	require.Equal(t, "e1", events[0].ID)
}

func TestContextCompactionToolResultOptions(t *testing.T) {
	skipFunc := func([]event.Event) int { return 2 }
	p := NewContentRequestProcessor(
		WithEnableContextCompaction(true),
		WithContextCompactionSkipRecentFunc(skipFunc),
		WithContextCompactionForceCleanToolNames("", "shell", "shell"),
		WithContextCompactionKeepToolNames("session_load", ""),
	)

	cfg := normalizeContextCompactionConfig(p.ContextCompactionConfig)
	require.True(t, cfg.Enabled)
	require.Equal(t, 2, cfg.SkipRecentFunc(nil))
	require.Contains(t, cfg.toolResultCompactionRules.forceCleanToolNames, "shell")
	require.NotContains(t, cfg.toolResultCompactionRules.forceCleanToolNames, "")
	require.Contains(t, cfg.toolResultCompactionRules.keepToolNames, "session_load")
	require.NotContains(t, cfg.toolResultCompactionRules.keepToolNames, "")
}

func TestContextCompactionSessionLoadRecoveryDerivedFromRequestTools(t *testing.T) {
	svc := inmemory.NewSessionService()
	t.Cleanup(func() {
		require.NoError(t, svc.Close())
	})
	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{}),
		agent.WithInvocationSessionService(svc),
	)
	p := NewContentRequestProcessor(WithEnableContextCompaction(true))

	cfg := p.contextCompactionConfigForInvocation(inv, &model.Request{
		Tools: map[string]tool.Tool{
			sessionLoadToolName: contextCompactionTestTool{
				name: sessionLoadToolName,
			},
		},
	})
	require.True(t, cfg.SessionLoadRecoveryEnabled)

	cfg = p.contextCompactionConfigForInvocation(inv, &model.Request{
		Tools: map[string]tool.Tool{
			"alias": contextCompactionTestTool{name: sessionLoadToolName},
		},
	})
	require.True(t, cfg.SessionLoadRecoveryEnabled)

	cfg = p.contextCompactionConfigForInvocation(inv, &model.Request{
		Tools: map[string]tool.Tool{
			"worker": contextCompactionTestTool{name: "worker"},
		},
	})
	require.False(t, cfg.SessionLoadRecoveryEnabled)

	cfg = p.contextCompactionConfigForInvocation(
		agent.NewInvocation(agent.WithInvocationSession(&session.Session{})),
		&model.Request{
			Tools: map[string]tool.Tool{
				sessionLoadToolName: contextCompactionTestTool{
					name: sessionLoadToolName,
				},
			},
		},
	)
	require.False(t, cfg.SessionLoadRecoveryEnabled)
}

func TestTruncateOversizedToolResultMessages_SkipsForceCleanForCurrentMessages(t *testing.T) {
	p := NewContentRequestProcessor(
		WithEnableContextCompaction(true),
		WithContextCompactionOversizedToolResultMaxTokens(16),
		WithContextCompactionForceCleanToolNames("shell"),
		WithContextCompactionKeepToolNames("session_load"),
	)
	shellContent := "short shell output"
	keptContent := "HEAD-" + strings.Repeat("keep-", 200) + "-TAIL"
	workerContent := "HEAD-" + strings.Repeat("worker-", 200) + "-TAIL"
	messages := []model.Message{
		model.NewToolMessage("tool-call-shell", "shell", shellContent),
		model.NewToolMessage("tool-call-load", "session_load", keptContent),
		model.NewToolMessage("tool-call-worker", "worker", workerContent),
	}

	got := p.truncateOversizedToolResultMessages(messages)

	require.Equal(t, shellContent, got[0].Content)
	require.Equal(t, "shell", got[0].ToolName)
	require.Equal(t, keptContent, got[1].Content)
	require.Equal(t, "session_load", got[1].ToolName)
	require.NotEqual(t, workerContent, got[2].Content)
	require.Contains(t, got[2].Content, "[... ")
	require.Equal(t, "worker", got[2].ToolName)
	require.Equal(t, shellContent, messages[0].Content,
		"original slice should be cloned before rewriting")
}

func TestTruncateOversizedToolResultMessages_MissingToolNameSkipsNamedRules(t *testing.T) {
	p := NewContentRequestProcessor(
		WithEnableContextCompaction(true),
		WithContextCompactionOversizedToolResultMaxTokens(16),
		WithContextCompactionForceCleanToolNames("shell"),
	)
	messages := []model.Message{
		model.NewToolMessage(
			"tool-call-shell",
			"",
			"HEAD-"+strings.Repeat("shell-", 200)+"-TAIL",
		),
	}

	got := p.truncateOversizedToolResultMessages(messages)

	require.NotEqual(t, policyToolResultPlaceholder, got[0].Content)
	require.Contains(t, got[0].Content, "[... ")
	require.Empty(t, got[0].ToolName)
}

func TestNormalizeContextCompactionConfig(t *testing.T) {
	cfg := normalizeContextCompactionConfig(ContextCompactionConfig{
		Enabled:                      true,
		KeepRecentRequests:           -1,
		ToolResultMaxTokens:          -5,
		OversizedToolResultMaxTokens: -9,
	})

	require.True(t, cfg.Enabled)
	require.Zero(t, cfg.KeepRecentRequests)
	require.Zero(t, cfg.ToolResultMaxTokens)
	require.Zero(t, cfg.OversizedToolResultMaxTokens)
}

func TestCompactIncrementEvents_TruncatesOversizedCurrentToolResult(t *testing.T) {
	content := "HEAD-" + strings.Repeat("middle-", 400) + "-TAIL"
	evt := event.Event{
		RequestID:    "req-current",
		InvocationID: "inv-current",
		FilterKey:    "test-agent",
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewToolMessage("tool-call-current", "worker", content),
			}},
		},
	}

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{evt},
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled:                      true,
			KeepRecentRequests:           1,
			ToolResultMaxTokens:          10,
			OversizedToolResultMaxTokens: 32,
		},
	)

	require.Len(t, compacted, 1)
	got := compacted[0].Response.Choices[0].Message.Content
	require.NotEqual(t, content, got)
	require.Contains(t, got, "[... ")
	require.Contains(t, got, "tool_call_id=tool-call-current")
	require.Equal(t, 1, stats.ToolResultsCompacted)
	require.Greater(t, stats.EstimatedTokensSaved, 0)
}

func TestCompactIncrementEvents_AddsRecoverableTruncationRef(t *testing.T) {
	content := "HEAD-" + strings.Repeat("middle-", 400) + "-TAIL"
	evt := event.Event{
		ID:           "evt-tool",
		RequestID:    "req-current",
		InvocationID: "inv-current",
		FilterKey:    "test-agent",
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewToolMessage("tool-call-current", "worker", content),
			}},
		},
	}

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{evt},
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled:                      true,
			OversizedToolResultMaxTokens: 80,
		},
	)

	require.Equal(t, 1, stats.ToolResultsCompacted)
	got := compacted[0].Response.Choices[0].Message.Content
	require.Contains(t, got, "characters truncated from tool result")
	require.Contains(t, got, "event_id=evt-tool")
	require.Contains(t, got, "tool_call_id=tool-call-current")
	require.Contains(t, got, "tool_name=worker")
}

func TestCompactIncrementEvents_CurrentResultNoSessionLoadHint(t *testing.T) {
	content := "HEAD-" + strings.Repeat("middle-", 400) + "-TAIL"
	evt := event.Event{
		RequestID:    "req-current",
		InvocationID: "inv-current",
		FilterKey:    "test-agent",
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewToolMessage(
					"tool-call-current",
					"worker",
					content,
				),
			}},
		},
	}

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{evt},
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled:                      true,
			SessionLoadRecoveryEnabled:   true,
			OversizedToolResultMaxTokens: 80,
		},
	)

	require.Equal(t, 1, stats.ToolResultsCompacted)
	got := compacted[0].Response.Choices[0].Message.Content
	require.Contains(t, got, "characters truncated from tool result")
	require.Contains(t, got, "tool_call_id=tool-call-current")
	require.NotContains(t, got, "session_load")
	require.Contains(t, got, "re-run only safe read-only/idempotent tools")
}

func TestCompactIncrementEvents_CurrentResultWithEventIDHasSessionLoadHint(
	t *testing.T,
) {
	content := "HEAD-" + strings.Repeat("middle-", 400) + "-TAIL"
	evt := event.Event{
		ID:           "evt-current",
		RequestID:    "req-current",
		InvocationID: "inv-current",
		FilterKey:    "test-agent",
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewToolMessage(
					"tool-call-current",
					"worker",
					content,
				),
			}},
		},
	}

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{evt},
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled:                      true,
			SessionLoadRecoveryEnabled:   true,
			OversizedToolResultMaxTokens: 80,
		},
	)

	require.Equal(t, 1, stats.ToolResultsCompacted)
	got := compacted[0].Response.Choices[0].Message.Content
	require.Contains(t, got, "characters truncated from tool result")
	require.Contains(t, got, "event_id=evt-current")
	require.Contains(t, got, "tool_call_id=tool-call-current")
	require.Contains(t, got, "session_load")
}

func TestCompactIncrementEvents_MergedCurrentResultsUseTheirOwnIDs(t *testing.T) {
	p := NewContentRequestProcessor(WithEnableContextCompaction(true))
	result := func(id, call string) event.Event {
		msg := model.NewToolMessage(call, "worker", strings.Repeat("body ", 1000))
		evt := toolTranscriptTestEvent("req", "inv", msg, model.ObjectTypeToolResponse)
		evt.ID = id
		return evt
	}
	stored, pending := result("evt-a", "a"), result("", "b")
	for _, events := range [][]event.Event{{stored, pending}, {pending, stored}} {
		sources := make(choiceSourceEventIDs)
		merged := p.mergeFunctionResponseEventsWithSources(events, sources)
		compacted, _ := compactIncrementEvents(context.Background(), []event.Event{merged}, "req", "inv",
			ContextCompactionConfig{
				Enabled:                      true,
				SessionLoadRecoveryEnabled:   true,
				OversizedToolResultMaxTokens: 128,
				choiceSourceEventIDs:         sources,
			})
		require.Len(t, compacted[0].Choices, 2)
		for _, choice := range compacted[0].Choices {
			body := choice.Message.Content
			if choice.Message.ToolID == "a" {
				require.Contains(t, body, "event_id=evt-a")
				require.Contains(t, body, "session_load")
			} else {
				require.Contains(t, body, "tool_call_id=b")
				require.NotContains(t, body, "event_id=")
				require.NotContains(t, body, "session_load")
			}
		}
	}
}

func TestCompactIncrementEvents_PreservesChoiceSourceIDsAcrossPasses(t *testing.T) {
	p := NewContentRequestProcessor(WithEnableContextCompaction(true))
	evtA := toolTranscriptTestEvent(
		"req-old",
		"inv-old",
		model.NewToolMessage("call-a", "drop_me", strings.Repeat("alpha ", 200)),
		model.ObjectTypeToolResponse,
	)
	evtA.ID = "evt-a"
	evtB := toolTranscriptTestEvent(
		"req-old",
		"inv-old",
		model.NewToolMessage("call-b", "keep_then_truncate", strings.Repeat("bravo ", 1000)),
		model.ObjectTypeToolResponse,
	)
	evtB.ID = "evt-b"

	sources := make(choiceSourceEventIDs)
	merged := p.mergeFunctionResponseEventsWithSources([]event.Event{evtA, evtB}, sources)
	compacted, _ := compactIncrementEvents(
		context.Background(),
		[]event.Event{merged},
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled:                      true,
			KeepRecentRequests:           0,
			ToolResultMaxTokens:          20000,
			OversizedToolResultMaxTokens: 128,
			SessionLoadRecoveryEnabled:   true,
			toolResultCompactionRules: toolResultCompactionRules{
				forceCleanToolNames: map[string]struct{}{"drop_me": {}},
			},
			choiceSourceEventIDs: sources,
		},
	)
	require.Len(t, compacted[0].Choices, 2)
	require.Equal(t, policyToolResultPlaceholder, compacted[0].Choices[0].Message.Content)
	bodyB := compacted[0].Choices[1].Message.Content
	require.Contains(t, bodyB, "event_id=evt-b")
	require.Contains(t, bodyB, "tool_call_id=call-b")
	require.Contains(t, bodyB, "session_load")
}

func TestCompactIncrementEvents_HistoryResultHasSessionLoadHint(t *testing.T) {
	content := "HEAD-" + strings.Repeat("middle-", 400) + "-TAIL"
	events := []event.Event{
		{
			RequestID:    "req-current",
			InvocationID: "inv-current",
			FilterKey:    "test-agent",
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewToolMessage(
						"tool-call-current",
						"worker",
						"ok",
					),
				}},
			},
		},
		{
			ID:           "evt-history",
			RequestID:    "req-history",
			InvocationID: "inv-history",
			FilterKey:    "test-agent",
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewToolMessage(
						"tool-call-history",
						"worker",
						content,
					),
				}},
			},
		},
	}

	compacted, stats := compactIncrementEvents(
		context.Background(),
		events,
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled:                      true,
			SessionLoadRecoveryEnabled:   true,
			OversizedToolResultMaxTokens: 80,
		},
	)

	require.Equal(t, 1, stats.ToolResultsCompacted)
	got := compacted[1].Response.Choices[0].Message.Content
	require.Contains(t, got, "characters truncated from tool result")
	require.Contains(t, got, "event_id=evt-history")
	require.Contains(t, got, "tool_call_id=tool-call-history")
	require.Contains(t, got, "session_load")
}

func TestCompactIncrementEvents_DoesNotTruncateSessionLoadResult(t *testing.T) {
	content := "SESSION_LOAD_HEAD-" + strings.Repeat("loaded-history-", 300) + "-SESSION_LOAD_TAIL"
	evt := event.Event{
		ID:           "evt-session-load",
		RequestID:    "req-current",
		InvocationID: "inv-current",
		FilterKey:    "test-agent",
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewToolMessage("tool-call-session-load", sessionLoadToolName, content),
			}},
		},
	}

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{evt},
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled:                      true,
			OversizedToolResultMaxTokens: 16,
		},
	)

	require.Len(t, compacted, 1)
	require.Equal(t, content, compacted[0].Response.Choices[0].Message.Content)
	require.Zero(t, stats.ToolResultsCompacted)
	require.Zero(t, stats.EstimatedTokensSaved)
}

func TestCompactIncrementEvents_TruncatesOversizedHistoricalToolResult(t *testing.T) {
	content := "HEAD-" + strings.Repeat("middle-", 400) + "-TAIL"
	events := []event.Event{
		{
			RequestID:    "req-current",
			InvocationID: "inv-current",
			FilterKey:    "test-agent",
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewToolMessage("tool-call-current", "worker", "ok"),
				}},
			},
		},
		{
			RequestID:    "req-history",
			InvocationID: "inv-history",
			FilterKey:    "test-agent",
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewToolMessage("tool-call-history", "worker", content),
				}},
			},
		},
	}

	compacted, stats := compactIncrementEvents(
		context.Background(),
		events,
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled:                      true,
			KeepRecentRequests:           1,
			ToolResultMaxTokens:          10,
			OversizedToolResultMaxTokens: 32,
		},
	)

	require.Len(t, compacted, 2)
	got := compacted[1].Response.Choices[0].Message.Content
	require.NotEqual(t, content, got)
	require.Contains(t, got, "[... ")
	require.Contains(t, got, "tool_call_id=tool-call-history")
	require.Equal(t, 1, stats.ToolResultsCompacted)
	require.Greater(t, stats.EstimatedTokensSaved, 0)
}

func TestCompactIncrementEvents_Pass2WorksWithoutPass1Context(t *testing.T) {
	content := "HEAD-" + strings.Repeat("middle-", 400) + "-TAIL"
	evt := event.Event{
		InvocationID: "inv-current",
		FilterKey:    "test-agent",
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewToolMessage("tool-call-current", "worker", content),
			}},
		},
	}

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{evt},
		"",
		"",
		ContextCompactionConfig{
			Enabled:                      true,
			ToolResultMaxTokens:          0,
			OversizedToolResultMaxTokens: 32,
		},
	)

	require.Len(t, compacted, 1)
	got := compacted[0].Response.Choices[0].Message.Content
	require.NotEqual(t, content, got)
	require.Contains(t, got, "[... ")
	require.Equal(t, 1, stats.ToolResultsCompacted)
	require.Greater(t, stats.EstimatedTokensSaved, 0)
}

// TestCompactIncrementEvents_Pass2RequiresEnabled documents that Pass 2 is
// gated on the EnableContextCompaction master switch. When Enabled=false the
// framework must not modify tool results, even when a positive
// OversizedToolResultMaxTokens is configured.
func TestCompactIncrementEvents_Pass2RequiresEnabled(t *testing.T) {
	content := "HEAD-" + strings.Repeat("middle-", 400) + "-TAIL"
	evt := event.Event{
		RequestID:    "req-current",
		InvocationID: "inv-current",
		FilterKey:    "test-agent",
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewToolMessage("tool-call-current", "worker", content),
			}},
		},
	}

	compacted, stats := compactIncrementEvents(
		context.Background(),
		[]event.Event{evt},
		"req-current",
		"inv-current",
		ContextCompactionConfig{
			Enabled:                      false,
			OversizedToolResultMaxTokens: 32,
		},
	)

	require.Len(t, compacted, 1)
	require.Equal(t, content, compacted[0].Response.Choices[0].Message.Content,
		"Pass 2 must not modify tool results when EnableContextCompaction is off")
	require.Zero(t, stats.ToolResultsCompacted)
	require.Zero(t, stats.EstimatedTokensSaved)
}

func TestTruncateOversizedToolResultMessage_PreservesContentParts(t *testing.T) {
	partText := "structured payload"
	msg := model.Message{
		Role:    model.RoleTool,
		Content: "HEAD-" + strings.Repeat("middle-", 400) + "-TAIL",
		ContentParts: []model.ContentPart{{
			Type: model.ContentTypeText,
			Text: &partText,
		}},
		ToolID:   "tool-call-current",
		ToolName: "worker",
	}

	compacted, changed, savedTokens := truncateOversizedToolResultMessage(
		context.Background(),
		msg,
		32,
	)

	require.True(t, changed)
	require.Greater(t, savedTokens, 0)
	require.Contains(t, compacted.Content, "[... ")
	require.Equal(t, msg.ContentParts, compacted.ContentParts)
}

func TestTruncateOversizedToolResultMessage_UsesConfiguredCounter(t *testing.T) {
	counter := model.NewSimpleTokenCounter(model.WithApproxRunesPerToken(1))
	msg := model.NewToolMessage(
		"tool-call-current",
		"worker",
		"HEAD-"+strings.Repeat("middle-", 80)+"-TAIL",
	)

	compacted, changed, savedTokens := truncateOversizedToolResultMessageWithCounter(
		context.Background(),
		msg,
		80,
		counter,
	)

	require.True(t, changed)
	require.Greater(t, savedTokens, 0)
	tokens, err := counter.CountTokens(context.Background(), compacted)
	require.NoError(t, err)
	require.LessOrEqual(t, tokens, 80)
	require.True(t, strings.HasPrefix(compacted.Content, "HEAD-"))
	require.True(t, strings.HasSuffix(compacted.Content, "-TAIL"))
}

func TestTruncateMiddleWithRef_UsesToolCallIDOnlyRecoveryMarker(t *testing.T) {
	got := truncateMiddleWithRef(
		"HEAD-"+strings.Repeat("middle-", 80)+"-TAIL",
		120,
		toolResultRecoveryRef{
			ToolCallID: "tool-call-current",
			ToolName:   "worker",
		},
	)

	require.Contains(t, got, "[... ")
	require.Contains(t, got, "tool_call_id=tool-call-current")
	require.NotContains(t, got, "session_load")

	withLoad := truncateMiddleWithRef(
		"HEAD-"+strings.Repeat("middle-", 80)+"-TAIL",
		120,
		toolResultRecoveryRef{
			ToolCallID:           "tool-call-current",
			ToolName:             "worker",
			SessionLoadAvailable: true,
		},
	)
	require.Contains(t, withLoad, "session_load")
}

func TestTruncateOversizedToolResultMessage_ContentPartsOnlyKeepsPayload(t *testing.T) {
	partText := strings.Repeat("segment-", 400)
	msg := model.Message{
		Role: model.RoleTool,
		ContentParts: []model.ContentPart{{
			Type: model.ContentTypeText,
			Text: &partText,
		}},
		ToolID:   "tool-call-current",
		ToolName: "worker",
	}

	compacted, changed, savedTokens := truncateOversizedToolResultMessage(
		context.Background(),
		msg,
		32,
	)

	require.False(t, changed)
	require.Zero(t, savedTokens)
	require.Equal(t, msg, compacted)
}

func TestToolResultCompactionHelpers_HandleTokenCounterErrors(t *testing.T) {
	errCountTokens := errors.New("count tokens")
	msg := model.NewToolMessage(
		"tool-call-current",
		"worker",
		"large result",
	)

	cleaned, changed, savedTokens := cleanToolResultMessageWithCounter(
		context.Background(),
		msg,
		&sequenceTokenCounter{
			errs: []error{errCountTokens, errCountTokens},
		},
	)
	require.True(t, changed)
	require.Equal(t, policyToolResultPlaceholder, cleaned.Content)
	require.Zero(t, savedTokens)

	compacted, changed, savedTokens := compactHistoricalToolResultMessageWithCounter(
		context.Background(),
		msg,
		1,
		&sequenceTokenCounter{
			errs: []error{errCountTokens},
		},
	)
	require.False(t, changed)
	require.Equal(t, msg, compacted)
	require.Zero(t, savedTokens)

	truncated, changed, savedTokens := truncateOversizedToolResultMessageWithCounter(
		context.Background(),
		msg,
		1,
		&sequenceTokenCounter{
			errs: []error{errCountTokens},
		},
	)
	require.False(t, changed)
	require.Equal(t, msg, truncated)
	require.Zero(t, savedTokens)
}

func TestTruncateMiddle(t *testing.T) {
	require.Equal(t, "short", truncateMiddle("short", 100))

	input := strings.Repeat("x", 500)
	truncated := truncateMiddle(input, 200)
	require.Contains(t, truncated, "[... 300 characters truncated ...]")
	require.LessOrEqual(t, len([]rune(truncated)), 200,
		"output must not exceed maxChars")

	tiny := truncateMiddle("ABCDEFGHIJ0123456789", 10)
	require.Equal(t, "ABCDEFGHIJ", tiny,
		"when marker is too large, fall back to head-only truncation")
}

func TestContentRequestProcessor_ProcessRequest_ContextCompactionWithoutSummary(t *testing.T) {
	sess := &session.Session{
		Events: []event.Event{
			{
				RequestID:    "req-old",
				InvocationID: "inv-old",
				FilterKey:    "test-agent",
				Response: &model.Response{
					Done: true,
					Choices: []model.Choice{{
						Message: model.Message{
							Role: model.RoleAssistant,
							ToolCalls: []model.ToolCall{{
								ID: "tool-call-old",
								Function: model.FunctionDefinitionParam{
									Name:      "worker",
									Arguments: []byte(`{}`),
								},
							}},
						},
					}},
				},
			},
			{
				RequestID:    "req-old",
				InvocationID: "inv-old",
				FilterKey:    "test-agent",
				Response: &model.Response{
					Done: true,
					Choices: []model.Choice{{
						Message: model.NewToolMessage(
							"tool-call-old",
							"worker",
							strings.Repeat("old-result ", 64),
						),
					}},
				},
			},
			{
				RequestID:    "req-recent",
				InvocationID: "inv-recent",
				FilterKey:    "test-agent",
				Response: &model.Response{
					Done: true,
					Choices: []model.Choice{{
						Message: model.Message{
							Role: model.RoleAssistant,
							ToolCalls: []model.ToolCall{{
								ID: "tool-call-recent",
								Function: model.FunctionDefinitionParam{
									Name:      "worker",
									Arguments: []byte(`{}`),
								},
							}},
						},
					}},
				},
			},
			{
				RequestID:    "req-recent",
				InvocationID: "inv-recent",
				FilterKey:    "test-agent",
				Response: &model.Response{
					Done: true,
					Choices: []model.Choice{{
						Message: model.NewToolMessage(
							"tool-call-recent",
							"worker",
							strings.Repeat("recent-result ", 64),
						),
					}},
				},
			},
		},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv-current"),
		agent.WithInvocationEventFilterKey("test-agent"),
		agent.WithInvocationMessage(model.NewUserMessage("hello")),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req-current"}),
	)
	inv.AgentName = "test-agent"

	req := &model.Request{}
	p := NewContentRequestProcessor(
		WithAddSessionSummary(false),
		WithEnableContextCompaction(true),
		WithContextCompactionKeepRecentRequests(1),
		WithContextCompactionToolResultMaxTokens(10),
	)
	p.ProcessRequest(context.Background(), inv, req, nil)

	require.Len(t, req.Messages, 5)
	require.Equal(t, model.RoleAssistant, req.Messages[0].Role)
	require.Contains(t, req.Messages[1].Content, historicalToolResultPlaceholder)
	require.Equal(t, "tool-call-old", req.Messages[1].ToolID)
	require.Equal(t, model.RoleAssistant, req.Messages[2].Role)
	require.Contains(t, req.Messages[3].Content, "recent-result")
	require.Equal(t, "hello", req.Messages[4].Content)

	_, ok := inv.GetState(contentHasCompactedToolResultsStateKey)
	require.False(t, ok)
}

func TestContentRequestProcessor_ProcessRequest_ContextCompactionWithInvocationFallback(t *testing.T) {
	sess := &session.Session{
		Events: []event.Event{
			{
				InvocationID: "inv-old",
				FilterKey:    "test-agent",
				Response: &model.Response{
					Done: true,
					Choices: []model.Choice{{
						Message: model.Message{
							Role: model.RoleAssistant,
							ToolCalls: []model.ToolCall{{
								ID: "tool-call-old",
								Function: model.FunctionDefinitionParam{
									Name:      "worker",
									Arguments: []byte(`{}`),
								},
							}},
						},
					}},
				},
			},
			{
				InvocationID: "inv-old",
				FilterKey:    "test-agent",
				Response: &model.Response{
					Done: true,
					Choices: []model.Choice{{
						Message: model.NewToolMessage(
							"tool-call-old",
							"worker",
							strings.Repeat("old-result ", 64),
						),
					}},
				},
			},
		},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv-current"),
		agent.WithInvocationEventFilterKey("test-agent"),
		agent.WithInvocationMessage(model.NewUserMessage("hello")),
	)
	inv.AgentName = "test-agent"

	req := &model.Request{}
	p := NewContentRequestProcessor(
		WithAddSessionSummary(false),
		WithEnableContextCompaction(true),
		WithContextCompactionKeepRecentRequests(0),
		WithContextCompactionToolResultMaxTokens(10),
	)
	p.ProcessRequest(context.Background(), inv, req, nil)

	require.Len(t, req.Messages, 3)
	require.Equal(t, model.RoleAssistant, req.Messages[0].Role)
	require.Equal(t, model.RoleTool, req.Messages[1].Role)
	require.Contains(t, req.Messages[1].Content, historicalToolResultPlaceholder)
	require.Equal(t, "tool-call-old", req.Messages[1].ToolID)
	require.Equal(t, "worker", req.Messages[1].ToolName)
	require.Equal(t, "hello", req.Messages[2].Content)
}

func TestContentRequestProcessor_CompactionKeepsParentSourceForReusedToolID(t *testing.T) {
	const callID = "auto_call_0"
	parent := testCallMessage(t, false, "", callID, "auto_call_1")
	parent.ToolCalls[0].Function.Name = "report"
	parent.ToolCalls[1].Function.Name = "child"
	report := model.NewToolMessage(callID, "report", strings.Repeat("parent body ", 1000))
	newEvent := func(id, invocation string, msg model.Message) event.Event {
		evt := toolTranscriptTestEvent("req", invocation, msg, "")
		evt.ID = id
		return evt
	}
	// The child shares the parent's history and reuses its first tool call ID.
	events := []event.Event{
		newEvent("parent-call", "parent", parent),
		newEvent("evt-report", "parent", report),
		newEvent("child-call", "child", testCallMessage(t, false, "", callID)),
		newEvent("evt-lookup", "child", model.NewToolMessage(callID, "lookup", "child body")),
		newEvent("evt-child", "parent", model.NewToolMessage("auto_call_1", "child", "done")),
	}
	svc := inmemory.NewSessionService()
	t.Cleanup(func() { require.NoError(t, svc.Close()) })
	inv := testInvocation(events, "parent", "req", model.Message{})
	inv.SessionService = svc
	p := NewContentRequestProcessor(
		WithEnableContextCompaction(true),
		WithContextCompactionOversizedToolResultMaxTokens(128),
	)
	req := &model.Request{Tools: map[string]tool.Tool{sessionLoadToolName: recall.NewLoadTool()}}
	p.ProcessRequest(context.Background(), inv, req, nil)

	require.Len(t, req.Messages, 3)
	got := req.Messages[1]
	require.Equal(t, "report", got.ToolName)
	require.Contains(t, got.Content, "parent body")
	require.Contains(t, got.Content, "session_load")
	require.Contains(t, got.Content, "event_id=evt-report")
	require.Contains(t, got.Content, "tool_call_id="+callID)
}

func TestContentRequestProcessor_LoadCompactedPerCallResults(t *testing.T) {
	ctx := context.Background()
	svc := inmemory.NewSessionService()
	t.Cleanup(func() { require.NoError(t, svc.Close()) })
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	sess, err := svc.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	appendEvent := func(id string, msg model.Message) {
		t.Helper()
		evt := event.NewResponseEvent("inv-old", "agent", &model.Response{
			Done: true, Choices: []model.Choice{{Message: msg}},
		})
		evt.ID = id
		evt.RequestID = "req-old"
		if msg.Role == model.RoleTool {
			toolresultround.Mark(evt, msg.ToolID == "call-b")
		}
		require.NoError(t, svc.AppendEvent(ctx, sess, evt))
	}
	appendEvent("evt-user", model.NewUserMessage("run both tools"))
	appendEvent("evt-call", model.Message{
		Role: model.RoleAssistant,
		ToolCalls: []model.ToolCall{
			{ID: "call-a", Function: model.FunctionDefinitionParam{Name: "tool_a"}},
			{ID: "call-b", Function: model.FunctionDefinitionParam{Name: "tool_b"}},
		},
	})
	// B completes first, but the model sees results in call order.
	appendEvent("evt-b", model.NewToolMessage("call-b", "tool_b", strings.Repeat("B: bravo ", 128)))
	appendEvent("evt-a", model.NewToolMessage("call-a", "tool_a", strings.Repeat("A: alpha ", 128)))
	stored, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	inv := agent.NewInvocation(
		agent.WithInvocationSession(stored),
		agent.WithInvocationSessionService(svc),
		agent.WithInvocationID("inv-current"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req-current"}),
		agent.WithInvocationMessage(model.NewUserMessage("continue")),
	)
	inv.AgentName = "agent"
	ctx = agent.NewInvocationContext(ctx, inv)
	load := recall.NewLoadTool()
	req := &model.Request{Tools: map[string]tool.Tool{sessionLoadToolName: load}}
	p := NewContentRequestProcessor(
		WithEnableContextCompaction(true),
		WithContextCompactionKeepRecentRequests(0),
		WithContextCompactionToolResultMaxTokens(10),
	)
	p.ProcessRequest(ctx, inv, req, nil)

	var loaded []string
	for _, msg := range req.Messages {
		if msg.Role != model.RoleTool {
			continue
		}
		selection := recall.LoadSessionRequest{After: 1, ContentOffset: 3, ContentLimit: 5}
		for _, line := range strings.Split(msg.Content, "\n") {
			name, value, _ := strings.Cut(line, ": ")
			switch name {
			case "event_id":
				selection.EventID = value
			case "tool_call_id":
				selection.ToolCallID = value
			}
		}
		require.NotEmpty(t, selection.EventID)
		require.Equal(t, msg.ToolID, selection.ToolCallID)
		args, err := json.Marshal(selection)
		require.NoError(t, err)
		result, err := load.Call(ctx, args)
		require.NoError(t, err)
		messages := result.(*recall.LoadSessionResponse).Messages
		require.NotEmpty(t, messages)
		require.Equal(t, selection.EventID, messages[0].EventID)
		require.Equal(t, msg.ToolID, messages[0].ToolCallID)
		loaded = append(loaded, messages[0].Content)
	}
	require.Equal(t, []string{"alpha", "bravo"}, loaded)
}

func TestContentRequestProcessor_LoadCompactedResultAfterTwoMerges(t *testing.T) {
	ctx := context.Background()
	svc := inmemory.NewSessionService()
	t.Cleanup(func() { require.NoError(t, svc.Close()) })
	key := session.Key{AppName: "app", UserID: "user", SessionID: "sess"}
	sess, err := svc.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	push := func(id, invocation string, msg model.Message, incomplete bool) {
		t.Helper()
		evt := event.NewResponseEvent(invocation, "test-agent", &model.Response{
			Done: true, Choices: []model.Choice{{Message: msg}},
		})
		evt.ID = id
		evt.RequestID = "req"
		if msg.Role == model.RoleUser {
			evt.Author = "user"
		}
		if invocation == "child" {
			evt.ParentInvocationID = "parent"
			evt.Author = "child"
		}
		if msg.Role == model.RoleTool {
			toolresultround.Mark(evt, incomplete)
			evt.Response.Object = model.ObjectTypeToolResponse
		}
		require.NoError(t, svc.AppendEvent(ctx, sess, evt))
	}

	// B completes before the child starts. The two results for A are merged
	// together first, then the parent result is merged with B.
	const a, b = "auto_call_0", "auto_call_1"
	parent := testCallMessage(t, false, "", a, b)
	parent.ToolCalls[0].Function.Name = "delegate"
	parent.ToolCalls[1].Function.Name = "report"
	push("user-msg", "parent", model.NewUserMessage("please delegate and report"), false)
	push("parent-call", "parent", parent, false)
	push("evt-b", "parent", model.NewToolMessage(b, "report", "report B"), true)
	push("child-call", "child", testCallMessage(t, false, "", a), false)
	push("evt-inner", "child", model.NewToolMessage(a, "lookup", "inner lookup"), false)
	push("evt-outer", "parent", model.NewToolMessage(a, "delegate", strings.Repeat("parent answer ", 1000)), false)
	stored, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	inv := agent.NewInvocation(
		agent.WithInvocationSession(stored),
		agent.WithInvocationSessionService(svc),
		agent.WithInvocationID("parent"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req"}),
	)
	inv.AgentName = "test-agent"
	ctx = agent.NewInvocationContext(ctx, inv)
	p := NewContentRequestProcessor(
		WithEnableContextCompaction(true),
		WithContextCompactionOversizedToolResultMaxTokens(128),
	)
	load := recall.NewLoadTool()
	req := &model.Request{Tools: map[string]tool.Tool{sessionLoadToolName: load}}
	p.ProcessRequest(ctx, inv, req, nil)
	for _, msg := range req.Messages {
		if msg.ToolName != "delegate" || msg.Role != model.RoleTool {
			continue
		}
		require.Contains(t, msg.Content, "parent answer")
		_, rest, found := strings.Cut(msg.Content, "event_id=")
		require.True(t, found)
		source, rest, found := strings.Cut(rest, "; tool_call_id=")
		require.True(t, found)
		callID, _, _ := strings.Cut(rest, ";")
		require.Equal(t, a, callID)
		args, err := json.Marshal(recall.LoadSessionRequest{
			EventID: source, ToolCallID: callID, ContentLimit: len("parent answer"), After: 1,
		})
		require.NoError(t, err)
		result, err := load.Call(ctx, args)
		require.NoError(t, err)
		messages := result.(*recall.LoadSessionResponse).Messages
		require.NotEmpty(t, messages)
		require.Equal(t, "parent answer", messages[0].Content, "loaded using event_id=%s", source)
		require.Equal(t, "evt-outer", messages[0].EventID)
		require.Equal(t, "evt-outer", source)
		return
	}
	t.Fatal("parent result missing")
}
