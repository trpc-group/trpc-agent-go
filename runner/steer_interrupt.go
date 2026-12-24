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
	"runtime/debug"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/receipt"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/sessionroute"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/steer"
	"trpc.group/trpc-go/trpc-agent-go/log"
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

// steerEventReceipt captures pre-plugin requirements and fail-closed
// settlement state for one Runner event when active steering is enabled. It is
// nil for default queued-mode runs, leaving their notification and persistence
// rules unchanged.
type steerEventReceipt struct {
	invocation                 *agent.Invocation
	id                         string
	originalRequiresCompletion bool
	needsPersistence           bool
	required                   bool
	claimed                    bool
	settled                    bool
	legacyNotified             bool
}

// claimSteeredEvent claims any pending receipt for evt before running draft
// settlement, plugins, or persistence so fail-closed defer protection covers
// the entire internal processing phase.
func (r *runner) claimSteeredEvent(
	loop *eventLoopContext,
	evt *event.Event,
) *steerEventReceipt {
	if !steer.Enabled(loop.invocation) {
		return nil
	}
	sr := &steerEventReceipt{
		invocation:                 loop.invocation,
		id:                         evt.ID,
		originalRequiresCompletion: evt.RequiresCompletion,
		needsPersistence:           r.shouldPersistEvent(evt),
		claimed:                    receipt.Claim(loop.invocation, evt.ID),
	}
	sr.required = evt.RequiresCompletion || sr.needsPersistence
	return sr
}

func (r *runner) prepareSteeredEvent(
	ctx context.Context,
	loop *eventLoopContext,
	evt *event.Event,
	sr *steerEventReceipt,
) {
	if sr == nil {
		return
	}
	if evt.Response != nil && evt.Object == model.ObjectTypeModelInterrupted {
		if err := r.finishSteeredAssistant(ctx, loop, evt); err != nil {
			steer.Fail(loop.invocation, err)
		}
	}
}

// settleOnExit runs in defer to enforce fail-closed receipt settlement and
// legacy completion wakeups on panic or early return. When a panic occurs in
// active mode, it records steer.Fail, wakes waiters with the error before tools
// can run, emits a visible terminal error event, and converts the panic into a
// returned error so runEventLoop closes cleanly.
func (r *runner) settleOnExit(
	ctx context.Context,
	loop *eventLoopContext,
	sr *steerEventReceipt,
	originalID string,
	originalRequiresCompletion bool,
	recovered any,
	retErr *error,
) {
	if recovered != nil {
		if sr == nil {
			if originalRequiresCompletion && originalID != "" {
				loop.invocation.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(originalID))
			}
			panic(recovered)
		}
		panicErr := fmt.Errorf("panic processing event %s: %v", originalID, recovered)
		log.Errorf(log.PanicPrefix+" panic in processSingleAgentEvent: %v\n%s", recovered, string(debug.Stack()))
		steer.Fail(loop.invocation, panicErr)
		sr.fail(panicErr)
		sr.notifyLegacyCompletion(ctx, loop, "")
		errEvent := event.NewErrorEvent(
			loop.invocation.InvocationID,
			loop.invocation.AgentName,
			model.ErrorTypeRunError,
			panicErr.Error(),
		)
		agent.InjectIntoEvent(loop.invocation, errEvent)
		r.captureCompletionFallback(loop, errEvent)
		_ = event.EmitEvent(ctx, loop.processedEventCh, errEvent)
		*retErr = panicErr
		return
	}
	if sr == nil || sr.settled {
		return
	}
	failErr := steer.Err(sr.invocation)
	if sr.claimed || sr.required {
		if failErr == nil {
			failErr = fmt.Errorf("event processing incomplete: %s", sr.id)
			steer.Fail(sr.invocation, failErr)
		}
		sr.fail(failErr)
		sr.notifyLegacyCompletion(ctx, loop, "")
		return
	}
	if failErr != nil {
		sr.fail(failErr)
	}
}

func (sr *steerEventReceipt) fail(err error) {
	if sr == nil || sr.settled {
		return
	}
	sr.settled = true
	if err == nil {
		err = steer.Err(sr.invocation)
	}
	if err == nil {
		err = fmt.Errorf("event processing failed: %s", sr.id)
	}
	receipt.Acknowledge(sr.invocation, sr.id, err)
}

// settleBeforeEmit acknowledges internal processing completion before Runner
// writes to processedEventCh (so slow client reads never trigger false receipt
// timeouts). If Flow already timed out or aborted, single-settlement returns
// won=false and Runner suppresses forwarding the stale event (e.g. late
// consumed).
func (sr *steerEventReceipt) settleBeforeEmit(
	ctx context.Context,
	loop *eventLoopContext,
	evt *event.Event,
	payload any,
	shouldForward bool,
) bool {
	if sr == nil {
		return shouldForward
	}
	currentEventID := ""
	isErrorEvent := false
	if evt != nil {
		currentEventID = evt.ID
		isErrorEvent = evt.Response != nil && evt.Error != nil
	}
	if sr.settled {
		sr.notifyLegacyCompletion(ctx, loop, currentEventID)
		return shouldForward
	}
	if failErr := steer.Err(sr.invocation); failErr != nil {
		sr.fail(failErr)
		sr.notifyLegacyCompletion(ctx, loop, currentEventID)
		if isErrorEvent {
			return shouldForward
		}
		return false
	}
	sr.settled = true
	won := receipt.AcknowledgeValue(sr.invocation, sr.id, payload, nil)
	sr.notifyLegacyCompletion(ctx, loop, currentEventID)
	if sr.claimed && !won {
		return false
	}
	return shouldForward
}

func (sr *steerEventReceipt) notifyLegacyCompletion(
	ctx context.Context,
	loop *eventLoopContext,
	currentEventID string,
) {
	if sr == nil || sr.legacyNotified {
		return
	}
	sr.legacyNotified = true
	if sr.originalRequiresCompletion && sr.id != "" {
		loop.invocation.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(sr.id))
	}
	if currentEventID != "" && currentEventID != sr.id {
		loop.invocation.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(currentEventID))
	}
}

func (r *runner) settleAndNotifyEventCompletion(
	ctx context.Context,
	loop *eventLoopContext,
	steerReceipt *steerEventReceipt,
	agentEvent *event.Event,
	originalID string,
	originalRequiresCompletion bool,
	payload any,
	shouldForward bool,
) bool {
	if steerReceipt != nil {
		return steerReceipt.settleBeforeEmit(ctx, loop, agentEvent, payload, shouldForward)
	}
	if agentEvent.RequiresCompletion || originalRequiresCompletion {
		if originalID != "" {
			loop.invocation.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(originalID))
		}
		if agentEvent.ID != "" && agentEvent.ID != originalID {
			loop.invocation.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(agentEvent.ID))
		}
	}
	return shouldForward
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
