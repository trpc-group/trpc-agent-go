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
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

func TestHostedOutputSurvivesSessionReopen(t *testing.T) {
	const output = `[
        {"type":"reasoning","id":"rs","encrypted_content":"opaque","summary":[]},
        {"type":"file_search_call","id":"fs","status":"completed","queries":["forecast"],
         "results":[{"text":"sunny","vendor_id":9007199254740993}]},
        {"type":"code_interpreter_call","id":"ci","status":"failed","outputs":[]},
        {"type":"image_generation_call","id":"ig","status":"completed","result":"AQID"},
        {"type":"web_search_call","status":"completed","name":"weather","arguments":"{}","call_id":"fake"},
        {"type":"message","id":"m","role":"assistant","status":"completed",
         "content":[{"type":"output_text","text":"Sunny","annotations":[{"type":"file_citation","file_id":"file_1","index":0,"filename":"local.txt"}]}]}
    ]`
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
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
			var input []json.RawMessage
			require.NoError(t, json.Unmarshal(requests[1]["input"], &input))
			require.Equal(t, []string{"message:user", "reasoning", "file_search_call", "code_interpreter_call",
				"image_generation_call", "web_search_call", "message:assistant", "message:user"}, inputTypes(inputItems(t, requests[1]["input"])))
			// The runner may prepend its own instructions before the user message.
			require.GreaterOrEqual(t, len(input), 8)
			replayed, err := json.Marshal(input[len(input)-7 : len(input)-1])
			require.NoError(t, err)
			require.JSONEq(t, output, string(replayed))
			require.Contains(t, string(replayed), "9007199254740993")
		})
	}
}

func TestReplayOnlyExtensionAlongsideLocalCall(t *testing.T) {
	const vendor = `{"type":"vendor_lookup_call","status":"completed","call_id":"v","name":"weather","arguments":"{}","result":{"ok":true}}`
	const local = `{"type":"function_call","call_id":"c","name":"weather","arguments":"{\"id\":\"SZ\"}"}`
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			server, srv := newSearchServer(t, "["+vendor+","+local+"]", messageOutput("answer", "done"))
			m := newSearchModel(srv, responses.WithReplayOnlyOutputTypes("vendor_lookup_call"))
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

func TestUnsupportedOutputPreventsPartialDispatch(t *testing.T) {
	const mixed = `[
        {"type":"function_call","call_id":"c","name":"weather","arguments":"{\"id\":\"SZ\"}"},
        {"type":"vendor_action","name":"confirm","status":"completed"}
    ]`
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			server, srv := newSearchServer(t, mixed)
			m := newSearchModel(srv, responses.WithReplayOnlyOutputTypes("vendor_lookup_call"))
			executions := &searchExecutions{}
			r := runner.NewRunner("unrecognized", newSearchAgent(m, executions, stream))
			defer r.Close()
			_, failures := runSearch(t, r, model.NewUserMessage("Check the forecast"))
			require.Len(t, failures, 1)
			require.Contains(t, failures[0], `unsupported native item type "vendor_action"`)
			require.Empty(t, executions.executed())
			require.Len(t, server.requests(), 1)
		})
	}
}
