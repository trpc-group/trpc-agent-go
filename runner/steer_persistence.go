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
			d.mu.Unlock()
			if snap == nil {
				return nil, false, nil, fmt.Errorf("plugin snapshot already released for event: %s", eventID)
			}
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
	if steerReceipt == nil || !steerReceipt.needsPersistence {
		agentEvent = r.applyEventPluginsWithLatencySpan(ctx, loop.invocation, agentEvent, traceDetails)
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

	agentEvent = r.applyEventPluginsWithLatencySpan(ctx, loop.invocation, agentEvent, traceDetails)
	if !steerReceipt.accept(agentEvent) {
		failErr := steer.Err(loop.invocation)
		if failErr == nil {
			failErr = fmt.Errorf("event rejected by plugin: %s", steerReceipt.id)
		}
		deduper.finishPlugin(steerReceipt.id, rec, nil, failErr)
		finished = true
		return nil, false
	}
	restoreToolResultRoundMarker(agentEvent, hasToolResultRoundMarker, toolResultRoundIncomplete)
	deduper.finishPlugin(steerReceipt.id, rec, agentEvent, nil)
	finished = true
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

// persistActiveFallbackEvent handles active-steering deadline fallback
// persistence using Runner's shared per-Run deduper. It enforces:
//  1. Single-flight plugin ownership & post-plugin snapshot reuse (never
//     re-entering OnEvent concurrently or persisting raw unredacted payloads on
//     plugin failure/panic).
//  2. B2/B1 persistence arbitration: retries only when the primary path was
//     NotStarted or proved HookAborted with final entry revoked; never retries
//     StorageEntered, Unknown (B1), or Panicked attempts.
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
	defer deduper.releasePluginSnapshot(originalID)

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
		routeEvent,
		parentMetadata,
		hasToolResultRoundMarker,
		toolResultRoundIncomplete,
		deduper,
	)
	if err != nil {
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
	returned := false
	var appendErr error
	if record != nil {
		defer func() {
			if !returned {
				deduper.finishPanicked(originalID, record, fmt.Errorf("event persistence callback panicked: %s", originalID))
				return
			}
			if appendErr == nil {
				deduper.finish(originalID, record, true)
			} else {
				deduper.finishTerminal(originalID, record, appendErr)
			}
		}()
	}

	appendCtx, appendSpan, appendStarted := startRunnerLatencySpan(
		ctx,
		invocation,
		runnerLatencySpanPersistEvent,
		runnerEventAttrs(evt)...,
	)
	fallbackProbe := sessionhook.NewAppendAttemptProbe(persistSession, evt)
	appendCtx = sessionhook.WithAppendAttemptProbe(appendCtx, fallbackProbe)
	appendErr = r.sessionService.AppendEvent(appendCtx, persistSession, evt)
	finishRunnerLatencySpan(appendSpan, appendStarted, appendErr)
	returned = true
	return appendErr
}

func (r *runner) resolveActiveFallbackPluginEvent(
	ctx context.Context,
	invocation *agent.Invocation,
	rawEvent *event.Event,
	originalID string,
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
	restoreFallbackEventMetadata(evt, routeEvent, parentMetadata, hasToolResultRoundMarker, toolResultRoundIncomplete)
	var fallbackReceipt steerEventReceipt
	fallbackReceipt.id = originalID
	fallbackReceipt.needsHistory = eventRequiresSessionHistory(rawEvent)
	snapshotEventExpectations(&fallbackReceipt, rawEvent)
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

// isPureDeadlineError reports whether err is a non-empty error tree whose
// leaves are exclusively context.DeadlineExceeded. Business errors,
// context.Canceled, and errors.Join trees containing any independent error
// return false so active steering never retries non-deadline rejections.
func isPureDeadlineError(err error) bool {
	if err == context.DeadlineExceeded {
		return true
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		hasChild := false
		for _, child := range multi.Unwrap() {
			if child == nil {
				continue
			}
			hasChild = true
			if !isPureDeadlineError(child) {
				return false
			}
		}
		return hasChild
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		return isPureDeadlineError(wrapped)
	}
	return false
}

type steerPersistPolicyKey struct{}

type steerPersistPolicy struct {
	requireFinalEntry bool
	requiredStateKeys []string
}

func withSteerPersistPolicy(
	ctx context.Context,
	requireFinalEntry bool,
	requiredStateKeys []string,
) context.Context {
	if !requireFinalEntry && len(requiredStateKeys) == 0 {
		return ctx
	}
	return context.WithValue(ctx, steerPersistPolicyKey{}, steerPersistPolicy{
		requireFinalEntry: requireFinalEntry,
		requiredStateKeys: append([]string(nil), requiredStateKeys...),
	})
}

func steerPersistPolicyFromContext(ctx context.Context) steerPersistPolicy {
	if ctx == nil {
		return steerPersistPolicy{}
	}
	p, _ := ctx.Value(steerPersistPolicyKey{}).(steerPersistPolicy)
	return p
}

// appendEventWithSteerProbe invokes SessionService.AppendEvent. In active
// steering mode it attaches a single-use B2 AppendAttemptProbe bound to
// (persistSession, persistEvent) so failures report retryable=true ONLY when
// the Run deadline has expired, the returned error chain is purely
// context.DeadlineExceeded, AND the public hook chain exited cleanly without
// entering final storage or re-entering on the same event (with late next()
// and same-context re-entry revoked). Any missing probe, entered final,
// re-entry, or non-deadline error degrades safely to retryable=false (B1).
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
	probe := sessionhook.NewAppendAttemptProbe(persistSession, persistEvent)
	if len(policy.requiredStateKeys) > 0 {
		probe.SetRequiredStateKeys(policy.requiredStateKeys...)
	}
	probedCtx := sessionhook.WithAppendAttemptProbe(appendCtx, probe)
	err = r.sessionService.AppendEvent(probedCtx, persistSession, persistEvent)
	if err == nil {
		if valErr := probe.ValidationErr(); valErr != nil {
			return false, valErr
		}
		if policy.requireFinalEntry && probe.Observed() && !probe.EnteredFinal() {
			return false, fmt.Errorf("required event skipped by session hook: %s", persistEvent.ID)
		}
		return false, nil
	}
	runExpired := errors.Is(ctx.Err(), context.DeadlineExceeded)
	if runExpired && isPureDeadlineError(err) && probe.TryRevokeAfterAbort() {
		return true, err
	}
	return false, err
}
