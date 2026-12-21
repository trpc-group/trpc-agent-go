//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package telemetry

import (
	"context"
	"encoding/json"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/metrics"
	semconvtrace "trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/trace"
)

// ContextWindowMetricsEnabled reports whether the context window chat metrics
// are initialized. When false, the LLM flow skips collecting segment estimates
// for metrics unless tracing is enabled as well.
func ContextWindowMetricsEnabled() bool {
	return ChatMetricTRPCAgentGoClientContextWindowUsage != nil ||
		ChatMetricTRPCAgentGoClientContextWindowUsageRatio != nil
}

// RecordContextWindowUsage records the context window snapshot for one logical
// LLM call. It writes the segment breakdown plus window totals to the chat span
// when the span records, and records token usage and occupancy ratio metrics
// when those instruments are initialized. It is a no-op when neither consumer
// is enabled.
func RecordContextWindowUsage(
	ctx context.Context,
	span trace.Span,
	invocation *agent.Invocation,
	llmRequest *model.Request,
	taskType string,
	usage agent.ContextWindowUsage,
) {
	if span != nil && span.IsRecording() {
		if attrs := contextWindowSpanAttributes(usage); len(attrs) > 0 {
			span.SetAttributes(attrs...)
		}
	}
	if !ContextWindowMetricsEnabled() {
		return
	}
	recordContextWindowMetrics(ctx, invocation, llmRequest, taskType, usage)
}

func contextWindowSpanAttributes(usage agent.ContextWindowUsage) []attribute.KeyValue {
	var attrs []attribute.KeyValue
	if usage.ContextWindow != nil {
		attrs = append(attrs, attribute.Int(semconvtrace.KeyGenAIUsageContextWindowLimit, *usage.ContextWindow))
	}
	if used := contextWindowUsedTokens(usage); used != nil {
		attrs = append(attrs, attribute.Int(semconvtrace.KeyGenAIUsageContextWindowUsedTokens, *used))
	}
	if usage.EstimatedTotal != nil {
		attrs = append(attrs, attribute.Int(semconvtrace.KeyGenAIUsageContextWindowEstimatedTokens, *usage.EstimatedTotal))
	}
	if usage.InputTokenDelta != nil {
		attrs = append(attrs, attribute.Int(semconvtrace.KeyGenAIUsageContextWindowInputTokenDelta, *usage.InputTokenDelta))
	}
	if usage.WindowRatio != nil {
		attrs = append(attrs, attribute.Float64(semconvtrace.KeyGenAIUsageContextWindowUsageRatio, *usage.WindowRatio))
	}
	if usage.Incomplete {
		attrs = append(attrs, attribute.Bool(semconvtrace.KeyGenAIUsageContextWindowIncomplete, true))
	}
	if usage.Tailored {
		attrs = append(attrs, attribute.Bool(semconvtrace.KeyGenAIUsageContextWindowTailored, true))
	}
	if len(usage.Segments) > 0 {
		attrs = appendStringAttribute(attrs, OperationChat, semconvtrace.KeyGenAIUsageContextWindowSegments, "", func() ([]byte, error) {
			return json.Marshal(usage.Segments)
		})
	}
	return attrs
}

// contextWindowUsedTokens mirrors the basis of ContextWindowUsage.WindowRatio:
// normalized provider input tokens when available, otherwise the local estimate.
func contextWindowUsedTokens(usage agent.ContextWindowUsage) *int {
	if usage.InputTokens != nil {
		return usage.InputTokens
	}
	return usage.EstimatedTotal
}

func recordContextWindowMetrics(
	ctx context.Context,
	invocation *agent.Invocation,
	llmRequest *model.Request,
	taskType string,
	usage agent.ContextWindowUsage,
) {
	otelAttrs := contextWindowMetricAttributes(invocation, llmRequest, taskType)
	if ChatMetricTRPCAgentGoClientContextWindowUsageRatio != nil && usage.WindowRatio != nil {
		ChatMetricTRPCAgentGoClientContextWindowUsageRatio.Record(
			ctx,
			*usage.WindowRatio,
			metric.WithAttributes(otelAttrs...),
		)
	}
	if ChatMetricTRPCAgentGoClientContextWindowUsage == nil {
		return
	}
	for _, segment := range usage.Segments {
		attrs := make([]attribute.KeyValue, 0, len(otelAttrs)+2)
		attrs = append(attrs, otelAttrs...)
		attrs = append(attrs,
			attribute.String(metrics.KeyTRPCAgentGoContextWindowCategory, segment.Category),
			attribute.String(metrics.KeyTRPCAgentGoContextWindowSource, segment.Source),
		)
		ChatMetricTRPCAgentGoClientContextWindowUsage.Record(
			ctx,
			int64(segment.EstimatedTokens),
			metric.WithAttributes(attrs...),
		)
	}
}

func contextWindowMetricAttributes(
	invocation *agent.Invocation,
	llmRequest *model.Request,
	taskType string,
) []attribute.KeyValue {
	attrs := chatAttributes{TaskType: taskType}
	if llmRequest != nil {
		attrs.Stream = llmRequest.GenerationConfig.Stream
	}
	if inv := metricsInvocationView(invocation); inv != nil {
		attrs.AgentName = inv.AgentName
		if inv.Model != nil {
			attrs.RequestModelName = inv.Model.Info().Name
		}
		if inv.Session != nil {
			attrs.SessionID = inv.Session.ID
			attrs.UserID = inv.Session.UserID
			attrs.AppName = inv.Session.AppName
		}
	}
	return attrs.toAttributes()
}
