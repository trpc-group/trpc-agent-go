// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.

// Package tailoringproof privately carries a synchronous observation from
// built-in MiddleOut to its adapter caller. It does not import model.
package tailoringproof

import "context"

type observerKey struct{}

// WithObserver observes a verified budget-only deletion, if one occurs.
func WithObserver(ctx context.Context, observe func()) context.Context {
	return context.WithValue(ctx, observerKey{}, observe)
}

// Observer returns the request-local observer; normal callers have none.
func Observer(ctx context.Context) func() {
	if ctx == nil {
		return nil
	}
	observe, _ := ctx.Value(observerKey{}).(func())
	return observe
}
