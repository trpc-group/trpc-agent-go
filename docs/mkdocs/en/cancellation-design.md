# Cancellation Design: Persisted Facts vs. Pure Read-Side Projection

This document explains **why** tRPC-Agent-Go separates persisted session facts
from request-time LLM message projection when a run is interrupted during tool
execution, the alternatives evaluated, and the trade-offs behind the chosen
approach: **zero write-side intrusion (never forging `tool.response` events in
`Session.Events` or adding hidden keys to `Session.State`) with pure read-side
request-only `role=tool` projection for OpenAI Chat Completions**.

---

## 1. Why

During `Runner.Run`, tool execution and persistence span multiple goroutines:

1. `llmflow` emits `assistant(tool_calls)` to `agentEventCh` and waits for
   `runner.runEventLoop` to persist it to `SessionService`.
2. `FunctionCallResponseProcessor` synchronously executes `tool.Call(ctx, args)`.
3. When the tool returns, `llmflow` emits `tool.response` to `agentEventCh` so
   `runner.runEventLoop` persists it and forwards it to `processedEventCh`.

If step 2 is interrupted by `ManagedRunner.Cancel(requestID)`, context
cancellation/timeout, or even a process crash:

- `Session.Events` contains `assistant(tool_calls)` with **no real
  `tool.response`**.
- For OpenAI Responses (`openai.responses`), `internal/flow/processor/content_interrupted_tools.go`
  (PR `#2780`) already handles continuation via pure read-side request-only
  projection. For **OpenAI Chat Completions (`model/openai`)**, however, the
  next turn fell through to `internal/toolcall/sanitize.go`, stripping the tool
  call and downgrading it into a generic `[orphan_tool_call]` user message:
  1. **Ambiguous semantics**: the model only sees "no matching tool result
     exists" rather than a clear indication that the previous run may have been
     interrupted with unknown external side effects.
  2. **Lost native tool round**: in per-call mode
     (`WithToolResultEventPerCallEnabled(true)`), incomplete rounds had their
     entire `tool_calls` stripped, losing native `assistant(tool_calls) ->
     role=tool` presentation of completed sibling tool results.

---

## 2. Alternatives Considered & Trade-Offs

### Option A: Pre-Dispatch WAL + Dual-Write Coordinator + In-Memory Observer (earlier #2759/#2760/#2761)
- Persisted versioned `__tool_execution_v1/` session-state snapshots around
  every tool call and exposed an in-process `ExecutionObserver`.
- **Why not chosen**: per-tool write amplification forced an opt-in flag, and
  an in-process observer cannot enforce cross-process external write mutual
  exclusion (which belongs to downstream idempotency keys, CAS, or distributed
  locks).

### Option B: Background Drain On
- Kept `runEventLoop` draining `agentEventCh` in the background after closing
  `processedEventCh` so late cancelled tool returns would still append to
  `Session.Events`.
- **Why not chosen**: conflicts with `main`'s existing `context.Canceled`
  semantics, adds drain complexity across agent wrappers, and risks breaking
  structured tool output schemas if cancellation prose is injected into raw tool
  outputs.

### Option C: Persisting Framework-Synthesized `tool.response` Events Into `Session.Events`
- Synchronously wrote a synthetic `ObjectTypeToolResponse` event containing a
  framework-defined JSON payload (`{"status":"cancelled",...}`) into
  `Session.Events`.
- **Why not chosen (critical flaw)**:
  - **Breaks user-defined `tool.response` type contracts**: each tool owns the
    output schema of its persisted `tool.response` content (typed Go structs,
    JSON arrays, plain strings, or custom formats). Consumers iterating
    `evt.IsToolResultResponse()` and decoding `Content` by `ToolName` fail or
    silently unmarshal zero values on framework-forged `tool.response` events.
  - Conflates the **persisted fact log (`Session.Events`)** with the **LLM wire
    projection (`model.Request.Messages`)**.

### Option D (Chosen): Pure Read-Side Request-Only Projection (Symmetric With `#2780`)
- **Core invariant**: **zero write-side intrusion**—never forge `tool.response`
  in `Session.Events`, never add hidden keys to `Session.State`, and extend the
  proven pure read-side request-only projection from `content_interrupted_tools.go`
  (`openai.responses`) to **OpenAI Chat Completions (`model/openai`)**:
  1. **Zero write-side changes**:
     - Preserves `main`'s existing distinction between `context.Canceled` (late
       returns are not persisted) and `context.DeadlineExceeded` (retains
       `persistFunctionResponseAfterDeadline` best-effort persistence of real
       late evidence).
     - Every persisted `tool.response` in `Session.Events` remains **100% real
       user-typed tool output**.
     - Works even after a hard crash / OOM / `kill -9` where `runner.completion`
       never had a chance to run.
  2. **Read-side projection (scoped strictly to Chat Completions)**:
     - Opted in exclusively by `model/openai` via
       `internal/modelrequest.SupportsInterruptedToolResults` (forwarded by
       `model/failover` and `model/hedge` when all candidates opt in), leaving
       Anthropic / Gemini / Bedrock untouched.
     - Reuses `visibleUserTurns`: an earlier non-native `assistant(tool_calls)`
       round is considered superseded only when a newer Runner user turn exists
       (so explicit empty-message `WithResume(true)`, `LongRunning`, and
       `Deferred` flows remain untouched).
     - After windowing and compaction, injects request-only `role=tool` messages
       into `model.Request.Messages` for unanswered calls—never mutating
       `Session.Events`.
     - If a real `deadline` tool result later persists, `rearrangeAsyncFuncRespHist`
       places it beside its call and the projection automatically yields to the
       real result.

### Comparison Summary

| Dimension | Option A (WAL + Observer) | Option B (Drain On) | Option C (Forged `tool.response` in Session) | Option D (Chosen: Pure Read-Side Projection) |
| :--- | :--- | :--- | :--- | :--- |
| **Breaks user `tool.response` type contracts?** | No | If text-wrapped | **Yes** | **Never (zero forged events)** |
| **Write-side changes / extra writes** | High | Medium | +1 event on cancel | **Zero write-side changes / zero writes** |
| **Recovers after OOM / `kill -9`?** | Needs WAL | No | No | **Yes (pure read-side detection)** |
| **Blocks next turn?** | If waiting | No | No | **Never** |
| **Preserves `main` `cancel` vs. `deadline`?** | No | No | No | **Yes** |
| **Symmetric with `openai.responses` (#2780)?** | No | No | Conflicts | **100% symmetric** |

---

## 3. Design Details

### 3.1 Chat Completions Protocol Scoping
- `internal/modelrequest.SupportsInterruptedToolResults(m)` checks explicit
  adapter opt-in.
- Only `model/openai` (Chat Completions) opts in, with `model/failover` and
  `model/hedge` forwarding when all candidates opt in.
- `model.Info.ProviderDataProtocol` remains empty on `model/openai` so native
  `ProviderData` routing logic is unaffected.

### 3.2 Honest Neutral Wording & Feature Interactions
- **Honest semantics** (reusing the exact wording from `openai.responses` in
  `content_interrupted_tools.go`):
  ```text
  No result is available for this tool call. The previous run may have been interrupted before the result was recorded. The tool may already have run, and its outcome is unknown.
  ```
- **Per-call mode (`WithToolResultEventPerCallEnabled(true)`)**: when sibling A
  persisted a real typed result before interruption and B has no result, once
  superseded by a newer user turn, Turn 2 preserves A's real result and projects
  B's request-only message instead of stripping the round. Non-superseded
  incomplete rounds preserve existing behavior.
- **Real results take precedence**: if a `deadline_exceeded` late tool result
  subsequently persists, `rearrangeAsyncFuncRespHist` pairs it with its call and
  the projection automatically uses the real output.

---

## 4. Explicit Boundaries & Separated Companion Fixes

This PR focuses strictly on **pure read-side Chat Completions continuation**.
Related issues are cleanly separated into independent PRs:

1. **Cross-turn stale `StateDelta` protection (PR #2829)**: strips stale
   `StateDelta` in `persistFunctionResponseAfterDeadline` when a newer turn has
   already written to the session (checked via `SessionService.GetSession`).
2. **`agent.Invocation.noticeChannels` concurrency fix (PR #2830)**:
   synchronizes `Invocation.Clone`/`View`/`SyncView` reads/writes of
   `noticeChannels` under `noticeMu` against `CleanupNotice`.
3. **Cross-process external write mutual exclusion**: belongs to tool `ctx`
   propagation plus downstream idempotency keys, CAS, or distributed locks.

---

## 5. Runnable Example

See `examples/cancelcontinue/` (OpenAI Chat Completions, verified live against
Hunyuan `hy4` and GPT `gpt-6-luna`):
1. Streaming text cancel & immediate Turn 2 continuation;
2. Slow tool cancel confirming zero forged `tool.response` in `Session.Events`,
   zero hidden keys in `Session.State`, and request-only Chat Completions
   pairing with zero `[orphan_tool_call]` downgrade;
3. Per-call fast + slow tool cancel confirming strict typed deserialization
   (`DisallowUnknownFields`) of every persisted `tool.response` in
   `Session.Events` while Turn 2 sees both the real result and the interrupted
   tool notice.
