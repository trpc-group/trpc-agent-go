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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openai/openai-go/v3/option"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestStreamProviderDataUsesDoneReasoningCiphertext(t *testing.T) {
	const doneReasoning = `{"type":"reasoning","id":"rs_done","summary":[],"encrypted_content":"opaque-item-done","future_extension":{"keep":true}}`
	const terminalReasoning = `{"type":"reasoning","id":"rs_done","summary":[],"encrypted_content":"opaque-terminal-snapshot","future_extension":{"keep":true}}`
	const message = `{"type":"message","id":"msg_done","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ready"}]}`
	requests := make(chan map[string]json.RawMessage, 2)
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- mustReadJSONBody(t, r)
		calls++
		if calls == 1 {
			writeSSE(w,
				`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_done","summary":[],"encrypted_content":"incomplete-added-state"}}`,
				`{"type":"response.output_item.done","output_index":0,"item":`+doneReasoning+`}`,
				`{"type":"response.output_item.done","output_index":1,"item":`+message+`}`,
				`{"type":"response.completed","response":{"id":"r","status":"completed","output":[`+terminalReasoning+`,`+message+`]}}`,
			)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"next","status":"completed","output":[]}`)
	}))
	defer srv.Close()
	m := New("test-model", WithAPIKey("offline"), WithBaseURL(srv.URL), WithOpenAIOptions(option.WithMaxRetries(0)))
	ch, err := m.GenerateContent(context.Background(), &model.Request{Messages: []model.Message{model.NewUserMessage("start")}, GenerationConfig: model.GenerationConfig{Stream: true}})
	require.NoError(t, err)
	got := collect(t, ch)
	require.Len(t, got, 1)
	require.Nil(t, got[0].Error)
	require.True(t, got[0].Done)
	encoded, err := json.Marshal(got[0].Choices[0].Message)
	require.NoError(t, err)
	var restored model.Message
	require.NoError(t, json.Unmarshal(encoded, &restored))
	require.NotNil(t, restored.ProviderData)
	payload := restored.ProviderData.Payload
	require.JSONEq(t, `[`+doneReasoning+`,`+message+`]`, string(payload))
	ch, err = m.GenerateContent(context.Background(), &model.Request{Messages: []model.Message{model.NewUserMessage("start"), restored, model.NewUserMessage("continue")}})
	require.NoError(t, err)
	for _, response := range collect(t, ch) {
		require.Nil(t, response.Error)
	}
	<-requests
	var input []json.RawMessage
	require.NoError(t, json.Unmarshal((<-requests)["input"], &input))
	require.Len(t, input, 4)
	require.JSONEq(t, doneReasoning, string(input[1]), "the full done reasoning item is replayed without editing or re-encrypting it")
}

func TestStreamReplaysReasoningInDoneOrder(t *testing.T) {
	const first = `{"type":"reasoning","id":"rs","summary":[{"type":"summary_text","text":"first"}]}`
	const second = `{"type":"reasoning","id":"rs","summary":[],"encrypted_content":"second-state"}`
	const message = `{"type":"message","id":"final","role":"assistant","status":"completed","content":[{"type":"output_text","text":"answer"}]}`
	const snapshot = `{"type":"reasoning","id":"rs","summary":[],"encrypted_content":"terminal-state"}`
	const pending = `{"type":"reasoning","id":"rs","status":"in_progress","summary":[]}`
	done := func(index int, item string) string {
		return fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, index, item)
	}
	completed := func(item string) string {
		return `{"type":"response.completed","response":{"id":"r","status":"completed","output":[` + item + `]}}`
	}
	for _, tc := range []struct {
		name           string
		items          []string
		terminal, want string
	}{
		{"no ciphertext fallback", []string{done(0, first)}, snapshot, first},
		{"repeated ID and reversed indices", []string{done(2, first), done(0, second)}, snapshot, first + "," + second},
		{"invalid terminal reasoning", []string{done(0, first)}, pending, first},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := collectStream(t, append(tc.items, done(3, message), completed(tc.terminal))...)
			require.Len(t, got, 1)
			require.Nil(t, got[0].Error)
			msg := got[0].Choices[0].Message
			require.Equal(t, "first", msg.ReasoningContent)
			require.Equal(t, "answer", msg.Content)
			require.NotNil(t, msg.ProviderData)
			require.JSONEq(t, "["+tc.want+","+message+"]", string(msg.ProviderData.Payload))
		})
	}
	got := collectStream(t, done(0, pending), completed(snapshot))
	require.Contains(t, requireTerminalError(t, got).Message, "in_progress")
}
