# Cancel and Continue Example

This example demonstrates cancelling an in-flight `Runner.Run` and continuing
immediately on the same session via protocol-agnostic pure read-side
request-only projection (shown here with `model/openai` Chat Completions; the
same projection applies across all standard model adapters).

When a run is cancelled while tool calls are in progress:
- Neither `Session.Events` nor `Session.State` is polluted with forged
  `tool.response` events or internal hidden state keys, keeping user-defined
  tool output schemas 100% intact.
- On the next user turn, `ContentRequestProcessor` detects the superseded
  assistant tool-call round and projects request-only `role=tool` messages into
  `model.Request.Messages` with zero `[orphan_tool_call]` downgrade.

## What It Demonstrates

1. **Demo 1 — Streaming text cancel & continue**: cancels a streaming assistant
   response after 3 chunks and immediately continues on the same session.
2. **Demo 2 — Slow tool cancel with pure Session & request-only projection**:
   cancels Turn 1 while a slow tool is executing, verifies `Session.Events` has
   zero forged `tool.response` events and `Session.State` has zero hidden keys,
   and verifies Turn 2 receives a request-only `role=tool` message with zero
   `[orphan_tool_call]` downgrade.
3. **Demo 3 — Per-call typed session purity**: runs `validate_order` (fast) and
   `charge_order` (slow) with `WithToolResultEventPerCallEnabled(true)`, cancels
   while `charge_order` is blocked, strictly decodes every persisted
   `tool.response` in `Session.Events` into `typedOrderResult` (with
   `DisallowUnknownFields`), and confirms Turn 2 sees both `validate_order`'s
   real result and `charge_order`'s request-only interrupted message.

## Running

Set OpenAI-compatible credentials (either `OPENAI_BASE_URL` or `BASE_URL`, plus
`OPENAI_API_KEY` and optional `MODEL_NAME`):

```bash
cd examples
go run ./cancelcontinue -model "$MODEL_NAME"

# For reasoning models on /v1/chat/completions that require disabling reasoning
# when calling function tools (e.g. gpt-6-luna):
go run ./cancelcontinue -model "$MODEL_NAME" -reasoning-effort none
```
