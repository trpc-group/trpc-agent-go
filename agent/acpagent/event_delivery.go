//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acpagent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	defaultPromptDeliveryQueueSize     = 128
	defaultPromptUpdateDeliveryTimeout = 500 * time.Millisecond
	defaultPromptFinalDeliveryTimeout  = 5 * time.Second
)

var errPromptDeliveryIncomplete = errors.New("acpagent: prompt event delivery incomplete")

type promptDeliveryItem struct {
	sequence uint64
	event    *event.Event
}

type promptDelivery struct {
	agent      *ACPAgent
	ctx        context.Context
	invocation *agent.Invocation
	session    *acpSession
	telemetry  *acpInvokeTelemetry
	out        chan *event.Event
	updates    chan promptDeliveryItem
	durable    chan promptDeliveryItem
	terminal   chan promptDeliveryItem
	done       chan struct{}

	nextSequence   atomic.Uint64
	queueMu        sync.Mutex
	finishOnce     sync.Once
	finished       atomic.Bool
	stalled        atomic.Bool
	durableFailed  atomic.Bool
	dropped        atomic.Int64
	durableDropped atomic.Int64
}

func newPromptDelivery(
	agent *ACPAgent,
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
	out chan *event.Event,
	telemetry *acpInvokeTelemetry,
) *promptDelivery {
	delivery := &promptDelivery{
		agent:      agent,
		ctx:        ctx,
		invocation: invocation,
		session:    session,
		telemetry:  telemetry,
		out:        out,
		updates:    make(chan promptDeliveryItem, defaultPromptDeliveryQueueSize),
		durable:    make(chan promptDeliveryItem, defaultPromptDeliveryQueueSize),
		terminal:   make(chan promptDeliveryItem, 1),
		done:       make(chan struct{}),
	}
	go delivery.run()
	return delivery
}

func (d *promptDelivery) update(evt *event.Event) {
	if d != nil {
		d.telemetry.observe(evt)
	}
	if d == nil || evt == nil {
		return
	}
	d.queueMu.Lock()
	defer d.queueMu.Unlock()
	if d.finished.Load() {
		d.dropped.Add(1)
		return
	}
	item := promptDeliveryItem{
		sequence: d.nextSequence.Add(1),
		event:    evt,
	}
	if isDurablePromptEvent(evt) {
		select {
		case d.durable <- item:
		default:
			d.durableFailed.Store(true)
			d.dropped.Add(1)
			d.durableDropped.Add(1)
		}
		return
	}
	if d.stalled.Load() {
		d.dropped.Add(1)
		return
	}
	select {
	case d.updates <- item:
	default:
		d.stalled.Store(true)
		d.dropped.Add(1)
	}
}

func (d *promptDelivery) complete(evt *event.Event) {
	d.finish(evt)
}

func (d *promptDelivery) fail(err error) {
	if d == nil {
		return
	}
	d.agent.logPromptTerminal(d.ctx, d.invocation, d.session, err)
	d.finish(d.agent.promptTerminalErrorEvent(d.invocation, err))
}

func (d *promptDelivery) close() {
	d.finish(nil)
}

func (d *promptDelivery) finish(evt *event.Event) {
	if d == nil {
		return
	}
	d.finishOnce.Do(func() {
		d.queueMu.Lock()
		defer d.queueMu.Unlock()
		if evt != nil {
			d.terminal <- promptDeliveryItem{
				sequence: d.nextSequence.Add(1),
				event:    evt,
			}
		}
		d.finished.Store(true)
		close(d.done)
	})
}

func (d *promptDelivery) run() {
	defer func() {
		d.telemetry.finish(nil)
		close(d.out)
	}()
	var (
		updateItem   *promptDeliveryItem
		durableItem  *promptDeliveryItem
		terminalItem *promptDeliveryItem
	)
	for {
		// Poll all queue heads with publication paused so a later event cannot
		// overtake a predecessor enqueued after its queue was polled empty.
		d.queueMu.Lock()
		finished := d.finished.Load()
		if updateItem == nil {
			select {
			case item := <-d.updates:
				selected := item
				updateItem = &selected
			default:
			}
		}
		if durableItem == nil {
			select {
			case item := <-d.durable:
				selected := item
				durableItem = &selected
			default:
			}
		}
		if terminalItem == nil {
			select {
			case item := <-d.terminal:
				selected := item
				terminalItem = &selected
			default:
			}
		}
		d.queueMu.Unlock()

		switch {
		case terminalItem != nil &&
			(updateItem == nil || terminalItem.sequence < updateItem.sequence) &&
			(durableItem == nil || terminalItem.sequence < durableItem.sequence):
			d.deliverTerminal(terminalItem.event)
			return
		case durableItem != nil &&
			(updateItem == nil || durableItem.sequence < updateItem.sequence):
			d.deliverDurable(durableItem.event)
			durableItem = nil
			continue
		case updateItem != nil:
			d.deliverUpdate(updateItem.event)
			updateItem = nil
			continue
		}

		if d.ctx.Err() != nil {
			d.handleContextDone()
			return
		}
		if finished {
			return
		}
		select {
		case item := <-d.updates:
			selected := item
			updateItem = &selected
		case item := <-d.durable:
			selected := item
			durableItem = &selected
		case item := <-d.terminal:
			selected := item
			terminalItem = &selected
		case <-d.done:
		case <-d.ctx.Done():
		}
	}
}

func isDurablePromptEvent(evt *event.Event) bool {
	if evt == nil || evt.Response == nil || evt.Response.IsPartial {
		return false
	}
	return evt.Response.IsToolCallResponse() ||
		evt.Response.Object == model.ObjectTypeToolResponse
}

func (d *promptDelivery) deliverDurable(evt *event.Event) {
	if evt == nil {
		return
	}
	if d.durableFailed.Load() {
		d.dropped.Add(1)
		d.durableDropped.Add(1)
		return
	}
	sendCtx, cancel := context.WithTimeout(
		d.ctx,
		defaultPromptFinalDeliveryTimeout,
	)
	err := d.agent.emitEvent(sendCtx, d.invocation, d.session, d.out, evt)
	cancel()
	if err == nil {
		return
	}
	d.durableFailed.Store(true)
	d.dropped.Add(1)
	d.durableDropped.Add(1)
}

func (d *promptDelivery) deliverUpdate(evt *event.Event) {
	if evt == nil || d.stalled.Load() {
		return
	}
	if capacity := cap(d.out); capacity > 0 && len(d.out) >= capacity-1 {
		d.stalled.Store(true)
		d.dropped.Add(1)
		return
	}
	sendCtx, cancel := context.WithTimeout(d.ctx, defaultPromptUpdateDeliveryTimeout)
	defer cancel()
	if err := d.agent.emitEvent(sendCtx, d.invocation, d.session, d.out, evt); err != nil {
		d.stalled.Store(true)
		d.dropped.Add(1)
		d.drainUpdates()
	}
}

func (d *promptDelivery) deliverTerminal(evt *event.Event) {
	if evt == nil {
		return
	}
	if !evt.IsError() &&
		(d.durableFailed.Load() || d.durableDropped.Load() > 0) {
		deliveryErr := fmt.Errorf(
			"%w: durable tool events were lost",
			errPromptDeliveryIncomplete,
		)
		d.agent.logPromptTerminal(
			d.ctx,
			d.invocation,
			d.session,
			deliveryErr,
		)
		evt = d.agent.promptTerminalErrorEvent(
			d.invocation,
			deliveryErr,
		)
	}
	d.telemetry.observe(evt)
	sendCtx, cancel := context.WithTimeout(
		context.WithoutCancel(d.ctx),
		defaultPromptFinalDeliveryTimeout,
	)
	err := d.agent.emitEvent(sendCtx, d.invocation, d.session, d.out, evt)
	cancel()
	if err == nil {
		if d.dropped.Load() > 0 {
			d.logDropped(nil)
		}
		return
	}
	if evt.IsError() {
		d.logDropped(err)
		return
	}

	deliveryErr := fmt.Errorf("%w: %v", errPromptDeliveryIncomplete, err)
	d.agent.logPromptTerminal(d.ctx, d.invocation, d.session, deliveryErr)
	terminalErr := d.agent.promptTerminalErrorEvent(d.invocation, deliveryErr)
	terminalCtx, terminalCancel := context.WithTimeout(
		context.WithoutCancel(d.ctx),
		defaultTerminalEventTimeout,
	)
	defer terminalCancel()
	if terminalEventErr := d.agent.emitEvent(
		terminalCtx,
		d.invocation,
		d.session,
		d.out,
		terminalErr,
	); terminalEventErr != nil {
		d.logDropped(terminalEventErr)
		return
	}
}

func (d *promptDelivery) handleContextDone() {
	d.stalled.Store(true)
	d.drainUpdates()
	d.drainDurable()
	// Cancellation may need both the prompt cancellation deadline and a
	// bounded Session close before the terminal failure includes its outcome.
	closeTimeout := defaultSessionCloseTimeout
	if d.agent.connections != nil && d.agent.connections.closeTimeout > 0 {
		closeTimeout = d.agent.connections.closeTimeout
	}
	timer := time.NewTimer(defaultPromptCancelTimeout + closeTimeout + defaultPromptFinalDeliveryTimeout)
	defer timer.Stop()
	for {
		select {
		case evt := <-d.terminal:
			d.drainUpdates()
			d.drainDurable()
			d.deliverTerminal(evt.event)
			return
		case <-d.done:
			select {
			case evt := <-d.terminal:
				d.drainUpdates()
				d.drainDurable()
				d.deliverTerminal(evt.event)
			default:
			}
			return
		case <-timer.C:
			d.logDropped(d.ctx.Err())
			return
		}
	}
}

func (d *promptDelivery) drainUpdates() {
	for {
		select {
		case <-d.updates:
			d.dropped.Add(1)
		default:
			return
		}
	}
}

func (d *promptDelivery) drainDurable() {
	for {
		select {
		case <-d.durable:
			d.dropped.Add(1)
			d.durableDropped.Add(1)
		default:
			return
		}
	}
}

func (d *promptDelivery) logDropped(err error) {
	fields := acpSessionLogFields(d.session)
	if d.invocation != nil {
		fields = append(fields, "invocation_id", d.invocation.InvocationID)
	}
	fields = append(
		fields,
		"dropped_events", d.dropped.Load(),
		"durable_events_dropped", d.durableDropped.Load(),
	)
	if err != nil {
		fields = append(fields, "error", err)
	}
	warnContext(d.ctx, "acpagent: prompt delivery had undelivered events", fields...)
}
