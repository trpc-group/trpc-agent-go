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
	"sync/atomic"
	"testing"

	openaiopt "github.com/openai/openai-go/option"
	"github.com/openai/openai-go/packages/ssestream"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestGenerateContentStreamingSSEContentType(t *testing.T) {
	const (
		utf8SSE       = "text/event-stream;charset=UTF-8"
		customSSE     = "text/event-stream; profile=content-type-test"
		comment       = ": ping\n\n"
		emptyEventErr = "unexpected end of JSON input"
		first         = `data: {"id":"chat","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"}}]}` + "\n\n"
		last          = `data: {"id":"chat","choices":[{"index":0,"delta":{"content":" world"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	)
	tests := []struct {
		name, contentType, between, wantContentType, wantErr string
	}{
		{"comment", utf8SSE, comment, "text/event-stream;charset=utf-8", ""},
		{"extra separator", utf8SSE, "\n", "text/event-stream;charset=utf-8", ""},
		{"mixed case media type", "Text/Event-Stream", comment, "text/event-stream", ""},
		{"mixed case with spaced charset", "Text/Event-Stream; Charset=UTF-8", comment, "text/event-stream; charset=utf-8", ""},
		{"extension parameters unchanged", `Text/Event-Stream; tag=x; Charset="UTF-8"`, comment, "", emptyEventErr},
		{"quoted charset unchanged", `Text/Event-Stream; Charset="UTF-8"`, comment, "", emptyEventErr},
		{"registered profile", customSSE, comment, "", ""},
		{"lowercase", "text/event-stream;charset=utf-8", comment, "", ""},
		{"no comment", utf8SSE, "", "text/event-stream;charset=utf-8", ""},
		{"truncated chunk", utf8SSE, "data: {\"id\":\n\n", "text/event-stream;charset=utf-8", emptyEventErr},
		{"provider error", utf8SSE, `data: {"error":{"message":"bad request"}}` + "\n\n", "text/event-stream;charset=utf-8", "bad request"},
		{"not SSE", "text/event-stream-extra", comment, "", emptyEventErr},
		{"malformed parameters", "text/event-stream; charset", comment, "", emptyEventErr},
		{"unsupported charset", "text/event-stream;charset=utf-16", comment, "", emptyEventErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.contentType == customSSE {
				var calls atomic.Int32
				ssestream.RegisterDecoder(customSSE, func(body io.ReadCloser) ssestream.Decoder {
					calls.Add(1)
					return newTolerantEventStreamDecoder(body)
				})
				t.Cleanup(func() { require.EqualValues(t, 1, calls.Load()) })
			}

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				_, _ = io.WriteString(w, first+tt.between+last)
			}))
			defer server.Close()

			var observed, captured *http.Response
			m := New("test", WithBaseURL(server.URL), WithAPIKey("test-key"),
				WithOpenAIOptions(
					openaiopt.WithResponseInto(&captured),
					openaiopt.WithMiddleware(func(req *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
						var err error
						observed, err = next(req)
						return observed, err
					}),
				))
			responses, err := m.GenerateContent(context.Background(), &model.Request{
				Messages:         []model.Message{model.NewUserMessage("hi")},
				GenerationConfig: model.GenerationConfig{Stream: true},
			})
			require.NoError(t, err)
			var final *model.Response
			var partial strings.Builder
			for response := range responses {
				if response.Done {
					require.Nil(t, final, "multiple terminal responses")
					final = response
				} else if response.IsPartial && len(response.Choices) > 0 {
					partial.WriteString(response.Choices[0].Delta.Content)
				}
			}
			require.NotNil(t, observed)
			require.Equal(t, tt.contentType, observed.Header.Get("Content-Type"))
			require.NotNil(t, captured)
			wantContentType := tt.wantContentType
			if wantContentType == "" {
				wantContentType = tt.contentType
			}
			require.Equal(t, wantContentType, captured.Header.Get("Content-Type"))
			require.NotNil(t, final)
			if tt.wantErr != "" {
				require.Equal(t, "hello", partial.String())
				require.NotNil(t, final.Error)
				require.Equal(t, model.ErrorTypeStreamError, final.Error.Type)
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

func TestTolerantEventStreamDecoderPreservesFirstChunkAfterBOM(t *testing.T) {
	body := "\uFEFFdata: {\"first\":true}\r\n\r\ndata: [DONE]\r\n\r\n"
	decoder := newTolerantEventStreamDecoder(io.NopCloser(strings.NewReader(body)))
	t.Cleanup(func() { require.NoError(t, decoder.Close()) })

	var payloads []string
	for decoder.Next() {
		payloads = append(payloads, string(decoder.Event().Data))
	}
	require.NoError(t, decoder.Err())
	require.Equal(t, []string{`{"first":true}`, "[DONE]"}, payloads)
}
