# ACP Client Example

This example runs an external ACP v1 coding agent through `agent/acpagent` and
exposes it as a regular `agent.Agent`. It demonstrates explicit process
configuration, Agent Auth selection, multiple prompts in one framework Session,
`CloseSession`, `IdleTimeout` process recycling, and `stderr` forwarding.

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

## Interactive commands

- `/close-session`: call `CloseSession` for the current framework Session. This
  requires the agent to advertise the `session/close` capability; when it does
  not, the example prints a `CloseSession failed` error and keeps running.
- `/exit`: close the process and exit.

## Flags

Dedicated examples do not accept `-command`; they always use their own agent
command and accept extra arguments through `-arg`.

| Flag | Description | Generic default | Dedicated default |
| --- | --- | --- | --- |
| `-command` | ACP agent executable | `codex-acp` | not available |
| `-arg` | Agent argument; may be repeated | empty | empty |
| `-work-dir` | ACP working directory | `.` | `.` |
| `-user-id` | Framework user ID | `demo-user` | `demo-user` |
| `-session-id` | Framework Session ID | generated UUID | generated UUID |
| `-idle-timeout` | Recycle the shared process after this idle duration; `0` disables | `5m` | `0` |

## Behavior

- A complete `session.Key` maps each framework Session to one ACP Session.
- Normal later prompts reuse the ACP Session and do not call `session/load`.
- If the ACP process exits or is recycled by `IdleTimeout`, the next prompt
  restores the Session using `session/resume`, `session/load`, or `session/new`
  according to the capabilities advertised by the Agent.
- The generic entry selects the first advertised Agent Auth method. Provider-specific
  authentication parameters such as API keys must be supplied through
  `AuthSelection.Meta` by a real application.
- Terminal Auth is not configured in this example, so the client advertises
  `auth.terminal=false`.
- The example forwards the external agent's raw `stderr` to the example
  process's `stderr`. Library users that do not set a writer get line-oriented
  forwarding through the framework log.
- External agents may request permission before running tools. When the current
  run has no `ToolPermissionPolicy`, `acpagent` fails closed: it selects
  `reject_once` when the agent offers that option and cancels the request
  otherwise. The generic entry configures an allow-all policy so the example can
  run without interactive approval prompts. Production applications should
  decide per tool and arguments and return allow, deny, or ask as appropriate.

### Tool permission policy

ACP permission requests are checked against the current invocation's
`agent.RunOptions.ToolPermissionPolicy`. Configure it on each `runner.Run`; it
is not an `acpagent` constructor option:

```go
func permissionPolicy(
    _ context.Context,
    request *tool.PermissionRequest,
) (tool.PermissionDecision, error) {
    if request.Metadata.Destructive {
        return tool.DenyPermission("destructive tools require approval"), nil
    }
    return tool.AllowPermission(), nil
}

events, err := r.Run(
    ctx,
    userID,
    sessionID,
    model.NewUserMessage(prompt),
    agent.WithToolPermissionPolicyFunc(permissionPolicy),
)
```

The generic ACP entry and the DSH example use an allow-all policy so their
runnable demos can exercise tools without an interactive approval UI. That is
an example-only choice. Production applications should inspect the user, tool
metadata, and arguments before returning allow, deny, or ask.

## ACP metadata

`acpagent.WithMetaProvider` attaches business-defined `_meta` to outbound ACP
messages. The provider is called immediately before each applicable operation
and receives the operation, target, framework session, invocation, and ACP
session identifiers.

One `initialize` request invokes the provider once for each target:

- `MetaTargetRequest`
- `MetaTargetClientCapabilities`
- `MetaTargetAuthCapabilities`

Session creation, load, resume, prompt, close, session config updates, and
client permission responses invoke the provider once for their request or
response target. Authentication requests merge provider metadata with
`AuthSelection.Meta`; selection metadata takes precedence for top-level key
conflicts.

The [Codex example](./codex/README.md#custom-gateway-authentication-through-_meta)
shows this mechanism with a self-hosted gateway: it advertises support through
`clientCapabilities.auth._meta` and supplies custom authentication headers
through `authenticate._meta.gateway`. Its README also covers codex-acp's ChatGPT
and API key authentication methods and using credentials obtained by logging in
locally first.

`acpagent.WithMetaObserver` receives optional metadata returned by the agent.
Observation is best effort and does not change the protocol response. Keep
credentials and other sensitive metadata out of framework logs.

## ACP extension methods

`acpagent.WithExtensionMethodHandler` handles ACP extension methods whose names
begin with an underscore. The handler receives the method name and raw JSON
parameters. It is used for both extension requests and notifications; the
result is returned for requests and ignored for notifications.

Return `acpagent.ErrExtensionMethodNotHandled` for methods the application does
not support. Without a handler, extension requests continue to receive
`MethodNotFound` and extension notifications are ignored.

The [CodeBuddy example](./codebuddy/README.md#authentication-url-delivery) uses
this mechanism to receive `_codebuddy.ai/authUrl`, print the interactive login
URL in a headless environment, and leave the pending `authenticate` request
active until login completes.
