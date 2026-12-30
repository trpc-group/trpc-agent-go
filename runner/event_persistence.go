//
// Tencent is pleased to support the open source community by making trpc-agent-go
// available.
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
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/receipt"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/sessionroute"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

const deadlineToolPersistTimeout = time.Second

type pluginStage uint8

const (
	pluginInFlight pluginStage = iota + 1
	pluginDone
)

var (
	errEventAlreadyPersisted       = errors.New("event already persisted")
	errPersistenceAlreadyAttempted = errors.New("event persistence already attempted")
)

// pluginCoordRecord coordinates single-flight OnEvent plugin execution and
// post-plugin snapshot reuse between Runner's normal event loop and detached
// deadline fallback persistence for one logical event ID.
type pluginCoordRecord struct {
	stage    pluginStage
	done     chan struct{}
	snapshot *event.Event
}

func cloneEventPreservingID(evt *event.Event) *event.Event {
	if evt == nil {
		return nil
	}
	cloned := evt.Clone()
	cloned.ID = evt.ID
	cloned.Version = evt.Version
	cloned.FilterKey = evt.FilterKey
	if evt.ParentMetadata != nil {
		pm := *evt.ParentMetadata
		cloned.ParentMetadata = &pm
	}
	return cloned
}

func (d *eventPersistenceDeduper) claimPluginForRunner(
	ctx context.Context,
	logicalID string,
) (*pluginCoordRecord, bool, *event.Event, error) {
	return d.claimPlugin(ctx, logicalID, false)
}

func (d *eventPersistenceDeduper) claimPluginForFallback(
	ctx context.Context,
	logicalID string,
) (*pluginCoordRecord, bool, *event.Event, error) {
	return d.claimPlugin(ctx, logicalID, true)
}

// claimPlugin ensures OnEvent plugins execute at most once per logical event ID
// across Runner's normal event loop and deadline fallback persistence.
//
// For fallback callers (forFallback=true), an event that has already been
// persisted or attempted without an active plugin record returns immediately
// so fallback never re-runs OnEvent. For Runner callers (forFallback=false),
// an active/cached snapshot is reused (including snapshots retained after an
// earlier agent sub-deadline fallback); if a logical event has already been
// persisted (or fallback-attempted) and its plugin record was already consumed
// and deleted, redelivery is suppressed without re-running OnEvent or exposing
// unhooked raw content, while normal-loop persistence failures remain retryable.
func (d *eventPersistenceDeduper) claimPlugin(
	ctx context.Context,
	logicalID string,
	forFallback bool,
) (rec *pluginCoordRecord, owner bool, snapshot *event.Event, err error) {
	if d == nil || logicalID == "" {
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
		existing, ok := d.plugins[logicalID]
		if ok {
			if existing.stage == pluginDone {
				snap := cloneEventPreservingID(existing.snapshot)
				persisted := d.isPersistedLocked(logicalID)
				d.mu.Unlock()
				if persisted {
					return nil, false, snap, errEventAlreadyPersisted
				}
				if snap == nil {
					if forFallback {
						return nil, false, nil, errPersistenceAlreadyAttempted
					}
					return nil, false, nil, nil
				}
				return nil, false, snap, nil
			}
			done := existing.done
			d.mu.Unlock()
			select {
			case <-done:
			case <-ctx.Done():
				return nil, false, nil, ctx.Err()
			}
			continue
		}
		if d.isPersistedLocked(logicalID) {
			d.mu.Unlock()
			return nil, false, nil, errEventAlreadyPersisted
		}
		if forFallback {
			if d.attempted[logicalID] {
				d.mu.Unlock()
				return nil, false, nil, errPersistenceAlreadyAttempted
			}
		} else if d.fallbackAttempted[logicalID] {
			d.mu.Unlock()
			return nil, false, nil, errPersistenceAlreadyAttempted
		}
		rec = &pluginCoordRecord{
			stage: pluginInFlight,
			done:  make(chan struct{}),
		}
		d.plugins[logicalID] = rec
		d.mu.Unlock()
		return rec, true, nil, nil
	}
}

func (d *eventPersistenceDeduper) finishPlugin(
	logicalID string,
	rec *pluginCoordRecord,
	snapshot *event.Event,
) {
	if d == nil || rec == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.plugins[logicalID] != rec || rec.stage != pluginInFlight {
		return
	}
	rec.stage = pluginDone
	rec.snapshot = cloneEventPreservingID(snapshot)
	close(rec.done)
}

func (d *eventPersistenceDeduper) updatePluginSnapshot(
	logicalID string,
	snapshot *event.Event,
) {
	if d == nil || logicalID == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if rec := d.plugins[logicalID]; rec != nil && rec.stage == pluginDone {
		rec.snapshot = cloneEventPreservingID(snapshot)
	}
}

func (d *eventPersistenceDeduper) deletePluginRecord(logicalID string) {
	if d == nil || logicalID == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.plugins, logicalID)
}

// finishRunnerPluginRecord deletes the plugin coordination entry for logicalID
// after Runner finishes handling the event. When Runner did not perform a fresh
// write because fallback already persisted or attempted this event, it returns
// the latest cached snapshot (including any in-place AppendEventHook edits) so
// clients observe the exact event content stored in Session.
func (d *eventPersistenceDeduper) finishRunnerPluginRecord(
	logicalID string,
	current *event.Event,
	preferCachedSnapshot bool,
) *event.Event {
	if d == nil || logicalID == "" {
		return current
	}
	d.mu.Lock()
	rec := d.plugins[logicalID]
	delete(d.plugins, logicalID)
	var snap *event.Event
	if preferCachedSnapshot &&
		rec != nil &&
		rec.stage == pluginDone &&
		rec.snapshot != nil &&
		(d.isPersistedLocked(logicalID) || d.fallbackAttempted[logicalID]) {
		snap = cloneEventPreservingID(rec.snapshot)
	}
	d.mu.Unlock()
	if snap != nil {
		return snap
	}
	return current
}

func (d *eventPersistenceDeduper) isPersistedLocked(eventID string) bool {
	if d.records == nil {
		return false
	}
	rec, ok := d.records[eventID]
	return ok && rec == nil
}

func (d *eventPersistenceDeduper) isPersisted(eventID string) bool {
	if d == nil || eventID == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.isPersistedLocked(eventID)
}

func (d *eventPersistenceDeduper) isFallbackAttempted(eventID string) bool {
	if d == nil || eventID == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.fallbackAttempted[eventID]
}

func (d *eventPersistenceDeduper) markAttempted(eventID string) {
	if d == nil || eventID == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.attempted == nil {
		d.attempted = make(map[string]bool)
	}
	d.attempted[eventID] = true
}

// waitIfAttempted waits for any in-flight AppendEvent for logicalID to settle
// and reports whether storage was already persisted or attempted, allowing
// deadline fallback to return early without running OnEvent or AppendEvent
// a second time (for example, when AgentTool already persisted via appender).
func (d *eventPersistenceDeduper) waitIfAttempted(
	ctx context.Context,
	logicalID string,
) (alreadyPersisted bool, err error) {
	if d == nil || logicalID == "" {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		d.mu.Lock()
		existing, ok := d.records[logicalID]
		if ok {
			if existing == nil {
				d.mu.Unlock()
				return true, nil
			}
			if existing.done == nil {
				existing.done = make(chan struct{})
			}
			done := existing.done
			d.mu.Unlock()
			select {
			case <-done:
			case <-ctx.Done():
				return false, ctx.Err()
			}
			continue
		}
		if d.attempted[logicalID] {
			d.mu.Unlock()
			return false, errPersistenceAlreadyAttempted
		}
		d.mu.Unlock()
		return false, nil
	}
}

// startFallback acquires exclusive permission for a detached deadline fallback
// to execute the first SessionService.AppendEvent call for logicalID. If the
// normal loop already started AppendEvent (whether it succeeded or failed),
// startFallback waits for any in-flight call to complete and then declines a
// second AppendEvent invocation (at-most-once fallback contract).
func (d *eventPersistenceDeduper) startFallback(
	ctx context.Context,
	logicalID string,
) (record *eventPersistenceRecord, proceed bool, alreadyPersisted bool, err error) {
	if d == nil || logicalID == "" {
		return nil, true, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		d.mu.Lock()
		if d.records == nil {
			d.records = make(map[string]*eventPersistenceRecord)
		}
		if d.attempted == nil {
			d.attempted = make(map[string]bool)
		}
		if d.fallbackAttempted == nil {
			d.fallbackAttempted = make(map[string]bool)
		}
		existing, ok := d.records[logicalID]
		if ok {
			if existing == nil {
				d.mu.Unlock()
				return nil, false, true, nil
			}
			if existing.done == nil {
				existing.done = make(chan struct{})
			}
			done := existing.done
			d.mu.Unlock()
			select {
			case <-done:
			case <-ctx.Done():
				return nil, false, false, ctx.Err()
			}
			continue
		}
		if d.attempted[logicalID] {
			d.mu.Unlock()
			return nil, false, false, errPersistenceAlreadyAttempted
		}
		if err := ctx.Err(); err != nil {
			d.mu.Unlock()
			return nil, false, false, err
		}
		record = &eventPersistenceRecord{}
		d.records[logicalID] = record
		d.attempted[logicalID] = true
		d.fallbackAttempted[logicalID] = true
		d.mu.Unlock()
		return record, true, false, nil
	}
}

func (r *runner) attachSessionAppenderWithDeduper(
	invocation *agent.Invocation,
	defaultSession *session.Session,
	deduper *eventPersistenceDeduper,
) {
	appender.AttachWithPlugins(invocation, func(ctx context.Context, e *event.Event) (appendErr error) {
		if e == nil {
			return nil
		}
		logicalID, hasDedupe := appender.DedupeKey(ctx)
		if !hasDedupe {
			return r.appendViaSessionAppender(ctx, invocation, defaultSession, e, deduper)
		}
		pluginInv := invocation
		if callerInv := appender.Invocation(ctx); callerInv != nil {
			pluginInv = callerInv
		}
		return r.persistDeadlineFallbackEvent(
			ctx,
			invocation,
			pluginInv,
			defaultSession,
			e,
			logicalID,
			deduper,
		)
	})
}

func (r *runner) appendViaSessionAppender(
	ctx context.Context,
	invocation *agent.Invocation,
	defaultSession *session.Session,
	e *event.Event,
	deduper *eventPersistenceDeduper,
) (err error) {
	// Capture the original event ID before AppendEvent hooks can mutate e.ID
	// in place so deduper.finish always settles the exact key that started.
	eventID := e.ID
	if deduper != nil && eventID != "" {
		record, proceed := deduper.start(ctx, eventID)
		if !proceed {
			if deduper.isPersisted(eventID) {
				return nil
			}
			if deduper.isFallbackAttempted(eventID) {
				return errPersistenceAlreadyAttempted
			}
			return ctx.Err()
		}
		deduper.markAttempted(eventID)
		if record != nil {
			defer func() {
				deduper.finish(eventID, record, err == nil)
			}()
		}
	}
	persistSession, ok := sessionroute.RouteEvent(invocation, e)
	if !ok || persistSession == nil {
		persistSession = defaultSession
	}
	appendCtx, appendSpan, appendStarted := startRunnerLatencySpan(
		ctx,
		invocation,
		runnerLatencySpanPersistEvent,
		runnerEventAttrs(e)...,
	)
	err = r.sessionService.AppendEvent(appendCtx, persistSession, e)
	finishRunnerLatencySpan(appendSpan, appendStarted, err)
	return err
}

type fallbackEventMetadata struct {
	routeEvent                *event.Event
	parentMetadata            *event.ParentInvocationMetadata
	hasToolResultRoundMarker  bool
	toolResultRoundIncomplete bool
}

func snapshotFallbackEventMetadata(evt *event.Event) fallbackEventMetadata {
	meta := fallbackEventMetadata{
		routeEvent:                sessionroute.SnapshotEventIdentity(evt),
		hasToolResultRoundMarker:  toolresultround.HasMarker(evt),
		toolResultRoundIncomplete: toolresultround.IsIncomplete(evt),
	}
	if evt != nil && evt.ParentMetadata != nil {
		pm := *evt.ParentMetadata
		meta.parentMetadata = &pm
	}
	return meta
}

func (r *runner) persistDeadlineFallbackEvent(
	ctx context.Context,
	invocation *agent.Invocation,
	pluginInvocation *agent.Invocation,
	defaultSession *session.Session,
	rawEvent *event.Event,
	logicalID string,
	deduper *eventPersistenceDeduper,
) error {
	if alreadyPersisted, err := deduper.waitIfAttempted(ctx, logicalID); alreadyPersisted {
		return nil
	} else if err != nil {
		return err
	}

	meta := snapshotFallbackEventMetadata(rawEvent)
	if pluginInvocation == nil {
		pluginInvocation = invocation
	}

	rec, owner, cachedSnap, err := deduper.claimPluginForFallback(ctx, logicalID)
	if errors.Is(err, errEventAlreadyPersisted) {
		return nil
	}
	if err != nil {
		return err
	}

	var processed *event.Event
	if owner {
		finished := false
		defer func() {
			if !finished {
				deduper.finishPlugin(logicalID, rec, nil)
			}
		}()
		processed = r.applyEventPlugins(ctx, pluginInvocation, rawEvent)
		restoreFallbackRoutingMetadata(processed, meta)
		deduper.finishPlugin(logicalID, rec, processed)
		finished = true
	} else {
		processed = cachedSnap
		restoreFallbackRoutingMetadata(processed, meta)
	}
	if processed == nil {
		return nil
	}

	// Allocate a fresh bounded WithoutCancel budget for the actual storage write
	// after OnEvent completes so a slow plugin exhausting ctx's budget cannot
	// cause AppendEvent to fail with an expired context and poison
	// fallbackAttempted.
	persistCtx, cancelPersist := context.WithTimeout(
		context.WithoutCancel(ctx),
		deadlineToolPersistTimeout,
	)
	defer cancelPersist()

	persistRec, proceed, alreadyPersisted, err := deduper.startFallback(persistCtx, logicalID)
	if alreadyPersisted {
		return nil
	}
	if err != nil {
		return err
	}
	if !proceed {
		return nil
	}

	// Keep the post-plugin snapshot in deduper until Runner's normal event loop
	// consumes this event (or the Run ends and GC reclaims deduper) so that if
	// an agent sub-deadline fired before an outer still-live Run consumed the
	// event, Runner still forwards the redacted/transformed snapshot to clients.
	persisted := false
	defer func() {
		deduper.finish(logicalID, persistRec, persisted)
	}()

	persistSession, ok := sessionroute.RouteEvent(invocation, meta.routeEvent)
	if !ok || persistSession == nil {
		persistSession = defaultSession
	}
	appendCtx, appendSpan, appendStarted := startRunnerLatencySpan(
		persistCtx,
		invocation,
		runnerLatencySpanPersistEvent,
		runnerEventAttrs(processed)...,
	)
	appendErr := r.sessionService.AppendEvent(appendCtx, persistSession, processed)
	finishRunnerLatencySpan(appendSpan, appendStarted, appendErr)
	// Refresh the cached post-plugin snapshot with any in-place AppendEventHook
	// mutations before deduper.finish unblocks Runner's normal loop so clients
	// observe the same event content stored in Session.
	deduper.updatePluginSnapshot(logicalID, processed)
	if appendErr != nil {
		return appendErr
	}
	persisted = true
	return nil
}

func restoreFallbackRoutingMetadata(
	dst *event.Event,
	meta fallbackEventMetadata,
) {
	if dst == nil {
		return
	}
	if meta.routeEvent != nil {
		dst.RequestID = meta.routeEvent.RequestID
		dst.InvocationID = meta.routeEvent.InvocationID
		dst.ParentInvocationID = meta.routeEvent.ParentInvocationID
		dst.Branch = meta.routeEvent.Branch
		dst.FilterKey = meta.routeEvent.FilterKey
	}
	if meta.parentMetadata != nil {
		pm := *meta.parentMetadata
		dst.ParentMetadata = &pm
	}
	if meta.hasToolResultRoundMarker {
		toolresultround.Mark(dst, meta.toolResultRoundIncomplete)
	}
}

func claimEventReceipt(
	invocation *agent.Invocation,
	evt *event.Event,
) (string, func(*error)) {
	originalID := evt.ID
	if !evt.RequiresCompletion || originalID == "" {
		return originalID, func(*error) {}
	}
	receipt.Claim(invocation, originalID)
	return originalID, func(errp *error) {
		var ackErr error
		if errp != nil {
			ackErr = *errp
		}
		receipt.Acknowledge(invocation, originalID, ackErr)
	}
}

func shouldHandOffToolResultAtDeadline(
	ctx context.Context,
	invocation *agent.Invocation,
	origRequiresCompletion bool,
	origIsToolResult bool,
) bool {
	return errors.Is(ctx.Err(), context.DeadlineExceeded) &&
		origRequiresCompletion &&
		origIsToolResult &&
		receipt.IsAttached(invocation)
}

// handleToolResultDeadlineHandoff settles the receipt with ctx.Err() (never
// nil) and coordinates bounded WithoutCancel persistence through the shared
// deduper. If Flow's deadline fallback already persisted or claimed the write,
// this is a no-op; if a slow OnEvent plugin outlived Flow's fallback wait
// budget, Runner completes the single bounded write before returning ctx.Err().
func (r *runner) handleToolResultDeadlineHandoff(
	ctx context.Context,
	loop *eventLoopContext,
	persistSession *session.Session,
	agentEvent *event.Event,
	originalID string,
	meta fallbackEventMetadata,
) error {
	deadlineErr := ctx.Err()
	receipt.Acknowledge(loop.invocation, originalID, deadlineErr)
	restoreFallbackRoutingMetadata(agentEvent, meta)
	agentEvent = errorEventWithContent(agentEvent)
	if persistSession == nil && loop != nil {
		persistSession = loop.sess
	}
	if r.sessionService == nil || persistSession == nil || !r.shouldPersistEvent(agentEvent) {
		return deadlineErr
	}
	deduper := loop.persistenceDeduper()
	persistCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		deadlineToolPersistTimeout,
	)
	defer cancel()
	persistRec, proceed, alreadyPersisted, err := deduper.startFallback(persistCtx, originalID)
	if alreadyPersisted || err != nil || !proceed {
		deduper.deletePluginRecord(originalID)
		return deadlineErr
	}
	persisted := false
	defer func() {
		deduper.finish(originalID, persistRec, persisted)
		deduper.deletePluginRecord(originalID)
	}()
	appendCtx, appendSpan, appendStarted := startRunnerLatencySpan(
		persistCtx,
		loop.invocation,
		runnerLatencySpanPersistEvent,
		runnerEventAttrs(agentEvent)...,
	)
	appendErr := r.sessionService.AppendEvent(appendCtx, persistSession, agentEvent)
	finishRunnerLatencySpan(appendSpan, appendStarted, appendErr)
	if appendErr != nil {
		log.ErrorfContext(
			persistCtx,
			"Failed to persist handed-off tool result at deadline: %v",
			appendErr,
		)
		return deadlineErr
	}
	persisted = true
	return deadlineErr
}

func notifyEventCompletion(
	ctx context.Context,
	invocation *agent.Invocation,
	originalID string,
	origRequiresCompletion bool,
	evt *event.Event,
) {
	requiresCompletion := origRequiresCompletion || (evt != nil && evt.RequiresCompletion)
	if !requiresCompletion {
		return
	}
	receipt.Acknowledge(invocation, originalID, nil)
	if originalID != "" {
		invocation.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(originalID))
	}
	if evt != nil && evt.ID != "" && evt.ID != originalID {
		invocation.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(evt.ID))
	}
}
