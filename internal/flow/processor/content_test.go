//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package processor

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/graph"
	"trpc.group/trpc-go/trpc-agent-go/internal/errorcontent"
	"trpc.group/trpc-go/trpc-agent-go/internal/fileref"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/messageorigin"
	"trpc.group/trpc-go/trpc-agent-go/internal/util/message"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestContentRequestProcessor_WithAddContextPrefix(t *testing.T) {
	tests := []struct {
		name           string
		addPrefix      bool
		expectedPrefix string
	}{
		{
			name:           "with prefix enabled",
			addPrefix:      true,
			expectedPrefix: "For context: [test-agent] said: test content",
		},
		{
			name:           "with prefix disabled",
			addPrefix:      false,
			expectedPrefix: "test content",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create processor with the specified prefix setting.
			processor := NewContentRequestProcessor(
				WithAddContextPrefix(tt.addPrefix),
			)

			// Create a test event.
			testEvent := &event.Event{
				Author: "test-agent",
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								Content: "test content",
							},
						},
					},
				},
			}

			// Convert the foreign event.
			convertedEvent := processor.convertForeignEvent(testEvent)

			// Check that the content matches expected.
			assert.NotEqual(t, 0, len(convertedEvent.Response.Choices), "Expected converted event to have choices")

			actualContent := convertedEvent.Response.Choices[0].Message.Content
			assert.Equalf(t, tt.expectedPrefix, actualContent, "Expected content '%s', got '%s'", tt.expectedPrefix, actualContent)
		})
	}
}

func TestContentRequestProcessor_DefaultBehavior(t *testing.T) {
	// Test that the default behavior includes the prefix.
	processor := NewContentRequestProcessor()

	testEvent := &event.Event{
		Author: "test-agent",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Content: "test content",
					},
				},
			},
		},
	}

	convertedEvent := processor.convertForeignEvent(testEvent)

	if len(convertedEvent.Response.Choices) == 0 {
		t.Fatal("Expected converted event to have choices")
	}

	actualContent := convertedEvent.Response.Choices[0].Message.Content
	expectedContent := "For context: [test-agent] said: test content"

	if actualContent != expectedContent {
		t.Errorf("Expected default content '%s', got '%s'", expectedContent, actualContent)
	}
}

func TestFilterSubtree(t *testing.T) {
	const (
		filterRoot = "filter"
		filterA    = "filter/a"
		filterB    = "filter/b"
	)

	assert.True(t, filterSubtree(filterA, ""))
	assert.True(t, filterSubtree("", filterA))
	assert.True(t, filterSubtree(filterA, filterA))
	assert.True(t, filterSubtree(filterA+"/x", filterA))
	assert.False(t, filterSubtree(filterRoot, filterA))
	assert.False(t, filterSubtree(filterB, filterA))
}

func TestContentRequestProcessor_ToolCalls(t *testing.T) {
	tests := []struct {
		name           string
		addPrefix      bool
		expectedPrefix string
	}{
		{
			name:           "with prefix enabled",
			addPrefix:      true,
			expectedPrefix: "For context: [test-agent] called tool `test_tool` with parameters: {\"arg\":\"value\"}",
		},
		{
			name:           "with prefix disabled",
			addPrefix:      false,
			expectedPrefix: "Tool `test_tool` called with parameters: {\"arg\":\"value\"}",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			processor := NewContentRequestProcessor(
				WithAddContextPrefix(tt.addPrefix),
			)

			testEvent := &event.Event{
				Author: "test-agent",
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								ToolCalls: []model.ToolCall{
									{
										Function: model.FunctionDefinitionParam{
											Name:      "test_tool",
											Arguments: []byte(`{"arg":"value"}`),
										},
									},
								},
							},
						},
					},
				},
			}

			convertedEvent := processor.convertForeignEvent(testEvent)

			assert.NotEqual(t, 0, len(convertedEvent.Response.Choices), "Expected converted event to have choices")

			actualContent := convertedEvent.Response.Choices[0].Message.Content
			assert.Equalf(t, tt.expectedPrefix, actualContent, "Expected content '%s', got '%s'", tt.expectedPrefix, actualContent)
		})
	}
}

func TestContentRequestProcessor_RearrangeAsyncFuncRespHist_DeduplicatesMergedResponses(t *testing.T) {
	processor := NewContentRequestProcessor()

	toolCallEvent := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{
							{
								ID:       "call_0",
								Function: model.FunctionDefinitionParam{Name: "calculator"},
							},
							{
								ID:       "call_1",
								Function: model.FunctionDefinitionParam{Name: "calculator"},
							},
						},
					},
				},
			},
		},
	}

	mergedToolResponse := event.Event{
		Author: "assistant",
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:    model.RoleTool,
						ToolID:  "call_0",
						Content: "result 0",
					},
				},
				{
					Message: model.Message{
						Role:    model.RoleTool,
						ToolID:  "call_1",
						Content: "result 1",
					},
				},
			},
		},
	}

	result := processor.rearrangeAsyncFuncRespHist([]event.Event{toolCallEvent, mergedToolResponse})

	if len(result) != 2 {
		t.Fatalf("expected 2 events (tool call + single response), got %d", len(result))
	}

	toolResultEvent := result[1]
	resultIDs := toolResultEvent.GetToolResultIDs()
	assert.ElementsMatch(t, []string{"call_0", "call_1"}, resultIDs,
		"tool result IDs should match the original tool calls once each")
	assert.Len(t, toolResultEvent.Response.Choices, 2,
		"tool response event should contain one choice per tool ID without duplication")
}

func TestContentRequestProcessor_ToolResponses(t *testing.T) {
	tests := []struct {
		name           string
		addPrefix      bool
		expectedPrefix string
	}{
		{
			name:           "with prefix enabled",
			addPrefix:      true,
			expectedPrefix: "For context: [test-agent] said: tool result",
		},
		{
			name:           "with prefix disabled",
			addPrefix:      false,
			expectedPrefix: "tool result",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			processor := NewContentRequestProcessor(
				WithAddContextPrefix(tt.addPrefix),
			)

			testEvent := &event.Event{
				Author: "test-agent",
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								ToolID:  "test_tool",
								Content: "tool result",
							},
						},
					},
				},
			}

			convertedEvent := processor.convertForeignEvent(testEvent)

			assert.NotEqual(t, 0, len(convertedEvent.Response.Choices), "Expected converted event to have choices")

			actualContent := convertedEvent.Response.Choices[0].Message.Content
			assert.Equalf(t, tt.expectedPrefix, actualContent, "Expected content '%s', got '%s'", tt.expectedPrefix, actualContent)
		})
	}
}

func TestContentRequestProcessor_WithAddSessionSummary_Option(t *testing.T) {
	p := NewContentRequestProcessor(WithAddSessionSummary(true))
	assert.True(t, p.AddSessionSummary)
}

func TestContentRequestProcessor_WithEventMessageProjector_Option(
	t *testing.T,
) {
	projector := func(
		_ *agent.Invocation,
		_ event.Event,
		msg model.Message,
	) model.Message {
		msg.Content = "projected"
		return msg
	}

	p := NewContentRequestProcessor(
		WithEventMessageProjector(projector),
	)
	assert.NotNil(t, p.EventMessageProjector)

	msg := p.EventMessageProjector(
		nil,
		event.Event{},
		model.NewUserMessage("hello"),
	)
	assert.Equal(t, "projected", msg.Content)
}

func TestContentRequestProcessor_InjectSystemContextMessage(t *testing.T) {
	tests := []struct {
		name             string
		existingMessages []model.Message
		summaryContent   string
		wantMessagesLen  int
		wantFirstContent string
	}{
		{
			name: "merges into existing non-empty system message",
			existingMessages: []model.Message{
				{Role: model.RoleSystem, Content: "You are a helpful assistant."},
				{Role: model.RoleUser, Content: "Hello"},
			},
			summaryContent:   "Previous conversation summary",
			wantMessagesLen:  2,
			wantFirstContent: "You are a helpful assistant.\n\nPrevious conversation summary",
		},
		{
			name: "merges into existing empty system message",
			existingMessages: []model.Message{
				{Role: model.RoleSystem, Content: ""},
				{Role: model.RoleUser, Content: "Hello"},
			},
			summaryContent:   "Previous conversation summary",
			wantMessagesLen:  2,
			wantFirstContent: "Previous conversation summary",
		},
		{
			name: "creates new system message when none exists",
			existingMessages: []model.Message{
				{Role: model.RoleUser, Content: "Hello"},
			},
			summaryContent:   "Previous conversation summary",
			wantMessagesLen:  2,
			wantFirstContent: "Previous conversation summary",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewContentRequestProcessor()
			req := &model.Request{Messages: tt.existingMessages}
			summaryMsg := model.Message{Role: model.RoleSystem, Content: tt.summaryContent}

			p.injectSystemContextMessage(req, summaryMsg)

			assert.Len(t, req.Messages, tt.wantMessagesLen)
			assert.Equal(t, tt.wantFirstContent, req.Messages[0].Content)
		})
	}
}

func TestContentRequestProcessor_InjectSystemContextMessage_NonSystemMessage(t *testing.T) {
	p := NewContentRequestProcessor()
	req := &model.Request{Messages: []model.Message{
		{Role: model.RoleUser, Content: "Hello"},
	}}
	userMsg := model.Message{Role: model.RoleUser, Content: "Not a system message"}

	p.injectSystemContextMessage(req, userMsg)

	// Non-system messages should be ignored.
	assert.Len(t, req.Messages, 1)
	assert.Equal(t, "Hello", req.Messages[0].Content)
}

func TestContentRequestProcessor_getSessionSummaryMessageWithTime(t *testing.T) {
	tests := []struct {
		name            string
		session         *session.Session
		includeContents string
		expectedMsg     *model.Message
		expectedTime    time.Time
	}{
		{
			name:            "nil session",
			session:         nil,
			includeContents: BranchFilterModePrefix,

			expectedMsg:  nil,
			expectedTime: time.Time{},
		},
		{
			name:            "nil summaries",
			session:         &session.Session{},
			includeContents: BranchFilterModePrefix,
			expectedMsg:     nil,
			expectedTime:    time.Time{},
		},
		{
			name: "empty summary",
			session: &session.Session{
				Summaries: map[string]*session.Summary{
					"test-filter": {
						Summary:   "",
						UpdatedAt: time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC),
					},
				},
			},
			includeContents: BranchFilterModePrefix,
			expectedMsg:     nil,
			expectedTime:    time.Time{},
		},
		{
			name: "valid summary with filtered content",
			session: &session.Session{
				Summaries: map[string]*session.Summary{
					"test-filter": {
						Summary:   "Test summary content",
						UpdatedAt: time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC),
					},
				},
			},
			includeContents: BranchFilterModePrefix,
			expectedMsg: &model.Message{
				Role:    model.RoleSystem,
				Content: NewContentRequestProcessor().formatSummary("Test summary content"),
			},
			expectedTime: time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC),
		},
		{
			name: "valid summary with all content",
			session: &session.Session{
				Summaries: map[string]*session.Summary{
					"": {
						Summary:   "Full session summary",
						UpdatedAt: time.Date(2023, 1, 1, 13, 0, 0, 0, time.UTC),
					},
					"test-filter": {
						Summary:   "Filtered summary",
						UpdatedAt: time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC),
					},
				},
			},
			includeContents: BranchFilterModeAll,
			expectedMsg: &model.Message{
				Role:    model.RoleSystem,
				Content: NewContentRequestProcessor().formatSummary("Full session summary"),
			},
			expectedTime: time.Date(2023, 1, 1, 13, 0, 0, 0, time.UTC),
		},
		{
			// Test prefix aggregation: when events have custom filterKeys like
			// "test-filter/user-messages" but invocation's eventFilterKey is "test-filter",
			// the processor should aggregate all summaries with matching prefix.
			name: "prefix aggregation with custom filterKeys",
			session: &session.Session{
				Summaries: map[string]*session.Summary{
					"test-filter/user-messages": {
						Summary:   "User messages summary",
						UpdatedAt: time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC),
					},
					"test-filter/tool-calls": {
						Summary:   "Tool calls summary",
						UpdatedAt: time.Date(2023, 1, 1, 14, 0, 0, 0, time.UTC),
					},
					"other-filter/misc": {
						Summary:   "Other summary (should not be included)",
						UpdatedAt: time.Date(2023, 1, 1, 15, 0, 0, 0, time.UTC),
					},
				},
			},
			includeContents: BranchFilterModePrefix,
			// The aggregated summary should contain both matching summaries.
			// Note: map iteration order is not guaranteed, so we check for non-nil
			// and verify the conservative prefix cutoff.
			expectedMsg: &model.Message{
				Role: model.RoleSystem,
				// Content will be checked separately due to non-deterministic order.
			},
			expectedTime: time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewContentRequestProcessor(WithBranchFilterMode(tt.includeContents))

			inv := agent.NewInvocation(
				agent.WithInvocationSession(tt.session),
				agent.WithInvocationEventFilterKey("test-filter"),
			)

			msg, updatedAt := p.getSessionSummaryMessage(inv)

			if tt.expectedMsg == nil {
				assert.Nil(t, msg)
			} else {
				assert.NotNil(t, msg)
				assert.Equal(t, tt.expectedMsg.Role, msg.Role)
				// For prefix aggregation test, check content contains expected parts.
				if tt.name == "prefix aggregation with custom filterKeys" {
					assert.Contains(t, msg.Content, "User messages summary")
					assert.Contains(t, msg.Content, "Tool calls summary")
					assert.NotContains(t, msg.Content, "Other summary")
				} else if tt.expectedMsg.Content != "" {
					assert.Equal(t, tt.expectedMsg.Content, msg.Content)
				}
			}
			assert.Equal(t, tt.expectedTime, updatedAt)
		})
	}
}

func TestContentRequestProcessor_getFilterIncrementalMessagesWithTime(t *testing.T) {
	baseTime := time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name             string
		session          *session.Session
		summaryUpdatedAt time.Time
		expectedCount    int
		expectedContent  []string
	}{
		{
			name:             "nil session",
			session:          nil,
			summaryUpdatedAt: baseTime,
			expectedCount:    0,
			expectedContent:  []string{},
		},
		{
			name: "no summaries, include all events",
			session: &session.Session{
				Events: []event.Event{
					{
						Author:    "user",
						Timestamp: baseTime.Add(-1 * time.Hour),
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										Role:    model.RoleUser,
										Content: "old message",
									},
								},
							},
						},
					},
					{
						Author:    "user",
						Timestamp: baseTime.Add(1 * time.Hour),
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										Role:    model.RoleUser,
										Content: "new message",
									},
								},
							},
						},
					},
					{
						Author:    "tool.call",
						Timestamp: baseTime.Add(1*time.Hour + time.Second),
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										Role: model.RoleAssistant,
										ToolCalls: []model.ToolCall{
											{
												ID: "call_123123",
												Function: model.FunctionDefinitionParam{
													Name:      "test_tool",
													Arguments: []byte(`{"arg":"value"}`),
												},
											},
										},
									},
								},
							},
						},
					},
					{
						Author:    "tool.err",
						Timestamp: baseTime.Add(1*time.Hour + 2*time.Second),
						Response: &model.Response{
							Object: model.ObjectTypeToolResponse,
							Choices: []model.Choice{
								{
									Message: model.Message{
										Role:   model.RoleTool,
										ToolID: "call_123123",
									},
								},
							},
							Error: &model.ResponseError{
								Message: "call err",
								Type:    model.ErrorTypeFlowError,
							},
						},
					},
				},
			},
			summaryUpdatedAt: time.Time{},
			expectedCount:    4,
			expectedContent:  []string{"old message", "new message", "", "type: flow_error, message: call err"},
		},
		{
			name: "with summary, include events after summary time",
			session: &session.Session{
				Summaries: map[string]*session.Summary{
					"test-filter": {
						Summary:   "Test summary",
						UpdatedAt: baseTime.Add(-2 * time.Hour), // Older than baseTime
					},
				},
				Events: []event.Event{
					{
						Author:    "user",
						Timestamp: baseTime.Add(-1 * time.Hour),
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										Role:    model.RoleUser,
										Content: "before summary",
									},
								},
							},
						},
					},
					{
						Author:    "user",
						Timestamp: baseTime.Add(1 * time.Hour),
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										Role:    model.RoleUser,
										Content: "after summary",
									},
								},
							},
						},
					},
				},
			},
			summaryUpdatedAt: baseTime,
			expectedCount:    1,
			expectedContent:  []string{"after summary"},
		},
		{
			name: "use provided summaryUpdatedAt over session summary",
			session: &session.Session{
				Summaries: map[string]*session.Summary{
					"test-filter": {
						Summary:   "Session summary",
						UpdatedAt: baseTime.Add(-2 * time.Hour), // Older than provided time
					},
				},
				Events: []event.Event{
					{
						Author:    "user",
						Timestamp: baseTime.Add(-1 * time.Hour),
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										Role:    model.RoleUser,
										Content: "between times",
									},
								},
							},
						},
					},
					{
						Author:    "user",
						Timestamp: baseTime.Add(1 * time.Hour),
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										Role:    model.RoleUser,
										Content: "after provided time",
									},
								},
							},
						},
					},
				},
			},
			summaryUpdatedAt: baseTime,
			expectedCount:    1,
			expectedContent:  []string{"after provided time"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewContentRequestProcessor()

			inv := agent.NewInvocation(
				agent.WithInvocationSession(tt.session),
				agent.WithInvocationEventFilterKey("test-filter"),
			)

			messages := p.getIncrementMessages(inv, tt.summaryUpdatedAt)

			assert.Len(t, messages, tt.expectedCount)

			for i, expectedContent := range tt.expectedContent {
				assert.Equal(t, expectedContent, messages[i].Content)
			}
		})
	}
}

func TestContentRequestProcessor_getIncrementMessages_ProjectsEvents(
	t *testing.T,
) {
	projector := func(
		_ *agent.Invocation,
		_ event.Event,
		msg model.Message,
	) model.Message {
		if msg.Role != model.RoleUser {
			return msg
		}
		msg.Content = "Projected: " + msg.Content
		return msg
	}

	p := NewContentRequestProcessor(
		WithEventMessageProjector(projector),
	)
	sess := &session.Session{
		Events: []event.Event{
			createTestEvent(
				"user",
				"hello",
				time.Now(),
			),
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationEventFilterKey("test-filter"),
	)

	messages := p.getIncrementMessages(inv, time.Time{})
	assert.Len(t, messages, 1)
	assert.Equal(t, "Projected: hello", messages[0].Content)
}

func TestContentRequestProcessor_getIncrementMessages_DropsReasoningOnlyAssistant(
	t *testing.T,
) {
	projector := func(
		_ *agent.Invocation,
		_ event.Event,
		msg model.Message,
	) model.Message {
		if msg.Role != model.RoleAssistant {
			return msg
		}
		msg.Content = ""
		msg.ReasoningContent = "reasoning without visible payload"
		return msg
	}

	p := NewContentRequestProcessor(
		WithEventMessageProjector(projector),
	)
	sess := &session.Session{
		Events: []event.Event{
			*event.NewResponseEvent(
				"invocation-id",
				"assistant",
				&model.Response{
					Choices: []model.Choice{{
						Message: model.Message{
							Role:    model.RoleAssistant,
							Content: "visible before projection",
						},
					}},
				},
			),
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationEventFilterKey("test-filter"),
	)

	messages := p.getIncrementMessages(inv, time.Time{})
	assert.Empty(t, messages)
}

func TestContentRequestProcessor_getCurrentInvocationMessages_ProjectsOnce(
	t *testing.T,
) {
	const (
		requestID    = "req-1"
		invocationID = "inv-1"
	)

	projector := func(
		_ *agent.Invocation,
		_ event.Event,
		msg model.Message,
	) model.Message {
		if msg.Role != model.RoleUser {
			return msg
		}
		msg.Content = "Projected: " + msg.Content
		return msg
	}

	evt := event.NewResponseEvent(
		invocationID,
		"user",
		&model.Response{
			Choices: []model.Choice{{
				Message: model.NewUserMessage("hello"),
			}},
		},
	)
	evt.RequestID = requestID
	evt.FilterKey = "test-filter"

	sess := &session.Session{
		Events: []event.Event{*evt},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationMessage(
			model.NewUserMessage("hello"),
		),
		agent.WithInvocationEventFilterKey("test-filter"),
	)
	inv.InvocationID = invocationID
	inv.RunOptions.RequestID = requestID

	p := NewContentRequestProcessor(
		WithEventMessageProjector(projector),
	)
	messages := p.getCurrentInvocationMessages(inv)

	assert.Len(t, messages, 1)
	assert.Equal(t, "Projected: hello", messages[0].Content)
}

func TestContentRequestProcessor_ProcessRequest_ProjectsInvocationMessage(
	t *testing.T,
) {
	projector := func(
		inv *agent.Invocation,
		_ event.Event,
		msg model.Message,
	) model.Message {
		if inv == nil || msg.Role != model.RoleUser {
			return msg
		}
		msg.Content = "Projected: " + msg.Content
		return msg
	}

	p := NewContentRequestProcessor(
		WithEventMessageProjector(projector),
	)
	inv := agent.NewInvocation(
		agent.WithInvocationMessage(
			model.NewUserMessage("hello"),
		),
	)
	req := &model.Request{}

	p.ProcessRequest(context.Background(), inv, req, nil)

	assert.Len(t, req.Messages, 1)
	assert.Equal(t, "Projected: hello", req.Messages[0].Content)
}

func TestContentRequestProcessor_ConcurrentSummariesAccess(t *testing.T) {
	// Test concurrent access to Summaries field to ensure thread safety.
	baseTime := time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC)

	// Create a session with initial summaries.
	sess := &session.Session{
		Summaries: map[string]*session.Summary{
			"test-filter": {
				Summary:   "Initial summary",
				UpdatedAt: baseTime,
			},
		},
	}

	// Create processor.
	p := NewContentRequestProcessor()

	// Test basic functionality first
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationEventFilterKey("test-filter"),
	)

	// Test single read
	msg, updatedAt := p.getSessionSummaryMessage(inv)
	assert.NotNil(t, msg, "Should get summary message")
	assert.Equal(t, NewContentRequestProcessor().formatSummary("Initial summary"), msg.Content)
	assert.Equal(t, baseTime, updatedAt)

	// Test single write
	sess.SummariesMu.Lock()
	sess.Summaries["test-filter"] = &session.Summary{
		Summary:   "Updated summary",
		UpdatedAt: baseTime.Add(time.Second),
	}
	sess.SummariesMu.Unlock()

	// Test read after write
	msg, updatedAt = p.getSessionSummaryMessage(inv)
	assert.NotNil(t, msg, "Should get updated summary message")
	assert.Equal(t, NewContentRequestProcessor().formatSummary("Updated summary"), msg.Content)
	assert.Equal(t, baseTime.Add(time.Second), updatedAt)

	// Test with minimal concurrency (2 goroutines only)
	var wg sync.WaitGroup
	results := make(chan bool, 4)

	// 2 readers
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			msg, _ := p.getSessionSummaryMessage(inv)
			results <- msg != nil
		}()
	}

	// 2 writers
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sess.SummariesMu.Lock()
			sess.Summaries["test-filter"] = &session.Summary{
				Summary:   "Concurrent summary",
				UpdatedAt: baseTime.Add(time.Duration(i) * time.Second),
			}
			sess.SummariesMu.Unlock()
			results <- true
		}(i)
	}

	// Wait with timeout
	done := make(chan bool)
	go func() {
		wg.Wait()
		close(results)
		done <- true
	}()

	select {
	case <-done:
		// Test completed successfully
	case <-time.After(5 * time.Second):
		t.Fatal("Test timed out - possible deadlock")
	}

	// Check results
	successCount := 0
	for result := range results {
		if result {
			successCount++
		}
	}

	assert.Equal(t, 4, successCount, "All operations should succeed")
}

func TestContentRequestProcessor_ConcurrentFilterIncrementalMessages(t *testing.T) {
	// Test concurrent access to getFilterIncrementalMessages.
	baseTime := time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC)

	// Create a session with summaries and events.
	sess := &session.Session{
		Summaries: map[string]*session.Summary{
			"test-filter": {
				Summary:   "Test summary",
				UpdatedAt: baseTime,
			},
		},
		Events: []event.Event{
			{
				Author:    "user",
				Timestamp: baseTime.Add(1 * time.Hour),
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								Role:    model.RoleUser,
								Content: "test message",
							},
						},
					},
				},
			},
		},
	}

	// Create processor.
	p := NewContentRequestProcessor()

	// Test basic functionality first
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationEventFilterKey("test-filter"),
	)

	// Test single call
	messages := p.getIncrementMessages(inv, time.Time{})
	assert.Len(t, messages, 1, "Should get one message")
	assert.Equal(t, "test message", messages[0].Content)

	// Test with minimal concurrency (2 goroutines only)
	var wg sync.WaitGroup
	results := make(chan int, 4)

	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			messages := p.getIncrementMessages(inv, time.Time{})
			results <- len(messages)
		}()
	}

	// Wait with timeout
	done := make(chan bool)
	go func() {
		wg.Wait()
		close(results)
		done <- true
	}()

	select {
	case <-done:
		// Test completed successfully
	case <-time.After(5 * time.Second):
		t.Fatal("Test timed out - possible deadlock")
	}

	// Check results
	totalMessages := 0
	for count := range results {
		totalMessages++
		assert.Equal(t, 1, count, "Each call should return 1 message")
	}

	assert.Equal(t, 2, totalMessages, "Should have 2 calls")
}

func TestSession_SummariesConcurrentAccess(t *testing.T) {
	// Test direct concurrent access to Session.Summaries.
	sess := &session.Session{
		Summaries: make(map[string]*session.Summary),
	}

	// Test basic functionality first
	sess.SummariesMu.Lock()
	sess.Summaries["test-key"] = &session.Summary{
		Summary:   "Test summary",
		UpdatedAt: time.Now(),
	}
	sess.SummariesMu.Unlock()

	// Test read
	sess.SummariesMu.RLock()
	summary := sess.Summaries["test-key"]
	sess.SummariesMu.RUnlock()
	assert.NotNil(t, summary, "Should get summary")
	assert.Equal(t, "Test summary", summary.Summary)

	// Test with minimal concurrency (2 goroutines only)
	var wg sync.WaitGroup
	results := make(chan bool, 4)

	// 2 readers
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sess.SummariesMu.RLock()
			summary := sess.Summaries["test-key"]
			sess.SummariesMu.RUnlock()
			results <- summary != nil
		}()
	}

	// 2 writers
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sess.SummariesMu.Lock()
			sess.Summaries["test-key"] = &session.Summary{
				Summary:   "Concurrent summary",
				UpdatedAt: time.Now(),
			}
			sess.SummariesMu.Unlock()
			results <- true
		}(i)
	}

	// Wait with timeout
	done := make(chan bool)
	go func() {
		wg.Wait()
		close(results)
		done <- true
	}()

	select {
	case <-done:
		// Test completed successfully
	case <-time.After(5 * time.Second):
		t.Fatal("Test timed out - possible deadlock")
	}

	// Check results
	successCount := 0
	for result := range results {
		if result {
			successCount++
		}
	}

	assert.Equal(t, 4, successCount, "All operations should succeed")

	// Verify final state is consistent.
	sess.SummariesMu.RLock()
	finalSummary := sess.Summaries["test-key"]
	sess.SummariesMu.RUnlock()
	assert.NotNil(t, finalSummary, "Final summary should exist")
}

func TestContentRequestProcessor_WithMaxHistoryRuns_Option(t *testing.T) {
	p := NewContentRequestProcessor(WithMaxHistoryRuns(5))
	assert.Equal(t, 5, p.MaxHistoryRuns)
}

func TestContentRequestProcessor_getFilterHistoryMessages(t *testing.T) {
	baseTime := time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name            string
		processor       *ContentRequestProcessor
		session         *session.Session
		expectedCount   int
		expectedContent []string
	}{
		{
			name:            "nil session",
			processor:       NewContentRequestProcessor(WithMaxHistoryRuns(3)),
			session:         nil,
			expectedCount:   0,
			expectedContent: []string{},
		},
		{
			name:      "no MaxHistoryRuns limit",
			processor: NewContentRequestProcessor(WithMaxHistoryRuns(0)),
			session: &session.Session{
				Events: []event.Event{
					createTestEvent("user", "message1", baseTime.Add(-2*time.Hour)),
					createTestEvent("user", "message2", baseTime.Add(-1*time.Hour)),
					createTestEvent("user", "message3", baseTime),
				},
			},
			expectedCount:   3,
			expectedContent: []string{"message1", "message2", "message3"},
		},
		{
			name:      "with MaxHistoryRuns limit",
			processor: NewContentRequestProcessor(WithMaxHistoryRuns(2)),
			session: &session.Session{
				Events: []event.Event{
					createTestEvent("user", "message1", baseTime.Add(-2*time.Hour)),
					createTestEvent("user", "message2", baseTime.Add(-1*time.Hour)),
					createTestEvent("user", "message3", baseTime),
				},
			},
			expectedCount:   2,
			expectedContent: []string{"message2", "message3"},
		},
		{
			name:      "MaxHistoryRuns greater than total messages",
			processor: NewContentRequestProcessor(WithMaxHistoryRuns(5)),
			session: &session.Session{
				Events: []event.Event{
					createTestEvent("user", "message1", baseTime.Add(-2*time.Hour)),
					createTestEvent("user", "message2", baseTime.Add(-1*time.Hour)),
				},
			},
			expectedCount:   2,
			expectedContent: []string{"message1", "message2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := agent.NewInvocation(
				agent.WithInvocationSession(tt.session),
				agent.WithInvocationEventFilterKey("test-filter"),
			)

			messages := tt.processor.getIncrementMessages(inv, time.Time{})

			assert.Equal(t, tt.expectedCount, len(messages))
			for i, expectedContent := range tt.expectedContent {
				assert.Equal(t, expectedContent, messages[i].Content)
			}
		})
	}
}

// TestContentRequestProcessor_MaxHistoryRuns_SkipsOrphanedToolResults verifies
// that when MaxHistoryRuns truncation would place an orphaned tool result
// (whose corresponding tool_use was truncated) at the start of the window,
// startIdx is advanced past it to avoid a 400 "unexpected tool_use_id" error.
func TestContentRequestProcessor_MaxHistoryRuns_SkipsOrphanedToolResults(t *testing.T) {
	baseTime := time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC)

	// Helper to create an assistant event with tool calls.
	createToolCallEvent := func(content string, ts time.Time, toolCallIDs ...string) event.Event {
		var toolCalls []model.ToolCall
		for _, id := range toolCallIDs {
			toolCalls = append(toolCalls, model.ToolCall{
				Type: "function",
				ID:   id,
				Function: model.FunctionDefinitionParam{
					Name: "test_func",
				},
			})
		}
		return event.Event{
			Author:    "test-agent",
			FilterKey: "test-filter",
			Timestamp: ts,
			Response: &model.Response{
				Choices: []model.Choice{
					{
						Message: model.Message{
							Role:      model.RoleAssistant,
							Content:   content,
							ToolCalls: toolCalls,
						},
					},
				},
			},
		}
	}

	// Helper to create a tool result event.
	createToolResultEvent := func(toolID, content string, ts time.Time) event.Event {
		return event.Event{
			Author:    "test-agent",
			FilterKey: "test-filter",
			Timestamp: ts,
			Response: &model.Response{
				Choices: []model.Choice{
					{
						Message: model.Message{
							Role:    model.RoleTool,
							ToolID:  toolID,
							Content: content,
						},
					},
				},
			},
		}
	}

	tests := []struct {
		name            string
		maxHistoryRuns  int
		events          []event.Event
		expectedCount   int
		expectedContent []string
		description     string
	}{
		{
			name:           "orphaned tool result is skipped",
			maxHistoryRuns: 2,
			// Messages produced: [assistant(tool_call:tc1), tool(tc1), user("msg")]
			// MaxHistoryRuns=2 → startIdx=1 → messages[1] is tool(tc1) whose
			// tool_use was truncated → advance startIdx to 2.
			// Result: [user("msg")]
			events: []event.Event{
				createToolCallEvent("calling tool", baseTime.Add(-3*time.Hour), "tc1"),
				createToolResultEvent("tc1", "tool result", baseTime.Add(-2*time.Hour)),
				createTestEvent("user", "msg", baseTime.Add(-1*time.Hour)),
			},
			expectedCount:   1,
			expectedContent: []string{"msg"},
			description:     "Single orphaned tool result should be skipped",
		},
		{
			name:           "multiple consecutive orphaned tool results are skipped",
			maxHistoryRuns: 2,
			// Messages: [assistant(tc1,tc2), tool(tc1), tool(tc2), user("msg1"), user("msg2")]
			// MaxHistoryRuns=2 → startIdx=3 → messages[3]=user, not a tool result.
			// Result: [user("msg1"), user("msg2")]
			events: []event.Event{
				createToolCallEvent("calling tools", baseTime.Add(-5*time.Hour), "tc1", "tc2"),
				createToolResultEvent("tc1", "result1", baseTime.Add(-4*time.Hour)),
				createToolResultEvent("tc2", "result2", baseTime.Add(-3*time.Hour)),
				createTestEvent("user", "msg1", baseTime.Add(-2*time.Hour)),
				createTestEvent("user", "msg2", baseTime.Add(-1*time.Hour)),
			},
			expectedCount:   2,
			expectedContent: []string{"msg1", "msg2"},
			description:     "Multiple orphaned tool results after truncation cutpoint should be skipped",
		},
		{
			name:           "orphaned results skipped when cutpoint lands on them",
			maxHistoryRuns: 3,
			// Messages: [assistant(tc1), tool(tc1), tool(tc2_from_same_assistant), user("a"), user("b"), user("c")]
			// Wait — tc2 wasn't in the truncated assistant message, so it won't be in truncatedToolIDs.
			// Let's use: [user("old"), assistant(tc1), tool(tc1), user("a"), user("b")]
			// MaxHistoryRuns=3 → startIdx=2 → messages[2]=tool(tc1) whose call was at idx=1, which IS truncated.
			// → advance to 3. Result: [user("a"), user("b")]
			events: []event.Event{
				createTestEvent("user", "old", baseTime.Add(-5*time.Hour)),
				createToolCallEvent("call", baseTime.Add(-4*time.Hour), "tc1"),
				createToolResultEvent("tc1", "result1", baseTime.Add(-3*time.Hour)),
				createTestEvent("user", "a", baseTime.Add(-2*time.Hour)),
				createTestEvent("user", "b", baseTime.Add(-1*time.Hour)),
			},
			expectedCount:   2,
			expectedContent: []string{"a", "b"},
			description:     "Orphaned tool result at cutpoint is skipped, non-tool messages kept",
		},
		{
			name:           "non-orphaned tool result is preserved",
			maxHistoryRuns: 3,
			// Messages: [assistant(tc1), tool(tc1), user("msg")]
			// MaxHistoryRuns=3 → no truncation needed (3 messages ≤ 3).
			// Result: [assistant(tc1), tool(tc1), user("msg")]
			events: []event.Event{
				createToolCallEvent("calling", baseTime.Add(-3*time.Hour), "tc1"),
				createToolResultEvent("tc1", "result", baseTime.Add(-2*time.Hour)),
				createTestEvent("user", "msg", baseTime.Add(-1*time.Hour)),
			},
			expectedCount:   3,
			expectedContent: []string{"calling", "result", "msg"},
			description:     "Tool result with its call within the window should be preserved",
		},
		{
			name:           "tool result not orphaned when call is in window",
			maxHistoryRuns: 3,
			// Messages: [user("old"), assistant(tc1), tool(tc1), user("msg")]
			// MaxHistoryRuns=3 → startIdx=1 → messages[1]=assistant(tc1), not a tool result.
			// Result: [assistant(tc1), tool(tc1), user("msg")]
			events: []event.Event{
				createTestEvent("user", "old", baseTime.Add(-4*time.Hour)),
				createToolCallEvent("calling", baseTime.Add(-3*time.Hour), "tc1"),
				createToolResultEvent("tc1", "result", baseTime.Add(-2*time.Hour)),
				createTestEvent("user", "msg", baseTime.Add(-1*time.Hour)),
			},
			expectedCount:   3,
			expectedContent: []string{"calling", "result", "msg"},
			description:     "Tool result should be preserved when its tool call is in the window",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			processor := NewContentRequestProcessor(
				WithMaxHistoryRuns(tt.maxHistoryRuns),
			)

			inv := agent.NewInvocation(
				agent.WithInvocationSession(&session.Session{
					Events: tt.events,
				}),
				agent.WithInvocationEventFilterKey("test-filter"),
			)

			messages := processor.getIncrementMessages(inv, time.Time{})

			assert.Equal(t, tt.expectedCount, len(messages), tt.description)
			for i, expectedContent := range tt.expectedContent {
				assert.Equal(t, expectedContent, messages[i].Content,
					"message[%d] content mismatch", i)
			}
		})
	}
}

func TestContentRequestProcessor_ProcessRequest_WithMaxHistoryRuns(t *testing.T) {
	baseTime := time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name          string
		processor     *ContentRequestProcessor
		session       *session.Session
		expectedCount int
	}{
		{
			name: "AddSessionSummary true - uses incremental messages",
			processor: NewContentRequestProcessor(
				WithAddSessionSummary(true),
				WithMaxHistoryRuns(2),
			),
			session: &session.Session{
				Events: []event.Event{
					createTestEvent("user", "message1", baseTime.Add(-2*time.Hour)),
					createTestEvent("user", "message2", baseTime.Add(-1*time.Hour)),
					createTestEvent("user", "message3", baseTime),
				},
				Summaries: map[string]*session.Summary{
					"test-filter": {
						Summary:   "Test summary",
						UpdatedAt: baseTime.Add(-3 * time.Hour), // Earlier than all events
					},
				},
			},
			expectedCount: 4, // Summary message + 3 events (incremental logic)
		},
		{
			name: "AddSessionSummary false - uses history messages with limit",
			processor: NewContentRequestProcessor(
				WithAddSessionSummary(false),
				WithMaxHistoryRuns(2),
			),
			session: &session.Session{
				Events: []event.Event{
					createTestEvent("user", "message1", baseTime.Add(-2*time.Hour)),
					createTestEvent("user", "message2", baseTime.Add(-1*time.Hour)),
					createTestEvent("user", "message3", baseTime),
				},
			},
			expectedCount: 2, // Limited by MaxHistoryRuns
		},
		{
			name: "AddSessionSummary false - no MaxHistoryRuns limit",
			processor: NewContentRequestProcessor(
				WithAddSessionSummary(false),
				WithMaxHistoryRuns(0),
			),
			session: &session.Session{
				Events: []event.Event{
					createTestEvent("user", "message1", baseTime.Add(-2*time.Hour)),
					createTestEvent("user", "message2", baseTime.Add(-1*time.Hour)),
					createTestEvent("user", "message3", baseTime),
				},
			},
			expectedCount: 3, // All events included (no limit)
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := agent.NewInvocation(
				agent.WithInvocationSession(tt.session),
				agent.WithInvocationEventFilterKey("test-filter"),
			)

			req := &model.Request{
				Messages: []model.Message{},
			}

			tt.processor.ProcessRequest(context.Background(), inv, req, nil)

			// Count all messages (including summary if any)
			messageCount := len(req.Messages)

			assert.Equal(t, tt.expectedCount, messageCount)
		})
	}
}

// Helper function to create test events
func createTestEvent(author, content string, timestamp time.Time) event.Event {
	return event.Event{
		Author:    author,
		Timestamp: timestamp,
		FilterKey: "test-filter", // Set filter key to match test expectations
		Response: &model.Response{
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:    model.RoleUser,
						Content: content,
					},
				},
			},
		},
	}
}

func TestIsEventEligibleForInclusion_SkipsSnapshotOnlyCompletion(t *testing.T) {
	evt := createTestEvent("graph", "snapshot", time.Now())
	evt.StateDelta = map[string][]byte{}
	graph.SetCompletionSnapshotOnlyInStateDelta(evt.StateDelta, true)

	assert.False(t, isEventEligibleForInclusion(evt))
}

// TestContentRequestProcessor_Integration_MaxHistoryRunsAndAddSessionSummary tests the interaction
// between MaxHistoryRuns and AddSessionSummary settings.
func TestContentRequestProcessor_Integration_MaxHistoryRunsAndAddSessionSummary(t *testing.T) {
	baseTime := time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name              string
		addSessionSummary bool
		maxHistoryRuns    int
		session           *session.Session
		expectedCount     int
		description       string
	}{
		{
			name:              "AddSessionSummary=true ignores MaxHistoryRuns",
			addSessionSummary: true,
			maxHistoryRuns:    2, // Should be ignored
			session: &session.Session{
				Events: []event.Event{
					createTestEvent("user", "message1", baseTime.Add(-2*time.Hour)),
					createTestEvent("user", "message2", baseTime.Add(-1*time.Hour)),
					createTestEvent("user", "message3", baseTime),
				},
			},
			expectedCount: 3, // All events included (incremental logic)
			description:   "When AddSessionSummary=true, MaxHistoryRuns should be ignored and all events included",
		},
		{
			name:              "AddSessionSummary=false with MaxHistoryRuns=0 includes all",
			addSessionSummary: false,
			maxHistoryRuns:    0,
			session: &session.Session{
				Events: []event.Event{
					createTestEvent("user", "message1", baseTime.Add(-2*time.Hour)),
					createTestEvent("user", "message2", baseTime.Add(-1*time.Hour)),
					createTestEvent("user", "message3", baseTime),
				},
			},
			expectedCount: 3, // All events included (no limit)
			description:   "When AddSessionSummary=false and MaxHistoryRuns=0, all events should be included",
		},
		{
			name:              "AddSessionSummary=false with MaxHistoryRuns=2 limits to 2",
			addSessionSummary: false,
			maxHistoryRuns:    2,
			session: &session.Session{
				Events: []event.Event{
					createTestEvent("user", "message1", baseTime.Add(-2*time.Hour)),
					createTestEvent("user", "message2", baseTime.Add(-1*time.Hour)),
					createTestEvent("user", "message3", baseTime),
				},
			},
			expectedCount: 2, // Limited to last 2 messages
			description:   "When AddSessionSummary=false and MaxHistoryRuns=2, only last 2 messages should be included",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			processor := NewContentRequestProcessor(
				WithAddSessionSummary(tt.addSessionSummary),
				WithMaxHistoryRuns(tt.maxHistoryRuns),
			)

			inv := agent.NewInvocation(
				agent.WithInvocationSession(tt.session),
				agent.WithInvocationEventFilterKey("test-filter"),
			)

			req := &model.Request{
				Messages: []model.Message{},
			}

			processor.ProcessRequest(context.Background(), inv, req, nil)

			// Count non-system messages (excluding summary if any)
			var messageCount int
			for _, msg := range req.Messages {
				if msg.Role != model.RoleSystem {
					messageCount++
				}
			}

			assert.Equal(t, tt.expectedCount, messageCount, tt.description)
		})
	}
}

func Test_toMap(t *testing.T) {
	type args struct {
		ids []string
	}
	tests := []struct {
		name string
		args args
		want map[string]bool
	}{
		{
			name: "empty slice",
			args: args{ids: []string{}},
			want: map[string]bool{},
		},
		{
			name: "single element",
			args: args{ids: []string{"a"}},
			want: map[string]bool{"a": true},
		},
		{
			name: "multiple unique elements",
			args: args{ids: []string{"a", "b", "c"}},
			want: map[string]bool{"a": true, "b": true, "c": true},
		},
		{
			name: "duplicate elements",
			args: args{ids: []string{"a", "a", "b"}},
			want: map[string]bool{"a": true, "b": true},
		},
		{
			name: "empty string element",
			args: args{ids: []string{"", "b"}},
			want: map[string]bool{"": true, "b": true},
		},
		{
			name: "nil slice",
			args: args{ids: nil},
			want: map[string]bool{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := toMap(tt.args.ids); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("toMap() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNewContentRequestProcessor(t *testing.T) {

	defaultWant := &ContentRequestProcessor{
		BranchFilterMode:                  "prefix",
		AddContextPrefix:                  true,
		PreserveSameBranch:                false,
		TimelineFilterMode:                "all",
		AddSessionSummary:                 false,
		MaxHistoryRuns:                    0,
		ToolTranscriptMode:                ToolTranscriptModeKeepAll,
		PreloadMemory:                     0, // Default to disable preloading.
		PreloadMemoryInjectionMode:        PreloadMemoryInjectionSystem,
		PreloadSessionRecallInjectionMode: PreloadSessionRecallInjectionSystem,
		PreloadSessionRecallSearchMode:    session.SearchModeHybrid,
		ContextCompactionConfig: ContextCompactionConfig{
			KeepRecentRequests:  DefaultContextCompactionKeepRecentRequests,
			ToolResultMaxTokens: DefaultContextCompactionToolResultMaxTokens,
			// Pass 2 is opt-in; see WithContextCompactionOversizedToolResultMaxTokens.
			OversizedToolResultMaxTokens: 0,
		},
	}

	tests := []struct {
		name string
		args []ContentOption
		want *ContentRequestProcessor
	}{

		{
			name: "no options",
			args: nil,
			want: defaultWant,
		},

		{
			name: "single option - AddContextPrefix false",
			args: []ContentOption{WithAddContextPrefix(false)},
			want: func() *ContentRequestProcessor {
				w := *defaultWant
				w.AddContextPrefix = false
				return &w
			}(),
		},

		{
			name: "multiple options",
			args: []ContentOption{
				WithAddContextPrefix(false),
				WithPreserveSameBranch(false),
				WithTimelineFilterMode(TimelineFilterCurrentRequest),
				WithBranchFilterMode("all"),
			},
			want: func() *ContentRequestProcessor {
				w := *defaultWant
				w.BranchFilterMode = "all"
				w.AddContextPrefix = false
				w.PreserveSameBranch = false
				w.TimelineFilterMode = TimelineFilterCurrentRequest
				return &w
			}(),
		},

		{
			name: "option override",
			args: []ContentOption{
				WithAddContextPrefix(true),
				WithAddContextPrefix(false),
				WithPreserveSameBranch(true),
				WithPreserveSameBranch(false),
			},
			want: func() *ContentRequestProcessor {
				w := *defaultWant
				w.AddContextPrefix = false
				w.PreserveSameBranch = false
				return &w
			}(),
		},

		{
			name: "empty options slice",
			args: []ContentOption{},
			want: defaultWant,
		},

		{
			name: "unhandled fields remain default",
			args: []ContentOption{
				WithBranchFilterMode("exact"),
			},
			want: func() *ContentRequestProcessor {
				w := *defaultWant
				w.BranchFilterMode = "exact"
				return &w
			}(),
		},
		{
			name: "oversized tool result limit option",
			args: []ContentOption{
				WithContextCompactionOversizedToolResultMaxTokens(64),
			},
			want: func() *ContentRequestProcessor {
				w := *defaultWant
				w.ContextCompactionConfig.OversizedToolResultMaxTokens = 64
				return &w
			}(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewContentRequestProcessor(tt.args...)

			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("NewContentRequestProcessor() = %v, want %v", got, tt.want)
			}

			assert.Equal(t, tt.want.BranchFilterMode, got.BranchFilterMode, "IncludeContentFilterMode mismatch")
			assert.Equal(t, tt.want.AddContextPrefix, got.AddContextPrefix,
				"AddContextPrefix mismatch")
			assert.Equal(t, tt.want.PreserveSameBranch,
				got.PreserveSameBranch,
				"PreserveSameBranch mismatch")
			assert.Equal(t, tt.want.TimelineFilterMode,
				got.TimelineFilterMode, "TimelineFilterMode mismatch")
			assert.Equal(t, tt.want.AddSessionSummary,
				got.AddSessionSummary, "AddSessionSummary mismatch")
			assert.Equal(t, tt.want.MaxHistoryRuns, got.MaxHistoryRuns,
				"MaxHistoryRuns mismatch")
		})
	}
}

func TestContentRequestProcessor_mergeUserMessages(t *testing.T) {
	tests := []struct {
		name     string
		messages []model.Message
		want     []model.Message
		desc     string
	}{
		{
			name:     "empty slice",
			messages: nil,
			want:     nil,
			desc:     "nil input should return nil",
		},
		{
			name: "single user message",
			messages: []model.Message{
				model.NewUserMessage("hello"),
			},
			want: []model.Message{
				model.NewUserMessage("hello"),
			},
			desc: "single message should be unchanged",
		},
		{
			name: "mixed roles unchanged",
			messages: []model.Message{
				model.NewUserMessage("hello"),
				model.NewAssistantMessage("hi"),
				model.NewUserMessage("there"),
			},
			want: []model.Message{
				model.NewUserMessage("hello"),
				model.NewAssistantMessage("hi"),
				model.NewUserMessage("there"),
			},
			desc: "non-context user and assistant messages stay as-is",
		},
		{
			name: "merge consecutive context users",
			messages: []model.Message{
				model.NewUserMessage(contextPrefix + " A"),
				model.NewUserMessage(contextPrefix + " B"),
				model.NewAssistantMessage("keep"),
			},
			want: []model.Message{
				model.NewUserMessage(
					contextPrefix + " A" + mergedUserSeparator +
						contextPrefix + " B",
				),
				model.NewAssistantMessage("keep"),
			},
			desc: "context user messages are merged into one",
		},
		{
			name: "merge context users with content parts",
			messages: []model.Message{
				{
					Role:    model.RoleUser,
					Content: contextPrefix + " A",
					ContentParts: []model.ContentPart{
						{
							Type: model.ContentTypeText,
							Text: func() *string {
								text := "part A"
								return &text
							}(),
						},
					},
				},
				{
					Role:    model.RoleUser,
					Content: contextPrefix + " B",
					ContentParts: []model.ContentPart{
						{
							Type: model.ContentTypeText,
							Text: func() *string {
								text := "part B"
								return &text
							}(),
						},
					},
				},
			},
			want: []model.Message{
				{
					Role: model.RoleUser,
					Content: contextPrefix + " A" +
						mergedUserSeparator +
						contextPrefix + " B",
					ContentParts: []model.ContentPart{
						{
							Type: model.ContentTypeText,
							Text: func() *string {
								text := "part A"
								return &text
							}(),
						},
						{
							Type: model.ContentTypeText,
							Text: func() *string {
								text := "part B"
								return &text
							}(),
						},
					},
				},
			},
			desc: "content parts from context users are merged",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &ContentRequestProcessor{
				AddContextPrefix: true,
			}
			got := p.mergeUserMessages(tt.messages)
			assert.Equal(t, tt.want, got, tt.desc)
		})
	}
}

func TestContentRequestProcessor_mergeUserMessages_NoPrefix(t *testing.T) {
	p := &ContentRequestProcessor{
		AddContextPrefix: false,
	}
	messages := []model.Message{
		model.NewUserMessage(contextPrefix + " one"),
		model.NewUserMessage(contextPrefix + " two"),
	}

	got := p.mergeUserMessages(messages)

	assert.Equal(t, messages, got,
		"when AddContextPrefix is false messages should be unchanged")
}

func TestContentRequestProcessor_mergeFunctionResponseEvents(t *testing.T) {
	type fields struct {
		IncludeContentFilterMode string
		AddContextPrefix         bool
		AddSessionSummary        bool
		MaxHistoryRuns           int
		PreserveSameBranch       bool
	}
	type args struct {
		functionResponseEvents []event.Event
	}
	tests := []struct {
		name   string
		fields fields
		args   args
		want   event.Event
	}{
		{
			name: "empty input",
			args: args{
				functionResponseEvents: []event.Event{},
			},
			want: event.Event{},
		},
		{
			name: "single event with valid choices",
			args: args{
				functionResponseEvents: []event.Event{
					{
						Author: "agent1",
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										ToolID:  "tool1",
										Content: "result1",
									},
								},
								{
									Message: model.Message{
										ToolID:  "tool2",
										Content: "result2",
									},
								},
							},
						},
					},
				},
			},
			want: event.Event{
				Author: "agent1",
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								ToolID:  "tool1",
								Content: "result1",
							},
						},
						{
							Message: model.Message{
								ToolID:  "tool2",
								Content: "result2",
							},
						},
					},
				},
			},
		},
		{
			name: "multiple events with valid choices",
			args: args{
				functionResponseEvents: []event.Event{
					{
						Author: "agent1",
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										ToolID:  "tool1",
										Content: "result1",
									},
								},
							},
						},
					},
					{
						Author: "agent2",
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										ToolID:  "tool2",
										Content: "result2",
									},
								},
							},
						},
					},
				},
			},
			want: event.Event{
				Author: "agent1",
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								ToolID:  "tool1",
								Content: "result1",
							},
						},
						{
							Message: model.Message{
								ToolID:  "tool2",
								Content: "result2",
							},
						},
					},
				},
			},
		},
		{
			name: "event with invalid choices",
			args: args{
				functionResponseEvents: []event.Event{
					{
						Author: "agent1",
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										ToolID: "tool1",
									},
								},
								{
									Message: model.Message{
										Content: "result2",
									},
								},
								{
									Message: model.Message{
										ToolID:  "tool3",
										Content: "result3",
									},
								},
							},
						},
					},
				},
			},
			want: event.Event{
				Author: "agent1",
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								ToolID:  "tool3",
								Content: "result3",
							},
						},
					},
				},
			},
		},
		{
			name: "multiple events with mixed choices",
			args: args{
				functionResponseEvents: []event.Event{
					{
						Author: "agent1",
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										ToolID: "tool1",
									},
								},
								{
									Message: model.Message{
										ToolID:  "tool2",
										Content: "result2",
									},
								},
							},
						},
					},
					{
						Author: "agent2",
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										ToolID:  "tool3",
										Content: "result3",
									},
								},
								{
									Message: model.Message{
										Content: "result4",
									},
								},
							},
						},
					},
				},
			},
			want: event.Event{
				Author: "agent1",
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								ToolID:  "tool2",
								Content: "result2",
							},
						},
						{
							Message: model.Message{
								ToolID:  "tool3",
								Content: "result3",
							},
						},
					},
				},
			},
		},
		{
			name: "first event has no choices",
			args: args{
				functionResponseEvents: []event.Event{
					{
						Author:   "agent1",
						Response: &model.Response{},
					},
					{
						Author: "agent2",
						Response: &model.Response{
							Choices: []model.Choice{
								{
									Message: model.Message{
										ToolID:  "tool1",
										Content: "result1",
									},
								},
							},
						},
					},
				},
			},
			want: event.Event{
				Author: "agent1",
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								ToolID:  "tool1",
								Content: "result1",
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &ContentRequestProcessor{
				BranchFilterMode:   tt.fields.IncludeContentFilterMode,
				AddContextPrefix:   tt.fields.AddContextPrefix,
				AddSessionSummary:  tt.fields.AddSessionSummary,
				MaxHistoryRuns:     tt.fields.MaxHistoryRuns,
				PreserveSameBranch: tt.fields.PreserveSameBranch,
			}
			if got := p.mergeFunctionResponseEvents(tt.args.functionResponseEvents); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("%q. mergeFunctionResponseEvents() = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestContentRequestProcessor_isOtherAgentReply(t *testing.T) {
	type fields struct {
		PreserveSameBranch bool
	}
	type args struct {
		currentAgentName string
		currentBranch    string
		evt              *event.Event
	}
	tests := []struct {
		name   string
		fields fields
		args   args
		want   bool
	}{

		{
			name: "nil event",
			fields: fields{
				PreserveSameBranch: true,
			},
			args: args{
				currentAgentName: "agent1",
				currentBranch:    "branch1",
				evt:              nil,
			},
			want: false,
		},

		{
			name: "empty agent name",
			fields: fields{
				PreserveSameBranch: true,
			},
			args: args{
				currentAgentName: "",
				currentBranch:    "branch1",
				evt: &event.Event{
					Author: "agent2",
					Branch: "branch2",
				},
			},
			want: false,
		},

		{
			name: "user event",
			fields: fields{
				PreserveSameBranch: true,
			},
			args: args{
				currentAgentName: "agent1",
				currentBranch:    "branch1",
				evt: &event.Event{
					Author: "user",
				},
			},
			want: false,
		},

		{
			name: "self agent event",
			fields: fields{
				PreserveSameBranch: true,
			},
			args: args{
				currentAgentName: "agent1",
				currentBranch:    "branch1",
				evt: &event.Event{
					Author: "agent1",
					Branch: "branch1",
				},
			},
			want: false,
		},

		{
			name: "same branch with preserve",
			fields: fields{
				PreserveSameBranch: true,
			},
			args: args{
				currentAgentName: "agent1",
				currentBranch:    "branch1",
				evt: &event.Event{
					Author: "agent2",
					Branch: "branch1",
				},
			},
			want: false,
		},

		{
			name: "child branch with preserve",
			fields: fields{
				PreserveSameBranch: true,
			},
			args: args{
				currentAgentName: "agent1",
				currentBranch:    "branch1",
				evt: &event.Event{
					Author: "agent2",
					Branch: "branch1/child",
				},
			},
			want: false,
		},

		{
			name: "parent branch with preserve",
			fields: fields{
				PreserveSameBranch: true,
			},
			args: args{
				currentAgentName: "agent1",
				currentBranch:    "branch1/child",
				evt: &event.Event{
					Author: "agent2",
					Branch: "branch1",
				},
			},
			want: false,
		},

		{
			name: "unrelated branch with preserve",
			fields: fields{
				PreserveSameBranch: true,
			},
			args: args{
				currentAgentName: "agent1",
				currentBranch:    "branch1",
				evt: &event.Event{
					Author: "agent2",
					Branch: "branch2",
				},
			},
			want: true,
		},

		{
			name: "same branch without preserve",
			fields: fields{
				PreserveSameBranch: false,
			},
			args: args{
				currentAgentName: "agent1",
				currentBranch:    "branch1",
				evt: &event.Event{
					Author: "agent2",
					Branch: "branch1",
				},
			},
			want: true,
		},

		{
			name: "empty branch",
			fields: fields{
				PreserveSameBranch: true,
			},
			args: args{
				currentAgentName: "agent1",
				currentBranch:    "",
				evt: &event.Event{
					Author: "agent2",
					Branch: "",
				},
			},
			want: true,
		},

		{
			name: "exact branch match",
			fields: fields{
				PreserveSameBranch: true,
			},
			args: args{
				currentAgentName: "agent1",
				currentBranch:    "branch1",
				evt: &event.Event{
					Author: "agent2",
					Branch: "branch1",
				},
			},
			want: false,
		},

		{
			name: "branch prefix match",
			fields: fields{
				PreserveSameBranch: true,
			},
			args: args{
				currentAgentName: "agent1",
				currentBranch:    "branch1",
				evt: &event.Event{
					Author: "agent2",
					Branch: "branch1/child",
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &ContentRequestProcessor{
				PreserveSameBranch: tt.fields.PreserveSameBranch,
			}
			if got := p.isOtherAgentReply(
				tt.args.currentAgentName,
				tt.args.currentBranch,
				tt.args.evt,
			); got != tt.want {
				t.Errorf("isOtherAgentReply() = %v, want %v", got, tt.want)
			}
		})
	}
}

func getSession(evts ...event.Event) *session.Session {
	return &session.Session{
		Events: evts,
	}
}

func createEvent(requestID, invocationID, filterKey, content string, timestamp time.Time, isPartial bool) event.Event {
	evt := event.Event{
		Author:       "assistant",
		RequestID:    requestID,
		InvocationID: invocationID,
		FilterKey:    filterKey,
		Timestamp:    timestamp,
		Version:      event.CurrentVersion,
		Response: &model.Response{
			IsPartial: false,
			Choices: []model.Choice{
				{
					Message: model.Message{
						Role:    model.RoleAssistant,
						Content: content,
					},
				},
			},
		},
	}
	if isPartial {
		evt.Response = &model.Response{
			IsPartial: true,
			Choices: []model.Choice{
				{
					Delta: model.Message{
						Role:    model.RoleAssistant,
						Content: content,
					},
				},
			},
		}
	}
	return evt
}

func TestContentRequestProcessor_IncludeContentsNoneSkipsHistory(t *testing.T) {
	p := NewContentRequestProcessor()

	sess := &session.Session{
		Events: []event.Event{
			{
				Author: "user",
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								Role:    model.RoleUser,
								Content: "old message",
							},
						},
					},
				},
			},
		},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationMessage(model.NewUserMessage("current")),
	)
	inv.RunOptions = agent.RunOptions{
		RuntimeState: map[string]any{
			"include_contents": "none",
		},
	}

	req := &model.Request{}
	p.ProcessRequest(context.Background(), inv, req, nil)

	if len(req.Messages) != 1 {
		t.Fatalf("expected only invocation message, got %d messages", len(req.Messages))
	}
	msg := req.Messages[0]
	if msg.Role != model.RoleUser || msg.Content != "current" {
		t.Fatalf("unexpected message: %+v", msg)
	}
}

func TestContentRequestProcessor_IncludeContentsNoneTruncatesOversizedToolResults(t *testing.T) {
	p := NewContentRequestProcessor(
		WithEnableContextCompaction(true),
		WithContextCompactionOversizedToolResultMaxTokens(32),
	)

	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			{
				Author:       "assistant",
				RequestID:    "req-1",
				InvocationID: "inv-1",
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								Role: model.RoleAssistant,
								ToolCalls: []model.ToolCall{
									{
										ID: "call-1",
										Function: model.FunctionDefinitionParam{
											Name:      "fetch",
											Arguments: []byte(`{}`),
										},
									},
								},
							},
						},
					},
				},
			},
			{
				Author:       "tool",
				RequestID:    "req-1",
				InvocationID: "inv-1",
				Response: &model.Response{
					Object: model.ObjectTypeToolResponse,
					Choices: []model.Choice{
						{
							Message: model.NewToolMessage(
								"call-1",
								"fetch",
								"HEAD-"+strings.Repeat("middle-", 400)+"-TAIL",
							),
						},
					},
				},
			},
		},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv-1"),
		agent.WithInvocationMessage(model.NewUserMessage("current")),
		agent.WithInvocationRunOptions(agent.RunOptions{
			RequestID: "req-1",
			RuntimeState: map[string]any{
				"include_contents": "none",
			},
		}),
	)

	req := &model.Request{}
	p.ProcessRequest(context.Background(), inv, req, nil)

	require.Len(t, req.Messages, 3)
	require.Equal(t, model.RoleTool, req.Messages[2].Role)
	require.Contains(t, req.Messages[2].Content, "[... ")
	require.True(t, strings.HasPrefix(req.Messages[2].Content, "HEAD-"))
	require.True(t, strings.HasSuffix(req.Messages[2].Content, "-TAIL"))
}

// TestContentRequestProcessor_IncludeContentsNoneRequiresEnabledForOversizedTruncation
// asserts that the include_contents=none path leaves oversized tool results
// untouched when EnableContextCompaction is false, even if a positive
// OversizedToolResultMaxTokens threshold is configured.
func TestContentRequestProcessor_IncludeContentsNoneRequiresEnabledForOversizedTruncation(t *testing.T) {
	p := NewContentRequestProcessor(
		WithContextCompactionOversizedToolResultMaxTokens(32),
	)

	original := "HEAD-" + strings.Repeat("middle-", 400) + "-TAIL"
	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			{
				Author:       "assistant",
				RequestID:    "req-1",
				InvocationID: "inv-1",
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								Role: model.RoleAssistant,
								ToolCalls: []model.ToolCall{
									{
										ID: "call-1",
										Function: model.FunctionDefinitionParam{
											Name:      "fetch",
											Arguments: []byte(`{}`),
										},
									},
								},
							},
						},
					},
				},
			},
			{
				Author:       "tool",
				RequestID:    "req-1",
				InvocationID: "inv-1",
				Response: &model.Response{
					Object: model.ObjectTypeToolResponse,
					Choices: []model.Choice{
						{
							Message: model.NewToolMessage("call-1", "fetch", original),
						},
					},
				},
			},
		},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv-1"),
		agent.WithInvocationMessage(model.NewUserMessage("current")),
		agent.WithInvocationRunOptions(agent.RunOptions{
			RequestID: "req-1",
			RuntimeState: map[string]any{
				"include_contents": "none",
			},
		}),
	)

	req := &model.Request{}
	p.ProcessRequest(context.Background(), inv, req, nil)

	require.Len(t, req.Messages, 3)
	require.Equal(t, model.RoleTool, req.Messages[2].Role)
	require.Equal(t, original, req.Messages[2].Content)
	require.NotContains(t, req.Messages[2].Content, "[... ")
}

func TestContentRequestProcessor_getFilterIncrementMessages(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)

	sess := getSession(
		// invalid content
		createEvent("test-request-id", "test-invocation-id", "test-filter", "message1", baseTime.Add(time.Second), true),
		// different requestID and invocationID
		createEvent("test-request-id-2", "test-invocation-id-4", "test-filter", "message2", baseTime.Add(time.Second), false),
		createEvent("test-request-id-3", "test-invocation-id-5", "test-filter/a", "message3", baseTime.Add(time.Second), false),
		createEvent("test-request-id-4", "test-invocation-id-6", "test-filter-a", "message4", baseTime.Add(time.Second), false),
		createEvent("test-request-id-2", "test-invocation-id-4", "test-filter", "message5", baseTime.Add(-10*time.Second), false),
		createEvent("test-request-id-3", "test-invocation-id-5", "test-filter/a", "message6", baseTime.Add(-10*time.Second), false),
		createEvent("test-request-id-4", "test-invocation-id-6", "test-filter-a", "message7", baseTime.Add(-10*time.Second), false),

		// same requestID and different invocationID
		createEvent("test-request-id", "test-invocation-id-1", "test-filter", "message8", baseTime.Add(time.Second), false),
		createEvent("test-request-id", "test-invocation-id-2", "test-filter/a", "message9", baseTime.Add(time.Second), false),
		createEvent("test-request-id", "test-invocation-id-3", "test-filter-a", "message10", baseTime.Add(time.Second), false),
		createEvent("test-request-id", "test-invocation-id-1", "test-filter", "message11", baseTime.Add(-10*time.Second), false),
		createEvent("test-request-id", "test-invocation-id-2", "test-filter/a", "message12", baseTime.Add(-10*time.Second), false),
		createEvent("test-request-id", "test-invocation-id-3", "test-filter-a", "message13", baseTime.Add(-10*time.Second), false),

		// same requestID and invocationID
		createEvent("test-request-id", "test-invocation-id", "test-filter", "message14", baseTime.Add(time.Second), false),
		createEvent("test-request-id", "test-invocation-id", "test-filter/a", "message15", baseTime.Add(time.Second), false),
		createEvent("test-request-id", "test-invocation-id", "test-filter-a", "message16", baseTime.Add(time.Second), false),
		createEvent("test-request-id", "test-invocation-id", "test-filter", "message17", baseTime.Add(-10*time.Second), false),
		createEvent("test-request-id", "test-invocation-id", "test-filter/a", "message18", baseTime.Add(-10*time.Second), false),
		createEvent("test-request-id", "test-invocation-id", "test-filter-a", "message19", baseTime.Add(-10*time.Second), false),
	)
	inv := agent.NewInvocation(
		agent.WithInvocationEventFilterKey("test-filter"),
		agent.WithInvocationSession(sess),
		agent.WithInvocationRunOptions(agent.RunOptions{
			RequestID: "test-request-id",
		}),
	)
	inv.InvocationID = "test-invocation-id"

	tests := []struct {
		name               string
		summaryUpdatedAt   time.Time
		expectedCount      int
		expectedContent    []string
		timelineFilterMode string
		branchFilterMode   string
	}{
		{
			name:             "BranchFilterModeAll and TimelineFilterAll and zero time",
			expectedCount:    18,
			summaryUpdatedAt: time.Time{},
			expectedContent: []string{
				"message2", "message3", "message4", "message5", "message6", "message7",
				"message8", "message9", "message10", "message11", "message12", "message13",
				"message14", "message15", "message16", "message17", "message18", "message19",
			},
			branchFilterMode:   BranchFilterModeAll,
			timelineFilterMode: TimelineFilterAll,
		},
		{
			name:             "BranchFilterPrefix and TimelineFilterAll and zero time",
			expectedCount:    12,
			summaryUpdatedAt: time.Time{},
			expectedContent: []string{
				"message2", "message3", "message5", "message6",
				"message8", "message9", "message11", "message12",
				"message14", "message15", "message17", "message18",
			},
			branchFilterMode:   BranchFilterModePrefix,
			timelineFilterMode: TimelineFilterAll,
		},
		{
			name:             "BranchFilterModeExact and TimelineFilterAll and zero time",
			expectedCount:    6,
			summaryUpdatedAt: time.Time{},
			expectedContent: []string{
				"message2", "message5",
				"message8", "message11",
				"message14", "message17",
			},
			branchFilterMode:   BranchFilterModeExact,
			timelineFilterMode: TimelineFilterAll,
		},
		{
			name:             "BranchFilterModeAll and TimelineFilterCurrentRequest and zero time",
			expectedCount:    12,
			summaryUpdatedAt: time.Time{},
			expectedContent: []string{
				"message8", "message9", "message10", "message11", "message12", "message13",
				"message14", "message15", "message16", "message17", "message18", "message19",
			},
			branchFilterMode:   BranchFilterModeAll,
			timelineFilterMode: TimelineFilterCurrentRequest,
		},
		{
			name:             "BranchFilterModeAll and TimelineFilterCurrentInvocation and zero time",
			expectedCount:    6,
			summaryUpdatedAt: time.Time{},
			expectedContent: []string{
				"message14", "message15", "message16", "message17", "message18", "message19",
			},
			branchFilterMode:   BranchFilterModeAll,
			timelineFilterMode: TimelineFilterCurrentInvocation,
		},
		{
			name:             "BranchFilterModeAll and TimelineFilterAll and has time",
			summaryUpdatedAt: baseTime,
			expectedCount:    9,
			expectedContent: []string{
				"message2", "message3", "message4",
				"message8", "message9", "message10",
				"message14", "message15", "message16",
			},
			branchFilterMode:   BranchFilterModeAll,
			timelineFilterMode: TimelineFilterAll,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewContentRequestProcessor(
				WithBranchFilterMode(tt.branchFilterMode),
				WithTimelineFilterMode(tt.timelineFilterMode),
			)

			messages := p.getIncrementMessages(inv, tt.summaryUpdatedAt)

			assert.Len(t, messages, tt.expectedCount)

			for i, expectedContent := range tt.expectedContent {
				assert.Equal(t, expectedContent, messages[i].Content)
			}
		})
	}
}

func TestContentRequestProcessor_getIncrementMessages_ForceCleanPreservesScopedCurrentTimeline(
	t *testing.T,
) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	shellPayload := strings.Repeat("shell-output-", 200)

	toolCallID := func(invocationID string) string {
		return "tool-call-" + invocationID
	}
	makeShellToolCallEvent := func(requestID, invocationID string) event.Event {
		return event.Event{
			Author:       "test-agent",
			RequestID:    requestID,
			InvocationID: invocationID,
			FilterKey:    "test-filter",
			Timestamp:    baseTime,
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{{
							ID: toolCallID(invocationID),
							Function: model.FunctionDefinitionParam{
								Name:      "shell",
								Arguments: []byte(`{}`),
							},
						}},
					},
				}},
			},
		}
	}
	makeShellToolResultEvent := func(requestID, invocationID string) event.Event {
		return event.Event{
			Author:       "test-agent",
			RequestID:    requestID,
			InvocationID: invocationID,
			FilterKey:    "test-filter",
			Timestamp:    baseTime.Add(time.Second),
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done:   true,
				Object: model.ObjectTypeToolResponse,
				Choices: []model.Choice{{
					Message: model.NewToolMessage(
						toolCallID(invocationID),
						"shell",
						shellPayload,
					),
				}},
			},
		}
	}

	tests := []struct {
		name               string
		timelineFilterMode string
		requestID          string
		invocationID       string
	}{
		{
			name:               "TimelineFilterCurrentRequest",
			timelineFilterMode: TimelineFilterCurrentRequest,
			requestID:          "req-current",
			invocationID:       "inv-current",
		},
		{
			name:               "TimelineFilterCurrentInvocation",
			timelineFilterMode: TimelineFilterCurrentInvocation,
			requestID:          "req-shared",
			invocationID:       "inv-current",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sess := getSession(
				makeShellToolCallEvent(tt.requestID, tt.invocationID),
				makeShellToolResultEvent(tt.requestID, tt.invocationID),
				makeShellToolCallEvent("req-other", "inv-other"),
				makeShellToolResultEvent("req-other", "inv-other"),
				makeShellToolCallEvent("req-shared", "inv-other"),
				makeShellToolResultEvent("req-shared", "inv-other"),
			)

			inv := agent.NewInvocation(
				agent.WithInvocationEventFilterKey("test-filter"),
				agent.WithInvocationSession(sess),
				agent.WithInvocationID(tt.invocationID),
				agent.WithInvocationRunOptions(agent.RunOptions{
					RequestID: tt.requestID,
				}),
			)
			inv.AgentName = "test-agent"

			p := NewContentRequestProcessor(
				WithBranchFilterMode(BranchFilterModeAll),
				WithTimelineFilterMode(tt.timelineFilterMode),
				WithEnableContextCompaction(true),
				WithContextCompactionForceCleanToolNames("shell"),
			)

			messages := p.getIncrementMessages(inv, time.Time{})
			require.Len(t, messages, 2)
			require.Len(t, messages[0].ToolCalls, 1)
			require.Equal(t, "shell", messages[0].ToolCalls[0].Function.Name)
			require.Equal(t, model.RoleTool, messages[1].Role)
			require.Equal(t, messages[0].ToolCalls[0].ID, messages[1].ToolID)
			require.Equal(t, "shell", messages[1].ToolName)
			require.Equal(t, shellPayload, messages[1].Content)
		})
	}
}

func TestContentRequestProcessor_getIncrementMessages_DoesNotInferMissingToolName(
	t *testing.T,
) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	reusedToolID := "tool-call-reused"
	toolCallEvent := func(filterKey, toolName string, ts time.Time) event.Event {
		return event.Event{
			Author:       "test-agent",
			RequestID:    "req-current",
			InvocationID: "inv-current",
			FilterKey:    filterKey,
			Timestamp:    ts,
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{{
							ID: reusedToolID,
							Function: model.FunctionDefinitionParam{
								Name:      toolName,
								Arguments: []byte(`{}`),
							},
						}},
					},
				}},
			},
		}
	}
	toolResultEvent := event.Event{
		Author:       "test-agent",
		RequestID:    "req-current",
		InvocationID: "inv-current",
		FilterKey:    "wanted",
		Timestamp:    baseTime.Add(2 * time.Second),
		Version:      event.CurrentVersion,
		Response: &model.Response{
			Done:   true,
			Object: model.ObjectTypeToolResponse,
			Choices: []model.Choice{{
				Message: model.NewToolMessage(
					reusedToolID,
					"",
					strings.Repeat("shell-output-", 200),
				),
			}},
		},
	}
	sess := getSession(
		// This out-of-branch pending call reuses the same ToolID. The
		// compaction layer should not infer either name for a nameless
		// historical tool result.
		toolCallEvent("other", "session_load", baseTime),
		toolCallEvent("wanted", "shell", baseTime.Add(time.Second)),
		toolResultEvent,
	)
	inv := agent.NewInvocation(
		agent.WithInvocationEventFilterKey("wanted"),
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv-current"),
		agent.WithInvocationRunOptions(agent.RunOptions{
			RequestID: "req-current",
		}),
	)
	inv.AgentName = "test-agent"
	p := NewContentRequestProcessor(
		WithBranchFilterMode(BranchFilterModeExact),
		WithTimelineFilterMode(TimelineFilterCurrentRequest),
		WithEnableContextCompaction(true),
		WithContextCompactionForceCleanToolNames("shell"),
	)

	messages := p.getIncrementMessages(inv, time.Time{})

	require.Len(t, messages, 2)
	require.Len(t, messages[0].ToolCalls, 1)
	require.Equal(t, "shell", messages[0].ToolCalls[0].Function.Name)
	require.Equal(t, model.RoleTool, messages[1].Role)
	require.Equal(t, reusedToolID, messages[1].ToolID)
	require.Empty(t, messages[1].ToolName)
	require.NotEqual(t, policyToolResultPlaceholder, messages[1].Content)
}

func TestContentRequestProcessor_shouldIncludeEvent(t *testing.T) {
	baseTime := time.Now()
	sinceTime := baseTime.Add(-time.Hour)

	tests := []struct {
		name                string
		setup               func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time)
		expected            bool
		isInvocationMessage bool
	}{
		{
			name: "nil response",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{}
				inv := &agent.Invocation{}
				return p, evt, inv, "", true, baseTime
			},
			expected: false,
		},
		{
			name: "is partial event",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{
					RequestID:    "123",
					InvocationID: "123",
					Version:      event.CurrentVersion,
					Response: &model.Response{
						IsPartial: true,
						Choices: []model.Choice{
							{
								Delta: model.Message{
									Content: "test-content",
								},
							},
						},
					},
				}
				inv := &agent.Invocation{InvocationID: "123", RunOptions: agent.RunOptions{RequestID: "123"}}
				return p, evt, inv, "", true, baseTime
			},
			expected: false,
		},
		{
			name: "invalid content",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{
					RequestID:    "123",
					InvocationID: "123",
					Version:      event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{
								Message: model.Message{
									Content: "",
								},
							},
						},
					},
				}
				inv := &agent.Invocation{InvocationID: "123", RunOptions: agent.RunOptions{RequestID: "123"}}
				return p, evt, inv, "", true, baseTime
			},
			expected: false,
		},
		{
			name: "timestamp before since when not zero time, same invocation excluded",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{
					RequestID:    "123",
					InvocationID: "123",
					Version:      event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{
								Message: model.Message{
									Content: "content",
								},
							},
						},
					},
					Timestamp: sinceTime.Add(-time.Hour),
				}
				inv := &agent.Invocation{InvocationID: "123", RunOptions: agent.RunOptions{RequestID: "123"}}
				return p, evt, inv, "", false, sinceTime
			},
			expected: false,
		},
		{
			name: "timestamp equal legacy cutoff included conservatively",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{
					RequestID:    "123",
					InvocationID: "123",
					Version:      event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{
								Message: model.Message{
									Content: "content",
								},
							},
						},
					},
					Timestamp: sinceTime,
				}
				inv := &agent.Invocation{InvocationID: "123", RunOptions: agent.RunOptions{RequestID: "123"}}
				return p, evt, inv, "", false, sinceTime
			},
			expected: true,
		},
		{
			name: "timestamp before since when not zero time, different invocation excluded",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{
					RequestID:    "123",
					InvocationID: "other-inv",
					Version:      event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{
								Message: model.Message{
									Content: "content",
								},
							},
						},
					},
					Timestamp: sinceTime.Add(-time.Hour),
				}
				inv := &agent.Invocation{InvocationID: "123", RunOptions: agent.RunOptions{RequestID: "123"}}
				return p, evt, inv, "", false, sinceTime
			},
			expected: false,
		},
		{
			name: "TimelineFilterCurrentRequest with different request ID",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					TimelineFilterMode: TimelineFilterCurrentRequest,
				}
				evt := event.Event{
					RequestID: "req1",
					Version:   event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{
								Message: model.Message{
									Content: "content",
								},
							},
						},
					},
					Timestamp: baseTime,
				}
				inv := &agent.Invocation{
					RunOptions: agent.RunOptions{RequestID: "req2"},
				}
				return p, evt, inv, "", true, baseTime
			},
			expected: false,
		},
		{
			name: "TimelineFilterCurrentRequest with same request ID",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					TimelineFilterMode: TimelineFilterCurrentRequest,
				}
				evt := event.Event{
					Version: event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{
								Message: model.Message{
									Content: "content",
								},
							},
						},
					},
					Timestamp: baseTime,
					RequestID: "req1",
				}
				inv := &agent.Invocation{
					RunOptions: agent.RunOptions{RequestID: "req1"},
				}
				return p, evt, inv, "", true, baseTime
			},
			expected: true,
		},
		{
			name: "TimelineFilterCurrentRequest with same request ID",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					TimelineFilterMode: TimelineFilterCurrentRequest,
				}
				evt := event.Event{
					Version: event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{
								Message: model.Message{
									Role:    model.RoleUser,
									Content: "content",
								},
							},
						},
					},
					Timestamp:    baseTime,
					RequestID:    "req1",
					InvocationID: "inv1",
				}
				inv := &agent.Invocation{
					InvocationID: "inv1",
					RunOptions:   agent.RunOptions{RequestID: "req1"},
					Message: model.Message{
						Role:    model.RoleUser,
						Content: "content",
					},
				}
				return p, evt, inv, "", true, baseTime
			},
			expected:            true,
			isInvocationMessage: true,
		},
		{
			name: "TimelineFilterCurrentInvocation with same invocation ID",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					TimelineFilterMode: TimelineFilterCurrentInvocation,
				}
				evt := event.Event{
					Version: event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{
								Message: model.Message{
									Content: "content",
								},
							},
						},
					},
					Timestamp:    baseTime,
					InvocationID: "inv1",
				}
				inv := &agent.Invocation{
					InvocationID: "inv1",
				}
				return p, evt, inv, "", true, baseTime
			},
			expected: true,
		},
		{
			name: "TimelineFilterCurrentInvocation with different invocation ID and non-user message",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					TimelineFilterMode: TimelineFilterCurrentInvocation,
				}
				evt := event.Event{
					Version: event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{
								Message: model.Message{
									Content: "content",
								},
							},
						},
					},
					Timestamp:    baseTime,
					InvocationID: "inv1",
				}
				inv := &agent.Invocation{
					InvocationID: "inv2",
				}
				return p, evt, inv, "", true, baseTime
			},
			expected: false,
		},
		{
			name: "TimelineFilterCurrentInvocation with different invocation ID, user message, but different request ID",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					TimelineFilterMode: TimelineFilterCurrentInvocation,
				}
				evt := event.Event{
					Version: event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{Content: "test content", Role: model.RoleUser}},
						},
					},
					Timestamp:    baseTime,
					InvocationID: "inv1",
					RequestID:    "req1",
				}
				inv := &agent.Invocation{
					InvocationID: "inv2",
					Message:      model.Message{Content: "test content"},
					RunOptions:   agent.RunOptions{RequestID: "req2"},
				}
				return p, evt, inv, "", true, baseTime
			},
			expected: false,
		},
		{
			name: "TimelineFilterCurrentInvocation with different invocation ID, user message, but different content",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					TimelineFilterMode: TimelineFilterCurrentInvocation,
				}
				evt := event.Event{
					Version: event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{Content: "content1", Role: model.RoleUser}},
						},
					},
					Timestamp:    baseTime,
					InvocationID: "inv1",
					RequestID:    "req1",
				}
				inv := &agent.Invocation{
					InvocationID: "inv2",
					Message:      model.Message{Content: "content2"},
					RunOptions:   agent.RunOptions{RequestID: "req1"},
				}
				return p, evt, inv, "", true, baseTime
			},
			expected: false,
		},
		{
			name: "TimelineFilterCurrentInvocation with different invocation ID, user message, matching request ID and content",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					TimelineFilterMode: TimelineFilterCurrentInvocation,
				}
				evt := event.Event{
					Version: event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{Content: "test content", Role: model.RoleUser}},
						},
					},
					Timestamp:    baseTime,
					InvocationID: "inv1",
					RequestID:    "req1",
				}
				inv := &agent.Invocation{
					InvocationID: "inv2",
					Message:      model.Message{Content: "test content"},
					RunOptions:   agent.RunOptions{RequestID: "req1"},
				}
				return p, evt, inv, "", true, baseTime
			},
			expected:            true,
			isInvocationMessage: true,
		},
		{
			name: "BranchFilterModeExact with different filter key",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					BranchFilterMode: BranchFilterModeExact,
				}
				evt := event.Event{
					Version: event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{Content: "test content"}},
						},
					},
					Timestamp: baseTime,
					FilterKey: "filter1",
				}
				inv := &agent.Invocation{}
				return p, evt, inv, "filter2", true, baseTime
			},
			expected: false,
		},
		{
			name: "BranchFilterModeExact with same filter key",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					BranchFilterMode: BranchFilterModeExact,
				}
				evt := event.Event{
					Version: event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{Content: "test content"}},
						},
					},
					Timestamp: baseTime,
					FilterKey: "filter1",
				}
				inv := &agent.Invocation{}
				return p, evt, inv, "filter1", true, baseTime
			},
			expected: true,
		},
		{
			name: "BranchFilterModePrefix with non-matching filter",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					BranchFilterMode: BranchFilterModePrefix,
				}
				evt := event.Event{
					Version:   event.CurrentVersion,
					FilterKey: "filter1",
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{Content: "test content"}},
						},
					},
					Timestamp: baseTime,
				}
				inv := &agent.Invocation{}
				return p, evt, inv, "filter", true, baseTime
			},
			expected: false,
		},
		{
			name: "BranchFilterModePrefix with matching filter",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					BranchFilterMode: BranchFilterModePrefix,
				}
				evt := event.Event{
					Version:   event.CurrentVersion,
					FilterKey: "filter/a",
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{Content: "test content"}},
						},
					},
					Timestamp: baseTime,
				}
				inv := &agent.Invocation{}
				return p, evt, inv, "filter", true, baseTime
			},
			expected: true,
		},
		{
			name: "BranchFilterModeSubtree excludes ancestor filter key",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					BranchFilterMode: BranchFilterModeSubtree,
				}
				evt := event.Event{
					Version:   event.CurrentVersion,
					FilterKey: "filter",
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{Content: "test content"}},
						},
					},
					Timestamp: baseTime,
				}
				inv := &agent.Invocation{}
				return p, evt, inv, "filter/a", true, baseTime
			},
			expected: false,
		},
		{
			name: "BranchFilterModeSubtree includes descendants",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					BranchFilterMode: BranchFilterModeSubtree,
				}
				evt := event.Event{
					Version:   event.CurrentVersion,
					FilterKey: "filter/a",
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{Content: "test content"}},
						},
					},
					Timestamp: baseTime,
				}
				inv := &agent.Invocation{}
				return p, evt, inv, "filter", true, baseTime
			},
			expected: true,
		},
		{
			name: "BranchFilterModeSubtree excludes siblings",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					BranchFilterMode: BranchFilterModeSubtree,
				}
				evt := event.Event{
					Version:   event.CurrentVersion,
					FilterKey: "filter/b",
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{Content: "test content"}},
						},
					},
					Timestamp: baseTime,
				}
				inv := &agent.Invocation{}
				return p, evt, inv, "filter/a", true, baseTime
			},
			expected: false,
		},
		{
			name: "all conditions satisfied",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{
					TimelineFilterMode: TimelineFilterCurrentRequest,
					BranchFilterMode:   BranchFilterModeExact,
				}
				evt := event.Event{
					Version: event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{Content: "test content"}},
						},
					},
					Timestamp: baseTime,
					RequestID: "req1",
					FilterKey: "filter1",
				}
				inv := &agent.Invocation{
					RunOptions: agent.RunOptions{RequestID: "req1"},
				}
				return p, evt, inv, "filter1", true, baseTime
			},
			expected: true,
		},
		{
			name: "mid-turn summary: user message before since with same request ID preserved",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{
					RequestID:    "req1",
					InvocationID: "inv1",
					Version:      event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{
								Content: "user request",
								Role:    model.RoleUser,
							}},
						},
					},
					Timestamp: sinceTime.Add(-time.Hour),
				}
				inv := &agent.Invocation{
					InvocationID: "inv1",
					RunOptions: agent.RunOptions{
						RequestID: "req1",
					},
					Message: model.Message{
						Content: "user request",
						Role:    model.RoleUser,
					},
				}
				return p, evt, inv, "", false, sinceTime
			},
			expected:            true,
			isInvocationMessage: true,
		},
		{
			name: "mid-turn summary: same invocation user message with modified content preserved",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{
					RequestID:    "req1",
					InvocationID: "inv1",
					Version:      event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{
								Content: "modified by plugin",
								Role:    model.RoleUser,
							}},
						},
					},
					Timestamp: sinceTime.Add(-time.Hour),
				}
				inv := &agent.Invocation{
					InvocationID: "inv1",
					RunOptions: agent.RunOptions{
						RequestID: "req1",
					},
					Message: model.Message{
						Content: "original content",
						Role:    model.RoleUser,
					},
				}
				return p, evt, inv, "", false, sinceTime
			},
			expected: true,
		},
		{
			name: "mid-turn summary: user message before since with different request ID excluded",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{
					RequestID: "req-old",
					Version:   event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{
								Content: "old request",
								Role:    model.RoleUser,
							}},
						},
					},
					Timestamp: sinceTime.Add(-time.Hour),
				}
				inv := &agent.Invocation{
					RunOptions: agent.RunOptions{
						RequestID: "req-current",
					},
					Message: model.Message{
						Content: "current request",
						Role:    model.RoleUser,
					},
				}
				return p, evt, inv, "", false, sinceTime
			},
			expected: false,
		},
		{
			name: "mid-turn summary: user message with modified content without invocation ID excluded",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{
					RequestID: "req1",
					Version:   event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{
								Content: "modified by plugin",
								Role:    model.RoleUser,
							}},
						},
					},
					Timestamp: sinceTime.Add(-time.Hour),
				}
				inv := &agent.Invocation{
					RunOptions: agent.RunOptions{
						RequestID: "req1",
					},
					Message: model.Message{
						Content: "original content",
						Role:    model.RoleUser,
					},
				}
				return p, evt, inv, "", false, sinceTime
			},
			expected: false,
		},
		{
			name: "mid-turn summary: assistant event before since with same request ID but no invocation ID excluded",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{
					RequestID: "req1",
					Version:   event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{
								Content: "tool call response",
								Role:    model.RoleAssistant,
							}},
						},
					},
					Timestamp: sinceTime.Add(-time.Hour),
				}
				inv := &agent.Invocation{
					RunOptions: agent.RunOptions{
						RequestID: "req1",
					},
					Message: model.Message{
						Content: "user request",
						Role:    model.RoleUser,
					},
				}
				return p, evt, inv, "", false, sinceTime
			},
			expected: false,
		},
		{
			name: "intra-run summary: assistant event before since with same invocation excluded",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{
					RequestID:    "req1",
					InvocationID: "inv1",
					Version:      event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{
								Content: "assistant tool call",
								Role:    model.RoleAssistant,
							}},
						},
					},
					Timestamp: sinceTime.Add(-time.Hour),
				}
				inv := agent.NewInvocation(
					agent.WithInvocationID("inv1"),
					agent.WithInvocationRunOptions(agent.RunOptions{
						RequestID: "req1",
					}),
				)
				inv.Message = model.Message{
					Content: "user request",
					Role:    model.RoleUser,
				}
				return p, evt, inv, "", false, sinceTime
			},
			expected: false,
		},
		{
			name: "intra-run summary: tool result before since with same invocation excluded",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{
					RequestID:    "req1",
					InvocationID: "inv1",
					Version:      event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{
								Content: `{"result":"ok"}`,
								Role:    model.RoleTool,
								ToolID:  "call-1",
							}},
						},
					},
					Timestamp: sinceTime.Add(-time.Hour),
				}
				inv := agent.NewInvocation(
					agent.WithInvocationID("inv1"),
					agent.WithInvocationRunOptions(agent.RunOptions{
						RequestID: "req1",
					}),
				)
				inv.Message = model.Message{
					Content: "user request",
					Role:    model.RoleUser,
				}
				return p, evt, inv, "", false, sinceTime
			},
			expected: false,
		},
		{
			name: "intra-run summary: assistant event from different invocation excluded",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{
					RequestID:    "req1",
					InvocationID: "inv-other",
					Version:      event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{
								Content: "other invocation reply",
								Role:    model.RoleAssistant,
							}},
						},
					},
					Timestamp: sinceTime.Add(-time.Hour),
				}
				inv := agent.NewInvocation(
					agent.WithInvocationID("inv1"),
					agent.WithInvocationRunOptions(agent.RunOptions{
						RequestID: "req1",
					}),
				)
				inv.Message = model.Message{
					Content: "user request",
					Role:    model.RoleUser,
				}
				return p, evt, inv, "", false, sinceTime
			},
			expected: false,
		},
		{
			name: "mid-turn summary: user message with empty request ID skips role check but matches exact content",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{
					RequestID: "",
					Version:   event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{
								Content: "user request",
								Role:    model.RoleUser,
							}},
						},
					},
					Timestamp: sinceTime.Add(-time.Hour),
				}
				inv := &agent.Invocation{
					RunOptions: agent.RunOptions{
						RequestID: "",
					},
					Message: model.Message{
						Content: "user request",
						Role:    model.RoleUser,
					},
				}
				return p, evt, inv, "", false, sinceTime
			},
			expected:            true,
			isInvocationMessage: true,
		},
		{
			name: "mid-turn summary: user message with empty request ID and different content excluded",
			setup: func() (*ContentRequestProcessor, event.Event, *agent.Invocation, string, bool, time.Time) {
				p := &ContentRequestProcessor{}
				evt := event.Event{
					RequestID: "",
					Version:   event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{Message: model.Message{
								Content: "old request",
								Role:    model.RoleUser,
							}},
						},
					},
					Timestamp: sinceTime.Add(-time.Hour),
				}
				inv := &agent.Invocation{
					RunOptions: agent.RunOptions{
						RequestID: "",
					},
					Message: model.Message{
						Content: "different request",
						Role:    model.RoleUser,
					},
				}
				return p, evt, inv, "", false, sinceTime
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, evt, inv, filter, isZeroTime, since := tt.setup()
			cutoff := summaryHistoryCutoffFromTime(since)
			if isZeroTime {
				cutoff = summaryHistoryCutoff{}
			}
			eventCutoff := newEventHistoryCutoff([]event.Event{evt}, cutoff)
			result, isInvocationMessage := p.shouldIncludeEvent(
				evt,
				0,
				inv,
				filter,
				eventCutoff,
			)
			if result != tt.expected {
				t.Errorf("shouldIncludeEvent() = %v, want %v", result, tt.expected)
			}
			if isInvocationMessage != tt.isInvocationMessage {
				t.Errorf("shouldIncludeEvent() = %v, want %v", isInvocationMessage, tt.isInvocationMessage)
			}
		})
	}
}

func TestContentRequestProcessor_CurrentTurnOriginRequiresSameInvocation(
	t *testing.T,
) {
	const eventID = "current-turn-event"
	inv := agent.NewInvocation()
	inv.InvocationID = "current-invocation"
	inv.RunOptions.RequestID = "request"
	messageorigin.MarkCurrentTurn(inv, eventID)
	cutoffTime := time.Now()

	tests := []struct {
		name         string
		invocationID string
		want         bool
	}{
		{
			name:         "same invocation",
			invocationID: inv.InvocationID,
			want:         true,
		},
		{
			name:         "different invocation",
			invocationID: "different-invocation",
			want:         false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			evt := event.Event{
				ID:           eventID,
				RequestID:    inv.RunOptions.RequestID,
				InvocationID: tt.invocationID,
				Timestamp:    cutoffTime.Add(-time.Hour),
				Response: &model.Response{
					Choices: []model.Choice{{
						Message: model.NewAssistantMessage("context"),
					}},
				},
			}
			eventCutoff := newEventHistoryCutoff(
				[]event.Event{evt},
				summaryHistoryCutoffFromTime(cutoffTime),
			)
			got, _ := (&ContentRequestProcessor{}).shouldIncludeEvent(
				evt,
				0,
				inv,
				"",
				eventCutoff,
			)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestContentRequestProcessor_getIncrementMessages_BoundedResumeTail(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	userMsg := model.NewUserMessage("run the task")
	toolCall1 := model.Message{
		Role:             model.RoleAssistant,
		Content:          "Starting with step 1.",
		ReasoningContent: "Need to execute step 1 before continuing.",
		ToolCalls: []model.ToolCall{{
			Type: "function",
			ID:   "call_1",
			Function: model.FunctionDefinitionParam{
				Name:      "step_worker",
				Arguments: []byte(`{"step":1}`),
			},
		}},
	}
	toolResult1 := model.Message{
		Role:     model.RoleTool,
		ToolID:   "call_1",
		ToolName: "step_worker",
		Content:  strings.Repeat("step-1-large-result;", 20),
	}
	toolCall2 := model.Message{
		Role:             model.RoleAssistant,
		Content:          "Proceeding to step 2.",
		ReasoningContent: "Need to execute step 2 before continuing.",
		ToolCalls: []model.ToolCall{{
			Type: "function",
			ID:   "call_2",
			Function: model.FunctionDefinitionParam{
				Name:      "step_worker",
				Arguments: []byte(`{"step":2}`),
			},
		}},
	}
	toolResult2 := model.Message{
		Role:     model.RoleTool,
		ToolID:   "call_2",
		ToolName: "step_worker",
		Content:  strings.Repeat("step-2-large-result;", 20),
	}

	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			{
				ID:           "user-1",
				Author:       "user",
				RequestID:    "req1",
				InvocationID: "inv1",
				Timestamp:    baseTime,
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Choices: []model.Choice{{Index: 0, Message: userMsg}},
				},
			},
			{
				ID:           "tool-call-1",
				Author:       "test-agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				Timestamp:    baseTime.Add(time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Choices: []model.Choice{{Index: 0, Message: toolCall1}},
				},
			},
			{
				ID:           "tool-result-1",
				Author:       "test-agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				Timestamp:    baseTime.Add(2 * time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Object:  model.ObjectTypeToolResponse,
					Choices: []model.Choice{{Index: 0, Message: toolResult1}},
				},
			},
			{
				ID:           "tool-call-2",
				Author:       "test-agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				Timestamp:    baseTime.Add(3 * time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Choices: []model.Choice{{Index: 0, Message: toolCall2}},
				},
			},
			{
				ID:           "tool-result-2",
				Author:       "test-agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				Timestamp:    baseTime.Add(4 * time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Object:  model.ObjectTypeToolResponse,
					Choices: []model.Choice{{Index: 0, Message: toolResult2}},
				},
			},
		},
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv1"),
		agent.WithInvocationMessage(userMsg),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req1"}),
	)
	inv.AgentName = "test-agent"

	p := NewContentRequestProcessor(
		WithAddSessionSummary(true),
		WithEnableContextCompaction(true),
		WithContextCompactionToolResultMaxTokens(10),
	)
	// Cutoff covers through the latest completed tool round with no retained
	// post-cutoff continuation events, so only that latest covered round is
	// restored as a bounded resume tail.
	cutoff := summaryHistoryCutoff{
		at:          baseTime.Add(4 * time.Second),
		lastEventID: "tool-result-2",
	}
	messages := p.getIncrementMessagesAfterCutoff(inv, nil, cutoff)

	if assert.Len(t, messages, 3) {
		assert.True(t, model.MessagesEqual(userMsg, messages[0]))
		assert.Equal(t, toolCall2.Content, messages[1].Content)
		assert.Equal(t, toolCall2.ReasoningContent, messages[1].ReasoningContent)
		assert.Equal(t, "call_2", messages[1].ToolCalls[0].ID)
		assert.JSONEq(t, `{"step":2}`, string(
			messages[1].ToolCalls[0].Function.Arguments,
		))
		assert.Equal(t, model.RoleTool, messages[2].Role)
		assert.Equal(t, toolResult2.ToolID, messages[2].ToolID)
		assert.Equal(t, toolResult2.ToolName, messages[2].ToolName)
		expectedCompactedResult := recoverableToolResultPlaceholder(
			toolResultRecoveryRefForMessage(
				sess.Events[4],
				toolResult2,
				"current_invocation_summary",
			),
		)
		assert.Equal(t, expectedCompactedResult, messages[2].Content)
		assert.NotContains(t, messages[2].Content, toolResult2.Content)
	}
	assert.True(t, p.hasCompactedCurrentInvocationToolResultsAfterCutoff(inv, cutoff))
}

func TestContentRequestProcessor_getIncrementMessages_SkipsResumeTailWhenPostCutoffRetained(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	userMsg := model.NewUserMessage("run the task")
	toolCall1 := model.Message{
		Role:    model.RoleAssistant,
		Content: "Starting with step 1.",
		ToolCalls: []model.ToolCall{{
			Type: "function",
			ID:   "call_1",
			Function: model.FunctionDefinitionParam{
				Name:      "step_worker",
				Arguments: []byte(`{"step":1}`),
			},
		}},
	}
	toolResult1 := model.Message{
		Role:     model.RoleTool,
		ToolID:   "call_1",
		ToolName: "step_worker",
		Content:  strings.Repeat("step-1-large-result;", 20),
	}
	toolCall2 := model.Message{
		Role:    model.RoleAssistant,
		Content: "Proceeding to step 2.",
		ToolCalls: []model.ToolCall{{
			Type: "function",
			ID:   "call_2",
			Function: model.FunctionDefinitionParam{
				Name:      "step_worker",
				Arguments: []byte(`{"step":2}`),
			},
		}},
	}
	toolResult2 := model.Message{
		Role:     model.RoleTool,
		ToolID:   "call_2",
		ToolName: "step_worker",
		Content:  "step-2-result",
	}

	makeBaseEvents := func() []event.Event {
		return []event.Event{
			{
				ID:           "user-1",
				Author:       "user",
				RequestID:    "req1",
				InvocationID: "inv1",
				FilterKey:    "test-agent",
				Timestamp:    baseTime,
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Choices: []model.Choice{{Index: 0, Message: userMsg}},
				},
			},
			{
				ID:           "tool-call-1",
				Author:       "test-agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				FilterKey:    "test-agent",
				Timestamp:    baseTime.Add(time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Choices: []model.Choice{{Index: 0, Message: toolCall1}},
				},
			},
			{
				ID:           "tool-result-1",
				Author:       "test-agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				FilterKey:    "test-agent",
				Timestamp:    baseTime.Add(2 * time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Object:  model.ObjectTypeToolResponse,
					Choices: []model.Choice{{Index: 0, Message: toolResult1}},
				},
			},
		}
	}

	t.Run("omits pre-cutoff resume tail when post-cutoff round is retained", func(t *testing.T) {
		events := append(makeBaseEvents(),
			event.Event{
				ID:           "tool-call-2",
				Author:       "test-agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				FilterKey:    "test-agent",
				Timestamp:    baseTime.Add(3 * time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Choices: []model.Choice{{Index: 0, Message: toolCall2}},
				},
			},
			event.Event{
				ID:           "tool-result-2",
				Author:       "test-agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				FilterKey:    "test-agent",
				Timestamp:    baseTime.Add(4 * time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Object:  model.ObjectTypeToolResponse,
					Choices: []model.Choice{{Index: 0, Message: toolResult2}},
				},
			},
		)
		sess := &session.Session{Events: events}
		inv := agent.NewInvocation(
			agent.WithInvocationSession(sess),
			agent.WithInvocationID("inv1"),
			agent.WithInvocationEventFilterKey("test-agent"),
			agent.WithInvocationMessage(userMsg),
			agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req1"}),
		)
		inv.AgentName = "test-agent"

		p := NewContentRequestProcessor(
			WithAddSessionSummary(true),
			WithEnableContextCompaction(true),
			WithContextCompactionToolResultMaxTokens(10),
		)
		cutoff := summaryHistoryCutoff{
			at:          baseTime.Add(2 * time.Second),
			lastEventID: "tool-result-1",
		}
		messages := p.getIncrementMessagesAfterCutoff(inv, nil, cutoff)
		require.Len(t, messages, 3)
		assert.True(t, model.MessagesEqual(userMsg, messages[0]))
		assert.Equal(t, toolCall2.ToolCalls, messages[1].ToolCalls)
		assert.True(t, model.MessagesEqual(toolResult2, messages[2]))
		assert.False(t, p.hasCompactedCurrentInvocationToolResultsAfterCutoff(inv, cutoff))
	})

	t.Run("keeps call-result pairing repair without reviving earlier covered round", func(t *testing.T) {
		events := append(makeBaseEvents(),
			event.Event{
				ID:           "tool-call-2",
				Author:       "test-agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				FilterKey:    "test-agent",
				Timestamp:    baseTime.Add(3 * time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Choices: []model.Choice{{Index: 0, Message: toolCall2}},
				},
			},
			event.Event{
				ID:           "tool-result-2",
				Author:       "test-agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				FilterKey:    "test-agent",
				Timestamp:    baseTime.Add(4 * time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Object:  model.ObjectTypeToolResponse,
					Choices: []model.Choice{{Index: 0, Message: toolResult2}},
				},
			},
		)
		sess := &session.Session{Events: events}
		inv := agent.NewInvocation(
			agent.WithInvocationSession(sess),
			agent.WithInvocationID("inv1"),
			agent.WithInvocationEventFilterKey("test-agent"),
			agent.WithInvocationMessage(userMsg),
			agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req1"}),
		)
		inv.AgentName = "test-agent"

		p := NewContentRequestProcessor(WithAddSessionSummary(true))
		// Cutoff splits tool-call-2 (before) and tool-result-2 (after).
		cutoff := summaryHistoryCutoff{
			at:          baseTime.Add(3 * time.Second),
			lastEventID: "tool-call-2",
		}
		messages := p.getIncrementMessagesAfterCutoff(inv, nil, cutoff)
		require.Len(t, messages, 3)
		assert.True(t, model.MessagesEqual(userMsg, messages[0]))
		assert.Equal(t, "call_2", messages[1].ToolCalls[0].ID)
		assert.True(t, model.MessagesEqual(toolResult2, messages[2]))
	})

	t.Run("still restores resume tail when post-cutoff events are filtered out or omitted", func(t *testing.T) {
		syntheticErr := event.Event{
			ID:           "synthetic-err",
			Author:       "test-agent",
			RequestID:    "req1",
			InvocationID: "inv1",
			FilterKey:    "test-agent",
			Timestamp:    baseTime.Add(3 * time.Second),
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done:    true,
				Choices: []model.Choice{{Index: 0, Message: model.NewAssistantMessage("transient error")}},
			},
		}
		errorcontent.MarkSynthetic(&syntheticErr)

		otherBranch := event.Event{
			ID:           "other-branch",
			Author:       "other-agent",
			RequestID:    "req1",
			InvocationID: "inv1",
			FilterKey:    "other-agent",
			Timestamp:    baseTime.Add(4 * time.Second),
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done:    true,
				Choices: []model.Choice{{Index: 0, Message: model.NewAssistantMessage("other branch")}},
			},
		}

		events := append(makeBaseEvents(), syntheticErr, otherBranch)
		sess := &session.Session{Events: events}
		inv := agent.NewInvocation(
			agent.WithInvocationSession(sess),
			agent.WithInvocationID("inv1"),
			agent.WithInvocationEventFilterKey("test-agent"),
			agent.WithInvocationMessage(userMsg),
			agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req1"}),
		)
		inv.AgentName = "test-agent"

		p := NewContentRequestProcessor(
			WithAddSessionSummary(true),
			WithBranchFilterMode(BranchFilterModeExact),
		)
		cutoff := summaryHistoryCutoff{
			at:          baseTime.Add(2 * time.Second),
			lastEventID: "tool-result-1",
		}
		messages := p.getIncrementMessagesAfterCutoff(inv, nil, cutoff)
		require.Len(t, messages, 3)
		assert.True(t, model.MessagesEqual(userMsg, messages[0]))
		assert.Equal(t, "call_1", messages[1].ToolCalls[0].ID)
		assert.True(t, model.MessagesEqual(toolResult1, messages[2]))
	})

	makeSummarySession := func(extraEvents ...event.Event) (*session.Session, summaryHistoryCutoff) {
		cutoff := summaryHistoryCutoff{
			at:          baseTime.Add(2 * time.Second),
			lastEventID: "tool-result-1",
		}
		sess := &session.Session{
			Summaries: map[string]*session.Summary{
				"test-agent": {
					Summary:   "step 1 summary",
					UpdatedAt: cutoff.at,
					Boundary: session.NewSummaryBoundaryWithEventID(
						"test-agent",
						cutoff.at,
						cutoff.lastEventID,
					),
				},
			},
			Events: append(makeBaseEvents(), extraEvents...),
		}
		return sess, cutoff
	}

	t.Run("skips nil-response post-cutoff event without panicking and restores resume tail", func(t *testing.T) {
		nilRespEvt := event.Event{
			ID:           "nil-response-evt",
			Author:       "test-agent",
			RequestID:    "req1",
			InvocationID: "inv1",
			FilterKey:    "test-agent",
			Timestamp:    baseTime.Add(3 * time.Second),
			Version:      event.CurrentVersion,
		}
		sess, cutoff := makeSummarySession(nilRespEvt)
		inv := agent.NewInvocation(
			agent.WithInvocationSession(sess),
			agent.WithInvocationID("inv1"),
			agent.WithInvocationEventFilterKey("test-agent"),
			agent.WithInvocationMessage(userMsg),
			agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req1"}),
		)
		inv.AgentName = "test-agent"

		p := NewContentRequestProcessor(
			WithAddSessionSummary(true),
			WithEnableContextCompaction(true),
			WithContextCompactionToolResultMaxTokens(10),
		)
		req := &model.Request{
			Messages: []model.Message{model.NewSystemMessage("sys")},
		}
		require.NotPanics(t, func() {
			p.ProcessRequest(context.Background(), inv, req, nil)
		})
		require.Len(t, req.Messages, 4)
		assert.Equal(t, model.RoleSystem, req.Messages[0].Role)
		assert.True(t, model.MessagesEqual(userMsg, req.Messages[1]))
		assert.Equal(t, "call_1", req.Messages[2].ToolCalls[0].ID)
		assert.Equal(t, model.RoleTool, req.Messages[3].Role)
		assert.Contains(t, req.Messages[3].Content, compactedToolResultPlaceholder)

		raw, ok := inv.GetState(contentHasCompactedToolResultsStateKey)
		require.True(t, ok)
		assert.Equal(t, true, raw)
		assert.True(t, p.hasCompactedCurrentInvocationToolResultsAfterCutoff(inv, cutoff))

		// Adding a valid post-cutoff tool round alongside the nil-response event
		// still suppresses the pre-cutoff resume tail.
		sess.Events = append(sess.Events,
			event.Event{
				ID:           "tool-call-2",
				Author:       "test-agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				FilterKey:    "test-agent",
				Timestamp:    baseTime.Add(4 * time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Choices: []model.Choice{{Index: 0, Message: toolCall2}},
				},
			},
			event.Event{
				ID:           "tool-result-2",
				Author:       "test-agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				FilterKey:    "test-agent",
				Timestamp:    baseTime.Add(5 * time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Object:  model.ObjectTypeToolResponse,
					Choices: []model.Choice{{Index: 0, Message: toolResult2}},
				},
			},
		)
		inv2 := agent.NewInvocation(
			agent.WithInvocationSession(sess),
			agent.WithInvocationID("inv1"),
			agent.WithInvocationEventFilterKey("test-agent"),
			agent.WithInvocationMessage(userMsg),
			agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req1"}),
		)
		inv2.AgentName = "test-agent"
		req2 := &model.Request{
			Messages: []model.Message{model.NewSystemMessage("sys")},
		}
		p.ProcessRequest(context.Background(), inv2, req2, nil)
		require.Len(t, req2.Messages, 4)
		assert.Equal(t, "call_2", req2.Messages[2].ToolCalls[0].ID)
		assert.True(t, model.MessagesEqual(toolResult2, req2.Messages[3]))
		_, ok = inv2.GetState(contentHasCompactedToolResultsStateKey)
		assert.False(t, ok)
		assert.False(t, p.hasCompactedCurrentInvocationToolResultsAfterCutoff(inv2, cutoff))
	})

	t.Run("restores resume tail when only post-cutoff event is reasoning-only assistant message", func(t *testing.T) {
		reasoningOnly := event.Event{
			ID:           "reasoning-only-evt",
			Author:       "test-agent",
			RequestID:    "req1",
			InvocationID: "inv1",
			FilterKey:    "test-agent",
			Timestamp:    baseTime.Add(3 * time.Second),
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Index: 0,
					Message: model.Message{
						Role:             model.RoleAssistant,
						ReasoningContent: "I should continue with step two.",
					},
				}},
			},
		}
		sess, cutoff := makeSummarySession(reasoningOnly)
		inv := agent.NewInvocation(
			agent.WithInvocationSession(sess),
			agent.WithInvocationID("inv1"),
			agent.WithInvocationEventFilterKey("test-agent"),
			agent.WithInvocationMessage(userMsg),
			agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req1"}),
		)
		inv.AgentName = "test-agent"

		p := NewContentRequestProcessor(
			WithAddSessionSummary(true),
			WithEnableContextCompaction(true),
			WithContextCompactionToolResultMaxTokens(10),
		)
		req := &model.Request{
			Messages: []model.Message{model.NewSystemMessage("sys")},
		}
		p.ProcessRequest(context.Background(), inv, req, nil)
		require.Len(t, req.Messages, 4)
		assert.Equal(t, model.RoleSystem, req.Messages[0].Role)
		assert.True(t, model.MessagesEqual(userMsg, req.Messages[1]))
		assert.Equal(t, "call_1", req.Messages[2].ToolCalls[0].ID)
		assert.Equal(t, model.RoleTool, req.Messages[3].Role)
		assert.Contains(t, req.Messages[3].Content, compactedToolResultPlaceholder)

		raw, ok := inv.GetState(contentHasCompactedToolResultsStateKey)
		require.True(t, ok)
		assert.Equal(t, true, raw)
		assert.True(t, p.hasCompactedCurrentInvocationToolResultsAfterCutoff(inv, cutoff))
	})

	t.Run("restores resume tail when EventMessageProjector clears assistant text and runs projector once", func(t *testing.T) {
		clearedAssistant := event.Event{
			ID:           "assistant-cleared",
			Author:       "test-agent",
			RequestID:    "req1",
			InvocationID: "inv1",
			FilterKey:    "test-agent",
			Timestamp:    baseTime.Add(3 * time.Second),
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Index:   0,
					Message: model.NewAssistantMessage("transient status"),
				}},
			},
		}
		sess, cutoff := makeSummarySession(clearedAssistant)
		inv := agent.NewInvocation(
			agent.WithInvocationSession(sess),
			agent.WithInvocationID("inv1"),
			agent.WithInvocationEventFilterKey("test-agent"),
			agent.WithInvocationMessage(userMsg),
			agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req1"}),
		)
		inv.AgentName = "test-agent"

		projectorCalls := make(map[string]int)
		p := NewContentRequestProcessor(
			WithAddSessionSummary(true),
			WithEnableContextCompaction(true),
			WithContextCompactionToolResultMaxTokens(10),
			WithEventMessageProjector(func(
				_ *agent.Invocation,
				evt event.Event,
				msg model.Message,
			) model.Message {
				projectorCalls[evt.ID]++
				if evt.ID == "assistant-cleared" {
					msg.Content = ""
				}
				return msg
			}),
		)
		req := &model.Request{
			Messages: []model.Message{model.NewSystemMessage("sys")},
		}
		p.ProcessRequest(context.Background(), inv, req, nil)
		require.Len(t, req.Messages, 4)
		assert.Equal(t, model.RoleSystem, req.Messages[0].Role)
		assert.True(t, model.MessagesEqual(userMsg, req.Messages[1]))
		assert.Equal(t, "call_1", req.Messages[2].ToolCalls[0].ID)
		assert.Equal(t, model.RoleTool, req.Messages[3].Role)
		assert.Contains(t, req.Messages[3].Content, compactedToolResultPlaceholder)

		raw, ok := inv.GetState(contentHasCompactedToolResultsStateKey)
		require.True(t, ok)
		assert.Equal(t, true, raw)
		assert.Equal(t, map[string]int{
			"user-1":            1,
			"tool-call-1":       1,
			"tool-result-1":     1,
			"assistant-cleared": 1,
		}, projectorCalls)
		assert.True(t, p.hasCompactedCurrentInvocationToolResultsAfterCutoff(inv, cutoff))
	})

	t.Run("omits resume tail when EventMessageProjector preserves assistant text and runs projector once", func(t *testing.T) {
		keptAssistant := event.Event{
			ID:           "assistant-kept",
			Author:       "test-agent",
			RequestID:    "req1",
			InvocationID: "inv1",
			FilterKey:    "test-agent",
			Timestamp:    baseTime.Add(3 * time.Second),
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Index:   0,
					Message: model.NewAssistantMessage("step 2 plan"),
				}},
			},
		}
		sess, cutoff := makeSummarySession(keptAssistant)
		inv := agent.NewInvocation(
			agent.WithInvocationSession(sess),
			agent.WithInvocationID("inv1"),
			agent.WithInvocationEventFilterKey("test-agent"),
			agent.WithInvocationMessage(userMsg),
			agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req1"}),
		)
		inv.AgentName = "test-agent"

		projectorCalls := make(map[string]int)
		p := NewContentRequestProcessor(
			WithAddSessionSummary(true),
			WithEnableContextCompaction(true),
			WithContextCompactionToolResultMaxTokens(10),
			WithEventMessageProjector(func(
				_ *agent.Invocation,
				evt event.Event,
				msg model.Message,
			) model.Message {
				projectorCalls[evt.ID]++
				if evt.ID == "assistant-kept" {
					msg.Content = "projected continuation"
				}
				return msg
			}),
		)
		req := &model.Request{
			Messages: []model.Message{model.NewSystemMessage("sys")},
		}
		p.ProcessRequest(context.Background(), inv, req, nil)
		require.Len(t, req.Messages, 3)
		assert.Equal(t, model.RoleSystem, req.Messages[0].Role)
		assert.True(t, model.MessagesEqual(userMsg, req.Messages[1]))
		assert.Equal(t, model.RoleAssistant, req.Messages[2].Role)
		assert.Equal(t, "projected continuation", req.Messages[2].Content)

		_, ok := inv.GetState(contentHasCompactedToolResultsStateKey)
		assert.False(t, ok)
		assert.Equal(t, map[string]int{
			"user-1":         1,
			"assistant-kept": 1,
		}, projectorCalls)
		assert.False(t, p.hasCompactedCurrentInvocationToolResultsAfterCutoff(inv, cutoff))
	})
}

func TestContentRequestProcessor_getIncrementMessages_CurrentTurnSkipsResumeTailCompaction(
	t *testing.T,
) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	toolCall := model.Message{
		Role: model.RoleAssistant,
		ToolCalls: []model.ToolCall{{
			Type: "function",
			ID:   "call_1",
			Function: model.FunctionDefinitionParam{
				Name:      "step_worker",
				Arguments: []byte(`{"step":1}`),
			},
		}},
	}
	toolResult := model.Message{
		Role:     model.RoleTool,
		ToolID:   "call_1",
		ToolName: "step_worker",
		Content:  strings.Repeat("current-turn-result;", 20),
	}
	events := []event.Event{
		{
			ID:           "tool-call",
			Author:       "test-agent",
			RequestID:    "req1",
			InvocationID: "inv1",
			Timestamp:    baseTime,
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done:    true,
				Choices: []model.Choice{{Message: toolCall}},
			},
		},
		{
			ID:           "tool-result",
			Author:       "test-agent",
			RequestID:    "req1",
			InvocationID: "inv1",
			Timestamp:    baseTime.Add(time.Second),
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done:    true,
				Object:  model.ObjectTypeToolResponse,
				Choices: []model.Choice{{Message: toolResult}},
			},
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{Events: events}),
		agent.WithInvocationID("inv1"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req1"}),
	)
	inv.AgentName = "test-agent"
	for _, evt := range events {
		messageorigin.MarkCurrentTurn(inv, evt.ID)
	}

	p := NewContentRequestProcessor(
		WithAddSessionSummary(true),
		WithEnableContextCompaction(true),
		WithContextCompactionToolResultMaxTokens(10),
	)
	cutoff := summaryHistoryCutoff{
		at:          events[1].Timestamp,
		lastEventID: events[1].ID,
	}
	messages := p.getIncrementMessagesAfterCutoff(
		inv,
		nil,
		cutoff,
	)

	require.Len(t, messages, 2)
	require.Equal(t, toolCall, messages[0])
	require.Equal(t, toolResult, messages[1])
	require.False(
		t,
		p.hasCompactedCurrentInvocationToolResultsAfterCutoff(inv, cutoff),
	)
}

func TestCompactResumeToolRoundPreservesCompactionSemantics(t *testing.T) {
	arguments := []byte(`{"value":"payload"}`)
	newTail := func(results ...string) map[int]event.Event {
		calls := make([]model.ToolCall, 0, len(results))
		choices := make([]model.Choice, 0, len(results))
		for i, result := range results {
			callID := fmt.Sprintf("call-%d", i)
			calls = append(calls, model.ToolCall{
				ID: callID,
				Function: model.FunctionDefinitionParam{
					Name:      "worker",
					Arguments: append([]byte(nil), arguments...),
				},
			})
			choices = append(choices, model.Choice{
				Index: i,
				Message: model.NewToolMessage(
					callID,
					"worker",
					result,
				),
			})
		}
		return map[int]event.Event{
			0: {
				Response: &model.Response{Choices: []model.Choice{{
					Message: model.Message{
						Role:      model.RoleAssistant,
						ToolCalls: calls,
					},
				}}},
			},
			1: {
				Response: &model.Response{Choices: choices},
			},
		}
	}

	t.Run("default processor leaves the resumed round unchanged", func(t *testing.T) {
		p := NewContentRequestProcessor()
		tail := newTail("large result")
		got := compactResumeToolRound(
			context.Background(),
			tail,
			normalizeContextCompactionConfig(p.ContextCompactionConfig),
		)

		require.Equal(t, "large result", got[1].Choices[0].Message.Content)
		require.Equal(t, arguments,
			got[0].Choices[0].Message.ToolCalls[0].Function.Arguments)
	})

	t.Run("parallel results are compared with the limit individually", func(t *testing.T) {
		tail := newTail("small result one", "small result two")
		got := compactResumeToolRound(
			context.Background(),
			tail,
			normalizeContextCompactionConfig(ContextCompactionConfig{
				Enabled:             true,
				ToolResultMaxTokens: 6,
				TokenCounter: &sequenceTokenCounter{
					counts: []int{1, 1, 5, 5},
				},
			}),
		)

		require.Equal(t, "small result one", got[1].Choices[0].Message.Content)
		require.Equal(t, "small result two", got[1].Choices[1].Message.Content)
		for _, call := range got[0].Choices[0].Message.ToolCalls {
			require.Equal(t, arguments, call.Function.Arguments)
		}
	})

	t.Run("only an individually oversized result is compacted", func(t *testing.T) {
		tail := newTail("small result", "large result")
		largeResultEvent := tail[1]
		largeResult := largeResultEvent.Choices[1].Message
		got := compactResumeToolRound(
			context.Background(),
			tail,
			normalizeContextCompactionConfig(ContextCompactionConfig{
				Enabled:             true,
				ToolResultMaxTokens: 6,
				TokenCounter: &sequenceTokenCounter{
					counts: []int{1, 1, 5, 9},
				},
			}),
		)

		require.Equal(t, "small result", got[1].Choices[0].Message.Content)
		expectedCompactedResult := recoverableToolResultPlaceholder(
			toolResultRecoveryRefForMessage(
				largeResultEvent,
				largeResult,
				"current_invocation_summary",
			),
		)
		require.Equal(t, expectedCompactedResult,
			got[1].Choices[1].Message.Content)
		require.NotContains(t, got[1].Choices[1].Message.Content,
			largeResult.Content)
		for _, call := range got[0].Choices[0].Message.ToolCalls {
			require.Equal(t, arguments, call.Function.Arguments)
		}
	})

	t.Run("only individually oversized arguments are compacted", func(t *testing.T) {
		tail := newTail("small result")
		callEvent := tail[0]
		callEvent.Choices[0].Message.ToolCalls[0].Function.Arguments = []byte(
			strings.Repeat("large-argument ", 100),
		)
		tail[0] = callEvent
		got := compactResumeToolRound(
			context.Background(),
			tail,
			normalizeContextCompactionConfig(ContextCompactionConfig{
				Enabled:             true,
				ToolResultMaxTokens: 6,
				TokenCounter: &sequenceTokenCounter{
					counts: []int{9, 5},
				},
			}),
		)

		require.JSONEq(t, compactedToolArgumentsPlaceholder, string(
			got[0].Choices[0].Message.ToolCalls[0].Function.Arguments,
		))
		require.Equal(t, "small result", got[1].Choices[0].Message.Content)
	})
}

func TestContentRequestProcessor_LatestCompleteToolRoundBeforeCutoff(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	toolCallEvent := func(id string, callIDs ...string) event.Event {
		calls := make([]model.ToolCall, 0, len(callIDs))
		for _, callID := range callIDs {
			calls = append(calls, model.ToolCall{
				ID: callID,
				Function: model.FunctionDefinitionParam{
					Name:      "worker",
					Arguments: []byte(`{"value":"payload"}`),
				},
			})
		}
		return event.Event{
			ID:           id,
			RequestID:    "req1",
			InvocationID: "inv1",
			Timestamp:    baseTime,
			Version:      event.CurrentVersion,
			Response: &model.Response{
				ID:    "response-" + id,
				Model: "provider-model",
				Done:  true,
				Choices: []model.Choice{{
					Index: 7,
					Message: model.Message{
						Role:      model.RoleAssistant,
						ToolCalls: calls,
					},
				}},
			},
		}
	}
	toolResultEvent := func(id string, callIDs ...string) event.Event {
		choices := make([]model.Choice, 0, len(callIDs))
		for i, callID := range callIDs {
			choices = append(choices, model.Choice{
				Index:   i,
				Message: model.NewToolMessage(callID, "worker", "result"),
			})
		}
		return event.Event{
			ID:           id,
			RequestID:    "req1",
			InvocationID: "inv1",
			Timestamp:    baseTime,
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done:    true,
				Object:  model.ObjectTypeToolResponse,
				Choices: choices,
			},
		}
	}
	events := []event.Event{
		toolCallEvent("call-old", "old"),
		toolResultEvent("result-old", "old"),
		toolCallEvent("call-new", "new-a", "new-b"),
		toolResultEvent("result-new", "new-a", "new-b"),
	}
	for i := range events {
		events[i].Timestamp = baseTime.Add(time.Duration(i) * time.Second)
	}
	sess := &session.Session{Events: events}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv1"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req1"}),
	)
	p := NewContentRequestProcessor()
	cutoff := newEventHistoryCutoff(
		events,
		summaryHistoryCutoff{
			at:          events[3].Timestamp,
			lastEventID: events[3].ID,
		},
	)

	tail := p.latestCompleteToolRoundBeforeCutoff(
		events,
		inv,
		nil,
		"",
		cutoff,
	)
	require.Len(t, tail, 2)
	require.NotContains(t, tail, 0)
	require.NotContains(t, tail, 1)
	require.Contains(t, tail, 2)
	require.Contains(t, tail, 3)
	require.Equal(t, "response-call-new", tail[2].Response.ID)
	require.Equal(t, "provider-model", tail[2].Response.Model)
	require.Equal(t, 7, tail[2].Response.Choices[0].Index)
	require.Len(t, tail[2].Response.Choices[0].Message.ToolCalls, 2)
	require.Len(t, tail[3].Response.Choices, 2)
}

func TestContentRequestProcessor_getIncrementMessages_ExactBoundaryKeepsSameTimestampTail(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	sess := &session.Session{
		Events: []event.Event{
			{
				ID:        "covered",
				Timestamp: baseTime,
				Version:   event.CurrentVersion,
				Response: &model.Response{
					Choices: []model.Choice{{Message: model.Message{
						Role:    model.RoleUser,
						Content: "covered",
					}}},
				},
			},
			{
				ID:        "same-time-tail",
				Timestamp: baseTime,
				Version:   event.CurrentVersion,
				Response: &model.Response{
					Choices: []model.Choice{{Message: model.Message{
						Role:    model.RoleAssistant,
						Content: "same timestamp tail",
					}}},
				},
			},
		},
	}
	inv := agent.NewInvocation(agent.WithInvocationSession(sess))
	p := NewContentRequestProcessor(WithAddSessionSummary(true))

	messages := p.getIncrementMessagesAfterCutoff(
		inv,
		nil,
		summaryHistoryCutoff{
			at:          baseTime,
			lastEventID: "covered",
		},
	)

	require.Len(t, messages, 1)
	assert.Equal(t, "same timestamp tail", messages[0].Content)
}

func TestContentRequestProcessor_getIncrementMessages_RestoresUserAcrossSummaryCutoff(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	messageEvent := func(
		id string,
		requestID string,
		invocationID string,
		timestamp time.Time,
		msg model.Message,
	) event.Event {
		return event.Event{
			ID:           id,
			Author:       "test-agent",
			RequestID:    requestID,
			InvocationID: invocationID,
			Timestamp:    timestamp,
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: msg,
				}},
			},
		}
	}
	withAuthor := func(evt event.Event, author string) event.Event {
		evt.Author = author
		return evt
	}

	tests := []struct {
		name      string
		events    []event.Event
		cutoff    summaryHistoryCutoff
		configure func(*agent.Invocation)
		projector EventMessageProjector
		wantRole  []model.Role
		wantText  []string
	}{
		{
			name: "legacy timestamp restores latest user in split turn",
			events: []event.Event{
				messageEvent(
					"old-user",
					"request-1",
					"invocation-1",
					baseTime,
					model.NewUserMessage("old question"),
				),
				messageEvent(
					"latest-user",
					"request-1",
					"invocation-1",
					baseTime.Add(time.Second),
					model.NewUserMessage("latest question"),
				),
				messageEvent(
					"assistant",
					"request-1",
					"invocation-1",
					baseTime.Add(3*time.Second),
					model.NewAssistantMessage("answer"),
				),
			},
			cutoff: summaryHistoryCutoffFromTime(
				baseTime.Add(2 * time.Second),
			),
			wantRole: []model.Role{model.RoleUser, model.RoleAssistant},
			wantText: []string{"latest question", "answer"},
		},
		{
			name: "exact boundary restores user before same timestamp assistant",
			events: []event.Event{
				messageEvent(
					"user",
					"request-1",
					"invocation-1",
					baseTime,
					model.NewUserMessage("question"),
				),
				messageEvent(
					"assistant",
					"request-1",
					"invocation-1",
					baseTime,
					model.NewAssistantMessage("answer"),
				),
			},
			cutoff: summaryHistoryCutoff{
				at:          baseTime,
				lastEventID: "user",
			},
			wantRole: []model.Role{model.RoleUser, model.RoleAssistant},
			wantText: []string{"question", "answer"},
		},
		{
			name: "retained system prefix does not suppress user restoration",
			events: []event.Event{
				messageEvent(
					"user",
					"request-1",
					"invocation-1",
					baseTime,
					model.NewUserMessage("question"),
				),
				messageEvent(
					"system",
					"request-1",
					"invocation-1",
					baseTime.Add(2*time.Second),
					model.NewSystemMessage("system context"),
				),
				messageEvent(
					"assistant",
					"request-1",
					"invocation-1",
					baseTime.Add(3*time.Second),
					model.NewAssistantMessage("answer"),
				),
			},
			cutoff: summaryHistoryCutoffFromTime(
				baseTime.Add(time.Second),
			),
			wantRole: []model.Role{
				model.RoleSystem,
				model.RoleUser,
				model.RoleAssistant,
			},
			wantText: []string{"system context", "question", "answer"},
		},
		{
			name: "empty role payload restores user-like anchor",
			events: []event.Event{
				messageEvent(
					"user",
					"request-1",
					"invocation-1",
					baseTime,
					model.Message{Content: "question"},
				),
				messageEvent(
					"assistant",
					"request-1",
					"invocation-1",
					baseTime.Add(2*time.Second),
					model.NewAssistantMessage("answer"),
				),
			},
			cutoff: summaryHistoryCutoffFromTime(
				baseTime.Add(time.Second),
			),
			wantRole: []model.Role{"", model.RoleAssistant},
			wantText: []string{"question", "answer"},
		},
		{
			name: "retained user already anchors turn",
			events: []event.Event{
				messageEvent(
					"covered-user",
					"request-1",
					"invocation-1",
					baseTime,
					model.NewUserMessage("covered question"),
				),
				messageEvent(
					"retained-user",
					"request-1",
					"invocation-1",
					baseTime.Add(2*time.Second),
					model.NewUserMessage("retained question"),
				),
				messageEvent(
					"assistant",
					"request-1",
					"invocation-1",
					baseTime.Add(3*time.Second),
					model.NewAssistantMessage("answer"),
				),
			},
			cutoff: summaryHistoryCutoffFromTime(
				baseTime.Add(time.Second),
			),
			wantRole: []model.Role{model.RoleUser, model.RoleAssistant},
			wantText: []string{"retained question", "answer"},
		},
		{
			name: "different invocation remains isolated",
			events: []event.Event{
				messageEvent(
					"user",
					"request-1",
					"invocation-1",
					baseTime,
					model.NewUserMessage("unrelated question"),
				),
				messageEvent(
					"assistant",
					"request-2",
					"invocation-2",
					baseTime.Add(2*time.Second),
					model.NewAssistantMessage("answer"),
				),
			},
			cutoff: summaryHistoryCutoffFromTime(
				baseTime.Add(time.Second),
			),
			wantRole: []model.Role{model.RoleAssistant},
			wantText: []string{"answer"},
		},
		{
			name: "missing request identifier restores by invocation",
			events: []event.Event{
				messageEvent(
					"legacy-user",
					"",
					"invocation-1",
					baseTime,
					model.NewUserMessage("legacy question"),
				),
				messageEvent(
					"legacy-assistant",
					"",
					"invocation-1",
					baseTime.Add(2*time.Second),
					model.NewAssistantMessage("answer"),
				),
			},
			cutoff: summaryHistoryCutoffFromTime(
				baseTime.Add(time.Second),
			),
			wantRole: []model.Role{model.RoleUser, model.RoleAssistant},
			wantText: []string{"legacy question", "answer"},
		},
		{
			name: "missing request identifier keeps invocations isolated",
			events: []event.Event{
				messageEvent(
					"legacy-user",
					"",
					"invocation-1",
					baseTime,
					model.NewUserMessage("unrelated question"),
				),
				messageEvent(
					"legacy-assistant",
					"",
					"invocation-2",
					baseTime.Add(2*time.Second),
					model.NewAssistantMessage("answer"),
				),
			},
			cutoff: summaryHistoryCutoffFromTime(
				baseTime.Add(time.Second),
			),
			wantRole: []model.Role{model.RoleAssistant},
			wantText: []string{"answer"},
		},
		{
			name: "missing invocation identifier skips restoration",
			events: []event.Event{
				messageEvent(
					"user",
					"request-1",
					"",
					baseTime,
					model.NewUserMessage("question"),
				),
				messageEvent(
					"assistant",
					"request-1",
					"",
					baseTime.Add(2*time.Second),
					model.NewAssistantMessage("answer"),
				),
			},
			cutoff: summaryHistoryCutoffFromTime(
				baseTime.Add(time.Second),
			),
			wantRole: []model.Role{model.RoleAssistant},
			wantText: []string{"answer"},
		},
		{
			name: "projected away tail does not restore covered user",
			events: []event.Event{
				messageEvent(
					"user",
					"request-1",
					"invocation-1",
					baseTime,
					model.NewUserMessage("question"),
				),
				messageEvent(
					"assistant",
					"request-1",
					"invocation-1",
					baseTime.Add(2*time.Second),
					model.NewAssistantMessage("answer"),
				),
			},
			cutoff: summaryHistoryCutoffFromTime(
				baseTime.Add(time.Second),
			),
			projector: func(
				_ *agent.Invocation,
				_ event.Event,
				msg model.Message,
			) model.Message {
				if msg.Role == model.RoleAssistant {
					msg.Content = ""
				}
				return msg
			},
		},
		{
			name: "seed history user is not restored",
			events: []event.Event{
				messageEvent(
					"seed-user",
					"request-1",
					"invocation-1",
					baseTime,
					model.NewUserMessage("seed question"),
				),
				messageEvent(
					"assistant",
					"request-1",
					"invocation-1",
					baseTime.Add(2*time.Second),
					model.NewAssistantMessage("answer"),
				),
			},
			cutoff: summaryHistoryCutoffFromTime(
				baseTime.Add(time.Second),
			),
			configure: func(inv *agent.Invocation) {
				messageorigin.MarkSeedHistory(inv, "seed-user")
			},
			wantRole: []model.Role{model.RoleAssistant},
			wantText: []string{"answer"},
		},
		{
			name: "foreign assistant does not trigger user restoration",
			events: []event.Event{
				withAuthor(
					messageEvent(
						"user",
						"request-1",
						"invocation-1",
						baseTime,
						model.NewUserMessage("question"),
					),
					"user",
				),
				withAuthor(
					messageEvent(
						"assistant",
						"request-1",
						"invocation-1",
						baseTime.Add(2*time.Second),
						model.NewAssistantMessage("answer"),
					),
					"other-agent",
				),
			},
			cutoff: summaryHistoryCutoffFromTime(
				baseTime.Add(time.Second),
			),
			configure: func(inv *agent.Invocation) {
				inv.AgentName = "current-agent"
			},
			wantRole: []model.Role{model.RoleUser},
			wantText: []string{"For context: [other-agent] said: answer"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := agent.NewInvocation(
				agent.WithInvocationSession(getSession(tt.events...)),
			)
			if tt.configure != nil {
				tt.configure(inv)
			}
			p := NewContentRequestProcessor(
				WithAddSessionSummary(true),
				WithEventMessageProjector(tt.projector),
			)

			messages := p.getIncrementMessagesAfterCutoff(
				inv,
				nil,
				tt.cutoff,
			)

			require.Len(t, messages, len(tt.wantRole))
			for i := range messages {
				assert.Equal(t, tt.wantRole[i], messages[i].Role)
				assert.Equal(t, tt.wantText[i], messages[i].Content)
			}
		})
	}
}

func TestContentRequestProcessor_getIncrementMessages_RestoresUserForToolContinuation(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	toolCall := model.Message{
		Role: model.RoleAssistant,
		ToolCalls: []model.ToolCall{{
			Type: "function",
			ID:   "call-1",
			Function: model.FunctionDefinitionParam{
				Name:      "lookup",
				Arguments: []byte(`{"query":"status"}`),
			},
		}},
	}
	events := []event.Event{
		{
			ID:           "user",
			Author:       "test-agent",
			RequestID:    "request-1",
			InvocationID: "invocation-1",
			Timestamp:    baseTime,
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: model.NewUserMessage("check status"),
				}},
			},
		},
		{
			ID:           "tool-call",
			Author:       "test-agent",
			RequestID:    "request-1",
			InvocationID: "invocation-1",
			Timestamp:    baseTime.Add(time.Second),
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done: true,
				Choices: []model.Choice{{
					Message: toolCall,
				}},
			},
		},
		{
			ID:           "tool-result",
			Author:       "test-agent",
			RequestID:    "request-1",
			InvocationID: "invocation-1",
			Timestamp:    baseTime.Add(3 * time.Second),
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done:   true,
				Object: model.ObjectTypeToolResponse,
				Choices: []model.Choice{{
					Message: model.NewToolMessage(
						"call-1",
						"lookup",
						"ready",
					),
				}},
			},
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(getSession(events...)),
	)
	p := NewContentRequestProcessor(WithAddSessionSummary(true))

	messages := p.getIncrementMessagesAfterCutoff(
		inv,
		nil,
		summaryHistoryCutoffFromTime(baseTime.Add(2*time.Second)),
	)

	require.Len(t, messages, 3)
	assert.Equal(t, model.RoleUser, messages[0].Role)
	assert.Equal(t, "check status", messages[0].Content)
	assert.Equal(t, model.RoleAssistant, messages[1].Role)
	require.Len(t, messages[1].ToolCalls, 1)
	assert.Equal(t, "call-1", messages[1].ToolCalls[0].ID)
	assert.Equal(t, model.RoleTool, messages[2].Role)
	assert.Equal(t, "ready", messages[2].Content)

	omitted := NewContentRequestProcessor(
		WithAddSessionSummary(true),
		WithToolTranscriptMode(ToolTranscriptModeOmitPreviousCompleted),
	).getIncrementMessagesAfterCutoff(
		inv,
		nil,
		summaryHistoryCutoffFromTime(baseTime.Add(2*time.Second)),
	)
	assert.Empty(t, omitted)
}

func TestContentRequestProcessor_getIncrementMessages_RestoresNeededPreCutoffToolCall(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	toolCall := model.Message{
		Role:             model.RoleAssistant,
		Content:          "covered assistant text",
		ReasoningContent: "covered reasoning",
		ToolCalls: []model.ToolCall{
			{
				Type: "function",
				ID:   "call_1",
				Function: model.FunctionDefinitionParam{
					Name:      "lookup",
					Arguments: []byte(`{"q":"covered"}`),
				},
			},
			{
				Type: "function",
				ID:   "call_2",
				Function: model.FunctionDefinitionParam{
					Name:      "lookup",
					Arguments: []byte(`{"q":"needed"}`),
				},
			},
		},
	}
	coveredToolResult := model.Message{
		Role:     model.RoleTool,
		ToolID:   "call_1",
		ToolName: "lookup",
		Content:  "covered",
	}
	neededToolResult := model.Message{
		Role:     model.RoleTool,
		ToolID:   "call_2",
		ToolName: "lookup",
		Content:  "ok",
	}
	cutoff := baseTime.Add(time.Second)
	sess := &session.Session{
		Events: []event.Event{
			{
				Author:       "test-agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				Timestamp:    baseTime,
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Choices: []model.Choice{{Index: 0, Message: toolCall}},
				},
			},
			{
				Author:       "test-agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				Timestamp:    baseTime.Add(500 * time.Millisecond),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:    true,
					Object:  model.ObjectTypeToolResponse,
					Choices: []model.Choice{{Index: 0, Message: coveredToolResult}},
				},
			},
			{
				Author:       "test-agent",
				RequestID:    "req1",
				InvocationID: "inv1",
				Timestamp:    baseTime.Add(2 * time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Done:   true,
					Object: model.ObjectTypeToolResponse,
					Choices: []model.Choice{
						{Index: 0, Message: coveredToolResult},
						{Index: 1, Message: neededToolResult},
					},
				},
			},
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv2"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
	)
	inv.AgentName = "test-agent"

	p := NewContentRequestProcessor(WithAddSessionSummary(true))
	messages := p.getIncrementMessages(inv, cutoff)

	require.Len(t, messages, 2)
	assert.Equal(t, model.RoleAssistant, messages[0].Role)
	assert.Empty(t, messages[0].Content)
	assert.Empty(t, messages[0].ReasoningContent)
	require.Len(t, messages[0].ToolCalls, 1)
	assert.Equal(t, "call_2", messages[0].ToolCalls[0].ID)
	assert.Equal(t, model.RoleTool, messages[1].Role)
	assert.Equal(t, "call_2", messages[1].ToolID)
	assert.Equal(t, "ok", messages[1].Content)
}

func TestContentRequestProcessor_getIncrementMessages_DoesNotRestoreReusedToolCallID(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	makeToolCall := func(content string) model.Message {
		return model.Message{
			Role:    model.RoleAssistant,
			Content: content,
			ToolCalls: []model.ToolCall{{
				Type: "function",
				ID:   "call_1",
				Function: model.FunctionDefinitionParam{
					Name:      "lookup",
					Arguments: []byte(`{"q":"status"}`),
				},
			}},
		}
	}
	makeToolResult := func(content string) model.Message {
		return model.Message{
			Role:     model.RoleTool,
			ToolID:   "call_1",
			ToolName: "lookup",
			Content:  content,
		}
	}
	makeEvent := func(ts time.Time, msg model.Message, object string) event.Event {
		return event.Event{
			Author:       "test-agent",
			RequestID:    "req1",
			InvocationID: "inv1",
			Timestamp:    ts,
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done:    true,
				Object:  object,
				Choices: []model.Choice{{Index: 0, Message: msg}},
			},
		}
	}
	cutoff := baseTime.Add(time.Second)
	sess := &session.Session{
		Events: []event.Event{
			makeEvent(baseTime, makeToolCall("old call"), ""),
			makeEvent(
				baseTime.Add(500*time.Millisecond),
				makeToolResult("old result"),
				model.ObjectTypeToolResponse,
			),
			makeEvent(baseTime.Add(2*time.Second), makeToolCall("new call"), ""),
			makeEvent(
				baseTime.Add(3*time.Second),
				makeToolResult("new result"),
				model.ObjectTypeToolResponse,
			),
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv2"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
	)
	inv.AgentName = "test-agent"

	p := NewContentRequestProcessor(WithAddSessionSummary(true))
	messages := p.getIncrementMessages(inv, cutoff)

	require.Len(t, messages, 2)
	assert.Equal(t, "new call", messages[0].Content)
	assert.Equal(t, model.RoleAssistant, messages[0].Role)
	assert.Equal(t, model.RoleTool, messages[1].Role)
	assert.Equal(t, "new result", messages[1].Content)
}

func TestContentRequestProcessor_getIncrementMessages_MixedToolContinuationPreservesRoundResults(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	userMsg := model.NewUserMessage("Please calculate 17 + 25 and ask external_note for topic mixed-tools-demo.")
	toolCallMsg := model.Message{
		Role: model.RoleAssistant,
		ToolCalls: []model.ToolCall{
			{
				Type: "function",
				ID:   "call_calc",
				Function: model.FunctionDefinitionParam{
					Name:      "calculator",
					Arguments: []byte(`{"a":17,"b":25,"operation":"add"}`),
				},
			},
			{
				Type: "function",
				ID:   "call_external",
				Function: model.FunctionDefinitionParam{
					Name:      "external_note",
					Arguments: []byte(`{"topic":"mixed-tools-demo"}`),
				},
			},
		},
	}
	calculatorResult := model.Message{
		Role:     model.RoleTool,
		ToolID:   "call_calc",
		ToolName: "calculator",
		Content:  `{"result":42}`,
	}
	externalResult := model.Message{
		Role:     model.RoleTool,
		ToolID:   "call_external",
		ToolName: "external_note",
		Content:  "verified-by-caller",
	}
	createEvent := func(requestID, invocationID, author string, ts time.Time, msg model.Message, object string) event.Event {
		return event.Event{
			Author:       author,
			RequestID:    requestID,
			InvocationID: invocationID,
			Timestamp:    ts,
			Version:      event.CurrentVersion,
			FilterKey:    "test-filter",
			Response: &model.Response{
				Done:    true,
				Object:  object,
				Choices: []model.Choice{{Index: 0, Message: msg}},
			},
		}
	}
	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			createEvent("req1", "inv1", "user", baseTime, userMsg, ""),
			createEvent("req1", "inv1", "test-agent", baseTime.Add(time.Second), toolCallMsg, ""),
			createEvent("req1", "inv1", "test-agent", baseTime.Add(2*time.Second), calculatorResult, model.ObjectTypeToolResponse),
			createEvent("req2", "inv2", "test-agent", baseTime.Add(3*time.Second), externalResult, model.ObjectTypeToolResponse),
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv2"),
		agent.WithInvocationMessage(externalResult),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
		agent.WithInvocationEventFilterKey("test-filter"),
	)
	inv.AgentName = "test-agent"
	p := NewContentRequestProcessor()
	messages := p.getIncrementMessages(inv, time.Time{})
	require.Len(t, messages, 4)
	require.True(t, model.MessagesEqual(userMsg, messages[0]))
	require.Equal(t, model.RoleAssistant, messages[1].Role)
	require.Len(t, messages[1].ToolCalls, 2)
	assert.ElementsMatch(t, []string{"call_calc", "call_external"}, []string{messages[1].ToolCalls[0].ID, messages[1].ToolCalls[1].ID})
	require.Equal(t, model.RoleTool, messages[2].Role)
	require.Equal(t, "call_calc", messages[2].ToolID)
	require.Equal(t, `{"result":42}`, messages[2].Content)
	require.Equal(t, model.RoleTool, messages[3].Role)
	require.Equal(t, "call_external", messages[3].ToolID)
	require.Equal(t, "verified-by-caller", messages[3].Content)
}

func TestContentRequestProcessor_ToolTranscriptModeKeepAllByDefault(t *testing.T) {
	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			toolTranscriptTestEvent("req1", "inv1", toolTranscriptTestCall("call_1", ""), ""),
			toolTranscriptTestEvent(
				"req1",
				"inv1",
				model.NewToolMessage("call_1", "lookup", "result"),
				model.ObjectTypeToolResponse,
			),
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv2"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
	)
	inv.AgentName = "test-agent"

	messages := NewContentRequestProcessor().getIncrementMessages(inv, time.Time{})

	require.Len(t, messages, 2)
	require.Equal(t, model.RoleAssistant, messages[0].Role)
	require.Len(t, messages[0].ToolCalls, 1)
	require.Equal(t, model.RoleTool, messages[1].Role)
	require.Equal(t, "call_1", messages[1].ToolID)
}

func TestContentRequestProcessor_ToolTranscriptModeOmitPreviousCompleted(t *testing.T) {
	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			toolTranscriptTestEvent("req1", "inv1", toolTranscriptTestCall("call_1", ""), ""),
			toolTranscriptTestEvent(
				"req1",
				"inv1",
				model.NewToolMessage("call_1", "lookup", "result"),
				model.ObjectTypeToolResponse,
			),
			toolTranscriptTestEvent(
				"req1",
				"inv1",
				model.NewAssistantMessage("final answer"),
				"",
			),
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv2"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
	)
	inv.AgentName = "test-agent"

	messages := NewContentRequestProcessor(
		WithToolTranscriptMode(ToolTranscriptModeOmitPreviousCompleted),
	).getIncrementMessages(inv, time.Time{})

	require.Len(t, messages, 1)
	require.Equal(t, model.RoleAssistant, messages[0].Role)
	require.Equal(t, "final answer", messages[0].Content)
	require.Empty(t, messages[0].ToolCalls)
}

func TestContentRequestProcessor_ToolTranscriptModeOmitsPreviousRequestInSameInvocation(t *testing.T) {
	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			toolTranscriptTestEvent("req1", "inv2", toolTranscriptTestCall("call_1", ""), ""),
			toolTranscriptTestEvent(
				"req1",
				"inv2",
				model.NewToolMessage("call_1", "lookup", "result"),
				model.ObjectTypeToolResponse,
			),
			toolTranscriptTestEvent(
				"req1",
				"inv2",
				model.NewAssistantMessage("final answer"),
				"",
			),
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv2"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
	)
	inv.AgentName = "test-agent"

	messages := NewContentRequestProcessor(
		WithToolTranscriptMode(ToolTranscriptModeOmitPreviousCompleted),
	).getIncrementMessages(inv, time.Time{})

	require.Len(t, messages, 1)
	require.Equal(t, model.RoleAssistant, messages[0].Role)
	require.Equal(t, "final answer", messages[0].Content)
	require.Empty(t, messages[0].ToolCalls)
}

func TestContentRequestProcessor_ToolTranscriptModeKeepsCurrentRequest(t *testing.T) {
	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			toolTranscriptTestEvent("req2", "inv2", toolTranscriptTestCall("call_1", ""), ""),
			toolTranscriptTestEvent(
				"req2",
				"inv2",
				model.NewToolMessage("call_1", "lookup", "result"),
				model.ObjectTypeToolResponse,
			),
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv2"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
	)
	inv.AgentName = "test-agent"

	messages := NewContentRequestProcessor(
		WithToolTranscriptMode(ToolTranscriptModeOmitPreviousCompleted),
	).getIncrementMessages(inv, time.Time{})

	require.Len(t, messages, 2)
	require.Equal(t, model.RoleAssistant, messages[0].Role)
	require.Len(t, messages[0].ToolCalls, 1)
	require.Equal(t, model.RoleTool, messages[1].Role)
	require.Equal(t, "call_1", messages[1].ToolID)
}

func TestContentRequestProcessor_ToolTranscriptModeKeepsIncompletePreviousCall(t *testing.T) {
	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			toolTranscriptTestEvent("req1", "inv1", toolTranscriptTestCall("call_1", ""), ""),
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv2"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
	)
	inv.AgentName = "test-agent"

	messages := NewContentRequestProcessor(
		WithToolTranscriptMode(ToolTranscriptModeOmitPreviousCompleted),
	).getIncrementMessages(inv, time.Time{})

	require.Len(t, messages, 1)
	require.Equal(t, model.RoleAssistant, messages[0].Role)
	require.Len(t, messages[0].ToolCalls, 1)
	require.Equal(t, "call_1", messages[0].ToolCalls[0].ID)
}

func TestContentRequestProcessor_ToolTranscriptModeKeepsPartiallyCompletedPreviousCall(t *testing.T) {
	toolCallMsg := model.Message{
		Role: model.RoleAssistant,
		ToolCalls: []model.ToolCall{
			{
				Type: "function",
				ID:   "call_1",
				Function: model.FunctionDefinitionParam{
					Name:      "lookup",
					Arguments: []byte(`{"q":"first"}`),
				},
			},
			{
				Type: "function",
				ID:   "call_2",
				Function: model.FunctionDefinitionParam{
					Name:      "lookup",
					Arguments: []byte(`{"q":"second"}`),
				},
			},
		},
	}
	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			toolTranscriptTestEvent("req1", "inv1", toolCallMsg, ""),
			toolTranscriptTestEvent(
				"req1",
				"inv1",
				model.NewToolMessage("call_1", "lookup", "first result"),
				model.ObjectTypeToolResponse,
			),
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv2"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
	)
	inv.AgentName = "test-agent"

	messages := NewContentRequestProcessor(
		WithToolTranscriptMode(ToolTranscriptModeOmitPreviousCompleted),
	).getIncrementMessages(inv, time.Time{})

	require.Len(t, messages, 2)
	require.Equal(t, model.RoleAssistant, messages[0].Role)
	require.Len(t, messages[0].ToolCalls, 2)
	require.Equal(t, model.RoleTool, messages[1].Role)
	require.Equal(t, "call_1", messages[1].ToolID)
}

func TestContentRequestProcessor_ToolTranscriptModeKeepsPreviousCallWithCurrentResult(t *testing.T) {
	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			toolTranscriptTestEvent("req1", "inv1", toolTranscriptTestCall("call_1", ""), ""),
			toolTranscriptTestEvent(
				"req2",
				"inv2",
				model.NewToolMessage("call_1", "lookup", "current result"),
				model.ObjectTypeToolResponse,
			),
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv2"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
	)
	inv.AgentName = "test-agent"

	messages := NewContentRequestProcessor(
		WithToolTranscriptMode(ToolTranscriptModeOmitPreviousCompleted),
	).getIncrementMessages(inv, time.Time{})

	require.Len(t, messages, 2)
	require.Equal(t, model.RoleAssistant, messages[0].Role)
	require.Len(t, messages[0].ToolCalls, 1)
	require.Equal(t, model.RoleTool, messages[1].Role)
	require.Equal(t, "call_1", messages[1].ToolID)
	require.Equal(t, "current result", messages[1].Content)
}

func TestContentRequestProcessor_ToolTranscriptModeKeepsMultiToolCallWithCurrentResult(t *testing.T) {
	toolCallMsg := model.Message{
		Role: model.RoleAssistant,
		ToolCalls: []model.ToolCall{
			{
				Type: "function",
				ID:   "call_1",
				Function: model.FunctionDefinitionParam{
					Name:      "lookup",
					Arguments: []byte(`{"q":"old"}`),
				},
			},
			{
				Type: "function",
				ID:   "call_2",
				Function: model.FunctionDefinitionParam{
					Name:      "lookup",
					Arguments: []byte(`{"q":"current"}`),
				},
			},
		},
	}
	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			toolTranscriptTestEvent("req1", "inv1", toolCallMsg, ""),
			toolTranscriptTestEvent(
				"req1",
				"inv1",
				model.NewToolMessage("call_1", "lookup", "old result"),
				model.ObjectTypeToolResponse,
			),
			toolTranscriptTestEvent(
				"req2",
				"inv2",
				model.NewToolMessage("call_2", "lookup", "current result"),
				model.ObjectTypeToolResponse,
			),
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv2"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
	)
	inv.AgentName = "test-agent"

	messages := NewContentRequestProcessor(
		WithToolTranscriptMode(ToolTranscriptModeOmitPreviousCompleted),
	).getIncrementMessages(inv, time.Time{})

	require.Len(t, messages, 3)
	require.Equal(t, model.RoleAssistant, messages[0].Role)
	require.Len(t, messages[0].ToolCalls, 2)
	require.Equal(t, model.RoleTool, messages[1].Role)
	require.Equal(t, "call_1", messages[1].ToolID)
	require.Equal(t, "old result", messages[1].Content)
	require.Equal(t, model.RoleTool, messages[2].Role)
	require.Equal(t, "call_2", messages[2].ToolID)
	require.Equal(t, "current result", messages[2].Content)
}

func TestContentRequestProcessor_ToolTranscriptModeKeepsAssistantText(t *testing.T) {
	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			toolTranscriptTestEvent("req1", "inv1", toolTranscriptTestCall("call_1", "I will check."), ""),
			toolTranscriptTestEvent(
				"req1",
				"inv1",
				model.NewToolMessage("call_1", "lookup", "result"),
				model.ObjectTypeToolResponse,
			),
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv2"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
	)
	inv.AgentName = "test-agent"

	messages := NewContentRequestProcessor(
		WithToolTranscriptMode(ToolTranscriptModeOmitPreviousCompleted),
	).getIncrementMessages(inv, time.Time{})

	require.Len(t, messages, 1)
	require.Equal(t, model.RoleAssistant, messages[0].Role)
	require.Equal(t, "I will check.", messages[0].Content)
	require.Empty(t, messages[0].ToolCalls)
}

func TestContentRequestProcessor_ToolTranscriptModeDoesNotCreateAssistantToolTurnPair(t *testing.T) {
	newEvent := func(
		eventID string,
		responseID string,
		msg model.Message,
		object string,
	) event.Event {
		return event.Event{
			ID:           eventID,
			Author:       "test-agent",
			RequestID:    "req1",
			InvocationID: "inv1",
			Version:      event.CurrentVersion,
			Response: &model.Response{
				ID:      responseID,
				Object:  object,
				Choices: []model.Choice{{Message: msg}},
			},
		}
	}
	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			newEvent(
				"completed-call-event",
				"completed-call-response",
				toolTranscriptTestCall("call_1", "old preface"),
				model.ObjectTypeChatCompletion,
			),
			newEvent(
				"completed-result-event",
				"completed-result-response",
				model.NewToolMessage("call_1", "lookup", "result"),
				model.ObjectTypeToolResponse,
			),
			newEvent(
				"incomplete-call-event",
				"incomplete-call-response",
				toolTranscriptTestCall("call_2", ""),
				model.ObjectTypeChatCompletion,
			),
		},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationSession(sess),
		agent.WithInvocationID("inv2"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
	)
	inv.AgentName = "test-agent"

	messages := NewContentRequestProcessor(
		WithToolTranscriptMode(ToolTranscriptModeOmitPreviousCompleted),
	).getIncrementMessages(inv, time.Time{})

	require.Len(t, messages, 2)
	require.Equal(t, model.RoleAssistant, messages[0].Role)
	require.Equal(t, "old preface", messages[0].Content)
	require.Empty(t, messages[0].ToolCalls)
	require.Equal(t, model.RoleAssistant, messages[1].Role)
	require.Empty(t, messages[1].Content)
	require.Len(t, messages[1].ToolCalls, 1)
	require.Equal(t, "call_2", messages[1].ToolCalls[0].ID)
}

func TestContentRequestProcessor_ToolTranscriptModeKeepsUnmatchedResultChoices(t *testing.T) {
	resultEvent := toolTranscriptTestEvent(
		"req1",
		"inv1",
		model.Message{},
		model.ObjectTypeToolResponse,
	)
	resultEvent.Response.Choices = []model.Choice{
		{Message: model.NewToolMessage("call_1", "lookup", "old result")},
		{Message: model.NewToolMessage("call_extra", "lookup", "kept result")},
	}
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv2"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
	)

	events := NewContentRequestProcessor(
		WithToolTranscriptMode(ToolTranscriptModeOmitPreviousCompleted),
	).applyToolTranscriptMode([]event.Event{
		toolTranscriptTestEvent("req1", "inv1", toolTranscriptTestCall("call_1", ""), ""),
		resultEvent,
	}, inv)

	require.Len(t, events, 1)
	require.Len(t, events[0].Response.Choices, 1)
	require.Equal(t, "call_extra", events[0].Response.Choices[0].Message.ToolID)
	require.Equal(t, "kept result", events[0].Response.Choices[0].Message.Content)
}

func TestContentRequestProcessor_ToolTranscriptModeHelperBranches(t *testing.T) {
	inv := agent.NewInvocation(
		agent.WithInvocationID("inv2"),
		agent.WithInvocationRunOptions(agent.RunOptions{RequestID: "req2"}),
	)

	require.False(t, isPreviousToolTranscriptEvent(event.Event{RequestID: "req1"}, nil))
	require.False(t, isPreviousToolTranscriptEvent(
		event.Event{InvocationID: "inv2"},
		agent.NewInvocation(agent.WithInvocationID("inv2")),
	))
	require.False(t, isPreviousToolTranscriptEvent(event.Event{}, &agent.Invocation{}))
	require.True(t, isPreviousToolTranscriptEvent(
		event.Event{InvocationID: "inv1"},
		agent.NewInvocation(agent.WithInvocationID("inv2")),
	))

	require.False(t, allMatchedToolResultsArePrevious(nil, nil, inv))
	require.False(t, allMatchedToolResultsArePrevious(
		[]event.Event{{}},
		[]matchedToolResponseEvent{{eventIndex: 1}},
		inv,
	))

	require.False(t, allToolCallIDsMatched(nil, nil, nil))
	require.False(t, allToolCallIDsMatched(
		[]string{"call_1"},
		[]event.Event{{}},
		[]matchedToolResponseEvent{{eventIndex: 0, choiceIndices: []int{0}}},
	))
	require.False(t, allToolCallIDsMatched(
		[]string{"call_1"},
		[]event.Event{toolTranscriptTestEvent(
			"req1",
			"inv1",
			model.NewToolMessage("call_1", "lookup", "result"),
			model.ObjectTypeToolResponse,
		)},
		[]matchedToolResponseEvent{
			{eventIndex: -1, choiceIndices: []int{0}},
			{eventIndex: 0, choiceIndices: []int{42}},
		},
	))

	_, keep := stripToolCallsFromEvent(event.Event{})
	require.False(t, keep)
	_, keep = omitToolResultChoices(event.Event{}, map[int]struct{}{})
	require.False(t, keep)
}

func toolTranscriptTestCall(id string, content string) model.Message {
	return model.Message{
		Role:    model.RoleAssistant,
		Content: content,
		ToolCalls: []model.ToolCall{
			{
				Type: "function",
				ID:   id,
				Function: model.FunctionDefinitionParam{
					Name:      "lookup",
					Arguments: []byte(`{"q":"status"}`),
				},
			},
		},
	}
}

func toolTranscriptTestEvent(
	requestID string,
	invocationID string,
	msg model.Message,
	object string,
) event.Event {
	return event.Event{
		Author:       "test-agent",
		RequestID:    requestID,
		InvocationID: invocationID,
		Version:      event.CurrentVersion,
		Response: &model.Response{
			Done:    true,
			Object:  object,
			Choices: []model.Choice{{Index: 0, Message: msg}},
		},
	}
}

func TestInsertInvocationMessage(t *testing.T) {
	createInvocation := func(id, requestID, content string) *agent.Invocation {
		return &agent.Invocation{
			InvocationID: id,
			RunOptions: agent.RunOptions{
				RequestID: requestID,
			},
			Message: model.Message{
				Role:    model.RoleUser,
				Content: content,
			},
		}
	}

	createEvent := func(requestID, invocationID string, message *model.Message) event.Event {
		evt := event.Event{
			InvocationID: invocationID,
			RequestID:    requestID,
			Response:     &model.Response{},
		}
		if message != nil {
			evt.Response = &model.Response{
				Choices: []model.Choice{
					{Message: *message},
				},
			}
		}
		return evt
	}

	tests := []struct {
		name       string
		events     []event.Event
		invocation *agent.Invocation
		wantEvents []event.Event
		wantLength int
	}{
		{
			name:       "empty content should return original events unchanged",
			events:     []event.Event{createEvent("req1", "inv1", nil)},
			invocation: createInvocation("inv1", "req1", ""),
			wantEvents: []event.Event{createEvent("req1", "inv1", nil)},
			wantLength: 1,
		},
		{
			name:       "empty events slice with non-empty content should insert new event",
			events:     []event.Event{},
			invocation: createInvocation("inv1", "req1", "Hello"),
			wantEvents: []event.Event{createEvent("req1", "inv1", &model.Message{
				Role:    model.RoleUser,
				Content: "Hello",
			})},
			wantLength: 1,
		},
		{
			name: "should append to end when no matching requestID and invocationID found",
			events: []event.Event{
				createEvent("req1", "inv1", nil),
				createEvent("req1", "inv2", nil),
			},
			invocation: createInvocation("inv3", "req1", "New message"),
			wantLength: 3,
		},
		{
			name: "should insert at correct position when match found",
			events: []event.Event{
				createEvent("req1", "inv1", nil),
				createEvent("req1", "inv2", nil),
				createEvent("req1", "inv3", nil),
			},
			invocation: createInvocation("inv2", "req1", "Inserted message"),
			wantEvents: []event.Event{
				createEvent("req1", "inv1", nil),
				createEvent("req1", "inv2", &model.Message{
					Role:    model.RoleUser,
					Content: "Inserted message",
				}),
				createEvent("req1", "inv2", nil),
				createEvent("req1", "inv3", nil),
			},
			wantLength: 4,
		},
		{
			name: "should handle multiple requestIDs correctly",
			events: []event.Event{
				createEvent("req1", "inv1", nil),
				createEvent("req2", "inv3", nil),
				createEvent("req1", "inv2", nil),
			},
			invocation: createInvocation("inv2", "req1", "Message for inv2"),
			wantEvents: []event.Event{
				createEvent("req1", "inv1", nil),
				createEvent("req2", "inv3", nil),
				createEvent("req1", "inv2", &model.Message{
					Role:    model.RoleUser,
					Content: "Message for inv2",
				}),
				createEvent("req1", "inv2", nil),
			},
			wantLength: 4,
		},
		{
			name:       "nil events slice should be handled",
			events:     nil,
			invocation: createInvocation("inv1", "req1", "Test message"),
			wantLength: 1,
			wantEvents: []event.Event{
				createEvent("req1", "inv1", &model.Message{
					Role:    model.RoleUser,
					Content: "Test message",
				}),
			},
		},
	}

	processor := &ContentRequestProcessor{}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var inputEvents []event.Event
			if tt.events != nil {
				inputEvents = make([]event.Event, len(tt.events))
				copy(inputEvents, tt.events)
			}

			got := processor.insertInvocationMessage(inputEvents, tt.invocation)

			if len(got) != tt.wantLength {
				t.Errorf("insertInvocationMessage() length = %d, want %d", len(got), tt.wantLength)
			}

			if tt.wantEvents != nil {
				if len(got) != len(tt.wantEvents) {
					t.Errorf("insertInvocationMessage() got %d events, want %d", len(got), len(tt.wantEvents))
				} else {
					for i, evt := range got {
						wantEvt := tt.wantEvents[i]
						if evt.InvocationID != wantEvt.InvocationID || evt.RequestID != wantEvt.RequestID {
							t.Errorf("event at index %d mismatch", i)
						}
						if !reflect.DeepEqual(evt.Response, wantEvt.Response) {
							t.Errorf("event at index %d mismatch", i)
						}
					}
				}
			}
		})
	}
}

func TestContentRequestProcessor_getCurrentInvocationMessages(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)

	// Helper to create tool call event
	createToolCallEvent := func(invocationID, author, toolCallID string, ts time.Time) event.Event {
		return event.Event{
			Author:       author,
			InvocationID: invocationID,
			Timestamp:    ts,
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Choices: []model.Choice{
					{
						Message: model.Message{
							Role: model.RoleAssistant,
							ToolCalls: []model.ToolCall{
								{
									ID: toolCallID,
									Function: model.FunctionDefinitionParam{
										Name:      "test_tool",
										Arguments: []byte(`{"arg":"value"}`),
									},
								},
							},
						},
					},
				},
			},
		}
	}

	// Helper to create tool result event
	createToolResultEvent := func(invocationID, author, toolID, content string, ts time.Time) event.Event {
		return event.Event{
			Author:       author,
			InvocationID: invocationID,
			Timestamp:    ts,
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Object: model.ObjectTypeToolResponse,
				Choices: []model.Choice{
					{
						Message: model.Message{
							Role:    model.RoleTool,
							ToolID:  toolID,
							Content: content,
						},
					},
				},
			},
		}
	}

	// Helper to create tool result err event
	createToolResultErrEvent := func(invocationID, author, toolID, errmsg string, ts time.Time) event.Event {
		return event.Event{
			Author:       author,
			InvocationID: invocationID,
			Timestamp:    ts,
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Object: model.ObjectTypeToolResponse,
				Choices: []model.Choice{
					{
						Message: model.Message{
							Role:   model.RoleTool,
							ToolID: toolID,
						},
					},
				},
				Error: &model.ResponseError{
					Message: errmsg,
					Type:    model.ErrorTypeFlowError,
				},
			},
		}
	}

	// Helper to create assistant event
	createAssistantEvent := func(invocationID, author, content string, ts time.Time) event.Event {
		return event.Event{
			Author:       author,
			InvocationID: invocationID,
			Timestamp:    ts,
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Choices: []model.Choice{
					{
						Message: model.Message{
							Role:    model.RoleAssistant,
							Content: content,
						},
					},
				},
			},
		}
	}

	tests := []struct {
		name            string
		sessionEvents   []event.Event
		invocationID    string
		agentName       string
		invMessage      string
		expectedCount   int
		expectedContent []string
	}{
		{
			name:          "nil session returns nil",
			sessionEvents: nil,
			invocationID:  "inv1",
			expectedCount: 0,
		},
		{
			name: "filters events by invocation ID",
			sessionEvents: []event.Event{
				createAssistantEvent("inv1", "agent1", "message from inv1", baseTime),
				createAssistantEvent("inv2", "agent1", "message from inv2", baseTime.Add(time.Second)),
				createAssistantEvent("inv1", "agent1", "another from inv1", baseTime.Add(2*time.Second)),
			},
			invocationID:    "inv1",
			agentName:       "agent1",
			expectedCount:   2,
			expectedContent: []string{"message from inv1", "another from inv1"},
		},
		{
			name: "includes tool call and tool result from current invocation",
			sessionEvents: []event.Event{
				createToolCallEvent("inv1", "agent1", "call1", baseTime),
				createToolResultEvent("inv1", "agent1", "call1", "tool result", baseTime.Add(time.Second)),
			},
			invocationID:  "inv1",
			agentName:     "agent1",
			expectedCount: 2,
		},
		{
			name: "excludes partial events",
			sessionEvents: []event.Event{
				createAssistantEvent("inv1", "agent1", "complete message", baseTime),
				{
					Author:       "agent1",
					InvocationID: "inv1",
					Timestamp:    baseTime.Add(time.Second),
					Version:      event.CurrentVersion,
					Response: &model.Response{
						IsPartial: true,
						Choices: []model.Choice{
							{
								Delta: model.Message{
									Role:    model.RoleAssistant,
									Content: "partial",
								},
							},
						},
					},
				},
			},
			invocationID:    "inv1",
			agentName:       "agent1",
			expectedCount:   1,
			expectedContent: []string{"complete message"},
		},
		{
			name: "excludes events with nil response",
			sessionEvents: []event.Event{
				createAssistantEvent("inv1", "agent1", "valid message", baseTime),
				{
					Author:       "agent1",
					InvocationID: "inv1",
					Timestamp:    baseTime.Add(time.Second),
					Version:      event.CurrentVersion,
					Response:     nil,
				},
			},
			invocationID:    "inv1",
			agentName:       "agent1",
			expectedCount:   1,
			expectedContent: []string{"valid message"},
		},
		{
			name: "inserts invocation message when not present",
			sessionEvents: []event.Event{
				createAssistantEvent("inv1", "agent1", "assistant reply", baseTime),
			},
			invocationID:    "inv1",
			agentName:       "agent1",
			invMessage:      "user query",
			expectedCount:   2,
			expectedContent: []string{"user query", "assistant reply"},
		},
		{
			name: "does not duplicate invocation message if already present",
			sessionEvents: []event.Event{
				{
					Author:       "user",
					InvocationID: "inv1",
					Timestamp:    baseTime,
					Version:      event.CurrentVersion,
					Response: &model.Response{
						Choices: []model.Choice{
							{
								Message: model.Message{
									Role:    model.RoleUser,
									Content: "user query",
								},
							},
						},
					},
				},
				createAssistantEvent("inv1", "agent1", "assistant reply", baseTime.Add(time.Second)),
			},
			invocationID:    "inv1",
			agentName:       "agent1",
			invMessage:      "user query",
			expectedCount:   2,
			expectedContent: []string{"user query", "assistant reply"},
		},
		{
			name: "full ReAct loop scenario - tool calls visible",
			sessionEvents: []event.Event{
				createToolCallEvent("inv1", "subagent", "tc1", baseTime),
				createToolResultEvent("inv1", "subagent", "tc1", "result1", baseTime.Add(time.Second)),
				createAssistantEvent("inv1", "subagent", "thinking...", baseTime.Add(2*time.Second)),
				createToolCallEvent("inv1", "subagent", "tc2", baseTime.Add(3*time.Second)),
				createToolResultEvent("inv1", "subagent", "tc2", "result2", baseTime.Add(4*time.Second)),
			},
			invocationID:  "inv1",
			agentName:     "subagent",
			expectedCount: 5,
		},
		{
			name: "converts foreign agent events",
			sessionEvents: []event.Event{
				createAssistantEvent("inv1", "other_agent", "foreign message", baseTime),
				createAssistantEvent("inv1", "my_agent", "my message", baseTime.Add(time.Second)),
			},
			invocationID:  "inv1",
			agentName:     "my_agent",
			expectedCount: 2,
		},
		{
			name: "fill tool result choice empty content by error",
			sessionEvents: []event.Event{
				createToolCallEvent("inv1", "agent1", "call1", baseTime),
				createToolResultErrEvent("inv1", "agent1", "call1", "call err", baseTime.Add(time.Second)),
			},
			invocationID:    "inv1",
			agentName:       "agent1",
			expectedCount:   2,
			expectedContent: []string{"", "type: flow_error, message: call err"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewContentRequestProcessor()

			var sess *session.Session
			if tt.sessionEvents != nil {
				sess = &session.Session{
					Events:  tt.sessionEvents,
					EventMu: sync.RWMutex{},
				}
			}

			inv := &agent.Invocation{
				InvocationID: tt.invocationID,
				AgentName:    tt.agentName,
				Session:      sess,
				Message: model.Message{
					Role:    model.RoleUser,
					Content: tt.invMessage,
				},
			}

			messages := p.getCurrentInvocationMessages(inv)

			assert.Len(t, messages, tt.expectedCount, "unexpected message count")

			if len(tt.expectedContent) > 0 {
				for i, expected := range tt.expectedContent {
					if i < len(messages) {
						assert.Equal(t, expected, messages[i].Content,
							"message %d content mismatch", i)
					}
				}
			}
		})
	}
}

func TestContentRequestProcessor_getCurrentInvocationMessages_IsolatedSubagent(t *testing.T) {
	// This test specifically validates the fix for isolated subagent tool history.
	// When a subagent runs with include_contents=none (isolated mode), it should
	// still see its own tool calls and results within the current invocation.
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)

	// Simulate a session with events from both parent and subagent invocations
	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			// Parent invocation events (should be excluded)
			{
				Author:       "parent_agent",
				InvocationID: "parent_inv",
				Timestamp:    baseTime,
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Choices: []model.Choice{
						{Message: model.Message{Role: model.RoleAssistant, Content: "parent message"}},
					},
				},
			},
			// Subagent's first tool call
			{
				Author:       "subagent",
				InvocationID: "subagent_inv",
				Timestamp:    baseTime.Add(time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								Role: model.RoleAssistant,
								ToolCalls: []model.ToolCall{
									{
										ID: "tool_call_1",
										Function: model.FunctionDefinitionParam{
											Name:      "search",
											Arguments: []byte(`{"query":"test"}`),
										},
									},
								},
							},
						},
					},
				},
			},
			// Subagent's first tool result
			{
				Author:       "subagent",
				InvocationID: "subagent_inv",
				Timestamp:    baseTime.Add(2 * time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Object: model.ObjectTypeToolResponse,
					Choices: []model.Choice{
						{
							Message: model.Message{
								Role:    model.RoleTool,
								ToolID:  "tool_call_1",
								Content: "search result",
							},
						},
					},
				},
			},
		},
	}

	p := NewContentRequestProcessor()
	inv := &agent.Invocation{
		InvocationID: "subagent_inv",
		AgentName:    "subagent",
		Session:      sess,
		Message: model.Message{
			Role:    model.RoleUser,
			Content: "do something",
		},
	}

	messages := p.getCurrentInvocationMessages(inv)

	// Should have: user message + tool call + tool result = 3 messages
	// (or 2 if user message is inserted differently)
	assert.GreaterOrEqual(t, len(messages), 2, "should include tool call and result")

	// Verify tool call is present
	hasToolCall := false
	hasToolResult := false
	for _, msg := range messages {
		if len(msg.ToolCalls) > 0 {
			hasToolCall = true
		}
		if msg.Role == model.RoleTool && msg.ToolID != "" {
			hasToolResult = true
		}
	}

	assert.True(t, hasToolCall, "should include tool call message")
	assert.True(t, hasToolResult, "should include tool result message")
}

func TestContentRequestProcessor_getCurrentInvocationMessages_MixedToolContinuationPreservesRoundResults(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	createEvent := func(requestID string, ts time.Time, msg model.Message, object string) event.Event {
		return event.Event{
			Author:       "subagent",
			RequestID:    requestID,
			InvocationID: "subagent_inv",
			Timestamp:    ts,
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done:    true,
				Object:  object,
				Choices: []model.Choice{{Index: 0, Message: msg}},
			},
		}
	}
	toolCallMsg := model.Message{
		Role: model.RoleAssistant,
		ToolCalls: []model.ToolCall{
			{
				Type: "function",
				ID:   "call_calc",
				Function: model.FunctionDefinitionParam{
					Name:      "calculator",
					Arguments: []byte(`{"a":17,"b":25,"operation":"add"}`),
				},
			},
			{
				Type: "function",
				ID:   "call_external",
				Function: model.FunctionDefinitionParam{
					Name:      "external_note",
					Arguments: []byte(`{"topic":"mixed-tools-demo"}`),
				},
			},
		},
	}
	calculatorResult := model.Message{
		Role:     model.RoleTool,
		ToolID:   "call_calc",
		ToolName: "calculator",
		Content:  `{"result":42}`,
	}
	externalResult := model.Message{
		Role:     model.RoleTool,
		ToolID:   "call_external",
		ToolName: "external_note",
		Content:  "verified-by-caller",
	}
	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			createEvent("req1", baseTime, toolCallMsg, ""),
			createEvent("req1", baseTime.Add(time.Second), calculatorResult, model.ObjectTypeToolResponse),
			createEvent("req2", baseTime.Add(2*time.Second), model.Message{Role: model.RoleAssistant, Content: "waiting for external tool"}, ""),
			createEvent("req2", baseTime.Add(3*time.Second), externalResult, model.ObjectTypeToolResponse),
		},
	}
	inv := &agent.Invocation{
		InvocationID: "subagent_inv",
		AgentName:    "subagent",
		Session:      sess,
	}
	inv.RunOptions.RequestID = "req2"
	p := NewContentRequestProcessor()
	messages := p.getCurrentInvocationMessages(inv)
	require.Len(t, messages, 3)
	require.Equal(t, model.RoleAssistant, messages[0].Role)
	require.Len(t, messages[0].ToolCalls, 2)
	assert.ElementsMatch(t, []string{"call_calc", "call_external"}, []string{messages[0].ToolCalls[0].ID, messages[0].ToolCalls[1].ID})
	require.Equal(t, model.RoleTool, messages[1].Role)
	require.Equal(t, "call_calc", messages[1].ToolID)
	require.Equal(t, `{"result":42}`, messages[1].Content)
	require.Equal(t, model.RoleTool, messages[2].Role)
	require.Equal(t, "call_external", messages[2].ToolID)
	require.Equal(t, "verified-by-caller", messages[2].Content)
}

func TestContentRequestProcessor_getCurrentInvocationMessages_ReasoningContentDiscardPreviousTurns(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)

	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			{
				Author:       "agent1",
				RequestID:    "req1",
				InvocationID: "inv1",
				Timestamp:    baseTime,
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								Role:             model.RoleAssistant,
								Content:          "step1",
								ReasoningContent: "think1",
							},
						},
					},
				},
			},
			{
				Author:       "agent1",
				RequestID:    "req2",
				InvocationID: "inv1",
				Timestamp:    baseTime.Add(time.Second),
				Version:      event.CurrentVersion,
				Response: &model.Response{
					Choices: []model.Choice{
						{
							Message: model.Message{
								Role:             model.RoleAssistant,
								Content:          "step2",
								ReasoningContent: "think2",
							},
						},
					},
				},
			},
		},
	}

	p := NewContentRequestProcessor()
	inv := &agent.Invocation{
		InvocationID: "inv1",
		AgentName:    "agent1",
		Session:      sess,
		RunOptions: agent.RunOptions{
			RequestID: "req2",
		},
	}

	messages := p.getCurrentInvocationMessages(inv)
	assert.Len(t, messages, 2)
	assert.Equal(t, "", messages[0].ReasoningContent, "previous turn reasoning should be discarded")
	assert.Equal(t, "think2", messages[1].ReasoningContent, "current turn reasoning should be preserved")
}

func TestContentRequestProcessor_getCurrentInvocationMessages_ReasoningContentKeepsToolCallTurns(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	createEvent := func(requestID string, ts time.Time, msg model.Message, object string) event.Event {
		return event.Event{
			Author:       "agent1",
			RequestID:    requestID,
			InvocationID: "inv1",
			Timestamp:    ts,
			Version:      event.CurrentVersion,
			Response: &model.Response{
				Done:    true,
				Object:  object,
				Choices: []model.Choice{{Index: 0, Message: msg}},
			},
		}
	}

	sess := &session.Session{
		EventMu: sync.RWMutex{},
		Events: []event.Event{
			createEvent("req1", baseTime, model.Message{
				Role:             model.RoleAssistant,
				Content:          "I need to call a tool",
				ReasoningContent: "think before tool",
				ToolCalls: []model.ToolCall{
					{
						ID: "call_weather",
						Function: model.FunctionDefinitionParam{
							Name:      "get_weather",
							Arguments: []byte(`{"city":"Hangzhou"}`),
						},
					},
				},
			}, ""),
			createEvent("req1", baseTime.Add(time.Second), model.Message{
				Role:    model.RoleTool,
				ToolID:  "call_weather",
				Content: `{"condition":"cloudy"}`,
			}, model.ObjectTypeToolResponse),
			createEvent("req1", baseTime.Add(2*time.Second), model.Message{
				Role:             model.RoleAssistant,
				Content:          "It is cloudy.",
				ReasoningContent: "think after tool",
			}, ""),
			createEvent("req2", baseTime.Add(3*time.Second), model.Message{
				Role:             model.RoleAssistant,
				Content:          "new turn",
				ReasoningContent: "current think",
			}, ""),
		},
	}

	p := NewContentRequestProcessor()
	inv := &agent.Invocation{
		InvocationID: "inv1",
		AgentName:    "agent1",
		Session:      sess,
		RunOptions: agent.RunOptions{
			RequestID: "req2",
		},
	}

	messages := p.getCurrentInvocationMessages(inv)
	require.Len(t, messages, 4)
	assert.Equal(t, "think before tool", messages[0].ReasoningContent)
	assert.Equal(t, "think after tool", messages[2].ReasoningContent)
	assert.Equal(t, "current think", messages[3].ReasoningContent)
}

func TestContentRequestProcessor_ProcessReasoningContent(t *testing.T) {
	tests := []struct {
		name                string
		mode                string
		msg                 model.Message
		messageRequestID    string
		currentRequestID    string
		requestHasToolCalls bool
		wantReasoning       string
	}{
		{
			name: "keep_all mode preserves reasoning content",
			mode: ReasoningContentModeKeepAll,
			msg: model.Message{
				Role:             model.RoleAssistant,
				Content:          "final answer",
				ReasoningContent: "thinking process",
			},
			messageRequestID: "req-1",
			currentRequestID: "req-2",
			wantReasoning:    "thinking process",
		},
		{
			name: "default mode (empty) uses discard_previous_turns behavior",
			mode: "",
			msg: model.Message{
				Role:             model.RoleAssistant,
				Content:          "final answer",
				ReasoningContent: "thinking process",
			},
			messageRequestID: "req-1",
			currentRequestID: "req-2",
			wantReasoning:    "", // Previous request's reasoning is discarded.
		},
		{
			name: "default mode (empty) keeps previous request reasoning when request has tool calls",
			mode: "",
			msg: model.Message{
				Role:             model.RoleAssistant,
				Content:          "final answer",
				ReasoningContent: "thinking process",
			},
			messageRequestID:    "req-1",
			currentRequestID:    "req-2",
			requestHasToolCalls: true,
			wantReasoning:       "thinking process",
		},
		{
			name: "default mode (empty) keeps current request reasoning",
			mode: "",
			msg: model.Message{
				Role:             model.RoleAssistant,
				Content:          "final answer",
				ReasoningContent: "thinking process",
			},
			messageRequestID: "req-1",
			currentRequestID: "req-1",
			wantReasoning:    "thinking process", // Current request's reasoning is kept.
		},
		{
			name: "discard_all mode removes all reasoning content",
			mode: ReasoningContentModeDiscardAll,
			msg: model.Message{
				Role:             model.RoleAssistant,
				Content:          "final answer",
				ReasoningContent: "thinking process",
			},
			messageRequestID: "req-1",
			currentRequestID: "req-1",
			wantReasoning:    "",
		},
		{
			name: "discard_previous_turns keeps current request reasoning",
			mode: ReasoningContentModeDiscardPreviousTurns,
			msg: model.Message{
				Role:             model.RoleAssistant,
				Content:          "final answer",
				ReasoningContent: "current thinking",
			},
			messageRequestID: "req-1",
			currentRequestID: "req-1",
			wantReasoning:    "current thinking",
		},
		{
			name: "discard_previous_turns removes previous request reasoning",
			mode: ReasoningContentModeDiscardPreviousTurns,
			msg: model.Message{
				Role:             model.RoleAssistant,
				Content:          "final answer",
				ReasoningContent: "old thinking",
			},
			messageRequestID: "req-1",
			currentRequestID: "req-2",
			wantReasoning:    "",
		},
		{
			name: "user message is not processed",
			mode: ReasoningContentModeDiscardAll,
			msg: model.Message{
				Role:             model.RoleUser,
				Content:          "user message",
				ReasoningContent: "should not be touched",
			},
			messageRequestID: "req-1",
			currentRequestID: "req-2",
			wantReasoning:    "should not be touched",
		},
		{
			name: "empty reasoning content is unchanged",
			mode: ReasoningContentModeDiscardAll,
			msg: model.Message{
				Role:             model.RoleAssistant,
				Content:          "final answer",
				ReasoningContent: "",
			},
			messageRequestID: "req-1",
			currentRequestID: "req-2",
			wantReasoning:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &ContentRequestProcessor{
				ReasoningContentMode: tt.mode,
			}
			result := p.processReasoningContent(
				tt.msg,
				tt.messageRequestID,
				tt.currentRequestID,
				tt.requestHasToolCalls,
			)
			assert.Equal(t, tt.wantReasoning, result.ReasoningContent,
				"processReasoningContent() reasoning = %v, want %v",
				result.ReasoningContent, tt.wantReasoning)
		})
	}
}

func TestContentRequestProcessor_IsEmptyAssistantMessage(t *testing.T) {
	assert.True(t, message.IsEmptyAssistantMessage(model.Message{
		Role: model.RoleAssistant,
	}))
	assert.True(t, message.IsEmptyAssistantMessage(model.Message{
		Role:             model.RoleAssistant,
		ReasoningContent: "thinking without visible payload",
	}))
	assert.False(t, message.IsEmptyAssistantMessage(model.Message{
		Role:    model.RoleAssistant,
		Content: "visible content",
	}))
	assert.False(t, message.IsEmptyAssistantMessage(model.Message{
		Role: model.RoleAssistant,
		ToolCalls: []model.ToolCall{
			{ID: "call_1"},
		},
	}))
	assert.False(t, message.IsEmptyAssistantMessage(model.Message{
		Role: model.RoleAssistant,
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText},
		},
	}))
	assert.False(t, message.IsEmptyAssistantMessage(model.Message{
		Role: model.RoleUser,
	}))
}

func TestContentRequestProcessor_WithReasoningContentMode(t *testing.T) {
	tests := []struct {
		name         string
		mode         string
		expectedMode string
	}{
		{
			name:         "set keep_all mode",
			mode:         ReasoningContentModeKeepAll,
			expectedMode: ReasoningContentModeKeepAll,
		},
		{
			name:         "set discard_previous_turns mode",
			mode:         ReasoningContentModeDiscardPreviousTurns,
			expectedMode: ReasoningContentModeDiscardPreviousTurns,
		},
		{
			name:         "set discard_all mode",
			mode:         ReasoningContentModeDiscardAll,
			expectedMode: ReasoningContentModeDiscardAll,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewContentRequestProcessor(
				WithReasoningContentMode(tt.mode),
			)
			assert.Equal(t, tt.expectedMode, p.ReasoningContentMode,
				"WithReasoningContentMode() mode = %v, want %v",
				p.ReasoningContentMode, tt.expectedMode)
		})
	}
}

func TestContentRequestProcessor_WithToolTranscriptMode(t *testing.T) {
	tests := []struct {
		name         string
		mode         ToolTranscriptMode
		expectedMode ToolTranscriptMode
	}{
		{
			name:         "set keep_all mode",
			mode:         ToolTranscriptModeKeepAll,
			expectedMode: ToolTranscriptModeKeepAll,
		},
		{
			name:         "set omit_previous_completed mode",
			mode:         ToolTranscriptModeOmitPreviousCompleted,
			expectedMode: ToolTranscriptModeOmitPreviousCompleted,
		},
		{
			name:         "unknown mode falls back to keep_all",
			mode:         ToolTranscriptMode("unknown"),
			expectedMode: ToolTranscriptModeKeepAll,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewContentRequestProcessor(
				WithToolTranscriptMode(tt.mode),
			)
			assert.Equal(t, tt.expectedMode, p.ToolTranscriptMode,
				"WithToolTranscriptMode() mode = %v, want %v",
				p.ToolTranscriptMode, tt.expectedMode)
		})
	}
}

func TestContentRequestProcessor_GetIncrementMessagesWithReasoningContent(t *testing.T) {
	baseTime := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)

	// Helper to create an assistant event with reasoning content.
	createAssistantEvent := func(
		requestID, content, reasoning string,
		timestamp time.Time,
	) event.Event {
		return event.Event{
			Author:    "assistant",
			RequestID: requestID,
			FilterKey: "test-filter",
			Timestamp: timestamp,
			Version:   event.CurrentVersion,
			Response: &model.Response{
				Choices: []model.Choice{
					{
						Message: model.Message{
							Role:             model.RoleAssistant,
							Content:          content,
							ReasoningContent: reasoning,
						},
					},
				},
			},
		}
	}

	tests := []struct {
		name                 string
		mode                 string
		events               []event.Event
		currentRequestID     string
		expectedReasonings   []string
		expectedMessageCount int
	}{
		{
			name: "keep_all preserves all reasoning",
			mode: ReasoningContentModeKeepAll,
			events: []event.Event{
				createAssistantEvent("req-1", "answer1", "thinking1", baseTime.Add(time.Second)),
				createAssistantEvent("req-2", "answer2", "thinking2", baseTime.Add(2*time.Second)),
			},
			currentRequestID:     "req-2",
			expectedReasonings:   []string{"thinking1", "thinking2"},
			expectedMessageCount: 2,
		},
		{
			name: "discard_previous_turns keeps only current request reasoning",
			mode: ReasoningContentModeDiscardPreviousTurns,
			events: []event.Event{
				createAssistantEvent("req-1", "answer1", "thinking1", baseTime.Add(time.Second)),
				createAssistantEvent("req-2", "answer2", "thinking2", baseTime.Add(2*time.Second)),
			},
			currentRequestID:     "req-2",
			expectedReasonings:   []string{"", "thinking2"},
			expectedMessageCount: 2,
		},
		{
			name: "discard_all removes all reasoning",
			mode: ReasoningContentModeDiscardAll,
			events: []event.Event{
				createAssistantEvent("req-1", "answer1", "thinking1", baseTime.Add(time.Second)),
				createAssistantEvent("req-2", "answer2", "thinking2", baseTime.Add(2*time.Second)),
			},
			currentRequestID:     "req-2",
			expectedReasonings:   []string{"", ""},
			expectedMessageCount: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sess := &session.Session{
				Events: tt.events,
			}

			inv := agent.NewInvocation(
				agent.WithInvocationEventFilterKey("test-filter"),
				agent.WithInvocationSession(sess),
				agent.WithInvocationRunOptions(agent.RunOptions{
					RequestID: tt.currentRequestID,
				}),
			)

			p := NewContentRequestProcessor(
				WithReasoningContentMode(tt.mode),
			)

			messages := p.getIncrementMessages(inv, time.Time{})

			assert.Equal(t, tt.expectedMessageCount, len(messages),
				"expected %d messages, got %d", tt.expectedMessageCount, len(messages))

			for i, msg := range messages {
				if i < len(tt.expectedReasonings) {
					assert.Equal(t, tt.expectedReasonings[i], msg.ReasoningContent,
						"message %d: expected reasoning %q, got %q",
						i, tt.expectedReasonings[i], msg.ReasoningContent)
				}
			}
		})
	}
}

func TestWithSummaryFormatter(t *testing.T) {
	// Test that WithSummaryFormatter option sets the SummaryFormatter field.
	formatter := func(summary string) string {
		return "Custom: " + summary
	}
	p := NewContentRequestProcessor(WithSummaryFormatter(formatter))
	assert.NotNil(t, p.SummaryFormatter, "SummaryFormatter should be set")

	// Verify the custom formatter is used.
	result := p.formatSummary("test summary")
	assert.Equal(t, "Custom: test summary", result,
		"formatSummary should use custom formatter")
}

func TestContentRequestProcessor_FormatSummary_CustomFormatter(t *testing.T) {
	// Test custom formatter is invoked when calling formatSummary.
	formatter := func(summary string) string {
		return "[CUSTOM] " + summary + " [END]"
	}
	p := NewContentRequestProcessor(WithSummaryFormatter(formatter))

	result := p.formatSummary("test content")
	expected := "[CUSTOM] test content [END]"
	assert.Equal(t, expected, result,
		"custom formatter should wrap summary with custom markers")
}

func TestContentRequestProcessor_FormatSummary_DefaultFormatter(t *testing.T) {
	// Test that default formatter is used when SummaryFormatter is nil.
	p := NewContentRequestProcessor()
	assert.Nil(t, p.SummaryFormatter,
		"SummaryFormatter should be nil by default")

	summary := "test summary"
	result := p.formatSummary(summary)

	// Default formatter wraps with specific format.
	assert.Contains(t, result, "test summary",
		"default formatter should contain original summary")
	assert.Contains(t, result,
		"Here is a brief summary of your previous interactions",
		"default formatter should contain header")
	assert.Contains(t, result, "<summary_of_previous_interactions>",
		"default formatter should use XML tags")
}

func TestContentRequestProcessor_AnnotatesUserFileInputs(t *testing.T) {
	p := NewContentRequestProcessor()

	const (
		invocationID = "inv"
		pdfMimeType  = "application/pdf"
		fileAName    = "a.pdf"
		fileBName    = "b.pdf"
	)

	userMsg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeFile,
				File: &model.File{
					Name:     fileAName,
					Data:     []byte("a"),
					MimeType: pdfMimeType,
				},
			},
			{
				Type: model.ContentTypeFile,
				File: &model.File{
					Name:     fileBName,
					Data:     []byte("b"),
					MimeType: pdfMimeType,
				},
			},
		},
	}
	ev := event.NewResponseEvent(invocationID, "user", &model.Response{
		Choices: []model.Choice{{Message: userMsg}},
	})
	inv := &agent.Invocation{
		InvocationID: invocationID,
		AgentName:    "agent",
		Session: &session.Session{
			Events: []event.Event{*ev},
		},
	}
	req := &model.Request{}
	ch := make(chan *event.Event, 1)
	p.ProcessRequest(context.Background(), inv, req, ch)

	if !assert.Len(t, req.Messages, 1) {
		return
	}
	msg := req.Messages[0]
	assert.Equal(t, model.RoleUser, msg.Role)

	if !assert.GreaterOrEqual(t, len(msg.ContentParts), 3) {
		return
	}
	first := msg.ContentParts[0]
	assert.Equal(t, model.ContentTypeText, first.Type)
	if assert.NotNil(t, first.Text) {
		assert.Contains(t, *first.Text, attachedFilesAnnotationPrefix)
		assert.Contains(t, *first.Text, fileAName)
		assert.Contains(t, *first.Text, fileBName)
	}

	fileParts := 0
	for _, part := range msg.ContentParts {
		if part.Type == model.ContentTypeFile && part.File != nil {
			fileParts++
		}
	}
	assert.Equal(t, 2, fileParts)
}

func TestContentRequestProcessor_AnnotatesUserFileInputs_ArtifactRef(t *testing.T) {
	p := NewContentRequestProcessor()

	const (
		invocationID = "inv"
		fileARef     = "artifact://uploads/a.pdf@0"
		fileBRef     = "artifact://uploads/b.pdf@0"
	)

	userMsg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeFile,
				File: &model.File{
					FileID: fileARef,
				},
			},
			{
				Type: model.ContentTypeFile,
				File: &model.File{
					FileID: fileBRef,
				},
			},
		},
	}
	ev := event.NewResponseEvent(invocationID, "user", &model.Response{
		Choices: []model.Choice{{Message: userMsg}},
	})
	inv := &agent.Invocation{
		InvocationID: invocationID,
		AgentName:    "agent",
		Session: &session.Session{
			Events: []event.Event{*ev},
		},
	}
	req := &model.Request{}
	ch := make(chan *event.Event, 1)
	p.ProcessRequest(context.Background(), inv, req, ch)

	if !assert.Len(t, req.Messages, 1) {
		return
	}
	msg := req.Messages[0]
	assert.Equal(t, model.RoleUser, msg.Role)

	if !assert.GreaterOrEqual(t, len(msg.ContentParts), 3) {
		return
	}
	first := msg.ContentParts[0]
	assert.Equal(t, model.ContentTypeText, first.Type)
	if assert.NotNil(t, first.Text) {
		assert.Contains(t, *first.Text, attachedFilesAnnotationPrefix)
		assert.Contains(t, *first.Text, "a.pdf")
		assert.Contains(t, *first.Text, "b.pdf")
		assert.NotContains(t, *first.Text, "upload_1")
	}

	fileParts := 0
	for _, part := range msg.ContentParts {
		if part.Type == model.ContentTypeFile && part.File != nil {
			fileParts++
		}
	}
	assert.Equal(t, 2, fileParts)
}

func TestContentRequestProcessor_AnnotatesUserFileInputs_HostRef(t *testing.T) {
	p := NewContentRequestProcessor()

	const invocationID = "inv"

	userMsg := model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeFile,
				File: &model.File{
					Name:     "report.pdf",
					FileID:   "host:///tmp/openclaw/report.pdf",
					MimeType: "application/pdf",
				},
			},
		},
	}
	ev := event.NewResponseEvent(invocationID, "user", &model.Response{
		Choices: []model.Choice{{Message: userMsg}},
	})
	inv := &agent.Invocation{
		InvocationID: invocationID,
		AgentName:    "agent",
		Session: &session.Session{
			Events: []event.Event{*ev},
		},
	}
	req := &model.Request{}
	ch := make(chan *event.Event, 1)
	p.ProcessRequest(context.Background(), inv, req, ch)

	if !assert.Len(t, req.Messages, 1) {
		return
	}
	first := req.Messages[0].ContentParts[0]
	if assert.NotNil(t, first.Text) {
		assert.Contains(t, *first.Text, "report.pdf")
		assert.Contains(t, *first.Text, "application/pdf")
		assert.NotContains(t, *first.Text, "/tmp/openclaw/report.pdf")
	}
}

func TestCloneEventForContentSnapshotAllowsNilResponse(t *testing.T) {
	const (
		eventID      = "event-1"
		toolCallID   = "call-1"
		otherCallID  = "call-2"
		stateKey     = "state"
		stateValue   = "value"
		changedValue = 'x'
	)
	evt := event.Event{
		ID: eventID,
		LongRunningToolIDs: map[string]struct{}{
			toolCallID: {},
		},
		StateDelta: map[string][]byte{
			stateKey: []byte(stateValue),
		},
	}

	cloned := cloneEventForContentSnapshot(evt)

	require.Nil(t, cloned.Response)
	cloned.LongRunningToolIDs[otherCallID] = struct{}{}
	cloned.StateDelta[stateKey][0] = changedValue
	assert.NotContains(t, evt.LongRunningToolIDs, otherCallID)
	assert.Equal(t, stateValue, string(evt.StateDelta[stateKey]))
}

func TestFileNameFromArtifactRef_EdgeCases(t *testing.T) {
	t.Run("non-artifact ref returns empty", func(t *testing.T) {
		assert.Equal(t, "", fileNameFromArtifactRef("file-123"))
	})

	t.Run("name with @ is supported", func(t *testing.T) {
		ref := fileref.ArtifactPrefix + "uploads/a@x"
		assert.Equal(t, "a@x", fileNameFromArtifactRef(ref))
	})

	t.Run("name with @ + version is supported", func(t *testing.T) {
		ref := fileref.ArtifactPrefix +
			"uploads/skey=@crypt_abc.jpeg@0"
		assert.Equal(t, "skey=@crypt_abc.jpeg",
			fileNameFromArtifactRef(ref))
	})

	t.Run("invalid base returns empty", func(t *testing.T) {
		ref := fileref.ArtifactPrefix + "..@0"
		assert.Equal(t, "", fileNameFromArtifactRef(ref))
	})
}

func TestAnnotationRefDisplay_EdgeCases(t *testing.T) {
	t.Run("absolute path is hidden", func(t *testing.T) {
		assert.Equal(t, "", annotationRefDisplay("/tmp/a.pdf"))
	})

	t.Run("host ref stays hidden", func(t *testing.T) {
		assert.Equal(t, "", annotationRefDisplay("host:///tmp/a.pdf"))
	})

	t.Run("provider file id stays hidden", func(t *testing.T) {
		assert.Equal(t, "", annotationRefDisplay("file-123"))
	})
}
