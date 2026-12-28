# User Steer Example

This example demonstrates how to insert a new `role=user` message into the
same run while the agent is still working.

It uses the `runner.EnqueueUserMessage(...)` API.

The easiest mental model is:

- One assistant message is one round
- If that assistant message starts tool calls, the round is not done until
  all tool results for that message are finished
- The queued user message is inserted only between two rounds

In message form, the valid shape is:

```text
user(Q1)
assistant(tool_call)
tool(tool_response)
user(Q2, queued steer)
assistant(...)
```

If one assistant message emits multiple tool calls, the framework still waits
for the whole round:

```text
user(Q1)
assistant(tool_calls A, B)
tool(result A)
tool(result B)
user(Q2, queued steer)
assistant(...)
```

It does not insert in the middle of that tool round.

## Why this example exists

The common real-world case is:

1. A user asks a question
2. The model starts a tool call
3. Before the run finishes, the user sends an extra instruction
4. You want the same run to continue with that new instruction

Starting a second concurrent run for the same session can create ordering and
state problems. This example shows the simpler approach: queue the new user
message into the current run and let the framework insert it at the next round
boundary.

## What the demo does

- The initial user message asks for a short launch announcement
- The model must call `load_launch_brief`
- The tool waits for a short time to simulate a slow upstream service
- While the tool is still running, the demo queues another user message
- The run continues and the final answer reflects both the tool result and the
  queued instruction

## Prerequisites

- Go 1.24 or later for the `examples/` module
- `OPENAI_API_KEY`
- Optional `OPENAI_BASE_URL` for OpenAI-compatible endpoints

## Run It

```bash
cd examples/steer
export OPENAI_API_KEY="your-api-key"
go run .
```

If you want to use a different model:

```bash
go run . -model gpt-4.1-mini
```

If you want a wider timing window:

```bash
go run . -tool-delay=3s -steer-after=1500ms
```

## Expected Output Shape

You should see output similar to:

```text
[model] tool_call load_launch_brief args={"project":"Project Atlas"}
[steer] queued extra user message at 1s
[tool] result: {"project":"Project Atlas", ...}
[queue] persisted queued user message: Update the draft: ...
[assistant] ...
[run] runner completion
```

The important detail is the order:

- The extra user message is queued while the tool is still running
- The queued message is persisted only after that assistant round is complete
- The final assistant answer uses the queued instruction

## Production Note

This demo uses a timer to simulate “another user message arrives while the tool
is running”.

In production, the enqueue usually happens from another goroutine, request
handler, websocket callback, or stream consumer that already knows the active
`requestID`.

---

## Active Steering & Full Scenario Examples

[中文说明](README.zh-CN.md)

The root example uses **queued mode** by default. The examples below compare
it with **active steering** (`llmagent.WithInterruptOnUserMessage(true)`)
using an OpenAI-compatible provider.

`Q1` is the initial request and `Q2` through `Q4` are follow-up messages.
`M1` and `M2` are successive model calls. `R1` is the first answer. See the
[steering guide](../../docs/mkdocs/en/steering.md) for event ordering and
tool execution rules.

| Scenario | Directory & Command | Mode | Trigger Timing | Expected Result |
| --- | --- | --- | --- | --- |
| Queued safe boundary (basic) | `.` (`go run .`) | Queued | While tool runs | Queued message is consumed only after the tool round completes; single Run. |
| Preflight rebuild | [preflight](preflight/README.md) (`go run . -check`) | Active | During model selection (`WithModelSelector`) before `BeginModel` | Rebuilds request before `callLLM`: 1 real LLM call carries `Q1 + Q2`, `0` `model.interrupted`, does not consume `MaxLLMCalls`. |
| Interrupt before first response (streaming) | [before_response](before_response/README.md) (`go run . -check`) | Active | HTTP `WroteRequest` before first chunk | Cancels in-flight request, emits 1 `model.interrupted`, consumes `Q2`, M2 carries `Q1 + Q2` in same Run. |
| Interrupt before first response (non-streaming) | [before_response](before_response/README.md) (`go run . -check -stream=false`) | Active | HTTP `WroteRequest` before non-stream response | Same preemption & replacement semantics for `Stream: false`. |
| Mid-stream interrupt (discard partial) | [stream](stream/README.md) (`go run . -check`) | Active | First visible assistant text delta | Cancels M1, emits 1 `model.interrupted`, drops partial draft from M2 history, M2 carries `Q1 + Q2`. |
| Mid-stream interrupt (persist partial) | [stream](stream/README.md) (`go run . -check -persist-partial`) | Active | First visible assistant text delta | Persists partial text to session with `reason: "user_input"` (visible in M2) without emitting a duplicate `Done=true` assistant event before `model.interrupted`. |
| Queued final-response follow-up | [stream](stream/README.md) (`go run . -check -interrupt=false`) | Queued | First visible assistant text delta | M1 completes `R1` naturally, `0` `model.interrupted`, M2 follows up in the same Run with `Q1 -> R1 -> Q2`; post-close enqueue returns `ErrRunNotFound`. |
| Pre-admission tool-batch interrupt (`[A, B]` -> `A`) | [tool_batch](tool_batch/README.md) (`go run . -check -before-admission`) | Active | `AfterModel` before Flow commits `[A, B]` | Old `[A, B]` runs `0` times, emits 1 `model.interrupted`, M2 receives `Q1 + Q2` with no old calls/results and runs only `A` (`B=0`). |
| Post-admission single tool | [tool_batch](tool_batch/README.md) (`go run . -check -calls=1`) | Active | Inside tool `A` | Accepted tool finishes and persists before `Q2` is consumed; `0` `model.interrupted`. |
| Post-admission queued single tool | [tool_batch](tool_batch/README.md) (`go run . -check -calls=1 -interrupt=false`) | Queued | Inside tool `A` | Baseline queued-mode tool boundary; `0` `model.interrupted`. |
| Post-admission serial merged batch | [tool_batch](tool_batch/README.md) (`go run . -check -calls=3`) | Active | Inside tool `A` of `[A, B, C]` | `A`, `B`, `C` each run once; 1 merged `tool.response` event; all 3 results precede `Q2` in M2. |
| Post-admission serial per-call batch | [tool_batch](tool_batch/README.md) (`go run . -check -calls=3 -per-call`) | Active | Inside tool `A` of `[A, B, C]` | `A`, `B`, `C` each run once; 3 per-call `tool.response` events; all 3 results precede `Q2` in M2. |
| Post-admission parallel merged batch | [tool_batch](tool_batch/README.md) (`go run . -check -calls=3 -parallel`) | Active | Inside tool `A` of `[A, B, C]` | Concurrent execution; 1 merged `tool.response` event; all 3 results precede `Q2` in M2. |
| Post-admission parallel per-call batch | [tool_batch](tool_batch/README.md) (`go run . -check -calls=3 -parallel -per-call`) | Active | Inside tool `A` of `[A, B, C]` | Concurrent execution; 3 per-call `tool.response` events; all 3 results precede `Q2` in M2. |
| Multi-input FIFO | [multi_input](multi_input/README.md) (`go run . -check -calls=1`) | Active | Inside tool `A` | `Q2`, `Q3`, `Q4` consumed once in exact FIFO order after tool batch. |
| Withdraw before consumption | [multi_input](multi_input/README.md) (`go run . -check -calls=1 -withdraw`) | Active | Inside tool `A` | `CancelQueuedUserMessages` discards pending message before `Q2..Q4` are enqueued; withdrawn text never enters M2. |
| Steer then explicit Run cancel | [cancel](cancel/README.md) (`go run . -check`) | Active | Delta triggers `Q2`; HTTP `WroteRequest` of M2 triggers `Cancel` | M1 interrupted by `Q2`, M2 cancelled explicitly (`context.Canceled`), no M3, 1 `runner.completion`. |
| Interactive terminal chat | [chat](chat/README.md) (`go run . -timeout=30m`) | Active | Live terminal input | Concurrent read/write, mid-stream & tool-boundary steering, `/cancel`, `/quit`, and safe next-Run handoff after channel close on `ErrRunNotFound`. |

### Real-Provider Smoke Matrix

From the repository root, run the full 16-case automated real-provider matrix
against any OpenAI-compatible env file (exporting `OPENAI_API_KEY`, optional
`OPENAI_BASE_URL`, and `MODEL_NAME` or `OPENAI_MODEL`):

```bash
bash examples/steer/smoke.sh --env-file /path/to/provider.sh --repeat 3 --timeout 120s
```

- The script sources `--env-file` inside its own shell, pins `-model` to
  `MODEL_NAME` (falling back to `OPENAI_MODEL`), builds each automatic binary
  once, and runs all 16 configurations per iteration.
- Logs are saved to a temporary directory (or `--output-dir`) with
  `OPENAI_API_KEY` and `OPENAI_BASE_URL` redacted, plus a machine-readable
  `summary.json`.
- Any missed target phase, missing tool batch, provider error, or failed
  invariant fails the run immediately (no silent skip or mock fallback).
- For offline unit checks without contacting a provider, run:
  ```bash
  (cd examples && go test -race ./steer/...)
  ```

### Queued vs Active A/B Performance Benchmark

Run the alternating A/B latency and wasted-work benchmark across 7 scenarios
(`stream_long`, `before_nonstream`, `before_stream`, `preflight_rebuild`,
`tool_before_admission`, `tool_after_admission`, `no_steer_baseline`):

```bash
bash examples/steer/benchmark.sh --env-file /path/to/provider.sh --rounds 3 --warmup 1 --timeout 120s
```

- Odd/even rounds swap queued vs active execution order to reduce provider load
  drift, pin `temperature=0`, and report median `(min-max)` across rounds in
  both Markdown (`report.md`) and JSON (`results.json`) with credentials
  redacted.
- Pass `--scenarios stream_long,preflight_rebuild` to benchmark a subset.
- See Section 11 of the [steering guide](../../docs/mkdocs/en/steering.md#steering-performance)
  for sample real-provider measurements and local deterministic framework
  benchmarks.
