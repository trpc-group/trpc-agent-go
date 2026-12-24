# ACP Server Guide

!!! info "Based on ACP v1"

    `server/acp` is implemented against [ACP v1 (Agent Client Protocol, protocol version 1)](https://agentclientprotocol.com/protocol/v1/overview).

Agent Client Protocol (ACP) defines how an editor or other agent client starts an agent process, creates sessions, sends prompts, receives streaming updates, and cancels active work.

`server/acp` exposes an existing `runner.Runner` as an ACP v1 agent over line-delimited JSON-RPC on standard input and output. The server translates prompt content into a Runner message, converts Runner events into ACP session updates, and manages session-scoped MCP servers and optional client file tools.

## ACP v1 Capability Matrix

The matrix below uses the [ACP v1 protocol overview](https://agentclientprotocol.com/protocol/v1/overview) as its reference. `✓` means `server/acp` supports the capability, `×` means it does not, and `Planned` means support is planned but not yet implemented. Optional client capabilities also require the application to enable the feature and the ACP client to advertise the corresponding capability during `initialize`.

### Core Methods

| ACP v1 method | Status | Description |
| --- | :---: | --- |
| `initialize` | ✓ | Negotiate the ACP v1 protocol version and exchange capabilities. |
| `authenticate` | × | No authentication methods are advertised; calls return method not found. |
| `session/new` | ✓ | Create a session; `cwd` must be an absolute path. |
| `session/prompt` | ✓ | Run a prompt and return a stop reason and usage. |
| `session/cancel` | ✓ | Cancel the active prompt in a session. |
| `session/close` | ✓ | Stop the active prompt and release session resources. |
| `session/load` | × | Loading existing sessions is not supported. |
| `session/list` | Planned | List sessions through the runner session service. |
| `session/delete` | Planned | Delete persisted sessions and close active session resources. |
| `session/resume` | Planned | Reattach an existing session without replaying history. |
| `logout` | × | Logout is not supported. |
| `session/set_mode` | × | Switching session modes is not supported. |
| `session/set_config_option` | × | Setting session configuration options is not supported. |

### Client Callbacks

| ACP v1 method | Status | Description |
| --- | :---: | --- |
| `session/request_permission` | ✓ | Request permission before an ACP client file write. |
| `fs/read_text_file` | ✓ | Optional; requires `WithClientFileReadEnabled` and client read capability. |
| `fs/write_text_file` | ✓ | Optional; requires `WithClientFileWriteEnabled` and client write capability. |
| `terminal/create` | × | Creating terminals is not supported. |
| `terminal/output` | × | Reading terminal output is not supported. |
| `terminal/wait_for_exit` | × | Waiting for terminal commands is not supported. |
| `terminal/kill` | × | Killing terminal commands is not supported. |
| `terminal/release` | × | Releasing terminals is not supported. |
| `elicitation/create` | × | Requesting structured user input is not supported. |
| `elicitation/complete` | × | Elicitation completion notifications are not supported. |

### Prompt Content and Session Updates

| ACP v1 capability | Status | Description |
| --- | :---: | --- |
| Text prompt content | ✓ | Baseline text content blocks. |
| Resource link prompt content | ✓ | Resource links are converted into Runner message content. |
| Image prompt content | Planned | Convert image content blocks and verify provider compatibility. |
| Audio prompt content | Planned | Convert audio content blocks and verify provider compatibility. |
| Embedded resource prompt content | Planned | Convert embedded text and binary resource content blocks. |
| Additional directories | × | Sessions use only the `cwd` supplied to `session/new`. |
| `session/update` notification | ✓ | Emit assistant text, thought, tool-call, and tool-call update notifications. |
| Agent message chunks | ✓ | Stream assistant text. |
| Agent thought chunks | ✓ | Optional; requires `WithReasoningContentEnabled`. |
| User message chunks | × | User message chunks are not sent. |
| Tool-call start, progress, and result | ✓ | Emit tool calls and tool-call updates. |
| Agent plans | × | Plan updates are not sent. |
| Available command updates | × | Available command updates are not sent. |
| Mode changes | × | Session mode changes are not sent. |
| User-facing notices | × | User-facing notices are not sent. |
| Context compactions | × | Context compaction updates are not sent. |
| Subagent sessions | × | Subagent session updates are not sent. |

### MCP Transports

| ACP v1 MCP transport | Status | Description |
| --- | :---: | --- |
| stdio | ✓ | Session-scoped stdio MCP servers are supported in `session/new`. |
| HTTP | ✓ | Session-scoped Streamable HTTP MCP servers are supported in `session/new`. |
| SSE | × | SSE MCP servers are not supported. |
| ACP | × | ACP-based MCP servers are not supported. |

## Quick Start

Assuming you already have an agent, expose it through ACP as follows:

```go
import (
    "context"
    "errors"
    "os"
    "os/signal"

    "trpc.group/trpc-go/trpc-agent-go/runner"
    acpserver "trpc.group/trpc-go/trpc-agent-go/server/acp"
)

ag := newAgent()
r := runner.NewRunner("acp-example", ag)
defer r.Close()

server, err := acpserver.New(
    r,
    acpserver.WithImplementation("my-agent", "1.0.0"),
)
if err != nil {
    log.Fatalf("create ACP server failed: %v", err)
}

ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
defer stop()
if err := server.Serve(ctx, os.Stdin, os.Stdout); err != nil &&
    !errors.Is(err, context.Canceled) {
    log.Fatalf("serve ACP connection failed: %v", err)
}
```

`Server.Serve` blocks until the peer disconnects or `ctx` is canceled. The caller still owns the input/output transport and the Runner, so close both when they are no longer needed.

When `Serve` writes the JSON-RPC stream to standard output, framework logs must not use that stream. `log.Default` and `log.ContextDefault` write to standard output unless replaced. `Initialize` can warn before its response when a client file tool is enabled and the client does not advertise the matching capability. That warning uses the framework logger and would be parsed as JSON-RPC. Assign both loggers to a logger that writes to standard error before calling `Serve`. Do not write application logs or other text to standard output either.

For runnable examples, see:

- [Basic ACP server](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/acpserver)
- [Session-scoped mixed stdio and HTTP MCP](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/acpserver/mcp)
- [ACP client file tools](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/acpserver/clientfiles)

## Core Concepts

### Server

`acpserver.New` wraps a `runner.Runner` and accepts options that configure the ACP connection:

| Option | Default | Description |
| --- | --- | --- |
| `WithUserID` | `acp` | Runner user ID shared by sessions on this server. |
| `WithImplementation` | `trpc-agent-go` and `dev` | Agent name and version returned during ACP initialization. |
| `WithRunOptions` | None | Static Runner options applied to every prompt. |
| `WithRunOptionsFunc` | None | Function that derives Runner options from the current ACP session. |
| `WithReasoningContentEnabled` | `false` | Emit model reasoning as ACP thought updates. |
| `WithClientFileReadEnabled` | `false` | Expose the ACP client text-file read tool when the client supports it. |
| `WithClientFileWriteEnabled` | `false` | Expose the ACP client text-file write tool when the client supports it. |

The server does not close the Runner. The application that creates the Runner remains responsible for calling `Runner.Close`.

### Session

Each ACP session has an ID and an absolute working directory:

```go
type Session struct {
    ID  string
    CWD string
}
```

The `cwd` supplied by the ACP client in `session/new` must be an absolute path. Additional directories are not supported. The server uses the session ID for Runner session continuity and uses `cwd` for client file path validation and request-scoped run options.

Closing a session asks its active prompt to stop and releases resources owned by that session, including session-scoped MCP servers. Those waits are bounded. A successful `session/close` response means the prompt was stopped and all session-owned toolsets reported successful closure. If stopping the prompt or closing an MCP server fails or exceeds the limit, `session/close` returns an internal error with `data.reason` set to `session_close_failed`; it does not claim that the resources were released. Closing the ACP connection applies the same cleanup to every remaining session without returning a per-session response.

### Prompt Lifecycle

An ACP prompt is converted into a Runner run. Text blocks and resource links are supported. Image, audio, and embedded resource content is rejected.

During the run, the adapter emits ACP updates for:

- streamed assistant text
- optional reasoning or thought content
- tool-call start and progress updates
- tool-call results

The final `session/prompt` response carries `StopReason` and `Usage`. The adapter accumulates usage while translating events and does not emit either value as a `session/update`.

Each ACP session allows one active prompt. If a new prompt arrives while an earlier prompt is active, the server asks the earlier prompt to stop and waits for its event stream to finish. If it does not stop in time, the new prompt receives an internal error with `data.reason` set to `previous_prompt_still_stopping`, `data.sessionState` set to `unusable`, and `data.action` set to `close_session`.

!!! warning "Close the session after `previous_prompt_still_stopping`"

    This error means the server could not confirm that the previous prompt's event stream stopped. The adapter marks this session as unusable for the rest of its lifetime. Later `session/prompt` requests receive an internal error with `data.reason` set to `session_unusable`, `data.cause` set to `previous_prompt_still_stopping`, and `data.action` set to `close_session`. Other sessions are not affected.

    The ACP client must close this session and create a new one before continuing the conversation. Continuing to use the session may overlap Runner executions or corrupt turn state.

## Run Options

`WithRunOptions` applies static options to every prompt. Use it for options that do not depend on the ACP session.

`WithRunOptionsFunc` runs for each prompt and receives the current `Session`. It is suitable for passing `Session.CWD` into a request-scoped coding agent, agent factory, or runtime state. Prompt admission is serialized per session, not per server, so two sessions can call the same function concurrently. Synchronize any shared state, such as an agent cache keyed by `Session.CWD`.

```go
server, err := acpserver.New(
    r,
    acpserver.WithRunOptionsFunc(func(session acpserver.Session) []agent.RunOption {
        return []agent.RunOption{
            agent.WithRuntimeState(map[string]any{
                "workspace": session.CWD,
            }),
        }
    }),
)
```

Run options supplied by the application and options returned by `WithRunOptionsFunc` are applied before ACP's reserved request options.

!!! note "Session tool name precedence"

    Session MCP tools and ACP client file tools are attached as additional Runner tools. If one of these tools has the same name as a tool already exposed by the selected agent, the existing agent tool takes precedence.

    Session collision validation only covers tools provided by the session. It cannot detect tools that belong only to the selected agent, because the agent is selected inside the Runner.

## Prompt Cancellation

ACP cancellation is part of the prompt lifecycle. When a client cancels a prompt, the server cancels the corresponding Runner request and also asks `runner.ManagedRunner` to cancel it by request ID when that capability is available.

!!! warning "ACP prompt cancellation is always attached"

    Prompts served through `server/acp` do not support detached cancellation. The adapter overrides `agent.WithDetachedCancel(true)` configured through `WithRunOptions` or `WithRunOptionsFunc`.

    This is intentional. The runner does not register a request ID until part of its initial setup has completed. A detached run can therefore ignore a prompt cancellation that arrives during setup, allowing messages to be persisted or execution to start after the client has already canceled the prompt. Keeping the run attached to the ACP request context makes cancellation effective both before and after Runner registration.

    Use detached cancellation only for direct Runner calls or other integrations whose cancellation contract permits background execution.

## Session MCP Servers

An ACP client can pass session-scoped MCP server definitions in `session/new`. The adapter supports stdio and Streamable HTTP MCP servers.

For each supported server, the ACP server:

- starts a separate MCP process for stdio, or connects to the configured URL for HTTP
- forwards configured environment variables for stdio or HTTP headers for HTTP
- initializes the MCP client and discovers its tools
- injects the tools into every prompt in that session
- closes the MCP client and any stdio process when the session or ACP connection closes

The close wait is bounded. `session/close` returns successfully only after all session MCP toolsets report successful closure. A close failure or timeout returns `session_close_failed`, so the client must not treat that response as confirmation that all MCP resources have been released. Connection shutdown applies the same cleanup without returning a per-session response.

HTTP MCP clients opt into best-effort remote session termination with a two-second timeout before local close or reconnect replacement. They reuse configured headers and the same-origin redirect protection for DELETE. Servers without a session ID receive local cleanup only. Remote errors, unsupported DELETE (405), or timeout do not make an otherwise successful local close fail; successful `session/close` confirms local toolset closure, not remote session deletion. Failed termination can leave the remote session alive until the server expires it.

Server names are normalized and must be unique within a session. Tool names are exposed through the normalized server prefix. For example, an MCP server named `demo` with a `greet` tool exposes `demo_greet` to the model.

Tool names must also be unique across all session MCP servers and ACP client file tools. A collision rejects session creation and closes any MCP servers that were already started.

ACP `type: "http"` uses MCP Streamable HTTP. ACP `type: "sse"` and ACP-based MCP transports are not supported. MCP servers are responsible for keeping credentials out of returned errors and tool results. The adapter does not apply general credential redaction to remote response text, which can propagate to logs, ACP updates, and subsequent model requests.

HTTP MCP URLs must be absolute HTTP or HTTPS URLs with a nonempty hostname. Configurations such as `http://:8080/mcp` are rejected with `Invalid params` before any MCP server is contacted.

HTTP header names are trimmed and must be valid HTTP field names; values must be valid HTTP field values without CR, LF, or other disallowed control characters. Invalid headers return `Invalid params` before any MCP server is contacted. Empty values and repeated header names remain supported.

All HTTP MCP clients reject cross-origin redirects, including clients without configured headers, because stateful servers can issue a session ID that is sent on subsequent requests. Direct requests and same-origin redirects remain supported.

HTTP MCP clients enable the shared `tool/mcp.WithSessionReconnect(3)` policy. A confirmed HTTP 404 on a single direct request carrying the current session ID permits initialization of a new session and a retry within the same ACP session. Each validation or operation retry cycle allows at most three reconnection attempts, and each attempt is classified independently. Reconnection during a prompt observes that prompt's cancellation and deadlines. Internal validation probe or reinitialization timeouts are returned to all waiting callers; only cancellation of the shared validation leader's caller context permits a bounded takeover by a live waiter. Configured HTTP headers and the same-origin redirect protection also apply to the new client.

Same-origin 307 and 308 redirects, such as `/mcp` redirecting to `/mcp/`, remain supported when sessions expire, but the first redirected 404 is ambiguous because the operation produced multiple outgoing writes. The current tool call is not replayed and reports execution uncertainty. The session generation is marked for validation; the next independent tool call first performs a read-only `tools/list` probe and reinitializes only if the probe receives HTTP 404. A healthy session is reused, and the ACP session itself remains active. This applies to HTTP/1.1 and HTTP/2 alike, including clients with static headers. Cross-origin redirects remain blocked, explicitly configured headers and hooks retain their semantics, and missing or unobservable session-header evidence fails closed.

Business errors, including messages containing `not initialized` or `session not found`, do not trigger client replacement, remote session deletion, or replay. EOF, connection resets, response loss, HTTP 500, and failures without sufficient session-rejection evidence are returned without reconnecting. A remote tool may already have executed before an uncertain failure; inspect its effects before deciding to invoke it again. Final ACP session close still attempts remote MCP session termination. Independently configured HTTP handlers, SDK retries, and application or model retries are outside this shared recovery policy.

## Client File Tools

ACP client file tools are disabled by default. Enable the capabilities that the application is prepared to expose:

```go
server, err := acpserver.New(
    r,
    acpserver.WithClientFileReadEnabled(true),
    acpserver.WithClientFileWriteEnabled(true),
)
```

The server must enable a capability and the ACP client must also advertise the corresponding filesystem capability during `initialize`. If only one side enables or advertises a capability, the corresponding tool is not exposed.

The optional tools are:

| Tool | ACP capability | Description |
| --- | --- | --- |
| `trpc_acp_read_text_file` | `fs/read_text_file` | Read a text file through the ACP client. |
| `trpc_acp_write_text_file` | `fs/write_text_file` | Write a text file through the ACP client after permission approval. |

File paths must be relative to the session workspace or absolute paths inside it. The adapter performs lexical containment checks and rejects paths outside the workspace. The client is still responsible for resolving symbolic links and enforcing its own filesystem boundary when opening files.

Reads use 1-based line ranges, default to `line=1` and `limit=2000`, require positive values, and cap `limit` at 10,000. The adapter also enforces a 10 MiB limit on each decoded read result. It does not truncate oversized content; instead, the tool result explains the size limit and asks the model to retry with a smaller line range. Clients should still bound responses to stay within ACP message limits.

Writes request ACP permission before calling the client. A client can allow a single write or allow writes for the rest of the session. A canceled permission request cancels the active prompt.
