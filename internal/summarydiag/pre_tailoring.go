//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package summarydiag

import (
	"context"

	"trpc.group/trpc-go/trpc-agent-go/log"
)

// PreTailoringResult is a recovery's abnormal terminal record. None
// of its fields may be a business ID, payload, or error from a dependency.
type PreTailoringResult struct {
	RejectedItem                                                                     *InputProofItem
	Stage, Outcome, Reason, Detail                                                   string
	CommittedSegments, RemainingEvents, ModelCalls, ModelCallLimit                   int
	MainInputTokens, MainInputBudget                                                 int
	InputBudget, FixedPromptTokens, MinGroupPromptTokens, ProjectedGroupPromptTokens int
}

// InputProofItem records where input proof detects a failure in its inspected
// projection. Index is zero-based or negative when no item detects the failure.
// It excludes identifiers, keys, and message content.
type InputProofItem struct {
	Index            int
	Role             string
	FilterKeyEmpty   bool
	PendingToolCalls *int // Number of still-open calls at a pairing failure; nil otherwise.
}

// Report emits the #2528-style versioned, low-cardinality outcome. Routine
// races and known no-ops are debug; lost progress and unexplained failure warn.
func (r PreTailoringResult) Report(ctx context.Context) {
	if r.Outcome == "" {
		return
	}
	format := "Session summary recovery result: schema_version=%d, dispatch=async, target_kind=branch, stage=%s, outcome=%s, reason=%s, committed_segments=%d, remaining_events=%d, model_calls=%d, model_call_limit=%d"
	args := []any{SchemaVersion, r.Stage, r.Outcome, r.Reason, r.CommittedSegments, r.RemainingEvents, r.ModelCalls, r.ModelCallLimit}
	if r.Detail != "" {
		format += ", detail=%s"
		args = append(args, r.Detail)
	}
	if item := r.RejectedItem; item != nil {
		if item.Index >= 0 {
			format += ", rejected_item_index=%d, rejected_item_role=%s"
			args = append(args, item.Index, item.Role)
			if item.PendingToolCalls == nil {
				format += ", rejected_item_filter_key_empty=%t"
				args = append(args, item.FilterKeyEmpty)
			}
		}
		if item.PendingToolCalls != nil {
			format += ", pending_tool_calls=%d"
			args = append(args, *item.PendingToolCalls)
		}
	}
	if r.MainInputTokens > 0 {
		format += ", main_input_tokens=%d, main_input_budget=%d"
		args = append(args, r.MainInputTokens, r.MainInputBudget)
	}
	if r.InputBudget > 0 {
		format += ", input_budget=%d, fixed_prompt_tokens=%d, min_group_prompt_tokens=%d, projected_group_prompt_tokens=%d"
		args = append(args, r.InputBudget, r.FixedPromptTokens, r.MinGroupPromptTokens, r.ProjectedGroupPromptTokens)
	}
	if r.Reason == "stale_checkpoint" || r.Reason == "no_update" {
		log.DebugfContext(ctx, format, args...)
		return
	}
	log.WarnfContext(ctx, format, args...)
}

// PreTailoringInputError tags an error before the model call without exposing
// the wrapped error to recovery diagnostics. Zero token counts mean unknown.
type PreTailoringInputError struct {
	Detail                                                                           string
	InputBudget, FixedPromptTokens, MinGroupPromptTokens, ProjectedGroupPromptTokens int
	Cause                                                                            error
}

// Error preserves the underlying error for direct summarizer callers.
func (e *PreTailoringInputError) Error() string { return e.Cause.Error() }

// Unwrap preserves errors.Is and errors.As classification.
func (e *PreTailoringInputError) Unwrap() error { return e.Cause }
