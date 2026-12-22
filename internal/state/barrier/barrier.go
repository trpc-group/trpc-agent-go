//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package barrier records invocation event synchronization requirements.
package barrier

import (
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
)

// StateKeyBarrier is the invocation state key used by internal barrier flag.
const StateKeyBarrier = "__graph_barrier__"

const toolCallPersistenceKey = "__tool_call_persistence__"

// Enable enables the graph barrier for the invocation.
func Enable(inv *agent.Invocation) {
	if inv == nil {
		return
	}
	inv.SetState(StateKeyBarrier, true)
}

// Enabled reports whether the graph barrier is enabled for the invocation.
func Enabled(inv *agent.Invocation) bool {
	enabled, ok := agent.GetStateValue[bool](inv, StateKeyBarrier)
	if !ok {
		return false
	}
	return enabled
}

// RequireToolCallPersistence requests that completed LLM tool-call events be
// acknowledged before tool processing. The requirement is inherited by cloned
// invocations and only takes effect when Enabled reports a completion consumer.
// Completion acknowledges processing, not a successful session append.
// An optional predicate checks the original and post-plugin events. Clones
// inherit the first registration and share its results. Nil invocations are ignored.
func RequireToolCallPersistence(inv *agent.Invocation, preserved func(*event.Event, *event.Event) bool) {
	if inv != nil && persistence(inv) == nil {
		inv.SetState(toolCallPersistenceKey, &toolCallPersistence{preserved: preserved})
	}
}

// ToolCallPersistenceRequired reports whether the invocation requests tool-call
// persistence synchronization. Nil and unmarked invocations return false.
func ToolCallPersistenceRequired(inv *agent.Invocation) bool {
	return persistence(inv) != nil
}

type toolCallPersistence struct {
	preserved func(*event.Event, *event.Event) bool
	changed   sync.Map
}

// Graph LLM and tools nodes have different invocation IDs but share the
// transcript filter. Keep ambiguous IDs blocked within that scope for this run.
type callKey struct{ filterKey, callID string }

func persistence(inv *agent.Invocation) *toolCallPersistence {
	p, _ := agent.GetStateValue[*toolCallPersistence](inv, toolCallPersistenceKey)
	return p
}

// CheckToolCallEvent records changes for all siblings before the runner
// acknowledges the original event. Only call identifiers survive the check.
func CheckToolCallEvent(inv *agent.Invocation, original, processed *event.Event) {
	p := persistence(inv)
	if p == nil || p.preserved == nil || p.preserved(original, processed) {
		return
	}
	for _, id := range original.Response.GetToolCallIDs() {
		p.changed.Store(callKey{original.FilterKey, id}, struct{}{})
	}
}

// ToolCallEventChanged reports whether plugins changed the pending call's context.
func ToolCallEventChanged(inv *agent.Invocation, id string) bool {
	p := persistence(inv)
	if p == nil {
		return false
	}
	_, changed := p.changed.Load(callKey{inv.GetEventFilterKey(), id})
	return changed
}
