//
// Tencent is pleased to support the open source community by making trpc-agent-go
// available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

// Package receipt provides invocation-scoped two-phase event completion
// tracking between Runner and Flow.
//
// Phase 1 waits for Runner to claim the event from the agent event channel
// without starting the processing timeout timer, so slow downstream clients
// stalling Runner's output channel do not trigger false completion timeouts.
// Phase 2 starts the processing timeout timer only after Runner claims the
// event and completes when Runner settles persistence before forwarding the
// event to the client.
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
// It is intentionally excluded from Invocation.Clone's inherited state allowlist
// so isolated child runners (such as AgentTool or custom tools that consume
// child event streams directly) never deadlock waiting for the root Runner.
const StateKeyEventReceipts = "__event_receipts__"

// stateKeyBorrowed marks a non-owning attachment so inner Clear/Close calls
// leave the owning Runner's tracker open.
const stateKeyBorrowed = "__event_receipts_borrowed__"

var (
	// ErrTrackerClosed indicates the owning Runner event loop exited before
	// acknowledging a pending event receipt.
	ErrTrackerClosed = errors.New("event receipt tracker closed")
	// ErrWaitTimeout indicates Runner claimed the event but did not settle
	// processing within the allotted completion timeout.
	ErrWaitTimeout = errors.New("event receipt processing timed out")
)

type waiter struct {
	claimed   chan struct{}
	done      chan struct{}
	isClaimed bool
	settled   bool
	err       error
}

// Tracker coordinates two-phase event completion waits within one Runner run.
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

// AttachBorrowed binds a receipt tracker without ownership so inner Clear/Close
// calls do not close the owning Runner's tracker.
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

// FromInvocation returns the tracker attached to inv, if any.
func FromInvocation(inv *agent.Invocation) *Tracker {
	t, _ := agent.GetStateValue[*Tracker](inv, StateKeyEventReceipts)
	return t
}

// IsAttached reports whether a receipt tracker is attached to inv.
func IsAttached(inv *agent.Invocation) bool {
	return FromInvocation(inv) != nil
}

// Close closes the invocation's owned receipt tracker (waking any pending
// waiters and unblocking emits) without removing it from inv. Borrowed
// attachments are left open.
func Close(inv *agent.Invocation, err error) {
	if inv == nil || isBorrowed(inv) {
		return
	}
	if t := FromInvocation(inv); t != nil {
		t.Close(err)
	}
}

// Clear closes the tracker (unless borrowed) and removes it from inv.
func Clear(inv *agent.Invocation) {
	if inv == nil {
		return
	}
	Close(inv, ErrTrackerClosed)
	inv.DeleteState(StateKeyEventReceipts)
	inv.DeleteState(stateKeyBorrowed)
}

// Claim marks an event ID as picked up by Runner's event loop, transitioning
// any registered waiter from queue wait (Phase 1) into processing wait (Phase 2).
func Claim(inv *agent.Invocation, eventID string) bool {
	t := FromInvocation(inv)
	if t == nil {
		return false
	}
	return t.Claim(eventID)
}

// Acknowledge settles a registered waiter before Runner forwards the event to
// downstream clients. Calling Acknowledge more than once for the same event ID
// is a safe no-op.
func Acknowledge(inv *agent.Invocation, eventID string, err error) {
	if t := FromInvocation(inv); t != nil {
		t.Acknowledge(eventID, err)
	}
}

// Close marks the tracker closed, aborts blocked emits, and wakes all
// registered waiters with err (defaulting to ErrTrackerClosed).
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
			w.err = err
			close(w.done)
		}
	}
	t.mu.Unlock()
	if cancel != nil {
		cancel(err)
	}
}

func (t *Tracker) register(eventID string) (*waiter, error) {
	if t == nil {
		return nil, errors.New("receipt tracker is nil")
	}
	if eventID == "" {
		return nil, errors.New("event ID is empty")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ensureInitLocked()
	if t.closed {
		return nil, t.closeErr
	}
	if t.waiters == nil {
		t.waiters = make(map[string]*waiter)
	}
	if existing, ok := t.waiters[eventID]; ok {
		return existing, nil
	}
	w := &waiter{
		claimed: make(chan struct{}),
		done:    make(chan struct{}),
	}
	t.waiters[eventID] = w
	return w, nil
}

func (t *Tracker) unregister(eventID string, w *waiter) {
	if t == nil || eventID == "" || w == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.waiters[eventID] == w {
		delete(t.waiters, eventID)
	}
}

// Claim transitions eventID's waiter from Phase 1 (queued) into Phase 2
// (processing), returning true when a pending waiter was found and claimed.
func (t *Tracker) Claim(eventID string) bool {
	if t == nil || eventID == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	w, ok := t.waiters[eventID]
	if !ok || w.settled {
		return false
	}
	if !w.isClaimed {
		w.isClaimed = true
		close(w.claimed)
	}
	return true
}

// Acknowledge settles eventID's waiter with err (nil for success) and removes
// it from the tracker.
func (t *Tracker) Acknowledge(eventID string, err error) {
	if t == nil || eventID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	w, ok := t.waiters[eventID]
	if !ok {
		return
	}
	delete(t.waiters, eventID)
	if !w.settled {
		w.settled = true
		w.err = err
		close(w.done)
	}
}

func (t *Tracker) closedContext() context.Context {
	t.mu.Lock()
	t.ensureInitLocked()
	ctx := t.closeCtx
	t.mu.Unlock()
	return ctx
}

// EmitAndWait registers a receipt waiter for evt, sends evt onto out, and waits
// in two phases until Runner acknowledges completion, an external wrapper
// signals the public Invocation.NotifyCompletion notice channel, the Run
// context ends, the tracker closes, or the post-Claim processing timeout
// expires.
func (t *Tracker) EmitAndWait(
	ctx context.Context,
	inv *agent.Invocation,
	out chan<- *event.Event,
	evt *event.Event,
	processingTimeout time.Duration,
) error {
	if evt == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	agent.InjectIntoEvent(inv, evt)
	eventID := evt.ID
	w, err := t.register(eventID)
	if err != nil {
		return err
	}
	defer t.unregister(eventID, w)

	var noticeCh chan any
	if inv != nil && eventID != "" {
		noticeCh = inv.AddNoticeChannel(ctx, agent.GetAppendEventNoticeKey(eventID))
	}

	closeCtx := t.closedContext()
	if err := emitWithClose(ctx, closeCtx, out, evt); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}

	// Phase 1: wait for Runner to claim the event (or settle immediately)
	// without charging the processing timeout while a slow client stalls an
	// earlier event on Runner's output channel. Also listen to the public
	// Invocation notice channel so custom Agent wrappers that consume events
	// locally and call inv.NotifyCompletion remain compatible.
	select {
	case <-w.done:
		return t.waiterOutcome(ctx, w)
	case <-noticeCh:
		return t.noticeOutcome(ctx, w)
	case <-w.claimed:
	case <-ctx.Done():
		return ctx.Err()
	}

	return t.waitPhase2(ctx, eventID, w, noticeCh, processingTimeout)
}

func (t *Tracker) waitPhase2(
	ctx context.Context,
	eventID string,
	w *waiter,
	noticeCh <-chan any,
	processingTimeout time.Duration,
) error {
	// Phase 2: Runner claimed the event; enforce processingTimeout if positive.
	// When ctx already has a real cancellation channel with a deadline at or
	// before processingTimeout, rely on <-ctx.Done() directly instead of a
	// competing timer that can fire microseconds before ctx.Done() and
	// misclassify a Run deadline as ErrWaitTimeout.
	if processingTimeout <= 0 || ctxDeadlineBoundsTimeout(ctx, processingTimeout) {
		select {
		case <-w.done:
			return t.waiterOutcome(ctx, w)
		case <-noticeCh:
			return t.noticeOutcome(ctx, w)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	timer := time.NewTimer(processingTimeout)
	defer timer.Stop()
	select {
	case <-w.done:
		return t.waiterOutcome(ctx, w)
	case <-noticeCh:
		return t.noticeOutcome(ctx, w)
	case <-timer.C:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w: event %s after %s", ErrWaitTimeout, eventID, processingTimeout)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func ctxDeadlineBoundsTimeout(ctx context.Context, timeout time.Duration) bool {
	if ctx == nil || ctx.Done() == nil {
		return false
	}
	deadline, ok := ctx.Deadline()
	return ok && time.Until(deadline) <= timeout
}

func (t *Tracker) waiterOutcome(ctx context.Context, w *waiter) error {
	t.mu.Lock()
	err := w.err
	t.mu.Unlock()
	if err != nil && errors.Is(err, ErrTrackerClosed) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
	}
	return err
}

// noticeOutcome resolves a wakeup from Invocation.NotifyCompletion.
// When Runner exits or hits deadline it calls receipt.Clear (marking the
// tracker closed and settling pending waiters with an error) before
// CleanupNotice closes notice channels; honoring settled/closed prevents
// CleanupNotice from being misclassified as a nil success.
func (t *Tracker) noticeOutcome(ctx context.Context, w *waiter) error {
	t.mu.Lock()
	settled := w.settled
	closed := t.closed
	closeErr := t.closeErr
	t.mu.Unlock()
	if settled {
		return t.waiterOutcome(ctx, w)
	}
	if closed {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if closeErr != nil {
			return closeErr
		}
		return ErrTrackerClosed
	}
	return nil
}

func emitWithClose(
	ctx context.Context,
	closeCtx context.Context,
	out chan<- *event.Event,
	evt *event.Event,
) error {
	if out == nil {
		return errors.New("event channel is nil")
	}
	// Check cancellation/close first so an already-closed tracker or canceled
	// context does not nondeterministically enqueue into a buffered channel.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-closeCtx.Done():
		if cause := context.Cause(closeCtx); cause != nil {
			return cause
		}
		return ErrTrackerClosed
	default:
	}
	select {
	case out <- evt:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-closeCtx.Done():
		if cause := context.Cause(closeCtx); cause != nil {
			return cause
		}
		return ErrTrackerClosed
	}
}
