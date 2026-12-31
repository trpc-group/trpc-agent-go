# Model Module

## Overview

The Model module is the large language model abstraction layer of the tRPC-Agent-Go framework, providing a unified LLM interface design that currently supports OpenAI-compatible and Anthropic-compatible API calls. Through standardized interface design, developers can flexibly switch between different model providers, achieving seamless model integration and invocation. This module has been verified to be compatible with most OpenAI-like interfaces both inside and outside the company.

The Model module has the following core features:

- **Unified Interface Abstraction**: Provides standardized `Model` interface, shielding differences between model providers
- **Streaming Response Support**: Native support for streaming output, enabling real-time interactive experience
- **Multimodal Capabilities**: Supports text, image, audio, and other multimodal content processing
- **Complete Error Handling**: Provides dual-layer error handling mechanism, distinguishing between system errors and API errors
- **Extensible Configuration**: Supports rich custom configuration options to meet different scenario requirements

## Quick Start

### Using Model in Agent

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
    "trpc.group/trpc-go/trpc-agent-go/runner"
    "trpc.group/trpc-go/trpc-agent-go/tool"
)

func main() {
    // 1. Create model instance.
    modelInstance := openai.New("deepseek-v4-flash",
        openai.WithExtraFields(map[string]interface{}{
            "tool_choice": "auto", // Automatically select tools.
        }),
    )

    // 2. Configure generation parameters.
    genConfig := model.GenerationConfig{
        MaxTokens:   intPtr(2000),
        Temperature: floatPtr(0.7),
        Stream:      true, // Enable streaming output.
    }

    // 3. Create Agent and integrate model.
    agent := llmagent.New(
        "chat-assistant",
        llmagent.WithModel(modelInstance),
        llmagent.WithDescription("A helpful assistant"),
        llmagent.WithInstruction("You are an intelligent assistant, use tools when needed."),
        llmagent.WithGenerationConfig(genConfig),
        llmagent.WithTools([]tool.Tool{calculatorTool, timeTool}),
    )

    // 4. Create Runner and run.
    r := runner.NewRunner("app-name", agent)
    eventChan, err := r.Run(ctx, userID, sessionID, model.NewUserMessage("Hello"))
    if err != nil {
        log.Fatal(err)
    }

    // 5. Handle response events.
    for event := range eventChan {
        // Handle streaming responses, tool calls, etc.
    }
}
```

Example code is located at [examples/runner](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/runner)

### Preserving tools during call-limit finalization

Suppose an agent is limited to five tool rounds and has finalization enabled.
When the agent reaches the limit and enters finalization, it asks the model for
an answer based on the results so far. If the model still returns a tool call,
the framework rejects it.

- **Responses API** keeps the tools selected for the final request and sends
  `tool_choice: "none"` by default. No extra model option is needed. This
  also applies when only history declares tools. Without declarations in
  either place, the adapter omits `tool_choice`.
- **Chat Completions** omits tool definitions (`tools`) by default. The
  `openai.WithPreserveToolsWhenDisabled(true)` option below keeps them
  and sends `tool_choice: "none"` to help reuse the prompt cache.

Verify that your model and endpoint honor `tool_choice: "none"` before enabling
the option.

```go
m := openai.New(modelName,
    openai.WithBaseURL(baseURL),
    openai.WithAPIKey(apiKey),
    openai.WithPreserveToolsWhenDisabled(true),
)
a := llmagent.New("assistant",
    llmagent.WithModel(m),
    llmagent.WithTools(tools),
    llmagent.WithMaxToolIterations(5),
    llmagent.WithToolIterationLimitFinalization("Answer using the available results."),
)
```

The option also applies to finalization at the LLM call limit. The final request
counts toward `MaxLLMCalls`. If the endpoint returns an error, the framework
returns it to the caller.

<details>
<summary>Using a model wrapper</summary>
<p>A wrapper must forward <code>PreservesToolsWhenDisabled() bool</code> for the
framework to retain the tool definitions it passes to the model. Without
forwarding, the framework removes tool definitions and tool control fields from
its request. If the option is enabled on the inner OpenAI model, that model still
sends <code>tool_choice: "none"</code> and can send tool definitions from its own
configuration or callbacks.</p>
</details>

### Usage Methods and Platform Integration Guide

The Model module supports multiple usage methods and platform integration. The following are common usage scenarios based on Runner examples:

#### Quick Start

```bash
# Basic usage: Configure through environment variables, run directly.
cd examples/runner
export OPENAI_BASE_URL="https://api.deepseek.com/v1"
export OPENAI_API_KEY="your-api-key"
go run main.go -model deepseek-v4-flash
```

#### Platform Integration Configuration

All platform integration methods follow the same pattern, only requiring configuration of different environment variables or direct setting in code:

**Environment Variable Method** (Recommended):

```bash
export OPENAI_BASE_URL="Platform API address"
export OPENAI_API_KEY="API key"
```

**Code Method**:

```go
model := openai.New("Model name",
    openai.WithBaseURL("Platform API address"),
    openai.WithAPIKey("API key"),
)
```

#### Supported Platforms and Their Configuration

The following are configuration examples for each platform, divided into environment variable configuration and code configuration methods:

**Environment Variable Configuration**

The runner example supports specifying model names through command line parameters (-model), which is actually passing the model name when calling `openai.New()`.

```bash
# OpenAI platform.
export OPENAI_API_KEY="sk-..."
cd examples/runner
go run main.go -model gpt-4o-mini

# OpenAI API compatible.
export OPENAI_BASE_URL="https://api.deepseek.com/v1"
export OPENAI_API_KEY="your-api-key"
cd examples/runner
go run main.go -model deepseek-v4-flash
```

**Code Configuration Method**

Configuration method when directly using Model in your own code:

```go
model := openai.New("deepseek-v4-flash",
    openai.WithBaseURL("https://api.deepseek.com/v1"),
    openai.WithAPIKey("your-api-key"),
)

// Other platform configurations are similar, only need to modify model name, BaseURL and APIKey, no additional fields needed.
```

## Core Interface Design

### Model Interface

```go
// Model is the interface that all language models must implement.
type Model interface {
    // Generate content, supports streaming response.
    GenerateContent(ctx context.Context, request *Request) (<-chan *Response, error)

    // Return basic model information.
    Info() Info
}

// Model information structure.
type Info struct {
    Name string // Model name.
}

// IterModel is an optional extension of Model that reduces channel overhead for streaming.
type IterModel interface {
    Model
    GenerateContentIter(ctx context.Context, request *Request) (Seq[*Response], error)
}

// Seq is a callback-based sequence type that yields one value on demand.
type Seq[T any] func(yield func(T) bool)
```

Channel-based streaming typically requires a dedicated goroutine and incurs channel synchronization on each chunk. In high-frequency streaming, this overhead can become a measurable cost. `IterModel` is an optional iterator-style API that streams responses synchronously in the caller goroutine to reduce this overhead. 

When a model implements `IterModel`, the framework uses `GenerateContentIter`; otherwise it uses `GenerateContent`. Implementations must call `yield` sequentially and stop when it returns `false`.

### Request Structure

```go
// Request represents the request sent to the model.
type Request struct {
    // Message list, containing system instructions, user input and assistant replies.
    Messages []Message `json:"messages"`

    // Generation configuration (inlined into request).
    GenerationConfig `json:",inline"`

    // Tool list.
    Tools map[string]tool.Tool `json:"-"`
}

// GenerationConfig contains generation parameter configuration.
type GenerationConfig struct {
    // Whether to use streaming response.
    Stream bool `json:"stream"`

    // Temperature parameter (0.0-2.0).
    Temperature *float64 `json:"temperature,omitempty"`

    // Maximum generation token count.
    MaxTokens *int `json:"max_tokens,omitempty"`

    // Top-P sampling parameter.
    TopP *float64 `json:"top_p,omitempty"`

    // Stop generation markers.
    Stop []string `json:"stop,omitempty"`

    // Frequency penalty.
    FrequencyPenalty *float64 `json:"frequency_penalty,omitempty"`

    // Presence penalty.
    PresencePenalty *float64 `json:"presence_penalty,omitempty"`

    // Reasoning effort level. Accepted values depend on the provider:
    //   - OpenAI o-series: "low", "medium", "high".
    //   - Anthropic adaptive thinking: "low", "medium", "high", "max",
    //     and "xhigh" on models that support it.
    //   - DeepSeek v4 (deepseek-v4-pro / deepseek-v4-flash): "high", "max"
    //     (server maps "low"/"medium" -> "high" and "xhigh" -> "max" for
    //     backward compatibility).
    // OpenAI-compatible providers forward this field to the selected backend
    // model; use values supported by that backend.
    ReasoningEffort *string `json:"reasoning_effort,omitempty"`

    // Whether to enable thinking mode.
    // nil means no thinking-toggle field is emitted, so the provider default applies.
    ThinkingEnabled *bool `json:"thinking_enabled,omitempty"`

    // Maximum token count for thinking mode.
    ThinkingTokens *int `json:"thinking_tokens,omitempty"`
}
```

`GenerationConfig` itself is just a plain struct, and its zero value
means `Stream=false`. For `LLMAgent`, if you omit
`llmagent.WithGenerationConfig(...)`, the framework forwards that zero
value as-is, so the default behavior is non-streaming. Higher-level
wrappers can still choose different semantics by setting their own
explicit defaults.

### Response Structure

```go
// Response represents the response returned by the model.
type Response struct {
    // OpenAI compatible fields.
    ID                string   `json:"id,omitempty"`
    Object            string   `json:"object,omitempty"`
    Created           int64    `json:"created,omitempty"`
    Model             string   `json:"model,omitempty"`
    SystemFingerprint *string  `json:"system_fingerprint,omitempty"`
    Choices           []Choice `json:"choices,omitempty"`
    Usage             *Usage   `json:"usage,omitempty"`

    // Error information.
    Error *ResponseError `json:"error,omitempty"`

    // Internal fields.
    Timestamp time.Time `json:"-"`
    Done      bool      `json:"-"`
    IsPartial bool      `json:"-"`
}

// ResponseError represents API-level errors.
type ResponseError struct {
    Message string    `json:"message"`
    Type    ErrorType `json:"type"`
    Param   string    `json:"param,omitempty"`
    Code    string    `json:"code,omitempty"`
}

// Usage represents token usage information.
type Usage struct {
    PromptTokens            int                     `json:"prompt_tokens"`
    CompletionTokens        int                     `json:"completion_tokens"`
    TotalTokens             int                     `json:"total_tokens"`
    PromptTokensDetails     PromptTokensDetails     `json:"prompt_tokens_details"`
    CompletionTokensDetails CompletionTokensDetails `json:"completion_tokens_details"`
    TimingInfo              *TimingInfo             `json:"timing_info,omitempty"`
}

type PromptTokensDetails struct {
    CachedTokens        int `json:"cached_tokens"`
    CacheCreationTokens int `json:"cache_creation_tokens,omitempty"`
    CacheReadTokens     int `json:"cache_read_tokens,omitempty"`
}

type CompletionTokensDetails struct {
    ReasoningTokens int `json:"reasoning_tokens,omitempty"`
}
```

For OpenAI-compatible providers, `completion_tokens_details.reasoning_tokens` is mapped to `Usage.CompletionTokensDetails.ReasoningTokens`. The value may be `0` when the provider does not spend or report reasoning tokens; for reasoning models, set `ReasoningEffort` and/or `ThinkingEnabled` when you want to request reasoning behavior.

For Gemini, `usageMetadata.thoughtsTokenCount` maps to `Usage.CompletionTokensDetails.ReasoningTokens` in both streaming and non-streaming responses. Final streaming usage keeps the latest non-zero token counts across chunks, including cached and reasoning tokens, and preserves them when trailing chunks omit usage.

## OpenAI Model

### Model Name Parameter

When creating an OpenAI model instance using `openai.New(name string, opts ...Option)`, the first parameter is the actual model name that gets sent to the OpenAI API, as the **specific model identifier** that tells the API which language model to use.

Since the framework supports different models compatible with the OpenAI API, you can obtain the base URL, API key, and model name from various model providers:

**1. OpenAI Official**

- Base URL: `https://api.openai.com/v1`
- Model Names: `gpt-4o`, `gpt-4o-mini`, etc.

**2. DeepSeek**

- Base URL: `https://api.deepseek.com`
- Model Names: `deepseek-v4-flash`, `deepseek-v4-pro`

`deepseek-chat` and `deepseek-reasoner` are deprecated compatibility aliases;
prefer the explicit DeepSeek v4 model names for new code.

**3. Tencent Hunyuan**

- Base URL: `https://api.hunyuan.cloud.tencent.com/v1`
- Model Names: `hunyuan-2.0-thinking-20251109`, `hunyuan-2.0-instruct-20251111`, etc.

**4. Requesty**

- Base URL: `https://router.requesty.ai/v1`
- Auth: bearer key from `REQUESTY_API_KEY`
- Model Names: `provider/model`, e.g. `openai/gpt-4o-mini` (browse models at <https://app.requesty.ai/router/list>)

See the runnable example in `examples/model/requesty`.

**5. Other Providers**

- **Qwen**: Base URL `https://dashscope.aliyuncs.com/compatible-mode/v1`, Model Names: various qwen models

The OpenAI Model is used to interface with OpenAI and its compatible platforms. It supports streaming output, multimodal and advanced parameter configuration, and provides rich callback mechanisms, batch processing and retry capabilities. It also allows for flexible setting of custom HTTP headers.

### Configuration Method

#### Environment Variable Method

```bash
export OPENAI_API_KEY="your-api-key"
export OPENAI_BASE_URL="https://api.openai.com" # Optional configuration, default is this BASE URL
```

#### Code Method

```go
import "trpc.group/trpc-go/trpc-agent-go/model/openai"

m := openai.New(
    "gpt-4o",
    openai.WithAPIKey("your-api-key"),
    openai.WithBaseURL("https://api.openai.com"), // Optional configuration, default is this BASE URL
)
```

### Direct Model Usage

```go
import (
    "context"
    "fmt"

    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

func main() {
    // Create model instance.
    llm := openai.New("deepseek-v4-flash")

    // Build request.
    temperature := 0.7
    maxTokens := 1000

    request := &model.Request{
        Messages: []model.Message{
            model.NewSystemMessage("You are a professional AI assistant."),
            model.NewUserMessage("Introduce Go language's concurrency features."),
        },
        GenerationConfig: model.GenerationConfig{
            Temperature: &temperature,
            MaxTokens:   &maxTokens,
            Stream:      false,
        },
    }

    // Call model.
    ctx := context.Background()
    responseChan, err := llm.GenerateContent(ctx, request)
    if err != nil {
        fmt.Printf("System error: %v\n", err)
        return
    }

    // Handle response.
    for response := range responseChan {
        if response.Error != nil {
            fmt.Printf("API error: %s\n", response.Error.Message)
            return
        }

        if len(response.Choices) > 0 {
            fmt.Printf("Reply: %s\n", response.Choices[0].Message.Content)
        }

        if response.Done {
            break
        }
    }
}
```

For non-streaming OpenAI-compatible calls, an HTTP 200 response whose entire
JSON body is `null` is reported through `Response.Error` with
`Type: model.ErrorTypeAPIError` and `Done: true`. This applies to both
`GenerateContent` and `GenerateContentIter`; the chat response callback is not
invoked for this invalid completion. A valid completion containing
`message.content: null`, such as a tool-call response, is unaffected.

### Structured Output

When calling `model.GenerateContent` directly, use `model.NewRequest` and
`model.WithStructuredOutputJSON` to generate a JSON schema from a Go struct and
pass it to model adapters that support provider-native structured output.

```go
type StageParseResult struct {
    Stage  string `json:"stage"`
    Reason string `json:"reason"`
}

request := model.NewRequest(
    []model.Message{
        model.NewUserMessage("Classify the current user intent stage."),
    },
    model.WithStructuredOutputJSON(
        new(StageParseResult),
        true,
        "Return stage parse result as JSON.",
    ),
)

responseChan, err := llm.GenerateContent(ctx, request)
if err != nil {
    return err
}

var final string
for response := range responseChan {
    if response.Error != nil {
        return fmt.Errorf("model error: %s", response.Error.Message)
    }
    if len(response.Choices) > 0 {
        final = response.Choices[0].Message.Content
    }
}

var result StageParseResult
if err := json.Unmarshal([]byte(final), &result); err != nil {
    return err
}
```

`WithStructuredOutputJSON` only configures the model request. Direct `model`
callers still receive normal `model.Response` values and should unmarshal the
final JSON content themselves. If you already have a hand-written schema, set
`request.StructuredOutput` directly.

### Streaming Output

```go
// Streaming request configuration.
request := &model.Request{
    Messages: []model.Message{
        model.NewSystemMessage("You are a creative story teller."),
        model.NewUserMessage("Write a short story about a robot learning to paint."),
    },
    GenerationConfig: model.GenerationConfig{
        Stream: true,  // Enable streaming output.
    },
}

// Handle streaming response.
responseChan, err := llm.GenerateContent(ctx, request)
if err != nil {
    return err
}

for response := range responseChan {
    if response.Error != nil {
        fmt.Printf("Error: %s", response.Error.Message)
        return
    }

    if len(response.Choices) > 0 && response.Choices[0].Delta.Content != "" {
        fmt.Print(response.Choices[0].Delta.Content)
    }

    if response.Done {
        break
    }
}
```

### Advanced Parameter Configuration

```go
// Use advanced generation parameters.
temperature := 0.3
maxTokens := 2000
topP := 0.9
presencePenalty := 0.2
frequencyPenalty := 0.5
reasoningEffort := "high"

request := &model.Request{
    Messages: []model.Message{
        model.NewSystemMessage("You are a professional technical documentation writer."),
        model.NewUserMessage("Explain the advantages and disadvantages of microservice architecture."),
    },
    GenerationConfig: model.GenerationConfig{
        Temperature:      &temperature,
        MaxTokens:        &maxTokens,
        TopP:             &topP,
        PresencePenalty:  &presencePenalty,
        FrequencyPenalty: &frequencyPenalty,
        ReasoningEffort:  &reasoningEffort,
        Stream:           true,
    },
}
```

### Multimodal Content

```go
// Read image file.
imageData, _ := os.ReadFile("image.jpg")

// Create multimodal message.
request := &model.Request{
    Messages: []model.Message{
        model.NewSystemMessage("You are an image analysis expert."),
        {
            Role: model.RoleUser,
            ContentParts: []model.ContentPart{
                {
                    Type: model.ContentTypeText,
                    Text: stringPtr("What's in this image?"),
                },
                {
                    Type: model.ContentTypeImage,
                    Image: &model.Image{
                        Data:   imageData,
                        Format: "jpeg",
                    },
                },
            },
        },
    },
}
```

### Advanced Features

#### 1. Callback Functions

```go
// Set pre-request callback function.
model := openai.New("deepseek-v4-flash",
    openai.WithChatRequestCallback(func(ctx context.Context, req *openai.ChatCompletionNewParams) {
        // Called before request is sent.
        log.Printf("Sending request: model=%s, message count=%d", req.Model, len(req.Messages))
    }),

    // Set response callback function (non-streaming).
    openai.WithChatResponseCallback(func(ctx context.Context,
        req *openai.ChatCompletionNewParams,
        resp *openai.ChatCompletion) {
        // Called when complete response is received.
        log.Printf("Received response: ID=%s, tokens used=%d",
            resp.ID, resp.Usage.TotalTokens)
    }),

    // Set streaming response callback function.
    openai.WithChatChunkCallback(func(ctx context.Context,
        req *openai.ChatCompletionNewParams,
        chunk *openai.ChatCompletionChunk) {
        // Called when each streaming response chunk is received.
        log.Printf("Received streaming chunk: ID=%s", chunk.ID)
    }),

    // Set streaming completion callback function.
    openai.WithChatStreamCompleteCallback(func(ctx context.Context,
        req *openai.ChatCompletionNewParams,
        acc *openai.ChatCompletionAccumulator,
        streamErr error) {
        // Called when streaming is completely finished (success or error).
        if streamErr != nil {
            log.Printf("Streaming failed: %v", streamErr)
        } else {
            log.Printf("Streaming completed: reason=%s",
                acc.Choices[0].FinishReason)
        }
    }),
)
```

For non-streaming `WithChatResponseCallback`, changing prompt or cache token
counts leaves `Usage.PromptCacheAccounting` unspecified, so telemetry uses its
legacy normalization instead of assuming the original provider convention.
Read-only callbacks and changes only to completion tokens, total tokens, or
response content preserve the provider's accounting. This applies to both
`GenerateContent` and `GenerateContentIter`. To declare a specific convention
after rewriting usage, set `PromptCacheAccounting` in a model `AfterModel`
callback, which receives the framework's `model.Response`.

##### Streaming Tool-Call Index Compatibility

The OpenAI-compatible adapter normalizes negative `tool_calls[].index` values
before accumulation, without upgrading the SDK. A single tool call with index
`-1` uses zero, following the newer OpenAI Go SDK's fallback. For mixed or
conflicting indices, the adapter assigns separate non-negative indices and
retains provider-to-accumulator mappings for subsequent chunks. This keeps
continuation chunks that omit IDs attached to the correct tool call, even when
a valid index arrives after a negative one. Mappings are scoped to each choice.
Valid indices are preserved when they do not conflict with an assigned index.
Calls displaced by a negative-index call retain that distinction through later
collisions, so subsequent declarations at distinct provider indices stay separate.
A known ID can introduce an alias at a different index. If a new ID later
declares a call at that alias, the new call takes over the alias. The original
call keeps its assigned index and can still continue by ID.
At an alias, a function-name delta without an ID uses the original explicit-index
fallback. This keeps names that arrive before their IDs out of the alias owner's
call; later IDs and argument chunks follow the new mapping. Argument-only deltas
can still follow an alias until another call claims it.
An omitted or null index does not establish a provider index mapping. After
matching a known ID, the adapter attaches such a delta to the unique compatible
call, even at a nonzero index; otherwise, it retains the zero fallback. For an
explicit index with no provider mapping, compatible metadata or argument
continuations can still use an already assigned non-negative index. This
includes delayed names and IDs and function names split across chunks.
Providers must still supply an unambiguous index or ID to distinguish
interleaved calls; a missing ID combined with a missing or shared index does not
contain enough information to recover the intended call among multiple candidates.

##### Custom Streaming Usage Aggregation

The OpenAI-compatible adapter requests streaming usage and accumulates the
provider's usage chunks by default. Most applications should keep this
behavior. Configure `WithAccumulateChunkTokenUsage` only when a compatible
provider gives usage chunks nonstandard semantics. The option only affects
streaming chunk aggregation; non-streaming usage is read directly from the
complete response.

###### How `WithAccumulateChunkTokenUsage` Processes Each Chunk

When configured, the callback runs once for each streaming chunk, in order.
Its signature is:

```go
func(current model.Usage, delta model.Usage) model.Usage
```

| Value | Meaning |
| --- | --- |
| `current` | The accumulated state before the current chunk |
| `delta` | The `Usage` value carried by the current chunk |
| return value | The complete state to use after the current chunk |

For each chunk, the OpenAI-compatible adapter first lets the upstream SDK
accumulate the chunk. When a custom callback is configured, the adapter then
reconstructs the usage state from before that chunk, maps the current chunk's
usage to `delta`, calls the callback, and replaces the SDK accumulator's usage
with the returned value. The next chunk therefore sees that returned value as
`current`, and the final model response receives the last returned value.

`delta` is the API parameter name, but it does not guarantee that the provider
sent a mathematical increment. Depending on the provider, it can be an
increment, a cumulative total, a final total, or an empty value.

The return value replaces the complete accumulated `model.Usage`. Fields
omitted from it are not copied from `current` or `delta`.

This includes `PromptCacheAccounting`: the adapter preserves the returned mode
in the next `current` value and the final response. If the callback converts
`PromptTokens` to uncached input, set `PromptCacheAccountingExclusive` on its
return value. An empty or unknown mode uses the legacy telemetry fallback;
the adapter does not overwrite it with `PromptCacheAccountingInclusive`.
Partial responses still carry the provider's original counts and accounting.

For a standard OpenAI-compatible stream, the raw content chunks contain
`usage: null`. The adapter maps that absence to a zero-value `model.Usage`
before invoking the callback. The final usage-only chunk contains the complete
totals:

```text
raw content chunk:       usage = null
callback for that chunk: delta = model.Usage{}
raw final chunk:         usage = {prompt: 100, completion: 20, total: 120, cached: 80}
callback for final chunk: delta = {prompt: 100, completion: 20, total: 120, cached: 80}
```

The default accumulator handles this shape. A custom accumulator is not needed.

###### `model.Usage` Fields

The accumulator state is a complete `model.Usage` value:

| Field | Meaning |
| --- | --- |
| `PromptTokens` | Total input tokens reported for the request. Cached input tokens are normally included in this total, not added on top of it |
| `CompletionTokens` | Total generated output tokens reported by the provider |
| `TotalTokens` | Provider-reported total, normally prompt plus completion tokens |
| `PromptTokensDetails.CachedTokens` | Prompt tokens served from an OpenAI-compatible prompt cache; normally a subset of `PromptTokens` |
| `PromptTokensDetails.CacheCreationTokens` | Prompt tokens written to cache. OpenAI-compatible adapters resolve `cache_write_tokens` → `cache_creation_tokens` → `cache_creation_input_tokens` (first positive value wins), first in `prompt_tokens_details` (`input_tokens_details` for the Responses API, whose native `cache_write_tokens` field is used first) and then in top-level `usage`; Anthropic and Bedrock map their native cache-write fields |
| `PromptTokensDetails.CacheReadTokens` | Tokens read from an explicit provider cache. OpenAI-compatible adapters read `cache_read_tokens` only from `prompt_tokens_details` (or `input_tokens_details` in Responses API), with no top-level `usage` fallback; Anthropic and Bedrock map their native cache-read fields |
| `CompletionTokensDetails.ReasoningTokens` | Reasoning tokens reported within the completion usage |
| `TimingInfo` | Optional framework timing metadata, not billable token usage |
| `TimingInfo.FirstTokenDuration` | Accumulated time from request start to the first meaningful reasoning, content, or tool-call chunk for each model call |
| `TimingInfo.ReasoningDuration` | Accumulated duration of streaming reasoning phases; it remains zero for non-streaming requests because the interval cannot be measured precisely |

These fields form a provider-agnostic structure.
`WithAccumulateChunkTokenUsage` belongs to the OpenAI-compatible adapter, so
its callback only receives fields that the upstream OpenAI-compatible response
and adapter mapping support. Other provider-specific fields remain zero.

The OpenAI-compatible Chat Completions adapter reads extended prompt cache
counts with distinct locations and precedence (providers that do not report
these fields leave them at `0`):

- **Cache reads**: read only from `prompt_tokens_details.cache_read_tokens`
  into `PromptTokensDetails.CacheReadTokens` (top-level `usage.cache_read_tokens`
  is not supported); standard `prompt_tokens_details.cached_tokens` continues
  to map to `PromptTokensDetails.CachedTokens`.
- **Cache writes**: resolved in the order `cache_write_tokens` →
  `cache_creation_tokens` → `cache_creation_input_tokens`, taking the first
  positive integer into `PromptTokensDetails.CacheCreationTokens`. Aliases
  reported together are never summed (for example, `cache_write_tokens=256`
  with `cache_creation_tokens=128` yields `256`), and a zero-valued placeholder
  does not hide a later alias. `prompt_tokens_details` is checked first; the
  same order is then applied to top-level `usage` only when no detail field is
  positive. The Responses API adapter uses the same order after its native
  `input_tokens_details.cache_write_tokens` field.

In streaming responses both counts accumulate across chunks, matching the
default accumulation of prompt, completion, and total tokens. When a
`WithAccumulateChunkTokenUsage` callback is configured, its return value
determines the final cache counts, so providers that report cumulative
snapshots can keep the latest one.

Usage-only chunks after a finish marker still contribute token counts while
preserving the latest non-empty `finish_reason` for each choice in the
accumulated response.

`TimingInfo` contains `FirstTokenDuration` and `ReasoningDuration`. The
framework attaches this timing metadata outside the OpenAI chunk-usage
accumulator, so custom token accumulation normally does not need to create or
merge it.

Token accounting details remain provider-defined. For example, do not add
`CachedTokens` to `PromptTokens`, and do not recompute `TotalTokens` unless the
provider contract requires it.

###### Choose the Strategy that Matches the Provider

Start with the provider's response format:

| Provider response format | Can direct summation count tokens more than once? | Recommended configuration |
| --- | --- | --- |
| A final usage-only chunk contains the complete totals | No; earlier chunks have no usage | Use the default accumulator |
| Each usage chunk contains an independent increment | No | Use the default accumulator |
| Usage chunks contain cumulative snapshots or repeat fields already reported | Yes | Use a latest-nonzero custom accumulator |

For cumulative snapshots or repeated fields, keep the most recent nonzero
usage value. Empty chunks must preserve `current`; otherwise an empty chunk
after the last usage update can clear the result.

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

func latestNonZeroUsage(current, delta model.Usage) model.Usage {
    if delta.PromptTokens == 0 &&
        delta.CompletionTokens == 0 &&
        delta.TotalTokens == 0 &&
        delta.PromptTokensDetails.CachedTokens == 0 &&
        delta.PromptTokensDetails.CacheCreationTokens == 0 &&
        delta.PromptTokensDetails.CacheReadTokens == 0 &&
        delta.CompletionTokensDetails.ReasoningTokens == 0 {
        return current
    }
    return delta
}

llm := openai.New("your-model",
    openai.WithAccumulateChunkTokenUsage(latestNonZeroUsage),
)
```

Returning the complete `delta` preserves nested details such as
`CachedTokens` and `ReasoningTokens`. Define "empty" from every field that the
provider can report.

Before choosing a custom strategy, inspect the provider's raw chunks across a
complete stream. In particular, check whether usage is incremental or
cumulative and whether a final usage-only chunk is present.

##### Dynamically Modifying Request Body via Callback

`WithChatRequestCallback` receives a `*openai.ChatCompletionNewParams` pointer,
allowing you to dynamically add or modify fields in the HTTP request body
before each request is sent. Use `SetExtraFields` on the params to inject
custom JSON fields:

```go
import (
    "context"

    openai "github.com/openai/openai-go"
    oaimodel "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

model := oaimodel.New("deepseek-v4-flash",
    oaimodel.WithChatRequestCallback(func(ctx context.Context, req *openai.ChatCompletionNewParams) {
        // Dynamically set extra fields based on runtime context.
        userID, _ := ctx.Value("user_id").(string)
        req.SetExtraFields(map[string]any{
            "user":            userID,
            "custom_metadata": map[string]string{"session_id": "abc"},
        })
    }),
)
```

**Difference between request-body customization approaches**:

| Aspect | `WithExtraFields` | `agent.WithModelRequestExtraFields` | `SetExtraFields` in `WithChatRequestCallback` |
| --- | --- | --- | --- |
| Timing | Set once at model creation | Set on one `runner.Run(...)` call | Called before every model request |
| Dynamism | Static values only | Dynamic values known at run time | Dynamic values based on `ctx` or runtime state |
| Mechanism | Injected via `openaiopt.WithJSONSet` (RequestOption layer) | Copied into `model.Request.ExtraFields`, then injected by supported adapters | Set on the `ChatCompletionNewParams` struct (serialization layer) |
| Same key conflict | Overwritten by request-level extra fields | Takes precedence over model-level extra fields | Overwritten by RequestOption-layer extra fields if the same key exists |

When multiple approaches use **different keys**, all fields appear in the final
JSON body without conflict. When they set the **same key**, request-level extra
fields passed with `agent.WithModelRequestExtraFields` take precedence in
OpenAI-compatible adapters.

##### Request-scoped extra fields from Runner

Use `agent.WithModelRequestExtraFields` when a provider-specific top-level
request body field should vary per `runner.Run(...)` call, for example
`prompt_cache_key` on OpenAI-compatible endpoints:

```go
import (
    "context"

    "trpc.group/trpc-go/trpc-agent-go/agent"
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/runner"
)

func runOnce(ctx context.Context, r runner.Runner, cacheKey string) error {
    events, err := r.Run(
        ctx,
        "user-001",
        "session-001",
        model.NewUserMessage("Hello"),
        agent.WithModelRequestExtraFields(map[string]any{
            "prompt_cache_key": cacheKey,
        }),
    )
    if err != nil {
        return err
    }
    for range events {
    }
    return nil
}
```

When a provider requires both a request body cache key and a routing header
for the same conversation, combine this with request-scoped headers:

```go
events, err := r.Run(
    ctx,
    "user-001",
    "session-001",
    model.NewUserMessage("Hello"),
    agent.WithModelRequestExtraFields(map[string]any{
        "prompt_cache_key": cacheKey,
    }),
    agent.WithModelRequestHeaders(map[string]string{
        "X-Session-ID": "session-001",
    }),
)
```

This option applies to every model call created during that run, including
normal LLM agents, graph LLM nodes, and requests routed through failover or
hedge models. The built-in OpenAI and HuggingFace/OpenAI-compatible adapters
merge these fields into the top-level JSON request body. Other provider
adapters ignore the field unless they add an explicit provider-specific mapping.

#### 2. Model Switching

Model switching allows dynamically changing the LLM model used by an Agent at runtime. This section shows static switching for OpenAI and OpenAI-compatible model instances at the agent level and per-request level. To select a model separately for each LLM call within the same `runner.Run(...)`, use [ModelSelector](#modelselector).

##### Agent-level Switching

Agent-level switching changes the Agent's default model, affecting all subsequent requests.

###### Approach 1: Direct Model Instance

Set the model directly by passing a model instance to `SetModel`:

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

// Create Agent.
agent := llmagent.New("my-agent",
    llmagent.WithModel(openai.New("gpt-4o-mini")),
)

// Switch to another model.
agent.SetModel(openai.New("gpt-4o"))
```

**Use Cases**:

```go
// Select model based on task complexity.
if isComplexTask {
    agent.SetModel(openai.New("gpt-4o"))  // Use powerful model.
} else {
    agent.SetModel(openai.New("gpt-4o-mini"))  // Use fast model.
}
```

###### Approach 2: Switch by Name

Pre-register multiple models with `WithModels`, then switch by name using `SetModelByName`:

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

// Create multiple model instances.
strong := openai.New("gpt-4o")
fast := openai.New("gpt-4o-mini")

// Register all models when creating the Agent.
agent := llmagent.New("my-agent",
    llmagent.WithModels(map[string]model.Model{
        "smart": strong,
        "fast":  fast,
    }),
    llmagent.WithModel(fast), // Specify initial model.
    llmagent.WithInstruction("You are an intelligent assistant."),
)

// Switch models by name at runtime.
err := agent.SetModelByName("smart")
if err != nil {
    log.Fatal(err)
}

// Switch to another model.
err = agent.SetModelByName("fast")
if err != nil {
    log.Fatal(err)
}
```

**Use Cases**:

```go
// Select model based on user tier.
modelName := "fast" // Default to fast model.
if user.IsPremium() {
    modelName = "smart" // Premium users get advanced model.
}
if err := agent.SetModelByName(modelName); err != nil {
    log.Printf("Failed to switch model: %v", err)
}

// Select model based on time of day (cost optimization).
hour := time.Now().Hour()
if hour >= 22 || hour < 8 {
    // Use fast model at night.
    agent.SetModelByName("fast")
} else {
    // Use smart model during the day.
    agent.SetModelByName("smart")
}
```

##### Per-request Switching

Per-request switching allows temporarily specifying a model for a single request without affecting the Agent's default model or other requests. This is useful for scenarios where different models are needed for specific tasks.

###### Approach 1: Using WithModel Option

Use `agent.WithModel` to specify a model instance for a single request:

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

// Use a specific model for this request only.
eventChan, err := runner.Run(ctx, userID, sessionID, message,
    agent.WithModel(openai.New("gpt-4o")),
)
```

###### Approach 2: Using WithModelName Option (Recommended)

Use `agent.WithModelName` to specify a pre-registered model name for a single request:

```go
// Pre-register multiple models when creating the Agent.
agent := llmagent.New("my-agent",
    llmagent.WithModels(map[string]model.Model{
        "smart":  openai.New("gpt-4o"),
        "fast":   openai.New("gpt-4o-mini"),
        "vision": openai.New("gpt-4o"),
    }),
    llmagent.WithModel(openai.New("gpt-4o-mini")), // Default model.
)

runner := runner.NewRunner("app", agent)

// Temporarily use "smart" model for this request only.
eventChan, err := runner.Run(ctx, userID, sessionID, message,
    agent.WithModelName("smart"),
)

// Next request still uses the default model "gpt-4o-mini".
eventChan2, err := runner.Run(ctx, userID, sessionID, message2)
```

**Use Cases**:

```go
// Dynamically select model based on message complexity.
var opts []agent.RunOption
if isComplexQuery(message) {
    opts = append(opts, agent.WithModelName("smart")) // Use powerful model for complex queries.
}

eventChan, err := runner.Run(ctx, userID, sessionID, message, opts...)

// Use a specialized model for a specific task.
eventChan, err := runner.Run(ctx, userID, sessionID, visionMessage,
    agent.WithModelName("vision"),
)
```

##### Configuration Details

**WithModels Option**:

- Accepts a `map[string]model.Model` where key is the model name and value is the model instance
- If both `WithModel` and `WithModels` are set, `WithModel` specifies the initial model
- If only `WithModels` is set, the first model in the map will be used as the initial model (note: map iteration order is not guaranteed, so it's recommended to explicitly specify the initial model)
- Reserved name: `__default__` is used internally by the framework and should not be used

**SetModelByName Method**:

- Parameter: model name (string)
- Returns: error if the model name is not found
- The model must be pre-registered via `WithModels`

**Per-request Options**:

- `agent.RunOptions.Model`: Directly specify a model instance
- `agent.RunOptions.ModelName`: Specify a pre-registered model name
- `agent.RunOptions.Stream`: Override whether responses are streamed (use `agent.WithStream(...)`)
- `agent.RunOptions.Instruction`: Override instruction for this request only (use `agent.WithInstruction(...)`)
- `agent.RunOptions.GlobalInstruction`: Override global instruction (system prompt) for this request only (use `agent.WithGlobalInstruction(...)`)
- Priority: `Model` > `ModelName` > Agent default model
- If the model specified by `ModelName` is not found, it falls back to the Agent's default model

You can set streaming per request using `agent.WithStream(true)` or
`agent.WithStream(false)`.

##### Agent-level vs Per-request Comparison

| Feature          | Agent-level Switching        | Per-request Switching          |
| ---------------- | ---------------------------- | ------------------------------ |
| Scope            | All subsequent requests      | Current request only           |
| Usage            | `SetModel`/`SetModelByName`  | `RunOptions.Model`/`ModelName` |
| State Change     | Changes Agent default model  | Does not change Agent state    |
| Use Case         | Global strategy adjustment   | Specific task temporary needs  |
| Concurrency      | Affects all concurrent reqs  | Does not affect other requests |
| Typical Examples | User tier, time-based policy | Complex queries, reasoning     |

##### Agent-level Approach Comparison

| Feature          | SetModel                     | SetModelByName                            |
| ---------------- | ---------------------------- | ----------------------------------------- |
| Usage            | Pass model instance          | Pass model name                           |
| Pre-registration | Not required                 | Required via WithModels                   |
| Error Handling   | None                         | Returns error                             |
| Use Case         | Simple switching             | Complex scenarios, multi-model management |
| Code Maintenance | Need to hold model instances | Only need to remember names               |

##### Important Notes

**Agent-level Switching**:

- **Immediate Effect**: After calling `SetModel` or `SetModelByName`, the next request immediately uses the new model
- **Session Persistence**: Switching models does not clear session history
- **Independent Configuration**: Each model retains its own configuration (temperature, max tokens, etc.)
- **Concurrency Safe**: Both switching approaches are concurrency-safe

**Per-request Switching**:

- **Temporary Override**: Only affects the current request, does not change the Agent's default model
- **Higher Priority**: Per-request model settings take precedence over the Agent's default model
- **No Side Effects**: Does not affect other concurrent requests or subsequent requests
- **Flexible Combination**: Can be used in combination with agent-level switching

**Model-specific Prompts (LLMAgent)**:

- Use `llmagent.WithModelInstructions` / `llmagent.WithModelGlobalInstructions` to override prompts by `model.Info().Name` when the Agent switches models; it falls back to the Agent defaults when no mapping exists.
- For a runnable example, see [examples/model/promptmap](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/promptmap).

##### Usage Example

For a complete interactive example, see [examples/model/switch](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/switch), which demonstrates both agent-level and per-request switching approaches.

#### 3. Batch Processing (Batch API)

Batch API is an asynchronous batch processing technique for efficiently handling large volumes of requests. This feature is particularly suitable for scenarios requiring large-scale data processing, significantly reducing costs and improving processing efficiency.

##### Core Features

- **Asynchronous Processing**: Batch requests are processed asynchronously without waiting for immediate responses
- **Cost Optimization**: Typically more cost-effective than individual requests
- **Flexible Input**: Supports both inline requests and file-based input
- **Complete Management**: Provides full operations including create, retrieve, cancel, and list
- **Result Parsing**: Automatically downloads and parses batch processing results

##### Quick Start

**Creating a Batch Job**:

```go
import (
    openaisdk "github.com/openai/openai-go"
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

// Create model instance.
llm := openai.New("gpt-4o-mini")

// Prepare batch requests.
requests := []*openai.BatchRequestInput{
    {
        CustomID: "request-1",
        Method:   "POST",
        URL:      string(openaisdk.BatchNewParamsEndpointV1ChatCompletions),
        Body: openai.BatchRequest{
            Messages: []model.Message{
                model.NewSystemMessage("You are a helpful assistant."),
                model.NewUserMessage("Hello"),
            },
        },
    },
    {
        CustomID: "request-2",
        Method:   "POST",
        URL:      string(openaisdk.BatchNewParamsEndpointV1ChatCompletions),
        Body: openai.BatchRequest{
            Messages: []model.Message{
                model.NewSystemMessage("You are a helpful assistant."),
                model.NewUserMessage("Introduce Go language"),
            },
        },
    },
}

// Create batch job.
batch, err := llm.CreateBatch(ctx, requests,
    openai.WithBatchCreateCompletionWindow("24h"),
)
if err != nil {
    log.Fatal(err)
}

fmt.Printf("Batch job created: %s\n", batch.ID)
```

##### Batch Operations

**Retrieving Batch Status**:

```go
// Get batch details.
batch, err := llm.RetrieveBatch(ctx, batchID)
if err != nil {
    log.Fatal(err)
}

fmt.Printf("Status: %s\n", batch.Status)
fmt.Printf("Total requests: %d\n", batch.RequestCounts.Total)
fmt.Printf("Completed: %d\n", batch.RequestCounts.Completed)
fmt.Printf("Failed: %d\n", batch.RequestCounts.Failed)
```

**Downloading and Parsing Results**:

```go
// Download output file.
if batch.OutputFileID != "" {
    text, err := llm.DownloadFileContent(ctx, batch.OutputFileID)
    if err != nil {
        log.Fatal(err)
    }

    // Parse batch output.
    entries, err := llm.ParseBatchOutput(text)
    if err != nil {
        log.Fatal(err)
    }

    // Process each result.
    for _, entry := range entries {
        fmt.Printf("[%s] Status code: %d\n", entry.CustomID, entry.Response.StatusCode)
        if len(entry.Response.Body.Choices) > 0 {
            content := entry.Response.Body.Choices[0].Message.Content
            fmt.Printf("Content: %s\n", content)
        }
        if entry.Error != nil {
            fmt.Printf("Error: %s\n", entry.Error.Message)
        }
    }
}
```

**Canceling a Batch Job**:

```go
// Cancel an in-progress batch.
batch, err := llm.CancelBatch(ctx, batchID)
if err != nil {
    log.Fatal(err)
}

fmt.Printf("Batch job canceled: %s\n", batch.ID)
```

**Listing Batch Jobs**:

```go
// List batch jobs (with pagination support).
page, err := llm.ListBatches(ctx, "", 10)
if err != nil {
    log.Fatal(err)
}

for _, batch := range page.Data {
    fmt.Printf("ID: %s, Status: %s\n", batch.ID, batch.Status)
}
```

##### Configuration Options

**Global Configuration**:

```go
// Configure batch default parameters when creating model.
llm := openai.New("gpt-4o-mini",
    openai.WithBatchCompletionWindow("24h"),
    openai.WithBatchMetadata(map[string]string{
        "project": "my-project",
        "env":     "production",
    }),
    openai.WithBatchBaseURL("https://custom-batch-api.com"),
)
```

**Request-level Configuration**:

```go
// Override default configuration when creating batch.
batch, err := llm.CreateBatch(ctx, requests,
    openai.WithBatchCreateCompletionWindow("48h"),
    openai.WithBatchCreateMetadata(map[string]string{
        "priority": "high",
    }),
)
```

##### How It Works

Batch API execution flow:

```
1. Prepare batch requests (BatchRequestInput list)
2. Validate request format and CustomID uniqueness
3. Generate JSONL format input file
4. Upload input file to server
5. Create batch job
6. Process requests asynchronously
7. Download output file and parse results
```

Key design:

- **CustomID Uniqueness**: Each request must have a unique CustomID for matching input/output
- **JSONL Format**: Batch processing uses JSONL (JSON Lines) format for storing requests and responses
- **Asynchronous Processing**: Batch jobs execute asynchronously in the background without blocking main flow
- **Completion Window**: Configurable completion time window for batch processing (e.g., 24h)

##### Use Cases

- **Large-scale Data Processing**: Processing thousands or tens of thousands of requests
- **Offline Analysis**: Non-real-time data analysis and processing tasks
- **Cost Optimization**: Batch processing is typically more economical than individual requests
- **Scheduled Tasks**: Regularly executed batch processing jobs

##### Usage Example

For a complete interactive example, see [examples/model/batch](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/batch).

#### 4. Retry Mechanism

The retry mechanism is an automatic error recovery technique that automatically retries failed requests. This feature is provided by the underlying OpenAI SDK, with the framework passing retry parameters to the SDK through configuration options.

##### Timeouts and deadlines

Request lifecycle is bounded by two independent limits:

- The **caller context deadline** (for example, Runner max duration, or `context.WithTimeout`).
- The **OpenAI request timeout** configured by `openaiopt.WithRequestTimeout`.

The effective budget is the earlier one:

- effective_deadline = min(ctx_deadline, request_timeout)

Important notes:

- `github.com/openai/openai-go` does not hardcode timeout by default. If you observe timeout in logs, it typically comes from an upstream deadline (gateway/caller context) or from your own `WithRequestTimeout` configuration.
- If you expect long-running calls (streaming, large prompts, tools, or reasoning models), configure `WithRequestTimeout` to match your service deadline and service level objective (SLO).

##### Core Features

- **Automatic Retry**: SDK automatically handles retryable errors
- **Smart Backoff**: Follows API's `Retry-After` headers or uses exponential backoff
- **Configurable**: Supports custom maximum retry count and timeout duration
- **Zero Maintenance**: No custom retry logic needed, handled by mature SDK

##### Quick Start

**Basic Configuration**:

```go
import (
    "time"
    openaiopt "github.com/openai/openai-go/option"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

// Create model instance with retry configuration.
llm := openai.New("gpt-4o-mini",
    openai.WithOpenAIOptions(
        openaiopt.WithMaxRetries(3),
        openaiopt.WithRequestTimeout(30*time.Second),
    ),
)
```

##### Retryable Errors

The OpenAI SDK automatically retries the following errors:

- **408 Request Timeout**: Request timeout
- **409 Conflict**: Conflict error
- **429 Too Many Requests**: Rate limiting
- **500+ Server Errors**: Internal server errors (5xx)
- **Network Connection Errors**: No response or connection failure

**Note**: The SDK default maximum retry count is 2. This means the initial
request can be retried up to 2 times, for a default maximum of 3 HTTP request
attempts per call. The `n` in `openaiopt.WithMaxRetries(n)` is the retry count,
not the total request count. Set it to `0` to disable SDK automatic retries and
send only the initial request.

##### Retry Strategies

**Standard Retry**:

```go
// Standard configuration suitable for most scenarios.
llm := openai.New("gpt-4o-mini",
    openai.WithOpenAIOptions(
        openaiopt.WithMaxRetries(3),
        openaiopt.WithRequestTimeout(30*time.Second),
    ),
)
```

**Rate Limiting Optimization**:

```go
// Optimized configuration for rate limiting scenarios.
llm := openai.New("gpt-4o-mini",
    openai.WithOpenAIOptions(
        openaiopt.WithMaxRetries(5),  // More retry attempts.
        openaiopt.WithRequestTimeout(60*time.Second),  // Longer timeout.
    ),
)
```

**Fast Fail**:

```go
// For scenarios requiring quick failure.
llm := openai.New("gpt-4o-mini",
    openai.WithOpenAIOptions(
        openaiopt.WithMaxRetries(1),  // Minimal retries.
        openaiopt.WithRequestTimeout(10*time.Second),  // Short timeout.
    ),
)
```

**Disable Retry**:

```go
// For scenarios that must disable SDK automatic retries.
llm := openai.New("gpt-4o-mini",
    openai.WithOpenAIOptions(
        openaiopt.WithMaxRetries(0),  // No retries; send one request only.
        openaiopt.WithRequestTimeout(10*time.Second),
    ),
)
```

##### How It Works

Retry mechanism execution flow:

```
1. Send request to LLM API
2. If request fails and error is retryable:
   a. Check if maximum retry count is reached
   b. Calculate wait time based on Retry-After header or exponential backoff
   c. Wait and resend request
3. If request succeeds or error is not retryable, return result
```

Key design:

- **SDK-level Implementation**: Retry logic is completely handled by OpenAI SDK
- **Configuration Pass-through**: Framework passes configuration via `WithOpenAIOptions`
- **Smart Backoff**: Prioritizes using `Retry-After` header returned by API
- **Transparent Handling**: Transparent to application layer, no additional code needed

##### Use Cases

- **Production Environment**: Improve service reliability and fault tolerance
- **Rate Limiting**: Automatically handle 429 errors
- **Network Instability**: Handle temporary network failures
- **Server Errors**: Handle temporary server-side issues

##### Important Notes

- **No Framework Retry**: Framework itself does not implement retry logic
- **Client-level Retry**: All retry is handled by OpenAI client
- **Configuration Pass-through**: Use `WithOpenAIOptions` to configure retry behavior
- **Disable Retry**: Set `openaiopt.WithMaxRetries(0)` to disable SDK automatic retries
- **Automatic Handling**: Rate limiting (429) is automatically handled without additional code

##### Usage Example

For a complete interactive example, see [examples/model/retry](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/retry).

#### 5. Custom HTTP Headers

In some enterprise or proxy scenarios, the model provider requires
additional HTTP headers (for example, organization ID, tenant routing,
or custom authentication). The Model module supports setting headers in
several reliable ways.

Recommended order:

- Global header via `openai.WithHeaders` (simplest for static headers)
- Request-scoped header via `agent.WithModelRequestHeaders` (for
  `runner.Run(...)` calls whose headers vary by user, session, or tenant)
- Global header via OpenAI RequestOption (flexible, middleware-friendly)
- Custom `http.RoundTripper` (advanced, cross-cutting)

All methods affect streaming too because the same client is used for
`New` and `NewStreaming` calls.

##### 1. Using openai.WithHeaders for headers

```go
import "trpc.group/trpc-go/trpc-agent-go/model/openai"

llm := openai.New("deepseek-v4-flash",
    openai.WithHeaders(map[string]string{
        "X-Custom-Header": "custom-value",
        "X-Request-ID":    "req-123",
    }),
)
```

##### 2. Request-scoped headers from Runner

Use `agent.WithModelRequestHeaders` when a header should vary per
`runner.Run(...)` call, for example `X-Session-ID` on providers that route
a conversation to the same inference instance. The OpenAI adapter merges
these headers into the HTTP request after model-level headers, so request-level
values take precedence on the same key.

```go
events, err := r.Run(
    ctx,
    "user-001",
    "session-001",
    model.NewUserMessage("Hello"),
    agent.WithModelRequestHeaders(map[string]string{
        "X-Session-ID": "session-001",
    }),
)
```

##### 3. Global headers using OpenAI RequestOption

Use `WithOpenAIOptions` with `openaiopt.WithHeader` or
`openaiopt.WithMiddleware` to inject headers for every request created
by the underlying OpenAI client.

```go
import (
    openaiopt "github.com/openai/openai-go/option"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

llm := openai.New("deepseek-v4-flash",
    // If your provider needs extra headers
    openai.WithOpenAIOptions(
        openaiopt.WithHeader("X-Custom-Header", "custom-value"),
        openaiopt.WithHeader("X-Request-ID", "req-123"),
        // You can also set User-Agent or vendor-specific headers
        openaiopt.WithHeader("User-Agent", "trpc-agent-go/1.0"),
    ),
)
```

For complex logic, middleware lets you modify headers conditionally
(for example, by URL path or context values):

```go
llm := openai.New("deepseek-v4-flash",
    openai.WithOpenAIOptions(
        openaiopt.WithMiddleware(
            func(r *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
                // Example: per-request header via context value
                if v := r.Context().Value("x-request-id"); v != nil {
                    if s, ok := v.(string); ok && s != "" {
                        r.Header.Set("X-Request-ID", s)
                    }
                }
                // Or only for chat completion endpoint
                if strings.Contains(r.URL.Path, "/chat/completions") {
                    r.Header.Set("X-Feature-Flag", "on")
                }
                return next(r)
            },
        ),
    ),
)
```

Notes for authentication variants:

- OpenAI style: keep `openai.WithAPIKey("sk-...")` which sets
  `Authorization: Bearer ...` under the hood.
- Azure/OpenAI‑compatible that use `api-key`: omit `WithAPIKey` and set
  `openaiopt.WithHeader("api-key", "<key>")` instead.

##### Logging raw HTTP request and response

You can use `openaiopt.WithMiddleware` to log the underlying HTTP request and
response. Be careful about secrets (API keys, Authorization headers) and body
consumption.

Key points:

- Reading `req.Body` or `resp.Body` consumes the stream, so you must restore it.
- Do not read `resp.Body` for streaming responses (for example,
  `Content-Type: text/event-stream`); skip body logging to avoid blocking
  or breaking the stream.

```go
import (
    "bytes"
    "io"
    "net/http"
    "strings"

    openaiopt "github.com/openai/openai-go/option"
    "trpc.group/trpc-go/trpc-agent-go/log"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

const streamContentType = "text/event-stream"

llm := openai.New("deepseek-v4-flash",
    openai.WithOpenAIOptions(
        openaiopt.WithMiddleware(
            func(
                req *http.Request,
                next openaiopt.MiddlewareNext,
            ) (*http.Response, error) {
                // 1. Read req.Body.
                bodyBytes, err := io.ReadAll(req.Body)
                if err != nil {
                    return nil, err
                }
                // 2. Log req.Body.
                log.DebugfContext(
                    req.Context(),
                    "Middleware req: %+v",
                    string(bodyBytes),
                )

                // 3. Restore req.Body (critical step).
                req.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))

                resp, err := next(req)
                if err != nil || resp == nil {
                    return resp, err
                }

                // 4. Skip body logging for streaming responses.
                contentType := resp.Header.Get("Content-Type")
                if strings.Contains(contentType, streamContentType) {
                    return resp, nil
                }

                // 5. Read resp.Body.
                respBodyBytes, err := io.ReadAll(resp.Body)
                if err != nil {
                    return resp, err
                }
                // 6. Log resp.Body.
                log.DebugfContext(
                    req.Context(),
                    "Middleware rsp: %+v",
                    string(respBodyBytes),
                )

                // 7. Restore resp.Body (critical step).
                resp.Body = io.NopCloser(bytes.NewBuffer(respBodyBytes))
                return resp, nil
            },
        ),
    ),
)
```

##### 4. Custom http.RoundTripper (advanced)

Inject headers across all requests at the HTTP layer by wrapping the
transport. This is useful when you also need custom proxy, TLS, or
metrics logic.

```go
type headerRoundTripper struct{ base http.RoundTripper }

func (rt headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
    // Add or override headers
    req.Header.Set("X-Custom-Header", "custom-value")
    req.Header.Set("X-Trace-ID", "trace-xyz")
    return rt.base.RoundTrip(req)
}

llm := openai.New("deepseek-v4-flash",
    openai.WithHTTPClientOptions(
        openai.WithHTTPClientTransport(headerRoundTripper{base: http.DefaultTransport}),
    ),
)
```

Per-request headers

- Agent/Runner passes `ctx` through to the model call; middleware can
  read values from `req.Context()` to inject per-invocation headers.
- Chat completion per-request base URL override is not exposed; create a
  second model with a different base URL or alter `r.URL` in middleware.

#### 6. Token Counter

The Token Counter is used to estimate the token count of text content. The framework provides `SimpleTokenCounter` as the default implementation, supporting custom token counting logic to meet different scenario requirements.

##### SimpleTokenCounter

`SimpleTokenCounter` provides a very rough token estimation based on UTF-8 character count. Its features include:

**Core Features:**

- **Lightweight**: Does not depend on external tokenizers, only uses character length estimation
- **Model-agnostic**: Suitable for all OpenAI-compatible models
- **Multimodal Support**: Supports message content, reasoning content (ReasoningContent), and tool calls

**Estimation Principle:**

Uses heuristic rules: approximately `N` UTF-8 characters per token, where `N` can be configured via `WithApproxRunesPerToken`. `N` is a divisor, not a multiplier:

```text
estimatedTokens = countedUTF8Runes / N
```

Therefore, `WithApproxRunesPerToken(1.5)` means approximately `1.5` characters per token. Passing `2.0/3.0` means approximately `0.67` characters per token, which is about `1.5` tokens per character.

**Usage:**

```go
import "trpc.group/trpc-go/trpc-agent-go/model"

// Use default configuration (English scenario)
counter := model.NewSimpleTokenCounter()

// Adjust for Chinese scenarios (Chinese has higher token density)
counter := model.NewSimpleTokenCounter(
    model.WithApproxRunesPerToken(1.6),  // Approx. 1.6 chars/token
)

// Adjust for other languages or specific models
counter := model.NewSimpleTokenCounter(
    model.WithApproxRunesPerToken(3.5),  // Approx. 3.5 chars/token
)
```

**Parameter Description:**

**`WithApproxRunesPerToken(v float64)`**

- **Purpose**: Set the approximate number of characters per token
- **Type**: float64
- **Default Value**: 4.0 (approx. 4 characters per token, suitable for English scenarios)
- **Value Constraint**: Values <= 0 will be ignored, keeping the default value
- **Formula**: estimated tokens = counted UTF-8 characters / `v`; for example, `v=1.5` means approximately `1.5` characters per token

**Recommended Values for Common Languages:**

| Language/Scenario | Recommended Value | Description |
| -------------- | ------- | ---- |
| English text     | 4.0     | Default value, suitable for English words and common Latin characters |
| Chinese text     | 1.6-1.8  | Chinese characters have higher token density than English, use smaller values |
| Japanese text    | 2.0-2.5  | Japanese character token density is between Chinese and English |
| Mixed text       | 3.0      | Trade-off value for mixed Chinese/English scenarios |

**Important Notes:**

- **Empirical Values**: The recommended values above are empirical estimates. Actual token count depends on the specific model's tokenizer implementation.
- **Uncertainty**: If you're uncertain about language mix or model characteristics, keep the default value (4.0).
- **Model Differences**: Different model vendors (OpenAI, DeepSeek, Hunyuan) have different tokenizer implementations, which may require adjusting this parameter.
- **Accuracy Consideration**: `SimpleTokenCounter` only provides rough estimation. If you need accurate token counting, consider using the model provider's tokenizer API (e.g., OpenAI's tiktoken).

**Custom Token Counter**

If `SimpleTokenCounter`'s rough estimation doesn't meet your requirements, you can implement a custom `TokenCounter` interface:

```go
import (
    "context"
    "fmt"
    "trpc.group/trpc-go/trpc-agent-go/model"
)

type MyCustomCounter struct{}

func (c *MyCustomCounter) CountTokens(ctx context.Context, message model.Message) (int, error) {
    // Calculate tokens for message content, reasoning content, and tool calls
    total := 0

    // Process main content
    if len(message.Content) > 0 {
        total += len(message.Content)  // Example: use more accurate algorithm
    }

    // Process reasoning content
    if len(message.ReasoningContent) > 0 {
        total += len(message.ReasoningContent)
    }

    // Process multimodal content
    for _, part := range message.ContentParts {
        if part.Text != nil {
            total += len(*part.Text)
        }
    }

    // Process tool calls
    for _, toolCall := range message.ToolCalls {
        total += len(toolCall.Function.Name)
        total += len(string(toolCall.Function.Arguments))
    }

    return total, nil
}

func (c *MyCustomCounter) CountTokensRange(ctx context.Context, messages []model.Message, start, end int) (int, error) {
    if start < 0 || end > len(messages) || start >= end {
        return 0, fmt.Errorf("invalid range: start=%d, end=%d, len=%d", start, end, len(messages))
    }

    total := 0
    for i := start; i < end; i++ {
        tokens, err := c.CountTokens(ctx, messages[i])
        if err != nil {
            return 0, err
        }
        total += tokens
    }
    return total, nil
}

// Use custom counter when creating a model
llm := openai.New("deepseek-v4-flash",
    openai.WithTokenCounter(&MyCustomCounter{}),
)
```

**Using Token Counter in Summarizer**

`SimpleTokenCounter` can also be used with the `session/summary` module to control summary triggering:

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/session/summary"
)

// 1. Create a counter optimized for Chinese
counter := model.NewSimpleTokenCounter(
    model.WithApproxRunesPerToken(1.6),  // Recommended value for Chinese scenarios
)

// 2. Set the process default; explicit agent request counters take precedence
summary.SetTokenCounter(counter)

// 3. Create summarizer
summarizer := summary.NewSummarizer(
    summaryModel,
    summary.WithTokenThreshold(4000),  // Threshold in estimated tokens
)
```

`summary.SetTokenCounter(...)` configures the process default for summary checks
and summary-request estimates. It also supplies the default for model-visible
request-view estimates and pre-LLM summary triggers. An agent's explicit
`WithContextCompactionTokenCounter(...)` takes precedence for its request
estimates, including when context compaction is disabled. The process default
is read at evaluation time, so later updates affect existing agents;
`SetTokenCounter(nil)` restores the built-in `SimpleTokenCounter`. Custom
counters must support concurrent calls. Tool-result compaction and model token
tailoring keep their independent defaults; configure those paths explicitly
when the same estimates are needed.

#### 7. Token Tailoring

Token Tailoring is an intelligent message management technique designed to automatically trim messages when they exceed the model's context window limits, ensuring requests can be successfully sent to the LLM API. This feature is particularly useful for long conversation scenarios, allowing you to keep the message list within the model's token limits while preserving key context.

Token Tailoring is **disabled by default**. Explicitly set
`openai.WithEnableTokenTailoring(true)` to enable automatic message trimming
before provider requests. Setting `openai.WithMaxInputTokens(...)` or
`openai.WithContextWindow(...)` alone only configures the budget or window; it
does not enable trimming. These values remain available to other framework
consumers through `Model.InputTokenBudget` and `Model.Info` even when trimming is
disabled. Session summaries and context compaction are configured separately.

**Automatic Mode (Recommended)**:

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

// Enable token tailoring with automatic configuration
model := openai.New("deepseek-v4-flash",
    openai.WithEnableTokenTailoring(true),
)
```

**Advanced Mode**:

```go
// Custom token limit and strategy
model := openai.New("deepseek-v4-flash",
    openai.WithEnableTokenTailoring(true),               // Required: enable token tailoring
    openai.WithMaxInputTokens(10000),                    // Custom token limit
    openai.WithTokenCounter(customCounter),              // Optional: custom counter
    openai.WithTailoringStrategy(customStrategy),        // Optional: custom strategy
)
```

**Token Calculation Formula**:

The framework automatically calculates `maxInputTokens` based on the model's
context window. For OpenAI-compatible models, the automatic budget also accounts
for request-scoped output limits and tool definitions:

> **Context Window Registration**
>
> Token Tailoring and session summary `WithContextThreshold` both need a model context window. Built-in model names are resolved automatically. Token Tailoring uses a 128000-token fallback for unknown model names. For private deployments, tenant-provided models, endpoint IDs, or smaller unknown models, prefer model-instance configuration such as `openai.WithContextWindow(32768)` or the unified `provider.WithContextWindow(32768)`. For one-off runs, use `agent.WithModelContextWindow(32768)`. Use `model.RegisterModelContextWindow("my-model", 32768)` only when the name has a stable process-wide meaning. See the [Session Summary documentation](session/summary.md) for a full example.

```text
outputReserve = max(ReserveOutputTokens, request.MaxTokens, request.ThinkingTokens)
safetyMargin = contextWindow × SafetyMarginRatio
calculatedMax = contextWindow - outputReserve - ProtocolOverheadTokens - safetyMargin
ratioLimit = contextWindow × MaxInputTokensRatio
messageBudget = min(max(min(calculatedMax, ratioLimit), InputTokensFloor), calculatedMax)
maxInputTokens = max(messageBudget - estimatedToolsTokens, 0)
```

For example, "gpt-4o" (contextWindow = 128000):

```text
safetyMargin = 128000 × 0.10 = 12800 tokens
outputReserve = max(2048, request.MaxTokens, request.ThinkingTokens)
calculatedMax = 128000 - outputReserve - 512 - 12800
ratioLimit = 128000 × 1.0 = 128000 tokens
maxInputTokens = messageBudget - estimatedToolsTokens
```

If `WithMaxInputTokens` is set explicitly, the framework keeps that value as the
configured message budget and does not subtract the estimated `Tools` schema
budget from it. The explicit value is still clamped to the context-safe hard
budget after output reserves and safety margin are applied.

**Default Budget Parameters**:

The framework uses the following default values for token allocation (**it is recommended to keep the defaults**):

- **Protocol Overhead (ProtocolOverheadTokens)**: 512 tokens - reserved for request/response formatting
- **Output Reserve (ReserveOutputTokens)**: 2048 tokens - minimum reserve for output generation; OpenAI-compatible requests reserve the larger value among this setting, `GenerationConfig.MaxTokens`, and `GenerationConfig.ThinkingTokens`
- **Input Floor (InputTokensFloor)**: 1024 tokens - ensures proper model processing
- **Output Floor (OutputTokensFloor)**: deprecated and no longer used to auto-calculate output `MaxTokens`
- **Safety Margin Ratio (SafetyMarginRatio)**: 10% - buffer for token counting inaccuracies
- **Max Input Ratio (MaxInputTokensRatio)**: 100% - maximum input ratio of context window

**Tailoring Strategy**:

The framework provides a default tailoring strategy that preserves messages according to the following priorities:

1. **System Messages**: Highest priority, always preserved
2. **Latest User Message**: Ensures the current conversation turn is complete
3. **Tool Call Related Messages**: Maintains tool call context integrity
4. **Historical Messages**: Retains as much conversation history as possible based on remaining space

**Custom Tailoring Strategy**:

You can implement the `TailoringStrategy` interface to customize the trimming logic:

```go
type CustomStrategy struct{}

func (s *CustomStrategy) Tailor(
    ctx context.Context,
    messages []model.Message,
    maxTokens int,
    counter tokencounter.Counter,
) ([]model.Message, error) {
    // Implement custom tailoring logic
    // e.g., keep only the most recent N conversation rounds
    return messages, nil
}

model := openai.New("deepseek-v4-flash",
    openai.WithEnableTokenTailoring(true),
    openai.WithTailoringStrategy(&CustomStrategy{}),
)
```

**Advanced Configuration (Custom Budget Parameters)**:

If the default token allocation strategy does not meet your needs, you can customize the budget parameters using `WithTokenTailoringConfig`. **Note: It is recommended to keep the default values unless you have specific requirements.**

```go
model := openai.New("deepseek-v4-flash",
    openai.WithEnableTokenTailoring(true),
    openai.WithTokenTailoringConfig(&model.TokenTailoringConfig{
        ProtocolOverheadTokens: 1024,   // Custom protocol overhead
        ReserveOutputTokens:    4096,   // Custom output reserve
        InputTokensFloor:       2048,   // Custom input floor
        OutputTokensFloor:      512,    // Custom output floor
        SafetyMarginRatio:      0.15,   // Custom safety margin (15%)
        MaxInputTokensRatio:    0.90,   // Custom max input ratio (90%)
    }),
)
```

For Anthropic models, you can use the same configuration:

```go
model := anthropic.New("claude-sonnet-4-0",
    anthropic.WithEnableTokenTailoring(true),
    anthropic.WithTokenTailoringConfig(&model.TokenTailoringConfig{
        SafetyMarginRatio: 0.15,  // Increase safety margin to 15%
    }),
)
```

#### 7. Variant Optimization: Adapting to Platform-Specific Behaviors

The Variant mechanism is an important optimization in the Model module, used to handle platform-specific behavioral differences across OpenAI-compatible providers. By specifying different Variants, the framework can automatically adapt to API differences between platforms, including file handling and thinking-toggle serialization.

##### 7.1. Supported Variant Types

The framework currently supports the following Variants:

**1. VariantOpenAI（default）**

- Standard OpenAI API-compatible behavior
- File upload path：`/openapi/v1/files`
- File purpose:`user_data`
- File deletion Http method:：`DELETE`

**2. VariantHunyuan（hunyuan）**

- Tencent Hunyuan platform-specific adaptation
- File upload path:：`/openapi/v1/files/uploads`
- File purpose：`file-extract`
- File deletion Http Method：`POST`

**3. VariantDeepSeek**

- DeepSeek platform adaptation
- Default BaseURL：`https://api.deepseek.com`
- API Key environment variable name：`DEEPSEEK_API_KEY`
- DeepSeek-specific behavior is enabled when you explicitly set `WithVariant(openai.VariantDeepSeek)` or use the official DeepSeek API BaseURL
- Serializes `GenerationConfig.MaxTokens` as `max_tokens`, the field documented by the [DeepSeek Chat Completions API](https://api-docs.deepseek.com/api/create-chat-completion); other variants continue to use `max_completion_tokens`
- Other behaviors are consistent with standard OpenAI

**4. VariantQwen（Qwen）**

- Qwen platform adaptation
- Default BaseURL：`https://dashscope.aliyuncs.com/compatible-mode/v1`
- API Key environment variable name：`DASHSCOPE_API_KEY`
- Other behaviors are consistent with standard OpenAI

**5. VariantGLM**

- GLM OpenAI-compatible API adaptation
- Serializes the thinking toggle using GLM's `thinking` object format
- Falls back to exposing `reasoning_content` as visible content when some GLM gateways return an empty `content` field without tool calls

**6. VariantKimi**

- Kimi Open Platform adaptation
- Default BaseURL: `https://api.moonshot.ai/v1`
- API Key environment variable name: `MOONSHOT_API_KEY`
- Automatically inferred for the official `api.moonshot.ai` and `api.moonshot.cn` hosts
- Serializes the thinking toggle as `{"thinking": {"type": "enabled"}}`
- Uses `file-extract` as the default file upload purpose

**7. VariantMiniMax**

- MiniMax OpenAI-compatible API adaptation
- Default BaseURL: `https://api.minimax.io/v1`
- API Key environment variable name: `MINIMAX_API_KEY`
- Automatically inferred for the official `api.minimax.io` and `api.minimaxi.com` hosts
- Serializes the thinking toggle as `{"thinking": {"type": "adaptive"}}` when enabled and `{"thinking": {"type": "disabled"}}` when disabled
- Keeps MiniMax's native `<think>...</think>` content unchanged so interleaved thinking can be replayed across tool calls
- Uses MiniMax's `/v1/files/upload` and `/v1/files/delete` endpoints, with `video_understanding` as the default purpose

##### 7.2. Usage

**Usage Example**：

```go
import "trpc.group/trpc-go/trpc-agent-go/model/openai"

// Use the Hunyuan platform
model := openai.New("hunyuan-model",
    openai.WithBaseURL("https://your-hunyuan-api.com"),
    openai.WithAPIKey("your-api-key"),
    openai.WithVariant(openai.VariantHunyuan), // Specify the Hunyuan variant
)

// Use the DeepSeek platform
model := openai.New("deepseek-v4-flash",
    openai.WithBaseURL("https://api.deepseek.com/v1"),
    openai.WithAPIKey("your-api-key"),
    openai.WithVariant(openai.VariantDeepSeek), // Specify the DeepSeek variant
)

// Use the Kimi Open Platform
model = openai.New("kimi-k2.6",
    openai.WithVariant(openai.VariantKimi), // Reads MOONSHOT_API_KEY automatically
)

// Use the MiniMax OpenAI-compatible API
model = openai.New("MiniMax-M3",
    openai.WithVariant(openai.VariantMiniMax), // Reads MINIMAX_API_KEY automatically
)
```

##### 7.3. Behavioral Differences of Variants Examples

**Message content handling differences**：

```go
import "trpc.group/trpc-go/trpc-agent-go/model"

// For the Hunyuan platform, the file ID is placed in extraFields instead of content parts
message := model.Message{
    Role: model.RoleUser,
    ContentParts: []model.ContentPart{
        {
            Type: model.ContentTypeFile,
            File: &model.File{
                FileID: "file_123",
            },
        },
    },
}
```

**Environment variable auto-configuration**

For certain Variants, the framework supports reading configuration from environment variables automatically:

```bash
# DeepSeek
export DEEPSEEK_API_KEY="your-api-key"
# No need to call WithAPIKey explicitly; the framework reads it automatically

# Kimi
export MOONSHOT_API_KEY="your-api-key"

# MiniMax
export MINIMAX_API_KEY="your-api-key"
```

```go
import "trpc.group/trpc-go/trpc-agent-go/model"

// DeepSeek
model := openai.New("deepseek-v4-flash",
    openai.WithVariant(openai.VariantDeepSeek), // Automatically reads DEEPSEEK_API_KEY
)
```

##### 7.4. Thinking Toggles and Variants

`Variant` and `GenerationConfig.ThinkingEnabled` have different responsibilities:

- `WithVariant(...)` selects the provider protocol and determines which field and JSON shape represent the thinking toggle.
- `ThinkingEnabled` explicitly enables or disables thinking.

Setting only a `Variant` **does not emit a thinking toggle**. When `ThinkingEnabled == nil`, the framework omits the toggle and lets the provider apply its default. Even if a provider currently enables thinking by default, callers that require deterministic behavior should set `ThinkingEnabled` explicitly.

The OpenAI-compatible variants serialize `ThinkingEnabled=true` as follows:

| Variant | Request field for `ThinkingEnabled=true` |
| --- | --- |
| `VariantOpenAI` | `"thinking_enabled": true` |
| `VariantDeepSeek` | `"thinking": {"type": "enabled"}` |
| `VariantHunyuan` | `"thinking": {"type": "enabled"}` |
| `VariantGLM` | `"thinking": {"type": "enabled"}` |
| `VariantQwen` | `"enable_thinking": true` |
| `VariantKimi` | `"thinking": {"type": "enabled"}` |
| `VariantMiniMax` | `"thinking": {"type": "adaptive"}` |

For example, to deterministically enable thinking through the official DeepSeek API:

```go
thinking := true

llm := openai.New("deepseek-v4-flash",
    openai.WithBaseURL("https://api.deepseek.com"),
    openai.WithAPIKey("your-api-key"),
    openai.WithVariant(openai.VariantDeepSeek),
)

request := &model.Request{
    Messages: []model.Message{
        model.NewUserMessage("Analyze this problem."),
    },
    GenerationConfig: model.GenerationConfig{
        Stream:          true,
        ThinkingEnabled: &thinking,
    },
}
```

`ThinkingEnabled` applies only to models that expose an explicit thinking toggle; use `ReasoningEffort` instead when a model exposes only a reasoning budget. For external services that implement one of the thinking-toggle formats above, explicitly setting the matching `Variant` and `ThinkingEnabled` is usually sufficient. If a gateway uses a different field or requires additional parameters, use `openai.WithExtraFields(...)` to add or override provider-specific fields.

For Kimi models that require thinking to remain enabled, leave
`ThinkingEnabled` unset. To preserve reasoning across Kimi K2.6 conversation
turns, pass the complete provider extension explicitly:

```go
llm := openai.New(
    "kimi-k2.6",
    openai.WithVariant(openai.VariantKimi),
    openai.WithExtraFields(map[string]any{
        "thinking": map[string]string{
            "type": "enabled",
            "keep": "all",
        },
    }),
)
```

For MiniMax-M3, `ThinkingEnabled=false` sends `thinking.type=disabled`.
MiniMax M2.x models accept that value but continue thinking. The adapter leaves
`reasoning_split` unset intentionally: in MiniMax's native OpenAI format,
reasoning remains inside the assistant `content` as `<think>...</think>`, and
the framework preserves that content unchanged in tool-call history. Do not
strip the tags from assistant history before returning tool results. See the
[MiniMax OpenAI SDK documentation](https://platform.minimax.io/docs/api-reference/text-openai-api)
for the provider's multi-turn requirements.

#### 8. Streaming Tool Call Deltas: ShowToolCallDelta

By default, the OpenAI adapter suppresses raw `tool_calls` chunks in streaming
responses. Tool calls are accumulated internally and only exposed once in the
final aggregated response via `Response.Choices[0].Message.ToolCalls`. This
keeps the stream clean for typical chat UIs that only render assistant text.

In streaming and non-streaming Chat Completions, the adapter keeps each
provider-supplied tool call ID. If the ID is missing or empty, the completed
call gets a fresh ID prefixed with `auto_call_`. The adapter currently encodes
a UUID in unpadded Base32 for a total of 36 characters including the prefix.
If you use a custom gateway, check that it accepts these IDs in the message
history. Plugins may rewrite IDs before tool execution.

Earlier versions used the call position, which can repeat across turns.
Treat the final ID as opaque and return it unchanged with the tool result.

For advanced use cases (for example, when the model streams document content
inside tool arguments and you need to display it incrementally), you can turn
on raw tool call deltas with `WithShowToolCallDelta`:

```go
llm := openai.New(
    "gpt-4.1",
    openai.WithShowToolCallDelta(true), // Forward tool_call deltas.
)
```

When `WithShowToolCallDelta(true)` is enabled:

- Streaming chunks that contain `tool_calls` are no longer suppressed by the
  adapter.
- Each chunk is converted into a partial `model.Response` where:
  - `Response.IsPartial == true`
  - `Response.Choices[0].Delta.ToolCalls` contains the provider’s raw
    `tool_calls` delta mapped to `model.ToolCall`:
    - `Type` comes from the provider `type` field (for example, `"function"`).
    - `Function.Name` and `Function.Arguments` mirror the original tool name
      and JSON-encoded arguments string.
    - `ID` can be empty on a delta. A generated ID appears only on the
      completed call.
- The final aggregated response still exposes the merged tool calls in
  `Response.Choices[0].Message.ToolCalls`, so existing tool execution logic
  (for example, `FunctionCallResponseProcessor`) continues to work unchanged.

Typical integration pattern when this flag is enabled:

1. Read `Response.Choices[0].Delta.ToolCalls[*].Function.Arguments` on each
   partial response.
2. Group fragments within the response by call `Index` when present, or by
   the provider ID when available. Append the `Arguments` fragments in order.
3. Once the accumulated string forms valid JSON, unmarshal it into your
   business struct (for example, `{ "content": "..." }`) and use it for
   progressive UI rendering.

If you do not need to inspect tool arguments during streaming, keep
`WithShowToolCallDelta` disabled to avoid handling partial JSON fragments and
to preserve the default clean text-streaming behavior.

## OpenAI Responses API

Use `model/openai/sdkv3/responses` to access the OpenAI Responses API for conversations, streaming output, and function calling. Create a model with `responses.New` and pass it to `LLMAgent`.

The adapter is published from the separate
`model/openai/sdkv3` Go module and requires Go 1.25 or newer. It
currently pins OpenAI Go SDK `v3.74.0`. The `sdkv3` path identifies the SDK
generation; the adapter module follows its own `v1.x` release line. For Chat
Completions, use `openai.New` from `model/openai`.

### Environment and minimal integration

The OpenAI SDK reads `OPENAI_API_KEY` when `responses.WithAPIKey` is omitted, and `OPENAI_BASE_URL` when `responses.WithBaseURL` is omitted. The default base URL is `https://api.openai.com/v1`.

The example below creates a non-streaming chat agent and prints the assistant's reply. When using Runner, keep reading the event channel until it closes, or cancel the run context.

```go
package main

import (
    "context"
    "fmt"
    "log"

    "trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
    "trpc.group/trpc-go/trpc-agent-go/runner"
)

func main() {
    ctx := context.Background()
    userID := "demo-user"
    sessionID := "demo-session"

    llm := responses.New("gpt-5")
    assistant := llmagent.New(
        "responses-chat",
        llmagent.WithModel(llm),
        llmagent.WithDescription("A concise chat assistant."),
        llmagent.WithInstruction("Answer the user's questions clearly and concisely."),
        llmagent.WithGenerationConfig(model.GenerationConfig{Stream: false}),
    )
    r := runner.NewRunner("responses-chat-example", assistant)
    defer r.Close()

    events, err := r.Run(ctx, userID, sessionID, model.NewUserMessage("Hello"))
    if err != nil {
        log.Printf("run: %v", err)
        return
    }
    for evt := range events {
        if evt == nil || evt.Response == nil {
            continue
        }
        if evt.Error != nil {
            log.Printf("event: %s", evt.Error.Message)
            continue
        }
        if len(evt.Response.Choices) == 0 {
            continue
        }
        msg := evt.Response.Choices[0].Message
        if msg.Role == model.RoleAssistant && msg.Content != "" {
            fmt.Println(msg.Content)
        }
    }
}
```

Runner creates an in-memory session when none is supplied and closes that session in `Close`. The examples pass an explicit in-memory session with the same process lifetime. Local tools are wired in [`examples/openairesponses/tools/main.go`](https://github.com/trpc-group/trpc-agent-go/blob/main/examples/openairesponses/tools/main.go).

[`examples/openairesponses`](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/openairesponses) is its own Go 1.25 module. `-model` defaults to `gpt-5`, and `-streaming` defaults to `true`.

```bash
cd examples/openairesponses
export OPENAI_API_KEY="your-api-key"
# Optional. The SDK reads OPENAI_BASE_URL when it is set.
# export OPENAI_BASE_URL="https://api.openai.com/v1"

go run ./chat
go run ./chat -streaming=false
go run ./tools
go run ./tools -streaming=false
```

Type `/exit` to quit. In `tools`, use two turns in the same process, such as `Calculate 123 * 456.` and then `Add 789 to that result.` The session retains the first result for the second turn and is discarded when the process exits. The example README shows an illustrative transcript.

### Audio input and video understanding

Use `msg.AddAudioData(wavBytes, "wav")` or `msg.AddAudioFilePath(path)`
for WAV or MP3. A function can return `model.ToolResultContent` by value
with a `ContentTypeAudio` part. Both paths send `input_audio`.
Function audio stays in the original `function_call_output`.

For tools that return audio or video, omit `function.WithResultFormatter`
to preserve the media in `model.ToolResultContent`. In `LLMAgent`, a formatter
takes precedence and produces a text-only default message. To keep the
formatter, use `ToolResultMessages` to return a `model.RoleTool` message with
the media parts from `in.Result` and `ToolID` set to `in.ToolCallID`.

Use one video mode across the current message and retained history. The
model, project and endpoint need access to the video tool. Even an unread
video reference limits [model switching](#switching-models-and-resuming-tools).

| Video source | User message | Reader |
| --- | --- | --- |
| Application asset | `msg.AddVideoAssetID("render-v1")` | An application `video.Reader`, compatible with ordinary functions |
| File already uploaded to the Files API | `msg.AddVideoFileID("file-abc123")` | The provider, with no client-executed tools in that request |

```go
// reader implements responses/video.Reader for the caller's authorized assets.
llm := responses.New("gpt-6.3-astra", responses.WithClientVideoRead(reader))
msg := model.NewUserMessage("Check audio sync and give timestamps.")
msg.AddVideoAssetID("render-v1")
```

With a non-nil reader, `WithClientVideoRead` declares `video_read` in client
mode from the first model request, even before a user or tool
provides a video. This keeps the tool list stable when a video arrives.
Each read requires a matching structured `AssetID` in the request and
authorization by the reader. A `FileID` selects hosted reads instead.

Pass `llm` to `LLMAgent` and call `Runner.Run` once. The model requests
metadata or intervals as needed. `Reader.Metadata` returns source properties
and `Reader.Read` supplies timestamped frames and audio. Client reads use
the default `store=false`. Hosted reads require only the uploaded file ID.
The adapter leaves downloads and uploads to the application.

Choose client video for a generation and revision loop. Use a separate
session for hosted analysis. Past function calls and results can be replayed,
but client functions loaded by a retained Tool Search output may remain
active and cause the provider to reject hosted reads.

A video request must contain less than 512 MiB of inline image and audio
data URLs, including prefixes. The adapter counts inputs, tool results
and retained reads before sending. It excludes remote URLs and omitted
reads. Reduce the media or history if needed. The adapter never drops
frames automatically.

If a hosted read omits its result or returns timestamps without media,
the session keeps the answer and the original response. Follow-up requests
skip only the affected read and its result. The model can read the file again.

If `AfterModel` replaces a final text answer in `Message.ProviderData.Payload`
with a client `video_metadata_call` or `video_read_call`, also set
`args.Response.Done = false` in the callback. Editing the payload alone leaves
`Done=true`, so LLMAgent skips the reader.

If the reader returns an error, the run stops. With Runner and LLMAgent,
choose how to continue in the same session.

- **Retry the current turn.** Pass `model.Message{}` and `agent.WithResume(true)`
  before sending a new question. Saved results are reused. If reading A
  succeeds and B fails in the same batch, neither result may have been saved.
  The reader must allow repeated reads and check authorization each time.
- **Ask a new question.** With the same Responses model, LLMAgent omits
  unanswered client metadata and read calls from superseded turns only in
  the outgoing request. The session retains the original events. References
  and saved results follow the usual history policy. Even with `WithResume(true)`,
  a new question does not retry those calls. The model can request new reads.

Resume looks for a structured `AssetID` in the selected
[session summary](session/summary.md#video-references) and retained history.
A reference supplied only by `BeforeModel` is unavailable on retry because
the check runs before the callback.

Video follows the agent's existing history policy.

- With `llmagent.WithAddSessionSummary(true)` and a summary containing
  references, LLMAgent adds a reference-only user message before the retained
  history as needed. Videos already attached by the user stay in place.
  For example, the model can read `v1` from the summary and then call a tool
  to refresh its status. If the tool also returns `v1`, the reference stays
  before the read. The tool result lists `v1` in `video_ids` without adding
  another reference.
- When summary injection is off, `WithMaxHistoryRuns` limits history by
  message count. Video does not expand the window. An active read or retry
  fails if its source drops out. Allow room for references, calls and results.
- Size-based compaction keeps the `AssetID` alongside the tool-result
  placeholder. A matching `ForceCleanToolNames` policy replaces the entire result.
- On a new user turn, the outgoing history omits old video calls and results
  without a preceding reference. Text answers and unrelated tools remain.
  A saved answer can still support a caption. To check a new detail, reattach
  the clip or have a tool return its `AssetID` again. New attachments apply
  only to subsequent reads.

Client tool search still requires a matching result. Direct callers of
`GenerateContent` manage call and result pairing themselves.

Attach each `AssetID` or `FileID` only once per request, including retained
history. For example, after attaching cuts A and B, ask to shorten cut A
by name. Attach A again if its reference has left the context. Applications
can inspect `args.Request.Messages` in a `BeforeModel` callback and edit
a copy for this request based on the user's selection. The adapter preserves
user attachments as supplied. Use a new ID for a new cut.

If the model has already read `v1` from a summary during this `Runner.Run`,
queue a text-only follow-up with `runner.EnqueueUserMessage`, for example
“Check the last second of v1 again.” Attaching `v1` again suppresses the
summary reference. The only reference then follows the earlier read, so
the next request can fail before it is sent. To keep the original attachment,
use `BeforeModel` to edit only the request copy. Place the single reference
before the first read and name `v1` in the follow-up text.

Before removing or reordering attachments, use `slices.Clone` to copy
`args.Request.Messages` and each affected message's `ContentParts`.
Copying the messages alone can leave the parts shared with the session.
If you also need to change a field such as `part.Video.AssetID`, copy the
`Video` struct first because the cloned parts still share that pointer.

With `llmagent.WithLLMCallLimitFinalization` or
`llmagent.WithToolIterationLimitFinalization`, the finalization request
keeps the `video_read` declaration, references and available results.
It sets `tool_choice: "none"` to prevent new reads. In client mode, separate
requests for metadata, a segment and a final answer use three model calls.
Generating and revising the clip can require more calls. Finalization counts
toward `MaxLLMCalls`. A clip returned just before the final call may be unread.

A render tool can return a versioned reference when the asset is ready
and authorized.

```go
return model.ToolResultContent{
    {Type: model.ContentTypeVideo, Video: &model.Video{AssetID: "render-v1"}},
}, nil
```

The adapter includes `{"video_ids":["render-v1"]}` in the corresponding
function output. For video alone this is a string. When the tool also
returns text, images or audio, the adapter appends the JSON as a separate
`input_text` item. The tool can omit the ID from its status text.

Function outputs cannot contain video references. The adapter sends
the batch of results in call order followed in the same request by a
media-only user item for new references. The same model can inspect the
render. Session history retains the tool origin and call ID. Plain IDs
in text or JSON do not attach assets. Check access, retention and size
before replay because frames and audio may be stored in `ProviderData`.

See the [runnable example](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/openairesponses#audio-and-video),
[reader contract](https://github.com/trpc-group/trpc-agent-go/tree/main/model/openai/sdkv3/responses/video)
and [video history and limits](https://github.com/trpc-group/trpc-agent-go/tree/main/model/openai/sdkv3/responses#video-input).

### Images returned by tools

For a custom ReadImage tool, use `ToolResultMessages` to return one `RoleTool`
message with the original `ToolID` and image `ContentParts`. The Responses
adapter sends native `function_call_output.output` content blocks associated
with that tool call. Text-only results retain their string format,
and ordinary JSON text is not reinterpreted as image blocks. Use raw bytes with
`AddImageData` or a URL/data URL with `AddImageURL`.

See the [ReadImage example](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/openairesponses#readimage-tool)
and [tool image documentation](https://github.com/trpc-group/trpc-agent-go/tree/main/model/openai/sdkv3/responses#images-returned-by-local-tools).
The selected model and gateway must support images in function outputs.

### Callbacks and model history

The adapter fills `Message.ProviderData.Protocol` and `Model` with the native
protocol and the configured model name. To edit native output, preserve these
fields and decode, edit, and write back `Payload` using the SDK. For message
edits with the official SDK, use `ResponseOutputMessageParam` to retain the ID,
status, and phase. Unedited items can keep their original JSON.

After the complete `AfterModel` callback chain, an edited payload rebuilds the
display fields, reasoning, and `ToolCalls` before event publication, persistence,
and tool execution. Editing native function arguments therefore updates both
current execution and subsequent model history. If the payload is unchanged,
projection-only callback edits retain their existing behavior. When both are
edited, the payload takes precedence. Ordinary Chat Completions callbacks are
unchanged.

`BeforeModel` edits the current request's history copy; `BeforeTool` edits only
current execution and does not rewrite native history. Redacting display fields
alone leaves the original text in ProviderData. Keep the record when resuming an
unfinished tool round. See the [adapter README](https://github.com/trpc-group/trpc-agent-go/tree/main/model/openai/sdkv3/responses#editing-native-output)
for a complete SDK-based callback and model wrapper requirements.

### Switching models and resuming tools

Switching between Responses models replays completed native items, including
encrypted reasoning. The receiving service decides whether it can reuse them.
Set `responses.WithCrossModelReasoningPolicy(responses.CrossModelReasoningPolicyOmitEncryptedContent)` on the target to omit
only the encrypted reasoning field from other configured models on each request.
The session retains the original records. The target still receives the reasoning
item with its ID and summary. If it looks up that ID, it may return HTTP 400
when the original response used `store=false` (the adapter default).

**Video history.** To keep video context, continue with a Responses model
that supports the same video mode. When converting Responses history, the
built-in Chat Completions and Gemini adapters reject these items before
sending a request.

- A user video reference (`AssetID` or `FileID`), even if the model never read it.
- A `video_metadata_call`, a `video_read_call`, or the output of either call.
- An audio or video part in a function result, even alongside text.

The adapter leaves earlier messages intact. `Runner.Run` may have already
saved the new user message and does not roll it back if conversion fails.
Check the session before retrying to avoid duplicates. For a text-only
follow-up on another adapter, you can start a new session with a text summary.

To send video through the native Hunyuan adapter (`model/hunyuan`), provide
`Video.URL` or `Video.Data`. The adapter silently skips video parts that contain
only an `AssetID` or `FileID`. A question with such a reference reaches the
model as text alone. A user message containing only the reference keeps just
the `Role` field.

Switching to the built-in Chat Completions adapter sends the visible history,
matching tool results to calls by `call_id`. Conversion happens on the outgoing
request, so switching back can replay the native items kept in the session.
When the visible text still matches its native version, missing URL citations
are appended as plain links. Clearing a text-only reply in a callback also removes its citations from Chat.
Chat omits completed tool search calls and their outputs, while keeping ordinary
function calls and results. Chat exposes the current request's allowed tools,
including deferred registrations. A tool returned only by a previous search
does not enter the Chat directory. Switching back to Responses replays the
saved search items. A later call to an expired run-scoped tool requires a new search.

The native Gemini adapter can also continue completed Responses history. It sends
visible text, function calls, and results as Gemini content parts. It matches
parallel results by call ID and sends them in call order. Like Chat, Gemini omits
completed tool searches and exposes the current request's allowed tools.
When switching to Gemini, tool results in Responses history must contain only text.
On both fresh Gemini sessions and model switches, if the SDK would change a number in a tool result object, Gemini
wraps the original JSON text in an `output` string. A call argument that would
lose numeric precision still fails before dispatch. The root and Gemini modules
must both include support for Responses history projection.

For streaming and non-streaming calls, the Gemini adapter keeps every nonempty
function call ID supplied by the provider. If the ID is missing or empty, the
adapter encodes a UUID v4 in unpadded Base32. The generated ID is 38
characters long including the `gemini_call_` prefix. Older versions used a
counter that restarted with each process. When returning an external tool
result, use the exact ID from the call event, including for older sessions.

- **Runner with an LLMAgent.** With `agent.WithResume(true)`, the agent checks
  the producing protocol and model name before executing a pending native tool
  call. Selecting a different model at this point fails before tool execution.
- **Graph.** Resuming a checkpoint from before a tools node runs that node
  before the next LLM node selects its model. Once the results are checkpointed,
  resuming the latest checkpoint after a model error reuses those results.
  Explicitly replaying an earlier checkpoint can run the same tool again.

### Web search

Let the provider search the web with `responses.WithHostedTools(responses.WebSearch{})`.
The model can choose when to search. The provider executes it and returns the answer
and citations in the same response. You can also limit results to selected domains.

```go
llm := responses.New("gpt-5.4",
    responses.WithHostedTools(responses.WebSearch{
        Filters: &responses.WebSearchFilters{AllowedDomains: []string{"go.dev"}},
    }),
)
```

The completed message retains `web_search_call` and the answer's URL citations in
`Message.ProviderData.Payload`. The [chat example](https://github.com/trpc-group/trpc-agent-go/blob/main/examples/openairesponses/chat/main.go)
shows how to read them with `-web-search`. Web search does not produce local
`Message.ToolCalls`. Select a model without it when a user must not be offered web access.
Use a root module that recognizes `web_search_call` for both new and saved messages.

A cache-safe summary fork keeps tool definitions for prefix caching and sets
`tool_choice` to `"none"`, overriding any forced search. Standalone summaries,
retries after a context overflow and forks that drop tools to fit the budget
omit optional tools such as web search. A retained video reference requires
its matching `video_read` declaration. If the request or its history still
declares tools, the adapter sends `tool_choice: "none"`.

The [summary input budget](session/summary.md) excludes hosted tools added by the
adapter. Retained definitions can consume context even with `tool_choice: "none"`.
Use `summary.WithRequestInputTokenBudget` to leave headroom based on your model and endpoint.

### Restrict tool choice for a run

If the agent has both `lookup_invoice` and `submit_expense`, allow the model
to call only `lookup_invoice` without changing the top-level tool list.
This can help reuse a cached prompt prefix on endpoints that support
`allowed_tools`. Import `trpc.group/trpc-go/trpc-agent-go/agent` for the run option.

```go
events, err := r.Run(ctx, userID, sessionID, message,
    agent.WithModelRequestExtraFields(map[string]any{
        "tool_choice": map[string]any{
            "type": "allowed_tools",
            "mode": "auto",
            "tools": []map[string]any{{"type": "function", "name": "lookup_invoice"}},
        },
    }),
)
```

`auto` allows a direct answer. `required` forces a tool call on each model
request that carries it. To change one step, replace the entire `tool_choice`
value in a `BeforeModel` callback. Use `"none"` for a step without tool calls.
Tool definitions are still sent. Keep local permission checks in place.
See [tool choice in the adapter guide](https://github.com/trpc-group/trpc-agent-go/tree/main/model/openai/sdkv3/responses#choosing-a-subset-of-tools).

### Tool search

Tool search lets the model load tool definitions when it needs them. It is
opt-in on the Responses model and requires a model that supports
`tool_search`; the OpenAI guide lists `gpt-5.4` and later. The agent decides
which tools are deferred. Deferred tools stay registered, filtered, and
executed by the agent; only what the model sees up front changes.

```go
import "trpc.group/trpc-go/trpc-agent-go/tool/deferred"

// Hosted search: the API searches the deferred definitions in the request.
llm := responses.New("gpt-5.4", responses.WithHostedToolSearch())

agent := llmagent.New(
    "support",
    llmagent.WithModel(llm),
    llmagent.WithTools([]tool.Tool{currentTime, deferred.Tool(shippingETA)}),
    llmagent.WithToolSets([]tool.ToolSet{
        deferred.ToolSet(crm, deferred.WithFilter(tool.NewIncludeToolNamesFilter("list_orders"))),
        deferred.ToolSet(billing),
    }),
)
```

In client mode, the built-in keyword handler searches the current request's
deferred tools by model-facing name, namespace, and tool description. By
default it returns up to five matching entries.

```go
import "trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses/toolsearch"

llm := responses.New("gpt-5.4", responses.WithClientToolSearch(toolsearch.NewKeyword()))
```

For custom retrieval, pass a handler that returns `[]responses.ToolSearchEntry`.
The following handler selects billing candidates for invoice queries.

```go
import (
    "context"
    "strings"

    "trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
)

search := responses.WithClientToolSearch(
    func(_ context.Context, req *responses.ToolSearchRequest) ([]responses.ToolSearchEntry, error) {
        var entries []responses.ToolSearchEntry
        if strings.Contains(strings.ToLower(req.Query), "invoice") {
            for _, entry := range req.Candidates {
                if entry.Namespace == "billing" {
                    entries = append(entries, entry)
                }
            }
        }
        return entries, nil
    },
)
llm := responses.New("gpt-5.4", search)
// Register llm with llmagent.WithModel as above.
```

- `deferred.Tool` and `deferred.ToolSet` wrap tools for registration with
  `WithTools`, `WithToolSets`, or `WithActivatableToolSets`. Without options,
  every wrapped tool is deferred. Use `deferred.WithFilter` to select members:
  the filter receives the original tool at request time, returning true to
  defer it and false to keep it eager. It can select members by their original
  names and applies to refreshed members, including MCP tools. `WithFilter(nil)`
  restores the default of deferring all tools; the last filter option wins.
- The wrapper overrides the wrapped tool's own `tool.DeferredTool` preference;
  unwrapped tools keep theirs. Agent and run tool filters still apply. Closing
  a wrapped ToolSet closes the original; wrapping opens no new connection.
- Agent and run filters see the registered wrapper. `Declaration()` and
  `tool.MetadataOf` work as usual; filters that need a concrete type can follow
  `Original() tool.Tool` to unwrap the original, more than once if needed.
- A ToolSet with deferred members is sent as a namespace named after the
  ToolSet. Its description comes from `tool.ToolSetDescriber`; MCP ToolSets
  use `ConnectionConfig.Description`. Calls are mapped back using the stored
  namespace and member name, without parsing registered names. Registered
  names must remain unique in the request; namespaces do not resolve naming
  collisions in the tool registry.
- Direct `GenerateContent` callers can check `IsFinalResponse()` for completion.
  A pending client search has `Done == false`. Its choice has a nil `FinishReason`
  unless it also contains ordinary function calls. `LLMAgent` runs the handler
  and stores the `tool_search_output` as a tool message before the next model
  step. `req.Candidates` is also `[]responses.ToolSearchEntry`. Each entry has
  `Namespace`, `NamespaceDescription`, `Name`, and `Tool`. Read the declaration
  through `entry.Tool.Declaration()`. A candidate's `Name` is already the wire
  name, which can differ from the tool's declaration name.
- Return a candidate unchanged to select it, copy it and set
  `entry.Tool = sandboxTool` to substitute an implementation, or return a new
  entry containing an external `tool.Tool`. A new entry may omit `Name` to use
  the tool's declaration name. Client search remains available without any
  registered deferred tools. `Run.ToolFilter` also checks returned replacement
  and external objects. Execution uses the usual tool permissions and callbacks.
- Returned objects are borrowed for the current Run, and the application
  owns their cleanup. Session history retains the loaded definitions. Later
  Runs can execute original candidates through the registered tools. A call
  to an expired replacement or external tool returns a tool error asking the
  model to search again. The handler can then return a fresh object.
- A handler error ends the run before ordinary functions in the same response
  execute. Before sending another user message, resume the same session with
  `model.Message{}` and `agent.WithResume(true)` to retry the search and run
  the pending functions. An empty search result lets the model continue.
- Graph LLM nodes and the current failover and hedge wrappers report an error
  for a pending client search. Hosted requests without
  deferred tools or tool search history are unchanged, and Chat Completions
  ignores deferral.
- `plugin/toolsearch` has its own deferred-tool registration and does not use
  `tool.DeferredTool`; do not combine it with native tool search.

For a custom non-MCP ToolSet, store the description in the instance and
implement the optional `Description()` method. The following type belongs to
the application. `lookupInvoice` and `listInvoices` are existing `tool.Tool`
values, and `billing` can be used in the registration above:

```go
import (
    "context"

    "trpc.group/trpc-go/trpc-agent-go/tool"
)

type staticToolSet struct {
    name        string
    description string
    tools       []tool.Tool
}

func (s staticToolSet) Tools(context.Context) []tool.Tool { return s.tools }
func (s staticToolSet) Close() error                     { return nil }
func (s staticToolSet) Name() string                     { return s.name }
func (s staticToolSet) Description() string              { return s.description }

// In the agent setup, before registering the ToolSet:
billing := staticToolSet{
    name:        "billing",
    description: "Look up invoices, payments, and refunds.",
    tools:       []tool.Tool{lookupInvoice, listInvoices},
}
```

`deferred.ToolSet` forwards this description to the adapter, which uses it as
`namespace.description` and the client search candidate's `NamespaceDescription`.

`go run ./toolsearch -mode server` and `go run ./toolsearch -mode client` in
[`examples/openairesponses`](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/openairesponses)
demonstrate both modes. The full contract and its unverified boundaries are in
the [adapter README](https://github.com/trpc-group/trpc-agent-go/tree/main/model/openai/sdkv3/responses#tool-search).

### Notes

- Every request sends the full client-managed conversation. `store=false` is the default. `WithStore(true)` changes provider-side storage only. In ordinary `LLMAgent` and `Runner` use, application code does not read or edit `Message.ProviderData`. Treat that record as sensitive conversation state. Registering a Responses model that is never selected does not change a legacy session.
- Downstream modules need a root release that contains `Message.ProviderData` and `Info.ProviderDataProtocol`; tool search also needs `model.ProviderActionCompleter`, `model.ProviderDataRequestProjector`, and `tool.ToolSetDescriber`, and the examples use `tool/deferred`. Publish the required root release before the adapter release. Repository-relative `replace` directives are for local development and are not inherited. `model.Message` and `model.Info` gained fields, so positional composite literals for those structs must use keyed fields even in applications that never select Responses.
- Message JSON stores `Message.ProviderData` under `provider_data`, with `provider`, `model`, and `payload` keys. The payload is opaque to the framework. The `Info` JSON key is `ProviderDataProtocol` and is omitted when empty. The framework validates the record and the receiving adapter’s support for its protocol. Pending native actions require the original producer. Older framework versions may drop the unknown `provider_data` field when they rewrite a session, so do not route native sessions through older writers.
- Responses preserves unknown top-level output items in `Message.ProviderData` and sends them in order on the next Responses request. No configuration is needed.
- The adapter does not invoke local tools or grant approval based on an unknown item. If a provider returns a `computer_call_output` with `acknowledged_safety_checks`, the adapter replays those IDs unchanged. The receiving endpoint may interpret them as confirmation from your application.
- Automatic replay assumes you trust both the provider and the receiving endpoint. If your application handles approvals or other client actions, you can inspect `Message.ProviderData.Payload` in an `AfterModel` callback.
- The receiving endpoint decides whether it accepts replayed records. Its errors are returned to the caller. Other protocols keep their own conversion checks.
- Server-managed continuation through `previous_response_id` or `conversation`, hosted tools other than web search, tool search and video reads, background execution, approval interactions, and provider compaction are outside this adapter. This is not a complete Responses API client. `openai.WithShowToolCallDelta` is not a Responses option. `Stop`, presence penalty, frequency penalty, and logprobs are rejected. `MaxTokens`, `Temperature`, and `TopP` are sent when set. The examples set only `GenerationConfig.Stream`.
- Local function calls run through the framework's tool executor. `Runner` waits for a successful completion. Without one, the stream fails and no partial calls run. Streaming examples display assistant text deltas, calls from the completed `Message.ToolCalls`, and results from committed tool messages.
- In streaming mode, the adapter collects output items, including web search records and unknown types, from `response.output_item.done` events in arrival order. Deltas are previews. If A is complete and B only has an argument delta, only A runs after a successful `response.completed`. The adapter ignores its `output` field. Text, calls, encrypted reasoning, and unknown records sent only there are omitted from replay. If your provider sends records only in the terminal event, use non-streaming mode to read the full `output` array.
- The adapter skips undecodable SSE payloads. This tolerates non-JSON keepalives but can also lose text or individual calls. A decoded error or a disconnect before completion still prevents execution.
- An unknown tool gets a not-found result under its original `call_id`, not a substitute from the terminal. A selected client search runs through the configured handler even if the terminal omits it. Without a handler, a streamed search alongside a registered ordinary function gets an empty `tool_search_output` and the function can still run. When tools are disabled, the search fails without invoking the handler.
- History, callbacks, summaries, compatibility, recovery, module versioning, and release requirements are specified in the [Responses adapter README](https://github.com/trpc-group/trpc-agent-go/blob/main/model/openai/sdkv3/responses/README.md).

## Decision models

Use `decision.Decider` to evaluate shared evidence with named predicate, choice,
or score questions. The same request can run through OpenAI Decisions or
System One (Jev and compatible Laya servers). See the
[decision model guide](https://github.com/trpc-group/trpc-agent-go/tree/main/decision)
for backend configuration and a runnable example.

## Anthropic Model

Anthropic Model is used to interface with Claude models and compatible platforms, supporting streaming output, thought modes and tool calls, and providing a rich callback mechanism, while also allowing for flexible configuration of custom HTTP headers.

### Configuration Method

#### Environment Variable Method

```bash
export ANTHROPIC_API_KEY="your-api-key"
export ANTHROPIC_BASE_URL="https://api.anthropic.com" # Optional configuration, default is this BASE URL
```

#### Code Method

```go
import "trpc.group/trpc-go/trpc-agent-go/model/anthropic"

m := anthropic.New(
    "claude-sonnet-4-0",
    anthropic.WithAPIKey("your-api-key"),
    anthropic.WithBaseURL("https://api.anthropic.com"), // Optional configuration, default is this BASE URL
)
```

### Using the Model Directly

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

func main() {
	// Create model instance
	llm := anthropic.New("claude-sonnet-4-0")
	// Build request
	temperature := 0.7
	maxTokens := 1000
	request := &model.Request{
		Messages: []model.Message{
			model.NewSystemMessage("You are a professional AI assistant."),
			model.NewUserMessage("Introduce the concurrency features of Go language."),
		},
		GenerationConfig: model.GenerationConfig{
			Temperature: &temperature,
			MaxTokens:   &maxTokens,
			Stream:      false,
		},
	}
	// Call the model
	ctx := context.Background()
	responseChan, err := llm.GenerateContent(ctx, request)
	if err != nil {
		fmt.Printf("System error: %v\n", err)
		return
	}
	// Handle response
	for response := range responseChan {
		if response.Error != nil {
			fmt.Printf("API error: %s\n", response.Error.Message)
			return
		}
		if len(response.Choices) > 0 {
			fmt.Printf("Reply: %s\n", response.Choices[0].Message.Content)
		}
		if response.Done {
			break
		}
	}
}
```

### Streaming Output

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

func main() {
	// Create model instance
	llm := anthropic.New("claude-sonnet-4-0")
	// Streaming request configuration
	temperature := 0.7
	maxTokens := 1000
	request := &model.Request{
		Messages: []model.Message{
			model.NewSystemMessage("You are a creative story storyteller."),
			model.NewUserMessage("Write a short story about a robot learning to paint."),
		},
		GenerationConfig: model.GenerationConfig{
			Temperature: &temperature,
			MaxTokens:   &maxTokens,
			Stream:      true,
		},
	}
	// Call the model
	ctx := context.Background()
	// Handle streaming response
	responseChan, err := llm.GenerateContent(ctx, request)
	if err != nil {
		fmt.Printf("System error: %v\n", err)
		return
	}
	for response := range responseChan {
		if response.Error != nil {
			fmt.Printf("Error: %s", response.Error.Message)
			return
		}
		if len(response.Choices) > 0 && response.Choices[0].Delta.Content != "" {
			fmt.Print(response.Choices[0].Delta.Content)
		}
		if response.Done {
			break
		}
	}
}
```

### Advanced Parameter Configuration

```go
// Using advanced generation parameters
temperature := 0.3
maxTokens := 2000
topP := 0.9
thinking := true
thinkingTokens := 2048

request := &model.Request{
    Messages: []model.Message{
        model.NewSystemMessage("You are a professional technical documentation writer."),
        model.NewUserMessage("Explain the pros and cons of microservices architecture."),
    },
    GenerationConfig: model.GenerationConfig{
        Temperature:     &temperature,
        MaxTokens:       &maxTokens,
        TopP:            &topP,
        ThinkingEnabled: &thinking,
        ThinkingTokens:  &thinkingTokens,
        Stream:          true,
    },
}
```

### Multimodal Input

The Anthropic Model supports images and files in `user` messages:

- Images: Provide an image URL or raw image data. Supported MIME types are `image/jpeg`, `image/png`, `image/gif`, and `image/webp`. Images are sent as Anthropic image blocks.
- PDFs: Provide a URL that Claude can access or raw data, using `application/pdf`. PDFs are sent as Anthropic document blocks.
- Text content: Use raw data only. `text/plain` is sent as an Anthropic document block; text-based MIME types such as `text/csv` or `text/html` are sent as Anthropic text blocks.
- Other formats: Office documents, JSON, and other formats are not parsed automatically. Convert them to text or PDF first. Audio and `FileID` are not supported. Non-PDF file URLs are sent as URL text only.

```go
import (
    "context"
    "os"

    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

func main() {
    llm := anthropic.New("claude-sonnet-4-6")
    imageData, _ := os.ReadFile("diagram.png")
    request := &model.Request{
        Messages: []model.Message{
            model.NewSystemMessage("You are a professional document and image analysis assistant."),
            {
                Role:    model.RoleUser,
                Content: "Summarize the key information from the image and PDF.",
                ContentParts: []model.ContentPart{
                    {
                        Type: model.ContentTypeImage,
                        Image: &model.Image{
                            Data:   imageData,
                            Format: "png",
                        },
                    },
                    {
                        Type: model.ContentTypeFile,
                        File: &model.File{
                            Name:     "report.pdf",
                            URL:      "https://example.com/report.pdf",
                            MimeType: "application/pdf",
                        },
                    },
                },
            },
        },
    }
    _, _ = llm.GenerateContent(context.Background(), request)
}
```

### Advanced features

#### 1. Callback Functions

```go
import (
    anthropicsdk "github.com/anthropics/anthropic-sdk-go"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

model := anthropic.New(
    "claude-sonnet-4-0",
    anthropic.WithChatRequestCallback(func(ctx context.Context, req *anthropicsdk.MessageNewParams) {
        // Log the request before sending.
        log.Printf("sending request: model=%s, messages=%d.", req.Model, len(req.Messages))
    }),
    anthropic.WithChatResponseCallback(func(ctx context.Context, req *anthropicsdk.MessageNewParams, resp *anthropicsdk.Message) {
        // Log details of the non-streaming response.
        log.Printf("received response: id=%s, input_tokens=%d, output_tokens=%d.", resp.ID, resp.Usage.InputTokens, resp.Usage.OutputTokens)
    }),
    anthropic.WithChatChunkCallback(func(ctx context.Context, req *anthropicsdk.MessageNewParams, chunk *anthropicsdk.MessageStreamEventUnion) {
        // Log the type of the streaming event.
        log.Printf("stream event: %T.", chunk.AsAny())
    }),
    anthropic.WithChatStreamCompleteCallback(func(ctx context.Context, req *anthropicsdk.MessageNewParams, acc *anthropicsdk.Message, streamErr error) {
        // Log stream completion or error.
        if streamErr != nil {
            log.Printf("stream failed: %v.", streamErr)
            return
        }
        log.Printf("stream completed: finish_reason=%s, input_tokens=%d, output_tokens=%d.", acc.StopReason, acc.Usage.InputTokens, acc.Usage.OutputTokens)
    }),
)
```

#### 2. Model Switching

Model switching allows dynamically changing the LLM model used by an Agent at runtime. This section shows static switching for Anthropic model instances at the agent level and per-request level. To select a model separately for each LLM call within the same `runner.Run(...)`, use [ModelSelector](#modelselector).

##### Agent-level Switching

Agent-level switching changes the Agent's default model, affecting all subsequent requests.

###### Approach 1: Direct Model Instance

Set the model directly by passing a model instance to `SetModel`:

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

// Create Agent.
agent := llmagent.New("my-agent",
    llmagent.WithModel(anthropic.New("claude-3-5-haiku-20241022")),
)

// Switch to another model.
agent.SetModel(anthropic.New("claude-3-5-sonnet-20241022"))
```

**Use Cases**:

```go
// Select model based on task complexity.
if isComplexTask {
    agent.SetModel(anthropic.New("claude-3-5-sonnet-20241022"))  // Use powerful model.
} else {
    agent.SetModel(anthropic.New("claude-3-5-haiku-20241022"))  // Use fast model.
}
```

###### Approach 2: Switch by Name

Pre-register multiple models with `WithModels`, then switch by name using `SetModelByName`:

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

// Create multiple model instances.
sonnet := anthropic.New("claude-3-5-sonnet-20241022")
haiku := anthropic.New("claude-3-5-haiku-20241022")

// Register all models when creating the Agent.
agent := llmagent.New("my-agent",
    llmagent.WithModels(map[string]model.Model{
        "smart": sonnet,
        "fast":  haiku,
    }),
    llmagent.WithModel(haiku), // Specify initial model.
    llmagent.WithInstruction("You are an intelligent assistant."),
)

// Switch models by name at runtime.
err := agent.SetModelByName("smart")
if err != nil {
    log.Fatal(err)
}

// Switch to another model.
err = agent.SetModelByName("fast")
if err != nil {
    log.Fatal(err)
}
```

**Use Cases**:

```go
// Select model based on user tier.
modelName := "fast" // Default to fast model.
if user.IsPremium() {
    modelName = "smart" // Premium users get advanced model.
}
if err := agent.SetModelByName(modelName); err != nil {
    log.Printf("Failed to switch model: %v", err)
}

// Select model based on time of day (cost optimization).
hour := time.Now().Hour()
if hour >= 22 || hour < 8 {
    // Use fast model at night.
    agent.SetModelByName("fast")
} else {
    // Use smart model during the day.
    agent.SetModelByName("smart")
}
```

##### Per-request Switching

Per-request switching allows temporarily specifying a model for a single request without affecting the Agent's default model or other requests. This is useful for scenarios where different models are needed for specific tasks.

###### Approach 1: Using WithModel Option

Use `agent.WithModel` to specify a model instance for a single request:

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

// Use a specific model for this request only.
eventChan, err := runner.Run(ctx, userID, sessionID, message,
    agent.WithModel(anthropic.New("claude-3-5-sonnet-20241022")),
)
```

###### Approach 2: Using WithModelName Option (Recommended)

Use `agent.WithModelName` to specify a pre-registered model name for a single request:

```go
// Pre-register multiple models when creating the Agent.
agent := llmagent.New("my-agent",
    llmagent.WithModels(map[string]model.Model{
        "smart": anthropic.New("claude-3-5-sonnet-20241022"),
        "fast":  anthropic.New("claude-3-5-haiku-20241022"),
    }),
    llmagent.WithModel(anthropic.New("claude-3-5-haiku-20241022")), // Default model.
)

runner := runner.NewRunner("app", agent)

// Temporarily use "smart" model for this request only.
eventChan, err := runner.Run(ctx, userID, sessionID, message,
    agent.WithModelName("smart"),
)

// Next request still uses the default model "claude-3-5-haiku-20241022".
eventChan2, err := runner.Run(ctx, userID, sessionID, message2)
```

**Use Cases**:

```go
// Dynamically select model based on message complexity.
var opts []agent.RunOption
if isComplexQuery(message) {
    opts = append(opts, agent.WithModelName("smart")) // Use powerful model for complex queries.
}

eventChan, err := runner.Run(ctx, userID, sessionID, message, opts...)

// Use specialized model for specific tasks.
eventChan, err := runner.Run(ctx, userID, sessionID, visionMessage,
    agent.WithModelName("vision"),
)
```

##### Configuration Details

**WithModels Option**:

- Accepts a `map[string]model.Model` where key is the model name and value is the model instance
- If both `WithModel` and `WithModels` are set, `WithModel` specifies the initial model
- If only `WithModels` is set, the first model in the map will be used as the initial model (note: map iteration order is not guaranteed, so it's recommended to explicitly specify the initial model)
- Reserved name: `__default__` is used internally by the framework and should not be used

**SetModelByName Method**:

- Parameter: model name (string)
- Returns: error if the model name is not found
- The model must be pre-registered via `WithModels`

**Per-request Options**:

- `agent.RunOptions.Model`: Directly specify a model instance
- `agent.RunOptions.ModelName`: Specify a pre-registered model name
- Priority: `Model` > `ModelName` > Agent default model
- If the model specified by `ModelName` is not found, it falls back to the Agent's default model

##### Agent-level vs Per-request Comparison

| Feature          | Agent-level Switching        | Per-request Switching          |
| ---------------- | ---------------------------- | ------------------------------ |
| Scope            | All subsequent requests      | Current request only           |
| Usage            | `SetModel`/`SetModelByName`  | `RunOptions.Model`/`ModelName` |
| State Change     | Changes Agent default model  | Does not change Agent state    |
| Use Case         | Global strategy adjustment   | Specific task temporary needs  |
| Concurrency      | Affects all concurrent reqs  | Does not affect other requests |
| Typical Examples | User tier, time-based policy | Complex queries, reasoning     |

##### Agent-level Approach Comparison

| Feature          | SetModel                     | SetModelByName                            |
| ---------------- | ---------------------------- | ----------------------------------------- |
| Usage            | Pass model instance          | Pass model name                           |
| Pre-registration | Not required                 | Required via WithModels                   |
| Error Handling   | None                         | Returns error                             |
| Use Case         | Simple switching             | Complex scenarios, multi-model management |
| Code Maintenance | Need to hold model instances | Only need to remember names               |

##### Important Notes

**Agent-level Switching**:

- **Immediate Effect**: After calling `SetModel` or `SetModelByName`, the next request immediately uses the new model
- **Session Persistence**: Switching models does not clear session history
- **Independent Configuration**: Each model retains its own configuration (temperature, max tokens, etc.)
- **Concurrency Safe**: Both switching approaches are concurrency-safe

**Per-request Switching**:

- **Temporary Override**: Only affects the current request, does not change the Agent's default model
- **Higher Priority**: Per-request model settings take precedence over the Agent's default model
- **No Side Effects**: Does not affect other concurrent requests or subsequent requests
- **Flexible Combination**: Can be used in combination with agent-level switching

**Model-specific Prompts (LLMAgent)**:

- Use `llmagent.WithModelInstructions` / `llmagent.WithModelGlobalInstructions` to override prompts by `model.Info().Name` when the Agent switches models; it falls back to the Agent defaults when no mapping exists.
- For a runnable example, see [examples/model/promptmap](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/promptmap).

##### Usage Example

For a complete interactive example, see [examples/model/switch](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/switch), which demonstrates both agent-level and per-request switching approaches.

#### 3. Custom HTTP Headers

In environments like gateways, proprietary platforms, or proxy setups, model API requests often require additional HTTP headers (e.g., organization/tenant identifiers, grayscale routing, custom authentication, etc.). The Model module provides three reliable ways to add headers for "all model requests," including standard requests, streaming, file uploads, batch processing, etc.

Recommended order:

- Global header via `anthropic.WithHeaders` (simplest for static headers)
- Use **Anthropic RequestOption** to set global headers (flexible, middleware-friendly)
- Use a custom `http.RoundTripper` injection (advanced, more cross-cutting capabilities)

All methods affect streaming requests, as they use the same underlying client.

##### 1. Using anthropic.WithHeaders for headers

```go
import "trpc.group/trpc-go/trpc-agent-go/model/anthropic"

llm := anthropic.New("claude-sonnet-4-0",
    anthropic.WithHeaders(map[string]string{
        "X-Custom-Header": "custom-value",
        "X-Request-ID":    "req-123",
    }),
)
```

##### 2. Using Anthropic RequestOption to Set Global Headers

By using `WithAnthropicClientOptions` combined with `anthropicopt.WithHeader` or `anthropicopt.WithMiddleware`, you can inject headers into every request made by the underlying Anthropic client.

```go
import (
    anthropicopt "github.com/anthropics/anthropic-sdk-go/option"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

llm := anthropic.New("claude-sonnet-4-0",
    // If your platform requires additional headers
    anthropic.WithAnthropicClientOptions(
        anthropicopt.WithHeader("X-Custom-Header", "custom-value"),
        anthropicopt.WithHeader("X-Request-ID", "req-123"),
        // You can also set User-Agent or vendor-specific headers
        anthropicopt.WithHeader("User-Agent", "trpc-agent-go/1.0"),
    ),
)
```

If you need to set headers conditionally (e.g., only for certain paths or depending on context values), you can use middleware:

````go
import (
    anthropicopt "github.com/anthropics/anthropic-sdk-go/option"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

	llm := anthropic.New("claude-sonnet-4-0",
	    anthropic.WithAnthropicClientOptions(
	        anthropicopt.WithMiddleware(
            func(r *http.Request, next anthropicopt.MiddlewareNext) (*http.Response, error) {
                // Example: Set "per-request" headers based on context value
                if v := r.Context().Value("x-request-id"); v != nil {
                    if s, ok := v.(string); ok && s != "" {
                        r.Header.Set("X-Request-ID", s)
                    }
                }
                // Or only for the "message completion" endpoint
                if strings.Contains(r.URL.Path, "v1/messages") {
                    r.Header.Set("X-Feature-Flag", "on")
                }
                return next(r)
            },
        ),
	    ),
	)
	```

##### 3. Using Custom `http.RoundTripper`

For injecting headers at the HTTP transport layer, ideal for scenarios requiring proxying, TLS, custom monitoring, and other capabilities.

```go
import (
    anthropicopt "github.com/anthropics/anthropic-sdk-go/option"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

type headerRoundTripper struct{ base http.RoundTripper }

func (rt headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
    // Add or override headers
    req.Header.Set("X-Custom-Header", "custom-value")
    req.Header.Set("X-Trace-ID", "trace-xyz")
    return rt.base.RoundTrip(req)
}

llm := anthropic.New("claude-sonnet-4-0",
    anthropic.WithHTTPClientOptions(
        anthropic.WithHTTPClientTransport(headerRoundTripper{base: http.DefaultTransport}),
    ),
)
````

Regarding **"per-request" headers**:

- The Agent/Runner will propagate `ctx` to the model call; middleware can read the value from `req.Context()` to inject headers for "this call."
- For **message completion**, the current API doesn't expose per-call BaseURL overrides; if switching is needed, create a model using a different BaseURL or modify the `r.URL` in middleware.

#### 4. Token Tailoring

Anthropic models also support Token Tailoring functionality, designed to automatically trim messages when they exceed the model's context window limits, ensuring requests can be successfully sent to the LLM API.

**Automatic Mode (Recommended)**:

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

// Enable token tailoring with automatic configuration
model := anthropic.New("claude-3-5-sonnet",
    anthropic.WithEnableTokenTailoring(true),
)
```

**Advanced Mode**:

```go
// Custom token limit and strategy
model := anthropic.New("claude-3-5-sonnet",
    anthropic.WithEnableTokenTailoring(true),               // Required: enable token tailoring
    anthropic.WithMaxInputTokens(10000),                    // Custom token limit
    anthropic.WithTokenCounter(customCounter),              // Optional: custom counter
    anthropic.WithTailoringStrategy(customStrategy),        // Optional: custom strategy
)
```

For detailed explanations of the token calculation formula, tailoring strategy, and custom strategy implementation, please refer to [Token Tailoring under OpenAI Model](#7-token-tailoring).

#### 5. Streaming Tool Call Deltas: ShowToolCallDelta

By default, the Anthropic adapter accumulates tool-call arguments internally and returns the complete arguments once the model finishes the tool call, through `Response.Choices[0].Message.ToolCalls` in the final response.

`WithShowToolCallDelta` exposes Anthropic `input_json_delta` chunks during streaming. Enable this option when tool arguments are long, or when the frontend needs to display argument generation progress:

```go
llm := anthropic.New(
    "claude-sonnet-4-0",
    anthropic.WithShowToolCallDelta(true),
)
```

When `WithShowToolCallDelta(true)` is enabled:

- Streaming responses may include `Response.Choices[0].Delta.ToolCalls`.
- `Delta.ToolCalls[*].Function.Arguments` is the newly produced argument string fragment, and is usually not complete JSON.
- `Delta.ToolCalls[*].ID` and `Index` can be used to join fragments for the same tool call.
- The final response still returns the complete tool call in `Response.Choices[0].Message.ToolCalls`, so existing tool execution logic can continue to use the final response unchanged.

Typical handling pattern:

1. Read `Response.Choices[0].Delta.ToolCalls[*].Function.Arguments` on each
   partial response.
2. Group chunks by tool call `ID` or `Index`, and append the `Arguments`
   fragments in order.
3. Treat the accumulated value as the tool argument JSON. For progressive
   rendering, render the string as it grows and unmarshal it only after it
   becomes valid JSON.

## Provider

With the emergence of multiple large model providers, some have defined their own API specifications. Currently, the framework has integrated the APIs of OpenAI and Anthropic, and exposes them as models. Users can access different provider models through `openai.New` and `anthropic.New`.

However, there are differences in instantiation and configuration between providers, which often requires developers to modify a significant amount of code when switching between providers, increasing the cost of switching.

To solve this problem, the Provider offers a unified model instantiation entry point. Developers only need to specify the provider and model name, and other configuration options are managed through the unified `Option`, simplifying the complexity of switching between providers.

The Provider supports the following `Option`:

| Option                                                                                            | Description                                                             |
| ------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------- |
| `WithAPIKey` / `WithBaseURL`                                                                      | Set the API Key and Base URL for the model                              |
| `WithHTTPClientName` / `WithHTTPClientTransport`                                                  | Configure HTTP client properties                                        |
| `WithHeaders`                                                                                     | Append static HTTP headers across requests                              |
| `WithChannelBufferSize`                                                                           | Adjust the response channel buffer size                                 |
| `WithCallbacks`                                                                                   | Configure OpenAI / Anthropic request, response, and streaming callbacks |
| `WithExtraFields`                                                                                 | Configure custom fields in the request body                             |
| `WithEnableTokenTailoring` / `WithMaxInputTokens`<br>`WithTokenCounter` / `WithTailoringStrategy` | Token trimming related parameters                                       |
| `WithTokenTailoringConfig`                                                                        | Custom token tailoring budget parameters for advanced configuration     |
| `WithOpenAIOption` / `WithAnthropicOption`                                                        | Pass-through native options for the respective providers                |

### Usage Example

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
    "trpc.group/trpc-go/trpc-agent-go/model/provider"
)

providerName := "openai"        // provider supports openai and anthropic.
modelName := "deepseek-v4-flash"

modelInstance, err := provider.Model(
    providerName,
    modelName,
    provider.WithAPIKey(c.apiKey),
    provider.WithBaseURL(c.baseURL),
    provider.WithChannelBufferSize(c.channelBufferSize),
    provider.WithEnableTokenTailoring(c.tokenTailoring),
    provider.WithMaxInputTokens(c.maxInputTokens),
)

agent := llmagent.New("chat-assistant", llmagent.WithModel(modelInstance))
```

**Advanced Configuration with TokenTailoringConfig**:

For advanced users who need to fine-tune token allocation strategy, you can use `WithTokenTailoringConfig`:

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/provider"
)

// Custom token tailoring budget parameters for all providers
config := &model.TokenTailoringConfig{
    ProtocolOverheadTokens: 1024,
    ReserveOutputTokens:    4096,
    SafetyMarginRatio:      0.15,
}

modelInstance, err := provider.Model(
    "openai",
    "deepseek-v4-flash",
    provider.WithAPIKey(c.apiKey),
    provider.WithEnableTokenTailoring(true),
    provider.WithTokenTailoringConfig(config),
)
```

Full code can be found in [examples/provider](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/provider).

### Registering a Custom Provider

The framework supports registering custom providers to integrate other large model providers or custom model implementations.

Using `provider.Register`, you can define a method to create custom model instances based on the options.

```go
import "trpc.group/trpc-go/trpc-agent-go/model/provider"

provider.Register("custom-provider", func(opts *provider.Options) (model.Model, error) {
    return newCustomModel(opts.ModelName, WithAPIKey(opts.APIKey)), nil
})

customModel, err := provider.Model("custom-provider", "custom-model")
```

## Model Failover

`model/failover` provides a priority-ordered fallback wrapper for models. It can compose multiple `model.Model` instances into a primary/backup chain and automatically switch to the next candidate when the current one is unavailable. This is useful for scenarios such as primary/backup domains, gateways, or model providers.

**Quick Start**:

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model/failover"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

primary := openai.New(
    "gpt-4o-mini",
    openai.WithBaseURL("https://api.openai.com/v1"),
)
backup := openai.New(
    "deepseek-v4-flash",
    openai.WithBaseURL("https://api.deepseek.com/v1"),
)

llm, err := failover.New(
    failover.WithCandidates(primary, backup),
)
if err != nil {
    return err
}
```

`failover.New(...)` returns a regular `model.Model`, so it can be passed directly to places that accept `model.Model`, such as `llmagent.WithModel(...)`. For a complete example, see [examples/model/failover](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/failover).

**Switching Rules**:

- Candidates are tried in the order provided to `WithCandidates(...)`.
- Switching is allowed only before the first non-error chunk is received.
- If the current candidate returns an `error` directly before that point, or returns an error response with `Response.Error`, the wrapper continues with the next candidate.
- Once any non-error chunk has been returned to the caller, later streaming failures are surfaced directly instead of replaying the request on the backup candidate.

## Model Hedge

`model/hedge` provides a wrapper for hedging the time to first meaningful response. It starts the primary candidate immediately, then launches later candidates according to the configured hedge delay. If all currently active candidates have already failed, it launches the next candidate early. The first candidate that produces a meaningful response becomes the winner, and the remaining candidates are canceled.

**Quick Start:**

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model/hedge"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

primary := openai.New(
    "gpt-4o-mini",
    openai.WithBaseURL("https://api.openai.com/v1"),
)
backup := openai.New(
    "deepseek-v4-flash",
    openai.WithBaseURL("https://api.deepseek.com/v1"),
)

llm, err := hedge.New(
    hedge.WithName("chat-hedge"),
    hedge.WithCandidates(primary, backup),
)
if err != nil {
    return err
}
```

`hedge.New(...)` also returns a regular `model.Model`, so it can be passed directly to places that accept `model.Model`, such as `llmagent.WithModel(...)`. This quick start uses the package default delay. Use `WithDelay(...)` or `WithDelays(...)` when you need explicit launch scheduling. If the hedge wrapper is used with context-threshold summary or token tailoring and the candidates have different or unknown context windows, set a stable wrapper window with `hedge.WithContextWindow(...)`; otherwise the wrapper reports the shared candidate window only when all candidates expose the same positive value. For a complete example, see [examples/model/hedge](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/hedge).

**Scheduling And Commit Rules**:

- The first candidate always starts immediately when the request begins.
- `WithDelay(...)` defines one fixed interval between successive hedge launches, while `WithDelays(...)` can specify explicit launch offsets for candidates `1..n`.
- If all currently active candidates have already failed and there are still candidates that have not started, the wrapper launches the next candidate immediately instead of waiting for the timer.
- Only the first candidate that starts producing meaningful content becomes the winner. Empty or metadata-only responses do not win.
- Once a winner has been committed, the other candidates are canceled and only the winner's stream is forwarded to the caller.

**Configuration Examples**:

The following snippets show only the scheduling differences.

```go
llm, err := hedge.New(
    hedge.WithCandidates(primary, backupA, backupB),
    hedge.WithDelay(100*time.Millisecond),
)
```

This configuration means:

- `candidate[0]` starts at `0ms`.
- `candidate[1]` starts at `100ms`.
- `candidate[2]` starts at `200ms`.

```go
llm, err := hedge.New(
    hedge.WithCandidates(primary, backupA, backupB),
    hedge.WithDelays(80*time.Millisecond, 250*time.Millisecond),
)
```

This configuration means:

- `candidate[0]` starts at `0ms`.
- `candidate[1]` starts at `80ms`.
- `candidate[2]` starts at `250ms`.

`WithDelays(...)` uses absolute launch offsets from request start, not incremental gaps relative to the previous candidate.

```go
llm, err := hedge.New(
    hedge.WithCandidates(primary, backupA, backupB),
    hedge.WithDelays(0, 0),
)
```

This configuration means:

- `candidate[0]` starts at `0ms`.
- `candidate[1]` starts at `0ms`.
- `candidate[2]` starts at `0ms`.

This is the all-at-once case where every candidate launches immediately when the request begins. In fixed-interval form, the same setup can be written as `WithDelay(0)`.

## ModelSelector

`ModelSelector` dynamically selects a model for each framework-managed LLM call within the same `runner.Run(...)`.

```go
selectModel := func(ctx context.Context, inv *agent.Invocation) (model.Model, error) {
    if shouldUseAnotherModel(inv) {
        return anotherModel, nil
    }
    return nil, nil
}

events, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithModelSelector(selectModel),
)
```

If an `LLMAgent` has its own fixed model selection policy, configure it when creating the agent:

```go
a := llmagent.New(
    "assistant",
    llmagent.WithModel(defaultModel),
    llmagent.WithModelSelector(selectModel),
)
```

Notes:

- When both are configured, `agent.WithModelSelector(...)` takes precedence over `llmagent.WithModelSelector(...)`.
- If selector returns `nil, nil`, the model is not switched and the current `inv.Model` is kept; returning an error terminates the current LLM call.

For a complete example, see [examples/model/selector](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/selector).
