//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package fakeopenai provides a protocol-level httptest OpenAI-compatible
// server for contract tests that exercise the real openai Chat Completions and
// Responses adapters (including SSE chunk fragmentation and wire encoding).
package fakeopenai

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
)

// RecordedRequest stores one HTTP request received by the fake server.
type RecordedRequest struct {
	Method  string
	Path    string
	RawBody []byte
	JSON    map[string]json.RawMessage
}

// Exchange handles one HTTP request to the fake OpenAI server.
type Exchange func(w http.ResponseWriter, req RecordedRequest)

// Server is a scripted OpenAI-compatible httptest server.
type Server struct {
	httpServer *httptest.Server

	mu        sync.Mutex
	exchanges []Exchange
	next      int
	requests  []RecordedRequest
}

// New starts a new scripted OpenAI-compatible server. Callers must Close it.
func New(exchanges ...Exchange) *Server {
	s := &Server{exchanges: exchanges}
	s.httpServer = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	return s
}

// URL returns the base URL without a trailing slash (e.g. http://127.0.0.1:PORT).
func (s *Server) URL() string { return s.httpServer.URL }

// BaseURLV1 returns the OpenAI-style /v1 base URL.
func (s *Server) BaseURLV1() string { return s.httpServer.URL + "/v1" }

// Close shuts down the underlying httptest server.
func (s *Server) Close() { s.httpServer.Close() }

// Requests returns a copy of all HTTP requests received so far.
func (s *Server) Requests() []RecordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]RecordedRequest, len(s.requests))
	copy(out, s.requests)
	return out
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		http.Error(w, "read request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	var parsed map[string]json.RawMessage
	_ = json.Unmarshal(body, &parsed)
	rec := RecordedRequest{
		Method:  r.Method,
		Path:    r.URL.Path,
		RawBody: body,
		JSON:    parsed,
	}

	s.mu.Lock()
	s.requests = append(s.requests, rec)
	if s.next >= len(s.exchanges) {
		idx := len(s.requests)
		s.mu.Unlock()
		writeJSONError(w, http.StatusInternalServerError, "server_error",
			fmt.Sprintf("fakeopenai: script exhausted on request %d (%s)", idx, r.URL.Path))
		return
	}
	ex := s.exchanges[s.next]
	s.next++
	s.mu.Unlock()

	ex(w, rec)
}

// ChatSSEToolCall streams a single Chat Completions tool call whose JSON
// arguments are fragmented across argChunks SSE events.
func ChatSSEToolCall(callID, toolName string, argChunks ...string) Exchange {
	return func(w http.ResponseWriter, _ RecordedRequest) {
		if len(argChunks) == 0 {
			argChunks = []string{"{}"}
		}
		var events []string
		for i, chunk := range argChunks {
			tc := map[string]any{
				"index": 0,
				"function": map[string]any{
					"arguments": chunk,
				},
			}
			if i == 0 {
				tc["id"] = callID
				tc["type"] = "function"
				tc["function"].(map[string]any)["name"] = toolName
			}
			payload := map[string]any{
				"id":      "chatcmpl-tool",
				"object":  "chat.completion.chunk",
				"created": 1700000000,
				"model":   "fake-chat",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{
						"role":       "assistant",
						"tool_calls": []map[string]any{tc},
					},
					"finish_reason": nil,
				}},
			}
			events = append(events, mustJSON(payload))
		}
		finish := map[string]any{
			"id":      "chatcmpl-tool",
			"object":  "chat.completion.chunk",
			"created": 1700000000,
			"model":   "fake-chat",
			"choices": []map[string]any{{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": "tool_calls",
			}},
			"usage": map[string]any{
				"prompt_tokens":     20,
				"completion_tokens": 10,
				"total_tokens":      30,
			},
		}
		events = append(events, mustJSON(finish), "[DONE]")
		writeSSE(w, events...)
	}
}

// ToolCallChunks describes one tool call whose arguments arrive in chunks.
type ToolCallChunks struct {
	ID        string
	Name      string
	ArgChunks []string
}

// ChatSSEToolCalls streams multiple Chat Completions tool calls whose argument
// chunks are interleaved round-robin. It covers the frame ordering that a
// per-index assembler must handle without mixing call arguments.
func ChatSSEToolCalls(calls ...ToolCallChunks) Exchange {
	return func(w http.ResponseWriter, _ RecordedRequest) {
		var events []string
		roleSent := false
		emit := func(index int, call ToolCallChunks, chunk string, first bool) {
			tc := map[string]any{
				"index": index,
				"function": map[string]any{
					"arguments": chunk,
				},
			}
			if first {
				tc["id"] = call.ID
				tc["type"] = "function"
				tc["function"].(map[string]any)["name"] = call.Name
			}
			delta := map[string]any{"tool_calls": []map[string]any{tc}}
			if !roleSent {
				delta["role"] = "assistant"
				roleSent = true
			}
			events = append(events, mustJSON(map[string]any{
				"id":      "chatcmpl-tools",
				"object":  "chat.completion.chunk",
				"created": 1700000000,
				"model":   "fake-chat",
				"choices": []map[string]any{{
					"index":         0,
					"delta":         delta,
					"finish_reason": nil,
				}},
			}))
		}
		maxChunks := 0
		for _, call := range calls {
			if len(call.ArgChunks) > maxChunks {
				maxChunks = len(call.ArgChunks)
			}
		}
		for chunkIndex := 0; chunkIndex < maxChunks; chunkIndex++ {
			for callIndex, call := range calls {
				if chunkIndex >= len(call.ArgChunks) {
					continue
				}
				emit(callIndex, call, call.ArgChunks[chunkIndex], chunkIndex == 0)
			}
		}
		events = append(events, mustJSON(map[string]any{
			"id":      "chatcmpl-tools",
			"object":  "chat.completion.chunk",
			"created": 1700000000,
			"model":   "fake-chat",
			"choices": []map[string]any{{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": "tool_calls",
			}},
			"usage": map[string]any{
				"prompt_tokens":     20,
				"completion_tokens": 10,
				"total_tokens":      30,
			},
		}), "[DONE]")
		writeSSE(w, events...)
	}
}

// ErrorJSON replies with an OpenAI-compatible JSON error and the given status.
func ErrorJSON(statusCode int, errType, message string) Exchange {
	return func(w http.ResponseWriter, _ RecordedRequest) {
		writeJSONError(w, statusCode, errType, message)
	}
}

// ChatSSEText streams a Chat Completions text answer across deltas.
func ChatSSEText(deltas ...string) Exchange {
	return func(w http.ResponseWriter, _ RecordedRequest) {
		var events []string
		for i, delta := range deltas {
			deltaObj := map[string]any{"content": delta}
			if i == 0 {
				deltaObj["role"] = "assistant"
			}
			payload := map[string]any{
				"id":      "chatcmpl-text",
				"object":  "chat.completion.chunk",
				"created": 1700000000,
				"model":   "fake-chat",
				"choices": []map[string]any{{
					"index":         0,
					"delta":         deltaObj,
					"finish_reason": nil,
				}},
			}
			events = append(events, mustJSON(payload))
		}
		finish := map[string]any{
			"id":      "chatcmpl-text",
			"object":  "chat.completion.chunk",
			"created": 1700000000,
			"model":   "fake-chat",
			"choices": []map[string]any{{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{
				"prompt_tokens":     25,
				"completion_tokens": 12,
				"total_tokens":      37,
			},
		}
		events = append(events, mustJSON(finish), "[DONE]")
		writeSSE(w, events...)
	}
}

// ResponsesSSEToolCall streams an OpenAI Responses API function_call whose JSON
// arguments are fragmented across argChunks SSE delta events.
func ResponsesSSEToolCall(respID, itemID, callID, toolName string, argChunks ...string) Exchange {
	return func(w http.ResponseWriter, _ RecordedRequest) {
		if len(argChunks) == 0 {
			argChunks = []string{"{}"}
		}
		fullArgs := strings.Join(argChunks, "")
		events := []string{
			mustJSON(map[string]any{
				"type": "response.created",
				"response": map[string]any{
					"id":     respID,
					"status": "in_progress",
				},
			}),
			mustJSON(map[string]any{
				"type":         "response.output_item.added",
				"output_index": 0,
				"item": map[string]any{
					"type":      "function_call",
					"id":        itemID,
					"call_id":   callID,
					"name":      toolName,
					"arguments": "",
					"status":    "in_progress",
				},
			}),
		}
		for _, chunk := range argChunks {
			events = append(events, mustJSON(map[string]any{
				"type":         "response.function_call_arguments.delta",
				"item_id":      itemID,
				"output_index": 0,
				"delta":        chunk,
			}))
		}
		events = append(events,
			mustJSON(map[string]any{
				"type":         "response.function_call_arguments.done",
				"item_id":      itemID,
				"output_index": 0,
				"arguments":    fullArgs,
			}),
			mustJSON(map[string]any{
				"type":         "response.output_item.done",
				"output_index": 0,
				"item": map[string]any{
					"type":      "function_call",
					"id":        itemID,
					"call_id":   callID,
					"name":      toolName,
					"arguments": fullArgs,
					"status":    "completed",
				},
			}),
			mustJSON(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id":     respID,
					"status": "completed",
					"output": []map[string]any{{
						"type":      "function_call",
						"id":        itemID,
						"call_id":   callID,
						"name":      toolName,
						"arguments": fullArgs,
						"status":    "completed",
					}},
					"usage": map[string]any{
						"input_tokens":  20,
						"output_tokens": 10,
						"total_tokens":  30,
					},
				},
			}),
		)
		writeSSE(w, events...)
	}
}

// ResponsesSSEText streams an OpenAI Responses API assistant text answer.
func ResponsesSSEText(respID, msgID string, deltas ...string) Exchange {
	return func(w http.ResponseWriter, _ RecordedRequest) {
		full := strings.Join(deltas, "")
		events := []string{
			mustJSON(map[string]any{
				"type": "response.created",
				"response": map[string]any{
					"id":     respID,
					"status": "in_progress",
				},
			}),
		}
		for _, delta := range deltas {
			events = append(events, mustJSON(map[string]any{
				"type":          "response.output_text.delta",
				"item_id":       msgID,
				"output_index":  0,
				"content_index": 0,
				"delta":         delta,
			}))
		}
		events = append(events, mustJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id":     respID,
				"status": "completed",
				"output": []map[string]any{{
					"type":   "message",
					"id":     msgID,
					"status": "completed",
					"role":   "assistant",
					"content": []map[string]any{{
						"type": "output_text",
						"text": full,
					}},
				}},
				"usage": map[string]any{
					"input_tokens":  25,
					"output_tokens": 12,
					"total_tokens":  37,
				},
			},
		}))
		writeSSE(w, events...)
	}
}

func writeSSE(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	for _, evt := range events {
		_, _ = io.WriteString(w, "data: "+evt+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func writeJSONError(w http.ResponseWriter, statusCode int, errType, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_, _ = io.WriteString(w, mustJSON(map[string]any{
		"error": map[string]any{
			"type":    errType,
			"message": message,
		},
	}))
}

func mustJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic("fakeopenai: marshal: " + err.Error())
	}
	return string(data)
}
