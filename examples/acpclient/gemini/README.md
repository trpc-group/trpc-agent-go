# Gemini CLI ACP Example

Connects to Gemini CLI with its ACP server mode.

## Requirements

- Node.js
- **Gemini CLI must already be authenticated before starting this example.**
  Configure Google Code Assist OAuth, `GEMINI_API_KEY`, or the Vertex AI
  environment variables before launch.

## Agent Auth methods

Gemini CLI `0.71.1` advertises four Agent Auth methods during `initialize`:

| Method ID | Name | Configuration | Suitable for headless use |
| --- | --- | --- | --- |
| `oauth-personal` | Log in with Google | Google account OAuth; paid Code Assist accounts may also require `GOOGLE_CLOUD_PROJECT` | No; opens an interactive browser flow |
| `gemini-api-key` | Gemini API key | `GEMINI_API_KEY` | Yes |
| `vertex-ai` | Vertex AI | `GOOGLE_CLOUD_PROJECT` and `GOOGLE_CLOUD_LOCATION`, or `GOOGLE_API_KEY` | Yes |
| `gateway` | AI API Gateway | Custom `_meta.gateway` URL and headers | Yes when the gateway contract is implemented |

The example uses a dedicated selector in `main.go` that chooses `vertex-ai`
when `GOOGLE_GENAI_USE_VERTEXAI=true`; otherwise it chooses `gemini-api-key`.
Configure the credentials required by the selected method. `oauth-personal` is
not suitable for this ACP stdio flow because it requires an interactive browser
login. `gateway` requires `AuthSelection.Meta`, or metadata from
`WithMetaProviderFunc`, that provides the `_meta.gateway` base URL and headers
expected by Gemini CLI.

The example does not pre-check credentials in the parent process, because
Gemini CLI loads its own configuration and `.env` files after launch. Gemini CLI
may start its interactive OAuth flow before the ACP `initialize` handshake when
no credential is available, so the ACP selector alone cannot prevent that
startup flow.

Gemini CLI loads environment variables from `.gemini/.env`, including the
user-level `~/.gemini/.env`. This allows credentials such as `GEMINI_API_KEY`,
`GOOGLE_API_KEY`, and `GOOGLE_VERTEX_BASE_URL` to be configured without
exporting them in the shell that runs this example.

Gemini CLI also persists the selected authentication type in
`~/.gemini/settings.json`. Setting `GEMINI_API_KEY` does not override an existing
OAuth selection. To use Gemini API key authentication, ensure the selected type
is:

```json
{
  "security": {
    "auth": {
      "selectedType": "gemini-api-key"
    }
  }
}
```

Existing settings should be preserved and only `security.auth.selectedType`
changed.

For Vertex AI, set the selected type to:

```json
{
  "security": {
    "auth": {
      "selectedType": "vertex-ai"
    }
  }
}
```

## Run

```bash
cd examples/acpclient
go run ./gemini
```

The example runs:

```bash
npx -y @google/gemini-cli --acp
```

If you already installed Gemini CLI globally, change both the command and its
arguments in `main.go`. Changing only `WithCommand` would leave the npm package
arguments in place and run an invalid command:

```go
var agentArgs = []string{"--acp"}

args := append(append([]string(nil), agentArgs...), extraArgs...)

acpAgent, err := acpagent.New(
	"gemini-acp",
	// ...
	acpagent.WithCommand("gemini"),
	acpagent.WithArgs(args...),
)
```

## Interactive commands

- `/close-session`: ask `acpagent` to close the ACP session mapped to the
  current framework session. Gemini CLI `0.71.1` does not advertise
  `session/close`, so this command can fail with `Method not found`.
- `/exit`: close the ACP process and exit.

The ACP session is created by the first Prompt. Gemini CLI saves conversation
history under its normal session storage, but this example does not expose
commands to list, resume, fork, or delete those sessions.

## Flags

| Flag | Description | Default |
| --- | --- | --- |
| `-work-dir-prefix` | parent directory for Scope workspaces; resolved to an absolute path before launch | `.` |
| `-user-id` | Framework user ID | `demo-user` |
| `-session-id` | Framework session ID | generated UUID |
| `-arg` | Additional argument passed to `npx -y @google/gemini-cli --acp`; may be repeated | none |

## Tool permissions

This example uses `clienthelper.RunOnce` without an
`agent.WithToolPermissionPolicyFunc`. When Gemini CLI sends an ACP
`session/request_permission` request, `acpagent` therefore fails closed: it
selects `reject_once` when Gemini offers that option and otherwise cancels the
request. Gemini CLI then reports the affected tool call as cancelled.

Tools that do not require confirmation can still run. Applications should
configure a permission policy on each `runner.Run` call and inspect the current
user, tool metadata, and arguments before returning allow, deny, or ask.

## Known limitations

These limitations are based on Gemini CLI `0.71.1` and a local ACP v1
`initialize` handshake on 2026-11-26.

### Interactive OAuth cannot run through the ACP stdio session

Gemini CLI advertises multiple authentication methods. The example selects
`gemini-api-key` by default. If you change the selector to choose
`oauth-personal`, that method cannot run through the ACP stdio session.

`oauth-personal` is an Agent Auth method, but Gemini CLI implements it as an
interactive terminal/browser flow. On a machine without a graphical session, it
cannot open a browser. It also writes terminal control sequences and the
authorization URL directly to stdout, while stdout is reserved for ACP
JSON-RPC. The client therefore reports errors such as:

```text
failed to parse incoming message
invalid character ...
```

This is a limitation of Gemini CLI's interactive authentication flow in ACP
stdio mode, not a failure to select an Agent Auth method.

Configure non-interactive credentials before starting the example:

```bash
export GEMINI_API_KEY='...'
cd examples/acpclient
go run ./gemini
```

Vertex AI can be used instead:

```bash
export GOOGLE_GENAI_USE_VERTEXAI=true
export GOOGLE_CLOUD_PROJECT='...'
export GOOGLE_CLOUD_LOCATION='...'
# Alternatively, provide GOOGLE_API_KEY.
cd examples/acpclient
go run ./gemini
```

Confirm that `~/.gemini/settings.json` selects `vertex-ai` before starting the
example. Gemini CLI uses the persisted authentication type when creating a
session.

For Google Code Assist OAuth, complete the interactive sign-in before starting
the ACP process, using the same OS user and Gemini CLI configuration directory.
If the current host has no graphical session, complete the browser flow on a
machine where it is available and transfer or recreate the resulting Gemini CLI
credentials according to the official
[authentication guide](https://www.geminicli.com/docs/get-started/authentication).

## ACP agent capability matrix

Verified against Gemini CLI `0.71.1`, its ACP implementation, and a local ACP v1
`initialize` handshake on 2026-11-26. ✓ means supported or advertised by the
agent; ✗ means unsupported or not advertised. Notes also identify where this
example or `acpagent` does not use a supported capability.

| Area | ACP capability / method | Supported | Notes |
| --- | --- | --- | --- |
| Initialization | `initialize` | ✓ | Protocol v1; returns `agentInfo`, four `authMethods`, and `agentCapabilities`. |
| Transport | newline-delimited JSON-RPC over stdio | ✓ | One ACP process can serve multiple sessions; stdout carries protocol traffic only. |
| Baseline session | `session/new` | ✓ | Requires an absolute `cwd`; returns available modes and models plus the current mode and model. |
| Baseline session | `session/prompt` | ✓ | Accepts text, images, audio, embedded context, and resource links, including Gemini CLI slash commands. `acpagent` sends advertised image/audio blocks and embedded data-only files. |
| Baseline session | `session/cancel` | ✓ | Cancels an active prompt and returns `stopReason: "cancelled"`. |
| Baseline session | `session/update` | ✓ | Streams message chunks, thought chunks, tool-call lifecycle updates, and available-command updates. The current `acpagent` translator handles messages, thoughts, and tool calls but ignores available-command updates. |
| `agentCapabilities` | `loadSession` / `session/load` | ✓ | `true`; restores saved history for the session ID and original `cwd`. Preferred by `acpagent` after `session/resume` is found unavailable. |
| `agentCapabilities.promptCapabilities` | `image` | ✓ | `true`; `acpagent` sends inline image data as image blocks and other image URLs as resource links. |
| `agentCapabilities.promptCapabilities` | `audio` | ✓ | `true`; `acpagent` sends inline audio data as audio blocks and other audio URLs as resource links. |
| `agentCapabilities.promptCapabilities` | `embeddedContext` | ✓ | `true`; `acpagent` sends data-only file parts as embedded resources and URL-backed files as resource links. |
| `agentCapabilities.mcpCapabilities` | `http` | ✓ | `true`; Streamable HTTP MCP servers declared in session lifecycle requests are supported. |
| `agentCapabilities.mcpCapabilities` | `sse` | ✓ | `true`; SSE MCP servers are supported. |
| `agentCapabilities.mcpCapabilities` | `acp` | ✗ | Not advertised; MCP over the existing ACP connection is unsupported. |
| MCP | ACP `mcpServers` in session lifecycle requests | ✓ | Stdio, HTTP, and SSE declarations are merged with the user's Gemini CLI MCP settings. This example always sends an empty list. |
| `agentCapabilities.sessionCapabilities` | `list` / `session/list` | ✗ | Not advertised; the ACP implementation does not expose session listing. |
| `agentCapabilities.sessionCapabilities` | `resume` / `session/resume` | ✗ | Not advertised; `acpagent` falls back to `session/load`. |
| `agentCapabilities.sessionCapabilities` | `close` / `session/close` | ✗ | Not advertised; `/close-session` can return `Method not found`. |
| `agentCapabilities.sessionCapabilities` | `fork` / `session/fork` | ✗ | Not advertised. |
| Authentication | `authMethods` | ✓ | Advertises `oauth-personal`, `gemini-api-key`, `vertex-ai`, and `gateway`. |
| Agent method | `authenticate` | ✓ | Accepts `_meta["api-key"]` and optional `_meta.gateway.baseUrl` and headers; updates the selected type. |
| Agent method | `session/set_mode` | ✓ | Switches the approval mode advertised by `session/new`; `acpagent` does not expose a dedicated wrapper. |
| Agent method | `session/set_model` (unstable) | ✓ | Switches the current model; `acpagent` does not expose a dedicated wrapper. |
| Agent method | `session/set_config_option` | ✗ | Not implemented by Gemini CLI ACP. |
| Client callback used by the agent | `session/request_permission` | ✓ | Used for tools that require approval and for reading absolute paths outside the workspace. This example sets no policy, so `acpagent` rejects these requests. |
| Client capability read by agent | `fs/read_text_file`, `fs/write_text_file` | ✓ | Gemini CLI uses delegating client filesystem callbacks when advertised; `acpagent` does not advertise them, so Gemini CLI uses its local filesystem implementation. |
| Client capability | `terminal/*`, `elicitation/*` | ✗ | Not used by Gemini CLI ACP `0.71.1`. |
| Session update | available commands | ✓ | Sent after session setup; ignored by the current `acpagent` translator and not printed by this example. |
