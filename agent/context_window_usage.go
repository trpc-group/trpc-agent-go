//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package agent provides the core agent functionality.
package agent

import (
	"context"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

// ContextWindowUsage describes one logical LLM call. Estimates describe the
// framework request before provider conversion and tailoring. Nil counts and
// ratios mean unavailable. No prompt text is included.
type ContextWindowUsage struct {
	InvocationID  string `json:"invocation_id"`
	CallID        string `json:"call_id"`
	AgentName     string `json:"agent_name"`
	ModelName     string `json:"model_name"`
	ContextWindow *int   `json:"context_window"`
	// PromptTokens is the provider's original count. InputTokens includes
	// cache reads and writes when the provider specifies its accounting.
	PromptTokens    *int `json:"prompt_tokens"`
	InputTokens     *int `json:"input_tokens"`
	CacheReadTokens *int `json:"cache_read_tokens"`
	// EstimatedTotal counts the full message list and visible declarations.
	EstimatedTotal *int `json:"estimated_total"`
	// InputTokenDelta is InputTokens minus EstimatedTotal, or nil if either
	// is unavailable. It can include protocol, tokenizer and tailoring effects.
	InputTokenDelta *int `json:"input_token_delta,omitempty"`
	// WindowRatio uses InputTokens when available and EstimatedTotal otherwise.
	WindowRatio *float64 `json:"window_ratio"`
	// Segments are local estimates. Token boundaries, edits and provider
	// transformations can make their sum differ from either total.
	Segments []ContextSegment `json:"segments"`
	// Incomplete flags known attribution gaps or counting errors.
	Incomplete bool `json:"incomplete"`
	// Tailored indicates that a model adapter reported a request transformation.
	Tailored bool `json:"tailored"`
}

// ContextSegment estimates a contribution at write time, or a tool declaration
// visible after callbacks. Category and Source are extensible labels. Name is
// an optional tool, skill or plugin identifier. Shared sections have no name.
// WindowRatio uses the full window.
type ContextSegment struct {
	Category        string   `json:"category"`
	Source          string   `json:"source"`
	Name            string   `json:"name,omitempty"`
	EstimatedTokens int      `json:"estimated_tokens"`
	WindowRatio     *float64 `json:"window_ratio"`
}

// WithContextWindowUsage enables synchronous, per-call usage snapshots in the
// LLM flow. A nil observer disables collection. The last option wins.
// A non-nil counter overrides the selected model's model.TokenCounterProvider
// for observation only. If neither supplies a counter, the framework uses
// the current process default (initially model.SimpleTokenCounter).
// Counters must treat messages as read-only. The observer owns the snapshot.
// Both must be safe for concurrent calls across runs and sub-agents.
// Short-circuited calls are skipped. A failed or interrupted call may have only
// estimates. A counter error marks the result incomplete. Observer panics
// are logged and recovered. Observation does not change the model's budget.
func WithContextWindowUsage(counter model.TokenCounter, observe func(context.Context, ContextWindowUsage)) RunOption {
	return func(opts *RunOptions) {
		opts.ContextWindowUsageCallback = observe
		opts.ContextWindowTokenCounter = counter
	}
}
