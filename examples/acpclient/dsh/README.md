# DSH ACP Example

Connects to [DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness)
(DSH) through its native automation-only ACP profile.

## Requirements

- Node.js 24.9 or newer
- DSH installed and available as `dsh`:

  ```bash
  npm install -g @deepseek-ai/dsh@0.2.2-rc.5
  dsh --version
  ```

- A usable DSH model route and credentials for the same operating-system user
  and `DSH_HOME` that start this example. The shipped ACP profile defaults to
  `deepseek-official` with `deepseek-v4-flash`, but the base profile owns
  credentials and provider configuration.

DSH is currently a developer preview and may introduce compatibility-breaking
changes. The `acp` profile initializes from the shipped template on first use.

## Model credentials

The shipped ACP profile uses the `deepseek-official` route and does not perform
model authentication through ACP. Configure credentials for the same OS user
and `DSH_HOME` before sending the first prompt.

Export the API key in the environment that starts the example:

```bash
export DEEPSEEK_API_KEY='your-api-key'
cd examples/acpclient
go run ./dsh
```

Or save it through the Web Models page:

```bash
dsh web --no-open
```

Open `http://127.0.0.1:3080`, save the DeepSeek API key on the Models page, stop
the Web process, and then run the ACP example. Stored credentials take
precedence over environment variables when the credential store is mounted.

Without either source, ACP initialization and `session/new` still succeed, but
the first prompt fails with:

```text
llm-deepseek: no API key for provider route "deepseek-official"
```

## Custom OpenAI-compatible model

DSH can use a custom OpenAI-compatible gateway instead of the default
`deepseek-official` route. Model providers are configured per profile, so the
ACP profile must be configured separately from the `web` profile used by the
DSH Models page.

Edit `$DSH_HOME/profiles/acp/cordis.patch.yml` and add:

```yaml
- id: llm-pi-ai
  config:
    providers:
      my-openai:
        apiKeyEnv: MY_OPENAI_API_KEY
        api: openai-completions
        baseURL: https://gateway.example/v1
        compat:
          supportsDeveloperRole: false
          maxTokensField: max_tokens
        models:
          - id: my-model

- id: acp
  config:
    provider: my-openai
    model: my-model
```

Then export the key and restart the example:

```bash
export MY_OPENAI_API_KEY='your-api-key'
cd examples/acpclient
go run ./dsh
```

For credentials, the custom `llm-pi-ai` provider accepts only `apiKeyEnv`,
which is the name of an environment variable or credential-store reference. It
does not accept a literal `apiKey` field. Keep the secret in the launching
environment, a `.env` file, or the DSH credential store instead of committing
it in `cordis.patch.yml`.

`baseURL` must be the API root before `/chat/completions`, usually ending in
`/v1`. The protocol may instead be `openai-responses`, `anthropic-messages`, or
`google-generative-ai`, depending on what the gateway implements.

The `compat` settings are useful defaults for many OpenAI-compatible gateways.
Keep them when the gateway rejects the OpenAI `developer` role or
`max_completion_tokens`; remove them if the gateway supports both.

`/effort` is available only when the custom model declares reasoning levels.
DSH does not infer them from the model name. If the gateway supports
`reasoning_effort`, add `compat.supportsReasoningEffort: true` and declare the
accepted values on the model:

```yaml
        compat:
          supportsDeveloperRole: false
          maxTokensField: max_tokens
          supportsReasoningEffort: true
        models:
          - id: my-model
            reasoningEfforts:
              off:
              low: low
              medium: medium
              high: high
              max: max
```

Only `off` may have an empty value. Every other value is sent to the gateway as
`reasoning_effort`. Remove levels that the endpoint does not accept. If the
model does not support reasoning effort, use `reasoningEfforts: false` or omit
the field; `/effort` will not be advertised.

The patch is a top-level YAML array. If the file already contains entries,
merge these rows instead of replacing the file. DSH must be restarted after
changing the ACP profile. `/model` should then list the configured provider and
model.

## Run

```bash
cd examples/acpclient
go run ./dsh
```

The example runs:

```bash
dsh --profile acp
```

Choose another working directory with:

```bash
go run ./dsh -work-dir /path/to/project
```

See the official
[`dsh-acp` documentation](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/acp/acp/README.md)
for DSH protocol and configuration details.

## Interactive commands

- `/model`: show the current model and advertised values
- `/model <value>`: switch the model for the current ACP session
- `/effort`: show the current reasoning effort and advertised values
- `/effort <value>`: switch the reasoning effort, for example `/effort low`
- `/close-session`: close the ACP session mapped to the current framework session
- `/exit`: close the ACP process and exit

The ACP session is created by the first Prompt. Send a normal message before
using `/model` or `/effort`; after `/close-session`, send another Prompt to
recreate the session before changing configuration again.

DSH encodes the model option value as a JSON array string. For example:

```text
/model ["deepseek-official","deepseek-v4-flash"]
```

Use `/model` to print the exact advertised value before changing it.

## Flags

| Flag | Description | Default |
| --- | --- | --- |
| `-work-dir` | ACP working directory; resolved to an absolute path before launch | `.` |
| `-user-id` | Framework user ID | `demo-user` |
| `-session-id` | Framework session ID | generated UUID |
| `-idle-timeout` | Recycle the shared ACP process after this idle duration; zero disables recycling | `0` (disabled) |
| `-arg` | Additional argument passed to `dsh --profile acp`; may be repeated | none |

Unlike the generic ACP client example, this dedicated example disables idle
process recycling by default. Set a positive duration to enable it.

## Tool permissions

DSH starts with approval policy `ask` for tools that require approval. This
example passes an allow-all `agent.WithToolPermissionPolicyFunc` on every Run,
so `acpagent` answers those ACP permission requests with `allow_once`. This is
the same demonstration policy used by the [generic ACP client](./../README.md#behavior).

The framework policy does not disable DSH's own filesystem sandbox. The shipped
DSH profile still uses `workspace-write`, so tools can modify the selected
working directory without granting process-wide full access.

Allow-all is intentionally simple for a runnable example. Production
applications should replace `allowAllToolPermissions` with a policy that
inspects `tool.PermissionRequest`, the current user, the tool arguments, and
the application's authorization rules, then returns allow, deny, or ask.

## Behavior and limitations

- DSH ACP is an automation transport, not its Web or desktop UI bridge.
- `initialize` advertises no ACP authentication methods. DSH documents
  `authenticate` as an immediate success and requires provider credentials
  through its normal profile configuration.
- Persistent sessions can be listed, resumed, and closed. `acpagent` uses
  `session/resume` after process recycling and `session/close` for
  `/close-session`.
- DSH accepts text, resource links, and supported raster images. This example
  sends text prompts, and the locally verified profile advertised `image=false`.
- DSH executes its own tools. It does not delegate client filesystem or terminal
  operations through the ACP `fs/*` and `terminal/*` callbacks.
- The ACP profile omits DSH UI-specific plans, commands, titles, todos, terminal
  cards, elicitation, session deletion, forks, and additional directories.

## ACP agent capability matrix

Verified against DSH `0.2.2-rc.5` and a local ACP v1 `initialize` and
`session/new` handshake on 2026-12-01. ✓ means supported or advertised by this
profile; ✗ means unsupported or not advertised. Notes also identify where this
example or `acpagent` does not use a supported capability.

| Area | ACP capability / method | Supported | Notes |
| --- | --- | --- | --- |
| Initialization | `initialize` | ✓ | Protocol v1; returns `agentInfo` `deepseek-harness-acp` 0.0.1 and an empty `authMethods` array. |
| Transport | newline-delimited JSON-RPC over stdio | ✓ | One process serves multiple sessions; stdout carries only protocol traffic. |
| Baseline session | `session/new` | ✓ | Requires an absolute `cwd`; returns the `model` and `reasoning_effort` select options. |
| Baseline session | `session/prompt` | ✓ | Accepts ordered text, resource links, and supported images; this example sends text. |
| Baseline session | `session/cancel` | ✓ | Cancels the active prompt; `$/cancel_request` is also supported. |
| Baseline session | `session/update` | ✓ | Streams committed messages, thoughts, generic tool lifecycle, and config changes. DSH also sends context usage updates, but the current `acpagent` translator ignores `UsageUpdate`; end-of-turn usage is exposed only on the prompt response and this example does not print it. |
| `agentCapabilities` | `loadSession` / `session/load` | ✗ | Not advertised; use `session/resume`. |
| `agentCapabilities.promptCapabilities` | `image` | ✗ | `false` in the verified profile; image support depends on the configured route and attachment store. |
| `agentCapabilities.promptCapabilities` | `audio` | ✗ | `false`. |
| `agentCapabilities.promptCapabilities` | `embeddedContext` | ✗ | `false`; `acpagent` sends file parts as resource links. |
| `agentCapabilities.mcpCapabilities` | `http` | ✓ | `true`; Streamable HTTP MCP servers are supported. |
| `agentCapabilities.mcpCapabilities` | `sse` | ✗ | Not advertised. |
| `agentCapabilities.mcpCapabilities` | `acp` | ✗ | Not advertised; MCP over the existing ACP connection is unsupported. |
| MCP | ACP `mcpServers` in session lifecycle requests | ✓ | Stdio and Streamable HTTP declarations are validated before session publication. |
| `agentCapabilities.sessionCapabilities` | `list` / `session/list` | ✓ | Lists persisted resumable sessions newest first. Not used by `acpagent`. |
| `agentCapabilities.sessionCapabilities` | `resume` / `session/resume` | ✓ | Restores a persisted session without replaying old updates. Preferred by `acpagent` after process recycling. |
| `agentCapabilities.sessionCapabilities` | `close` / `session/close` | ✓ | Cancels and drains the addressed session. Used by `/close-session`. |
| `agentCapabilities.sessionCapabilities` | `delete` / `session/delete` | ✗ | Not advertised. |
| `agentCapabilities.sessionCapabilities` | `fork` / `session/fork` | ✗ | Not advertised. |
| `agentCapabilities.sessionCapabilities` | `additionalDirectories` | ✗ | Not advertised; each session has one workspace root. |
| Authentication | `authMethods` | ✗ | Empty in the verified profile. |
| Agent method | `authenticate` | ✓ | Returns immediate success; DSH model credentials are configured outside ACP. |
| Agent method | `session/set_config_option` | ✓ | Select options for `model` and `reasoning_effort`; used by `/model` and `/effort`. |
| Client callback used by the agent | `session/request_permission` | ✓ | One-shot allow/reject choices. This example sets no tool permission policy, so `acpagent` rejects permission requests. |
| Client capability | `fs/*`, `terminal/*` | ✗ | Not used for delegation; DSH executes tools in its own process. |
| Client capability | `elicitation/*` | ✗ | Not supported by this profile or the current `acpagent` integration. |
