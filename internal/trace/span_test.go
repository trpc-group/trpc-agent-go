//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent. All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//

package trace

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace/noop"

	telemetrytrace "trpc.group/trpc-go/trpc-agent-go/telemetry/trace"
)

func TestTracingEnabled(t *testing.T) {
	originalTracer := telemetrytrace.Tracer
	t.Cleanup(func() { telemetrytrace.Tracer = originalTracer })

	telemetrytrace.Tracer = noop.NewTracerProvider().Tracer("test")
	require.False(t, TracingEnabled())

	provider := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	telemetrytrace.Tracer = provider.Tracer("test")
	require.True(t, TracingEnabled())
}
