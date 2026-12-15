//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	openaiopt "github.com/openai/openai-go/option"
	"github.com/openai/openai-go/packages/ssestream"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestGenerateContentStreamingSSEContentType(t *testing.T) {
	const (
		utf8SSE       = "text/event-stream;charset=UTF-8"
		comment       = ": ping\n\n"
		emptyEventErr = "unexpected end of JSON input"
		first         = `data: {"id":"chat","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"}}]}` + "\n\n"
		last          = `data: {"id":"chat","choices":[{"index":0,"delta":{"content":" world"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	)
	tests := []struct {
		name, contentType, between, wantErr string
	}{
		{"comment", utf8SSE, comment, ""},
		{"extra separator", utf8SSE, "\n", ""},
		{"mixed case with parameters", `Text/Event-Stream; tag=x; Charset="UTF-8"`, comment, ""},
		{"lowercase", "text/event-stream;charset=utf-8", comment, ""},
		{"no comment", utf8SSE, "", ""},
		{"truncated chunk", utf8SSE, "data: {\"id\":\n\n", emptyEventErr},
		{"provider error", utf8SSE, `data: {"error":{"message":"bad request"}}` + "\n\n", "bad request"},
		{"not SSE", "text/event-stream-extra", comment, emptyEventErr},
		{"malformed parameters", "text/event-stream; charset", comment, emptyEventErr},
		{"unsupported charset", "text/event-stream;charset=utf-16", comment, emptyEventErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				_, _ = io.WriteString(w, first+tt.between+last)
			}))
			defer server.Close()

			var observed *http.Response
			m := New("test", WithBaseURL(server.URL), WithAPIKey("test-key"),
				WithOpenAIOptions(openaiopt.WithMiddleware(func(req *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
					var err error
					observed, err = next(req)
					return observed, err
				})))
			responses, err := m.GenerateContent(context.Background(), &model.Request{
				Messages:         []model.Message{model.NewUserMessage("hi")},
				GenerationConfig: model.GenerationConfig{Stream: true},
			})
			require.NoError(t, err)
			var final *model.Response
			for response := range responses {
				if response.Done {
					final = response
				}
			}
			require.NotNil(t, observed)
			require.Equal(t, tt.contentType, observed.Header.Get("Content-Type"))
			require.NotNil(t, final)
			if tt.wantErr != "" {
				require.NotNil(t, final.Error)
				require.Contains(t, final.Error.Message, tt.wantErr)
				return
			}
			require.Nil(t, final.Error)
			require.Len(t, final.Choices, 1)
			require.Equal(t, "hello world", final.Choices[0].Message.Content)
		})
	}
}

func TestTolerantEventStreamDecoderSkipsNonJSONAndTrimsPayload(t *testing.T) {
	body := strings.Join([]string{
		": keep-alive\n\n",
		"data: : OPENROUTER PROCESSING\n\n",
		"event: message\n" + `data: {"ok":true}` + "\n\n",
		"data: [DONE]\n\n",
	}, "")
	decoder := newTolerantEventStreamDecoder(io.NopCloser(strings.NewReader(body)))
	defer func() {
		require.NoError(t, decoder.Close())
	}()

	var events []ssestream.Event
	for decoder.Next() {
		events = append(events, decoder.Event())
	}

	require.NoError(t, decoder.Err())
	require.Len(t, events, 2)
	require.Equal(t, "message", events[0].Type)
	require.Equal(t, []byte(`{"ok":true}`), events[0].Data)
	require.Equal(t, []byte("[DONE]"), events[1].Data)
}
