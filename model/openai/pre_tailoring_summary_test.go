// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.

package openai

import (
	"bytes"
	"context"
	"encoding/json"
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
		name       string
		extra      []Option
		reason     string
		rewrite    bool
		unapproved bool
		noProof    bool
		stream     bool
	}{
		{name: "default"},
		{name: "stream with proof", stream: true},
		{name: "stream without proof opt-in", noProof: true, stream: true},
		{name: "stream with embedded strategy", noProof: true, stream: true,
			extra: []Option{WithTailoringStrategy(&embeddedMiddleOutStrategy{model.NewMiddleOutStrategy(model.NewSimpleTokenCounter())})}},
		{name: "custom HeadOut strategy", noProof: true,
			extra: []Option{WithTailoringStrategy(model.NewHeadOutStrategy(model.NewSimpleTokenCounter()))}},
		{name: "typed headers"},
		{name: "audited timeout client middleware"},
		{name: "audited Do-only client", stream: true},
		{name: "nil audited client falls back", extra: []Option{WithBytePreservingHTTPClient(nil)}},
		{name: "typed nil HTTP client falls back", extra: []Option{WithBytePreservingHTTPClient((*http.Client)(nil))}},
		{name: "typed nil Do client falls back", extra: []Option{WithBytePreservingHTTPClient((*proofDoOnlyClient)(nil))}},
		{name: "opaque read-only callback", extra: []Option{WithChatRequestCallback(func(context.Context, *sdk.ChatCompletionNewParams) {})}, reason: modelrequest.PreTailoringTransportUnconfirmed},
		{name: "opaque JSON callback", extra: []Option{WithChatRequestJSONCallback(func(context.Context, []byte, error) {})}, reason: modelrequest.PreTailoringTransportUnconfirmed},
		{name: "raw SDK option", extra: []Option{WithOpenAIOptions(openaiopt.WithHeader("X-Example", "opaque"))}, reason: modelrequest.PreTailoringTransportUnconfirmed},
		{name: "top-level override", extra: []Option{WithExtraFields(map[string]any{"messages": []any{map[string]any{"role": "user", "content": "explicit override"}}})}, reason: modelrequest.PreTailoringMessagesOverridden, rewrite: true},
		{name: "nested override", extra: []Option{WithExtraFields(map[string]any{"messages.1.content": "explicit override"})}, reason: modelrequest.PreTailoringMessagesOverridden, rewrite: true},
		{name: "late typed middleware rewrite", reason: modelrequest.PreTailoringMessagesMismatch, rewrite: true},
		{name: "late callback rewrite", extra: []Option{WithChatRequestCallback(func(_ context.Context, p *sdk.ChatCompletionNewParams) {
			p.Messages[1] = sdk.UserMessage("actual changed text")
		})}, reason: modelrequest.PreTailoringTransportUnconfirmed, rewrite: true},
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
					case "audited timeout client middleware":
						options = append(options, WithBytePreservingHTTPClient(&http.Client{Timeout: time.Second}),
							WithSDKRequestTimeout(time.Second), WithBytePreservingMiddleware(replayChatProofFixtureBody(false)))
					case "audited Do-only client":
						client := &http.Client{Timeout: time.Second}
						options = append(options,
							WithBytePreservingHTTPClient(&proofDoOnlyClient{do: func(req *http.Request) (*http.Response, error) {
								req.Header.Set("X-Test-HTTP-Client", "do-only")
								return client.Do(req)
							}}),
							WithSDKRequestTimeout(time.Second),
							WithBytePreservingMiddleware(replayChatProofFixtureBody(false)),
						)
					case "late typed middleware rewrite":
						options = append(options, WithBytePreservingMiddleware(replayChatProofFixtureBody(true)))
					}
					m := New("gpt-4o-mini", options...)
					req := &model.Request{Messages: []model.Message{
						model.NewSystemMessage("instruction"), model.NewUserMessage(strings.Repeat("old question ", 200)),
						model.NewAssistantMessage("old answer"), model.NewUserMessage("new question"),
					}}
					req.Stream = tc.stream
					ctx, obs := modelrequest.ObserveTokenTailoring(context.Background(), nil)
					if tc.name != "stream without proof opt-in" {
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
					if tc.name == "audited Do-only client" {
						require.Equal(t, "do-only", (<-headers).Get("X-Test-HTTP-Client"))
					}
					records := obs.Snapshot()
					require.Len(t, records, 1)
					require.Equal(t, 2, records[0].AfterMessages)
					require.Equal(t, tc.reason == "" && !tc.noProof, records[0].PureBudgetCrop)
					require.Equal(t, tc.reason, records[0].PreTailoringRejection)
				})
			}
		})
	}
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

func TestPreTailoringProofJSONRejectsDuplicateMessageKeys(t *testing.T) {
	decoded, ok := decodeProofJSON([]byte(`[{"role":"user","content":"safe"}]`))
	require.True(t, ok)
	for _, body := range []string{
		`{"model":"fixture","messages":[],"messages":[{"role":"user","content":"safe"}]}`,
		`{"model":"fixture","messages":[{"role":"user","content":"changed","content":"safe"}]}`,
	} {
		req, err := http.NewRequest(http.MethodPost, "https://example.test", strings.NewReader(body))
		require.NoError(t, err)
		require.Equal(t, modelrequest.PreTailoringTransportUnconfirmed, compareActualChatMessages(req, "fixture", decoded))
		raw, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.Equal(t, body, string(raw))
		require.True(t, json.Valid(raw))
	}
}

func TestPreTailoringSummaryRejectsRewriteOnSDKRetry(t *testing.T) {
	for _, rewriteFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "rewrite second attempt", true: "rewrite first attempt"}[rewriteFirst], func(t *testing.T) {
			bodies := make(chan string, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				bodies <- string(body)
				if r.Header.Get("X-Stainless-Retry-Count") == "0" {
					w.Header().Set("Retry-After-Ms", "1")
					http.Error(w, "retry fixture", http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"fixture","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
			}))
			t.Cleanup(server.Close)
			m := New("gpt-4o-mini", WithAPIKey("mock"), WithBaseURL(server.URL), WithEnableTokenTailoring(true), WithMaxInputTokens(60),
				WithBytePreservingMiddleware(func(req *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
					first := req.Header.Get("X-Stainless-Retry-Count") == "0"
					return replayChatProofFixtureBody(first == rewriteFirst)(req, next)
				}))
			req := &model.Request{Messages: []model.Message{
				model.NewSystemMessage("instruction"), model.NewUserMessage(strings.Repeat("old question ", 200)),
				model.NewAssistantMessage("old answer"), model.NewUserMessage("new question"),
			}}
			ctx, obs := modelrequest.ObserveTokenTailoring(context.Background(), nil)
			ctx = modelrequest.WithPreTailoringSummary(ctx, func(*model.Request) bool { return true })
			responses, err := m.GenerateContent(ctx, req)
			require.NoError(t, err)
			for resp := range responses {
				require.Nil(t, resp.Error)
			}
			require.Len(t, bodies, 2)
			first, second := <-bodies, <-bodies
			if rewriteFirst {
				first, second = second, first
			}
			require.Contains(t, first, "new question")
			require.Contains(t, second, "actual changed text")
			records := obs.Snapshot()
			require.Len(t, records, 1)
			require.False(t, records[0].PureBudgetCrop)
			require.Equal(t, modelrequest.PreTailoringMessagesMismatch, records[0].PreTailoringRejection)
		})
	}
}

func TestPreTailoringProofFailsClosedAndRestoresUnreadTransportBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "invalid UTF-8", body: string([]byte{0xff})},
		{name: "over the read limit", body: strings.Repeat("x", (4<<20)+22)},
		{name: "JSON without a request object", body: `[]`},
		{name: "invalid nested value", body: `{"messages":[{"content":]}]}`},
		{name: "invalid array element", body: `{"messages":[}`},
		{name: "over the nesting limit", body: strings.Repeat("[", 84) + strings.Repeat("]", 84)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, "https://example.test", strings.NewReader(tc.body))
			require.NoError(t, err)
			require.Equal(t, modelrequest.PreTailoringTransportUnconfirmed, compareActualChatMessages(req, "fixture", nil))
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, tc.body, string(body))
			require.NoError(t, req.Body.Close())
		})
	}
	req, err := http.NewRequest(http.MethodGet, "https://example.test", nil)
	require.NoError(t, err)
	require.Equal(t, modelrequest.PreTailoringTransportUnconfirmed, compareActualChatMessages(req, "fixture", nil))

	badBody := io.MultiReader(strings.NewReader("partial body"), proofReadError{io.ErrUnexpectedEOF})
	req, err = http.NewRequest(http.MethodPost, "https://example.test", badBody)
	require.NoError(t, err)
	require.Equal(t, modelrequest.PreTailoringTransportUnconfirmed, compareActualChatMessages(req, "fixture", nil))
	body, err := io.ReadAll(req.Body)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Equal(t, "partial body", string(body))
}
