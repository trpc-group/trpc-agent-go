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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"runtime/debug"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/providerdata"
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
	providerActionSourceExtKey          = "trpc.provider_action.source_event.v1"
)

type requiredInitialEvent struct {
	sess         *session.Session
	eventID      string
	requestID    string
	invocationID string
	expectation  eventHistoryExpectation
	err          error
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
	req requiredInitialEvent,
) {
	if inv == nil {
		return
	}
	existing, _ := agent.GetStateValue[[]requiredInitialEvent](inv, stateKeyRequiredInitialEvents)
	updated := append(existing, req)
	inv.SetState(stateKeyRequiredInitialEvents, updated)
}

type sessionEventIDIndex struct {
	sess      *session.Session
	ids       map[string]struct{}
	syncedLen int
}

func newSessionEventIDIndex(sess *session.Session) *sessionEventIDIndex {
	return &sessionEventIDIndex{sess: sess}
}

func (idx *sessionEventIDIndex) contains(sess *session.Session, eventID string) bool {
	if idx == nil || sess == nil || eventID == "" || idx.sess != sess {
		return sessionHasEventID(sess, eventID)
	}
	sess.EventMu.RLock()
	defer sess.EventMu.RUnlock()
	if idx.ids == nil || len(sess.Events) < idx.syncedLen {
		idx.ids = make(map[string]struct{}, len(sess.Events))
		idx.syncedLen = 0
	}
	for i := idx.syncedLen; i < len(sess.Events); i++ {
		if id := sess.Events[i].ID; id != "" {
			idx.ids[id] = struct{}{}
		}
	}
	idx.syncedLen = len(sess.Events)
	_, ok := idx.ids[eventID]
	return ok
}

func shouldTrackInitialTurnEvents(invocation *agent.Invocation, ag agent.Agent) bool {
	if steer.Enabled(invocation) {
		return true
	}
	if ag == nil && invocation != nil {
		ag = invocation.Agent
	}
	for {
		switch wrapped := ag.(type) {
		case *ralphLoopAgent:
			if wrapped == nil {
				return false
			}
			ag = wrapped.inner
		case *candidateSelectorAgent:
			if wrapped == nil {
				return false
			}
			ag = wrapped.inner
		default:
			if ag == nil {
				return false
			}
			// Agents that explicitly implement InterruptModeSupport and report
			// false will never enable root-level active steering on this
			// invocation, so default-mode runs skip initial-turn verification.
			if support, known := ag.(steer.InterruptModeSupport); known {
				return support.InterruptOnUserMessageEnabled()
			}
			return true
		}
	}
}

func validatePublicEventIDBeforeAppend(
	sess *session.Session,
	publicID string,
	kind string,
) error {
	return validatePublicEventIDBeforeAppendWithIndex(sess, nil, publicID, kind)
}

func validatePublicEventIDBeforeAppendWithIndex(
	sess *session.Session,
	idIndex *sessionEventIDIndex,
	publicID string,
	kind string,
) error {
	if publicID == "" {
		return fmt.Errorf("%s missing public event ID", kind)
	}
	if idIndex.contains(sess, publicID) {
		return fmt.Errorf("%s public event ID collides with existing session event: %s", kind, publicID)
	}
	return nil
}

func validateInitialTurnEventAfterPlugins(
	sess *session.Session,
	evt *event.Event,
	expected eventHistoryExpectation,
) error {
	return validateInitialTurnEventAfterPluginsWithIndex(sess, nil, evt, expected)
}

func validateInitialTurnEventAfterPluginsWithIndex(
	sess *session.Session,
	idIndex *sessionEventIDIndex,
	evt *event.Event,
	expected eventHistoryExpectation,
) error {
	if evt == nil || evt.ID == "" {
		return fmt.Errorf("required initial turn input missing event ID after plugin")
	}
	if err := expected.validate(evt, evt.ID, "plugin"); err != nil {
		return err
	}
	if expected.needsHistory {
		if err := validatePublicEventIDBeforeAppendWithIndex(sess, idIndex, evt.ID, "initial turn input"); err != nil {
			return err
		}
	}
	return nil
}

func newInitialEventPreFinalValidator(
	sess *session.Session,
	publicID string,
	requestID string,
	invocationID string,
	expected eventHistoryExpectation,
) func(*session.AppendEventContext) error {
	return newInitialEventPreFinalValidatorWithIndex(sess, nil, publicID, requestID, invocationID, expected)
}

func newInitialEventPreFinalValidatorWithIndex(
	sess *session.Session,
	idIndex *sessionEventIDIndex,
	publicID string,
	requestID string,
	invocationID string,
	expected eventHistoryExpectation,
) func(*session.AppendEventContext) error {
	return func(c *session.AppendEventContext) error {
		if c == nil || c.Session == nil || !sameSession(c.Session, sess) || c.Event == nil {
			return fmt.Errorf("session hook altered initial event target before storage: %s", publicID)
		}
		if c.Event.ID != publicID {
			return fmt.Errorf("session hook altered initial event ID from %q to %q", publicID, c.Event.ID)
		}
		if requestID != "" && c.Event.RequestID != requestID {
			return fmt.Errorf("session hook altered initial event request ID for %s", publicID)
		}
		if invocationID != "" && c.Event.InvocationID != invocationID {
			return fmt.Errorf("session hook altered initial event invocation ID for %s", publicID)
		}
		if err := expected.validate(c.Event, publicID, "session hook"); err != nil {
			return err
		}
		if expected.needsHistory {
			return validatePublicEventIDBeforeAppendWithIndex(sess, idIndex, publicID, "initial turn input")
		}
		return nil
	}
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
	// Group required entries by session so each session's event slice is
	// indexed in a single pass instead of scanning backwards per entry.
	bySession := make(map[*session.Session][]requiredInitialEvent)
	sessionOrder := make([]*session.Session, 0, 1)
	for _, req := range required {
		if req.err != nil {
			return req.err
		}
		if !req.expectation.needsHistory {
			continue
		}
		if _, seen := bySession[req.sess]; !seen {
			sessionOrder = append(sessionOrder, req.sess)
		}
		bySession[req.sess] = append(bySession[req.sess], req)
	}
	for _, sess := range sessionOrder {
		if err := verifySessionInitialEventsBatch(sess, bySession[sess]); err != nil {
			return err
		}
	}
	return nil
}

func verifySessionInitialEventsBatch(
	sess *session.Session,
	reqs []requiredInitialEvent,
) error {
	if sess == nil {
		return fmt.Errorf("required initial turn input missing from session: %s", reqs[0].eventID)
	}
	sess.EventMu.RLock()
	defer sess.EventMu.RUnlock()
	indexByID := make(map[string][]int, len(sess.Events))
	for i := range sess.Events {
		id := sess.Events[i].ID
		if id != "" {
			indexByID[id] = append(indexByID[id], i)
		}
	}
	prevIdx := -1
	for _, req := range reqs {
		idx, found := findIndexedSessionEvent(sess.Events, indexByID[req.eventID], req)
		if !found {
			return fmt.Errorf("required initial turn input missing from session: %s", req.eventID)
		}
		if prevIdx >= 0 && idx <= prevIdx {
			return fmt.Errorf("required initial turn input out of order in session: %s", req.eventID)
		}
		prevIdx = idx
	}
	return nil
}

func findIndexedSessionEvent(
	events []event.Event,
	candidates []int,
	req requiredInitialEvent,
) (int, bool) {
	for i := len(candidates) - 1; i >= 0; i-- {
		idx := candidates[i]
		evt := &events[idx]
		if req.requestID != "" && evt.RequestID != req.requestID {
			continue
		}
		if req.invocationID != "" && evt.InvocationID != req.invocationID {
			continue
		}
		if err := req.expectation.validate(evt, req.eventID, "session"); err != nil {
			continue
		}
		return idx, true
	}
	return -1, false
}

func findVerifiedSessionEventIndex(req requiredInitialEvent) (int, bool) {
	if req.sess == nil || req.eventID == "" {
		return -1, false
	}
	req.sess.EventMu.RLock()
	defer req.sess.EventMu.RUnlock()
	for i := len(req.sess.Events) - 1; i >= 0; i-- {
		evt := &req.sess.Events[i]
		if evt.ID != req.eventID {
			continue
		}
		if req.requestID != "" && evt.RequestID != req.requestID {
			continue
		}
		if req.invocationID != "" && evt.InvocationID != req.invocationID {
			continue
		}
		if err := req.expectation.validate(evt, req.eventID, "session"); err != nil {
			continue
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
	draftReceipt := steerEventReceipt{
		invocation:       loop.invocation,
		id:               originalID,
		needsPersistence: true,
		needsHistory:     true,
	}
	snapshotEventExpectations(&draftReceipt, evt)
	evt = r.applyEventPlugins(ctx, loop.invocation, evt)
	if failure := steer.Err(loop.invocation); failure != nil {
		return failure
	}
	if evt == nil {
		return fmt.Errorf("interrupted assistant event filtered by plugin: %s", originalID)
	}
	if err := draftReceipt.validateEventHistoryShape(evt, "interrupted assistant plugin"); err != nil {
		return err
	}
	if err := r.persistSteeredAssistantEvent(ctx, loop, acc, persistSession, evt, originalID, &draftReceipt); err != nil {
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
	draftReceipt *steerEventReceipt,
) error {
	if evt.Response != nil &&
		r.interruptedAssistantAlreadyPersistedForAccumulator(acc, evt.Response.Choices) {
		return nil
	}
	publicID := evt.ID
	expectedReqID := evt.RequestID
	expectedInvID := evt.InvocationID
	if publicID == "" {
		return fmt.Errorf("interrupted assistant event missing public event ID: %s", originalID)
	}
	preAppendCheck := func() error {
		return validatePublicEventIDBeforeAppend(persistSession, publicID, "interrupted assistant event")
	}
	preFinalValidator := newSteerEventPreFinalValidator(
		persistSession,
		publicID,
		expectedReqID,
		expectedInvID,
		draftReceipt,
		"interrupted assistant event",
	)
	persistCtx := appender.WithDedupeKey(ctx, publicID, originalID)
	persistCtx = withSteerPersistPolicy(persistCtx, true, nil, preAppendCheck, preFinalValidator)
	verifyDraft := func() error {
		if evt.ID != publicID {
			return fmt.Errorf("session hook altered interrupted assistant event ID from %q to %q", publicID, evt.ID)
		}
		_, err := draftReceipt.verifyStoredHistory(persistSession, publicID, expectedReqID, expectedInvID)
		return err
	}
	persisted, alreadyPersisted, persistErr := r.handleEventPersistenceOnceWithVerify(
		persistCtx,
		loop.invocation,
		loop.sess,
		persistSession,
		evt,
		loop.persistenceDeduper(),
		verifyDraft,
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
	if alreadyPersisted {
		if err := verifyDraft(); err != nil {
			return err
		}
	}
	recordPersistedAssistantOnAccumulator(acc, evt, true)
	if sameSession(persistSession, loop.sess) {
		r.recordPersistedAssistantEvent(loop, evt, true)
	}
	return nil
}

type expectedToolCall struct {
	choiceIndex int
	isDelta     bool
	id          string
	callType    string
	name        string
}

type expectedToolResult struct {
	choiceIndex int
	isDelta     bool
	toolID      string
	toolName    string
}

type expectedProviderRecord struct {
	choiceIndex int
	isDelta     bool
	protocol    string
	modelName   string
	payload     []byte
}

type eventHistoryExpectation struct {
	needsHistory                 bool
	expectedChoiceRoles          []model.Role
	expectedToolCalls            []expectedToolCall
	expectedToolResults          []expectedToolResult
	requiresNativeActionRequest  bool
	expectedProviderRecords      []expectedProviderRecord
	expectedProviderActionSource string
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
	expectation                eventHistoryExpectation
	expectedStateKeys          []string
	expectedStateValues        map[string][]byte
	isModelInterrupted         bool
	isQueuedUserMessage        bool
	queuedUserExtRaw           json.RawMessage
	originalRequestID          string
	originalInvocationID       string
	originalParentInvocationID string
	originalBranch             string
	originalFilterKey          string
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
		needsHistory:               eventRequiresSessionHistoryForSteer(evt),
		expectedStateKeys:          receipt.RequiredStateKeys(loop.invocation, evt.ID),
		claimed:                    receipt.Claim(loop.invocation, evt.ID),
	}
	sr.required = evt.RequiresCompletion || sr.needsPersistence || len(sr.expectedStateKeys) > 0
	snapshotEventExpectations(sr, evt)
	return sr
}

func eventRequiresSessionHistory(evt *event.Event) bool {
	return evt != nil && evt.Response != nil && !evt.IsPartial && evt.IsValidContent()
}

// eventRequiresSessionHistoryForSteer excludes graph completion events because
// Runner persists only their filtered StateDelta with Response.Choices cleared.
func eventRequiresSessionHistoryForSteer(evt *event.Event) bool {
	if isGraphCompletionEvent(evt) {
		return false
	}
	return eventRequiresSessionHistory(evt)
}

func snapshotEventExpectations(sr *steerEventReceipt, evt *event.Event) {
	if evt == nil {
		return
	}
	sr.originalRequestID = evt.RequestID
	sr.originalInvocationID = evt.InvocationID
	sr.originalParentInvocationID = evt.ParentInvocationID
	sr.originalBranch = evt.Branch
	sr.originalFilterKey = evt.FilterKey
	if evt.Response != nil {
		sr.originalResponseID = evt.Response.ID
		sr.isModelInterrupted = evt.Object == model.ObjectTypeModelInterrupted
	}
	if raw, ok := evt.Extensions[steer.ExtensionKeyQueuedUserMessage]; ok && len(raw) > 0 {
		sr.isQueuedUserMessage = true
		sr.queuedUserExtRaw = append(json.RawMessage(nil), raw...)
	}
	sr.expectation = snapshotEventHistoryExpectation(evt, sr.needsHistory)
}

func snapshotEventHistoryExpectation(
	evt *event.Event,
	needsHistory bool,
) eventHistoryExpectation {
	exp := eventHistoryExpectation{
		needsHistory: needsHistory,
	}
	if evt == nil {
		return exp
	}
	if source, ok, err := event.GetExtension[string](evt, providerActionSourceExtKey); err == nil && ok && source != "" {
		exp.expectedProviderActionSource = source
	}
	if evt.Response == nil {
		return exp
	}
	if len(evt.Choices) > 0 {
		exp.expectedChoiceRoles = make([]model.Role, len(evt.Choices))
		for i, ch := range evt.Choices {
			exp.expectedChoiceRoles[i] = choiceRole(ch)
		}
	}
	exp.expectedToolCalls = extractToolCalls(evt)
	exp.expectedToolResults = extractToolResults(evt)
	exp.requiresNativeActionRequest = providerdata.ResponseRequestsActions(evt.Response)
	exp.expectedProviderRecords = extractProviderRecords(evt)
	return exp
}

func choiceRole(ch model.Choice) model.Role {
	if ch.Message.Role != "" {
		return ch.Message.Role
	}
	return ch.Delta.Role
}

func extractToolCalls(evt *event.Event) []expectedToolCall {
	if evt == nil || evt.Response == nil {
		return nil
	}
	var out []expectedToolCall
	for i, ch := range evt.Choices {
		for _, tc := range ch.Message.ToolCalls {
			out = append(out, expectedToolCall{
				choiceIndex: i,
				id:          tc.ID,
				callType:    tc.Type,
				name:        tc.Function.Name,
			})
		}
		for _, tc := range ch.Delta.ToolCalls {
			out = append(out, expectedToolCall{
				choiceIndex: i,
				isDelta:     true,
				id:          tc.ID,
				callType:    tc.Type,
				name:        tc.Function.Name,
			})
		}
	}
	return out
}

func extractToolResults(evt *event.Event) []expectedToolResult {
	if evt == nil || evt.Response == nil {
		return nil
	}
	var out []expectedToolResult
	for i, ch := range evt.Choices {
		if ch.Message.Role == model.RoleTool || ch.Message.ToolID != "" || ch.Message.ToolName != "" {
			out = append(out, expectedToolResult{
				choiceIndex: i,
				toolID:      ch.Message.ToolID,
				toolName:    ch.Message.ToolName,
			})
		}
		if ch.Delta.Role == model.RoleTool || ch.Delta.ToolID != "" || ch.Delta.ToolName != "" {
			out = append(out, expectedToolResult{
				choiceIndex: i,
				isDelta:     true,
				toolID:      ch.Delta.ToolID,
				toolName:    ch.Delta.ToolName,
			})
		}
	}
	return out
}

func extractProviderRecords(evt *event.Event) []expectedProviderRecord {
	if evt == nil || evt.Response == nil {
		return nil
	}
	var out []expectedProviderRecord
	for i, ch := range evt.Choices {
		if ch.Message.ProviderData != nil {
			out = append(out, expectedProviderRecord{
				choiceIndex: i,
				protocol:    ch.Message.ProviderData.Protocol,
				modelName:   ch.Message.ProviderData.Model,
				payload:     bytes.Clone(ch.Message.ProviderData.Payload),
			})
		}
		if ch.Delta.ProviderData != nil {
			out = append(out, expectedProviderRecord{
				choiceIndex: i,
				isDelta:     true,
				protocol:    ch.Delta.ProviderData.Protocol,
				modelName:   ch.Delta.ProviderData.Model,
				payload:     bytes.Clone(ch.Delta.ProviderData.Payload),
			})
		}
	}
	return out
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
	preAppendCheck func() error,
	preFinalValidator func(*session.AppendEventContext) error,
) context.Context {
	if sr == nil {
		return ctx
	}
	ctx = appender.WithDedupeKey(ctx, eventID, sr.id)
	return withSteerPersistPolicy(
		ctx,
		sr.needsPersistence,
		sr.expectedStateKeys,
		preAppendCheck,
		preFinalValidator,
	)
}

func hasConsumedQueuedUserStatus(evt *event.Event) bool {
	if evt == nil {
		return false
	}
	raw := evt.Extensions[steer.ExtensionKeyQueuedUserMessage]
	if len(raw) == 0 {
		return false
	}
	var meta steer.QueuedUserMessageMetadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		return false
	}
	return meta.Status == steer.QueuedUserMessageStatusConsumed
}

func validateQueuedUserMessageEvent(
	evt *event.Event,
	eventID string,
	stage string,
) error {
	if evt == nil || evt.Response == nil || evt.IsPartial || len(evt.Choices) == 0 {
		return fmt.Errorf("%s corrupted queued user message structure for event: %s", stage, eventID)
	}
	msg := evt.Choices[0].Message
	if msg.Role != model.RoleUser || !model.HasPayload(msg) || !queuedUserMessageContentPartsSupported(msg.ContentParts) {
		return fmt.Errorf("%s corrupted queued user message payload for event: %s", stage, eventID)
	}
	return nil
}

func newSteerEventPreFinalValidator(
	targetSession *session.Session,
	publicID string,
	expectedReqID string,
	expectedInvID string,
	sr *steerEventReceipt,
	kind string,
) func(*session.AppendEventContext) error {
	return func(c *session.AppendEventContext) error {
		if c == nil || c.Session == nil || !sameSession(c.Session, targetSession) || c.Event == nil {
			return fmt.Errorf("session hook altered %s target before storage: %s", kind, publicID)
		}
		if c.Event.ID != publicID {
			return fmt.Errorf("session hook altered %s ID from %q to %q", kind, publicID, c.Event.ID)
		}
		if expectedReqID != "" && c.Event.RequestID != expectedReqID {
			return fmt.Errorf("session hook altered %s request ID for %s", kind, publicID)
		}
		if expectedInvID != "" && c.Event.InvocationID != expectedInvID {
			return fmt.Errorf("session hook altered %s invocation ID for %s", kind, publicID)
		}
		if sr.isModelInterrupted {
			return sr.validateModelInterruptedEvent(c.Event, publicID, "session hook")
		}
		if err := sr.validateEventHistoryShape(c.Event, "session hook"); err != nil {
			return err
		}
		if sr.needsHistory {
			if err := validatePublicEventIDBeforeAppend(targetSession, publicID, kind); err != nil {
				return err
			}
		}
		if sr.isQueuedUserMessage {
			if !hasConsumedQueuedUserStatus(c.Event) {
				return fmt.Errorf("session hook corrupted queued user message status before storage: %s", publicID)
			}
			if err := validateQueuedUserMessageEvent(c.Event, publicID, "session hook"); err != nil {
				return err
			}
		}
		return nil
	}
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
		return sr.validateModelInterruptedAfterPlugins(evt)
	}
	if sr.needsHistory || len(sr.expectedStateKeys) > 0 || sr.needsPersistence ||
		(evt.Response == nil || !evt.IsPartial) {
		if err := sr.validateEventHistoryShape(evt, "plugin"); err != nil {
			return err
		}
	}
	if len(sr.expectedStateKeys) > 0 {
		if err := sr.validateStateKeysAfterPlugins(evt); err != nil {
			return err
		}
	}
	if sr.isQueuedUserMessage {
		if err := validateQueuedUserMessageEvent(evt, sr.id, "plugin"); err != nil {
			return err
		}
		if evt.Extensions == nil {
			evt.Extensions = make(map[string]json.RawMessage)
		}
		if len(evt.Extensions[steer.ExtensionKeyQueuedUserMessage]) == 0 {
			evt.Extensions[steer.ExtensionKeyQueuedUserMessage] = append(json.RawMessage(nil), sr.queuedUserExtRaw...)
		}
		if !hasConsumedQueuedUserStatus(evt) {
			return fmt.Errorf("plugin corrupted queued user message status for event: %s", sr.id)
		}
	}
	return nil
}

func (sr *steerEventReceipt) validateModelInterruptedAfterPlugins(evt *event.Event) error {
	if evt.ID == "" {
		return fmt.Errorf("plugin corrupted model.interrupted control event: %s", sr.id)
	}
	return sr.validateModelInterruptedEvent(evt, evt.ID, "plugin")
}

func (sr *steerEventReceipt) validateModelInterruptedEvent(
	evt *event.Event,
	expectedPublicID string,
	stage string,
) error {
	if evt == nil ||
		evt.ID == "" ||
		(expectedPublicID != "" && evt.ID != expectedPublicID) ||
		evt.Response == nil ||
		evt.Object != model.ObjectTypeModelInterrupted ||
		evt.Done ||
		evt.IsPartial ||
		len(evt.Choices) > 0 ||
		evt.Error != nil {
		return fmt.Errorf("%s corrupted model.interrupted control event: %s", stage, sr.id)
	}
	if _, exists := evt.Extensions[providerActionSourceExtKey]; exists {
		return fmt.Errorf("%s injected provider action source on model.interrupted: %s", stage, sr.id)
	}
	allowBackfill := stage == "plugin"
	for _, field := range []struct {
		got      *string
		original string
		name     string
	}{
		{&evt.RequestID, sr.originalRequestID, "request_id"},
		{&evt.InvocationID, sr.originalInvocationID, "invocation_id"},
		{&evt.ParentInvocationID, sr.originalParentInvocationID, "parent_invocation_id"},
		{&evt.Branch, sr.originalBranch, "branch"},
		{&evt.FilterKey, sr.originalFilterKey, "filter_key"},
		{&evt.Response.ID, sr.originalResponseID, "response_id"},
	} {
		if err := enforceCorrelationField(field.got, field.original, field.name, sr.id, stage, allowBackfill); err != nil {
			return err
		}
	}
	return nil
}

func enforceCorrelationField(
	got *string,
	original, name, eventID, stage string,
	allowBackfill bool,
) error {
	if allowBackfill && *got == "" {
		*got = original
		return nil
	}
	if *got != original {
		return fmt.Errorf(
			"%s altered model.interrupted %s for event %s from %q to %q",
			stage,
			name,
			eventID,
			original,
			*got,
		)
	}
	return nil
}

func (sr *steerEventReceipt) validateStateKeysAfterPlugins(evt *event.Event) error {
	sr.expectedStateValues = make(map[string][]byte, len(sr.expectedStateKeys))
	for _, key := range sr.expectedStateKeys {
		val, ok := evt.StateDelta[key]
		if !ok {
			return fmt.Errorf("plugin removed required state key %q for event: %s", key, sr.id)
		}
		if val == nil {
			sr.expectedStateValues[key] = nil
		} else {
			sr.expectedStateValues[key] = bytes.Clone(val)
		}
	}
	return nil
}

func (sr *steerEventReceipt) validateEventHistoryShape(
	evt *event.Event,
	stage string,
) error {
	return sr.expectation.validate(evt, sr.id, stage)
}

func (exp eventHistoryExpectation) validate(
	evt *event.Event,
	eventID string,
	stage string,
) error {
	if evt == nil {
		return fmt.Errorf("%s returned nil event: %s", stage, eventID)
	}
	if exp.needsHistory {
		if !eventRequiresSessionHistory(evt) {
			return fmt.Errorf("%s stripped required history content for event: %s", stage, eventID)
		}
		if err := exp.validateChoiceRoles(evt, eventID, stage); err != nil {
			return err
		}
	}
	if !matchesToolCalls(evt, exp.expectedToolCalls) {
		return fmt.Errorf("%s corrupted tool calls for event: %s", stage, eventID)
	}
	if !matchesToolResults(evt, exp.expectedToolResults) {
		return fmt.Errorf("%s corrupted tool results for event: %s", stage, eventID)
	}
	return exp.validateProviderIdentity(evt, eventID, stage)
}

func (exp eventHistoryExpectation) validateChoiceRoles(
	evt *event.Event,
	eventID string,
	stage string,
) error {
	if len(exp.expectedChoiceRoles) == 0 {
		return nil
	}
	if len(evt.Choices) != len(exp.expectedChoiceRoles) {
		return fmt.Errorf(
			"%s changed choice count for event %s from %d to %d",
			stage,
			eventID,
			len(exp.expectedChoiceRoles),
			len(evt.Choices),
		)
	}
	for i, expRole := range exp.expectedChoiceRoles {
		gotRole := choiceRole(evt.Choices[i])
		if expRole != "" {
			if gotRole != expRole {
				return fmt.Errorf(
					"%s changed event %s choice %d role from %q to %q",
					stage,
					eventID,
					i,
					expRole,
					gotRole,
				)
			}
		} else if evt.Author == authorUser && gotRole != "" && gotRole != model.RoleUser {
			return fmt.Errorf(
				"%s changed user event %s choice %d role from %q to %q",
				stage,
				eventID,
				i,
				expRole,
				gotRole,
			)
		}
	}
	return nil
}

func (exp eventHistoryExpectation) validateProviderIdentity(
	evt *event.Event,
	eventID string,
	stage string,
) error {
	if providerdata.ResponseRequestsActions(evt.Response) != exp.requiresNativeActionRequest {
		return fmt.Errorf("%s corrupted native action request for event: %s", stage, eventID)
	}
	actualRecords := extractProviderRecords(evt)
	if len(actualRecords) != len(exp.expectedProviderRecords) {
		return fmt.Errorf("%s corrupted provider data count for event: %s", stage, eventID)
	}
	for i, expected := range exp.expectedProviderRecords {
		got := actualRecords[i]
		if got.choiceIndex != expected.choiceIndex ||
			got.isDelta != expected.isDelta ||
			got.protocol != expected.protocol ||
			got.modelName != expected.modelName ||
			!providerPayloadEquivalent(expected.payload, got.payload) {
			return fmt.Errorf("%s corrupted provider data identity for event: %s", stage, eventID)
		}
	}
	if exp.expectedProviderActionSource == "" {
		if _, exists := evt.Extensions[providerActionSourceExtKey]; exists {
			return fmt.Errorf("%s injected provider action source for event: %s", stage, eventID)
		}
		return nil
	}
	got, ok, err := event.GetExtension[string](evt, providerActionSourceExtKey)
	if err != nil || !ok || got != exp.expectedProviderActionSource {
		return fmt.Errorf("%s corrupted provider action source for event: %s", stage, eventID)
	}
	return nil
}

// providerPayloadEquivalent checks whether two opaque ProviderData JSON
// payloads are byte-equal or differ only in insignificant JSON whitespace.
// Using json.Compact preserves large integer literals and duplicate keys
// verbatim without float64 conversion.
func providerPayloadEquivalent(expected, actual []byte) bool {
	if len(actual) == 0 || !json.Valid(actual) {
		return false
	}
	if bytes.Equal(expected, actual) {
		return true
	}
	var expBuf, actBuf bytes.Buffer
	if err := json.Compact(&expBuf, expected); err != nil {
		return false
	}
	if err := json.Compact(&actBuf, actual); err != nil {
		return false
	}
	return bytes.Equal(expBuf.Bytes(), actBuf.Bytes())
}

func matchesToolCalls(evt *event.Event, expected []expectedToolCall) bool {
	actual := extractToolCalls(evt)
	if len(actual) != len(expected) {
		return false
	}
	for i := range expected {
		if actual[i] != expected[i] {
			return false
		}
	}
	return true
}

func matchesToolResults(evt *event.Event, expected []expectedToolResult) bool {
	actual := extractToolResults(evt)
	if len(actual) != len(expected) {
		return false
	}
	for i, exp := range expected {
		if actual[i].choiceIndex != exp.choiceIndex ||
			actual[i].isDelta != exp.isDelta ||
			actual[i].toolID != exp.toolID {
			return false
		}
		if exp.toolName != "" && actual[i].toolName != exp.toolName {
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

func (r *runner) buildSteerPersistHooks(
	targetSession *session.Session,
	agentEvent *event.Event,
	steerReceipt *steerEventReceipt,
	publicID string,
	expectedReqID string,
	expectedInvID string,
	verifiedPayload *any,
) (
	preAppendCheck func() error,
	preFinalValidator func(*session.AppendEventContext) error,
	postVerify func() error,
) {
	if steerReceipt == nil {
		return nil, nil, nil
	}
	willPersist := r.shouldPersistEvent(agentEvent)
	if willPersist {
		// If plugins added persistable state (e.g. StateDelta on
		// model.interrupted), enforce final storage entry so skipped hooks
		// cannot masquerade as confirmed writes.
		steerReceipt.needsPersistence = true
	}
	if steerReceipt.needsHistory {
		preAppendCheck = func() error {
			return validatePublicEventIDBeforeAppend(targetSession, publicID, "required history event")
		}
	}
	if willPersist || steerReceipt.needsHistory || steerReceipt.isQueuedUserMessage ||
		len(steerReceipt.expectedStateKeys) > 0 || steerReceipt.isModelInterrupted {
		preFinalValidator = newSteerEventPreFinalValidator(
			targetSession,
			publicID,
			expectedReqID,
			expectedInvID,
			steerReceipt,
			"required event",
		)
	}
	if len(steerReceipt.expectedStateKeys) > 0 || steerReceipt.needsHistory ||
		steerReceipt.isQueuedUserMessage || steerReceipt.isModelInterrupted {
		postVerify = func() error {
			payload, err := steerReceipt.verifyPersistedAndOutgoing(
				targetSession,
				agentEvent,
				publicID,
				expectedReqID,
				expectedInvID,
			)
			if err != nil {
				return err
			}
			*verifiedPayload = payload
			return nil
		}
	}
	return preAppendCheck, preFinalValidator, postVerify
}

func (r *runner) persistAgentEventForLoop(
	ctx context.Context,
	loop *eventLoopContext,
	persistSession *session.Session,
	agentEvent *event.Event,
	steerReceipt *steerEventReceipt,
	shouldForward bool,
) (bool, bool, bool, any) {
	if steerReceipt != nil && steerReceipt.isQueuedUserMessage && !loop.verifiedInitialInputs {
		if err := verifyRequiredInitialEvents(loop.invocation); err != nil {
			steer.Fail(loop.invocation, err)
			return false, false, false, nil
		}
		loop.verifiedInitialInputs = true
	}
	targetSession := persistSession
	if targetSession == nil {
		targetSession = loop.sess
	}
	// Freeze post-plugin public identity and target session before AppendEvent
	// so pre-append collision checks, pre-final validation, post-append
	// readback, and outgoing emission checks all enforce the exact same identity.
	publicID := agentEvent.ID
	expectedReqID := agentEvent.RequestID
	expectedInvID := agentEvent.InvocationID

	var verifiedPayload any
	preAppendCheck, preFinalValidator, postVerify := r.buildSteerPersistHooks(
		targetSession,
		agentEvent,
		steerReceipt,
		publicID,
		expectedReqID,
		expectedInvID,
		&verifiedPayload,
	)

	persisted, alreadyPersisted, persistErr := r.handleEventPersistenceOnceWithVerify(
		steerReceipt.persistenceContext(ctx, publicID, preAppendCheck, preFinalValidator),
		loop.invocation,
		loop.sess,
		persistSession,
		agentEvent,
		loop.persistenceDeduper(),
		postVerify,
	)
	confirmed := persisted || alreadyPersisted
	forward := steerReceipt.forwardable(
		shouldForward,
		confirmed,
		persistErr,
	)
	if steerReceipt == nil || steer.Err(loop.invocation) != nil {
		return persisted, confirmed, forward, nil
	}
	if alreadyPersisted && postVerify != nil {
		if err := postVerify(); err != nil {
			steer.Fail(loop.invocation, err)
			return persisted, false, false, nil
		}
	}
	return persisted, confirmed, forward, verifiedPayload
}

func (sr *steerEventReceipt) verifyPersistedAndOutgoing(
	targetSession *session.Session,
	outgoingEvent *event.Event,
	publicID string,
	expectedReqID string,
	expectedInvID string,
) (any, error) {
	if len(sr.expectedStateKeys) > 0 {
		if err := sr.verifyStoredState(targetSession); err != nil {
			return nil, err
		}
	}
	var payload any
	if sr.needsHistory {
		var err error
		payload, err = sr.verifyStoredHistory(targetSession, publicID, expectedReqID, expectedInvID)
		if err != nil {
			return nil, err
		}
	}
	if sr.needsHistory || sr.isQueuedUserMessage || sr.isModelInterrupted {
		if err := sr.validateOutgoingEvent(outgoingEvent, publicID); err != nil {
			return nil, err
		}
	}
	return payload, nil
}

func (sr *steerEventReceipt) validateOutgoingEvent(
	outgoingEvent *event.Event,
	publicID string,
) error {
	if sr.isModelInterrupted {
		return sr.validateModelInterruptedEvent(outgoingEvent, publicID, "outgoing")
	}
	if outgoingEvent == nil || outgoingEvent.ID != publicID {
		gotID := ""
		if outgoingEvent != nil {
			gotID = outgoingEvent.ID
		}
		return fmt.Errorf("outgoing event ID changed from %q to %q before publish", publicID, gotID)
	}
	if sr.isQueuedUserMessage {
		if !hasConsumedQueuedUserStatus(outgoingEvent) {
			return fmt.Errorf("outgoing queued user message status corrupted before publish: %s", publicID)
		}
		if err := validateQueuedUserMessageEvent(outgoingEvent, publicID, "outgoing"); err != nil {
			return err
		}
	}
	return nil
}

func (sr *steerEventReceipt) verifyStoredState(targetSession *session.Session) error {
	if targetSession == nil {
		return fmt.Errorf("target session unavailable for state verification: %s", sr.id)
	}
	for _, key := range sr.expectedStateKeys {
		got, ok := targetSession.GetState(key)
		if !ok {
			return fmt.Errorf("required state key %q missing from session after append: %s", key, sr.id)
		}
		if expected, hasExpected := sr.expectedStateValues[key]; hasExpected {
			if expected == nil && got != nil {
				return fmt.Errorf("required state key %q value mismatch in session: %s", key, sr.id)
			}
			if expected != nil && !bytes.Equal(got, expected) {
				return fmt.Errorf("required state key %q value mismatch in session: %s", key, sr.id)
			}
		}
	}
	return nil
}

// verifyStoredHistory confirms that a required history event actually entered
// targetSession.Events (catching AppendEventHooks that short-circuit without
// calling next() or corrupt role/content/tool/provider identity) and extracts
// an isolated copy of the actually stored user message for queued-input
// handback to Flow.
func (sr *steerEventReceipt) verifyStoredHistory(
	targetSession *session.Session,
	publicID string,
	expectedReqID string,
	expectedInvID string,
) (any, error) {
	if targetSession == nil || publicID == "" {
		return nil, fmt.Errorf("target session unavailable for history verification: %s", sr.id)
	}
	targetSession.EventMu.RLock()
	var matched *event.Event
	for i := len(targetSession.Events) - 1; i >= 0; i-- {
		cand := &targetSession.Events[i]
		if cand.ID != publicID {
			continue
		}
		if expectedReqID != "" && cand.RequestID != expectedReqID {
			continue
		}
		if expectedInvID != "" && cand.InvocationID != expectedInvID {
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
		return nil, fmt.Errorf("required history event missing from session after append: %s", publicID)
	}
	if sr.isQueuedUserMessage {
		if !hasConsumedQueuedUserStatus(matched) {
			return nil, fmt.Errorf("stored queued user message has invalid status: %s", publicID)
		}
		if err := validateQueuedUserMessageEvent(matched, publicID, "session"); err != nil {
			return nil, err
		}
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

func (r *runner) applySteerPluginFailureOutcome(
	loop *eventLoopContext,
	completionEvent *event.Event,
) {
	if loop == nil ||
		!steer.Enabled(loop.invocation) ||
		!loop.steerPluginRejected ||
		loop.sawTerminalError ||
		loop.finalError != nil {
		return
	}
	genericErr := &model.ResponseError{
		Type:    model.ErrorTypeFlowError,
		Message: "event processing failed",
	}
	loop.finalError = genericErr
	if completionEvent != nil &&
		completionEvent.Response != nil &&
		completionEvent.Response.Error == nil {
		completionEvent.Response.Error = cloneResponseError(genericErr)
	}
}

func (r *runner) capturePrePersistCompletionState(
	loop *eventLoopContext,
	agentEvent *event.Event,
	steerReceipt *steerEventReceipt,
	excludeRootCompletion bool,
) bool {
	if excludeRootCompletion {
		r.captureRoutedCompletionError(loop, agentEvent)
		return false
	}
	if isGraphCompletionSnapshotEvent(agentEvent) {
		loop.graphCompletionSeen = true
		loop.finalStateDelta, loop.finalChoices = r.captureGraphCompletion(agentEvent)
	}
	if steerReceipt != nil &&
		(len(steerReceipt.expectedStateKeys) > 0 ||
			(r.shouldPersistEvent(agentEvent) && !shouldSuppressGraphCompletionEvent(loop, agentEvent))) {
		if agentEvent != nil && agentEvent.IsTerminalError() {
			r.captureRoutedCompletionError(loop, agentEvent)
		}
		return true
	}
	r.captureCompletionFallback(loop, agentEvent)
	return false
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
