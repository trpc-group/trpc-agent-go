//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acpagent

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"

	acpsdk "github.com/coder/acp-go-sdk"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	acpToolUpdateExtension    = "trpc_agent.acp.tool_call"
	acpPlanExtension          = "trpc_agent.acp.plan"
	acpSessionConfigExtension = "trpc_agent.acp.session_config"
	acpSessionUpdateExtension = "trpc_agent.acp.session_update"
)

type sessionUpdateExtensionPayload struct {
	Kind   string          `json:"kind"`
	Update json.RawMessage `json:"update"`
}

type observedToolCall struct {
	name              string
	arguments         []byte
	status            acpsdk.ToolCallStatus
	rawOutput         any
	hasRawOutput      bool
	content           []acpsdk.ToolCallContent
	completionEmitted bool
	resultEmitted     bool
}

type sessionUpdateTranslator struct {
	invocationID string
	author       string
	text         strings.Builder
	reasoning    strings.Builder
	contentParts []model.ContentPart
	tools        map[acpsdk.ToolCallId]*observedToolCall
}

func newSessionUpdateTranslator(
	invocationID string,
	author string,
) *sessionUpdateTranslator {
	return &sessionUpdateTranslator{
		invocationID: invocationID,
		author:       author,
		tools:        make(map[acpsdk.ToolCallId]*observedToolCall),
	}
}

func (t *sessionUpdateTranslator) translate(
	notification acpsdk.SessionNotification,
) ([]*event.Event, error) {
	update := notification.Update
	switch {
	case update.AgentMessageChunk != nil:
		text, parts, err := assistantContent(update.AgentMessageChunk.Content)
		if err != nil {
			return nil, err
		}
		if text == "" && len(parts) == 0 {
			return nil, nil
		}
		t.text.WriteString(text)
		t.contentParts = append(t.contentParts, parts...)
		return []*event.Event{
			t.partialMessageEvent(text, "", parts),
		}, nil
	case update.AgentThoughtChunk != nil:
		text := contentBlockText(update.AgentThoughtChunk.Content)
		if text == "" {
			return nil, nil
		}
		t.reasoning.WriteString(text)
		return []*event.Event{
			t.partialMessageEvent("", text, nil),
		}, nil
	case update.ToolCall != nil:
		return t.toolCallEvent(update.ToolCall)
	case update.ToolCallUpdate != nil:
		return t.toolCallUpdateEvent(update.ToolCallUpdate)
	case update.Plan != nil:
		return t.planEvent(update.Plan)
	case update.ConfigOptionUpdate != nil:
		return t.configOptionUpdateEvent(update.ConfigOptionUpdate)
	default:
		kind := sessionUpdateKind(update)
		if kind == "unknown" {
			return nil, nil
		}
		return t.genericSessionUpdateEvent(kind, update)
	}
}

func (t *sessionUpdateTranslator) partialMessageEvent(
	content string,
	reasoning string,
	contentParts []model.ContentPart,
) *event.Event {
	response := &model.Response{
		Object:    model.ObjectTypeChatCompletionChunk,
		Done:      false,
		IsPartial: true,
		Choices: []model.Choice{
			{
				Index: 0,
				Delta: model.Message{
					Role:             model.RoleAssistant,
					Content:          content,
					ReasoningContent: reasoning,
					ContentParts:     cloneContentParts(contentParts),
				},
			},
		},
	}
	return event.NewResponseEvent(t.invocationID, t.author, response)
}

func (t *sessionUpdateTranslator) toolCallEvent(
	update *acpsdk.SessionUpdateToolCall,
) ([]*event.Event, error) {
	if update == nil {
		return nil, nil
	}
	name := toolCallName(update.Name, update.Meta, update.Title, string(update.ToolCallId))
	arguments, err := marshalOptionalJSON(update.RawInput)
	if err != nil {
		return nil, fmt.Errorf("acpagent: marshal tool call input: %w", err)
	}
	t.tools[update.ToolCallId] = &observedToolCall{
		name:         name,
		arguments:    arguments,
		status:       update.Status,
		rawOutput:    update.RawOutput,
		hasRawOutput: update.RawOutput != nil,
		content:      append([]acpsdk.ToolCallContent(nil), update.Content...),
	}
	events, err := t.toolLifecycleEvents(update.ToolCallId, t.tools[update.ToolCallId])
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(update)
	if err != nil {
		return nil, fmt.Errorf("acpagent: marshal tool call update: %w", err)
	}
	attachToolCallExtension(events, raw)
	return events, nil
}

func (t *sessionUpdateTranslator) toolCallUpdateEvent(
	update *acpsdk.SessionToolCallUpdate,
) ([]*event.Event, error) {
	if update == nil {
		return nil, nil
	}
	tool := t.tools[update.ToolCallId]
	if tool == nil {
		tool = &observedToolCall{
			name:      string(update.ToolCallId),
			arguments: []byte("null"),
		}
		t.tools[update.ToolCallId] = tool
	}
	if update.Name != nil {
		if name := strings.TrimSpace(*update.Name); name != "" {
			tool.name = name
		}
	} else if name, ok := update.Meta[permissionMetaToolName].(string); ok {
		if name = strings.TrimSpace(name); name != "" {
			tool.name = name
		}
	}
	if update.RawInput != nil {
		arguments, err := marshalOptionalJSON(update.RawInput)
		if err != nil {
			return nil, fmt.Errorf("acpagent: marshal tool call update input: %w", err)
		}
		tool.arguments = arguments
	}
	if update.Status != nil {
		tool.status = *update.Status
	}
	if update.RawOutput != nil {
		tool.rawOutput = update.RawOutput
		tool.hasRawOutput = true
	}
	if update.Content != nil {
		tool.content = append([]acpsdk.ToolCallContent(nil), update.Content...)
	}
	events, err := t.toolLifecycleEvents(update.ToolCallId, tool)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(update)
	if err != nil {
		return nil, fmt.Errorf("acpagent: marshal tool call event: %w", err)
	}
	attachToolCallExtension(events, raw)
	return events, nil
}

func (t *sessionUpdateTranslator) toolLifecycleEvents(
	id acpsdk.ToolCallId,
	tool *observedToolCall,
) ([]*event.Event, error) {
	if !terminalToolCallStatus(tool.status) {
		return []*event.Event{
			t.toolCallFrameworkEvent(id, tool.name, tool.arguments, true),
		}, nil
	}

	events := make([]*event.Event, 0, 2)
	if !tool.completionEmitted {
		tool.completionEmitted = true
		events = append(
			events,
			t.toolCallFrameworkEvent(id, tool.name, tool.arguments, false),
		)
	}
	if !tool.resultEmitted {
		result, err := toolResultContent(
			tool.rawOutput,
			tool.hasRawOutput,
			tool.content,
		)
		if err != nil {
			return nil, err
		}
		tool.resultEmitted = true
		events = append(events, t.toolResultFrameworkEvent(id, tool.name, result))
	}
	return events, nil
}

func (t *sessionUpdateTranslator) toolCallFrameworkEvent(
	id acpsdk.ToolCallId,
	name string,
	arguments []byte,
	partial bool,
) *event.Event {
	response := &model.Response{
		Object:    model.ObjectTypeChatCompletion,
		Done:      false,
		IsPartial: partial,
		Choices: []model.Choice{
			{
				Index: 0,
				Message: model.Message{
					Role: model.RoleAssistant,
					ToolCalls: []model.ToolCall{
						{
							Type: "function",
							ID:   string(id),
							Function: model.FunctionDefinitionParam{
								Name:      name,
								Arguments: append([]byte(nil), arguments...),
							},
						},
					},
				},
			},
		},
	}
	return event.NewResponseEvent(t.invocationID, t.author, response)
}

func (t *sessionUpdateTranslator) toolResultFrameworkEvent(
	id acpsdk.ToolCallId,
	name string,
	content string,
) *event.Event {
	response := &model.Response{
		Object: model.ObjectTypeToolResponse,
		Done:   false,
		Choices: []model.Choice{
			{
				Index: 0,
				Message: model.Message{
					Role:     model.RoleTool,
					ToolID:   string(id),
					ToolName: name,
					Content:  content,
				},
			},
		},
	}
	return event.NewResponseEvent(t.invocationID, t.author, response)
}

func terminalToolCallStatus(status acpsdk.ToolCallStatus) bool {
	return status == acpsdk.ToolCallStatusCompleted ||
		status == acpsdk.ToolCallStatusFailed
}

func attachToolCallExtension(events []*event.Event, raw json.RawMessage) {
	for _, evt := range events {
		if evt == nil {
			continue
		}
		evt.Extensions = map[string]json.RawMessage{
			acpToolUpdateExtension: raw,
		}
	}
}

func toolResultContent(
	rawOutput any,
	hasRawOutput bool,
	content []acpsdk.ToolCallContent,
) (string, error) {
	if hasRawOutput {
		text, err := toolRawOutputText(rawOutput)
		if err != nil {
			return "", err
		}
		if text != "" {
			return text, nil
		}
	}
	parts := make([]string, 0, len(content))
	for _, item := range content {
		if item.Content != nil {
			if text := contentBlockText(item.Content.Content); text != "" {
				parts = append(parts, text)
				continue
			}
		}
		raw, err := json.Marshal(item)
		if err != nil {
			return "", fmt.Errorf("acpagent: marshal tool call result content: %w", err)
		}
		parts = append(parts, string(raw))
	}
	return strings.Join(parts, "\n"), nil
}

func toolRawOutputText(rawOutput any) (string, error) {
	switch value := rawOutput.(type) {
	case nil:
		return "", nil
	case string:
		return value, nil
	case []byte:
		return string(value), nil
	case json.RawMessage:
		var text string
		if err := json.Unmarshal(value, &text); err == nil {
			return text, nil
		}
		return string(value), nil
	default:
		raw, err := json.Marshal(value)
		if err != nil {
			return "", fmt.Errorf("acpagent: marshal tool call raw output: %w", err)
		}
		return string(raw), nil
	}
}

func (t *sessionUpdateTranslator) planEvent(
	update *acpsdk.SessionUpdatePlan,
) ([]*event.Event, error) {
	if update == nil {
		return nil, nil
	}
	raw, err := json.Marshal(update)
	if err != nil {
		return nil, fmt.Errorf("acpagent: marshal plan update: %w", err)
	}
	response := &model.Response{
		Object:    model.ObjectTypeChatCompletionChunk,
		Done:      false,
		IsPartial: true,
	}
	evt := event.NewResponseEvent(t.invocationID, t.author, response)
	evt.Extensions = map[string]json.RawMessage{
		acpPlanExtension: raw,
	}
	return []*event.Event{evt}, nil
}

func (t *sessionUpdateTranslator) configOptionUpdateEvent(
	update *acpsdk.SessionConfigOptionUpdate,
) ([]*event.Event, error) {
	if update == nil {
		return nil, nil
	}
	raw, err := json.Marshal(newSessionConfiguration(update.ConfigOptions).snapshot())
	if err != nil {
		return nil, fmt.Errorf("acpagent: marshal session config update: %w", err)
	}
	response := &model.Response{
		Object:    model.ObjectTypeChatCompletionChunk,
		Done:      false,
		IsPartial: true,
	}
	evt := event.NewResponseEvent(t.invocationID, t.author, response)
	evt.Extensions = map[string]json.RawMessage{
		acpSessionConfigExtension: raw,
	}
	return []*event.Event{evt}, nil
}

func (t *sessionUpdateTranslator) genericSessionUpdateEvent(
	kind string,
	update acpsdk.SessionUpdate,
) ([]*event.Event, error) {
	rawUpdate, err := json.Marshal(update)
	if err != nil {
		return nil, fmt.Errorf("acpagent: marshal %s update: %w", kind, err)
	}
	rawPayload, err := json.Marshal(sessionUpdateExtensionPayload{
		Kind:   kind,
		Update: rawUpdate,
	})
	if err != nil {
		return nil, fmt.Errorf("acpagent: marshal %s extension: %w", kind, err)
	}
	response := &model.Response{
		Object:    model.ObjectTypeChatCompletionChunk,
		Done:      false,
		IsPartial: true,
	}
	evt := event.NewResponseEvent(t.invocationID, t.author, response)
	evt.Extensions = map[string]json.RawMessage{
		acpSessionUpdateExtension: rawPayload,
	}
	return []*event.Event{evt}, nil
}

func (t *sessionUpdateTranslator) finalEvent(
	response acpsdk.PromptResponse,
) *event.Event {
	finalResponse := &model.Response{
		ID:     "acpagent-final:" + t.invocationID,
		Object: model.ObjectTypeChatCompletion,
		Done:   true,
		Usage:  modelUsageFromACP(response.Usage),
		Choices: []model.Choice{
			{
				Index:        0,
				FinishReason: finishReasonFromACP(response.StopReason),
				Message: model.Message{
					Role:             model.RoleAssistant,
					Content:          t.text.String(),
					ReasoningContent: t.reasoning.String(),
					ContentParts:     cloneContentParts(t.contentParts),
				},
			},
		},
	}
	return event.NewResponseEvent(t.invocationID, t.author, finalResponse)
}

func finishReasonFromACP(reason acpsdk.StopReason) *string {
	if reason == "" {
		return nil
	}
	var mapped string
	switch reason {
	case acpsdk.StopReasonEndTurn:
		mapped = "stop"
	case acpsdk.StopReasonMaxTokens:
		mapped = "length"
	default:
		mapped = string(reason)
	}
	return &mapped
}

func contentBlockText(block acpsdk.ContentBlock) string {
	if block.Text == nil {
		return ""
	}
	return block.Text.Text
}

func assistantContent(
	block acpsdk.ContentBlock,
) (string, []model.ContentPart, error) {
	switch {
	case block.Text != nil:
		return block.Text.Text, nil, nil
	case block.ResourceLink != nil:
		part := model.ContentPart{
			Type: model.ContentTypeFile,
			File: &model.File{
				Name: block.ResourceLink.Name,
				URL:  block.ResourceLink.Uri,
			},
		}
		if block.ResourceLink.MimeType != nil {
			part.File.MimeType = *block.ResourceLink.MimeType
		}
		return "", []model.ContentPart{part}, nil
	case block.Image != nil:
		part, err := imageContentPart(block.Image)
		return "", []model.ContentPart{part}, err
	case block.Audio != nil:
		part, err := audioContentPart(block.Audio)
		return "", []model.ContentPart{part}, err
	case block.Resource != nil:
		part, err := resourceContentPart(block.Resource)
		return "", []model.ContentPart{part}, err
	default:
		return "", nil, errors.New("acpagent: unsupported assistant content block")
	}
}

func imageContentPart(
	block *acpsdk.ContentBlockImage,
) (model.ContentPart, error) {
	data, err := decodeContentBase64(block.Data, "image")
	if err != nil {
		return model.ContentPart{}, err
	}
	image := &model.Image{
		Data:   data,
		Format: block.MimeType,
	}
	if block.Uri != nil {
		image.URL = *block.Uri
	}
	if image.URL == "" && len(image.Data) == 0 {
		return model.ContentPart{}, errors.New("acpagent: image content is empty")
	}
	return model.ContentPart{
		Type:  model.ContentTypeImage,
		Image: image,
	}, nil
}

func audioContentPart(
	block *acpsdk.ContentBlockAudio,
) (model.ContentPart, error) {
	data, err := decodeContentBase64(block.Data, "audio")
	if err != nil {
		return model.ContentPart{}, err
	}
	if len(data) == 0 {
		return model.ContentPart{}, errors.New("acpagent: audio content is empty")
	}
	return model.ContentPart{
		Type: model.ContentTypeAudio,
		Audio: &model.Audio{
			Data:   data,
			Format: block.MimeType,
		},
	}, nil
}

func resourceContentPart(
	block *acpsdk.ContentBlockResource,
) (model.ContentPart, error) {
	switch {
	case block.Resource.TextResourceContents != nil:
		resource := block.Resource.TextResourceContents
		file := &model.File{
			Name: resourceFileName(resource.Uri),
			Data: []byte(resource.Text),
		}
		if len(file.Data) == 0 {
			file.URL = resource.Uri
		}
		if resource.MimeType != nil {
			file.MimeType = *resource.MimeType
		}
		return model.ContentPart{Type: model.ContentTypeFile, File: file}, nil
	case block.Resource.BlobResourceContents != nil:
		resource := block.Resource.BlobResourceContents
		data, err := decodeContentBase64(resource.Blob, "resource")
		if err != nil {
			return model.ContentPart{}, err
		}
		file := &model.File{
			Name: resourceFileName(resource.Uri),
			Data: data,
		}
		if len(file.Data) == 0 {
			file.URL = resource.Uri
		}
		if resource.MimeType != nil {
			file.MimeType = *resource.MimeType
		}
		return model.ContentPart{Type: model.ContentTypeFile, File: file}, nil
	default:
		return model.ContentPart{}, errors.New("acpagent: embedded resource is empty")
	}
}

func decodeContentBase64(value string, kind string) ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return nil, fmt.Errorf("acpagent: decode %s content: %w", kind, err)
	}
	return data, nil
}

func resourceFileName(uri string) string {
	name := uri
	if parsed, err := url.Parse(uri); err == nil && parsed.Path != "" {
		name = parsed.Path
	}
	name = path.Base(strings.TrimSpace(name))
	if name == "." || name == "/" || name == "" {
		return uri
	}
	return name
}

func preferredToolName(meta map[string]any, title string, fallback string) string {
	if name, ok := meta[permissionMetaToolName].(string); ok {
		if name = strings.TrimSpace(name); name != "" {
			return name
		}
	}
	if title = strings.TrimSpace(title); title != "" {
		return title
	}
	return fallback
}

func toolCallName(
	name *string,
	meta map[string]any,
	title string,
	fallback string,
) string {
	if name != nil {
		if name := strings.TrimSpace(*name); name != "" {
			return name
		}
	}
	return preferredToolName(meta, title, fallback)
}

func cloneContentParts(parts []model.ContentPart) []model.ContentPart {
	cloned := make([]model.ContentPart, len(parts))
	for i, part := range parts {
		cloned[i] = part
		if part.File != nil {
			file := *part.File
			file.Data = append([]byte(nil), part.File.Data...)
			cloned[i].File = &file
		}
		if part.Image != nil {
			image := *part.Image
			image.Data = append([]byte(nil), part.Image.Data...)
			cloned[i].Image = &image
		}
		if part.Audio != nil {
			audio := *part.Audio
			audio.Data = append([]byte(nil), part.Audio.Data...)
			cloned[i].Audio = &audio
		}
		if part.Video != nil {
			video := *part.Video
			video.Data = append([]byte(nil), part.Video.Data...)
			cloned[i].Video = &video
		}
	}
	return cloned
}

func marshalOptionalJSON(value any) ([]byte, error) {
	if value == nil {
		return []byte("null"), nil
	}
	return json.Marshal(value)
}

func modelUsageFromACP(usage *acpsdk.Usage) *model.Usage {
	if usage == nil {
		return nil
	}
	converted := &model.Usage{
		PromptTokens:     usage.InputTokens,
		CompletionTokens: usage.OutputTokens,
		TotalTokens:      usage.TotalTokens,
	}
	if usage.ThoughtTokens != nil {
		converted.CompletionTokensDetails.ReasoningTokens = *usage.ThoughtTokens
	}
	return converted
}
