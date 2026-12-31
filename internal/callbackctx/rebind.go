//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package callbackctx provides an internal context hook for re-attaching
// model-cycle preemption cancellation when model callbacks replace the context.
package callbackctx

import "context"

// RebindFunc re-attaches active model-cycle cancellation onto a replacement
// context returned by a BeforeModel or AfterModel callback.
type RebindFunc func(cbCtx context.Context) context.Context

type rebindKey struct{}

// WithRebinder attaches fn onto ctx.
func WithRebinder(
	ctx context.Context,
	fn RebindFunc,
) context.Context {
	if ctx == nil || fn == nil {
		return ctx
	}
	return context.WithValue(ctx, rebindKey{}, fn)
}

// ClearRebinder removes any inherited rebinder from ctx so child flows do not
// rebind their callbacks to a parent flow's model cycle.
func ClearRebinder(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	return context.WithValue(ctx, rebindKey{}, RebindFunc(nil))
}

// Rebinder returns the rebind hook attached to ctx, if any.
func Rebinder(ctx context.Context) RebindFunc {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(rebindKey{}).(RebindFunc)
	return fn
}
