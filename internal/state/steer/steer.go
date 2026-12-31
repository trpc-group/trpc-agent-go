//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

// Package steer provides invocation-scoped queued user-message storage.
// Runner uses it to accept steer messages for an active run, while llmflow
// drains and persists them only at safe loop boundaries.
package steer

import (
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// StateKeyQueuedUserMessages is the invocation state key used by Attach.
const StateKeyQueuedUserMessages = "__queued_user_messages__"

// stateKeyBorrowed marks an attachment as non-owning: the invocation may drain
// the queue but must not close it (see AttachBorrowed and Close).
const stateKeyBorrowed = "__queued_user_messages_borrowed__"

// stateKeyInitialInputVerifier holds a read-only verifier checking that
// required initial turn inputs are present in session history. It is NOT
// inherited automatically by Invocation.Clone so child sub-agents never
// receive root turn checks, and is explicitly forwarded only to framework-owned
// main-path invocations (such as Ralph iterations and candidate attempts).
const stateKeyInitialInputVerifier = "__steer_initial_input_verifier__"

const (
	// ExtensionKeyQueuedUserMessage marks events emitted when queued user
	// messages are consumed at a safe boundary.
	ExtensionKeyQueuedUserMessage = "trpc_agent.steer.queued_user_message"

	// QueuedUserMessageStatusConsumed is the status for consumed queued
	// user-message events.
	QueuedUserMessageStatusConsumed = "consumed"
)

// QueuedUserMessageMetadata describes the queued user-message event state.
type QueuedUserMessageMetadata struct {
	Status string `json:"status"`
}

// Queue stores queued user messages in FIFO order and, when active steering is
// enabled, coordinates preemption and decision admission for the current model
// cycle under the same mutex.
type Queue struct {
	mu       sync.Mutex
	messages []model.Message
	closed   bool
	enabled  bool
	cycle    *Cycle
	err      error
}

// NewQueue creates an empty queue.
func NewQueue() *Queue {
	return &Queue{}
}

// Enqueue appends a defensive copy of one message unless the queue has been
// closed. When active steering is enabled and an uncommitted model cycle is
// registered, Enqueue marks that cycle preempted under the lock and cancels it
// outside the lock.
func (q *Queue) Enqueue(message model.Message) bool {
	if q == nil {
		return false
	}

	cloned := CloneMessage(message)
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return false
	}
	q.messages = append(q.messages, cloned)
	var cancel func(error)
	if q.enabled && q.cycle != nil && !q.cycle.accepted && !q.cycle.interrupted {
		q.cycle.interrupted = true
		cancel = q.cycle.cancel
	}
	q.mu.Unlock()
	if cancel != nil {
		cancel(ErrPreempted)
	}
	return true
}

// Drain returns all queued messages in FIFO order.
func (q *Queue) Drain() []model.Message {
	if q == nil {
		return nil
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.messages) == 0 {
		return nil
	}
	drained := append([]model.Message(nil), q.messages...)
	q.messages = nil
	return drained
}

// Discard removes all queued messages without closing the queue.
func (q *Queue) Discard() []model.Message {
	if q == nil {
		return nil
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.messages) == 0 {
		return nil
	}
	discarded := append([]model.Message(nil), q.messages...)
	q.messages = nil
	return discarded
}

// Close rejects future enqueues.
func (q *Queue) Close() {
	if q == nil {
		return
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
}

// CloseIfEmpty closes the queue only when nothing is pending, checking and
// closing under one lock so no Enqueue can slip in between. It reports whether
// the queue is closed. When it returns false, messages are still queued and the
// queue stays open for the caller to drain.
func (q *Queue) CloseIfEmpty() bool {
	if q == nil {
		return true
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.messages) > 0 {
		return false
	}
	q.closed = true
	return true
}

// Attach binds a queue to the invocation. The invocation owns the queue: a
// subsequent Close (or Clear) closes it.
func Attach(inv *agent.Invocation, queue *Queue) {
	if inv == nil || queue == nil {
		return
	}
	inv.SetState(StateKeyQueuedUserMessages, queue)
	// Establish owning semantics unconditionally: clear any stale borrowed
	// marker so Close/Clear close the queue regardless of a prior
	// AttachBorrowed on this invocation.
	inv.DeleteState(stateKeyBorrowed)
}

// AttachBorrowed binds a queue to the invocation without ownership: the
// invocation may drain the queue, but Close (and Clear) leave it open so the
// true owner can keep accepting enqueues. The ralph loop uses this to share the
// run's live queue with each iteration's inner agent — the inner llmflow closes
// its invocation queue when it finishes, but that must not close the run-level
// queue the runner enqueues onto across iterations.
func AttachBorrowed(inv *agent.Invocation, queue *Queue) {
	if inv == nil || queue == nil {
		return
	}
	inv.SetState(StateKeyQueuedUserMessages, queue)
	inv.SetState(stateKeyBorrowed, true)
}

// isBorrowed reports whether the invocation holds a non-owning attachment.
func isBorrowed(inv *agent.Invocation) bool {
	borrowed, ok := agent.GetStateValue[bool](inv, stateKeyBorrowed)
	return ok && borrowed
}

// IsAttached reports whether a queue is attached to the invocation.
func IsAttached(inv *agent.Invocation) bool {
	queue, ok := agent.GetStateValue[*Queue](
		inv,
		StateKeyQueuedUserMessages,
	)
	return ok && queue != nil
}

// Drain removes and returns queued messages from the invocation.
func Drain(inv *agent.Invocation) []model.Message {
	queue, ok := agent.GetStateValue[*Queue](
		inv,
		StateKeyQueuedUserMessages,
	)
	if !ok || queue == nil {
		return nil
	}
	return queue.Drain()
}

// Close rejects future enqueues for the invocation queue. A borrowed
// attachment (see AttachBorrowed) is left open: only its owner may close it.
func Close(inv *agent.Invocation) {
	if inv == nil || isBorrowed(inv) {
		return
	}
	queue, ok := agent.GetStateValue[*Queue](
		inv,
		StateKeyQueuedUserMessages,
	)
	if ok && queue != nil {
		queue.Close()
	}
}

// CloseIfEmpty closes the invocation queue only when no message is pending. It
// returns false when queued messages remain, so the caller can drain them
// before closing. With no queue attached, or a borrowed attachment (which this
// invocation must not close), there is nothing to hold back and it returns true.
func CloseIfEmpty(inv *agent.Invocation) bool {
	if inv == nil || isBorrowed(inv) {
		return true
	}
	queue, ok := agent.GetStateValue[*Queue](
		inv,
		StateKeyQueuedUserMessages,
	)
	if !ok || queue == nil {
		return true
	}
	return queue.CloseIfEmpty()
}

// Clear closes the queue (unless borrowed) and removes it from the invocation.
func Clear(inv *agent.Invocation) {
	if inv == nil {
		return
	}
	borrowed := isBorrowed(inv)
	Close(inv)
	inv.DeleteState(StateKeyQueuedUserMessages)
	inv.DeleteState(stateKeyBorrowed)
	if !borrowed {
		inv.DeleteState(stateKeyInitialInputVerifier)
	}
}

// AttachInitialInputVerifier binds a read-only initial-turn history verifier
// onto inv.
func AttachInitialInputVerifier(inv *agent.Invocation, verifier func() error) {
	if inv == nil || verifier == nil {
		return
	}
	inv.SetState(stateKeyInitialInputVerifier, verifier)
}

// CopyInitialInputVerifier forwards only the read-only initial-turn verifier
// from src to dst without copying queue ownership or write capabilities.
func CopyInitialInputVerifier(src, dst *agent.Invocation) {
	if src == nil || dst == nil {
		return
	}
	verifier, ok := agent.GetStateValue[func() error](src, stateKeyInitialInputVerifier)
	if ok && verifier != nil {
		dst.SetState(stateKeyInitialInputVerifier, verifier)
	}
}

// VerifyInitialInputs runs any read-only initial-turn history verifier bound to
// inv. It returns nil when no verifier is attached.
func VerifyInitialInputs(inv *agent.Invocation) error {
	if inv == nil {
		return nil
	}
	verifier, ok := agent.GetStateValue[func() error](inv, stateKeyInitialInputVerifier)
	if !ok || verifier == nil {
		return nil
	}
	return verifier()
}
