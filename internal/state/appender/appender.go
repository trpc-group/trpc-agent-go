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

// appenderHolder holds a shared appender so Clear can invalidate it for all
// clones.
type appenderHolder struct {
	mu sync.RWMutex
	fn Appender
}

func (h *appenderHolder) set(fn Appender) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fn = fn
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
	invocationID string
	fn           Appender
}

type dedupeIdentityKey struct{}
type dedupeIdentity struct {
	eventID    string
	originalID string
}

type activeFallbackKey struct{}

// WithActiveFallback freezes active-steering fail-closed fallback semantics on
// ctx before an event is emitted so detached deadline persistence retains that
// policy even after Runner clears invocation state on shutdown.
func WithActiveFallback(ctx context.Context) context.Context {
	if ctx == nil {
		return context.WithValue(context.Background(), activeFallbackKey{}, true)
	}
	return context.WithValue(ctx, activeFallbackKey{}, true)
}

// IsActiveFallback reports whether ctx carries frozen active-steering fallback
// policy.
func IsActiveFallback(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	active, _ := ctx.Value(activeFallbackKey{}).(bool)
	return active
}

// Retain snapshots the currently attached appender onto ctx for operations
// (such as detached deadline fallback persistence) that may finish after Clear
// detaches the invocation state. The retained appender only applies to the
// same invocation ID and never leaks across child invocations.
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
		invocationID: inv.InvocationID,
		fn:           fn,
	})
}

// WithDedupeKey associates a plugin-replaced event ID with its pre-plugin
// original event ID so persistence deduplication recognizes both deliveries as
// the same logical event without mutating the public event ID.
func WithDedupeKey(
	ctx context.Context,
	eventID string,
	originalID string,
) context.Context {
	if ctx == nil || eventID == "" || originalID == "" {
		return ctx
	}
	return context.WithValue(ctx, dedupeIdentityKey{}, dedupeIdentity{
		eventID:    eventID,
		originalID: originalID,
	})
}

// DedupeKey resolves the canonical persistence deduplication key for eventID
// under ctx, returning the original pre-plugin ID when a matching replacement
// identity was recorded on ctx.
func DedupeKey(ctx context.Context, eventID string) string {
	if ctx != nil && eventID != "" {
		if id, ok := ctx.Value(dedupeIdentityKey{}).(dedupeIdentity); ok &&
			id.eventID == eventID && id.originalID != "" {
			return id.originalID
		}
	}
	return eventID
}

// Invoke executes the appender stored on the invocation state if present,
// falling back to a same-invocation appender retained on ctx via Retain.
// The boolean return value indicates whether an appender was available.
func Invoke(
	ctx context.Context,
	inv *agent.Invocation,
	evt *event.Event,
) (bool, error) {
	if holder, ok := agent.GetStateValue[*appenderHolder](
		inv, StateKeyAppendEvent,
	); ok && holder != nil {
		if fn := holder.get(); fn != nil {
			return true, fn(ctx, evt)
		}
	}
	if ctx != nil && inv != nil {
		if retained, ok := ctx.Value(retainedAppenderKey{}).(retainedAppender); ok &&
			retained.invocationID == inv.InvocationID && retained.fn != nil {
			return true, retained.fn(ctx, evt)
		}
	}
	return false, nil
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
