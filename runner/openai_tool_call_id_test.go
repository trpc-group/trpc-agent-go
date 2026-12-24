//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package runner_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func TestRunner_OpenAIMissingToolCallIDs(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			type history struct{ calls, results []string }
			var mu sync.Mutex
			var requests []history
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Stream   bool `json:"stream"`
					Messages []struct {
						Role  string `json:"role"`
						Calls []struct {
							ID string `json:"id"`
						} `json:"tool_calls"`
						ResultID string `json:"tool_call_id"`
					} `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Stream != stream {
					http.Error(w, "invalid chat request", http.StatusBadRequest)
					return
				}
				var h history
				for _, msg := range req.Messages {
					switch msg.Role {
					case "assistant":
						for _, call := range msg.Calls {
							h.calls = append(h.calls, call.ID)
						}
					case "tool":
						h.results = append(h.results, msg.ResultID)
					}
				}
				// Some gateways reject long IDs when the next request replays a tool round.
				for _, id := range append(h.calls, h.results...) {
					if len(id) > 40 {
						http.Error(w, "tool call ID exceeds 40 characters", http.StatusBadRequest)
						return
					}
				}
				mu.Lock()
				requests = append(requests, h)
				turn := len(requests)
				mu.Unlock()
				writeLookupCompletion(w, stream, turn)
			}))
			defer server.Close()

			// Leave the toolcallid plugin disabled so the adapter's IDs reach the tool.
			var executed []string
			lookup := function.NewFunctionTool(func(ctx context.Context, _ struct{}) (string, error) {
				id, _ := tool.ToolCallIDFromContext(ctx)
				executed = append(executed, id)
				return "found", nil
			}, function.WithName("lookup"), function.WithDescription("Look up a value."))
			m := openai.New("test", openai.WithBaseURL(server.URL), openai.WithAPIKey("test-key"))
			ag := llmagent.New("assistant",
				llmagent.WithModel(m),
				llmagent.WithTools([]tool.Tool{lookup}),
				llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}),
				llmagent.WithMaxLLMCalls(3),
			)
			sessions := inmemory.NewSessionService()
			defer sessions.Close()
			run := runner.NewRunner("app", ag, runner.WithSessionService(sessions))
			defer run.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			events, err := run.Run(ctx, "user", "session", model.NewUserMessage("Look up twice."))
			require.NoError(t, err)
			var emitted history
			for e := range events {
				if e.Response == nil {
					continue
				}
				require.Nil(t, e.Error, "model error: %+v", e.Error)
				if e.IsPartial {
					continue
				}
				emitted.calls = append(emitted.calls, e.GetToolCallIDs()...)
				emitted.results = append(emitted.results, e.GetToolResultIDs()...)
			}
			require.NoError(t, ctx.Err())
			require.Len(t, executed, 2)
			require.NotEmpty(t, executed[0])
			require.NotEmpty(t, executed[1])
			require.NotEqual(t, executed[0], executed[1])
			want := history{calls: executed, results: executed}
			require.Equal(t, want, emitted)

			saved, err := sessions.GetSession(ctx, session.Key{AppName: "app", UserID: "user", SessionID: "session"})
			require.NoError(t, err)
			require.NotNil(t, saved)
			var stored history
			for _, e := range saved.GetEvents() {
				stored.calls = append(stored.calls, e.GetToolCallIDs()...)
				stored.results = append(stored.results, e.GetToolResultIDs()...)
			}
			require.Equal(t, want, stored)

			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, []history{
				{},
				{calls: executed[:1], results: executed[:1]},
				want,
			}, requests)
		})
	}
}

// Both calls occupy slot zero. The first omits the ID and the second sends an empty ID.
func writeLookupCompletion(w http.ResponseWriter, stream bool, turn int) {
	message, reason := `{"role":"assistant","content":"done"}`, "stop"
	if turn <= 2 {
		fields := ""
		if stream {
			fields = `"index":0,`
		}
		if turn == 2 {
			fields += `"id":"",`
		}
		message = fmt.Sprintf(`{"role":"assistant","tool_calls":[{%s"type":"function","function":{"name":"lookup","arguments":"{}"}}]}`, fields)
		reason = "tool_calls"
	}
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		const chunk = `data: {"id":"chat","object":"chat.completion.chunk","choices":[{"index":0,"delta":%s,"finish_reason":%s}]}` + "\n\n"
		fmt.Fprintf(w, chunk, message, "null")
		fmt.Fprintf(w, chunk, "{}", strconv.Quote(reason))
		fmt.Fprint(w, "data: [DONE]\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"id":"chat","object":"chat.completion","choices":[{"index":0,"message":%s,"finish_reason":%q}]}`, message, reason)
}
