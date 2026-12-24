//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package summarycontext

import (
	"context"
	"errors"
	"sync/atomic"
)

type modelCallBudgetKey struct{}

// ErrModelCallBudgetExhausted reports that a job has already used its
// framework-level model attempts, including failed attempts and retries.
var ErrModelCallBudgetExhausted = errors.New("summary model call budget exhausted")

// ModelCallBudget is shared by all synchronous summary attempts within one
// asynchronous job. It does not count transport-level retries inside a model.
type ModelCallBudget struct {
	remaining atomic.Int64
}

// WithModelCallBudget adds a fresh count to ctx. Nonpositive max exhausts the
// budget immediately; a context without a budget retains its usual behavior.
func WithModelCallBudget(ctx context.Context, maxCalls int) (context.Context, *ModelCallBudget) {
	if ctx == nil {
		ctx = context.Background()
	}
	budget := &ModelCallBudget{}
	budget.remaining.Store(int64(max(maxCalls, 0)))
	return context.WithValue(ctx, modelCallBudgetKey{}, budget), budget
}

// Remaining returns how many new model calls the job can attempt.
func (b *ModelCallBudget) Remaining() int {
	if b == nil {
		return 0
	}
	return int(b.remaining.Load())
}

func modelCallBudgetFromContext(ctx context.Context) *ModelCallBudget {
	if ctx == nil {
		return nil
	}
	budget, _ := ctx.Value(modelCallBudgetKey{}).(*ModelCallBudget)
	return budget
}

// InheritModelCallBudget protects an existing job budget when a callback
// supplies a replacement context, overwriting any unrelated prior budget.
func InheritModelCallBudget(next, current context.Context) context.Context {
	return inheritPointerValue(next, current, modelCallBudgetKey{}, modelCallBudgetFromContext)
}

// CanAttemptModelCall reports whether the job appears able to call the
// model. This only avoids needless retry preparation; dispatch must reserve.
func CanAttemptModelCall(ctx context.Context) bool {
	budget := modelCallBudgetFromContext(ctx)
	return budget == nil || budget.Remaining() > 0
}

// ReserveModelCall claims one actual model attempt. No attached budget means
// unlimited attempts under the existing caller's retry rules.
func ReserveModelCall(ctx context.Context) bool {
	budget := modelCallBudgetFromContext(ctx)
	if budget == nil {
		return true
	}
	for left := budget.remaining.Load(); left > 0; left = budget.remaining.Load() {
		if budget.remaining.CompareAndSwap(left, left-1) {
			return true
		}
	}
	return false
}
