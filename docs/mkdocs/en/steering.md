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
| User event with `trpc_agent.steer.queued_user_message` (`status: "consumed"`) | Drained by Flow and confirmed persisted by Runner |
| `runner.completion` | Entire Run finished (emitted once on normal completion; do not treat a single model `Done=true` as Run completion) |

Typical interrupted-steering event sequence:

```text
old deltas -> model.interrupted -> user message consumed -> tool call A₂ -> result A₂ -> final answer -> runner.completion
```

When `WithPersistInterruptedAssistant(true)` is enabled (on Runner or per-Run), Runner persists the accumulated **post-plugin assistant text deltas** (after `OnEvent` redaction/mutation, independent of client `StreamMode` display filtering, matching explicit cancellation semantics) with `reason: "user_input"` and clears the accumulator when handling `model.interrupted`, **without** emitting a synthetic `Done=true` assistant completion event onto the public stream before `model.interrupted`. Incomplete tool-call arguments are never written to executable history.

!!! note "Active Mode Enforces Fail-Closed Persistence Even Without Queued Input"
    Once `llmagent.WithInterruptOnUserMessage(true)` is enabled, **even if `EnqueueUserMessage` is never called during the Run**, session persistence failures, `OnEvent` plugin errors/panics on required events (including current-turn inputs, `WithMessages` seeded history, interrupted assistant drafts, and `WithOutputKey` state events), or stripped/corrupted required history and action shapes immediately fail closed and stop further inference rather than silently continuing with incomplete history. For root agents that declare `InterruptOnUserMessageEnabled() bool` (`LLMAgent` and built-in wrappers such as Ralph loop and candidate selector), Runner enables active mode *before* persisting initial turn inputs and seeded history: built-in storage backends validate identity, roles, and actions before `origFinal` via the shared hook probe so rejected mutations never reach storage and `r.Run` returns `(nil, err)` synchronously with 0 tool/model calls. Custom third-party `session.Service` implementations bypassing `RunAppendEventHooks` are caught by post-append readback without claiming storage rollback; custom outer wrappers that do not forward `InterruptOnUserMessageEnabled() bool` still run the read-only initial-input verifier in `Flow.Run` before resuming pending ordinary tools (though they cannot preempt default initial-input plugin fallback before `Agent.Run`). In addition, multi-message `WithMessages` seeding writes one event per `AppendEvent` call and does not provide cross-event transactions: if import fails partway after an earlier pending assistant tool-call message was already written, callers must repair or rebuild the session before calling `WithResume(true)`. Active-mode ordinary tool resume also enforces `RoleAssistant` based on the Flow's own `WithInterruptOnUserMessage(true)` switch (covering ordinary Flows as well as serial and parallel candidates).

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

2. **Two-phase receipts, single settlement, & history/state verification (`internal/state/receipt`):** Under active mode, Flow locks the original event ID before emitting and awaits Runner's error-bearing receipt for key events (round start, consumed user messages, committed non-partial model responses, `model.interrupted`, tool/native-action results, and `WithOutputKey` state updates):
   - **Two-phase timing & close-aware send:** Waiting in the channel queue behind a slow reader does not trigger false 5-second processing timeouts, while Run cancellation, deadlines, and `Tracker.Close` still abort immediately (including blocked sends, with `Tracker.Close` running before `runner.completion`). The processing timeout begins only after Runner claims (`Claim`) the event.
   - **Pre-send single settlement:** Runner settles the receipt after plugins, persistence, and history checks complete and *before* forwarding to `processedEventCh`; if a receipt timeout already won, the actual write is retained while late `consumed` events are suppressed from the public stream.
   - **Single-capture receipt tracker:** Tool results, state updates, and active flow events capture `*receipt.Tracker` once via `receipt.FromInvocation` and register/wait directly on that instance, eliminating lookup TOCTOU windows against concurrent `receipt.Clear` during Run deadlines so completed tool results are never silently dropped before fallback.
   - **Unified three-point identity verification, ID collision defense, & outgoing consistency:**
     - All four write paths (initial/seeded inputs, normal event loop, interrupted assistant drafts, and active deadline fallback) share the same three-point contract: freeze expectations *before* plugins → freeze public identity and block ID collisions *before* append → validate via the pre-final hook probe and verify stored readback plus outgoing event *before* settlement and client emission.
     - Role verification checks *every* `Choice` (covering merged multi-tool results). Ordinary tool calls/results (`ID`, `Type`, `Function.Name`, order) and provider-native `ProviderData` (`Protocol`, `Model`, `Payload` via `bytes.Equal` / `json.Compact`, plus source extension) are validated **bidirectionally**—forbidding both mutation of committed actions and zero-to-many injection onto plain messages while keeping display fields (`Content`, tool `Arguments`, result content) free for redaction (`AfterModel` remains the supported hook for editing `ProviderData.Payload` with reprojection before commit).
     - `model.interrupted` backfills empty correlation fields and fails closed on any non-matching non-empty mutation (including forging an originally empty field such as pre-first-frame `Response.ID` or `ParentInvocationID`) while allowing fresh public event IDs. For queued user messages (Q2), Runner restores `consumed` if a plugin strips the extension, rejects conflicting statuses (such as `pending`) or invalid JSON, and verifies both `publicID` and `consumed` semantics pre-storage, on readback, and on the outgoing event right before receipt ack and client emission (preserving custom business extensions and legitimate text redaction).
     - Runner freezes the post-plugin public ID and target session before `AppendEvent`; assuming single-session serial Runs, empty IDs and collisions with existing `targetSession.Events` IDs are rejected pre-write (after excluding confirmed idempotent re-delivery of the same logical event), and post-write readback returns a deep clone of the actually stored user message to update `invocation.Message`.
     - On built-in backends, the shared hook probe validates mandatory state keys (such as `WithOutputKey`) and required history identity/roles/actions on the actual `c.Session`/`c.Event` *before* marking `EnteredFinal` or calling `origFinal` (rejecting even if an outer Hook swallows `next()`'s error and returns `nil`), while third-party services outside `RunAppendEventHooks` are checked via post-append `targetSession.GetState` and history readback without claiming rollback.
   - **Post-verification deduper settlement:** The write owner settles `eventPersistenceDeduper` as persisted only *after* probe, readback, state, and outgoing checks all pass (verification failures record a terminal error with `isPersisted=false` and never trigger a second write). Fallback and duplicate deliveries inspect confirmed success or terminal errors before claiming plugin snapshots, preventing false `"plugin snapshot already released"` errors or premature success visibility while readback is still in flight.
   - **In-memory execution snapshot isolation:** Flow emits cloned non-partial responses and keeps a private `lastEvent` so `OnEvent` mutations/redactions on emitted events cannot alter tool arguments executed in the current Run. This isolation applies to the current in-memory execution; cross-Run `WithResume(true)` replay safety for redacted persisted history is a separate persistence protocol concern.
3. **Caller-bound fallback, single-flight plugins, B2 hook probe, & storage guarantee scope (Runner `eventPersistenceDeduper` + `internal/session/hook` + `internal/state/appender`):**
   - **Caller-bound dispatch & single-flight plugins:** `appender.WithActiveFallback` binds policy to the calling `InvocationID` and `appender.Invoke` resolves authorization per call, isolating `AgentTool` sub-agents from parent active mode while preserving Ralph inner iterations sharing the root appender. Default mode preserves its existing fallback compatibility; under active mode `OnEvent` executes at most once per logical event and reuses its redacted snapshot (plugin errors, panics, or rejections fail closed and never write raw payloads).
   - **Single-lock B2 probe & Run-deadline retry contract (Scheme A):** When a tool completed and the Run expired with `context.DeadlineExceeded`, fallback distinguishes: (a) `NotStarted` (primary `AppendEvent` never ran before Runner exited or receipt closed), which may persist once; and (b) primary write attempted and returned an error, where one single-use probed fallback retry is authorized only when every leaf in the returned error tree is `context.DeadlineExceeded` (rejecting business errors, `context.Canceled`, and `errors.Join` mixed errors) and `internal/session/hook.AppendAttemptProbe`'s single-mutex state machine proves built-in storage never entered `final`, saw no same-event re-entry, and revoked late `next()` and same-context re-entry.
     - **Hook contract note:** Single-entry protection scopes to the probed storage `final` entry and does not make a Hook's own side effects idempotent across a second Hook call. Because Go's `context.DeadlineExceeded` is a provenance-free singleton, a Hook that must prevent post-deadline fallback retry on an internal timeout should return an independent business error or join one via `errors.Join` rather than wrapping only text with `%w`:
       ```go
       // The only leaf is context.DeadlineExceeded; Scheme A permits one retry.
       return fmt.Errorf("policy denied: %w", context.DeadlineExceeded)
       // An independent business error prevents fallback retry.
       return errors.Join(context.DeadlineExceeded, errPolicyDenied)
       ```
   - **Guarantee scope & third-party backends:** All 8 built-in storage-backed `session/*` services share this common hook entry point. Nested same-event Hook writes that preserve incoming `Context` values (such as `c.Context` or `context.WithoutCancel(c.Context)`), third-party `session.Service` implementations bypassing `RunAppendEventHooks`, `noop`, or any `StorageEntered`/`Unknown` outcome degrade safely to **B1 (no blind auto-retry)** without marking a suppressed retry as succeeded. If a Hook detaches a side-write onto a brand-new `context.Background()` (stripping the probe value), the framework cannot observe that side-write, so avoiding duplicates is the responsibility of the Hook or storage backend. Likewise, custom third-party services bypassing `RunAppendEventHooks` are detected post-append without rollback; persistence confirmation verifies readability in the current session object, not cross-process strong durability across arbitrary async/remote backends.
4. **Native actions, error preservation, & two-slot callback bridging:** Decision commitment checks `Done`, `Error`, `IsToolCallResponse()`, and `providerdata.ResponseRequestsActions(response)`. Model sub-contexts use `context.WithCancelCause` with private sentinel `steer.ErrPreempted`, rejecting `errors.Join` mixed errors. On local early exit (such as `AfterModel` errors), `Cycle.EndInterrupted()` atomically unregisters the cycle and cancels cooperative channel producers *before* bounded draining, while draining preserves the first independent `ResponseError` with full `Type`/`Message`/`Code`/`Param` fidelity under fixed precedence (**existing non-preemption error > buffered drain error > cleanup timeout > `steer.Err`**). Any error carrying a non-empty `Code` or `Param` is preserved as independent, and uncoded `api_error` accepts only exact `context canceled` or Go HTTP transport cancel format (while text-only `stream_error` retains `: context canceled` compatibility for streaming adapters). `BeforeModel`/model-call bridging and active `AfterModel` callback bridging use two independent slots, capturing the rebind hook at `RunBeforeModel` / `RunAfterModel` entry so `context.Background()` and `context.WithoutCancel(ctx)` callbacks remain cancellable with bounded framework-added listeners.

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
| 19 | Real errors, persistence failures, B2 fallback, & three-point validation | Provider/callback errors, `errors.Join`, buffered drain errors with full fields, early callback cancel, callback cancel chains, plugin/Hook error/panic/rename/bidirectional injection/per-choice roles/provider identity/`OutputKey`, initial & `WithMessages` seed + candidate resume role gate, ID collisions, Q2 3-point checks, tracker-clear deadline race, post-readback deduper settlement, & B2/B1 arbitration | Existing error & default fallback paths | Independent errors, `errors.Join`, and buffered drain errors (full `Type`/`Code`/`Param`) never masked; unified three-point validation & built-in pre-final hook blocking across all 4 write paths (empty/colliding IDs, bidirectional action/provider injection, per-choice roles, empty-original `model.interrupted` forging, Q2 stored & outgoing consistency); single-capture tracker closes deadline-clear drop window; deduper settles strictly after readback; single-lock B2 probe blocks nested writes, late re-entry, and duplicate fallback `next()`, retrying once only on pure deadline chains while degrading unknowns to B1 | Full original error fields observable; no inference on missing history; cooperative producers close in ms; slow readers avoid false timeout; no late/corrupted `consumed`; zero dropped tool results on tight real deadlines | `TestRunner_InterruptUserMessagePersistenceFailures`; `TestRunner_InterruptToolSnapshotIsolation`; `TestRunner_InterruptActionAndProviderIdentity`; `TestRunner_InterruptDuplicateIDAndMarkerCorrelation`; `TestRunner_InterruptOutputKeyStateContract`; `TestRunner_InterruptInitialTurnGuardAndResumeOrdering`; `TestRunner_InterruptInitialInputPreAppendFreezeAndPreFinalBlock`; `TestRunner_InterruptBidirectionalActionsAndPerChoiceRoles`; `TestRunner_InterruptSeededHistoryAndResumeRoleGate`; `TestRunner_InterruptDeadlineRetryContract`; `TestRunner_InterruptB2PersistenceArbitration`; `TestRunner_InterruptActiveFallbackPluginSafety`; `TestRunner_InterruptDeadlineTrackerHandoffEndToEnd`; `TestRunner_InterruptFallbackPrePluginFreezeProbeAndIDCollision`; `TestRunner_InterruptDraftPreAppendIDCollisionAndToolCallGuard`; `TestRunner_InterruptDeduperSettledAfterReadbackAndInterleaving`; `TestRunner_InterruptModelInterruptedEmptyOriginalFieldGuard`; `TestRunner_InterruptQueuedUserMessageThreePointConsistency`; `TestEmitFunctionResponseEventAndWait_TrackerClearHandoff`; `TestRunner_InterruptBufferedChannelErrorsAndEarlyCallbackCancel`; `TestRunner_InterruptPreemptionErrorCauses`; `TestRunner_InterruptCallbackContextBridging`; `TestRunner_InterruptChannelCleanupSerializesGenerations` |
| 20 | `StreamModeMessages`, `AgentTool` isolation, & Ralph borrowing | `agent.WithStreamMode(agent.StreamModeMessages)`; active parent calling `AgentTool` child; Ralph-loop borrowed queue & receipt tracker | Forwards message events; child & borrower isolated | Forwards `chunk -> model.interrupted -> completion -> runner.completion`; caller-bound `appender.Invoke` isolates `AgentTool` children (child sees paired tool results) while preserving Ralph deadline fallback; child flow isolated from parent cycle | Strict event ordering; 8 `AgentTool` & 4 Ralph combos pass; no parent cycle leakage | `TestRunner_InterruptMessagesStreamOrdering`; `TestRunner_InterruptNestedAgentToolIsolation`; `TestRunner_InterruptRalphReceiptsAndSteer`; `TestRunner_InterruptRalphDeadlineReplacementIdentity`; `TestBorrowedQueueLeavesCloseOpenWhenActive`; `TestInterruptCycleNotInheritedByChildFlow` |
