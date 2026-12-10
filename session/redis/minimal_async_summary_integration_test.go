//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/redis/internal/util"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
)

func TestMinimalAsyncSummaryRealRedis(t *testing.T) {
	t.Run("enabled", func(t *testing.T) { assertMinimalAsyncSummaryRedis(t, true, true) })
	t.Run("disabled", func(t *testing.T) { assertMinimalAsyncSummaryRedis(t, false, true) })
	t.Run("no async worker", func(t *testing.T) { assertMinimalAsyncSummaryRedis(t, true, false) })
}

func assertMinimalAsyncSummaryRedis(t *testing.T, enabled, async bool) {
	t.Helper()
	url := minimalSummaryRealRedisURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	t.Cleanup(cancel)
	const primaryBudget, summaryBudget = 400, 2100
	mainHTTP, summaryHTTP := make(chan []model.Message, 4), make(chan []model.Message, 4)
	release := make(chan struct{})
	server := minimalAsyncSummaryStrictHTTP(t, mainHTTP, summaryHTTP, release, primaryBudget, summaryBudget)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		server.Close()
	})
	prefix := "recovery-" + uuid.NewString()
	svc, err := NewService(
		WithRedisClientURL(url), WithKeyPrefix(prefix), WithCompatMode(CompatModeNone),
		WithSummarizer(summary.NewSummarizer(openai.New("gpt-4o", openai.WithAPIKey("mock"),
			openai.WithBaseURL(server.URL)), summary.WithRequestInputTokenBudget(summaryBudget), summary.WithEventThreshold(1))))
	require.NoError(t, err)
	if !async {
		// The public worker-count option uses a positive default, so disable the
		// worker explicitly to exercise the existing sync fallback path.
		svc.asyncWorker.Stop()
		svc.asyncWorker = nil
	}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		require.NoError(t, svc.Close())
	})
	key := session.Key{AppName: "app", UserID: "test-user", SessionID: "test-session"}
	t.Cleanup(func() { require.NoError(t, svc.DeleteSession(context.Background(), key)) })
	sess, err := svc.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	appendMsg := func(msg model.Message) string {
		author := "agent"
		if msg.Role == model.RoleUser {
			author = "user"
		}
		e := event.New("seed", author)
		e.FilterKey, e.Branch, e.RequestID = key.AppName, "agent", "seed"
		e.Response = &model.Response{ID: e.ID, Done: true, Object: model.ObjectTypeChatCompletion,
			Choices: []model.Choice{{Message: msg}}}
		require.NoError(t, svc.AppendEvent(ctx, sess, e))
		return e.ID
	}
	appendMsg(model.NewUserMessage("A user fact " + strings.Repeat("sea ", 100)))
	arguments, err := json.Marshal(map[string]string{"q": strings.Repeat("x ", 200)})
	require.NoError(t, err)
	appendMsg(model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{
		ID: "call-large", Type: "function", Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: arguments},
	}}})
	original := "START FACT " + strings.Repeat("word ", 3500) + "MIDDLE MUST NOT REACH MODEL " + strings.Repeat("word ", 3500) + "END FACT"
	toolEventID := appendMsg(model.Message{Role: model.RoleTool, ToolID: "call-large", ToolName: "lookup", Content: original})
	end := appendMsg(model.NewAssistantMessage("OLD ROUND END"))

	primary := openai.New("gpt-4o-mini", openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL),
		openai.WithEnableTokenTailoring(true), openai.WithMaxInputTokens(primaryBudget))
	agent := llmagent.New("agent", llmagent.WithModel(primary), llmagent.WithInstruction("instructions"),
		llmagent.WithAddSessionSummary(true), llmagent.WithAsyncSummaryFromPreTailoringHistory(enabled))
	r := runner.NewRunner(key.AppName, agent, runner.WithSessionService(svc))
	run := func(content string) <-chan []string {
		events, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage(content))
		require.NoError(t, err)
		done := make(chan []string, 1)
		go func() {
			var modelErrors []string
			for evt := range events {
				if evt.Response != nil && evt.Response.Error != nil {
					modelErrors = append(modelErrors, evt.Response.Error.Message)
				}
			}
			done <- modelErrors
		}()
		return done
	}
	waitDone := func(done <-chan []string) {
		t.Helper()
		select {
		case modelErrors := <-done:
			require.Empty(t, modelErrors, "main request should finish successfully")
		case <-ctx.Done():
			t.Fatal("main request must finish while the summary server is blocked")
		}
	}

	done := run("new question")
	select {
	case first := <-mainHTTP:
		require.Len(t, first, 2)
		require.Equal(t, "new question", first[len(first)-1].Content)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	if !enabled || !async {
		waitDone(done)
		waitDone(run("follow up"))
		select {
		case second := <-mainHTTP:
			require.Len(t, second, 2)
			require.Equal(t, "follow up", second[len(second)-1].Content)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if svc.asyncWorker != nil {
			svc.asyncWorker.Stop()
		}
		require.Empty(t, summaryHTTP)
		current, err := svc.GetSession(ctx, key)
		require.NoError(t, err)
		require.Empty(t, current.Summaries)
		return
	}

	var summaryRequest []model.Message
	select {
	case summaryRequest = <-summaryHTTP:
	case <-ctx.Done():
		t.Fatal("expected an async summary request from the pre-tailoring view")
	}
	waitDone(done)
	require.NotEmpty(t, summaryRequest)
	text := summaryRequest[len(summaryRequest)-1].Content
	next := 0
	for _, want := range []string{"A user fact", "Called tool: lookup", "lookup returned:", "START FACT", "middle omitted", "END FACT", "OLD ROUND END"} {
		offset := strings.Index(text[next:], want)
		require.NotEqual(t, -1, offset, "missing or out-of-order summary text: %q", want)
		next += offset + len(want)
	}
	require.NotContains(t, text, "MIDDLE MUST NOT REACH MODEL")
	before, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	require.Empty(t, before.Summaries, "main must finish without waiting for summary response")
	close(release)
	require.Eventually(t, func() bool {
		now, err := svc.GetSession(ctx, key)
		return err == nil && now.Summaries["app"] != nil && now.Summaries["app"].Boundary.LastEventID == end
	}, 6*time.Second, 20*time.Millisecond)
	current, err := svc.GetSession(ctx, key)
	require.NoError(t, err)

	toolStillPresent := false
	for _, evt := range current.Events {
		if evt.ID == toolEventID {
			require.Equal(t, original, evt.Choices[0].Message.Content)
			toolStillPresent = true
		}
	}
	require.True(t, toolStillPresent)
	require.Empty(t, summaryHTTP, "whole projected source requires only one summary call")
	waitDone(run("follow up"))
	select {
	case second := <-mainHTTP:
		require.Greater(t, len(second), 2, "raw current prior turn survived, so the old crop did not repeat")
		require.Equal(t, "follow up", second[len(second)-1].Content)
		raw, err := json.Marshal(second)
		require.NoError(t, err)
		require.Contains(t, string(raw), "recovery checkpoint")
		require.Contains(t, string(raw), "new question")
		require.Contains(t, string(raw), "Main answer")
		require.NotContains(t, string(raw), "call-large")
		require.NotContains(t, string(raw), "MIDDLE MUST NOT REACH MODEL")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

// Exercise the same guarded writes used by the Redis service adapter without
// racing a goroutine against session deletion or depending on model timing.
func TestMinimalAsyncSummaryRealRedisGenerationAndCutoff(t *testing.T) {
	url := minimalSummaryRealRedisURL(t)
	for name, mode := range map[string]CompatMode{"hashidx": CompatModeNone, "zset": CompatModeTransition} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			svc, err := NewService(WithRedisClientURL(url), WithKeyPrefix("guarded-summary-"+uuid.NewString()), WithCompatMode(mode))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, svc.Close()) })
			key := session.Key{AppName: "app", UserID: "test-user", SessionID: "test-session"}
			t.Cleanup(func() { require.NoError(t, svc.DeleteSession(context.Background(), key)) })

			old, err := svc.CreateSession(ctx, key, nil)
			require.NoError(t, err)
			require.NoError(t, svc.DeleteSession(ctx, key))
			// Wait to cross the timestamp quantum so this fixture cannot
			// accidentally create two identical generation timestamps.
			require.Eventually(t, func() bool { return time.Since(old.CreatedAt) > time.Millisecond }, time.Second, time.Millisecond)
			current, err := svc.CreateSession(ctx, key, nil)
			require.NoError(t, err)
			require.False(t, old.CreatedAt.Equal(current.CreatedAt))

			create, read := svc.hashidxClient.CreateSummary, svc.hashidxClient.GetSummary
			if mode == CompatModeTransition {
				create, read = svc.zsetClient.CreateSummary, svc.zsetClient.GetSummary
			}
			filter := key.AppName
			cutoff := current.CreatedAt.Add(time.Second).UTC()
			write := func(text string, at time.Time, generation time.Time, want util.SummaryWriteResult) {
				t.Helper()
				candidate := &session.Summary{
					Summary: text, UpdatedAt: at,
					Boundary: session.NewSummaryBoundaryWithEventID(filter, at, "event-at-cutoff"),
				}
				got, err := create(ctx, key, filter, candidate, 0, generation)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
			write("stale from deleted session", cutoff.Add(time.Second), old.CreatedAt, util.SummaryWriteStale)
			empty, err := read(ctx, key)
			require.NoError(t, err)
			require.Empty(t, empty)

			write("first", cutoff, current.CreatedAt, util.SummaryWriteApplied)
			write("duplicate", cutoff, current.CreatedAt, util.SummaryWriteStale)
			write("stale despite newer cutoff", cutoff.Add(time.Second), old.CreatedAt, util.SummaryWriteStale)
			stored, err := read(ctx, key)
			require.NoError(t, err)
			require.NotNil(t, stored[filter])
			require.Equal(t, "first", stored[filter].Summary)
		})
	}
}

func minimalSummaryRealRedisURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("TRPC_AGENT_REAL_REDIS_RECOVERY_URL")
	if url == "" {
		t.Skip("set TRPC_AGENT_REAL_REDIS_RECOVERY_URL to run against an isolated Redis 7+")
	}
	return url
}

func minimalAsyncSummaryStrictHTTP(t *testing.T, main, summaries chan []model.Message, release chan struct{}, mainLimit, summaryLimit int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/chat/completions" {
			http.Error(w, "unexpected route", http.StatusNotFound)
			return
		}
		var req struct {
			Messages []model.Message `json:"messages"`
			Stream   bool            `json:"stream"`
			Model    string          `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if req.Model != "gpt-4o" && req.Model != "gpt-4o-mini" {
			http.Error(w, "unexpected model", http.StatusBadRequest)
			return
		}
		count, err := model.NewSimpleTokenCounter().CountTokensRange(r.Context(), req.Messages, 0, len(req.Messages))
		limit := mainLimit
		isSummary := req.Model == "gpt-4o"
		if isSummary {
			limit = summaryLimit
		}
		if err != nil || count > limit {
			http.Error(w, fmt.Sprintf("wire request exceeds its window %d > %d", count, limit), http.StatusBadRequest)
			return
		}
		if !isSummary {
			select {
			case main <- req.Messages:
			case <-r.Context().Done():
				return
			}
			if !req.Stream {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"chat-1","object":"chat.completion","created":1730000000,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"Main answer"},"finish_reason":"stop"}]}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"chat-1\",\"object\":\"chat.completion.chunk\",\"created\":1730000000,\"model\":\"gpt-4o-mini\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Main answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		select {
		case summaries <- req.Messages:
		case <-r.Context().Done():
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"summary-1","object":"chat.completion","created":1730000000,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"recovery checkpoint"},"finish_reason":"stop"}]}`)
	}))
}
