//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package e2e

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/gemini"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/sqlite"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

const (
	geminiMissingID  = `{"functionCall":{"name":"lookup","args":{"order":"A"}}}`
	geminiEmptyID    = `{"functionCall":{"id":"","name":"lookup","args":{"order":"C"}}}`
	geminiSuppliedID = `{"functionCall":{"id":"gemini_call_1","name":"lookup","args":{"order":"D"}}}`
	geminiDone       = `{"text":"done"}`
)

func TestRunnerGeminiToolCallIDs(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			f := newGeminiLookup(t, stream, filepath.Join(t.TempDir(), "session.db"),
				geminiMissingID, geminiEmptyID, geminiSuppliedID, geminiDone)
			emitted := f.run(t, model.NewUserMessage("Look up three orders."))
			require.Len(t, f.executed, 3)
			for _, id := range f.executed[:2] {
				require.True(t, strings.HasPrefix(id, "gemini_call_"))
				require.Len(t, id, 38)
			}
			require.NotEqual(t, f.executed[0], f.executed[1])
			require.Equal(t, "gemini_call_1", f.executed[2])
			want := geminiToolIDs{calls: f.executed, results: f.executed}
			require.Equal(t, want, emitted)
			require.Equal(t, want, f.stored(t))

			orders := []string{"A", "C", "D"}
			requests := f.snapshot()
			require.Len(t, requests, 4)
			for i, request := range requests {
				request.requireReplay(t, f.executed[:i], orders[:i])
			}
		})
	}
}

func TestRunnerGeminiToolCallIDsAfterRestart(t *testing.T) {
	const dbEnv = "TRPC_GEMINI_TEST_SESSION_DB"
	const orderEnv = "TRPC_GEMINI_TEST_ORDER"
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			path := os.Getenv(dbEnv)
			if path == "" {
				// Each lookup must be the first call in a fresh process to reproduce
				// the collision even when other tests have already issued calls.
				path = filepath.Join(t.TempDir(), "session.db")
				pattern := "^" + strings.ReplaceAll(t.Name(), "/", "$/^") + "$"
				for _, order := range []string{"A", "C"} {
					cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run="+pattern)
					cmd.Env = append(os.Environ(), dbEnv+"="+path, orderEnv+"="+order)
					out, err := cmd.CombinedOutput()
					require.NoError(t, err, "order %s: %s", order, out)
				}
				return
			}

			external := agent.WithToolExecutionFilter(tool.NewExcludeToolNamesFilter("lookup"))
			if os.Getenv(orderEnv) == "A" {
				f := newGeminiLookup(t, stream, path, geminiMissingID)
				first := f.run(t, model.NewUserMessage("Look up A."), external)
				require.Len(t, first.calls, 1)
				require.Empty(t, first.results)
				require.Empty(t, f.executed)
				require.Equal(t, first, f.stored(t))
				return
			}

			f := newGeminiLookup(t, stream, path, geminiEmptyID, geminiDone, geminiDone, geminiDone)
			first := f.stored(t)
			require.Len(t, first.calls, 1)
			second := f.run(t, model.NewUserMessage("Look up C."), external)
			require.Len(t, second.calls, 1)
			// A's late result used to be assigned to the newer call for C.
			f.run(t, model.NewToolMessage(first.calls[0], "lookup", `{"order":"A"}`), external)
			f.run(t, model.NewToolMessage(second.calls[0], "lookup", `{"order":"C"}`), external)
			f.run(t, model.NewUserMessage("Show both orders."), external)
			require.Empty(t, f.executed)
			ids := []string{first.calls[0], second.calls[0]}
			requests := f.snapshot()
			require.Len(t, requests, 4)
			requests[3].requireReplay(t, ids, []string{"A", "C"})
			require.NotEqual(t, ids[0], ids[1])
			require.Equal(t, geminiToolIDs{calls: ids, results: ids}, f.stored(t))
		})
	}
}

type geminiToolIDs struct{ calls, results []string }

type geminiLookup struct {
	runner   runner.Runner
	sessions *sqlite.Service
	executed []string
	mu       sync.Mutex
	requests []geminiLookupRequest
}

func newGeminiLookup(t *testing.T, stream bool, path string, replies ...string) *geminiLookup {
	t.Helper()
	f := &geminiLookup{}
	method := "generateContent"
	if stream {
		method = "streamGenerateContent"
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1beta/models/gemini-test:"+method {
			http.NotFound(w, r)
			return
		}
		var request geminiLookupRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		index := len(f.requests)
		f.requests = append(f.requests, request)
		f.mu.Unlock()
		if index >= len(replies) {
			http.Error(w, "unexpected Gemini request", http.StatusBadRequest)
			return
		}
		const reply = `{"candidates":[{"content":{"role":"model","parts":[%s]},"finishReason":"STOP"}]}`
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: "+reply+"\n\n", replies[index])
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, reply, replies[index])
	}))
	t.Cleanup(server.Close)
	m, err := gemini.New(t.Context(), "gemini-test", gemini.WithGeminiClientConfig(&genai.ClientConfig{
		APIKey: "test", Backend: genai.BackendGeminiAPI,
		HTTPOptions: genai.HTTPOptions{BaseURL: server.URL, APIVersion: "v1beta"},
	}))
	require.NoError(t, err)
	type lookupArgs struct {
		Order string `json:"order"`
	}
	lookup := function.NewFunctionTool(func(ctx context.Context, args lookupArgs) (lookupArgs, error) {
		id, _ := tool.ToolCallIDFromContext(ctx)
		f.executed = append(f.executed, id)
		return args, nil
	}, function.WithName("lookup"), function.WithDescription("Look up an order."))
	ag := llmagent.New("assistant", llmagent.WithModel(m), llmagent.WithTools([]tool.Tool{lookup}),
		llmagent.WithGenerationConfig(model.GenerationConfig{Stream: stream}),
		llmagent.WithMaxLLMCalls(len(replies)))
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	f.sessions, err = sqlite.NewService(db, sqlite.WithEnableAsyncPersist(false))
	require.NoError(t, err)
	closeSessionService(t, f.sessions)
	f.runner = runner.NewRunner("app", ag, runner.WithSessionService(f.sessions))
	t.Cleanup(func() { require.NoError(t, f.runner.Close()) })
	return f
}

func (f *geminiLookup) snapshot() []geminiLookupRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]geminiLookupRequest(nil), f.requests...)
}

func (f *geminiLookup) run(t *testing.T, msg model.Message, opts ...agent.RunOption) geminiToolIDs {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	events, err := f.runner.Run(ctx, "user", "session", msg, opts...)
	require.NoError(t, err)
	var ids geminiToolIDs
	for e := range events {
		if e.Response == nil {
			continue
		}
		require.Nil(t, e.Error, "runner error: %+v", e.Error)
		if !e.IsPartial {
			ids.calls = append(ids.calls, e.GetToolCallIDs()...)
			ids.results = append(ids.results, e.GetToolResultIDs()...)
		}
	}
	require.NoError(t, ctx.Err())
	return ids
}

func (f *geminiLookup) stored(t *testing.T) geminiToolIDs {
	t.Helper()
	s := getSession(t, t.Context(), f.sessions, session.Key{AppName: "app", UserID: "user", SessionID: "session"})
	var ids geminiToolIDs
	for _, e := range s.GetEvents() {
		ids.calls = append(ids.calls, e.GetToolCallIDs()...)
		ids.results = append(ids.results, e.GetToolResultIDs()...)
	}
	return ids
}

type geminiLookupRequest struct {
	Contents []struct {
		Parts []geminiLookupPart `json:"parts"`
	} `json:"contents"`
}

type geminiLookupPart struct {
	Call   *genai.FunctionCall     `json:"functionCall"`
	Result *genai.FunctionResponse `json:"functionResponse"`
}

func (r geminiLookupRequest) requireReplay(t *testing.T, ids, orders []string) {
	t.Helper()
	var parts []geminiLookupPart
	for _, content := range r.Contents {
		for _, p := range content.Parts {
			if p.Call != nil || p.Result != nil {
				parts = append(parts, p)
			}
		}
	}
	require.Len(t, parts, 2*len(orders))
	for i, order := range orders {
		call, result := parts[2*i].Call, parts[2*i+1].Result
		require.NotNil(t, call)
		require.NotNil(t, result)
		require.Equal(t, ids[i], call.ID)
		require.Equal(t, "lookup", call.Name)
		require.Equal(t, call.Name, result.Name)
		require.Equal(t, order, call.Args["order"])
		require.Equal(t, order, result.Response["order"], "wrong result for order %s", order)
	}
}
