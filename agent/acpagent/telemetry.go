//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acpagent

import (
	"context"
	"fmt"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/trace"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	itelemetry "trpc.group/trpc-go/trpc-agent-go/internal/telemetry"
	itrace "trpc.group/trpc-go/trpc-agent-go/internal/trace"
	"trpc.group/trpc-go/trpc-agent-go/model"
	semconvtrace "trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/trace"
)

type acpInvokeTelemetry struct {
	ctx         context.Context
	span        sdktrace.Span
	startedSpan bool
	tracker     *itelemetry.InvokeAgentTracker

	mu                sync.Mutex
	finished          bool
	terminal          bool
	fullRespEvent     *event.Event
	responseErrorType string
	tokenUsage        itelemetry.TokenUsage

	finishOnce sync.Once
}

func newACPInvokeTelemetry(
	ctx context.Context,
	invocation *agent.Invocation,
	description string,
) (context.Context, *acpInvokeTelemetry) {
	stream := resolveACPAgentStream(invocation)
	ctx, span, startedSpan := itrace.StartSpan(
		ctx,
		invocation,
		fmt.Sprintf(
			"%s %s",
			itelemetry.OperationInvokeAgent,
			invocation.AgentName,
		),
	)
	if startedSpan {
		itelemetry.TraceBeforeInvokeAgent(
			span,
			invocation,
			description,
			"",
			&model.GenerationConfig{Stream: stream},
		)
	}
	var trackerErr error
	return ctx, &acpInvokeTelemetry{
		ctx:         ctx,
		span:        span,
		startedSpan: startedSpan,
		tracker: itelemetry.NewInvokeAgentTracker(
			ctx,
			invocation,
			stream,
			&trackerErr,
		),
	}
}

func resolveACPAgentStream(invocation *agent.Invocation) bool {
	if invocation != nil && invocation.RunOptions.Stream != nil {
		return *invocation.RunOptions.Stream
	}
	return true
}

func (t *acpInvokeTelemetry) observe(evt *event.Event) {
	if t == nil || evt == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.finished || t.terminal {
		return
	}
	if evt.Response != nil {
		t.tracker.TrackResponse(evt.Response)
		if evt.Response.Error != nil {
			t.responseErrorType = itelemetry.FormatResponseErrorLabel(
				evt.Response.Error,
				model.ErrorTypeRunError,
			)
		}
		if evt.Response.IsFinalResponse() {
			t.terminal = true
			t.fullRespEvent = evt
			if evt.Response.Usage != nil {
				t.tokenUsage.PromptTokens += evt.Response.Usage.PromptTokens
				t.tokenUsage.CompletionTokens += evt.Response.Usage.CompletionTokens
				t.tokenUsage.TotalTokens += evt.Response.Usage.TotalTokens
			}
		}
	}
	if evt.Error != nil {
		t.responseErrorType = itelemetry.FormatResponseErrorLabel(
			evt.Error,
			model.ErrorTypeRunError,
		)
	}
}

func (t *acpInvokeTelemetry) finish(runErr error) {
	if t == nil {
		return
	}
	t.finishOnce.Do(func() {
		t.mu.Lock()
		t.finished = true
		fullRespEvent := t.fullRespEvent
		responseErrorType := t.responseErrorType
		tokenUsage := t.tokenUsage
		t.mu.Unlock()

		if fullRespEvent != nil &&
			fullRespEvent.Response != nil &&
			fullRespEvent.Response.Error == nil {
			responseErrorType = ""
		}
		if runErr != nil {
			responseErrorType = itelemetry.ToErrorType(
				runErr,
				model.ErrorTypeRunError,
			)
		} else if fullRespEvent == nil && responseErrorType == "" {
			runErr = t.ctx.Err()
			if runErr == nil {
				runErr = errPromptDeliveryIncomplete
			}
			responseErrorType = itelemetry.ToErrorType(
				runErr,
				model.ErrorTypeRunError,
			)
		}

		if t.startedSpan {
			if fullRespEvent != nil {
				itelemetry.TraceAfterInvokeAgent(
					t.span,
					fullRespEvent,
					&tokenUsage,
					t.tracker.FirstTokenTimeDuration(),
					model.ErrorTypeRunError,
				)
			}
			if responseErrorType != "" &&
				(fullRespEvent == nil ||
					fullRespEvent.Response == nil ||
					fullRespEvent.Response.Error == nil) {
				t.span.SetStatus(codes.Error, responseErrorType)
				t.span.SetAttributes(
					attribute.String(
						semconvtrace.KeyErrorType,
						responseErrorType,
					),
				)
			}
		}
		t.tracker.SetResponseErrorType(responseErrorType)
		t.tracker.RecordMetrics()()
		if t.startedSpan {
			t.span.End()
		}
	})
}
