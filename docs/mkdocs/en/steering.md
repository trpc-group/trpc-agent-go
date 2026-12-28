# Mid-Run Steering Design & Guide

Users can add or correct instructions during a Run. By default, new messages wait for the next round. To respond during generation, set `llmagent.WithInterruptOnUserMessage(true)` on a Runner-managed non-graph `LLMAgent`. This works with streaming and non-streaming requests and with channel-based and iterator-based models.

[Enable steering](#enable-steering) · [Handle errors](#steering-errors) · [Save tool results after a timeout](#tool-result-timeout) · [Scenarios and examples](#steering-examples) · [Performance comparison](#steering-performance)

---

## 1. When Does "Do Not Call Tool B" Take Effect?

A user first asks to use tools A and B, then says “use only A and skip B.” If A is running and B is still waiting, can the correction stop B?

**Once the framework accepts `[A, B]` in a single response, steering cannot prevent B from running.** Both calls remain subject to the existing permission and approval rules. The next model request includes the results and the correction. If the model initially requested only A, the correction can influence whether it chooses B in the next round.

Both modes preserve completed work, the original `requestID`, root `invocationID`, session, event stream, and remaining call budget.

- **Queued mode (default)** picks up new messages at the start of each round. Later messages wait for the next round.
- **Active mode** rechecks the queue before calling the model. New input can interrupt generation until the framework accepts the response.

Three moments determine when input takes effect.

1. Flow **registers the call** after preparing the input. It checks the queue and records the current call and its cancel function before counting the call or running model callbacks.
2. Flow **commits the response** after `AfterModel` callbacks, argument repair, and validation, just before publishing it. This is when Flow accepts the entire batch of tools or provider-native actions.
3. Runner **saves the results**. Each call must have a corresponding result in the session before the next round starts, even if the client receives results one at a time.

In the table below, `U` is the user's correction and `M₁`, `M₂` are successive model calls (`M₁` may request tools or return a plain final answer `R₁`). Assume a single valid, unwithdrawn message, sufficient call budget, and no Run cancellation, deadline, or fatal error:

| When `U` Is Submitted | Active Mode Handling | Call Carrying `U` | Relevant Model Input |
| --- | --- | --- | --- |
| Before round-start drain | Drains `U` in FIFO order and prepares request | `M₁` | Initial instruction, `U` |
| After drain, during preparation, before registering `M₁` | Preflight recheck sees `U`, skips stale request, loops to drain `U` and rebuild | `M₁` | Initial instruction, `U` |
| After registering `M₁`, while sending or waiting for first response | Marks `M₁` preempted and cancels its sub-context; re-requests after exit | `M₂` | Initial instruction, `U` |
| `M₁` is still streaming and `[A, B]` is not yet accepted | Aborts old generation, emits `model.interrupted`, re-requests with `U` | `M₂` | Initial instruction, `U` (no old calls or results) |
| `[A, B]` accepted, neither tool has started | Executes both under original rules | `M₂` | Initial instruction, `[A, B]` + both results, `U` |
| `A` running or finished, `B` still queued | Continues executing `B`, waits for batch completion | `M₂` | Initial instruction, `[A, B]` + both results, `U` |
| Both `A` and `B` have started | Waits for batch completion | `M₂` | Initial instruction, `[A, B]` + both results, `U` |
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

### 3.1 Why check the queue twice?

Between the round-start drain and `callLLM`, Flow selects the model (`ModelSelector`), builds history, and may run context compaction. If `U` arrives during that window:

```text
Default queued mode    drain -> U enqueued during prep -> M₁ misses U -> M₂ sees U (if another round runs)
Active mode            drain -> U enqueued during prep -> preflight sees U -> drain & rebuild -> M₁ includes U
```

Preflight only checks whether messages are pending under the queue mutex; draining happens back at round start. Because this happens before `MaxLLMCalls` accounting, **preflight rebuilds do not consume call budget and do not emit `model.interrupted`**. Previously persisted messages are never duplicated and completed tools never replay.

### 3.2 What if input arrives during the check?

Registration and enqueue share a lock. There are two possible orderings.

- If `U` arrives first, Flow sees it before registration and rebuilds the request with `U`.
- If `M₁` registers first, a message arriving before commit interrupts it. Cancellation may take effect before or after the network request leaves the process. Flow waits for `M₁` to exit before starting `M₂` with `U`.

A closed queue or a fatal error stops further registration.

### 3.3 Can repeated input delay a model call indefinitely?

| Where Continuous Input Arrives | Possible Outcome | What `MaxLLMCalls` Bounds |
| --- | --- | --- |
| After drain, before `BeginModel` | Repeated rebuilds can delay the first call indefinitely | Skipped preps occur before counting, so `MaxLLMCalls` does not cap them |
| After entering `callLLM`, before commit | Repeated mid-generation interruptions | Limits counted calls without guaranteeing an answer |

Flow places no limit on rebuilds and does not wait for a pause in user input. Every rebuild checks Run cancellation and deadline without extending the deadline. Applications that need a hard total wait bound should configure a Run context deadline or `agent.WithMaxRunDuration`.

---

## 4. Interrupting an In-Flight Generation

### 4.1 Latest Moment That Still Prevents a Tool Batch

**Flow must accept the complete response before tools can run.** Even if the provider has returned `[A, B]`, input arriving during `AfterModel` callbacks, argument repair, or validation can still prevent execution.

| State When `U` Is Enqueued | Active Mode Behavior |
| --- | --- |
| Before first response (streaming or non-streaming) | Cancels `M₁` sub-context immediately without waiting for first chunk |
| Partial assistant text already streamed | Stops forwarding old deltas, settles/clears draft, emits 1 `model.interrupted`, starts a fresh answer |
| Non-final metadata or usage-only response | Leaves interruption window open |
| `A` args complete, `B` args still streaming | Discards the entire incomplete batch, including `A` |
| Complete `[A, B]` or native actions returned, not yet committed | Discards the response without dispatching tools or actions |
| Flow already committed `[A, B]` or native actions | Finishes the batch and saves all results before consuming `U` |

### 4.2 Step-by-Step Transition from `U` to `M₂`

1. `EnqueueUserMessage` and `Cycle.Accept()` share the queue mutex. If input arrives first, Flow invalidates `M₁` so a late response cannot dispatch tools.
2. Outside the lock, Flow cancels the context of `M₁` with cause `steer.ErrPreempted`. The Run and event stream stay active. Models and callbacks must respond to `ctx.Done()`. For channel-based models, Flow drains the channel after cancellation or early exit for up to five seconds, bounded by the Run deadline. If the channel stays open, Flow stops with an error to prevent overlapping calls.
3. If steering alone cancelled the old call and the Run can continue, Flow emits one `model.interrupted` and waits for Runner to acknowledge it. An independent model or callback error stops the Run with that error. Section 7 explains how the marker relates to draft persistence.
4. Flow takes pending messages in order and emits a user event marked `consumed` for each. After Runner confirms the write, Flow updates `invocation.Message` with the confirmed message and starts `M₂` with the original `requestID` and remaining budget.


---

## 5. Multi-Tool Calls & Whole-Batch Boundaries

### 5.1 Single-Response Batch vs Two-Round Decision

```text
Single response, serial execution
M₁ returns [A, B] -> run A (U enqueued) -> run B -> M₂ sees result A, result B, U

Two-round decision
M₁ returns [A]     -> run A (U enqueued) -> M₂ sees result A, U -> model decides not to call B
```

During streaming, partial tool-call chunks remain `IsPartial=true` until the stream completes and the adapter assembles the full response. Tools cannot run while the arguments for `B` are still arriving.

### 5.2 Four Tool Execution & Result-Delivery Configurations

Parallel execution is enabled via `llmagent.WithEnableParallelTools(true)`; per-call result events are enabled via `agent.WithToolResultEventPerCallEnabled(true)`. Both default to `false` and are independent:

| Execution & Delivery Mode | Executor Behavior | Client `tool.response` Events |
| --- | --- | --- |
| Serial, merged (default) | Runs `A`, buffers result, runs `B` | 1 merged event after `B` containing both results |
| Serial, per-call | Emits `A` result and waits for receipt, then runs `B` | 2 events, `A` followed by `B` |
| Parallel, merged | Runs concurrently, waits for all, merges in call order | 1 merged event containing `A` and `B` |
| Parallel, per-call | Emits each result as it finishes and waits for all workers | 2 events in completion order (e.g., `B` then `A`) |

**All four configurations wait until the entire batch finishes and persists before draining `U` and calling `M₂`.** Even when parallel per-call delivers `B` to the client first, model history restores `[A, B]` in original call order.

### 5.3 Why Wait for Whole-Batch Completion?

“Format the answer as a table” and “skip tool B” arrive through the same API. Skipping the remaining tools on every new message could leave related changes half-applied. All four configurations preserve the original approvals and scheduling rules so the next model request can pair every call with its result.

---

## 6. After a Plain Final Answer Is Committed

### 6.1 Follow-Up Round vs Atomic Close

After Flow commits a plain answer `R₁`, both modes try to close the empty queue with `CloseIfEmpty`. Enqueue and close use the same mutex.

- **If a follow-up arrives first**, the queue stays open. Flow keeps `R₁` and answers `U` in the same Run without emitting `model.interrupted`. If the only follow-up is withdrawn before consumption, Flow checks the queue again and ends without an extra model call.
- **If the queue closes first**, `EnqueueUserMessage` returns `runner.ErrRunNotFound`. The Run may still appear in `RunStatus`, and the client may still be waiting for `runner.completion`.

Cancellation, timeouts, terminal errors, exhausted budgets, or `EndInvocation` can leave pending messages unconsumed. For example, `function.WithSkipSummarization(true)` can end the Run as soon as a tool finishes.

With `runner.WithRalphLoop`, the Ralph lead agent shares the root queue. The loop ends after successful verification. Input arriving as it closes may never trigger another iteration.

### 6.2 Starting a New Run in the Same Session After `ErrRunNotFound`

**Do not launch a second Run on the same Session immediately upon receiving `ErrRunNotFound` or `runner.completion`.** `AfterAgent` callbacks or tail hooks may still append events before the old Run unregisters and closes its output channel.

Recommended caller pattern:

1. Buffer `U` if it still needs an answer (or notify the user it missed the Run if it only sought to halt an old action).
2. Let the existing event reader drain `for ev := range events` until channel close.
3. Under a per-session serialization lock, pop one pending message and start the next `r.Run(...)` with a fresh `requestID`.

---

## 7. API, events, and interrupted drafts

<a id="enable-steering"></a>

### 7.1 Enable active steering

Choose a unique `requestID` for each Run. Share it with the handler that receives new input. Keep reading events until the channel closes.

```go
ag := llmagent.New(
    "assistant",
    llmagent.WithModel(modelInstance),
    llmagent.WithInterruptOnUserMessage(true),
)
r := runner.NewRunner("app", ag)
defer r.Close()

events, err := r.Run(ctx, userID, sessionID,
    model.NewUserMessage("Use tools A and B to complete the task"),
    agent.WithRequestID(requestID),
)
if err != nil {
    return err
}
for ev := range events {
    if ev.Response != nil && ev.Error != nil {
        log.Printf("Run error %s", ev.Error.Message)
    }
    // Handle text, interruptions, and completion as described below.
}
```

While the Run is active, call the following from another handler in the same process using the same `r` and `requestID`.

```go
return runner.EnqueueUserMessage(r, requestID,
    model.NewUserMessage("Use only tool A and skip tool B"),
)
```

### 7.2 What can the client tell from each signal?

| Signal | Meaning |
| --- | --- |
| `EnqueueUserMessage` returns `nil` | The message is in the in-memory queue. It is too early to tell whether the model will see it or a particular tool will run. |
| `model.interrupted` | New input interrupted generation. Close the old draft and display the next answer separately. The event has `Done=false`, no `Choices` or `Error`, and the old response ID if available. |
| User event with `trpc_agent.steer.queued_user_message` and `status: "consumed"` | Flow picked up the message. In active mode it is now visible in the current session. Termination, call limits, history trimming, and callbacks can still affect the next request. |
| `runner.completion` | The Run ended. Check the event's `Error` and `RunOutcome` to determine the outcome. A model response with `Done=true` only ends that response. |

A typical interrupted stream looks like this.

```text
old text → model.interrupted → user message consumed → new answer → runner.completion
```

`agent.WithStreamMode(agent.StreamModeMessages)` forwards `model.interrupted` in order. No further deltas for the old response follow the marker.

### 7.3 Should the next request include the interrupted draft?

By default, Runner discards the incomplete draft. Enable `runner.WithPersistInterruptedAssistant(true)` or set `agent.WithPersistInterruptedAssistant(true)` for one Run to save the assistant text after `OnEvent` processing. Runner saves it to the session with `reason: "user_input"` when handling `model.interrupted`.

Client display filters do not affect draft persistence. Runner clears the draft without sending an extra `Done=true` assistant reply. Incomplete tool arguments never enter executable history.

<a id="steering-errors"></a>

### 7.4 What if an event fails processing or storage?

Active mode checks required events **even if the user never sends a correction**. These include current-turn inputs, consumed user messages, complete model responses, tool results, interrupted drafts, `model.interrupted`, and `WithOutputKey` updates. If processing fails or required history or state cannot be saved, inference stops. Runner never substitutes the unredacted original when `OnEvent` fails.

- If a plugin error or panic prevents delivery of the last error and no terminal error has reached the caller, Runner reports a generic `flow_error` on `runner.completion`. The execution trace, when enabled, records `failed`.
- If the Run is already cancelled or timed out and a plugin processing a normal event only returns the Run's `ctx.Err()` or a wrapped copy, Runner preserves the cancellation or timeout. The trace records `incomplete`. An independent error in the chain or a rejected event that itself carried an error still counts as a failure.

`WithMessages` imports one message at a time. If the import fails partway through, earlier writes remain. Check and repair session history before using `WithResume(true)`.

<a id="tool-result-timeout"></a>

### 7.5 What if the Run times out after a tool finishes?

**The deciding factor is whether Runner has called `SessionService.AppendEvent` for that result.** No new model call starts after the Run deadline. Active mode handles completed tool results as follows.

| At the deadline | What Runner does |
| --- | --- |
| The result is still queued and `AppendEvent` has not been called | Runner makes one time-limited attempt to save it if it can rule out a competing write. |
| `OnEvent` is still processing the result and `AppendEvent` has not been called | Runner waits within the remaining time allowed for saving the result. If the plugin succeeds and the result passes validation, the same rule applies. Runner reuses the processed content without running the plugin again or falling back to the original. |
| Runner has called `AppendEvent`, even if a storage hook has yet to invoke `next()` or the write times out | Runner does not call `AppendEvent` again for this result. |

For example, a payment tool may charge a customer before the Run times out while saving the result. **A missing result in session history does not tell you whether the tool ran.** Check the payment system before resuming to avoid charging twice.

---

## 8. Withdrawal, cancellation, and multiple inputs

`runner.CancelQueuedUserMessages(r, requestID)` discards all messages still in the queue. A return value of `true` only confirms that Runner found the queue. What happens after withdrawing the last correction depends on how far the Run has progressed.

| When you withdraw | What happens next |
| --- | --- |
| Generation was interrupted before a complete answer | The model generates a new answer from the original history. |
| An accepted tool batch is running | The batch finishes. The next request includes the results and omits the withdrawn input. |
| A plain answer was committed and the only follow-up is still queued | The Run keeps the answer and ends without an extra call. |
| The message was already consumed | It stays in history. Send a new correction if needed. |

To stop the entire Run, call `ManagedRunner.Cancel(requestID)`. Steering only interrupts an uncommitted model call.

Messages retain their arrival order, including duplicate text. Flow takes all pending messages together at the next opportunity. Each interrupted call emits at most one `model.interrupted`. Calls already counted against `MaxLLMCalls` stay counted. When call-limit finalization (`WithLLMCallLimitFinalization` or `WithToolIterationLimitFinalization`) is active, queued input arriving before the bounded finalization call starts is consumed first; once that finalization call starts, it cannot be interrupted by later queued input so the Run finishes with a clean final answer instead of a cancellation error.

---

## 9. Concurrency and persistence

### 9.1 How does enqueue interact with model calls?

`internal/state/steer` uses one mutex to order enqueue against three operations. Cancellation, callbacks, tools, and storage run outside the lock.

| Operation | Enqueue happens first | Operation happens first |
| --- | --- | --- |
| Register a call with `BeginModel` | Return `BeginPending`, pick up the input, and rebuild | Register the call. New input can still interrupt it before commit. |
| Commit a response with `Cycle.Accept` | Discard the old response without dispatching its tools | Keep the answer or accept the whole batch of tools or native actions. |
| Close an empty queue with `CloseIfEmpty` | Keep the queue open for a follow-up round | Reject further input with `runner.ErrRunNotFound`. |

### 9.2 When can the next round start?

In active mode, Flow registers each required event ID before sending the event and waits for Runner to acknowledge the result. The processing timeout in `internal/state/receipt` starts when Runner claims the event. Runner acknowledges it after plugin processing, required writes, and validation, before forwarding it to the client. A slow reader does not use up that processing timeout. The Run deadline still applies.

Flow keeps the accepted tool arguments separate from the copy a plugin can redact for display. The next round uses the confirmed user message from the session, including valid redactions. Normal processing and saving after a deadline share the same record for a result to avoid repeating `OnEvent` or a storage call. See section 7.5.

### 9.3 What do extensions need to do?

- **Models and callbacks** must respond to cancellation, including when `BeforeModel` or `AfterModel` supplies a replacement context. Flow preserves independent provider errors. For example, if the model reports a quota error and steering then cancels `AfterModel`, the quota error still applies.
- **Agent wrappers** should forward `InterruptOnUserMessageEnabled() bool` so Runner can detect active mode before saving initial inputs. Otherwise the initial writes use default behavior. Flow still verifies history before resuming tools. The Ralph lead agent shares the root queue and receipts. Ordinary `AgentTool` sub-calls have independent execution state. Multi-attempt Best-of-N candidate selection (`WithCandidateSelector`) is bypassed when active steering is enabled (matching `ExecutionTraceEnabled` and checkpoint resume), delegating directly to the inner agent so queued messages are not silently dropped.
- **Plugins and storage hooks** run as trusted extensions. Built-in services check the destination session, required content, call/result pairing, and required state keys before writing. Runner can only verify observable results for third-party services. It cannot roll back writes made independently by hooks or prevent mutation of retained objects after a hook returns. An acknowledgment does not guarantee remote durability.

---

<a id="steering-examples"></a>

## 10. Scenario reference and examples

The table assumes the Run can continue unless a row describes a stop or failure. Tool permissions, approvals, and execution rules apply in both modes.

| Scenario | Queued mode (default) | Active mode |
| --- | --- | --- |
| 1. Input arrives during request preparation | Wait for the next round | Rebuild without charging an extra model call |
| 2. Input races with call registration | Wait for the next round | Rebuild or interrupt the registered call according to lock order |
| 3. Input keeps arriving during preparation | Pick up messages at each round start | Rebuild as needed under the original deadline |
| 4. Waiting for the first response | Wait for the current call | Cancel the call, with or without streaming |
| 5. Partial text, default draft settings | Wait for the full reply | Emit `model.interrupted` and discard the draft |
| 6. Draft persistence enabled | Wait for the full reply | Save assistant text after plugin processing |
| 7. Only non-final metadata or usage has arrived | Wait for the current call | The call can still be interrupted |
| 8. Tool arguments are incomplete | Wait for the complete tool request | Discard the entire uncommitted batch |
| 9. `AfterModel` is checking complete tool calls | Process as usual | The model can still replan before commit |
| 10. Tool batch already accepted | Wait for the whole batch | Same for serial or parallel tools and merged or per-call delivery |
| 11. Tools A and B are requested in separate rounds | The correction can affect the second decision | Same opportunity before the second decision |
| 12. Provider-native action | Process as usual | Interrupt before acceptance or wait for the saved result afterwards |
| 13. Tool approval pending | Wait for approval | Input cannot grant approval. A rejection also goes back to the model. |
| 14. Answer committed, queue still open | Keep the answer and run a follow-up round | Same behavior without an interruption marker |
| 15. Queue closed | Return `ErrRunNotFound` | Same error. Wait for channel close before starting a new Run. |
| 16. Withdrawal | Clear pending messages | Regenerate if the old answer was already interrupted |
| 17. Several messages or duplicate text | Preserve arrival order | Preserve all messages and interrupt a given call at most once |
| 18. Cancellation, timeout, or exhausted budget | No extra call for queued input | Same stop conditions and original deadline |
| 19. Required event fails or storage times out | Default error handling | Stop inference and handle completed tool results as in section 7.5 |
| 20. Filtered streams and nested calls | Forward selected events | Messages mode includes interruption markers. See section 9.3 for nested queues. |

Set `OPENAI_API_KEY` and run these examples from `examples/steer` in the repository. For a compatible endpoint you can also set `OPENAI_BASE_URL` and `OPENAI_MODEL`.

```bash
go run ./preflight -check
go run ./before_response -check
go run ./stream -check -persist-partial
go run ./tool_batch -check -before-admission
go run ./tool_batch -check -calls=3 -parallel -per-call
go run ./multi_input -check -calls=1 -withdraw
go run ./cancel -check
```

Compare the two `tool_batch` commands. The first sends a correction before acceptance so the model can revise its plan. The second sends it while tools run, so all three results precede the new input in the next round. Try `go run ./chat` for interactive steering.

---

<a id="steering-performance"></a>

## 11. Performance and latency: queued vs active mode

Performance splits cleanly into two layers: **user-perceived correction latency and avoided work on a real LLM**, and **steady-state framework overhead measured locally without network jitter**.

### 11.1 Real-provider A/B comparison

The measurements below were collected with `examples/steer/benchmark.sh --rounds 3 --warmup 1` against one OpenAI-compatible real model. After 1 warmup run, each scenario ran 3 **alternating A/B rounds** (swapping queued/active order on odd and even rounds) with `temperature=0`, `max_tokens=4096`, and a fresh session per run. Values are medians across 3 rounds.

| Scenario | Mode | Enqueue → Consumed | Enqueue → New TTFT | Total Run | Wasted Output After Enqueue | Model Reqs | Tools Run | Last Prompt Tokens |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `stream_long` (80-item list stream, steer on 1st delta) | Queued / Active | `2,061 ms` / **`0 ms`** | `4,227 ms` / **`2,871 ms`** (-32%) | `15,781 ms` / **`11,235 ms`** | `2,133 B` / **`0 B`** | `2` / `2` | `0` / `0` | `576` / **`79`** (-86%) |
| `before_nonstream` (steer right after HTTP send, non-streaming) | Queued / Active | `11,540 ms` / **`0 ms`** | `19,846 ms` / **`3,898 ms`** (**5.1× faster**) | `19,890 ms` / **`3,966 ms`** (**5.0× faster**) | `2,082 B` / **`0 B`** | `2` / `2` | `0` / `0` | `574` / **`79`** (-86%) |
| `before_stream` (steer right after HTTP send, streaming) | Queued / Active | `10,992 ms` / **`0 ms`** | `15,917 ms` / **`3,364 ms`** (**4.7× faster**) | `16,163 ms` / **`3,517 ms`** (**4.6× faster**) | `2,074 B` / **`0 B`** | `2` / `2` | `0` / `0` | `577` / **`79`** (-86%) |
| `preflight_rebuild` (steer during model selection) | Queued / Active | `10,005 ms` / **`0 ms`** | `12,494 ms` / **`2,432 ms`** (**5.1× faster**) | `12,594 ms` / **`2,527 ms`** (**5.0× faster**) | `2,119 B` / **`0 B`** | **`2` / `1`** (-50%) | `0` / `0` | `583` / **`91`** (-84%) |
| `tool_before_admission` (steer in `AfterModel` before `[A, B]` commit) | Queued / Active | `601 ms` / **`0 ms`** | `3,178 ms` / `4,334 ms` | `5,264 ms` / `5,266 ms` | `0 B` / `0 B` | `2` / `3` (replan) | **`2 (A, B)` / `1 (A only)`** | `383` / `581` |
| `tool_after_admission` (steer while accepted parallel `[A, B]` runs) | Queued / Active | `300 ms` / `301 ms` | `6,293 ms` / `3,902 ms` | `7,920 ms` / `5,215 ms` | `0 B` / `0 B` | `2` / `2` | `2` / `2` | `323` / `323` |
| `no_steer_baseline` (normal single turn, no steering) | Queued / Active | — | — | `4,645 ms` / `3,231 ms` | `0 B` / `0 B` | `1` / `1` | `0` / `0` | `48` / `48` |

Key takeaways:

- **Interruptible windows (`stream_long`, `before_nonstream`, `before_stream`, `preflight_rebuild`)**: Active mode consumes `Q2` in milliseconds instead of waiting for `M₁` to finish generating thousands of discarded bytes. Total run time drops **78%–80%** for pre-response and preflight corrections, and with default draft discarding, `M₂` no longer carries the verbose `R₁`, shrinking final prompt tokens by **84%–86%**.
- **Pre-admission tool replanning (`tool_before_admission`)**: Active mode prevents unwanted tool `B` from running (`B=0`) at the cost of one replanning round-trip (`3` vs `2` model requests). When skipped tools are slow or carry side effects, active mode wins on both latency and safety.
- **Protected windows and no-steer baseline (`tool_after_admission`, `no_steer_baseline`)**: Both modes wait identically for accepted tool batches (`300 ms` vs `301 ms`), and total latency differences fall within provider variance.
- **Billing note**: When a client cancels an in-flight HTTP request, providers usually omit trailing `usage` for the cancelled stream and may still bill tokens generated prior to disconnect. `Wasted Output After Enqueue` and `Last Prompt Tokens` measure avoided client-side generation and downstream prompt savings. Absolute timings vary by model speed and network conditions; reproduce on your own provider with `bash examples/steer/benchmark.sh --env-file /path/to/provider.sh --rounds 3`.

### 11.2 Local deterministic framework overhead

To isolate framework cost from network jitter, the benchmarks below run locally with an in-memory session service and scripted model (Linux amd64, `GOMAXPROCS=4`, median of 3 runs):

| Local Benchmark | Queued (default) | Active | Overhead |
| --- | ---: | ---: | ---: |
| `BenchmarkRunner_ActiveSteeringOverhead/single_turn_20_chunks` (no steering) | `0.170 ms/op` (`127.5 KB`, `1,196 allocs`) | `0.212 ms/op` (`147.3 KB`, `1,487 allocs`) | **`+43 µs/op`** |
| `BenchmarkRunner_ActiveSteeringOverhead/tool_round_20_chunks` (no steering) | `0.308 ms/op` (`239.8 KB`, `1,908 allocs`) | `0.392 ms/op` (`271.6 KB`, `2,349 allocs`) | **`+84 µs/op`** |
| `BenchmarkInterruptStream/chunks=1000` | `1.29 ms/op` (`1.64 MB`, `15,504 allocs`) | `1.91 ms/op` (`1.75 MB`, `19,521 allocs`) | `+0.62 µs/chunk` |
| `BenchmarkInterruptStream/chunks=4000` | `7.56 ms/op` (`6.56 MB`, `63,508 allocs`) | `9.04 ms/op` (`7.01 MB`, `79,525 allocs`) | `+0.37 µs/chunk` (`O(1)` context depth) |
| Seeded initial history import (`1,200` messages) | `31.2 ms` | `34.1 ms` | `+2.9 ms` (`~1.09×`) |

Compared to typical 1–10 s LLM round-trips, the tens-of-microseconds steady-state overhead of enabling active steering is negligible. Reproduce locally without API keys:

```bash
go test -run '^$' -bench '^BenchmarkRunner_ActiveSteeringOverhead$' -benchmem -count=3 ./runner
go test -run '^$' -bench '^BenchmarkInterruptStream$' -benchmem -count=3 ./internal/flow/llmflow
```
