# Pi ACP Example

Connects to the Pi coding agent through
[`pi-acp`](https://github.com/svkozak/pi-acp).

## Requirements

- Node.js 22 or newer
- Pi installed and configured:

```bash
npm install -g @earendil-works/pi-coding-agent
```

- **Pi must already be logged in before starting this example.** `pi-acp`
  advertises a terminal-type authentication method, but this ACP client only
  supports agent-type authentication and cannot complete a terminal login flow by default.
  Log in from a regular terminal first:

  ```bash
  pi auth login <provider>
  ```

  Alternatively, start `pi` interactively, run `/login`, choose a provider, and
  exit. Pi saves the credentials in `~/.pi/agent/auth.json`, where the ACP
  process reuses them. If you use a provider API key from an environment variable
  instead, make sure it is set in the environment that starts this example.

## Run

```bash
cd examples/acpclient
go run ./pi
```

The example runs:

```bash
npx -y pi-acp
```

`pi-acp` starts `pi --mode rpc` internally, so the `pi` executable must be on
`PATH`.

## Known limitations

These limitations are based on `pi-acp` v0.0.35 (official repository commit
`41fb17a`, `@agentclientprotocol/sdk` 0.26.0, protocol v1), checked on
2026-11-26.

### MCP servers must be configured in pi, not through ACP

`pi-acp` accepts the `mcpServers` field in `session/new` and `session/load`, but
only stores it in session state; it does **not** pass those servers to the
`pi --mode rpc` process. It also advertises `mcpCapabilities.http=false` and
`mcpCapabilities.sse=false`. Passing a stdio MCP server through the ACP client
therefore starts no server and exposes no `mcp__*` tools, even though the ACP
request itself succeeds.

Configure MCP servers in pi instead:

```bash
# stdio server
pi mcp add <name> -- <command> [args...]
# streamable HTTP server
pi mcp add <name> --url <url>
```

The configuration is stored in `~/.pi/agent/mcp.json`, or in `<agent-dir>/mcp.json`
when `PI_CODING_AGENT_DIR` is set. Project-level `.pi/mcp.json` under `-work-dir`
is read only after project trust is granted. `pi-acp` starts pi with extensions
enabled, so pi connects these servers and their tools are available through the
ACP session. Pi rejects `sse` entries; use streamable HTTP for remote servers.

## Flags

| Flag | Description | Default |
| --- | --- | --- |
| `-work-dir` | ACP working directory; resolved to an absolute path before launch | `.` |
| `-user-id` | Framework user ID | `demo-user` |
| `-session-id` | Framework Session ID | generated UUID |
| `-idle-timeout` | Recycle the shared ACP process after this idle duration; zero disables recycling | `0` (disabled) |
| `-arg` | Additional argument passed to `npx -y pi-acp`; may be repeated | none |

Unlike the generic ACP client example, this dedicated example disables idle
process recycling by default (`-idle-timeout=0`). Set a positive duration to
enable it.

## Interactive commands

- `/exit`: close the ACP process and exit

`pi-acp` does not support `session/close`, so this example does not provide a
`/close-session` command.

## ACP agent capability matrix

Verified against the official [`pi-acp`](https://github.com/svkozak/pi-acp)
source at commit `41fb17a` (v0.0.35, `@agentclientprotocol/sdk` 0.26.0, protocol
v1) and a local `initialize` handshake on 2026-11-26. ✓ means supported by
default; ✗ means unsupported, including capabilities not advertised in
`initialize`. Rows marked *unstable* are non-final ACP extensions and may
change.

| Area | ACP capability / method | Supported | Notes |
| --- | --- | --- | --- |
| Initialization | `initialize` | ✓ | Protocol v1; returns `agentInfo`, `authMethods`, and `agentCapabilities`. |
| Baseline session | `session/new` | ✓ | Each ACP session owns one `pi --mode rpc` subprocess. |
| Baseline session | `session/prompt` | ✓ | Text and image content, plus built-in and file-based slash commands. |
| Baseline session | `session/cancel` | ✓ | Forwarded to pi as `abort`. |
| Baseline session | `session/update` | ✓ | Agent-to-client message, tool-call, and usage notifications. |
| `agentCapabilities` | `loadSession` / `session/load` | ✓ | `true`; reattaches to a saved pi session file via `~/.pi/pi-acp/session-map.json`. Requires an absolute `cwd` and a known session ID. |
| `agentCapabilities.promptCapabilities` | `image` | ✓ | `true`; image blocks are forwarded to pi. |
| `agentCapabilities.promptCapabilities` | `audio` | ✗ | `false`. |
| `agentCapabilities.promptCapabilities` | `embeddedContext` | ✗ | `false` by default; opt in with `PI_ACP_ENABLE_EMBEDDED_CONTEXT=true`. |
| `agentCapabilities.mcpCapabilities` | `http` | ✗ | `false` for ACP-provided servers; pi's own `mcp.json` is unaffected. |
| `agentCapabilities.mcpCapabilities` | `sse` | ✗ | `false` for ACP-provided servers; pi's own `mcp.json` is unaffected. |
| `agentCapabilities.mcpCapabilities` | `acp` (unstable) | ✗ | Not advertised. |
| MCP | ACP `mcpServers` in `session/new` / `session/load` | ✗ | Accepted and stored in session state, but not forwarded to pi. |
| `agentCapabilities.sessionCapabilities` | `list` / `session/list` | ✓ | `{}`; lists pi sessions for the effective `cwd`. |
| `agentCapabilities.sessionCapabilities` | `delete` / `session/delete` | ✓ | `{}`; deletes the pi session file and its mapping entry. |
| `agentCapabilities.sessionCapabilities` | `resume` / `session/resume` | ✗ | Not advertised; the request returns `-32601 Method not found`. |
| `agentCapabilities.sessionCapabilities` | `close` / `session/close` | ✗ | Not advertised; hence no `/close-session` command above. |
| `agentCapabilities.sessionCapabilities` | `fork` / `session/fork` (unstable) | ✗ | Not advertised. |
| `agentCapabilities.sessionCapabilities` | `additionalDirectories` | ✗ | Not advertised. |
| `agentCapabilities.auth` | `logout` | ✗ | Not advertised. |
| `agentCapabilities` | `providers` / `providers/*` (unstable) | ✗ | Not advertised. |
| `agentCapabilities` | `nes` / `nes/*` (unstable) | ✗ | Not advertised. |
| `agentCapabilities` | `positionEncoding` (unstable) | ✗ | Not advertised. |
| Agent method | `authenticate` | ✓ | Terminal Auth only (`pi_terminal_login`); the request handler is a no-op. |
| Agent method | `session/set_mode` | ✓ | Maps the ACP mode ID to pi's thinking level. |
| Agent method | `session/set_config_option` | ✓ | Supports the model and thinking-level options. |
| Client callback used by the agent | `session/request_permission` | ✓ | Used for pi extension UI confirm/select prompts only. |
| Client capability | `fs/*`, `terminal/*` | ✗ | No delegation; pi reads files and executes commands locally. |
| Client capability | `mcp/message`, `elicitation/*` | ✗ | Not used by `pi-acp`. |
| Agent method (unstable) | `document/did*` | ✗ | No document tracking or next-edit suggestions. |