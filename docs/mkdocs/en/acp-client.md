# ACP Client

## Overview

`agent/acpagent` adapts an external Agent Client Protocol (ACP) v1 process to
the framework's `agent.Agent` interface. ACP uses newline-delimited JSON-RPC
over standard input and output, so the external agent owns its own model
credentials, tools, filesystem access, and command execution.

The ACP package is an independent Go module:

```text
trpc.group/trpc-go/trpc-agent-go/agent/acpagent
```

Applications that do not use ACP do not need to add `acp-go-sdk` to their module
graph.

## Installation

```bash
go get trpc.group/trpc-go/trpc-agent-go/agent/acpagent
```

## Basic usage

`acpagent.New` validates configuration but does not start the external process.
The first invocation starts the shared ACP process.

```go
import (
	"context"
	"log"
	"os"

	"trpc.group/trpc-go/trpc-agent-go/agent/acpagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

ag, err := acpagent.New(
	"my-acp-agent",
	acpagent.WithCommand("my-agent"),
	acpagent.WithArgs("--acp"),
	acpagent.WithWorkDir("/absolute/path/to/workspace"),
	acpagent.WithStderrWriter(os.Stderr),
)
if err != nil {
	log.Fatal(err)
}
defer ag.Close()

r := runner.NewRunner("acp-client-example", ag)
defer r.Close()

events, err := r.Run(
	context.Background(),
	"user-1",
	"session-1",
	model.NewUserMessage("Inspect this workspace and summarize the project."),
)
if err != nil {
	log.Fatal(err)
}
for event := range events {
	// Consume framework events.
	_ = event
}
```

The name, command, and an absolute working directory are required. ACP
transport failures, unsupported protocol versions, and process startup errors
are returned by construction or by the first run.

## Process and session lifecycle

A complete `session.Key` maps one framework Session to one ACP Session. Later
prompts normally reuse that ACP Session without loading its history again.

When a process exits, the next prompt recovers the session using the best
capability advertised by the agent:

1. `session/resume`
2. `session/load`
3. `session/new`

When neither `session/resume` nor `session/load` is supported, `session/new`
creates a replacement ACP Session. The framework `session.Key` is preserved,
but conversation history is not restored and previous prompts are not replayed.
Only the current prompt is sent to the replacement session.

Persisted ACP sessions are invalidated when the effective launch configuration
changes. The launch fingerprint includes the command, arguments, working
directory, and the final `KEY=VALUE` environment overrides. Environment values
are hashed and are not written to session state.

ACP session identity is persisted only through `SessionService.UpdateSessionState`.
Prompt events do not copy that identity into `StateDelta`, so a delayed event
from an older binding cannot overwrite a newer persisted session mapping.

`ACPAgent.CloseSession` closes the ACP Session for a framework Session key. It is
idempotent for an unmapped session. Persisted ACP session state is always
retained for later recovery. Any error after attempting the remote close retires
the local binding because the result is uncertain. A missing close capability or
a request metadata failure before sending keeps the binding.

`ACPAgent.Close` stops the shared process and is safe to call repeatedly or
concurrently.

Process initialization is bounded by `WithInitializeTimeout`, which defaults to
one minute. `ACPAgent.Close` cancels an in-progress initialization instead of
waiting for that timeout; startup cleanup is bounded by the internal close
timeout. Callers waiting for another startup attempt observe their own context
cancellation and do not inherit the leader's initialization timeout.

One ACP process can serve multiple framework Sessions. Prompts on the same ACP
Session are serialized.

Concurrent acquisitions for the same `session.Key` are coalesced. If a caller
joins an acquisition for a different framework Session instance, such as when
the framework recreates the Session while an earlier acquisition is still in
flight, `Run` fails with `ErrSessionInstanceChanged` rather than sending the
prompt through another Session instance's ACP Session. Session instance identity
is based on `Session.CreatedAt`. Callers can use `errors.Is` with
`acpagent.ErrSessionInstanceChanged` to detect this condition. The adapter does
not retry the conflict automatically; reload the current framework Session and
start the invocation again.

Replacing a framework Session retires the old ACP binding after its active
prompt releases the prompt gate. Runs that still hold the old binding reacquire
the canonical binding instead of sending a prompt to the closed ACP Session. A
stale invocation cannot replace a binding created from a newer framework Session.
If closing the replaced ACP Session fails, the old binding is still removed
locally so a later acquisition can recover or create the replacement Session.

If the `Run` context is canceled, normal event delivery stops and the adapter
sends `session/cancel`. The ACP Session remains unavailable for another prompt
until the original prompt response confirms that the remote turn ended. A
terminal error event is sent on a best-effort basis with a bounded timeout. If
confirmation times out, the adapter tries to close the ACP Session; if that is
unsupported or fails, it retires the ACP process. The persisted ACP Session ID
is cleared so a later run creates a fresh Session instead of restoring uncertain
state.

If a prompt's session-update queue overflows, the adapter cancels that remote
turn and does not admit another prompt on the same ACP Session until the
cancellation is confirmed. If confirmation does not arrive within the bounded
timeout, the ACP process is retired and the waiting invocation reacquires the
Session through a new process. Backpressure from an unread event channel cannot
prevent overflow handling or prompt cleanup.

Each `Run` delivers events through an independent delivery path with a buffered
public event channel. The default buffer is 256 and can be changed with
`WithEventChannelBufferSize` or `agent.WithEventChannelBufferSize`. Prompt
cleanup and the ACP Session gate are not held while waiting for the event
consumer. If a consumer stops draining, partial events may be dropped after a
bounded delivery timeout. Complete tool-call and tool-result events use a
separate durable delivery path and are not discarded because of a partial-event
backlog. If a durable event cannot be delivered within its bounded timeout, the
successful final response is replaced by an explicit delivery-incomplete
terminal error. The final response or terminal error is attempted separately,
and a warning is logged when partial or terminal events are dropped.

## Deployment boundaries

Each `ACPAgent` instance owns one shared local subprocess, started lazily on the
first run. All sessions on that instance use the configured working directory,
process environment, and process-scoped authentication. The subprocess inherits
the host environment with `WithEnv` overrides. The adapter does not create
per-session home directories, workspaces, or OS isolation boundaries.

The complete `session.Key` separates session bindings and event routing, and
the prompt gate serializes prompts on the same ACP Session. These mechanisms do
not isolate files, credentials, or resource usage between sessions. Process exit
or retirement after an unconfirmed cancellation can affect other sessions on
the same instance. Tool permission checks apply to requests made by the external
agent; they do not enforce an OS sandbox for the agent or its child processes.

Applications can expose this adapter through a Runner and existing server
packages such as `server/openai`, `server/a2a`, or `server/trpcagent`, while
keeping the internal ACP connection on stdio. The application owns caller
authentication, session access control, and the choice of which sessions may
share an instance. Use separate instances and deployment-enforced boundaries
when callers require independent files or credentials. This adapter provides
no built-in instance pool, idle eviction, resource quotas, or remote ACP
transport. There is no automatic idle process recycling.

Close the `ACPAgent` explicitly when its owning application or pool releases
it. `Runner.Close()` does not automatically close the supplied agent or agents
created by a Runner factory. See
[Runner resource ownership](runner.md#resource-ownership-inside-agent-factories).

Persisting an ACP session ID in the framework Session Service does not persist
the external agent's files, login cache, or conversation store. Recovery after
moving to another process or host depends on the external agent's capabilities
and access to its own persisted state. Prompt gates and binding locks are local
to an adapter instance; a shared Session Service does not coordinate concurrent
runs across service replicas.

The repository's `codeexecutor/sandbox` runtime provides OS sandboxing and a
full-duplex `StartProcess` API, but this adapter does not integrate with it.
Configuring a sandbox code executor on another agent does not sandbox this ACP
subprocess. Sandbox process integration and managed service deployment are
follow-up work. See
[sandbox backend support](https://github.com/trpc-group/trpc-agent-go/tree/main/codeexecutor/sandbox/docs)
and the [OpenClaw sandbox service example](https://github.com/trpc-group/trpc-agent-go/tree/main/openclaw/examples/sandbox_service_execution)
for existing runtime capabilities and deployment validation.

## Prompt content

The current adapter converts:

- message text to ACP text blocks
- file content parts with a URL to ACP resource links
- data-only file content parts to ACP embedded resources when the Agent
  advertises `promptCapabilities.embeddedContext`
- image and audio content parts when the Agent advertises the corresponding
  `promptCapabilities`

Inline image or audio bytes, and base64 data URLs, become ACP image or audio
blocks. Other URL-backed image or audio content becomes an ACP resource link,
because ACP image and audio blocks carry inline media. When the Agent does not
advertise the matching prompt capability, that media part is dropped and a
warning is logged so the remaining text can still be sent.

URL-backed file parts always use ACP resource links. A file part with no URL is
embedded only when it has data and the Agent advertises `embeddedContext`.
Textual MIME types use embedded text resources; other payloads use base64 blob
resources. Inline file resources default to a 1 MiB raw-data limit and are
dropped with a warning when `embeddedContext` is unavailable or the data exceeds
the limit. Configure the limit with `WithPromptInlineResourceMaxBytes`; zero
disables inline file resources.

Malformed advertised media and other unsupported content part types return an
error. A prompt that has no sendable content after unsupported media or files
are dropped also returns an error.

Agent message chunks preserve text. Image and audio blocks become framework
image and audio content parts; embedded text or binary resources become file
content parts. Invalid payloads fail the prompt instead of being dropped.

ACP tool calls are streamed as partial assistant tool-call events while active.
When a tool call reaches `completed` or `failed`, the adapter emits a complete
assistant tool-call event and a standard tool-result event. This makes tool IDs,
arguments, status, raw output, and textual content available in framework
Session history.

Known ACP updates without a dedicated framework mapping, such as available
commands, current mode, session info, usage, user message chunks, and unstable
plan updates, are emitted as partial extension events under
`trpc_agent.acp.session_update`. The payload contains the update kind and raw ACP
update object.

Final prompt events map ACP stop reasons without losing information:

| ACP stop reason | Framework `FinishReason` |
| --- | --- |
| `end_turn` | `stop` |
| `max_tokens` | `length` |
| `max_turn_requests` | `max_turn_requests` |
| `refusal` | `refusal` |
| `cancelled` | `cancelled` |
| empty | `nil` |
| unknown non-empty | Original ACP value |

## Authentication

Use `WithAuthMethodSelector` or `WithAuthMethodSelectorFunc` to choose an
advertised Agent Auth method when `session/new`, `session/load`, or
`session/resume` reports that authentication is required.

Authentication is process-scoped: one ACP process has one authentication state
shared by every session it hosts. The selector receives only the agent's
advertised methods and must return the same authentication choice regardless of
which session operation triggered authentication.

```go
ag, err := acpagent.New(
	"my-acp-agent",
	acpagent.WithCommand("my-agent"),
	acpagent.WithArgs("--acp"),
	acpagent.WithWorkDir("/absolute/path/to/workspace"),
	acpagent.WithAuthMethodSelectorFunc(
		func(_ context.Context, challenge acpagent.AuthChallenge) (acpagent.AuthSelection, error) {
			for _, method := range challenge.Methods {
				if method.Type == acpagent.AuthMethodTypeAgent {
					return acpagent.AuthSelection{MethodID: method.ID}, nil
				}
			}
			return acpagent.AuthSelection{}, errors.New("no Agent Auth method")
		},
	),
)
```

Provider-specific parameters such as API keys can be passed through
`AuthSelection.Meta`. These values are process-scoped and must not depend on a
framework session or invocation.

Terminal authentication is application-owned. Implement `TerminalAuthHandler`
and pass it with `WithTerminalAuthHandler` to support methods that require an
interactive terminal or application-owned UI. A non-nil handler makes the
adapter advertise `auth.terminal`; a nil handler leaves the capability disabled.
The handler receives the configured command, base and method arguments, merged
environment, working directory, and method metadata. Return nil only after login
succeeds; the adapter then retries the interrupted session operation.
Arguments and environment overrides can be advertised by the ACP peer. The
handler must validate them and obtain user approval before applying values that
affect executable lookup, runtime loading, or TLS trust.

A nil selector leaves an auth-required challenge available to the caller as
`AuthRequiredError`.

The adapter retries session acquisition after successful authentication. It
does not retry `session/prompt` after an auth-required error.

Each shared session acquisition is bounded by `WithSessionAcquireTimeout`,
which defaults to five minutes. The timeout covers `session/new`,
`session/load`, `session/resume`, and any authentication required by that
acquisition. It does not change how long an individual caller waits: each
caller remains bounded by its own context. After a timed-out acquisition ends,
a later caller can start a fresh attempt. Increase the timeout when interactive
terminal authentication may legitimately take longer.

## Tool permissions

When the external agent requests permission to run a tool, the request is
checked against the current invocation's `agent.RunOptions.ToolPermissionPolicy`.
The policy is a run option, not an `acpagent` constructor option.
Permission callbacks receive the invocation context, including its values and
deadlines, and are also canceled when the inbound ACP permission request ends.

Without a policy, the adapter fails closed. It selects `reject_once` when the
agent offers that option and cancels the request otherwise.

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

Production policies should inspect the current user, tool metadata, arguments,
and application authorization rules. An allow-all policy is appropriate only
for demos and controlled environments.

## Metadata

`WithMetaProvider` or `WithMetaProviderFunc` attaches business-defined ACP
`_meta` fields to outbound messages. The provider receives the operation,
target, framework Session key, invocation ID, and ACP Session ID when available.
For callbacks associated with an active prompt turn, the callback context
carries the invocation context and is canceled when either the invocation or
the inbound ACP request ends.

One `initialize` request invokes the provider for:

- `MetaTargetRequest`
- `MetaTargetClientCapabilities`
- `MetaTargetAuthCapabilities`

Session creation, load, resume, prompt, close, session configuration updates,
and permission responses invoke the provider for their applicable request or
response target. Authentication metadata from `AuthSelection.Meta` takes
precedence over provider metadata for top-level key conflicts.

Initialize and authenticate are process-scoped. Their `MetaRequest` and
`InboundMeta` values have no framework session key, invocation ID, or ACP session
ID. Session-scoped operations receive the identifiers applicable to that
session.

Permission responses still invoke the provider when the outcome is cancelled.
If the provider fails for a cancelled outcome, the adapter logs the failure,
omits response metadata, and preserves the cancelled outcome. Provider failures
for other permission outcomes remain request errors. If the turn is cancelled
while response metadata is being resolved, the final outcome is cancelled
regardless of the policy decision.

Provider errors must not contain credentials or other sensitive diagnostics;
errors for non-cancelled permission response metadata are returned to the ACP
peer.

`WithMetaObserver` or `WithMetaObserverFunc` observes `_meta` returned by the
agent. Observation is best effort, must not block protocol handling, and cannot
change the response. For metadata associated with an active prompt turn, the
observer context carries the invocation context and is canceled when either the
invocation or inbound ACP message ends. Keep credentials and other sensitive
metadata out of logs.

The [Codex example](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/acpclient/codex#custom-gateway-authentication-through-_meta)
shows how a self-hosted gateway advertises support through
`clientCapabilities.auth._meta` and carries authentication headers through
`authenticate._meta.gateway`.

## Extension methods

`WithExtensionMethodHandler` or `WithExtensionMethodHandlerFunc` handles ACP
extension methods whose names begin with an underscore. The handler receives
the method name and raw JSON parameters and is used for both requests and
notifications.

Return `acpagent.ErrExtensionMethodNotHandled` for unsupported methods. Without
a handler, extension requests receive `MethodNotFound` and extension
notifications are ignored.

```go
ag, err := acpagent.New(
	"my-acp-agent",
	acpagent.WithCommand("my-agent"),
	acpagent.WithArgs("--acp"),
	acpagent.WithWorkDir("/absolute/path/to/workspace"),
	acpagent.WithExtensionMethodHandlerFunc(
		func(ctx context.Context, call acpagent.ExtensionMethodCall) (any, error) {
			return nil, acpagent.ErrExtensionMethodNotHandled
		},
	),
)
```

Extension names, payload schemas, and semantics belong to the individual agent.

The [CodeBuddy example](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/acpclient/codebuddy#authentication-url-delivery)
uses the handler to receive an interactive login URL while `authenticate`
remains pending.

## Session configuration

The adapter exposes select and boolean configuration options advertised by an
active ACP Session:

- `SessionConfigSelectOptions`
- `SessionConfigBooleanOptions`
- `SetSessionConfigSelectOption`
- `SetSessionConfigBooleanOption`

Getters return cached snapshots without waiting for an active prompt. They
return `(nil, false)` when the framework Session has no ACP binding.

Setter calls wait for an active prompt to finish. They return
`ErrSessionNotActive` when the framework Session has no current ACP binding. If
the process exits, setters return `ErrSessionNotActive` until a later prompt
recovers the session.

If a setter receives a peer-confirmed Unknown Session error, the adapter retires
and removes the local ACP binding while preserving persisted session state. The
next prompt can recover the previous session or create a replacement. Other
configuration rejections keep the binding available. Cancellation or timeout
before the request is sent also keeps the binding. If cancellation or timeout
occurs after the request has been sent, the remote outcome is unknown, so the
adapter retires the local binding without closing the remote session. The next
prompt recovers the session and its complete configuration snapshot.

`config_option_update` carries a complete option collection. Notifications that
arrive while a setter is in flight can therefore add, remove, update, or reorder
options. The adapter never combines fields from different snapshots. A
successful response atomically replaces any notification processed before it;
a notification processed after the response atomically replaces the response.
Notifications received during session creation or recovery are retained and
applied when the ACP session binding is published.

## Diagnostics

`WithStderrWriter` sets the destination for the external process's standard
error. By default, stderr is forwarded line by line through the framework log. A
non-nil writer receives raw process output and replaces that default. A nil
writer disables stderr forwarding.

ACP RPC errors in framework logs include the numeric RPC code and a sanitized,
length-bounded error message. Structured `Data` is omitted because it can
contain credentials, gateway headers, and login URLs. Errors returned to callers
remain fully inspectable.

The framework does not close or flush the writer, and the writer may be called
from an internal goroutine while the process is running.

## Observability

Each `Run` participates in framework agent telemetry. When tracing is enabled,
the adapter creates an `invoke_agent <name>` span and records the input prompt,
final response, finish reason, token usage, time to first token, and terminal
error. Prompt events are observed before delivery, so a slow event consumer or
dropped partial event does not change the recorded ACP execution result.

The adapter also records invoke-agent request count, operation duration, time to
first token, and input/output token usage through the configured OpenTelemetry
meter provider. Token metrics are emitted only for usage reported by the ACP
agent. `agent.WithDisableTracing(true)` disables spans for this run but does not
disable metrics.

Synchronous prompt validation and session acquisition failures are recorded as
failed invocations in both traces and metrics.

## Constructor options

| Option | Description |
| --- | --- |
| `WithDescription` | Sets the description reported by `agent.Info`. |
| `WithCommand` | Sets the external ACP executable. Required. |
| `WithArgs` | Appends process arguments without shell expansion. |
| `WithEnv` | Appends environment entries in `KEY=VALUE` form. |
| `WithWorkDir` | Sets the required absolute working directory. |
| `WithInitializeTimeout` | Bounds process initialization; defaults to one minute. |
| `WithSessionAcquireTimeout` | Bounds one shared Session acquisition; defaults to five minutes. |
| `WithEventChannelBufferSize` | Sets the default public event channel buffer; defaults to 256. |
| `WithPromptInlineResourceMaxBytes` | Sets the raw inline file resource limit; defaults to 1 MiB, zero disables embedded files. |
| `WithAuthMethodSelector` | Chooses an advertised Agent Auth method. |
| `WithAuthMethodSelectorFunc` | Adapts a function to an Agent Auth selector. |
| `WithTerminalAuthHandler` | Enables application-owned terminal authentication; a non-nil handler advertises `auth.terminal`. |
| `WithMetaProvider` | Adds outbound ACP `_meta`. |
| `WithMetaProviderFunc` | Adapts a function to a metadata provider. |
| `WithMetaObserver` | Observes inbound ACP `_meta`. |
| `WithMetaObserverFunc` | Adapts a function to a metadata observer. |
| `WithStderrWriter` | Sets raw stderr handling. |
| `WithExtensionMethodHandler` | Handles ACP underscore-prefixed extension methods. |
| `WithExtensionMethodHandlerFunc` | Adapts a function to an extension handler. |

## Related examples

See the [ACP client examples](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/acpclient)
for runnable Claude, CodeBuddy, Codex, Cursor, DSH, Gemini, Hermes, OpenCode,
and Pi integrations. Each example README documents its installation,
authentication, launch command, limitations, and capability matrix.
