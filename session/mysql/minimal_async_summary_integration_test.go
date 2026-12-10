//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	isummary "trpc.group/trpc-go/trpc-agent-go/session/internal/summary"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
)

// The primary and summary models use independent budgets. The server blocks
// only the summary model, making async behavior observable without timing
// assumptions about when the worker starts.
func TestMinimalAsyncSummaryFromPreTailoringMySQLIntegration(t *testing.T) {
	t.Run("enabled", func(t *testing.T) { assertMinimalAsyncSummary(t, true, false) })
	t.Run("disabled", func(t *testing.T) { assertMinimalAsyncSummary(t, false, false) })
	t.Run("callback rewrote historical input", func(t *testing.T) { assertMinimalAsyncSummary(t, true, true) })
}

func assertMinimalAsyncSummary(t *testing.T, enabled, rewrite bool) {
	t.Helper()
	dsn := mysqlIntegrationDSN(t)
	ctx := summaryIntegrationContext(t)
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	const primaryBudget, summaryBudget = 400, 2100
	mainHTTP, summaryHTTP := make(chan []model.Message, 4), make(chan []model.Message, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	server := minimalAsyncSummaryStrictHTTP(t, mainHTTP, summaryHTTP, release, primaryBudget, summaryBudget)
	t.Cleanup(func() {
		unblock()
		server.Close()
	})
	prefix := prepareSummaryIntegrationSchema(t, db, dsn)
	svc, err := NewService(
		WithMySQLClientDSN(dsn), WithTablePrefix(prefix),
		WithSummarizer(summary.NewSummarizer(openai.New("gpt-4o", openai.WithAPIKey("mock"),
			openai.WithBaseURL(server.URL)), summary.WithEventThreshold(1),
			summary.WithRequestInputTokenBudget(summaryBudget))))
	require.NoError(t, err)
	t.Cleanup(func() { unblock(); require.NoError(t, svc.Close()) })
	key := session.Key{AppName: "app", UserID: "test-user", SessionID: "test-session"}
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
	opts := []llmagent.Option{llmagent.WithModel(primary), llmagent.WithInstruction("instructions"),
		llmagent.WithAddSessionSummary(true), llmagent.WithAsyncSummaryFromPreTailoringHistory(enabled)}
	var sawCallbackRewrite atomic.Bool
	if rewrite {
		opts = append(opts, llmagent.WithModelCallbacks(model.NewCallbacks().RegisterBeforeModel(
			func(_ context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
				for i := range args.Request.Messages {
					if args.Request.Messages[i].Content == "OLD ROUND END" {
						args.Request.Messages[i].Content = "CALLBACK REWRITE"
						sawCallbackRewrite.Store(true)
					}
				}
				return nil, nil
			},
		)))
	}
	agent := llmagent.New("agent", opts...)
	r := runner.NewRunner(key.AppName, agent, runner.WithSessionService(svc))
	run := func(content string) <-chan struct{} {
		events, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage(content))
		require.NoError(t, err)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for evt := range events {
				if evt.Response != nil && evt.Response.Error != nil {
					t.Errorf("unexpected main model error: %s", evt.Response.Error.Message)
				}
			}
		}()
		return done
	}
	waitDone := func(done <-chan struct{}) {
		t.Helper()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("main request must finish while the summary server is blocked")
		}
	}

	waitDone(run("new question"))
	select {
	case first := <-mainHTTP:
		require.Len(t, first, 2)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	if !enabled || rewrite {
		// Drain workers so an accidental summary request cannot slip past an
		// assertion made before asynchronous dispatch.
		if rewrite {
			require.True(t, sawCallbackRewrite.Load(), "ensure the callback actually changed a pre-tailor historical message")
		}
		waitDone(run("follow up"))
		select {
		case second := <-mainHTTP:
			require.Len(t, second, 2)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		unblock()
		svc.asyncWorker.Stop()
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
		t.Fatal(ctx.Err())
	}
	text := summaryRequest[len(summaryRequest)-1].Content
	for _, want := range []string{"A user fact", "Called tool: lookup", "START FACT", "END FACT", "middle omitted", "OLD ROUND END"} {
		require.Contains(t, text, want)
	}
	require.NotContains(t, text, "MIDDLE MUST NOT REACH MODEL")
	require.Less(t, strings.Index(text, "Called tool: lookup"), strings.Index(text, "START FACT"))
	require.Less(t, strings.Index(text, "END FACT"), strings.Index(text, "OLD ROUND END"))
	before, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	require.Empty(t, before.Summaries, "main must finish without waiting for summary response")
	unblock()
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
			require.Equal(t, "call-large", evt.Choices[0].Message.ToolID)
			toolStillPresent = true
		}
	}
	require.True(t, toolStillPresent)
	require.Empty(t, summaryHTTP, "whole projected source requires only one summary call")
	waitDone(run("follow up"))
	select {
	case second := <-mainHTTP:
		require.Greater(t, len(second), 2, "raw current prior turn survived, so the old crop did not repeat")
		raw, err := json.Marshal(second)
		require.NoError(t, err)
		require.Contains(t, string(raw), "recovery checkpoint")
		require.Contains(t, string(raw), "new question")
		require.Contains(t, string(raw), "Main answer")
		require.NotContains(t, string(raw), "A user fact", "the old raw round was replaced by the summary, not sent alongside it")
		require.NotContains(t, string(raw), "MIDDLE MUST NOT REACH MODEL")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func minimalAsyncSummaryStrictHTTP(t *testing.T, main, summaries chan []model.Message, release chan struct{}, mainLimit, summaryLimit int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []model.Message `json:"messages"`
			Stream   bool            `json:"stream"`
			Model    string          `json:"model"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/chat/completions" {
			http.Error(w, "unexpected HTTP endpoint", http.StatusNotFound)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		count, err := model.NewSimpleTokenCounter().CountTokensRange(r.Context(), req.Messages, 0, len(req.Messages))
		if req.Model != "gpt-4o" && req.Model != "gpt-4o-mini" {
			http.Error(w, "unexpected model", http.StatusBadRequest)
			return
		}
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
		_, _ = io.WriteString(w, "{\"id\":\"chat-1\",\"object\":\"chat.completion\",\"created\":1730000000,\"model\":\"gpt-4o-mini\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":\"recovery checkpoint\"},\"finish_reason\":\"stop\"}]}")
	}))
}

func TestMinimalAsyncSummaryMySQLRejectsStaleGenerationAndCutoff(t *testing.T) {
	dsn := mysqlIntegrationDSN(t)
	ctx := summaryIntegrationContext(t)
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	prefix := prepareSummaryIntegrationSchema(t, db, dsn)
	svc := newSummaryIntegrationService(t, dsn, prefix)
	t.Cleanup(func() { require.NoError(t, svc.Close()) })
	key := session.Key{AppName: "app", UserID: "user", SessionID: "same-id"}
	_, err = svc.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	original, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	cutoff := original.CreatedAt.Add(time.Microsecond)

	write := func(text string, upTo, generation time.Time, want isummary.PersistResult) {
		t.Helper()
		got, err := svc.upsertSessionSummary(ctx, key, key.AppName,
			marshalSummaryIntegration(t, text, upTo), upTo, generation)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	read := func() *session.Summary {
		t.Helper()
		var raw []byte
		err := db.QueryRowContext(ctx, fmt.Sprintf(
			"SELECT summary FROM %s WHERE app_name = ? AND user_id = ? AND session_id = ? AND filter_key = ? AND deleted_at IS NULL",
			svc.tableSessionSummaries,
		), key.AppName, key.UserID, key.SessionID, key.AppName).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		require.NoError(t, err)
		var sum session.Summary
		require.NoError(t, json.Unmarshal(raw, &sum))
		return &sum
	}
	write("original", cutoff, original.CreatedAt, isummary.PersistStored)
	write("equal cutoff", cutoff, original.CreatedAt, isummary.PersistStale)
	write("older cutoff", cutoff.Add(-time.Microsecond), original.CreatedAt, isummary.PersistStale)
	got := read()
	require.NotNil(t, got)
	require.Equal(t, "original", got.Summary)

	require.NoError(t, svc.DeleteSession(ctx, key))
	_, err = svc.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	recreated, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	require.True(t, recreated.CreatedAt.After(original.CreatedAt))
	newCutoff := recreated.CreatedAt.Add(time.Microsecond)
	write("stale worker from old generation", newCutoff, original.CreatedAt, isummary.PersistStale)
	require.Nil(t, read())
	write("new generation", newCutoff, recreated.CreatedAt, isummary.PersistStored)
	got = read()
	require.NotNil(t, got)
	require.Equal(t, "new generation", got.Summary)
}
