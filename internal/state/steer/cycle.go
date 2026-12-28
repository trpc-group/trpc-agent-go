//
// Tencent is pleased to support the open source community by making
// trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package steer

import (
	"context"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/internal/jsonmap"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

type preemptedError struct{}

func (*preemptedError) Error() string {
	return "model generation interrupted by queued user message"
}

func (*preemptedError) Unwrap() error {
	return context.Canceled
}

// ErrPreempted is the cancellation cause applied to an active model cycle's
// context when queued user input wins response admission. It unwraps to
// context.Canceled so net/http transports and model SDKs that inspect
// errors.Is(err, context.Canceled) recognize preemption as cancellation rather
// than a retryable transport failure.
var ErrPreempted error = &preemptedError{}

// BeginStatus describes the outcome of registering a model call against the
// invocation's steering queue.
type BeginStatus uint8

const (
	// BeginReady indicates no pending input was present and either a new Cycle
	// was installed (active mode) or active steering is disabled.
	BeginReady BeginStatus = iota
	// BeginPending indicates queued user messages are waiting and must be
	// drained before invoking the model.
	BeginPending
	// BeginClosed indicates the queue has already been closed so no further
	// model call should start.
	BeginClosed
	// BeginFailed indicates a fatal run/persistence error has already been
	// recorded on the queue.
	BeginFailed
)

// Cycle coordinates admission of one complete model decision against queued
// user input. All mutable fields are guarded by the owning Queue's mutex.
type Cycle struct {
	queue       *Queue
	cancel      context.CancelCauseFunc
	interrupted bool
	accepted    bool
}

func queueFor(inv *agent.Invocation) *Queue {
	q, _ := agent.GetStateValue[*Queue](inv, StateKeyQueuedUserMessages)
	return q
}

// InterruptModeSupport is optionally implemented by agents (and outer
// wrappers) that enable active steering so Runner can activate fail-closed
// persistence rules before persisting initial turn inputs.
type InterruptModeSupport interface {
	InterruptOnUserMessageEnabled() bool
}

// AgentEnablesInterrupt reports whether ag declares active steering enabled.
func AgentEnablesInterrupt(ag agent.Agent) bool {
	if ag == nil {
		return false
	}
	support, ok := ag.(InterruptModeSupport)
	return ok && support.InterruptOnUserMessageEnabled()
}

// EnableInterrupt activates model-cycle interruption on an attached queue.
func EnableInterrupt(inv *agent.Invocation) {
	q := queueFor(inv)
	if q == nil {
		return
	}
	q.mu.Lock()
	q.enabled = true
	q.mu.Unlock()
}

// Enabled reports whether active steering is enabled on this invocation.
func Enabled(inv *agent.Invocation) bool {
	q := queueFor(inv)
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.enabled
}

// BeginModel checks queue state and installs a new model Cycle under the queue
// mutex so Enqueue cannot slip between preflight recheck and registration.
func BeginModel(
	inv *agent.Invocation,
	cancel context.CancelCauseFunc,
) (*Cycle, BeginStatus, error) {
	q := queueFor(inv)
	if q == nil {
		return nil, BeginReady, nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.enabled {
		return nil, BeginReady, nil
	}
	if q.err != nil {
		return nil, BeginFailed, q.err
	}
	if q.closed {
		return nil, BeginClosed, nil
	}
	if len(q.messages) > 0 {
		return nil, BeginPending, nil
	}
	c := &Cycle{
		queue:  q,
		cancel: cancel,
	}
	q.cycle = c
	return c, BeginReady, nil
}

// Accept atomically commits a complete model response for this cycle,
// protecting any accepted tool batch or provider actions from preemption by
// later queued input.
func (c *Cycle) Accept() bool {
	if c == nil {
		return true
	}
	c.queue.mu.Lock()
	defer c.queue.mu.Unlock()
	if c.queue.cycle != c || c.interrupted || c.queue.err != nil {
		return false
	}
	c.accepted = true
	return true
}

// Interrupted reports whether queued user input preempted this cycle before a
// complete decision was accepted.
func (c *Cycle) Interrupted() bool {
	if c == nil {
		return false
	}
	c.queue.mu.Lock()
	defer c.queue.mu.Unlock()
	return c.interrupted
}

// End unregisters only this cycle identity so stale cleanup cannot clear a
// subsequent cycle.
func (c *Cycle) End() {
	_ = c.EndInterrupted()
}

// EndInterrupted atomically unregisters this cycle identity and reports
// whether queued user input had already preempted it under the same queue
// mutex.
func (c *Cycle) EndInterrupted() bool {
	if c == nil {
		return false
	}
	c.queue.mu.Lock()
	defer c.queue.mu.Unlock()
	if c.queue.cycle == c {
		c.queue.cycle = nil
	}
	return c.interrupted
}

// Fail records the first fatal processing or persistence failure on an active
// steering queue and cancels any registered model cycle outside the queue lock
// without marking it as user-interrupted.
func Fail(inv *agent.Invocation, err error) {
	q := queueFor(inv)
	if q == nil || err == nil {
		return
	}
	q.mu.Lock()
	var cancel context.CancelCauseFunc
	if q.enabled && q.err == nil {
		q.err = err
		if q.cycle != nil {
			cancel = q.cycle.cancel
		}
	}
	q.mu.Unlock()
	if cancel != nil {
		cancel(err)
	}
}

// Err returns the first fatal failure recorded on the steering queue, if any.
func Err(inv *agent.Invocation) error {
	q := queueFor(inv)
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.err
}

func cloneMessage(msg model.Message) model.Message {
	cloned := msg
	if msg.ContentParts != nil {
		cloned.ContentParts = make([]model.ContentPart, len(msg.ContentParts))
		for i, part := range msg.ContentParts {
			cp := part
			if part.Text != nil {
				text := *part.Text
				cp.Text = &text
			}
			if part.Image != nil {
				img := *part.Image
				if part.Image.Data != nil {
					img.Data = append([]byte(nil), part.Image.Data...)
				}
				cp.Image = &img
			}
			if part.Audio != nil {
				aud := *part.Audio
				if part.Audio.Data != nil {
					aud.Data = append([]byte(nil), part.Audio.Data...)
				}
				cp.Audio = &aud
			}
			if part.Video != nil {
				vid := *part.Video
				if part.Video.Data != nil {
					vid.Data = append([]byte(nil), part.Video.Data...)
				}
				cp.Video = &vid
			}
			if part.File != nil {
				file := *part.File
				if part.File.Data != nil {
					file.Data = append([]byte(nil), part.File.Data...)
				}
				cp.File = &file
			}
			if part.ContentRef != nil {
				ref := *part.ContentRef
				cp.ContentRef = &ref
			}
			cloned.ContentParts[i] = cp
		}
	}
	if msg.ToolCalls != nil {
		cloned.ToolCalls = make([]model.ToolCall, len(msg.ToolCalls))
		for i, tc := range msg.ToolCalls {
			tcCopy := tc
			if tc.Function.Arguments != nil {
				tcCopy.Function.Arguments = append([]byte(nil), tc.Function.Arguments...)
			}
			if tc.Index != nil {
				idx := *tc.Index
				tcCopy.Index = &idx
			}
			tcCopy.ExtraFields = jsonmap.Clone(tc.ExtraFields)
			cloned.ToolCalls[i] = tcCopy
		}
	}
	if msg.ProviderData != nil {
		pd := *msg.ProviderData
		if msg.ProviderData.Payload != nil {
			pd.Payload = append([]byte(nil), msg.ProviderData.Payload...)
		}
		cloned.ProviderData = &pd
	}
	return cloned
}
