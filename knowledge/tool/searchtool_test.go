//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package tool

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	internaltool "trpc.group/trpc-go/trpc-agent-go/internal/tool"
	"trpc.group/trpc-go/trpc-agent-go/internal/toolcall"
	"trpc.group/trpc-go/trpc-agent-go/knowledge"
	"trpc.group/trpc-go/trpc-agent-go/knowledge/document"
	"trpc.group/trpc-go/trpc-agent-go/knowledge/searchfilter"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	ctool "trpc.group/trpc-go/trpc-agent-go/tool"
)

// stubKnowledge implements the knowledge.Knowledge interface for testing.
// It can be configured to return a predetermined result or error.

type stubKnowledge struct {
	result  *knowledge.SearchResult
	err     error
	capture func(*knowledge.SearchRequest)
}

func (s stubKnowledge) Search(ctx context.Context, req *knowledge.SearchRequest) (*knowledge.SearchResult, error) {
	if s.capture != nil {
		s.capture(req)
	}
	return s.result, s.err
}

func marshalArgs(t *testing.T, query string) []byte {
	t.Helper()
	bts, err := json.Marshal(&KnowledgeSearchRequest{Query: query})
	require.NoError(t, err)
	return bts
}

func marshalArgsWithFilter(t *testing.T, query string, filter *searchfilter.UniversalFilterCondition) []byte {
	t.Helper()
	bts, err := json.Marshal(&KnowledgeSearchRequestWithFilter{Query: query, Filter: filter})
	require.NoError(t, err)
	return bts
}

func historyEvent(message model.Message, partial bool) event.Event {
	evt := event.NewResponseEvent(
		"inv",
		string(message.Role),
		&model.Response{
			IsPartial: partial,
			Choices:   []model.Choice{{Message: message}},
		},
	)
	return *evt
}

func TestSearchContextFromInvocationEmpty(t *testing.T) {
	history, userID, sessionID := searchContextFromInvocation(nil)
	require.Nil(t, history)
	require.Empty(t, userID)
	require.Empty(t, sessionID)

	invocation := agent.NewInvocation()
	history, userID, sessionID = searchContextFromInvocation(invocation)
	require.Nil(t, history)
	require.Empty(t, userID)
	require.Empty(t, sessionID)
}

func TestConversationMessageFromEvent(t *testing.T) {
	toolCallEvent := event.NewResponseEvent(
		"inv",
		"assistant",
		&model.Response{
			Choices: []model.Choice{{
				Message: model.Message{
					Role:      model.RoleAssistant,
					ToolCalls: []model.ToolCall{{ID: "call-1"}},
				},
			}},
		},
	)
	multiChoiceEvent := event.NewResponseEvent(
		"inv",
		"assistant",
		&model.Response{
			Choices: []model.Choice{
				{Message: model.Message{Role: model.RoleSystem, Content: "system"}},
				{Message: model.NewAssistantMessage(" answer ")},
			},
		},
	)
	contentPartsText := "from content parts"
	contentPartsEvent := historyEvent(model.Message{
		Role:         model.RoleUser,
		ContentParts: []model.ContentPart{{Type: model.ContentTypeText, Text: &contentPartsText}},
	}, false)
	multiPartA := "first part"
	multiPartB := "second part"
	multiTextPartsEvent := historyEvent(model.Message{
		Role: model.RoleUser,
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText, Text: &multiPartA},
			{Type: model.ContentTypeImage, Image: &model.Image{URL: "http://img"}},
			{Type: model.ContentTypeText, Text: &multiPartB},
		},
	}, false)
	validEvent := historyEvent(model.NewUserMessage(" question "), false)
	tests := []struct {
		name   string
		evt    *event.Event
		want   knowledge.ConversationMessage
		wantOK bool
	}{
		{
			name:   "nil event",
			evt:    nil,
			wantOK: false,
		},
		{
			name:   "nil response",
			evt:    &event.Event{},
			wantOK: false,
		},
		{
			name:   "partial response",
			evt:    ptrEvent(historyEvent(model.NewUserMessage("partial"), true)),
			wantOK: false,
		},
		{
			name:   "tool call response",
			evt:    toolCallEvent,
			wantOK: false,
		},
		{
			name:   "tool result response",
			evt:    ptrEvent(historyEvent(model.NewToolMessage("tool-1", "knowledge_search", "result"), false)),
			wantOK: false,
		},
		{
			name:   "unsupported role",
			evt:    ptrEvent(historyEvent(model.Message{Role: model.RoleSystem, Content: "system"}, false)),
			wantOK: false,
		},
		{
			name:   "empty content",
			evt:    ptrEvent(historyEvent(model.NewAssistantMessage(" "), false)),
			wantOK: false,
		},
		{
			name: "empty content with text content parts",
			evt:  &contentPartsEvent,
			want: knowledge.ConversationMessage{
				Role:      "user",
				Content:   "from content parts",
				Timestamp: contentPartsEvent.Timestamp.Unix(),
			},
			wantOK: true,
		},
		{
			name: "empty content with multiple text content parts",
			evt:  &multiTextPartsEvent,
			want: knowledge.ConversationMessage{
				Role:      "user",
				Content:   "first part\nsecond part",
				Timestamp: multiTextPartsEvent.Timestamp.Unix(),
			},
			wantOK: true,
		},
		{
			name: "multi choice uses first valid message",
			evt:  multiChoiceEvent,
			want: knowledge.ConversationMessage{
				Role:      "assistant",
				Content:   "answer",
				Timestamp: multiChoiceEvent.Timestamp.Unix(),
			},
			wantOK: true,
		},
		{
			name: "valid user message",
			evt:  &validEvent,
			want: knowledge.ConversationMessage{
				Role:      "user",
				Content:   "question",
				Timestamp: validEvent.Timestamp.Unix(),
			},
			wantOK: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := conversationMessageFromEvent(tt.evt)
			require.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				require.Equal(t, tt.want, got)
			}
		})
	}
}

func ptrEvent(evt event.Event) *event.Event {
	return &evt
}

func TestKnowledgeSearchTool(t *testing.T) {
	t.Run("empty query", func(t *testing.T) {
		kb := stubKnowledge{}
		searchTool := NewKnowledgeSearchTool(kb)
		_, err := searchTool.(ctool.CallableTool).Call(context.Background(), marshalArgs(t, ""))
		require.Error(t, err)
		require.Contains(t, err.Error(), "query cannot be empty")
	})

	t.Run("search error", func(t *testing.T) {
		kb := stubKnowledge{err: errors.New("boom")}
		searchTool := NewKnowledgeSearchTool(kb)
		_, err := searchTool.(ctool.CallableTool).Call(context.Background(), marshalArgs(t, "hello"))
		require.Error(t, err)
		require.Contains(t, err.Error(), "search failed")
	})

	t.Run("no result", func(t *testing.T) {
		kb := stubKnowledge{}
		searchTool := NewKnowledgeSearchTool(kb)
		_, err := searchTool.(ctool.CallableTool).Call(context.Background(), marshalArgs(t, "hello"))
		require.Error(t, err)
		require.Contains(t, err.Error(), "no relevant information found")
	})

	t.Run("success", func(t *testing.T) {
		kb := stubKnowledge{result: &knowledge.SearchResult{
			Documents: []*knowledge.Result{
				{
					Document: &document.Document{ID: "doc-1", Content: "foo", Metadata: map[string]any{"source": "test"}},
					Score:    0.9,
				},
			},
		}}
		searchTool := NewKnowledgeSearchTool(kb)
		res, err := searchTool.(ctool.CallableTool).Call(context.Background(), marshalArgs(t, "hello"))
		require.NoError(t, err)
		rsp := res.(*KnowledgeSearchResponse)
		require.Len(t, rsp.Documents, 1)
		require.Equal(t, "doc-1", rsp.Documents[0].ID)
		require.Equal(t, "foo", rsp.Documents[0].Text)
		require.Equal(t, 0.9, rsp.Documents[0].Score)
		require.Equal(t, "test", rsp.Documents[0].Metadata["source"])
		require.Contains(t, rsp.Message, "Found 1 relevant document")
	})

	t.Run("passes invocation session context", func(t *testing.T) {
		var captured *knowledge.SearchRequest
		kb := stubKnowledge{
			result: &knowledge.SearchResult{
				Documents: []*knowledge.Result{
					{Document: &document.Document{Content: "foo"}, Score: 0.9},
				},
			},
			capture: func(req *knowledge.SearchRequest) {
				captured = req
			},
		}
		searchTool := NewKnowledgeSearchTool(kb)
		sess := &session.Session{
			ID:     "session-1",
			UserID: "user-1",
			Events: []event.Event{
				historyEvent(model.NewUserMessage("oldest dropped"), false),
				historyEvent(model.NewToolMessage("tool-1", "knowledge_search", "tool result"), false),
				historyEvent(model.NewAssistantMessage(""), false),
				historyEvent(model.NewUserMessage("partial skipped"), true),
			},
		}
		for i := 0; i < defaultSearchHistorySize; i++ {
			sess.Events = append(sess.Events, historyEvent(model.NewUserMessage("valid user"), false))
		}
		invocation := agent.NewInvocation(agent.WithInvocationSession(sess))
		ctx := agent.NewInvocationContext(context.Background(), invocation)

		_, err := searchTool.(ctool.CallableTool).Call(ctx, marshalArgs(t, "hello"))
		require.NoError(t, err)
		require.NotNil(t, captured)
		require.Equal(t, "hello", captured.Query)
		require.Equal(t, "user-1", captured.UserID)
		require.Equal(t, "session-1", captured.SessionID)
		require.Len(t, captured.History, defaultSearchHistorySize)
		for _, msg := range captured.History {
			require.Equal(t, "user", msg.Role)
			require.Equal(t, "valid user", msg.Content)
		}
	})

	t.Run("success with multiple documents", func(t *testing.T) {
		kb := stubKnowledge{result: &knowledge.SearchResult{
			Documents: []*knowledge.Result{
				{
					Document: &document.Document{Content: "first result", Metadata: map[string]any{"rank": 1}},
					Score:    0.95,
				},
				{
					Document: &document.Document{Content: "second result", Metadata: map[string]any{"rank": 2}},
					Score:    0.85,
				},
				{
					Document: &document.Document{Content: "third result", Metadata: map[string]any{"rank": 3}},
					Score:    0.75,
				},
			},
		}}
		searchTool := NewKnowledgeSearchTool(kb)
		res, err := searchTool.(ctool.CallableTool).Call(context.Background(), marshalArgs(t, "hello"))
		require.NoError(t, err)
		rsp := res.(*KnowledgeSearchResponse)
		require.Len(t, rsp.Documents, 3)
		require.Equal(t, "first result", rsp.Documents[0].Text)
		require.Equal(t, 0.95, rsp.Documents[0].Score)
		require.Equal(t, "second result", rsp.Documents[1].Text)
		require.Equal(t, 0.85, rsp.Documents[1].Score)
		require.Equal(t, "third result", rsp.Documents[2].Text)
		require.Equal(t, 0.75, rsp.Documents[2].Score)
		require.Contains(t, rsp.Message, "Found 3 relevant document")
	})

	t.Run("filters internal metadata", func(t *testing.T) {
		kb := stubKnowledge{result: &knowledge.SearchResult{
			Documents: []*knowledge.Result{
				{
					Document: &document.Document{
						Content: "test content",
						Metadata: map[string]any{
							"public_key":              "public_value",
							"trpc_agent_go_source":    "internal_source",
							"trpc_agent_go_file_path": "/path/to/file",
							"custom_field":            "custom_value",
						},
					},
					Score: 0.9,
				},
			},
		}}
		searchTool := NewKnowledgeSearchTool(kb)
		res, err := searchTool.(ctool.CallableTool).Call(context.Background(), marshalArgs(t, "hello"))
		require.NoError(t, err)
		rsp := res.(*KnowledgeSearchResponse)
		require.Len(t, rsp.Documents, 1)
		// Should include public metadata
		require.Contains(t, rsp.Documents[0].Metadata, "public_key")
		require.Contains(t, rsp.Documents[0].Metadata, "custom_field")
		// Should NOT include internal metadata with trpc_agent_go_ prefix
		require.NotContains(t, rsp.Documents[0].Metadata, "trpc_agent_go_source")
		require.NotContains(t, rsp.Documents[0].Metadata, "trpc_agent_go_file_path")
	})

	t.Run("verify options", func(t *testing.T) {
		kb := stubKnowledge{}

		// Verify Declaration metadata is populated.
		ttool := NewKnowledgeSearchTool(kb)
		decl := ttool.Declaration()
		require.NotEmpty(t, decl.Name)
		require.NotEmpty(t, decl.Description)
		require.NotNil(t, decl.InputSchema)
		require.NotNil(t, decl.OutputSchema)

		// Verify WithToolName option
		customName := "custom_search_tool"
		ttool = NewKnowledgeSearchTool(kb, WithToolName(customName))
		decl = ttool.Declaration()
		require.Equal(t, customName, decl.Name)

		// Verify WithToolDescription option
		customDesc := "Custom search description"
		ttool = NewKnowledgeSearchTool(kb, WithToolDescription(customDesc))
		decl = ttool.Declaration()
		require.Equal(t, customDesc, decl.Description)

		// Verify WithFilter option
		customFilter := map[string]any{"source": "internal"}
		ttool = NewKnowledgeSearchTool(kb, WithFilter(customFilter))
		decl = ttool.Declaration()
		require.NotEmpty(t, decl.Name)

		// Verify WithMaxResults option
		ttool = NewKnowledgeSearchTool(kb, WithMaxResults(5))
		decl = ttool.Declaration()
		require.NotEmpty(t, decl.Name)

		// Verify WithMinScore option
		ttool = NewKnowledgeSearchTool(kb, WithMinScore(0.5))
		decl = ttool.Declaration()
		require.NotEmpty(t, decl.Name)

		// Verify all options together
		ttool = NewKnowledgeSearchTool(kb, WithToolName(customName), WithToolDescription(customDesc), WithFilter(customFilter), WithMaxResults(10), WithMinScore(0.7))
		decl = ttool.Declaration()
		require.Equal(t, customName, decl.Name)
		require.Equal(t, customDesc, decl.Description)
	})
}

func TestAgenticFilterSearchTool(t *testing.T) {
	agenticFilterInfo := map[string][]any{
		"category": {"documentation", "tutorial", "api"},
		"protocol": {"trpc-go", "http", "grpc"},
		"level":    {"beginner", "intermediate", "advanced"},
	}

	t.Run("empty query and filter", func(t *testing.T) {
		kb := stubKnowledge{}
		searchTool := NewAgenticFilterSearchTool(kb, agenticFilterInfo)
		_, err := searchTool.(ctool.CallableTool).Call(context.Background(), marshalArgsWithFilter(t, "", nil))
		require.Error(t, err)
		require.Contains(t, err.Error(), "at least one of query or filter must be provided")
	})

	t.Run("search error", func(t *testing.T) {
		kb := stubKnowledge{err: errors.New("search failed")}
		searchTool := NewAgenticFilterSearchTool(kb, agenticFilterInfo)
		filter := &searchfilter.UniversalFilterCondition{Field: "category", Operator: "eq", Value: "documentation"}
		_, err := searchTool.(ctool.CallableTool).Call(context.Background(), marshalArgsWithFilter(t, "hello", filter))
		require.Error(t, err)
		require.Contains(t, err.Error(), "search failed")
	})

	t.Run("no result", func(t *testing.T) {
		kb := stubKnowledge{}
		searchTool := NewAgenticFilterSearchTool(kb, agenticFilterInfo)
		filter := &searchfilter.UniversalFilterCondition{Field: "category", Operator: "eq", Value: "documentation"}
		_, err := searchTool.(ctool.CallableTool).Call(context.Background(), marshalArgsWithFilter(t, "hello", filter))
		require.Error(t, err)
		require.Contains(t, err.Error(), "no relevant information found")
	})

	t.Run("success with single filter", func(t *testing.T) {
		kb := stubKnowledge{result: &knowledge.SearchResult{
			Documents: []*knowledge.Result{
				{
					Document: &document.Document{Content: "filtered content", Metadata: map[string]any{"category": "documentation"}},
					Score:    0.85,
				},
			},
		}}
		searchTool := NewAgenticFilterSearchTool(kb, agenticFilterInfo)
		filter := &searchfilter.UniversalFilterCondition{Field: "category", Operator: "eq", Value: "documentation"}
		res, err := searchTool.(ctool.CallableTool).Call(context.Background(), marshalArgsWithFilter(t, "hello", filter))
		require.NoError(t, err)
		rsp := res.(*KnowledgeSearchResponse)
		require.Len(t, rsp.Documents, 1)
		require.Equal(t, "filtered content", rsp.Documents[0].Text)
		require.Equal(t, 0.85, rsp.Documents[0].Score)
		require.Contains(t, rsp.Message, "Found 1 relevant document")
	})

	t.Run("success with AND filter", func(t *testing.T) {
		kb := stubKnowledge{result: &knowledge.SearchResult{
			Documents: []*knowledge.Result{
				{
					Document: &document.Document{Content: "multi-filtered content"},
					Score:    0.92,
				},
			},
		}}
		searchTool := NewAgenticFilterSearchTool(kb, agenticFilterInfo)
		filter := &searchfilter.UniversalFilterCondition{
			Operator: "and",
			Value: []*searchfilter.UniversalFilterCondition{
				{Field: "category", Operator: "eq", Value: "documentation"},
				{Field: "protocol", Operator: "eq", Value: "trpc-go"},
				{Field: "level", Operator: "eq", Value: "intermediate"},
			},
		}
		res, err := searchTool.(ctool.CallableTool).Call(context.Background(), marshalArgsWithFilter(t, "trpc gateway", filter))
		require.NoError(t, err)
		rsp := res.(*KnowledgeSearchResponse)
		require.Len(t, rsp.Documents, 1)
		require.Equal(t, "multi-filtered content", rsp.Documents[0].Text)
		require.Equal(t, 0.92, rsp.Documents[0].Score)
		require.Contains(t, rsp.Message, "Found 1 relevant document")
	})

	t.Run("success with no filters", func(t *testing.T) {
		kb := stubKnowledge{result: &knowledge.SearchResult{
			Documents: []*knowledge.Result{
				{
					Document: &document.Document{Content: "unfiltered content"},
					Score:    0.75,
				},
			},
		}}
		searchTool := NewAgenticFilterSearchTool(kb, agenticFilterInfo)
		res, err := searchTool.(ctool.CallableTool).Call(context.Background(), marshalArgsWithFilter(t, "general query", nil))
		require.NoError(t, err)
		rsp := res.(*KnowledgeSearchResponse)
		require.Len(t, rsp.Documents, 1)
		require.Equal(t, "unfiltered content", rsp.Documents[0].Text)
		require.Equal(t, 0.75, rsp.Documents[0].Score)
		require.Contains(t, rsp.Message, "Found 1 relevant document")
	})

	t.Run("passes invocation session context", func(t *testing.T) {
		var captured *knowledge.SearchRequest
		kb := stubKnowledge{
			result: &knowledge.SearchResult{
				Documents: []*knowledge.Result{
					{Document: &document.Document{Content: "filtered content"}, Score: 0.85},
				},
			},
			capture: func(req *knowledge.SearchRequest) {
				captured = req
			},
		}
		searchTool := NewAgenticFilterSearchTool(kb, agenticFilterInfo)
		sess := &session.Session{
			ID:     "session-2",
			UserID: "user-2",
			Events: []event.Event{
				historyEvent(model.NewUserMessage("what is knowledge"), false),
				historyEvent(model.NewAssistantMessage("knowledge is RAG"), false),
			},
		}
		invocation := agent.NewInvocation(agent.WithInvocationSession(sess))
		ctx := agent.NewInvocationContext(context.Background(), invocation)

		filter := &searchfilter.UniversalFilterCondition{Field: "category", Operator: "eq", Value: "documentation"}
		_, err := searchTool.(ctool.CallableTool).Call(ctx, marshalArgsWithFilter(t, "knowledge filter", filter))
		require.NoError(t, err)
		require.NotNil(t, captured)
		require.Equal(t, "knowledge filter", captured.Query)
		require.Equal(t, "user-2", captured.UserID)
		require.Equal(t, "session-2", captured.SessionID)
		require.Len(t, captured.History, 2)
		require.Equal(t, []knowledge.ConversationMessage{
			{Role: "user", Content: "what is knowledge", Timestamp: captured.History[0].Timestamp},
			{Role: "assistant", Content: "knowledge is RAG", Timestamp: captured.History[1].Timestamp},
		}, captured.History)
	})

	t.Run("verify declaration metadata", func(t *testing.T) {
		kb := stubKnowledge{}
		searchTool := NewAgenticFilterSearchTool(kb, agenticFilterInfo)
		decl := searchTool.Declaration()
		require.NotEmpty(t, decl.Name)
		require.Equal(t, "knowledge_search_with_agentic_filter", decl.Name)
		require.NotEmpty(t, decl.Description)
		require.Contains(t, decl.Description, "Available filters:")
		require.Contains(t, decl.Description, "category")
		require.Contains(t, decl.Description, "protocol")
		require.Contains(t, decl.Description, "level")
		require.NotNil(t, decl.InputSchema)
		require.NotNil(t, decl.OutputSchema)
		require.Contains(t, decl.InputSchema.Properties, "filter")
		filterSchema := decl.InputSchema.Properties["filter"]
		require.Equal(t, "object", filterSchema.Type)
		require.NotContains(t, filterSchema.Required, "operator")
		require.Contains(t, filterSchema.Properties, "operator")
		require.Contains(t, filterSchema.Properties, "value")
		require.Contains(t, filterSchema.Properties["operator"].Enum, searchfilter.OperatorEqual)
		require.Contains(t, filterSchema.Properties["operator"].Enum, searchfilter.OperatorAnd)
		require.Contains(t, filterSchema.Properties["value"].Description, "array of nested filter conditions")
	})

	t.Run("verify description generation with empty filter info", func(t *testing.T) {
		kb := stubKnowledge{}
		searchTool := NewAgenticFilterSearchTool(kb, map[string][]any{})
		decl := searchTool.Declaration()
		require.Contains(t, decl.Description, "helpful assistant")
		require.NotContains(t, decl.Description, "Available filters")
	})

	t.Run("filters internal metadata", func(t *testing.T) {
		kb := stubKnowledge{result: &knowledge.SearchResult{
			Documents: []*knowledge.Result{
				{
					Document: &document.Document{
						Content: "test content",
						Metadata: map[string]any{
							"category":                "documentation",
							"trpc_agent_go_source":    "internal_source",
							"trpc_agent_go_file_name": "test.md",
							"author":                  "test_author",
						},
					},
					Score: 0.88,
				},
			},
		}}
		searchTool := NewAgenticFilterSearchTool(kb, agenticFilterInfo)
		filter := &searchfilter.UniversalFilterCondition{Field: "category", Operator: "eq", Value: "documentation"}
		res, err := searchTool.(ctool.CallableTool).Call(context.Background(), marshalArgsWithFilter(t, "hello", filter))
		require.NoError(t, err)
		rsp := res.(*KnowledgeSearchResponse)
		require.Len(t, rsp.Documents, 1)
		// Should include public metadata
		require.Contains(t, rsp.Documents[0].Metadata, "category")
		require.Contains(t, rsp.Documents[0].Metadata, "author")
		// Should NOT include internal metadata with trpc_agent_go_ prefix
		require.NotContains(t, rsp.Documents[0].Metadata, "trpc_agent_go_source")
		require.NotContains(t, rsp.Documents[0].Metadata, "trpc_agent_go_file_name")
	})

	t.Run("verify options", func(t *testing.T) {
		kb := stubKnowledge{}

		// Verify WithToolName option
		customName := "custom_agentic_search"
		searchTool := NewAgenticFilterSearchTool(kb, agenticFilterInfo, WithToolName(customName))
		decl := searchTool.Declaration()
		require.Equal(t, customName, decl.Name)

		// Verify WithToolDescription option
		customDesc := "Custom agentic description"
		searchTool = NewAgenticFilterSearchTool(kb, agenticFilterInfo, WithToolDescription(customDesc))
		decl = searchTool.Declaration()
		require.Contains(t, decl.Description, customDesc)
		require.Contains(t, decl.Description, "== FILTER GUIDANCE ==")
		require.Contains(t, decl.Description, "Available filters:")
		require.NotContains(t, decl.Description, "tool description:")
		require.NotContains(t, decl.Description, "filter info:")

		// Verify WithFilter option
		customFilter := map[string]any{"source": "internal"}
		searchTool = NewAgenticFilterSearchTool(kb, agenticFilterInfo, WithFilter(customFilter))
		decl = searchTool.Declaration()
		require.NotEmpty(t, decl.Name)

		// Verify WithMinScore option
		searchTool = NewAgenticFilterSearchTool(kb, agenticFilterInfo, WithMinScore(0.6))
		decl = searchTool.Declaration()
		require.NotEmpty(t, decl.Name)

		// Verify all options together
		searchTool = NewAgenticFilterSearchTool(kb, agenticFilterInfo, WithToolName(customName), WithToolDescription(customDesc), WithFilter(customFilter), WithMinScore(0.8))
		decl = searchTool.Declaration()
		require.Equal(t, customName, decl.Name)
		require.Contains(t, decl.Description, customDesc)
		require.Contains(t, decl.Description, "== FILTER GUIDANCE ==")
	})
}

func TestKnowledgeSearchRequestWithFilter_AutoGeneratedSchema(t *testing.T) {
	schema := internaltool.GenerateJSONSchema(reflect.TypeOf(KnowledgeSearchRequestWithFilter{}))
	require.NotNil(t, schema)

	schemaBytes, err := json.MarshalIndent(schema, "", "  ")
	require.NoError(t, err)
	t.Logf("auto-generated schema:\n%s", string(schemaBytes))

	require.Equal(t, "object", schema.Type)
	require.Empty(t, schema.Required)
	require.Contains(t, schema.Properties, "query")
	require.Contains(t, schema.Properties, "filter")
	require.Equal(t, "string", schema.Properties["query"].Type)
	require.Equal(t, "object", schema.Properties["filter"].Type)
	require.Empty(t, schema.Defs)

	filterSchema := schema.Properties["filter"]
	require.NotNil(t, filterSchema)
	require.Equal(t, "object", filterSchema.Type)
	require.Contains(t, filterSchema.Description, "Filter conditions to apply to the search query")
	require.NotContains(t, filterSchema.Required, "operator")
	require.Contains(t, filterSchema.Properties, "field")
	require.Contains(t, filterSchema.Properties, "operator")
	require.Contains(t, filterSchema.Properties, "value")
	require.Equal(t, "string", filterSchema.Properties["field"].Type)
	require.Equal(t, "string", filterSchema.Properties["operator"].Type)
	// value holds a scalar, an array, or nested conditions, so the generated
	// schema must leave the type open instead of claiming an object.
	require.Empty(t, filterSchema.Properties["value"].Type)
	valueJSON, err := json.Marshal(filterSchema.Properties["value"])
	require.NoError(t, err)
	require.NotContains(t, string(valueJSON), `"type"`)
	require.Contains(t, string(valueJSON), `"description"`)
	require.Contains(t, filterSchema.Description, "Use lowercase operators eq ne gt gte lt lte")
	require.Contains(t, filterSchema.Properties["operator"].Description, "Valid values are eq ne gt gte lt lte")
	require.Contains(t, filterSchema.Properties["value"].Description, "array of nested filter conditions")
}

// filterRoundTripMessages builds the saved history of one filter tool round:
// the user turn, the assistant tool call, and the tool result.
func filterRoundTripMessages(toolName, args string) []model.Message {
	return []model.Message{
		model.NewUserMessage("find documents about the topic"),
		{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{
					ID: "call_filter",
					Function: model.FunctionDefinitionParam{
						Name:      toolName,
						Arguments: []byte(args),
					},
				},
			},
		},
		{
			Role:     model.RoleTool,
			ToolID:   "call_filter",
			ToolName: toolName,
			Content:  `{"documents":["doc-1"]}`,
		},
	}
}

func TestAgenticFilterSearchTool_ToolRoundTripKeepsValidFilterArguments(t *testing.T) {
	agenticFilterInfo := map[string][]any{
		"topic": {"programming", "machine_learning"},
	}
	searchTool := NewAgenticFilterSearchTool(stubKnowledge{}, agenticFilterInfo)
	decl := searchTool.Declaration()
	tools := map[string]ctool.Tool{decl.Name: searchTool}

	cases := []struct {
		name string
		args string
	}{
		{
			name: "eq string",
			args: `{"query":"q","filter":{"field":"metadata.topic",` +
				`"operator":"eq","value":"programming"}}`,
		},
		{
			name: "in array",
			args: `{"query":"q","filter":{"field":"metadata.topic",` +
				`"operator":"in","value":["machine_learning"]}}`,
		},
		{
			name: "nested and",
			args: `{"query":"q","filter":{"operator":"and","value":[` +
				`{"field":"metadata.topic","operator":"eq","value":"programming"},` +
				`{"field":"metadata.topic","operator":"in","value":["machine_learning"]}]}}`,
		},
		{
			name: "nested or",
			args: `{"query":"q","filter":{"operator":"or","value":[` +
				`{"field":"metadata.topic","operator":"eq","value":"programming"},` +
				`{"field":"metadata.topic","operator":"eq","value":"machine_learning"}]}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := toolcall.SanitizeMessagesWithTools(
				context.Background(),
				filterRoundTripMessages(decl.Name, tc.args),
				tools,
			)
			require.Len(t, out, 3)
			require.Equal(t, model.RoleAssistant, out[1].Role)
			require.Len(t, out[1].ToolCalls, 1)
			require.Equal(t, "call_filter", out[1].ToolCalls[0].ID)
			require.Equal(t, model.RoleTool, out[2].Role)
			require.Equal(t, "call_filter", out[2].ToolID)
			require.NotContains(t, out[1].Content, "[invalid_tool_call]")
		})
	}

	t.Run("filter passed as string is still rejected", func(t *testing.T) {
		out := toolcall.SanitizeMessagesWithTools(
			context.Background(),
			filterRoundTripMessages(
				decl.Name,
				`{"query":"q","filter":"metadata.topic=programming"}`,
			),
			tools,
		)
		require.Len(t, out, 3)
		require.Equal(t, model.RoleUser, out[1].Role)
		require.Contains(t, out[1].Content, "[invalid_tool_call]")
		require.Contains(t, out[1].Content, "expected object at $.filter")
	})

	t.Run("and with an object payload still fails to decode", func(t *testing.T) {
		_, err := searchTool.(ctool.CallableTool).Call(
			context.Background(),
			[]byte(`{"query":"q","filter":{"operator":"and","value":{"conditions":[]}}}`),
		)
		require.Error(t, err)
		require.Contains(t, err.Error(), "logical operator and requires an array of conditions")
	})
}

func TestConvertMetadataToFilterCondition(t *testing.T) {
	t.Run("convert single metadata", func(t *testing.T) {
		metadata := map[string]any{"category": "doc"}
		result := convertMetadataToFilterCondition(metadata)

		require.NotNil(t, result)
		require.Equal(t, "category", result.Field)
		require.Equal(t, searchfilter.OperatorEqual, result.Operator)
		require.Equal(t, "doc", result.Value)
	})

	t.Run("convert multiple metadata with AND", func(t *testing.T) {
		metadata := map[string]any{
			"category": "doc",
			"source":   "official",
		}
		result := convertMetadataToFilterCondition(metadata)

		require.NotNil(t, result)
		require.Equal(t, searchfilter.OperatorAnd, result.Operator)
		conditions := result.Value.([]*searchfilter.UniversalFilterCondition)
		require.Len(t, conditions, 2)
	})

	t.Run("handle empty metadata", func(t *testing.T) {
		result := convertMetadataToFilterCondition(nil)
		require.Nil(t, result)

		result = convertMetadataToFilterCondition(map[string]any{})
		require.Nil(t, result)
	})
}

func TestMergeFilterConditions(t *testing.T) {
	t.Run("merge with priority - agent > runner", func(t *testing.T) {
		// Agent level filter (highest priority)
		agentCondition := &searchfilter.UniversalFilterCondition{
			Field:    "source",
			Operator: searchfilter.OperatorEqual,
			Value:    "agent",
		}

		// Runner level filter (medium priority)
		runnerCondition := &searchfilter.UniversalFilterCondition{
			Field:    "region",
			Operator: searchfilter.OperatorEqual,
			Value:    "china",
		}

		result := mergeFilterConditions(agentCondition, runnerCondition)

		require.NotNil(t, result)
		require.Equal(t, searchfilter.OperatorAnd, result.Operator)
		conditions := result.Value.([]*searchfilter.UniversalFilterCondition)
		require.Len(t, conditions, 2)
		// Agent condition comes first (higher priority)
		require.Equal(t, "source", conditions[0].Field)
		require.Equal(t, "region", conditions[1].Field)
	})

	t.Run("handle nil filters", func(t *testing.T) {
		result := mergeFilterConditions(nil, nil)
		require.Nil(t, result)
	})

	t.Run("single non-nil filter", func(t *testing.T) {
		condition := &searchfilter.UniversalFilterCondition{
			Field:    "category",
			Operator: searchfilter.OperatorEqual,
			Value:    "doc",
		}
		result := mergeFilterConditions(condition, nil)
		require.NotNil(t, result)
		require.Equal(t, "category", result.Field)
	})
}

func TestGenerateAgenticFilterPrompt(t *testing.T) {
	t.Run("empty filter info", func(t *testing.T) {
		prompt := generateAgenticFilterPrompt(map[string][]any{})
		require.Contains(t, prompt, "helpful assistant")
		require.NotContains(t, prompt, "Available metadata filters")
	})

	t.Run("with filter info", func(t *testing.T) {
		filterInfo := map[string][]any{
			"category": {"doc", "tutorial"},
			"protocol": {"trpc-go", "http"},
			"empty":    {},
		}
		prompt := generateAgenticFilterPrompt(filterInfo)

		// Check for new prompt structure
		require.Contains(t, prompt, "Available filters:")
		require.Contains(t, prompt, "category")
		require.Contains(t, prompt, "protocol")
		require.Contains(t, prompt, "empty")

		// Check for filter usage sections
		require.Contains(t, prompt, "Filter Usage")
		require.Contains(t, prompt, "filter")

		// Check for operator information
		require.Contains(t, prompt, "eq")
		require.Contains(t, prompt, "or")
		require.Contains(t, prompt, "and")

		// Check for examples with double quotes
		require.Contains(t, prompt, "Filter Examples")
		require.Contains(t, prompt, `"field"`)
		require.Contains(t, prompt, `"operator"`)
		require.Contains(t, prompt, `"value"`)

		// Check for separated value sections
		require.Contains(t, prompt, "Fields with predefined values")
		require.Contains(t, prompt, "Fields accepting any value")
	})

	t.Run("verify prompt format", func(t *testing.T) {
		filterInfo := map[string][]any{
			"category": {"doc", "tutorial"},
			"status":   {"active"},
			"tag":      {},
		}
		prompt := generateAgenticFilterPrompt(filterInfo)

		// Print for manual inspection
		t.Logf("Generated prompt:\n%s", prompt)

		// Verify double quotes in examples
		require.Contains(t, prompt, `"field":`)
		require.Contains(t, prompt, `"operator":`)
		require.Contains(t, prompt, `"value":`)

		// Verify sections are separated
		require.Contains(t, prompt, "Fields with predefined values (use exact values only):")
		require.Contains(t, prompt, "Fields accepting any value:")

		// Verify structure: fields with values listed first, then fields without values
		require.Contains(t, prompt, "category:")
		require.Contains(t, prompt, "status:")
		require.Contains(t, prompt, "- tag")
	})
}

func TestComposeAgenticToolDescription(t *testing.T) {
	t.Parallel()

	sampleFilterInfo := generateAgenticFilterPrompt(map[string][]any{
		"metadata.topic": {"architecture", "api"},
	})

	t.Run("with description and filterInfo", func(t *testing.T) {
		desc := composeAgenticToolDescription("Search docs.", sampleFilterInfo)
		require.Contains(t, desc, "Search docs.")
		require.Contains(t, desc, "== FILTER GUIDANCE ==")
		require.Contains(t, desc, "metadata.topic")
		require.NotContains(t, desc, metadataFilterHint)
	})

	t.Run("with description and nil filterInfo", func(t *testing.T) {
		nilFilterInfo := generateAgenticFilterPrompt(nil)
		desc := composeAgenticToolDescription("Search docs.", nilFilterInfo)
		require.Contains(t, desc, "Search docs.")
		require.Contains(t, desc, "== FILTER GUIDANCE ==")
		require.Contains(t, desc, metadataFilterHint)
		require.Contains(t, desc, `"content"`)
		require.Contains(t, desc, `"metadata.*"`)
		require.Contains(t, desc, `"like"`)
	})

	t.Run("no description with filterInfo", func(t *testing.T) {
		desc := composeAgenticToolDescription("", sampleFilterInfo)
		require.Contains(t, desc, agenticFilterPromptIntro)
		require.Contains(t, desc, "== FILTER GUIDANCE ==")
		require.Contains(t, desc, "metadata.topic")
		require.NotContains(t, desc, metadataFilterHint)
	})

	t.Run("no description and nil filterInfo", func(t *testing.T) {
		nilFilterInfo := generateAgenticFilterPrompt(nil)
		desc := composeAgenticToolDescription("", nilFilterInfo)
		require.Contains(t, desc, agenticFilterPromptIntro)
		require.Contains(t, desc, "== FILTER GUIDANCE ==")
		require.Contains(t, desc, metadataFilterHint)
	})

	t.Run("metadata filter hint contains content and metadata examples", func(t *testing.T) {
		require.Contains(t, metadataFilterHint, `"content"`)
		require.Contains(t, metadataFilterHint, `"metadata.*"`)
		require.Contains(t, metadataFilterHint, `metadata.topic`)
		require.Contains(t, metadataFilterHint, `metadata.source`)
		require.Contains(t, metadataFilterHint, `"like"`)
		require.Contains(t, metadataFilterHint, `"eq"`)
		require.Contains(t, metadataFilterHint, `"in"`)
		require.Contains(t, metadataFilterHint, `"and"`)
	})
}

func TestAgenticFilterSearchToolWithAdvancedFilter(t *testing.T) {
	t.Run("successful search with simple filter", func(t *testing.T) {
		kb := stubKnowledge{
			result: &knowledge.SearchResult{
				Documents: []*knowledge.Result{
					{
						Document: &document.Document{Content: "test result"},
						Score:    0.95,
					},
				},
			},
		}

		tool := NewAgenticFilterSearchTool(kb, map[string][]any{
			"status": {"active", "inactive"},
		})
		require.NotNil(t, tool)

		req := &KnowledgeSearchRequestWithFilter{
			Query: "test query",
			Filter: &searchfilter.UniversalFilterCondition{
				Field:    "status",
				Operator: "eq",
				Value:    "active",
			},
		}

		args, err := json.Marshal(req)
		require.NoError(t, err)

		result, err := tool.(ctool.CallableTool).Call(context.Background(), args)
		require.NoError(t, err)

		resp := result.(*KnowledgeSearchResponse)
		require.Len(t, resp.Documents, 1)
		require.Equal(t, "test result", resp.Documents[0].Text)
		require.Equal(t, 0.95, resp.Documents[0].Score)
	})

	t.Run("successful search with AND filter", func(t *testing.T) {
		kb := stubKnowledge{
			result: &knowledge.SearchResult{
				Documents: []*knowledge.Result{
					{
						Document: &document.Document{Content: "filtered result"},
						Score:    0.88,
					},
				},
			},
		}

		tool := NewAgenticFilterSearchTool(kb, map[string][]any{
			"status": {"active", "inactive"},
			"age":    {},
		})

		req := &KnowledgeSearchRequestWithFilter{
			Query: "test query",
			Filter: &searchfilter.UniversalFilterCondition{
				Operator: "and",
				Value: []*searchfilter.UniversalFilterCondition{
					{
						Field:    "status",
						Operator: "eq",
						Value:    "active",
					},
					{
						Field:    "age",
						Operator: "gt",
						Value:    float64(18),
					},
				},
			},
		}

		args, err := json.Marshal(req)
		require.NoError(t, err)

		result, err := tool.(ctool.CallableTool).Call(context.Background(), args)
		require.NoError(t, err)

		resp := result.(*KnowledgeSearchResponse)
		require.Len(t, resp.Documents, 1)
		require.Equal(t, "filtered result", resp.Documents[0].Text)
	})

	t.Run("successful search with OR filter", func(t *testing.T) {
		kb := stubKnowledge{
			result: &knowledge.SearchResult{
				Documents: []*knowledge.Result{
					{
						Document: &document.Document{Content: "or result"},
						Score:    0.75,
					},
				},
			},
		}

		tool := NewAgenticFilterSearchTool(kb, map[string][]any{
			"category": {"A", "B", "C"},
		})

		req := &KnowledgeSearchRequestWithFilter{
			Query: "test query",
			Filter: &searchfilter.UniversalFilterCondition{
				Operator: "or",
				Value: []*searchfilter.UniversalFilterCondition{
					{
						Field:    "category",
						Operator: "eq",
						Value:    "A",
					},
					{
						Field:    "category",
						Operator: "eq",
						Value:    "B",
					},
				},
			},
		}

		args, err := json.Marshal(req)
		require.NoError(t, err)

		result, err := tool.(ctool.CallableTool).Call(context.Background(), args)
		require.NoError(t, err)

		resp := result.(*KnowledgeSearchResponse)
		require.Len(t, resp.Documents, 1)
		require.Equal(t, "or result", resp.Documents[0].Text)
	})

	t.Run("empty query error", func(t *testing.T) {
		kb := stubKnowledge{}
		tool := NewAgenticFilterSearchTool(kb, map[string][]any{})

		req := &KnowledgeSearchRequestWithFilter{
			Query: "",
		}

		args, err := json.Marshal(req)
		require.NoError(t, err)

		_, err = tool.(ctool.CallableTool).Call(context.Background(), args)
		require.Error(t, err)
		require.Contains(t, err.Error(), "at least one of query or filter must be provided")
	})

	t.Run("search error", func(t *testing.T) {
		kb := stubKnowledge{
			err: errors.New("search failed"),
		}
		tool := NewAgenticFilterSearchTool(kb, map[string][]any{})

		req := &KnowledgeSearchRequestWithFilter{
			Query: "test",
		}

		args, err := json.Marshal(req)
		require.NoError(t, err)

		_, err = tool.(ctool.CallableTool).Call(context.Background(), args)
		require.Error(t, err)
		require.Contains(t, err.Error(), "search failed")
	})
}

func TestSearchToolAdditionalOptionCoverage(t *testing.T) {
	t.Run("option helpers handle conditioned filter exclude keys and nil post processor", func(t *testing.T) {
		opts := &options{}
		condition := &searchfilter.UniversalFilterCondition{
			Field:    "metadata.category",
			Operator: searchfilter.OperatorEqual,
			Value:    "api",
		}

		WithConditionedFilter(condition)(opts)
		WithExcludeMetadataKeys()(opts)
		WithExcludeMetadataKeys("", "secret", "secret", "visible")(opts)
		WithResultPostProcessor(nil)(opts)

		require.Same(t, condition, opts.conditionedFilter)
		require.Len(t, opts.excludeMetadataKeys, 2)
		require.Contains(t, opts.excludeMetadataKeys, "secret")
		require.Contains(t, opts.excludeMetadataKeys, "visible")
		require.Nil(t, opts.postProcessor)
	})

	t.Run("knowledge search applies conditioned filter exclusions and post processor", func(t *testing.T) {
		kb := &captureKnowledge{
			result: &knowledge.SearchResult{
				Documents: []*knowledge.Result{{
					Document: &document.Document{
						Content: "doc",
						Metadata: map[string]any{
							"visible": "yes",
							"secret":  "no",
						},
					},
					Score: 0.9,
				}},
			},
		}
		condition := &searchfilter.UniversalFilterCondition{
			Field:    "metadata.category",
			Operator: searchfilter.OperatorEqual,
			Value:    "api",
		}

		searchTool := NewKnowledgeSearchTool(
			kb,
			WithConditionedFilter(condition),
			WithExcludeMetadataKeys("secret"),
			WithResultPostProcessor(func(ctx context.Context, resp *KnowledgeSearchResponse) *KnowledgeSearchResponse {
				resp.Message = "post-processed"
				return resp
			}),
		)

		res, err := searchTool.(ctool.CallableTool).Call(context.Background(), marshalArgs(t, "hello"))
		require.NoError(t, err)

		rsp := res.(*KnowledgeSearchResponse)
		require.Equal(t, "post-processed", rsp.Message)
		require.NotContains(t, rsp.Documents[0].Metadata, "secret")
		require.Equal(t, "yes", rsp.Documents[0].Metadata["visible"])
		require.NotNil(t, kb.lastRequest)
		require.NotNil(t, kb.lastRequest.SearchFilter)
		require.Same(t, condition, kb.lastRequest.SearchFilter.FilterCondition)
	})
}
