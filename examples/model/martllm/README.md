# MartLLM Example

This example demonstrates how to use the OpenAI-compatible model implementation
with [MartLLM](https://martllm.com?ref=agent:trpc-agent-go). MartLLM exposes an
OpenAI-compatible Chat Completions API, so it works with the existing
`model/openai` client by pointing the base URL at MartLLM and supplying a
MartLLM API key.

## Overview

MartLLM is an API with one key for chat models, plus image, video, music and
speech models on separate endpoints. Because the framework already drives any
OpenAI-compatible endpoint, no new provider code is required: you create an
`openai.Model` and override the base URL and API key.

- Base URL: `https://api.martllm.com/v1`
- Auth: bearer key from the `MARTLLM_API_KEY` environment variable
- Model naming: `provider/model`, e.g. `deepseek/deepseek-v4.1-flash`

## Prerequisites

- Go installed and the project dependencies available.
- A MartLLM API key. Create one at
  <https://martllm.com/signup?ref=agent:trpc-agent-go&next=/dashboard/keys>.
- Browse available models at <https://martllm.com/models?ref=agent:trpc-agent-go>,
  or list them with `curl https://api.martllm.com/v1/models` (no key needed).

## Environment Variables

| Variable          | Description                        | Default |
| ----------------- | ---------------------------------- | ------- |
| `MARTLLM_API_KEY` | API key for MartLLM (required)     | ``      |

## Command Line Arguments

| Argument    | Description              | Default Value                  |
| ----------- | ------------------------ | ------------------------------ |
| `-model`    | Name of the model to use | `deepseek/deepseek-v4.1-flash` |
| `-base-url` | MartLLM API base URL     | `https://api.martllm.com/v1`   |

## How It Works

The example creates an OpenAI-compatible model instance and explicitly sets the
base URL and API key:

```go
import (
    "os"

    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

llm := openai.New("deepseek/deepseek-v4.1-flash",
    openai.WithBaseURL("https://api.martllm.com/v1"),
    openai.WithAPIKey(os.Getenv("MARTLLM_API_KEY")),
)
```

In your own code, you can rely on the OpenAI SDK environment variables instead
of the explicit options in the snippet above. This example program itself always
reads `MARTLLM_API_KEY` and the `-base-url` flag, so it still needs
`MARTLLM_API_KEY` set:

```bash
export OPENAI_API_KEY="$MARTLLM_API_KEY"
export OPENAI_BASE_URL="https://api.martllm.com/v1"
```

## Running the Example

```bash
export MARTLLM_API_KEY="your-martllm-key"

cd examples/model/martllm
go run main.go
```

### Using a custom model:

```bash
cd examples/model/martllm
go run main.go -model deepseek/deepseek-v4-pro
```

## Example Output

The example runs two demonstrations:

1. **🔄 Non-streaming Example**: basic request/response with token usage.
2. **🌊 Streaming Example**: streaming response handling.

## Security Notes

- Never commit API keys to version control.
- Use environment variables or secure configuration management.
