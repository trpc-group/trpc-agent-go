# Cursor ACP Example

Connects to Cursor CLI in ACP mode.

## Requirements

- Cursor CLI installed
- **Cursor must already be authenticated before starting this example.** Run
  `agent status` to verify the current login. Authenticate with
  `agent login`, `CURSOR_API_KEY`, or `CURSOR_AUTH_TOKEN`.

## Run

```bash
cd examples/acpclient
go run ./cursor
```

The example runs:

```bash
agent acp
```

The downloadable Cursor CLI bundle used by the ACP Registry names the binary
`cursor-agent`; the installed CLI commonly exposes the same command as `agent`.

## Known limitations

These limitations are based on Cursor CLI `2026.11.22-e9042b2` and a local ACP
v1 `initialize` handshake on 2026-11-26.

### Browser login requires a graphical environment

`cursor_login` is an agent-type authentication method, but Cursor CLI implements
it by opening a browser. On a machine without a graphical session, such as a
server with `XDG_SESSION_TYPE=tty` and no `DISPLAY` or `WAYLAND_DISPLAY`,
`authenticate` fails with JSON-RPC error `-32602 Invalid params` and a message
that the browser could not be opened. The failure originates in Cursor CLI;
`acpagent` correctly selects and invokes the advertised Agent Auth method.

Authenticate before starting the example:

```bash
agent login
agent status
go run ./cursor
```

Open the login URL from a browser on another machine when the current terminal
has no graphical environment. Alternatively, set `CURSOR_API_KEY` or
`CURSOR_AUTH_TOKEN` in the environment that starts the example.

## ACP agent capability matrix

Verified against Cursor CLI `2026.11.22-e9042b2` and a local ACP v1
`initialize` handshake on 2026-11-26. ✓ means supported or advertised by the
agent; ✗ means unsupported or not advertised. ACP baseline methods that could
not be exercised without authentication are marked in their notes.

| Area | ACP capability / method | Supported | Notes |
| --- | --- | --- | --- |
| Initialization | `initialize` | ✓ | Protocol v1; advertises `loadSession`, prompt, MCP, and list-session capabilities. |
| Baseline session | `session/new` | ✓ | Returns `auth_required` when Cursor CLI is not authenticated. |
| Baseline session | `session/prompt` | ✓ | ACP baseline; the example sends text prompts. Not exercised while logged out. |
| Baseline session | `session/cancel` | ✓ | ACP baseline cancellation. Not exercised while logged out. |
| Baseline session | `session/update` | ✓ | ACP baseline streaming updates. Not exercised while logged out. |
| `agentCapabilities` | `loadSession` / `session/load` | ✓ | `true`; Cursor can load a saved session. |
| `agentCapabilities.promptCapabilities` | `image` | ✓ | `true`. |
| `agentCapabilities.promptCapabilities` | `audio` | ✗ | `false`. |
| `agentCapabilities.promptCapabilities` | `embeddedContext` | ✗ | `false`. |
| `agentCapabilities.mcpCapabilities` | `http` | ✓ | `true`; Cursor advertises streamable HTTP MCP support. |
| `agentCapabilities.mcpCapabilities` | `sse` | ✓ | `true`; Cursor advertises SSE MCP support. |
| `agentCapabilities.sessionCapabilities` | `list` / `session/list` | ✓ | `{}`; Cursor advertises session listing. |
| `agentCapabilities.sessionCapabilities` | `resume` / `session/resume` | ✗ | Not advertised. |
| `agentCapabilities.sessionCapabilities` | `close` / `session/close` | ✗ | Not advertised. |
| `agentCapabilities.sessionCapabilities` | `additionalDirectories` | ✗ | Not advertised. |
| `agentCapabilities.auth` | `logout` | ✗ | Not advertised. |
| Agent method | `authenticate` | ✓ | Agent Auth only (`cursor_login`); Cursor performs a browser-based login flow. |
| Client capability | `auth.terminal` | ✗ | This example does not configure terminal authentication. |
| Client capability | `fs/*`, `terminal/*` | ✗ | Not advertised by `acpagent`; Cursor accesses files and commands locally. |
