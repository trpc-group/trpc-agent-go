# Cancel During In-Flight Tool Execution Example

This example demonstrates canceling an `LLMAgent` run while parallel slow tools are still executing, using both:

1. `runner.ManagedRunner.Cancel(requestID)` (e.g. a user clicking "Stop" in a UI).
2. `context.WithTimeout` (e.g. an upstream request deadline expiring).

## Why this scenario matters

When a run is canceled, `runner`'s event loop exits immediately and calls `invocation.CleanupNotice(ctx)`. Meanwhile, in-flight tool goroutines may finish shortly afterward and still create derived invocation views (`invocation.View()` / `invocation.Clone()`) while assembling tool result events or state-delta snapshots.

This example uses a self-contained stub `model.Model` (no external API keys required) and waits for both in-flight tool callbacks and the underlying agent flow post-processing to finish before exiting. It illustrates the end-to-end cancellation scenario under `go run -race .`; deterministic unit-level race regression coverage lives in `agent/invocation_notice_race_test.go`.

## Run it

```bash
cd examples/canceltool
go run -race .
```

## See also

- `examples/cancelrun` (interactive context cancellation)
- `examples/managedrunner` (managed cancellation and run status)
