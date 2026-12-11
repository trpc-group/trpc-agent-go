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

// Kind identifies what the built-in strategy proved about the request change.
type Kind uint8

// The proof kinds distinguish unclassified changes, harmless protocol
// normalization, and verified budget crops.
const (
	Unknown Kind = iota
	NormalizedOnly
	BudgetCrop
)

type observerKey struct{}

// WithObserver observes a classified built-in tailoring change.
func WithObserver(ctx context.Context, observe func(Kind)) context.Context {
	return context.WithValue(ctx, observerKey{}, observe)
}

// Observer returns the request-local observer; normal callers have none.
func Observer(ctx context.Context) func(Kind) {
	if ctx == nil {
		return nil
	}
	observe, _ := ctx.Value(observerKey{}).(func(Kind))
	return observe
}
