//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package runner

import (
	"context"
	"encoding/json"
	"fmt"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/receipt"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/sessionroute"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/steer"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

const interruptedAssistantReasonUserInput = "user_input"

// finishSteeredAssistant settles and clears the interrupted assistant draft for
// the preempted generation before queued user input is consumed. When
// WithPersistInterruptedAssistant is enabled, it persists the accumulated
// assistant text with reason "user_input" to the session (matching Run-cancel
// persistence semantics without emitting a synthetic Done=true assistant event
// onto the public stream before model.interrupted). Clearing the accumulator
// also prevents a later Run cancellation from resurrecting a prior generation's
// partial text.
func (r *runner) finishSteeredAssistant(
	ctx context.Context,
	loop *eventLoopContext,
	marker *event.Event,
) error {
	persistSession, _ := sessionroute.RouteEvent(
		loop.invocation,
		sessionroute.SnapshotEventIdentity(marker),
	)
	acc := getInterruptedAssistantAccumulatorForEvent(loop, persistSession, marker)
	if acc == nil {
		return nil
	}
	defer func() {
		for key, candidate := range loop.interruptedAssistants {
			if candidate == acc {
				delete(loop.interruptedAssistants, key)
			}
		}
	}()
	if !shouldPersistInterruptedAssistant(loop) {
		return nil
	}
	if persistSession == nil {
		persistSession = acc.sess
	}
	if persistSession == nil {
		persistSession = loop.sess
	}
	evt := r.interruptedAssistantEventForAccumulator(ctx, loop, acc)
	if evt == nil {
		return nil
	}
	payload, err := json.Marshal(interruptedAssistantMetadata{
		Reason: interruptedAssistantReasonUserInput,
	})
	if err != nil {
		return err
	}
	evt.Extensions = map[string]json.RawMessage{
		interruptedAssistantExtensionKey: payload,
	}
	originalID := evt.ID
	evt = r.applyEventPlugins(ctx, loop.invocation, evt)
	if failure := steer.Err(loop.invocation); failure != nil {
		return failure
	}
	if evt == nil {
		return fmt.Errorf("interrupted assistant event filtered by plugin: %s", originalID)
	}
	if evt.Response != nil &&
		r.interruptedAssistantAlreadyPersistedForAccumulator(acc, evt.Response.Choices) {
		return nil
	}
	persistCtx := appender.WithDedupeKey(ctx, evt.ID, originalID)
	persisted, alreadyPersisted, persistErr := r.handleEventPersistenceOnceWithStatus(
		persistCtx,
		loop.invocation,
		loop.sess,
		persistSession,
		evt,
		loop.persistenceDeduper(),
	)
	if persistErr != nil {
		return persistErr
	}
	if failure := steer.Err(loop.invocation); failure != nil {
		return failure
	}
	if !persisted && !alreadyPersisted {
		return fmt.Errorf("interrupted assistant event was not persisted: %s", originalID)
	}
	recordPersistedAssistantOnAccumulator(acc, evt, true)
	if sameSession(persistSession, loop.sess) {
		r.recordPersistedAssistantEvent(loop, evt, true)
	}
	return nil
}

// steerEventReceipt captures pre-plugin requirements for one Runner event when
// active steering is enabled. It is nil for default queued-mode runs, leaving
// their notification and persistence rules unchanged.
type steerEventReceipt struct {
	invocation       *agent.Invocation
	id               string
	needsPersistence bool
	required         bool
}

func (r *runner) beginSteeredEvent(
	ctx context.Context,
	loop *eventLoopContext,
	evt *event.Event,
) *steerEventReceipt {
	if !steer.Enabled(loop.invocation) {
		return nil
	}
	sr := &steerEventReceipt{
		invocation:       loop.invocation,
		id:               evt.ID,
		needsPersistence: r.shouldPersistEvent(evt),
	}
	sr.required = evt.RequiresCompletion || sr.needsPersistence
	if evt.Response != nil && evt.Object == model.ObjectTypeModelInterrupted {
		if err := r.finishSteeredAssistant(ctx, loop, evt); err != nil {
			steer.Fail(loop.invocation, err)
			return sr
		}
	}
	return sr
}

func (sr *steerEventReceipt) acknowledge() {
	if sr != nil {
		receipt.Acknowledge(sr.invocation, sr.id, steer.Err(sr.invocation))
	}
}

func (sr *steerEventReceipt) persistenceContext(
	ctx context.Context,
	eventID string,
) context.Context {
	if sr == nil {
		return ctx
	}
	return appender.WithDedupeKey(ctx, eventID, sr.id)
}

func (sr *steerEventReceipt) accept(evt *event.Event) bool {
	if evt == nil {
		if sr != nil && sr.required {
			steer.Fail(sr.invocation, fmt.Errorf("required event filtered by plugin: %s", sr.id))
		}
		return false
	}
	if sr != nil && steer.Err(sr.invocation) != nil {
		return evt.Response != nil && evt.Error != nil
	}
	return true
}

func (sr *steerEventReceipt) persisted(ok bool, persistErr error) bool {
	if sr == nil {
		return true
	}
	if persistErr != nil {
		steer.Fail(sr.invocation, fmt.Errorf("persist event %s: %w", sr.id, persistErr))
		return false
	}
	if !sr.needsPersistence || ok {
		return true
	}
	steer.Fail(sr.invocation, fmt.Errorf("required event was not persisted: %s", sr.id))
	return false
}

func (sr *steerEventReceipt) forwardable(
	allowed bool,
	persisted bool,
	persistErr error,
) bool {
	valid := sr.persisted(persisted, persistErr)
	return allowed && valid
}

func (r *runner) persistAgentEventForLoop(
	ctx context.Context,
	loop *eventLoopContext,
	persistSession *session.Session,
	agentEvent *event.Event,
	steerReceipt *steerEventReceipt,
	shouldForward bool,
) (bool, bool) {
	persisted, alreadyPersisted, persistErr := r.handleEventPersistenceOnceWithStatus(
		steerReceipt.persistenceContext(ctx, agentEvent.ID),
		loop.invocation,
		loop.sess,
		persistSession,
		agentEvent,
		loop.persistenceDeduper(),
	)
	return persisted, steerReceipt.forwardable(
		shouldForward,
		persisted || alreadyPersisted,
		persistErr,
	)
}

func resetSteeredAccumulator(
	loop *eventLoopContext,
	acc *interruptedAssistantAccumulator,
	responseID string,
) {
	if steer.Enabled(loop.invocation) && acc.responseID != "" && acc.responseID != responseID {
		acc.choiceContent = nil
	}
}
