//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package redis

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	openaiopt "github.com/openai/openai-go/option"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/redis/internal/hashidx"
	"trpc.group/trpc-go/trpc-agent-go/session/redis/internal/util"
	"trpc.group/trpc-go/trpc-agent-go/session/redis/internal/zset"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func TestMinimalAsyncSummaryRealRedis(t *testing.T) {
	t.Run("enabled", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{async: true, expectSummary: true})
	})
	t.Run("read hook closed a historical tool call", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{async: true, expectSummary: true, readHook: true, summaryCallback: true})
	})
	t.Run("read hook preserves a later persisted result", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{async: true, expectSummary: true, readHook: true, summaryCallback: true, lateResult: true})
	})
	t.Run("worker timeout survives summary callback context", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{async: true, expectSummary: true, summaryCallback: true, callbackTimeout: true})
	})
	t.Run("summary BeforeModel observes oversized tool recovery", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{async: true, expectSummary: true, summaryCallback: true})
	})
	t.Run("fixed summary prompt cannot fit", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{async: true, fixedBudget: true})
	})
	t.Run("no async worker", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{})
	})
	t.Run("existing SDK timeout, logging and Do-only HTTP client", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{
			async: true, expectSummary: true, rawSDKHTTPStack: true,
		})
	})
	t.Run("SDK rewrite stays request scoped", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{
			async: true, expectSummary: true, rawSDKHTTPStack: true, rewriteMessages: true,
		})
	})
	t.Run("protocol normalization below budget", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{async: true, expectSummary: true, normalizeOnly: true})
	})
	t.Run("normalization does not fall back to synchronous summary", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{normalizeOnly: true})
	})
	t.Run("budget crop with surviving protocol normalization", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{async: true, expectSummary: true, cropNormalize: true})
	})
	t.Run("old missing tool result sanitized before callback below budget", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{async: true, expectSummary: true, normalizeOnly: true, toolGap: true})
	})
	t.Run("old missing tool result sanitized before callback with crop", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{async: true, expectSummary: true, toolGap: true})
	})
	t.Run("two oversized tool results", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{async: true, expectSummary: true, multipleTools: true})
	})
	t.Run("six thousand small historical messages", func(t *testing.T) {
		assertMinimalAsyncSummaryRedis(t, minimalAsyncSummaryFixture{async: true, expectSummary: true, largeHistory: true})
	})
}

type minimalAsyncSummaryFixture struct {
	async           bool
	expectSummary   bool
	rawSDKHTTPStack bool
	rewriteMessages bool
	normalizeOnly   bool
	cropNormalize   bool
	toolGap         bool
	fixedBudget     bool
	readHook        bool
	lateResult      bool
	summaryCallback bool
	callbackTimeout bool
	multipleTools   bool
	largeHistory    bool
}

const minimalSummaryRewrittenSystem = "system changed by SDK middleware"

type summaryFixtureDoer func(*http.Request) (*http.Response, error)

func (f summaryFixtureDoer) Do(req *http.Request) (*http.Response, error) { return f(req) }

type summaryFixtureTransport func(*http.Request) (*http.Response, error)

func (f summaryFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// inspectedPrimaryOptions exercises the existing SDK options:
// per-request SDK deadline, middleware that reads/restores the exact bytes,
// and a supplied Do-only HTTP client. A request-only rewrite must not
// change the history recovered for summarization.
func inspectedPrimaryOptions(t *testing.T, server *httptest.Server, rewrite bool) []openai.Option {
	t.Helper()
	var inspections, transports atomic.Int32
	t.Cleanup(func() {
		require.GreaterOrEqual(t, inspections.Load(), int32(2))
		require.GreaterOrEqual(t, transports.Load(), int32(2))
	})
	timeout := 3 * time.Second
	httpClient := *server.Client()
	base := httpClient.Transport
	httpClient.Transport = summaryFixtureTransport(func(req *http.Request) (*http.Response, error) {
		transports.Add(1)
		if req.Header.Get("X-Test-Inspected") != "1" {
			return nil, fmt.Errorf("inspecting SDK middleware did not reach the supplied HTTP client")
		}
		deadline, ok := req.Context().Deadline()
		if !ok || time.Until(deadline) > timeout {
			return nil, fmt.Errorf("missing or longer-than-configured SDK request deadline")
		}
		return base.RoundTrip(req)
	})
	return []openai.Option{
		openai.WithOpenAIOptions(openaiopt.WithRequestTimeout(timeout),
			openaiopt.WithHTTPClient(summaryFixtureDoer(httpClient.Do)),
			openaiopt.WithMiddleware(func(req *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
				body, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				if err := req.Body.Close(); err != nil {
					return nil, err
				}
				// Inspect a copy without consuming the request body.
				var parsed struct {
					Messages []model.Message `json:"messages"`
				}
				if err := json.Unmarshal(body, &parsed); err != nil || len(parsed.Messages) == 0 {
					return nil, fmt.Errorf("middleware could not inspect outbound messages")
				}
				if rewrite {
					// Keep the request shape and change only the outbound system text.
					if parsed.Messages[0].Role != model.RoleSystem {
						return nil, fmt.Errorf("expected system message in middleware fixture")
					}
					body = bytes.Replace(body, []byte(`"instructions"`), []byte(`"`+minimalSummaryRewrittenSystem+`"`), 1)
				}
				req.Body = io.NopCloser(bytes.NewReader(body))
				req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
				req.ContentLength = int64(len(body))
				req.Header.Set("Content-Length", strconv.Itoa(len(body)))
				req.Header.Set("X-Test-Inspected", "1")
				inspections.Add(1)
				return next(req)
			})),
	}
}

func assertMinimalAsyncSummaryRedis(t *testing.T, fixture minimalAsyncSummaryFixture) {
	t.Helper()
	toolGap := fixture.toolGap
	callbackTimeout := fixture.callbackTimeout
	multipleTools, largeHistory := fixture.multipleTools, fixture.largeHistory
	url := minimalSummaryRealRedisURL(t)
	deadline := 25 * time.Second
	if largeHistory {
		deadline = 2 * time.Minute
	}
	if fixture.readHook {
		deadline = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	t.Cleanup(cancel)
	primaryBudget, summaryBudget := 400, 2100
	if fixture.fixedBudget {
		summaryBudget = 1
	}
	if fixture.normalizeOnly {
		primaryBudget, summaryBudget = 20_000, 14_000
	}
	if largeHistory {
		summaryBudget = 100_000
	}
	mainHTTP, summaryHTTP := make(chan []model.Message, 4), make(chan []model.Message, 4)
	release := make(chan struct{})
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
		select {
		case <-release:
		default:
			close(release)
		}
		server.Close()
	})
	prefix := "recovery-" + uuid.NewString()
	summaryThreshold := 1
	if fixture.readHook || callbackTimeout {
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
	if fixture.summaryCallback {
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
		WithRedisClientURL(url), WithKeyPrefix(prefix), WithCompatMode(CompatModeNone), WithSessionEventLimit(6100),
		WithSummarizer(summary.NewSummarizer(openai.New("gpt-4o", summaryModelOpts...), summaryOpts...))}
	if callbackTimeout {
		svcOpts = append(svcOpts, WithSummaryJobTimeout(500*time.Millisecond))
	}
	if fixture.readHook {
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
	key := session.Key{AppName: "app", UserID: "test-user", SessionID: "test-session"}
	// Delete through a live client after all fixture workers have stopped,
	// including if a service fails to reopen.
	t.Cleanup(func() {
		cleanup, err := NewService(WithRedisClientURL(url), WithKeyPrefix(prefix), WithCompatMode(CompatModeNone))
		require.NoError(t, err)
		defer func() { require.NoError(t, cleanup.Close()) }()
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		require.NoError(t, cleanup.DeleteSession(cleanupCtx, key))
	})
	openService := func() (*Service, func()) {
		service, err := NewService(svcOpts...)
		require.NoError(t, err)
		closeService := func() {
			select {
			case <-release:
			default:
				close(release)
			}
			require.NoError(t, service.Close())
		}
		t.Cleanup(closeService)
		return service, closeService
	}
	svc, closeService := openService()
	if !fixture.async {
		// The public worker-count option uses a positive default, so disable the
		// worker explicitly to exercise the existing sync fallback path.
		svc.asyncWorker.Stop()
		svc.asyncWorker = nil
	}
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
	if fixture.cropNormalize {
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
	if fixture.readHook {
		end = appendMsg(model.Message{Role: model.RoleAssistant, ToolCalls: []model.ToolCall{{
			ID: "read-hook-call", Type: "function",
			Function: model.FunctionDefinitionParam{Name: "lookup", Arguments: []byte("{}")},
		}}})
		appendScopedMsg(model.NewAssistantMessage(childBackground), key.AppName+event.FilterKeyDelimiter+"child", "agent/child")
	}

	assertOriginalToolResult := func(stored *session.Session) {
		t.Helper()
		for _, evt := range stored.Events {
			if evt.ID != toolEventID {
				continue
			}
			require.Equal(t, original, evt.Choices[0].Message.Content)
			return
		}
		t.Fatal("the full original tool result must remain in Redis")
	}

	primaryOpts := []openai.Option{openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL),
		openai.WithEnableTokenTailoring(true), openai.WithMaxInputTokens(primaryBudget)}
	if fixture.rawSDKHTTPStack {
		primaryOpts = append(primaryOpts, inspectedPrimaryOptions(t, server, fixture.rewriteMessages)...)
	}
	primary := openai.New("gpt-4o-mini", primaryOpts...)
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
	opts := []llmagent.Option{llmagent.WithModel(primary), llmagent.WithInstruction("instructions"),
		llmagent.WithAddSessionSummary(true)}
	if toolGap {
		opts = append(opts, llmagent.WithModelCallbacks(callbacks))
	}
	agent := llmagent.New("agent", opts...)
	openRunner := func() runner.Runner {
		instance := runner.NewRunner(key.AppName, agent, runner.WithSessionService(svc))
		t.Cleanup(func() { require.NoError(t, instance.Close()) })
		return instance
	}
	r := openRunner()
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
		if toolGap && fixture.normalizeOnly {
			raw, err := json.Marshal(first)
			require.NoError(t, err)
			require.Contains(t, string(raw), "[orphan_tool_call]")
			require.NotContains(t, string(raw), "SYNTHETIC TOOL ERROR")
			require.NotContains(t, string(raw), "SYNTHETIC CANCELLATION")
		} else if fixture.normalizeOnly || fixture.cropNormalize {
			require.Len(t, first, 6)
			require.Equal(t, " ", first[2].Content)
			want := "call-large"
			if fixture.cropNormalize {
				want = "call-small"
			}
			require.Equal(t, want, first[2].ToolCalls[0].ID)
		} else {
			require.Len(t, first, 2)
		}
		require.Equal(t, "new question", first[len(first)-1].Content)
		wantSystem := "instructions"
		if fixture.rewriteMessages {
			wantSystem = minimalSummaryRewrittenSystem
		}
		require.Equal(t, wantSystem, first[0].Content)
		for _, m := range first {
			if !fixture.normalizeOnly {
				require.NotContains(t, m.Content, "MIDDLE MUST NOT REACH MODEL")
			}
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	if !fixture.expectSummary {
		waitDone(done)
		waitDone(run("follow up"))
		select {
		case second := <-mainHTTP:
			if fixture.normalizeOnly {
				require.Greater(t, len(second), 2)
			} else {
				require.Len(t, second, 2)
			}
			require.Equal(t, "follow up", second[len(second)-1].Content)
			if fixture.rewriteMessages {
				require.Equal(t, minimalSummaryRewrittenSystem, second[0].Content)
			}
			if !fixture.normalizeOnly {
				for _, m := range second {
					require.NotContains(t, m.Content, "MIDDLE MUST NOT REACH MODEL")
				}
			}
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
		assertOriginalToolResult(current)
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
	if fixture.readHook {
		require.Contains(t, text, "cancelled by read hook")
		require.Contains(t, text, "stopped by read hook")
		require.Contains(t, text, childBackground, "child history is summary context, not the root cursor")
	}
	if fixture.summaryCallback {
		require.EqualValues(t, 1, summaryCallbackRuns.Load())
	}
	if toolGap {
		require.Positive(t, callbackRuns.Load())
		require.Zero(t, insertedPlaceholder.Load(), "the framework already downgraded this orphan before BeforeModel")
		require.Contains(t, text, "no matching tool result exists")
		require.NotContains(t, text, "SYNTHETIC TOOL ERROR")
		require.NotContains(t, text, "SYNTHETIC CANCELLATION")
	}
	next := 0
	wantText := []string{"A user fact", "Called tool: lookup", "lookup returned:", "START FACT", "END FACT", "OLD ROUND END"}
	if !fixture.normalizeOnly && !largeHistory {
		wantText = append(wantText[:4], append([]string{"middle omitted"}, wantText[4:]...)...)
	}
	for _, want := range wantText {
		offset := strings.Index(text[next:], want)
		require.NotEqual(t, -1, offset, "missing or out-of-order summary text: %q", want)
		next += offset + len(want)
	}
	if fixture.normalizeOnly || largeHistory {
		require.Contains(t, text, "MIDDLE MUST NOT REACH MODEL")
	} else {
		require.NotContains(t, text, "MIDDLE MUST NOT REACH MODEL")
	}
	require.NotContains(t, text, minimalSummaryRewrittenSystem)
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
	close(release)
	require.Eventually(t, func() bool {
		now, err := svc.GetSession(ctx, key)
		if err != nil {
			return false
		}
		stored := now.Summaries[key.AppName]
		return stored != nil && stored.Boundary != nil && (fixture.normalizeOnly || stored.Boundary.LastEventID == end)
	}, 6*time.Second, 20*time.Millisecond)
	current, err := svc.GetSession(ctx, key)
	require.NoError(t, err)

	assertOriginalToolResult(current)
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
	if fixture.readHook {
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
		if !fixture.normalizeOnly {
			require.Greater(t, len(second), 2, "raw current prior turn survived, so the old crop did not repeat")
		}
		require.Equal(t, "follow up", second[len(second)-1].Content)
		raw, err := json.Marshal(second)
		require.NoError(t, err)
		require.Contains(t, string(raw), "recovery checkpoint")
		if !fixture.normalizeOnly {
			require.Contains(t, string(raw), "new question")
			require.Contains(t, string(raw), "Main answer")
		}
		require.NotContains(t, string(raw), "call-large")
		require.NotContains(t, string(raw), "MIDDLE MUST NOT REACH MODEL")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !fixture.readHook {
		return
	}

	if fixture.lateResult {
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
		if fixture.lateResult {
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

func TestMinimalAsyncSummaryRealRedisCompareExpectedPrior(t *testing.T) {
	assertSummaryCompareExpectedPrior(t, minimalSummaryRealRedisURL(t))
}

func TestSummaryCompareExpectedPrior(t *testing.T) {
	url, cleanup := setupTestRedis(t)
	t.Cleanup(cleanup)
	assertSummaryCompareExpectedPrior(t, url)
}

func assertSummaryCompareExpectedPrior(t *testing.T, url string) {
	t.Helper()
	for name, mode := range map[string]CompatMode{"hashidx": CompatModeNone, "zset": CompatModeTransition} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			prefix := "summary-cas-" + uuid.NewString()
			svc, err := NewService(WithRedisClientURL(url), WithKeyPrefix(prefix), WithCompatMode(mode))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, svc.Close()) })
			key := session.Key{AppName: "app", UserID: "test-user", SessionID: "test-session"}
			t.Cleanup(func() { require.NoError(t, svc.DeleteSession(context.Background(), key)) })
			sess, err := svc.CreateSession(ctx, key, nil)
			require.NoError(t, err)

			create, read := svc.hashidxClient.CreateSummaryIfPrior, svc.hashidxClient.GetSummary
			ordinary := svc.hashidxClient.CreateSummary
			if mode == CompatModeTransition {
				create, read = svc.zsetClient.CreateSummaryIfPrior, svc.zsetClient.GetSummary
				ordinary = svc.zsetClient.CreateSummary
			}
			readRaw := func() []byte {
				t.Helper()
				var raw []byte
				var err error
				if mode == CompatModeTransition {
					raw, err = svc.redisClient.HGet(ctx, prefix+":"+zset.GetSessionSummaryKey(key), key.SessionID).Bytes()
				} else {
					raw, err = svc.redisClient.Get(ctx, hashidx.GetSessionSummaryKey(prefix, key)).Bytes()
				}
				require.NoError(t, err)
				return raw
			}
			filter, cutoff := key.AppName, sess.CreatedAt.UTC().Add(time.Second)
			makeSummary := func(text, id string, at time.Time) *session.Summary {
				return &session.Summary{Summary: text, UpdatedAt: at,
					Boundary: session.NewSummaryBoundaryWithEventID(filter, at, id)}
			}
			write := func(next, prior *session.Summary, generation time.Time, want util.SummaryWriteResult) {
				t.Helper()
				got, err := create(ctx, key, filter, next, 0, generation, prior)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
			first := makeSummary("first", "event-1", cutoff)
			first.Topics = []string{"one", "two"}
			first.VideoRefs = []session.VideoReference{{AssetID: "v1"}, {FileID: "file-2"}}
			second := makeSummary("second", "event-2", cutoff.Add(time.Second))
			write(second, first, sess.CreatedAt, util.SummaryWriteStale)                // missing expected row
			write(first, nil, sess.CreatedAt.Add(-time.Second), util.SummaryWriteStale) // missing row, wrong generation
			write(first, nil, sess.CreatedAt, util.SummaryWriteApplied)
			before := readRaw()
			duplicate := first.Clone()
			duplicate.Summary = "different wording for the same recovered prefix"
			write(duplicate, nil, sess.CreatedAt, util.SummaryWriteStale)
			write(duplicate, first, sess.CreatedAt, util.SummaryWriteStale)
			write(first, first, sess.CreatedAt, util.SummaryWriteStale)
			require.Equal(t, before, readRaw())
			write(second, nil, sess.CreatedAt, util.SummaryWriteStale) // expected absent, actually present
			wrongText := first.Clone()
			wrongText.Summary = "text changed"
			write(second, wrongText, sess.CreatedAt, util.SummaryWriteStale)
			wrongTopics := first.Clone()
			wrongTopics.Topics[1] = "changed"
			write(second, wrongTopics, sess.CreatedAt, util.SummaryWriteStale)
			// The stored summary may have changed only its video references
			// while a recovery worker was generating the next summary.
			for _, refs := range [][]session.VideoReference{
				nil,
				{{FileID: "v1"}, {FileID: "file-2"}},
				{{AssetID: "old"}, {FileID: "file-2"}},
				{{AssetID: "v1"}, {FileID: "file-old"}},
				{{FileID: "file-2"}, {AssetID: "v1"}},
			} {
				wrongRefs := first.Clone()
				wrongRefs.VideoRefs = refs
				write(second, wrongRefs, sess.CreatedAt, util.SummaryWriteStale)
			}
			require.Equal(t, before, readRaw())
			wrongVersion := first.Clone()
			wrongVersion.Boundary.Version++
			write(second, wrongVersion, sess.CreatedAt, util.SummaryWriteStale)
			wrongFilter := first.Clone()
			wrongFilter.Boundary.FilterKey = "another branch"
			write(second, wrongFilter, sess.CreatedAt, util.SummaryWriteStale)
			wrongID := first.Clone()
			wrongID.Boundary.LastEventID = "different-event"
			write(second, wrongID, sess.CreatedAt, util.SummaryWriteStale)
			wrongTime := first.Clone()
			wrongTime.Boundary.CutoffAt = cutoff.Add(-time.Nanosecond)
			write(second, wrongTime, sess.CreatedAt, util.SummaryWriteStale)
			write(first, first, sess.CreatedAt, util.SummaryWriteStale) // exact expected, not strictly newer
			write(second, first, sess.CreatedAt, util.SummaryWriteApplied)
			write(second, first, sess.CreatedAt, util.SummaryWriteStale) // previous epoch won, not rewritten
			stored, err := read(ctx, key)
			require.NoError(t, err)
			require.NotNil(t, stored[filter])
			require.Equal(t, "second", stored[filter].Summary)

			regular := func(candidate *session.Summary, want util.SummaryWriteResult) {
				t.Helper()
				got, err := ordinary(ctx, key, filter, candidate, 0)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
			before = readRaw()
			regular(first, util.SummaryWriteStale)
			regular(makeSummary("ordinary equal-cutoff replacement", "event-2", second.UpdatedAt), util.SummaryWriteStale)
			regular(second, util.SummaryWriteStale)
			require.Equal(t, before, readRaw())

			third := makeSummary("advanced ordinary summary", "event-3", second.UpdatedAt.Add(time.Second))
			removed := second.Clone()
			removed.VideoRefs = first.VideoRefs
			write(third, removed, sess.CreatedAt, util.SummaryWriteStale)
			require.Equal(t, before, readRaw())
			regular(third, util.SummaryWriteApplied)
			regular(makeSummary("same-cutoff replay after advancing", "event-3", third.UpdatedAt), util.SummaryWriteStale)
			after, err := read(ctx, key)
			require.NoError(t, err)
			require.Equal(t, third.Summary, after[filter].Summary)
			fourth := makeSummary("advanced recovery", "event-4", third.UpdatedAt.Add(time.Second))
			write(fourth, second, sess.CreatedAt, util.SummaryWriteStale)
			write(fourth, third, sess.CreatedAt, util.SummaryWriteApplied)
			tied := makeSummary("same timestamp, next event", "event-5", fourth.UpdatedAt)
			regular(tied, util.SummaryWriteStale)
			write(tied, fourth, sess.CreatedAt, util.SummaryWriteApplied)
			write(makeSummary("late worker", "event-6", fourth.UpdatedAt), fourth, sess.CreatedAt, util.SummaryWriteStale)
			regular(fourth, util.SummaryWriteStale)

			require.NoError(t, svc.DeleteSession(ctx, key))
			_, err = svc.CreateSession(ctx, key, nil)
			require.NoError(t, err)
			legacy := makeSummary("ordinary first write", "legacy", time.Now().UTC())
			regular(legacy, util.SummaryWriteApplied)
			legacy.Summary = "ordinary regeneration"
			regular(legacy, util.SummaryWriteApplied)
			after, err = read(ctx, key)
			require.NoError(t, err)
			require.Equal(t, legacy.Summary, after[filter].Summary)
		})
	}
}

func TestMinimalAsyncSummaryRealRedisLegacyTimestamp(t *testing.T) {
	url := minimalSummaryRealRedisURL(t)
	for name, mode := range map[string]CompatMode{"hashidx": CompatModeNone, "zset": CompatModeTransition} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			prefix := "summary-timestamp-" + uuid.NewString()
			svc, err := NewService(WithRedisClientURL(url), WithKeyPrefix(prefix), WithCompatMode(mode))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, svc.Close()) })
			key := session.Key{AppName: "app", UserID: "test-user", SessionID: "test-session"}
			t.Cleanup(func() { require.NoError(t, svc.DeleteSession(context.Background(), key)) })
			sess, err := svc.CreateSession(ctx, key, nil)
			require.NoError(t, err)

			create, read := svc.hashidxClient.CreateSummaryIfPrior, svc.hashidxClient.GetSummary
			ordinary := svc.hashidxClient.CreateSummary
			if mode == CompatModeTransition {
				create, read, ordinary = svc.zsetClient.CreateSummaryIfPrior, svc.zsetClient.GetSummary, svc.zsetClient.CreateSummary
			}
			for i, stamp := range []string{
				"2032-01-01T07:59:59.999999999+08:00", // Precision and year rollover.
				"2032-03-01T07:59:59.999999999+08:00", // Leap day rollover.
				"2032-03-01T00:00:00.100000000+00:00", // UTC offset and insignificant zeros.
				"2032-03-01T00:00:00.100000000Z",
				"2032-02-29T19:00:00.12345678-05:00",
			} {
				t.Run(stamp, func(t *testing.T) {
					filter := key.AppName
					at, err := time.Parse(time.RFC3339Nano, stamp)
					require.NoError(t, err)
					raw := fmt.Sprintf(`{%q:{"summary":"legacy","updated_at":%q,"boundary":{"last_event_id":"event-1","cutoff_at":%q}}}`, filter, stamp, stamp)
					if i == 0 {
						raw = strings.Replace(raw, `"boundary":{`, `"topics":null,"boundary":{"version":null,"filter_key":null,`, 1)
					}
					if mode == CompatModeTransition {
						require.NoError(t, svc.redisClient.HSet(ctx, prefix+":"+zset.GetSessionSummaryKey(key), key.SessionID, raw).Err())
					} else {
						require.NoError(t, svc.redisClient.Set(ctx, hashidx.GetSessionSummaryKey(prefix, key), raw, 0).Err())
					}
					summaries, err := read(ctx, key)
					require.NoError(t, err)
					expected := summaries[filter].Clone()
					require.NotNil(t, expected)
					// The Go caller can present an equivalent canonical timestamp
					// even if the existing Redis entry uses an offset or extra zeros.
					expected.UpdatedAt = expected.UpdatedAt.UTC()
					expected.Boundary = expected.CutoffBoundary()
					write := func(candidate, prior *session.Summary, generation time.Time, want util.SummaryWriteResult) {
						t.Helper()
						got, err := create(ctx, key, filter, candidate, 0, generation, prior)
						require.NoError(t, err)
						require.Equal(t, want, got)
					}
					next := &session.Summary{
						Summary: "new", UpdatedAt: at.UTC().Add(time.Nanosecond),
						Boundary: session.NewSummaryBoundaryWithEventID(filter, at.Add(time.Nanosecond), "event-2"),
					}
					same := expected.Clone()
					same.Summary = "different wording"
					write(same, expected, sess.CreatedAt, util.SummaryWriteStale)
					wrongEvent := expected.Clone()
					wrongEvent.Boundary.LastEventID = "wrong"
					write(next, wrongEvent, sess.CreatedAt, util.SummaryWriteStale)
					write(next, expected, sess.CreatedAt.Add(time.Second), util.SummaryWriteStale)
					write(next, expected, sess.CreatedAt, util.SummaryWriteApplied)
					stored, err := read(ctx, key)
					require.NoError(t, err)
					require.Equal(t, "new", stored[filter].Summary)
					require.True(t, stored[filter].UpdatedAt.Equal(next.UpdatedAt))
					equalOffset := next.Clone()
					equalOffset.UpdatedAt = next.UpdatedAt.In(time.FixedZone("offset", 8*60*60))
					equalOffset.Summary = "ordinary same cutoff"
					outcome, err := ordinary(ctx, key, filter, equalOffset, 0)
					require.NoError(t, err)
					require.Equal(t, util.SummaryWriteStale, outcome)
				})
			}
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

func TestMinimalAsyncSummaryRealRedisBoundedContinuation(t *testing.T) {
	url := minimalSummaryRealRedisURL(t)
	for _, tc := range []struct {
		name     string
		long     bool
		fail     bool
		compete  bool
		twoNodes bool
		tied     bool
	}{
		{name: "raw one call"},
		{name: "same timestamp", long: true, tied: true},
		{name: "two calls without another input", long: true},
		{name: "second call failure preserves checkpoint", long: true, fail: true},
		{name: "concurrent rewrite wins over in-flight continuation", long: true, compete: true},
		{name: "two independent workers", long: true, twoNodes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			t.Cleanup(cancel)
			summaryBudget := 2100
			if tc.twoNodes {
				summaryBudget = 9000
			}
			primaryBudget, oldWords := 400, 600
			if tc.long {
				primaryBudget, oldWords = 1800, 1300
			}
			mainHTTP, summaryHTTP := make(chan []model.Message, 4), make(chan []model.Message, 4)
			reply := make(chan string, 4)
			server := minimalAsyncSummaryStrictHTTP(t, mainHTTP, summaryHTTP, nil, primaryBudget, summaryBudget,
				func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("X-Test-Node") == "B" {
						minimalSummaryReply(w, "checkpoint from B")
						return
					}
					select {
					case result := <-reply:
						if result == "" {
							http.Error(w, `{"error":{"message":"intentional summary failure","type":"invalid_request_error"}}`, http.StatusBadRequest)
							return
						}
						minimalSummaryReply(w, result)
					case <-r.Context().Done():
					}
				})
			t.Cleanup(server.Close)
			prefix := "bounded-summary-" + uuid.NewString()
			svc, err := NewService(WithRedisClientURL(url), WithKeyPrefix(prefix), WithCompatMode(CompatModeNone),
				WithCascadeFullSessionSummary(false),
				WithSummarizer(summary.NewSummarizer(openai.New("gpt-4o", openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL)),
					summary.WithRequestInputTokenBudget(summaryBudget), summary.WithEventThreshold(100))))
			require.NoError(t, err)
			key := session.Key{AppName: "app", UserID: "test-user", SessionID: "test-session"}
			t.Cleanup(func() {
				// Unblock the detached worker if an assertion failed before
				// the test released the simulated summary gateway.
				close(reply)
				cancel()
				svc.asyncWorker.Stop()
				require.NoError(t, svc.DeleteSession(context.Background(), key))
				require.NoError(t, svc.Close())
			})
			sess, err := svc.CreateSession(ctx, key, nil)
			require.NoError(t, err)
			at := time.Now().UTC()
			index := 0
			seed := func(id string) string {
				appendMsg := func(author string, msg model.Message) string {
					e := event.New("seed-"+id, author)
					if tc.tied {
						// Fix the tie order of the Redis sorted set for this transcript.
						index++
						e.ID, e.Timestamp = strconv.Itoa(index), at
					}
					e.FilterKey, e.Branch, e.RequestID = key.AppName, "agent", "seed-"+id
					e.Response = &model.Response{ID: e.ID, Done: true, Object: model.ObjectTypeChatCompletion,
						Choices: []model.Choice{{Message: msg}}}
					require.NoError(t, svc.AppendEvent(ctx, sess, e))
					return e.ID
				}
				appendMsg("user", model.NewUserMessage("old query "+id+": "+strings.Repeat("word ", oldWords)))
				return appendMsg("agent", model.NewAssistantMessage("old answer "+id))
			}
			if tc.tied {
				id := seed("ZERO")
				old := &session.Summary{Summary: "prior checkpoint", UpdatedAt: at,
					Boundary: session.NewSummaryBoundaryWithEventID(key.AppName, at, id)}
				applied, err := svc.hashidxClient.CreateSummary(ctx, key, key.AppName, old, 0)
				require.NoError(t, err)
				require.Equal(t, util.SummaryWriteApplied, applied)
			}
			firstEnd := seed("ONE")
			lastEnd := firstEnd
			if tc.long {
				lastEnd = seed("TWO")
			}
			primary := openai.New("gpt-4o-mini", openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL),
				openai.WithEnableTokenTailoring(true), openai.WithMaxInputTokens(primaryBudget))
			r := runner.NewRunner(key.AppName, llmagent.New("agent", llmagent.WithModel(primary), llmagent.WithInstruction("instructions"),
				llmagent.WithAddSessionSummary(true)), runner.WithSessionService(svc))
			readMain := func(q string) []model.Message {
				t.Helper()
				select {
				case req := <-mainHTTP:
					require.Equal(t, q, req[len(req)-1].Content)
					return req
				case <-ctx.Done():
					t.Fatal("primary request did not reach the server")
					return nil
				}
			}
			run := func(q string) []model.Message {
				t.Helper()
				runBoundedRedisTurn(t, ctx, r, key, q)
				return readMain(q)
			}
			receiveSummary := func() string {
				t.Helper()
				select {
				case messages := <-summaryHTTP:
					require.NotEmpty(t, messages)
					return messages[len(messages)-1].Content
				case <-ctx.Done():
					t.Fatal("expected another async request without new user input")
					return ""
				}
			}
			assertPersisted := func(id, text string) {
				t.Helper()
				require.Eventually(t, func() bool {
					got, err := svc.GetSession(ctx, key)
					if err != nil || got == nil {
						return false
					}
					sum := got.Summaries[key.AppName]
					return sum != nil && sum.Boundary != nil && sum.Boundary.LastEventID == id && sum.Summary == text
				}, 3*time.Second, 10*time.Millisecond)
			}

			first := run("initial")
			firstWire, err := json.Marshal(first)
			require.NoError(t, err)
			if tc.long {
				require.False(t, strings.Contains(string(firstWire), "old query ONE") &&
					strings.Contains(string(firstWire), "old query TWO"), "primary did not crop old history")
			} else {
				require.False(t, strings.Contains(string(firstWire), "old query ONE"))
			}
			firstPrompt := receiveSummary()
			if tc.tied {
				require.Contains(t, firstPrompt, "prior checkpoint")
				require.NotContains(t, firstPrompt, "old query ZERO")
			}
			if tc.twoNodes {
				// A's background call is still blocked. B issues the
				// next primary turn for the same persisted session, then starts
				// its own recovery from the same old checkpoint.
				// This bypasses the existing process-local summary lock,
				// just as a second deployed node would.
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMinimalAsyncSummaryRealRedisNodeB$")
				cmd.Env = append(os.Environ(), "TRPC_TEST_REDIS_SUMMARY_NODE_B="+server.URL, "TRPC_TEST_REDIS_SUMMARY_PREFIX="+prefix)
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "%s", out)
				wire, err := json.Marshal(readMain("request on B"))
				require.NoError(t, err)
				require.NotContains(t, string(wire), "first checkpoint")
				require.NotContains(t, string(wire), "old query TWO")
				other := receiveSummary()
				require.Contains(t, other, "old query ONE")
				require.Contains(t, other, "old query TWO")
				require.Contains(t, other, "initial")
				stored, err := svc.GetSession(ctx, key)
				require.NoError(t, err)
				checkpoint := stored.Summaries[key.AppName]
				require.NotNil(t, checkpoint)
				require.NotNil(t, checkpoint.Boundary)
				require.NotEqual(t, firstEnd, checkpoint.Boundary.LastEventID)
				require.Equal(t, "checkpoint from B", checkpoint.Summary)
				before := run("request before duplicate")
				require.NotEmpty(t, before)
				require.Contains(t, before[0].Content, "checkpoint from B")

				replay := checkpoint.Clone()
				replay.Summary = "late different wording"
				outcome, err := svc.hashidxClient.CreateSummary(ctx, key, key.AppName, replay, 0)
				require.NoError(t, err)
				require.Equal(t, util.SummaryWriteStale, outcome)

				reply <- "checkpoint from A"
				svc.asyncWorker.Stop()
				assertPersisted(checkpoint.Boundary.LastEventID, checkpoint.Summary)
				after := run("request back on A")
				require.NotEmpty(t, after)
				require.Equal(t, before[0], after[0], "summary-bearing prefix changed")
				wire, err = json.Marshal(after)
				require.NoError(t, err)
				require.Contains(t, string(wire), "checkpoint from B")
				require.NotContains(t, string(wire), "checkpoint from A")
				require.NotContains(t, string(wire), "late different wording")
				require.Empty(t, summaryHTTP)
				return
			}

			require.Contains(t, firstPrompt, "old query ONE")
			require.Contains(t, firstPrompt, "old answer ONE")
			require.NotContains(t, firstPrompt, "old query TWO")
			require.NotContains(t, firstPrompt, "middle omitted")
			reply <- "first checkpoint"
			assertPersisted(firstEnd, "first checkpoint")

			if tc.long {
				// No new user input has been injected since the first request.
				secondPrompt := receiveSummary()
				require.Contains(t, secondPrompt, "first checkpoint")
				require.Contains(t, secondPrompt, "old query TWO")
				require.Contains(t, secondPrompt, "old answer TWO")
				require.NotContains(t, secondPrompt, "old query ONE")
			}

			// The second response is still blocked. Read through a fresh real
			// primary request and prove that the first successful checkpoint
			// is visible while the second is not.
			probe := run("probe")
			probeWire, err := json.Marshal(probe)
			require.NoError(t, err)
			require.Contains(t, string(probeWire), "first checkpoint")
			require.NotContains(t, string(probeWire), "second checkpoint")
			require.NotContains(t, string(probeWire), "old query ONE")
			if tc.long {
				require.Contains(t, string(probeWire), "old query TWO")
			}

			wantID, wantText := firstEnd, "first checkpoint"
			if tc.long {
				switch {
				case tc.fail:
					reply <- ""
				case tc.compete:
					// A different worker may advance via the ordinary
					// write path while model call #2 is in flight.
					stored, err := svc.GetSession(ctx, key)
					require.NoError(t, err)
					prior := stored.Summaries[key.AppName].Clone()
					require.NotNil(t, prior)
					prior.Summary = "concurrent checkpoint"
					for _, e := range stored.Events {
						if e.ID == lastEnd {
							prior.UpdatedAt = e.Timestamp.UTC()
							prior.Boundary = session.NewSummaryBoundaryWithEventID(key.AppName, e.Timestamp, e.ID)
						}
					}
					require.Equal(t, lastEnd, prior.Boundary.LastEventID)
					applied, err := svc.hashidxClient.CreateSummary(ctx, key, key.AppName, prior, 0)
					require.NoError(t, err)
					require.Equal(t, util.SummaryWriteApplied, applied)
					reply <- "second checkpoint"
					wantID, wantText = lastEnd, prior.Summary
				default:
					reply <- "second checkpoint"
					wantID, wantText = lastEnd, "second checkpoint"
				}
			}
			svc.asyncWorker.Stop()
			assertPersisted(wantID, wantText)
			require.Empty(t, summaryHTTP, "no extra model calls beyond the job budget")
			if tc.tied {
				wire, err := json.Marshal(run("next request"))
				require.NoError(t, err)
				require.Contains(t, string(wire), "second checkpoint")
				require.NotContains(t, string(wire), "old query TWO")
			}
		})
	}
}

// TestMinimalAsyncSummaryRealRedisNodeB runs one turn and drains its own
// worker before exiting. Its database and fixture are owned by the parent test.
func TestMinimalAsyncSummaryRealRedisNodeB(t *testing.T) {
	base := os.Getenv("TRPC_TEST_REDIS_SUMMARY_NODE_B")
	if base == "" {
		t.Skip("subprocess entry point for the two-node integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	svc, err := NewService(WithRedisClientURL(minimalSummaryRealRedisURL(t)), WithKeyPrefix(os.Getenv("TRPC_TEST_REDIS_SUMMARY_PREFIX")),
		WithCompatMode(CompatModeNone), WithCascadeFullSessionSummary(false),
		WithSummarizer(summary.NewSummarizer(openai.New("gpt-4o", openai.WithAPIKey("mock"), openai.WithBaseURL(base),
			openai.WithHeaders(map[string]string{"X-Test-Node": "B"})),
			summary.WithRequestInputTokenBudget(9000), summary.WithEventThreshold(100))))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, svc.Close()) })
	primary := openai.New("gpt-4o-mini", openai.WithAPIKey("mock"), openai.WithBaseURL(base),
		openai.WithEnableTokenTailoring(true), openai.WithMaxInputTokens(400))
	a := llmagent.New("agent", llmagent.WithModel(primary), llmagent.WithInstruction("instructions"),
		llmagent.WithAddSessionSummary(true))
	key := session.Key{AppName: "app", UserID: "test-user", SessionID: "test-session"}
	runBoundedRedisTurn(t, ctx, runner.NewRunner(key.AppName, a, runner.WithSessionService(svc)), key, "request on B")
	svc.asyncWorker.Stop()
}

func runBoundedRedisTurn(t *testing.T, ctx context.Context, r runner.Runner, key session.Key, q string) {
	t.Helper()
	events, err := r.Run(ctx, key.UserID, key.SessionID, model.NewUserMessage(q))
	require.NoError(t, err)
	for e := range events {
		if e.Response != nil {
			require.Nil(t, e.Response.Error)
		}
	}
}

func minimalAsyncSummaryStrictHTTP(t *testing.T, main, summaries chan []model.Message, release chan struct{}, mainLimit, summaryLimit int, reply ...http.HandlerFunc) *httptest.Server {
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
		if len(reply) > 0 {
			reply[0](w, r)
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		text := "recovery checkpoint"
		if strings.Contains(req.Messages[len(req.Messages)-1].Content, "NEW CHECKPOINT END") {
			text = "recovery checkpoint after B"
		}
		minimalSummaryReply(w, text)
	}))
}

func minimalSummaryReply(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"id":"summary-1","object":"chat.completion","created":1730000000,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, text)
}

func TestMinimalAsyncSummaryRealRedisDefaultBudgetPerJob(t *testing.T) {
	url := minimalSummaryRealRedisURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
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
	svc, err := NewService(WithRedisClientURL(url), WithKeyPrefix("per-job-summary-"+uuid.NewString()), WithCompatMode(CompatModeNone), WithCascadeFullSessionSummary(false),
		WithAsyncSummaryNum(2), WithSummarizer(summary.NewSummarizer(
			openai.New("gpt-4o", openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL)),
			summary.WithEventThreshold(100), summary.WithRequestInputTokenBudget(summaryBudget))))
	require.NoError(t, err)
	t.Cleanup(func() {
		svc.asyncWorker.Stop()
		for _, c := range cases {
			if c.key.SessionID != "" {
				require.NoError(t, svc.DeleteSession(context.Background(), c.key))
			}
		}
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

func TestPreTailoringSingleInvocationMultiToolRedis(t *testing.T) {
	t.Run("confirmed range suppresses duplicates", func(t *testing.T) {
		assertPreTailoringMultiToolRedis(t, false, 2)
	})
	t.Run("failed first job permits next attempt", func(t *testing.T) {
		assertPreTailoringMultiToolRedis(t, true, 2)
	})
}

func TestPreTailoringSingleInvocationPartiallyCommittedRedis(t *testing.T) {
	assertPreTailoringMultiToolRedis(t, false, 4)
}

func assertPreTailoringMultiToolRedis(t *testing.T, retryFirst bool, oldTurns int) {
	t.Helper()
	url := minimalSummaryRealRedisURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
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
	svc, err := NewService(WithRedisClientURL(url), WithKeyPrefix("multi-tool-summary-"+uuid.NewString()), WithCompatMode(CompatModeNone), WithCascadeFullSessionSummary(false), WithSummarizer(summary.NewSummarizer(
		openai.New("gpt-4o", openai.WithAPIKey("mock"), openai.WithBaseURL(server.URL)),
		summary.WithEventThreshold(100), summary.WithRequestInputTokenBudget(summaryBudget))))
	require.NoError(t, err)
	key := session.Key{AppName: "app", UserID: "user", SessionID: "multitool"}
	t.Cleanup(func() {
		svc.asyncWorker.Stop()
		require.NoError(t, svc.DeleteSession(context.Background(), key))
		require.NoError(t, svc.Close())
	})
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

func TestMinimalAsyncSummaryCoveredUserAnchorRecoveryRedis(t *testing.T) {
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
			svc, err := NewService(WithRedisClientURL(minimalSummaryRealRedisURL(t)), WithKeyPrefix("anchor-"+uuid.NewString()), WithCompatMode(CompatModeNone), WithSummarizer(summarizer), hook)
			require.NoError(t, err)
			defer func() { require.NoError(t, svc.Close()) }()
			key := session.Key{AppName: "app", UserID: "user", SessionID: "anchor-case"}
			sess, err := svc.CreateSession(ctx, key, nil)
			require.NoError(t, err)
			defer func() {
				svc.asyncWorker.Stop()
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				require.NoError(t, svc.DeleteSession(cleanupCtx, key))
			}()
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
				runBoundedRedisTurn(t, ctx, r, key, q)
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
