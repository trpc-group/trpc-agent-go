//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package hook provides internal hook execution utilities for session services.
package hook

import (
	"context"
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/session"
)

type acceptedAppendsKey struct{}

// TrackAcceptedAppends records event IDs accepted by the terminal append,
// including asynchronous writes that may not yet be visible to readers.
func TrackAcceptedAppends(ctx context.Context) context.Context {
	return context.WithValue(ctx, acceptedAppendsKey{}, &sync.Map{})
}

// HasAcceptedAppend reports whether a tracked event ID matches the predicate.
func HasAcceptedAppend(ctx context.Context, matches func(string) bool) bool {
	accepted, _ := ctx.Value(acceptedAppendsKey{}).(*sync.Map)
	if accepted == nil {
		return false
	}
	var found bool
	accepted.Range(func(id, _ any) bool {
		found = matches(id.(string))
		return !found
	})
	return found
}

// An outer hook may replace the event and fail after next has queued it.
// Remember both IDs so the caller can still identify its original append.
func trackTerminalAppend(c *session.AppendEventContext, final session.AppendEventHook) session.AppendEventHook {
	if c == nil || c.Context == nil || c.Event == nil {
		return final
	}
	accepted, _ := c.Context.Value(acceptedAppendsKey{}).(*sync.Map)
	if accepted == nil {
		return final
	}
	originalID := c.Event.ID
	return func(c *session.AppendEventContext, next func() error) error {
		err := final(c, next)
		if e := c.Event; err == nil && e != nil && e.Response != nil && !e.IsPartial && e.IsValidContent() {
			accepted.Store(originalID, struct{}{})
			if e.ID != originalID {
				accepted.Store(e.ID, struct{}{})
			}
		}
		return err
	}
}

// RunAppendEventHooks executes AppendEvent hooks chain.
// The final hook performs the actual storage operation.
func RunAppendEventHooks(
	hooks []session.AppendEventHook,
	ctx *session.AppendEventContext,
	final session.AppendEventHook,
) error {
	// Wrap final as a hook that ignores next (it's the terminal)
	allHooks := make([]session.AppendEventHook, 0, len(hooks)+1)
	allHooks = append(allHooks, hooks...)
	if final != nil {
		allHooks = append(allHooks, trackTerminalAppend(ctx, final))
	}

	if len(allHooks) == 0 {
		return nil
	}

	var run func(idx int) error
	run = func(idx int) error {
		if idx >= len(allHooks) {
			return nil
		}
		return allHooks[idx](ctx, func() error { return run(idx + 1) })
	}
	return run(0)
}

// RunGetSessionHooks executes GetSession hooks chain.
// The final hook performs the actual storage retrieval.
func RunGetSessionHooks(
	hooks []session.GetSessionHook,
	ctx *session.GetSessionContext,
	final session.GetSessionHook,
) (*session.Session, error) {
	// Wrap final as a hook that ignores next (it's the terminal)
	allHooks := make([]session.GetSessionHook, 0, len(hooks)+1)
	allHooks = append(allHooks, hooks...)
	if final != nil {
		allHooks = append(allHooks, final)
	}

	if len(allHooks) == 0 {
		return nil, nil
	}

	var run func(idx int) (*session.Session, error)
	run = func(idx int) (*session.Session, error) {
		if idx >= len(allHooks) {
			return nil, nil
		}
		return allHooks[idx](ctx, func() (*session.Session, error) { return run(idx + 1) })
	}
	return run(0)
}
