//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package summary

import "context"

type recoveryHookScopeKey struct{}

// recoveryHookScope keeps the worker's lifetime separate from callback values.
type recoveryHookScope struct {
	cleanups []func()
}

func (s *recoveryHookScope) close() {
	for i := len(s.cleanups) - 1; i >= 0; i-- {
		s.cleanups[i]()
	}
}

func inheritRecoveryHookLifetime(next, current context.Context) context.Context {
	if current == nil {
		return next
	}
	scope, _ := current.Value(recoveryHookScopeKey{}).(*recoveryHookScope)
	if scope == nil {
		return next
	}
	if next.Done() != current.Done() {
		// Business values come from next. Preserve the lifetime already
		// established by the worker and previous callbacks.
		parentDeadline, bounded := current.Deadline()
		if businessDeadline, ok := next.Deadline(); bounded && (!ok || parentDeadline.Before(businessDeadline)) {
			var release context.CancelFunc
			next, release = context.WithDeadline(next, parentDeadline)
			scope.cleanups = append(scope.cleanups, release)
		}
		linked, cancel := context.WithCancelCause(next)
		cancelFromParent := func() {
			// The linked deadline already enforces a parent timeout. Let it
			// report DeadlineExceeded rather than racing it with Cancelled.
			if !bounded || current.Err() != context.DeadlineExceeded {
				cancel(context.Cause(current))
			}
		}
		stop := context.AfterFunc(current, cancelFromParent)
		if current.Err() != nil {
			cancelFromParent()
		}
		scope.cleanups = append(scope.cleanups, func() {
			stop()
			cancel(nil)
		})
		next = linked
	}
	return context.WithValue(next, recoveryHookScopeKey{}, scope)
}
