# ACP Client Example

This directory contains runnable examples that connect external ACP v1 agents
through `agent/acpagent` and expose them as regular `agent.Agent`
implementations. For the client contract, lifecycle, authentication,
permissions, metadata, and extension APIs, see the
[ACP Client guide](../../docs/mkdocs/en/acp-client.md).

## Agent examples

Each dedicated example keeps its agent's launch command and documents its own
installation, authentication, and provider requirements. Run it from
`examples/acpclient`.

| Agent | Run | Details |
| --- | --- | --- |
| Claude | `go run ./claude` | [claude/README.md](./claude/README.md) |
| CodeBuddy Code | `go run ./codebuddy` | [codebuddy/README.md](./codebuddy/README.md) |
| Codex CLI | `go run ./codex` | [codex/README.md](./codex/README.md) |
| Cursor | `go run ./cursor` | [cursor/README.md](./cursor/README.md) |
| DSH (DeepSeek Harness) | `go run ./dsh` | [dsh/README.md](./dsh/README.md) |
| Gemini CLI | `go run ./gemini` | [gemini/README.md](./gemini/README.md) |
| Hermes Agent | `go run ./hermes` | [hermes/README.md](./hermes/README.md) |
| OpenCode | `go run ./opencode` | [opencode/README.md](./opencode/README.md) |
| Pi | `go run ./pi` | [pi/README.md](./pi/README.md) |

The launch commands follow the
[ACP agents directory](https://agentclientprotocol.com/get-started/agents) and
[ACP Registry](https://github.com/agentclientprotocol/registry); see each README
for the exact command used.

## Generic entry

The generic example is contained in `main.go`: create one ACPAgent, share one
Runner and in-memory SessionService, pass the current UserID and SessionID to
`Runner.Run`, consume events, and close owned resources on exit.
It defaults to `dsh --profile acp`, matching the dedicated DSH example.

Install DSH with Node.js 24.9 or newer:

```bash
npm install -g @deepseek-ai/dsh@0.2.2-rc.5
dsh --version
```

DSH is a developer preview. Its ACP profile reads model credentials from DSH
configuration and environment variables; no browser login or ACP authentication
exchange is needed for the shipped profile.

### Custom OpenAI-compatible gateway

Prepare the ACP profile before starting the example. Run
`dsh --profile acp --help` once to initialize the shipped profile, then add the
following entries to `$DSH_HOME/profiles/acp/cordis.patch.yml` (`DSH_HOME` defaults
to `~/.dsh`). Merge with any existing entries; the file is a top-level YAML array.
Replace the gateway URL and model ID with your own values:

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

`baseURL` is the API root before `/chat/completions`. Choose `openai-responses`
or another supported API if your gateway implements a different protocol.
The compatibility settings above suit gateways that reject the `developer` role
or `max_completion_tokens`. See the
[DSH gateway guide](./dsh/README.md#custom-openai-compatible-model) for other
options. The ACP profile is separate from DSH's Web profile.

Export the key in the terminal that starts the generic example:

```bash
export MY_OPENAI_API_KEY='<your-gateway-api-key>'
cd examples/acpclient
go run main.go -work-dir-prefix /tmp/acp-workspaces -user-id alice -session-id shared
```

`go run .` also works. Use the same OS user and `DSH_HOME` for configuration and
launch, and restart the example after changing the profile. The shipped profile
otherwise defaults to `deepseek-official` / `deepseek-v4-flash`, using
`DEEPSEEK_API_KEY`. Missing model credentials can let initialization and
`session/new` succeed but make the first prompt fail.

### Other ACP servers

When `-command` is omitted, repeated `-arg` values are appended to `--profile acp`.
An explicit `-command` replaces the executable and removes the default arguments;
only supplied `-arg` values are passed, even for an explicit `-command=dsh`:

```bash
go run main.go -command /path/to/agent -arg=--acp
```

The agent must speak ACP v1 over newline-delimited JSON-RPC on stdio. If it
requires ACP authentication, the example selects the first advertised Agent
authentication method. Configure that agent's credentials before launch or
customize `selectAgentAuth` for its requirements.

The generic example approves all tool permission requests. Use it in a
controlled workspace and replace the inline permission policy in `runPrompt`
for business use. Dedicated examples using `clienthelper.RunOnce` do not enable
this policy.

## Deployment scope

These examples launch a local ACP subprocess. Each `ACPAgent` instance shares
its process startup prefix directory, inherited environment, and process
authentication across its sessions. The framework creates or reopens one child
directory below the prefix for each `(AppName, UserID)` Scope and uses it as
Session cwd. Sessions in the same Scope share the child and may run concurrently.
Framework session IDs separate bindings and event routing; they
do not create independent filesystems, credentials, or OS sandboxes.

Applications can configure `WithSessionWorkDirResolver` to authorize and reopen
a project directory for each complete `session.Key`, returning a stable workspace
ID and absolute Session cwd while keeping the process startup directory fixed.
Multiple Sessions can share a project and execute concurrently. The resolver
owns directory preparation and access checks. Both the default and custom
resolvers validate and persist workspace metadata; old ACP bindings lacking
that metadata are rejected. These CLI examples use the default Scope directories.
Existing ACP Sessions must be restored with resume or load. Recovery failures,
missing capabilities, and launch fingerprint conflicts return errors and retain
identity; they never silently create a replacement or replay previous prompts.
Recovery RPC and launch-fingerprint failures expose stable codes through
`ErrorCode() string` on returned errors (inspect with `errors.As`) and
`event.Response.Error.Code` for ACP terminal events. With the declared root
dependency, Runner persists synchronous failures with their type and message,
but without a code. See the
[recovery error code table](../../docs/mkdocs/en/acp-client.md#process-and-session-lifecycle)
for classification and caller actions; other validation and prompt errors do not
receive recovery codes.
`-work-dir` and `WithWorkDir` have been replaced by `-work-dir-prefix` and
`WithWorkDirPrefix`. Existing files and project configuration in the prefix are
not copied into the Scope child; populate the child or use a custom resolver to
open an existing project. See the
[Session workspace example](../../docs/mkdocs/en/acp-client.md#session-workspaces).

Applications exposing an ACP-backed Runner through a server must own caller
authentication, session access control, instance sharing, and explicit
`ACPAgent.Close()` cleanup. The adapter has no built-in instance pool, idle
recycling, resource quotas, or integration with `codeexecutor/sandbox`. See the
[deployment boundaries](../../docs/mkdocs/en/acp-client.md#deployment-boundaries)
for the current contract and the scope of follow-up service deployment work.

## Interactive commands

The generic entry supports multiple users and Sessions within one process:

| Command | Behavior |
| --- | --- |
| `/user <id>` | Switch user while keeping the selected framework SessionID. The same SessionID belongs to different Sessions for different users. |
| `/session <id>` | Select a framework SessionID for the current user; a missing Session is created by its first prompt. |
| `/new` | Select a new random framework SessionID for the current user. The previous Session and files are retained. |
| `/whoami` | Show the selected user, SessionID, and workspace persisted by the framework. Before the first prompt, the workspace is not bound yet. |
| `/async <text>` | Send a prompt in the background to the current user and Session, then accept more input immediately. |
| `/wait` | Wait for all background event streams to end. This confirms event consumption, not the end of Server background tools. |
| `/help` | Show the generic entry's commands. |

Plain text remains synchronous. Agent-specific slash commands not listed above
are forwarded as prompts. Every request snapshots its user and SessionID before
dispatch; switching identities does not reroute an in-flight request. Output
includes a run number, user, and SessionID so concurrent responses can be matched
to their requests. Errors include a structured code when available.
`/exit` and input EOF cancel background requests, close the shared ACPAgent,
and wait for their event consumers before releasing the Runner and SessionService.

To try different users with the same SessionID, start one generic entry:

```bash
go run main.go -work-dir-prefix /tmp/acp-workspaces -user-id alice -session-id shared
```

Then enter:

```text
/async Remember that my name is Alice. Tell me your current working directory.
/user bob
/async Remember that my name is Bob. Tell me your current working directory.
/wait
/whoami
/user alice
What is my name?
/session second
/async Tell me your current working directory.
/session shared
/async What is my name?
/wait
/new
/whoami
```

Alice and Bob use different Scope directories. Alice's `shared` and `second`
Sessions share her directory and can run concurrently. Actual parallel execution
also depends on the ACP Server. The shared process's PID is printed when it starts;
identity switches do not launch another process.

The example uses an in-memory SessionService. Switching back during the same
execution preserves history, but restarting the CLI does not restore framework
Sessions, even with the same `-session-id`. Scope directories remain on disk.
These controls are for local testing; `/user` selects an identity without authenticating it.

The following commands are also available in dedicated examples:

- `/close-session`: implemented by the generic example, Claude, Codex,
  DSH, Gemini, Hermes, and OpenCode. It calls `CloseSession` for the current
  framework Session and requires the agent to advertise `session/close`; when it
  does not, the example prints a `CloseSession failed` error and keeps running.
  Closing retains the persisted ACP identity, so a later prompt must restore it.
  In the generic entry, use `/new` to start a fresh framework Session instead.
  CodeBuddy and Pi do not implement this command, so they send it as a normal
  prompt.
- `/exit`: close the process and exit.

## Flags

Dedicated examples do not accept `-command`; they always use their own agent
command and accept extra arguments through `-arg`.

| Flag | Description | Generic default | Dedicated default |
| --- | --- | --- | --- |
| `-command` | ACP agent executable; setting it replaces the default launch | `dsh` | not available |
| `-arg` | Agent argument; may be repeated | `--profile acp` when `-command` is omitted; supplied values are appended | agent-specific; see each README |
| `-work-dir-prefix` | Parent directory for Scope workspaces | `.` | `.` |
| `-user-id` | Framework user ID | `demo-user` | `demo-user` |
| `-session-id` | Framework Session ID | generated UUID | generated UUID |

## Client documentation

ACP session recovery, authentication, tool permission policy, metadata,
extension methods, diagnostics, and constructor options are shared across all
examples. See the [ACP Client guide](../../docs/mkdocs/en/acp-client.md).
