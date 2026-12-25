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
	"fmt"
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// ErrAppendAttemptRevoked indicates that ownership of a single AppendEvent
// attempt was revoked after the hook chain exited without entering final
// storage, blocking any late hook next() or same-context re-entry invocation.
var ErrAppendAttemptRevoked = errors.New("append event attempt revoked")

const (
	attemptPending uint32 = iota
	attemptEntered
	attemptRevoked
)

// AppendAttemptProbe observes one specific AppendEvent call passing through
// RunAppendEventHooks and arbitrates final-storage entry, same-event re-entry,
// and fallback revocation under one mutex. The mutex guards only state
// transitions; user hooks and storage I/O always execute outside the lock.
type AppendAttemptProbe struct {
	targetSess        *session.Session
	targetEvt         *event.Event
	targetKey         session.Key
	targetEventID     string
	requiredStateKeys []string
	preFinalValidator func(*session.AppendEventContext) error

	mu            sync.Mutex
	observed      bool
	hookDone      bool
	reentered     bool
	state         uint32 // attemptPending -> attemptEntered | attemptRevoked
	validationErr error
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
	var eventID string
	if evt != nil {
		eventID = evt.ID
	}
	return &AppendAttemptProbe{
		targetSess:    sess,
		targetEvt:     evt,
		targetKey:     key,
		targetEventID: eventID,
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

func bindAppendAttemptProbe(
	ctx *session.AppendEventContext,
) (probe *AppendAttemptProbe, primary bool, err error) {
	if ctx == nil || ctx.Context == nil {
		return nil, false, nil
	}
	p, _ := ctx.Context.Value(appendAttemptProbeKey{}).(*AppendAttemptProbe)
	if p == nil || ctx.Key != p.targetKey {
		return nil, false, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.observed {
		if ctx.Session != p.targetSess || ctx.Event != p.targetEvt {
			return nil, false, nil
		}
		if p.state == attemptRevoked {
			return nil, false, ErrAppendAttemptRevoked
		}
		p.observed = true
		return p, true, nil
	}
	if ctx.Event == nil ||
		(ctx.Event != p.targetEvt && (p.targetEventID == "" || ctx.Event.ID != p.targetEventID)) {
		return nil, false, nil
	}
	if p.state == attemptRevoked {
		return nil, false, ErrAppendAttemptRevoked
	}
	p.reentered = true
	return p, false, nil
}

// SetRequiredStateKeys configures explicit mandatory StateDelta keys that must
// still be present on the actual event passed to final storage.
func (p *AppendAttemptProbe) SetRequiredStateKeys(keys ...string) {
	if p == nil || len(keys) == 0 {
		return
	}
	p.requiredStateKeys = append([]string(nil), keys...)
}

// SetPreFinalValidator configures a domain-agnostic validation callback invoked
// immediately before final storage entry (prior to tryEnterFinal). A non-nil
// error is recorded on ValidationErr and prevents final storage without marking
// the attempt entered.
func (p *AppendAttemptProbe) SetPreFinalValidator(
	fn func(*session.AppendEventContext) error,
) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.preFinalValidator = fn
	p.mu.Unlock()
}

// ValidationErr returns the pre-final validation failure recorded on this
// probe, if any. Callers check this alongside EnteredFinal so outer hooks that
// swallow next() errors cannot turn a rejected write into success.
func (p *AppendAttemptProbe) ValidationErr() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.validationErr
}

func (p *AppendAttemptProbe) validateBeforeFinal(
	c *session.AppendEventContext,
) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.state == attemptRevoked {
		p.mu.Unlock()
		return ErrAppendAttemptRevoked
	}
	validator := p.preFinalValidator
	p.mu.Unlock()
	for _, key := range p.requiredStateKeys {
		if c == nil || c.Event == nil {
			err := fmt.Errorf("required state key missing before storage: %s", key)
			p.recordValidationErr(err)
			return err
		}
		if _, ok := c.Event.StateDelta[key]; !ok {
			err := fmt.Errorf("required state key missing before storage: %s", key)
			p.recordValidationErr(err)
			return err
		}
	}
	if validator != nil {
		if err := validator(c); err != nil {
			p.recordValidationErr(err)
			return err
		}
	}
	return nil
}

func (p *AppendAttemptProbe) recordValidationErr(err error) {
	p.mu.Lock()
	if p.validationErr == nil {
		p.validationErr = err
	}
	p.mu.Unlock()
}

func (p *AppendAttemptProbe) markHookDone() {
	p.mu.Lock()
	p.hookDone = true
	p.mu.Unlock()
}

func (p *AppendAttemptProbe) tryEnterFinal() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state != attemptPending {
		return false
	}
	p.state = attemptEntered
	return true
}

// TryRevokeAfterAbort atomically revokes final-storage entry once the primary
// hook chain has returned without entering final or re-entering on the same
// logical event. It returns true only when the call definitely passed through
// RunAppendEventHooks, returned cleanly, never entered final, and saw no
// alternate same-event write path; otherwise callers must degrade to B1.
func (p *AppendAttemptProbe) TryRevokeAfterAbort() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.observed || !p.hookDone || p.reentered || p.state != attemptPending {
		return false
	}
	p.state = attemptRevoked
	return true
}

// EnteredFinal reports whether the probed attempt entered final storage.
func (p *AppendAttemptProbe) EnteredFinal() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state == attemptEntered
}

// Observed reports whether the primary attempt entered RunAppendEventHooks
// with a matching target session and event.
func (p *AppendAttemptProbe) Observed() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.observed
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
	probe, primary, bindErr := bindAppendAttemptProbe(ctx)
	if bindErr != nil {
		return bindErr
	}
	if primary {
		defer probe.markHookDone()
	}

	// Wrap final as a hook that ignores next (it's the terminal)
	allHooks := make([]session.AppendEventHook, 0, len(hooks)+1)
	allHooks = append(allHooks, hooks...)
	if final != nil {
		if probe != nil {
			origFinal := final
			final = func(c *session.AppendEventContext, next func() error) error {
				if err := probe.validateBeforeFinal(c); err != nil {
					return err
				}
				if !probe.tryEnterFinal() {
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
