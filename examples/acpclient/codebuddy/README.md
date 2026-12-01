# CodeBuddy Code ACP Example

Connects to CodeBuddy Code's native ACP server.

## Requirements

- CodeBuddy CLI installed and available as `codebuddy`. The npm package
  requires Node.js 18.20 or newer:

  ```bash
  npm install -g @tencent-ai/codebuddy-code
  ```

  Verify the installation with:

  ```bash
  codebuddy --version
  codebuddy --help
  ```

- CodeBuddy authenticated before the first prompt. Use one of these options:

  ```bash
  # API key. Set the environment for your CodeBuddy service.
  export CODEBUDDY_API_KEY='your-api-key'
  unset CODEBUDDY_INTERNET_ENVIRONMENT  # overseas
  # export CODEBUDDY_INTERNET_ENVIRONMENT=internal  # China
  # export CODEBUDDY_INTERNET_ENVIRONMENT=selfhosted  # private deployment
  ```

  Or start `codebuddy` once with the same OS user and home directory as the
  example and complete its interactive login flow.

The example inherits the environment of the process that starts it. The ACP
process therefore sees `CODEBUDDY_API_KEY` and
`CODEBUDDY_INTERNET_ENVIRONMENT` without extra configuration.

See the official [CodeBuddy ACP documentation](https://www.codebuddy.cn/docs/cli/acp)
for the CLI integration and environment-variable requirements.

## Run

```bash
cd examples/acpclient
go run ./codebuddy
```

The example runs:

```bash
codebuddy --acp
```

Use a different working directory with:

```bash
go run ./codebuddy -work-dir /path/to/project
```

## Authentication methods

The public deployment methods relevant to this example are:

| Method ID | Name | Selected by this example when |
| --- | --- | --- |
| `external` | Login with Google/Github | `CODEBUDDY_INTERNET_ENVIRONMENT` is unset or `external` |
| `internal` | Login with WeChat | `CODEBUDDY_INTERNET_ENVIRONMENT=internal` |
| `selfhosted` | Login with Enterprise Domain | `CODEBUDDY_INTERNET_ENVIRONMENT=selfhosted` or `-auth-method=selfhosted` |

This open-source example only infers authentication methods for public
CodeBuddy deployments. The agent may advertise additional deployment-specific
methods. Pass the exact advertised method ID explicitly when needed:

```bash
go run ./codebuddy -auth-method=selfhosted
```

The official documentation supports `CODEBUDDY_API_KEY` as an
environment-based credential and requires the matching region variable for
your CodeBuddy version. The example passes the inherited environment to the
CodeBuddy process. If CodeBuddy still requests ACP authentication, the selector
uses the method mapping above. Browser-based login methods need a graphical
environment unless the CLI supports another flow for the selected deployment.

`acpagent` can authenticate and retry `session/new`, `session/load`, or
`session/resume` when those operations return an auth-required challenge. It
does not retry `session/prompt` after an auth-required error, so complete
authentication before sending the first prompt.

### Authentication URL delivery

For interactive Agent Auth methods, CodeBuddy starts a URL-based login flow and
tries to open the login page with the operating system's browser launcher. This
works on many desktop environments, but it is best effort. A remote SSH
session, a VM without a desktop session, a missing `xdg-open`, or a root process
without `DISPLAY` can make the browser launch fail.

CodeBuddy keeps the `authenticate` request pending and polls for login
completion. It also sends this ACP extension notification so ACP clients can
display or open the URL themselves:

```json
{
  "jsonrpc": "2.0",
  "method": "_codebuddy.ai/authUrl",
  "params": {
    "authUrl": "https://example.com/login?...",
    "provider": "external"
  }
}
```

The notification has no JSON-RPC request ID. `provider` is a CodeBuddy
implementation label and is not the selected authentication method ID. With
CodeBuddy `2.171.0`, this notification was observed for `internal`, `external`,
and `selfhosted` Agent Auth methods. The URL host follows the configured
deployment.

The public [ACP documentation](https://www.codebuddy.cn/docs/cli/acp) describes
the user information returned by a completed `authenticate` request, but does
not document this URL extension. CodeBuddy's official SDK documents the
equivalent behavior as the
[`onAuthUrl` callback](https://www.codebuddy.cn/docs/cli/sdk-typescript#unstable-v2-authenticate),
which is used to open a browser or display the login link.

The standard example intentionally leaves extension handling to the
application. URL delivery is mainly required when CodeBuddy cannot open a
browser itself, and different applications may prefer pre-login or API-key
authentication instead.

In a headless environment, use one of these options:

1. Add an authentication URL handler to your copy of this example or
   application, run it, copy the printed URL to a browser that can access the
   CodeBuddy endpoint, and keep the example running until authentication
   completes and `session/new` is retried:

   ```go
   func handleExtensionMethod(
       _ context.Context,
       call acpagent.ExtensionMethodCall,
   ) (any, error) {
       if call.Method != "_codebuddy.ai/authUrl" {
           return nil, acpagent.ErrExtensionMethodNotHandled
       }
       var notification struct {
           AuthURL string `json:"authUrl"`
       }
       if err := json.Unmarshal(call.Params, &notification); err != nil {
           return nil, err
       }
       if notification.AuthURL == "" {
           return nil, errors.New("CodeBuddy auth URL is empty")
       }
       fmt.Fprintf(os.Stderr, "\nCodeBuddy login URL:\n%s\n",
           notification.AuthURL)
       return nil, nil
   }

   acpAgent, err := acpagent.New(
       "codebuddy-acp",
       acpagent.WithExtensionMethodHandlerFunc(handleExtensionMethod),
       // Other options...
   )
   ```

   Returning `nil, nil` does not finish authentication. The original
   `authenticate` request remains pending while CodeBuddy polls for login
   completion. Return `acpagent.ErrExtensionMethodNotHandled` for extension
   methods that the application does not support.

2. Complete login before starting the ACP example. Use the same OS user, home
   directory, and `CODEBUDDY_CONFIG_DIR` as the ACP process:

   ```bash
   unset CODEBUDDY_API_KEY CODEBUDDY_AUTH_TOKEN
   codebuddy
   # Run /login, complete the browser flow, then run /exit.
   ```

3. Use an API key instead of interactive Agent Auth:

   ```bash
   export CODEBUDDY_API_KEY='your-api-key'
   export CODEBUDDY_INTERNET_ENVIRONMENT=internal
   ```

Do not share or commit a complete login URL. Its `state` parameter is
authentication-sensitive.

## Flags

| Flag | Description | Default |
| --- | --- | --- |
| `-work-dir` | ACP working directory; resolved to an absolute path before launch | `.` |
| `-user-id` | Framework user ID | `demo-user` |
| `-session-id` | Framework session ID | generated UUID |
| `-idle-timeout` | Recycle the shared ACP process after this idle duration; zero disables recycling | `0` (disabled) |
| `-arg` | Additional argument passed to `codebuddy --acp`; may be repeated | none |
| `-auth-method` | ACP Agent Auth method ID; empty infers it from `CODEBUDDY_INTERNET_ENVIRONMENT` | empty |

Unlike the generic ACP client example, this dedicated example disables idle
process recycling by default. Set a positive duration to enable it.

## ACP agent capability matrix

Verified against CodeBuddy `2.171.0` and a local ACP v1 `initialize` handshake
on 2026-12-01. ✓ means advertised by the agent; ✗ means unsupported or not
advertised. Session operations below the authentication boundary could not be
exercised on the verification host because the CLI returned
`Authentication required`.

| Area | ACP capability / method | Supported | Notes |
| --- | --- | --- | --- |
| Initialization | `initialize` | ✓ | Protocol v1; returns `agentCapabilities` and Agent Auth methods. |
| Transport | newline-delimited JSON-RPC over stdio | ✓ | One process serves ACP sessions; the client reserves stdout for protocol messages. |
| Baseline session | `session/new` | ✓ | Requires an absolute `cwd`. Returns a `-32000 Authentication required` error while logged out. |
| Baseline session | `session/prompt` | ✓ | ACP baseline; this example sends text prompts. |
| Baseline session | `session/cancel` | ✓ | ACP baseline cancellation. |
| Baseline session | `session/update` | ✓ | Streams messages, tool calls, plans, commands, and configuration changes. The shared example output surfaces messages and tool calls. |
| `agentCapabilities` | `loadSession` / `session/load` | ✓ | `true`; `acpagent` uses it to recover a saved session after process recycling when `session/resume` is unavailable. |
| `agentCapabilities.promptCapabilities` | `image` | ✓ | `true`; `acpagent` rejects image content parts instead of sending them. |
| `agentCapabilities.promptCapabilities` | `embeddedContext` | ✓ | `true`; `acpagent` sends file parts as resource links rather than embedded resources. |
| `agentCapabilities.promptCapabilities` | `audio` | ✗ | Not advertised. |
| `agentCapabilities.mcpCapabilities` | `http` | ✓ | `true`; streamable HTTP MCP servers are supported by CodeBuddy. |
| `agentCapabilities.mcpCapabilities` | `sse` | ✓ | `true`; SSE MCP servers are supported by CodeBuddy. |
| `agentCapabilities.mcpCapabilities` | `acp` | ✗ | Not advertised; MCP over the existing ACP connection is unsupported. |
| `agentCapabilities.sessionCapabilities` | `close` / `session/close` | ✗ | Not advertised; this example therefore does not add a `/close-session` command. |
| `agentCapabilities.sessionCapabilities` | `resume` / `session/resume` | ✗ | Not advertised. |
| Agent method | `authenticate` | ✓ | All methods observed in `initialize` use Agent Auth. |
| Agent extension | `_codebuddy.ai/authUrl` notification | ✓ | Sends the interactive login URL while `authenticate` is pending. The standard example does not install a handler; headless applications can use `WithExtensionMethodHandlerFunc`. |
| Client callback | `session/request_permission` | ✓ | Used for tool approvals. This example sets no tool permission policy, so `acpagent` rejects permission requests. |
| Agent extension | `delegateToolsSupport` | ✓ | Advertised in `initialize`; not consumed by the current `acpagent` integration. |
| Agent extension | `multitaskSupport` | ✓ | Advertised in `initialize`; available through CodeBuddy's session config extensions. |
| Agent extension | `metaPromptSupport` | ✓ | Advertised in `initialize`; not exposed by this example. |
| Client capability | `fs/*`, `terminal/*` | ✗ | Not advertised by `acpagent`; CodeBuddy accesses files and commands through its local process. |
