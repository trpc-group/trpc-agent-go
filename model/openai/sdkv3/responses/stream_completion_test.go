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
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const emptyCompletedEvent = `{"type":"response.completed","response":{"id":"resp_terminal","status":"completed","created_at":1700000000,"output":[]}}`

func TestStreamPreviewsDoNotCommitWithoutDone(t *testing.T) {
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
				require.Len(t, got, 2)
				preview := got[0]
				require.True(t, preview.IsPartial)
				require.False(t, preview.Done)
				require.Nil(t, preview.Error)
				require.Equal(t, tc.wantContent, preview.Choices[0].Delta.Content)
				require.Equal(t, tc.wantReasoning, preview.Choices[0].Delta.ReasoningContent)
			}
			checkEmptyStreamCompletion(t, got[len(got)-1])
		})
	}
}

func checkEmptyStreamCompletion(t *testing.T, final *model.Response) {
	t.Helper()
	require.Nil(t, final.Error)
	require.True(t, final.Done)
	require.False(t, final.IsPartial)
	require.Len(t, final.Choices, 1)
	msg := final.Choices[0].Message
	require.Empty(t, msg.Content)
	require.Empty(t, msg.ReasoningContent)
	require.Empty(t, msg.ToolCalls)
	require.Nil(t, msg.ProviderData)
	require.NotNil(t, final.Choices[0].FinishReason)
	require.Equal(t, "stop", *final.Choices[0].FinishReason)
}

func TestStreamIgnoresTerminalOutput(t *testing.T) {
	const call = `{"type":"function_call","call_id":"c","name":"calculator","arguments":"{}"}`
	const done = `{"type":"response.output_item.done","item":` + call + `}`
	const message = `{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"final"}]}`
	const search = `{"type":"tool_search_call","execution":"client","call_id":"s","arguments":{}}`
	const reasoning = `{"type":"reasoning","id":"rs","summary":[],"encrypted_content":"terminal-only"}`
	for _, tc := range []struct {
		name, output string
	}{
		{"null", `null`},
		{"object", `{}`},
		{"string", `"[]"`},
		{"null item", `[null]`},
		{"unknown item", `[{"type":"unknown"}]`},
		{"unknown content", `[{"type":"message","content":[{"type":"unknown"}]}]`},
		{"supported items", `[` + message + `,` + call + `,` + search + `,` + reasoning + `]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			terminal := `{"type":"response.completed","response":{"id":"r","status":"completed","output":` + tc.output + `,"usage":{"total_tokens":7}}}`
			got := collectStream(t, `{"type":"response.output_text.delta","delta":"preview"}`, terminal)
			require.Len(t, got, 2)
			require.Equal(t, "preview", got[0].Choices[0].Delta.Content)
			checkEmptyStreamCompletion(t, got[1])
			require.Equal(t, "r", got[1].ID)
			require.NotNil(t, got[1].Usage)
			require.Equal(t, 7, got[1].Usage.TotalTokens)

			got = collectStream(t, done, terminal)
			require.Len(t, got, 1)
			require.Nil(t, got[0].Error)
			msg := got[0].Choices[0].Message
			require.Len(t, msg.ToolCalls, 1)
			require.NotNil(t, msg.ProviderData)
			require.JSONEq(t, "["+call+"]", string(msg.ProviderData.Payload))
		})
	}
}

func TestStreamSkipsFunctionCallWithoutStringCallID(t *testing.T) {
	for _, field := range []string{``, `,"call_id":null`, `,"call_id":42`, `,"call_id":false`} {
		item := `{"type":"function_call","id":"fc","name":"f","arguments":"{}"` + field + `}`
		got := collectStream(t, `{"type":"response.output_item.done","item":`+item+`}`, emptyCompletedEvent)
		require.Len(t, got, 1)
		checkEmptyStreamCompletion(t, got[0])
	}
}

func TestStreamOnlyCommitsDoneItems(t *testing.T) {
	call := func(id, args string) string {
		return fmt.Sprintf(`{"type":"function_call","call_id":%q,"name":"f","arguments":%q}`, id, args)
	}
	a, b, c := call("a", `{"n":1}`), call("b", `{"n":2}`), call("c", `{"n":3}`)
	changed, bad := call("b", `{"n":99}`), call("b", "{")
	const msg = `{"type":"message","id":"m","status":"completed","role":"assistant","content":[{"type":"output_text","text":"retained"}]}`
	const reason = `{"type":"reasoning","id":"r","summary":[]}`
	const unresolved = `{"type":"function_call","call_id":"a","namespace":"not_in_request","name":"f","arguments":"{}"}`
	for _, tt := range []struct {
		name    string
		done    []string
		output  []string
		wantErr bool
	}{
		{"terminal reasoning is ignored", []string{a, b, c}, []string{reason, msg, changed}, false},
		{"all calls omitted but text repeated", []string{msg, a, b}, []string{msg}, false},
		{"full membership uses done arguments", []string{a, b}, []string{a, changed}, false},
		{"crossed gaps use only done calls", []string{a, b}, []string{changed, c}, false},
		{"reordered calls use done order", []string{a, b, c}, []string{c, a}, false},
		{"completed mixed chronology uses done order", []string{a, msg, b}, []string{changed, msg, c}, false},
		{"terminal-only text is ignored", []string{a, b}, []string{changed, msg, c}, false},
		{"duplicate done IDs fail validation", []string{a, a, b}, []string{b}, true},
		{"empty call ID fails validation", []string{a, call("", "{}"), c}, []string{c}, true},
		{"unknown namespace retains the done batch", []string{unresolved, b}, []string{changed, c}, false},
		{"bad argument contents do not supersede trustworthy done", []string{a, b}, []string{bad}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var events []string
			for _, item := range tt.done {
				events = append(events, `{"type":"response.output_item.done","item":`+item+`}`)
			}
			terminal := `{"type":"response.completed","response":{"id":"r","status":"completed","output":[` + strings.Join(tt.output, ",") + `]}}`
			got := collectStream(t, append(events, terminal)...)
			if tt.wantErr {
				requireTerminalError(t, got)
				return
			}
			require.Len(t, got, 1)
			require.Nil(t, got[0].Error)
			require.JSONEq(t, "["+strings.Join(tt.done, ",")+"]", string(got[0].Choices[0].Message.ProviderData.Payload))
		})
	}
}

func TestStreamUsesDoneMessageAndInfersOnlyMissingStatus(t *testing.T) {
	const message = `{"type":"message","id":"m","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"same","annotations":[]}],"provider_extra":{"exact":9007199254740993}}`
	completed := `{"status":"completed",` + message[1:]
	changed := strings.Replace(completed, `"same"`, `"changed"`, 1)
	terminal := `{"type":"response.completed","response":{"id":"r","status":"completed","output":[` + changed + `]}}`
	for _, item := range []string{message, completed} {
		got := collectStream(t, `{"type":"response.output_item.done","item":`+item+`}`, terminal)
		require.Len(t, got, 1)
		require.Nil(t, got[0].Error)
		msg := got[0].Choices[0].Message
		require.Equal(t, "same", msg.Content)
		require.JSONEq(t, "["+completed+"]", string(msg.ProviderData.Payload))
		require.Contains(t, string(msg.ProviderData.Payload), "9007199254740993")
	}
	for _, invalid := range []string{
		strings.Replace(completed, `"completed"`, "null", 1),
		strings.Replace(completed, `"completed"`, `"incomplete"`, 1),
		strings.Replace(message, `"role":"assistant"`, `"role":"user"`, 1),
		strings.Replace(message, `"text":"same",`, "", 1),
	} {
		requireTerminalError(t, collectStream(t, `{"type":"response.output_item.done","item":`+invalid+`}`, terminal))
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
			require.JSONEq(t, "["+b+","+a+"]", string(got[0].Choices[0].Message.ProviderData.Payload))
		})
	}
}

func TestStreamDoneItemsIgnoreUnfinishedPreviewsAndIndexGaps(t *testing.T) {
	const a = `{"type":"function_call","call_id":"a","name":"calculator","arguments":"{}"}`
	const b = `{"type":"function_call","call_id":"b","name":"calculator","arguments":"{}"}`
	const first = `{"type":"response.output_item.done","output_index":1,"item":` + a + `}`
	for _, tc := range []struct{ name, frame, want string }{
		{"added sibling", `{"type":"response.output_item.added","output_index":2,"item":` + b + `}`, a},
		{"content part", `{"type":"response.content_part.added","output_index":0,"part":{"type":"output_text","text":""}}`, a},
		{"argument delta", `{"type":"response.function_call_arguments.delta","item_id":"fc2","delta":"{"}`, a},
		{"missing call ID", `{"type":"response.output_item.done","item":{"type":"function_call","id":"fc2","name":"calculator","arguments":"{}"}}`, a},
		{"numeric call ID", `{"type":"response.output_item.done","item":{"type":"function_call","call_id":42,"name":"calculator","arguments":"{}"}}`, a},
		{"unidentified item", `{"type":"response.output_item.done","item":{"vendor":{"state":"opaque"}}}`, a},
		{"text preview", `{"type":"response.output_text.delta","delta":"partial"}`, a},
		{"sparse index", `{"type":"response.output_item.done","output_index":2147483647,"item":` + b + `}`, a + "," + b},
		{"same index with distinct call IDs", `{"type":"response.output_item.done","output_index":1,"item":` + b + `}`, a + "," + b},
		{"mixed indexing", `{"type":"response.output_item.done","item":` + b + `}`, a + "," + b},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, response := range []string{`{"id":"r"}`, `{"id":"r","output":[]}`, `{"id":"r","status":"completed","output":[` + b + `]}`} {
				got := collectStream(t, first, tc.frame, `{"type":"response.completed","response":`+response+`}`)
				final := got[len(got)-1]
				require.Nil(t, final.Error)
				require.True(t, final.Done)
				require.Equal(t, "r", final.ID)
				require.JSONEq(t, "["+tc.want+"]", string(final.Choices[0].Message.ProviderData.Payload))
			}
		})
	}
}

func TestStreamCompletedEventRejectsContradictoryOrMalformedEnvelope(t *testing.T) {
	const call = `{"type":"function_call","id":"fc","call_id":"c","name":"calculator","arguments":"{}"}`
	const output = `,"output":[` + call + `]`
	const done = `{"type":"response.output_item.done","output_index":0,"item":` + call + `}`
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
	checkEmptyStreamCompletion(t, got[0])
}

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
		{"indexed, message received first", []string{
			`{"type":"response.output_text.delta","output_index":0,"delta":"earlier"}`,
			`{"type":"response.vendor.trace","output_index":9,"item_id":"unknown"}`,
			indexedMessage, `{"type":"response.output_item.done","output_index":1,"item":` + call + `}`,
			emptyCompletedEvent,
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

func TestStreamInvalidDoneItemsStillFail(t *testing.T) {
	const call = `{"type":"function_call","id":"fc1","call_id":"one","name":"calculator","arguments":"{}"}`
	const done = `{"type":"response.output_item.done","output_index":0,"item":` + call + `}`
	for _, tc := range []struct {
		name  string
		event string
	}{
		{"duplicate call ID", done},
		{"arguments must be a string", `{"type":"response.output_item.done","item":{"type":"function_call","call_id":"two","name":"calculator","arguments":{}}}`},
		{"message explicitly incomplete", `{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"m","role":"assistant","status":"incomplete","content":[]}}`},
		{"message status explicitly null", `{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"m","role":"assistant","status":null,"content":[]}}`},
		{"message text part has no text", `{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"m","role":"assistant","status":"completed","content":[{"type":"output_text"}]}}`},
		{"message lacks content and status", `{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"m","role":"assistant"}}`},
		{"blank call ID", `{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"fc2","call_id":" ","name":"calculator","arguments":"{}"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireTerminalError(t, collectStream(t, done, tc.event, emptyCompletedEvent))
		})
	}
	for _, response := range []string{
		`{"id":"r","status":"failed"}`, `{"id":"r","status":"in_progress"}`, `{"id":"r","status":null}`, `{"id":"r","status":""}`,
		`{"id":"r","error":{"message":"failed"}}`, `{"id":"r","error":"bad"}`, `{"id":"r","incomplete_details":{"reason":"max_output_tokens"}}`,
		`{"id":"r","status":"completed","error":{"message":"failed"}}`, `{"id":"r","status":"completed","incomplete_details":{"reason":"max_output_tokens"}}`,
		`{}`,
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
	return collectStreamWithOptions(t, nil, events...)
}

func collectStreamWithOptions(t *testing.T, opts []Option, events ...string) []*model.Response {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeSSE(w, events...)
	}))
	t.Cleanup(srv.Close)
	base := []Option{WithAPIKey("test"), WithBaseURL(srv.URL), WithOpenAIOptions(option.WithMaxRetries(0))}
	m := New("gpt-5", append(base, opts...)...)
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
