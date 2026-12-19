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
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestAudioUserAndToolWire(t *testing.T) {
	user := model.NewUserMessage("listen")
	user.AddAudioData([]byte("wav"), "wav")
	user.AddAudioURL("data:audio/mpeg;base64,bXAz", "")
	result := model.NewToolMessage("call_image", "read_image", "compare")
	result.AddImageData([]byte("png"), "low", "png")
	result.AddAudioData([]byte("mp3"), "audio/mpeg")
	text := "last"
	result.ContentParts = append(result.ContentParts, model.ContentPart{Type: model.ContentTypeText, Text: &text})
	got := captureRequest(t, &model.Request{Messages: []model.Message{user, imageToolCall(), result}})
	input := got.body["input"].([]any)
	require.Len(t, input, 3)
	requireJSONField(t, `{"type":"message","role":"user","content":[
		{"type":"input_text","text":"listen"},
		{"type":"input_audio","audio_url":"data:audio/wav;base64,d2F2"},
		{"type":"input_audio","audio_url":"data:audio/mpeg;base64,bXAz"}]}`, input[0])
	requireJSONField(t, `{"type":"function_call_output","call_id":"call_image","output":[
		{"type":"input_text","text":"compare"},
		{"type":"input_image","image_url":"data:image/png;base64,cG5n","detail":"low"},
		{"type":"input_audio","audio_url":"data:audio/mpeg;base64,bXAz"},
		{"type":"input_text","text":"last"}]}`, input[2])
	require.Nil(t, got.body["tools"])
}

func TestAudioInvalidBeforeHTTP(t *testing.T) {
	srv, calls := rejectingServer(t)
	m := New("model", WithAPIKey("test"), WithBaseURL(srv.URL))
	for _, audio := range []*model.Audio{
		nil, {}, {Format: "mp3"}, {Data: []byte("raw"), Format: "pcm"},
		{URL: "https://example.test/a.wav", Data: []byte("ignored"), Format: "wav"},
		{URL: "data:audio/wav;base64,?"}, {URL: "data:video/mp4;base64,QQ=="},
	} {
		part := model.ContentPart{Type: model.ContentTypeAudio, Audio: audio}
		for _, messages := range [][]model.Message{
			{{Role: model.RoleUser, ContentParts: []model.ContentPart{part}}},
			{imageToolCall(), {Role: model.RoleTool, ToolID: "call_image", ContentParts: []model.ContentPart{part}}},
		} {
			_, err := m.GenerateContent(context.Background(), &model.Request{Messages: messages})
			require.ErrorContains(t, err, "audio")
		}
	}
	for _, role := range []model.Role{model.RoleAssistant, model.RoleSystem} {
		msg := model.Message{Role: role}
		msg.AddAudioData([]byte("wav"), "wav")
		_, err := m.GenerateContent(context.Background(), &model.Request{Messages: []model.Message{msg}})
		require.ErrorContains(t, err, "role")
	}
	require.Zero(t, calls.Load())
}
