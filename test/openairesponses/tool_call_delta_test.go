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
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/translator"
)

func TestRunnerStreamsToolArgumentsBeforeExecution(t *testing.T) {
	var requests atomic.Int32
	var calls searchExecutions
	nextInput := make(chan json.RawMessage, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := mustReadJSONBody(t, r)
		switch requests.Add(1) {
		case 1:
			writeSSE(w,
				`{"type":"response.created","response":{"id":"r1"}}`,
				`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","namespace":"crm","name":"lookup"}}`,
				`{"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"fc_b","call_id":"call_b","namespace":"billing","name":"lookup"}}`,
				`{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_a","delta":"{\"id\":"}`,
				`{"type":"response.function_call_arguments.delta","output_index":2,"item_id":"fc_b","delta":"{"}`,
				`{"type":"response.function_call_arguments.delta","output_index":2,"item_id":"fc_b","delta":"\"id\":"}`,
			)
			// Wait until the consumer sees both B fragments before completing B.
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			writeSSE(w,
				`{"type":"response.output_item.done","output_index":2,"item":{"type":"function_call","id":"fc_b","call_id":"call_b","namespace":"billing","name":"lookup","arguments":"{\"id\":\"42\"}"}}`,
				`{"type":"response.completed","response":{"id":"r1","status":"completed","output":[]}}`,
			)
		case 2:
			nextInput <- body["input"]
			writeCompletedStream(w, `{"id":"r2","status":"completed","output":`+messageOutput("answer", "done")+`}`)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	m := newSearchModel(srv, responses.WithHostedToolSearch(), responses.WithShowToolCallDelta(true))
	r := runner.NewRunner("native", newSearchAgent(m, &calls, true))
	defer r.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tr, err := translator.New(ctx, "thread", "run", translator.WithToolCallDeltaStreamingEnabled(true))
	require.NoError(t, err)
	ch, err := r.Run(ctx, "user", "session", model.NewUserMessage("Find invoice 42"))
	require.NoError(t, err)
	var starts []string
	args := map[string][]string{}
	for evt := range ch {
		if evt.Response == nil {
			continue
		}
		require.Nil(t, evt.Error)
		events, err := tr.Translate(ctx, evt)
		require.NoError(t, err)
		for _, msg := range events {
			switch e := msg.(type) {
			case *aguievents.ToolCallStartEvent:
				starts = append(starts, e.ToolCallID+":"+e.ToolCallName)
			case *aguievents.ToolCallArgsEvent:
				args[e.ToolCallID] = append(args[e.ToolCallID], e.Delta)
				if e.ToolCallID == "call_b" && len(args["call_b"]) == 2 {
					require.True(t, evt.IsPartial)
					require.Empty(t, calls.executed())
					close(release)
				}
			}
		}
	}
	require.NoError(t, ctx.Err())
	require.Equal(t, []string{"call_a:crm_lookup", "call_b:billing_lookup"}, starts)
	// B is now the first completed call. Its missing suffix must not go to A.
	require.Equal(t, []string{`{"id":`}, args["call_a"])
	require.Equal(t, []string{`{`, `"id":`, `"42"}`}, args["call_b"])
	require.Equal(t, []string{"billing.lookup"}, calls.executed())
	require.EqualValues(t, 2, requests.Load())
	history := conversationItems(t, <-nextInput)
	require.Equal(t, []string{"message:user", "function_call", "function_call_output"}, inputTypes(history))
	require.Equal(t, "call_b", history[1].CallID)
	require.Equal(t, "call_b", history[2].CallID)
	require.Contains(t, string(history[2].Output), "billing.lookup:42")
}
