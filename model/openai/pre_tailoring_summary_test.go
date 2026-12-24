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
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/openai/openai-go"
	openaiopt "github.com/openai/openai-go/option"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// An embedded implementation returns the same MiddleOut result, but is
// nevertheless a caller-provided strategy and cannot establish proof.
type embeddedMiddleOutStrategy struct{ *model.MiddleOutStrategy }

// proofDoOnlyClient represents named/proxy clients that implement Do without
// inheriting any other methods from *http.Client.
type proofDoOnlyClient struct {
	do func(*http.Request) (*http.Response, error)
}

func (c *proofDoOnlyClient) Do(r *http.Request) (*http.Response, error) {
	return c.do(r)
}

func TestPreTailoringSummaryActualHTTPTransport(t *testing.T) {
	for _, tc := range []struct {
		name           string
		extra          []Option
		reason         string
		rewrite        bool
		unapproved     bool
		customStrategy bool
		stream         bool
	}{
		{name: "default"},
		{name: "stream with proof", stream: true},
		{name: "stream without recovery view", stream: true},
		{name: "stream with embedded strategy", customStrategy: true, stream: true,
			extra: []Option{WithTailoringStrategy(&embeddedMiddleOutStrategy{model.NewMiddleOutStrategy(model.NewSimpleTokenCounter())})}},
		{name: "custom HeadOut strategy", customStrategy: true,
			extra: []Option{WithTailoringStrategy(model.NewHeadOutStrategy(model.NewSimpleTokenCounter()))}},
		{name: "typed headers"},
		{name: "raw SDK timeout client and middleware"},
		{name: "raw SDK Do-only client", stream: true},
		{name: "opaque read-only callback", extra: []Option{WithChatRequestCallback(func(context.Context, *sdk.ChatCompletionNewParams) {})}},
		{name: "opaque JSON callback", extra: []Option{WithChatRequestJSONCallback(func(context.Context, []byte, error) {})}},
		{name: "raw SDK option", extra: []Option{WithOpenAIOptions(openaiopt.WithHeader("X-Example", "opaque"))}},
		{name: "top-level override", extra: []Option{WithExtraFields(map[string]any{"messages": []any{map[string]any{"role": "user", "content": "explicit override"}}})}, reason: modelrequest.PreTailoringMessagesOverridden, rewrite: true},
		{name: "nested override", extra: []Option{WithExtraFields(map[string]any{"messages.1.content": "explicit override"})}, reason: modelrequest.PreTailoringMessagesOverridden, rewrite: true},
		{name: "late SDK middleware rewrite", rewrite: true},
		{name: "late callback rewrite", extra: []Option{WithChatRequestCallback(func(_ context.Context, p *sdk.ChatCompletionNewParams) {
			p.Messages[1] = sdk.UserMessage("actual changed text")
		})}, rewrite: true},
		{name: "input changed by wrapper", unapproved: true, reason: modelrequest.PreTailoringMessagesMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, iter := range []bool{false, true} {
				t.Run(map[bool]string{false: "channel", true: "iterator"}[iter], func(t *testing.T) {
					bodies := make(chan string, 1)
					headers := make(chan http.Header, 1)
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						body, err := io.ReadAll(r.Body)
						if err != nil {
							http.Error(w, "bad request", http.StatusBadRequest)
							return
						}
						bodies <- string(body)
						headers <- r.Header.Clone()
						if tc.stream {
							w.Header().Set("Content-Type", "text/event-stream")
							_, _ = io.WriteString(w, "data: {\"id\":\"fixture\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"gpt-4o-mini\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
							return
						}
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"id":"fixture","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
					}))
					t.Cleanup(server.Close)
					options := []Option{WithAPIKey("mock"), WithBaseURL(server.URL), WithEnableTokenTailoring(true), WithMaxInputTokens(60)}
					options = append(options, tc.extra...)
					switch tc.name {
					case "typed headers":
						options = append(options, WithHeaders(map[string]string{"X-Example": "typed"}))
					case "raw SDK timeout client and middleware":
						options = append(options, WithOpenAIOptions(openaiopt.WithHTTPClient(&http.Client{Timeout: time.Second}),
							openaiopt.WithRequestTimeout(time.Second), openaiopt.WithMiddleware(replayChatProofFixtureBody(false))))
					case "raw SDK Do-only client":
						client := &http.Client{Timeout: time.Second}
						options = append(options, WithOpenAIOptions(
							openaiopt.WithHTTPClient(&proofDoOnlyClient{do: func(req *http.Request) (*http.Response, error) {
								req.Header.Set("X-Test-HTTP-Client", "do-only")
								return client.Do(req)
							}}),
							openaiopt.WithRequestTimeout(time.Second),
							openaiopt.WithMiddleware(replayChatProofFixtureBody(false)),
						))
					case "late SDK middleware rewrite":
						options = append(options, WithOpenAIOptions(openaiopt.WithMiddleware(replayChatProofFixtureBody(true))))
					}
					m := New("gpt-4o-mini", options...)
					req := &model.Request{Messages: []model.Message{
						model.NewSystemMessage("instruction"), model.NewUserMessage(strings.Repeat("old question ", 200)),
						model.NewAssistantMessage("old answer"), model.NewUserMessage("new question"),
					}}
					req.Stream = tc.stream
					ctx, obs := modelrequest.ObserveTokenTailoring(context.Background(), nil)
					if tc.name != "stream without recovery view" {
						ctx = modelrequest.WithPreTailoringSummary(ctx, func(*model.Request) bool { return !tc.unapproved })
					}
					assert := func(resp *model.Response) bool { require.Nil(t, resp.Error); return true }
					if iter {
						seq, err := m.GenerateContentIter(ctx, req)
						require.NoError(t, err)
						seq(assert)
					} else {
						responses, err := m.GenerateContent(ctx, req)
						require.NoError(t, err)
						for resp := range responses {
							assert(resp)
						}
					}
					require.Len(t, bodies, 1)
					body := <-bodies
					require.NotContains(t, body, "old question")
					if tc.rewrite {
						require.NotContains(t, body, "new question")
					} else {
						require.Contains(t, body, "new question")
					}
					if tc.name == "typed headers" {
						require.Equal(t, "typed", (<-headers).Get("X-Example"))
					}
					if tc.name == "raw SDK Do-only client" {
						require.Equal(t, "do-only", (<-headers).Get("X-Test-HTTP-Client"))
					}
					records := obs.Snapshot()
					require.Len(t, records, 1)
					require.Equal(t, 2, records[0].AfterMessages)
					if tc.customStrategy {
						require.Zero(t, records[0].OverBudgetInputTokens)
					} else {
						require.Greater(t, records[0].OverBudgetInputTokens, records[0].MaxInputTokens)
					}
					require.Equal(t, tc.reason, records[0].PreTailoringRejection)
				})
			}
		})
	}
}

func TestTailoringBudgetPressureDoesNotImplyMessageMutation(t *testing.T) {
	var records []modelrequest.TokenTailoringRecord
	ctx, observer := modelrequest.ObserveTokenTailoring(context.Background(), func(r modelrequest.TokenTailoringRecord) {
		records = append(records, r)
	})
	ctx = modelrequest.WithPreTailoringSummary(ctx, func(*model.Request) bool { return true })
	m := New("gpt-4o-mini", WithAPIKey("mock"), WithEnableTokenTailoring(true), WithMaxInputTokens(60))
	messages := []model.Message{
		model.NewSystemMessage("instruction"),
		model.NewUserMessage(strings.Repeat("current question ", 100)),
	}
	req := &model.Request{Messages: append([]model.Message(nil), messages...)}
	_, _, err := m.prepareChatRequest(ctx, req)
	require.NoError(t, err)
	require.Equal(t, messages, req.Messages, "a protected overflow leaves the same best-effort request")
	require.Len(t, records, 1)
	require.True(t, records[0].Unchanged)
	require.Greater(t, records[0].OverBudgetInputTokens, records[0].MaxInputTokens)
	require.Empty(t, observer.Snapshot(), "the existing mutation telemetry must not count a pressure-only signal")
}

func replayChatProofFixtureBody(rewrite bool) openaiopt.Middleware {
	return func(req *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
		old := req.Body
		body, err := io.ReadAll(old)
		if err != nil {
			return nil, err
		}
		if rewrite {
			body = bytes.Replace(body, []byte("new question"), []byte("actual changed text"), 1)
		}
		req.Body = io.NopCloser(bytes.NewReader(body)) // Keep GetBody deliberately stale.
		req.ContentLength = int64(len(body))
		if err := old.Close(); err != nil {
			return nil, err
		}
		return next(req)
	}
}
