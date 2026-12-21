# Tool Interrupt (External Tool Execution) Example

This example demonstrates how to **interrupt tool execution** in an agent run,
execute the tool externally (for example, in a client or an upstream service),
and then feed the tool result back to the agent so the **Large Language Model
(LLM)** can continue.

## Why this example exists

By default, when an LLM returns `tool_calls`, the framework executes the tools
automatically and then sends the tool results back to the LLM.

In some systems, you want a different control flow:

- The agent should **only proxy** tool calls (do not auto-execute).
- The caller decides how to execute the tool (for example, an external tool,
  a Model Context Protocol (MCP) tool, or a business-specific tool runtime).
- The caller sends a `role=tool` message back to the agent so the LLM can use
  the tool result and produce the final answer.

This matches the common protocol order:

`system → user → assistant(tool_calls) → tool(tool_result) → assistant(answer)`

## Key API

- `agent.WithExternalTools(...)`
  - Adds caller-executed tools for one run.
  - The model can call these tools, but the framework does not execute them.
  - The tool only needs a declaration (`name`, `description`, `input_schema`)
    when the caller will execute it outside the framework.
- `model.NewToolMessage(...)`
  - Sends the external tool result back with the original `tool_call_id`.
  - The next `runner.Run` continues the same session from that result.

Keep the original ID when returning a result. If two calls with the same
ID are still pending, a reply carrying only that ID may leave both outcomes
unknown. For example, if two orders share one ID, the result for the second
order can disambiguate a late reply for the first when the second result
matches its own invocation and request.

Use `agent.WithToolExecutionFilter(...)` when the tool is already registered on
the agent and only its execution policy should change for a run.

## Prerequisites

- Go 1.23 or later (this `examples/` module uses its own `go.mod`)
- Valid OpenAI-compatible API key (for example, `OPENAI_API_KEY`)

## Usage

```bash
cd examples/toolinterrupt
export OPENAI_API_KEY="your-api-key-here"
go run . -model deepseek-v4-flash
```

Try asking anything. The agent is instructed to always call the external tool
first, then answer based on the tool result.

## What you will see

1. The model emits a tool call (but it is **not executed** by the agent).
2. The demo "client" executes the tool externally.
3. The demo sends a `role=tool` message back.
4. The model continues and produces the final answer using the tool output.

## See also

- `examples/humaninloop/` demonstrates a Human-in-the-Loop (HIL) pattern using a
  long-running tool.
- This example focuses on **manual tool execution** (interrupt + resume).
