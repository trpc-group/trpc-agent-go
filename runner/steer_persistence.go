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
	"errors"
	"fmt"
	"runtime/debug"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	sessionhook "trpc.group/trpc-go/trpc-agent-go/internal/session/hook"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/sessionroute"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/steer"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

type pluginStage uint8

const (
	pluginInFlight pluginStage = iota + 1
	pluginSucceeded
	pluginFailed
)

var errPluginPersistenceSettled = errors.New("event persistence already settled")

// pluginCoordRecord coordinates single-flight OnEvent plugin execution and
// post-plugin snapshot reuse between Runner's normal event loop and detached
// active-steering deadline fallbacks for one logical event ID.
type pluginCoordRecord struct {
	stage    pluginStage
	done     chan struct{}
	snapshot *event.Event
	err      error
}

func cloneEventPreservingID(evt *event.Event) *event.Event {
	if evt == nil {
		return nil
	}
	cloned := evt.Clone()
	cloned.ID = evt.ID
	if evt.ParentMetadata != nil {
		meta := *evt.ParentMetadata
		cloned.ParentMetadata = &meta
	}
	return cloned
}

// claimPlugin ensures OnEvent plugins execute at most once per logical event
// across Runner's normal path and active-steering deadline fallback.
func (d *eventPersistenceDeduper) claimPlugin(
	ctx context.Context,
	eventID string,
) (rec *pluginCoordRecord, owner bool, snapshot *event.Event, err error) {
	if d == nil || eventID == "" {
		return nil, true, nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		d.mu.Lock()
		if d.plugins == nil {
			d.plugins = make(map[string]*pluginCoordRecord)
		}
		existing, ok := d.plugins[eventID]
		if !ok {
			rec = &pluginCoordRecord{
				stage: pluginInFlight,
				done:  make(chan struct{}),
			}
			d.plugins[eventID] = rec
			d.mu.Unlock()
			return rec, true, nil, nil
		}
		switch existing.stage {
		case pluginSucceeded:
			snap := cloneEventPreservingID(existing.snapshot)
			if snap == nil {
				if settled, _, _ := d.settledStatusLocked(eventID); settled {
					d.mu.Unlock()
					return nil, false, nil, errPluginPersistenceSettled
				}
				d.mu.Unlock()
				return nil, false, nil, fmt.Errorf("plugin snapshot already released for event: %s", eventID)
			}
			d.mu.Unlock()
			return nil, false, snap, nil
		case pluginFailed:
			failErr := existing.err
			d.mu.Unlock()
			return nil, false, nil, failErr
		default:
			done := existing.done
			d.mu.Unlock()
			select {
			case <-done:
			case <-ctx.Done():
				return nil, false, nil, ctx.Err()
			}
		}
	}
}

func (d *eventPersistenceDeduper) finishPlugin(
	eventID string,
	rec *pluginCoordRecord,
	snapshot *event.Event,
	err error,
) {
	if d == nil || rec == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.plugins[eventID] != rec || rec.stage != pluginInFlight {
		return
	}
	if err != nil {
		rec.stage = pluginFailed
		rec.err = err
	} else {
		rec.stage = pluginSucceeded
		rec.snapshot = cloneEventPreservingID(snapshot)
	}
	close(rec.done)
}

func (d *eventPersistenceDeduper) releasePluginSnapshot(eventID string) {
	if d == nil || eventID == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if rec := d.plugins[eventID]; rec != nil {
		rec.snapshot = nil
	}
}

func (d *eventPersistenceDeduper) isPersisted(eventID string) bool {
	if d == nil || eventID == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	rec, ok := d.records[eventID]
	return ok && rec == nil
}

func (d *eventPersistenceDeduper) settledStatus(
	eventID string,
) (settled bool, alreadyPersisted bool, termErr error) {
	if d == nil || eventID == "" {
		return false, false, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.settledStatusLocked(eventID)
}

func (d *eventPersistenceDeduper) settledStatusLocked(
	eventID string,
) (settled bool, alreadyPersisted bool, termErr error) {
	rec, ok := d.records[eventID]
	if !ok {
		return false, false, nil
	}
	if rec == nil {
		return true, true, nil
	}
	if rec.panicked || rec.terminal {
		return true, false, rec.err
	}
	return false, false, nil
}

func (d *eventPersistenceDeduper) finishTerminal(
	eventID string,
	record *eventPersistenceRecord,
	err error,
) {
	if d == nil || record == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.records[eventID] != record {
		return
	}
	if err == nil {
		err = fmt.Errorf("event persistence failed without retryable proof: %s", eventID)
	}
	record.terminal = true
	record.err = err
	if record.done != nil {
		close(record.done)
	}
}

// applyPluginsForLoopEvent executes OnEvent plugins for one Runner event. For
// active-steering persisted events, it coordinates single-flight plugin
// ownership with detached deadline fallback via the per-Run deduper so plugins
// never execute twice concurrently and fallback can reuse the redacted snapshot.
func (r *runner) applyPluginsForLoopEvent(
	ctx context.Context,
	loop *eventLoopContext,
	agentEvent *event.Event,
	steerReceipt *steerEventReceipt,
	hasToolResultRoundMarker bool,
	toolResultRoundIncomplete bool,
	traceDetails bool,
) (*event.Event, bool) {
	if steerReceipt == nil {
		agentEvent = r.applyEventPluginsWithLatencySpan(ctx, loop.invocation, agentEvent, traceDetails)
		if agentEvent == nil {
			return nil, false
		}
		restoreToolResultRoundMarker(agentEvent, hasToolResultRoundMarker, toolResultRoundIncomplete)
		return agentEvent, true
	}
	if !steerReceipt.needsPersistence {
		agentEvent, callErr := r.applyEventPluginsWithLatencySpanResult(ctx, loop.invocation, agentEvent, traceDetails)
		if callErr != nil {
			recordSteerPluginRejection(ctx, loop, agentEvent, callErr)
			return nil, false
		}
		if !steerReceipt.accept(agentEvent) {
			return nil, false
		}
		restoreToolResultRoundMarker(agentEvent, hasToolResultRoundMarker, toolResultRoundIncomplete)
		return agentEvent, true
	}

	deduper := loop.persistenceDeduper()
	rec, owner, cachedSnap, pluginErr := deduper.claimPlugin(ctx, steerReceipt.id)
	if !owner {
		if pluginErr != nil {
			recordSteerPluginRejection(ctx, loop, agentEvent, pluginErr)
			steer.Fail(loop.invocation, pluginErr)
			return nil, false
		}
		if !steerReceipt.accept(cachedSnap) {
			return nil, false
		}
		restoreToolResultRoundMarker(cachedSnap, hasToolResultRoundMarker, toolResultRoundIncomplete)
		return cachedSnap, true
	}

	finished := false
	defer func() {
		if !finished {
			deduper.finishPlugin(
				steerReceipt.id,
				rec,
				nil,
				fmt.Errorf("event plugin processing aborted: %s", steerReceipt.id),
			)
		}
	}()

	agentEvent, callErr := r.applyEventPluginsWithLatencySpanResult(ctx, loop.invocation, agentEvent, traceDetails)
	if callErr != nil {
		recordSteerPluginRejection(ctx, loop, agentEvent, callErr)
		deduper.finishPlugin(steerReceipt.id, rec, nil, callErr)
		finished = true
		return nil, false
	}
	if agentEvent == nil {
		err := fmt.Errorf("required event filtered by plugin: %s", steerReceipt.id)
		if steerReceipt.required {
			steer.Fail(loop.invocation, err)
		}
		deduper.finishPlugin(steerReceipt.id, rec, nil, err)
		finished = true
		return nil, false
	}
	if err := steerReceipt.validateAfterPlugins(agentEvent); err != nil {
		steer.Fail(loop.invocation, err)
		deduper.finishPlugin(steerReceipt.id, rec, nil, err)
		finished = true
		return nil, false
	}
	restoreToolResultRoundMarker(agentEvent, hasToolResultRoundMarker, toolResultRoundIncomplete)
	// Publish the validated plugin snapshot before checking steer.Err so a Run
	// expiry while OnEvent is in flight still allows the B1 first-write
	// fallback (before any AppendEvent call) to persist the redacted result
	// without re-running plugins.
	deduper.finishPlugin(steerReceipt.id, rec, agentEvent, nil)
	finished = true
	if steer.Err(loop.invocation) != nil {
		if agentEvent.Response != nil && agentEvent.Error != nil {
			return agentEvent, true
		}
		return nil, false
	}
	return agentEvent, true
}

func (r *runner) applyEventPluginsStrict(
	ctx context.Context,
	invocation *agent.Invocation,
	evt *event.Event,
) (result *event.Event, err error) {
	if evt == nil || invocation == nil || invocation.Plugins == nil {
		return evt, nil
	}
	defer func() {
		if v := recover(); v != nil {
			log.ErrorfContext(ctx, log.PanicPrefix+" panic in plugin OnEvent: %v\n%s", v, debug.Stack())
			result = nil
			err = fmt.Errorf("event plugin panicked: %v", v)
		}
	}()
	updated, pluginErr := invocation.Plugins.OnEvent(ctx, invocation, evt)
	if pluginErr != nil {
		log.ErrorfContext(ctx, "plugin OnEvent failed: %v", pluginErr)
		return nil, fmt.Errorf("event plugin: %w", pluginErr)
	}
	if updated == nil {
		return evt, nil
	}
	backfillEventMetadata(updated, evt)
	return updated, nil
}

// persistActiveFallbackEvent handles active-steering deadline first-write
// fallback persistence using Runner's shared per-Run deduper (B1). It enforces:
//  1. Settled-outcome short-circuiting before claiming plugin snapshots so
//     confirmed successes return nil and terminal failures stay terminal.
//  2. Pre-plugin expectation freezing, single-flight plugin ownership, and
//     post-plugin snapshot validation (never persisting unredacted or corrupted
//     payloads even when plugins mutate rawEvent in place).
//  3. Exclusive first-write ownership via the shared deduper (no second
//     AppendEvent call once primary persistence has invoked storage), plus
//     pre-append ID collision check, pre-final hook validation, and post-append
//     readback before settling the deduper as persisted.
func (r *runner) persistActiveFallbackEvent(
	ctx context.Context,
	invocation *agent.Invocation,
	defaultSession *session.Session,
	rawEvent *event.Event,
	deduper *eventPersistenceDeduper,
) error {
	if rawEvent == nil {
		return nil
	}
	originalID := appender.DedupeKey(ctx, rawEvent.ID)
	if settled, alreadyPersisted, termErr := deduper.settledStatus(originalID); settled {
		if alreadyPersisted {
			return nil
		}
		return termErr
	}

	// Freeze expectations and routing metadata BEFORE plugins can mutate
	// rawEvent in place so both fresh plugin runs and reused snapshots verify
	// against the original event shape.
	var fallbackReceipt steerEventReceipt
	fallbackReceipt.id = originalID
	fallbackReceipt.needsHistory = eventRequiresSessionHistory(rawEvent)
	snapshotEventExpectations(&fallbackReceipt, rawEvent)

	routeEvent := sessionroute.SnapshotEventIdentity(rawEvent)
	hasToolResultRoundMarker := toolresultround.HasMarker(rawEvent)
	toolResultRoundIncomplete := toolresultround.IsIncomplete(rawEvent)
	var parentMetadata *event.ParentInvocationMetadata
	if rawEvent.ParentMetadata != nil {
		meta := *rawEvent.ParentMetadata
		parentMetadata = &meta
	}

	evt, err := r.resolveActiveFallbackPluginEvent(
		ctx,
		invocation,
		rawEvent,
		originalID,
		&fallbackReceipt,
		routeEvent,
		parentMetadata,
		hasToolResultRoundMarker,
		toolResultRoundIncomplete,
		deduper,
	)
	if err != nil {
		if errors.Is(err, errPluginPersistenceSettled) {
			if settled, alreadyPersisted, termErr := deduper.settledStatus(originalID); settled {
				if alreadyPersisted {
					return nil
				}
				return termErr
			}
		}
		return err
	}

	record, proceed, alreadyPersisted, startErr := deduper.startStatus(ctx, originalID)
	if !proceed {
		if alreadyPersisted {
			return nil
		}
		return startErr
	}

	persistSession, ok := sessionroute.RouteEvent(invocation, routeEvent)
	if !ok || persistSession == nil {
		persistSession = defaultSession
	}
	return r.executeActiveFallbackAppend(
		ctx,
		invocation,
		persistSession,
		evt,
		originalID,
		&fallbackReceipt,
		deduper,
		record,
	)
}

func (r *runner) executeActiveFallbackAppend(
	ctx context.Context,
	invocation *agent.Invocation,
	persistSession *session.Session,
	evt *event.Event,
	originalID string,
	fallbackReceipt *steerEventReceipt,
	deduper *eventPersistenceDeduper,
	record *eventPersistenceRecord,
) error {
	returned := false
	var appendErr error
	if record != nil {
		defer func() {
			if !returned {
				deduper.finishPanicked(originalID, record, fmt.Errorf("event persistence callback panicked: %s", originalID))
				deduper.releasePluginSnapshot(originalID)
				return
			}
			if appendErr == nil {
				deduper.finish(originalID, record, true)
			} else {
				deduper.finishTerminal(originalID, record, appendErr)
			}
			deduper.releasePluginSnapshot(originalID)
		}()
	}

	publicID := ""
	expectedReqID := ""
	expectedInvID := ""
	if evt != nil {
		publicID = evt.ID
		expectedReqID = evt.RequestID
		expectedInvID = evt.InvocationID
	}
	if fallbackReceipt.needsHistory {
		if err := validatePublicEventIDBeforeAppend(persistSession, publicID, "fallback history event"); err != nil {
			appendErr = err
			returned = true
			return appendErr
		}
	}

	appendCtx, appendSpan, appendStarted := startRunnerLatencySpan(
		ctx,
		invocation,
		runnerLatencySpanPersistEvent,
		runnerEventAttrs(evt)...,
	)
	fallbackProbe := sessionhook.NewAppendAttemptProbe(persistSession, evt)
	if fallbackReceipt.needsHistory {
		fallbackProbe.SetPreFinalValidator(newSteerEventPreFinalValidator(
			persistSession,
			publicID,
			expectedReqID,
			expectedInvID,
			fallbackReceipt,
			"fallback history event",
		))
	}
	appendCtx = sessionhook.WithAppendAttemptProbe(appendCtx, fallbackProbe)
	appendErr = r.sessionService.AppendEvent(appendCtx, persistSession, evt)
	finishRunnerLatencySpan(appendSpan, appendStarted, appendErr)
	if valErr := fallbackProbe.ValidationErr(); valErr != nil {
		if appendErr != nil && !errors.Is(appendErr, valErr) {
			appendErr = errors.Join(valErr, appendErr)
		} else {
			appendErr = valErr
		}
	}
	if appendErr == nil {
		appendErr = verifyFallbackAppendOutcome(
			fallbackProbe,
			fallbackReceipt,
			persistSession,
			publicID,
			expectedReqID,
			expectedInvID,
		)
	}
	returned = true
	return appendErr
}

func verifyFallbackAppendOutcome(
	probe *sessionhook.AppendAttemptProbe,
	fallbackReceipt *steerEventReceipt,
	persistSession *session.Session,
	publicID string,
	expectedReqID string,
	expectedInvID string,
) error {
	if valErr := probe.ValidationErr(); valErr != nil {
		return valErr
	}
	if !fallbackReceipt.needsHistory {
		return nil
	}
	if probe.Observed() && !probe.EnteredFinal() {
		return fmt.Errorf("fallback history event skipped by session hook: %s", publicID)
	}
	_, err := fallbackReceipt.verifyStoredHistory(persistSession, publicID, expectedReqID, expectedInvID)
	return err
}

func (r *runner) resolveActiveFallbackPluginEvent(
	ctx context.Context,
	invocation *agent.Invocation,
	rawEvent *event.Event,
	originalID string,
	fallbackReceipt *steerEventReceipt,
	routeEvent *event.Event,
	parentMetadata *event.ParentInvocationMetadata,
	hasToolResultRoundMarker bool,
	toolResultRoundIncomplete bool,
	deduper *eventPersistenceDeduper,
) (*event.Event, error) {
	rec, owner, cachedSnap, pluginErr := deduper.claimPlugin(ctx, originalID)
	if !owner {
		if pluginErr != nil {
			return nil, pluginErr
		}
		if fallbackReceipt.needsHistory {
			if err := fallbackReceipt.validateEventHistoryShape(cachedSnap, "fallback plugin"); err != nil {
				return nil, err
			}
		}
		return cachedSnap, nil
	}

	finished := false
	defer func() {
		if !finished {
			deduper.finishPlugin(
				originalID,
				rec,
				nil,
				fmt.Errorf("fallback event plugin aborted: %s", originalID),
			)
		}
	}()

	evt, err := r.applyEventPluginsStrict(ctx, invocation, rawEvent)
	if err != nil {
		deduper.finishPlugin(originalID, rec, nil, err)
		finished = true
		return nil, err
	}
	if evt == nil {
		err = fmt.Errorf("fallback event filtered by plugin: %s", originalID)
		deduper.finishPlugin(originalID, rec, nil, err)
		finished = true
		return nil, err
	}
	restoreFallbackEventMetadata(evt, routeEvent, parentMetadata, hasToolResultRoundMarker, toolResultRoundIncomplete)
	if fallbackReceipt.needsHistory {
		if err := fallbackReceipt.validateEventHistoryShape(evt, "fallback plugin"); err != nil {
			deduper.finishPlugin(originalID, rec, nil, err)
			finished = true
			return nil, err
		}
	}
	deduper.finishPlugin(originalID, rec, evt, nil)
	finished = true
	return evt, nil
}

func restoreFallbackEventMetadata(
	dst *event.Event,
	routeEvent *event.Event,
	parentMetadata *event.ParentInvocationMetadata,
	hasToolResultRoundMarker bool,
	toolResultRoundIncomplete bool,
) {
	if dst == nil {
		return
	}
	if routeEvent != nil {
		dst.RequestID = routeEvent.RequestID
		dst.InvocationID = routeEvent.InvocationID
		dst.ParentInvocationID = routeEvent.ParentInvocationID
		dst.Branch = routeEvent.Branch
		dst.FilterKey = routeEvent.FilterKey
	}
	dst.ParentMetadata = parentMetadata
	if hasToolResultRoundMarker {
		toolresultround.Mark(dst, toolResultRoundIncomplete)
	}
}

type steerPersistPolicyKey struct{}

type steerPersistPolicy struct {
	requireFinalEntry bool
	requiredStateKeys []string
	preAppendCheck    func() error
	preFinalValidator func(*session.AppendEventContext) error
}

func withSteerPersistPolicy(
	ctx context.Context,
	requireFinalEntry bool,
	requiredStateKeys []string,
	preAppendCheck func() error,
	preFinalValidator func(*session.AppendEventContext) error,
) context.Context {
	if !requireFinalEntry && len(requiredStateKeys) == 0 &&
		preAppendCheck == nil && preFinalValidator == nil {
		return ctx
	}
	return context.WithValue(ctx, steerPersistPolicyKey{}, steerPersistPolicy{
		requireFinalEntry: requireFinalEntry,
		requiredStateKeys: append([]string(nil), requiredStateKeys...),
		preAppendCheck:    preAppendCheck,
		preFinalValidator: preFinalValidator,
	})
}

func steerPersistPolicyFromContext(ctx context.Context) steerPersistPolicy {
	if ctx == nil {
		return steerPersistPolicy{}
	}
	p, _ := ctx.Value(steerPersistPolicyKey{}).(steerPersistPolicy)
	return p
}

// appendEventWithSteerProbe invokes SessionService.AppendEvent. Under active
// steering (B1), once AppendEvent has been called, any failure or timeout is
// terminal (retryable=false) so the framework never invokes storage a second
// time for the same logical event. Pre-final validation rejections recorded by
// the hook probe always take precedence over outer errors or timeouts.
func (r *runner) appendEventWithSteerProbe(
	ctx context.Context,
	appendCtx context.Context,
	invocation *agent.Invocation,
	persistSession *session.Session,
	persistEvent *event.Event,
) (retryable bool, err error) {
	if !steer.Enabled(invocation) {
		err = r.sessionService.AppendEvent(appendCtx, persistSession, persistEvent)
		return err != nil, err
	}
	policy := steerPersistPolicyFromContext(ctx)
	if policy.preAppendCheck != nil {
		if checkErr := policy.preAppendCheck(); checkErr != nil {
			return false, checkErr
		}
	}
	probe := sessionhook.NewAppendAttemptProbe(persistSession, persistEvent)
	if len(policy.requiredStateKeys) > 0 {
		probe.SetRequiredStateKeys(policy.requiredStateKeys...)
	}
	if policy.preFinalValidator != nil {
		probe.SetPreFinalValidator(policy.preFinalValidator)
	}
	probedCtx := sessionhook.WithAppendAttemptProbe(appendCtx, probe)
	err = r.sessionService.AppendEvent(probedCtx, persistSession, persistEvent)
	if valErr := probe.ValidationErr(); valErr != nil {
		if err != nil && !errors.Is(err, valErr) {
			return false, errors.Join(valErr, err)
		}
		return false, valErr
	}
	if err != nil {
		return false, err
	}
	if policy.requireFinalEntry && probe.Observed() && !probe.EnteredFinal() {
		return false, fmt.Errorf("required event skipped by session hook: %s", persistEvent.ID)
	}
	return false, nil
}

// recordSteerPluginRejection marks that an active-mode OnEvent rejection
// requires a generic completion failure signal if no visible terminal error is
// emitted before the run closes. A normal event whose plugin only echoes the
// ending Run context's cancellation or deadline keeps the Run's cancel/timeout
// outcome ("incomplete") instead of reporting a synthetic plugin failure.
func recordSteerPluginRejection(
	ctx context.Context,
	loop *eventLoopContext,
	evt *event.Event,
	err error,
) {
	if loop == nil {
		return
	}
	hasEventError := evt != nil && evt.Response != nil && evt.Error != nil
	if !hasEventError && ctx != nil && isPureRunContextError(err, ctx.Err()) {
		return
	}
	loop.steerPluginRejected = true
}

func isPureRunContextError(err, runCtxErr error) bool {
	if err == nil || runCtxErr == nil {
		return false
	}
	if err == runCtxErr {
		return true
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		hasChild := false
		for _, child := range multi.Unwrap() {
			if child == nil {
				continue
			}
			hasChild = true
			if !isPureRunContextError(child, runCtxErr) {
				return false
			}
		}
		return hasChild
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		return isPureRunContextError(wrapped, runCtxErr)
	}
	return false
}
