//
// Tencent is pleased to support the open source community by making trpc-agent-go
// available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package appender provides internal utilities for appending session events from
// components that run outside of the Runner event loop (for example, AgentTool
// callable execution). It stores an append function on the Invocation state so
// callers can request a session-service append when available.
package appender

import (
	"context"
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
)

// StateKeyAppendEvent is the invocation state key used by Attach.
const StateKeyAppendEvent = "__append_event__"

// Appender defines an append function used to persist events.
type Appender func(context.Context, *event.Event) error

// PendingToolResult represents a completed tool-result event that has been
// handed to an upstream event channel and has not yet been claimed by a
// consumer or reverted to producer ownership.
type PendingToolResult struct {
	Invocation *agent.Invocation
	EventID    string
	Event      *event.Event
}

// appenderHolder holds a shared appender and any in-flight emitted tool-result
// backups so Clear and deadline draining coordinate across cloned invocations.
type appenderHolder struct {
	mu           sync.RWMutex
	fn           Appender
	pending      map[string]PendingToolResult
	pendingOrder []string
	drained      bool
}

func (h *appenderHolder) set(fn Appender) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fn = fn
	h.drained = false
}

func (h *appenderHolder) get() Appender {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.fn
}

func (h *appenderHolder) clear() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fn = nil
	h.pending = nil
	h.pendingOrder = nil
	h.drained = true
}

func (h *appenderHolder) trackPending(
	inv *agent.Invocation,
	eventID string,
	evt *event.Event,
) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fn == nil || h.drained || eventID == "" || evt == nil {
		return false
	}
	if h.pending == nil {
		h.pending = make(map[string]PendingToolResult)
	}
	if _, exists := h.pending[eventID]; !exists {
		h.pendingOrder = append(h.pendingOrder, eventID)
	}
	h.pending[eventID] = PendingToolResult{
		Invocation: inv,
		EventID:    eventID,
		Event:      evt,
	}
	return true
}

func (h *appenderHolder) claimPending(eventID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if eventID == "" || len(h.pending) == 0 {
		return false
	}
	if _, ok := h.pending[eventID]; !ok {
		return false
	}
	delete(h.pending, eventID)
	return true
}

func (h *appenderHolder) drainPending() []PendingToolResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.drained = true
	if len(h.pending) == 0 {
		h.pending = nil
		h.pendingOrder = nil
		return nil
	}
	out := make([]PendingToolResult, 0, len(h.pending))
	for _, id := range h.pendingOrder {
		if entry, ok := h.pending[id]; ok {
			out = append(out, entry)
		}
	}
	h.pending = nil
	h.pendingOrder = nil
	return out
}

// IsAttached reports whether an appender has been attached to the invocation.
func IsAttached(inv *agent.Invocation) bool {
	holder, ok := agent.GetStateValue[*appenderHolder](
		inv, StateKeyAppendEvent,
	)
	if !ok || holder == nil {
		return false
	}
	return holder.get() != nil
}

// Attach binds an appender to the given invocation.
func Attach(inv *agent.Invocation, fn Appender) {
	if inv == nil {
		return
	}
	if holder, ok := agent.GetStateValue[*appenderHolder](
		inv, StateKeyAppendEvent,
	); ok && holder != nil {
		holder.set(fn)
		return
	}
	inv.SetState(StateKeyAppendEvent, &appenderHolder{fn: fn})
}

type retainedAppenderKey struct{}

type retainedAppender struct {
	inv *agent.Invocation
	fn  Appender
}

// Retain snapshots the invocation's currently attached appender into ctx so
// detached deadline fallback persistence (when EmitEvent fails after deadline)
// can still invoke Runner's appender even after Runner exits and calls
// Clear(inv).
func Retain(ctx context.Context, inv *agent.Invocation) context.Context {
	if ctx == nil || inv == nil {
		return ctx
	}
	holder, ok := agent.GetStateValue[*appenderHolder](
		inv, StateKeyAppendEvent,
	)
	if !ok || holder == nil {
		return ctx
	}
	fn := holder.get()
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, retainedAppenderKey{}, retainedAppender{
		inv: inv,
		fn:  fn,
	})
}

func resolveAppender(ctx context.Context, inv *agent.Invocation) Appender {
	if holder, ok := agent.GetStateValue[*appenderHolder](
		inv, StateKeyAppendEvent,
	); ok && holder != nil {
		if fn := holder.get(); fn != nil {
			return fn
		}
	}
	if ctx != nil && inv != nil {
		if retained, ok := ctx.Value(retainedAppenderKey{}).(retainedAppender); ok &&
			retained.inv == inv && retained.fn != nil {
			return retained.fn
		}
	}
	return nil
}

// Invoke executes the appender stored on the invocation state (or retained in
// ctx by Retain) if present. The boolean return value indicates whether an
// appender was available.
func Invoke(
	ctx context.Context,
	inv *agent.Invocation,
	evt *event.Event,
) (bool, error) {
	fn := resolveAppender(ctx, inv)
	if fn == nil {
		return false, nil
	}
	return true, fn(ctx, evt)
}

// Clear removes any appender stored on the invocation state.
// This is intended to be called by the runner when the event loop finishes.
func Clear(inv *agent.Invocation) {
	if inv == nil {
		return
	}
	if holder, ok := agent.GetStateValue[*appenderHolder](
		inv, StateKeyAppendEvent,
	); ok && holder != nil {
		holder.clear()
	}
	inv.DeleteState(StateKeyAppendEvent)
}

// TrackPendingToolResult records a cloned backup of a completed tool-result
// event before emitting it to an upstream channel so Runner can drain it on
// context.DeadlineExceeded even if intermediate channel wrappers stall.
func TrackPendingToolResult(
	inv *agent.Invocation,
	eventID string,
	evt *event.Event,
) bool {
	holder, ok := agent.GetStateValue[*appenderHolder](
		inv, StateKeyAppendEvent,
	)
	if !ok || holder == nil {
		return false
	}
	return holder.trackPending(inv, eventID, evt)
}

// ClaimPendingToolResult atomically removes a tracked pending tool-result event
// once a consumer owns it or the producer reclaims it after a failed emit.
func ClaimPendingToolResult(inv *agent.Invocation, eventID string) bool {
	holder, ok := agent.GetStateValue[*appenderHolder](
		inv, StateKeyAppendEvent,
	)
	if !ok || holder == nil {
		return false
	}
	return holder.claimPending(eventID)
}

// DrainPendingToolResults atomically pops all unclaimed pending tool-result
// events in FIFO order and closes tracking so future emits revert to producer
// ownership on deadline.
func DrainPendingToolResults(inv *agent.Invocation) []PendingToolResult {
	holder, ok := agent.GetStateValue[*appenderHolder](
		inv, StateKeyAppendEvent,
	)
	if !ok || holder == nil {
		return nil
	}
	return holder.drainPending()
}
