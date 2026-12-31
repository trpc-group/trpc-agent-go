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
	"trpc.group/trpc-go/trpc-agent-go/model"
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
	if evt == nil || evt.Response == nil || evt.Response.IsPartial {
		return false
	}
	if evt.IsToolResultResponse() {
		return true
	}
	if evt.Object != model.ObjectTypeToolResponse {
		return false
	}
	for _, choice := range evt.Choices {
		if choice.Message.Role == model.RoleTool {
			return true
		}
	}
	return false
}

func toolResultDedupeKey(originalID string, isToolResult bool) string {
	if !isToolResult {
		return ""
	}
	return originalID
}

func (d *eventPersistenceDeduper) isPersisted(eventID string) bool {
	return d.isPersistedInNamespace(false, eventID)
}

func (d *eventPersistenceDeduper) isToolResultPersisted(eventID string) bool {
	return d.isPersistedInNamespace(true, eventID)
}

func (d *eventPersistenceDeduper) isPersistedInNamespace(
	isToolResult bool,
	eventID string,
) bool {
	if d == nil || eventID == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	records := d.recordsForLocked(isToolResult, false)
	if records == nil {
		return false
	}
	rec, ok := records[eventID]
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
		dedupeKey := appender.DedupeKey(ctx)
		isToolResult := dedupeKey != "" || isPersistableToolResultEvent(e)
		eventID := dedupeKey
		if eventID == "" {
			eventID = e.ID
		}
		// Strip the internal dedupe key before passing ctx to storage services
		// or user AppendEventHooks so nested Runs never inherit outer keys.
		ctx = appender.WithoutDedupeKey(ctx)
		persisted := false
		// Only allocate deduper entries for persistable events (or explicit
		// Flow fallback dedupe keys) so streaming partial chunks passed through
		// direct appenders (such as dynamicworkflow.Call) retain zero deduper
		// state while still invoking AppendEvent and its hooks unchanged.
		if dedupeKey != "" || r.shouldPersistEvent(e) {
			var (
				cancel context.CancelFunc
				record *eventPersistenceRecord
				status persistenceStartStatus
			)
			ctx, cancel, record, status = startAppenderPersistence(
				ctx, deduper, isToolResult, dedupeKey, eventID,
			)
			if cancel != nil {
				defer cancel()
			}
			switch status {
			case persistenceStartAlreadyPersisted:
				return nil
			case persistenceStartContextDone:
				return ctx.Err()
			}
			if record != nil {
				defer func() {
					deduper.finishInNamespace(isToolResult, eventID, record, persisted)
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
		persisted = err == nil
		finishRunnerLatencySpan(appendSpan, appendStarted, err)
		return err
	})
}

// startAppenderPersistence acquires deduplication ownership for an appender
// write. When a direct tool-result caller (such as AgentTool or
// dynamicworkflow, which does not carry a Flow fallback dedupe key) hits
// context.DeadlineExceeded before acquiring ownership, it retries once with a
// single bounded WithoutCancel budget so already-completed tool results still
// persist while explicit cancellations, already-persisted duplicates, and
// Flow fallback calls that already allocated a budget are preserved unchanged.
func startAppenderPersistence(
	ctx context.Context,
	deduper *eventPersistenceDeduper,
	isToolResult bool,
	dedupeKey string,
	eventID string,
) (context.Context, context.CancelFunc, *eventPersistenceRecord, persistenceStartStatus) {
	if deduper == nil || eventID == "" {
		return ctx, nil, nil, persistenceStartAcquired
	}
	record, status := deduper.startInNamespace(ctx, isToolResult, eventID)
	if status == persistenceStartContextDone &&
		isToolResult &&
		dedupeKey == "" &&
		errors.Is(ctx.Err(), context.DeadlineExceeded) {
		persistCtx, cancel := context.WithTimeout(
			context.WithoutCancel(ctx),
			deadlineToolPersistTimeout,
		)
		record, status = deduper.startInNamespace(persistCtx, isToolResult, eventID)
		return persistCtx, cancel, record, status
	}
	return ctx, nil, record, status
}

func notifyEventCompletion(
	ctx context.Context,
	invocation *agent.Invocation,
	originalID string,
	origRequiresCompletion bool,
	origIsToolResult bool,
	evt *event.Event,
) {
	if origIsToolResult {
		if !origRequiresCompletion && (evt == nil || !evt.RequiresCompletion) {
			return
		}
		noticeID := originalID
		if noticeID == "" && evt != nil {
			noticeID = evt.ID
		}
		if noticeID != "" {
			invocation.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(noticeID))
		}
		return
	}
	if evt != nil && evt.RequiresCompletion && evt.ID != "" {
		invocation.NotifyCompletion(ctx, agent.GetAppendEventNoticeKey(evt.ID))
	}
}

// applyLoopEventPlugins runs pre-plugin tool-result fast paths, executes
// OnEvent plugins, restores the tool-result round marker, and handles an
// in-flight DeadlineExceeded on a tool result. When done is true, the caller
// returns err immediately.
func (r *runner) applyLoopEventPlugins(
	ctx context.Context,
	loop *eventLoopContext,
	persistSession *session.Session,
	agentEvent *event.Event,
	originalID string,
	origRequiresCompletion bool,
	origIsToolResult bool,
	meta fallbackEventMetadata,
	traceDetails bool,
) (*event.Event, bool, error) {
	if handled, preErr := r.handlePrePluginToolResultState(
		ctx,
		loop,
		agentEvent,
		originalID,
		origRequiresCompletion,
		origIsToolResult,
	); handled {
		return nil, true, preErr
	}
	agentEvent = r.applyEventPluginsWithLatencySpan(
		ctx,
		loop.invocation,
		agentEvent,
		traceDetails,
	)
	if agentEvent == nil {
		return nil, true, nil
	}
	restoreToolResultRoundMarker(
		agentEvent,
		meta.hasToolResultRoundMarker,
		meta.toolResultRoundIncomplete,
	)
	if r.persistInFlightToolResultIfDeadline(
		ctx,
		loop,
		persistSession,
		originalID,
		origIsToolResult,
		agentEvent,
		meta,
	) {
		return nil, true, ctx.Err()
	}
	return agentEvent, false, nil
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
	if loop.persistenceDeduper().isToolResultPersisted(originalID) {
		notifyEventCompletion(
			ctx,
			loop.invocation,
			originalID,
			origRequiresCompletion,
			true,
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

// persistLoopEvent handles session persistence for a single Runner event loop
// item. For persistable tool results:
//   - If ctx hit DeadlineExceeded before persistence starts or while waiting
//     for an in-flight duplicate write, it delegates to
//     persistToolResultAfterDeadline (bounded WithoutCancel context) and stops
//     the loop with ctx.Err().
//   - If waiting reveals that another path already persisted the logical event,
//     it notifies completion and suppresses duplicate client forwarding so
//     clients never receive un-hooked copies.
func (r *runner) persistLoopEvent(
	ctx context.Context,
	loop *eventLoopContext,
	persistSession *session.Session,
	originalID string,
	origRequiresCompletion bool,
	origIsToolResult bool,
	agentEvent *event.Event,
	meta fallbackEventMetadata,
) (persisted bool, done bool, err error) {
	if r.persistInFlightToolResultIfDeadline(
		ctx,
		loop,
		persistSession,
		originalID,
		origIsToolResult,
		agentEvent,
		meta,
	) {
		return false, true, ctx.Err()
	}
	outcome := r.handleEventPersistenceOnceWithKey(
		ctx,
		loop.invocation,
		loop.sess,
		persistSession,
		origIsToolResult,
		toolResultDedupeKey(originalID, origIsToolResult),
		agentEvent,
		loop.persistenceDeduper(),
	)
	if !origIsToolResult {
		return outcome == persistenceOutcomePersisted, false, nil
	}
	switch outcome {
	case persistenceOutcomeAlreadyPersisted:
		notifyEventCompletion(
			ctx,
			loop.invocation,
			originalID,
			origRequiresCompletion,
			true,
			agentEvent,
		)
		return false, true, nil
	case persistenceOutcomeWaitCanceled:
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			r.persistToolResultAfterDeadline(
				ctx,
				loop,
				persistSession,
				originalID,
				agentEvent,
				meta,
			)
			return false, true, ctx.Err()
		}
		return false, false, nil
	default:
		return outcome == persistenceOutcomePersisted, false, nil
	}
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
		true,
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
	if loop.persistenceDeduper().isToolResultPersisted(originalID) {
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
