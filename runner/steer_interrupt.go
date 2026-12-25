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

const (
	interruptedAssistantReasonUserInput = "user_input"
	stateKeyRequiredInitialEvents       = "__steer_required_initial_events__"
)

type requiredInitialEvent struct {
	sess         *session.Session
	eventID      string
	expectedRole model.Role
	requestID    string
	invocationID string
}

func (r *runner) attachRunSteering(
	invocation *agent.Invocation,
	ag agent.Agent,
) *steer.Queue {
	queuedUserMessages := steer.NewQueue()
	steer.Attach(invocation, queuedUserMessages)
	if steer.AgentEnablesInterrupt(ag) {
		steer.EnableInterrupt(invocation)
	}
	steer.AttachInitialInputVerifier(invocation, func() error {
		return verifyRequiredInitialEvents(invocation)
	})
	return queuedUserMessages
}

func recordRequiredInitialEvent(
	inv *agent.Invocation,
	sess *session.Session,
	evt *event.Event,
	expectedRole model.Role,
) {
	if inv == nil || sess == nil || evt == nil || evt.ID == "" {
		return
	}
	existing, _ := agent.GetStateValue[[]requiredInitialEvent](inv, stateKeyRequiredInitialEvents)
	updated := append(existing, requiredInitialEvent{
		sess:         sess,
		eventID:      evt.ID,
		expectedRole: expectedRole,
		requestID:    evt.RequestID,
		invocationID: evt.InvocationID,
	})
	inv.SetState(stateKeyRequiredInitialEvents, updated)
}

func validateInitialTurnEventAfterPlugins(
	sess *session.Session,
	evt *event.Event,
	expectedRole model.Role,
) error {
	if evt == nil || evt.ID == "" {
		return fmt.Errorf("required initial turn input missing event ID after plugin")
	}
	if !eventRequiresSessionHistory(evt) {
		return fmt.Errorf("plugin stripped required initial turn content: %s", evt.ID)
	}
	if expectedRole != "" {
		if len(evt.Choices) == 0 {
			return fmt.Errorf("plugin stripped choices for initial turn input: %s", evt.ID)
		}
		role := evt.Choices[0].Message.Role
		if role == "" {
			role = evt.Choices[0].Delta.Role
		}
		if role != expectedRole {
			return fmt.Errorf("plugin changed initial turn input %s role from %q to %q", evt.ID, expectedRole, role)
		}
	}
	if sessionHasEventID(sess, evt.ID) {
		return fmt.Errorf("initial turn input event ID collides with existing session event: %s", evt.ID)
	}
	return nil
}

func sessionHasEventID(sess *session.Session, eventID string) bool {
	if sess == nil || eventID == "" {
		return false
	}
	sess.EventMu.RLock()
	defer sess.EventMu.RUnlock()
	for i := len(sess.Events) - 1; i >= 0; i-- {
		if sess.Events[i].ID == eventID {
			return true
		}
	}
	return false
}

func clearRequiredInitialEvents(inv *agent.Invocation) {
	if inv == nil {
		return
	}
	inv.DeleteState(stateKeyRequiredInitialEvents)
}

func verifyRequiredInitialEvents(inv *agent.Invocation) error {
	required, ok := agent.GetStateValue[[]requiredInitialEvent](inv, stateKeyRequiredInitialEvents)
	if !ok || len(required) == 0 {
		return nil
	}
	lastIndexBySess := make(map[*session.Session]int)
	for _, req := range required {
		idx, found := findVerifiedSessionEventIndex(req)
		if !found {
			return fmt.Errorf("required initial turn input missing from session: %s", req.eventID)
		}
		if prev, hasPrev := lastIndexBySess[req.sess]; hasPrev && idx <= prev {
			return fmt.Errorf("required initial turn input out of order in session: %s", req.eventID)
		}
		lastIndexBySess[req.sess] = idx
	}
	return nil
}

func findVerifiedSessionEventIndex(req requiredInitialEvent) (int, bool) {
	if req.sess == nil || req.eventID == "" {
		return -1, false
	}
	req.sess.EventMu.RLock()
	defer req.sess.EventMu.RUnlock()
	for i := len(req.sess.Events) - 1; i >= 0; i-- {
		evt := &req.sess.Events[i]
		if evt.ID != req.eventID || evt.Response == nil || evt.IsPartial || !evt.IsValidContent() {
			continue
		}
		if req.requestID != "" && evt.RequestID != req.requestID {
			continue
		}
		if req.invocationID != "" && evt.InvocationID != req.invocationID {
			continue
		}
		if req.expectedRole != "" {
			if len(evt.Choices) == 0 {
				continue
			}
			role := evt.Choices[0].Message.Role
			if role == "" {
				role = evt.Choices[0].Delta.Role
			}
			if role != req.expectedRole {
				continue
			}
		}
		return i, true
	}
	return -1, false
}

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
	if err := r.persistSteeredAssistantEvent(ctx, loop, acc, persistSession, evt, originalID); err != nil {
		return err
	}
	return nil
}

func (r *runner) persistSteeredAssistantEvent(
	ctx context.Context,
	loop *eventLoopContext,
	acc *interruptedAssistantAccumulator,
	persistSession *session.Session,
	evt *event.Event,
	originalID string,
) error {
	if evt.Response != nil &&
		r.interruptedAssistantAlreadyPersistedForAccumulator(acc, evt.Response.Choices) {
		return nil
	}
	if !eventRequiresSessionHistory(evt) {
		return fmt.Errorf("interrupted assistant event lost valid content: %s", originalID)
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
	if _, ok := findVerifiedSessionEventIndex(requiredInitialEvent{
		sess:         persistSession,
		eventID:      evt.ID,
		expectedRole: model.RoleAssistant,
		requestID:    evt.RequestID,
		invocationID: evt.InvocationID,
	}); !ok {
		return fmt.Errorf("interrupted assistant event missing from session: %s", evt.ID)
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
	needsHistory               bool
	expectedRole               model.Role
	expectedToolCallIDs        []string
	expectedToolResultIDs      []string
	isModelInterrupted         bool
	isQueuedUserMessage        bool
	queuedUserExtRaw           json.RawMessage
	originalResponseID         string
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
		needsHistory:               eventRequiresSessionHistory(evt),
		claimed:                    receipt.Claim(loop.invocation, evt.ID),
	}
	sr.required = evt.RequiresCompletion || sr.needsPersistence
	snapshotEventExpectations(sr, evt)
	return sr
}

func eventRequiresSessionHistory(evt *event.Event) bool {
	return evt != nil && evt.Response != nil && !evt.IsPartial && evt.IsValidContent()
}

func snapshotEventExpectations(sr *steerEventReceipt, evt *event.Event) {
	if evt == nil {
		return
	}
	if evt.Response != nil {
		sr.originalResponseID = evt.Response.ID
		sr.isModelInterrupted = evt.Object == model.ObjectTypeModelInterrupted
	}
	if raw, ok := evt.Extensions[steer.ExtensionKeyQueuedUserMessage]; ok && len(raw) > 0 {
		sr.isQueuedUserMessage = true
		sr.queuedUserExtRaw = append(json.RawMessage(nil), raw...)
	}
	if !sr.needsHistory {
		return
	}
	if len(evt.Choices) > 0 {
		sr.expectedRole = evt.Choices[0].Message.Role
		if sr.expectedRole == "" {
			sr.expectedRole = evt.Choices[0].Delta.Role
		}
	}
	if evt.IsToolCallResponse() && len(evt.Choices) > 0 {
		for _, tc := range evt.Choices[0].Message.ToolCalls {
			sr.expectedToolCallIDs = append(sr.expectedToolCallIDs, tc.ID)
		}
	}
	if evt.IsToolResultResponse() {
		for _, ch := range evt.Choices {
			sr.expectedToolResultIDs = append(sr.expectedToolResultIDs, ch.Message.ToolID)
		}
	}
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
	if sr.isModelInterrupted {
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
	if sr == nil {
		return true
	}
	if steer.Err(sr.invocation) != nil {
		return evt.Response != nil && evt.Error != nil
	}
	if err := sr.validateAfterPlugins(evt); err != nil {
		steer.Fail(sr.invocation, err)
		return false
	}
	return true
}

func (sr *steerEventReceipt) validateAfterPlugins(evt *event.Event) error {
	if sr.isModelInterrupted {
		if evt.Response == nil ||
			evt.Object != model.ObjectTypeModelInterrupted ||
			evt.Done ||
			evt.IsPartial ||
			len(evt.Choices) > 0 ||
			evt.Error != nil {
			return fmt.Errorf("plugin corrupted model.interrupted control event: %s", sr.id)
		}
		if evt.Response.ID == "" && sr.originalResponseID != "" {
			evt.Response.ID = sr.originalResponseID
		}
		return nil
	}
	if sr.needsHistory {
		if err := sr.validateEventHistoryShape(evt, "plugin"); err != nil {
			return err
		}
	}
	if sr.isQueuedUserMessage {
		if evt.Extensions == nil {
			evt.Extensions = make(map[string]json.RawMessage)
		}
		if len(evt.Extensions[steer.ExtensionKeyQueuedUserMessage]) == 0 {
			evt.Extensions[steer.ExtensionKeyQueuedUserMessage] = append(json.RawMessage(nil), sr.queuedUserExtRaw...)
		}
	}
	return nil
}

func (sr *steerEventReceipt) validateEventHistoryShape(
	evt *event.Event,
	stage string,
) error {
	if !eventRequiresSessionHistory(evt) {
		return fmt.Errorf("%s stripped required history content for event: %s", stage, sr.id)
	}
	if sr.expectedRole != "" {
		if len(evt.Choices) == 0 {
			return fmt.Errorf("%s stripped choices for event: %s", stage, sr.id)
		}
		role := evt.Choices[0].Message.Role
		if role == "" {
			role = evt.Choices[0].Delta.Role
		}
		if role != sr.expectedRole {
			return fmt.Errorf(
				"%s changed event %s role from %q to %q",
				stage,
				sr.id,
				sr.expectedRole,
				role,
			)
		}
	}
	if len(sr.expectedToolCallIDs) > 0 && !matchesToolCallIDs(evt, sr.expectedToolCallIDs) {
		return fmt.Errorf("%s corrupted tool call IDs for event: %s", stage, sr.id)
	}
	if len(sr.expectedToolResultIDs) > 0 && !matchesToolResultIDs(evt, sr.expectedToolResultIDs) {
		return fmt.Errorf("%s corrupted tool result IDs for event: %s", stage, sr.id)
	}
	return nil
}

func matchesToolCallIDs(evt *event.Event, expected []string) bool {
	if evt == nil || !evt.IsToolCallResponse() || len(evt.Choices) == 0 {
		return false
	}
	calls := evt.Choices[0].Message.ToolCalls
	if len(calls) != len(expected) {
		return false
	}
	for i, id := range expected {
		if calls[i].ID != id {
			return false
		}
	}
	return true
}

func matchesToolResultIDs(evt *event.Event, expected []string) bool {
	if evt == nil || !evt.IsToolResultResponse() || len(evt.Choices) != len(expected) {
		return false
	}
	for i, id := range expected {
		if evt.Choices[i].Message.ToolID != id {
			return false
		}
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
) (bool, bool, any) {
	if steerReceipt != nil && steerReceipt.isQueuedUserMessage && !loop.verifiedInitialInputs {
		if err := verifyRequiredInitialEvents(loop.invocation); err != nil {
			steer.Fail(loop.invocation, err)
			return false, false, nil
		}
		loop.verifiedInitialInputs = true
	}
	persisted, alreadyPersisted, persistErr := r.handleEventPersistenceOnceWithStatus(
		steerReceipt.persistenceContext(ctx, agentEvent.ID),
		loop.invocation,
		loop.sess,
		persistSession,
		agentEvent,
		loop.persistenceDeduper(),
	)
	forward := steerReceipt.forwardable(
		shouldForward,
		persisted || alreadyPersisted,
		persistErr,
	)
	if steerReceipt == nil || steer.Err(loop.invocation) != nil || !steerReceipt.needsHistory {
		return persisted, forward, nil
	}
	targetSession := persistSession
	if targetSession == nil {
		targetSession = loop.sess
	}
	payload, err := steerReceipt.verifyStoredHistory(targetSession, agentEvent)
	if err != nil {
		steer.Fail(loop.invocation, err)
		return persisted, false, nil
	}
	return persisted, forward, payload
}

// verifyStoredHistory confirms that a required history event actually entered
// targetSession.Events (catching AppendEventHooks that short-circuit without
// calling next() or corrupt role/content) and extracts an isolated copy of the
// actually stored user message for queued-input handback to Flow.
func (sr *steerEventReceipt) verifyStoredHistory(
	targetSession *session.Session,
	agentEvent *event.Event,
) (any, error) {
	if targetSession == nil || agentEvent == nil {
		return nil, fmt.Errorf("target session unavailable for history verification: %s", sr.id)
	}
	targetSession.EventMu.RLock()
	var matched *event.Event
	for i := len(targetSession.Events) - 1; i >= 0; i-- {
		cand := &targetSession.Events[i]
		if cand.ID != agentEvent.ID {
			continue
		}
		if agentEvent.RequestID != "" && cand.RequestID != "" && cand.RequestID != agentEvent.RequestID {
			continue
		}
		if agentEvent.InvocationID != "" && cand.InvocationID != "" && cand.InvocationID != agentEvent.InvocationID {
			continue
		}
		copied := *cand
		matched = &copied
		break
	}
	var verifiedUserMsg *model.Message
	if matched != nil && sr.isQueuedUserMessage && len(matched.Choices) > 0 {
		msg := cloneModelMessage(matched.Choices[0].Message)
		verifiedUserMsg = &msg
	}
	targetSession.EventMu.RUnlock()

	if matched == nil {
		return nil, fmt.Errorf("required history event missing from session after append: %s", agentEvent.ID)
	}
	if err := sr.validateEventHistoryShape(matched, "session"); err != nil {
		return nil, err
	}
	if verifiedUserMsg != nil {
		return *verifiedUserMsg, nil
	}
	return nil, nil
}

func cloneModelMessage(msg model.Message) model.Message {
	cloned := (&model.Response{
		Choices: []model.Choice{{Message: msg}},
	}).Clone()
	return cloned.Choices[0].Message
}

func (r *runner) recordPrePluginInterruptedAssistantDelta(
	loop *eventLoopContext,
	agentEvent *event.Event,
	persistSession *session.Session,
	steerReceipt *steerEventReceipt,
) {
	if steerReceipt == nil && shouldPersistInterruptedAssistant(loop) {
		r.recordInterruptedAssistantDelta(loop, agentEvent, persistSession)
	}
}

func (r *runner) recordSteeredInterruptedAssistantDelta(
	loop *eventLoopContext,
	agentEvent *event.Event,
	persistSession *session.Session,
	steerReceipt *steerEventReceipt,
) {
	if steerReceipt == nil || !shouldPersistInterruptedAssistant(loop) ||
		agentEvent == nil || agentEvent.Response == nil {
		return
	}
	originalResponseID := steerReceipt.originalResponseID
	if originalResponseID != "" && agentEvent.Response.ID != originalResponseID {
		eventCopy := *agentEvent
		rspCopy := *agentEvent.Response
		rspCopy.ID = originalResponseID
		eventCopy.Response = &rspCopy
		r.recordInterruptedAssistantDelta(loop, &eventCopy, persistSession)
		return
	}
	r.recordInterruptedAssistantDelta(loop, agentEvent, persistSession)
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
