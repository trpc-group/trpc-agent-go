// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.

package summarydiag

import (
	"context"

	"trpc.group/trpc-go/trpc-agent-go/log"
)

// PreTailoringResult is an opt-in recovery's abnormal terminal record. None
// of its fields may be a business ID, payload, or error from a dependency.
type PreTailoringResult struct {
	Stage, Outcome, Reason                                         string
	CommittedSegments, RemainingEvents, ModelCalls, ModelCallLimit int
}

// Report emits the #2528-style versioned, low-cardinality outcome. Routine
// races and known no-ops are debug; lost progress and unexplained failure warn.
func (r PreTailoringResult) Report(ctx context.Context) {
	if r.Outcome == "" {
		return
	}
	format := "Session summary recovery result: schema_version=%d, dispatch=async, target_kind=branch, stage=%s, outcome=%s, reason=%s, committed_segments=%d, remaining_events=%d, model_calls=%d, model_call_limit=%d"
	args := []any{SchemaVersion, r.Stage, r.Outcome, r.Reason, r.CommittedSegments, r.RemainingEvents, r.ModelCalls, r.ModelCallLimit}
	if r.Reason == "stale_checkpoint" || r.Reason == "no_update" {
		log.DebugfContext(ctx, format, args...)
		return
	}
	log.WarnfContext(ctx, format, args...)
}
