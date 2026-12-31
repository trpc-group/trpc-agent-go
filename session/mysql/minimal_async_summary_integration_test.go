//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package mysql

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	openaiopt "github.com/openai/openai-go/option"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/summaryview"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	isummary "trpc.group/trpc-go/trpc-agent-go/session/internal/summary"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type ordinaryDispatchProbe struct {
	summary.SessionSummarizer
	calls  chan ordinaryDispatchCall
	checks chan bool
	gate   summary.ContextAwareSummarizer
}

type ordinaryDispatchCall struct {
	sessionID    string
	contents     []string
	recovery     bool
	modelBinding summaryview.Binding
}

func (*ordinaryDispatchProbe) Metadata() map[string]any { return nil }

func (p *ordinaryDispatchProbe) ShouldSummarizeWithContext(ctx context.Context, sess *session.Session) bool {
	allowed := p.gate == nil || p.gate.ShouldSummarizeWithContext(ctx, sess)
	p.checks <- allowed
	return allowed
}

func (p *ordinaryDispatchProbe) Summarize(ctx context.Context, sess *session.Session) (string, error) {
	got := ordinaryDispatchCall{sessionID: sess.ID, recovery: summaryview.IsPreTailoring(ctx), modelBinding: summaryview.BindingFromContext(ctx)}
	for _, evt := range sess.Events {
		for _, choice := range evt.Choices {
			got.contents = append(got.contents, choice.Message.Content)
		}
	}
	p.calls <- got
	return "ordinary full summary", nil
}

func TestMinimalAsyncSummaryOrdinaryFullDispatchMySQL(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		reject, builtin, noWorker bool
	}{
		{name: "verified crop"},
		{name: "rejected input proof", reject: true},
		{name: "ordinary gate still rejects unbound history", builtin: true},
		{name: "no worker preserves ordinary fallback", noWorker: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			t.Cleanup(cancel)
			dsn := mysqlIntegrationDSN(t)
			db, err := sql.Open("mysql", dsn)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			prefix := prepareSummaryIntegrationSchema(t, db, dsn)
			probe := &ordinaryDispatchProbe{calls: make(chan ordinaryDispatchCall, 3), checks: make(chan bool, 3)}
			if tc.builtin {
				probe.gate = summary.NewSummarizer(nil, summary.WithEventThreshold(1)).(summary.ContextAwareSummarizer)
			}
			svc, err := NewService(WithMySQLClientDSN(dsn), WithTablePrefix(prefix), WithSummaryFilterAllowlist(""), WithSummarizer(probe))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, svc.Close()) })
			if tc.noWorker {
				svc.asyncWorker.Stop()
				svc.asyncWorker = nil
			}
			key := session.Key{AppName: "app", UserID: "user", SessionID: "session"}
			sess, err := svc.CreateSession(ctx, key, nil)
			require.NoError(t, err)
			const same = "old root answer"
			const separate = "event in separate filter"
			for _, seed := range []struct {
				msg          model.Message
				filter, name string
			}{
				{model.NewUserMessage(strings.Repeat("history ", 900)), "app", "root"},
				{model.NewAssistantMessage(same), "app", "root"},
				{model.NewAssistantMessage(separate), "external", "other"},
			} {
				e := event.New("seed", string(seed.msg.Role))
				e.FilterKey, e.Branch, e.RequestID = seed.filter, seed.name, "seed"
				e.Response = &model.Response{ID: e.ID, Done: true, Choices: []model.Choice{{Message: seed.msg}}}
				require.NoError(t, svc.AppendEvent(ctx, sess, e))
			}

			wire := make(chan []model.Message, 1)
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ Messages []model.Message }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				wire <- req.Messages
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"chat","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}]}`)
			}))
			t.Cleanup(gateway.Close)
			type proofState struct{ rejected, recovered bool }
			proofs := make(chan proofState, 1)
			callbacks := model.NewCallbacks().RegisterAfterModel(func(ctx context.Context, _ *model.AfterModelArgs) (*model.AfterModelResult, error) {
				inv, _ := agent.InvocationFromContext(ctx)
				candidate, _ := summaryview.SnapshotForAsyncSummary(inv)
				proofs <- proofState{
					rejected:  summaryview.PreTailoringRejected(inv),
					recovered: summaryview.IsPreTailoring(summaryview.ContextWithView(ctx, candidate)),
				}
				return nil, nil
			})
			if tc.reject {
				callbacks.RegisterBeforeModel(func(_ context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
					for i := range args.Request.Messages {
						if args.Request.Messages[i].Content == same {
							args.Request.Messages[i].Content = "request-only edit"
						}
					}
					return nil, nil
				})
			}
			r := runner.NewRunner(key.AppName, llmagent.New("root", llmagent.WithInstruction("instructions"),
				llmagent.WithAddSessionSummary(true), llmagent.WithModelCallbacks(callbacks),
				llmagent.WithModel(openai.New("gpt-4o-mini", openai.WithAPIKey("mock"), openai.WithBaseURL(gateway.URL),
					openai.WithEnableTokenTailoring(true), openai.WithMaxInputTokens(180)))), runner.WithSessionService(svc))
			out, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage("new question"))
			require.NoError(t, err)
			for e := range out {
				if e.Response != nil {
					require.Nil(t, e.Response.Error)
				}
			}
			require.Len(t, wire, 1)
			for _, item := range <-wire {
				require.NotContains(t, item.Content, "history history")
			}
			require.Len(t, proofs, 1)
			require.Equal(t, proofState{rejected: tc.reject, recovered: !tc.reject}, <-proofs)
			if svc.asyncWorker != nil {
				svc.asyncWorker.Stop()
			}
			require.Len(t, probe.checks, 1, "the ordinary full-session gate must still be called")
			require.Equal(t, !tc.builtin, <-probe.checks)
			stored, err := svc.GetSession(ctx, key)
			require.NoError(t, err)
			if tc.builtin {
				require.Empty(t, probe.calls)
				require.Empty(t, stored.Summaries)
				return
			}
			require.Len(t, probe.calls, 1, "normal full-session dispatch must survive without using branch recovery")
			got := <-probe.calls
			require.Equal(t, key.SessionID+":", got.sessionID)
			require.False(t, got.recovery)
			require.True(t, got.modelBinding.Present)
			require.False(t, got.modelBinding.Bound)
			require.Contains(t, got.contents, same)
			require.Contains(t, got.contents, separate)
			require.Contains(t, got.contents, "answer")
			require.NotContains(t, got.contents, "request-only edit")
			require.Len(t, stored.Summaries, 1)
			require.Equal(t, "ordinary full summary", stored.Summaries[session.SummaryFilterKeyAllContents].Summary)
		})
	}
}

// The primary and summary models use independent budgets. The server blocks
// only the summary model, making async behavior observable without timing
// assumptions about when the worker starts.
func TestMinimalAsyncSummaryFromPreTailoringMySQLIntegration(t *testing.T) {
	t.Run("enabled", func(t *testing.T) { assertMinimalAsyncSummary(t, true, false, false, "") })
	t.Run("one unprojected request fits", func(t *testing.T) { assertMinimalAsyncSummary(t, true, false, true, "") })
	t.Run("read hook and summary BeforeModel recover a historical tool call", func(t *testing.T) {
		assertMinimalAsyncSummary(t, true, false, false, "read-hook")
	})
	t.Run("read hook preserves a later persisted result", func(t *testing.T) {
		assertMinimalAsyncSummary(t, true, false, false, "read-hook-late")
	})
	t.Run("worker timeout survives summary callback context", func(t *testing.T) {
		assertMinimalAsyncSummary(t, true, false, false, "summary-before-model-timeout")
	})
	t.Run("summary BeforeModel observes oversized tool recovery", func(t *testing.T) {
		assertMinimalAsyncSummary(t, true, false, false, "summary-before-model")
	})
	t.Run("fixed summary prompt cannot fit", func(t *testing.T) { assertMinimalAsyncSummary(t, true, false, false, "fixed-budget") })
	t.Run("no async worker", func(t *testing.T) { assertMinimalAsyncSummary(t, false, false, false, "") })
	t.Run("callback rewrote historical input", func(t *testing.T) { assertMinimalAsyncSummary(t, true, true, false, "") })
	t.Run("existing SDK timeout, logging and Do-only HTTP client", func(t *testing.T) {
		assertMinimalAsyncSummary(t, true, false, false, "inspect")
	})
	t.Run("SDK rewrite stays request scoped", func(t *testing.T) {
		assertMinimalAsyncSummary(t, true, false, false, "rewrite")
	})
	t.Run("protocol normalization below budget", func(t *testing.T) {
		assertMinimalAsyncSummary(t, true, false, true, "normalize-only")
	})
	t.Run("normalization does not fall back to synchronous summary", func(t *testing.T) {
		assertMinimalAsyncSummary(t, false, false, true, "normalize-only")
	})
	t.Run("budget crop with surviving protocol normalization", func(t *testing.T) {
		assertMinimalAsyncSummary(t, true, false, false, "crop-normalize")
	})
	t.Run("old missing tool result sanitized before callback below budget", func(t *testing.T) {
		assertMinimalAsyncSummary(t, true, false, true, "tool-gap-ordinary")
	})
	t.Run("old missing tool result sanitized before callback with crop", func(t *testing.T) {
		assertMinimalAsyncSummary(t, true, false, false, "tool-gap-crop")
	})
	t.Run("two oversized tool results", func(t *testing.T) {
		assertMinimalAsyncSummary(t, true, false, false, "multiple-tools")
	})
	t.Run("six thousand small historical messages", func(t *testing.T) {
		assertMinimalAsyncSummary(t, true, false, true, "large-history")
	})
}

func assertMinimalAsyncSummary(t *testing.T, async, rewrite, fitsRaw bool, wireMode string) {
	t.Helper()
	dsn := mysqlIntegrationDSN(t)
	readHook := wireMode == "read-hook" || wireMode == "read-hook-late"
	callbackTimeout := wireMode == "summary-before-model-timeout"
	summaryCallback := wireMode == "summary-before-model" || readHook || callbackTimeout
	deadline := 30 * time.Second
	if wireMode == "large-history" {
		deadline = 2 * time.Minute
	}
	if readHook {
		deadline = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	t.Cleanup(cancel)
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	primaryBudget := 400
	toolGap := wireMode == "tool-gap-ordinary" || wireMode == "tool-gap-crop"
	normalizeOnly := wireMode == "normalize-only" || wireMode == "tool-gap-ordinary"
	cropNormalize := wireMode == "crop-normalize"
	multipleTools, largeHistory := wireMode == "multiple-tools", wireMode == "large-history"
	rawSDK := wireMode == "inspect" || wireMode == "rewrite"
	if normalizeOnly {
		primaryBudget = 20_000
	}
	summaryBudget := 2100
	if wireMode == "fixed-budget" {
		summaryBudget = 1
	}
	if fitsRaw {
		summaryBudget = 14000
	}
	if largeHistory {
		summaryBudget = 100_000
	}
	mainHTTP, summaryHTTP := make(chan []model.Message, 4), make(chan []model.Message, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	modelCanceled := make(chan struct{})
	var summaryReply []http.HandlerFunc
	if callbackTimeout {
		summaryReply = append(summaryReply, func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
				close(modelCanceled)
			case <-ctx.Done():
			}
		})
	}
	server := minimalAsyncSummaryStrictHTTP(t, mainHTTP, summaryHTTP, release, primaryBudget, summaryBudget, summaryReply...)
	t.Cleanup(func() {
		unblock()
		server.Close()
	})
	prefix := prepareSummaryIntegrationSchema(t, db, dsn)
	summaryThreshold := 1
	if readHook || callbackTimeout {
		summaryThreshold = 1_000_000 // Subsequent reads must not trigger ordinary summary.
	}
	summaryOpts := []summary.Option{summary.WithEventThreshold(summaryThreshold), summary.WithRequestInputTokenBudget(summaryBudget)}
	type timeoutCallbackKey struct{}
	var sawCallbackValue atomic.Bool
	summaryModelOpts := []openai.Option{openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL)}
	if callbackTimeout {
		summaryModelOpts = append(summaryModelOpts, openai.WithOpenAIOptions(openaiopt.WithMiddleware(
			func(req *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
				sawCallbackValue.Store(req.Context().Value(timeoutCallbackKey{}) == "retained")
				return next(req)
			},
		)))
	}
	var summaryCallbackRuns atomic.Int32
	if summaryCallback {
		summaryOpts = append(summaryOpts, summary.WithModelCallbacks(model.NewCallbacks().RegisterBeforeModel(
			func(_ context.Context, _ *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
				summaryCallbackRuns.Add(1)
				if callbackTimeout {
					return &model.BeforeModelResult{Context: context.WithValue(context.Background(), timeoutCallbackKey{}, "retained")}, nil
				}
				return nil, nil
			},
		)))
	}
	svcOpts := []ServiceOpt{
		WithMySQLClientDSN(dsn), WithTablePrefix(prefix), WithSessionEventLimit(6100),
		WithSummarizer(summary.NewSummarizer(openai.New("gpt-4o", summaryModelOpts...), summaryOpts...))}
	if callbackTimeout {
		svcOpts = append(svcOpts, WithSummaryJobTimeout(500*time.Millisecond))
	}
	if readHook {
		svcOpts = append(svcOpts, WithGetSessionHook(func(_ *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
			loaded, err := next()
			if loaded == nil || err != nil {
				return loaded, err
			}
			var hasResult bool
			for _, original := range loaded.Events {
				if original.Response == nil {
					continue
				}
				for _, choice := range original.Choices {
					hasResult = hasResult || (choice.Message.Role == model.RoleTool && choice.Message.ToolID == "read-hook-call")
				}
			}
			var fixed []event.Event
			for _, original := range loaded.Events {
				fixed = append(fixed, original)
				if !hasResult && len(original.GetToolCallIDs()) == 1 && original.GetToolCallIDs()[0] == "read-hook-call" {
					fixed = append(fixed, event.Event{
						ID: "transient-result", RequestID: original.RequestID, InvocationID: original.InvocationID,
						Response: &model.Response{Done: true, Choices: []model.Choice{{
							Message: model.NewToolMessage("read-hook-call", "lookup", "cancelled by read hook"),
						}}},
					})
					fixed = append(fixed, event.Event{
						ID: "transient-assistant", RequestID: original.RequestID, InvocationID: original.InvocationID,
						Response: &model.Response{Done: true, Choices: []model.Choice{{
							Message: model.NewAssistantMessage("stopped by read hook"),
						}}},
					})
				}
			}
			loaded.Events = fixed
			return loaded, nil
		}))
	}
	openService := func() (*Service, func()) {
		service, err := NewService(svcOpts...)
		require.NoError(t, err)
		var once sync.Once
		closeService := func() {
			once.Do(func() {
				unblock()
				require.NoError(t, service.Close())
			})
		}
		t.Cleanup(closeService)
		return service, closeService
	}
	svc, closeService := openService()
	if !async {
		svc.asyncWorker.Stop()
		svc.asyncWorker = nil
	}
	key := session.Key{AppName: "app", UserID: "test-user", SessionID: "test-session"}
	sess, err := svc.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	appendScopedMsg := func(msg model.Message, filter, branch string) string {
		author := "agent"
		if msg.Role == model.RoleUser {
			author = "user"
		}
		e := event.New("seed", author)
		e.FilterKey, e.Branch, e.RequestID = filter, branch, "seed"
		e.Response = &model.Response{ID: e.ID, Done: true, Object: model.ObjectTypeChatCompletion,
			Choices: []model.Choice{{Message: msg}}}
		require.NoError(t, svc.AppendEvent(ctx, sess, e))
		return e.ID
	}
	appendMsg := func(msg model.Message) string { return appendScopedMsg(msg, key.AppName, "agent") }
	if cropNormalize {
		appendMsg(model.NewUserMessage("small preceding question"))
		appendMsg(model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{
			ID: "call-small", Type: "function", Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte("{}")},
		}}})
		appendMsg(model.Message{Role: model.RoleTool, ToolID: "call-small", ToolName: "lookup", Content: "small result"})
		appendMsg(model.NewAssistantMessage("small answer"))
	}
	appendMsg(model.NewUserMessage("A user fact " + strings.Repeat("sea ", 100)))
	arguments, err := json.Marshal(map[string]string{"q": strings.Repeat("x ", 200)})
	require.NoError(t, err)
	appendMsg(model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{
		ID: "call-large", Type: "function", Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: arguments},
	}}})
	original := "START FACT " + strings.Repeat("word ", 3500) + "MIDDLE MUST NOT REACH MODEL " + strings.Repeat("word ", 3500) + "END FACT"
	toolEventID := appendMsg(model.Message{Role: model.RoleTool, ToolID: "call-large", ToolName: "lookup", Content: original})
	if toolGap {
		appendMsg(model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{
			ID: "call-missing", Type: "function",
			Function: model.FunctionDefinitionParam{Name: "missing_lookup", Arguments: []byte("{}")},
		}}})
	}
	var secondID, secondOriginal string
	if multipleTools {
		appendMsg(model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{
			ID: "call-second", Type: "function", Function: model.FunctionDefinitionParam{Name: "lookup_second", Arguments: []byte("{}")},
		}}})
		secondOriginal = "SECOND PAYLOAD " + strings.Repeat("data ", 14_000)
		secondID = appendMsg(model.NewToolMessage("call-second", "lookup_second", secondOriginal))
	}
	if largeHistory {
		appendMsg(model.NewAssistantMessage("initial round complete"))
		for n := 0; n < 3_000; n++ {
			appendMsg(model.NewUserMessage(fmt.Sprintf("SMALL QUESTION %d", n)))
			appendMsg(model.NewAssistantMessage(fmt.Sprintf("SMALL ANSWER %d", n)))
		}
	}
	const childBackground = "STORED CHILD BRANCH CONTEXT"
	end := appendMsg(model.NewAssistantMessage("OLD ROUND END"))
	if readHook {
		end = appendMsg(model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{
			ID: "read-hook-call", Type: "function",
			Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte("{}")},
		}}})
		appendScopedMsg(model.NewAssistantMessage(childBackground), key.AppName+event.FilterKeyDelimiter+"child", "agent/child")
	}

	primaryOptions := []openai.Option{
		openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL),
		openai.WithEnableTokenTailoring(true), openai.WithMaxInputTokens(primaryBudget),
	}
	var sawMiddleware, sawTransport, sawSDKDeadline atomic.Int32
	if rawSDK {
		const sdkTimeout = 4 * time.Second
		client := &http.Client{
			Timeout: 6 * time.Second,
			Transport: minimalAsyncSummaryRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("X-Test-Inspected") == "true" {
					sawTransport.Add(1)
				}
				return server.Client().Transport.RoundTrip(req)
			}),
		}
		primaryOptions = append(primaryOptions,
			openai.WithOpenAIOptions(openaiopt.WithRequestTimeout(sdkTimeout),
				openaiopt.WithHTTPClient(minimalAsyncSummaryDoer(client.Do)),
				openaiopt.WithMiddleware(func(req *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
					if deadline, ok := req.Context().Deadline(); ok && time.Until(deadline) <= sdkTimeout {
						sawSDKDeadline.Add(1)
					}
					request, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					if err := req.Body.Close(); err != nil {
						return nil, err
					}
					if !json.Valid(request) {
						return nil, errors.New("middleware did not observe a valid chat request")
					}
					req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(request)), nil }
					outbound := request
					if wireMode == "rewrite" {
						// Rewrite only this outbound request; the summary must
						// still use authorised, persisted events.
						current := "new question"
						if bytes.Contains(outbound, []byte("follow up")) {
							current = "follow up"
						}
						outbound = bytes.Replace(outbound, []byte(current), []byte("MIDDLEWARE REWROTE INPUT"), 1)
					}
					req.Body = io.NopCloser(bytes.NewReader(outbound))
					req.ContentLength = int64(len(outbound))
					req.Header.Set("X-Test-Inspected", "true")
					sawMiddleware.Add(1)
					return next(req)
				})),
		)
	}
	primary := openai.New("gpt-4o-mini", primaryOptions...)
	opts := []llmagent.Option{llmagent.WithModel(primary), llmagent.WithInstruction("instructions"),
		llmagent.WithAddSessionSummary(true)}
	var callbackRuns, insertedPlaceholder atomic.Int32
	callbacks := model.NewCallbacks().RegisterBeforeModel(
		func(_ context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
			callbackRuns.Add(1)
			for i, m := range args.Request.Messages {
				if len(m.ToolCalls) == 1 && m.ToolCalls[0].ID == "call-missing" {
					args.Request.Messages = append(append(append([]model.Message(nil), args.Request.Messages[:i+1]...),
						model.NewToolMessage("call-missing", "missing_lookup", "SYNTHETIC TOOL ERROR"),
						model.NewAssistantMessage("SYNTHETIC CANCELLATION")),
						args.Request.Messages[i+1:]...)
					insertedPlaceholder.Add(1)
					break
				}
			}
			return nil, nil
		},
	)
	if toolGap {
		opts = append(opts, llmagent.WithModelCallbacks(callbacks))
	}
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
	openRunner := func() runner.Runner {
		instance := runner.NewRunner(key.AppName, agent, runner.WithSessionService(svc))
		t.Cleanup(func() { require.NoError(t, instance.Close()) })
		return instance
	}
	r := openRunner()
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
		if toolGap && normalizeOnly {
			raw, err := json.Marshal(first)
			require.NoError(t, err)
			require.Contains(t, string(raw), "[orphan_tool_call]")
			require.NotContains(t, string(raw), "SYNTHETIC TOOL ERROR")
			require.NotContains(t, string(raw), "SYNTHETIC CANCELLATION")
		} else if normalizeOnly || cropNormalize {
			require.Len(t, first, 6)
			require.Equal(t, " ", first[2].Content)
			want := "call-large"
			if cropNormalize {
				want = "call-small"
			}
			require.Equal(t, want, first[2].ToolCalls[0].ID)
		} else {
			require.Len(t, first, 2)
		}
		expected := "new question"
		if wireMode == "rewrite" {
			expected = "MIDDLEWARE REWROTE INPUT"
		}
		require.Equal(t, expected, first[len(first)-1].Content)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	if rawSDK {
		require.EqualValues(t, 1, sawMiddleware.Load(), "inspection middleware must actually run")
		require.EqualValues(t, 1, sawTransport.Load(), "custom HTTP transport must actually run")
		require.EqualValues(t, 1, sawSDKDeadline.Load(), "middleware must see the tighter SDK request timeout")
	}
	if !async || rewrite || wireMode == "fixed-budget" {
		// Drain workers so an accidental summary request cannot slip past an
		// assertion made before asynchronous dispatch.
		if rewrite {
			require.True(t, sawCallbackRewrite.Load(), "ensure the callback actually changed a pre-tailor historical message")
		}
		waitDone(run("follow up"))
		select {
		case second := <-mainHTTP:
			if normalizeOnly {
				require.Greater(t, len(second), 2)
			} else {
				require.Len(t, second, 2)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		unblock()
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
		t.Fatal(ctx.Err())
	}
	if callbackTimeout {
		select {
		case <-modelCanceled:
		case <-ctx.Done():
			t.Fatal("summary request ignored the worker timeout after replacing its context")
		}
		svc.asyncWorker.Stop()
		require.EqualValues(t, 1, summaryCallbackRuns.Load())
		require.True(t, sawCallbackValue.Load(), "the SDK request still sees business context values")
		stored, err := svc.GetSession(ctx, key)
		require.NoError(t, err)
		require.Empty(t, stored.Summaries)
		return
	}
	text := summaryRequest[len(summaryRequest)-1].Content
	if readHook {
		require.Contains(t, text, "cancelled by read hook")
		require.Contains(t, text, "stopped by read hook")
		require.Contains(t, text, childBackground, "child history is summary context, not the root cursor")
	}
	if summaryCallback {
		require.EqualValues(t, 1, summaryCallbackRuns.Load())
	}
	if toolGap {
		require.Positive(t, callbackRuns.Load())
		require.Zero(t, insertedPlaceholder.Load(), "the framework already downgraded this orphan before BeforeModel")
		require.Contains(t, text, "no matching tool result exists")
		require.NotContains(t, text, "SYNTHETIC TOOL ERROR")
		require.NotContains(t, text, "SYNTHETIC CANCELLATION")
	}
	require.NotContains(t, text, "MIDDLEWARE REWROTE INPUT")
	for _, want := range []string{"A user fact", "Called tool: lookup", "START FACT", "END FACT", "OLD ROUND END"} {
		require.Contains(t, text, want)
	}
	if fitsRaw {
		require.Contains(t, text, "MIDDLE MUST NOT REACH MODEL")
		require.NotContains(t, text, "middle omitted")
	} else {
		require.Contains(t, text, "middle omitted")
		require.NotContains(t, text, "MIDDLE MUST NOT REACH MODEL")
	}
	require.Less(t, strings.Index(text, "Called tool: lookup"), strings.Index(text, "START FACT"))
	require.Less(t, strings.Index(text, "END FACT"), strings.Index(text, "OLD ROUND END"))
	if multipleTools {
		require.Contains(t, text, "Called tool: lookup_second")
		require.Contains(t, text, "lookup_second returned: [tool result omitted for summary]")
		require.NotContains(t, text, "SECOND PAYLOAD")
	}
	if largeHistory {
		require.Contains(t, text, "SMALL QUESTION 0")
		require.Contains(t, text, "SMALL ANSWER 2999")
	}

	before, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	require.Empty(t, before.Summaries, "main must finish without waiting for summary response")
	unblock()
	require.Eventually(t, func() bool {
		now, err := svc.GetSession(ctx, key)
		if err != nil || now.Summaries["app"] == nil || now.Summaries["app"].Boundary == nil {
			return false
		}
		return normalizeOnly || now.Summaries["app"].Boundary.LastEventID == end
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
	if multipleTools {
		var kept bool
		for _, evt := range current.Events {
			if evt.ID == secondID {
				require.Equal(t, secondOriginal, evt.Choices[0].Message.Content)
				kept = true
			}
		}
		require.True(t, kept)
	}

	if toolGap {
		var rawMissingCall bool
		for _, e := range current.Events {
			for _, c := range e.Choices {
				require.NotEqual(t, "call-missing", c.Message.ToolID, "fake result must not have been persisted")
				require.NotContains(t, c.Message.Content, "SYNTHETIC TOOL ERROR")
				require.NotContains(t, c.Message.Content, "[orphan_tool_call]")
				for _, call := range c.Message.ToolCalls {
					rawMissingCall = rawMissingCall || call.ID == "call-missing"
				}
			}
		}
		require.True(t, rawMissingCall, "the original missing-result call stays in storage")
	}
	if readHook {
		require.NoError(t, r.Close())
		closeService()
		require.Empty(t, summaryHTTP, "the closed worker must not have made a duplicate summary call")
		svc, _ = openService()
		r = openRunner()
		sess, err = svc.GetSession(ctx, key)
		require.NoError(t, err)
	} else {
		// Drain the first turn before counting requests. The follow-up can
		// legitimately enqueue an ordinary summary of the newer events.
		svc.asyncWorker.Stop()
		require.Empty(t, summaryHTTP, "the drained worker must not have made a duplicate summary call")
		svc.asyncWorker.Start()
	}
	waitDone(run("follow up"))
	select {
	case second := <-mainHTTP:
		if !normalizeOnly {
			require.Greater(t, len(second), 2, "raw current prior turn survived, so the old crop did not repeat")
		}
		raw, err := json.Marshal(second)
		require.NoError(t, err)
		require.Contains(t, string(raw), "recovery checkpoint")
		if !normalizeOnly {
			require.Contains(t, string(raw), "new question")
			require.Contains(t, string(raw), "Main answer")
		}
		if !readHook {
			require.NotContains(t, string(raw), "A user fact", "the old raw round was replaced by the summary, not sent alongside it")
		}
		require.NotContains(t, string(raw), "MIDDLE MUST NOT REACH MODEL")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !readHook {
		return
	}

	if wireMode == "read-hook-late" {
		appendMsg(model.NewToolMessage("read-hook-call", "lookup", "REAL LATE RESULT"))
	}
	appendMsg(model.NewUserMessage("new persistent turn"))
	appendMsg(model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{
		ID: "next-large", Type: "function", Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte("{}")},
	}}})
	appendMsg(model.NewToolMessage("next-large", "lookup", "SECOND HEAD "+strings.Repeat("overflow ", 6000)+" SECOND TAIL"))
	newAnchor := appendMsg(model.NewAssistantMessage("NEW CHECKPOINT END"))
	waitDone(run("force another recovery"))
	select {
	case <-mainHTTP:
	case <-ctx.Done():
		t.Fatal("primary request did not arrive after reopening the session")
	}
	select {
	case messages := <-summaryHTTP:
		text := messages[len(messages)-1].Content
		require.Contains(t, text, "NEW CHECKPOINT END")
		if wireMode == "read-hook-late" {
			require.Contains(t, text, "REAL LATE RESULT")
			require.NotContains(t, text, "cancelled by read hook")
		}
	case <-ctx.Done():
		t.Fatal("reopened session did not recover the new projected history")
	}
	require.Eventually(t, func() bool {
		now, err := svc.GetSession(ctx, key)
		if err != nil {
			return false
		}
		stored := now.Summaries[key.AppName]
		return stored != nil && stored.Boundary != nil && stored.Boundary.LastEventID == newAnchor
	}, 3*time.Second, 10*time.Millisecond)
	svc.asyncWorker.Stop()
	require.EqualValues(t, 2, summaryCallbackRuns.Load(), "one summary of each recovered checkpoint")
	require.Empty(t, summaryHTTP, "must not make an extra attempt at the already saved checkpoint")
	waitDone(run("use new checkpoint"))
	select {
	case messages := <-mainHTTP:
		payload, err := json.Marshal(messages)
		require.NoError(t, err)
		require.Contains(t, string(payload), "recovery checkpoint after B")
		require.NotContains(t, string(payload), "SECOND TAIL")
	case <-ctx.Done():
		t.Fatal("primary request did not read the reopened session's new checkpoint")
	}
}

type minimalAsyncSummaryDoer func(*http.Request) (*http.Response, error)

func (f minimalAsyncSummaryDoer) Do(req *http.Request) (*http.Response, error) { return f(req) }

type minimalAsyncSummaryRoundTripper func(*http.Request) (*http.Response, error)

func (f minimalAsyncSummaryRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func minimalAsyncSummaryStrictHTTP(t *testing.T, main, summaries chan []model.Message, release chan struct{}, mainLimit, summaryLimit int, reply ...http.HandlerFunc) *httptest.Server {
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
		if len(reply) > 0 {
			reply[0](w, r)
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		text := "recovery checkpoint"
		if strings.Contains(req.Messages[len(req.Messages)-1].Content, "NEW CHECKPOINT END") {
			text = "recovery checkpoint after B"
		}
		_, _ = fmt.Fprintf(w, `{"id":"chat-1","object":"chat.completion","created":1730000000,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, text)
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

func TestBoundedAsyncSummaryMySQLExpectedCheckpoint(t *testing.T) {
	dsn := mysqlIntegrationDSN(t)
	ctx := summaryIntegrationContext(t)
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	svc := newSummaryIntegrationService(t, dsn, prepareSummaryIntegrationSchema(t, db, dsn))
	t.Cleanup(func() { require.NoError(t, svc.Close()) })
	key := session.Key{AppName: "app", UserID: "user", SessionID: "expected-checkpoint"}
	_, err = svc.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	current, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	mk := func(text, eventID string, offset time.Duration) *session.Summary {
		cutoff := current.CreatedAt.Add(offset)
		return &session.Summary{Summary: text, UpdatedAt: cutoff,
			Boundary: session.NewSummaryBoundaryWithEventID(key.AppName, cutoff, eventID)}
	}
	write := func(prior, next *session.Summary, desired isummary.PersistResult) {
		t.Helper()
		nextRaw, err := json.Marshal(next)
		require.NoError(t, err)
		got, err := svc.upsertSessionSummaryWithCheckpoint(ctx, key, key.AppName, nextRaw,
			next.UpdatedAt, &summaryCheckpointGuard{prior: prior}, current.CreatedAt)
		require.NoError(t, err)
		require.Equal(t, desired, got)
	}
	first := mk("first", "id-1", time.Microsecond)
	first.Topics = []string{"one", "two"}
	second := mk("second", "id-2", 2*time.Microsecond)
	third := mk("third", "id-3", 3*time.Microsecond)
	readRaw := func() []byte {
		t.Helper()
		var raw []byte
		err := db.QueryRowContext(ctx, fmt.Sprintf(
			"SELECT summary FROM %s WHERE app_name = ? AND user_id = ? AND session_id = ? AND filter_key = ? AND deleted_at IS NULL",
			svc.tableSessionSummaries,
		), key.AppName, key.UserID, key.SessionID, key.AppName).Scan(&raw)
		require.NoError(t, err)
		return raw
	}
	write(first, second, isummary.PersistStale) // Expected checkpoint is missing.
	write(nil, first, isummary.PersistStored)
	firstBytes := readRaw()
	duplicate := first.Clone()
	duplicate.Summary = "different wording for the same recovered prefix"
	write(nil, duplicate, isummary.PersistStale)
	write(first, duplicate, isummary.PersistStale) // valid prior, identical target
	write(first, first, isummary.PersistStale)     // identical bytes are also a no-op
	require.Equal(t, firstBytes, readRaw())
	write(nil, second, isummary.PersistStale) // Another writer installed a checkpoint.
	wrongText := *first
	wrongText.Summary = "concurrent replacement"
	write(&wrongText, second, isummary.PersistStale)
	wrongTopics := first.Clone()
	wrongTopics.Topics[1] = "changed"
	write(wrongTopics, second, isummary.PersistStale)
	wrongRefs := first.Clone()
	wrongRefs.VideoRefs = []session.VideoReference{{AssetID: "concurrent"}}
	write(wrongRefs, second, isummary.PersistStale)
	wrongBoundary := *first
	wrongBoundary.Boundary = first.Boundary.Clone()
	wrongBoundary.Boundary.LastEventID = "other-id"
	write(&wrongBoundary, second, isummary.PersistStale)
	wrongBoundary.Boundary.LastEventID = first.Boundary.LastEventID
	wrongBoundary.Boundary.CutoffAt = first.UpdatedAt.Add(-time.Microsecond)
	write(&wrongBoundary, second, isummary.PersistStale)
	write(first, second, isummary.PersistStored)
	write(first, third, isummary.PersistStale) // Newer proposed cutoff cannot bypass a stale dependency.
	write(second, third, isummary.PersistStored)

	ordinary := func(candidate *session.Summary, want isummary.PersistResult) {
		t.Helper()
		raw, err := json.Marshal(candidate)
		require.NoError(t, err)
		got, err := svc.upsertSessionSummary(ctx, key, key.AppName, raw, candidate.UpdatedAt)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	thirdBytes := readRaw()
	ordinary(second, isummary.PersistStale)
	ordinary(mk("ordinary equal-cutoff replacement", "id-3", 3*time.Microsecond), isummary.PersistStale)
	ordinary(third, isummary.PersistStale)
	require.Equal(t, thirdBytes, readRaw())

	// New history can still advance through the ordinary path, and retains
	// protection even if the SQL column loses sub-microsecond precision.
	fourth := mk("advanced ordinary summary", "id-4", 4*time.Microsecond+17*time.Nanosecond)
	ordinary(fourth, isummary.PersistStored)
	fourthBytes := readRaw()
	ordinary(mk("ordinary replay", "id-4", 4*time.Microsecond+17*time.Nanosecond), isummary.PersistStale)
	require.Equal(t, fourthBytes, readRaw())
	fifth := mk("advanced recovery", "id-5", 5*time.Microsecond)
	write(third, fifth, isummary.PersistStale)
	write(fourth, fifth, isummary.PersistStored)
	tied := mk("same timestamp, next event", "id-6", 5*time.Microsecond)
	ordinary(tied, isummary.PersistStale)
	write(fifth, tied, isummary.PersistStored)
	write(fifth, mk("late worker", "id-7", 5*time.Microsecond), isummary.PersistStale)
	ordinary(fifth, isummary.PersistStale)

	// A fresh generation without a recovery write retains the old behavior.
	require.NoError(t, svc.DeleteSession(ctx, key))
	_, err = svc.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	current, err = svc.GetSession(ctx, key)
	require.NoError(t, err)
	legacy := mk("ordinary first write", "legacy", time.Microsecond)
	ordinary(legacy, isummary.PersistStored)
	legacy.Summary = "ordinary regeneration"
	ordinary(legacy, isummary.PersistStored)
	var persisted session.Summary
	require.NoError(t, json.Unmarshal(readRaw(), &persisted))
	require.Equal(t, legacy.Summary, persisted.Summary)
}

func TestBoundedAsyncSummaryMySQLSegments(t *testing.T) {
	for _, mode := range []string{"two checkpoints without another user message", "same timestamp", "second model error", "concurrent checkpoint replacement", "two independent workers"} {
		t.Run(mode, func(t *testing.T) { assertBoundedAsyncMySQLSegments(t, mode) })
	}
}

func assertBoundedAsyncMySQLSegments(t *testing.T, mode string) {
	t.Helper()
	dsn := mysqlIntegrationDSN(t)
	ctx := summaryIntegrationContext(t)
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	const mainBudget = 400
	summaryBudget, eventThreshold := 2050, 1
	twoNodes := mode == "two independent workers"
	if twoNodes {
		summaryBudget, eventThreshold = 9000, 100
	}
	mainRequests := make(chan []model.Message, 4)
	segmentRequests := make(chan string, 4)
	releaseSecond := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releaseSecond) }) }
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string          `json:"model"`
			Messages []model.Message `json:"messages"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/chat/completions" ||
			json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) == 0 {
			http.Error(w, "bad chat request", http.StatusBadRequest)
			return
		}
		limit := mainBudget
		if req.Model == "gpt-4o" {
			limit = summaryBudget
		}
		count, err := model.NewSimpleTokenCounter().CountTokensRange(r.Context(), req.Messages, 0, len(req.Messages))
		if err != nil || count > limit {
			http.Error(w, fmt.Sprintf("input budget exceeded: %d > %d", count, limit), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Model == "gpt-4o-mini" {
			select {
			case mainRequests <- req.Messages:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, `{"id":"main","object":"chat.completion","model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"main answer"},"finish_reason":"stop"}]}`)
			return
		} else if req.Model != "gpt-4o" {
			http.Error(w, "unexpected model", http.StatusBadRequest)
			return
		}
		part := attempts.Add(1)
		select {
		case segmentRequests <- req.Messages[len(req.Messages)-1].Content:
		case <-r.Context().Done():
			return
		}
		if (!twoNodes && part == 2) || (twoNodes && part == 1) {
			select {
			case <-releaseSecond:
			case <-r.Context().Done():
				return
			}
			if mode == "second model error" {
				http.Error(w, `{"error":{"message":"deliberate second segment error","type":"invalid_request_error"}}`, http.StatusBadRequest)
				return
			}
		}
		_, _ = fmt.Fprintf(w, `{"id":"summary","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"checkpoint %d"},"finish_reason":"stop"}]}`, part)
	}))
	t.Cleanup(func() { unblock(); server.Close() })

	prefix := prepareSummaryIntegrationSchema(t, db, dsn)
	var hooks []session.GetSessionHook
	if mode == "same timestamp" {
		// Only the pre-hook snapshot can prove the previous position.
		hooks = append(hooks, func(_ *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
			loaded, err := next()
			if err == nil && loaded != nil && len(loaded.Events) > 0 && loaded.Events[0].ID == "z-previous-user" {
				loaded.Events = loaded.Events[1:]
			}
			return loaded, err
		})
	}
	svc, err := NewService(
		WithMySQLClientDSN(dsn), WithTablePrefix(prefix), WithGetSessionHook(hooks...),
		WithSummarizer(summary.NewSummarizer(
			openai.New("gpt-4o", openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL)),
			summary.WithEventThreshold(eventThreshold), summary.WithRequestInputTokenBudget(summaryBudget),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { unblock(); require.NoError(t, svc.Close()) })
	key := session.Key{AppName: "app", UserID: "user", SessionID: "segment-test"}
	sess, err := svc.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	at := time.Now().UTC()
	appendMsg := func(turn, author string, message model.Message) string {
		e := event.New(turn, author)
		if mode == "same timestamp" {
			e.Timestamp = at
			e.ID = turn + "-" + author
		}
		e.FilterKey, e.Branch, e.RequestID = key.AppName, "agent", turn
		e.Response = &model.Response{ID: e.ID, Done: true, Object: model.ObjectTypeChatCompletion,
			Choices: []model.Choice{{Message: message}}}
		require.NoError(t, svc.AppendEvent(ctx, sess, e))
		return e.ID
	}
	if mode == "same timestamp" {
		id := appendMsg("z-previous", "user", model.NewUserMessage("previous question"))
		raw, err := json.Marshal(&session.Summary{Summary: "checkpoint zero", UpdatedAt: at,
			Boundary: session.NewSummaryBoundaryWithEventID(key.AppName, at, id)})
		require.NoError(t, err)
		outcome, err := svc.upsertSessionSummary(ctx, key, key.AppName, raw, at)
		require.NoError(t, err)
		require.Equal(t, isummary.PersistStored, outcome)
	}
	appendMsg("round-one", "user", model.NewUserMessage("FIRST ROW "+strings.Repeat("word ", 1000)))
	firstID := appendMsg("round-one", "agent", model.NewAssistantMessage("FIRST END"))
	appendMsg("round-two", "user", model.NewUserMessage("SECOND ROW "+strings.Repeat("text ", 1000)))
	secondID := appendMsg("round-two", "agent", model.NewAssistantMessage("SECOND END"))

	primary := llmagent.New("agent", llmagent.WithInstruction("instructions"), llmagent.WithAddSessionSummary(true),
		llmagent.WithModel(
			openai.New("gpt-4o-mini", openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL),
				openai.WithEnableTokenTailoring(true), openai.WithMaxInputTokens(mainBudget))))
	r := runner.NewRunner(key.AppName, primary, runner.WithSessionService(svc))
	readMain := func() []model.Message {
		t.Helper()
		select {
		case messages := <-mainRequests:
			return messages
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}
	run := func(text string) []model.Message {
		t.Helper()
		runBoundedMySQLTurn(t, ctx, r, key, text)
		return readMain()
	}
	nextSegment := func() string {
		t.Helper()
		select {
		case contents := <-segmentRequests:
			return contents
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return ""
		}
	}
	waitCheckpoint := func(id, text string) {
		t.Helper()
		require.Eventually(t, func() bool {
			stored, err := svc.GetSession(ctx, key)
			if err != nil || stored == nil {
				return false
			}
			s := stored.Summaries[key.AppName]
			return s != nil && s.Boundary != nil && s.Boundary.LastEventID == id && s.Summary == text
		}, 5*time.Second, 15*time.Millisecond)
	}

	require.Len(t, run("first new request"), 2)
	first := nextSegment()
	if twoNodes {
		// User turns are serial. A's background call is still blocked
		// while the same session's next primary request runs on B.
		// The worker's same-scope lock is process-local, so use a child
		// process rather than just another service in this test process.
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBoundedAsyncSummaryMySQLNodeB$")
		cmd.Env = append(os.Environ(), "TRPC_TEST_MYSQL_SUMMARY_NODE_B="+server.URL, "TRPC_TEST_MYSQL_SUMMARY_PREFIX="+prefix)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		wire, err := json.Marshal(readMain())
		require.NoError(t, err)
		require.NotContains(t, string(wire), "checkpoint 1")
		require.NotContains(t, string(wire), "checkpoint 2")
		require.NotContains(t, string(wire), "SECOND ROW")
		promptB := nextSegment()
		require.Contains(t, promptB, "FIRST ROW")
		require.Contains(t, promptB, "SECOND ROW")
		require.Contains(t, promptB, "first new request")
		stored, err := svc.GetSession(ctx, key)
		require.NoError(t, err)
		b := stored.Summaries[key.AppName]
		require.NotNil(t, b)
		require.NotNil(t, b.Boundary)
		require.NotEqual(t, firstID, b.Boundary.LastEventID)
		require.Equal(t, "checkpoint 2", b.Summary)
		before := run("request before duplicate")
		require.NotEmpty(t, before)
		require.Contains(t, before[0].Content, "checkpoint 2")

		replay := b.Clone()
		replay.Summary = "late different wording"
		raw, err := json.Marshal(replay)
		require.NoError(t, err)
		outcome, err := svc.upsertSessionSummary(ctx, key, key.AppName, raw, replay.UpdatedAt)
		require.NoError(t, err)
		require.Equal(t, isummary.PersistStale, outcome)

		unblock()
		svc.asyncWorker.Stop()
		waitCheckpoint(b.Boundary.LastEventID, b.Summary)
		after := run("request back on A")
		require.NotEmpty(t, after)
		require.Equal(t, before[0], after[0], "summary-bearing prefix changed")
		wire, err = json.Marshal(after)
		require.NoError(t, err)
		require.Contains(t, string(wire), "checkpoint 2")
		require.NotContains(t, string(wire), "checkpoint 1")
		require.NotContains(t, string(wire), "late different wording")
		require.EqualValues(t, 2, attempts.Load())
		require.Empty(t, segmentRequests)
		return
	}
	if mode == "same timestamp" {
		require.Contains(t, first, "checkpoint zero")
	}
	require.Contains(t, first, "FIRST ROW")
	require.NotContains(t, first, "SECOND ROW")
	second := nextSegment() // The same worker started this before any new user message.
	require.Contains(t, second, "checkpoint 1")
	require.Contains(t, second, "SECOND ROW")
	require.NotContains(t, second, "FIRST ROW")
	waitCheckpoint(firstID, "checkpoint 1")
	if mode == "concurrent checkpoint replacement" {
		// An ordinary writer may advance to the next cutoff while the
		// second recovery model still holds the earlier checkpoint.
		latest, err := svc.GetSession(ctx, key)
		require.NoError(t, err)
		replacement := latest.Summaries[key.AppName].Clone()
		replacement.Summary = "checkpoint from concurrent writer"
		for _, e := range latest.Events {
			if e.ID == secondID {
				replacement.UpdatedAt = e.Timestamp.UTC()
				replacement.Boundary = session.NewSummaryBoundaryWithEventID(key.AppName, e.Timestamp, e.ID)
			}
		}
		require.Equal(t, secondID, replacement.Boundary.LastEventID)
		data, err := json.Marshal(replacement)
		require.NoError(t, err)
		outcome, err := svc.upsertSessionSummary(ctx, key, key.AppName, data, replacement.UpdatedAt)
		require.NoError(t, err)
		require.Equal(t, isummary.PersistStored, outcome)
		unblock()
		svc.asyncWorker.Stop()
		waitCheckpoint(secondID, "checkpoint from concurrent writer")
		require.EqualValues(t, 2, attempts.Load())
		return
	}
	if mode == "second model error" {
		unblock()
		svc.asyncWorker.Stop()
		waitCheckpoint(firstID, "checkpoint 1")
		require.EqualValues(t, 2, attempts.Load())
		return
	}
	if mode == "same timestamp" {
		unblock()
		waitCheckpoint(secondID, "checkpoint 2")
		wire, err := json.Marshal(run("next request"))
		require.NoError(t, err)
		require.Contains(t, string(wire), "checkpoint 2")
		require.NotContains(t, string(wire), "SECOND ROW")
		return
	}
	follow := run("follow-up while second segment blocked")
	raw, err := json.Marshal(follow)
	require.NoError(t, err)
	require.Contains(t, string(raw), "checkpoint 1")
	require.NotContains(t, string(raw), "checkpoint 2")
	unblock()
	waitCheckpoint(secondID, "checkpoint 2")
}

// TestBoundedAsyncSummaryMySQLNodeB runs one turn and drains its own worker
// before exiting. Its database and fixture are owned by the parent test.
func TestBoundedAsyncSummaryMySQLNodeB(t *testing.T) {
	base := os.Getenv("TRPC_TEST_MYSQL_SUMMARY_NODE_B")
	if base == "" {
		t.Skip("subprocess entry point for the two-node integration test")
	}
	ctx := summaryIntegrationContext(t)
	svc, err := NewService(WithMySQLClientDSN(mysqlIntegrationDSN(t)), WithTablePrefix(os.Getenv("TRPC_TEST_MYSQL_SUMMARY_PREFIX")),
		WithSummarizer(summary.NewSummarizer(openai.New("gpt-4o", openai.WithAPIKey("mock"), openai.WithBaseURL(base)),
			summary.WithEventThreshold(100), summary.WithRequestInputTokenBudget(9000))))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, svc.Close()) })
	a := llmagent.New("agent", llmagent.WithInstruction("instructions"), llmagent.WithAddSessionSummary(true),
		llmagent.WithModel(openai.New("gpt-4o-mini", openai.WithAPIKey("mock"), openai.WithBaseURL(base),
			openai.WithEnableTokenTailoring(true), openai.WithMaxInputTokens(400))))
	key := session.Key{AppName: "app", UserID: "user", SessionID: "segment-test"}
	runBoundedMySQLTurn(t, ctx, runner.NewRunner(key.AppName, a, runner.WithSessionService(svc)), key, "request on B")
	svc.asyncWorker.Stop()
}

func runBoundedMySQLTurn(t *testing.T, ctx context.Context, r runner.Runner, key session.Key, text string) {
	t.Helper()
	results, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage(text))
	require.NoError(t, err)
	for e := range results {
		if e.Response != nil {
			require.Nil(t, e.Response.Error)
		}
	}
}

func TestBoundedAsyncSummaryMySQLDefaultBudgetPerJob(t *testing.T) {
	dsn := mysqlIntegrationDSN(t)
	ctx := summaryIntegrationContext(t)
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	const mainBudget, summaryBudget = 400, 2050
	type scenario struct {
		owner      string
		calls      atomic.Int32
		key        session.Key
		expectedID string
	}
	const wantCalls = 2
	cases := []*scenario{{owner: "ownerone"}, {owner: "ownerother"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string
			Messages []model.Message
		}
		if r.Method != http.MethodPost || r.URL.Path != "/chat/completions" ||
			json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) == 0 {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		count, err := model.NewSimpleTokenCounter().CountTokensRange(r.Context(), req.Messages, 0, len(req.Messages))
		w.Header().Set("Content-Type", "application/json")
		switch req.Model {
		case "gpt-4o-mini":
			if err != nil || count > mainBudget || len(req.Messages) != 2 {
				http.Error(w, "primary did not crop to its budget", http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprint(w, `{"id":"chat","object":"chat.completion","model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}]}`)
		case "gpt-4o":
			prompt := req.Messages[len(req.Messages)-1].Content
			var owner *scenario
			for _, c := range cases {
				if strings.Contains(prompt, c.owner) {
					if owner != nil {
						http.Error(w, "cross-session summary", http.StatusBadRequest)
						return
					}
					owner = c
				}
			}
			if err != nil || count > summaryBudget || owner == nil {
				http.Error(w, "invalid summary input", http.StatusBadRequest)
				return
			}
			n := owner.calls.Add(1)
			_, _ = fmt.Fprintf(w, `{"id":"sum","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"checkpoint %d"},"finish_reason":"stop"}]}`, n)
		default:
			http.Error(w, "unknown model", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	svc, err := NewService(WithMySQLClientDSN(dsn), WithTablePrefix(prepareSummaryIntegrationSchema(t, db, dsn)),
		WithAsyncSummaryNum(2), WithSummarizer(summary.NewSummarizer(
			openai.New("gpt-4o", openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL)),
			summary.WithEventThreshold(100), summary.WithRequestInputTokenBudget(summaryBudget))))
	require.NoError(t, err)
	t.Cleanup(func() {
		svc.asyncWorker.Stop()

		require.NoError(t, svc.Close())
	})
	launch := make(chan struct{})
	results := make(chan error, len(cases))
	for _, c := range cases {
		c.key = session.Key{AppName: "app", UserID: "user", SessionID: c.owner}
		sess, err := svc.CreateSession(ctx, c.key, nil)
		require.NoError(t, err)
		for round := 1; round <= 4; round++ {
			turn := fmt.Sprint("seed-", round)
			for _, msg := range []model.Message{
				model.NewUserMessage(c.owner + " " + strings.Repeat("word ", 1200)),
				model.NewAssistantMessage("old answer"),
			} {
				author := "agent"
				if msg.Role == model.RoleUser {
					author = "user"
				}
				e := event.New(turn, author)
				e.FilterKey, e.Branch, e.RequestID = c.key.AppName, "agent", turn
				e.Response = &model.Response{ID: e.ID, Done: true, Object: model.ObjectTypeChatCompletion, Choices: []model.Choice{{Message: msg}}}
				require.NoError(t, svc.AppendEvent(ctx, sess, e))
				if round == wantCalls {
					c.expectedID = e.ID
				}
			}
		}
	}
	for _, c := range cases {
		go func(c *scenario) {
			<-launch
			primary := openai.New("gpt-4o-mini", openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL),
				openai.WithEnableTokenTailoring(true), openai.WithMaxInputTokens(mainBudget))
			r := runner.NewRunner(c.key.AppName, llmagent.New("agent", llmagent.WithModel(primary),
				llmagent.WithInstruction("instructions"), llmagent.WithAddSessionSummary(true)),
				runner.WithSessionService(svc))
			events, err := r.Run(ctx, c.key.UserID, c.key.SessionID, model.NewUserMessage("new question"))
			if err == nil {
				for e := range events {
					if e.Response != nil && e.Response.Error != nil {
						err = fmt.Errorf("primary model returned an error: %+v", e.Response.Error)
					}
				}
			}
			results <- err
		}(c)
	}
	close(launch)
	for range cases {
		require.NoError(t, <-results)
	}
	svc.asyncWorker.Stop()
	for _, c := range cases {
		require.EqualValues(t, wantCalls, c.calls.Load(), c.owner)
		got, err := svc.GetSession(ctx, c.key)
		require.NoError(t, err)
		checkpoint := got.Summaries[c.key.AppName]
		require.NotNil(t, checkpoint, c.owner)
		require.NotNil(t, checkpoint.Boundary, c.owner)
		require.Equal(t, c.expectedID, checkpoint.Boundary.LastEventID, c.owner)
		require.Equal(t, fmt.Sprint("checkpoint ", wantCalls), checkpoint.Summary, c.owner)
	}
}

func TestPreTailoringSingleInvocationMultiToolMySQL(t *testing.T) {
	t.Run("confirmed range suppresses duplicates", func(t *testing.T) {
		assertPreTailoringMultiToolMySQL(t, false, 2)
	})
	t.Run("failed first job permits next attempt", func(t *testing.T) {
		assertPreTailoringMultiToolMySQL(t, true, 2)
	})
}

func TestPreTailoringSingleInvocationPartiallyCommittedMySQL(t *testing.T) {
	assertPreTailoringMultiToolMySQL(t, false, 4)
}

func assertPreTailoringMultiToolMySQL(t *testing.T, retryFirst bool, oldTurns int) {
	t.Helper()
	dsn := mysqlIntegrationDSN(t)
	ctx := summaryIntegrationContext(t)
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	const mainBudget, summaryBudget = 650, 2050
	mainCalls, summaryCalls := atomic.Int32{}, atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string
			Messages []model.Message
		}
		if r.Method != http.MethodPost || r.URL.Path != "/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Model == "gpt-4o" {
			n := summaryCalls.Add(1)
			t.Logf("summary attempt %d: %s", n, summaryPromptTags(req.Messages))
			if retryFirst && n == 1 {
				http.Error(w, `{"error":{"message":"deliberate transient fixture failure","type":"invalid_request_error"}}`, http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":"sum","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"checkpoint %d"},"finish_reason":"stop"}]}`, n)
			return
		}
		n := mainCalls.Add(1)
		t.Logf("main attempt %d: %d messages, %s", n, len(req.Messages), summaryPromptTags(req.Messages))
		if n <= 2 {
			_, _ = fmt.Fprintf(w, `{"id":"chat-%d","object":"chat.completion","model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"checking the tool","tool_calls":[{"id":"call%d","type":"function","function":{"name":"fixture","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, n, n)
		} else {
			_, _ = fmt.Fprint(w, `{"id":"chat","object":"chat.completion","model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}]}`)
		}
	}))
	t.Cleanup(server.Close)
	svc, err := NewService(WithMySQLClientDSN(dsn), WithTablePrefix(prepareSummaryIntegrationSchema(t, db, dsn)), WithSummarizer(summary.NewSummarizer(
		openai.New("gpt-4o", openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL)),
		summary.WithEventThreshold(100), summary.WithRequestInputTokenBudget(summaryBudget))))
	require.NoError(t, err)
	key := session.Key{AppName: "app", UserID: "user", SessionID: "multitool"}
	t.Cleanup(func() { svc.asyncWorker.Stop(); require.NoError(t, svc.Close()) })
	sess, err := svc.CreateSession(ctx, key, nil)
	require.NoError(t, err)
	var expectedID string
	timestamp := sess.CreatedAt.Add(time.Millisecond)
	for i := 1; i <= oldTurns; i++ {
		turn := fmt.Sprintf("seed-%d", i)
		for _, msg := range []model.Message{
			model.NewUserMessage(fmt.Sprintf("seedmark%d ", i) + strings.Repeat("word ", 1200)),
			model.NewAssistantMessage("old answer"),
		} {
			author := "agent"
			if msg.Role == model.RoleUser {
				author = "user"
			}
			e := event.New(turn, author)
			e.Timestamp = timestamp
			timestamp = timestamp.Add(time.Millisecond)
			e.FilterKey, e.Branch, e.RequestID = key.AppName, "agent", turn
			e.Response = &model.Response{ID: e.ID, Done: true, Object: model.ObjectTypeChatCompletion, Choices: []model.Choice{{Message: msg}}}
			require.NoError(t, svc.AppendEvent(ctx, sess, e))
			if i == 2 {
				expectedID = e.ID
			}
		}
	}
	primary := openai.New("gpt-4o-mini", openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL),
		openai.WithEnableTokenTailoring(true), openai.WithMaxInputTokens(mainBudget))
	r := runner.NewRunner(key.AppName, llmagent.New("agent", llmagent.WithModel(primary), llmagent.WithInstruction("instructions"),
		llmagent.WithAddSessionSummary(true), llmagent.WithTools([]tool.Tool{function.NewFunctionTool(func(context.Context, struct{}) (string, error) {
			return "tool result", nil
		}, function.WithName("fixture"), function.WithDescription("fixture tool"))})), runner.WithSessionService(svc))
	results, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage("new question"))
	require.NoError(t, err)
	for e := range results {
		if e.Response != nil {
			require.Nil(t, e.Response.Error)
		}
	}
	require.EqualValues(t, 3, mainCalls.Load())
	svc.asyncWorker.Stop()
	stored, err := svc.GetSession(ctx, key)
	require.NoError(t, err)
	s := stored.Summaries[key.AppName]
	require.NotNil(t, s)
	require.NotNil(t, s.Boundary)
	require.Equal(t, expectedID, s.Boundary.LastEventID)
	t.Logf("summary requests=%d, committed %q", summaryCalls.Load(), s.Summary)
	want := 2
	if retryFirst {
		want = 3
	}
	require.EqualValues(t, want, summaryCalls.Load())
	require.Equal(t, fmt.Sprintf("checkpoint %d", want), s.Summary)
}

func summaryPromptTags(messages []model.Message) string {
	var tags []string
	for _, msg := range messages {
		for _, tag := range []string{"seedmark1", "seedmark2", "checkpoint 1", "new question"} {
			if strings.Contains(msg.Content, tag) {
				tags = append(tags, tag)
			}
		}
	}
	return strings.Join(tags, " ")
}

func TestMinimalAsyncSummaryCoveredUserAnchorRecoveryMySQL(t *testing.T) {
	for _, mode := range []string{"existing cursor", "partial recovery", "protected suffix", "ordinary text exceeds summary budget", "main request fails", "unscoped read placeholder"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			partial := mode == "partial recovery"
			const mainBudget = 350
			summaryBudget := 1050
			if mode == "protected suffix" {
				summaryBudget = 2200
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			main, subs := make(chan []model.Message, 8), make(chan string, 8)
			var attempts, anchors atomic.Int32
			var refusedContinuation atomic.Bool
			continuation := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var in struct {
					Model    string          `json:"model"`
					Messages []model.Message `json:"messages"`
				}
				if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.Messages) == 0 {
					http.Error(w, "bad input", 400)
					return
				}
				b := mainBudget
				if in.Model == "gpt-4o" {
					b = summaryBudget
				}
				n, e := model.NewSimpleTokenCounter().CountTokensRange(r.Context(), in.Messages, 0, len(in.Messages))
				if e != nil || n > b {
					http.Error(w, fmt.Sprintf("window %d > %d", n, b), 400)
					return
				}
				text := "fresh answer"
				if in.Model == "gpt-4o" {
					// Leave the first checkpoint durable but the continuation pending
					// for a subsequent turn, even with the fixed two-call budget.
					if partial && attempts.Load() == 1 && refusedContinuation.CompareAndSwap(false, true) {
						http.Error(w, "fixture refused the first continuation", http.StatusBadRequest)
						close(continuation)
						return
					}
					subs <- in.Messages[len(in.Messages)-1].Content
					text = fmt.Sprintf("saved summary %d", attempts.Add(1))
				} else {
					main <- in.Messages
					if mode == "main request fails" {
						http.Error(w, "fixture refused primary", http.StatusBadRequest)
						return
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"id":"fixture","object":"chat.completion","created":1,"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, in.Model, text)
			}))
			defer server.Close()
			newModel := func(name string, opts ...openai.Option) *openai.Model {
				return openai.New(name, append([]openai.Option{openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL)}, opts...)...)
			}
			summarizer := summary.NewSummarizer(newModel("gpt-4o"), summary.WithEventThreshold(1), summary.WithRequestInputTokenBudget(summaryBudget))
			dsn := mysqlIntegrationDSN(t)
			db, err := sql.Open("mysql", dsn)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			const hookMarker = "TEMPORARY READ PLACEHOLDER"
			var insertPlaceholder atomic.Bool
			hook := WithGetSessionHook(func(c *session.GetSessionContext, next func() (*session.Session, error)) (*session.Session, error) {
				value, err := next()
				if !insertPlaceholder.Load() || err != nil || value == nil {
					return value, err
				}
				synthetic := event.New("historical-invocation", "agent")
				synthetic.FilterKey = value.AppName
				synthetic.RequestID = "historical-request"
				// This read-only message has an ID and time, but it was never stored.
				synthetic.Response = &model.Response{ID: synthetic.ID, Done: true,
					Choices: []model.Choice{{Message: model.NewAssistantMessage(hookMarker)}},
				}
				value.Events = append(value.Events, *synthetic)
				return value, nil
			})
			svc, err := NewService(WithMySQLClientDSN(dsn), WithTablePrefix(prepareSummaryIntegrationSchema(t, db, dsn)), WithSummarizer(summarizer), hook)
			require.NoError(t, err)
			defer svc.Close()
			key := session.Key{AppName: "app", UserID: "user", SessionID: "anchor-case"}
			sess, err := svc.CreateSession(ctx, key, nil)
			require.NoError(t, err)
			seed := func(author string, msg model.Message) string {
				e := event.New("historical-invocation", author)
				e.FilterKey, e.Branch, e.RequestID = key.AppName, "agent", "historical-request"
				e.Response = &model.Response{ID: e.ID, Done: true, Object: model.ObjectTypeChatCompletion, Choices: []model.Choice{{Message: msg}}}
				require.NoError(t, svc.AppendEvent(ctx, sess, e))
				return e.ID
			}
			seed("user", model.NewUserMessage("ALREADY COVERED USER "+strings.Repeat("word ", 630)))
			seed("agent", model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{ID: "tool-1", Type: "function", Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte("{}")}}}})
			toolID := seed("agent", model.NewToolMessage("tool-1", "lookup", "actual historical tool result"))
			waitBoundary := func(id, text string) {
				t.Helper()
				require.Eventually(t, func() bool {
					got, e := svc.GetSession(ctx, key)
					if e != nil || got == nil {
						return false
					}
					sum := got.Summaries[key.AppName]
					return sum != nil && sum.Boundary != nil && sum.Boundary.LastEventID == id && sum.Summary == text
				}, 2*time.Second, 15*time.Millisecond, "expected %s at event %s", text, id)
			}
			if !partial {
				require.NoError(t, svc.EnqueueSummaryJob(ctx, sess, key.AppName, false))
				waitBoundary(toolID, "saved summary 1")
			}
			tailWords := 615
			if mode == "ordinary text exceeds summary budget" {
				tailWords = 1600
			}
			oldTail := "UNCOMPRESSED OLD ASSISTANT TAIL " + strings.Repeat("more ", tailWords)
			tailID := seed("agent", model.NewAssistantMessage(oldTail))
			insertPlaceholder.Store(mode == "unscoped read placeholder")
			const unansweredMark = "OLDER UNANSWERED USER"
			var unansweredID string
			if mode == "protected suffix" {
				// This long unanswered user and the current question sit in the
				// same protected round. The main path uses the minimal suffix.
				unansweredID = seed("user", model.NewUserMessage(unansweredMark+" "+strings.Repeat("word ", 630)))
			}
			var projectedPlaceholder bool
			cb := model.NewCallbacks().RegisterBeforeModel(func(_ context.Context, a *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
				if len(a.Request.Messages) > 0 && strings.Contains(a.Request.Messages[0].Content, "saved summary 1") {
					for _, m := range a.Request.Messages {
						projectedPlaceholder = projectedPlaceholder || strings.Contains(m.Content, hookMarker)
						if strings.Contains(m.Content, "ALREADY COVERED USER") {
							anchors.Add(1)
						}
					}
				}
				return nil, nil
			})
			r := runner.NewRunner(key.AppName, llmagent.New("agent", llmagent.WithModel(newModel("gpt-4o-mini", openai.WithEnableTokenTailoring(true), openai.WithMaxInputTokens(mainBudget))), llmagent.WithInstruction("instructions"), llmagent.WithAddSessionSummary(true), llmagent.WithModelCallbacks(cb)), runner.WithSessionService(svc))
			run := func(q string) string {
				t.Helper()
				runBoundedMySQLTurn(t, ctx, r, key, q)
				select {
				case msgs := <-main:
					raw, e := json.Marshal(msgs)
					require.NoError(t, e)
					return string(raw)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
					return ""
				}
			}
			committedTail := tailID
			if unansweredID != "" {
				committedTail = unansweredID
			}
			if partial {
				require.NotContains(t, run("trigger first segment"), "UNCOMPRESSED OLD ASSISTANT TAIL")
				select {
				case <-continuation:
				case <-ctx.Done():
					t.Fatal("first job did not attempt its continuation")
				}
				waitBoundary(toolID, "saved summary 1")
				stored, err := svc.GetSession(ctx, key)
				require.NoError(t, err)
				for _, e := range stored.Events {
					for _, choice := range e.Choices {
						if choice.Message.Content == "fresh answer" {
							committedTail = e.ID
						}
					}
				}
				require.NotEqual(t, tailID, committedTail, "fixture also has a complete small turn after the partial checkpoint")
			}
			<-subs
			if mode == "main request fails" {
				stream, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage("recover old tail"))
				require.NoError(t, err)
				var failed bool
				for evt := range stream {
					failed = failed || evt.Response != nil && evt.Response.Error != nil
				}
				require.True(t, failed)
				require.Len(t, <-main, 2)
				svc.asyncWorker.Stop()
				waitBoundary(toolID, "saved summary 1")
				require.Zero(t, len(subs), "a failed main call does not yet trigger this Runner dispatch path")
				return
			}
			wire := run("recover old tail")
			if mode == "unscoped read placeholder" {
				require.True(t, projectedPlaceholder, "verify the temporary content actually reached the pre-trim projection")
			}
			if mode == "ordinary text exceeds summary budget" {
				require.NotContains(t, run("still blocked"), "recover old tail")
				svc.asyncWorker.Stop()
				waitBoundary(toolID, "saved summary 1")
				require.Zero(t, len(subs), "cannot claim coverage of an unprojectable oversized ordinary message")
				return
			}
			if unansweredID != "" {
				var messages []model.Message
				require.NoError(t, json.Unmarshal([]byte(wire), &messages))
				require.Len(t, messages, 2, "protected suffix stays identical on the main wire")
				require.Equal(t, "recover old tail", messages[1].Content)
				require.NotContains(t, wire, unansweredMark)
			}
			require.Positive(t, anchors.Load(), "covered user must really be reinserted before the crop")
			require.Contains(t, wire, "saved summary 1")
			require.NotContains(t, wire, "UNCOMPRESSED OLD ASSISTANT TAIL")
			waitBoundary(committedTail, "saved summary 2")
			select {
			case p := <-subs:
				require.Contains(t, p, "UNCOMPRESSED OLD ASSISTANT TAIL")
				if insertPlaceholder.Load() {
					require.Contains(t, p, hookMarker, "the bound read projection is summary context, not a cursor")
				}
				require.NotContains(t, p, "ALREADY COVERED USER")
				if unansweredID != "" {
					require.Contains(t, p, unansweredMark)
					stored, err := svc.GetSession(ctx, key)
					require.NoError(t, err)
					var kept bool
					for _, evt := range stored.Events {
						if evt.ID == tailID {
							require.Equal(t, oldTail, evt.Choices[0].Message.Content)
							kept = true
						}
					}
					require.True(t, kept, "summary commit leaves durable source intact")
				}
				if partial {
					require.Contains(t, p, "trigger first segment")
					require.Contains(t, p, "fresh answer")
				}
			case <-ctx.Done():
				t.Fatal("no async attempt reached summary model")
			}
			wire = run("use recovered checkpoint")
			require.Contains(t, wire, "saved summary 2")
			require.Contains(t, wire, "recover old tail", "same backlog must not erase the previous live turn again")
			require.NotContains(t, wire, "UNCOMPRESSED OLD ASSISTANT TAIL")
		})
	}
}
