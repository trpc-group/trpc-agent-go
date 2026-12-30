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
	mu             sync.RWMutex
	fn             Appender
	handlesPlugins bool
}

type retainedAppenderKey struct{}
type dedupeKeyContextKey struct{}
type invocationContextKey struct{}

type retainedAppender struct {
	inv            *agent.Invocation
	fn             Appender
	handlesPlugins bool
}

func (h *appenderHolder) set(fn Appender, handlesPlugins bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fn = fn
	h.handlesPlugins = handlesPlugins
}

func (h *appenderHolder) get() (Appender, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.fn, h.handlesPlugins
}

func (h *appenderHolder) clear() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fn = nil
	h.handlesPlugins = false
}

// IsAttached reports whether an appender has been attached to the invocation.
func IsAttached(inv *agent.Invocation) bool {
	holder, ok := agent.GetStateValue[*appenderHolder](
		inv, StateKeyAppendEvent,
	)
	if !ok || holder == nil {
		return false
	}
	fn, _ := holder.get()
	return fn != nil
}

// Attach binds an appender to the given invocation.
func Attach(inv *agent.Invocation, fn Appender) {
	attach(inv, fn, false)
}

// AttachWithPlugins binds an appender that coordinates single-flight OnEvent
// plugin execution alongside deduplicated persistence (used by Runner's
// deadline fallback path so OnEvent plugins do not execute twice).
func AttachWithPlugins(inv *agent.Invocation, fn Appender) {
	attach(inv, fn, true)
}

func attach(inv *agent.Invocation, fn Appender, handlesPlugins bool) {
	if inv == nil {
		return
	}
	if holder, ok := agent.GetStateValue[*appenderHolder](
		inv, StateKeyAppendEvent,
	); ok && holder != nil {
		holder.set(fn, handlesPlugins)
		return
	}
	inv.SetState(StateKeyAppendEvent, &appenderHolder{
		fn:             fn,
		handlesPlugins: handlesPlugins,
	})
}

// Retain snapshots the invocation's currently attached appender into ctx so
// detached deadline fallback persistence can still invoke Runner's deduplicated
// appender even after Runner exits and calls Clear(inv).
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
	fn, handlesPlugins := holder.get()
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, retainedAppenderKey{}, retainedAppender{
		inv:            inv,
		fn:             fn,
		handlesPlugins: handlesPlugins,
	})
}

// WithDedupeKey attaches the original logical event ID to ctx so Runner's
// fallback appender deduplicates persistence and coordinates single-flight
// OnEvent plugins against the normal event loop even if a plugin rewrites
// evt.ID.
func WithDedupeKey(ctx context.Context, logicalID string) context.Context {
	if ctx == nil || logicalID == "" {
		return ctx
	}
	return context.WithValue(ctx, dedupeKeyContextKey{}, logicalID)
}

// DedupeKey returns the logical event ID attached by WithDedupeKey, if any.
func DedupeKey(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	key, ok := ctx.Value(dedupeKeyContextKey{}).(string)
	return key, ok && key != ""
}

// Invocation returns the invocation that initiated Invoke, if recorded in ctx.
func Invocation(ctx context.Context) *agent.Invocation {
	if ctx == nil {
		return nil
	}
	inv, _ := ctx.Value(invocationContextKey{}).(*agent.Invocation)
	return inv
}

func resolveAppender(ctx context.Context, inv *agent.Invocation) (Appender, bool) {
	if holder, ok := agent.GetStateValue[*appenderHolder](
		inv, StateKeyAppendEvent,
	); ok && holder != nil {
		if fn, handlesPlugins := holder.get(); fn != nil {
			return fn, handlesPlugins
		}
	}
	if ctx != nil && inv != nil {
		if retained, ok := ctx.Value(retainedAppenderKey{}).(retainedAppender); ok &&
			retained.inv == inv && retained.fn != nil {
			return retained.fn, retained.handlesPlugins
		}
	}
	return nil, false
}

// HandlesPlugins reports whether the attached or retained appender for inv
// coordinates OnEvent plugin execution internally.
func HandlesPlugins(ctx context.Context, inv *agent.Invocation) bool {
	fn, handlesPlugins := resolveAppender(ctx, inv)
	return fn != nil && handlesPlugins
}

// Invoke executes the appender stored on the invocation state (or retained in
// ctx by Retain) if present. The boolean return value indicates whether an
// appender was available.
func Invoke(
	ctx context.Context,
	inv *agent.Invocation,
	evt *event.Event,
) (bool, error) {
	fn, _ := resolveAppender(ctx, inv)
	if fn == nil {
		return false, nil
	}
	if ctx != nil && inv != nil {
		ctx = context.WithValue(ctx, invocationContextKey{}, inv)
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
