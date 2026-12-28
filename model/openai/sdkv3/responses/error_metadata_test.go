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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3/option"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const pendingFunctionCallEvents = `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_pending","status":"in_progress","call_id":"call_pending","name":"lookup","arguments":""}}`

func TestHTTPErrorMessageFallback(t *testing.T) {
	code, param := "invalid_value", "model"
	badInput := model.ResponseError{Message: "bad input", Type: model.ErrorTypeAPIError, Code: &code, Param: &param}
	for _, tc := range []struct {
		name        string
		status      int
		contentType string
		body        string
		want        model.ResponseError
	}{
		{
			name:        "plain text",
			status:      http.StatusBadGateway,
			contentType: "text/plain",
			body:        "private gateway diagnostic",
			want:        model.ResponseError{Message: "OpenAI API error: 502 Bad Gateway", Type: model.ErrorTypeAPIError},
		},
		{
			name:        "blank message keeps provider metadata",
			status:      http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":{"message":" \t ","type":"invalid_request_error","code":"invalid_value","param":"model","detail":"private gateway diagnostic"}}`,
			want: model.ResponseError{
				Message: "OpenAI API error: 400 Bad Request",
				Type:    "invalid_request_error",
				Code:    &code,
				Param:   &param,
			},
		},
		{
			name:        "reserved stop type maps to API error",
			status:      http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":{"message":"bad input","type":"stop_agent_error","code":"invalid_value","param":"model"}}`,
			want:        badInput,
		},
		{
			name:        "reserved callback type maps to API error",
			status:      http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":{"message":"bad input","type":"agent_callback_error","code":"invalid_value","param":"model"}}`,
			want:        badInput,
		},
		{
			name:        "nonblank message is not trimmed or replaced",
			status:      http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":{"message":"  bad input\n"}}`,
			want:        model.ResponseError{Message: "  bad input\n", Type: model.ErrorTypeAPIError},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			m := New("test-model", WithAPIKey("test"), WithBaseURL(srv.URL), WithOpenAIOptions(option.WithMaxRetries(0)))
			for _, mode := range []struct {
				name   string
				stream bool
			}{{"non-streaming", false}, {"streaming", true}} {
				t.Run(mode.name, func(t *testing.T) {
					ch, err := m.GenerateContent(context.Background(), &model.Request{
						Messages:         []model.Message{model.NewUserMessage("hi")},
						GenerationConfig: model.GenerationConfig{Stream: mode.stream},
					})
					require.NoError(t, err)
					got := collect(t, ch)
					require.Len(t, got, 1)
					respErr := requireTerminalError(t, got)
					require.Equal(t, tc.want.Message, respErr.Message)
					require.Equal(t, tc.want.Type, respErr.Type)
					require.Equal(t, tc.want.Code, respErr.Code)
					require.Equal(t, tc.want.Param, respErr.Param)
				})
			}
		})
	}
}

func TestStreamErrorEnvelope(t *testing.T) {
	const (
		preview   = `{"type":"response.output_text.delta","delta":"partial"}`
		extension = `{"type":"response.vendor.notice","error":{"message":"vendor notice"}}`
		callDone  = `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"call_pending","name":"lookup","arguments":"{}"}}`
		completed = `{"type":"response.completed","response":{"id":"r","status":"completed","output":[]}}`
	)
	noType := model.ResponseError{Message: "openai/responses: stream event has no type", Type: model.ErrorTypeAPIError}
	fallback := model.ResponseError{Message: "responses stream did not complete", Type: model.ErrorTypeAPIError}
	for _, tc := range []struct {
		name  string
		frame string
		want  model.ResponseError
	}{
		{"structured error", `{"error":{"message":"input unavailable","type":"invalid_request_error","code":"invalid_input","param":"input","detail":"not projected"}}`,
			model.ResponseError{Message: "input unavailable", Type: "invalid_request_error", Code: strPtr("invalid_input"), Param: strPtr("input")}},
		{"reserved stop type maps to API error", `{"error":{"message":"backend busy","type":"stop_agent_error","code":503,"param":"model"}}`,
			model.ResponseError{Message: "backend busy", Type: model.ErrorTypeAPIError, Code: strPtr("503"), Param: strPtr("model")}},
		{"reserved callback type alone maps to API error", `{"error":{"type":"agent_callback_error"}}`, fallback},
		{"typed error with only nested diagnostics", `{"type":"error","error":{"message":"No tool output found for video tool call call_1.","type":"invalid_request_error","param":"input","code":"validation_error"}}`,
			model.ResponseError{Message: "No tool output found for video tool call call_1.", Type: "invalid_request_error", Code: strPtr("validation_error"), Param: strPtr("input")}},
		{"typed error with nested numeric code", `{"type":"error","error":{"code":9007199254740993}}`,
			model.ResponseError{Message: fallback.Message, Type: model.ErrorTypeAPIError, Code: strPtr("9007199254740993")}},
		{"blank top-level message allows nested error", `{"type":"error","message":" \t ","error":{"message":"  bad input\n"}}`,
			model.ResponseError{Message: "  bad input\n", Type: model.ErrorTypeAPIError}},
		{"blank status and metadata allow nested error", `{"type":"error","response":{"status":" "},"code":"\t","param":" \n","error":{"message":"bad input","code":1.20e+3}}`,
			model.ResponseError{Message: "bad input", Type: model.ErrorTypeAPIError, Code: strPtr("1.20e+3")}},
		{"blank code preserves nonblank top-level param", `{"type":"error","code":" ","param":" input ","error":{"message":"private detail"}}`,
			model.ResponseError{Message: fallback.Message, Type: model.ErrorTypeAPIError, Param: strPtr(" input ")}},
		{"blank top-level message keeps top-level code", `{"type":"error","message":" \n ","code":"busy","error":{"message":"private detail"}}`,
			model.ResponseError{Message: fallback.Message, Type: model.ErrorTypeAPIError, Code: strPtr("busy")}},
		{"nonblank top-level message is preserved", `{"type":"error","message":"  busy\n","error":{"message":"private detail"}}`,
			model.ResponseError{Message: "  busy\n", Type: model.ErrorTypeAPIError}},
		{"blank nested message keeps metadata", `{"error":{"message":" \t ","type":"server_error","code":503,"param":"model"}}`,
			model.ResponseError{Message: fallback.Message, Type: "server_error", Code: strPtr("503"), Param: strPtr("model")}},
		{"only a blank nested message", `{"error":{"message":" \t "}}`, noType},
		{"blank nested metadata is omitted", `{"error":{"message":"bad input","type":" ","code":"\t","param":" "}}`,
			model.ResponseError{Message: "bad input", Type: model.ErrorTypeAPIError}},
		{"blank nested type and code do not identify an error", `{"error":{"type":" ","code":"\t","param":"input"}}`, noType},
		{"typed error with only a blank nested message", `{"type":"error","error":{"message":" \t "}}`, fallback},
		{"unusable top-level fields allow nested error", `{"type":"error","message":["private"],"code":{"detail":"private"},"param":false,"error":{"message":"bad input","param":"input"}}`,
			model.ResponseError{Message: "bad input", Type: model.ErrorTypeAPIError, Param: strPtr("input")}},
		{"invalid status allows nested error", `{"type":"error","response":{"status":{"detail":"private"}},"error":{"message":"bad input"}}`,
			model.ResponseError{Message: "bad input", Type: model.ErrorTypeAPIError}},
		{"response status takes precedence", `{"type":"error","response":{"status":"failed","error":{"message":"  request failed\n","code":"busy"}},"message":"ignored","error":{"message":"private detail"}}`,
			model.ResponseError{Message: "  request failed\n", Type: model.ErrorTypeAPIError, Code: strPtr("busy")}},
		{"status fallback keeps numeric code", `{"type":"error","response":{"status":"failed","error":{"message":"  ","code":1.20e+3}},"error":{"message":"private detail"}}`,
			model.ResponseError{Message: "responses request failed", Type: model.ErrorTypeAPIError, Code: strPtr("1.20e+3")}},
		{"status ignores non-string message and boolean code", `{"type":"error","response":{"status":"failed","error":{"message":{"detail":"private"},"code":false}}}`,
			model.ResponseError{Message: "responses request failed", Type: model.ErrorTypeAPIError}},
		{"valid top-level message ignores invalid siblings", `{"type":"error","message":"busy","code":false,"param":{"detail":"private"},"error":{"code":"private"}}`,
			model.ResponseError{Message: "busy", Type: model.ErrorTypeAPIError}},
		{"top-level numeric code keeps its spelling", `{"type":"error","message":123,"code":1.20e+3,"param":["private"],"error":{"message":"private detail"}}`,
			model.ResponseError{Message: fallback.Message, Type: model.ErrorTypeAPIError, Code: strPtr("1.20e+3")}},
		{"typed error with unusable detail", `{"type":"error","error":{"Message":"private detail"}}`, fallback},
		{"oversized typed error", `{"type":"error","error":{"message":"` + strings.Repeat("x", 16<<10) + `"}}`, fallback},
		{"large frame keeps top-level message", `{"type":"error","message":"busy","error":{"message":"` + strings.Repeat("x", 16<<10) + `"}}`,
			model.ResponseError{Message: "busy", Type: model.ErrorTypeAPIError}},
		{"typed code blocks private nested detail", `{"type":"error","code":"busy","error":{"message":"private detail","param":"private"}}`,
			model.ResponseError{Message: fallback.Message, Type: model.ErrorTypeAPIError, Code: strPtr("busy")}},
		{"typed param blocks private nested detail", `{"type":"error","param":"input","error":{"message":"private detail"}}`,
			model.ResponseError{Message: fallback.Message, Type: model.ErrorTypeAPIError, Param: strPtr("input")}},
		{"response failure without status", `{"type":"response.failed","error":{"message":"private detail"}}`, fallback},
		{"numeric code with message", `{"error":{"message":"upstream unavailable","code":503}}`,
			model.ResponseError{Message: "upstream unavailable", Type: model.ErrorTypeAPIError, Code: strPtr("503")}},
		{"large numeric code without a message", `{"error":{"code":9007199254740993}}`,
			model.ResponseError{Message: "responses stream did not complete", Type: model.ErrorTypeAPIError, Code: strPtr("9007199254740993")}},
		{"invalid code and type keep message and param", `{"error":{"message":"bad input","type":false,"code":{"detail":"private"},"param":"input"}}`,
			model.ResponseError{Message: "bad input", Type: model.ErrorTypeAPIError, Param: strPtr("input")}},
		{"invalid message and param keep type and code", `{"error":{"message":["private"],"param":1,"type":"server_error","code":"busy"}}`,
			model.ResponseError{Message: "responses stream did not complete", Type: "server_error", Code: strPtr("busy")}},
		{"code without a message", `{"error":{"code":"upstream_error","param":null}}`,
			model.ResponseError{Message: "responses stream did not complete", Type: model.ErrorTypeAPIError, Code: strPtr("upstream_error")}},
		{"message only", `{"error":{"message":"upstream unavailable"}}`, model.ResponseError{Message: "upstream unavailable", Type: model.ErrorTypeAPIError}},
		{"error type only", `{"error":{"type":"upstream_error"}}`, model.ResponseError{Message: "responses stream did not complete", Type: "upstream_error"}},
		{"null error", `{"error":null}`, noType},
		{"non-object error", `{"error":"plain diagnostic"}`, noType},
		{"unrecognized error fields", `{"error":{"detail":"not projected"}}`, noType},
		{"case-variant envelope", `{"Error":{"message":"not an error envelope"}}`, noType},
		{"case-variant detail fields", `{"error":{"Message":"not a provider message"}}`, noType},
		{"case variant cannot overwrite a recognized message", `{"error":{"message":"safe diagnostic","Message":"private detail"}}`,
			model.ResponseError{Message: "safe diagnostic", Type: model.ErrorTypeAPIError}},
		{"param alone cannot identify an error", `{"error":{"code":true,"param":"input"}}`, noType},
		{"case-variant discriminator", `{"TYPE":"notice","error":{"message":"not an untyped envelope"}}`, noType},
		{"invalid type is not omitted", `{"type":null,"error":{"message":"not an untyped envelope"}}`, noType},
		{"oversized envelope", `{"error":{"message":"` + strings.Repeat("x", 16<<10) + `"}}`, noType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := collectStream(t, extension, preview, callDone, tc.frame, completed)
			require.Len(t, got, 2, "only the preview and the terminal error may be emitted")
			require.True(t, got[0].IsPartial)
			require.Equal(t, "partial", got[0].Choices[0].Delta.Content)
			require.Equal(t, tc.want, *requireTerminalError(t, got))
		})
	}
	t.Run("truncated envelope does not expose provider text", func(t *testing.T) {
		got := collectStream(t, `{"error":{"message":"private diagnostic"}`)
		require.Len(t, got, 1)
		require.NotContains(t, requireTerminalError(t, got).Message, "private diagnostic")
	})
}

func TestStreamErrorEventPreservesCodeAndParam(t *testing.T) {
	for _, tc := range []struct {
		name      string
		event     string
		wantMsg   string
		wantCode  string
		wantParam string
	}{
		{
			name:      "message and metadata",
			event:     `{"type":"error","message":"authentication failed","code":"invalid_api_key","param":"api_key"}`,
			wantMsg:   "authentication failed",
			wantCode:  "invalid_api_key",
			wantParam: "api_key",
		},
		{
			// Compatible gateways can repeat the original error as a nested object.
			// The typed event's normalized fields remain authoritative.
			name:      "typed fields take precedence over nested provider details",
			event:     `{"type":"error","message":"service unavailable","code":"server_error","param":"input","sequence_number":3,"error":{"message":"private detail","code":"503","param":"raw","type":"proxy_error"}}`,
			wantMsg:   "service unavailable",
			wantCode:  "server_error",
			wantParam: "input",
		},
		{
			name:      "fallback message retains metadata",
			event:     `{"type":"error","code":"rate_limit","param":"input"}`,
			wantMsg:   "responses stream did not complete",
			wantCode:  "rate_limit",
			wantParam: "input",
		},
		{
			name:    "missing metadata stays nil",
			event:   `{"type":"error","message":"upstream failure"}`,
			wantMsg: "upstream failure",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := collectStream(t, pendingFunctionCallEvents, tc.event)
			respErr := requireTerminalError(t, got)
			require.Equal(t, tc.wantMsg, respErr.Message)
			require.Equal(t, model.ErrorTypeAPIError, respErr.Type)
			if tc.wantCode == "" {
				require.Nil(t, respErr.Code)
			} else {
				require.NotNil(t, respErr.Code)
				require.Equal(t, tc.wantCode, *respErr.Code)
			}
			if tc.wantParam == "" {
				require.Nil(t, respErr.Param)
			} else {
				require.NotNil(t, respErr.Param)
				require.Equal(t, tc.wantParam, *respErr.Param)
			}
		})
	}
}

func TestStreamFailedResponsePreservesNestedCode(t *testing.T) {
	for _, tc := range []struct {
		name      string
		errorJSON string
		wantMsg   string
	}{
		{
			name:      "nested message and code",
			errorJSON: `{"code":"server_error","message":"nested failure"}`,
			wantMsg:   "nested failure",
		},
		{
			name:      "fallback message retains code",
			errorJSON: `{"code":"server_error"}`,
			wantMsg:   "responses request failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed := `{"type":"response.failed","response":{"id":"resp_failed","status":"failed","model":"gpt-5-resolved","created_at":1700000000,"error":` + tc.errorJSON + `,"usage":{"input_tokens":11,"output_tokens":3,"total_tokens":14}}}`
			got := collectStream(t, pendingFunctionCallEvents, failed)
			respErr := requireTerminalError(t, got)
			require.Equal(t, tc.wantMsg, respErr.Message)
			require.NotNil(t, respErr.Code)
			require.Equal(t, "server_error", *respErr.Code)
			// The nested Responses SDK error has no Param field.
			require.Nil(t, respErr.Param)

			final := got[len(got)-1]
			require.Equal(t, "resp_failed", final.ID)
			require.Equal(t, "gpt-5-resolved", final.Model)
			require.Equal(t, int64(1700000000), final.Created)
			require.NotNil(t, final.Usage)
			require.Equal(t, 11, final.Usage.PromptTokens)
			require.Equal(t, 3, final.Usage.CompletionTokens)
			require.Equal(t, 14, final.Usage.TotalTokens)
		})
	}
}

func TestNonStreamFailedResponsePreservesCodeWithoutMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_failed","status":"failed","model":"gpt-5-resolved","created_at":1700000000,"error":{"code":"server_error"},"usage":{"input_tokens":11,"output_tokens":3,"total_tokens":14}}`)
	}))
	defer srv.Close()

	m := New("gpt-5", WithAPIKey("test"), WithBaseURL(srv.URL))
	ch, err := m.GenerateContent(context.Background(), &model.Request{Messages: []model.Message{model.NewUserMessage("hi")}})
	require.NoError(t, err)
	got := collect(t, ch)
	respErr := requireTerminalError(t, got)
	require.Equal(t, "responses request failed", respErr.Message)
	require.NotNil(t, respErr.Code)
	require.Equal(t, "server_error", *respErr.Code)
	// The nested Responses SDK error has no Param field.
	require.Nil(t, respErr.Param)

	final := got[len(got)-1]
	require.Equal(t, "resp_failed", final.ID)
	require.Equal(t, "gpt-5-resolved", final.Model)
	require.Equal(t, int64(1700000000), final.Created)
	require.NotNil(t, final.Usage)
	require.Equal(t, 11, final.Usage.PromptTokens)
	require.Equal(t, 3, final.Usage.CompletionTokens)
	require.Equal(t, 14, final.Usage.TotalTokens)
}
