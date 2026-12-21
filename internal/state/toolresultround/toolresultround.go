//
// Tencent is pleased to support the open source community by making trpc-agent-go
// available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package toolresultround stores the internal persisted provenance used to
// associate ordinary calls with results across executions.
package toolresultround

import "trpc.group/trpc-go/trpc-agent-go/event"

const (
	extensionKey = "trpc_agent.tool_result_round_incomplete"
	sourceKey    = "trpc_agent.tool_call_source.v1"
)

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

// SetSource records the original assistant event ID before cloning can
// change it, or carries that same ID on a result produced by a later run.
func SetSource(evt *event.Event, id string) {
	_ = event.SetExtension(evt, sourceKey, id)
}

// Source returns the saved call source. An invalid marker remains marked
// so its result cannot fall back to an unrelated call with the same ID.
func Source(evt *event.Event) (string, bool) {
	id, ok, err := event.GetExtension[string](evt, sourceKey)
	return id, ok || err != nil
}

// CallSource uses the stored event ID for calls that predate source markers.
func CallSource(call *event.Event) string {
	if id, ok := Source(call); ok {
		return id
	}
	return call.ID
}

// Markers preserves framework-owned round metadata across event hooks.
type Markers struct {
	Incomplete bool
	perCall    bool
	source     string
	hasSource  bool
}

// Snapshot captures markers before a plugin can replace the event.
func Snapshot(evt *event.Event) Markers {
	source, ok := Source(evt)
	return Markers{
		Incomplete: IsIncomplete(evt), perCall: HasMarker(evt),
		source: source, hasSource: ok,
	}
}

// Restore reapplies the markers present before the hook.
func (m Markers) Restore(evt *event.Event) {
	if m.perCall {
		Mark(evt, m.Incomplete)
	}
	if m.hasSource {
		SetSource(evt, m.source)
	}
}
