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

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/receipt"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/sessionroute"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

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

// claimPlugin ensures OnEvent plugins execute at most once per logical event ID
// across Runner's normal event loop and deadline fallback persistence. When a
// post-plugin snapshot is still retained for an already-persisted event (for
// example, when an agent sub-deadline persisted the fallback before Runner
// consumed the queued event), claimPlugin returns both that snapshot and
// errEventAlreadyPersisted so Runner forwards the redacted/transformed event
// to clients while fallback callers return immediately without re-writing.
func (d *eventPersistenceDeduper) claimPlugin(
	ctx context.Context,
	logicalID string,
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
					return nil, false, nil, errPersistenceAlreadyAttempted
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

func (d *eventPersistenceDeduper) releasePluginSnapshot(logicalID string) {
	if d == nil || logicalID == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if rec := d.plugins[logicalID]; rec != nil {
		rec.snapshot = nil
	}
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
		record = &eventPersistenceRecord{}
		d.records[logicalID] = record
		d.attempted[logicalID] = true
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
		return r.persistDeadlineFallbackEvent(ctx, invocation, defaultSession, e, logicalID, deduper)
	})
}

func (r *runner) appendViaSessionAppender(
	ctx context.Context,
	invocation *agent.Invocation,
	defaultSession *session.Session,
	e *event.Event,
	deduper *eventPersistenceDeduper,
) (err error) {
	if deduper != nil && e.ID != "" {
		record, proceed := deduper.start(ctx, e.ID)
		if !proceed {
			if deduper.isPersisted(e.ID) {
				return nil
			}
			return ctx.Err()
		}
		deduper.markAttempted(e.ID)
		if record != nil {
			defer func() {
				deduper.finish(e.ID, record, err == nil)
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

func (r *runner) persistDeadlineFallbackEvent(
	ctx context.Context,
	invocation *agent.Invocation,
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

	routeEvent := sessionroute.SnapshotEventIdentity(rawEvent)
	hasToolResultRoundMarker := toolresultround.HasMarker(rawEvent)
	toolResultRoundIncomplete := toolresultround.IsIncomplete(rawEvent)
	var parentMetadata *event.ParentInvocationMetadata
	if rawEvent.ParentMetadata != nil {
		pm := *rawEvent.ParentMetadata
		parentMetadata = &pm
	}

	rec, owner, cachedSnap, err := deduper.claimPlugin(ctx, logicalID)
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
		processed = r.applyEventPlugins(ctx, invocation, rawEvent)
		restoreFallbackRoutingMetadata(
			processed,
			routeEvent,
			parentMetadata,
			hasToolResultRoundMarker,
			toolResultRoundIncomplete,
		)
		deduper.finishPlugin(logicalID, rec, processed)
		finished = true
	} else {
		processed = cachedSnap
		restoreFallbackRoutingMetadata(
			processed,
			routeEvent,
			parentMetadata,
			hasToolResultRoundMarker,
			toolResultRoundIncomplete,
		)
	}
	if processed == nil {
		return nil
	}

	persistRec, proceed, alreadyPersisted, err := deduper.startFallback(ctx, logicalID)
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

	persistSession, ok := sessionroute.RouteEvent(invocation, routeEvent)
	if !ok || persistSession == nil {
		persistSession = defaultSession
	}
	appendCtx, appendSpan, appendStarted := startRunnerLatencySpan(
		ctx,
		invocation,
		runnerLatencySpanPersistEvent,
		runnerEventAttrs(processed)...,
	)
	appendErr := r.sessionService.AppendEvent(appendCtx, persistSession, processed)
	finishRunnerLatencySpan(appendSpan, appendStarted, appendErr)
	if appendErr != nil {
		return appendErr
	}
	persisted = true
	return nil
}

func restoreFallbackRoutingMetadata(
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
	if parentMetadata != nil {
		pm := *parentMetadata
		dst.ParentMetadata = &pm
	}
	if hasToolResultRoundMarker {
		toolresultround.Mark(dst, toolResultRoundIncomplete)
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
