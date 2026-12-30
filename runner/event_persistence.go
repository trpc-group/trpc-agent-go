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
	"runtime/debug"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/appender"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/sessionroute"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

const deadlineToolPersistTimeout = time.Second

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

func isPersistableToolResultEvent(evt *event.Event) bool {
	if evt == nil || !evt.IsToolResultResponse() {
		return false
	}
	return evt.Response == nil || !evt.Response.IsPartial
}

func toolResultDedupeKey(originalID string, isToolResult bool) string {
	if !isToolResult {
		return ""
	}
	return originalID
}

func (d *eventPersistenceDeduper) isPersisted(eventID string) bool {
	if d == nil || eventID == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.records == nil {
		return false
	}
	rec, ok := d.records[eventID]
	return ok && rec == nil
}

func (r *runner) attachSessionAppenderWithDeduper(
	invocation *agent.Invocation,
	defaultSession *session.Session,
	deduper *eventPersistenceDeduper,
) {
	appender.Attach(invocation, func(ctx context.Context, e *event.Event) error {
		if e == nil {
			return nil
		}
		// Prefer the pre-plugin logical dedupe key when propagated by Flow
		// deadline fallback; otherwise capture e.ID before AppendEvent hooks
		// can mutate it in place so deduper.finish settles the started key.
		eventID := appender.DedupeKey(ctx)
		if eventID == "" {
			eventID = e.ID
		}
		persisted := false
		if deduper != nil && eventID != "" {
			record, proceed := deduper.start(ctx, eventID)
			if !proceed {
				if deduper.isPersisted(eventID) {
					return nil
				}
				return ctx.Err()
			}
			if record != nil {
				defer func() {
					deduper.finish(eventID, record, persisted)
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
		err := r.sessionService.AppendEvent(appendCtx, persistSession, e)
		finishRunnerLatencySpan(appendSpan, appendStarted, err)
		persisted = err == nil
		return err
	})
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
	if originalID != "" {
		invocation.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(originalID))
	}
	if evt != nil && evt.ID != "" && evt.ID != originalID {
		invocation.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(evt.ID))
	}
}

// handlePrePluginToolResultState handles two pre-plugin fast paths for a
// persistable tool result entering processSingleAgentEvent:
//  1. Duplicate redelivery of a logical event already persisted in this Run
//     (notify completion and suppress duplicate OnEvent/Append/forwarding).
//  2. Already-expired deadline before OnEvent starts, routing through the
//     bounded-budget deadline drain path so context-aware redaction plugins
//     receive a live context instead of failing open with raw content.
func (r *runner) handlePrePluginToolResultState(
	ctx context.Context,
	loop *eventLoopContext,
	agentEvent *event.Event,
	originalID string,
	origRequiresCompletion bool,
	origIsToolResult bool,
) (bool, error) {
	if !origIsToolResult {
		return false, nil
	}
	if loop.persistenceDeduper().isPersisted(originalID) {
		notifyEventCompletion(
			ctx,
			loop.invocation,
			originalID,
			origRequiresCompletion,
			agentEvent,
		)
		return true, nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		r.persistDrainedToolResultAfterDeadline(ctx, loop, agentEvent)
		return true, ctx.Err()
	}
	return false, nil
}

// persistInFlightToolResultIfDeadline finishes persisting a tool result whose
// Run context hit context.DeadlineExceeded while OnEvent was executing.
func (r *runner) persistInFlightToolResultIfDeadline(
	ctx context.Context,
	loop *eventLoopContext,
	persistSession *session.Session,
	originalID string,
	origIsToolResult bool,
	agentEvent *event.Event,
	meta fallbackEventMetadata,
) bool {
	if !origIsToolResult || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return false
	}
	r.persistToolResultAfterDeadline(
		ctx,
		loop,
		persistSession,
		originalID,
		agentEvent,
		meta,
	)
	return true
}

// persistToolResultAfterDeadline completes persistence for a tool-result event
// already owned by Runner's event loop when the Run context hits
// context.DeadlineExceeded during OnEvent processing.
func (r *runner) persistToolResultAfterDeadline(
	ctx context.Context,
	loop *eventLoopContext,
	persistSession *session.Session,
	dedupeKey string,
	agentEvent *event.Event,
	meta fallbackEventMetadata,
) {
	if loop == nil || agentEvent == nil {
		return
	}
	restoreFallbackRoutingMetadata(agentEvent, meta)
	agentEvent = errorEventWithContent(agentEvent)
	persistCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		deadlineToolPersistTimeout,
	)
	defer cancel()
	r.handleEventPersistenceOnceWithKey(
		persistCtx,
		loop.invocation,
		loop.sess,
		persistSession,
		dedupeKey,
		agentEvent,
		loop.persistenceDeduper(),
	)
}

// safeDrainToolResultsAfterDeadline guards drainToolResultsAfterDeadline
// against panics from session services or hooks so runEventLoop's defer always
// completes cleanup and closes processedEventCh.
func (r *runner) safeDrainToolResultsAfterDeadline(
	ctx context.Context,
	loop *eventLoopContext,
) {
	defer func() {
		if rr := recover(); rr != nil {
			log.Errorf(
				log.PanicPrefix+" panic draining tool results after deadline: %v\n%s",
				rr,
				string(debug.Stack()),
			)
		}
	}()
	r.drainToolResultsAfterDeadline(ctx, loop)
}

// drainToolResultsAfterDeadline drains any tool-result events already buffered
// in loop.agentEventCh when runEventLoop exits on context.DeadlineExceeded (for
// example, while a slow client stalled processedEventCh) and persists each once
// synchronously on Runner's single event-loop goroutine using bounded
// WithoutCancel contexts.
func (r *runner) drainToolResultsAfterDeadline(
	ctx context.Context,
	loop *eventLoopContext,
) {
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) ||
		loop == nil ||
		loop.agentEventCh == nil {
		return
	}
	for {
		select {
		case agentEvent, ok := <-loop.agentEventCh:
			if !ok {
				return
			}
			if !isPersistableToolResultEvent(agentEvent) {
				continue
			}
			r.safePersistDrainedToolResultAfterDeadline(ctx, loop, agentEvent)
		default:
			return
		}
	}
}

func (r *runner) safePersistDrainedToolResultAfterDeadline(
	ctx context.Context,
	loop *eventLoopContext,
	agentEvent *event.Event,
) {
	defer func() {
		if rr := recover(); rr != nil {
			log.Errorf(
				log.PanicPrefix+" panic persisting drained tool result after deadline: %v\n%s",
				rr,
				string(debug.Stack()),
			)
		}
	}()
	r.persistDrainedToolResultAfterDeadline(ctx, loop, agentEvent)
}

func (r *runner) persistDrainedToolResultAfterDeadline(
	ctx context.Context,
	loop *eventLoopContext,
	agentEvent *event.Event,
) {
	originalID := agentEvent.ID
	if loop.persistenceDeduper().isPersisted(originalID) {
		return
	}
	meta := snapshotFallbackEventMetadata(agentEvent)
	persistSession, _ := sessionroute.RouteEvent(loop.invocation, meta.routeEvent)
	pluginCtx, cancelPlugin := context.WithTimeout(
		context.WithoutCancel(ctx),
		deadlineToolPersistTimeout,
	)
	defer cancelPlugin()
	processed := r.applyEventPlugins(pluginCtx, loop.invocation, agentEvent)
	r.persistToolResultAfterDeadline(
		ctx,
		loop,
		persistSession,
		originalID,
		processed,
		meta,
	)
}
