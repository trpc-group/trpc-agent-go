# Hermes Agent ACP Example

Connects to Hermes Agent's native ACP server.

## Requirements

- Hermes Agent installed
- Hermes ACP support available. Recent full Hermes installs include this extra;
  verify it with `hermes acp --check`.
- **Hermes must already have a working model provider configured.** This example
  does not configure Terminal Auth, so it cannot complete Hermes' interactive
  first-run model setup. Applications must configure
  `acpagent.WithTerminalAuthHandler` and an `acpagent.WithAuthMethodSelector`
  that selects the `hermes-setup` method.

If Hermes was installed without the `all` extra and `hermes acp --check` fails,
install the ACP extra from the Hermes checkout:

```bash
cd ~/.hermes/hermes-agent
python -c "import pm; pm.sync_venv(['acp'], explicit=True)"
```

Configure the model and provider before starting the example:

```bash
hermes model
hermes status
hermes doctor
```

`hermes status` must show a connected provider. Credentials can also be placed
in `~/.hermes/.env` or `~/.hermes/config.yaml`, but the provider and model must
still be selected correctly.

Hermes advertises a terminal authentication method named `hermes-setup` when no
provider is configured. Hermes 0.23.4 does not gate `session/new` on this
authentication: the ACP session can be created successfully, and the missing
provider is reported later when the first prompt runs. Because this example does
not configure `WithTerminalAuthHandler`, configuring Hermes before launch avoids
that deferred failure.

## Run

```bash
cd examples/acpclient
go run ./hermes
```

The example runs:

```bash
hermes acp
```

Run `hermes acp --check` first when diagnosing setup issues.

`hermes acp --check` verifies the ACP integration only. It does not verify that
a model provider is configured.

If the ACP session is created but the first prompt fails with
`admitted_turn_failed`, check the Hermes logs and `hermes status`. A common
cause is `no_provider_configured`, which means `hermes model` has not been
completed or no provider credentials are available.

## ACP agent capability matrix

Verified against Hermes Agent v0.23.4 (install commit `8fc0374447`,
`agent_client_protocol` 0.9.0 / schema v0.11.2) using its `acp_adapter` source,
a local `initialize` handshake, and method probes on 2026-11-26. ✓ means
supported by default; ✗ means unsupported, including capabilities not
advertised in `initialize`. Rows marked *unstable* are non-final ACP extensions
and may change.

| Area                                    | ACP capability / method                                             | Supported | Notes                                                                                                                                       |
|-----------------------------------------|---------------------------------------------------------------------|-----------|---------------------------------------------------------------------------------------------------------------------------------------------|
| Initialization                          | `initialize`                                                        | ✓         | Protocol v1; returns `agentInfo` (`hermes-agent` 0.23.4), `authMethods`, and `agentCapabilities`.                                           |
| Baseline session                        | `session/new`                                                       | ✓         | Creates a gateway-owned session; ACP `mcpServers` are passed to `session.create`.                                                           |
| Baseline session                        | `session/prompt`                                                    | ✓         | Text and image blocks, slash commands, and queued/steered follow-ups; streams messages, reasoning, and tool calls.                          |
| Baseline session                        | `session/cancel`                                                    | ✓         | Notification; interrupts the active turn.                                                                                                   |
| Baseline session                        | `session/update`                                                    | ✓         | Agent messages, tool calls, usage, titles, and available-command updates.                                                                   |
| `agentCapabilities`                     | `loadSession` / `session/load`                                      | ✓         | `true`; reattaches by session ID and replays history via `session/update` before responding.                                                |
| `agentCapabilities.promptCapabilities`  | `image`                                                             | ✓         | `true`; image blocks are forwarded to the agent.                                                                                            |
| `agentCapabilities.promptCapabilities`  | `audio`                                                             | ✗         | Not advertised.                                                                                                                             |
| `agentCapabilities.promptCapabilities`  | `embeddedContext`                                                   | ✗         | Not advertised.                                                                                                                             |
| `agentCapabilities.mcpCapabilities`     | `http`                                                              | ✗         | Not advertised in `initialize`; see the MCP row below.                                                                                      |
| `agentCapabilities.mcpCapabilities`     | `sse`                                                               | ✗         | Not advertised in `initialize`; see the MCP row below.                                                                                      |
| `agentCapabilities.mcpCapabilities`     | `acp` (unstable)                                                    | ✗         | Not advertised.                                                                                                                             |
| MCP                                     | ACP `mcpServers` in `session/new`, `session/load`, `session/resume` | ✓         | Forwarded to the gateway daemon, which owns MCP discovery and execution; an empty list on load keeps the session's existing servers.        |
| `agentCapabilities.sessionCapabilities` | `list` / `session/list`                                             | ✓         | `{}`; paginated with `cursor` / `next_cursor`, 50 sessions per page.                                                                        |
| `agentCapabilities.sessionCapabilities` | `delete` / `session/delete`                                         | ✗         | Not advertised; the request returns `-32601 Method not found`.                                                                              |
| `agentCapabilities.sessionCapabilities` | `resume` / `session/resume`                                         | ✓         | Advertised; reattaches to an existing gateway session.                                                                                      |
| `agentCapabilities.sessionCapabilities` | `close` / `session/close`                                           | ✗         | Not advertised; the SDK base handler answers `{}` without closing or cleaning up the session.                                               |
| `agentCapabilities.sessionCapabilities` | `fork` / `session/fork` (unstable)                                  | ✓         | Advertised; forks a gateway session.                                                                                                        |
| `agentCapabilities.sessionCapabilities` | `additionalDirectories`                                             | ✗         | Not advertised.                                                                                                                             |
| `agentCapabilities.auth`                | `logout`                                                            | ✗         | Not advertised. Auth methods are the configured provider (agent) plus `hermes-setup` (terminal), depending on configuration.                |
| `agentCapabilities`                     | `providers` / `providers/*` (unstable)                              | ✗         | Not advertised.                                                                                                                             |
| `agentCapabilities`                     | `nes` / `nes/*` (unstable)                                          | ✗         | Not advertised.                                                                                                                             |
| `agentCapabilities`                     | `positionEncoding` (unstable)                                       | ✗         | Not advertised.                                                                                                                             |
| Agent method                            | `authenticate`                                                      | ✓         | Acknowledges the configured provider method, or `hermes-setup` once a provider is configured.                                               |
| Agent method                            | `session/set_mode`                                                  | ✓         | Persists the editor mode: `default`, `accept_edits`, or `dont_ask`.                                                                         |
| Agent method                            | `session/set_config_option`                                         | ✓         | Accepts arbitrary config IDs; `edit_approval_policy` maps to a mode.                                                                        |
| Agent method (unstable)                 | `session/set_model`                                                 | ✓         | Switches the session model through the gateway daemon.                                                                                      |
| Client callback used by the agent       | `session/request_permission`                                        | ✓         | Tool-call and edit approval prompts.                                                                                                        |
| Client callback used by the agent       | `elicitation/create`                                                | ✓         | Used for clarification prompts only when the client advertises `elicitation.form`; otherwise it falls back to `session/request_permission`. |
| Client capability                       | `fs/*`, `terminal/*`                                                | ✗         | No delegation; the gateway daemon reads files and runs commands.                                                                            |
| Client capability                       | `mcp/message`                                                       | ✗         | Not used by `hermes acp`.                                                                                                                   |
| Agent method (unstable)                 | `document/did*`                                                     | ✗         | No document tracking or next-edit suggestions.                                                                                              |
