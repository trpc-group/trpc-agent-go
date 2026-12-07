//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package util

import "context"

type callbackContextTrackerKey struct{}

// CallbackContextTracker records the latest effective context observed across
// a callback chain, including when a later callback returns an error without
// returning the previously accumulated context.
type CallbackContextTracker struct {
	ctx context.Context
}

// TrackCallbackContext attaches a tracker to ctx and returns the wrapped
// context alongside the tracker.
func TrackCallbackContext(
	ctx context.Context,
) (context.Context, *CallbackContextTracker) {
	tracker := &CallbackContextTracker{ctx: ctx}
	if ctx == nil {
		return context.WithValue(context.Background(), callbackContextTrackerKey{}, tracker), tracker
	}
	return context.WithValue(ctx, callbackContextTrackerKey{}, tracker), tracker
}

// CallbackContextTrackerFromContext returns the active tracker attached to
// ctx, if any.
func CallbackContextTrackerFromContext(ctx context.Context) *CallbackContextTracker {
	if ctx == nil {
		return nil
	}
	tracker, _ := ctx.Value(callbackContextTrackerKey{}).(*CallbackContextTracker)
	return tracker
}

// Set updates the tracked effective context when next is non-nil.
func (t *CallbackContextTracker) Set(next context.Context) {
	if t == nil || next == nil {
		return
	}
	t.ctx = next
}

// Effective returns the latest tracked effective context.
func (t *CallbackContextTracker) Effective() context.Context {
	if t == nil {
		return nil
	}
	return t.ctx
}
