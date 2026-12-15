//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package tailoringproof privately carries a synchronous observation from
// built-in MiddleOut to its adapter caller. It does not import model.
package tailoringproof

import "context"

// Observer receives the strategy's pre-trim budget pressure and, separately,
// proof of harmless normalization when no budgeting was needed.
type Observer struct {
	OverBudget func(inputTokens int)
	Normalized func()
}

type observerKey struct{}

// WithObserver observes internal built-in tailoring decisions.
func WithObserver(ctx context.Context, observer Observer) context.Context {
	return context.WithValue(ctx, observerKey{}, observer)
}

// FromContext returns the request-local observer; normal callers have none.
func FromContext(ctx context.Context) Observer {
	if ctx == nil {
		return Observer{}
	}
	observer, _ := ctx.Value(observerKey{}).(Observer)
	return observer
}
