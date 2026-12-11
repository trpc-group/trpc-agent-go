# ACP MCP Example

This example shows how an ACP client passes session-scoped MCP servers through
`session/new`. It passes one ACP `stdio` MCP server and one ACP `http` MCP
server in the same request. The ACP server connects to both MCP servers,
injects their tools into the session, and exposes the prefixed tool names to
the model.

The example has three processes:

```text
examples/acpserver/mcp/
├── client/     # ACP client; starts HTTP MCP and launches the ACP server
├── server/     # ACP agent server; starts the stdio MCP child process
└── mcpserver/  # stdio MCP server child process with a greet tool
```

The client starts a loopback Streamable HTTP MCP server, then passes its URL and
an `Authorization` header through ACP `McpServer.Http`. The separate ACP server
process connects to that URL over HTTP and also starts the stdio MCP process.

The stdio MCP server is named `local`, and the HTTP MCP server is named
`remote`. Their `greet` tools are exposed to the model as `local_greet` and
`remote_greet`.

## Prerequisites

Configure an OpenAI-compatible model:

```bash
export OPENAI_API_KEY="<your-api-key>"
export OPENAI_BASE_URL="<your-base-url>" # Optional for compatible endpoints.
```

## Run

Run from the `examples` module:

```bash
cd examples
go run ./acpserver/mcp/client
```

The client starts `go run ./server`, creates an ACP session containing both MCP
configurations, sends a prompt that asks for both tools, prints the streamed
ACP updates, and closes the session.

The feature directory can also be used directly:

```bash
cd examples/acpserver/mcp
go run ./client
```

## Options

| Flag | Default | Description |
| --- | --- | --- |
| `-model` | `gpt-4o-mini` | Model passed to the ACP server. |
| `-prompt` | Built-in MCP prompt | Prompt sent to the ACP agent. |

## Expected Output

The output includes an initialized protocol version, a session ID, a
`local_greet` and `remote_greet` tool calls, and assistant text containing:

```text
hello from the ACP stdio MCP example
hello from the ACP HTTP MCP example
```

The stdio MCP server uses private pipes. The HTTP MCP server uses a loopback
URL and checks the configured `Authorization` header before handling MCP
requests. Replace the loopback server with an external URL when integrating a
remote MCP service.
