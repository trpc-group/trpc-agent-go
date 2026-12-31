//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package flush provides internal utilities for coordinating session flush requests between the runner and dependent
// components (e.g., AgentTool).It stores a flush function on the Invocation state so that callers can request a flush.
package flush

import (
	"context"
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/agent"
)

// StateKeyFlushSession is the invocation state key used by flush.Attach.
const StateKeyFlushSession = "__flush_session__"

// FlushRequest represents a single session flush request.
// The runner will close ACK when it has appended all events that were enqueued before this request was processed.
type FlushRequest struct {
	ACK chan struct{} // ACK is closed by the runner when the flush is complete.
}

// Flusher defines a flush function used to synchronize session events.
type flusher func(context.Context) error

type startupSessionSnapshotKey struct{}

// flusherHolder holds a shared flusher so Clear can invalidate it for all clones.
type flusherHolder struct {
	mu    sync.RWMutex
	fn    flusher
	ready chan struct{} // Non-nil while reserved.
}

func (h *flusherHolder) set(fn flusher, reserve bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fn = fn
	if reserve {
		if h.ready == nil {
			h.ready = make(chan struct{})
		}
		return
	}
	if h.ready != nil {
		close(h.ready)
		h.ready = nil
	}
}

func (h *flusherHolder) snapshot() (flusher, <-chan struct{}) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.fn, h.ready
}

// IsAttached reports whether a flush function has been attached to the invocation.
func IsAttached(inv *agent.Invocation) bool {
	holder, ok := agent.GetStateValue[*flusherHolder](inv, StateKeyFlushSession)
	if !ok || holder == nil {
		return false
	}
	fn, ready := holder.snapshot()
	return fn != nil || ready != nil
}

func attachHolder(inv *agent.Invocation, fn flusher, reserve bool) {
	if holder, ok := agent.GetStateValue[*flusherHolder](inv, StateKeyFlushSession); ok && holder != nil {
		holder.set(fn, reserve)
		return
	}
	holder := &flusherHolder{}
	holder.set(fn, reserve)
	inv.SetState(StateKeyFlushSession, holder)
}

func newFlusher(ctx context.Context, ch chan *FlushRequest) flusher {
	var fn flusher = func(ctx context.Context) error {
		req := &FlushRequest{ACK: make(chan struct{})}
		// Enqueue the flush request on the flush channel.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ch <- req:
		}
		// Wait for the ACK to be closed by the runner.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-req.ACK:
			return nil
		}
	}
	return fn
}

// WithStartupSessionSnapshot marks a context to use the persisted session
// snapshot while a reserved invocation is still waiting for activation.
func WithStartupSessionSnapshot(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, startupSessionSnapshotKey{}, true)
}

func startupSessionSnapshotFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	enabled, _ := ctx.Value(startupSessionSnapshotKey{}).(bool)
	return enabled
}

// Reserve marks an invocation as owning session flush lifecycle before its event
// channel is available. Invoke waits for Activate unless the caller explicitly
// requests the startup session snapshot.
func Reserve(inv *agent.Invocation) {
	if inv == nil {
		return
	}
	attachHolder(inv, nil, true)
}

// Activate enables session flushing for an invocation reserved with Reserve.
// Cloned invocations share the activated flusher through the holder state.
func Activate(ctx context.Context, inv *agent.Invocation, ch chan *FlushRequest) {
	if inv == nil {
		return
	}
	attachHolder(inv, newFlusher(ctx, ch), false)
}

// Attach binds a flush function to the given invocation and wires it to the provided flush channel.
// When Invoke is called, the function will enqueue a FlushRequest on ch and wait for ACK to be closed by the runner.
func Attach(ctx context.Context, inv *agent.Invocation, ch chan *FlushRequest) {
	Activate(ctx, inv, ch)
}

// Invoke executes the flush function stored on the invocation state if present.
func Invoke(ctx context.Context, inv *agent.Invocation) error {
	holder, ok := agent.GetStateValue[*flusherHolder](inv, StateKeyFlushSession)
	if !ok || holder == nil {
		return nil
	}
	for {
		fn, ready := holder.snapshot()
		if fn != nil {
			return fn(ctx)
		}
		if ready == nil || startupSessionSnapshotFromContext(ctx) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ready:
		}
	}
}

// Clear removes any flush function stored on the invocation state.
// This is intended to be called by the runner when the event loop finishes.
func Clear(inv *agent.Invocation) {
	if inv == nil {
		return
	}
	if holder, ok := agent.GetStateValue[*flusherHolder](inv, StateKeyFlushSession); ok && holder != nil {
		holder.set(nil, false)
	}
	inv.DeleteState(StateKeyFlushSession)
}
