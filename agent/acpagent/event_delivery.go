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
)

const (
	defaultPromptDeliveryQueueSize     = 128
	defaultPromptUpdateDeliveryTimeout = 500 * time.Millisecond
	defaultPromptFinalDeliveryTimeout  = 5 * time.Second
)

var errPromptDeliveryIncomplete = errors.New("acpagent: prompt event delivery incomplete")

type promptDelivery struct {
	agent      *ACPAgent
	ctx        context.Context
	invocation *agent.Invocation
	session    *acpSession
	telemetry  *acpInvokeTelemetry
	out        chan *event.Event
	updates    chan *event.Event
	terminal   chan *event.Event
	done       chan struct{}

	finishOnce sync.Once
	finished   atomic.Bool
	stalled    atomic.Bool
	dropped    atomic.Int64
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
		updates:    make(chan *event.Event, defaultPromptDeliveryQueueSize),
		terminal:   make(chan *event.Event, 1),
		done:       make(chan struct{}),
	}
	go delivery.run()
	return delivery
}

func (d *promptDelivery) update(evt *event.Event) {
	if d != nil {
		d.telemetry.observe(evt)
	}
	if d == nil || evt == nil || d.finished.Load() || d.stalled.Load() {
		if d != nil && evt != nil {
			d.dropped.Add(1)
		}
		return
	}
	select {
	case d.updates <- evt:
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
		d.telemetry.observe(evt)
		if evt != nil {
			d.terminal <- evt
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
	for {
		select {
		case evt := <-d.updates:
			d.deliverUpdate(evt)
			continue
		default:
		}
		select {
		case evt := <-d.terminal:
			d.deliverTerminal(evt)
			return
		default:
		}
		if d.finished.Load() {
			return
		}
		select {
		case evt := <-d.updates:
			d.deliverUpdate(evt)
		case evt := <-d.terminal:
			d.deliverTerminal(evt)
			return
		case <-d.done:
		case <-d.ctx.Done():
			d.handleContextDone()
			return
		}
	}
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
	timer := time.NewTimer(defaultPromptFinalDeliveryTimeout)
	defer timer.Stop()
	for {
		select {
		case evt := <-d.terminal:
			d.deliverTerminal(evt)
			return
		case <-d.done:
			select {
			case evt := <-d.terminal:
				d.deliverTerminal(evt)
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

func (d *promptDelivery) logDropped(err error) {
	fields := acpSessionLogFields(d.session)
	if d.invocation != nil {
		fields = append(fields, "invocation_id", d.invocation.InvocationID)
	}
	fields = append(fields, "dropped_events", d.dropped.Load())
	if err != nil {
		fields = append(fields, "error", err)
	}
	warnContext(d.ctx, "acpagent: prompt delivery had undelivered events", fields...)
}
