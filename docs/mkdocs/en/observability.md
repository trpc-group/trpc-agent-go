# Observability Features

## Overview

tRPC-Agent-Go provides comprehensive observability features built on the OpenTelemetry standard, offering powerful observability capabilities for Agent applications. With observability enabled, developers can achieve end-to-end monitoring of Agent runtime status, including tracing, performance metrics collection, and logging.

### 🎯 Key Features

- **Tracing**: Fully records call chains during Agent execution.
- **Metrics**: Collects key runtime performance data for Agents.
- **Logging**: Unified log collection and management.
- **Multi-platform Support**: Supports mainstream monitoring platforms such as Jaeger, Prometheus, Galileo, and ZhiYan Monitoring Bao.
- **Flexible Configuration**: Supports multiple configuration methods and custom extensions.

Chat spans treat token-bearing `Usage` values as snapshots. If a later snapshot (including one replaced by an after-model callback) has `TotalTokens == 0`, it clears a previously recorded `gen_ai.usage.total_tokens` to `0`. Nil, empty, and timing-only usage leave the previous total unchanged. A zero total is omitted until a nonzero total has been recorded.

### Context Window Observability

When telemetry is enabled, each LLM flow model call reports its context window
breakdown through the existing tracing and metrics pipeline. No extra
`RunOption` is required. Collection is skipped when neither a recording chat
span nor the context window chat metrics are enabled.

Chat spans carry these extension attributes:

| Attribute | Description |
|-----------|-------------|
| `gen_ai.usage.context_window.limit` | Model context window limit in tokens. |
| `gen_ai.usage.context_window.used_tokens` | Tokens occupying the window: normalized provider input tokens when reported, otherwise the local estimate. |
| `gen_ai.usage.context_window.estimated_tokens` | Local estimate of messages and visible tool declarations. |
| `gen_ai.usage.context_window.usage_ratio` | `used_tokens / limit`. |
| `gen_ai.usage.context_window.input_token_delta` | Provider input tokens minus the local estimate. |
| `gen_ai.usage.context_window.segments` | JSON array of `{category, source, name, estimated_tokens, window_ratio}`. |
| `gen_ai.usage.context_window.incomplete` | Present and `true` when attribution or counting is incomplete. |
| `gen_ai.usage.context_window.tailored` | Present and `true` when the model adapter reported tailoring. |

Segments contain labels and counts only, never prompt text. The
`gen_ai.usage.context_window.segments` attribute follows `SpanAttributePolicy`,
so it can be Dropped, Omitted, or Truncated like other JSON payload attributes.

Chat metrics add two histograms:

- `trpc_agent_go.client.context_window.usage` (`{token}`): estimated tokens per
  segment, labelled with `trpc_agent_go.context_window.category`,
  `trpc_agent_go.context_window.source`, and the usual chat attributes.
- `trpc_agent_go.client.context_window.usage_ratio` (`1`): window occupancy
  ratio per call with the usual chat attributes.

Use `metric.SetHistogramBuckets` to change their default bucket boundaries.
The breakdown covers model calls executed by the LLM flow, the same scope as
`agent.WithContextWindowUsage`; custom model execution paths that build requests
outside the LLM flow do not report segments.

## Integration with Different Monitoring Platforms

### Langfuse Integration

Langfuse is an observability platform designed for LLM applications and supports collecting tracing data via the OpenTelemetry protocol. tRPC-Agent-Go can export Trace data to Langfuse via OpenTelemetry.

#### 1. Deploy Langfuse

Refer to the Langfuse self-hosting guide for local or cloud deployment. For a quick start, see the Docker Compose deployment guide.

#### 2. Go Code Integration Example

```bash
export LANGFUSE_PUBLIC_KEY="your-public-key"
export LANGFUSE_SECRET_KEY="your-secret-key"
export LANGFUSE_HOST="your-langfuse-host" # In host:port format (no scheme), e.g. "cloud.langfuse.com:443" or "localhost:3000".
export LANGFUSE_INSECURE="true" # Use "true" for local http (development only).
```

```go
import (
	"context"
	"log"

	"trpc.group/trpc-go/trpc-agent-go/telemetry/langfuse"
)

func main() {
	// Start trace with Langfuse integration using environment variables
	clean, err := langfuse.Start(context.Background())
	if err != nil {
		log.Fatalf("Failed to start trace telemetry: %v", err)
	}
	defer func() {
		if err := clean(context.Background()); err != nil {
			log.Printf("Failed to clean up trace telemetry: %v", err)
		}
	}()
```

See the complete example at [examples/telemetry/langfuse](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/telemetry/langfuse).

Note: `LANGFUSE_HOST` is passed to OpenTelemetry `otlptracehttp.WithEndpoint`, so it must not include `http://` or `https://`. The scheme is controlled by `LANGFUSE_INSECURE`, and the path is fixed to `/api/public/otel/v1/traces`.

Run the example:

```bash
go run .
```

You can view tracing data in the Langfuse console.

For message payload compatibility and the recommended OTel `role + parts` fields, see [Multimodal Telemetry Messages](telemetry-multimodal.md).

##### Integration Code Description
Langfuse supports receiving Trace data via the `/api/public/otel` (OTLP) endpoint, supporting HTTP/protobuf only, not gRPC.
The above code integrates with Langfuse by setting `OTEL_EXPORTER_OTLP_HEADERS` and `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`.

```bash
# EU data region
OTEL_EXPORTER_OTLP_ENDPOINT="https://cloud.langfuse.com/api/public/otel"
# US data region
# OTEL_EXPORTER_OTLP_ENDPOINT="https://us.cloud.langfuse.com/api/public/otel"
# Local deployment (>= v3.22.0)
# OTEL_EXPORTER_OTLP_ENDPOINT="http://localhost:3000/api/public/otel"

# Set Basic Auth authentication
OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic ${AUTH_STRING}"
```

`AUTH_STRING` is the base64 encoding of `public_key:secret_key`, which can be generated using the following command:

```bash
echo -n "pk-lf-xxxx:sk-lf-xxxx" | base64
# On GNU systems, add -w 0 to avoid line breaks
```

To specify the endpoint for traces only, set:

```bash
OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="http://localhost:3000/api/public/otel/v1/traces"
```


### Jaeger, Prometheus, and Other Open-Source Monitoring Platforms

Refer to code examples in examples/telemetry.

```go
package main

import (
    "context"
    "log"
    
    ametric "trpc.group/trpc-go/trpc-agent-go/telemetry/metric"
    atrace "trpc.group/trpc-go/trpc-agent-go/telemetry/trace"
)

func main() {
    // Start metrics collection.
    mp, err := ametric.NewMeterProvider(
		context.Background(),
		ametric.WithEndpoint("localhost:4318"),
		ametric.WithProtocol("http"),
	)
	if err != nil {
		log.Fatalf("Failed to create meter provider: %v", err)
	}
	defer mp.Shutdown(context.Background())
	ametric.InitMeterProvider(mp)

    // Start tracing.
    traceClean, err := atrace.Start(
        context.Background(),
        atrace.WithEndpoint("localhost:4317"), // Trace export address.
    )
    if err != nil {
        log.Fatalf("Failed to start trace telemetry: %v", err)
    }
    defer traceClean()

    // Your Agent application code.
    // ...
    // You can add custom traces and metrics.
}
```

#### Jaeger trace example
![trace-jaeger](../assets/img/telemetry/jaeger.png)

#### Prometheus metrics example

![metric-prometheus](../assets/img/telemetry/prometheus.png)

## Practical Application Examples

### Basic Metrics and Tracing

```go
package main

import (
    "context"
    "fmt"
    "time"
    
    ametric "trpc.group/trpc-go/trpc-agent-go/telemetry/metric"
    atrace "trpc.group/trpc-go/trpc-agent-go/telemetry/trace"
    "trpc.group/trpc-go/trpc-agent-go/log"
    
    "go.opentelemetry.io/otel/attribute"
    "go.opentelemetry.io/otel/metric"
    "go.opentelemetry.io/otel/trace"
)

func main() {
	mp, err := ametric.NewMeterProvider(
		context.Background(),
		ametric.WithEndpoint("localhost:4318"),
		ametric.WithProtocol("http"),
	)
	if err != nil {
		log.Fatalf("Failed to create meter provider: %v", err)
	}
	defer mp.Shutdown(context.Background())
	ametric.InitMeterProvider(mp)
	meter := mp.Meter("trpc_agent_go.app")

	if err := processAgentRequest(context.Background(), meter); err != nil {
		log.Errorf("processAgentRequest failed: %v", err)
	}
}

func processAgentRequest(ctx context.Context, meter metric.Meter) error {
    // Create tracing span.
    ctx, span := atrace.Tracer.Start(
        ctx,
        "process-agent-request",
        trace.WithAttributes(
            attribute.String("agent.type", "chat"),
            attribute.String("user.id", "user123"),
        ),
    )
    defer span.End()
    
    // Create metrics counter.
    requestCounter, err := meter.Int64Counter(
        "agent.requests.total",
        metric.WithDescription("Total number of agent requests"),
    )
    if err != nil {
        return err
    }
    
    // Record request.
    requestCounter.Add(ctx, 1, metric.WithAttributes(
        attribute.String("agent.type", "chat"),
        attribute.String("status", "success"),
    ))
    
    // Simulate processing.
    time.Sleep(100 * time.Millisecond)
    
    return nil
}
```

### Agent Execution Tracing

The framework automatically instruments key components of Agents:

```go
// Agent execution will automatically generate the following observability data:
// 
// Traces:
// - agent.execution: Overall Agent execution process.
// - tool.invocation: Tool invocation process.  
// - model.api_call: Model API call process.
```

## Telemetry Data Analysis

### Trace Analysis

A typical Agent execution trace structure:

```
Agent Request
├── Planning Phase
│   ├── Model API Call (DeepSeek)
│   └── Response Processing
├── Tool Execution Phase  
│   ├── Tool: web_search
│   ├── Tool: knowledge_base
│   └── Result Processing
└── Response Generation Phase
    ├── Model API Call (DeepSeek)
    └── Final Response Formatting
```

Trace data can be used to analyze:

- **Performance Bottlenecks**: Identify the most time-consuming operations.
- **Error Localization**: Quickly locate the exact failing step.
- **Dependencies**: Understand relationships between components.
- **Concurrency Analysis**: Observe the effects of concurrent execution.

For Graph LLM nodes, an error response is recorded on the `chat` span as well as
in chat metrics. Both use the response after model callbacks to derive
`error.type`: first choose the response error type as the base label, or `_OTHER`
when the type is empty, then append `_` and the error code if the code is non-empty.
For example, an empty type with code `429` produces `_OTHER_429`. The chat span
is marked as an error; a parent `workflow` span may also record the propagated failure.
Final response validation failures are also recorded on the chat span with the
same `error.type` as chat metrics, including when a model callback supplied a
successful replacement response before validation failed.

## Span Attribute Policy (Production Side)

`telemetry/trace` provides an opt-in `SpanAttributePolicy` that controls collection and size of large payload **span attributes** at span creation time.

Default (unset) behavior is unchanged.

### Two capabilities

- `Drop()` and unconditional `Omit()` (without `MaxBytes`) skip `json.Marshal`.
- `MaxBytes()` + `Omit()`: raw `[]byte` paths (for example `execute_tool` tool arguments) compare length without an extra marshal; **JSON-backed** paths (chat / workflow / invoke_agent) still require a full marshal and **do not** reduce heap peaks.
- `Truncate()` always marshals the full payload; it only limits the value written to the span.

| Rule | Reduces marshal heap peak? | Notes |
|------|----------------------------|-------|
| `Drop()` | Yes | Skips marshaling; attribute not written |
| `Omit()` (no `MaxBytes`) | Yes | Skips payload marshaling |
| `MaxBytes(n)` + `Omit()` | JSON: no; `[]byte`: yes | JSON paths marshal fully before comparing size; `[]byte` paths use `len` only |
| `Truncate(n)` | No | Full marshal, then truncate on export |

To reduce memory, prefer `Drop()` on attributes **this backend will not read**. Do not copy another backend's sample blindly: Langfuse and Jaeger / generic OTLP consume different keys.

### Coverage

Large payload attributes are wired for `chat`, `invoke_agent`, `workflow`, and `execute_tool` (messages, llm request/response, workflow request/response, tool arguments/result, and related keys).

For graph nodes, `gen_ai.workflow.response` omits executor-owned keys such as `graph.StateKeySession` from returned state updates, including `Command.Update`. Application fields keep their usual JSON encoding.

### Configuration

```go
import atrace "trpc.group/trpc-go/trpc-agent-go/telemetry/trace"

// Langfuse: keep *.otel (including multimodal parts). Drop deprecated legacy messages.
// On chat/generation spans, do not Drop .otel, legacy messages, and llm_request/llm_response together, or Input/Output may be empty.
clean, err := atrace.Start(ctx,
    atrace.WithSpanAttributePolicy(
        atrace.WithAttributeRule(atrace.OperationChat, atrace.AttrInputMessages, atrace.Drop()),
        atrace.WithAttributeRule(atrace.OperationChat, atrace.AttrOutputMessages, atrace.Drop()),
        atrace.WithAttributeRule(atrace.OperationInvokeAgent, atrace.AttrInputMessages, atrace.Drop()),
        atrace.WithAttributeRule(atrace.OperationInvokeAgent, atrace.AttrOutputMessages, atrace.Drop()),
    ),
)
```

Jaeger / Galileo / generic OTLP consume raw span attributes. If the UI only uses `gen_ai.input.messages` / `gen_ai.output.messages`, Drop `*.otel` to skip that marshal:

```go
clean, err := atrace.Start(ctx,
    atrace.WithSpanAttributePolicy(
        atrace.WithAttributeRule(atrace.OperationChat, atrace.AttrInputMessagesOTel, atrace.Drop()),
        atrace.WithAttributeRule(atrace.OperationChat, atrace.AttrOutputMessagesOTel, atrace.Drop()),
        atrace.WithAttributeRule(atrace.OperationInvokeAgent, atrace.AttrInputMessagesOTel, atrace.Drop()),
        atrace.WithAttributeRule(atrace.OperationInvokeAgent, atrace.AttrOutputMessagesOTel, atrace.Drop()),
    ),
)
```

If `trace.Start` is not used, call `atrace.SetSpanAttributePolicy(...)` before the first LLM invocation. `trace.Start` installs the policy only after tracer initialization succeeds; `clean()` restores the previous policy.

`MaxBytes` + `Omit()` example (limits attribute size; JSON paths still marshal):

```go
atrace.WithAttributeRule(atrace.OperationWorkflow, atrace.AttributeKey("gen_ai.workflow.request"),
    atrace.MaxBytes(16<<10), atrace.Omit(),
)
```

`Truncate` example (full marshal, limited export size):

```go
atrace.WithAttributeRule(atrace.OperationWorkflow, atrace.AttributeKey("gen_ai.workflow.response"), atrace.Truncate(64<<10))
```

### Compatibility

Drop/Omit/Truncate may prevent some backends from reconstructing structured full text from attributes. Opt in based on **the keys your backend actually reads** and your memory budget.

- On chat/generation spans, the Langfuse exporter reads `*.otel` first, then legacy `gen_ai.*.messages`, then `trpc.go.agent.llm_request` / `llm_response`. InvokeAgent only falls back from `*.otel` to legacy messages. If none of the applicable sources are present, Input/Output may be empty.
- Jaeger / generic OTLP usually display raw keys. The official GenAI field is `gen_ai.input.messages`; `*.otel` is a framework extension.
- When fanning out to Langfuse **and** Jaeger, do not Drop a family that either backend still needs.

## Advanced Features

### Custom Exporter

If you need to send observability data to a custom monitoring system:

```go
import (
    "go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
    "go.opentelemetry.io/otel/sdk/trace"
)

func setupCustomExporter() error {
    exporter, err := otlptracehttp.New(
        context.Background(),
        otlptracehttp.WithEndpoint("https://your-custom-endpoint.com"),
        otlptracehttp.WithHeaders(map[string]string{
            "Authorization": "Bearer your-token",
        }),
    )
    if err != nil {
        return err
    }
    
    tp := trace.NewTracerProvider(
        trace.WithBatcher(exporter),
    )
    
    // Set as the global TracerProvider.
    otel.SetTracerProvider(tp)
    
    return nil
}
```

## References

- OpenTelemetry documentation.
- tRPC-Agent-Go telemetry examples.

By using observability features properly, you can establish a complete monitoring system for Agent applications, discover and resolve issues in time, and continuously optimize system performance.
