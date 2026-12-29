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

## Continuing the conversation

Send a new message in the same session to ask about progress. If the run
stopped before both lookups returned, the model can see only saved results.
Use `agent.WithToolResultEventPerCallEnabled(true)` on the initial run to save
each result as it arrives. The next model request marks missing outcomes as
unknown. These placeholders never enter the session.

An [overlapping retry test](../../runner/tool_replay_test.go) shows how two
lookups can share a tool call ID without sharing a result. Explicit resume
can still execute the tool again.

## See also

- `examples/cancelrun` (interactive context cancellation)
- `examples/managedrunner` (managed cancellation and run status)
