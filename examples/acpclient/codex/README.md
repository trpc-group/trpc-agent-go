# Codex CLI ACP Example

Connects to OpenAI Codex through
[`codex-acp`](https://github.com/agentclientprotocol/codex-acp). The example
demonstrates using ACP `_meta` to authenticate against a self-hosted gateway
with custom HTTP headers.

## Requirements

- Node.js
- One of the authentication methods below

## Run

```bash
cd examples/acpclient
go run ./codex
```

The example runs:

```bash
npx -y @agentclientprotocol/codex-acp
```

## Authentication

As described in the upstream [authentication documentation](https://github.com/agentclientprotocol/codex-acp#authentication),
codex-acp supports multiple authentication methods:

- **ChatGPT login** through Codex. `NO_BROWSER=1` hides browser-based login in
  remote or browserless environments.
- **API key** from `CODEX_API_KEY` or `OPENAI_API_KEY`. `CODEX_API_KEY` takes
  precedence when both are set.
- **Custom OpenAI-compatible gateway** when the ACP client opts in to the
  gateway authentication extension.

When the agent requires authentication, this example selects `gateway` if
`-gateway-auth` is enabled, otherwise `api-key` if an API key environment
variable is set, otherwise `chat-gpt`. The selected method must be advertised by
the agent.

For example, to use an API key:

```bash
export CODEX_API_KEY='<your-api-key>'
go run ./codex
```

### Fallback: authenticate locally first

If the client cannot complete the required authentication flow, complete it
yourself on the machine that runs codex-acp. For a normal Codex login, run:

```bash
codex login
codex login status
go run ./codex
```

Use the same OS user and Codex configuration directory (`CODEX_HOME`, if set)
for login and the example. Codex-acp can reuse the existing local authentication;
`acpagent` only invokes the selector when a session operation reports that
authentication is required. For a custom provider, first complete its local
configuration and authentication using its own instructions. Omit
`-gateway-auth` when using local authentication instead of this example's
gateway extension.

The npm adapter includes a compatible Codex dependency. The `codex login`
command above requires Codex CLI on `PATH`; upstream also supports `CODEX_PATH`
to choose a different Codex executable.

## Custom gateway authentication through `_meta`

The gateway metadata uses sanitized examples so the complete `_meta` structure
is visible in `newGatewayMetaProvider` in [main.go](./main.go). The URL and
tenant are placeholders. The gateway token is read from `CODEX_GATEWAY_TOKEN`
and is never stored in the Go source.

Before running against your own gateway, configure the environment and replace
the non-secret placeholders in the provider:

| Field | Source | Replace with |
| --- | --- | --- |
| `baseUrl` | `https://gateway.example.com/v1` | Your gateway's OpenAI-compatible API base URL |
| `providerName` | `Example gateway` | A display name for your gateway |
| `headers.Authorization` | `CODEX_GATEWAY_TOKEN` environment variable | Token value required by your gateway |
| `headers.X-Tenant-ID` | `example-tenant` | Your tenant identifier, or remove this header if unused |

Adapt the header map to your gateway's contract. The gateway must support the
OpenAI-compatible API expected by Codex, including the Responses API. After
configuring the environment and non-secret placeholders, enable the gateway
example:

```bash
export CODEX_GATEWAY_TOKEN='...'
go run ./codex -gateway-auth
```

`-gateway-auth` defaults to `false`, so ordinary runs use ChatGPT, API key, or
existing local authentication. The gateway example reads only
`CODEX_GATEWAY_TOKEN`; other gateway metadata remains visible in the provider.

If Codex already has usable local authentication, it may open the session
without requesting authentication, so the gateway settings above will not be
applied. To exercise the complete gateway handshake with a separate, empty
Codex configuration directory, use
`CODEX_HOME="$(mktemp -d)" go run ./codex -gateway-auth` after configuring the
token and non-secret placeholders.

`newAuthMethodSelector` and `newGatewayMetaProvider` in [main.go](./main.go)
create the authentication selector and metadata provider used by `main`. The
metadata flow has two steps:

1. `WithMetaProviderFunc` handles `MetaOperationInitialize` with
   `MetaTargetAuthCapabilities`, returning `{"gateway": true}`. The relevant
   portion of the `initialize` parameters is:

   ```json
   {
     "clientCapabilities": {
       "auth": {
         "_meta": {"gateway": true}
       }
     }
   }
   ```

   This opt-in lets codex-acp advertise the `gateway` authentication method.

2. When authentication is required, `WithAuthMethodSelectorFunc` selects
   `gateway`. The metadata provider handles `MetaOperationAuthenticate` with
   `MetaTargetRequest`, producing these `authenticate` parameters:

   ```json
   {
     "methodId": "gateway",
     "_meta": {
       "gateway": {
         "baseUrl": "https://gateway.example.com/v1",
         "providerName": "Example gateway",
         "headers": {
           "Authorization": "Bearer <token-from-CODEX_GATEWAY_TOKEN>",
           "X-Tenant-ID": "example-tenant"
         }
       }
     }
   }
   ```

   Codex-acp configures Codex to send these HTTP headers to the gateway. The
   provider returns `nil` for other operations and targets, so credentials are
   not attached to initialization or prompt metadata.

ACP defines the `_meta` extension mechanism; the `gateway` flag and the
`baseUrl`, `providerName`, and `headers` fields are a codex-acp contract, not
standard ACP authentication fields. This is how a client carries business
authentication data outside the standard protocol's fields while retaining the
normal ACP initialization and authentication flow. Other ACP agents need their
own agreed metadata contract. See the upstream
[gateway request definition](https://github.com/agentclientprotocol/codex-acp/blob/main/src/CodexAuthMethod.ts)
for the adapter-specific fields.

## ACP agent capability matrix

Verified against the official
[`codex-acp`](https://github.com/agentclientprotocol/codex-acp) source at commit
`db6a0d72` (`@agentclientprotocol/codex-acp` 2.12.0,
`@agentclientprotocol/sdk` 2.9.1, protocol v1) and its official v1
`initialize` response fixture on 2026-11-26.

✓ means codex-acp supports the capability when the client opts in where
required; ✗ means unsupported or not advertised. Notes also identify
capabilities that codex-acp supports but this repository's current `acpagent`
does not advertise or handle.

| Area | ACP capability / method | Supported | Notes |
| --- | --- | --- | --- |
| Initialization | `initialize` | ✓ | Protocol v1; advertises launch-time agent capabilities and authentication methods. |
| Baseline session | `session/new` | ✓ | Starts a Codex app-server session. |
| Baseline session | `session/prompt` | ✓ | Text, embedded context, images, and resource links. |
| Baseline session | `session/cancel` | ✓ | Cancels the active Codex turn. |
| Baseline session | `session/update` | ✓ | Streams message, reasoning, tool-call, plan, command, and usage updates. |
| `agentCapabilities` | `loadSession` / `session/load` | ✓ | `true`; supported with Codex session history. |
| `agentCapabilities.promptCapabilities` | `image` | ✓ | `true`. |
| `agentCapabilities.promptCapabilities` | `embeddedContext` | ✓ | `true`. |
| `agentCapabilities.promptCapabilities` | `audio` | ✗ | Not advertised. |
| `agentCapabilities.mcpCapabilities` | `acp` | ✓ | `true`; supports MCP over the existing ACP connection when the client implements it. |
| `agentCapabilities.mcpCapabilities` | `http` | ✓ | `true`; streamable HTTP MCP servers are supported. |
| `agentCapabilities.mcpCapabilities` | `sse` | ✗ | `false`. |
| `agentCapabilities.sessionCapabilities` | `resume` / `session/resume` | ✓ | `{}`; advertised. |
| `agentCapabilities.sessionCapabilities` | `list` / `session/list` | ✓ | `{}`; advertised. |
| `agentCapabilities.sessionCapabilities` | `delete` / `session/delete` | ✓ | `{}`; advertised. |
| `agentCapabilities.sessionCapabilities` | `close` / `session/close` | ✓ | `{}`; advertised. |
| `agentCapabilities.sessionCapabilities` | `fork` / `session/fork` | ✓ | `{}`; supports forking at a session cursor. |
| `agentCapabilities.sessionCapabilities` | `options` | ✓ | Model, reasoning effort, fast mode, approval, sandbox mode, and permission profiles. |
| `agentCapabilities.sessionCapabilities` | `title` | ✓ | Session title updates are supported. |
| `agentCapabilities.sessionCapabilities` | `additionalDirectories` | ✓ | Additional absolute workspace roots are supported. |
| `agentCapabilities.sessionCapabilities` | `systemPrompt` | ✓ | Advertised in the v1 initialize response. |
| `agentCapabilities.auth` | `status` / `logout` | ✓ | Authentication status and logout are advertised. |
| `agentCapabilities` | `providers` / `providers/*` | ✓ | Model-provider discovery and selection are supported. |
| Agent method | `authenticate` / `api-key` | ✓ | Uses `CODEX_API_KEY`, `OPENAI_API_KEY`, or API-key metadata. |
| Agent method | `authenticate` / `chat-gpt` | ✓ | Browser-based login; hidden when `NO_BROWSER=1` is set. |
| Agent method | `authenticate` / `gateway` | ✓ | Requires the client to advertise `clientCapabilities.auth._meta.gateway=true`. |
| Agent method | `session/set_config_option` | ✓ | Supports model, reasoning effort, fast mode, approval, sandbox mode, and permission profiles. |
| Client callback used by the agent | `session/request_permission` | ✓ | Used for shell, file-change, MCP tool, and plan-review approvals. |
| Client capability read by the agent | `mcp/message` | ✓ | Enables MCP servers over the existing ACP connection; the current `acpagent` does not advertise it. |
| Client capability read by the agent | `elicitation/*` | ✓ | Enables async questions and URL/device-code authentication flows; the current `acpagent` does not advertise elicitation support. |
| Notification (unstable) | `auth/status_update` | ✓ | codex-acp pushes authentication state changes; `acp-go-sdk` v0.15.0 in this repository does not implement the optional handler. |
| Agent extension (unstable) | `_session/steering` | ✓ | Advertised through initialize `_meta`; not handled by this repository's example. |
| Agent extension (unstable) | Native subagent sessions | ✓ | ACP v2 uses the standard route; v1 requires `clientCapabilities.subagents` opt-in, which this client does not advertise. |
| Agent extension (unstable) | AIR extensions | ✓ | Includes diff patch, recommended config values, file-change reports, goals, and typed session failures when the client opts in. |
| Client capability | `fs/*`, `terminal/*` | ✗ | Not used for delegation; Codex operates files and commands through its local app-server. |
