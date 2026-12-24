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
	"errors"
	"sync/atomic"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// ErrAppendAttemptRevoked indicates that ownership of a single AppendEvent
// attempt was revoked after the hook chain exited without entering final
// storage, blocking any late or repeated hook next() invocation.
var ErrAppendAttemptRevoked = errors.New("append event attempt revoked")

const (
	attemptPending uint32 = iota
	attemptEntered
	attemptRevoked
)

// AppendAttemptProbe observes one specific AppendEvent call passing through
// RunAppendEventHooks and arbitrates final-storage entry against fallback
// revocation via lock-free CAS transitions.
type AppendAttemptProbe struct {
	targetSess *session.Session
	targetEvt  *event.Event
	targetKey  session.Key

	observed atomic.Bool
	hookDone atomic.Bool
	state    atomic.Uint32 // attemptPending -> attemptEntered | attemptRevoked
}

type appendAttemptProbeKey struct{}

// NewAppendAttemptProbe creates a single-use probe bound to sess and evt.
func NewAppendAttemptProbe(
	sess *session.Session,
	evt *event.Event,
) *AppendAttemptProbe {
	var key session.Key
	if sess != nil {
		key = session.Key{
			AppName:   sess.AppName,
			UserID:    sess.UserID,
			SessionID: sess.ID,
		}
	}
	return &AppendAttemptProbe{
		targetSess: sess,
		targetEvt:  evt,
		targetKey:  key,
	}
}

// WithAppendAttemptProbe attaches probe to ctx for RunAppendEventHooks.
func WithAppendAttemptProbe(
	ctx context.Context,
	probe *AppendAttemptProbe,
) context.Context {
	if ctx == nil || probe == nil {
		return ctx
	}
	return context.WithValue(ctx, appendAttemptProbeKey{}, probe)
}

func bindAppendAttemptProbe(ctx *session.AppendEventContext) *AppendAttemptProbe {
	if ctx == nil || ctx.Context == nil {
		return nil
	}
	probe, _ := ctx.Context.Value(appendAttemptProbeKey{}).(*AppendAttemptProbe)
	if probe == nil {
		return nil
	}
	if ctx.Session != probe.targetSess || ctx.Event != probe.targetEvt || ctx.Key != probe.targetKey {
		return nil
	}
	if !probe.observed.CompareAndSwap(false, true) {
		return nil
	}
	return probe
}

// TryRevokeAfterAbort atomically revokes final-storage entry once the primary
// hook chain has returned without entering final. It returns true only when
// the call definitely passed through RunAppendEventHooks, returned cleanly,
// and never entered final; otherwise callers must degrade to B1 (no retry).
func (p *AppendAttemptProbe) TryRevokeAfterAbort() bool {
	if p == nil || !p.observed.Load() || !p.hookDone.Load() {
		return false
	}
	return p.state.CompareAndSwap(attemptPending, attemptRevoked)
}

// EnteredFinal reports whether the primary attempt entered final storage.
func (p *AppendAttemptProbe) EnteredFinal() bool {
	return p != nil && p.state.Load() == attemptEntered
}

// Observed reports whether the primary attempt entered RunAppendEventHooks
// with a matching target session and event.
func (p *AppendAttemptProbe) Observed() bool {
	return p != nil && p.observed.Load()
}

// RunAppendEventHooks executes AppendEvent hooks chain.
// The final hook performs the actual storage operation.
func RunAppendEventHooks(
	hooks []session.AppendEventHook,
	ctx *session.AppendEventContext,
	final session.AppendEventHook,
) error {
	// Capture any attempt probe from initial ctx.Context before user hooks can
	// replace ctx.Context, ctx.Session, or ctx.Event.
	probe := bindAppendAttemptProbe(ctx)
	if probe != nil {
		defer probe.hookDone.Store(true)
	}

	// Wrap final as a hook that ignores next (it's the terminal)
	allHooks := make([]session.AppendEventHook, 0, len(hooks)+1)
	allHooks = append(allHooks, hooks...)
	if final != nil {
		if probe != nil {
			origFinal := final
			final = func(c *session.AppendEventContext, next func() error) error {
				if !probe.state.CompareAndSwap(attemptPending, attemptEntered) {
					return ErrAppendAttemptRevoked
				}
				return origFinal(c, next)
			}
		}
		allHooks = append(allHooks, final)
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
