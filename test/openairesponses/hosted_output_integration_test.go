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
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

func TestUnknownOutputSurvivesSessionReopen(t *testing.T) {
	const output = `[
        {"type":"reasoning","id":"rs","encrypted_content":"opaque","summary":[]},
        {"type":"item_reference","id":"msg_saved","vendor":{"revision":2}},
        {"type":"vendor_future_call","status":"vendor_only","execution":"client","call_id":"fake",
         "name":"weather","content":"opaque","arguments":{"id":"SZ"},"extra":{"n":9007199254740993}},
        {"type":"file_search_call","id":"fs","status":"completed","queries":["forecast"],
         "results":[{"text":"sunny","vendor_id":203}]},
        {"type":"code_interpreter_call","id":"ci","status":"failed","outputs":[]},
        {"type":"image_generation_call","id":"ig","status":"completed","result":"AQID"},
        {"type":"web_search_call","status":"completed","name":"weather","arguments":"{}","call_id":"fake"},
        {"type":"message","id":"m","role":"assistant","status":"completed",
         "content":[{"type":"output_text","text":"Sunny","annotations":[{"type":"file_citation","file_id":"file_1","index":0,"filename":"local.txt"}]}]}
    ]`
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			raw := forecastInputAfterSessionReopen(t, output, stream)
			var input []json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &input))
			require.Equal(t, []string{
				"message:user", "reasoning", "item_reference", "vendor_future_call",
				"file_search_call", "code_interpreter_call", "image_generation_call",
				"web_search_call", "message:assistant", "message:user",
			}, inputTypes(inputItems(t, raw)))
			// The runner may prepend its own instructions before the user message.
			var want []json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(output), &want))
			require.GreaterOrEqual(t, len(input), len(want)+2)
			replayed, err := json.Marshal(input[len(input)-1-len(want) : len(input)-1])
			require.NoError(t, err)
			var compact bytes.Buffer
			require.NoError(t, json.Compact(&compact, []byte(output)))
			require.Equal(t, compact.String(), string(replayed))
		})
	}
}

func forecastInputAfterSessionReopen(t *testing.T, output string, stream bool) json.RawMessage {
	t.Helper()
	server, srv := newSearchServer(t, output, messageOutput("next", "done"))
	db := filepath.Join(t.TempDir(), "history.db")
	executions := &searchExecutions{}
	run := func(prompt string) string {
		t.Helper()
		svc := openNativeRoutingSQLite(t, db)
		defer svc.Close()
		a := newSearchAgent(newSearchModel(srv), executions, stream)
		r := runner.NewRunner("hosted", a, runner.WithSessionService(svc))
		defer r.Close()
		events, failures := runSearch(t, r, model.NewUserMessage(prompt))
		require.Empty(t, failures)
		return finalText(events)
	}
	require.Equal(t, "Sunny", run("Read the forecast"))
	require.Len(t, server.requests(), 1)
	require.Equal(t, "done", run("Summarize it"))
	require.Empty(t, executions.executed())
	requests := server.requests()
	require.Len(t, requests, 2)
	return requests[1]["input"]
}

func TestOptionalOutputMetadataSurvivesSessionReopen(t *testing.T) {
	const records = `[
		{"type":"reasoning","status":"in_progress","summary":[{"type":"summary_text","text":"summary"}],"encrypted_content":"opaque"},
		{"type":"tool_search_call","execution":"server","status":"failed","arguments":{}},
		{"type":"tool_search_output","execution":"server","status":"failed","tools":[{"type":"function","name":"eta"}]},`
	const message = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Sunny"}]}`
	const output = records + message + "]"
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			raw := forecastInputAfterSessionReopen(t, output, stream)
			require.Equal(t, []string{
				"message:user", "reasoning", "tool_search_call", "tool_search_output", "message:assistant", "message:user",
			}, inputTypes(inputItems(t, raw)))
			var input []json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &input))
			replayed, err := json.Marshal(input[len(input)-5 : len(input)-1])
			require.NoError(t, err)
			want := output
			if stream {
				// Only streamed done messages acquire the implied completion status.
				want = records + `{"status":"completed",` + message[1:] + "]"
			}
			require.JSONEq(t, want, string(replayed))
		})
	}
}

func TestUnknownOutputAlongsideLocalCall(t *testing.T) {
	const vendor = `{"type":"vendor_lookup_call","status":"awaiting_provider","call_id":"c","name":"weather","arguments":"{}","result":{"ok":true}}`
	const local = `{"type":"function_call","call_id":"c","name":"weather","arguments":"{\"id\":\"SZ\"}"}`
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			server, srv := newSearchServer(t, "["+vendor+","+local+"]", messageOutput("answer", "done"))
			m := newSearchModel(srv)
			executions := &searchExecutions{}
			r := runner.NewRunner("mixed", newSearchAgent(m, executions, stream))
			defer r.Close()
			events, failures := runSearch(t, r, model.NewUserMessage("Check both sources"))
			require.Empty(t, failures)
			require.Equal(t, "done", finalText(events))
			require.Equal(t, []string{"weather"}, executions.executed())
			requests := server.requests()
			require.Len(t, requests, 2)
			require.NotContains(t, string(requests[0]["tools"]), "vendor_lookup_call")
			items := conversationItems(t, requests[1]["input"])
			require.Equal(t, []string{"message:user", "vendor_lookup_call", "function_call", "function_call_output"}, inputTypes(items))
			require.Equal(t, "c", items[3].CallID)
			require.Contains(t, string(requests[1]["input"]), vendor)
		})
	}
}

func TestRunnerDisablesReplayedToolsOnFinalCall(t *testing.T) {
	const tools = `[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}]`
	const call = `{"type":"function_call","call_id":"c","name":"weather","arguments":"{\"id\":\"SZ\"}"}`
	for _, tc := range []struct{ name, item string }{
		{"additional", `{"type":"additional_tools","role":"developer","tools":` + tools + `}`},
		{"add", `{"type":"configuration_update","tools":{"add":` + tools + `}}`},
		{"replace", `{"type":"configuration_update","tools":{"replace":` + tools + `}}`},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				server, srv := newSearchServer(t, "["+tc.item+","+call+"]", messageOutput("answer", "done"))
				m := newSearchModel(srv, responses.WithExtraFields(map[string]any{
					"tool_choice": "required", "parallel_tool_calls": true,
				}))
				executions := &searchExecutions{}
				a := newSearchAgent(m, executions, stream, llmagent.WithMaxLLMCalls(2),
					llmagent.WithLLMCallLimitFinalization("Finish now"))
				r := runner.NewRunner("replay", a)
				defer r.Close()
				events, failures := runSearch(t, r, model.NewUserMessage("Check the forecast"))
				require.Empty(t, failures)
				require.Equal(t, "done", finalText(events))
				require.Equal(t, []string{"weather"}, executions.executed())
				requests := server.requests()
				require.Len(t, requests, 2)
				require.JSONEq(t, `"required"`, string(requests[0]["tool_choice"]))
				final := requests[1]
				require.Contains(t, string(final["input"]), tc.item)
				require.Contains(t, string(final["input"]), "Finish now")
				require.NotContains(t, final, "tools")
				require.NotContains(t, final, "parallel_tool_calls")
				require.JSONEq(t, `"none"`, string(final["tool_choice"]))
			})
		}
	}
}

func TestInvalidFunctionCallPreventsPartialDispatch(t *testing.T) {
	const valid = `{"type":"function_call","call_id":"c","name":"weather","arguments":"{\"id\":\"SZ\"}"}`
	const vendor = `{"type":"vendor_action","name":"confirm","status":"completed"}`
	// Use a blank string so the call reaches validation even if the stream skips missing IDs.
	const invalid = `{"type":"function_call","call_id":"","name":"weather","arguments":"{}"}`
	const mixed = `[` + valid + `,` + vendor + `,` + invalid + `]`
	check := func(t *testing.T, srv *httptest.Server, stream bool) {
		t.Helper()
		executions := &searchExecutions{}
		r := runner.NewRunner("unrecognized", newSearchAgent(newSearchModel(srv), executions, stream))
		defer r.Close()
		_, failures := runSearch(t, r, model.NewUserMessage("Check the forecast"))
		require.Empty(t, executions.executed(), "an invalid batch must not execute even its first valid call")
		require.Len(t, failures, 1)
		require.Contains(t, failures[0], `empty call_id`)
	}
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			server, srv := newSearchServer(t, mixed)
			check(t, srv, stream)
			require.Len(t, server.requests(), 1)
		})
	}
	t.Run("staged stream", func(t *testing.T) {
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if requests.Add(1) != 1 {
				http.Error(w, "unexpected model request", http.StatusBadRequest)
				return
			}
			// The first done event must not trigger execution before the whole batch is validated.
			writeSSE(w,
				`{"type":"response.created","response":{"id":"r","status":"in_progress"}}`,
				`{"type":"response.output_item.done","output_index":0,"item":`+valid+`}`,
				`{"type":"response.output_item.done","output_index":1,"item":`+vendor+`}`,
				`{"type":"response.output_item.done","output_index":2,"item":`+invalid+`}`,
				`{"type":"response.completed","response":{"id":"r","status":"completed","output":`+mixed+`}}`)
		}))
		defer srv.Close()
		check(t, srv, true)
		require.EqualValues(t, 1, requests.Load())
	})
}
