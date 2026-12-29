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
// across Runner's normal event loop and deadline fallback persistence.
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
		if d.isPersistedLocked(logicalID) {
			d.mu.Unlock()
			return nil, false, nil, errEventAlreadyPersisted
		}
		if d.plugins == nil {
			d.plugins = make(map[string]*pluginCoordRecord)
		}
		existing, ok := d.plugins[logicalID]
		if !ok {
			rec = &pluginCoordRecord{
				stage: pluginInFlight,
				done:  make(chan struct{}),
			}
			d.plugins[logicalID] = rec
			d.mu.Unlock()
			return rec, true, nil, nil
		}
		if existing.stage == pluginDone {
			if d.isPersistedLocked(logicalID) {
				d.mu.Unlock()
				return nil, false, nil, errEventAlreadyPersisted
			}
			snap := cloneEventPreservingID(existing.snapshot)
			d.mu.Unlock()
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
	appender.AttachWithPlugins(invocation, func(ctx context.Context, e *event.Event) error {
		if e == nil {
			return nil
		}
		logicalID, hasDedupe := appender.DedupeKey(ctx)
		if !hasDedupe {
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
			err := r.sessionService.AppendEvent(appendCtx, persistSession, e)
			finishRunnerLatencySpan(appendSpan, appendStarted, err)
			return err
		}
		return r.persistDeadlineFallbackEvent(ctx, invocation, defaultSession, e, logicalID, deduper)
	})
}

func (r *runner) persistDeadlineFallbackEvent(
	ctx context.Context,
	invocation *agent.Invocation,
	defaultSession *session.Session,
	rawEvent *event.Event,
	logicalID string,
	deduper *eventPersistenceDeduper,
) error {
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
		deduper.releasePluginSnapshot(logicalID)
		return nil
	}
	if err != nil {
		return err
	}
	if !proceed {
		return nil
	}

	persisted := false
	defer func() {
		deduper.finish(logicalID, persistRec, persisted)
		deduper.releasePluginSnapshot(logicalID)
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
) (string, func()) {
	originalID := evt.ID
	if !evt.RequiresCompletion || originalID == "" {
		return originalID, func() {}
	}
	receipt.Claim(invocation, originalID)
	return originalID, func() {
		receipt.Acknowledge(invocation, originalID, nil)
	}
}

func shouldHandOffToolResultAtDeadline(
	ctx context.Context,
	invocation *agent.Invocation,
	evt *event.Event,
) bool {
	return errors.Is(ctx.Err(), context.DeadlineExceeded) &&
		evt != nil &&
		evt.RequiresCompletion &&
		evt.IsToolResultResponse() &&
		receipt.IsAttached(invocation)
}

func notifyEventCompletion(
	ctx context.Context,
	invocation *agent.Invocation,
	originalID string,
	evt *event.Event,
) {
	if evt == nil || !evt.RequiresCompletion {
		return
	}
	receipt.Acknowledge(invocation, originalID, nil)
	if originalID != "" {
		invocation.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(originalID))
	}
	if evt.ID != "" && evt.ID != originalID {
		invocation.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(evt.ID))
	}
}
