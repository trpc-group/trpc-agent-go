# Runner Component User Guide

## Overview

Runner provides the interface to run Agents, responsible for session management and event stream processing. The core responsibilities of Runner are: obtain or create sessions, generate an Invocation ID, call the Agent (via `agent.RunWithPlugins`), process the returned event stream, and append non-partial response events to the session.

### 🎯 Key Features

- **💾 Session Management**: Obtain/create sessions via sessionService, using inmemory.NewSessionService() by default.
- **🔄 Event Handling**: Receive Agent event streams and append non-partial response events to the session.
- **🆔 ID Generation**: Automatically generate Invocation IDs and event IDs.
- **📊 Observability Integration**: Integrates telemetry/trace to automatically record spans.
- **✅ Completion Event**: Generates a `runner.completion` event after the Agent event stream ends.
- **🔌 Plugins**: Register once on a Runner to apply global hooks across agent, tool, and model lifecycles.

## Architecture

```text
┌─────────────────────┐
│       Runner        │  - Session management.
└─────────┬───────────┘  - Event stream processing.
          │
          │ agent.RunWithPlugins(ctx, invocation, r.agent)
          │
┌─────────▼───────────┐
│       Agent         │  - Receives Invocation.
└─────────┬───────────┘  - Returns <-chan *event.Event.
          │
          │ Implementation is determined by the Agent.
          │
┌─────────▼───────────┐
│    Agent Impl       │  e.g., LLMAgent, ChainAgent.
└─────────────────────┘
```

## 🚀 Quick Start

### 📋 Requirements

- Go 1.21 or later.
- Valid LLM API key (OpenAI-compatible interface).
- Redis (optional, for distributed session management).

### 💡 Minimal Example

```go
package main

import (
	"context"
	"fmt"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

func main() {
	// 1. Create model.
	llmModel := openai.New("deepseek-v4-flash")

	// 2. Create Agent.
	a := llmagent.New("assistant",
		llmagent.WithModel(llmModel),
		llmagent.WithInstruction("You are a helpful AI assistant."),
		llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}), // Enable streaming output.
	)

	// 3. Create Runner.
	r := runner.NewRunner("my-app", a)
	defer r.Close()  // Ensure cleanup (trpc-agent-go >= v0.5.0)

	// 4. Run conversation.
	ctx := context.Background()
	userMessage := model.NewUserMessage("Hello!")

	eventChan, err := r.Run(ctx, "user1", "session1", userMessage, agent.WithRequestID("request-ID"))
	if err != nil {
		panic(err)
	}

	// 5. Handle responses.
	for event := range eventChan {
		if event.Error != nil {
			fmt.Printf("Error: %s\n", event.Error.Message)
			continue
		}

		if len(event.Response.Choices) > 0 {
			fmt.Print(event.Response.Choices[0].Delta.Content)
		}

		// Recommended: stop when Runner emits its completion event.
		if event.IsRunnerCompletion() {
			break
		}
	}
}
```

### 🚀 Run the Example

```bash
# Enter the example directory.
cd examples/runner

# Set API key.
export OPENAI_API_KEY="your-api-key"

# Basic run.
go run main.go

# Use Redis session.
docker run -d -p 6379:6379 redis:alpine
go run main.go -session redis

# Custom model.
go run main.go -model "gpt-4o-mini"
```

### 💬 Interactive Features

After running the example, the following special commands are supported:

- `/history` - Ask AI to show conversation history.
- `/new` - Start a new session (reset conversation context).
- `/exit` - End the conversation.

When the AI uses tools, detailed invocation processes will be displayed:

```text
🔧 Tool Call:
   • calculator (ID: call_abc123)
     Params: {"operation":"multiply","a":25,"b":4}

🔄 Executing...
✅ Tool Response (ID: call_abc123): {"operation":"multiply","a":25,"b":4,"result":100}

🤖 Assistant: I calculated 25 × 4 = 100 for you.
```

## 🔧 Core API

### Create Runner

```go
// Basic creation.
r := runner.NewRunner(appName, agent, options...)

// Common options.
r := runner.NewRunner("my-app", agent,
    runner.WithSessionService(sessionService),  // Session service.
)
```

### 🧩 Request-Scoped Agent Creation (Agent Factory)

By default, `runner.NewRunner(...)` takes a fully built `agent.Agent` and
reuses that same instance for every request.

If your agent needs **request-specific configuration** (for example, prompt,
model, sandbox instance, tools), you can build a fresh agent for every run.

#### Option A: Create the default agent on demand

```go
r := runner.NewRunnerWithAgentFactory(
    "my-app",
    "assistant",
    func(ctx context.Context, ro agent.RunOptions) (agent.Agent, error) {
        // Use ro (or ro.RuntimeState / ro.CustomAgentConfigs) to decide
        // how to build the agent for this request.
        a := llmagent.New("assistant",
            llmagent.WithInstruction(ro.Instruction),
        )
        return a, nil
    },
)
```

#### Option B: Register named factories and select them by name

```go
r := runner.NewRunner("my-app", defaultAgent,
    runner.WithAgentFactory("sandboxed", func(
        ctx context.Context,
        ro agent.RunOptions,
    ) (agent.Agent, error) {
        return llmagent.New("sandboxed"), nil
    }),
)

events, err := r.Run(ctx, userID, sessionID, message,
    agent.WithAgentByName("sandboxed"),
)
_ = events
_ = err
```

Notes:

- The factory is called once per `Runner.Run(...)`.
- `agent.WithAgent(...)` still overrides everything (useful for tests).
- Runner factories select the root Agent for a run. To configure specialists
  that a parent Agent can delegate to, use `WithSubAgents`. For request-scoped
  or lazily constructed SubAgents, see
  [Dynamic SubAgents and Agent Factories](./multiagent.md#dynamic-subagents-and-agent-factories).

#### Resource Ownership Inside Agent Factories

`AgentFactory` is ideal for request-scoped Agent construction, but it
**does not transfer ownership of resources** created inside the factory.

- The `Runner` only asks the factory for an `agent.Agent`.
- `Runner.Close()` only closes resources created or owned by the Runner
  itself; it does **not** automatically close request-scoped
  `tool.ToolSet` instances, temporary MCP connections, sandbox sessions,
  or similar resources created inside the factory.
- The reason is structural: the `agent.Agent` interface does not expose a
  `Close()` method, so the Runner has no generic way to reclaim those
  resources.

Recommended patterns:

- If a `ToolSet` or external connection can be reused across requests,
  create it once outside the factory, reuse it inside the factory, and
  close it during application shutdown.
- If a resource must be created per request, the caller should clean it
  up explicitly after that run finishes. Common patterns are wrapping the
  Agent with cleanup logic, or running cleanup from an after-agent
  callback.

This boundary is especially important when using MCP ToolSets. See the
ToolSet lifecycle notes in the `tool` documentation for more details.

### Resume the Next User Turn at a Specific Agent

In a multi-Agent conversation, a transferred SubAgent may ask the user for
missing information. The next request is a brand-new `Runner.Run(...)` call, so
`Runner` needs an explicit signal if that next user message should resume at
the same Agent instead of the normal entry Agent.

Enable the one-shot route consumer on Runner:

```go
r := runner.NewRunner(
    "crm-app",
    coordinatorAgent,
    runner.WithAwaitUserReplyRouting(true),
)
```

There are two ways to produce that route:

1. `LLMAgent`: enable `llmagent.WithAwaitUserReplyTool(true)` and instruct the
   model to call `await_user_reply` immediately before it asks the user for
   missing information.
2. Custom Agent implementations: call `agent.MarkAwaitingUserReply(invocation)`
   before you emit the final clarifying question event.

#### Low-Level Example for a Custom Agent

```go
type clarifierAgent struct{}

func (a *clarifierAgent) Run(
    ctx context.Context,
    inv *agent.Invocation,
) (<-chan *event.Event, error) {
    ch := make(chan *event.Event, 1)
    go func() {
        defer close(ch)

        if missingPhoneNumber(inv.Message) {
            _ = agent.MarkAwaitingUserReply(inv)
            _ = agent.EmitEvent(
                ctx,
                inv,
                ch,
                event.NewResponseEvent(
                    inv.InvocationID,
                    inv.AgentName,
                    &model.Response{
                        Done: true,
                        Choices: []model.Choice{{
                            Index: 0,
                            Message: model.Message{
                                Role:    model.RoleAssistant,
                                Content: "What phone number should I save?",
                            },
                        }},
                    },
                ),
            )
            return
        }

        _ = agent.EmitEvent(
            ctx,
            inv,
            ch,
            event.NewResponseEvent(
                inv.InvocationID,
                inv.AgentName,
                &model.Response{
                    Done: true,
                    Choices: []model.Choice{{
                        Index: 0,
                        Message: model.Message{
                            Role:    model.RoleAssistant,
                            Content: "Profile updated.",
                        },
                    }},
                },
            ),
        )
    }()
    return ch, nil
}
```

Behavior summary:

- The route is stored in session state as a stable agent path, not by
  mutating message roles.
- It is consumed once, right before the next user turn starts.
- `agent.WithAgent(...)` and `agent.WithAgentByName(...)` still take
  precedence.
- If the recorded Agent path no longer exists, Runner clears the stale route
  and falls back to the default entry Agent.
- Nested SubAgents are resumed by their full invocation path, so the common
  `coordinator + WithSubAgents(...)` setup works without manually registering
  every child Agent.

Advanced note:

- The built-in `Runner` records the stable root lookup key automatically,
  including `AgentFactory` cases where the runtime `Info().Name` differs from
  the registered factory name.
- If you build and run invocations manually outside `Runner`, and the stable
  root lookup key is different from `inv.AgentName`, call
  `agent.SetAwaitUserReplyRootLookupName(inv, rootLookupName)` before the
  Agent emits its final clarifying reply.

### 🔌 Plugins

Runner plugins are global, runner-scoped hooks. Register plugins once and they
will apply automatically to all agents, tools, and model calls executed by that
Runner.

```go
import "trpc.group/trpc-go/trpc-agent-go/plugin"

r := runner.NewRunner("my-app", a,
    runner.WithPlugins(
        plugin.NewLogging(),
        plugin.NewGlobalInstruction("You must follow security policies."),
    ),
)
defer r.Close()
```

Notes:

- Plugin names must be unique per Runner.
- Plugins run in the order they are registered.
- If a plugin implements `plugin.Closer`, Runner will call it in `Close()`.

If a plugin should affect only one run, pass it to `Run` as a RunOption:

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    plugin.WithPlugins(requestPlugin),
)
```

Per-run plugins run after Runner-level plugins and only affect this `Run`.
Runner does not call `Close()` on these plugins when the run ends; if a plugin
owns external resources, the caller must manage them. See the
[plugin documentation](plugin.md) for the full scope, execution order, and
lifecycle details.

### 🔄 Ralph Loop Mode

Ralph Loop is an "outer loop" mode. Instead of trusting a Large Language Model
(LLM) to decide when it is done, Runner will keep iterating until a verifiable
completion condition is met.

Common completion conditions:

- A completion promise in the assistant output (for example,
  `<promise>DONE</promise>`).
- A verification command exits with code 0 (for example, `go test ./...`).
- Additional custom checks via `runner.Verifier`.
- `MaxIterations` is always recommended as a safety valve.

```go
r := runner.NewRunner("my-app", a,
    runner.WithRalphLoop(runner.RalphLoopConfig{
        MaxIterations:     20,
        CompletionPromise: "DONE",
        VerifyCommand:     "go test ./... -count=1",
        VerifyTimeout:     2 * time.Minute,
    }),
)
```

When `MaxIterations` is reached without success, Runner emits an error event
with error type `stop_agent_error`.

### Run Conversation

```go
// Execute a single conversation.
eventChan, err := r.Run(ctx, userID, sessionID, message, options...)
```

#### Request ID (requestID) and Run Control

Each call to `Runner.Run` is a **run**. If you want to cancel a run or query
its status, you need a request identifier (requestID).

You can provide your own requestID (recommended) via `agent.WithRequestID`
(for example, a Universally Unique Identifier (UUID)). Runner injects it into
every emitted `event.Event` (`event.RequestID`).

```go
requestID := "req-123"

eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithRequestID(requestID),
)
if err != nil {
    panic(err)
}

managed := r.(runner.ManagedRunner)
status, ok := managed.RunStatus(requestID)
_ = status
_ = ok

// Cancel the run by requestID.
managed.Cancel(requestID)
```

#### Queue a New User Message into the Same Run

Sometimes you do not want to start a second run. You want to keep the current
`requestID`, queue a new `role=user` message, and insert it only after the
current assistant round is finished.

Use `runner.EnqueueUserMessage(...)`:

```go
requestID := "req-123"

eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    model.NewUserMessage("Draft a launch note."),
    agent.WithRequestID(requestID),
)
if err != nil {
    panic(err)
}

go func() {
    time.Sleep(time.Second)
    err := runner.EnqueueUserMessage(
        r,
        requestID,
        model.NewUserMessage("Also make the tone warmer."),
    )
    if err != nil {
        log.Printf("enqueue steer failed: %v", err)
    }
}()

_ = eventChan
```

Think of one assistant output as one round:

- If the assistant only replies with text, the round ends at that reply
- If the assistant emits `tool_call`s, the round ends only after that whole
  tool batch finishes

The queued user message can only be inserted between rounds. It is never
inserted in the middle of a round.

The simplest valid shape is:

```text
user(Q1)
assistant(tool_call A)
tool(result A)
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

It will not insert like this:

```text
user(Q1)
assistant(tool_calls A, B)
tool(result A)
user(Q2, queued steer)
tool(result B)
```

because that would break the `tool_call -> tool_response` structure of the
same assistant round.

So the behavior is:

- This does **not** start a second run
- The message is queued first, not written to session immediately
- It is appended only after the previous assistant round and its tool work are
  fully finished
- This keeps the `tool_call -> tool_response` structure intact
- If the run has already finished, enqueue returns an error

If you want the implementation-level mapping, this happens after one
`runOneStep()` finishes and before the next `runOneStep()` starts.

Runnable example: `examples/steer/`

#### Receive a Result Event for Each Tool Call

When one model response requests multiple tools, Runner normally waits for all
of them to finish and emits one combined `tool.response` event. To emit one
result event as each tool call completes instead, enable this option for the
`Run` call:

This option applies only to multi-tool rounds handled entirely by Runner with
no long-running tools; all other rounds keep their existing execution and event
behavior.

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithToolResultEventPerCallEnabled(true),
)
```

With the option enabled:

- `eventChan` receives one final `tool.response` event as each call completes.
  Each event contains one call result; use the result message's `ToolID` to
  match it to the original call.
- No additional combined result event is emitted.
- Each result event is saved separately in the Session.
- Results from parallel tools arrive in completion order, which may differ
  from the order in which the model requested the tools.
- `StateDelta` and `Actions.SkipSummarization` describe the whole tool-call
  round, not an individual result. Earlier result events do not carry them;
  read them from the last result event, or from the terminal error event if
  the round ends early.

For example, if the model requests A and then B, but B finishes first:

```text
eventChan receives: result B -> result A
results sent to model: result A -> result B
```

This option only changes when your application receives the results. Runner
still waits for every tool call to finish before making the next model
request, and sends the results to the model in the original tool-call order.

#### Per-Request App Name Override (multi-tenant isolation)

By default, Runner uses the `appName` supplied at construction for session keys
and event filter keys. If a single Runner instance serves multiple projects or
tenants, you can override the app name on each `Run` call with
`agent.WithAppName`:

```go
// One runner, two projects.
r := runner.NewRunner("default-app", myAgent)

// Project A — sessions are stored under "project-a".
evA, _ := r.Run(ctx, userID, sessionID, msg,
    agent.WithAppName("project-a"),
)

// Project B — sessions are stored under "project-b", fully isolated from A.
evB, _ := r.Run(ctx, userID, sessionID, msg,
    agent.WithAppName("project-b"),
)
```

When `WithAppName` is **not** provided (or the value is empty), the runner
falls back to the constructor-supplied default app name. The override affects:

| Dimension | Default (no override) | With `WithAppName("X")` |
|---|---|---|
| `session.Key.AppName` | constructor `appName` | `"X"` |
| Default `EventFilterKey` | constructor `appName` | `"X"` |

Other runner-level registrations (observability `appid`, agent registry) remain
bound to the original constructor `appName`.

> **Note**
>
> `appName` must not be empty. If neither the constructor nor `WithAppName`
> provides a non-empty value, the session service returns
> `session.ErrAppNameRequired`.

#### Detached Cancellation (background execution)

In Go, `context.Context` (often named `ctx`) carries both cancellation and a
deadline. By default, Runner stops when `ctx` is cancelled.

If you want the run to continue after a parent cancellation, enable detached
cancellation and use a timeout to bound the total runtime:

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithRequestID(requestID),
    agent.WithDetachedCancel(true),
    agent.WithMaxRunDuration(30*time.Second),
)
```

Runner enforces the earlier of:

- the parent context deadline (if any)
- `MaxRunDuration` (if set)

> **Note**
>
> Detached cancellation is not supported for prompts served through the
> [ACP server](acp-server.md). The ACP server always keeps the prompt attached
> to its request context, overriding `agent.WithDetachedCancel(true)`
> configured through `WithRunOptions` or `WithRunOptionsFunc`. This lets ACP
> cancellation stop a prompt before execution starts as well as while it is
> running. Use detached cancellation only for direct Runner calls or other
> integrations whose cancellation contract permits background execution.

#### Persist Interrupted Assistant Text (opt-in)

By default, cancelling a streaming run does not write partial assistant chunks
to the Session. This preserves the common "cancel means discard the unfinished
reply" behavior.

If your product has a "continue from where it stopped" interaction, you can
opt in to persisting already-emitted assistant text when cancellation happens
before the model produces a normal final assistant message. Runner aggregates
assistant text deltas, synthesizes one non-partial assistant event, runs it
through event plugins, and appends it to the Session.

Enable it as a Runner default:

```go
r := runner.NewRunner("my-app", myAgent,
    runner.WithPersistInterruptedAssistant(true),
)
```

Or override it for one run:

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithPersistInterruptedAssistant(true),
)
```

You can also disable it for a single run even when the Runner default is
enabled:

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithPersistInterruptedAssistant(false),
)
```

This option only persists text assistant deltas. Tool-call deltas, tool
responses, and already-completed assistant messages are not converted into an
interrupted assistant event. GraphAgent workflows use the same Runner event
pipeline, so this option also applies to graph LLM node text chunks; no
graph-specific option is required.

#### Continue the Conversation After Stopping a Tool

Send a new user message with the same `userID` and `sessionID`.

```go
eventChan, err := r.Run(ctx, userID, sessionID, model.NewUserMessage("What happened?"))
```

When a new top-level user turn continues with the same Responses model that
issued the ordinary function calls, LLMAgent matches saved results by call ID without
re-executing those calls. It preserves real results, including empty results
and late results that can be attributed to a call unambiguously. For each
missing result, the outgoing request gets a placeholder explaining that the
previous run may have stopped before the outcome was recorded. The Session
retains the original events. If a real result is saved later, the next request
uses it in place of the placeholder. An earlier answer can still say the
outcome was unknown, and prompt-cache reuse can stop at the changed output.

If a new user message still fails with `function call "..." has no tool result`
when using a custom model wrapper, check that the wrapper forwards
`model.ProviderDataProjector` to the underlying Responses model so Runner can
match the native call IDs. For tool namespaces, also forward `model.ProviderDataRequestProjector` to resolve
registered tool names. Chat, `tool_search`, and other provider actions retain
their existing behavior.

By default, Runner saves parallel tool results together. If A returns while B
is running and the run stops before the combined result is saved, both appear
as unknown. With `agent.WithToolResultEventPerCallEnabled(true)`, a result
already saved for A reaches the model and only B appears as unknown.

#### Resume Interrupted Runs (tools-first resume)

To execute pending tool calls, pass an empty message with `agent.WithResume(true)`.

```go
eventChan, err := r.Run(ctx, userID, sessionID, model.Message{}, agent.WithResume(true))
```

With LLMAgent, Runner inspects the last persisted event. If it is an assistant
reply with `tool_calls`, Runner executes those calls using the agent's tools and
callbacks, saves the results, then calls the model. For Responses, it validates
the saved call against the selected model before executing any tools. A retry
can repeat an external action if the tool performed it before its result was
saved. If a later user message already superseded an older function call,
its missing result gets the same request-only placeholder described above.
Only the current pending round is eligible for execution during resume.

If the pending call is an `AgentTool` (static or dynamic), the child agent
starts a new task with the call's input. It does not inherit
`agent.WithResume(true)` from the parent run.

**Known limitation of explicit resume.** If parallel calls A and B were issued
and the last event is A's result, Runner skips tool recovery and reports B's
missing result before sending a Responses request. Send a new user message in
the same session to continue with A's recorded result and B's outcome marked
unknown, without rerunning either tool. [Recovery tracking issue](https://github.com/trpc-group/trpc-agent-go/issues/2757) · [Responses tool recovery](https://github.com/trpc-group/trpc-agent-go/blob/main/model/openai/sdkv3/responses/README.md#tool-recovery-boundaries)

#### Tool Call Arguments Auto Repair

Some models may emit non-strict JSON arguments for `tool_calls` (for example, unquoted object keys or trailing commas), which can break tool execution or external parsing.

When `agent.WithToolCallArgumentsJSONRepairEnabled(true)` is enabled in `runner.Run`, the framework will best-effort repair `toolCall.Function.Arguments`. For detailed usage, see [Tool Call Arguments Auto Repair](./runner.md#tool-call-arguments-auto-repair).

#### Provide Conversation History (auto-seed + session reuse)

If your upstream service maintains the conversation and you want the agent to
see that context, you can pass a full history (`[]model.Message`) directly. The
runner will seed an empty session with that history automatically and then
merge in new session events.

Option A: Use the convenience helper `runner.RunWithMessages`

```go
msgs := []model.Message{
    model.NewSystemMessage("You are a helpful assistant."),
    model.NewUserMessage("First user input"),
    model.NewAssistantMessage("Previous assistant reply"),
    model.NewUserMessage("What’s the next step?"),
}

ch, err := runner.RunWithMessages(ctx, r, userID, sessionID, msgs, agent.WithRequestID("request-ID"))
```

Example: `examples/runwithmessages` (uses `session/noop` and passes the
caller-owned complete history to `RunWithMessages` on every request)

Option B: Pass via RunOption explicitly (same philosophy as ADK Python)

```go
msgs := []model.Message{ /* as above */ }
ch, err := r.Run(ctx, userID, sessionID, model.Message{}, agent.WithMessages(msgs))
```

When `[]model.Message` is provided, the runner persists that history into the
session on first use (if empty). The content processor does not read this
option; it only derives messages from session events (or falls back to the
single `invocation.Message` if the session has no events). `RunWithMessages`
still sets `invocation.Message` to the latest user turn so graph/flow agents
that inspect it continue to work.

If the upstream application persists the complete history and Runner should not retain Sessions across requests, inject `session/noop` and pass the updated complete history through `RunWithMessages` on every request. Noop keeps the transient Session required by a single `Run`, but it does not restore data from a previous run. See [No Persistence (Noop)](./session/noop.md).

### User Message Rewriting

`agent.WithUserMessageRewriter(...)` rewrites the current-turn user message
before the run starts. The rewritten result is written into the session as the
effective input for the current turn and continues to participate in subsequent
turns. This is useful for adding business context, normalizing user wording, or
splitting one input into multiple messages that are easier for the model to
process.

The signature of `UserMessageRewriter` is:

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model"
)

type UserMessageRewriter func(
    ctx context.Context,
    args *UserMessageRewriteArgs,
) ([]model.Message, error)

type UserMessageRewriteArgs struct {
    AppName         string
    UserID          string
    SessionID       string
    RequestID       string
    OriginalMessage model.Message
}
```

`OriginalMessage` is the raw user input for the current turn. The other fields
provide stable identifiers for the current run.

The returned messages are processed in order. The last message becomes
`invocation.Message`, and any preceding messages are persisted as leading
messages for the same turn. This allows the interface to support both `1 -> 1`
rewrites and `1 -> N` expansions. If the same call also passes historical
messages via `agent.WithMessages(...)`, the rewritten result is written
together with that history. The rewriter must not return an empty slice; if it
does, the runner returns an error immediately.

Example:

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent"
    "trpc.group/trpc-go/trpc-agent-go/model"
)

func rewriteUserMessage(
    ctx context.Context,
    args *agent.UserMessageRewriteArgs,
) ([]model.Message, error) {
    raw := strings.TrimSpace(args.OriginalMessage.Content)
    if raw == "" {
        return []model.Message{args.OriginalMessage}, nil
    }
    if needsContext(raw) {
        const toolCallID = "call_business_context"
        businessContext := loadBusinessContext(raw)
        return []model.Message{
            model.NewUserMessage("Please interpret the following request with the business context below."),
            {
                Role:    model.RoleAssistant,
                Content: "I will load the business context before refining the user request.",
                ToolCalls: []model.ToolCall{{
                    Type: "function",
                    ID:   toolCallID,
                    Function: model.FunctionDefinitionParam{
                        Name:      "load_business_context",
                        Arguments: []byte(`{"source":"crm"}`),
                    },
                }},
            },
            model.NewToolMessage(toolCallID, "load_business_context", businessContext),
            model.NewUserMessage(raw),
        }, nil
    }
    return []model.Message{
        model.NewUserMessage("Please rewrite the following request into a clearer and more complete user message: " + raw),
    }, nil
}

eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    userMessage,
    agent.WithUserMessageRewriter(rewriteUserMessage),
)
```

A complete example is available at [examples/usermessagerewriter](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/usermessagerewriter).

#### Inject Per-run Context Messages (non-persistent)

If you need to provide extra context for **this turn only** (for example:
“rules”, dynamic constraints, retrieved passages, background knowledge) without
writing it into the session transcript, use one of these RunOptions:

- `agent.WithInjectedContextMessages(...)`: inject messages **before session history**
- `agent.WithLateContextMessages(...)`: inject messages **near the latest user turn**
  (after history, inserted before the latest user message)

Both options affect only the current model request and are not persisted into
the session events.

Runnable example: `examples/prompt/late_context_messages`.

### Override Runtime Surfaces for a Specific Node by `nodeID`

If you need to change one specific node in a `runner.Run(...)` call instead of
changing the entire agent, pass `agent.WithSurfacePatchForNode(nodeID, patch)`.

```go
var patch agent.SurfacePatch
patch.SetInstruction("Answer in one short paragraph.")

events, err := r.Run(
    ctx,
    userID,
    sessionID,
    model.NewUserMessage("Summarize this report."),
    agent.WithSurfacePatchForNode(nodeID, patch),
)
```

Prefer obtaining a stable `nodeID` from `structure.Export(...)` and then pass
it to `WithSurfacePatchForNode(...)`. If you need to patch multiple nodes in
the same run, pass multiple `WithSurfacePatchForNode(...)` options. For full
details and more examples, see [Agent: Override Runtime Surfaces by `nodeID`](./agent.md#override-runtime-surfaces-by-nodeid).

### Override `code executor` Per Run

If you need to specify a different execution environment for a particular
request on an agent that resolves its executor from `RunOptions.CodeExecutor`,
such as `LLMAgent`, pass `agent.WithCodeExecutor(exec)` to `runner.Run(...)`.

```go
events, err := r.Run(
    ctx,
    userID,
    sessionID,
    model.NewUserMessage("Run the release checklist skill."),
    agent.WithCodeExecutor(containerExec),
)
```

Notes:

- This option applies only to the current `runner.Run(...)` call and does not change the agent's default configuration.
- This option only applies to agents that read `RunOptions.CodeExecutor`. If you use a custom agent, make sure its implementation handles this run option.
- If the agent was created with `llmagent.WithCodeExecutor(...)`, the executor passed here temporarily overrides that default for this run.
- Capabilities that resolve their executor from `RunOptions.CodeExecutor` (for example `workspace_exec`) use the executor passed here for this run.
- If you do not want Markdown fenced code blocks in model replies to auto-execute, set `llmagent.WithEnableCodeExecutionResponseProcessor(false)` when creating the agent. See [Skill](./skill.md) for more details.

### ✅ Detecting End-of-Run and Reading Final Output (Graph-friendly)

When driving a GraphAgent workflow, the LLM’s “final response” is not the end of
the workflow—nodes like `output` may still be pending. Instead of checking
`Response.IsFinalResponse()`, always stop on the Runner’s terminal completion
event:

```go
for e := range eventChan {
    // ... print streaming chunks, etc.
    if e.IsRunnerCompletion() {
        break
    }
}
```

For convenience, Runner now propagates the graph’s final snapshot into this last
event. You can extract the final textual output via `graph.StateKeyLastResponse`:

```go
import "trpc.group/trpc-go/trpc-agent-go/graph"

for e := range eventChan {
    if e.IsRunnerCompletion() {
        if b, ok := e.StateDelta[graph.StateKeyLastResponse]; ok {
            var final string
            _ = json.Unmarshal(b, &final)
            fmt.Println("\nFINAL:", final)
        }
        break
    }
}
```

This keeps application code simple and consistent across Agent types while still
preserving detailed graph events for advanced use.

#### Fatal Errors Before a Graph Completion Event

For the full framework-level recommendation, including the standard graph
collector and A2A conventions, see [Error Handling](error-handling.md).

Sometimes a run stops early because of a fatal error before the graph emits its
final `graph.execution` event. A common example is:

- a node callback emits a custom state delta with fatal-error details
- the run then aborts before the graph can produce its normal final snapshot

In that case, Runner still emits the final `runner.completion` event. When the
terminal error is a real fatal error (not `stop_agent_error`), Runner now copies
the accumulated fallback business state onto that last event for you:

- `StateDelta`: the accumulated state delta from the error path

Two details matter here:

- Runner keeps the original fatal event as the only carrier of
  `Response.Error`, so downstream translators can still treat
  `runner.completion` as a normal finish signal.
- Graph metadata keys such as `graph.MetadataKeyNode` and
  `graph.MetadataKeyTool` are filtered out from the fallback delta to avoid
  re-translating node/tool lifecycle events in consumers such as AGUI.

This lets application code keep the same simple rule: read the last event first
for business-level fatal details, instead of scanning the whole stream to find
the callback/error event.

If the graph uses `graph.NewExecutionErrorCollector()`, any collected
`execution_errors` in that `StateDelta` may come from the default recoverable
contract as well, for example errors that implement `Recoverable() bool` or
errors wrapped by `graph.MarkRecoverable(err)`.

Example:

```go
package main

import (
    "context"
    "encoding/json"
    "fmt"

    "trpc.group/trpc-go/trpc-agent-go/event"
    "trpc.group/trpc-go/trpc-agent-go/graph"
    "trpc.group/trpc-go/trpc-agent-go/model"
)

const stateKeyNodeFatal = "node_fatal_error"

type RunSummary struct {
    TransportError  *model.ResponseError
    FatalDetail     map[string]any
    ExecutionErrors []graph.ExecutionError
}

func ConsumeRun(
    ctx context.Context,
    eventChan <-chan *event.Event,
) (*RunSummary, error) {
    summary := &RunSummary{}

    for {
        select {
        case <-ctx.Done():
            return nil, ctx.Err()
        case evt, ok := <-eventChan:
            if !ok {
                return summary, nil
            }
            if evt.Response != nil && evt.Response.Error != nil {
                summary.TransportError = evt.Response.Error
            }
            if !evt.IsRunnerCompletion() {
                continue
            }

            if b, ok := evt.StateDelta[stateKeyNodeFatal]; ok {
                var detail map[string]any
                if err := json.Unmarshal(b, &detail); err != nil {
                    return nil, err
                }
                summary.FatalDetail = detail
            }

            executionErrors, err := graph.ExecutionErrorsFromStateDelta(
                evt.StateDelta,
                graph.StateKeyExecutionErrors,
            )
            if err != nil {
                return nil, err
            }
            summary.ExecutionErrors = executionErrors
            return summary, nil
        }
    }
}

func PrintSummary(summary *RunSummary) {
    if summary.TransportError != nil {
        fmt.Printf(
            "transport error: type=%s code=%s message=%s\n",
            summary.TransportError.Type,
            ptrValue(summary.TransportError.Code),
            summary.TransportError.Message,
        )
    }
    if summary.FatalDetail != nil {
        fmt.Printf("fatal detail: %+v\n", summary.FatalDetail)
    }
    for _, record := range summary.ExecutionErrors {
        if record.Error == nil {
            continue
        }
        fmt.Printf(
            "execution error: severity=%s node=%s code=%s message=%s\n",
            record.Severity,
            record.NodeName,
            ptrValue(record.Error.Code),
            record.Error.Message,
        )
    }
}

func ptrValue(value *string) string {
    if value == nil {
        return ""
    }
    return *value
}
```

Recommended mental model:

- Success path with graph completion: read final output from the completion
  event’s `StateDelta` (for example, `graph.StateKeyLastResponse`)
- Fatal exit before graph completion: read your custom fatal keys from the same
  completion event; if you also need the structured `Response.Error`, it
  remains on the original fatal event
- `stop_agent_error`: still behaves like a controlled stop signal and is not
  duplicated onto the completion event

#### 🔁 Option: Emit Final Graph LLM Responses

Graph-based agents (for example, GraphAgent) can call a Large Language Model
(LLM) many times inside a single run. Each model call can produce a stream of
events:

- Partial chunks: `IsPartial=true`, `Done=false`, incremental text in
  `choice.Delta.Content`
- Final message: `IsPartial=false`, `Done=true`, full text in
  `choice.Message.Content`

By default, graph LLM nodes only emit the partial chunks. This avoids treating
intermediate node outputs as normal assistant replies (for example, persisting
them into the Session by Runner or showing them to end users).

To opt into the newer behavior (emit the final `Done=true` assistant message
events from graph LLM nodes), enable this RunOption:

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithGraphEmitFinalModelResponses(true),
)
```

Behavior summary:

First, one key idea: this option controls whether each graph Large Language
Model (LLM) node emits an extra final `Done=true` assistant message event. It
does not mean the Runner completion event will always have (or not have)
`Response.Choices`.

Assume your graph is `llm1 -> llm2 -> llm3`, and `llm3` produces the final
answer:

- Case 1: `agent.WithGraphEmitFinalModelResponses(false)` (default)
  - `llm1/llm2/llm3`: emit only partial chunks (`Done=false`), no final
    `Done=true` assistant message events.
  - Runner completion event: to keep the “read only the last event” pattern
    working, Runner echoes `llm3`’s final output into completion
    `Response.Choices` (when the graph provides final choices). The final text
    is also always available via `StateDelta[graph.StateKeyLastResponse]`.
- Case 2: `agent.WithGraphEmitFinalModelResponses(true)`
  - `llm1/llm2/llm3`: in addition to partial chunks, each node emits a final
    `Done=true` assistant message event (so intermediate nodes may now produce
    complete assistant messages, and Runner may persist those non-partial events
    into the Session).
  - Runner completion event: to avoid duplicating the final message, Runner
    deduplicates by response identifier (ID). When it can confirm the final
    message already appeared earlier, it omits the echo, so completion
    `Response.Choices` may be empty. The final text should still be read from
    `StateDelta[graph.StateKeyLastResponse]`.

Recommendation: for GraphAgent workflows, always read the final output from the
Runner completion event’s `StateDelta` (for example,
`graph.StateKeyLastResponse`). Treat `Response.Choices` on the completion event
as optional when this option is enabled.

#### Option: Keep Only Terminal Graph Message Events

When a graph contains multiple Large Language Model (LLM) nodes or sub-agent
nodes, the caller-visible message stream may include intermediate drafts from
earlier nodes. To preserve full backward compatibility, that behavior remains
the default.

If you want the caller-visible stream to keep only terminal graph message
events, enable:

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithGraphTerminalMessagesOnly(true),
)
```

Behavior summary:

- Default (`false`): unchanged. Intermediate graph node message events are
  still forwarded.
- Enabled (`true`): caller-visible message events are limited to terminal LLM
  nodes and terminal sub-agent nodes.
- Parallel terminal nodes are all preserved. The option does not collapse a
  fan-out graph into a single winner.
- Internal graph execution is unchanged. State handoff, history aggregation,
  tracing, and token accounting still use the full raw graph event stream.

This option is especially useful when your product experience should stream
only the last user-facing graph step, while keeping intermediate graph
messages internal.

For graph LLM nodes, pair this option with
`agent.WithGraphEmitFinalModelResponses(true)` when you also want terminal
`Done=true` assistant message events to be forwarded. See
`examples/graph/terminal_messages_only`.

#### 🎛️ Option: StreamMode

Runner can filter the event stream before it reaches your application code.
This provides a single, run-level switch to select which categories of events
are forwarded to your `eventChan`.

Use `agent.WithStreamMode(...)`:

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithStreamMode(agent.StreamModeMessages),
)
```

Supported modes (graph-specific events require a graph workflow):

- `messages`: model output events (for example, `chat.completion.chunk`)
- `latency_diagnostics`: `preprocessing.status` events carrying a decodable, non-null
  `event.LatencyDiagnostic` extension
- `updates`: `graph.state.update` / `graph.channel.update` / `graph.execution`
- `checkpoints`: `graph.checkpoint.*`
- `tasks`: task lifecycle events (`graph.node.*`, `graph.pregel.*`)
- `debug`: a preset combining `checkpoints` + `tasks`
- `custom`: node-emitted events (`graph.node.custom`)

Notes:

- Modes supplied in one `WithStreamMode` call form a union; each matching event
  is forwarded once. A later call replaces the previous mode selection.
- `debug` is a preset over existing categories, not another disjoint category.
  It does not include latency diagnostics.
- Omitting `WithStreamMode` leaves StreamMode filtering disabled. Calling
  `WithStreamMode()` with no arguments enables an empty selection, forwarding
  only error events plus the Runner-generated completion event.
- Selecting every supported mode is not equivalent to disabling filtering:
  successful `tool.response` and `agent.transfer` events match no category and
  are still filtered out. `custom` only matches `graph.node.custom`.
- Events carrying `Response.Error` bypass StreamMode filtering. Runner emits
  its final `runner.completion` independently of the selected categories.
- StreamMode filtering does not bypass Runner's internal event processing or
  persistence rules. Some graph producers also inspect the selected modes, as
  described below; these existing generation behaviors are separate from
  filtering.
- When `agent.StreamModeMessages` is selected, graph-based Large Language Model
  (LLM) nodes enable final model response events automatically for that run.
  To override it, call `agent.WithGraphEmitFinalModelResponses(false)` after
  `agent.WithStreamMode(...)`.
- Graph checkpoint lifecycle events require selecting `checkpoints` or `debug`;
  disabling graph executor events still suppresses them. Omitting StreamMode
  does not enable their generation.

To receive pre-LLM progress alongside model messages, enable diagnostic emission
and subscribe to both categories:

```go
eventChan, err := r.Run(ctx, userID, sessionID, message,
    agent.WithLatencyDiagnostics(true),
    agent.WithStreamMode(
        agent.StreamModeMessages,
        agent.StreamModeLatencyDiagnostics,
    ),
)
```

For example, context compaction emits `started` before creating a summary and a
terminal status (`completed`, `skipped`, or `error`) afterward. Both travel on
the same event channel as model output. Applications can read the extension
with `event.GetExtension[event.LatencyDiagnostic]` and select the stages they
want to display, such as `context_compaction`.

These are latency diagnostic status events, not OpenTelemetry spans. The current
payload carries stage/status and context information; it does not include a
duration field. This subscription works with an LLMAgent through Runner as well
as graph workflows.

`latency_diagnostics` only controls forwarding: it does not enable diagnostic
emission or trigger compaction. `WithLatencyDiagnosticsEvents(false)` still suppresses
diagnostic events. Selecting only `messages` continues to filter diagnostics;
omitting StreamMode preserves the default unfiltered stream. `debug` and
`custom` do not include diagnostics. Transport-specific mappings, such as A2A
parts or UI progress events, remain the application's responsibility.

## 💾 Session Management

### In-memory Session (Default)

```go
import "trpc.group/trpc-go/trpc-agent-go/session/inmemory"

sessionService := inmemory.NewSessionService()
r := runner.NewRunner("app", agent,
    runner.WithSessionService(sessionService))
```

### Redis Session (Distributed)

```go
import "trpc.group/trpc-go/trpc-agent-go/session/redis"

// Create Redis session service.
sessionService, err := redis.NewService(
    redis.WithRedisClientURL("redis://localhost:6379"))

r := runner.NewRunner("app", agent,
    runner.WithSessionService(sessionService))
```

### Session Configuration

```go
// Configuration options supported by Redis.
sessionService, err := redis.NewService(
    redis.WithRedisClientURL("redis://localhost:6379"),
    redis.WithSessionEventLimit(1000),         // Limit number of session events.
    // redis.WithRedisInstance("redis-instance"), // Or use an instance name.
)
```

## 🤖 Agent Configuration

Runner's core responsibility is to manage the Agent execution flow. A created Agent needs to be executed via Runner.

### Basic Agent Creation

```go
// Create a basic Agent (see agent.md for detailed configuration).
agent := llmagent.New("assistant",
    llmagent.WithModel(model),
    llmagent.WithInstruction("You are a helpful AI assistant."))

// Execute Agent with Runner.
r := runner.NewRunner("my-app", agent)
```

### Switch Agents Per Request

Runner can register multiple optional agents at construction time and pick one per Run:

```go
reader := llmagent.New("agent1", llmagent.WithModel(model))
writer := llmagent.New("agent2", llmagent.WithModel(model))

r := runner.NewRunner("my-app", reader, // Use reader as the default agent.
    runner.WithAgent("writer", writer), // Register an optional agent by name.
)

// Use the default reader agent.
ch, err := r.Run(ctx, userID, sessionID, msg)

// Pick the writer agent by name.
ch, err = r.Run(ctx, userID, sessionID, msg, agent.WithAgentByName("writer"))

// Override with an instance directly (no pre-registration needed).
custom := llmagent.New("custom", llmagent.WithModel(model))
ch, err = r.Run(ctx, userID, sessionID, msg, agent.WithAgent(custom))
```

- `runner.NewRunner("my-app", agent)`: Set the default agent when creating the Runner.
- `runner.WithAgent("agentName", agent)`: Pre-register an agent by name so later requests can switch via name.
- `agent.WithAgentByName("agentName")`: Choose a registered agent by name for a single request without changing the default.
- `agent.WithAgent(agent)`: Provide an agent instance directly for a single request; highest priority and no pre-registration needed.

Agent selection priority: `agent.WithAgent` > `agent.WithAgentByName` > default agent set at construction. 

The selected agent name is used as the event author and is recorded via `appid.RegisterRunner` for observability.

### Generation Configuration

Runner passes generation configuration to the Agent:

```go
// Helper functions.
func intPtr(i int) *int           { return &i }
func floatPtr(f float64) *float64 { return &f }

genConfig := model.GenerationConfig{
    MaxTokens:   intPtr(2000),
    Temperature: floatPtr(0.7),
    Stream:      true,  // Enable streaming output.
}

agent := llmagent.New("assistant",
    llmagent.WithModel(model),
    llmagent.WithGenerationConfig(genConfig))
```

### Tool Integration

Tool configuration is done inside the Agent, while Runner is responsible for running the Agent with tools:

```go
// Create tools (see tool.md for detailed configuration).
tools := []tool.Tool{
    function.NewFunctionTool(myFunction, function.WithName("my_tool")),
    // More tools...
}

// Add tools to the Agent.
agent := llmagent.New("assistant",
    llmagent.WithModel(model),
    llmagent.WithTools(tools))

// Runner runs the Agent configured with tools.
r := runner.NewRunner("my-app", agent)
```

**Tool invocation flow**: Runner itself does not directly handle tool invocation. The flow is as follows:

1. **Pass tools**: Runner passes context to the Agent via Invocation.
2. **Agent processing**: Agent.Run handles the tool invocation logic.
3. **Event forwarding**: Runner receives the event stream returned by the Agent and forwards it.
4. **Session recording**: Append non-partial response events to the session.

### Multi-Agent Support

Runner can execute complex multi-Agent structures (see multiagent.md for details):

```go
import "trpc.group/trpc-go/trpc-agent-go/agent/chainagent"

// Create a multi-Agent pipeline.
multiAgent := chainagent.New("pipeline",
    chainagent.WithSubAgents([]agent.Agent{agent1, agent2}))

// Execute with the same Runner.
r := runner.NewRunner("multi-app", multiAgent)
```

## Observe context usage per model call

```go
option := agent.WithContextWindowUsage(nil, func(_ context.Context, u agent.ContextWindowUsage) {
    if data, err := json.Marshal(u); err == nil {
        fmt.Println(string(data))
    }
})
events, err := r.Run(ctx, userID, sessionID, message, option)
```

Collection is off by default. Pass this option to `Runner.Run`, handle errors
and drain the event stream as usual.
A nil observer disables collection. LLM Flow calls the observer synchronously
once per logical model call, skipping short circuits. Streaming chunks are not
summed. Use concurrency-safe counters and observers across runs. Snapshots
contain identifiers and counts and can be retained by the observer.

After model selection, each call resolves one counter in this order:

1. A non-nil `counter` in `agent.WithContextWindowUsage(counter, observe)`
   overrides the counter for observation only.
2. Otherwise, use the selected model's explicit `WithTokenCounter` setting,
   even if tailoring is disabled. An implicit tailoring default does not count.
3. If the model has no counter or returns nil, use the process default set by
   `summary.SetTokenCounter`, initially `model.NewSimpleTokenCounter()`.

To supply your own `model.TokenCounter`, implement `CountTokens` and
`CountTokensRange` (half-open range `[start, end)`) and pass the instance as
the first argument. Treat messages as read-only. Custom models may implement
`model.TokenCounterProvider` with `TokenCounter() model.TokenCounter`.
Counting errors mark the snapshot `Incomplete` rather than mixing counters.

- `PromptTokens` preserves the reported input. `InputTokens` includes cache
  reads and writes when their accounting is known. Ambiguous cache accounting
  leaves the normalized count unset.
- `EstimatedTotal` independently counts messages and visible tool declarations
  after callbacks, before adapter conversion and tailoring. `WindowRatio` uses
  `InputTokens` when available and otherwise the estimate. Set the window with
  `agent.WithModelContextWindow` or use model resolution. An unknown window
  leaves ratios unset.
- `InputTokenDelta` is `InputTokens - EstimatedTotal` when both are known.
  Positive values mean underestimation, negative values overestimation.
  The gap can reflect protocol formatting, tokenization or tailoring.
- `Segments` estimates system prompts, rules, skills, conversation, tools and
  plugin contributions locally. Their sum can differ from the aggregate.
  Provider usage never rescales segments. Custom tools can implement
  `ToolOrigin() tool.Origin` to supply an origin, or wrap any tool with
  `tool.WithOrigin`. Built-in tools use the `tool.Origin*` constants. The
  fallback is `tool.OriginUnknown`.
- `tools` counts declarations. `conversation/tool_result` groups results by
  tool name and excludes them from `history`. `skills/skills_loaded` groups
  bodies and selected docs by skill, including materialized tool results.
  `skills/skills_overview` names fully rendered default entries. Shared
  guidance, truncated lists and custom rendering have no `Name`.
- `conversation/current_input` tracks the current user input even when Runner
  has already persisted it. Earlier turns and seeded history stay in `history`.
- Named `BeforeModel` plugins report net growth for inserted messages and
  text added before or after existing content. Replacing or removing content
  marks the snapshot `Incomplete`. Segments retain their write-time estimates
  and the aggregate is computed from the final framework request.
- `Tailored` indicates adapter-reported tailoring. `Incomplete` flags detected
  rewrites, counting errors or ambiguous usage. Custom processor writes may
  appear only in the aggregate estimate.

A model wrapper that retries through the framework callbacks still produces
one snapshot per logical call. The estimate uses the last retry request after
callbacks. Because a retry can replace messages, the snapshot keeps only the
recounted tool segments and sets `Incomplete`. Retries internal to an adapter
that bypass these callbacks are invisible to the framework.

Observation leaves budgets and compaction unchanged.

## 📊 Event Processing

### Completion Semantics

Runner uses a few related but different completion signals:

- `Done=true`: the current event itself is complete. This can appear on final
  assistant messages, tool responses, graph events, and runner completion
  events.
- `runner.completion` / `event.IsRunnerCompletion()`: the entire
  `Runner.Run()` call has finished. This is the recommended condition for
  stopping consumption of `eventChan`.

### Event Types

```go
import "trpc.group/trpc-go/trpc-agent-go/event"

for event := range eventChan {
    // Error event.
    if event.Error != nil {
        fmt.Printf("Error: %s\n", event.Error.Message)
        continue
    }

    // Streaming content.
    if len(event.Response.Choices) > 0 {
        choice := event.Response.Choices[0]
        fmt.Print(choice.Delta.Content)
    }

    // Tool invocation.
    if len(event.Response.Choices) > 0 && len(event.Response.Choices[0].Message.ToolCalls) > 0 {
        for _, toolCall := range event.Response.Choices[0].Message.ToolCalls {
            fmt.Printf("Call tool: %s\n", toolCall.Function.Name)
        }
    }

    // Entire Runner run finished.
    if event.IsRunnerCompletion() {
        break
    }
}
```

### Complete Event Handling Example

```go
import (
    "fmt"
    "strings"
)

func processEvents(eventChan <-chan *event.Event) error {
    var fullResponse strings.Builder

    for event := range eventChan {
        // Handle errors.
        if event.Error != nil {
            return fmt.Errorf("Event error: %w", event.Error)
        }

        // Handle tool calls.
        if len(event.Response.Choices) > 0 && len(event.Response.Choices[0].Message.ToolCalls) > 0 {
            fmt.Println("🔧 Tool Call:")
            for _, toolCall := range event.Response.Choices[0].Message.ToolCalls {
                fmt.Printf("  • %s (ID: %s)\n",
                    toolCall.Function.Name, toolCall.ID)
                fmt.Printf("    Params: %s\n",
                    string(toolCall.Function.Arguments))
            }
        }

        // Handle tool responses.
        if event.Response != nil {
            for _, choice := range event.Response.Choices {
                if choice.Message.Role == model.RoleTool {
                    fmt.Printf("✅ Tool Response (ID: %s): %s\n",
                        choice.Message.ToolID, choice.Message.Content)
                }
            }
        }

        // Handle streaming content.
        if len(event.Response.Choices) > 0 {
            content := event.Response.Choices[0].Delta.Content
            if content != "" {
                fmt.Print(content)
                fullResponse.WriteString(content)
            }
        }

        if event.IsRunnerCompletion() {
            fmt.Println() // New line.
            break
        }
    }

    return nil
}
```

## 🔮 Execution Context Management

Runner creates and manages the Invocation structure:

```go
// The Invocation created by Runner contains the following fields.
invocation := agent.NewInvocation(
    agent.WithInvocationAgent(r.agent),                               // Agent instance.
    agent.WithInvocationSession(&session.Session{ID: "session-001"}), // Session object.
    agent.WithInvocationEndInvocation(false),                         // End flag.
    agent.WithInvocationMessage(model.NewUserMessage("User input")),  // User message.
    agent.WithInvocationRunOptions(ro),                               // Run options.
)
// Note: Invocation also includes other fields such as AgentName, Branch, Model,
// TransferInfo, AgentCallbacks, ModelCallbacks, ToolCallbacks, etc.,
// but these fields are used and managed internally by the Agent.
```

## ✅ Best Practices

### Error Handling

```go
// Handle errors from Runner.Run.
eventChan, err := r.Run(ctx, userID, sessionID, message, agent.WithRequestID("request-ID"))
if err != nil {
    log.Printf("Runner execution failed: %v", err)
    return err
}

// Handle errors in the event stream.
for event := range eventChan {
    if event.Error != nil {
        log.Printf("Event error: %s", event.Error.Message)
        continue
    }
    // Handle normal events.
}
```

### Stopping a Run Safely

When you call `Runner.Run`, the framework starts goroutines that keep producing
events until the run ends.

There are two different “stops” people often confuse:

1. **Stopping your reader loop** (your code stops reading events)
2. **Stopping the run** (the agent stops calling models/tools and exits)

If you only stop reading but the run is still active, the agent goroutine may
block trying to write to the event channel. This can lead to goroutine leaks
and “stuck” runs.

The safe pattern is always:

1. **Trigger cancellation** (ctx cancel / requestID cancel / StopError)
2. **Keep draining** the event channel until it is closed

#### Option A: Ctrl+C (terminal programs)

In a CLI or local demo, a common approach is to translate Ctrl+C into context
cancellation:

```go
ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
defer stop()

eventCh, err := r.Run(ctx, userID, sessionID, message)
if err != nil {
    return err
}

for range eventCh {
    // Drain until the run stops (ctx canceled or run completed).
}
```

#### Option B: Cancel the context (recommended default)

Wrap `Runner.Run` with `context.WithCancel` and call `cancel()` when you decide
to stop (for example, max turns, token budget, user clicked “Stop”, etc.).

`llmflow` treats `context.Canceled` as a graceful exit and closes the agent
event channel, so the runner loop can finish cleanly without blocking writers.

```go
ctx, cancel := context.WithCancel(context.Background())
defer cancel()

eventCh, err := r.Run(ctx, userID, sessionID, message)
if err != nil {
    return err
}

turns := 0
for evt := range eventCh {
    if evt.Error != nil {
        log.Printf("event error: %s", evt.Error.Message)
        continue
    }
    // ... handle evt ...
    if evt.IsRunnerCompletion() {
        break
    }
    turns++
    if turns >= maxTurns {
        cancel() // stop further model/tool calls.
    }
}
```

If you need to return early (for example, your HTTP handler timed out) but
still want to avoid blocking writers, you can drain in a separate goroutine:

```go
go func() {
    for range eventCh {
    }
}()
cancel()
return nil
```

#### Option C: Cancel by `requestID` (ManagedRunner)

In server scenarios, you often want to cancel a run from a different goroutine
or even a different request. For that, use a request identifier (requestID).

1. Generate a requestID and pass it into `Run` via `agent.WithRequestID`.
2. Type-assert the runner to `runner.ManagedRunner`.
3. Call `Cancel(requestID)`.

```go
requestID := "req-123"

eventCh, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithRequestID(requestID),
)
if err != nil {
    return err
}

mr := r.(runner.ManagedRunner)
_ = mr.Cancel(requestID)

for range eventCh {
}
```

#### Option D: Stop from inside the run (StopError)

Sometimes the best place to decide “stop now” is inside a tool, callback, or
processor (for example, policy checks, budget limits, or user-defined rules).

Return `agent.NewStopError("reason")` (or wrap it with other errors). `llmflow`
converts it into a `stop_agent_error` event and stops the flow.

Still prefer **context deadlines** (`WithTimeout`, `WithMaxRunDuration`) for
hard cutoffs.

#### Common mistakes

- **Breaking the event-loop reader** without cancellation: the run may keep
  going and block on channel writes.
- Using `context.Background()` everywhere: you cannot stop a run if you have no
  way to cancel.
- Writing tools that ignore `ctx`: cancellation is cooperative; long-running
  tools should check `ctx.Done()` or pass `ctx` into network/DB requests.

See runnable demos:

- `examples/cancelrun` (cancel via Enter/Ctrl+C, drain events)
- `examples/managedrunner` (requestID cancel, detached cancel, max duration)

### Resource Management

#### 🔒 Closing Runner (Important)

**You MUST call `Close()` when the Runner is no longer needed to prevent goroutine leaks(`trpc-agent-go >= v0.5.0`).**

**Runner Only Closes Resources It Created**

When a Runner is created without providing a Session Service, it automatically creates a default inmemory Session Service. This service starts background goroutines internally (for asynchronous summary processing, TTL-based session cleanup, etc.). **Runner only manages the lifecycle of this self-created inmemory Session Service.** If you provide your own Session Service via `WithSessionService()`, you are responsible for managing its lifecycle—Runner won't close it.

If you don't call `Close()` on a Runner that owns an inmemory Session Service, the background goroutines will run forever, causing resource leaks.

**Recommended Practice**:

```go
// ✅ Recommended: Use defer to ensure cleanup
r := runner.NewRunner("my-app", agent)
defer r.Close()  // Ensure cleanup on function exit (trpc-agent-go >= v0.5.0)

// Use the runner
eventChan, err := r.Run(ctx, userID, sessionID, message)
if err != nil {
	return err
}

for event := range eventChan {
	// Process events
	if event.IsRunnerCompletion() {
		break
	}
}
```

**When You Provide Your Own Session Service**:

```go
// You create and manage the session service lifecycle
sessionService := redis.NewService(redis.WithRedisClientURL("redis://localhost:6379"))
defer sessionService.Close()  // YOU are responsible for closing it

// Runner uses but doesn't own this session service
r := runner.NewRunner("my-app", agent,
	runner.WithSessionService(sessionService))
defer r.Close()  // This will NOT close sessionService (you provided it) (trpc-agent-go >= v0.5.0)

// ... use the runner
```

**Long-Running Services**:

```go
type Service struct {
	runner runner.Runner
	sessionService session.Service  // If you manage it yourself
}

func NewService() *Service {
	r := runner.NewRunner("my-app", agent)
	return &Service{runner: r}
}

func (s *Service) Start() error {
	// Service startup logic
	return nil
}

// Call Close when shutting down the service
func (s *Service) Stop() error {
	// Close runner (which closes its owned inmemory session service)
    // trpc-agent-go >= v0.5.0
	if err := s.runner.Close(); err != nil {
		return err
	}

	// If you provided your own session service, close it here
	if s.sessionService != nil {
		return s.sessionService.Close()
	}

	return nil
}
```

**Important Notes**:

- ✅ `Close()` is idempotent; calling it multiple times is safe
- ✅ **Runner only closes the inmemory Session Service it creates by default**
- ✅ If you provide your own Session Service via `WithSessionService()`, Runner won't close it (you manage it yourself)
- ❌ Not calling `Close()` when Runner owns an inmemory Session Service will cause goroutine leaks

#### Context Lifecycle Control

```go
// Use context to control the lifecycle of a single run
ctx, cancel := context.WithCancel(context.Background())
defer cancel()

// Ensure all events are consumed
eventChan, err := r.Run(ctx, userID, sessionID, message)
if err != nil {
	return err
}

for event := range eventChan {
	// Process events
	if event.IsRunnerCompletion() {
		break
	}
}
```

### Health Check

```go
import (
    "context"
    "fmt"

    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/runner"
)

// Check whether Runner works properly.
func checkRunner(r runner.Runner, ctx context.Context) error {
    testMessage := model.NewUserMessage("test")
    eventChan, err := r.Run(ctx, "test-user", "test-session", testMessage)
    if err != nil {
        return fmt.Errorf("Runner.Run failed: %v", err)
    }

    // Check the event stream.
    for event := range eventChan {
        if event.Error != nil {
            return fmt.Errorf("Received error event: %s", event.Error.Message)
        }
        if event.IsRunnerCompletion() {
            break
        }
    }

    return nil
}
```

## Online Best-of-N Candidate Selection

Best-of-N completes multiple generations, evaluation-based ranking, and best-result output within one `Runner.Run`. After Runner receives the same user message, it asks the same Agent to generate N candidate results based on the current session context, uses [EvalMetric](evaluation/metric.md#evalmetric) to judge candidate quality, and finally returns only the highest-quality candidate as the output for this turn.

`runner/bestofn` integrates with an existing Runner as a `runner.Option`. The business Agent generates candidates, [Evaluation](evaluation/index.md) evaluates candidate results, and Runner manages sessions, event streams, and final result submission. Candidate selection is driven by the [EvalMetric](evaluation/metric.md#evalmetric) values injected through `WithEvalMetrics(...)`, which can be either static rule evaluators or LLM Judge evaluators.

The example below uses [llm_rubric_response](evaluation/evaluator.md#llm-rubric-response-evaluator) as the candidate selection metric. This metric evaluates each candidate final answer independently against rubrics.

```go
import (
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric/criterion"
	criterionllm "trpc.group/trpc-go/trpc-agent-go/evaluation/metric/criterion/llm"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/runner/bestofn"
)

qualityMetric := &metric.EvalMetric{
	MetricName: "llm_rubric_response",
	Threshold:  1.0,
	Criterion: &criterion.Criterion{
		LLMJudge: &criterionllm.LLMCriterion{
			Rubrics: []*criterionllm.Rubric{
				{
					ID: "quality",
					Content: &criterionllm.RubricContent{
						Text: "The final answer directly satisfies the user's request and does not introduce unsupported claims.",
					},
				},
			},
		},
	},
}

judgeRunner := runner.NewRunner("my-app-judge", judgeAgent)
defer judgeRunner.Close()

bestOfNOpt, err := bestofn.NewRunnerOption(
	// WithAttempts sets the number of candidates generated by each Runner.Run.
	bestofn.WithAttempts(3),
	// WithEvalMetrics sets the evaluation metrics used to select candidate results.
	bestofn.WithEvalMetrics(qualityMetric),
	// WithJudgeRunner sets the judge Runner used by LLM Judge metrics.
	bestofn.WithJudgeRunner(judgeRunner),
)
if err != nil {
	return err
}

r := runner.NewRunner("my-app", candidateAgent, bestOfNOpt)
defer r.Close()
```

`WithAttempts(attempts)` sets how many candidates each `Runner.Run` generates. The default value is 2, and the value must be greater than or equal to 1. When set to 1, only one candidate is generated, and the underlying Runner follows the normal single-run flow without triggering candidate selection.

`WithEvalMetrics(metrics...)` sets the [EvalMetric](evaluation/metric.md#evalmetric) values used for candidate selection. At least one evaluation metric is required. Each metric produces a score and evaluation status, and Runner aggregates these results according to the candidate selection mode specified by `WithSelectionMode`. The default mode evaluates candidates independently, and it can also be switched to pairwise comparison.

`WithContextMessages(messages...)` attaches [ContextMessages](evaluation/evalset.md#context-injection) to each candidate [EvalCase](evaluation/evalset.md#evalset). These messages enter the eval case and provide additional background for evaluators.

`WithJudgeRunner(r)` sets the judge Runner used by LLM Judge metrics. After it is configured, judge model calls for LLM Judge metrics go through this Runner.

`WithJudgeRunnerNumSamples(n)` sets how many times an LLM Judge metric calls the judge Runner for the same evaluation input. The value must be greater than 0, `WithJudgeRunner` must be configured, and the metric must contain an LLM Judge criterion.

`WithSelectionMode(mode)` sets how candidate results are passed to [EvalMetric](evaluation/metric.md#evalmetric), and how metric results are aggregated into the final selected candidate. The default value is `SelectionModePointwise`.

- `SelectionModePointwise` evaluates candidates independently. Each candidate generates an independent [EvalCase](evaluation/evalset.md#evalset), and metrics score that candidate. The candidate with the highest average score is selected. If scores are tied, candidates with passed evaluation status are preferred. If status is also tied, the candidate with the smaller index is preferred. This mode is suitable for [EvalMetric](evaluation/metric.md#evalmetric) values that can directly evaluate the quality of a single response.
- `SelectionModePairwise` compares candidates pairwise. Each two candidates form one comparison. The earlier candidate is used as actual, and the later candidate is used as expected. They are passed to [Evaluation](evaluation/index.md), where the corresponding [Evaluator](evaluation/evaluator.md#evaluator) compares them according to the [EvalMetric](evaluation/metric.md#evalmetric) configuration and outputs a comparison score. A score greater than 0.5 means the earlier candidate has higher quality, a score less than 0.5 means the later candidate has higher quality, and a score equal to 0.5 means their quality is comparable. After all comparisons finish, candidates with more wins are preferred. If win counts are tied, candidates whose comparison scores deviate more from 0.5 are preferred. If still tied, the candidate with the smaller index is preferred. This mode only requires the evaluator to output a comparison score and is not tied to a specific evaluator.

`WithRequirePassingCandidate(enabled)` requires the selected candidate in `SelectionModePointwise` to pass the metric threshold. When enabled, candidates that do not reach passed status are not selected. If all candidates fail, the event stream emits a selection error. This option only supports `SelectionModePointwise`; using it together with `SelectionModePairwise` makes `NewRunnerOption` return a configuration error.

Candidate generation is serial by default. Use `WithAttemptParallelEnabled(enabled)` to enable concurrent candidate runs. The default value is `false`. `WithAttemptParallelism(parallelism)` sets the maximum concurrency for candidate runs. When concurrency is enabled and `parallelism <= 0`, `runtime.GOMAXPROCS(0)` is used.

Example configuration for enabling concurrency:

```go
bestOfNOpt, err := bestofn.NewRunnerOption(
	// WithAttempts sets the number of candidate generations.
	bestofn.WithAttempts(6),
	// WithAttemptParallelEnabled enables concurrent candidate generation.
	bestofn.WithAttemptParallelEnabled(true),
	// WithAttemptParallelism sets the maximum candidate generation concurrency.
	bestofn.WithAttemptParallelism(3),
	// WithEvalMetrics sets the evaluation metrics used to select candidate results.
	bestofn.WithEvalMetrics(qualityMetric),
	// WithJudgeRunner sets the judge Runner used by LLM Judge metrics.
	bestofn.WithJudgeRunner(judgeRunner),
)
```

`WithEvalSetManager(manager)` sets the [EvalSet Manager](evaluation/evalset.md#evalset-manager) used during candidate evaluation. It manages [EvalSet](evaluation/evalset.md#evalset) and [EvalCase](evaluation/evalset.md#evalset), and defaults to an in-memory manager implementation.

`WithRegistry(registry)` sets the [Evaluator Registry](evaluation/evaluator.md#evaluator-registry) used by [Evaluation Service](evaluation/service.md#evaluation-service) to resolve [Evaluator](evaluation/evaluator.md#evaluator) names. It is usually configured only when integrating custom evaluators.

`WithMetricRegistry(registry)` sets the [MetricRegistry](evaluation/metric.md#metricregistry-extensions) used by [Evaluation Service](evaluation/service.md#evaluation-service) to resolve [EvalMetric](evaluation/metric.md#evalmetric) extensions. It is usually configured only when integrating custom metric extensions.

If you need to use [llm_verifier_pairwise](evaluation/evaluator.md#llm-pairwise-comparison-evaluator) to compare candidate final responses pairwise, switch the selection mode to `SelectionModePairwise`. This mode forms pairwise comparison cases from candidates and aggregates selection results based on comparison scores. The judge Agent must enable `logprobs` and `top_logprobs`; see [LLM Verifier](evaluation/methods.md#llm-verifier) for the full configuration.

```go
verifierMetric := &metric.EvalMetric{
	MetricName: "llm_verifier_pairwise",
	Threshold:  0.5,
	Criterion: &criterion.Criterion{
		LLMJudge: &criterionllm.LLMCriterion{
			Rubrics: []*criterionllm.Rubric{
				{
					ID: "quality",
					Content: &criterionllm.RubricContent{
						Text: "The final answer directly satisfies the user's request and does not introduce unsupported claims.",
					},
				},
			},
		},
	},
}

bestOfNOpt, err := bestofn.NewRunnerOption(
	bestofn.WithAttempts(3),
	bestofn.WithSelectionMode(bestofn.SelectionModePairwise),
	bestofn.WithEvalMetrics(verifierMetric),
	bestofn.WithJudgeRunner(judgeRunner),
)
```

For a complete example that uses [llm_verifier_pairwise](evaluation/evaluator.md#llm-pairwise-comparison-evaluator) as the candidate selection metric, see [examples/evaluation/llmverifier](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/evaluation/llmverifier).

At runtime, Runner creates multiple candidate runs based on the current user message and Session. Each candidate run calls the same Agent, and candidate traces are then converted into [EvalCase](evaluation/evalset.md#evalset) for evaluation. After selection completes, the outer Session commits only the selected candidate's run events. The caller receives the selected candidate events and the normal completion event. If the Agent enables streaming output, candidate events first enter an internal buffer, and the caller receives the selected candidate's streaming chunks after selection completes.

Tools, plugins, Skills, MCP ToolSets, and callbacks execute during candidate runs. The framework isolates Session commits and intercepts writes to framework-managed Memory and Artifact through read-only services. External requests actively initiated by business code remain under business control.

When execution trace or Graph checkpoint resume is enabled, this turn bypasses Best-of-N candidate selection and follows the original Runner flow.

## Remote tRPC-Agent Runner

`runner/trpcagent` turns a `Runner.Run` call into an HTTP request to the [tRPC-Agent API](trpcagent.md). It is useful when the platform and business Agent service are deployed separately: the business service exposes the real Agent through `server/trpcagent`, and the platform side uses `runner/trpcagent` like a regular Runner.

Expose the [tRPC-Agent API](trpcagent.md) on the user service side first:

```go
import (
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/server/trpcagent"
)

agentRunner := runner.NewRunner(appName, agent)
defer agentRunner.Close()

server, err := trpcagent.New(
	trpcagent.WithAppName(appName),
	trpcagent.WithAgent(agent),
	trpcagent.WithRunner(agentRunner),
)
if err != nil {
	return err
}
http.ListenAndServe(":8080", server.Handler())
```

Create the remote Runner on the platform side:

```go
import (
	"trpc.group/trpc-go/trpc-agent-go/model"
	trpcagentrunner "trpc.group/trpc-go/trpc-agent-go/runner/trpcagent"
)

remoteRunner, err := trpcagentrunner.New(
	"calculator",
	trpcagentrunner.WithTarget("http://127.0.0.1:8080"),
)
if err != nil {
	return err
}
defer remoteRunner.Close()

snapshot, err := remoteRunner.Describe(ctx)
if err != nil {
	return err
}
_ = snapshot

events, err := remoteRunner.Run(
	ctx,
	"user1",
	"session1",
	model.NewUserMessage("Use the calculator to compute 12 * 7."),
)
if err != nil {
	return err
}
```

The default path is `/trpc-agent/v1/apps/{appName}`. `Describe` requests the remote structure, and `Run` requests the remote runs endpoint and restores the response into the framework-standard `event.Event` stream. For complete code, see `examples/trpcagent`.

## Execution Trace Default (opt-in)

Execution trace recording is disabled by default. A service that wants every
run on a specific Runner to produce an execution trace can enable it once when
constructing that Runner:

```go
r := runner.NewRunner("my-app", myAgent,
    runner.WithExecutionTraceEnabled(true),
)
```

This is a Runner-local default; it does not affect other Runners or telemetry
integrations in the process. A single run can override the default:

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithExecutionTraceEnabled(false),
)
```

## 📝 Summary

The Runner component is a core part of the tRPC-Agent-Go framework, providing complete conversation management and Agent orchestration capabilities. By properly using session management, tool integration, and event handling, you can build powerful intelligent conversational applications.
