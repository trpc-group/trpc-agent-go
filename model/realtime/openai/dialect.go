//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/live"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// SendRawFunc transmits one JSON text frame over the underlying WebSocket.
type SendRawFunc func(ctx context.Context, payload []byte) error

// RecvRawFunc reads the next JSON text frame from the underlying WebSocket.
type RecvRawFunc func(ctx context.Context) ([]byte, error)

// HandshakeTarget describes the WebSocket URL and HTTP headers for dialing a provider.
type HandshakeTarget struct {
	URL     string
	Headers http.Header
}

// Dialect customizes handshake, initialization, event encoding/decoding, and
// capabilities on top of the shared OpenAI-style WebSocket real-time kernel.
//
// Implementing Dialect allows adding compatible real-time providers (such as
// Tencent hy-realtime, Alibaba Qwen-Omni-Realtime, or ByteDance SeedRealtime)
// while reusing the single-writer WebSocket runtime, heartbeat, and cancellation logic.
type Dialect interface {
	// Name returns a short stable identifier for this dialect.
	Name() string
	// Capabilities returns the declared feature matrix of this dialect.
	Capabilities() live.Capabilities
	// BuildHandshake computes the WebSocket URL and headers for Connect.
	BuildHandshake(baseURL, apiKey, modelName string, cfg *live.SessionConfig, opts *options) (HandshakeTarget, error)
	// InitSession performs provider-specific post-dial handshake steps (such as
	// session.created -> session.update -> session.updated -> history injection,
	// or GPT-Live's session.start -> session.started) before audio streaming begins.
	InitSession(ctx context.Context, modelName string, cfg *live.SessionConfig, send SendRawFunc, recv RecvRawFunc) (*live.Event, error)
	// EncodeInput translates a provider-neutral live.Input into zero or more raw JSON frames.
	EncodeInput(in live.Input) ([][]byte, error)
	// EncodeSessionPatch translates a live.SessionPatch into a raw JSON frame.
	EncodeSessionPatch(patch live.SessionPatch) ([]byte, error)
	// DecodeServerEvent maps one raw server JSON frame into zero or more standardized live.Events.
	DecodeServerEvent(raw []byte) ([]*live.Event, error)
}

// flexInt decodes a JSON integer that may be encoded as either a number (OpenAI)
// or a decimal string (e.g., hy-realtime usage fields like "4059").
type flexInt int

func (f *flexInt) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		if strings.TrimSpace(s) == "" {
			*f = 0
			return nil
		}
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			return fmt.Errorf("parse string int %q: %w", s, err)
		}
		*f = flexInt(n)
		return nil
	}
	var n int
	if err := json.Unmarshal(data, &n); err != nil {
		return err
	}
	*f = flexInt(n)
	return nil
}

// flexStatusDetails decodes response.status_details encoded either as a plain string
// (hy-realtime: "max_output_tokens") or as an object (OpenAI: {"type":"incomplete","reason":"max_output_tokens"}).
type flexStatusDetails string

func (f *flexStatusDetails) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = ""
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		*f = flexStatusDetails(s)
		return nil
	}
	var obj struct {
		Type   string `json:"type"`
		Reason string `json:"reason"`
		Error  *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		*f = flexStatusDetails(trimmed)
		return nil
	}
	if obj.Reason != "" {
		*f = flexStatusDetails(obj.Reason)
		return nil
	}
	if obj.Error != nil && obj.Error.Message != "" {
		*f = flexStatusDetails(obj.Error.Message)
		return nil
	}
	*f = flexStatusDetails(obj.Type)
	return nil
}

type wireUsage struct {
	TotalTokens       flexInt `json:"total_tokens"`
	InputTokens       flexInt `json:"input_tokens"`
	OutputTokens      flexInt `json:"output_tokens"`
	InputTokenDetails *struct {
		TextTokens          flexInt `json:"text_tokens"`
		AudioTokens         flexInt `json:"audio_tokens"`
		CachedTokens        flexInt `json:"cached_tokens"`
		CachedTokensDetails *struct {
			TextTokens  flexInt `json:"text_tokens"`
			AudioTokens flexInt `json:"audio_tokens"`
		} `json:"cached_tokens_details"`
	} `json:"input_token_details"`
	OutputTokenDetails *struct {
		TextTokens  flexInt `json:"text_tokens"`
		AudioTokens flexInt `json:"audio_tokens"`
	} `json:"output_token_details"`
	SpeculativeTokenDetails *wireUsage `json:"speculative_token_details"`
	WebSearch               *struct {
		Calls       flexInt `json:"calls"`
		Queries     flexInt `json:"queries"`
		Speculative *struct {
			Calls   flexInt `json:"calls"`
			Queries flexInt `json:"queries"`
		} `json:"speculative"`
	} `json:"web_search"`
}

func (w *wireUsage) toLiveUsage() *live.Usage {
	if w == nil {
		return nil
	}
	u := &live.Usage{
		TotalTokens:       int(w.TotalTokens),
		TotalInputTokens:  int(w.InputTokens),
		TotalOutputTokens: int(w.OutputTokens),
	}
	if w.InputTokenDetails != nil {
		u.InputTextTokens = int(w.InputTokenDetails.TextTokens)
		u.InputAudioTokens = int(w.InputTokenDetails.AudioTokens)
		if w.InputTokenDetails.CachedTokensDetails != nil {
			u.CachedInputTextTokens = int(w.InputTokenDetails.CachedTokensDetails.TextTokens)
			u.CachedInputAudioTokens = int(w.InputTokenDetails.CachedTokensDetails.AudioTokens)
		} else {
			u.CachedInputTextTokens = int(w.InputTokenDetails.CachedTokens)
		}
	}
	if w.OutputTokenDetails != nil {
		u.OutputTextTokens = int(w.OutputTokenDetails.TextTokens)
		u.OutputAudioTokens = int(w.OutputTokenDetails.AudioTokens)
	}
	if w.SpeculativeTokenDetails != nil {
		u.Speculative = w.SpeculativeTokenDetails.toLiveUsage()
	}
	if w.WebSearch != nil {
		u.ManagedWebSearchCalls = int(w.WebSearch.Calls)
		u.ManagedWebSearchQueries = int(w.WebSearch.Queries)
		if w.WebSearch.Speculative != nil {
			if u.Speculative == nil {
				u.Speculative = &live.Usage{}
			}
			u.Speculative.ManagedWebSearchCalls = int(w.WebSearch.Speculative.Calls)
			u.Speculative.ManagedWebSearchQueries = int(w.WebSearch.Speculative.Queries)
		}
	}
	u.Normalize()
	return u
}

func encodeFunctionTools(tools []tool.Tool) []map[string]any {
	if len(tools) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		if t == nil || t.Declaration() == nil || t.Declaration().Name == "" {
			continue
		}
		decl := t.Declaration()
		entry := map[string]any{
			"type":        "function",
			"name":        decl.Name,
			"description": decl.Description,
		}
		if decl.InputSchema != nil {
			entry["parameters"] = schemaToMap(decl.InputSchema)
		} else {
			entry["parameters"] = map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			}
		}
		out = append(out, entry)
	}
	return out
}

func schemaToMap(s *tool.Schema) map[string]any {
	if s == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	m := make(map[string]any)
	if s.Type != "" {
		m["type"] = s.Type
	}
	if s.Description != "" {
		m["description"] = s.Description
	}
	if len(s.Required) > 0 {
		m["required"] = s.Required
	}
	if len(s.Enum) > 0 {
		m["enum"] = s.Enum
	}
	if s.Pattern != "" {
		m["pattern"] = s.Pattern
	}
	if len(s.Properties) > 0 {
		props := make(map[string]any, len(s.Properties))
		for k, v := range s.Properties {
			props[k] = schemaToMap(v)
		}
		m["properties"] = props
	}
	if s.Items != nil {
		m["items"] = schemaToMap(s.Items)
	}
	if s.AdditionalProperties != nil {
		m["additionalProperties"] = s.AdditionalProperties
	}
	return m
}
