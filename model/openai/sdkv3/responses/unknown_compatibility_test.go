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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func TestUnknownNativeFieldsSurviveMessageJSONAndNextInput(t *testing.T) {
	const nativeItem = `{"type":"reasoning","id":"rs_future","status":"completed","summary":[],"encrypted_content":"opaque-state","future_native":{"flag":true,"items":[1,"x"]}}`
	const nativeOutput = `[` + nativeItem + `]`
	var calls int
	var nextInput json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp_1","status":"completed","output":`+nativeOutput+`}`)
			return
		}
		var request struct {
			Input json.RawMessage `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode continued request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		nextInput = request.Input
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_2","status":"completed","output":[]}`)
	}))
	defer srv.Close()

	m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL))
	first, err := m.GenerateContent(context.Background(), &model.Request{Messages: []model.Message{model.NewUserMessage("start")}})
	require.NoError(t, err)
	firstResult := collect(t, first)
	require.Len(t, firstResult, 1)
	require.Nil(t, firstResult[0].Error)

	encoded, err := json.Marshal(firstResult[0].Choices[0].Message)
	require.NoError(t, err)
	var restored model.Message
	require.NoError(t, json.Unmarshal(encoded, &restored))
	require.NotNil(t, restored.ProviderData)
	payload := restored.ProviderData.Payload
	require.Equal(t, nativeOutput, string(payload), "Message JSON must retain opaque fields in the provider payload")

	continued, err := m.GenerateContent(context.Background(), &model.Request{Messages: []model.Message{
		model.NewUserMessage("start"),
		restored,
		model.NewUserMessage("continue"),
	}})
	require.NoError(t, err)
	require.Nil(t, collect(t, continued)[0].Error)
	require.Equal(t, 2, calls)
	var inputItems []json.RawMessage
	require.NoError(t, json.Unmarshal(nextInput, &inputItems))
	require.Len(t, inputItems, 3)
	require.Equal(t, nativeItem, string(inputItems[1]), "the next request must send the complete native item unchanged")
}

func TestUnknownOutputReplaySurfacesProviderRejection(t *testing.T) {
	const record = `{"type":"vendor_state","data":{"n":9007199254740993}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(body), record) {
			t.Errorf("expected original record in request, got %s (read error %v)", body, err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"state expired","type":"invalid_request_error","code":"expired_state"}}`)
	}))
	defer srv.Close()

	m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL))
	msg := model.NewAssistantMessage("")
	msg.ProviderData = &model.ProviderData{
		Protocol: responseProvider, Model: "gpt-5", Payload: json.RawMessage("[" + record + "]"),
	}
	ch, err := m.GenerateContent(context.Background(), &model.Request{
		Messages: []model.Message{msg, model.NewUserMessage("continue")},
	})
	require.NoError(t, err)
	respErr := requireTerminalError(t, collect(t, ch))
	require.Equal(t, "state expired", respErr.Message)
	require.NotNil(t, respErr.Code)
	require.Equal(t, "expired_state", *respErr.Code)
}

func TestKeepaliveAndUnknownStreamExtensionsAreNotProjected(t *testing.T) {
	const keepalive = `{"type":"keepalive","cursor":{"sequence":7}}`
	const extension = `{"type":"response.vendor.trace","cursor":{"opaque":"v1"},"item":{"type":"function_call","id":"fc_fake","call_id":"call_fake","name":"calculator","arguments":"{}"}}`
	const message = `{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"answer"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeSSE(w,
			keepalive,
			extension,
			`{"type":"response.output_text.delta","delta":"preview"}`,
			`{"type":"response.output_item.done","output_index":0,"item":`+message+`}`,
			`{"type":"response.completed","response":{"id":"resp_stream","status":"completed","output":[`+message+`]}}`,
		)
	}))
	defer srv.Close()
	m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL))
	ch, err := m.GenerateContent(context.Background(), &model.Request{
		Messages:         []model.Message{model.NewUserMessage("hi")},
		GenerationConfig: model.GenerationConfig{Stream: true},
	})
	require.NoError(t, err)
	got := collect(t, ch)
	require.Len(t, got, 2, "keepalive and extension events do not create model responses")
	for _, response := range got {
		require.NotNil(t, response)
		require.NotEmpty(t, response.Choices)
		require.Empty(t, response.Choices[0].Message.ToolCalls, "unknown extension fields must never become executable calls")
	}
	require.True(t, got[0].IsPartial)
	require.Equal(t, "preview", got[0].Choices[0].Delta.Content)
	require.Nil(t, got[0].Choices[0].Message.ProviderData)
	require.Nil(t, got[1].Error)
	require.True(t, got[1].Done)
	require.NotNil(t, got[1].Choices[0].Message.ProviderData)
}

func TestStreamSkipsUndecodableEvents(t *testing.T) {
	const done = `{"type":"response.output_item.done","item":{"type":"message","id":"m","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello world"}]}}`
	var logs []string
	previous := log.DebugfContext
	t.Cleanup(func() { log.DebugfContext = previous })
	log.DebugfContext = func(_ context.Context, format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}
	got := collectStream(t,
		": PING",
		"relay processing request",
		`{"type":"response.output_text.delta","delta":"hello"}`,
		`{"type":"response.output_text.delta","delta":" world`,
		done, emptyCompletedEvent,
		`{"type":"error","message":"late error after completion"}`,
	)
	require.Len(t, got, 2)
	require.True(t, got[0].IsPartial)
	require.Equal(t, "hello", got[0].Choices[0].Delta.Content)
	require.Nil(t, got[1].Error)
	require.True(t, got[1].Done)
	require.Equal(t, "hello world", messageContent(got[1]))
	require.Equal(t, []string{
		"openai/responses: skipped stream event reason=json_decode_failed payload_bytes=6",
		"openai/responses: skipped stream event reason=json_decode_failed payload_bytes=24",
		"openai/responses: skipped stream event reason=json_decode_failed payload_bytes=52",
	}, logs, "diagnostics must not include provider payloads")
}

func TestStreamUsesJSONTypeForNamedSSEEvents(t *testing.T) {
	const preview = `data: {"type":"response.output_text.delta","delta":"hello"}` + "\n\n"
	const plain = "event: error\ndata: upstream timeout\n\n"
	const typed = "event: error\n" + `data: {"type":"error","code":"server_error","message":"upstream timeout"}` + "\n\n"
	const done = `data: {"type":"response.output_item.done","item":{"type":"message","id":"m","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello world"}]}}` + "\n\n"
	const completed = "data: " + emptyCompletedEvent + "\n\n"
	const broken = "event: response.output_text.delta\n" + `data: {"type":"response.output_text.delta","delta":` + "\n\n"
	for _, tc := range []struct {
		name, stream, wantErr string
		wantEmpty             bool
	}{
		{"plain text then completion", preview + plain + done + completed, "", false},
		{"damaged named text delta", preview + broken + done + completed, "", false},
		{"damaged text only", broken + completed, "", true},
		{"plain text then EOF", preview + plain, "stream ended before a terminal response event", false},
		{"typed error then completion", preview + typed + completed, "upstream timeout", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.stream)
			}))
			t.Cleanup(srv.Close)
			m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL))
			ch, err := m.GenerateContent(context.Background(), &model.Request{
				Messages:         []model.Message{model.NewUserMessage("hi")},
				GenerationConfig: model.GenerationConfig{Stream: true},
			})
			require.NoError(t, err)
			got := collect(t, ch)
			if tc.wantEmpty {
				require.Len(t, got, 1)
				checkEmptyStreamCompletion(t, got[0])
				return
			}
			require.Len(t, got, 2)
			require.True(t, got[0].IsPartial)
			require.Equal(t, "hello", got[0].Choices[0].Delta.Content)
			if tc.wantErr != "" {
				require.Contains(t, requireTerminalError(t, got).Message, tc.wantErr)
				return
			}
			require.True(t, got[1].Done)
			require.Nil(t, got[1].Error)
			require.Equal(t, "hello world", messageContent(got[1]))
		})
	}
}

func TestStreamDecodeFailureDoesNotMaskTerminalErrors(t *testing.T) {
	requireTerminalError(t, collectStream(t, "PING", `{"error":{"message":"request denied"}}`, emptyCompletedEvent))
	for _, tc := range []struct{ name, frame, want string }{
		{"broken completion", `{"type":"response.completed","response":{`, "stream ended before a terminal response event"},
		{"invalid completion", `{"type":"response.completed","response":{"id":"r","status":"completed","error":{"message":"failed"}}}`, "contains error or incomplete details"},
		{"typed error", `{"type":"error","message":"request denied"}`, "request denied"},
		{"missing type", `{"delta":"missing type"}`, "stream event has no type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := collectStream(t, "not a JSON event", tc.frame)
			require.Contains(t, requireTerminalError(t, got).Message, tc.want)
		})
	}
}

func TestUndecodableEventDoesNotMaskStreamReadError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1024")
		writeSSE(w, "not a JSON event")
		// Finish with fewer bytes than promised so the response body reports a read error.
	}))
	t.Cleanup(srv.Close)
	m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL))
	ch, err := m.GenerateContent(context.Background(), &model.Request{
		Messages:         []model.Message{model.NewUserMessage("hi")},
		GenerationConfig: model.GenerationConfig{Stream: true},
	})
	require.NoError(t, err)
	got := collect(t, ch)
	require.Contains(t, requireTerminalError(t, got).Message, "read stream: unexpected EOF")
}

func TestInvalidOutputAndUnknownContentFailForStreamingAndNonStreaming(t *testing.T) {
	for _, tc := range []struct {
		name string
		item string
		want string
	}{
		{
			name: "blank output type",
			item: `{"type":"  ","call_id":"call_fake","name":"calculator","arguments":"{}"}`,
			want: `output item has an empty type`,
		},
		{
			name: "conflicting approval type",
			item: `{"type":"mcp_approval_response","approval_request_id":"a","approve":true,"Type":"vendor"}`,
			want: "ambiguous output item type",
		},
		{
			name: "duplicate type before filling message status",
			item: `{"type":"message","type":"message","id":"m","role":"assistant","content":[{"type":"output_text","text":"hi"}]}`,
			want: "ambiguous output item type",
		},
		{
			name: "explicitly unfinished message",
			item: `{"type":"message","role":"assistant","status":"incomplete","content":[]}`,
			want: "want completed",
		},
		{
			name: "unfinished function",
			item: `{"type":"function_call","call_id":"c","name":"lookup","arguments":"{}","status":"in_progress"}`,
			want: "want completed",
		},
		{
			name: "unfinished client search",
			item: `{"type":"tool_search_call","execution":"client","call_id":"s","status":"failed","arguments":{}}`,
			want: "want completed",
		},
		{
			name: "nested content part",
			item: `{"type":"message","id":"msg_future","status":"completed","role":"assistant","content":[{"type":"future_part","opaque":{"value":1}}]}`,
			want: `message item "msg_future" has unsupported content type "future_part"`,
		},
	} {
		for _, streaming := range []bool{false, true} {
			name := "non-streaming"
			if streaming {
				name = "streaming"
			}
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				output := `[` + tc.item + `]`
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if streaming {
						writeSSE(w,
							`{"type":"response.output_text.delta","output_index":0,"delta":"preview"}`,
							`{"type":"response.output_item.done","output_index":0,"item":`+tc.item+`}`,
							emptyCompletedEvent,
						)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"resp_bad","status":"completed","output":`+output+`}`)
				}))
				defer srv.Close()
				m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL))
				ch, err := m.GenerateContent(context.Background(), &model.Request{
					Messages:         []model.Message{model.NewUserMessage("hi")},
					GenerationConfig: model.GenerationConfig{Stream: streaming},
				})
				require.NoError(t, err)
				respErr := requireTerminalError(t, collect(t, ch))
				require.Contains(t, respErr.Message, tc.want)
			})
		}
	}
}

func TestUnknownTerminalExtensionDoesNotCommitResponse(t *testing.T) {
	const unknownTerminal = `{"type":"response.vendor.completed","response":{"id":"resp_future","status":"completed","output":[{"type":"function_call","id":"fc_fake","call_id":"call_fake","name":"calculator","arguments":"{}"}]}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeSSE(w, unknownTerminal)
	}))
	defer srv.Close()
	m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL))
	ch, err := m.GenerateContent(context.Background(), &model.Request{
		Messages:         []model.Message{model.NewUserMessage("hi")},
		GenerationConfig: model.GenerationConfig{Stream: true},
	})
	require.NoError(t, err)
	respErr := requireTerminalError(t, collect(t, ch))
	require.Contains(t, respErr.Message, "stream ended before a terminal response event")
}

func TestCompletedStreamWithNullStatusDoesNotBecomeSuccessful(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeSSE(w, `{"type":"response.completed","response":{"id":"resp_malformed","status":null,"output":[]}}`)
	}))
	defer srv.Close()
	m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL))
	ch, err := m.GenerateContent(context.Background(), &model.Request{
		Messages:         []model.Message{model.NewUserMessage("hi")},
		GenerationConfig: model.GenerationConfig{Stream: true},
	})
	require.NoError(t, err)
	respErr := requireTerminalError(t, collect(t, ch))
	require.Contains(t, respErr.Message, "responses request did not complete")
}
