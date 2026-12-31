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

type dedupeKeyCtxKey struct{}

type dedupeKeyBinding struct {
	holder *appenderHolder
	key    string
}

type retainedAppender struct {
	inv    *agent.Invocation
	holder *appenderHolder
	fn     Appender
}

// WithDedupeKey attaches a pre-plugin logical event ID to ctx, scoped to the
// Run's appenderHolder, so Runner's appender can deduplicate consistently with
// Runner's event loop even when plugins rewrite evt.ID or return a replacement
// event, without leaking to unrelated nested Runs.
func WithDedupeKey(
	ctx context.Context,
	inv *agent.Invocation,
	key string,
) context.Context {
	if ctx == nil || key == "" {
		return ctx
	}
	holder := resolveHolder(ctx, inv)
	if holder == nil {
		return ctx
	}
	return context.WithValue(ctx, dedupeKeyCtxKey{}, dedupeKeyBinding{
		holder: holder,
		key:    key,
	})
}

// WithoutDedupeKey masks any logical deduplication key carried in ctx before
// handing ctx to storage services or user hooks.
func WithoutDedupeKey(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	if _, ok := ctx.Value(dedupeKeyCtxKey{}).(dedupeKeyBinding); !ok {
		return ctx
	}
	return context.WithValue(ctx, dedupeKeyCtxKey{}, dedupeKeyBinding{})
}

// DedupeKey returns the logical deduplication key attached via WithDedupeKey.
func DedupeKey(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	binding, _ := ctx.Value(dedupeKeyCtxKey{}).(dedupeKeyBinding)
	return binding.key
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
		inv:    inv,
		holder: holder,
		fn:     fn,
	})
}

func resolveHolder(ctx context.Context, inv *agent.Invocation) *appenderHolder {
	if holder, ok := agent.GetStateValue[*appenderHolder](
		inv, StateKeyAppendEvent,
	); ok && holder != nil {
		return holder
	}
	if ctx != nil && inv != nil {
		if retained, ok := ctx.Value(retainedAppenderKey{}).(retainedAppender); ok &&
			retained.inv == inv && retained.holder != nil {
			return retained.holder
		}
	}
	return nil
}

func resolveAppenderAndHolder(
	ctx context.Context,
	inv *agent.Invocation,
) (*appenderHolder, Appender) {
	if holder, ok := agent.GetStateValue[*appenderHolder](
		inv, StateKeyAppendEvent,
	); ok && holder != nil {
		if fn := holder.get(); fn != nil {
			return holder, fn
		}
	}
	if ctx != nil && inv != nil {
		if retained, ok := ctx.Value(retainedAppenderKey{}).(retainedAppender); ok &&
			retained.inv == inv && retained.fn != nil {
			return retained.holder, retained.fn
		}
	}
	return nil, nil
}

// Invoke executes the appender stored on the invocation state (or retained in
// ctx by Retain) if present. The boolean return value indicates whether an
// appender was available.
func Invoke(
	ctx context.Context,
	inv *agent.Invocation,
	evt *event.Event,
) (bool, error) {
	holder, fn := resolveAppenderAndHolder(ctx, inv)
	if fn == nil {
		return false, nil
	}
	if ctx != nil {
		if binding, ok := ctx.Value(dedupeKeyCtxKey{}).(dedupeKeyBinding); ok &&
			binding.key != "" && binding.holder != holder {
			ctx = WithoutDedupeKey(ctx)
		}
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
