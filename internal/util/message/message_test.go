//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package message

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestTextContent(t *testing.T) {
	hello, world, empty := "hello", "world", ""
	assert.Equal(t, "from-content", TextContent(model.Message{
		Content: "from-content",
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText, Text: &hello},
		},
	}))
	assert.Equal(t, "hello\nworld", TextContent(model.Message{
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText},
			{Type: model.ContentTypeText, Text: &empty},
			{Type: model.ContentTypeText, Text: &hello},
			{Type: model.ContentTypeImage, Image: &model.Image{URL: "https://example.com/a.png"}},
			{Type: model.ContentTypeText, Text: &world},
		},
	}))
	assert.Empty(t, TextContent(model.Message{
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeImage, Image: &model.Image{URL: "https://example.com/a.png"}},
		},
	}))
}

func TestIsEmptyAssistantMessage(t *testing.T) {
	assert.True(t, IsEmptyAssistantMessage(model.Message{
		Role: model.RoleAssistant,
	}))
	assert.True(t, IsEmptyAssistantMessage(model.Message{
		Role:             model.RoleAssistant,
		ReasoningContent: "reasoning without visible payload",
	}))
	assert.False(t, IsEmptyAssistantMessage(model.Message{
		Role: model.RoleUser,
	}))
	assert.False(t, IsEmptyAssistantMessage(model.Message{
		Role:    model.RoleAssistant,
		Content: "visible content",
	}))
	assert.False(t, IsEmptyAssistantMessage(model.Message{
		Role: model.RoleAssistant,
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText},
		},
	}))
	assert.False(t, IsEmptyAssistantMessage(model.Message{
		Role: model.RoleAssistant,
		ToolCalls: []model.ToolCall{
			{ID: "call_1"},
		},
	}))
	replayOnly := model.NewAssistantMessage("")
	replayOnly.ProviderData = &model.ProviderData{
		Protocol: "openai.responses",
		Model:    "test-model",
		Payload:  json.RawMessage(`[]`),
	}
	assert.False(t, IsEmptyAssistantMessage(replayOnly))
}

func TestHistoryTranscriptParallelToolResults(t *testing.T) {
	caption := model.Message{Role: model.RoleUser, ToolID: " a ", Content: "caption"}
	result := model.NewToolMessage("a", "first", "  alpha  ")
	replacement := model.Message{
		Role:   model.RoleUser,
		ToolID: "b",
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeImage},
			{Type: model.ContentTypeText, Text: model.StringPtr("  beta ")},
			{Type: model.ContentTypeText, Text: model.StringPtr("  ")},
			{Type: model.ContentTypeText, Text: model.StringPtr(" gamma ")},
		},
	}
	resp := &model.Response{Choices: []model.Choice{
		{Message: caption}, {Message: result}, {Message: replacement},
	}}

	text, role, ok := HistoryTranscript(resp)
	assert.True(t, ok)
	assert.Equal(t, model.RoleTool, role)
	assert.Equal(t, "first: alpha\nbeta\ngamma", text)

	var visited []string
	VisitHistory(resp, func(_ *model.Message, _ model.Role, body string) bool {
		visited = append(visited, body)
		return false
	})
	assert.Equal(t, []string{"alpha"}, visited)

	resp.IsPartial = true
	_, _, ok = HistoryTranscript(resp)
	assert.False(t, ok)
}

func TestHistoryTranscriptUsesFirstOrdinaryChoice(t *testing.T) {
	resp := &model.Response{Choices: []model.Choice{
		{Message: model.Message{Content: "first"}},
		{Message: model.NewAssistantMessage("second")},
	}}
	text, role, ok := HistoryTranscript(resp)
	assert.True(t, ok)
	assert.Equal(t, "first", text)
	assert.Equal(t, model.RoleAssistant, role)

	resp.Choices[0].Message.ToolCalls = []model.ToolCall{{ID: "a"}}
	_, _, ok = HistoryTranscript(resp)
	assert.False(t, ok)
}

func TestVisitHistoryByToolCallID(t *testing.T) {
	caption := model.Message{Role: model.RoleUser, ToolID: " a ", Content: "caption"}
	first := model.NewToolMessage("a", "first", "alpha")
	duplicate := model.NewToolMessage(" a ", "first", "alpha-2")
	replacement := model.Message{
		Role:   model.RoleUser,
		ToolID: "b",
		ContentParts: []model.ContentPart{
			{Type: model.ContentTypeText, Text: model.StringPtr("beta")},
			{Type: model.ContentTypeText, Text: model.StringPtr("gamma")},
		},
	}
	resp := &model.Response{Choices: []model.Choice{
		{Message: caption},
		{Message: first},
		{Message: duplicate},
		{Message: replacement},
	}}

	var visited []string
	VisitHistoryByToolCallID(resp, " a ", func(_ *model.Message, role model.Role, body string) bool {
		assert.Equal(t, model.RoleTool, role)
		visited = append(visited, body)
		return true
	})
	assert.Equal(t, []string{"alpha", "alpha-2"}, visited)

	visited = nil
	VisitHistoryByToolCallID(resp, "a", func(_ *model.Message, _ model.Role, body string) bool {
		visited = append(visited, body)
		return false
	})
	assert.Equal(t, []string{"alpha"}, visited)

	visited = nil
	VisitHistoryByToolCallID(resp, "b", func(_ *model.Message, role model.Role, body string) bool {
		assert.Equal(t, model.RoleTool, role)
		visited = append(visited, body)
		return true
	})
	assert.Equal(t, []string{"beta\ngamma"}, visited)

	// Non-matching callID must not fall back to an ordinary message in Choices[0].
	ordinary := &model.Response{Choices: []model.Choice{
		{Message: model.NewAssistantMessage("plain answer")},
	}}
	visited = nil
	VisitHistoryByToolCallID(ordinary, "missing", func(_ *model.Message, _ model.Role, body string) bool {
		visited = append(visited, body)
		return true
	})
	assert.Empty(t, visited)

	// Blank callID behaves like VisitHistory.
	VisitHistoryByToolCallID(ordinary, "   ", func(_ *model.Message, role model.Role, body string) bool {
		assert.Equal(t, model.RoleAssistant, role)
		visited = append(visited, body)
		return true
	})
	assert.Equal(t, []string{"plain answer"}, visited)

	// Nil response or nil callback should be no-ops.
	VisitHistoryByToolCallID(nil, "a", func(*model.Message, model.Role, string) bool { return true })
	VisitHistoryByToolCallID(resp, "a", nil)
}

func TestVisitHistoryByToolCallIDSkipsUnmatchedContentParts(t *testing.T) {
	part1 := "first-part"
	part2 := "second-part"
	measure := func(unrelatedCount int) float64 {
		choices := make([]model.Choice, 0, unrelatedCount+1)
		choices = append(choices, model.Choice{
			Message: model.NewToolMessage("target", "lookup", "ok"),
		})
		for i := 0; i < unrelatedCount; i++ {
			choices = append(choices, model.Choice{
				Message: model.Message{
					Role:   model.RoleTool,
					ToolID: "other",
					ContentParts: []model.ContentPart{
						{Type: model.ContentTypeText, Text: &part1},
						{Type: model.ContentTypeText, Text: &part2},
					},
				},
			})
		}
		resp := &model.Response{Choices: choices}
		var got string
		allocs := testing.AllocsPerRun(10, func() {
			VisitHistoryByToolCallID(resp, "target", func(_ *model.Message, _ model.Role, text string) bool {
				got = text
				return true
			})
		})
		assert.Equal(t, "ok", got)
		return allocs
	}

	assert.Equal(t, 0.0, measure(1))
	assert.Equal(t, 0.0, measure(32))
}
