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

The generic entry defaults to `codex-acp`, which must be installed and on
`PATH`:

```bash
npm install -g @agentclientprotocol/codex-acp
cd examples/acpclient
go run .
```

Use another agent by overriding the command:

```bash
go run . -command /path/to/agent -arg=--acp
```

The agent must speak ACP v1 over newline-delimited JSON-RPC on stdio.

> **Warning:** The generic `runOnce` installs `allowAllToolPermissions`, which
> approves every tool permission request without inspecting the tool or its
> arguments. Run this example only in a controlled workspace. Dedicated
> examples using `clienthelper.RunOnce` do not enable this policy.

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
`model.ResponseErrorFromError` for returned errors and `event.Response.Error.Code`
for terminal events. See the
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

- `/close-session`: implemented by the generic example, Claude, Codex,
  DSH, Gemini, Hermes, and OpenCode. It calls `CloseSession` for the current
  framework Session and requires the agent to advertise `session/close`; when it
  does not, the example prints a `CloseSession failed` error and keeps running.
  CodeBuddy and Pi do not implement this command, so they send it as a normal
  prompt.
- `/exit`: close the process and exit.

## Flags

Dedicated examples do not accept `-command`; they always use their own agent
command and accept extra arguments through `-arg`.

| Flag | Description | Generic default | Dedicated default |
| --- | --- | --- | --- |
| `-command` | ACP agent executable | `codex-acp` | not available |
| `-arg` | Agent argument; may be repeated | empty | empty |
| `-work-dir-prefix` | Parent directory for Scope workspaces | `.` | `.` |
| `-user-id` | Framework user ID | `demo-user` | `demo-user` |
| `-session-id` | Framework Session ID | generated UUID | generated UUID |

## Client documentation

ACP session recovery, authentication, tool permission policy, metadata,
extension methods, diagnostics, and constructor options are shared across all
examples. See the [ACP Client guide](../../docs/mkdocs/en/acp-client.md).
