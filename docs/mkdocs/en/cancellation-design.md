# Cancellation Design: Persisted Facts vs. Pure Read-Side Projection

This document explains **why** tRPC-Agent-Go separates persisted session facts
from request-time LLM message projection when a run is interrupted during tool
execution, the alternatives evaluated, and the trade-offs behind the chosen
approach: **zero write-side intrusion (never forging `tool.response` events in
`Session.Events` or adding hidden keys to `Session.State`) with unified,
protocol-agnostic pure read-side request-only `role=tool` projection**.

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
  (PR `#2780`) already handled continuation via pure read-side request-only
  projection. For **ordinary (non-`ProviderData`) tool rounds** across standard
  model adapters (OpenAI Chat Completions, Anthropic, Gemini, Bedrock, Hunyuan,
  Ollama, HuggingFace, and custom `model.Model` wrappers), however, the next
  turn fell through to two legacy behaviors:
  1. **Ambiguous downgrade**: `internal/toolcall/sanitize.go` downgraded
     unanswered calls into generic `[orphan_tool_call]` user messages—telling
     the model only "no matching tool result exists" rather than clearly stating
     the previous run may have been interrupted with unknown external side
     effects.
  2. **Lost completed siblings in per-call mode**: with
     `WithToolResultEventPerCallEnabled(true)`, `rearrangeAsyncFuncRespHist`
     stripped the entire `tool_calls` round when any sibling was missing,
     discarding completed sibling results alongside the interrupted call.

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

### Option D (Chosen): Unified Protocol-Agnostic Pure Read-Side Projection
- **Core invariant**: **zero write-side intrusion** and **zero model-adapter
  API expansion**—never forge `tool.response` in `Session.Events`, never add
  hidden keys to `Session.State`, and unify native (`openai.responses`) and
  ordinary (`ProviderData == nil`) interrupted tool projection in a single
  read-side path in `internal/flow/processor/content_interrupted_tools.go`:
  1. **Zero write-side changes**:
     - Preserves `main`'s existing distinction between `context.Canceled` (late
       returns are not persisted) and `context.DeadlineExceeded` (retains
       `persistFunctionResponseAfterDeadline` best-effort persistence of real
       late evidence).
     - Every persisted `tool.response` in `Session.Events` remains **100% real
       user-typed tool output**.
     - Works even after a hard crash / OOM / `kill -9` where `runner.completion`
       never had a chance to run.
  2. **Protocol-agnostic read-side projection**:
     - Standard `model.Message` (`RoleAssistant` + `ToolCalls` paired with
       `RoleTool`) is already the framework's universal IR translated by every
       model adapter (OpenAI Chat Completions, Anthropic, Gemini, Bedrock,
       Hunyuan, Ollama, HuggingFace, failover/hedge, and custom `model.Model`
       decorators), so **no model-adapter opt-in interface or public API change
       is needed**.
     - Reuses `visibleUserTurns` with root-invocation lineage resolution: an
       earlier tool round (including child invocations under `GraphAgent`,
       `ChainAgent`, `ParallelAgent`, or agent transfers) is considered
       superseded only when a newer Runner user turn exists. Explicit
       empty-message `WithResume(true)` and active delegated `AgentTool` calls
       remain untouched.
     - After windowing (`MaxHistoryRuns`) and compaction, injects request-only
       `role=tool` messages into `model.Request.Messages` aligned to the
       assistant's `ToolCalls` declaration order—compatible with both
       ID-matched adapters (OpenAI, Anthropic, Bedrock) and position-matched
       adapters (Gemini)—while never mutating `Session.Events`.
     - If a real `deadline` tool result later persists, `rearrangeAsyncFuncRespHist`
       places it beside its call and the projection automatically yields to the
       real result.

### Comparison Summary

| Dimension | Option A (WAL + Observer) | Option B (Drain On) | Option C (Forged `tool.response` in Session) | Option D (Chosen: Unified Pure Read-Side Projection) |
| :--- | :--- | :--- | :--- | :--- |
| **Breaks user `tool.response` type contracts?** | No | If text-wrapped | **Yes** | **Never (zero forged events)** |
| **Write-side changes / extra writes** | High | Medium | +1 event on cancel | **Zero write-side changes / zero writes** |
| **Public API changes** | High | Low | Metadata fields | **Zero public API changes** |
| **Recovers after OOM / `kill -9`?** | Needs WAL | No | No | **Yes (pure read-side detection)** |
| **Blocks next turn?** | If waiting | No | No | **Never** |
| **Preserves `main` `cancel` vs. `deadline`?** | No | No | No | **Yes** |
| **Adapter coverage** | All | All | All | **All standard adapters + `openai.responses`** |

---

## 3. Design Details

### 3.1 Single-Path Superseded Round Binding
- `bindSupersededToolRounds` scans `sessionEvents` once in reverse order and
  records both native `openai.responses` (`ProviderData != nil`) rounds and
  ordinary (`ProviderData == nil`) assistant tool-call rounds in a single
  `supersededToolRounds` map.
- Root-invocation resolution (`rootInvocationID`) walks `ParentInvocationID`
  links so:
  - Active delegated child invocations (e.g., `AgentTool` running inside the
    current root turn) are never falsely treated as superseded;
  - Superseded child invocations (e.g., `GraphAgent` / `ChainAgent` /
    transferred sub-agents cancelled in an earlier turn) are properly detected
    and projected on the next user turn.

### 3.2 Honest Neutral Wording & Feature Interactions
- **Honest semantics** (shared across `openai.responses` and all ordinary
  adapters, never falsely claiming a tool did not execute or was rolled back):
  ```text
  No result is available for this tool call. The previous run may have been interrupted before the result was recorded. The tool may already have run, and its outcome is unknown.
  ```
- **Long-running tools (`LongRunningToolIDs`)**: when external callers reply
  directly with `role=tool` (no new user turn), the round is not superseded and
  stays untouched. If the user sends a new chat turn before a long-running
  tool result arrives, the placeholder uses accurate non-interruption wording:
  ```text
  No result is available for this long-running tool call yet. The tool may still be running, and its outcome is unknown.
  ```
- **Per-call mode (`WithToolResultEventPerCallEnabled(true)`)**: when sibling A
  or B persisted a real typed result before interruption and the other sibling
  is missing, once superseded by a newer user turn, Turn 2 preserves the real
  result and interleaves the request-only message in `ToolCalls` declaration
  order instead of stripping the round. Non-superseded incomplete rounds
  preserve existing behavior.
- **Real results take precedence**: if a `deadline_exceeded` late tool result
  subsequently persists, `rearrangeAsyncFuncRespHist` pairs it with its call and
  the projection automatically uses the real output.
- **Malformed / unpairable calls still sanitize**: tool calls with empty IDs,
  invalid JSON arguments, or schema mismatches remain handled by
  `internal/toolcall/sanitize.go` (`[orphan_tool_call]` / `[invalid_tool_call]`).

---

## 4. Explicit Boundaries & Separated Companion Fixes

This PR focuses strictly on **unified pure read-side interrupted tool
projection**. Related issues are cleanly separated into independent PRs:

1. **Cross-turn stale `StateDelta` protection (PR #2829)**: strips stale
   `StateDelta` in `persistFunctionResponseAfterDeadline` when a newer turn has
   already written to the session (checked via `SessionService.GetSession`).
2. **`agent.Invocation.noticeChannels` concurrency fix (PR #2830)**:
   synchronizes `Invocation.Clone`/`View`/`SyncView` reads/writes of
   `noticeChannels` under `noticeMu` against `CleanupNotice`.
3. **Batch vs. per-call result retention on `Cancel`**: because `Cancel` does
   not add write-side draining, only `WithToolResultEventPerCallEnabled(true)`
   retains sibling results persisted before cancellation; batch-mode partial
   completions or late post-cancel returns are not persisted and are surfaced
   honestly as unknown outcomes.
4. **Cross-process external write mutual exclusion**: belongs to tool `ctx`
   propagation plus downstream idempotency keys, CAS, or distributed locks.

---

## 5. Runnable Example

See `examples/cancelcontinue/` (demonstrated with `model/openai` Chat
Completions, verified live against Hunyuan `hy4` and GPT `gpt-6-luna`):
1. Streaming text cancel & immediate Turn 2 continuation;
2. Slow tool cancel confirming zero forged `tool.response` in `Session.Events`,
   zero hidden keys in `Session.State`, and request-only `role=tool` pairing
   with zero `[orphan_tool_call]` downgrade;
3. Per-call fast + slow tool cancel confirming strict typed deserialization
   (`DisallowUnknownFields`) of every persisted `tool.response` in
   `Session.Events` while Turn 2 sees both the real result and the interrupted
   tool notice.
