//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package llmflow

import (
	"context"
	"reflect"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	oteltrace "go.opentelemetry.io/otel/trace"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/internal/modelrequest"
	itrace "trpc.group/trpc-go/trpc-agent-go/internal/trace"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	latencySpanFlowRun            = "llmflow.run"
	latencySpanRunOneStep         = "llmflow.run_one_step"
	latencySpanResumeTools        = "llmflow.resume_pending_tools"
	latencySpanQueuedMessages     = "llmflow.queued_messages"
	latencySpanSyncSummary        = "llmflow.sync_summary_intra_run"
	latencySpanEmitStartWait      = "llmflow.emit_start_event_wait"
	latencySpanSelectModel        = "llmflow.select_model"
	latencySpanPreprocess         = "llmflow.preprocess"
	latencySpanPreprocessStage    = "llmflow.preprocess.stage"
	latencySpanContextCheck       = "llmflow.context_compaction.check"
	latencySpanContextSummary     = "llmflow.context_compaction.create_summary"
	latencySpanContextRebuild     = "llmflow.context_compaction.rebuild"
	latencySpanResolveTools       = "llmflow.tools.resolve"
	latencySpanCallLLM            = "llmflow.call_llm"
	latencySpanBeforeModel        = "llmflow.callbacks.before_model"
	latencySpanGenerateContent    = "llmflow.model.generate_content"
	latencySpanStreamResponses    = "llmflow.model.stream_responses"
	latencySpanProcessResponse    = "llmflow.response.process"
	latencySpanAfterModel         = "llmflow.callbacks.after_model"
	latencySpanEmitResponse       = "llmflow.response.emit"
	latencySpanPostprocess        = "llmflow.postprocess"
	latencySpanPostprocessStage   = "llmflow.postprocess.stage"
	latencyDiagnosticStageCompact = "context_compaction"
	latencyDiagnosticStatusStart  = "started"
	latencyDiagnosticStatusDone   = "completed"
	latencyDiagnosticStatusSkip   = "skipped"
	latencyDiagnosticStatusError  = "error"
)

func latencyDiagnosticsEnabled(inv *agent.Invocation) bool {
	return inv != nil && inv.RunOptions.LatencyDiagnosticsEnabled
}

func startLatencySpan(
	ctx context.Context,
	inv *agent.Invocation,
	name string,
	attrs ...attribute.KeyValue,
) (context.Context, oteltrace.Span, bool) {
	if !latencyDiagnosticsEnabled(inv) {
		return ctx, nil, false
	}
	ctx, span, started := itrace.StartSpan(ctx, inv, name)
	if started && len(attrs) > 0 {
		span.SetAttributes(attrs...)
	}
	return ctx, span, started
}

func finishLatencySpan(span oteltrace.Span, started bool, err error) {
	if !started {
		return
	}
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

func latencyRequestAttrs(req *model.Request) []attribute.KeyValue {
	if req == nil {
		return nil
	}
	return []attribute.KeyValue{
		attribute.Int("llmflow.request.messages", len(req.Messages)),
		attribute.Int("llmflow.request.tools", len(req.Tools)),
		attribute.Bool("llmflow.request.stream", req.GenerationConfig.Stream),
	}
}

func latencyResponseAttrs(resp *model.Response) []attribute.KeyValue {
	if resp == nil {
		return nil
	}
	attrs := []attribute.KeyValue{
		attribute.Bool("llmflow.response.done", resp.Done),
		attribute.Bool("llmflow.response.partial", resp.IsPartial),
		attribute.Int("llmflow.response.choices", len(resp.Choices)),
	}
	if resp.Object != "" {
		attrs = append(attrs, attribute.String("llmflow.response.object", resp.Object))
	}
	if resp.Error != nil {
		attrs = append(
			attrs,
			attribute.String("llmflow.response.error_type", string(resp.Error.Type)),
		)
	}
	return attrs
}

func latencyTraceResponseDetails(resp *model.Response) bool {
	if resp == nil {
		return true
	}
	return resp.Done ||
		resp.Error != nil ||
		resp.IsToolCallResponse() ||
		resp.IsToolResultResponse()
}

func latencyInvocationAttrs(inv *agent.Invocation) []attribute.KeyValue {
	if inv == nil {
		return nil
	}
	attrs := []attribute.KeyValue{
		attribute.String("llmflow.invocation_id", inv.InvocationID),
		attribute.String("llmflow.agent", inv.AgentName),
		attribute.String("llmflow.request_id", inv.RunOptions.RequestID),
	}
	if inv.Session != nil {
		attrs = append(
			attrs,
			attribute.Int("llmflow.session.events", inv.Session.GetEventCount()),
		)
	}
	return attrs
}

func latencyProcessorName(processor any) string {
	if processor == nil {
		return ""
	}
	t := reflect.TypeOf(processor)
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	name := t.String()
	if idx := strings.LastIndex(name, "."); idx >= 0 {
		return name[idx+1:]
	}
	return name
}

func latencyProcessorStageSpanName(base string, processor any) string {
	name := latencyProcessorName(processor)
	if name == "" {
		return base
	}
	return base + "." + name
}

func emitLatencyDiagnosticEvent(
	ctx context.Context,
	inv *agent.Invocation,
	eventChan chan<- *event.Event,
	diagnostic event.LatencyDiagnostic,
) {
	if inv == nil || eventChan == nil ||
		!inv.RunOptions.LatencyDiagnosticsEnabled ||
		!inv.RunOptions.LatencyDiagnosticsEmitEvents {
		return
	}
	evt := event.New(
		inv.InvocationID,
		inv.AgentName,
		event.WithObject(model.ObjectTypePreprocessingStatus),
		event.WithExtension(
			event.LatencyDiagnosticExtensionKey,
			diagnostic,
		),
	)
	agent.EmitEvent(ctx, inv, eventChan, evt)
}

type contextCompactionDecision struct {
	shouldCompact bool
	// tokenCount estimates the model-visible request input: messages plus
	// visible tool declarations.
	tokenCount int
	// messageTokenCount keeps the message-only estimate so summaryview
	// RequestTokens preserves its existing message-projection semantics.
	messageTokenCount int
	// toolTokenCount estimates the visible tool declaration tokens included in
	// tokenCount.
	toolTokenCount int
	threshold      int
	contextWindow  int
	thresholdBasis string
	// skipReason records why compaction was skipped even if tokenCount is high.
	skipReason string
	err        error
}

const (
	contextCompactionThresholdBasisContextWindow = "context_window"
	contextCompactionThresholdBasisMinimumTokens = "minimum_tokens"

	contextCompactionSkipReasonToolDeclarationsExceedWindow = "tool_declarations_exceed_context_window"
)

func contextCompactionAttrs(
	decision contextCompactionDecision,
	req *model.Request,
) []attribute.KeyValue {
	attrs := latencyRequestAttrs(req)
	attrs = append(
		attrs,
		attribute.Bool(
			"llmflow.context_compaction.triggered",
			decision.shouldCompact,
		),
		attribute.Int(
			"llmflow.context_compaction.token_count",
			decision.tokenCount,
		),
		attribute.Int(
			"llmflow.context_compaction.tool_token_count",
			decision.toolTokenCount,
		),
		attribute.Int(
			"llmflow.context_compaction.threshold",
			decision.threshold,
		),
		attribute.Int(
			"llmflow.context_compaction.context_window",
			decision.contextWindow,
		),
		attribute.String(
			"llmflow.context_compaction.threshold_basis",
			decision.thresholdBasis,
		),
	)
	if decision.skipReason != "" {
		attrs = append(
			attrs,
			attribute.String(
				"llmflow.context_compaction.skip_reason",
				decision.skipReason,
			),
		)
	}
	return attrs
}

func tokenTailoringAttrs(
	records []modelrequest.TokenTailoringRecord,
) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.Bool("llmflow.token_tailoring.applied", len(records) > 0),
		attribute.Int("llmflow.token_tailoring.apply_count", len(records)),
	}
	if len(records) == 0 {
		return attrs
	}
	last := records[len(records)-1]
	return append(
		attrs,
		attribute.String("llmflow.token_tailoring.provider", last.Provider),
		attribute.Int(
			"llmflow.token_tailoring.max_input_tokens",
			last.MaxInputTokens,
		),
		attribute.Int(
			"llmflow.token_tailoring.before_messages",
			last.BeforeMessages,
		),
		attribute.Int(
			"llmflow.token_tailoring.after_messages",
			last.AfterMessages,
		),
	)
}
