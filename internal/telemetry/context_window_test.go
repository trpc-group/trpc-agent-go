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
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace/noop"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/telemetry/metric/histogram"
	"trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/metrics"
	semconvtrace "trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/trace"
)

func contextWindowUsageForTest() agent.ContextWindowUsage {
	limit := 200
	prompt := 45
	used := 50
	estimated := 60
	delta := -10
	ratio := 0.25
	segmentRatio := 0.1
	return agent.ContextWindowUsage{
		InvocationID:    "inv-1",
		CallID:          "call-1",
		AgentName:       "agent-1",
		ModelName:       "model-1",
		ContextWindow:   &limit,
		PromptTokens:    &prompt,
		InputTokens:     &used,
		EstimatedTotal:  &estimated,
		InputTokenDelta: &delta,
		WindowRatio:     &ratio,
		Segments: []agent.ContextSegment{
			{
				Category:        "system_prompt",
				Source:          "instruction",
				EstimatedTokens: 20,
				WindowRatio:     &segmentRatio,
			},
			{
				Category:        "tools",
				Source:          "mcp",
				Name:            "lookup",
				EstimatedTokens: 30,
				WindowRatio:     &segmentRatio,
			},
		},
		Incomplete: true,
		Tailored:   true,
	}
}

func TestRecordContextWindowUsageSpanAttributes(t *testing.T) {
	span := newRecordingSpan()
	RecordContextWindowUsage(
		context.Background(),
		span,
		nil,
		nil,
		"",
		contextWindowUsageForTest(),
	)

	require.True(t, hasAttr(span.attrs, semconvtrace.KeyGenAIUsageContextWindowLimit, int64(200)))
	require.True(t, hasAttr(span.attrs, semconvtrace.KeyGenAIUsageContextWindowUsedTokens, int64(50)))
	require.True(t, hasAttr(span.attrs, semconvtrace.KeyGenAIUsageContextWindowEstimatedTokens, int64(60)))
	require.True(t, hasAttr(span.attrs, semconvtrace.KeyGenAIUsageContextWindowInputTokenDelta, int64(-10)))
	require.True(t, hasAttr(span.attrs, semconvtrace.KeyGenAIUsageContextWindowUsageRatio, 0.25))
	require.True(t, hasAttr(span.attrs, semconvtrace.KeyGenAIUsageContextWindowIncomplete, true))
	require.True(t, hasAttr(span.attrs, semconvtrace.KeyGenAIUsageContextWindowTailored, true))

	raw := lastAttrStringValue(t, span.attrs, semconvtrace.KeyGenAIUsageContextWindowSegments)
	var segments []agent.ContextSegment
	require.NoError(t, json.Unmarshal([]byte(raw), &segments))
	require.Len(t, segments, 2)
	require.Equal(t, "system_prompt", segments[0].Category)
	require.Equal(t, "instruction", segments[0].Source)
	require.Equal(t, 20, segments[0].EstimatedTokens)
	require.Equal(t, "tools", segments[1].Category)
	require.Equal(t, "mcp", segments[1].Source)
	require.Equal(t, "lookup", segments[1].Name)
	require.Equal(t, 30, segments[1].EstimatedTokens)
	require.NotContains(t, raw, "hello", "segments must not carry prompt text")
}

func TestRecordContextWindowUsageSpanAttributesFallbacks(t *testing.T) {
	estimate := 64
	usage := agent.ContextWindowUsage{EstimatedTotal: &estimate}
	attrs := contextWindowSpanAttributes(usage)
	require.True(t, hasAttr(attrs, semconvtrace.KeyGenAIUsageContextWindowUsedTokens, int64(64)))
	require.False(t, hasAttrKey(attrs, semconvtrace.KeyGenAIUsageContextWindowLimit))
	require.False(t, hasAttrKey(attrs, semconvtrace.KeyGenAIUsageContextWindowUsageRatio))
	require.False(t, hasAttrKey(attrs, semconvtrace.KeyGenAIUsageContextWindowIncomplete))
	require.False(t, hasAttrKey(attrs, semconvtrace.KeyGenAIUsageContextWindowTailored))
	require.False(t, hasAttrKey(attrs, semconvtrace.KeyGenAIUsageContextWindowSegments))
}

func TestRecordContextWindowUsageSpanSegmentsRespectPolicy(t *testing.T) {
	t.Cleanup(func() { SetSpanAttributePolicy(SpanAttributePolicy{}) })
	SetSpanAttributePolicy(AppendAttributeRule(SpanAttributePolicy{}, AttributeRule{
		Operation: OperationChat,
		Key:       semconvtrace.KeyGenAIUsageContextWindowSegments,
		Action:    AttributeDrop,
	}))

	span := newRecordingSpan()
	RecordContextWindowUsage(
		context.Background(),
		span,
		nil,
		nil,
		"",
		contextWindowUsageForTest(),
	)

	require.False(t, hasAttrKey(span.attrs, semconvtrace.KeyGenAIUsageContextWindowSegments))
	require.True(t, hasAttr(span.attrs, semconvtrace.KeyGenAIUsageContextWindowLimit, int64(200)))
}

func TestRecordContextWindowUsageNoopSinks(t *testing.T) {
	originalUsage := ChatMetricTRPCAgentGoClientContextWindowUsage
	originalRatio := ChatMetricTRPCAgentGoClientContextWindowUsageRatio
	t.Cleanup(func() {
		ChatMetricTRPCAgentGoClientContextWindowUsage = originalUsage
		ChatMetricTRPCAgentGoClientContextWindowUsageRatio = originalRatio
	})
	ChatMetricTRPCAgentGoClientContextWindowUsage = nil
	ChatMetricTRPCAgentGoClientContextWindowUsageRatio = nil

	require.False(t, ContextWindowMetricsEnabled())
	require.NotPanics(t, func() {
		RecordContextWindowUsage(
			context.Background(),
			nil,
			nil,
			nil,
			"",
			contextWindowUsageForTest(),
		)
		RecordContextWindowUsage(
			context.Background(),
			noop.Span{},
			nil,
			nil,
			"",
			contextWindowUsageForTest(),
		)
	})
}

func TestRecordContextWindowUsageMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	originalUsage := ChatMetricTRPCAgentGoClientContextWindowUsage
	originalRatio := ChatMetricTRPCAgentGoClientContextWindowUsageRatio
	t.Cleanup(func() {
		ChatMetricTRPCAgentGoClientContextWindowUsage = originalUsage
		ChatMetricTRPCAgentGoClientContextWindowUsageRatio = originalRatio
	})
	var err error
	ChatMetricTRPCAgentGoClientContextWindowUsage, err = histogram.NewDynamicInt64Histogram(
		provider,
		metrics.MeterNameChat,
		metrics.MetricTRPCAgentGoClientContextWindowUsage,
	)
	require.NoError(t, err)
	ChatMetricTRPCAgentGoClientContextWindowUsageRatio, err = histogram.NewDynamicFloat64Histogram(
		provider,
		metrics.MeterNameChat,
		metrics.MetricTRPCAgentGoClientContextWindowUsageRatio,
	)
	require.NoError(t, err)
	require.True(t, ContextWindowMetricsEnabled())

	invocation := agent.NewInvocation(
		agent.WithInvocationModel(&telemetryTestModel{}),
		agent.WithInvocationSession(&session.Session{
			ID:      "sess-1",
			UserID:  "user-1",
			AppName: "app-1",
		}),
	)
	invocation.AgentName = "agent-1"
	request := &model.Request{GenerationConfig: model.GenerationConfig{Stream: true}}

	RecordContextWindowUsage(
		context.Background(),
		noop.Span{},
		invocation,
		request,
		"",
		contextWindowUsageForTest(),
	)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))

	ratioMetric := findMetric(t, rm, metrics.MetricTRPCAgentGoClientContextWindowUsageRatio)
	ratioData, ok := ratioMetric.Data.(metricdata.Histogram[float64])
	require.True(t, ok)
	require.Len(t, ratioData.DataPoints, 1)
	require.Equal(t, uint64(1), ratioData.DataPoints[0].Count)
	require.Equal(t, 0.25, ratioData.DataPoints[0].Sum)
	require.True(t, attrSetContains(ratioData.DataPoints[0].Attributes, semconvtrace.KeyGenAIRequestModel, "telemetry-test-model"))
	require.True(t, attrSetContains(ratioData.DataPoints[0].Attributes, semconvtrace.KeyGenAIAgentName, "agent-1"))
	require.True(t, attrSetContains(ratioData.DataPoints[0].Attributes, semconvtrace.KeyGenAIConversationID, "sess-1"))
	require.True(t, attrSetContains(ratioData.DataPoints[0].Attributes, metrics.KeyTRPCAgentGoStream, true))

	usageMetric := findMetric(t, rm, metrics.MetricTRPCAgentGoClientContextWindowUsage)
	usageData, ok := usageMetric.Data.(metricdata.Histogram[int64])
	require.True(t, ok)
	require.Len(t, usageData.DataPoints, 2)
	total := int64(0)
	seen := make(map[string]int64)
	for _, point := range usageData.DataPoints {
		require.Equal(t, uint64(1), point.Count)
		total += point.Sum
		category, ok := attrSetValue(point.Attributes, metrics.KeyTRPCAgentGoContextWindowCategory)
		require.True(t, ok)
		source, ok := attrSetValue(point.Attributes, metrics.KeyTRPCAgentGoContextWindowSource)
		require.True(t, ok)
		seen[category.(string)+"/"+source.(string)] = point.Sum
		require.True(t, attrSetContains(point.Attributes, semconvtrace.KeyGenAIRequestModel, "telemetry-test-model"))
	}
	require.Equal(t, int64(50), total)
	require.Equal(t, int64(20), seen["system_prompt/instruction"])
	require.Equal(t, int64(30), seen["tools/mcp"])
}

func TestRecordContextWindowUsageMetricsSkipsUnavailableRatio(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	originalUsage := ChatMetricTRPCAgentGoClientContextWindowUsage
	originalRatio := ChatMetricTRPCAgentGoClientContextWindowUsageRatio
	t.Cleanup(func() {
		ChatMetricTRPCAgentGoClientContextWindowUsage = originalUsage
		ChatMetricTRPCAgentGoClientContextWindowUsageRatio = originalRatio
	})
	var err error
	ChatMetricTRPCAgentGoClientContextWindowUsage, err = histogram.NewDynamicInt64Histogram(
		provider,
		metrics.MeterNameChat,
		metrics.MetricTRPCAgentGoClientContextWindowUsage,
	)
	require.NoError(t, err)
	ChatMetricTRPCAgentGoClientContextWindowUsageRatio, err = histogram.NewDynamicFloat64Histogram(
		provider,
		metrics.MeterNameChat,
		metrics.MetricTRPCAgentGoClientContextWindowUsageRatio,
	)
	require.NoError(t, err)

	estimate := 40
	RecordContextWindowUsage(
		context.Background(),
		noop.Span{},
		nil,
		nil,
		"",
		agent.ContextWindowUsage{
			EstimatedTotal: &estimate,
			Segments: []agent.ContextSegment{
				{Category: "conversation", Source: "history", EstimatedTokens: 40},
			},
		},
	)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	metricNames := collectMetricNames(rm)
	require.Contains(t, metricNames, metrics.MetricTRPCAgentGoClientContextWindowUsage)
	require.NotContains(t, metricNames, metrics.MetricTRPCAgentGoClientContextWindowUsageRatio)
}

func findMetric(t *testing.T, rm metricdata.ResourceMetrics, name string) metricdata.Metrics {
	t.Helper()
	for _, scopeMetrics := range rm.ScopeMetrics {
		for _, metric := range scopeMetrics.Metrics {
			if metric.Name == name {
				return metric
			}
		}
	}
	t.Fatalf("metric %s not found", name)
	return metricdata.Metrics{}
}

func attrSetValue(attrs attribute.Set, key string) (any, bool) {
	value, ok := attrs.Value(attribute.Key(key))
	if !ok {
		return nil, false
	}
	return value.AsInterface(), true
}

func attrSetContains(attrs attribute.Set, key string, want any) bool {
	got, ok := attrSetValue(attrs, key)
	if !ok {
		return false
	}
	return got == want
}
