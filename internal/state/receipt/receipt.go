//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package receipt provides invocation-scoped error-bearing event processing
// receipts between Runner and Flow. Unlike plain completion notices, receipts
// return the outcome of Runner plugin execution and session persistence by
// original event ID so Flow never continues inference with missing history.
package receipt

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
)

// StateKeyEventReceipts is the invocation state key used by Attach.
const StateKeyEventReceipts = "__event_receipts__"

// stateKeyBorrowed marks an attachment as non-owning: inner invocations may
// await and acknowledge receipts on the root Runner's tracker, but Close and
// Clear leave the tracker open so the owning Runner controls shutdown.
const stateKeyBorrowed = "__event_receipts_borrowed__"

// ErrTrackerClosed indicates the owning Runner event loop exited before
// acknowledging a pending event receipt.
var ErrTrackerClosed = errors.New("event receipt tracker closed")

type outcome struct {
	value any
	err   error
}

type waiter struct {
	claimed           chan struct{}
	done              chan struct{}
	isClaim           bool
	settled           bool
	requiredStateKeys []string
	res               outcome
}

// Tracker coordinates error-bearing event receipts within one Runner run.
type Tracker struct {
	mu          sync.Mutex
	waiters     map[string]*waiter
	closed      bool
	closeErr    error
	closeCtx    context.Context
	closeCancel context.CancelCauseFunc
}

// NewTracker creates an empty receipt tracker.
func NewTracker() *Tracker {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &Tracker{
		closeCtx:    ctx,
		closeCancel: cancel,
	}
}

func (t *Tracker) ensureInitLocked() {
	if t.closeCtx == nil {
		t.closeCtx, t.closeCancel = context.WithCancelCause(context.Background())
	}
}

// Attach binds a receipt tracker to the invocation with owning semantics.
func Attach(inv *agent.Invocation, tracker *Tracker) {
	if inv == nil || tracker == nil {
		return
	}
	inv.SetState(StateKeyEventReceipts, tracker)
	inv.DeleteState(stateKeyBorrowed)
}

// AttachBorrowed binds a receipt tracker to the invocation without ownership
// so inner Clear/Close calls do not close the owning Runner's tracker.
func AttachBorrowed(inv *agent.Invocation, tracker *Tracker) {
	if inv == nil || tracker == nil {
		return
	}
	inv.SetState(StateKeyEventReceipts, tracker)
	inv.SetState(stateKeyBorrowed, true)
}

func isBorrowed(inv *agent.Invocation) bool {
	borrowed, ok := agent.GetStateValue[bool](inv, stateKeyBorrowed)
	return ok && borrowed
}

func trackerFor(inv *agent.Invocation) *Tracker {
	t, _ := agent.GetStateValue[*Tracker](inv, StateKeyEventReceipts)
	return t
}

// FromInvocation returns the tracker attached to inv, if any.
func FromInvocation(inv *agent.Invocation) *Tracker {
	return trackerFor(inv)
}

// IsAttached reports whether a receipt tracker is attached to the invocation.
func IsAttached(inv *agent.Invocation) bool {
	return trackerFor(inv) != nil
}

// Close closes the invocation's owned receipt tracker (waking any stranded
// waiters and aborting blocked emits) without removing it from inv. Borrowed
// attachments are left open.
func Close(inv *agent.Invocation, err error) {
	if inv == nil || isBorrowed(inv) {
		return
	}
	if t := trackerFor(inv); t != nil {
		t.Close(err)
	}
}

// Clear closes the tracker (unless borrowed) and removes it from the
// invocation.
func Clear(inv *agent.Invocation) {
	if inv == nil {
		return
	}
	Close(inv, ErrTrackerClosed)
	inv.DeleteState(StateKeyEventReceipts)
	inv.DeleteState(stateKeyBorrowed)
}

// Close marks the tracker closed, aborts in-flight emits, and wakes all
// currently registered waiters with err (defaulting to ErrTrackerClosed).
func (t *Tracker) Close(err error) {
	if t == nil {
		return
	}
	if err == nil {
		err = ErrTrackerClosed
	}
	t.mu.Lock()
	t.ensureInitLocked()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	t.closeErr = err
	cancel := t.closeCancel
	waiters := t.waiters
	t.waiters = nil
	for _, w := range waiters {
		if !w.settled {
			w.settled = true
			w.res = outcome{err: err}
			close(w.done)
		}
	}
	t.mu.Unlock()
	cancel(err)
}

// Claim marks eventID as picked up by Runner, starting the processing budget
// for the waiter. It returns false if no unsettled waiter exists for eventID.
func Claim(inv *agent.Invocation, eventID string) bool {
	t := trackerFor(inv)
	if t == nil || eventID == "" {
		return false
	}
	return t.Claim(eventID)
}

// RequiredStateKeys returns a copy of the state keys explicitly registered as
// mandatory for eventID's receipt, if any.
func RequiredStateKeys(inv *agent.Invocation, eventID string) []string {
	t := trackerFor(inv)
	if t == nil || eventID == "" {
		return nil
	}
	return t.RequiredStateKeys(eventID)
}

// RequiredStateKeys returns a copy of the required state keys registered for
// eventID on this tracker.
func (t *Tracker) RequiredStateKeys(eventID string) []string {
	if t == nil || eventID == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	w := t.waiters[eventID]
	if w == nil || len(w.requiredStateKeys) == 0 {
		return nil
	}
	return append([]string(nil), w.requiredStateKeys...)
}

// Claim marks eventID as claimed on this tracker.
func (t *Tracker) Claim(eventID string) bool {
	if t == nil || eventID == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	w := t.waiters[eventID]
	if w == nil || w.settled {
		return false
	}
	if !w.isClaim {
		w.isClaim = true
		close(w.claimed)
	}
	return true
}

// Acknowledge completes a registered event receipt after Runner finishes
// internal processing. It returns true iff this acknowledgement won the
// single-settlement race (false if timed out, canceled, closed, or absent).
func Acknowledge(inv *agent.Invocation, eventID string, err error) bool {
	return AcknowledgeValue(inv, eventID, nil, err)
}

// AcknowledgeValue completes a registered event receipt with an optional
// verified payload value and error. It returns true iff this acknowledgement
// won the single-settlement race.
func AcknowledgeValue(
	inv *agent.Invocation,
	eventID string,
	value any,
	err error,
) bool {
	t := trackerFor(inv)
	if t == nil || eventID == "" {
		return false
	}
	return t.AcknowledgeValue(eventID, value, err)
}

// Acknowledge completes the registered receipt for eventID on this tracker.
func (t *Tracker) Acknowledge(eventID string, err error) bool {
	return t.AcknowledgeValue(eventID, nil, err)
}

// AcknowledgeValue completes the registered receipt for eventID with an
// optional payload value and error.
func (t *Tracker) AcknowledgeValue(
	eventID string,
	value any,
	err error,
) bool {
	if t == nil || eventID == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	w := t.waiters[eventID]
	if w == nil || w.settled {
		return false
	}
	w.settled = true
	w.res = outcome{value: value, err: err}
	delete(t.waiters, eventID)
	close(w.done)
	return true
}

// EmitAndWait registers a receipt waiter keyed by evt.ID before emitting evt,
// marks evt.RequiresCompletion, emits evt, and waits for Runner's receipt,
// context cancellation, tracker closure, or post-claim processing timeout.
func EmitAndWait(
	ctx context.Context,
	inv *agent.Invocation,
	out chan<- *event.Event,
	evt *event.Event,
	timeout time.Duration,
) error {
	_, err := EmitAndWaitValue(ctx, inv, out, evt, timeout)
	return err
}

// EmitAndWait registers a receipt waiter on t keyed by evt.ID before emitting
// evt and waits for settlement, context cancellation, tracker closure, or
// post-claim processing timeout. Using a captured *Tracker avoids lookup races
// with concurrent Clear calls.
func (t *Tracker) EmitAndWait(
	ctx context.Context,
	inv *agent.Invocation,
	out chan<- *event.Event,
	evt *event.Event,
	timeout time.Duration,
) error {
	_, err := t.EmitAndWaitValue(ctx, inv, out, evt, timeout)
	return err
}

// EmitStateAndWait is like EmitAndWait and explicitly registers requiredKeys as
// mandatory session state keys that must survive plugins and enter storage for
// the receipt to succeed.
func EmitStateAndWait(
	ctx context.Context,
	inv *agent.Invocation,
	out chan<- *event.Event,
	evt *event.Event,
	timeout time.Duration,
	requiredKeys ...string,
) error {
	_, err := emitAndWaitValueWithKeys(ctx, inv, out, evt, timeout, requiredKeys)
	return err
}

// EmitStateAndWait is like (*Tracker).EmitAndWait and registers requiredKeys as
// mandatory session state keys on t.
func (t *Tracker) EmitStateAndWait(
	ctx context.Context,
	inv *agent.Invocation,
	out chan<- *event.Event,
	evt *event.Event,
	timeout time.Duration,
	requiredKeys ...string,
) error {
	_, err := t.emitAndWaitValueWithKeys(ctx, inv, out, evt, timeout, requiredKeys)
	return err
}

// EmitAndWaitValue is like EmitAndWait and returns the optional verified
// payload attached to a successful acknowledgement.
func EmitAndWaitValue(
	ctx context.Context,
	inv *agent.Invocation,
	out chan<- *event.Event,
	evt *event.Event,
	timeout time.Duration,
) (any, error) {
	return emitAndWaitValueWithKeys(ctx, inv, out, evt, timeout, nil)
}

// EmitAndWaitValue is like (*Tracker).EmitAndWait and returns the optional
// verified payload attached to a successful acknowledgement on t.
func (t *Tracker) EmitAndWaitValue(
	ctx context.Context,
	inv *agent.Invocation,
	out chan<- *event.Event,
	evt *event.Event,
	timeout time.Duration,
) (any, error) {
	return t.emitAndWaitValueWithKeys(ctx, inv, out, evt, timeout, nil)
}

func emitAndWaitValueWithKeys(
	ctx context.Context,
	inv *agent.Invocation,
	out chan<- *event.Event,
	evt *event.Event,
	timeout time.Duration,
	requiredKeys []string,
) (any, error) {
	if evt == nil {
		return nil, nil
	}
	return trackerFor(inv).emitAndWaitValueWithKeys(ctx, inv, out, evt, timeout, requiredKeys)
}

func (t *Tracker) emitAndWaitValueWithKeys(
	ctx context.Context,
	inv *agent.Invocation,
	out chan<- *event.Event,
	evt *event.Event,
	timeout time.Duration,
	requiredKeys []string,
) (any, error) {
	if evt == nil {
		return nil, nil
	}
	if t == nil {
		return nil, errors.New("event receipt tracker is not attached")
	}
	// Capture ID locally before exposing evt to downstream consumers, which are
	// permitted to mutate evt.ID in place once EmitEvent hands it off.
	eventID := evt.ID
	if eventID == "" {
		return nil, errors.New("event receipt requires a non-empty event ID")
	}
	w, closeCtx, err := t.register(eventID, requiredKeys)
	if err != nil {
		return nil, err
	}

	evt.RequiresCompletion = true
	if emitErr := t.emitWithClose(ctx, closeCtx, inv, out, evt); emitErr != nil {
		res := t.abortWaiter(eventID, w, emitErr)
		return res.value, res.err
	}

	// Phase 1: queued until Runner claims the event, settles it directly, ctx
	// ends, or Tracker closes. Queue backpressure does not consume the
	// post-claim processing budget.
	if res, settled := t.waitForClaim(ctx, eventID, w); settled {
		return res.value, res.err
	}

	// Phase 2: claimed by Runner; enforce the processing timeout (or ctx's
	// earlier deadline).
	res := t.waitForSettlement(ctx, eventID, w, timeout)
	return res.value, res.err
}

func (t *Tracker) register(
	eventID string,
	requiredKeys []string,
) (*waiter, context.Context, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ensureInitLocked()
	if t.closed {
		return nil, nil, t.closeErr
	}
	if t.waiters == nil {
		t.waiters = make(map[string]*waiter)
	}
	if existing := t.waiters[eventID]; existing != nil && !existing.settled {
		return nil, nil, fmt.Errorf("duplicate pending event receipt: %s", eventID)
	}
	var keys []string
	for _, k := range requiredKeys {
		if k != "" {
			keys = append(keys, k)
		}
	}
	w := &waiter{
		claimed:           make(chan struct{}),
		done:              make(chan struct{}),
		requiredStateKeys: keys,
	}
	t.waiters[eventID] = w
	return w, t.closeCtx, nil
}

func (t *Tracker) emitWithClose(
	ctx context.Context,
	closeCtx context.Context,
	inv *agent.Invocation,
	out chan<- *event.Event,
	evt *event.Event,
) error {
	if closeCtx.Err() != nil {
		return context.Cause(closeCtx)
	}
	sendCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(closeCtx, cancel)
	defer stop()
	if closeCtx.Err() != nil {
		return context.Cause(closeCtx)
	}
	err := agent.EmitEvent(sendCtx, inv, out, evt)
	if err != nil && closeCtx.Err() != nil && ctx.Err() == nil {
		return context.Cause(closeCtx)
	}
	return err
}

func (t *Tracker) waitForClaim(
	ctx context.Context,
	eventID string,
	w *waiter,
) (outcome, bool) {
	select {
	case <-w.done:
		return w.res, true
	case <-w.claimed:
		return outcome{}, false
	case <-ctx.Done():
		return t.abortWaiter(eventID, w, ctx.Err()), true
	}
}

func (t *Tracker) waitForSettlement(
	ctx context.Context,
	eventID string,
	w *waiter,
	timeout time.Duration,
) outcome {
	// If ctx's own deadline is at or before timeout, wait directly on ctx.Done()
	// so deadline expiration deterministically returns context.DeadlineExceeded
	// rather than racing an internal timer.
	if deadline, ok := ctx.Deadline(); ok {
		if timeout <= 0 || time.Until(deadline) <= timeout {
			select {
			case <-w.done:
				return w.res
			case <-ctx.Done():
				return t.abortWaiter(eventID, w, ctx.Err())
			}
		}
	}
	if timeout <= 0 {
		err := ctx.Err()
		if err == nil {
			err = fmt.Errorf("timed out waiting for event receipt: %s", eventID)
		}
		return t.abortWaiter(eventID, w, err)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-w.done:
		return w.res
	case <-ctx.Done():
		return t.abortWaiter(eventID, w, ctx.Err())
	case <-timer.C:
		err := ctx.Err()
		if err == nil {
			err = fmt.Errorf("timed out waiting for event receipt: %s", eventID)
		}
		return t.abortWaiter(eventID, w, err)
	}
}

func (t *Tracker) abortWaiter(
	eventID string,
	w *waiter,
	err error,
) outcome {
	t.mu.Lock()
	defer t.mu.Unlock()
	if w.settled {
		return w.res
	}
	w.settled = true
	w.res = outcome{err: err}
	if t.waiters != nil && t.waiters[eventID] == w {
		delete(t.waiters, eventID)
	}
	close(w.done)
	return w.res
}
