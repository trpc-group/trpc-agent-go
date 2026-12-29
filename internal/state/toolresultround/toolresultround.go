//
// Tencent is pleased to support the open source community by making trpc-agent-go
// available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package toolresultround stores the internal persisted provenance used to
// coordinate per-call tool-result events.
package toolresultround

import (
	"context"

	"trpc.group/trpc-go/trpc-agent-go/event"
)

const extensionKey = "trpc_agent.tool_result_round_incomplete"

// Mark records whether the per-tool-call result round was still incomplete
// when evt was emitted.
func Mark(evt *event.Event, incomplete bool) {
	_ = event.SetExtension(evt, extensionKey, incomplete)
}

// HasMarker reports whether evt carries per-tool-call result-round metadata.
func HasMarker(evt *event.Event) bool {
	if evt == nil {
		return false
	}
	_, ok := evt.Extensions[extensionKey]
	return ok
}

// IsIncomplete reports whether evt was emitted before its per-call
// tool-result round completed. Malformed provenance fails closed.
func IsIncomplete(evt *event.Event) bool {
	if evt == nil {
		return false
	}
	value, ok, err := event.GetExtension[bool](evt, extensionKey)
	return err != nil || ok && value
}

// Only explicit resume changes the invocation executing a saved call.
// Use the ID of the event already stored in this session, after event hooks.
const resumeKey = "trpc_agent.tool_resume_source.v1"

type resumeKeyFor struct{ invocation string }

// WithResumeSource associates results of this execution with a stored call.
// A tool running its own agent uses a different invocation.
func WithResumeSource(ctx context.Context, invocationID, eventID string) context.Context {
	if invocationID == "" || eventID == "" {
		return ctx
	}
	return context.WithValue(ctx, resumeKeyFor{invocationID}, eventID)
}

// MarkResume records the original call event on a resumed result.
func MarkResume(ctx context.Context, result *event.Event) {
	if source, ok := ctx.Value(resumeKeyFor{result.InvocationID}).(string); ok {
		_ = event.SetExtension(result, resumeKey, source)
	}
}

// ResumeSource treats a malformed source as marked so it cannot fall back
// to a different call with the same provider ID.
func ResumeSource(result *event.Event) (string, bool) {
	source, ok, err := event.GetExtension[string](result, resumeKey)
	return source, ok || err != nil
}

// Metadata preserves framework-owned result information across event hooks.
type Metadata struct {
	Incomplete bool
	perCall    bool
	resumed    bool
	source     string
}

// Capture snapshots the metadata before a plugin can replace an event.
func Capture(evt *event.Event) Metadata {
	source, resumed := ResumeSource(evt)
	return Metadata{Incomplete: IsIncomplete(evt), perCall: HasMarker(evt), resumed: resumed, source: source}
}

// Restore reapplies the metadata to the event returned by a plugin.
func (m Metadata) Restore(evt *event.Event) {
	if m.perCall {
		Mark(evt, m.Incomplete)
	}
	if m.resumed {
		_ = event.SetExtension(evt, resumeKey, m.source)
	}
}
