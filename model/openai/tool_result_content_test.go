//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	agentlog "trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func captureWarnings(t *testing.T) *stubLogger {
	t.Helper()
	logger := &stubLogger{}
	original := agentlog.Default
	agentlog.Default = logger
	t.Cleanup(func() { agentlog.Default = original })
	return logger
}

func textContentPart(text string) model.ContentPart {
	return model.ContentPart{Type: model.ContentTypeText, Text: &text}
}

func imageContentPart() model.ContentPart {
	return model.ContentPart{
		Type:  model.ContentTypeImage,
		Image: &model.Image{Data: []byte{1, 2, 3}, Format: "png"},
	}
}

type toolMessageWire struct {
	Content    string `json:"content"`
	Role       string `json:"role"`
	ToolCallID string `json:"tool_call_id"`
}

func convertSingleToolMessage(t *testing.T, msg model.Message) (toolMessageWire, string) {
	t.Helper()
	converted := New("test-model").convertMessages([]model.Message{msg})
	require.Len(t, converted, 1)
	require.NotNil(t, converted[0].OfTool)
	raw, err := json.Marshal(converted[0])
	require.NoError(t, err)
	var wire toolMessageWire
	require.NoError(t, json.Unmarshal(raw, &wire))
	require.Equal(t, "tool", wire.Role)
	require.Equal(t, msg.ToolID, wire.ToolCallID)
	return wire, string(raw)
}

func TestConvertMessages_ToolMessageTextParts(t *testing.T) {
	text := "with ref"
	tests := []struct {
		name       string
		msg        model.Message
		want       string
		wantWarn   bool
		warnSubstr []string
	}{
		{
			name: "mixed text and image keeps text in order",
			msg: model.Message{
				Role:     model.RoleTool,
				ToolID:   "c1",
				ToolName: "read_image",
				ContentParts: []model.ContentPart{
					textContentPart("before"),
					imageContentPart(),
					textContentPart(" after"),
				},
			},
			want:       "before after",
			wantWarn:   true,
			warnSubstr: []string{"read_image", "c1", "image"},
		},
		{
			name: "text-only parts are joined without warning",
			msg: model.Message{
				Role:   model.RoleTool,
				ToolID: "c2",
				ContentParts: []model.ContentPart{
					textContentPart("one"),
					textContentPart("two"),
				},
			},
			want: "onetwo",
		},
		{
			name: "image-only result stays empty with warning",
			msg: model.Message{
				Role:         model.RoleTool,
				ToolID:       "c3",
				ToolName:     "screenshot",
				ContentParts: []model.ContentPart{imageContentPart()},
			},
			want:       "",
			wantWarn:   true,
			warnSubstr: []string{"screenshot", "c3", "image"},
		},
		{
			name: "existing content precedes text parts",
			msg: model.Message{
				Role:         model.RoleTool,
				ToolID:       "c4",
				Content:      "prefix|",
				ContentParts: []model.ContentPart{textContentPart("suffix")},
			},
			want: "prefix|suffix",
		},
		{
			name: "explicit empty text part keeps empty result",
			msg: model.Message{
				Role:         model.RoleTool,
				ToolID:       "c5",
				ContentParts: []model.ContentPart{textContentPart("")},
			},
			want: "",
		},
		{
			name: "ordinary content without parts is unchanged",
			msg: model.Message{
				Role:    model.RoleTool,
				ToolID:  "c6",
				Content: `{"result":"ok"}`,
			},
			want: `{"result":"ok"}`,
		},
		{
			name: "other unsupported parts are dropped with warning",
			msg: model.Message{
				Role:   model.RoleTool,
				ToolID: "c7",
				ContentParts: []model.ContentPart{
					textContentPart("kept"),
					{Type: model.ContentTypeAudio, Audio: &model.Audio{Format: "wav"}},
					{Type: model.ContentTypeVideo, Video: &model.Video{Format: "mp4"}},
					{Type: model.ContentTypeFile, File: &model.File{Name: "a.txt"}},
					{Type: "custom"},
					{Type: model.ContentTypeText, Text: &text, ContentRef: &model.ContentRef{
						ArtifactRef: "artifact://note@0",
					}},
				},
			},
			want:       "kept",
			wantWarn:   true,
			warnSubstr: []string{"text(content_ref)", "audio", "video", "file", "custom"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := captureWarnings(t)
			wire, firstWire := convertSingleToolMessage(t, tt.msg)
			require.Equal(t, tt.want, wire.Content)

			if !tt.wantWarn {
				require.False(t, logger.warnfCalled)
			} else {
				require.True(t, logger.warnfCalled)
				for _, substr := range tt.warnSubstr {
					require.Contains(t, logger.warnfMsg, substr)
				}
			}

			// The same message must serialize to the same request bytes.
			for i := 0; i < 5; i++ {
				_, again := convertSingleToolMessage(t, tt.msg)
				require.Equal(t, firstWire, again)
			}
		})
	}
}

func TestModel_GenerateContent_ToolResultContentMixedKeepsText(t *testing.T) {
	logger := captureWarnings(t)

	var (
		mu       sync.Mutex
		requests []map[string]any
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"id":"mixed-tool-result",
			"object":"chat.completion",
			"created":1699200000,
			"model":"test-model",
			"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]
		}`)
	}))
	defer server.Close()

	m := New("test-model", WithBaseURL(server.URL), WithAPIKey("test-key"))
	req := &model.Request{
		Messages: []model.Message{
			model.NewUserMessage("describe the image"),
			{
				Role: model.RoleAssistant,
				ToolCalls: []model.ToolCall{{
					ID:   "c1",
					Type: "function",
					Function: model.FunctionDefinitionParam{
						Name:      "read_image",
						Arguments: []byte(`{}`),
					},
				}},
			},
			{
				Role:     model.RoleTool,
				ToolID:   "c1",
				ToolName: "read_image",
				ContentParts: []model.ContentPart{
					textContentPart("loaded cat.png, 800x600"),
					imageContentPart(),
				},
			},
		},
		GenerationConfig: model.GenerationConfig{Stream: false},
	}

	stream, err := m.GenerateContent(context.Background(), req)
	require.NoError(t, err)
	for range stream {
	}

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, requests, 1)
	rawMessages, ok := requests[0]["messages"].([]any)
	require.True(t, ok)
	var toolMessages []map[string]any
	for _, item := range rawMessages {
		message, ok := item.(map[string]any)
		require.True(t, ok)
		if message["role"] == "tool" {
			toolMessages = append(toolMessages, message)
		}
	}
	require.Len(t, toolMessages, 1)
	require.Equal(t, "c1", toolMessages[0]["tool_call_id"])
	require.Equal(t, "loaded cat.png, 800x600", toolMessages[0]["content"])

	require.True(t, logger.warnfCalled)
	require.Contains(t, logger.warnfMsg, "read_image")
	require.Contains(t, logger.warnfMsg, "image")
}
