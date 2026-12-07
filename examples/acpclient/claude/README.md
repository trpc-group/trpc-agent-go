# Claude ACP Example

Connects to Anthropic's Claude through
[`claude-agent-acp`](https://github.com/agentclientprotocol/claude-agent-acp).

## Requirements

- Node.js 22 or newer
- Claude Code / Claude Agent SDK credentials configured for the current user

## Authentication

Configure Claude credentials before starting the example. A successful ACP
initialization and `session/new` do not prove that model requests are
authenticated.

Claude Agent ACP advertises its terminal login methods only when the ACP client
declares terminal-auth support. This example does not configure Terminal Auth,
so `initialize` may report `auth_method_count=0` while the ACP process still
starts successfully. In that case the first `session/prompt` fails with:

```text
-32000 Authentication required
```

Applications can enable Terminal Auth by implementing
`acpagent.TerminalAuthHandler` and passing it to
`acpagent.WithTerminalAuthHandler`; this example intentionally leaves the
handler unset.

`acpagent` can select an authentication method when a session creation,
resume, or load operation reports an auth-required challenge. It does not retry
`session/prompt` after an auth-required error, and this example does not
configure an interactive terminal login handler.

Use either a local Claude login or an API key for the same OS user that starts
the example:

```bash
# Option 1: API key.
export ANTHROPIC_API_KEY='sk-ant-...'

# Option 2: Anthropic Console login.
npx -y @agentclientprotocol/claude-agent-acp --cli auth login --console

# Verify that credentials are available before starting the example.
npx -y @agentclientprotocol/claude-agent-acp --cli auth status --json
```

The status check must report `"loggedIn": true` and an `authMethod` other than
`"none"`. If the preceding ACP initialization logs
`auth/status_update Method not found`, that notification is optional and is not
the cause of the authentication failure.

## Run

```bash
cd examples/acpclient
go run ./claude
```

The example runs:

```bash
npx -y @agentclientprotocol/claude-agent-acp
```

## Tool permissions

This example uses `clienthelper.RunOnce` without an
`agent.WithToolPermissionPolicyFunc`. When Claude Agent ACP sends an ACP
`session/request_permission` request for a tool approval, `acpagent` therefore
fails closed: it selects `reject_once` when Claude offers that option and
otherwise cancels the request. Claude then reports the affected tool call as
cancelled or failed.

Tools that do not require confirmation can still run. Applications should
configure a permission policy on each `runner.Run` call and inspect the current
user, tool metadata, and arguments before returning allow, deny, or ask.

## ACP agent capability matrix

Verified against the official
[`claude-agent-acp`](https://github.com/agentclientprotocol/claude-agent-acp)
source and the `@agentclientprotocol/claude-agent-acp` v0.113.0 npm release
(`@agentclientprotocol/sdk` 2.12.0, `@anthropic-ai/claude-agent-sdk` 0.3.331,
protocol v1), plus a local `initialize` handshake on 2026-11-27. "Supported"
describes the ACP server, `claude-agent-acp`: ✓ means it implements or
advertises the capability, and ✗ means it does not. Whether `acpagent` or this
example uses a supported capability is described only in Notes. Where the
server offers a capability only after the client opts in, the note says so.
Rows marked *unstable* are non-final ACP extensions and may change.

| Area | ACP capability / method | Supported | Notes |
| --- | --- | --- | --- |
| Initialization | `initialize` | ✓ | Protocol v1; returns `agentInfo`, `authMethods`, and `agentCapabilities`. |
| Transport | newline-delimited JSON-RPC over stdio | ✓ | One adapter process can serve multiple ACP sessions and starts the bundled Claude Code CLI through the Claude Agent SDK. |
| Baseline session | `session/new` | ✓ | Requires an absolute `cwd`; creates a Claude SDK session. Missing credentials may first fail on `session/prompt`, not here. |
| Baseline session | `session/prompt` | ✓ | Accepts text, images, embedded context, resource links, and slash commands. `acpagent` sends text, URL-backed file links, and data-only embedded files. |
| Baseline session | `session/cancel` | ✓ | Cancels the active Claude turn. |
| Baseline session | `session/update` | ✓ | Streams messages, thoughts, tool calls, plans, and config-option changes; final usage is read from the prompt response. |
| `agentCapabilities` | `loadSession` / `session/load` | ✓ | `true`; replays stored history and starts a new query for the saved session. Used only when `session/resume` is unavailable. |
| `agentCapabilities.promptCapabilities` | `image` | ✓ | `true`; `acpagent` sends image blocks for inline image data and data URLs, and resource links for other image URLs. |
| `agentCapabilities.promptCapabilities` | `embeddedContext` | ✓ | `true`; `acpagent` sends data-only file parts as embedded resources and URL-backed files as resource links. |
| `agentCapabilities.promptCapabilities` | `audio` | ✗ | `false`. |
| `agentCapabilities.mcpCapabilities` | `http` | ✓ | `true`; streamable HTTP MCP servers are supported. |
| `agentCapabilities.mcpCapabilities` | `sse` | ✓ | `true`; SSE MCP servers are supported. |
| `agentCapabilities.mcpCapabilities` | `acp` (unstable) | ✓ | `true`; MCP over the ACP connection is supported by the agent, but `acpagent` does not advertise `mcp/message`. |
| MCP | ACP `mcpServers` in session lifecycle requests | ✓ | Accepted by `session/new`, `session/load`, and `session/resume`; this example always sends an empty list. Configure Claude MCP servers separately when needed. |
| MCP | OAuth through URL elicitation | ✓ | Requires client `elicitation.url` support. `acpagent` does not advertise elicitation, so this flow is unavailable in the example. |
| `agentCapabilities.sessionCapabilities` | `resume` / `session/resume` | ✓ | `{}`; reuses a saved Claude session without replaying its history. Preferred by `acpagent` over `session/load`. |
| `agentCapabilities.sessionCapabilities` | `close` / `session/close` | ✓ | `{}`; tears down the live query for the session. Used by `/close-session`. |
| `agentCapabilities.sessionCapabilities` | `list` / `session/list` | ✓ | `{}`; returns saved sessions with pagination and an optional absolute `cwd` filter. Not used by `acpagent`. |
| `agentCapabilities.sessionCapabilities` | `delete` / `session/delete` | ✓ | `{}`; removes a stored session. Not used by `acpagent`. |
| `agentCapabilities.sessionCapabilities` | `fork` / `session/fork` (unstable) | ✓ | `{}`; copies session history into a new session. Not used by `acpagent`. |
| `agentCapabilities.sessionCapabilities` | `status` / `session/status` | ✓ | `{}`; reports whether the session is open or saved. Not used by `acpagent`. |
| `agentCapabilities.sessionCapabilities` | `options` / `session/options` | ✓ | `{}`; reads the current mode and config options. `acpagent` caches options received during setup but does not call this method. |
| `agentCapabilities.sessionCapabilities` | `title` / `session/set_title` | ✓ | `{}`; renames a stored session. Not used by `acpagent`. |
| `agentCapabilities.sessionCapabilities` | `additionalDirectories` | ✓ | Accepts absolute additional workspace roots in session lifecycle requests. `acpagent` does not send them. |
| `agentCapabilities.sessionCapabilities` | `systemPrompt` | ✓ | Supports a client system prompt with override semantics. `acpagent` does not send one. |
| Agent method | `session/set_mode` | ✓ | Changes the Claude permission mode. `acpagent` does not expose a dedicated wrapper, but the mode is also a config option. |
| Agent method | `session/set_config_option` | ✓ | Supports model, reasoning effort, Fast mode, ultracode, permission mode, and a configured main-thread Agent persona. `acpagent` supports select and boolean options. |
| `agentCapabilities.auth` | `auth/status` | ✓ | Reports the active Claude identity. Not exposed by this example or the current `acp-go-sdk` integration. |
| `agentCapabilities.auth` | `logout` | ✓ | Logs out the CLI credential store. Not used by `acpagent`. |
| Authentication | advertised `authMethods` | ✓ | Empty by default. Claude ACP advertises terminal login only when the client sets `auth.terminal=true` or `clientCapabilities._meta["terminal-auth"]=true`; this example sets neither. |
| Agent method | `authenticate` / gateway (unstable) | ✓ | `gateway` and `gateway-bedrock` are advertised only when the client opts in through `clientCapabilities.auth._meta.gateway=true`. This example does not opt in. |
| Agent method | `authenticate` / terminal login | ✓ | The adapter can advertise Claude or Console terminal login when configured with `WithTerminalAuthHandler`. This example leaves the handler unset, so `auth.terminal` is not advertised here. |
| Notification (unstable) | `_auth/status_update` | ✓ | Pushed by the server; advertised through the `agentCapabilities._meta.authStatus` marker. `acp-go-sdk` v0.15.0 does not implement the optional handler, so the client logs `Method not found` without failing the prompt. |
| `agentCapabilities` | `providers` / `providers/*` (unstable) | ✓ | Lists, selects, or disables client-provided model providers. `acpagent` has no wrapper for these methods. |
| Client method called by the agent | `session/request_permission` | ✓ | The server calls it for Claude tool approvals. This example sets no tool permission policy, so `acpagent` rejects permission requests. |
| Client callback used by the agent | `elicitation/create` | ✓ | Used for questions, URL authentication, and MCP OAuth. `acpagent` does not advertise or implement elicitation. |
| Client method called by the agent | `fs/*`, `terminal/*` | ✗ | Claude performs file and command operations through its local SDK process, so the adapter's Claude tool path does not call these client methods. The adapter has relay wrappers for `fs` methods, but no call site in that path was found in the v0.113.0 review. |
| Agent extension (unstable) | `_session/steering` | ✓ | Advertised in initialize `_meta`; not implemented by `acpagent`. |
| Client capability (unstable) | prompt suggestions | ✓ | The adapter supports them when the client opts in; `acpagent` does not advertise this capability. |
| Client capability (unstable) | native subagent sessions | ✓ | Advertised as `sessionCapabilities.subagents` only when the client declares the AIR subagent capability; this example and `acpagent` do not declare it, so it is unavailable here. |
| Agent method (unstable) | `document/did*` | ✗ | No document tracking or next-edit suggestions. |
