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
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	tracesdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	itelemetry "trpc.group/trpc-go/trpc-agent-go/internal/telemetry"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/telemetry/metric/histogram"
	"trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/metrics"
	semconvtrace "trpc.group/trpc-go/trpc-agent-go/telemetry/semconv/trace"
	teletrace "trpc.group/trpc-go/trpc-agent-go/telemetry/trace"
)

func TestRunRecordsInvokeAgentTelemetry(t *testing.T) {
	reader := setupACPInvokeAgentMetricCapture(t)
	recorder := useACPSpanRecorder(t)
	acpAgent := newHelperAgentWithOptions(
		t,
		"prompt_stream",
		io.Discard,
		false,
		WithAuthMethodSelectorFunc(agentLoginSelector()),
	)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "telemetry-success",
	})
	invocation.Message = model.NewUserMessage("hello")

	events, err := acpAgent.Run(integrationContext(t), invocation)
	require.NoError(t, err)
	requirePromptSuccess(t, collectEventsBounded(t, events))

	spans := recorder.Ended()
	require.Len(t, spans, 1)
	require.Equal(t, "invoke_agent acp-helper", spans[0].Name())
	requireSpanIntAttribute(
		t,
		spans[0].Attributes(),
		semconvtrace.KeyGenAIUsageInputTokens,
		3,
	)
	requireSpanIntAttribute(
		t,
		spans[0].Attributes(),
		semconvtrace.KeyGenAIUsageOutputTokens,
		5,
	)

	resourceMetrics := collectACPInvokeAgentMetrics(t, reader)
	require.True(t, hasACPInvokeAgentMetricAttribute(
		resourceMetrics,
		metrics.MetricTRPCAgentGoClientRequestCnt,
		semconvtrace.KeyGenAIAgentName,
		"acp-helper",
	))
	require.False(t, hasACPInvokeAgentMetricAttributeKey(
		resourceMetrics,
		metrics.MetricTRPCAgentGoClientRequestCnt,
		semconvtrace.KeyErrorType,
	))
	inputTokens, ok := acpInvokeAgentTokenUsageSum(
		resourceMetrics,
		metrics.KeyTRPCAgentGoInputTokenType,
	)
	require.True(t, ok)
	require.EqualValues(t, 3, inputTokens)
	outputTokens, ok := acpInvokeAgentTokenUsageSum(
		resourceMetrics,
		metrics.KeyTRPCAgentGoOutputTokenType,
	)
	require.True(t, ok)
	require.EqualValues(t, 5, outputTokens)
}

func TestRunRecordsSynchronousTelemetryError(t *testing.T) {
	reader := setupACPInvokeAgentMetricCapture(t)
	recorder := useACPSpanRecorder(t)
	acpAgent := newHelperAgentWithOptions(t, "prompt_stream", io.Discard, false)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "telemetry-error",
	})

	events, err := acpAgent.Run(context.Background(), invocation)
	require.Nil(t, events)
	require.ErrorContains(t, err, "prompt is empty")

	spans := recorder.Ended()
	require.Len(t, spans, 1)
	require.Equal(t, codes.Error, spans[0].Status().Code)
	requireSpanStringAttribute(
		t,
		spans[0].Attributes(),
		semconvtrace.KeyErrorType,
		model.ErrorTypeRunError,
	)

	resourceMetrics := collectACPInvokeAgentMetrics(t, reader)
	require.True(t, hasACPInvokeAgentMetricAttribute(
		resourceMetrics,
		metrics.MetricTRPCAgentGoClientRequestCnt,
		semconvtrace.KeyErrorType,
		model.ErrorTypeRunError,
	))
}

func TestRunDisableTracingStillRecordsMetrics(t *testing.T) {
	reader := setupACPInvokeAgentMetricCapture(t)
	recorder := useACPSpanRecorder(t)
	acpAgent := newHelperAgentWithOptions(t, "prompt_stream", io.Discard, false)
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "telemetry-no-span",
	})
	invocation.RunOptions = agent.RunOptions{DisableTracing: true}

	events, err := acpAgent.Run(context.Background(), invocation)
	require.Nil(t, events)
	require.ErrorContains(t, err, "prompt is empty")
	require.Empty(t, recorder.Ended())

	resourceMetrics := collectACPInvokeAgentMetrics(t, reader)
	require.True(t, hasACPInvokeAgentMetricAttribute(
		resourceMetrics,
		metrics.MetricTRPCAgentGoClientRequestCnt,
		semconvtrace.KeyErrorType,
		model.ErrorTypeRunError,
	))
}

func TestPromptDeliveryTelemetryRecordsLostDurableEvents(t *testing.T) {
	reader := setupACPInvokeAgentMetricCapture(t)
	recorder := useACPSpanRecorder(t)
	invocation := &agent.Invocation{
		InvocationID: "telemetry-delivery",
		AgentName:    "acp",
	}
	ctx, telemetry := newACPInvokeTelemetry(
		context.Background(),
		invocation,
		"test-agent",
	)
	deliveryCtx, cancel := context.WithCancel(ctx)
	cancel()
	out := make(chan *event.Event, 4)
	delivery := newPromptDelivery(
		&ACPAgent{config: processConfig{Name: "test-agent"}},
		deliveryCtx,
		invocation,
		&acpSession{},
		out,
		telemetry,
	)
	delivery.update(deliveryToolCallTestEvent())
	delivery.complete(deliveryTestEvent("final", true))

	var got []*event.Event
	for evt := range out {
		got = append(got, evt)
	}
	require.Len(t, got, 1)
	require.True(t, got[0].IsError())

	spans := recorder.Ended()
	require.Len(t, spans, 1)
	require.Equal(t, codes.Error, spans[0].Status().Code)

	resourceMetrics := collectACPInvokeAgentMetrics(t, reader)
	require.True(t, hasACPInvokeAgentMetricAttribute(
		resourceMetrics,
		metrics.MetricTRPCAgentGoClientRequestCnt,
		semconvtrace.KeyErrorType,
		model.ErrorTypeRunError,
	))
}

func setupACPInvokeAgentMetricCapture(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()

	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	originalProvider := itelemetry.MeterProvider
	originalMeter := itelemetry.InvokeAgentMeter
	originalRequestCnt := itelemetry.InvokeAgentMetricGenAIRequestCnt
	originalTokenUsage := itelemetry.InvokeAgentMetricGenAIClientTokenUsage
	originalTimeToFirstToken := itelemetry.InvokeAgentMetricGenAIClientTimeToFirstToken
	originalDuration := itelemetry.InvokeAgentMetricGenAIClientOperationDuration
	t.Cleanup(func() {
		itelemetry.MeterProvider = originalProvider
		itelemetry.InvokeAgentMeter = originalMeter
		itelemetry.InvokeAgentMetricGenAIRequestCnt = originalRequestCnt
		itelemetry.InvokeAgentMetricGenAIClientTokenUsage = originalTokenUsage
		itelemetry.InvokeAgentMetricGenAIClientTimeToFirstToken = originalTimeToFirstToken
		itelemetry.InvokeAgentMetricGenAIClientOperationDuration = originalDuration
	})

	itelemetry.MeterProvider = provider
	itelemetry.InvokeAgentMeter = provider.Meter(metrics.MeterNameInvokeAgent)
	var err error
	itelemetry.InvokeAgentMetricGenAIRequestCnt, err =
		itelemetry.InvokeAgentMeter.Int64Counter(
			metrics.MetricTRPCAgentGoClientRequestCnt,
		)
	require.NoError(t, err)
	itelemetry.InvokeAgentMetricGenAIClientTokenUsage, err =
		histogram.NewDynamicInt64Histogram(
			provider,
			metrics.MeterNameInvokeAgent,
			metrics.MetricGenAIClientTokenUsage,
		)
	require.NoError(t, err)
	itelemetry.InvokeAgentMetricGenAIClientTimeToFirstToken = nil
	itelemetry.InvokeAgentMetricGenAIClientOperationDuration = nil
	return reader
}

func useACPSpanRecorder(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()

	recorder := tracetest.NewSpanRecorder()
	provider := tracesdk.NewTracerProvider(tracesdk.WithSpanProcessor(recorder))
	originalProvider := teletrace.TracerProvider
	originalTracer := teletrace.Tracer
	teletrace.TracerProvider = provider
	teletrace.Tracer = provider.Tracer("acp-agent-telemetry-test")
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		teletrace.TracerProvider = originalProvider
		teletrace.Tracer = originalTracer
	})
	return recorder
}

func collectACPInvokeAgentMetrics(
	t *testing.T,
	reader *sdkmetric.ManualReader,
) metricdata.ResourceMetrics {
	t.Helper()

	var resourceMetrics metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &resourceMetrics))
	return resourceMetrics
}

func hasACPInvokeAgentMetricAttribute(
	resourceMetrics metricdata.ResourceMetrics,
	metricName string,
	key string,
	value string,
) bool {
	for _, scopeMetric := range resourceMetrics.ScopeMetrics {
		for _, metric := range scopeMetric.Metrics {
			if metric.Name != metricName {
				continue
			}
			sum, ok := metric.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, point := range sum.DataPoints {
				for _, attr := range point.Attributes.ToSlice() {
					if string(attr.Key) == key && attr.Value.AsString() == value {
						return true
					}
				}
			}
		}
	}
	return false
}

func hasACPInvokeAgentMetricAttributeKey(
	resourceMetrics metricdata.ResourceMetrics,
	metricName string,
	key string,
) bool {
	for _, scopeMetric := range resourceMetrics.ScopeMetrics {
		for _, metric := range scopeMetric.Metrics {
			if metric.Name != metricName {
				continue
			}
			sum, ok := metric.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, point := range sum.DataPoints {
				for _, attr := range point.Attributes.ToSlice() {
					if string(attr.Key) == key {
						return true
					}
				}
			}
		}
	}
	return false
}

func acpInvokeAgentTokenUsageSum(
	resourceMetrics metricdata.ResourceMetrics,
	tokenType string,
) (int64, bool) {
	for _, scopeMetric := range resourceMetrics.ScopeMetrics {
		for _, metric := range scopeMetric.Metrics {
			if metric.Name != metrics.MetricGenAIClientTokenUsage {
				continue
			}
			histogram, ok := metric.Data.(metricdata.Histogram[int64])
			if !ok {
				continue
			}
			for _, point := range histogram.DataPoints {
				for _, attr := range point.Attributes.ToSlice() {
					if string(attr.Key) == semconvtrace.KeyGenAITokenType &&
						attr.Value.AsString() == tokenType {
						return point.Sum, true
					}
				}
			}
		}
	}
	return 0, false
}

func requireSpanIntAttribute(
	t *testing.T,
	attrs []attribute.KeyValue,
	key string,
	want int64,
) {
	t.Helper()

	for _, attr := range attrs {
		if string(attr.Key) == key {
			require.Equal(t, want, attr.Value.AsInt64())
			return
		}
	}
	t.Fatalf("span attribute %q not found", key)
}

func requireSpanStringAttribute(
	t *testing.T,
	attrs []attribute.KeyValue,
	key string,
	want string,
) {
	t.Helper()

	for _, attr := range attrs {
		if string(attr.Key) == key {
			require.Equal(t, want, attr.Value.AsString())
			return
		}
	}
	t.Fatalf("span attribute %q not found", key)
}
