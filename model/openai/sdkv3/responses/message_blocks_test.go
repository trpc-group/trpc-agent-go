//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package responses

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openai/openai-go/v3/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestGenerateContentAcceptsBlockOnlyEndpoint(t *testing.T) {
	const wantInput = `[
		{"type":"message","role":"system","content":[{"type":"input_text","text":"first rule"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":" hi\n"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"past answer","annotations":[]}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"look"},{"type":"input_image","detail":"low","image_url":"https://example.test/cat.png"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"caption","annotations":[]}]},
		{"type":"message","role":"assistant","content":[{"type":"input_text","text":"my image"},{"type":"input_image","detail":"high","image_url":"https://example.test/cat.png"},{"type":"input_text","text":"caption"}]},
		{"type":"message","role":"assistant","content":[{"type":"input_text","text":"my file"},{"type":"input_text","text":"caption"},{"type":"input_file","file_id":"file-123"}]},
		{"type":"message","role":"system","content":[{"type":"input_text","text":"later rule"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":""}]}
	]`
	image := model.NewUserMessage("look")
	image.AddImageURL("https://example.test/cat.png", "low")
	caption := "caption"
	parts := model.Message{Role: model.RoleAssistant, ContentParts: []model.ContentPart{{Type: model.ContentTypeText, Text: &caption}}}
	assistantImage := model.NewAssistantMessage("my image")
	assistantImage.AddImageURL("https://example.test/cat.png", "high")
	assistantImage.ContentParts = append(assistantImage.ContentParts, parts.ContentParts...)
	assistantFile := model.NewAssistantMessage("my file")
	assistantFile.ContentParts = append(assistantFile.ContentParts, parts.ContentParts...)
	assistantFile.AddFileID("file-123")
	for _, tt := range []struct {
		name   string
		stream bool
	}{{"non-streaming", false}, {"streaming", true}} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Input        json.RawMessage `json:"input"`
					Instructions string          `json:"instructions"`
					Stream       bool            `json:"stream"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, "invalid JSON", http.StatusBadRequest)
					return
				}
				if !assert.JSONEq(t, wantInput, string(body.Input)) ||
					!assert.Equal(t, "separate instructions", body.Instructions) ||
					!assert.Equal(t, tt.stream, body.Stream) {
					http.Error(w, "expected message content blocks", http.StatusBadRequest)
					return
				}
				const response = `{"id":"r","status":"completed","output":[]}`
				if body.Stream {
					writeSSE(w, `{"type":"response.completed","response":`+response+`}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, response)
			}))
			defer srv.Close()
			m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL), WithOpenAIOptions(option.WithMaxRetries(0)))
			ch, err := m.GenerateContent(context.Background(), &model.Request{
				Messages: []model.Message{
					model.NewSystemMessage("first rule"),
					model.NewUserMessage(" hi\n"),
					model.NewAssistantMessage("past answer"),
					image,
					parts,
					assistantImage,
					assistantFile,
					model.NewSystemMessage("later rule"),
					model.NewUserMessage(""),
				},
				GenerationConfig: model.GenerationConfig{Stream: tt.stream},
				ExtraFields:      map[string]any{"instructions": "separate instructions"},
			})
			require.NoError(t, err)
			got := collect(t, ch)
			require.Len(t, got, 1)
			require.True(t, got[0].Done)
			require.Nil(t, got[0].Error)
		})
	}
}
