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

// ErrTrackerClosed indicates the owning Runner event loop exited before
// acknowledging a pending event receipt.
var ErrTrackerClosed = errors.New("event receipt tracker closed")

// Tracker coordinates error-bearing event receipts within one Runner run.
type Tracker struct {
	mu       sync.Mutex
	waiters  map[string]chan error
	closed   bool
	closeErr error
}

// NewTracker creates an empty receipt tracker.
func NewTracker() *Tracker {
	return &Tracker{}
}

// Attach binds a receipt tracker to the invocation.
func Attach(inv *agent.Invocation, tracker *Tracker) {
	if inv == nil || tracker == nil {
		return
	}
	inv.SetState(StateKeyEventReceipts, tracker)
}

func trackerFor(inv *agent.Invocation) *Tracker {
	t, _ := agent.GetStateValue[*Tracker](inv, StateKeyEventReceipts)
	return t
}

// IsAttached reports whether a receipt tracker is attached to the invocation.
func IsAttached(inv *agent.Invocation) bool {
	return trackerFor(inv) != nil
}

// Clear closes the tracker (waking any stranded waiters) and removes it from
// the invocation.
func Clear(inv *agent.Invocation) {
	if inv == nil {
		return
	}
	if t := trackerFor(inv); t != nil {
		t.Close(ErrTrackerClosed)
	}
	inv.DeleteState(StateKeyEventReceipts)
}

// Close marks the tracker closed and wakes all currently registered waiters
// with err (defaulting to ErrTrackerClosed).
func (t *Tracker) Close(err error) {
	if t == nil {
		return
	}
	if err == nil {
		err = ErrTrackerClosed
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	t.closeErr = err
	waiters := t.waiters
	t.waiters = nil
	t.mu.Unlock()
	for _, ch := range waiters {
		select {
		case ch <- err:
		default:
		}
	}
}

// Acknowledge completes a registered event receipt after Runner finishes
// processing the event. Late or duplicate acknowledgements are non-blocking
// no-ops.
func Acknowledge(inv *agent.Invocation, eventID string, err error) {
	t := trackerFor(inv)
	if t == nil || eventID == "" {
		return
	}
	t.Acknowledge(eventID, err)
}

// Acknowledge completes the registered receipt for eventID on this tracker.
func (t *Tracker) Acknowledge(eventID string, err error) {
	if t == nil || eventID == "" {
		return
	}
	t.mu.Lock()
	ch := t.waiters[eventID]
	delete(t.waiters, eventID)
	t.mu.Unlock()
	if ch != nil {
		select {
		case ch <- err:
		default:
		}
	}
}

// EmitAndWait registers a receipt waiter keyed by evt.ID before emitting evt,
// marks evt.RequiresCompletion, emits evt, and waits for Runner's receipt,
// context cancellation, or timeout.
func EmitAndWait(
	ctx context.Context,
	inv *agent.Invocation,
	out chan<- *event.Event,
	evt *event.Event,
	timeout time.Duration,
) error {
	if evt == nil {
		return nil
	}
	t := trackerFor(inv)
	if t == nil {
		return errors.New("event receipt tracker is not attached")
	}
	if evt.ID == "" {
		return errors.New("event receipt requires a non-empty event ID")
	}
	ch := make(chan error, 1)
	t.mu.Lock()
	if t.closed {
		err := t.closeErr
		t.mu.Unlock()
		return err
	}
	if t.waiters == nil {
		t.waiters = make(map[string]chan error)
	}
	t.waiters[evt.ID] = ch
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		if t.waiters != nil && t.waiters[evt.ID] == ch {
			delete(t.waiters, evt.ID)
		}
		t.mu.Unlock()
	}()

	evt.RequiresCompletion = true
	if err := agent.EmitEvent(ctx, inv, out, evt); err != nil {
		return err
	}
	// If ctx's own deadline is at or before timeout, wait directly on ctx.Done()
	// so deadline expiration deterministically returns context.DeadlineExceeded
	// rather than racing an internal timer.
	if deadline, ok := ctx.Deadline(); ok {
		if timeout <= 0 || time.Until(deadline) <= timeout {
			select {
			case err := <-ch:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	if timeout <= 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("timed out waiting for event receipt: %s", evt.ID)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("timed out waiting for event receipt: %s", evt.ID)
	}
}
