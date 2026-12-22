//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package gemini

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/genai"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestGenerateContentReplaysFunctionResponseIDs(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			m, replies, requests := newFunctionResponseModel(t, stream)
			req := &model.Request{GenerationConfig: model.GenerationConfig{Stream: stream}}
			var want []lookupRecord
			generate := func(reply string) model.Message {
				t.Helper()
				replies <- reply
				responses, err := m.GenerateContent(t.Context(), req)
				require.NoError(t, err)
				var final *model.Response
				for response := range responses {
					require.Nil(t, response.Error)
					if response.Done {
						final = response
					}
				}
				require.NotNil(t, final)
				require.Len(t, final.Choices, 1)
				require.Len(t, requests, 1)
				require.Equal(t, functionHistory{calls: want, results: want}, <-requests)
				return final.Choices[0].Message
			}

			// Repeat the same function across turns with a provider ID and a generated ID.
			req.Messages = append(req.Messages, model.NewUserMessage("Look up A."))
			first := generate(`{"functionCall":{"name":"lookup","id":"provider-A","args":{"order":"A"}}}`)
			require.Len(t, first.ToolCalls, 1)
			require.Equal(t, "provider-A", first.ToolCalls[0].ID)
			want = append(want, lookupRecord{"provider-A", "A"})
			req.Messages = append(req.Messages, first, model.NewToolMessage("provider-A", "lookup", `{"order":"A"}`))
			answer := generate(`{"text":"done"}`)

			req.Messages = append(req.Messages, answer, model.NewUserMessage("Look up B."))
			second := generate(`{"functionCall":{"name":"lookup","args":{"order":"B"}}}`)
			require.Len(t, second.ToolCalls, 1)
			id := second.ToolCalls[0].ID
			require.NotEmpty(t, id)
			require.NotEqual(t, "provider-A", id)
			want = append(want, lookupRecord{id, "B"})
			req.Messages = append(req.Messages, second, model.NewToolMessage(id, "lookup", `{"order":"B"}`))
			require.Equal(t, "done", generate(`{"text":"done"}`).Content)
		})
	}
}

type lookupRecord struct {
	id    string
	order any
}

type functionHistory struct {
	calls, results []lookupRecord
}

func newFunctionResponseModel(t *testing.T, stream bool) (*Model, chan<- string, <-chan functionHistory) {
	t.Helper()
	method := "generateContent"
	if stream {
		method = "streamGenerateContent"
	}
	requests := make(chan functionHistory, 1)
	replies := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models/gemini-test:"+method || (stream && r.URL.Query().Get("alt") != "sse") {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Contents []struct {
				Parts []struct {
					FunctionCall     *genai.FunctionCall     `json:"functionCall"`
					FunctionResponse *genai.FunctionResponse `json:"functionResponse"`
				} `json:"parts"`
			} `json:"contents"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var h functionHistory
		for _, content := range body.Contents {
			for _, part := range content.Parts {
				if call := part.FunctionCall; call != nil {
					h.calls = append(h.calls, lookupRecord{call.ID, call.Args["order"]})
				}
				if result := part.FunctionResponse; result != nil {
					h.results = append(h.results, lookupRecord{result.ID, result.Response["order"]})
				}
			}
		}
		select {
		case reply := <-replies:
			requests <- h
			const response = `{"candidates":[{"content":{"role":"model","parts":[%s]},"finishReason":"STOP"}]}`
			if stream {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: "+response+"\n\n", reply)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, response, reply)
		default:
			http.Error(w, "unexpected Gemini request", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)

	m, err := New(t.Context(), "gemini-test", WithGeminiClientConfig(&genai.ClientConfig{
		APIKey: "test", Backend: genai.BackendGeminiAPI,
		HTTPOptions: genai.HTTPOptions{BaseURL: server.URL, APIVersion: "v1beta"},
	}))
	require.NoError(t, err)
	return m, replies, requests
}
