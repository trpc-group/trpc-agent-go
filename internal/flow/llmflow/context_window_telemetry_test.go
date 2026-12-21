//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package llmflow

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow"
	"trpc.group/trpc-go/trpc-agent-go/internal/flow/processor"
	itelemetry "trpc.group/trpc-go/trpc-agent-go/internal/telemetry"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/telemetry/metric/histogram"
	semconvmetrics "trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/metrics"
	semconvtrace "trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/trace"
)

func attrValueFromReadOnlySpan(attrs []attribute.KeyValue, key string) (any, bool) {
	for _, kv := range attrs {
		if string(kv.Key) == key {
			return kv.Value.AsInterface(), true
		}
	}
	return nil, false
}

func TestContextWindowTelemetryTraceWithoutUserOption(t *testing.T) {
	recorder := useSpanRecorder(t)
	f := New([]flow.RequestProcessor{
		processor.NewInstructionRequestProcessor("do this", "rules"),
		processor.NewContentRequestProcessor(),
	}, nil, Options{})
	m := &mockModel{responses: []*model.Response{windowResponse(50)}}
	require.NoError(t, runWindowStep(t, f, m, agent.WithModelContextWindow(200)))

	var chatSpanAttrs []attribute.KeyValue
	for _, span := range recorder.Ended() {
		if span.Name() == itelemetry.NewChatSpanName(m.Info().Name) {
			chatSpanAttrs = span.Attributes()
			break
		}
	}
	require.NotEmpty(t, chatSpanAttrs, "expected a recorded chat span")

	limit, ok := attrValueFromReadOnlySpan(chatSpanAttrs, semconvtrace.KeyGenAIUsageContextWindowLimit)
	require.True(t, ok)
	require.Equal(t, int64(200), limit)

	used, ok := attrValueFromReadOnlySpan(chatSpanAttrs, semconvtrace.KeyGenAIUsageContextWindowUsedTokens)
	require.True(t, ok)
	require.Equal(t, int64(50), used)

	estimated, ok := attrValueFromReadOnlySpan(chatSpanAttrs, semconvtrace.KeyGenAIUsageContextWindowEstimatedTokens)
	require.True(t, ok)
	require.Positive(t, estimated)

	ratio, ok := attrValueFromReadOnlySpan(chatSpanAttrs, semconvtrace.KeyGenAIUsageContextWindowUsageRatio)
	require.True(t, ok)
	require.Equal(t, 0.25, ratio)

	_, ok = attrValueFromReadOnlySpan(chatSpanAttrs, semconvtrace.KeyGenAIUsageContextWindowIncomplete)
	require.False(t, ok)

	rawSegments, ok := attrValueFromReadOnlySpan(chatSpanAttrs, semconvtrace.KeyGenAIUsageContextWindowSegments)
	require.True(t, ok)
	var segments []agent.ContextSegment
	require.NoError(t, json.Unmarshal([]byte(rawSegments.(string)), &segments))
	sources := make(map[string]bool)
	for _, seg := range segments {
		sources[seg.Source] = true
	}
	require.True(t, sources["global_instruction"])
	require.True(t, sources["instruction"])
	require.True(t, sources["current_input"])
}

func TestContextWindowTelemetryMetricsWithoutUserOption(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	originalUsage := itelemetry.ChatMetricTRPCAgentGoClientContextWindowUsage
	originalRatio := itelemetry.ChatMetricTRPCAgentGoClientContextWindowUsageRatio
	t.Cleanup(func() {
		itelemetry.ChatMetricTRPCAgentGoClientContextWindowUsage = originalUsage
		itelemetry.ChatMetricTRPCAgentGoClientContextWindowUsageRatio = originalRatio
	})
	var err error
	itelemetry.ChatMetricTRPCAgentGoClientContextWindowUsage, err = histogram.NewDynamicInt64Histogram(
		provider,
		semconvmetrics.MeterNameChat,
		semconvmetrics.MetricTRPCAgentGoClientContextWindowUsage,
	)
	require.NoError(t, err)
	itelemetry.ChatMetricTRPCAgentGoClientContextWindowUsageRatio, err = histogram.NewDynamicFloat64Histogram(
		provider,
		semconvmetrics.MeterNameChat,
		semconvmetrics.MetricTRPCAgentGoClientContextWindowUsageRatio,
	)
	require.NoError(t, err)

	f := New([]flow.RequestProcessor{
		processor.NewInstructionRequestProcessor("do this", "rules"),
		processor.NewContentRequestProcessor(),
	}, nil, Options{})
	m := &mockModel{responses: []*model.Response{windowResponse(50)}}
	require.NoError(t, runWindowStep(t, f, m, agent.WithModelContextWindow(200)))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	names := make(map[string]bool)
	var ratioSum float64
	var segmentPoints int
	for _, scopeMetrics := range rm.ScopeMetrics {
		for _, metric := range scopeMetrics.Metrics {
			names[metric.Name] = true
			switch metric.Name {
			case semconvmetrics.MetricTRPCAgentGoClientContextWindowUsageRatio:
				data, ok := metric.Data.(metricdata.Histogram[float64])
				require.True(t, ok)
				require.Len(t, data.DataPoints, 1)
				require.Equal(t, uint64(1), data.DataPoints[0].Count)
				ratioSum = data.DataPoints[0].Sum
			case semconvmetrics.MetricTRPCAgentGoClientContextWindowUsage:
				data, ok := metric.Data.(metricdata.Histogram[int64])
				require.True(t, ok)
				segmentPoints = len(data.DataPoints)
			}
		}
	}
	require.True(t, names[semconvmetrics.MetricTRPCAgentGoClientContextWindowUsage])
	require.True(t, names[semconvmetrics.MetricTRPCAgentGoClientContextWindowUsageRatio])
	require.Equal(t, 0.25, ratioSum)
	require.Positive(t, segmentPoints)
}
