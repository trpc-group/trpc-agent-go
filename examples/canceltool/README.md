# Cancel During In-Flight Tool Execution Example

This example demonstrates canceling an `LLMAgent` run while parallel slow tools are still executing, using both:

1. `runner.ManagedRunner.Cancel(requestID)` (e.g. a user clicking "Stop" in a UI).
2. `context.WithTimeout` (e.g. an upstream request deadline expiring).

## Why this scenario matters

When a run is canceled, `runner`'s event loop exits immediately and calls `invocation.CleanupNotice(ctx)`. Meanwhile, in-flight tool goroutines may finish shortly afterward and still create derived invocation views (`invocation.View()` / `invocation.Clone()`) while assembling tool result events or state-delta snapshots.

This example uses a self-contained stub `model.Model` (no external API keys required) and waits for both in-flight tool callbacks and the underlying agent flow post-processing to finish before exiting. It illustrates the end-to-end cancellation scenario under `go run -race .`; deterministic unit-level race regression coverage lives in `agent/invocation_notice_race_test.go`.

For example, if a user resumes a lookup for order A and then starts a lookup for
order C with the same tool call ID, a late result from the resumed lookup stays
with A. The [Runner regression test](../../runner/interrupted_tool_calls_test.go)
checks the history both before and after C finishes. It also covers the case
where C and its retry both return. The model sees the first saved result for C,
and the outcome of A remains unknown. Use an idempotency key before retrying a
tool that can change external state.

## Run it

```bash
cd examples/canceltool
go run -race .
```

## Continue after stopping

Send a new user message on the same session to ask what happened. For ordinary
multi-tool rounds, pass `agent.WithToolResultEventPerCallEnabled(true)` to the
**initial** Run to make completed results available before the batch finishes.
The next model request can then include the saved results and an unknown
outcome for each missing result. The framework does not save those placeholders
as tool output. See [Runner](../../docs/mkdocs/en/runner.md#continue-the-conversation-after-stopping-a-tool).

## See also

- `examples/cancelrun` (interactive context cancellation)
- `examples/managedrunner` (managed cancellation and run status)
