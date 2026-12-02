# Cancellation and Context Propagation

## Overview and Design Principles

tRPC-Agent-Go uses Go's standard `context.Context` to signal that work should stop.
Cancellation is **cooperative**: the framework, model adapters, tools, and application
callbacks all observe the context passed to them. Calling `cancel()` signals that new
work should not start and in-flight work should wind down; it does not forcibly kill
goroutines or automatically roll back completed external writes.

In practice, four stages are independent:

1. **Cancellation requested**: the caller invokes `cancel()`, calls
   `ManagedRunner.Cancel(requestID)`, or reaches a context deadline.
2. **Public output closed**: the event channel returned by `Runner.Run` closes.
3. **Underlying work finished**: model streams, tool calls, or background I/O actually exit.
4. **Result durably persisted**: the session store confirms appending the event.

None of the first three stages alone proves that any subsequent stage has finished.
Around this reality, the framework's cancellation design follows three principles:

- **Reject before admission**: once the effective context is already cancelled, reject
  new model or tool dispatch before it starts so unnecessary work and side effects are
  avoided.
- **Preserve cleanup after start**: once a tool or model call has started, keep the
  existing callback chain and error-handling semantics intact.
- **Single context authority**: the effective context passed to an operation governs its
  dispatch. Explicit context replacement by callbacks is respected without keeping an
  earlier context as a hidden extra veto.

!!! note "Behavior change"
    At framework dispatch boundaries, an already-cancelled effective context rejects
    tool or model execution. This changes the earlier no-retry tool path, which could
    previously invoke a tool with an already-cancelled context.

---

## Core Rules

The cancellation and context-propagation contract comes down to four rules:

1. **The effective context controls subsequent dispatch**
   A non-nil `BeforeModelResult.Context` or `BeforeToolResult.Context` replaces the
   context for subsequent operations along that callback/execution path; a nil `Context`
   leaves it unchanged. Other callback results with a `Context` field follow their
   documented scope. Replacing a context only affects that downstream path and does not
   rewrite contexts already held by callers, sibling tasks, or the outer Runner.
2. **Admission checkpoints reject already-cancelled work**
   The framework checks the current effective context before admitting work, after
   waiting for a concurrency slot (releasing acquired capacity if dispatch stops), after
   callbacks and permission checks, and immediately before invoking a model/tool adapter
   or starting a new retry attempt. LLMFlow (model and tool) and Graph paths follow the
   same rule.
3. **`AfterTool` is bounded by whether the first attempt started**
   `AfterTool` is not a general `finally` hook paired with `BeforeTool`. If cancellation
   rejects a call before its first attempt starts, `AfterTool` does not run. Once an
   attempt starts, cancellation during execution, stream consumption, or retry waiting
   preserves the existing `AfterTool` callback chain.
4. **Batch deadlines and explicit cancellation finalize differently on the merged-result path**
   On the LLMFlow merged-result path, explicit cancellation (`context.Canceled`) stops
   new dispatch without enabling the sequential merged-result persistence fallback. On
   the sequential merged-result path, when the **batch context itself** reaches
   `context.DeadlineExceeded` and rejects a later tool before it starts, completed
   results are retained alongside synthesized error messages for unstarted calls and
   flow through the normal `AfterToolMessages` and bounded deadline-persistence
   fallback path. Per-call tool result publication keeps its existing terminal
   round-event and state finalization behavior unchanged.

---

## How the Mechanisms Work

### Dispatch Admission Checkpoints

The framework checks the effective context at these boundaries:

| Checkpoint | Cancellation behavior |
| --- | --- |
| Before admitting work or running before callbacks | Check the incoming context and reject immediately if already cancelled. |
| After acquiring or waiting for a concurrency slot | Check the current context; if cancelled, release capacity immediately and stop dispatch. |
| After before callbacks and permission checks, before execution | Check the current effective context, including any explicit callback replacement. |
| Before invoking a model/tool adapter or starting a retry attempt | Recheck after extension/capability preparation; reject if the effective context is cancelled. |

These checks do not make cancellation atomic with external I/O, and they do not promise
that callbacks run once admission has already failed.

### Effects of Replacing a Context in Callbacks

Returning a replacement context from a callback directly controls cancellation
propagation and value lookup (following Go's [context package](https://pkg.go.dev/context)
semantics):

| Context returned by callback | Inherits input cancellation/deadline? | Retains input context values? |
| --- | --- | --- |
| `ctx` or `nil` (no replacement) | Yes | Yes |
| `context.WithValue(ctx, key, value)` | Yes | Yes (with the selected key added or overridden) |
| Child from `context.WithCancel(ctx)` | Yes (also independently cancellable) | Yes |
| Child from `context.WithTimeout(ctx, d)` | Yes (cannot extend an earlier parent deadline) | Yes |
| `context.Background()` / `context.TODO()` | No | No |
| `context.WithoutCancel(ctx)` | No (the parent deadline is also removed) | Yes |

Keep two caveats in mind when detaching from the incoming context:

- **Metadata loss**: returning `Background` or `TODO` discards request-scoped tracing,
  invocation, tool-call ID, and other framework values carried by the input. Some paths
  restore specific values, but there is no general guarantee that all metadata is
  restored.
- **Lifecycle ownership**: `WithoutCancel` preserves value lookup while removing
  cancellation and deadlines (its `Done` channel is `nil` until a new cancellable child
  is created). Detaching affects only work that receives the new context. The outer
  Runner can still observe its own cancellation and close public output; do not infer
  that it will keep waiting for, collecting, or persisting detached work. The
  application owns timeouts, cleanup, result handling, and background goroutines for
  detached operations.

### Tool Callback Lifecycle (`BeforeTool` / `AfterTool`)

Whether `AfterTool` runs depends on where cancellation occurs:

```mermaid
flowchart LR
    A["Tool dispatch entry"] -->|"ctx cancelled / queued cancel"| X1["Return cancellation error (skip BeforeTool and AfterTool)"]
    A --> B["BeforeTool and permission checks"]
    B -->|"Callback error / custom result / denied"| X2["Existing early return (no paired AfterTool guarantee)"]
    B --> C{"Effective ctx check"}
    C -->|"Cancelled before first attempt"| X3["Admission rejected (skip AfterTool)"]
    C -->|"Live"| D["First tool attempt starts"]
    D -->|"Success / error / execution, stream, or retry cancelled"| E["Continue AfterTool callback chain"]
```

| Situation | `AfterTool` behavior |
| --- | --- |
| Cancelled before admission, while queued for concurrency capacity, or after before callbacks/permission checks but before the first tool attempt | Return the cancellation error without entering `AfterTool`. |
| Before callback returns an error or custom result, or permission check denies/fails | Preserve existing early return; no paired `AfterTool` guarantee. |
| First tool attempt started and then returned an error (including cancellation), or cancellation stopped stream consumption or later retries | Continue the existing `AfterTool` callback chain with the result and error. |

Keep in mind:

- Plugin overrides and callback errors can still short-circuit the `AfterTool` chain.
- The error value alone cannot distinguish pre-start rejection from a tool returning the
  same cancellation error after starting.
- Reaching `AfterTool` does not imply successful execution; inspect its result and error
  before performing success-dependent work.

### Retaining Completed Results on Sequential Batch Deadlines

On the **LLMFlow sequential merged-result path**, suppose the model requests tools A and
B in one turn: A finishes, and then the batch context itself reaches
`context.DeadlineExceeded`, rejecting B before its first attempt.

The framework runs the following finalization sequence:

1. **Keep completed results**: retain A's result, `StateDelta`, and native provider
   payloads (such as Responses continuation data).
2. **Synthesize ordinary error messages for unstarted calls**: append an ordinary tool
   error message (`Error: tool call not executed: context deadline exceeded`, with no
   `StateDelta`) for B and every remaining unstarted call in the batch. Synthesizing
   these messages does **not** invoke B, run its `AfterTool` or post-tool-result hooks,
   collect its `StateDelta`, or schedule a retry. In LLMFlow `ExecutionTrace`, all
   admission-rejected unstarted calls consistently record the fixed
   `Error: tool call not executed: ...` prefix (with arguments and output omitted, and
   preserved rather than overwritten as a generic execution failure when rewriting
   fails), distinguishing them from executed failures while preserving timeout vs.
   cancellation causes (Graph keeps its own pre-execution trace recording). Calls that
   already started and returned a cancellation error keep their ordinary
   execution-error behavior.
3. **Run normal `AfterToolMessages` rewriting**: pass the merged event (A's result
   plus synthesized error messages for unstarted calls) through `AfterToolMessages` on
   the original batch context, keeping the same hook-context semantics as all other
   `AfterToolMessages` call sites.
4. **Bounded persistence and failure safeguards**:
   - If rewriting succeeds, persistence runs through the existing bounded-timeout
     fallback (a single bounded finalization budget; best-effort, as persistence itself
     can fail). When persisted, the next model request can use A's rewritten result and
     see why B did not execute, with every tool call paired to a tool message.
   - If `AfterToolMessages` fails (including hooks that reject an expired context), raw
     unapproved messages are **not** persisted, and execution trace records for
     completed tools retain only identity and success/failure metadata (omitting
     arguments, output, and raw error text).

Comparison across related termination cases on the merged-result path:

| Scenario (merged-result path) | Blocks remaining unstarted calls | Runs `AfterToolMessages` | Batch `StateDelta` & persistence fallback | ExecutionTrace for prior completed tools |
| --- | --- | --- | --- | --- |
| Batch deadline (`DeadlineExceeded`, sequential merged-result path, ≥1 completed tool) | Yes | Yes (original batch ctx) | Bounded best-effort persistence if rewrite succeeds; skipped on rewrite error | Rewritten output on success; metadata-only on rewrite failure |
| Explicit batch cancellation (`context.Canceled`, merged-result path) | Yes | No | No (no batch `StateDelta`, no emit/persist of merged result) | Identity and success/failure metadata only (arguments, output, raw error omitted) |
| Callback child-context cancel/deadline (batch context still live) | Yes (ends invocation) | No | No | Identity and success/failure metadata only (arguments, output, raw error omitted) |
| Callback-local I/O timeout while effective context stays live | No (ordinary tool error for that call) | Normal batch flow | Normal batch flow | Normal tool error trace |

Additional contract notes:

- **Internal error vs. public event stream**: internal handlers preserve the underlying
  cancellation cause, but `FunctionCallResponseProcessor.ProcessResponse` does not
  return a Go error to public callers. The public event stream may contain an error
  event with the error text rather than a Go `context.Canceled` or
  `context.DeadlineExceeded` sentinel, and delivery of that event is not guaranteed
  after the context ends.
- **Per-call tool result publication and existing finalization**: eligible when the
  per-call option is enabled, there is more than one tool call, there is no deferred or
  external call, and no called `LongRunner` returns `LongRunning() == true`. When
  eligible, both sequential and parallel execution publish results individually and
  retain their existing round-finalization behavior (including attempting to persist
  the terminal error event carrying aggregated `StateDelta` for already-published tools
  and the incomplete-round marker on cancellation); otherwise the merged-result path
  runs.
- **Graph scope**: these LLMFlow deadline-retention rules do not establish Graph
  checkpoint or Resume guarantees.

---

## Common Patterns and Examples

### 1. Request cancellation and drain the event channel

Pass a cancellable context to `Runner.Run`, call `cancel()` when stopping, and **keep
reading from `events` until the channel closes** (exiting the reader loop alone does not
request cancellation and may block producers):

```go
ctx, cancel := context.WithCancel(context.Background())
defer cancel()

events, err := r.Run(ctx, "user", "session", model.NewUserMessage("hello"))
if err != nil {
    return err
}

// Request cancellation when the caller wants to stop.
cancel()
for range events {
    // Drain events until the public output channel closes.
}
```

For request-ID control, pass `agent.WithRequestID(requestID)` to `Run` and call
`runner.ManagedRunner.Cancel(requestID)`. Its boolean return indicates only whether a
registered cancel function was found and invoked—not that tools have exited or results
have been persisted. An expired deadline also cancels the context with
`context.DeadlineExceeded`. See [Runner](runner.md) for request-ID control and
[AG-UI cancellation](agui/cancel.md) for the server route.

### 2. Propagate request metadata while preserving cancellation

Derive from the callback's input `ctx` using an application-defined key type for
request-scoped values. If no context change is needed, return `nil, nil` to keep the
incoming context:

```go
type requestTagKey struct{}

modelCallbacks := model.NewCallbacks().RegisterBeforeModel(
    func(ctx context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
        return &model.BeforeModelResult{
            Context: context.WithValue(ctx, requestTagKey{}, "checkout"),
        }, nil
    },
)

toolCallbacks := tool.NewCallbacks().RegisterBeforeTool(
    func(ctx context.Context, args *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
        return &tool.BeforeToolResult{
            Context: context.WithValue(ctx, requestTagKey{}, "checkout"),
        }, nil
    },
)
```

Attach these via `llmagent.WithModelCallbacks(modelCallbacks)` and
`llmagent.WithToolCallbacks(toolCallbacks)`.

### 3. Bound callback-local I/O without shortening downstream lifetime

When only a callback's permission check or external lookup needs a shorter timeout,
create a child context scoped to that call and leave the incoming context unchanged for
the actual tool call:

```go
toolCallbacks.RegisterBeforeTool(
    func(ctx context.Context, args *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
        checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
        defer cancel()

        if err := check(checkCtx); err != nil {
            return nil, err
        }
        return nil, nil
    },
)
```

!!! warning "Do not return a child context whose cancel is deferred in the callback"
    Never return `checkCtx` in `BeforeToolResult.Context` while also calling
    `defer cancel()` in the same callback: the defer fires as soon as the callback
    returns, handing downstream execution an already-cancelled context. A timeout that
    must span later execution needs an owner whose lifetime covers that execution.

### 4. Keep cancellation on ordinary work; detach only bounded cleanup

Local releases such as unlocking a mutex rarely need a context. Cleanup that must
perform I/O after cancellation can use `context.WithoutCancel(ctx)` with a short timeout
strictly inside cleanup, without returning that detached context to the normal chain:

```go
toolCallbacks.RegisterAfterTool(
    func(ctx context.Context, args *tool.AfterToolArgs) (*tool.AfterToolResult, error) {
        cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
        defer cancel()

        if err := cleanup(cleanupCtx); err != nil {
            return nil, err
        }
        return nil, nil
    },
)
```

!!! note "Resource cleanup ownership"
    This pattern applies only when execution reaches `AfterTool`. Release callback-local
    resources with `defer` inside the same callback, and normally acquire/release
    per-call resources inside the tool or a wrapper that owns the call. Do not acquire a
    resource in `BeforeTool` assuming `AfterTool` will always release it; if a resource
    must span callbacks, its owner must handle every early-return path too. Choose how
    to report or absorb cleanup errors according to application policy.

### 5. Let an entire run outlive parent cancellation

When an entire run should continue after an HTTP connection drops, use the standard
Runner options instead of replacing the context inside a single callback:

```go
events, err := r.Run(
    ctx, "user", "session", model.NewUserMessage("prepare a report"),
    agent.WithRequestID("report-123"),
    agent.WithDetachedCancel(true),
    agent.WithMaxRunDuration(30*time.Second),
)
```

Runner detaches from parent cancellation while applying the earlier of the original
parent deadline and `MaxRunDuration`. Explicit `ManagedRunner.Cancel` still cancels the
registered run context, and a consumer must continue draining `events`. These controls
propagate along derived child contexts unless a downstream callback explicitly breaks
that chain.

---

## Boundaries and Tool Author Guidelines

- **What cancellation does not guarantee**:
  - Already-running non-cooperative code may continue executing.
  - Cancelling a model stream closes local output but does not prove remote inference or
    billing stopped immediately.
  - Replacing a context does not authorize replaying a previous tool call whose outcome
    is unknown.
- **Guidelines for tool authors**:
  - Check `ctx.Err()` on the effective context before performing side effects.
  - Pass `ctx` to HTTP, RPC, database, and other I/O calls, and select on `ctx.Done()`
    during long waits.
  - Use idempotency keys or an outcome query before retrying external writes.

!!! note "Optional live-provider validation (for contributors)"
    Normal tests do not call paid providers. To opt in against an OpenAI-compatible
    endpoint, set `OPENAI_BASE_URL`, `OPENAI_API_KEY`, and `MODEL_NAME`, then run:

    ```sh
    TRPC_CANCEL_LIVE=1 go test ./runner -run '^TestCancellationLive_' -v -count=1 -timeout=5m
    ```

    The probes use only a local counter as a tool side effect to verify that a cancelled
    effective context blocks tool and `AfterTool` execution and that cancelling a model
    stream closes output. They do not prove remote termination, rollback, or billing
    behavior. Keep credentials out of test logs.

## Durable tool execution evidence

`runner.WithToolExecutionTracking(true)` opts LLMAgent tools into synchronous
admission/outcome recording, independently of batch or per-call result events.
The default is disabled. The SessionService interface is unchanged. Framework
state keys under `__tool_execution_v1/` contain versioned round snapshots linked
to the exact source event, request, invocation and call IDs. They include the
original response, arguments, rendered results and admitted raw attempt count.
Reused call IDs in different rounds do not overwrite each other.

The existing contentless state-update protocol persists these snapshots even
when a backend excludes such events from its conversation event list. Therefore
records do not become model messages, trigger summaries or alter the legacy
last-event Resume boundary. Keep this namespace when backing up session state;
its retention and sensitivity follow the session, including tool arguments and
results. This is a recovery snapshot, not an append-only audit log.

Before callbacks or tool dispatch, admission must be acknowledged by storage.
Each callable retry/stream admission is also recorded. A failed write prevents
that dispatch. A persisted intent with no complete result means the operation
**may have executed**. Callback short circuits count as admitted work because
callbacks can have side effects. Rendering failure, cancellation errors and
long-running tools without a final result remain unknown. Successful results
can be recorded after output closure with an independent one-second context.
Stores must honor context deadlines; the framework cannot interrupt a backend
that ignores them. Absence of evidence does not prove absence of execution.

This option covers LLMAgent's standard tool processor, not custom agent tasks
or Graph checkpoint recovery. Tracking adds synchronous storage operations to
tool dispatch; it does not provide external exactly-once execution.

## Cancellation finalization

When execution tracking is enabled, normal event persistence, explicit-cancel
fallback and deadline fallback share a per-run coordinator. Completion notices
are checked against the actual append result. A one-second independent context
allows a completed tool response to be saved after cancellation. Repeated
submissions of the same event ID share the first append acknowledgement; an
ambiguous failure is retained and not automatically retried. This is local
submission deduplication, not backend exactly-once persistence.

Session restoration and framework event appends are serialized within this
Runner. Starting another run advances its session generation. A stale run's
late result retains its original IDs and result text; application StateDelta
is retained in `trpc_agent.stale_state_delta.v1` audit metadata instead of
applying over the newer state. A unique `__tool_stale_state_v1/<event-id>`
state key also retains that audit delta when a backend omits contentless events.
Unique execution-record keys still update the
old run's evidence. Unknown routed sessions are first claimed on append; a
session already owned by another generation is treated conservatively as stale.
Generation metadata lasts for this Runner's lifetime.

This cannot fence writes made directly by a user tool or another Runner/process.
For those, use backend conditional updates and external idempotency. It also
does not restart the old model loop or send late events to closed output.

## Observe and wait for execution settlement

With tracking enabled, type-assert the returned Runner to the optional
`runner.ExecutionObserver`. `ExecutionStatus(requestID)` reports cancellation
requested, output closed, upstream execution settled, active logical tools and
any failed/uncertain persistence acknowledgement separately. `WaitExecution`
waits using the caller's own context; timing out only stops the wait. A successful
wait can still return a status with `PersistenceError`.

`Cancel` remains a fast request, and `ManagedRunner` is unchanged. A tool that
ignores context can keep execution unsettled after public output closes. The
observer continues draining the agent's event channel until it closes. Custom
agents must keep that channel open until their workers finish; the framework
cannot observe hidden goroutines or remote operations. `Close` requests
cancellation and releases owned services; it does not wait for arbitrary tools.
Wait before Close when acknowledged finalization is needed.

Snapshots last up to ten minutes after settlement, with a maximum of 128 tracked
runs per Runner. Capacity evicts the oldest settled snapshot; if all slots are
unsettled, new tracked runs fail explicitly. Request IDs cannot be reused while
a snapshot is retained. Unknown, disabled or expired observation returns false;
waiting returns `ErrExecutionNotFound`. Observation is in memory; durable tool
records are the source for restart recovery.

## Next-turn history after interrupted tools

For rounds carrying version-1 evidence, ordinary history projection fills only
missing tool results after branch, history-window and summary-cutoff selection.
Real completed sibling results are retained even when the batch was never
emitted. Not-dispatched and admitted/unknown calls receive explicit `[framework]`
explanations, including the possibility of side effects or still-running work.
Existing actual results take precedence. Projection does not execute tools or
write synthetic responses back into session history/state.

Source event IDs associate rounds, so reused call IDs do not borrow another
round's results. Retained evidence does not resurrect events excluded by the
caller-selected history window. Old sessions without records keep their prior
projection behavior. Malformed/unsupported evidence fails explicitly.

Opaque native ProviderData is not rewritten. When a selected native tool round
is missing actual persisted responses, projection emits a
`tool_history_projection` error describing incomplete native history and stops
before the model call. Complete native rounds keep their existing adapter
validation. Provider-specific native recovery is outside this series.

## Safe tool Resume and migration

`agent.WithResume(true)` uses recorded facts when available. Completed/failed
calls are reused through history; only `not_started` calls execute. Dispatched,
in-flight and unknown outcomes produce a `tool_resume` error before any tool or
model call. An ordinary new prompt does not replay tools. Recorded native
pending tools require provider-specific recovery and are rejected before work.

Recorded Resume requires `runner.WithToolExecutionTracking(true)`. The Runner
claims a round and rereads its state before deciding, preventing concurrent
Resume requests on that Runner from dispatching the same pending call from
stale snapshots. The original round identity stays stable; each new admission
records its current request/invocation owner. These are Runner-local claims,
not distributed leases: do not concurrently recover one session from multiple
Runner instances without storage-level coordination.

For old sessions, `WithResume(true)` retains its legacy last-event behavior.
Add `agent.WithStrictToolResume(true)` to reject pending legacy calls that lack
evidence. This flag has no effect without Resume; newly recorded rounds always
use conservative recovery. A caller must reconcile external effects before
explicitly starting a new operation after an unknown outcome. No option in this
series silently retries unknown writes.

**Storage requirement:** crash-safe admission requires AppendEvent to apply
state synchronously and acknowledge storage errors. Disable asynchronous
persistence (for example, SQLite `WithEnableAsyncPersist(false)`). A queue-accept
acknowledgement is insufficient: after a crash it could leave an older
`not_started` snapshot. Generic SessionService implementations cannot be
introspected to enforce this requirement. In-memory storage only supports
same-process recovery, and even synchronous storage does not provide external
exactly-once effects or undo writes already made by tools.

The E2E SQLite test closes and reopens the database and creates a fresh Runner:
a completed A is not replayed, only pending B executes, and an intent without
an outcome blocks the entire recovery round. Live Hunyuan tests additionally
validate the model request after safe continuation.

---

## Related Documentation

- [Callbacks](callbacks.md)
- [Runner](runner.md)
- [Error Handling](error-handling.md)
- [AG-UI Cancellation Route](agui/cancel.md)
