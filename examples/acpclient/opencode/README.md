# OpenCode ACP Example

Connects to OpenCode's native ACP server.

## Requirements

- Install OpenCode:

```bash
curl -fsSL https://opencode.ai/v2/install | bash
```

  Or install the npm package:

```bash
npm install -g @opencode/cli@latest
```

- OpenCode can use its built-in free `opencode/*` models without an
  authenticated integration. List the models available to your installation
  with:

```bash
opencode models
```

- Sign in before using third-party providers or paid models:

```bash
opencode auth login
```

  Check the configured integrations with:

```bash
opencode auth list
```

OpenCode uses the provider credentials already available to its CLI. The
default model may vary by OpenCode version and must be available to the current
installation.

`acpagent` supports OpenCode's terminal login through
`acpagent.WithTerminalAuthHandler`. This example leaves the handler unset, so it
uses only Agent Auth and does not advertise `auth.terminal`.

## Run

```bash
cd examples/acpclient
go run ./opencode
```

The example runs:

```bash
opencode acp
```

For protocol or startup failures, run:

```bash
go run ./opencode -print-logs
```

This starts:

```bash
opencode --print-logs acp
```

See the [OpenCode ACP documentation](https://opencode.ai/docs/cli/acp/) for
protocol details and [OpenCode providers](https://opencode.ai/docs/providers) for
model and credential setup.

## Known limitations

Based on the official
[OpenCode ACP documentation](https://opencode.ai/docs/cli/acp/) for OpenCode V2,
checked on 2026-11-26.

### HTTP MCP servers passed through ACP do not use OAuth

OpenCode accepts stdio and HTTP MCP servers in `mcpServers` on session lifecycle
requests and forwards HTTP headers, but it does not run an OAuth flow for those
servers. For an HTTP MCP server that requires OAuth, configure it in OpenCode
and sign in before starting the ACP client:

```bash
opencode mcp add <name> --url <url>
```

Then sign in through `/mcps` in the OpenCode TUI.

## Flags

| Flag | Description | Default |
| --- | --- | --- |
| `-work-dir` | ACP working directory; resolved to an absolute path before launch | `.` |
| `-user-id` | Framework user ID | `demo-user` |
| `-session-id` | Framework session ID | generated UUID |
| `-arg` | Additional argument passed to `opencode acp`; may be repeated | none |
| `-print-logs` | Write OpenCode ACP and server logs to stderr | `false` |

## Interactive commands

- `/model`: show the current model and values advertised by OpenCode
- `/model <value>`: switch the model for the current ACP session, for example
  `/model opencode/beam-free`
- `/close-session`: close the ACP session mapped to the current framework session
- `/exit`: close the ACP process and exit

The ACP session is created by the first Prompt. Send a normal message before
using `/model`; after `/close-session`, send another Prompt to recreate the
session before switching models again.

## ACP agent capability matrix

Verified against the official
[OpenCode ACP documentation](https://opencode.ai/docs/cli/acp/) for OpenCode V2
and a local `initialize` handshake with `opencode v2.4.1` on 2026-11-26. ✓ means
the agent supports the capability by default; ✗ means unsupported or ignored,
including capabilities not advertised in `initialize`. Notes also call out
where this example or `acpagent` does not use a supported capability. Rows
marked *unstable* are non-final ACP extensions and may change.

| Area | ACP capability / method | Supported | Notes |
| --- | --- | --- | --- |
| Initialization | `initialize` | ✓ | Protocol v1; returns `agentInfo`, `authMethods`, and `agentCapabilities`, plus OpenCode `_meta` extensions. |
| Transport | newline-delimited JSON-RPC over stdio | ✓ | One process serves many ACP sessions; uses a private server, opens no network port, and exits when stdin closes. |
| Baseline session | `session/new` | ✓ | Requires an absolute `cwd`; loads that directory's models, agents, commands, skills, plugins, and MCP config. |
| Baseline session | `session/prompt` | ✓ | Accepts text, images, embedded resources, and resource links; `/<command>` runs an available command. `acpagent` sends only text and file resource links. |
| Baseline session | `session/cancel` | ✓ | Ends the active prompt with `stopReason: "cancelled"`; `$/cancel_request` does the same. |
| Baseline session | `session/update` | ✓ | Sends message, tool-call, command, usage, session-info, and child-session updates; this example surfaces only messages, reasoning, tool calls, plans, and config changes. |
| `agentCapabilities` | `loadSession` / `session/load` | ✓ | `true`; replays saved messages and requires the session's original `cwd`. `acpagent` uses it only after `session/resume` is unavailable. |
| `agentCapabilities.promptCapabilities` | `image` | ✓ | `true`; image `data` is attached, and image `uri` is handled as a resource link. `acpagent` rejects image content parts instead of sending them. |
| `agentCapabilities.promptCapabilities` | `embeddedContext` | ✓ | `true`; `resource` blocks and assistant-audience text are treated as context. `acpagent` sends file parts as resource links. |
| `agentCapabilities.promptCapabilities` | `audio` | ✗ | `false`; audio blocks are ignored, and `acpagent` rejects audio content parts. |
| `agentCapabilities.mcpCapabilities` | `http` | ✓ | `true`; stdio and HTTP servers may be passed in session lifecycle requests; HTTP headers are forwarded without OAuth. |
| `agentCapabilities.mcpCapabilities` | `sse` | ✗ | `false`. |
| `agentCapabilities.mcpCapabilities` | `acp` (unstable) | ✗ | Not advertised; MCP over ACP is unsupported. |
| `agentCapabilities.sessionCapabilities` | `list` / `session/list` | ✓ | `{}`; up to 100 sessions per page, with `cwd` and `cursor` filters. Not used by `acpagent`. |
| `agentCapabilities.sessionCapabilities` | `close` / `session/close` | ✓ | `{}`; interrupts work and detaches the session without deleting the saved session. Used by `/close-session`. |
| `agentCapabilities.sessionCapabilities` | `delete` / `session/delete` | ✓ | `{}`; stops an active prompt, then removes the session. Not used by `acpagent`. |
| `agentCapabilities.sessionCapabilities` | `resume` / `session/resume` | ✓ | `{}`; does not replay saved messages and requires the session's original `cwd`. Preferred by `acpagent` over `session/load`. |
| `agentCapabilities.sessionCapabilities` | `fork` / `session/fork` (unstable) | ✓ | `{}`; does not replay saved messages and requires the session's original `cwd`. Not used by `acpagent`. |
| `agentCapabilities.sessionCapabilities` | `additionalDirectories` | ✓ | `{}`; accepts absolute paths without wildcards on `session/new`/`load`/`resume`/`fork`. Not used by `acpagent`. |
| `agentCapabilities.auth` | `logout` | ✗ | Not advertised; only the `opencode-login` method is offered. |
| `agentCapabilities` | `providers` / `providers/*` (unstable) | ✗ | Not advertised. |
| `agentCapabilities` | `nes` / `nes/*` (unstable) | ✗ | Not advertised. |
| `agentCapabilities` | `positionEncoding` (unstable) | ✗ | Not advertised. |
| Agent method | `authenticate` | ✓ | Accepts only `opencode-login`; Agent Auth collects no credentials. Framework Terminal Auth is available through `WithTerminalAuthHandler`, but this example leaves the handler unset and therefore does not advertise `clientCapabilities.auth.terminal=true`. |
| Agent method | `session/set_mode` | ✓ | Sets the visible primary agent; `acpagent` has no wrapper but `mode` is also a select config option. |
| Agent method | `session/set_config_option` | ✓ | String values for `model`, `effort` (models with variants), and `mode`; `/model` uses the `model` option. |
| Client capability read by agent | `auth.terminal` | ✓ | Turns `opencode-login` into a terminal method that the client must launch itself. It becomes enabled when `acpagent.WithTerminalAuthHandler` is configured; this example leaves it unset. |
| Client capability read by agent | `elicitation.form` | ✓ | OpenCode asks questions through `elicitation/create` in form mode; not advertised by `acpagent`. |
| Client capability read by agent | `session.compaction` | ✓ | Reports compaction with preview RFD updates; otherwise uses `_meta` markers. The SDK used here has no field to advertise it, so updates are dropped. |
| Client capability read by agent | `_meta["terminal-auth"]` | ✓ | Adds the `opencode auth login` command and arguments to the auth method; not set by `acpagent`. |
| Client callback used by the agent | `session/request_permission` | ✓ | Offers allow-once, allow-always, and reject options, with a diff when available. This example sets no tool permission policy, so requests are rejected. |
| Client callback used by the agent | `elicitation/create` | ✓ | Form-mode questions; not implemented by `acpagent`, so OpenCode cancels them. |
| Client capability | `fs/*`, `terminal/*` | ✗ | Not used for delegation; `acpagent` returns `MethodNotFound` for these callbacks. |
| Session update (unstable) | `usage_update`, end-turn `usage` | ✓ | Draft RFD extensions; `usage_update` needs a known model context size and is ignored here, while end-turn `usage` is surfaced. |
| Session update (unstable) | `compaction_update`, `compaction_summary_chunk` | ✓ | Preview RFD extension; the SDK used here cannot decode them, so they are dropped. |
| Session update (unstable) | child-session `session/update` | ✓ | Tagged with `_meta["opencode/child-session"]`; tool IDs and titles are prefixed. Updates from other session IDs are dropped by `acpagent`. |
| Agent method (unstable) | `document/did*` | ✗ | No document tracking or next-edit suggestions. |
