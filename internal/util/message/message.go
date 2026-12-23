//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package message provides shared helpers for model messages.
package message

import (
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

// TextContent returns the textual user input of msg. Non-empty Content is
// returned unchanged. Otherwise non-empty text ContentParts are joined in
// order with newlines. Nil, empty, and non-text parts are ignored so a
// media-only payload does not fabricate text.
func TextContent(msg model.Message) string {
	if msg.Content != "" {
		return msg.Content
	}
	parts := make([]string, 0, len(msg.ContentParts))
	for _, part := range msg.ContentParts {
		if part.Type != model.ContentTypeText || part.Text == nil || *part.Text == "" {
			continue
		}
		parts = append(parts, *part.Text)
	}
	return strings.Join(parts, "\n")
}

// IsEmptyAssistantMessage reports whether an assistant message has no visible
// content, tool calls, or provider-provider data. Reasoning content is
// metadata for provider replay; by itself it is not a valid assistant history
// payload for strict chat APIs.
func IsEmptyAssistantMessage(msg model.Message) bool {
	if msg.Role != model.RoleAssistant {
		return false
	}
	return msg.Content == "" &&
		len(msg.ContentParts) == 0 &&
		len(msg.ToolCalls) == 0 &&
		msg.ProviderData == nil
}

// ToolResultForAttachment returns the original tool message for a callback
// attachment. A replacement without an original remains a result in its own right.
func ToolResultForAttachment(msg *model.Message, choices []model.Choice) *model.Message {
	id := strings.TrimSpace(msg.ToolID)
	if msg.Role == model.RoleTool || id == "" {
		return nil
	}
	for i := range choices {
		other := &choices[i].Message
		if other.Role == model.RoleTool && strings.TrimSpace(other.ToolID) == id {
			return other
		}
	}
	return nil
}

// VisitHistory visits readable parallel tool results in order, or just the
// first candidate for an ordinary response. Returning false stops the visit.
func VisitHistory(resp *model.Response, visit func(*model.Message, model.Role, string) bool) {
	VisitHistoryByToolCallID(resp, "", visit)
}

// VisitHistoryByToolCallID visits readable tool results matching callID in
// order without extracting text for non-matching choices. When callID is blank,
// it behaves identically to VisitHistory. Returning false stops the visit.
func VisitHistoryByToolCallID(
	resp *model.Response,
	callID string,
	visit func(*model.Message, model.Role, string) bool,
) {
	if resp == nil || resp.IsPartial || len(resp.Choices) == 0 || visit == nil {
		return
	}
	callID = strings.TrimSpace(callID)
	found := false
	for i := range resp.Choices {
		msg := &resp.Choices[i].Message
		if callID != "" && strings.TrimSpace(msg.ToolID) != callID {
			continue
		}
		if (msg.Role != model.RoleTool && msg.ToolID == "") ||
			ToolResultForAttachment(msg, resp.Choices) != nil {
			continue
		}
		if text := HistoryText(msg); text != "" {
			found = true
			if !visit(msg, model.RoleTool, text) {
				return
			}
		}
	}
	if found || callID != "" {
		return
	}

	msg := &resp.Choices[0].Message
	role := msg.Role
	if role == "" {
		role = model.RoleAssistant
	}
	if msg.ToolID == "" && (role == model.RoleUser || role == model.RoleAssistant) {
		if text := HistoryText(msg); text != "" {
			visit(msg, role, text)
		}
	}
}

// VisitHistoryMessages visits readable parallel tool results in order, or just
// the first candidate for an ordinary response, without joining ContentParts.
// Returning false stops the visit.
func VisitHistoryMessages(resp *model.Response, visit func(*model.Message, model.Role) bool) {
	if resp == nil || resp.IsPartial || len(resp.Choices) == 0 || visit == nil {
		return
	}
	found := false
	for i := range resp.Choices {
		msg := &resp.Choices[i].Message
		if (msg.Role != model.RoleTool && msg.ToolID == "") ||
			ToolResultForAttachment(msg, resp.Choices) != nil {
			continue
		}
		if hasHistoryText(msg) {
			found = true
			if !visit(msg, model.RoleTool) {
				return
			}
		}
	}
	if found {
		return
	}

	msg := &resp.Choices[0].Message
	role := msg.Role
	if role == "" {
		role = model.RoleAssistant
	}
	if msg.ToolID == "" && (role == model.RoleUser || role == model.RoleAssistant) {
		if hasHistoryText(msg) {
			visit(msg, role)
		}
	}
}

func hasHistoryText(msg *model.Message) bool {
	if msg == nil || len(msg.ToolCalls) > 0 {
		return false
	}
	if strings.TrimSpace(msg.Content) != "" {
		return true
	}
	for _, part := range msg.ContentParts {
		if part.Text != nil && strings.TrimSpace(*part.Text) != "" {
			return true
		}
	}
	return false
}

// HistoryTextLen returns the byte length of HistoryText(msg) without joining
// ContentParts.
func HistoryTextLen(msg *model.Message) int {
	if msg == nil || len(msg.ToolCalls) > 0 {
		return 0
	}
	if text := strings.TrimSpace(msg.Content); text != "" {
		return len(text)
	}
	total := 0
	for _, part := range msg.ContentParts {
		if part.Text == nil {
			continue
		}
		text := strings.TrimSpace(*part.Text)
		if text == "" {
			continue
		}
		if total > 0 {
			total++
		}
		total += len(text)
	}
	return total
}

// HistoryText returns the visible body of a historical message, excluding
// tool calls and any tool name prefix.
func HistoryText(msg *model.Message) string {
	if len(msg.ToolCalls) > 0 {
		return ""
	}
	if text := strings.TrimSpace(msg.Content); text != "" {
		return text
	}
	var parts []string
	for _, part := range msg.ContentParts {
		if part.Text != nil {
			if text := strings.TrimSpace(*part.Text); text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// HistoryTranscript joins the readable choices for text search.
func HistoryTranscript(resp *model.Response) (string, model.Role, bool) {
	var parts []string
	var role model.Role
	VisitHistory(resp, func(msg *model.Message, r model.Role, text string) bool {
		role = r
		if name := strings.TrimSpace(msg.ToolName); r == model.RoleTool && name != "" {
			text = name + ": " + text
		}
		parts = append(parts, text)
		return true
	})
	return strings.Join(parts, "\n"), role, len(parts) > 0
}
