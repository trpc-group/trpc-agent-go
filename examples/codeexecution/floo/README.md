# Floo Sandbox Code Execution Example

This example demonstrates how to use the `FlooCodeExecutor` to run model-generated code in an isolated Floo Sandbox.

## What is Floo Sandbox Code Execution?

Floo runs isolated code-execution sandboxes through its API. `codeexecutor/floo` creates one sandbox owned by the executor instance, in a Floo app, and runs LLM-produced code blocks inside that same sandbox until `Close()` terminates it. Floo also builds and runs production web apps with an agent: hosting, Postgres, auth, scheduled jobs and storage, managed through MCP. The sandbox surface used here is the execution side of that platform. It is a good fit where you want stronger isolation than the local executor without running Docker yourself.

### Key Features

- **Hosted Isolation**: One executor-owned sandbox is reused for successive `ExecuteCode` calls and terminated on `Close()`
- **No Local Runtime**: No Docker daemon or local Python install is needed; the sandbox runs on Floo
- **Configurable Image**: Use the default Debian + Python 3.12 image, or supply your own Dockerfile text with `WithDockerfile()`
- **Multi-language Support**: Execute Python (default) and Bash code blocks
- **Connect Mode**: Attach to an existing sandbox with `WithSandboxID()`; `Close()` then leaves it running

## Prerequisites

- Go 1.23.0 or later
- A Floo API key in the `FLOO_KEY` environment variable
- Valid OpenAI API key (or a compatible endpoint) for LLM functionality
- Network access to `https://api.getfloo.com`

## Environment Variables

| Variable          | Description                                                                | Default Value               |
| ----------------- | -------------------------------------------------------------------------- | --------------------------- |
| `FLOO_KEY`        | Floo API key for the sandbox API (required)                                | ``                          |
| `FLOO_API_URL`    | Optional Floo API base URL override                                        | `https://api.getfloo.com`   |
| `FLOO_ORG_ID`     | Optional Floo org the calls act in                                         | the org Floo picks for the key |
| `OPENAI_API_KEY`  | API key for the model service (required, automatically read by OpenAI SDK) | ``                          |
| `OPENAI_BASE_URL` | Base URL for the model API endpoint (automatically read by OpenAI SDK)     | `https://api.openai.com/v1` |

## Command Line Arguments

| Argument | Description              | Default Value       |
| -------- | ------------------------ | ------------------- |
| `-model` | Name of the model to use | `deepseek-v4-flash` |

## Configuration Options

| Option                  | Description                                                    | Default Value              |
| ----------------------- | -------------------------------------------------------------- | -------------------------- |
| `WithAPIKey()`          | Floo API key                                                   | `FLOO_KEY` env var         |
| `WithAPIURL()`          | Base URL of the Floo API                                       | `https://api.getfloo.com`  |
| `WithOrgID()`           | Floo org the calls act in (`X-Floo-Org-Id` header)             | `FLOO_ORG_ID` env var      |
| `WithAppName()`         | Floo app that owns the sandbox (created when missing)          | `trpc-agent-go`            |
| `WithDockerfile()`      | Dockerfile text the sandbox image is built from                | Debian + Python 3.12 image |
| `WithSandboxTimeout()`  | Wall-clock lifetime of the sandbox                             | `300s`                     |
| `WithEnvVars()`         | Environment variables injected into the sandbox at creation    | none                       |
| `WithSandboxID()`       | Connect to an existing sandbox instead of creating one         | ``                         |
| `WithHTTPClient()`      | Override the underlying HTTP client                            | default client             |

## Usage

### Basic Usage

From the example directory:

```bash
cd examples/codeexecution/floo
export FLOO_KEY="your-floo-api-key"
export OPENAI_API_KEY="your-api-key-here"
go run main.go
```

The first run may take a while because Floo builds the sandbox image.

### Using a Custom Image

```go
executor, err := floo.New(
    floo.WithDockerfile("FROM python:3.11-slim\nRUN pip install numpy\n"),
)
```

### Connecting to an Existing Sandbox

```go
executor, err := floo.New(
    floo.WithSandboxID("sb-..."),
)
```

A connected sandbox is not owned by the executor, so `Close()` does not terminate it.

## Security Considerations

When using code execution, especially with user-provided code:

1. **Sandbox Isolation**: Use the Floo executor (or the container executor) for better security isolation than local execution
2. **API Key Scope**: `FLOO_KEY` grants sandbox access in its org; keep it in a secret store and do not log it
3. **Timeouts**: The sandbox has a wall-clock lifetime (`WithSandboxTimeout()`); size it to the task
4. **Cleanup**: Always `defer executor.Close()` so owned sandboxes are terminated promptly
