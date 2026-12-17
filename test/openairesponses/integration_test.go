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
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/failover"
	"trpc.group/trpc-go/trpc-agent-go/model/hedge"
	responses "trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/session/sqlite"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

const nativeToolOutput = `[
	{"type":"reasoning","id":"rs_tool","summary":[],"encrypted_content":"opaque-tool-state"},
	{"type":"message","id":"msg_progress","status":"completed","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"calculating"}]},
	{"type":"function_call","id":"fc_tool","call_id":"call_tool","name":"calculator","arguments":"{\"a\":1}"}
]`

func integrationCalculator(calls *atomic.Int32) tool.Tool {
	return function.NewFunctionTool(func(_ context.Context, input struct {
		A int `json:"a"`
	}) (int, error) {
		calls.Add(1)
		return input.A + 1, nil
	}, function.WithName("calculator"))
}

func runIntegration(t *testing.T, r runner.Runner, ctx context.Context, text string) []*event.Event {
	t.Helper()
	ch, err := r.Run(ctx, "user", "session", model.NewUserMessage(text))
	require.NoError(t, err)
	var events []*event.Event
	for evt := range ch {
		events = append(events, evt)
	}
	require.NoError(t, ctx.Err(), "the runner must stop without exhausting the test deadline")
	return events
}

func TestRunnerNativeToolLoopSurvivesSQLiteReopen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	requests := make(chan map[string]json.RawMessage, 4)
	var httpCalls, toolCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- mustReadJSONBody(t, r)
		w.Header().Set("Content-Type", "application/json")
		call := httpCalls.Add(1)
		if call == 1 {
			_, _ = io.WriteString(w, `{"id":"resp_tool","status":"completed","output":`+nativeToolOutput+`}`)
			return
		}
		if call > 3 {
			http.Error(w, "unexpected extra model call", http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":"resp_%d","status":"completed","output":[{"type":"message","id":"msg_answer_%d","status":"completed","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"2"}]}]}`, call, call)
	}))
	defer srv.Close()
	m := responses.New("gpt-5", responses.WithAPIKey("test"), responses.WithBaseURL(srv.URL))
	a := llmagent.New("native", llmagent.WithModel(m), llmagent.WithTools([]tool.Tool{integrationCalculator(&toolCalls)}))
	path := filepath.Join(t.TempDir(), "runner.db")
	openService := func() *sqlite.Service {
		db, err := sql.Open("sqlite3", path)
		require.NoError(t, err)
		svc, err := sqlite.NewService(db)
		require.NoError(t, err)
		return svc
	}
	svc := openService()
	t.Cleanup(func() { _ = svc.Close() })
	r := runner.NewRunner("native", a, runner.WithSessionService(svc))
	for _, evt := range runIntegration(t, r, ctx, "add one") {
		require.Nil(t, evt.Error)
	}
	require.EqualValues(t, 1, toolCalls.Load())
	require.EqualValues(t, 2, httpCalls.Load(), "a completed model tool response must continue the agent loop")
	<-requests
	second := <-requests
	assertToolProviderDataInput(t, second["input"])
	require.NoError(t, r.Close())
	require.NoError(t, svc.Close())

	// The next run must compile history loaded from a new SQLite connection.
	svc = openService()
	r = runner.NewRunner("native", a, runner.WithSessionService(svc))
	t.Cleanup(func() { _ = r.Close() })
	for _, evt := range runIntegration(t, r, ctx, "explain the previous answer") {
		require.Nil(t, evt.Error)
	}
	assertToolProviderDataInput(t, (<-requests)["input"])
	require.EqualValues(t, 1, toolCalls.Load(), "reloading a completed history must not execute its tools again")

	// A legacy adapter with the same configured name still cannot consume the
	// native protocol. The flow must reject before calling that adapter.
	legacy := &legacyIntegrationModel{}
	legacyAgent := llmagent.New("native", llmagent.WithModel(legacy))
	legacyRunner := runner.NewRunner("native", legacyAgent, runner.WithSessionService(svc))
	t.Cleanup(func() { _ = legacyRunner.Close() })
	var replayError bool
	for _, evt := range runIntegration(t, legacyRunner, ctx, "switch model") {
		if evt.Error != nil {
			require.Contains(t, evt.Error.Message, "belongs to protocol")
			replayError = true
		}
	}
	require.True(t, replayError)
	require.Zero(t, legacy.calls.Load())
}

func assertToolProviderDataInput(t *testing.T, raw json.RawMessage) {
	assertToolProviderDataInputWithOutput(t, raw, "2")
}

func assertToolProviderDataInputWithOutput(t *testing.T, raw json.RawMessage, expectedOutput string) {
	t.Helper()
	var input []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &input))
	var native []json.RawMessage
	var outputIndex int
	for i, item := range input {
		if string(item["id"]) == `"rs_tool"` || string(item["id"]) == `"msg_progress"` || string(item["id"]) == `"fc_tool"` {
			encoded, err := json.Marshal(item)
			require.NoError(t, err)
			native = append(native, encoded)
		}
		if string(item["type"]) == `"function_call_output"` {
			require.Equal(t, `"call_tool"`, string(item["call_id"]))
			require.JSONEq(t, `"`+expectedOutput+`"`, string(item["output"]))
			outputIndex = i
		}
	}
	encoded, err := json.Marshal(native)
	require.NoError(t, err)
	require.JSONEq(t, nativeToolOutput, string(encoded))
	require.Greater(t, outputIndex, 0)
	require.Equal(t, `"fc_tool"`, string(input[outputIndex-1]["id"]), "native items must remain adjacent and ordered before the result")
}

type legacyIntegrationModel struct{ calls atomic.Int32 }

func (m *legacyIntegrationModel) Info() model.Info { return model.Info{Name: "gpt-5"} }
func (m *legacyIntegrationModel) GenerateContent(context.Context, *model.Request) (<-chan *model.Response, error) {
	m.calls.Add(1)
	return nil, fmt.Errorf("legacy model must not receive native history")
}

func TestRunnerExecutesAndReplaysCompletedStreamArguments(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var requests, toolCalls atomic.Int32
	nextInput := make(chan json.RawMessage, 1)
	var output bytes.Buffer
	require.NoError(t, json.Compact(&output, []byte(nativeToolOutput)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := mustReadJSONBody(t, r)
		switch requests.Add(1) {
		case 1:
			writeSSE(w,
				`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_tool","call_id":"call_tool","name":"calculator","arguments":"{\"a\":99}"}}`,
				`{"type":"response.completed","response":{"id":"r","status":"completed","output":`+output.String()+`}}`,
			)
		case 2:
			nextInput <- body["input"]
			writeSSE(w, `{"type":"response.completed","response":{"id":"next","status":"completed","output":[]}}`)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	a := llmagent.New("native",
		llmagent.WithModel(responses.New("gpt-5", responses.WithAPIKey("test"), responses.WithBaseURL(srv.URL))),
		llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
		llmagent.WithTools([]tool.Tool{integrationCalculator(&toolCalls)}),
	)
	r := runner.NewRunner("native", a)
	defer r.Close()
	for _, evt := range runIntegration(t, r, ctx, "calculate") {
		require.Nil(t, evt.Error)
	}
	require.EqualValues(t, 1, toolCalls.Load())
	require.EqualValues(t, 2, requests.Load())
	assertToolProviderDataInput(t, <-nextInput)
}

func TestRunnerKeepsUnavailableDoneFunctionCalls(t *testing.T) {
	const unknown = `{"type":"function_call","id":"fc_done","call_id":"done","name":"not_in_request","arguments":"{\"a\":1}"}`
	const namespaced = `{"type":"function_call","id":"fc_done","call_id":"done","namespace":"not_in_request","name":"calculator","arguments":"{\"a\":1}"}`
	const terminal = `{"type":"function_call","id":"fc_terminal","call_id":"terminal","name":"calculator","arguments":"{\"a\":2}"}`
	const answer = `{"type":"message","id":"answer","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done"}]}`
	const literalName = "not_in_request.calculator"
	for _, tt := range []struct {
		name, done, wantName string
		literalCollision     bool
		repeatAmbiguousCall  bool
	}{
		{name: "unknown top-level function", done: unknown, wantName: "not_in_request"},
		{name: "unknown namespace with a registered bare name", done: namespaced, wantName: literalName},
		{name: "unknown namespace collides with a literal execution key", done: namespaced, wantName: "calculator", literalCollision: true},
		{name: "terminal repeats the same ambiguous call", done: namespaced, literalCollision: true, repeatAmbiguousCall: true},
		{name: "terminal-only function", wantName: "calculator"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requests, executions, literalCalls atomic.Int32
			var sentLiteral atomic.Bool
			nextInput := make(chan json.RawMessage, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				body := mustReadJSONBody(t, req)
				switch requests.Add(1) {
				case 1:
					sentLiteral.Store(strings.Contains(string(body["tools"]), `"`+literalName+`"`))
					var frames []string
					if tt.done != "" {
						frames = append(frames, `{"type":"response.output_item.done","output_index":0,"item":`+tt.done+`}`)
					}
					output := terminal
					if tt.repeatAmbiguousCall {
						output = namespaced
					}
					frames = append(frames, `{"type":"response.completed","response":{"id":"first","status":"completed","output":[`+output+`]}}`)
					writeSSE(w, frames...)
				case 2:
					nextInput <- body["input"]
					writeSSE(w, `{"type":"response.completed","response":{"id":"next","status":"completed","output":[`+answer+`]}}`)
				default:
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			tools := []tool.Tool{integrationCalculator(&executions)}
			if tt.literalCollision {
				literal := function.NewFunctionTool(func(context.Context, struct{}) (int, error) {
					literalCalls.Add(1)
					return 0, nil
				}, function.WithName(literalName))
				tools = append(tools, literal)
			}
			a := llmagent.New("native",
				llmagent.WithModel(newSearchModel(srv)),
				llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
				llmagent.WithTools(tools))
			r := runner.NewRunner("native", a)
			defer r.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			wantCall, wantID, wantExecutions := terminal, "terminal", 1
			if tt.done != "" && !tt.literalCollision {
				wantCall, wantID, wantExecutions = tt.done, "done", 0
			}
			events := runIntegration(t, r, ctx, "calculate")
			require.Equal(t, tt.literalCollision, sentLiteral.Load())
			require.Zero(t, literalCalls.Load(), "an unresolved namespace must not dispatch to a literal tool")
			if tt.repeatAmbiguousCall {
				require.Zero(t, executions.Load())
				require.EqualValues(t, 1, requests.Load())
				var failures []string
				for _, evt := range events {
					if evt.Error != nil {
						failures = append(failures, evt.Error.Message)
					}
				}
				require.Len(t, failures, 1)
				require.Contains(t, failures[0], "ambiguous")
				return
			}
			require.EqualValues(t, wantExecutions, executions.Load())
			require.EqualValues(t, 2, requests.Load())
			require.Equal(t, "done", finalText(events))
			var committed []model.ToolCall
			for _, evt := range events {
				require.Nil(t, evt.Error)
				for _, choice := range evt.Choices {
					committed = append(committed, choice.Message.ToolCalls...)
				}
			}
			require.Len(t, committed, 1)
			require.Equal(t, wantID, committed[0].ID)
			require.Equal(t, tt.wantName, committed[0].Function.Name)

			var input []json.RawMessage
			require.NoError(t, json.Unmarshal(<-nextInput, &input))
			var round []json.RawMessage
			for _, raw := range input {
				var item struct{ Type string }
				require.NoError(t, json.Unmarshal(raw, &item))
				if item.Type == "function_call" || item.Type == "function_call_output" {
					round = append(round, raw)
				}
			}
			require.Len(t, round, 2)
			require.JSONEq(t, wantCall, string(round[0]))
			var result struct {
				CallID string `json:"call_id"`
				Output string
			}
			require.NoError(t, json.Unmarshal(round[1], &result))
			require.Equal(t, wantID, result.CallID)
			if wantID == "done" {
				require.Contains(t, result.Output, "tool not found")
			} else {
				require.Equal(t, "3", result.Output)
			}
		})
	}
}

func TestRunnerReplaysBothCallsWhenCompletionRepeatsOnlyOne(t *testing.T) {
	const left = `{"type":"function_call","call_id":"left","name":"calculator","arguments":"{\"a\":1}"}`
	const right = `{"type":"function_call","call_id":"right","name":"calculator","arguments":"{\"a\":2}"}`
	const answer = `{"type":"message","id":"answer","role":"assistant","status":"completed","content":[{"type":"output_text","text":"both done"}]}`
	var requests, calls atomic.Int32
	nextInput := make(chan json.RawMessage, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := mustReadJSONBody(t, r)
		switch requests.Add(1) {
		case 1:
			writeSSE(w, `{"type":"response.output_item.done","output_index":0,"item":`+left+`}`,
				`{"type":"response.output_item.done","output_index":1,"item":`+right+`}`,
				`{"type":"response.completed","response":{"id":"r","status":"completed","output":[`+right+`]}}`)
		case 2:
			nextInput <- body["input"]
			writeSSE(w, `{"type":"response.completed","response":{"id":"next","status":"completed","output":[`+answer+`]}}`)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	a := llmagent.New("native", llmagent.WithModel(newSearchModel(srv)),
		llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}), llmagent.WithTools([]tool.Tool{integrationCalculator(&calls)}))
	r := runner.NewRunner("native", a)
	defer r.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	events := runIntegration(t, r, ctx, "calculate both")
	for _, evt := range events {
		require.Nil(t, evt.Error)
	}
	require.Equal(t, "both done", finalText(events))
	require.EqualValues(t, 2, calls.Load())
	require.EqualValues(t, 2, requests.Load())
	var input []struct {
		Type, Arguments, Output string
		CallID                  string `json:"call_id"`
	}
	require.NoError(t, json.Unmarshal(<-nextInput, &input))
	var forwarded, results []string
	for _, item := range input {
		switch item.Type {
		case "function_call":
			forwarded = append(forwarded, item.CallID+":"+item.Arguments)
		case "function_call_output":
			results = append(results, item.CallID+":"+item.Output)
		}
	}
	require.Equal(t, []string{`left:{"a":1}`, `right:{"a":2}`}, forwarded)
	require.ElementsMatch(t, []string{"left:2", "right:3"}, results)
}

func TestRunnerSkipsUnconfirmedCallRepeatedInTerminal(t *testing.T) {
	const a = `{"type":"function_call","id":"fc_a","call_id":"call_a","name":"calculator","arguments":"{\"a\":1}"}`
	const changed = `{"type":"function_call","id":"fc_a","call_id":"call_a","name":"calculator","arguments":"{\"a\":99}"}`
	const b = `{"type":"function_call","id":"fc_b","call_id":"call_b","name":"calculator","arguments":"{\"a\":2}"}`
	for _, tc := range []struct {
		name, terminalA string
		brokenDone      bool
	}{
		{"same arguments", a, false},
		{"changed arguments", changed, false},
		{"unreadable done for B", changed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests, calls atomic.Int32
			nextInput := make(chan json.RawMessage, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := mustReadJSONBody(t, r)
				switch requests.Add(1) {
				case 1:
					frames := []string{
						`{"type":"response.output_item.done","output_index":0,"item":` + a + `}`,
						`{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_b","delta":"{\"a\":"}`,
					}
					if tc.brokenDone {
						frames = append(frames, `{"type":"response.output_item.done","output_index":1,"item":`+b)
					}
					writeSSE(w, append(frames,
						`{"type":"response.completed","response":{"id":"r1","status":"completed","output":[`+tc.terminalA+","+b+`]}}`)...)
				case 2:
					nextInput <- body["input"]
					writeSSE(w, `{"type":"response.completed","response":{"id":"r2","status":"completed","output":`+messageOutput("answer", "done")+`}}`)
				default:
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			agent := llmagent.New("native", llmagent.WithModel(newSearchModel(srv)),
				llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
				llmagent.WithTools([]tool.Tool{integrationCalculator(&calls)}))
			r := runner.NewRunner("native", agent)
			defer r.Close()
			events, failures := runSearch(t, r, model.NewUserMessage("calculate"))
			require.Empty(t, failures)
			require.Equal(t, "done", finalText(events))
			require.EqualValues(t, 2, requests.Load())
			require.EqualValues(t, 1, calls.Load())

			raw := <-nextInput
			require.Equal(t, []string{"message:user", "function_call", "function_call_output"}, inputTypes(inputItems(t, raw)))
			var items []json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &items))
			require.JSONEq(t, a, string(items[len(items)-2]))
			require.JSONEq(t, `{"type":"function_call_output","call_id":"call_a","output":"2"}`, string(items[len(items)-1]))
		})
	}
}

func TestRunnerReplaysConfirmedCallWithoutTerminalOutput(t *testing.T) {
	const confirmed = `{"type":"function_call","id":"fc_a","call_id":"call_a","name":"calculator","arguments":"{\"a\":1}"}`
	// The event is missing its closing brace, and no earlier frame described this call.
	const truncated = `{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"fc_b","call_id":"call_b","name":"calculator","arguments":"{\"a\":2}"}`
	for _, tc := range []struct {
		name, outputField string
	}{
		{name: "empty output array", outputField: `,"output":[]`},
		{name: "omitted output field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests, calls atomic.Int32
			nextInput := make(chan json.RawMessage, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := mustReadJSONBody(t, r)
				switch requests.Add(1) {
				case 1:
					writeSSE(w,
						`{"type":"response.output_item.done","output_index":0,"item":`+confirmed+`}`,
						truncated,
						`{"type":"response.completed","response":{"id":"r1","status":"completed"`+tc.outputField+`}}`)
				case 2:
					nextInput <- body["input"]
					writeSSE(w, `{"type":"response.completed","response":{"id":"r2","status":"completed","output":`+messageOutput("answer", "done")+`}}`)
				default:
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			agent := llmagent.New("native", llmagent.WithModel(newSearchModel(srv)),
				llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
				llmagent.WithTools([]tool.Tool{integrationCalculator(&calls)}))
			r := runner.NewRunner("native", agent)
			defer r.Close()

			events, failures := runSearch(t, r, model.NewUserMessage("calculate"))
			require.Empty(t, failures)
			require.Equal(t, "done", finalText(events))
			require.EqualValues(t, 2, requests.Load())
			require.EqualValues(t, 1, calls.Load())

			raw := <-nextInput
			require.Equal(t, []string{"message:user", "function_call", "function_call_output"}, inputTypes(inputItems(t, raw)))
			var items []json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &items))
			require.JSONEq(t, confirmed, string(items[len(items)-2]))
			require.JSONEq(t, `{"type":"function_call_output","call_id":"call_a","output":"2"}`, string(items[len(items)-1]))
		})
	}
}

func TestRunnerUsesTerminalCallWhenAssistantDoneIsUnreadable(t *testing.T) {
	const message = `{"type":"message","id":"msg_progress","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"calculating"}]}`
	const call = `{"type":"function_call","id":"fc_a","call_id":"call_a","name":"calculator","arguments":"{\"a\":1}"}`
	const terminalCall = `{"type":"function_call","id":"fc_a","call_id":"call_a","name":"calculator","arguments":"{\"a\":99}"}`
	const messageDone = `{"type":"response.output_item.done","output_index":0,"item":` + message + `}`
	for _, tc := range []struct {
		name, messageFrame, wantCall, wantResult string
	}{
		{name: "matching assistant done", messageFrame: messageDone, wantCall: call, wantResult: "2"},
		// Without the staged message, prefer the terminal batch rather than mixing sources.
		{name: "unreadable assistant done", messageFrame: messageDone[:len(messageDone)-1], wantCall: terminalCall, wantResult: "100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests, calls atomic.Int32
			nextInput := make(chan json.RawMessage, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := mustReadJSONBody(t, r)
				switch requests.Add(1) {
				case 1:
					writeSSE(w,
						`{"type":"response.output_item.done","output_index":1,"item":`+call+`}`,
						tc.messageFrame,
						`{"type":"response.completed","response":{"id":"r1","status":"completed","output":[`+message+","+terminalCall+`]}}`)
				case 2:
					nextInput <- body["input"]
					writeSSE(w, `{"type":"response.completed","response":{"id":"r2","status":"completed","output":`+messageOutput("answer", "done")+`}}`)
				default:
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			a := llmagent.New("native", llmagent.WithModel(newSearchModel(srv)),
				llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
				llmagent.WithTools([]tool.Tool{integrationCalculator(&calls)}))
			r := runner.NewRunner("native", a)
			defer r.Close()

			events, failures := runSearch(t, r, model.NewUserMessage("calculate"))
			require.Empty(t, failures)
			require.Equal(t, "done", finalText(events))
			require.EqualValues(t, 2, requests.Load())
			require.EqualValues(t, 1, calls.Load())

			raw := <-nextInput
			require.Equal(t, []string{"message:user", "message:assistant", "function_call", "function_call_output"}, inputTypes(inputItems(t, raw)))
			var items []json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &items))
			require.JSONEq(t, message, string(items[len(items)-3]))
			require.JSONEq(t, tc.wantCall, string(items[len(items)-2]))
			// The calculator returns the argument plus one.
			require.JSONEq(t, `{"type":"function_call_output","call_id":"call_a","output":"`+tc.wantResult+`"}`, string(items[len(items)-1]))
		})
	}
}

func TestRunnerReplaysOnlyAuthoritativeDoneCallsWithMixedOutput(t *testing.T) {
	t.Run("explicit status", func(t *testing.T) {
		testRunnerReplaysOnlyAuthoritativeDoneCallsWithMixedOutput(t, `,"status":"completed"`)
	})
	t.Run("omitted status", func(t *testing.T) {
		testRunnerReplaysOnlyAuthoritativeDoneCallsWithMixedOutput(t, "")
	})
}

func testRunnerReplaysOnlyAuthoritativeDoneCallsWithMixedOutput(t *testing.T, statusField string) {
	t.Helper()
	const left = `{"type":"function_call","id":"fc_left","call_id":"left","name":"calculator","arguments":"{\"a\":1}"}`
	const message = `{"type":"message","id":"msg_between","role":"assistant","status":"completed","content":[{"type":"output_text","text":"between"}]}`
	const right = `{"type":"function_call","id":"fc_right","call_id":"right","name":"calculator","arguments":"{\"a\":2}","extra_content":{"google":{"thought_signature":"done-signature"}}}`
	const changed = `{"type":"function_call","id":"fc_right","call_id":"right","name":"calculator","arguments":"{\"a\":99}","extra_content":{"google":{"thought_signature":"different-call-signature"}}}`
	const third = `{"type":"function_call","id":"fc_third","call_id":"third","name":"calculator","arguments":"{\"a\":3}"}`
	const answer = `{"type":"message","id":"answer","role":"assistant","status":"completed","content":[{"type":"output_text","text":"both done"}]}`
	var requests, calls atomic.Int32
	nextInput := make(chan json.RawMessage, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := mustReadJSONBody(t, r)
		switch requests.Add(1) {
		case 1:
			writeSSE(w,
				`{"type":"response.output_item.done","output_index":2,"item":`+right+`}`,
				`{"type":"response.output_item.done","output_index":0,"item":`+left+`}`,
				`{"type":"response.output_item.done","output_index":1,"item":`+message+`}`,
				`{"type":"response.completed","response":{"id":"r"`+statusField+`,"output":[`+changed+","+message+","+third+`]}}`)
		case 2:
			nextInput <- body["input"]
			writeSSE(w, `{"type":"response.completed","response":{"id":"next","status":"completed","output":[`+answer+`]}}`)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	a := llmagent.New("native", llmagent.WithModel(newSearchModel(srv)),
		llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}), llmagent.WithTools([]tool.Tool{integrationCalculator(&calls)}))
	r := runner.NewRunner("native", a)
	defer r.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	events := runIntegration(t, r, ctx, "calculate both")
	for _, evt := range events {
		require.Nil(t, evt.Error)
	}
	require.Equal(t, "both done", finalText(events))
	require.EqualValues(t, 2, calls.Load())
	require.EqualValues(t, 2, requests.Load())

	var input []json.RawMessage
	require.NoError(t, json.Unmarshal(<-nextInput, &input))
	var history, results []string
	for _, raw := range input {
		var item struct {
			Type, Role, Output string
			CallID             string `json:"call_id"`
		}
		require.NoError(t, json.Unmarshal(raw, &item))
		if item.Type == "function_call" || (item.Type == "message" && item.Role == "assistant") {
			history = append(history, string(raw))
		}
		if item.Type == "function_call_output" {
			results = append(results, item.CallID+":"+item.Output)
		}
	}
	require.JSONEq(t, "["+left+","+message+","+right+"]", "["+strings.Join(history, ",")+"]")
	require.ElementsMatch(t, []string{"left:2", "right:3"}, results)
}

func TestRunnerReplaysRepeatedDoneMessageWithoutStatus(t *testing.T) {
	const message = `{"type":"message","id":"comment","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"calculating","annotations":[]}],"provider_extra":{"exact":9007199254740993}}`
	const call = `{"type":"function_call","id":"fc","call_id":"calc","name":"calculator","arguments":"{\"a\":1}"}`
	const changed = `{"type":"function_call","id":"fc","call_id":"calc","name":"calculator","arguments":"{\"a\":99}"}`
	var requests, calls atomic.Int32
	nextInput := make(chan json.RawMessage, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body := mustReadJSONBody(t, req)
		switch requests.Add(1) {
		case 1:
			writeSSE(w,
				`{"type":"response.output_item.done","output_index":1,"item":`+call+`}`,
				`{"type":"response.output_item.done","output_index":0,"item":`+message+`}`,
				`{"type":"response.completed","response":{"id":"r1","status":"completed","output":[`+changed+","+message+`]}}`)
		case 2:
			nextInput <- body["input"]
			writeSSE(w, `{"type":"response.completed","response":{"id":"r2","status":"completed","output":`+messageOutput("answer", "2")+`}}`)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	a := llmagent.New("native",
		llmagent.WithModel(newSearchModel(srv)),
		llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
		llmagent.WithTools([]tool.Tool{integrationCalculator(&calls)}))
	r := runner.NewRunner("native", a)
	defer r.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	events := runIntegration(t, r, ctx, "calculate")
	for _, evt := range events {
		require.Nil(t, evt.Error)
	}
	require.Equal(t, "2", finalText(events))
	require.EqualValues(t, 2, requests.Load())
	require.EqualValues(t, 1, calls.Load())

	var items []json.RawMessage
	require.NoError(t, json.Unmarshal(<-nextInput, &items))
	var replayed []json.RawMessage
	for _, raw := range items {
		var item struct{ Type, ID string }
		require.NoError(t, json.Unmarshal(raw, &item))
		if item.ID == "comment" || item.Type == "function_call" || item.Type == "function_call_output" {
			replayed = append(replayed, raw)
		}
	}
	require.Len(t, replayed, 3)
	require.JSONEq(t, `{"status":"completed",`+message[1:], string(replayed[0]))
	require.Contains(t, string(replayed[0]), "9007199254740993")
	require.JSONEq(t, call, string(replayed[1]))
	require.JSONEq(t, `{"type":"function_call_output","call_id":"calc","output":"2"}`, string(replayed[2]))
}

// These localhost frames match Codex's ev_function_call, ev_completed and
// ev_assistant_message shapes: neither output indices nor status are repeated.
func TestRunnerCompletesDoneOnlyStreamAndReplaysCall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var requests, calls atomic.Int32
	nextInput := make(chan json.RawMessage, 2)
	const call = `{"type":"function_call","call_id":"call_done","name":"calculator","arguments":"{\"a\":1}"}`
	const answer = `{"type":"message","id":"answer","role":"assistant","content":[{"type":"output_text","text":"result: 2"}],"extra":{"opaque":9007199254740993}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := mustReadJSONBody(t, r)
		switch requests.Add(1) {
		case 1:
			writeSSE(w, `{"type":"response.output_item.done","item":`+call+`}`,
				`{"type":"response.completed","response":{"id":"r","usage":{"total_tokens":9}}}`)
		case 2:
			nextInput <- body["input"]
			writeSSE(w, `{"type":"response.output_item.done","item":`+answer+`}`,
				`{"type":"response.completed","response":{"id":"next"}}`)
		case 3:
			nextInput <- body["input"]
			writeSSE(w, `{"type":"response.completed","response":{"id":"last","status":"completed","output":[]}}`)
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	a := llmagent.New("native",
		llmagent.WithModel(responses.New("gpt-5", responses.WithAPIKey("test"), responses.WithBaseURL(srv.URL))),
		llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
		llmagent.WithTools([]tool.Tool{integrationCalculator(&calls)}))
	r := runner.NewRunner("native", a)
	defer r.Close()
	var final string
	for _, evt := range runIntegration(t, r, ctx, "calculate") {
		require.Nil(t, evt.Error)
		for _, c := range evt.Choices {
			if c.Message.Role == model.RoleAssistant && c.Message.Content != "" {
				final = c.Message.Content
				require.NotNil(t, c.Message.ProviderData)
				require.Contains(t, string(c.Message.ProviderData.Payload), "9007199254740993")
			}
		}
	}
	require.Equal(t, "result: 2", final)
	require.EqualValues(t, 1, calls.Load())
	require.EqualValues(t, 2, requests.Load())
	var input []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(<-nextInput, &input))
	var native []map[string]json.RawMessage
	for _, item := range input {
		if string(item["type"]) == `"function_call"` || string(item["type"]) == `"function_call_output"` {
			native = append(native, item)
		}
	}
	require.Len(t, native, 2)
	raw, err := json.Marshal(native[0])
	require.NoError(t, err)
	require.JSONEq(t, call, string(raw))
	require.Equal(t, `"call_done"`, string(native[1]["call_id"]))
	require.Equal(t, `"function_call_output"`, string(native[1]["type"]))
	require.Equal(t, `"2"`, string(native[1]["output"]))
	for _, evt := range runIntegration(t, r, ctx, "continue") {
		require.Nil(t, evt.Error)
	}
	require.EqualValues(t, 3, requests.Load())
	require.EqualValues(t, 1, calls.Load())
	require.NoError(t, json.Unmarshal(<-nextInput, &input))
	var replayed int
	for _, item := range input {
		if string(item["id"]) == `"answer"` {
			replayed++
			require.Equal(t, `"completed"`, string(item["status"]))
			require.JSONEq(t, `[{"type":"output_text","text":"result: 2"}]`, string(item["content"]))
			require.Contains(t, string(item["extra"]), "9007199254740993")
		}
	}
	require.Equal(t, 1, replayed, "the next user turn must still have native history")
}

func TestRunnerDoesNotExecuteOrPersistUncommittedStreamCalls(t *testing.T) {
	for _, terminal := range []string{"eof", "disconnect", "failed", "incomplete", "cancelled", "partial_sibling"} {
		t.Run(terminal, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var toolCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeSSE(w,
					`{"type":"response.created","response":{"id":"uncommitted","status":"in_progress"}}`,
					`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_uncommitted","call_id":"uncommitted","status":"completed","name":"calculator","arguments":"{\"a\":1}"}}`,
				)
				switch terminal {
				case "eof":
				case "disconnect":
					// net/http closes the real chunked stream without its terminating chunk.
					panic(http.ErrAbortHandler)
				case "partial_sibling":
					writeSSE(w, `{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"other","delta":"{"}`,
						`{"type":"response.completed","response":{"id":"uncommitted"}}`)
				default:
					writeSSE(w, fmt.Sprintf(`{"type":"response.%s","response":{"id":"uncommitted","status":"%s"}}`, terminal, terminal))
				}
			}))
			defer srv.Close()
			svc := inmemory.NewSessionService()
			defer svc.Close()
			a := llmagent.New("native",
				llmagent.WithModel(responses.New("gpt-5", responses.WithAPIKey("test"), responses.WithBaseURL(srv.URL))),
				llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
				llmagent.WithTools([]tool.Tool{integrationCalculator(&toolCalls)}),
			)
			r := runner.NewRunner("native", a, runner.WithSessionService(svc))
			defer r.Close()
			var sawError bool
			for _, evt := range runIntegration(t, r, ctx, "calculate") {
				sawError = sawError || evt.Error != nil
			}
			require.True(t, sawError)
			require.Zero(t, toolCalls.Load())
			sess, err := svc.GetSession(ctx, session.Key{AppName: "native", UserID: "user", SessionID: "session"})
			require.NoError(t, err)
			for _, evt := range sess.Events {
				for _, choice := range evt.Choices {
					require.Empty(t, choice.Message.ToolCalls)
					require.Empty(t, choice.Delta.ToolCalls)
					require.Nil(t, choice.Message.ProviderData)
				}
			}
		})
	}
}

func TestRunnerRejectsInconsistentEmptyCompletionWithoutToolSideEffects(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var toolCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeSSE(w,
			`{"type":"response.created","response":{"id":"resp_inconsistent","status":"in_progress"}}`,
			`{"type":"response.output_text.delta","delta":"hello"}`,
			`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_inconsistent","call_id":"call_inconsistent","name":"calculator","arguments":""}}`,
			`{"type":"response.function_call_arguments.delta","delta":"{\"a\":1}"}`,
			`{"type":"response.function_call_arguments.done","name":"calculator","arguments":"{\"a\":1}"}`,
			`{"type":"response.completed","response":{"id":"resp_inconsistent","status":"completed","output":[]}}`,
		)
	}))
	defer srv.Close()
	svc := inmemory.NewSessionService()
	defer svc.Close()
	a := llmagent.New("native",
		llmagent.WithModel(responses.New("gpt-5", responses.WithAPIKey("test"), responses.WithBaseURL(srv.URL))),
		llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
		llmagent.WithTools([]tool.Tool{integrationCalculator(&toolCalls)}),
	)
	r := runner.NewRunner("native", a, runner.WithSessionService(svc))
	defer r.Close()
	var sawInconsistent bool
	for _, evt := range runIntegration(t, r, ctx, "calculate") {
		if evt.Error != nil && strings.Contains(evt.Error.Message, "empty after streamed output") {
			sawInconsistent = true
		}
	}
	require.True(t, sawInconsistent)
	require.Zero(t, toolCalls.Load())
	sess, err := svc.GetSession(ctx, session.Key{AppName: "native", UserID: "user", SessionID: "session"})
	require.NoError(t, err)
	encoded, err := json.Marshal(sess.Events)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "call_inconsistent")
	require.NotContains(t, string(encoded), "fc_inconsistent")
	for _, evt := range sess.Events {
		if evt.Response == nil {
			continue
		}
		for _, choice := range evt.Response.Choices {
			require.Empty(t, choice.Message.ToolCalls)
			require.Empty(t, choice.Delta.ToolCalls)
			require.Nil(t, choice.Message.ProviderData)
			require.Nil(t, choice.Delta.ProviderData)
			require.NotEqual(t, model.RoleTool, choice.Message.Role)
			require.NotEqual(t, model.RoleTool, choice.Delta.Role)
		}
	}
}

func TestRunnerNativeHistoryThroughRoutingWrappers(t *testing.T) {
	for _, kind := range []string{"failover", "hedge"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := mustReadJSONBody(t, r)
				call := calls.Add(1)
				if call == 2 {
					require.Contains(t, string(body["input"]), `"phase":"final_answer"`)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"id":"resp_%d","status":"completed","output":[{"type":"message","id":"msg_%d","status":"completed","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"ok"}]}]}`, call, call)
			}))
			defer srv.Close()
			primary := responses.New("gpt-5", responses.WithAPIKey("test"), responses.WithBaseURL(srv.URL))
			backup := responses.New("gpt-5", responses.WithAPIKey("test"), responses.WithBaseURL(srv.URL))
			var routed model.Model
			var err error
			if kind == "failover" {
				routed, err = failover.New(failover.WithCandidates(primary, backup))
			} else {
				routed, err = hedge.New(hedge.WithCandidates(primary, backup), hedge.WithDelay(time.Hour))
			}
			require.NoError(t, err)
			require.Equal(t, responsesProviderProtocol, routed.Info().ProviderDataProtocol)
			r := runner.NewRunner("native", llmagent.New("native", llmagent.WithModel(routed)))
			defer r.Close()
			for _, text := range []string{"hello", "continue"} {
				for _, evt := range runIntegration(t, r, ctx, text) {
					require.Nil(t, evt.Error)
				}
			}
			require.EqualValues(t, 2, calls.Load())
		})
	}
}

func TestNativeRoutingRejectsMixedProducerIdentities(t *testing.T) {
	primary := responses.New("gpt-5")
	for _, candidates := range [][]model.Model{
		{primary, responses.New("another-model")},
		{primary, &legacyIntegrationModel{}},
		{&legacyIntegrationModel{}, primary},
	} {
		_, err := failover.New(failover.WithCandidates(candidates...))
		require.ErrorContains(t, err, "same protocol and configured model name")
		_, err = hedge.New(hedge.WithCandidates(candidates...))
		require.ErrorContains(t, err, "same protocol and configured model name")
	}
	_, err := hedge.New(hedge.WithCandidates(primary), hedge.WithName("logical-alias"))
	require.ErrorContains(t, err, "logical name")
}

func TestRunnerResponseProducerIsCapturedBeforeCallbacks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_native","status":"completed","output":[{"type":"message","id":"msg_native","status":"completed","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"ok"}]}]}`)
	}))
	defer srv.Close()
	callbacks := model.NewCallbacks().RegisterAfterModel(func(ctx context.Context, _ *model.AfterModelArgs) (*model.AfterModelResult, error) {
		invocation, ok := agent.InvocationFromContext(ctx)
		require.True(t, ok)
		invocation.Model = &legacyIntegrationModel{}
		return nil, nil
	})
	a := llmagent.New("native", llmagent.WithModel(responses.New("gpt-5", responses.WithAPIKey("test"), responses.WithBaseURL(srv.URL))),
		llmagent.WithModelCallbacks(callbacks))
	r := runner.NewRunner("native", a)
	defer r.Close()
	var sawNative bool
	for _, evt := range runIntegration(t, r, ctx, "hello") {
		require.Nil(t, evt.Error)
		for _, choice := range evt.Choices {
			sawNative = sawNative || choice.Message.ProviderData != nil
		}
	}
	require.True(t, sawNative)
}
