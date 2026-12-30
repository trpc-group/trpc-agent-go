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
	"trpc.group/trpc-go/trpc-agent-go/internal/state/sessionroute"
	"trpc.group/trpc-go/trpc-agent-go/internal/state/toolresultround"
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

func claimPendingToolResult(
	invocation *agent.Invocation,
	eventID string,
	isToolResult bool,
) {
	if !isToolResult {
		return
	}
	appender.ClaimPendingToolResult(invocation, eventID)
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
	appender.Attach(invocation, func(ctx context.Context, e *event.Event) (err error) {
		if e == nil {
			return nil
		}
		// Capture the original event ID before AppendEvent hooks can mutate
		// e.ID in place so deduper.finish always settles the key that started.
		eventID := e.ID
		appender.ClaimPendingToolResult(invocation, eventID)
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

// persistToolResultAfterDeadline completes persistence for a tool-result event
// already owned by Runner's event loop when the Run context hits
// context.DeadlineExceeded during OnEvent processing.
func (r *runner) persistToolResultAfterDeadline(
	ctx context.Context,
	loop *eventLoopContext,
	persistSession *session.Session,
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
	r.handleEventPersistenceOnce(
		persistCtx,
		loop.invocation,
		loop.sess,
		persistSession,
		agentEvent,
		loop.persistenceDeduper(),
	)
}

// drainToolResultsAfterDeadline drains any tool-result events already buffered
// in loop.agentEventCh or stranded in upstream channel wrappers when
// runEventLoop exits on context.DeadlineExceeded (for example, while a slow
// client stalled processedEventCh) and persists each once synchronously on
// Runner's single event-loop goroutine using bounded WithoutCancel contexts.
func (r *runner) drainToolResultsAfterDeadline(
	ctx context.Context,
	loop *eventLoopContext,
) {
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) || loop == nil {
		return
	}
	if loop.agentEventCh != nil {
		r.drainAgentEventChannelAfterDeadline(ctx, loop)
	}
	for _, pending := range appender.DrainPendingToolResults(loop.invocation) {
		if !isPersistableToolResultEvent(pending.Event) {
			continue
		}
		if loop.persistenceDeduper().isPersisted(pending.EventID) {
			continue
		}
		pluginInv := pending.Invocation
		if pluginInv == nil {
			pluginInv = loop.invocation
		}
		if isEventCompletionNotified(ctx, pluginInv, pending.EventID) {
			continue
		}
		r.persistDrainedToolResultAfterDeadline(
			ctx,
			loop,
			pluginInv,
			pending.Event,
		)
	}
}

func (r *runner) drainAgentEventChannelAfterDeadline(
	ctx context.Context,
	loop *eventLoopContext,
) {
	for {
		select {
		case agentEvent, ok := <-loop.agentEventCh:
			if !ok {
				return
			}
			if !isPersistableToolResultEvent(agentEvent) {
				continue
			}
			appender.ClaimPendingToolResult(loop.invocation, agentEvent.ID)
			r.persistDrainedToolResultAfterDeadline(
				ctx,
				loop,
				loop.invocation,
				agentEvent,
			)
		default:
			return
		}
	}
}

func isEventCompletionNotified(
	ctx context.Context,
	inv *agent.Invocation,
	eventID string,
) bool {
	if inv == nil || eventID == "" {
		return false
	}
	ch := inv.AddNoticeChannel(ctx, agent.GetAppendEventNoticeKey(eventID))
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (r *runner) persistDrainedToolResultAfterDeadline(
	ctx context.Context,
	loop *eventLoopContext,
	pluginInv *agent.Invocation,
	agentEvent *event.Event,
) {
	meta := snapshotFallbackEventMetadata(agentEvent)
	persistSession, _ := sessionroute.RouteEvent(loop.invocation, meta.routeEvent)
	pluginCtx, cancelPlugin := context.WithTimeout(
		context.WithoutCancel(ctx),
		deadlineToolPersistTimeout,
	)
	defer cancelPlugin()
	processed := r.applyEventPlugins(pluginCtx, pluginInv, agentEvent)
	r.persistToolResultAfterDeadline(ctx, loop, persistSession, processed, meta)
}
