# Mid-Run Steering Design & Guide

> Scope: Runner-managed non-graph `LLMAgent` runs (covering streaming and non-streaming requests, channel-based and iterator-based models). **Queued mode** is the default; **active mode** is opt-in via `llmagent.WithInterruptOnUserMessage(true)`.

---

## 1. When Does "Do Not Call Tool B" Take Effect?

Suppose task T can use two independent tools A and B, and the user sends two messages within the same Run:

| Input | User Instruction |
| --- | --- |
| Initial request | Complete task T using tool A and tool B. |
| Mid-run steering | Use only tool A to complete task T; do not call tool B. |

Suppose the model requests both tools in a single response, denoted `[A₁, B₁]`. **If `A₁` is already running and `B₁` is still queued when the correction arrives, can the framework keep `A₁`'s result and skip `B₁`?**

**No — accepted batches are not split.** Once Flow accepts `[A₁, B₁]`, both calls execute under their original rules. The steering input is queued immediately and consumed on the next round after the entire batch's results have been persisted. Even if `B₁` has not started yet, an ordinary steering message does not suppress its side effects.

**Steering** lets a user append or revise instructions within an active Run while preserving completed work, the original `requestID`, root `invocationID`, session, event stream, and remaining budgets. The two modes differ during request preparation and model generation:

- **Queued mode (default):** Drains queued messages at the start of each round. Input arriving after the drain waits for the next round; the in-flight request, model generation, and tool batch proceed unchanged.
- **Active mode (`llmagent.WithInterruptOnUserMessage(true)`):** Rechecks the queue right before registering a model call, and allows queued input to cancel an uncommitted model generation. Once a complete tool-call batch (or provider-native action response) is accepted, active mode behaves identically to queued mode and waits for the entire batch to finish and persist before consuming queued input.

Three moments define the exact boundaries:

1. **Registering a model call (`BeginModel`):** After preparing request input and before incrementing `MaxLLMCalls` or invoking callbacks, Flow checks the queue under the queue mutex and installs the cycle identity and cancel function.
2. **Committing a model response (`Cycle.Accept`):** After `AfterModel` callbacks, argument repair, and validation succeed — and immediately before publishing the completed response — Flow atomically decides to adopt it. For responses with tool calls or provider-native actions, this step **accepts the tool batch** and locks in every call in that batch.
3. **Committing the whole tool batch:** All tools (or native actions) in the accepted batch finish and persist their paired results so the next model request reads every call with its result. Per-call result streaming can deliver events incrementally to the client without starting the next model call early.

In the table below, `U` is the user's correction and `M₁`, `M₂` are successive model calls (`M₁` may request tools or return a plain final answer `R₁`). Assume a single valid, unwithdrawn message, sufficient call budget, and no Run cancellation, deadline, or fatal error:

| When `U` Is Submitted | Active Mode Handling | Call Carrying `U` | Relevant Model Input |
| --- | --- | --- | --- |
| Before round-start drain | Drains `U` in FIFO order and prepares request | `M₁` | Initial instruction, `U` |
| After drain, during preparation, before registering `M₁` | Preflight recheck sees `U`, skips stale request, loops to drain `U` and rebuild | `M₁` | Initial instruction, `U` |
| After registering `M₁`, while sending or waiting for first response | Marks `M₁` preempted and cancels its sub-context; re-requests after exit | `M₂` | Initial instruction, `U` |
| `M₁` is still streaming and `[A₁, B₁]` is not yet accepted | Aborts old generation, emits `model.interrupted`, re-requests with `U` | `M₂` | Initial instruction, `U` (no old calls or results) |
| `[A₁, B₁]` accepted, neither tool has started | Executes both under original rules | `M₂` | Initial instruction, `[A₁, B₁]` + both results, `U` |
| `A₁` running or finished, `B₁` still queued | Continues executing `B₁`, waits for batch completion | `M₂` | Initial instruction, `[A₁, B₁]` + both results, `U` |
| Both `A₁` and `B₁` have started | Waits for batch completion | `M₂` | Initial instruction, `[A₁, B₁]` + both results, `U` |
| `M₁` returned plain answer `R₁`, Flow has not committed `R₁` | Invalidates `M₁`, re-requests with `U` | `M₂` | Initial instruction, `U` (without `R₁`) |
| `R₁` committed, `U` enqueued before queue closes | Keeps `R₁`, runs a follow-up round in the same Run | `M₂` | Initial instruction, `R₁`, `U` |
| `R₁` committed, queue closed, before client receives `runner.completion` | Rejects `U` with `runner.ErrRunNotFound` | None | No further model call in this Run |

!!! note "Permissions and Approval"
    The framework does not parse natural language to selectively block tools. When an application must guarantee that tool B never runs without confirmation, enforce it via tool permissions or approval callbacks rather than steering timing.

---

## 2. How a Steering Message Reaches the Model

One Run may invoke the model multiple times. The diagram below traces one round. Dashed edges highlight the two early rebuild paths added by active mode; input can always be enqueued during tool execution and is consumed after the batch completes:

```mermaid
flowchart TD
    read["Drain queued inputs in FIFO order and prepare request"]
    read -.->|"Preflight recheck sees new input (no call budget, no marker)"| next["Loop back to round start"]
    read -->|"Register model cycle"| model["Send model request and read responses"]
    model -.->|"Input wins before commit; cancel sub-context and emit model.interrupted"| next
    model --> commit{"What did Flow commit?"}
    commit -->|"Accepted tool batch / provider actions"| tools["Execute serially or in parallel per configuration"]
    tools --> results["Persist whole batch results paired with calls"]
    results --> next
    commit -->|"Plain final answer"| finish{"Atomically close empty queue (CloseIfEmpty)"}
    finish -->|"Input pending; keep open"| next
    finish -->|"Queue closed"| done["Finish Run and emit single runner.completion"]
```

---

## 3. Input Arriving During Request Preparation or Dispatch

### 3.1 Why Recheck After Round-Start Drain?

Between the round-start drain and `callLLM`, Flow selects the model (`ModelSelector`), builds history, and may run context compaction. If `U` arrives during that window:

```text
Default queued mode    drain -> U enqueued during prep -> M₁ misses U -> M₂ sees U (if another round runs)
Active mode            drain -> U enqueued during prep -> preflight sees U -> drain & rebuild -> M₁ includes U
```

Preflight only checks whether messages are pending under the queue mutex; draining happens back at round start. Because this happens before `MaxLLMCalls` accounting, **preflight rebuilds do not consume call budget and do not emit `model.interrupted`**. Previously persisted messages are never duplicated and completed tools never replay.

### 3.2 Closing the Recheck-to-Dispatch Race

`steer.BeginModel` and `Queue.Enqueue` share the same queue mutex, while network dispatch and cancellation happen outside the lock:

1. **`U` wins:** `BeginModel` returns `BeginPending`, skipping dispatch and rebuilding from round start.
2. **`M₁` wins:** `BeginModel` installs a fresh `Cycle` and unlocks. Any `U` arriving before decision commit marks that `Cycle` preempted under the lock and cancels its sub-context outside the lock with cause `steer.ErrPreempted`. Cancellation may take effect before the request hits the network (pre-admission rejection) or while in flight; in either case `M₂` carries `U` (and may be the first request the provider actually sees).
3. **Closed or failed queue:** `BeginModel` returns `BeginClosed` or `BeginFailed` so Flow exits cleanly without spinning.

### 3.3 Continuous Input & Preflight Starvation

| Where Continuous Input Arrives | Possible Outcome | What `MaxLLMCalls` Bounds |
| --- | --- | --- |
| After drain, before `BeginModel` | Repeated preparation rebuilds; model never called | Skipped preps occur before counting, so `MaxLLMCalls` does not cap them |
| After entering `callLLM`, before commit | Repeated mid-generation interruptions | Caps counted model calls once configured; does not guarantee an answer |

Active mode intentionally adds no arbitrary rebuild counter or debounce timer. Every rebuild checks Run cancellation and deadline without extending the deadline. Applications that need a hard total wait bound should configure a Run context deadline or `agent.WithMaxRunDuration`.

---

## 4. Interrupting an In-Flight Generation

### 4.1 Latest Moment That Still Prevents a Tool Batch

**Decision commitment in Flow is the exact cutoff.** Even after the provider yields a complete `[A₁, B₁]` response, input arriving while Flow runs `AfterModel` callbacks, argument repair, or validation still prevents execution:

| State When `U` Is Enqueued | Active Mode Behavior |
| --- | --- |
| Before first response (streaming or non-streaming) | Cancels `M₁` sub-context immediately without waiting for first chunk |
| Partial assistant text already streamed | Stops forwarding old deltas, settles/clears draft, emits 1 `model.interrupted`, starts a fresh answer |
| Non-final metadata or usage-only response | Leaves interruption window open |
| `A₁` args complete, `B₁` args still streaming | Discards incomplete tool batch; does not run `A₁` alone |
| Complete `[A₁, B₁]` or native actions returned, not yet committed | Rejects admission; emits neither tool calls nor tool/action execution |
| Flow already committed `[A₁, B₁]` or native actions | Protects entire batch; runs and persists all results before consuming `U` |

### 4.2 Step-by-Step Transition from `U` to `M₂`

1. **Invalidate under lock:** `EnqueueUserMessage` competes with `Cycle.Accept()` under the queue mutex. If enqueue wins, `M₁` is marked `interrupted` so late complete responses can never dispatch tools.
2. **Cancel only `M₁` & bounded channel cleanup:** Cancels `M₁`'s derived context outside the lock with cause `steer.ErrPreempted`, keeping the Run context and event stream alive. Providers and callbacks must observe `ctx.Done()`. For channel-based `model.Model` implementations, Flow drains the channel until close on both `ctx.Done()` and early consumer exit within a bounded cleanup timeout (up to 5 seconds or remaining Run time); if the channel does not close in time, Flow fails cleanly and **never starts an overlapping `M₂`**.
3. **Verify attribution & emit marker:** Once `M₁` exits, Flow verifies `Cycle.Interrupted()`, Run health (not cancelled, not stopped, no fatal error, not at call-limit finalization), and that any returned error is a pure preemption cancellation chain (`nil`, `context.Canceled`, `steer.ErrPreempted`, or `%w`-wrapped combinations; `errors.Join` containing any independent error is preserved as a failure). Flow then emits a single non-final `model.interrupted` event (`Done=false`, no `Choices`/`Error`, carrying old `Response.ID`) and waits for Runner's receipt.
4. **Build `M₂` from verified history:** Flow loops to round start, drains pending input in FIFO order, emits `consumed` user events, waits for Runner persistence receipts (receiving back a deep clone of the actually persisted message for `invocation.Message`), verifies required initial turn inputs are present, and sends `M₂` under the original `requestID` and remaining budget.

---

## 5. Multi-Tool Calls & Whole-Batch Boundaries

### 5.1 Single-Response Batch vs Two-Round Decision

```text
Single response, serial execution
M₁ returns [A₁, B₁] -> run A₁ (U enqueued) -> run B₁ -> M₂ sees result A₁, result B₁, U

Two-round decision
M₁ returns [A₁]     -> run A₁ (U enqueued) -> M₂ sees result A₁, U -> model decides not to call B₁
```

During streaming, partial tool-call chunks remain `IsPartial=true` until the stream completes and the adapter assembles the full response; tools are never dispatched early while `B₁` is still streaming.

### 5.2 Four Tool Execution & Result-Delivery Configurations

Parallel execution is enabled via `llmagent.WithEnableParallelTools(true)`; per-call result events are enabled via `agent.WithToolResultEventPerCallEnabled(true)`. Both default to `false` and are independent:

| Execution & Delivery Mode | Executor Behavior | Client `tool.response` Events |
| --- | --- | --- |
| Serial, merged (default) | Runs `A₁`, buffers result, runs `B₁` | 1 merged event after `B₁` containing both results |
| Serial, per-call | Emits `A₁` result and waits for receipt, then runs `B₁` | 2 events: `A₁`, then `B₁` |
| Parallel, merged | Runs concurrently, waits for all, merges in call order | 1 merged event containing `A₁` and `B₁` |
| Parallel, per-call | Emits each result as it finishes and waits for all workers | 2 events in completion order (e.g., `B₁` then `A₁`) |

**All four configurations wait until the entire batch finishes and persists before draining `U` and calling `M₂`.** Even when parallel per-call delivers `B₁` to the client first, model history restores `[A₁, B₁]` in original call order.

### 5.3 Why Wait for Whole-Batch Completion?

- **Consistent across all four tool modes:** Reuses existing scheduling, approval, concurrency limits, call/result pairing, and round-level state finalization without changing execution semantics when per-call events are toggled.
- **Avoids breaking supplementary instructions:** "Format the final answer as a table" and "do not call B" use the same queue entry point; unconditionally skipping queued tools risks leaving related mutations half-applied.
- **Aligned with mainstream agent runtimes:** Ordinary steering never cancels already-admitted tool batches; side-effect protection belongs in tool permissions and explicit approvals.

---

## 6. After a Plain Final Answer Is Committed

### 6.1 Follow-Up Round vs Atomic Close

Once Flow commits a plain final response `R₁` (no tool calls), **queued mode and active mode share identical end-of-run rules**:

1. Flow calls `steer.CloseIfEmpty(invocation)` under the same mutex as `Enqueue`:
   - **`Enqueue` wins:** `CloseIfEmpty()` returns `false`, keeping the queue open. Flow retains `R₁` and runs `M₂` inside the same Run with `[initial, R₁, U]` and zero `model.interrupted` markers:
     ```text
     R₁ -> user message U (consumed) -> R₂ -> runner.completion
     ```
   - **`CloseIfEmpty` wins:** The queue becomes closed and `EnqueueUserMessage` returns `runner.ErrRunNotFound`, even if `RunStatus` still reports the Run or `runner.completion` has not reached the client yet.
2. If the sole follow-up `U` is withdrawn before the next drain, Flow re-checks `CloseIfEmpty()` and exits cleanly with zero extra model calls.
3. Run cancellation, deadlines, `EndInvocation` (including explicit termination triggered by `function.WithSkipSummarization(true)`), terminal errors (`IsTerminalError()`), or exhausted budgets stop immediately without follow-up. Under `function.WithSkipSummarization(true)`, user messages already accepted into the queue during tool execution may have no opportunity to be consumed.
4. **Ralph loop boundary (`runner.WithRalphLoop`):** Only the Ralph lead agent borrows the root queue and receipt tracker (owned and closed by the root Runner). Once `verifyIteration` succeeds, Ralph exits immediately without promising an extra post-completion iteration for messages arriving in that closing window.

### 6.2 Starting a New Run in the Same Session After `ErrRunNotFound`

**Do not launch a second Run on the same Session immediately upon receiving `ErrRunNotFound` or `runner.completion`.** `AfterAgent` callbacks or tail hooks may still append events before the old Run unregisters and closes its output channel.

Recommended caller pattern:

1. Buffer `U` if it still needs an answer (or notify the user it missed the Run if it only sought to halt an old action).
2. Let the existing event reader drain `for ev := range events` until channel close.
3. Under a per-session serialization lock, pop one pending message and start the next `r.Run(...)` with a fresh `requestID`.

---

## 7. API, Event Contract, & Interrupted Drafts

### 7.1 Enabling Active Steering

```go
ag := llmagent.New(
    "assistant",
    llmagent.WithModel(modelInstance),
    llmagent.WithInterruptOnUserMessage(true), // default: false (queued mode)
)
r := runner.NewRunner(
    "app",
    ag,
    // Optional: persist streamed assistant draft with reason "user_input" (default: false)
    // runner.WithPersistInterruptedAssistant(true),
)
defer r.Close()

events, err := r.Run(ctx, userID, sessionID, model.NewUserMessage("Use tool A and tool B for task T"), agent.WithRequestID(requestID))
// While the Run is active, from another goroutine or consumer:
err = runner.EnqueueUserMessage(r, requestID, model.NewUserMessage("Only use tool A; do not call tool B"))
```

### 7.2 Observable Signals

| Observed Signal | Meaning |
| --- | --- |
| `runner.EnqueueUserMessage` returns `nil` | Accepted into the in-memory queue (not yet persisted or seen by the model) |
| `model.interrupted` (`Done=false`, no `Choices`/`Error`) | Uncommitted model generation was preempted; clients close the old draft and start a fresh bubble; no further deltas for that old response follow. Also forwarded by `agent.StreamModeMessages` |
| User event with `trpc_agent.steer.queued_user_message` (`status: "consumed"`) | Drained by Flow; in active mode, by the time clients observe this event the user message is available in the current session (whether it enters the next model request still depends on termination, budgets, explicit trimming, and callbacks) |
| `runner.completion` | Entire Run finished (emitted once on normal completion; do not treat a single model `Done=true` as Run completion) |

Typical interrupted-steering event sequence:

```text
old deltas -> model.interrupted -> user message consumed -> tool call A₂ -> result A₂ -> final answer -> runner.completion
```

When `WithPersistInterruptedAssistant(true)` is enabled (on Runner or per-Run), Runner persists the accumulated **post-plugin assistant text deltas** (after `OnEvent` redaction/mutation, independent of client `StreamMode` display filtering, matching explicit cancellation semantics) with `reason: "user_input"` and clears the accumulator when handling `model.interrupted`, **without** emitting a synthetic `Done=true` assistant completion event onto the public stream before `model.interrupted`. Incomplete tool-call arguments are never written to executable history.

!!! note "Active Mode Enforces Fail-Closed Persistence Even Without Queued Input"
    Once `llmagent.WithInterruptOnUserMessage(true)` is enabled, **even if `EnqueueUserMessage` is never called during the Run**, persistence failures on required events (current-turn inputs, model responses, tool results, interrupted drafts, `model.interrupted`, and `WithOutputKey` state updates), `OnEvent` plugin errors/panics, or skipped/corrupted required history immediately fail closed and stop further inference rather than silently continuing with incomplete history. For `LLMAgent` and built-in wrappers forwarding `InterruptOnUserMessageEnabled() bool` (such as Ralph loop and candidate selector), Runner enables active mode before persisting initial inputs; custom wrappers that do not forward it cannot preempt initial-write defaults before `Agent.Run`, though read-only verification still runs before tool resume. Multi-message `WithMessages` seeding writes one event per `AppendEvent` call without cross-event transactions: if import fails partway, repair or rebuild the session before calling `WithResume(true)`.

!!! note "Run Deadlines & Tool-Result Persistence Under Active Mode"
    Active steering never cancels an accepted tool batch. Once the enclosing Run itself expires, no further model call starts. For a completed tool result, if the framework can confirm that session storage has not yet been called and can guarantee exclusive first-write ownership, it attempts one bounded persistence write (preserving valid plugin redaction and failing closed on plugin errors). Once `AppendEvent` has already been called, the framework does not retry the same result on timeout. When history lacks a tool result after expiry, the tool may still have executed, so callers should verify external side effects of non-idempotent tools before `WithResume(true)`.

---

## 8. Withdrawal, Explicit Cancellation, & Multiple Inputs

- **Withdrawal (`runner.CancelQueuedUserMessages(r, requestID)`):** Discards all unclaimed queued messages (`true` only confirms the queue was found):
  - **After `M₁` was preempted and sole `U` is withdrawn:** The Run still owes an answer, so Flow regenerates using the original history.
  - **During an accepted tool batch:** The batch finishes normally and `M₂` receives tool results without the withdrawn message.
  - **After `R₁` was committed and sole follow-up `U` is withdrawn:** `CloseIfEmpty()` closes the queue and exits with zero extra model calls.
  - **After `U` was already drained (`consumed`):** History is untouched; send another correction if needed.
- **Stop the entire Run:** Call `ManagedRunner.Cancel(requestID)`. Active steering only cancels the active model sub-context.
- **Multiple inputs:** Preserved in exact FIFO order without text deduplication. Messages arriving before the next drain enter the next request together with at most one `model.interrupted` per preempted call. Counted `MaxLLMCalls` are not refunded on interruption.

---

## 9. Go Runtime Architecture & Guarantees

Responsibilities are separated cleanly across three focused layers:

1. **Queue & cycle coordination (`internal/state/steer`):** A single queue mutex guards the FIFO slice, `closed`, active `*Cycle`, and first fatal `err`, serializing `Enqueue` against three operations (with cancellation, callbacks, tools, and I/O always outside the lock):

| Operation Racing `Enqueue` | `Enqueue` Wins | Operation Wins |
| --- | --- | --- |
| `BeginModel` | Returns `BeginPending` to drain and rebuild | Installs `Cycle` and unlocks; later pre-commit `Enqueue` marks preempted and cancels sub-context |
| `Cycle.Accept` | Returns `false`; stale response dropped, no tools/actions run | Sets `accepted=true`, protecting plain reply, tool batch, or native actions |
| `CloseIfEmpty` | Leaves queue open for follow-up round | Sets `closed=true`; late `Enqueue` fails with `ErrRunNotFound` |

2. **Two-phase receipts & required-write confirmation (`internal/state/receipt`):** Under active mode, Flow locks the original event ID before emitting and awaits Runner's error-bearing receipt for key events (round start, consumed user messages, committed non-partial model responses, `model.interrupted`, tool/native-action results, and `WithOutputKey` state updates):
   - **Pre-send settlement without slow-reader false timeouts:** Queueing behind a slow reader does not start the processing timeout; Runner starts timing on `Claim` and settles the receipt after plugins, persistence, and verification finish and *before* writing to the external output channel. Run cancellation, deadlines, and `Tracker.Close` still abort blocked sends promptly.
   - **Execution snapshot isolation & valid redaction:** Flow emits deep-cloned non-partial responses so valid display redactions in `OnEvent` never alter tool arguments executed in the current Run. Confirmed user messages (including redacted Q2) are handed back to update `invocation.Message`, and interrupted drafts accumulate post-plugin text.
   - **Identity & action guards:** Runner verifies required history payloads, per-`Choice` roles, tool/native-action identity, control-event correlation fields, and mandatory state keys. On built-in backends, the shared hook check validates the target destination and constraints before final storage; third-party backends are verified on observable results without claiming storage rollback or remote exactly-once durability.
3. **First-write deadline fallback & extension boundary (Runner shared deduper):**
   - **Single-flight plugins & B1 first-write fallback:** Default mode preserves existing fallback behavior. Under active mode, `OnEvent` runs at most once per logical event and reuses its verified snapshot (failing closed on plugin errors/panics). When a tool completes and the Run expires with `context.DeadlineExceeded`, fallback attempts one bounded first write *only* when the framework confirms the normal path has not yet called `AppendEvent` (pre-emit timeout, post-cleanup, or queued behind a slow client) and claims exclusive first-write ownership through the shared deduper. Once `AppendEvent` has been invoked, timeouts or failures are never retried.
   - **Call isolation:** `RalphLoop` borrows the root queue and receipt tracker, while `AgentTool` sub-agents stay fully isolated from parent active mode.
   - **Extension boundary:** In-process `Plugin` and `AppendEventHook` implementations are trusted extensions. The framework preserves valid redaction and fails closed on errors, skipped writes, and synchronous pre-final validation rejections, without promising an in-process sandbox against detached side-writes or post-return mutation of shared objects.
4. **Native actions, error preservation, & two-slot callback bridging:** Decision commitment covers plain terminal responses, errors, tool calls, and `providerdata.ResponseRequestsActions(response)`. Model sub-contexts use `context.WithCancelCause` + `steer.ErrPreempted` without masking independent errors in `errors.Join`. Channel models are cancelled before bounded draining while preserving independent error frames. `BeforeModel` and `AfterModel` use independent two-slot callback rebinding so context replacements remain cancellable on preemption.

---

## 10. Complete Steering Scenario Summary

| # | Scenario | Trigger Timing / Precondition | Queued Mode (Default) | Active Mode (`WithInterruptOnUserMessage(true)`) | Key Observable Signals | Automated Tests / Runnable Examples |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | Preflight rebuild | Enqueue `U` after drain and before `BeginModel` (e.g., `WithModelSelector`) | Sends stale `M₁` without `U`; `M₂` carries `U` | Detects `U` before `callLLM`, rebuilds so `M₁` directly carries `Q1 + U` | `0` `model.interrupted`, `0` wasted `MaxLLMCalls`, `U` appended once | `TestRunner_SteerAcceptance_PreflightRebuildAndStarvation`; `examples/steer/preflight` |
| 2 | Registration vs enqueue race | Concurrent `BeginModel` and `EnqueueUserMessage` | Round-boundary wait | Either `BeginPending` rebuilds or `BeginReady` immediately gets `ErrPreempted` | Never stalls with `U` queued and `M₁` uncancelled | `TestBeginModelAndEnqueueRace` |
| 3 | Consecutive preflight rebuilds & stop | 8 consecutive preflight enqueues (`MaxLLMCalls=2`); or cancel/deadline during continuous preflight | Round-by-round queue | 0 LLM calls during 8 rebuilds, 9th call has all 8 FIFO; cancel/deadline stops with 0 LLM calls | All 8 inputs once in FIFO; Run deadline never extended | `TestRunner_SteerAcceptance_PreflightRebuildAndStarvation`; `TestInterruptFlowPreflightConsecutiveRebuildsAndCancel` |
| 4 | Pre-first-response interrupt (stream & non-stream) | `M₁` dispatched, before first chunk/response (channel & iter models) | Waits for `M₁` to finish naturally, then runs `M₂` | Cancels `M₁` sub-context immediately; `M₂` carries `Q1 + U` | `1` `model.interrupted`, same `requestID`, `1` `runner.completion` | `TestRunner_InterruptUserMessage`; `TestRunner_SteerAcceptance_ActiveVsQueuedBlockingModel`; `examples/steer/before_response` |
| 5 | Mid-stream interrupt (discard draft) | Enqueue `U` after partial text deltas (`WithPersistInterruptedAssistant(false)`) | Waits for `R₁`, then runs follow-up `M₂` | Cancels `M₁`, drops draft from history, `M₂` carries `Q1 + U` | `1` `model.interrupted`; no old response ID after marker | `TestRunner_InterruptUserMessage`; `examples/steer/stream` |
| 6 | Mid-stream interrupt (persist draft) | Same as above with `WithPersistInterruptedAssistant(true)` | Same as above | Persists partial text to session with `reason: "user_input"` and clears accumulator; visible in `M₂` | Public stream is `delta -> model.interrupted -> consumed -> new answer` (no duplicate `Done=true`); multi-interrupt drafts isolated | `TestRunner_InterruptUserMessage`; `TestRunner_InterruptPartialAccumulatorIsolation`; `examples/steer/stream -persist-partial` |
| 7 | Non-final metadata interrupt | Enqueue `U` on non-final `model.metadata` / usage-only event | Waits for `M₁` | Metadata does not close interruption window; cancels `M₁` and resumes with `M₂` | `1` `model.interrupted`; receipt wait survives model cancellation | `TestRunner_InterruptMetadataReceipt`; `TestInterruptFlowResumesAtInputBoundary` |
| 8 | Mid-tool-args stream interrupt | `A₁` args complete, `B₁` args partial -> enqueue `U`, then late complete `[A₁, B₁]` arrives | Executes `[A₁, B₁]` | Drops partial & late batch; `A₁=0, B₁=0`; `M₂` has no old calls/results | `1` `model.interrupted`, `0` tool executions | `TestRunner_SteerAcceptance_AdjacentToolAdmissionBoundary` |
| 9 | Pre-admission tool-batch interrupt (`[A₁, B₁]` -> `A₂`) | Complete `[A₁, B₁]` returned, `U` ("only A, no B") arrives in `AfterModel` before commit | Accepts and runs `[A₁, B₁]` | Rejects `[A₁, B₁]` (`A₁=0, B₁=0`); `M₂` replans and executes only `A₂` | `1` `model.interrupted`, `A₁=0, B₁=0, A₂=1` | `TestRunner_SteerAcceptance_AdjacentToolAdmissionBoundary`; `examples/steer/tool_batch -before-admission` |
| 10 | Post-admission tool batch (all 4 configs) | Accepted `[A₁, B₁, C₁]` — `U` arrives before start, during `A₁`/`B₁`, on per-call `A₁` event, while `B₁` waits for concurrency slot, or when `B₁` finishes before `A₁` | Whole batch runs & persists before `U` | Same whole-batch protection across serial/parallel × merged/per-call | `0` `model.interrupted`, each tool runs once, model receives `[A, B, C]` in call order before `U` | `TestRunner_SteerAcceptance_ToolExecutionMatrix`; `examples/steer/tool_batch` |
| 11 | Two-round tool decision | `M₁` calls only `A₁`; `U` ("do not call B") arrives during `A₁` | `M₂` sees `A₁` result + `U` and skips `B₁` | Identical to queued mode | `0` `model.interrupted`, no `B₁` in history | `TestRunner_SteerAcceptance_TwoRoundAndApprovalAndWithdrawal` |
| 12 | Provider-native actions | `Done=false` response with `ProviderData` (before vs after admission) | Accepted action completes normally | Before admission: `0` actions executed; after admission: action completes and persists before `U` | `1` vs `0` `model.interrupted`; action result precedes `U` when accepted | `TestRunner_SteerAcceptance_ProviderNativeActions` |
| 13 | Tool waiting for approval | Tool blocks in `BeforeTool` / approval gate while `U` arrives | Approval wait unaffected; `U` stays queued | Approval wait unaffected; rejection result + `U` delivered to `M₂` | `0` `model.interrupted`; tool never bypasses approval | `TestRunner_SteerAcceptance_TwoRoundAndApprovalAndWithdrawal` |
| 14 | Final-response follow-up | `R₁` committed, `U` enqueued before queue closes | Retains `R₁`, runs `M₂` (`Q1 -> R₁ -> U`) | Identical to queued mode | `0` `model.interrupted`, `1` `runner.completion` | `TestRunner_SteerAcceptance_FinalResponseAndCloseBoundary`; `examples/steer/stream -interrupt=false` |
| 15 | Closed queue, `ErrRunNotFound`, & next Run | Enqueue after close (before `runner.completion`, while `RunStatus` active); concurrent `Enqueue` vs `CloseIfEmpty` | Returns `ErrRunNotFound`; race yields strictly follow-up or rejection | Identical; waiting for event channel close preserves `AfterAgent` tail events for the next Run | Rejected `U` never consumed; always `1` `runner.completion` | `TestRunner_SteerAcceptance_FinalResponseAndCloseBoundary`; `examples/steer/chat` |
| 16 | Withdrawal across all 4 timings | `CancelQueuedUserMessages` after (a) `M₁` preempted, (b) tool batch, (c) `R₁` committed, (d) consumption | (b) keeps tool results; (c) 0 extra calls; (d) keeps history | (a) regenerates for original `Q1`; (b)-(d) identical | (a) `M₂` has `Q1`; (c) 1 total call | `TestRunner_SteerAcceptance_TwoRoundAndApprovalAndWithdrawal`; `examples/steer/multi_input -withdraw` |
| 17 | Multi-input FIFO & duplicates | 3 messages (including duplicates) before `M₁` exits, or `Q2..Q4` during tools | All kept in FIFO without dedup | Single `model.interrupted` for preempted call; all 3 in exact FIFO order in `M₂` | Exact count & order preserved | `TestRunner_SteerAcceptance_MultiInputAndDuplicates`; `examples/steer/multi_input` |
| 18 | Explicit cancel, deadline, & call limit | `ManagedRunner.Cancel`, Run deadline, `MaxLLMCalls`, or `EndInvocation` during steering | Stops Run | Run termination always overrides steering continuation | Provider sees `context.Canceled`, `1` `runner.completion` | `TestRunner_InterruptUserMessageTerminalConditions`; `examples/steer/cancel` |
| 19 | Real errors, persistence failures, & B1 first-write fallback | Provider/callback errors, `errors.Join`, buffered drain errors, callback cancel chains, plugin/Hook error/panic/skip/action tampering/redaction, missing `OutputKey` state, slow-client queued expiry, & post-`AppendEvent` timeout | Existing error & default fallback paths | Independent errors & `errors.Join` never masked; required history & state checks fail closed; execution snapshots isolated from display redaction; pre-emit & slow-client queued expiry allow one exclusive first write (single plugin run, never raw fallback); once `AppendEvent` has been called, timeouts are never retried | Full error visibility; no inference on missing history; cooperative producers close promptly; slow readers avoid false timeout; no duplicate writes after `AppendEvent` | `TestRunner_InterruptUserMessagePersistenceFailures`; `TestRunner_InterruptToolSnapshotIsolation`; `TestRunner_InterruptB1PersistenceArbitration`; `TestRunner_InterruptDeadlineRetryContract`; `TestRunner_InterruptActiveFallbackPluginSafety`; `TestRunner_InterruptDeadlineTrackerHandoffEndToEnd`; `TestRunner_InterruptBufferedChannelErrorsAndEarlyCallbackCancel`; `TestRunner_InterruptPreemptionErrorCauses`; `TestRunner_InterruptCallbackContextBridging`; `TestRunner_InterruptChannelCleanupSerializesGenerations` |
| 20 | `StreamModeMessages`, `AgentTool` isolation, & Ralph borrowing | `agent.WithStreamMode(agent.StreamModeMessages)`; active parent calling `AgentTool` child; Ralph-loop borrowed queue & receipt tracker | Forwards message events; child & borrower isolated | Forwards `chunk -> model.interrupted -> completion -> runner.completion`; caller-bound `appender.Invoke` isolates `AgentTool` children (child sees paired tool results) while preserving Ralph deadline fallback; child flow isolated from parent cycle | Strict event ordering; 8 `AgentTool` & 4 Ralph combos pass; no parent cycle leakage | `TestRunner_InterruptMessagesStreamOrdering`; `TestRunner_InterruptNestedAgentToolIsolation`; `TestRunner_InterruptRalphReceiptsAndSteer`; `TestRunner_InterruptRalphDeadlineReplacementIdentity`; `TestBorrowedQueueLeavesCloseOpenWhenActive`; `TestInterruptCycleNotInheritedByChildFlow` |
