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
	"sync"
	"sync/atomic"
	"testing"
)

func TestModelCallBudgetConcurrentReservations(t *testing.T) {
	for _, maxCalls := range []int{0, 1, 2, 3} {
		ctx, budget := WithModelCallBudget(context.Background(), maxCalls)
		var reserved atomic.Int32
		var callers sync.WaitGroup
		for i := 0; i < 24; i++ {
			callers.Add(1)
			go func() {
				defer callers.Done()
				if ReserveModelCall(ctx) {
					reserved.Add(1)
				}
			}()
		}
		callers.Wait()
		if got := int(reserved.Load()); got != maxCalls || budget.Remaining() != 0 {
			t.Fatalf("limit %d: reserved=%d left=%d", maxCalls, got, budget.Remaining())
		}
	}
	if !ReserveModelCall(context.Background()) || !CanAttemptModelCall(context.Background()) {
		t.Fatal("unconfigured budget changed default")
	}
}

func TestModelCallBudgetInheritBlocksReplacement(t *testing.T) {
	current, budget := WithModelCallBudget(context.Background(), 1)
	next, other := WithModelCallBudget(context.Background(), 4)
	ctx := InheritModelCallBudget(next, current)
	if !ReserveModelCall(ctx) || ReserveModelCall(ctx) || budget.Remaining() != 0 || other.Remaining() != 4 {
		t.Fatal("context replacement bypassed budget or charged an unrelated job")
	}
}
