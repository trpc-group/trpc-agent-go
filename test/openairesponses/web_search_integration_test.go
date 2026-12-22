//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package openairesponses_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
)

func TestRunnerWebSearchSurvivesSQLiteReopen(t *testing.T) {
	// A completed response can carry a search status that still says "searching".
	const output = `[
		{"type":"reasoning","id":"rs","encrypted_content":"opaque","summary":[]},
		{"type":"web_search_call","id":"ws_pending","status":"searching"},
		{"type":"web_search_call","id":"ws","status":"completed","action":{"type":"search",
			"query":"Go releases","sources":[{"type":"url","url":"https://go.dev/doc/devel/release"}]}},
		{"type":"message","id":"msg","role":"assistant","status":"completed","content":[
			{"type":"output_text","text":"Release notes","annotations":[{"type":"url_citation",
				"start_index":0,"end_index":13,"url":"https://go.dev/doc/devel/release","title":"Go releases"}]}]}
	]`
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			server, srv := newSearchServer(t, output, messageOutput("next", "done"))
			path := filepath.Join(t.TempDir(), "web.db")
			run := func(m model.Model, prompt string) []*event.Event {
				t.Helper()
				svc := openNativeRoutingSQLite(t, path)
				defer svc.Close()
				a := llmagent.New("web", llmagent.WithModel(m),
					llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}))
				r := runner.NewRunner("web", a, runner.WithSessionService(svc))
				defer r.Close()
				events, failures := runSearch(t, r, model.NewUserMessage(prompt))
				require.Empty(t, failures)
				return events
			}
			web := newSearchModel(srv, responses.WithHostedTools(responses.WebSearch{}),
				responses.WithExtraFields(map[string]any{"include": []string{"web_search_call.action.sources"}}))
			events := run(web, "Find the Go release notes")
			require.Equal(t, "Release notes", finalText(events))
			var payload json.RawMessage
			for _, evt := range events {
				if evt.Response == nil || len(evt.Choices) == 0 {
					continue
				}
				msg := evt.Choices[0].Message
				require.Empty(t, msg.ToolCalls)
				if msg.ProviderData != nil {
					payload = msg.ProviderData.Payload
				}
			}
			require.JSONEq(t, output, string(payload))
			require.Len(t, server.requests(), 1, "a hosted search needs no local tool round")

			// A later run can use the original search history without enabling new searches.
			events = run(newSearchModel(srv), "Summarize the answer")
			require.Equal(t, "done", finalText(events))
			requests := server.requests()
			require.Len(t, requests, 2)
			require.JSONEq(t, `[{"type":"web_search"}]`, string(requests[0]["tools"]))
			require.JSONEq(t, `["reasoning.encrypted_content","web_search_call.action.sources"]`, string(requests[0]["include"]))
			require.NotContains(t, requests[1], "tools")
			var items []json.RawMessage
			require.NoError(t, json.Unmarshal(requests[1]["input"], &items))
			require.Equal(t, []string{
				"message:user", "reasoning", "web_search_call", "web_search_call", "message:assistant", "message:user",
			}, inputTypes(inputItems(t, requests[1]["input"])))
			// The runner may prepend instructions before the first user message.
			var original []json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(output), &original))
			require.GreaterOrEqual(t, len(items), len(original)+2)
			lastUser := len(items) - 1
			replayed, err := json.Marshal(items[lastUser-len(original) : lastUser])
			require.NoError(t, err)
			require.JSONEq(t, output, string(replayed))
		})
	}
}

func TestRunnerWebSearchSummaryDisablesToolCalls(t *testing.T) {
	for _, fork := range []bool{true, false} {
		t.Run(fmt.Sprintf("cacheSafeFork=%v", fork), func(t *testing.T) {
			server, srv := newSearchServer(t, messageOutput("answer", "Forecast"), messageOutput("summary", "Brief"))
			force := map[string]any{"tool_choice": map[string]any{"type": "web_search"}}
			opts := []responses.Option{responses.WithHostedTools(responses.WebSearch{})}
			var agentOpts []llmagent.Option
			if fork {
				// Only the main request forces a search. The fork inherits its extra fields.
				callbacks := model.NewCallbacks().RegisterBeforeModel(func(_ context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
					args.Request.ExtraFields = force
					return nil, nil
				})
				agentOpts = append(agentOpts, llmagent.WithModelCallbacks(callbacks))
			} else {
				// A standalone summary still shares the model's default choice.
				opts = append(opts, responses.WithExtraFields(force))
			}
			m := newSearchModel(srv, opts...)
			done := make(chan string, 1)
			summarizer := summary.NewSummarizer(m,
				summary.WithCacheSafeForking(fork),
				summary.WithPostSummaryHook(func(in *summary.PostSummaryHookContext) error {
					done <- in.Summary
					return nil
				}))
			svc := inmemory.NewSessionService(inmemory.WithSummarizer(summarizer),
				inmemory.WithCascadeFullSessionSummary(false))
			defer svc.Close()
			a := newSearchAgent(m, &searchExecutions{}, false, agentOpts...)
			r := runner.NewRunner("search", a, runner.WithSessionService(svc))
			defer r.Close()
			events, failures := runSearch(t, r, model.NewUserMessage("Check the forecast"))
			require.Empty(t, failures)
			require.Equal(t, "Forecast", finalText(events))
			select {
			case text := <-done:
				require.Equal(t, "Brief", text)
			case <-time.After(5 * time.Second):
				t.Fatal("automatic summary did not complete")
			}

			requests := server.requests()
			require.Len(t, requests, 2)
			require.JSONEq(t, `{"type":"web_search"}`, string(requests[0]["tool_choice"]))
			require.Contains(t, toolSummary(t, requests[0]["tools"]), "function:weather")
			require.Contains(t, toolSummary(t, requests[0]["tools"]), "web_search")
			if fork {
				require.JSONEq(t, string(requests[0]["tools"]), string(requests[1]["tools"]))
			} else {
				require.JSONEq(t, `[{"type":"web_search"}]`, string(requests[1]["tools"]))
			}
			require.JSONEq(t, `"none"`, string(requests[1]["tool_choice"]))
		})
	}
}

func TestRunnerWebSearchWithLocalCallAndToolFreeFinalization(t *testing.T) {
	const mixed = `[
		{"type":"web_search_call","id":"ws","status":"completed","action":{"type":"search","query":"weather"}},
		{"type":"function_call","id":"fc","status":"completed","call_id":"c","name":"weather","arguments":"{\"id\":\"SZ\"}"}
	]`
	server, srv := newSearchServer(t, mixed, messageOutput("done", "answer"))
	m := newSearchModel(srv, responses.WithHostedTools(responses.WebSearch{}),
		responses.WithExtraFields(map[string]any{"tool_choice": "required", "parallel_tool_calls": false}))
	executions := &searchExecutions{}
	a := newSearchAgent(m, executions, false,
		llmagent.WithMaxToolIterations(1), llmagent.WithToolIterationLimitFinalization(""))
	r := runner.NewRunner("search", a)
	defer r.Close()
	events, failures := runSearch(t, r, model.NewUserMessage("Compare forecasts"))
	require.Empty(t, failures)
	require.Equal(t, "answer", finalText(events))
	require.Equal(t, []string{"weather"}, executions.executed())
	requests := server.requests()
	require.Len(t, requests, 2)
	require.Contains(t, toolSummary(t, requests[0]["tools"]), "web_search")
	require.JSONEq(t, `"required"`, string(requests[0]["tool_choice"]))
	require.JSONEq(t, `false`, string(requests[0]["parallel_tool_calls"]))
	require.NotContains(t, requests[1], "tools")
	require.NotContains(t, requests[1], "tool_choice")
	require.NotContains(t, requests[1], "parallel_tool_calls")
	require.Equal(t, []string{"message:user", "web_search_call", "function_call", "function_call_output", "message:user"},
		inputTypes(inputItems(t, requests[1]["input"])))
}
