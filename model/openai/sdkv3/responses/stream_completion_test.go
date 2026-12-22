//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package responses

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3/option"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const emptyCompletedEvent = `{"type":"response.completed","response":{"id":"resp_terminal","status":"completed","created_at":1700000000,"output":[]}}`

func TestStreamEmptyCompletionAfterOutputIsRejected(t *testing.T) {
	functionCall := `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"calculator","arguments":""}`
	for _, tc := range []struct {
		name           string
		events         []string
		wantContent    string
		wantReasoning  string
		wantNoPreviews bool
	}{
		{
			name:        "text delta",
			events:      []string{`{"type":"response.output_text.delta","delta":"hello"}`, emptyCompletedEvent},
			wantContent: "hello",
		},
		{
			name:        "refusal delta",
			events:      []string{`{"type":"response.refusal.delta","delta":"no"}`, emptyCompletedEvent},
			wantContent: "no",
		},
		{
			name:          "reasoning summary delta",
			events:        []string{`{"type":"response.reasoning_summary_text.delta","delta":"think"}`, emptyCompletedEvent},
			wantReasoning: "think",
		},
		{
			name:          "reasoning text delta",
			events:        []string{`{"type":"response.reasoning_text.delta","delta":"hidden"}`, emptyCompletedEvent},
			wantReasoning: "hidden",
		},
		{
			name:           "function call item",
			events:         []string{`{"type":"response.output_item.added","output_index":0,"item":` + functionCall + `}`, emptyCompletedEvent},
			wantNoPreviews: true,
		},
		{
			name:           "function call argument delta",
			events:         []string{`{"type":"response.function_call_arguments.delta","delta":"{\"a\":1}"}`, emptyCompletedEvent},
			wantNoPreviews: true,
		},
		{
			name:           "function call argument done",
			events:         []string{`{"type":"response.function_call_arguments.done","name":"calculator","arguments":"{\"a\":1}"}`, emptyCompletedEvent},
			wantNoPreviews: true,
		},
		{
			name:           "legacy function call name only",
			events:         []string{`{"type":"response.function_call_arguments.done","name":"calculator"}`, emptyCompletedEvent},
			wantNoPreviews: true,
		},
		{
			name:           "native reasoning item",
			events:         []string{`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`, emptyCompletedEvent},
			wantNoPreviews: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := collectStream(t, tc.events...)
			if tc.wantNoPreviews {
				require.Len(t, got, 1)
			} else {
				require.GreaterOrEqual(t, len(got), 2)
				preview := got[0]
				require.True(t, preview.IsPartial)
				require.False(t, preview.Done)
				require.Nil(t, preview.Error)
				require.Equal(t, tc.wantContent, preview.Choices[0].Delta.Content)
				require.Equal(t, tc.wantReasoning, preview.Choices[0].Delta.ReasoningContent)
			}
			var terminals int
			for _, resp := range got {
				if resp.Done {
					terminals++
				}
				require.NotEqual(t, "hello", messageContent(resp), "streamed text must not become the committed message")
			}
			require.Equal(t, 1, terminals)
			respErr := requireTerminalError(t, got)
			require.Contains(t, respErr.Message, "response.completed output is empty after streamed output")
			require.Empty(t, got[len(got)-1].Choices)
		})
	}
}

func TestStreamNonEmptyCompletionRemainsAuthoritative(t *testing.T) {
	message := `{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"final"}]}`
	got := collectStream(t,
		`{"type":"response.output_text.delta","delta":"hello"}`,
		`{"type":"response.completed","response":{"id":"resp_final","status":"completed","output":[`+message+`]}}`,
	)
	require.Equal(t, "hello", got[0].Choices[0].Delta.Content)
	final := got[len(got)-1]
	require.Nil(t, final.Error)
	require.True(t, final.Done)
	require.False(t, final.IsPartial)
	require.Equal(t, "final", final.Choices[0].Message.Content)
	require.Empty(t, final.Choices[0].Message.ToolCalls)
	require.NotNil(t, final.Choices[0].Message.ProviderData)
}

func TestStreamPartiallyRepeatedCompletedCalls(t *testing.T) {
	call := func(id, args string) string {
		return fmt.Sprintf(`{"type":"function_call","call_id":%q,"name":"f","arguments":%q}`, id, args)
	}
	a, b, c := call("a", `{"n":1}`), call("b", `{"n":2}`), call("c", `{"n":3}`)
	changed, bad := call("b", `{"n":99}`), call("b", "{")
	const msg = `{"type":"message","id":"m","status":"completed","role":"assistant","content":[{"type":"output_text","text":"retained"}]}`
	const reason = `{"type":"reasoning","id":"r","summary":[]}`
	const unresolved = `{"type":"function_call","call_id":"a","namespace":"not_in_request","name":"f","arguments":"{}"}`
	const malformed = `{"type":"function_call","name":"f","arguments":"{}"}`
	for _, tt := range []struct {
		name   string
		done   []string
		output []string
		want   []string // nil means the terminal itself is invalid.
	}{
		{"preserve unknown terminal text and reasoning instead of inventing slots", []string{a, b, c}, []string{msg, changed, reason}, []string{msg, changed, reason}},
		{"all calls omitted but text repeated", []string{msg, a, b}, []string{msg}, []string{msg, a, b}},
		{"full membership uses done arguments", []string{a, b}, []string{a, changed}, []string{a, b}},
		{"crossed gaps use only done calls", []string{a, b}, []string{changed, c}, []string{a, b}},
		{"reordered calls use done order", []string{a, b, c}, []string{c, a}, []string{a, b, c}},
		{"completed mixed chronology uses done order", []string{a, msg, b}, []string{changed, msg, c}, []string{a, msg, b}},
		{"ambiguous chronology retains terminal-only text", []string{a, b}, []string{changed, msg, c}, []string{changed, msg, c}},
		{"terminal only", nil, []string{b, c}, []string{b, c}},
		{"duplicate done IDs cannot add a call", []string{a, a, b}, []string{b}, []string{b}},
		{"invalid done does not poison terminal", []string{a, malformed, c}, []string{c}, []string{c}},
		{"unknown namespace retains the done batch", []string{unresolved, b}, []string{changed, c}, []string{unresolved, b}},
		{"bad argument contents do not supersede trustworthy done", []string{a, b}, []string{bad}, []string{a, b}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var events []string
			for _, item := range tt.done {
				events = append(events, `{"type":"response.output_item.done","item":`+item+`}`)
			}
			terminal := `{"type":"response.completed","response":{"id":"r","status":"completed","output":[` + strings.Join(tt.output, ",") + `]}}`
			got := collectStream(t, append(events, terminal)...)
			if tt.want == nil {
				requireTerminalError(t, got)
				return
			}
			require.Len(t, got, 1)
			require.Nil(t, got[0].Error)
			require.JSONEq(t, "["+strings.Join(tt.want, ",")+"]", string(got[0].Choices[0].Message.ProviderData.Payload))
		})
	}
}

func TestStreamRepeatedDoneAssistantMessageWithoutStatus(t *testing.T) {
	const message = `{"type":"message","id":"m","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"same","annotations":[]}],"provider_extra":{"exact":9007199254740993}}`
	const call = `{"type":"function_call","call_id":"c","name":"calculator","arguments":"{\"a\":1}"}`
	const changedCall = `{"type":"function_call","call_id":"c","name":"calculator","arguments":"{\"a\":99}"}`
	withStatus := func(item, status string) string {
		return `{"status":` + status + "," + item[1:]
	}
	completed := withStatus(message, `"completed"`)
	changedText := strings.Replace(message, `"same"`, `"changed"`, 1)
	changedID := strings.Replace(message, `"id":"m"`, `"id":"other"`, 1)
	changedNumber := strings.Replace(message, "9007199254740993", "9007199254740992", 1)
	nonAssistant := strings.Replace(message, `"role":"assistant"`, `"role":"user"`, 1)
	incompleteContent := strings.Replace(message, `"text":"same",`, "", 1)
	for _, tt := range []struct {
		name, done, terminal, wantMessage, wantCall string
	}{
		{"status omitted on both copies", message, message, completed, call},
		{"status omitted only on done", message, completed, completed, call},
		{"status omitted only on terminal", completed, message, completed, call},
		{"terminal explicitly null", message, withStatus(message, "null"), "", ""},
		{"terminal explicitly in progress", message, withStatus(message, `"in_progress"`), "", ""},
		{"terminal explicitly incomplete", message, withStatus(message, `"incomplete"`), "", ""},
		{"done explicitly null", withStatus(message, "null"), message, "", ""},
		{"done explicitly incomplete uses the valid terminal", withStatus(message, `"incomplete"`), completed, completed, changedCall},
		{"different text retains valid terminal", message, withStatus(changedText, `"completed"`), withStatus(changedText, `"completed"`), changedCall},
		{"different text with no terminal status", message, changedText, "", ""},
		{"different item id with no terminal status", message, changedID, "", ""},
		{"different large number with no terminal status", message, changedNumber, "", ""},
		{"non-assistant message", nonAssistant, nonAssistant, "", ""},
		{"incomplete message content", incompleteContent, incompleteContent, "", ""},
		{"no done message", "", message, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			events := []string{`{"type":"response.output_item.done","output_index":1,"item":` + call + `}`}
			if tt.done != "" {
				events = append(events, `{"type":"response.output_item.done","output_index":0,"item":`+tt.done+`}`)
			}
			terminal := `{"type":"response.completed","response":{"id":"r","status":"completed","output":[` + tt.terminal + "," + changedCall + `]}}`
			got := collectStream(t, append(events, terminal)...)
			if tt.wantMessage == "" {
				requireTerminalError(t, got)
				return
			}
			require.Len(t, got, 1)
			require.Nil(t, got[0].Error)
			require.True(t, got[0].Done)
			payload := string(got[0].Choices[0].Message.ProviderData.Payload)
			require.JSONEq(t, "["+tt.wantMessage+","+tt.wantCall+"]", payload)
			require.Contains(t, payload, "9007199254740993")
		})
	}
	for _, tt := range []struct {
		name string
		done []string
	}{
		{name: "terminal-only message"},
		{name: "repeated done message without a staged function", done: []string{
			`{"type":"response.output_item.done","output_index":0,"item":` + message + `}`,
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			terminal := `{"type":"response.completed","response":{"id":"r","status":"completed","output":[` + message + `]}}`
			err := requireTerminalError(t, collectStream(t, append(tt.done, terminal)...))
			require.Contains(t, err.Message, "want completed")
		})
	}
}

func TestPartialTerminalDoesNotFabricateUnfinishedSibling(t *testing.T) {
	const a = `{"type":"function_call","call_id":"a","name":"f","arguments":"{}"}`
	const b = `{"type":"function_call","call_id":"b","name":"f","arguments":"{}"}`
	// A gap in indices and the unfinished third call are not executable items.
	frames := []string{
		`{"type":"response.output_item.done","output_index":7,"item":` + b + `}`,
		`{"type":"response.function_call_arguments.delta","output_index":4,"item_id":"unfinished","delta":"{"}`,
		`{"type":"response.output_item.done","output_index":2,"item":` + a + `}`,
	}
	for _, extra := range []string{"", `,"status":"completed"`, `,"status":"failed"`, `,"error":{"message":"failed"}`, `,"incomplete_details":{"reason":"max_output_tokens"}`} {
		t.Run(extra, func(t *testing.T) {
			terminal := `{"type":"response.completed","response":{"id":"r","output":[` + b + `]` + extra + `}}`
			got := collectStream(t, append(frames, terminal)...)
			if extra != "" && extra != `,"status":"completed"` {
				requireTerminalError(t, got)
				return
			}
			require.Len(t, got, 1)
			require.Nil(t, got[0].Error)
			require.JSONEq(t, "["+a+","+b+"]", string(got[0].Choices[0].Message.ProviderData.Payload))
		})
	}
}

func TestStreamCallSelectionDiagnostics(t *testing.T) {
	const a = `{"type":"function_call","call_id":"a","name":"calculator","arguments":"{\"a\":1}"}`
	const b = `{"type":"function_call","id":"fc_b","call_id":"b","name":"calculator","arguments":"{\"a\":2}"}`
	const done = `{"type":"response.output_item.done","output_index":0,"item":` + a + `}`
	const doneB = `{"type":"response.output_item.done","output_index":1,"item":` + b + `}`
	const invalid = `{"type":"response.output_item.done","output_index":-1,"item":` + a + `}`
	const delta = `{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_b","delta":"{"}`
	const terminal = `{"type":"response.completed","response":{"id":"r","status":"completed","output":[` + a + `,` + b + `]}}`
	const ambiguous = "openai/responses: selected=terminal reason=ambiguous_positions"
	const skipped = "openai/responses: selected=done reason=missing_done skipped_slots=1"
	for _, tc := range []struct {
		name   string
		events []string
		calls  int
		want   []string
	}{
		{"negative index", []string{invalid, terminal}, 2, []string{ambiguous}},
		{"duplicate index", []string{done, done, terminal}, 2, []string{ambiguous}},
		{"missing done", []string{done, delta, terminal}, 1, []string{skipped}},
		{"terminal only", []string{terminal}, 2, nil},
		{"both done", []string{done, delta, doneB, terminal}, 2, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs []string
			previous := log.DebugfContext
			t.Cleanup(func() { log.DebugfContext = previous })
			log.DebugfContext = func(_ context.Context, format string, args ...any) {
				logs = append(logs, fmt.Sprintf(format, args...))
			}
			got := collectStream(t, tc.events...)
			require.Len(t, got, 1)
			require.Nil(t, got[0].Error)
			require.Len(t, got[0].Choices[0].Message.ToolCalls, tc.calls)
			require.Equal(t, tc.want, logs)
		})
	}
}

func TestStreamCompletedEventStatusDoesNotChooseOutput(t *testing.T) {
	const a = `{"type":"function_call","id":"fc_a","call_id":"a","name":"calculator","arguments":"{\"a\":1}"}`
	const b = `{"type":"function_call","id":"fc_b","call_id":"b","name":"calculator","arguments":"{\"a\":2}"}`
	const c = `{"type":"function_call","id":"fc_c","call_id":"c","name":"calculator","arguments":"{\"a\":3}"}`
	const changed = `{"type":"function_call","id":"fc_b","call_id":"b","name":"calculator","arguments":"{\"a\":99}"}`
	const message = `{"type":"message","id":"m","role":"assistant","status":"completed","content":[{"type":"output_text","text":"calculating"}]}`
	const invalid = `{"type":"function_call","name":"calculator","arguments":"{}"}`
	for _, tt := range []struct {
		name                 string
		done, terminal, want []string
	}{
		{"terminal omits both done calls", []string{a, message, b}, []string{message, c}, []string{a, message, b}},
		{"same number of items", []string{a, message, b}, []string{changed, message, c}, []string{a, message, b}},
		{"more items in terminal", []string{message, b}, []string{changed, message, c}, []string{message, b}},
		{"terminal only", nil, []string{message, c}, []string{message, c}},
		{"no usable done calls", []string{message, invalid}, []string{message, c}, []string{message, c}},
		{"id and done only", []string{a, message, b}, nil, []string{a, message, b}},
		{"id only with no observed output", nil, nil, nil},
		{"empty output with no observed output", nil, []string{}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var frames []string
			for i := len(tt.done) - 1; i >= 0; i-- {
				frames = append(frames, fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, i, tt.done[i]))
			}
			response := `{"id":"r"`
			if tt.terminal != nil {
				response += `,"error":null,"incomplete_details":null,"output":[` + strings.Join(tt.terminal, ",") + "]"
			}
			got := collectStream(t, append(frames, `{"type":"response.completed","response":`+response+`}}`)...)
			require.Len(t, got, 1)
			final := got[0]
			require.Nil(t, final.Error)
			require.True(t, final.Done)
			require.Equal(t, "r", final.ID)
			msg := final.Choices[0].Message
			if len(tt.want) == 0 {
				require.Empty(t, msg.ToolCalls)
				require.Empty(t, msg.Content)
				require.Nil(t, msg.ProviderData)
				return
			}
			require.JSONEq(t, "["+strings.Join(tt.want, ",")+"]", string(msg.ProviderData.Payload))
		})
	}
}

func TestStreamCompletedEventRejectsContradictoryOrMalformedEnvelope(t *testing.T) {
	const call = `{"type":"function_call","id":"fc","call_id":"c","name":"calculator","arguments":"{}"}`
	const output = `,"output":[` + call + `]`
	const done = `{"type":"response.output_item.done","output_index":0,"item":` + call + `}`
	const preview = `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc","delta":"{}"}`
	for _, tt := range []struct {
		name, response string
		frame          string
	}{
		{"missing id", `{"output":[` + call + `]}`, ""},
		{"null id", `{"id":null` + output + `}`, done},
		{"numeric id", `{"id":123}`, done},
		{"empty id", `{"id":""}`, done},
		{"blank id", `{"id":"  "}`, done},
		{"null status", `{"id":"r","status":null` + output + `}`, done},
		{"empty status", `{"id":"r","status":""` + output + `}`, done},
		{"failed status", `{"id":"r","status":"failed"` + output + `}`, done},
		{"incomplete status", `{"id":"r","status":"incomplete"` + output + `}`, done},
		{"in-progress status", `{"id":"r","status":"in_progress"` + output + `}`, done},
		{"missing status with error", `{"id":"r","error":{"message":"failed"}` + output + `}`, done},
		{"missing status with incomplete details", `{"id":"r","incomplete_details":{"reason":"max_output_tokens"}` + output + `}`, done},
		{"completed status with terminal-only error", `{"id":"r","status":"completed","error":{"message":"failed"}` + output + `}`, ""},
		{"completed status with terminal-only incomplete details", `{"id":"r","status":"completed","incomplete_details":{"reason":"max_output_tokens"}` + output + `}`, ""},
		{"null output", `{"id":"r","output":null}`, done},
		{"object output", `{"id":"r","output":{}}`, done},
		{"string output", `{"id":"r","output":"[]"}`, done},
		{"invalid output item", `{"id":"r","output":[null]}`, ""},
		{"preview without a complete item", `{"id":"r"}`, preview},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var frames []string
			if tt.frame != "" {
				frames = append(frames, tt.frame)
			}
			terminal := `{"type":"response.completed","response":` + tt.response + `}`
			requireTerminalError(t, collectStream(t, append(frames, terminal)...))
		})
	}
	for _, kind := range []string{"response.failed", "response.incomplete", "response.cancelled", "error"} {
		t.Run(kind, func(t *testing.T) {
			terminal := fmt.Sprintf(`{"type":%q,"response":{"id":"r"%s}}`, kind, output)
			requireTerminalError(t, collectStream(t, done, terminal))
		})
	}
}

func TestStreamEmptyCompletionWithoutOutputStaysValid(t *testing.T) {
	got := collectStream(t,
		`{"type":"response.created","response":{"id":"resp_empty","status":"in_progress","created_at":1700000000,"output":[]}}`,
		`{"type":"response.in_progress","response":{"id":"resp_empty","status":"in_progress","output":[]}}`,
		`{"type":"keepalive"}`,
		`{"type":"response.output_item.done","item":{}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{}}`,
		`{"type":"response.output_text.delta","delta":""}`,
		`{"type":"response.refusal.delta","delta":""}`,
		`{"type":"response.reasoning_summary_text.delta","delta":""}`,
		`{"type":"response.reasoning_text.delta","delta":""}`,
		`{"type":"response.function_call_arguments.delta","delta":""}`,
		`{"type":"response.completed","response":{"id":"resp_empty","status":"completed","created_at":1700000000,"output":[]}}`,
	)
	require.Len(t, got, 1)
	final := got[0]
	require.Nil(t, final.Error)
	require.True(t, final.Done)
	require.False(t, final.IsPartial)
	require.Empty(t, final.Choices[0].Message.Content)
	require.Empty(t, final.Choices[0].Message.ReasoningContent)
	require.Empty(t, final.Choices[0].Message.ToolCalls)
	require.Nil(t, final.Choices[0].Message.ProviderData)
	require.NotNil(t, final.Choices[0].FinishReason)
	require.Equal(t, "stop", *final.Choices[0].FinishReason)
}

// The completed event is the commit boundary. A done item is the smallest
// complete unit that may be used when that event omits its output snapshot.
func TestStreamDoneItemsWithoutRepeatedOutput(t *testing.T) {
	const message = `{"type":"message","id":"msg","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hello"}]}`
	const call = `{"type":"function_call","id":"fc","call_id":"call_1","name":"calculator","arguments":"{}"}`
	const indexedMessage = `{"type":"response.output_item.done","output_index":0,"item":` + message + `}`
	const unindexedCall = `{"type":"response.output_item.done","item":` + call + `}`
	const minimalTerminal = `{"type":"response.completed","response":{"id":"r"}}`
	for _, tc := range []struct {
		name   string
		events []string
	}{
		{"indexed, done out of order", []string{
			`{"type":"response.output_item.done","output_index":1,"item":` + call + `}`,
			`{"type":"response.output_text.delta","output_index":0,"delta":"earlier"}`,
			`{"type":"response.vendor.trace","output_index":9,"item_id":"unknown"}`,
			indexedMessage, emptyCompletedEvent,
		}},
		{"unindexed done events, terminal only carries ID", []string{
			`{"type":"response.output_item.done","item":` + message + `}`,
			unindexedCall, minimalTerminal,
		}},
		{"preview identified by item ID, independent of call ID", []string{
			`{"type":"response.function_call_arguments.delta","item_id":"fc","delta":"{"}`,
			indexedMessage, `{"type":"response.output_item.done","output_index":1,"item":` + call + `}`, minimalTerminal,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := collectStream(t, tc.events...)
			final := got[len(got)-1]
			require.Nil(t, final.Error)
			require.True(t, final.Done)
			msg := final.Choices[0].Message
			require.Equal(t, "hello", msg.Content)
			require.Len(t, msg.ToolCalls, 1)
			require.Equal(t, "call_1", msg.ToolCalls[0].ID)
			require.JSONEq(t, "["+message+","+call+"]", string(msg.ProviderData.Payload))
		})
	}
}

func TestStreamDoneItemsMustCoverObservedOutput(t *testing.T) {
	const call = `{"type":"function_call","id":"fc1","call_id":"one","name":"calculator","arguments":"{}"}`
	const other = `{"type":"function_call","id":"fc2","call_id":"two","name":"calculator","arguments":"{}"}`
	const done = `{"type":"response.output_item.done","output_index":0,"item":` + call + `}`
	for _, tc := range []struct {
		name  string
		event string
	}{
		{"added-only sibling", `{"type":"response.output_item.added","output_index":1,"item":` + other + `}`},
		{"content-part-only sibling", `{"type":"response.content_part.added","output_index":1,"item_id":"fc2","part":{"type":"output_text","text":""}}`},
		{"delta-only sibling", `{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{"}`},
		{"unindexed unresolved sibling", `{"type":"response.function_call_arguments.delta","item_id":"fc2","delta":"{"}`},
		{"unattributable preview", `{"type":"response.output_text.delta","delta":"partial"}`},
		{"duplicate slot with conflicting call", `{"type":"response.output_item.done","output_index":0,"item":` + other + `}`},
		{"mixed indexed and unindexed done", `{"type":"response.output_item.done","item":` + other + `}`},
		{"sparse index", `{"type":"response.output_item.done","output_index":2147483647,"item":` + other + `}`},
		{"negative index", `{"type":"response.output_item.done","output_index":-1,"item":` + other + `}`},
		{"null is not an omitted index", `{"type":"response.output_item.done","output_index":null,"item":` + other + `}`},
		{"message explicitly incomplete", `{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"m","role":"assistant","status":"incomplete","content":[]}}`},
		{"message status explicitly null", `{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"m","role":"assistant","status":null,"content":[]}}`},
		{"message text part has no text", `{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"m","role":"assistant","status":"completed","content":[{"type":"output_text"}]}}`},
		{"message lacks content and status", `{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"m","role":"assistant"}}`},
		{"call lacks required call ID", `{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"fc2","name":"calculator","arguments":"{}"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireTerminalError(t, collectStream(t, done, tc.event, emptyCompletedEvent))
		})
	}
	for _, response := range []string{
		`{"id":"r","status":"failed"}`, `{"id":"r","status":"in_progress"}`, `{"id":"r","status":null}`, `{"id":"r","status":""}`,
		`{"id":"r","error":{"message":"failed"}}`, `{"id":"r","error":"bad"}`, `{"id":"r","incomplete_details":{"reason":"max_output_tokens"}}`,
		`{"id":"r","status":"completed","error":{"message":"failed"}}`, `{"id":"r","status":"completed","incomplete_details":{"reason":"max_output_tokens"}}`,
		`{"id":"r","status":"completed","output":null}`, `{}`,
	} {
		t.Run(response, func(t *testing.T) {
			requireTerminalError(t, collectStream(t, done, `{"type":"response.completed","response":`+response+`}`))
		})
	}
}

func TestStreamFailureAfterOutputStaysTerminal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []string
		want   string
	}{
		{name: "failed", events: []string{
			`{"type":"response.output_text.delta","delta":"hello"}`,
			`{"type":"response.failed","response":{"id":"r","status":"failed","error":{"message":"failed"}}}`,
		}, want: "failed"},
		{name: "incomplete", events: []string{
			`{"type":"response.refusal.delta","delta":"no"}`,
			`{"type":"response.incomplete","response":{"id":"r","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`,
		}, want: "responses request was incomplete"},
		{name: "cancelled", events: []string{
			`{"type":"response.reasoning_text.delta","delta":"hidden"}`,
			`{"type":"response.cancelled","response":{"id":"r","status":"cancelled"}}`,
		}, want: "responses request was cancelled"},
		{name: "eof", events: []string{
			`{"type":"response.function_call_arguments.delta","delta":"{\"a\":1}"}`,
		}, want: "stream ended before a terminal response event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			respErr := requireTerminalError(t, collectStream(t, tc.events...))
			require.Contains(t, respErr.Message, tc.want)
			require.NotContains(t, respErr.Message, "empty after streamed output")
		})
	}
}

func collectStream(t *testing.T, events ...string) []*model.Response {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeSSE(w, events...)
	}))
	t.Cleanup(srv.Close)
	m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL), WithOpenAIOptions(option.WithMaxRetries(0)))
	ch, err := m.GenerateContent(context.Background(), &model.Request{
		Messages:         []model.Message{model.NewUserMessage("hi")},
		GenerationConfig: model.GenerationConfig{Stream: true},
	})
	require.NoError(t, err)
	return collect(t, ch)
}

func messageContent(resp *model.Response) string {
	if resp == nil || len(resp.Choices) == 0 {
		return ""
	}
	return resp.Choices[0].Message.Content
}

func TestCompletedStreamKeepsUnparsedFunctionArguments(t *testing.T) {
	const first = `{"type":"function_call","call_id":"first","name":"lookup","arguments":"{"}`
	const second = `{"type":"function_call","call_id":"second","name":"lookup","arguments":"{}"}`
	const batch = "[" + first + "," + second + "]"
	events := collectStream(t,
		`{"type":"response.output_item.done","output_index":0,"item":`+first+`}`,
		`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{"}`,
		`{"type":"response.output_item.done","output_index":1,"item":`+second+`}`,
		`{"type":"response.completed","response":{"id":"r","status":"completed","output":`+batch+`}}`)
	require.Len(t, events, 1, "partial argument fragments must never become executable")
	require.Nil(t, events[0].Error)
	message := events[0].Choices[0].Message
	require.NotNil(t, message.ProviderData)
	require.JSONEq(t, batch, string(message.ProviderData.Payload))
	require.Len(t, message.ToolCalls, 2)
	require.Equal(t, "{", string(message.ToolCalls[0].Function.Arguments))
	require.Equal(t, "{}", string(message.ToolCalls[1].Function.Arguments))
}
