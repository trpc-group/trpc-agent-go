# Model 模块

## 概述

Model 模块是 tRPC-Agent-Go 框架的大语言模型抽象层，提供了统一的 LLM 接口设计，目前支持 OpenAI 和 Anthropic 兼容的 API 调用。通过标准化的接口设计，开发者可以灵活切换不同的模型提供商，实现模型的无缝集成和调用。该模块已验证兼容公司内外大多数 OpenAI-like 接口。

Model 模块具有以下核心特性：

- **统一接口抽象**：提供标准化的 `Model` 接口，屏蔽不同模型提供商的差异
- **流式响应支持**：原生支持流式输出，实现实时交互体验
- **多模态能力**：支持文本、图像、音频等多模态内容处理
- **完整错误处理**：提供双层错误处理机制，区分系统错误和 API 错误
- **可扩展配置**：支持丰富的自定义配置项，满足不同场景需求

<a id="preserving-tools-during-call-limit-finalization"></a>

### 在调用上限收尾时保留工具定义

下面的 Agent 最多执行 5 轮工具调用。达到上限进入收尾时，Agent 会再请模型基于已有结果回答。如果模型仍提出工具调用，框架会拒绝执行。

- **Responses API** 默认保留收尾请求按正常规则选出的工具定义，并发送 `tool_choice: "none"` 禁止调用。无需额外的模型选项。如果只有回放历史声明了工具，仍会发送 `"none"`。请求和历史都没有工具时省略 `tool_choice`。
- **Chat Completions** 默认省略工具定义（`tools`）。下面的 `openai.WithPreserveToolsWhenDisabled(true)` 可保留定义，并发送 `tool_choice: "none"`，以便复用提示词缓存。

请先验证模型和网关支持 `tool_choice: "none"`，再启用这个选项。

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
    llmagent.WithToolIterationLimitFinalization("请基于已有结果回答。"),
)
```

这个选项也适用于 LLM 调用次数上限触发的收尾。收尾请求计入 `MaxLLMCalls`。如果端点报错，框架会直接返回错误。

<details>
<summary>使用模型包装器时</summary>
<p>外层需要转发 <code>PreservesToolsWhenDisabled() bool</code>，框架才会保留传给模型的工具定义。
未转发时，框架会移除请求中的工具定义和工具控制字段。
内层 OpenAI 模型如果开启了此选项，仍会发送 <code>tool_choice: "none"</code>，也可以发送由内层配置或回调提供的工具定义。</p>
</details>


## 快速开始

### 在 Agent 中使用 Model

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
    "trpc.group/trpc-go/trpc-agent-go/runner"
    "trpc.group/trpc-go/trpc-agent-go/tool"
)

func main() {
    // 1. 创建模型实例
    modelInstance := openai.New("deepseek-v4-flash",
        openai.WithExtraFields(map[string]interface{}{
            "tool_choice": "auto", // 自动选择工具
        }),
    )

    // 2. 配置生成参数
    genConfig := model.GenerationConfig{
        MaxTokens:   intPtr(2000),
        Temperature: floatPtr(0.7),
        Stream:      true, // 启用流式输出
    }

    // 3. 创建 Agent 并集成模型
    agent := llmagent.New(
        "chat-assistant",
        llmagent.WithModel(modelInstance),
        llmagent.WithDescription("一个有用的助手"),
        llmagent.WithInstruction("你是一个智能助手，在需要时使用工具。"),
        llmagent.WithGenerationConfig(genConfig),
        llmagent.WithTools([]tool.Tool{calculatorTool, timeTool}),
    )

    // 4. 创建 Runner 并运行
    r := runner.NewRunner("app-name", agent)
    eventChan, err := r.Run(ctx, userID, sessionID, model.NewUserMessage("Hello"))
    if err != nil {
        log.Fatal(err)
    }

    // 5. 处理响应事件
    for event := range eventChan {
        // 处理流式响应、工具调用等
    }
}
```

示例代码位于 [examples/runner](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/runner)

### 使用方式与平台接入指南

Model 模块支持多种使用方式和平台接入。以下是基于 Runner 示例的常见使用场景：

#### 快速启动

```bash
# 基础使用：通过环境变量配置，直接运行
cd examples/runner
export OPENAI_BASE_URL="https://api.deepseek.com/v1"
export OPENAI_API_KEY="your-api-key"
go run main.go -model deepseek-v4-flash
```

#### 平台接入配置

所有平台的接入方式都遵循相同模式，只需配置不同的环境变量或直接在代码中设置：

**环境变量方式**（推荐）：

```bash
export OPENAI_BASE_URL="平台API地址"
export OPENAI_API_KEY="API密钥"
```

**代码方式**：

```go
model := openai.New("模型名称",
    openai.WithBaseURL("平台API地址"),
    openai.WithAPIKey("API密钥"),
)
```

#### 支持的平台及其配置

以下是各平台的配置示例，分为环境变量配置和代码配置两种方式：

**环境变量配置**

runner 示例中支持通过命令行参数(-model)指定模型名称，实际上是在 `openai.New()` 时传入模型名称。

```bash
# OpenAI 平台
export OPENAI_API_KEY="sk-..."
cd examples/runner
go run main.go -model gpt-4o-mini

# OpenAI API 兼容
export OPENAI_BASE_URL="https://api.deepseek.com/v1"
export OPENAI_API_KEY="your-api-key"
cd examples/runner
go run main.go -model deepseek-v4-flash
```

**代码配置方式**

在自己的代码中直接使用 Model 时的配置方式：

```go
model := openai.New("deepseek-v4-flash",
    openai.WithBaseURL("https://api.deepseek.com/v1"),
    openai.WithAPIKey("your-api-key"),
)

// 其他平台配置类似，只需修改模型名称、BaseURL和APIKey，无需额外字段
```

## 核心接口设计

### Model 接口

```go
// Model 是所有语言模型必须实现的接口
type Model interface {
    // 生成内容，支持流式响应
    GenerateContent(ctx context.Context, request *Request) (<-chan *Response, error)

    // 返回模型基本信息
    Info() Info
}

// 模型信息结构
type Info struct {
    Name string // 模型名称
}

// IterModel 是 Model 的可选扩展接口，用于降低流式处理时的 channel 开销
type IterModel interface {
    Model
    GenerateContentIter(ctx context.Context, request *Request) (Seq[*Response], error)
}

// Seq 是一个基于回调的序列类型，用于按需 yield 一个值
type Seq[T any] func(yield func(T) bool)
```

基于 channel 的流式接口通常需要额外 goroutine 驱动读取，并在每个响应片段上产生一次 channel 同步。高频流式输出时，该开销可能成为主要的性能成本。`IterModel` 提供可选的迭代器式接口，使响应在调用方 goroutine 内同步产出，以降低上述开销。

模型实现 `IterModel` 时，框架优先调用 `GenerateContentIter`；否则继续调用 `GenerateContent`。实现方必须串行调用 `yield`，并在其返回 `false` 时停止。

### Request 结构

```go
// Request 表示发送给模型的请求
type Request struct {
    // 消息列表，包含系统指令、用户输入和助手回复
    Messages []Message `json:"messages"`

    // 生成配置（内联到请求中）
    GenerationConfig `json:",inline"`

    // 工具列表
    Tools map[string]tool.Tool `json:"-"`
}

// GenerationConfig 包含生成参数配置
type GenerationConfig struct {
    // 是否使用流式响应
    Stream bool `json:"stream"`

    // 温度参数 (0.0-2.0)
    Temperature *float64 `json:"temperature,omitempty"`

    // 最大生成令牌数
    MaxTokens *int `json:"max_tokens,omitempty"`

    // Top-P 采样参数
    TopP *float64 `json:"top_p,omitempty"`

    // 停止生成的标记
    Stop []string `json:"stop,omitempty"`

    // 频率惩罚
    FrequencyPenalty *float64 `json:"frequency_penalty,omitempty"`

    // 存在惩罚
    PresencePenalty *float64 `json:"presence_penalty,omitempty"`

    // 推理努力程度。可选值取决于服务方：
    //   - OpenAI o-series："low"、"medium"、"high"
    //   - Anthropic adaptive thinking："low"、"medium"、"high"、"max"，
    //     以及支持该值的模型上的 "xhigh"
    //   - DeepSeek v4（deepseek-v4-pro / deepseek-v4-flash）："high"、"max"
    //     （服务端为兼容旧配置，会把 "low"/"medium" 映射为 "high"，
    //     "xhigh" 映射为 "max"）
    // OpenAI-compatible 服务会将该字段透传给所选后端模型，
    // 请使用该后端模型支持的取值。
    ReasoningEffort *string `json:"reasoning_effort,omitempty"`

    // 是否启用思考模式
    // nil 表示不发送思考开关字段，由服务方默认值决定。
    ThinkingEnabled *bool `json:"thinking_enabled,omitempty"`

    // 思考模式的最大令牌数
    ThinkingTokens *int `json:"thinking_tokens,omitempty"`
}
```

`GenerationConfig` 本身只是一个普通结构体，它的零值等价于
`Stream=false`。对 `LLMAgent` 来说，如果没有显式传入
`llmagent.WithGenerationConfig(...)`，框架会直接使用这个零值，
因此默认是非流式。更上层的封装如果需要不同语义，也可以显式设置自己的默认值。

### Response 结构

```go
// Response 表示模型返回的响应
type Response struct {
    // OpenAI 兼容字段
    ID                string   `json:"id,omitempty"`
    Object            string   `json:"object,omitempty"`
    Created           int64    `json:"created,omitempty"`
    Model             string   `json:"model,omitempty"`
    SystemFingerprint *string  `json:"system_fingerprint,omitempty"`
    Choices           []Choice `json:"choices,omitempty"`
    Usage             *Usage   `json:"usage,omitempty"`

    // 错误信息
    Error *ResponseError `json:"error,omitempty"`

    // 内部字段
    Timestamp time.Time `json:"-"`
    Done      bool      `json:"-"`
    IsPartial bool      `json:"-"`
}

// ResponseError 表示 API 级别的错误
type ResponseError struct {
    Message string    `json:"message"`
    Type    ErrorType `json:"type"`
    Param   string    `json:"param,omitempty"`
    Code    string    `json:"code,omitempty"`
}

// Usage 表示 token 用量信息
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

对于 OpenAI-compatible 服务，返回中的 `completion_tokens_details.reasoning_tokens` 会映射到 `Usage.CompletionTokensDetails.ReasoningTokens`。当服务方没有消耗或没有上报 reasoning tokens 时，该值可能为 `0`；如果希望 reasoning 模型进入推理行为，请按模型能力设置 `ReasoningEffort` 和/或 `ThinkingEnabled`。

对于 Gemini，流式和非流式响应中的 `usageMetadata.thoughtsTokenCount` 均会映射到 `Usage.CompletionTokensDetails.ReasoningTokens`。流式最终用量保留各分块中最新的非零 token 计数，包括缓存和推理 token；尾随分块未携带用量时会保留之前的计数。

## OpenAI Model

### 模型名称参数

使用 `openai.New(name string, opts ...Option)` 创建 OpenAI 模型实例时，第一个参数是实际发送给 OpenAI API 的模型名称，作为告诉 API 使用哪个语言模型的**特定模型标识符**。

由于框架支持与 OpenAI API 兼容的不同模型，您可以从各种模型提供商获取基础 URL、API 密钥和模型名称：

**1. OpenAI 官方**

- 基础 URL：`https://api.openai.com/v1`
- 模型名称：`gpt-4o`、`gpt-4o-mini` 等

**2. DeepSeek**

- 基础 URL：`https://api.deepseek.com`
- 模型名称：`deepseek-v4-flash`、`deepseek-v4-pro`

`deepseek-chat` 和 `deepseek-reasoner` 是兼容旧版本的别名，新的代码建议优先使用明确的 DeepSeek v4 模型名称。

**3. 腾讯混元**

- 基础 URL：`https://api.hunyuan.cloud.tencent.com/v1`
- 模型名称：`hunyuan-2.0-thinking-20251109`、`hunyuan-2.0-instruct-20251111` 等

**4. Requesty**

- 基础 URL：`https://router.requesty.ai/v1`
- 鉴权：通过 `REQUESTY_API_KEY` 传入 bearer key
- 模型名称：`provider/model`，例如 `openai/gpt-4o-mini`（可在 <https://app.requesty.ai/router/list> 浏览可用模型）

可运行示例见 `examples/model/requesty`。

**5. 其他提供商**

- **Qwen**：基础 URL `https://dashscope.aliyuncs.com/compatible-mode/v1`，模型名称：各种 Qwen 模型

OpenAI Model 用于对接 OpenAI 及其兼容平台，支持流式输出、多模态与高级参数配置，并提供丰富的回调机制、批量处理与重试能力，同时可灵活设置自定义 HTTP Header.

### 配置方式

#### 环境变量方式

```bash
export OPENAI_API_KEY="your-api-key"
export OPENAI_BASE_URL="https://api.openai.com" # 可选配置，默认为此 BASE URL
```

#### 代码方式

```go
import "trpc.group/trpc-go/trpc-agent-go/model/openai"

m := openai.New(
    "gpt-4o",
    openai.WithAPIKey("your-api-key"),
    openai.WithBaseURL("https://api.openai.com"), // 可选配置，默认为此 BASE URL
)
```

### 直接使用 Model

```go
import (
    "context"
    "fmt"

    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

func main() {
    // 创建模型实例
    llm := openai.New("deepseek-v4-flash")

    // 构建请求
    temperature := 0.7
    maxTokens := 1000

    request := &model.Request{
        Messages: []model.Message{
            model.NewSystemMessage("你是一个专业的AI助手。"),
            model.NewUserMessage("介绍一下Go语言的并发特性。"),
        },
        GenerationConfig: model.GenerationConfig{
            Temperature: &temperature,
            MaxTokens:   &maxTokens,
            Stream:      false,
        },
    }

    // 调用模型
    ctx := context.Background()
    responseChan, err := llm.GenerateContent(ctx, request)
    if err != nil {
        fmt.Printf("系统错误: %v\n", err)
        return
    }

    // 处理响应
    for response := range responseChan {
        if response.Error != nil {
            fmt.Printf("API错误: %s\n", response.Error.Message)
            return
        }

        if len(response.Choices) > 0 {
            fmt.Printf("回复: %s\n", response.Choices[0].Message.Content)
        }

        if response.Done {
            break
        }
    }
}
```

对于非流式 OpenAI 兼容调用，如果 HTTP 200 响应的整个 JSON 响应体是 `null`，
框架会通过 `Response.Error` 报告错误，其中 `Type` 为 `model.ErrorTypeAPIError`，
`Done` 为 `true`。这适用于 `GenerateContent` 和 `GenerateContentIter`，
此类无效响应不会触发 chat response callback。合法响应中的 `message.content: null`
（例如工具调用响应）不受影响。

### 结构化输出

直接调用 `model.GenerateContent` 时，可以用 `model.NewRequest` 和
`model.WithStructuredOutputJSON` 从 Go 结构体自动生成 JSON schema，并传给支持
provider-native structured output 的模型适配器。

```go
type StageParseResult struct {
    Stage  string `json:"stage"`
    Reason string `json:"reason"`
}

request := model.NewRequest(
    []model.Message{
        model.NewUserMessage("分析当前用户意图属于哪个阶段。"),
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

`WithStructuredOutputJSON` 只负责配置模型请求；直接使用 `model` 包时，最终响应仍在
`model.Response` 中，需要调用方自行解析 JSON。若已经有手写 schema，也可以直接设置
`request.StructuredOutput`。

### 流式输出

```go
// 流式请求配置
request := &model.Request{
    Messages: []model.Message{
        model.NewSystemMessage("你是一个创意故事讲述者。"),
        model.NewUserMessage("写一个关于机器人学习绘画的短故事。"),
    },
    GenerationConfig: model.GenerationConfig{
        Stream: true,  // 启用流式输出
    },
}

// 处理流式响应
responseChan, err := llm.GenerateContent(ctx, request)
if err != nil {
    return err
}

for response := range responseChan {
    if response.Error != nil {
        fmt.Printf("错误: %s", response.Error.Message)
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

### 高级参数配置

```go
// 使用高级生成参数
temperature := 0.3
maxTokens := 2000
topP := 0.9
presencePenalty := 0.2
frequencyPenalty := 0.5
reasoningEffort := "high"

request := &model.Request{
    Messages: []model.Message{
        model.NewSystemMessage("你是一个专业的技术文档撰写者。"),
        model.NewUserMessage("解释微服务架构的优缺点。"),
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

### 多模态内容

```go
// 读取图像文件
imageData, _ := os.ReadFile("image.jpg")

// 创建多模态消息
request := &model.Request{
    Messages: []model.Message{
        model.NewSystemMessage("你是一个图像分析专家。"),
        {
            Role: model.RoleUser,
            ContentParts: []model.ContentPart{
                {
                    Type: model.ContentTypeText,
                    Text: stringPtr("这张图片中有什么?"),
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

### 高级功能

#### 1. 回调函数

```go
// 设置请求前回调函数
model := openai.New("deepseek-v4-flash",
    openai.WithChatRequestCallback(func(ctx context.Context, req *openai.ChatCompletionNewParams) {
        // 请求发送前被调用
        log.Printf("发送请求: 模型=%s, 消息数=%d", req.Model, len(req.Messages))
    }),

    // 设置响应回调函数（非流式）
    openai.WithChatResponseCallback(func(ctx context.Context,
        req *openai.ChatCompletionNewParams,
        resp *openai.ChatCompletion) {
        // 收到完整响应时调用
        log.Printf("收到响应: ID=%s, 使用Token=%d",
            resp.ID, resp.Usage.TotalTokens)
    }),

    // 设置流式响应回调函数
    openai.WithChatChunkCallback(func(ctx context.Context,
        req *openai.ChatCompletionNewParams,
        chunk *openai.ChatCompletionChunk) {
        // 收到每个流式响应块时调用
        log.Printf("收到流式块: ID=%s", chunk.ID)
    }),

    // 设置流式完成回调函数
    openai.WithChatStreamCompleteCallback(func(ctx context.Context,
        req *openai.ChatCompletionNewParams,
        acc *openai.ChatCompletionAccumulator,
        streamErr error) {
        // 流式响应完全结束时调用（成功或失败）
        if streamErr != nil {
            log.Printf("流式响应失败: %v", streamErr)
        } else {
            log.Printf("流式响应完成: 原因=%s",
                acc.Choices[0].FinishReason)
        }
    }),
)
```

非流式 `WithChatResponseCallback` 如果修改 prompt 或缓存 token 计数，
`Usage.PromptCacheAccounting` 会保持未声明状态，遥测按旧版兼容逻辑处理，
不再假定修改后的计数仍采用服务方原始口径。只读回调，以及仅修改输出 token、
总 token 或响应内容的回调，仍保留服务方口径。此行为同时适用于
`GenerateContent` 和 `GenerateContentIter`。如果需要在重写 usage 后明确声明
口径，可以在接收框架 `model.Response` 的模型 `AfterModel` 回调中设置
`PromptCacheAccounting`。

##### 流式工具调用索引兼容

OpenAI-compatible adapter 会在累积前修正负数 `tool_calls[].index`，无需
升级 SDK。单个工具调用的 `-1` 索引会归零，与新版 OpenAI Go SDK 的兼容
逻辑一致。混合或冲突索引会被分配到不同的非负索引，并通过服务方原始索引
到累积索引的映射跟踪后续分片。因此，即使合法索引晚于负索引出现，省略 ID
的续片也能归属到正确的工具调用。映射按 choice 隔离；合法索引不与已分配
索引冲突时会保留。
因负索引调用而发生重映射的调用，会在后续冲突中保留这一来源信息，避免将
其他服务方索引的新调用误并入已有调用。
已知 ID 可以在不同索引上建立别名。若新的 ID 随后使用该别名索引声明调用，
新调用会接管该别名；原调用保留已分配索引，仍可通过 ID 续接。
别名索引上的分片若携带函数名但没有 ID，会按原始显式索引回退处理，避免将
先于 ID 到达的名称拼到别名所属的旧调用中；后续 ID 和参数续片沿用新映射。
仅携带参数的续片在别名被其他调用接管前，仍可沿别名续接。
缺失或为 null 的索引不会建立服务方索引映射。适配器优先匹配已知 ID；否则，
若只有一个身份兼容的已有调用，续片会归入该调用，即使其索引不为零；无法
唯一匹配时仍回退到零。对于显式索引，没有对应映射时，身份兼容的元数据或
参数续片仍可沿用已分配的非负索引，包括延迟到达的名称、ID 和分片传输的
函数名。
对于交错的多个工具调用，服务方仍需提供能明确区分调用的索引或 ID；缺失 ID
且索引缺失或由多个调用共用时，没有足够信息从多个候选中还原分片所属调用。

##### 自定义流式 Usage 聚合

OpenAI-compatible adapter 默认会请求流式 usage，并聚合服务方返回的
usage chunk。大多数应用应保留这一行为。只有兼容服务方对 usage chunk
采用了非标准语义时，才需要配置 `WithAccumulateChunkTokenUsage`。该 option
只影响流式 chunk 的聚合；非流式 usage 直接来自完整响应。

###### `WithAccumulateChunkTokenUsage` 的执行方式

配置后，回调会按顺序处理每个流式 chunk。回调签名是：

```go
func(current model.Usage, delta model.Usage) model.Usage
```

| 参数 | 含义 |
| --- | --- |
| `current` | 处理当前 chunk 之前的累计状态 |
| `delta` | 当前 chunk 携带的 `Usage` |
| 返回值 | 处理当前 chunk 之后要保存的完整状态 |

对于每个 chunk，OpenAI-compatible adapter 会先让上游 SDK 聚合这个 chunk。
如果配置了自定义回调，adapter 随后会还原出处理该 chunk 之前的 usage 状态，
把当前 chunk 的 usage 映射成 `delta`，调用回调，再用回调返回值整体替换 SDK
accumulator 中的 usage。因此，下一个 chunk 看到的 `current` 就是上一次的
返回值，最终模型响应拿到的是最后一次返回值。

`delta` 只是 API 中的参数名，不代表服务方一定发送了数学意义上的增量。
它可能是真正的增量、截至当前的累计总量、最后一次完整总量，也可能是空值，
具体取决于服务方。

回调返回值会整体替换累计后的 `model.Usage`。返回值中没有填写的字段，
不会自动从 `current` 或 `delta` 补回。

`PromptCacheAccounting` 也遵循这个规则：adapter 会将返回的口径保留在下一次
`current` 和最终响应中。如果回调把 `PromptTokens` 转换成未缓存的输入量，
应在返回值中设置 `PromptCacheAccountingExclusive`。空值或未知口径走旧版
遥测兼容逻辑，adapter 不会将其覆盖为 `PromptCacheAccountingInclusive`。
中间响应仍使用服务方原始的计数和口径。

标准 OpenAI-compatible stream 的原始内容 chunk 中，`usage` 为 `null`。
adapter 在调用回调前，会把这个空值映射为零值 `model.Usage`。最后的
usage-only chunk 才包含完整总量：

```text
原始内容 chunk:     usage = null
回调收到的内容 chunk: delta = model.Usage{}
原始最后一个 chunk:  usage = {prompt: 100, completion: 20, total: 120, cached: 80}
回调收到的最后 chunk: delta = {prompt: 100, completion: 20, total: 120, cached: 80}
```

默认聚合器可以直接处理这种形态，不需要自定义 accumulator。

###### `model.Usage` 字段说明

Accumulator 保存的是一个完整的 `model.Usage`：

| 字段 | 含义 |
| --- | --- |
| `PromptTokens` | 服务方上报的本次请求输入 token 总量。缓存命中的输入 token 通常已经包含在该值中，不应再次相加 |
| `CompletionTokens` | 服务方上报的模型输出 token 总量 |
| `TotalTokens` | 服务方上报的总 token，通常等于 prompt 加 completion |
| `PromptTokensDetails.CachedTokens` | OpenAI-compatible Prompt Cache 命中的输入 token，通常是 `PromptTokens` 的子集 |
| `PromptTokensDetails.CacheCreationTokens` | 写入/创建缓存的输入 token。OpenAI-compatible 适配器按 `cache_write_tokens` → `cache_creation_tokens` → `cache_creation_input_tokens` 取首个正值，先查 `prompt_tokens_details`（Responses API 为 `input_tokens_details`，并优先使用原生 `cache_write_tokens` 字段），再回退顶层 `usage`；Anthropic/Bedrock 则映射其原生缓存写入字段 |
| `PromptTokensDetails.CacheReadTokens` | 从显式缓存中读取的 token。OpenAI-compatible 适配器仅从 `prompt_tokens_details.cache_read_tokens`（Responses API 为 `input_tokens_details.cache_read_tokens`）读取，无顶层 `usage` 回退；Anthropic/Bedrock 则映射其原生缓存读字段 |
| `CompletionTokensDetails.ReasoningTokens` | Completion usage 中服务方上报的推理 token |
| `TimingInfo` | 可选的框架耗时信息，不属于计费 token |
| `TimingInfo.FirstTokenDuration` | 每次模型调用从请求开始到第一个有效 reasoning、content 或 tool-call chunk 的耗时，多个模型调用会累加 |
| `TimingInfo.ReasoningDuration` | 流式 reasoning 阶段的累计耗时；非流式请求无法精确计算区间，因此保持为零 |

这些字段组成 provider-agnostic 结构。
`WithAccumulateChunkTokenUsage` 属于 OpenAI-compatible adapter，因此回调
只会收到上游 OpenAI-compatible 响应和 adapter 映射支持的字段；其他服务方
专用字段保持为零。

OpenAI-compatible Chat Completions 适配器对 Prompt Cache 扩展字段的读取位置
与优先级如下（未上报这些字段的服务方对应值保持为 `0`）：

- **缓存读取**：仅从 `prompt_tokens_details.cache_read_tokens` 读取并映射到
  `PromptTokensDetails.CacheReadTokens`（不支持顶层 `usage` 回退）；标准
  `prompt_tokens_details.cached_tokens` 仍映射到 `PromptTokensDetails.CachedTokens`。
- **缓存写入**：按 `cache_write_tokens` → `cache_creation_tokens` →
  `cache_creation_input_tokens` 顺序取首个正整数，映射到
  `PromptTokensDetails.CacheCreationTokens`。同时上报的别名不会相加（例如
  `cache_write_tokens=256` 与 `cache_creation_tokens=128` 同时出现时取
  `256`），值为 0 的占位字段也不会遮蔽后续别名。先检查
  `prompt_tokens_details`，均无正值时再按相同顺序回退检查顶层 `usage`。
  Responses API 适配器在原生 `input_tokens_details.cache_write_tokens` 之后
  使用相同顺序。

流式响应中这两个计数与其他 token 字段一样按 chunk 累加；配置了
`WithAccumulateChunkTokenUsage` 回调时，最终值由回调的返回值决定，因此
上报累计快照的服务方可以保留最新一次快照。

结束标记之后的 usage-only chunk 仍会累加 token 计数，并在聚合后的响应中
保留各个 choice 最近一次非空的 `finish_reason`。

`TimingInfo` 包含 `FirstTokenDuration` 和 `ReasoningDuration`。框架会在
OpenAI chunk usage 聚合之外附加这些耗时，因此自定义 token accumulator
通常不需要创建或合并 `TimingInfo`。

Token 计数细节仍以具体服务方定义为准。例如，不应把 `CachedTokens` 再加到
`PromptTokens` 上，也不应在服务方没有要求时自行重算 `TotalTokens`。

###### 根据服务方选择聚合策略

先根据服务方的响应格式选择配置：

| 服务方响应格式 | 直接累加会重复计数吗 | 推荐配置 |
| --- | --- | --- |
| 最后的 usage-only chunk 包含完整总量 | 不会，之前的 chunk 不携带 usage | 使用默认聚合器 |
| 每个 usage chunk 都是独立增量 | 不会 | 使用默认聚合器 |
| usage chunk 是累计快照，或重复上报已经出现的字段 | 会 | 自定义“最新非零值”聚合器 |

对于累计快照或重复字段，保留最新的非零 usage。空 chunk 必须保留
`current`，否则最后一次有效 usage 后的空 chunk 可能把结果清零。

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

返回完整 `delta` 可以保留 `CachedTokens`、`ReasoningTokens` 等嵌套明细；
“空”的判断应覆盖服务方可能上报的每个字段。

选择自定义策略前，应检查服务方一次完整请求的原始 chunk，确认 usage
究竟是增量还是累计值，以及是否存在最后的 usage-only chunk。

##### 通过回调动态修改请求体

`WithChatRequestCallback` 接收 `*openai.ChatCompletionNewParams` 指针，
允许在每次请求发送前动态添加或修改 HTTP 请求体中的字段。可以通过
`SetExtraFields` 注入自定义 JSON 字段：

```go
import (
    "context"

    openai "github.com/openai/openai-go"
    oaimodel "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

model := oaimodel.New("deepseek-v4-flash",
    oaimodel.WithChatRequestCallback(func(ctx context.Context, req *openai.ChatCompletionNewParams) {
        // 根据运行时上下文动态设置额外字段
        userID, _ := ctx.Value("user_id").(string)
        req.SetExtraFields(map[string]any{
            "user":            userID,
            "custom_metadata": map[string]string{"session_id": "abc"},
        })
    }),
)
```

**请求体自定义方式的区别**：

| 维度 | `WithExtraFields` | `agent.WithModelRequestExtraFields` | 回调中 `SetExtraFields` |
| --- | --- | --- | --- |
| 设置时机 | 创建模型时一次性设置 | 单次 `runner.Run(...)` 调用时设置 | 每次模型请求发送前调用 |
| 动态性 | 仅支持静态值 | 适合运行时已知的动态值 | 可基于 `ctx` 或运行时状态动态设置 |
| 实现机制 | 通过 `openaiopt.WithJSONSet`（RequestOption 层）注入 | 写入 `model.Request.ExtraFields`，再由支持的 adapter 注入 | 设置在 `ChatCompletionNewParams` 结构体上（序列化层） |
| 同名 key 冲突 | 会被请求级 extra fields 覆盖 | 优先级高于模型级 extra fields | 如果存在同名 key，会被 RequestOption 层的 extra fields 覆盖 |

当多种方式使用**不同的 key** 时，所有字段都会出现在最终的 JSON body 中，
互不干扰。当它们设置了**相同的 key** 时，在 OpenAI 兼容 adapter 中，
通过 `agent.WithModelRequestExtraFields` 传入的请求级 extra fields 优先生效。

##### 从 Runner 传递请求级 extra fields

如果某个供应商的顶层请求体字段需要随每次 `runner.Run(...)` 动态变化，
可以使用 `agent.WithModelRequestExtraFields`。例如 OpenAI 兼容接口中的
`prompt_cache_key`：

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

如果供应商同时要求同一会话携带请求体缓存键和路由 Header，可以组合使用
请求级 extra fields 与请求级 headers：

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

该选项会作用于本次运行中创建的每一次模型调用，包括普通 LLM Agent、
Graph LLM 节点，以及经由 failover 或 hedge model 路由的请求。内置 OpenAI
和 HuggingFace/OpenAI 兼容 adapter 会把这些字段合并到顶层 JSON 请求体中。
其他供应商 adapter 默认不会使用该字段，除非后续显式增加对应的供应商映射。

#### 2. 模型切换（Model Switching）

模型切换允许在运行时动态更换 Agent 使用的 LLM 模型。本小节展示 OpenAI 及其兼容模型实例在 Agent 级别和请求级别的静态切换用法。如果需要在同一次 `runner.Run(...)` 内对每次 LLM 调用分别选择模型，可以使用 [ModelSelector](#modelselector)。

##### Agent 级别切换

Agent 级别切换会改变 Agent 的默认模型，影响所有后续请求。

###### 方式一：直接设置模型实例

通过 `SetModel` 方法直接传入模型实例：

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

// 创建 Agent.
agent := llmagent.New("my-agent",
    llmagent.WithModel(openai.New("gpt-4o-mini")),
)

// 切换到其他模型.
agent.SetModel(openai.New("gpt-4o"))
```

**使用场景**：

```go
// 根据任务复杂度选择模型.
if isComplexTask {
    agent.SetModel(openai.New("gpt-4o"))  // 使用强大模型.
} else {
    agent.SetModel(openai.New("gpt-4o-mini"))  // 使用快速模型.
}
```

###### 方式二：按名称切换模型

通过 `WithModels` 预注册多个模型，然后使用 `SetModelByName` 按名称切换：

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

// 创建多个模型实例.
strong := openai.New("gpt-4o")
fast := openai.New("gpt-4o-mini")

// 创建 Agent 时注册所有模型.
agent := llmagent.New("my-agent",
    llmagent.WithModels(map[string]model.Model{
        "smart": strong,
        "fast":  fast,
    }),
    llmagent.WithModel(fast), // 指定初始模型.
    llmagent.WithInstruction("你是一个智能助手。"),
)

// 运行时按名称切换模型.
err := agent.SetModelByName("smart")
if err != nil {
    log.Fatal(err)
}

// 切换到其他模型.
err = agent.SetModelByName("fast")
if err != nil {
    log.Fatal(err)
}
```

**使用场景**：

```go
// 根据用户等级选择模型.
modelName := "fast" // 默认使用快速模型.
if user.IsPremium() {
    modelName = "smart" // 付费用户使用高级模型.
}
if err := agent.SetModelByName(modelName); err != nil {
    log.Printf("切换模型失败: %v", err)
}

// 根据时间段选择模型（成本优化）.
hour := time.Now().Hour()
if hour >= 22 || hour < 8 {
    // 夜间使用快速模型.
    agent.SetModelByName("fast")
} else {
    // 白天使用智能模型.
    agent.SetModelByName("smart")
}
```

##### 请求级别切换

请求级别切换允许为单次请求临时指定模型，不影响 Agent 的默认模型和其他请求。这对于需要针对特定任务使用不同模型的场景非常有用。

###### 方式一：使用 WithModel 选项

通过 `agent.WithModel` 为单次请求指定模型实例：

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

// 为这次请求使用特定模型.
eventChan, err := runner.Run(ctx, userID, sessionID, message,
    agent.WithModel(openai.New("gpt-4o")),
)
```

###### 方式二：使用 WithModelName 选项（推荐）

通过 `agent.WithModelName` 为单次请求指定预注册的模型名称：

```go
// 创建 Agent 时预注册多个模型.
agent := llmagent.New("my-agent",
    llmagent.WithModels(map[string]model.Model{
        "smart":  openai.New("gpt-4o"),
        "fast":   openai.New("gpt-4o-mini"),
        "vision": openai.New("gpt-4o"),
    }),
    llmagent.WithModel(openai.New("gpt-4o-mini")), // 默认模型.
)

runner := runner.NewRunner("app", agent)

// 为这次请求临时使用 "smart" 模型.
eventChan, err := runner.Run(ctx, userID, sessionID, message,
    agent.WithModelName("smart"),
)

// 下一次请求仍然使用默认模型 "gpt-4o-mini".
eventChan2, err := runner.Run(ctx, userID, sessionID, message2)
```

**使用场景**：

```go
// 根据消息复杂度动态选择模型.
var opts []agent.RunOption
if isComplexQuery(message) {
    opts = append(opts, agent.WithModelName("smart")) // 复杂查询使用强大模型.
}

eventChan, err := runner.Run(ctx, userID, sessionID, message, opts...)

// 为特定任务使用专门的模型.
eventChan, err := runner.Run(ctx, userID, sessionID, visionMessage,
    agent.WithModelName("vision"),
)
```

##### 配置说明

**WithModels 选项**：

- 接受一个 `map[string]model.Model`，key 为模型名称，value 为模型实例
- 如果同时设置了 `WithModel` 和 `WithModels`，`WithModel` 指定初始模型
- 如果只设置了 `WithModels`，将使用 map 中的第一个模型作为初始模型（注意：map 遍历顺序不确定，建议明确指定初始模型）
- 保留名称：`__default__` 是框架内部使用的保留名称，建议不要使用

**SetModelByName 方法**：

- 参数：模型名称（字符串）
- 返回：如果模型名称不存在，返回错误
- 模型必须是通过 `WithModels` 预先注册的

**请求级别选项**：

- `agent.RunOptions.Model`：直接指定模型实例
- `agent.RunOptions.ModelName`：指定预注册的模型名称
- `agent.RunOptions.Stream`：覆盖是否使用流式输出（使用 `agent.WithStream(...)`）
- `agent.RunOptions.Instruction`：仅本次请求覆盖 Instruction（使用 `agent.WithInstruction(...)`）
- `agent.RunOptions.GlobalInstruction`：仅本次请求覆盖 Global Instruction（系统提示词，使用 `agent.WithGlobalInstruction(...)`）
- 优先级：`Model` > `ModelName` > Agent 默认模型
- 如果 `ModelName` 指定的模型不存在，将回退到 Agent 默认模型

你可以通过 `agent.WithStream(true)` 或 `agent.WithStream(false)` 在单次
请求中切换流式/非流式输出。

##### Agent 级别 vs 请求级别对比

| 特性     | Agent 级别切换              | 请求级别切换                   |
| -------- | --------------------------- | ------------------------------ |
| 影响范围 | 所有后续请求                | 仅当前请求                     |
| 使用方式 | `SetModel`/`SetModelByName` | `RunOptions.Model`/`ModelName` |
| 状态变化 | 改变 Agent 默认模型         | 不改变 Agent 状态              |
| 适用场景 | 全局策略调整                | 特定任务临时需求               |
| 并发影响 | 影响所有并发请求            | 不影响其他请求                 |
| 典型用例 | 用户等级、时间段策略        | 复杂查询、推理任务             |

##### Agent 级别切换方式对比

| 特性     | SetModel         | SetModelByName       |
| -------- | ---------------- | -------------------- |
| 使用方式 | 传入模型实例     | 传入模型名称         |
| 预注册   | 不需要           | 需要通过 WithModels  |
| 错误处理 | 无               | 返回 error           |
| 适用场景 | 简单切换         | 复杂场景，多模型管理 |
| 代码维护 | 需要持有模型实例 | 只需要记住名称       |

##### 重要说明

**Agent 级别切换**：

- **即时生效**：调用 `SetModel` 或 `SetModelByName` 后，下一次请求立即使用新模型
- **会话保持**：切换模型不会清除会话历史
- **配置独立**：每个模型保留自己的配置（温度、最大 token 等）
- **并发安全**：两种切换方式都是并发安全的

**请求级别切换**：

- **临时覆盖**：仅影响当前请求，不改变 Agent 的默认模型
- **优先级高**：请求级别的模型设置优先于 Agent 默认模型
- **无副作用**：不影响其他并发请求或后续请求
- **灵活组合**：可以与 Agent 级别切换配合使用

**按模型覆盖提示词（LLMAgent）**：

- 使用 `llmagent.WithModelInstructions` / `llmagent.WithModelGlobalInstructions` 按 `model.Info().Name` 覆盖提示词；未命中映射时回退到 Agent 默认提示词。
- 可运行示例见 [examples/model/promptmap](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/promptmap)。

##### 使用示例

完整的交互式示例请参考 [examples/model/switch](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/switch)，该示例演示了 Agent 级别和请求级别两种切换方式。

#### 3. 批量处理（Batch API）

Batch API 是一种异步批量处理技术，用于高效处理大量请求。该功能特别适用于需要处理大规模数据的场景，能够显著降低成本并提高处理效率。

##### 核心特性

- **异步处理**：批量请求异步处理，无需等待即时响应
- **成本优化**：通常比单独请求更具成本效益
- **灵活输入**：支持内联请求和文件输入两种方式
- **完整管理**：提供创建、查询、取消、列表等完整操作
- **结果解析**：自动下载和解析批处理结果

##### 快速开始

**创建批处理任务**：

```go
import (
    openaisdk "github.com/openai/openai-go"
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

// 创建模型实例
llm := openai.New("gpt-4o-mini")

// 准备批处理请求
requests := []*openai.BatchRequestInput{
    {
        CustomID: "request-1",
        Method:   "POST",
        URL:      string(openaisdk.BatchNewParamsEndpointV1ChatCompletions),
        Body: openai.BatchRequest{
            Messages: []model.Message{
                model.NewSystemMessage("你是一个有用的助手。"),
                model.NewUserMessage("你好"),
            },
        },
    },
    {
        CustomID: "request-2",
        Method:   "POST",
        URL:      string(openaisdk.BatchNewParamsEndpointV1ChatCompletions),
        Body: openai.BatchRequest{
            Messages: []model.Message{
                model.NewSystemMessage("你是一个有用的助手。"),
                model.NewUserMessage("介绍一下 Go 语言"),
            },
        },
    },
}

// 创建批处理任务
batch, err := llm.CreateBatch(ctx, requests,
    openai.WithBatchCreateCompletionWindow("24h"),
)
if err != nil {
    log.Fatal(err)
}

fmt.Printf("批处理任务已创建: %s\n", batch.ID)
```

##### 批处理操作

**查询批处理状态**：

```go
// 获取批处理详情
batch, err := llm.RetrieveBatch(ctx, batchID)
if err != nil {
    log.Fatal(err)
}

fmt.Printf("状态: %s\n", batch.Status)
fmt.Printf("总请求数: %d\n", batch.RequestCounts.Total)
fmt.Printf("已完成: %d\n", batch.RequestCounts.Completed)
fmt.Printf("失败: %d\n", batch.RequestCounts.Failed)
```

**下载和解析结果**：

```go
// 下载输出文件
if batch.OutputFileID != "" {
    text, err := llm.DownloadFileContent(ctx, batch.OutputFileID)
    if err != nil {
        log.Fatal(err)
    }

    // 解析批处理输出
    entries, err := llm.ParseBatchOutput(text)
    if err != nil {
        log.Fatal(err)
    }

    // 处理每个结果
    for _, entry := range entries {
        fmt.Printf("[%s] 状态码: %d\n", entry.CustomID, entry.Response.StatusCode)
        if len(entry.Response.Body.Choices) > 0 {
            content := entry.Response.Body.Choices[0].Message.Content
            fmt.Printf("内容: %s\n", content)
        }
        if entry.Error != nil {
            fmt.Printf("错误: %s\n", entry.Error.Message)
        }
    }
}
```

**取消批处理任务**：

```go
// 取消正在进行的批处理
batch, err := llm.CancelBatch(ctx, batchID)
if err != nil {
    log.Fatal(err)
}

fmt.Printf("批处理任务已取消: %s\n", batch.ID)
```

**列出批处理任务**：

```go
// 列出批处理任务（支持分页）
page, err := llm.ListBatches(ctx, "", 10)
if err != nil {
    log.Fatal(err)
}

for _, batch := range page.Data {
    fmt.Printf("ID: %s, 状态: %s\n", batch.ID, batch.Status)
}
```

##### 配置选项

**全局配置**：

```go
// 在创建模型时配置批处理默认参数
llm := openai.New("gpt-4o-mini",
    openai.WithBatchCompletionWindow("24h"),
    openai.WithBatchMetadata(map[string]string{
        "project": "my-project",
        "env":     "production",
    }),
    openai.WithBatchBaseURL("https://custom-batch-api.com"),
)
```

**请求级配置**：

```go
// 在创建批处理时覆盖默认配置
batch, err := llm.CreateBatch(ctx, requests,
    openai.WithBatchCreateCompletionWindow("48h"),
    openai.WithBatchCreateMetadata(map[string]string{
        "priority": "high",
    }),
)
```

##### 工作原理

Batch API 的执行流程：

```text
1. 准备批处理请求（BatchRequestInput 列表）
2. 验证请求格式和 CustomID 唯一性
3. 生成 JSONL 格式的输入文件
4. 上传输入文件到服务端
5. 创建批处理任务
6. 异步处理请求
7. 下载输出文件并解析结果
```

关键设计：

- **CustomID 唯一性**：每个请求必须有唯一的 CustomID 用于匹配输入输出
- **JSONL 格式**：批处理使用 JSONL（JSON Lines）格式存储请求和响应
- **异步处理**：批处理任务在后台异步执行，不阻塞主流程
- **完成窗口**：可配置批处理的完成时间窗口（如 24h）

##### 使用场景

- **大规模数据处理**：需要处理数千或数万条请求
- **离线分析**：非实时的数据分析和处理任务
- **成本优化**：批量处理通常比单独请求更经济
- **定时任务**：定期执行的批量处理作业

##### 使用示例

完整的交互式示例请参考 [examples/model/batch](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/batch)。

#### 4. 重试机制（Retry）

重试机制是一种自动错误恢复技术，用于在请求失败时自动重试。该功能由底层 OpenAI SDK 提供，框架通过配置选项将重试参数传递给 SDK。

##### 超时与 deadline

一次模型请求的生命周期通常受到两类独立限制：

- 调用方 `ctx` 的 deadline（例如 Runner 的最大运行时长，或 `context.WithTimeout`）。
- 通过 `openaiopt.WithRequestTimeout` 配置的 OpenAI 请求超时。

最终生效的上限取两者更早者：

- effective_deadline = min(ctx_deadline, request_timeout)

重要说明：

- `github.com/openai/openai-go` 默认不硬编码超时。如果你在日志里看到超时，通常来自上游的 deadline（网关/调用方 context）或者自己配置了 `WithRequestTimeout`。
- 如果预期请求耗时较长（流式输出、大 prompt、工具调用、推理模型等），建议将 `WithRequestTimeout` 配置到与你的服务 deadline 和服务质量目标（SLO）一致。

##### 核心特性

- **自动重试**：SDK 自动处理可重试的错误
- **智能退避**：遵循 API 的 `Retry-After` 头或使用指数退避
- **可配置性**：支持自定义最大重试次数和超时时间
- **零维护**：无需自定义重试逻辑，由成熟的 SDK 处理

##### 快速开始

**基础配置**：

```go
import (
    "time"

    openaiopt "github.com/openai/openai-go/option"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

// 创建带重试配置的模型实例
llm := openai.New("gpt-4o-mini",
    openai.WithOpenAIOptions(
        openaiopt.WithMaxRetries(3),
        openaiopt.WithRequestTimeout(30*time.Second),
    ),
)
```

##### 可重试的错误

OpenAI SDK 自动重试以下错误：

- **408 Request Timeout**：请求超时
- **409 Conflict**：冲突错误
- **429 Too Many Requests**：速率限制
- **500+ Server Errors**：服务器内部错误（5xx）
- **网络连接错误**：无响应或连接失败

**注意**：SDK 默认最大重试次数为 2 次。这表示初始请求失败后最多再重试
2 次，因此一次调用默认最多会发起 3 次 HTTP 请求。`openaiopt.WithMaxRetries(n)`
中的 `n` 指重试次数，不是总请求次数；设置为 `0` 可关闭 SDK 自动重试，
只发送初始请求。

##### 重试策略

**标准重试**：

```go
// 适用于大多数场景的标准配置
llm := openai.New("gpt-4o-mini",
    openai.WithOpenAIOptions(
        openaiopt.WithMaxRetries(3),
        openaiopt.WithRequestTimeout(30*time.Second),
    ),
)
```

**速率限制优化**：

```go
// 针对速率限制场景的优化配置
llm := openai.New("gpt-4o-mini",
    openai.WithOpenAIOptions(
        openaiopt.WithMaxRetries(5),  // 更多重试次数
        openaiopt.WithRequestTimeout(60*time.Second),  // 更长超时
    ),
)
```

**快速失败**：

```go
// 需要快速失败的场景
llm := openai.New("gpt-4o-mini",
    openai.WithOpenAIOptions(
        openaiopt.WithMaxRetries(1),  // 最少重试
        openaiopt.WithRequestTimeout(10*time.Second),  // 短超时
    ),
)
```

**关闭重试**：

```go
// 需要完全关闭 SDK 自动重试的场景
llm := openai.New("gpt-4o-mini",
    openai.WithOpenAIOptions(
        openaiopt.WithMaxRetries(0),  // 不重试，只发起一次请求
        openaiopt.WithRequestTimeout(10*time.Second),
    ),
)
```

##### 工作原理

重试机制的执行流程：

```text
1. 发送请求到 LLM API
2. 如果请求失败且错误可重试：
   a. 检查是否达到最大重试次数
   b. 根据 Retry-After 头或指数退避计算等待时间
   c. 等待后重新发送请求
3. 如果请求成功或不可重试，返回结果
```

关键设计：

- **SDK 级实现**：重试逻辑完全由 OpenAI SDK 处理
- **配置传递**：框架通过 `WithOpenAIOptions` 传递配置
- **智能退避**：优先使用 API 返回的 `Retry-After` 头
- **透明处理**：对应用层透明，无需额外代码

##### 使用场景

- **生产环境**：提高服务可靠性和容错能力
- **速率限制**：自动处理 429 错误
- **网络不稳定**：应对临时网络故障
- **服务器错误**：处理临时的服务端问题

##### 重要说明

- **无框架重试**：框架本身不实现重试逻辑
- **客户端级重试**：所有重试由 OpenAI 客户端处理
- **配置透传**：使用 `WithOpenAIOptions` 配置重试行为
- **关闭重试**：设置 `openaiopt.WithMaxRetries(0)` 可关闭 SDK 自动重试
- **自动处理**：速率限制（429）自动处理，无需额外代码

##### 使用示例

完整的交互式示例请参考 [examples/model/retry](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/retry)。

#### 5. 自定义 HTTP Header

在网关、专有平台或代理环境中，请求模型 API 往往需要额外的
HTTP Header（例如组织/租户标识、灰度路由、自定义鉴权等）。Model 模块
提供多种可靠方式添加 Header。

推荐顺序：

- 通过 `openai.WithHeaders` 快速追加静态 Header（简便）
- 通过 `agent.WithModelRequestHeaders` 设置请求级 Header（适合
  `runner.Run(...)` 调用中按用户、会话或租户变化的 Header）
- 通过 OpenAI RequestOption 设置全局 Header（灵活、可组合中间件）
- 通过自定义 `http.RoundTripper` 注入（进阶、横切能力更强）

上述方式同样影响流式请求，因为底层使用的是同一个客户端。

##### 1. 使用 openai.WithHeaders 追加 Header

```go
import "trpc.group/trpc-go/trpc-agent-go/model/openai"

llm := openai.New("deepseek-v4-flash",
    openai.WithHeaders(map[string]string{
        "X-Custom-Header": "custom-value",
        "X-Request-ID":    "req-123",
    }),
)
```

##### 2. 从 Runner 传递请求级 Header

如果 Header 需要随每次 `runner.Run(...)` 动态变化，可以使用
`agent.WithModelRequestHeaders`。典型例子是供应商要求通过 `X-Session-ID`
把同一会话路由到同一推理实例。内置 OpenAI adapter 会在模型级 Header 之后
合并这些请求级 Header，因此同名 Header 以请求级值为准。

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

##### 3. 使用 OpenAI RequestOption 设置全局 Header

通过 `WithOpenAIOptions` 配合 `openaiopt.WithHeader` 或
`openaiopt.WithMiddleware`，可为底层 OpenAI 客户端发起的“每个请求”
注入 Header。

```go
import (
    openaiopt "github.com/openai/openai-go/option"
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

llm := openai.New("deepseek-v4-flash",
    // 若你的平台要求额外头部
    openai.WithOpenAIOptions(
        openaiopt.WithHeader("X-Custom-Header", "custom-value"),
        openaiopt.WithHeader("X-Request-ID", "req-123"),
        // 也可设置 User-Agent 或厂商特定头
        openaiopt.WithHeader("User-Agent", "trpc-agent-go/1.0"),
    ),
)
```

若需要按条件设置（例如仅对某些路径或依赖调用上下文值），可使用中间件：

```go
llm := openai.New("deepseek-v4-flash",
    openai.WithOpenAIOptions(
        openaiopt.WithMiddleware(
            func(r *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
                // 例：按上下文值设置“每次请求”的头部
                if v := r.Context().Value("x-request-id"); v != nil {
                    if s, ok := v.(string); ok && s != "" {
                        r.Header.Set("X-Request-ID", s)
                    }
                }
                // 或仅对对话补全接口生效
                if strings.Contains(r.URL.Path, "/chat/completions") {
                    r.Header.Set("X-Feature-Flag", "on")
                }
                return next(r)
            },
        ),
    ),
)
```

鉴权差异注意事项：

- OpenAI 风格：保留 `openai.WithAPIKey("sk-...")`，底层会设置
  `Authorization: Bearer ...`。
- Azure/部分 OpenAI 兼容：若要求 `api-key` 头部，则不要调用
  `WithAPIKey`，改为使用
  `openaiopt.WithHeader("api-key", "<key>")`。

##### 在中间件里打印原始 HTTP 请求与响应

你可以用 `openaiopt.WithMiddleware` 在最底层 HTTP 请求发出前/返回后打印
请求与响应。注意要做鉴权信息脱敏，并且避免误伤 `Body` 读取。

关键点：

- 读取 `req.Body`/`resp.Body` 会消耗流，必须在读取后恢复 `Body`。
- 流式响应（`text/event-stream`）不要读取响应体，跳过响应体打印，
  否则可能阻塞流式链路。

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
            func(req *http.Request, next openaiopt.MiddlewareNext) (*http.Response, error) {
                // 1. 读取 req.Body
                bodyBytes, err := io.ReadAll(req.Body)
                if err != nil {
                    return nil, err
                }
                // 2. 打印 req.Body
                log.DebugfContext(
                    req.Context(),
                    "Middleware req: %+v",
                    string(bodyBytes),
                )

                // 3. 重新赋值 req.Body（关键步骤）
                req.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))

                resp, err := next(req)
                if err != nil || resp == nil {
                    return resp, err
                }

                // 4. 流式响应跳过响应体打印
                contentType := resp.Header.Get("Content-Type")
                if strings.Contains(contentType, streamContentType) {
                    return resp, nil
                }

                // 5. 读取 resp.Body
                respBodyBytes, err := io.ReadAll(resp.Body)
                if err != nil {
                    return resp, err
                }
                // 6. 打印 resp.Body
                log.DebugfContext(
                    req.Context(),
                    "Middleware rsp: %+v",
                    string(respBodyBytes),
                )

                // 7. 重新赋值 resp.Body（关键步骤）
                resp.Body = io.NopCloser(bytes.NewBuffer(respBodyBytes))
                return resp, nil
            },
        ),
    ),
)
```


##### 4. 使用自定义 http.RoundTripper（进阶）

在 HTTP 传输层统一注入 Header，适合同时需要代理、TLS、自定义监控等
能力的场景。

```go
type headerRoundTripper struct{ base http.RoundTripper }

func (rt headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
    // 添加或覆盖头部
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

关于“每次请求”的头部：

- Agent/Runner 会把 `ctx` 透传至模型调用；中间件可从
  `req.Context()` 读取值，从而为“本次调用”注入头部。
- 对“对话补全”而言，目前未暴露单次调用级别的 BaseURL 覆盖；如需切
  换，请新建一个使用不同 BaseURL 的模型，或在中间件中修改 `r.URL`。

#### 6. Token 计数器（Token Counter）

Token 计数器用于估算文本内容的 token 数量。框架提供了 `SimpleTokenCounter` 作为默认实现，支持自定义 token 计数逻辑以满足不同场景的需求。

##### SimpleTokenCounter

`SimpleTokenCounter` 提供了一个非常粗略的 token 估算，基于 UTF-8 字符数量计算。它的特点是：

**核心特性：**

- **轻量级**：不依赖外部 tokenizer，仅使用字符长度估算
- **模型无关**：适用于所有 OpenAI 兼容的模型
- **多模态支持**：支持消息内容、推理内容（ReasoningContent）和工具调用

**估算原理：**

使用启发式规则：每 token 大约对应 `N` 个 UTF-8 字符，其中 `N` 可通过 `WithApproxRunesPerToken` 配置。这里的 `N` 是除数，不是乘数：

```text
estimatedTokens = countedUTF8Runes / N
```

因此 `WithApproxRunesPerToken(1.5)` 表示约 `1.5` 字符/token；如果传入 `2.0/3.0`，则表示约 `0.67` 字符/token，等价于约 `1.5` token/字符。

**使用方式：**

```go
import "trpc.group/trpc-go/trpc-agent-go/model"

// 使用默认配置（英文场景）
counter := model.NewSimpleTokenCounter()

// 针对中文场景调整（中文 token 密度更高）
counter := model.NewSimpleTokenCounter(
    model.WithApproxRunesPerToken(1.6),  // 约 1.6 字符/token
)

// 针对其他语言或特定模型调整
counter := model.NewSimpleTokenCounter(
    model.WithApproxRunesPerToken(3.5),  // 约 3.5 字符/token
)
```

**参数说明：**

**`WithApproxRunesPerToken(v float64)`**

- **作用**：设置每 token 大约对应的字符数
- **类型**：float64
- **默认值**：4.0（约每 4 个字符对应 1 个 token，适合英文场景）
- **值限制**：<= 0 的值会被忽略，保持默认值
- **计算方式**：估算 token 数 = 统计到的 UTF-8 字符数 / `v`；例如 `v=1.5` 才是约 `1.5` 字符/token

**常见语言的推荐值：**

| 语言/场景          | 推荐值 | 说明 |
| --------------- | ------- | ---- |
| 英文文本        | 4.0     | 默认值，适合英文单词和常见拉丁字符 |
| 中文文本        | 1.6-1.8  | 中文字符的 token 密度高于英文，建议使用较小的值 |
| 日文文本        | 2.0-2.5  | 日文字符 token 密度介于中英文之间 |
| 混合文本        | 3.0      | 中英混合场景的折中值 |

**重要提示：**

- **经验值**：上述推荐值为经验值，实际 token 数量取决于具体模型的 tokenizer 实现。
- **不确定场景**：如果您不确定语言混合或使用的模型特性，建议保留默认值（4.0）。
- **模型差异**：不同模型厂商（如 OpenAI、DeepSeek、混元）的 tokenizer 实现不同，可能需要调整此参数。
- **精度考虑**：`SimpleTokenCounter` 仅提供粗略估算。如果需要精确的 token 计算，建议使用模型提供商提供的 tokenizer API（如 OpenAI 的 tiktoken）。

**自定义 Token Counter**

如果 `SimpleTokenCounter` 的粗略估算不能满足需求，可以实现自定义的 `TokenCounter` 接口：

```go
import (
    "context"
    "fmt"
    "trpc.group/trpc-go/trpc-agent-go/model"
)

type MyCustomCounter struct{}

func (c *MyCustomCounter) CountTokens(ctx context.Context, message model.Message) (int, error) {
    // 计算消息内容、推理内容和工具调用的 token 数量
    total := 0

    // 处理主内容
    if len(message.Content) > 0 {
        total += len(message.Content)  // 示例：使用更精确的算法
    }

    // 处理推理内容
    if len(message.ReasoningContent) > 0 {
        total += len(message.ReasoningContent)
    }

    // 处理多模态内容
    for _, part := range message.ContentParts {
        if part.Text != nil {
            total += len(*part.Text)
        }
    }

    // 处理工具调用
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

// 在创建模型时使用自定义计数器
llm := openai.New("deepseek-v4-flash",
    openai.WithTokenCounter(&MyCustomCounter{}),
)
```

**在摘要器中使用 Token Counter**

`SimpleTokenCounter` 也可以与 `session/summary` 模块配合使用，用于控制摘要触发：

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/session/summary"
)

// 1. 创建针对中文优化的计数器
counter := model.NewSimpleTokenCounter(
    model.WithApproxRunesPerToken(1.6),  // 中文场景推荐值
)

// 2. 设置进程默认计数器；agent 显式配置的请求计数器优先
summary.SetTokenCounter(counter)

// 3. 创建摘要器
summarizer := summary.NewSummarizer(
    summaryModel,
    summary.WithTokenThreshold(4000),  // 阈值单位为估算 token 数
)
```

`summary.SetTokenCounter(...)` 配置摘要检查和摘要请求估算的进程默认计数器，
同时作为模型可见 request view 计数和 LLM 调用前摘要触发的默认值。Agent 显式
设置的 `WithContextCompactionTokenCounter(...)` 对该 agent 的请求计数优先，
关闭 context compaction 时也适用。进程默认值在每次评估时读取，因此后续更新
会影响已创建的 agent；`SetTokenCounter(nil)` 恢复内置 `SimpleTokenCounter`。
自定义计数器须支持并发调用。Tool result 压缩和模型层 token tailoring 保留独立
默认值，如需相同的估算口径，应为这些路径显式配置计数器。

#### 7. Token 裁剪（Token Tailoring）

Token Tailoring 是一种智能的消息管理技术，用于在消息超出模型上下文窗口限制时自动裁剪消息，确保请求能够成功发送到 LLM API。该功能特别适用于长对话场景，能够在保留关键上下文的同时，将消息列表控制在模型的 token 限制内。

Token Tailoring **默认关闭**。如需在请求发送给模型服务前自动裁剪消息，必须显式设置
`openai.WithEnableTokenTailoring(true)`。仅设置 `openai.WithMaxInputTokens(...)`
或 `openai.WithContextWindow(...)` 只会配置预算或窗口，不会开启裁剪。即使关闭裁剪，
其他框架流程仍可通过 `Model.InputTokenBudget` 和 `Model.Info` 读取这些配置。
会话摘要和上下文压缩需要单独配置。

**自动模式（推荐）**：

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model/openai"
)

// 只需启用 token tailoring，其他参数自动配置
model := openai.New("deepseek-v4-flash",
    openai.WithEnableTokenTailoring(true),
)
```

**高级模式**：

```go
// 自定义 token 限制和策略
model := openai.New("deepseek-v4-flash",
    openai.WithEnableTokenTailoring(true),               // 必需：启用 token tailoring
    openai.WithMaxInputTokens(10000),                    // 自定义 token 限制
    openai.WithTokenCounter(customCounter),              // 可选：自定义计数器
    openai.WithTailoringStrategy(customStrategy),        // 可选：自定义策略
)
```

**Token 计算公式**：

框架会根据模型的上下文窗口自动计算 `maxInputTokens`。对 OpenAI-compatible
模型，自动预算还会考虑本次请求的输出上限和工具定义：

> **Context Window 注册**
>
> Token 裁剪和会话摘要的 `WithContextThreshold` 都需要模型 context window。内置模型名会自动解析。Token 裁剪对未知模型名使用 128000 tokens 的 fallback。对于私有部署、租户自定义模型、endpoint ID 或更小的未知模型，优先使用模型实例配置，例如 `openai.WithContextWindow(32768)` 或统一入口的 `provider.WithContextWindow(32768)`；对于单次运行覆盖，使用 `agent.WithModelContextWindow(32768)`。只有当模型名在当前进程中有稳定全局含义时，才使用 `model.RegisterModelContextWindow("my-model", 32768)`。完整示例参见[会话摘要文档](session/summary.md)。

```text
outputReserve = max(ReserveOutputTokens, request.MaxTokens, request.ThinkingTokens)
safetyMargin = contextWindow × SafetyMarginRatio
calculatedMax = contextWindow - outputReserve - ProtocolOverheadTokens - safetyMargin
ratioLimit = contextWindow × MaxInputTokensRatio
messageBudget = min(max(min(calculatedMax, ratioLimit), InputTokensFloor), calculatedMax)
maxInputTokens = max(messageBudget - estimatedToolsTokens, 0)
```

例如 "gpt-4o"（contextWindow = 128000）：

```text
safetyMargin = 128000 × 0.10 = 12800 tokens
outputReserve = max(2048, request.MaxTokens, request.ThinkingTokens)
calculatedMax = 128000 - outputReserve - 512 - 12800
ratioLimit = 128000 × 1.0 = 128000 tokens
maxInputTokens = messageBudget - estimatedToolsTokens
```

如果显式设置了 `WithMaxInputTokens`，框架会保留该值作为配置的 messages 预算，
不会再从中扣除估算的 `Tools` schema 预算。该显式值仍会在应用输出预留和安全边际
后，被限制在 context-safe 的硬预算内。

**默认预算参数**：

框架使用以下默认值进行 token 分配（**建议保留默认值**）：

- **协议开销（ProtocolOverheadTokens）**: 512 tokens - 用于请求/响应格式化
- **输出预留（ReserveOutputTokens）**: 2048 tokens - 输出生成的最小预留；OpenAI-compatible 请求会在该值、`GenerationConfig.MaxTokens`、`GenerationConfig.ThinkingTokens` 中取最大值
- **输入最小值（InputTokensFloor）**: 1024 tokens - 确保模型正常处理
- **输出最小值（OutputTokensFloor）**: 已废弃，不再用于自动计算输出 `MaxTokens`
- **安全边际比例（SafetyMarginRatio）**: 10% - token 计数不准确的缓冲
- **最大输入比例（MaxInputTokensRatio）**: 100% - 上下文窗口的最大输入比例

**裁剪策略**：

框架提供了默认的裁剪策略，按优先级保留以下消息：

1. **系统消息**：最高优先级，始终保留
2. **最新用户消息**：确保当前对话轮次完整
3. **工具调用相关消息**：保持工具调用的上下文完整性
4. **历史消息**：根据剩余空间保留尽可能多的历史对话

**自定义裁剪策略**：

可以通过实现 `TailoringStrategy` 接口来自定义裁剪逻辑：

```go
type CustomStrategy struct{}

func (s *CustomStrategy) Tailor(
    ctx context.Context,
    messages []model.Message,
    maxTokens int,
    counter tokencounter.Counter,
) ([]model.Message, error) {
    // 实现自定义裁剪逻辑
    // 例如：只保留最近 N 轮对话
    return messages, nil
}

model := openai.New("deepseek-v4-flash",
    openai.WithEnableTokenTailoring(true),
    openai.WithTailoringStrategy(&CustomStrategy{}),
)
```

**进阶配置（自定义预算参数）**：

如果默认的 token 分配策略不满足您的需求，可以通过 `WithTokenTailoringConfig` 自定义预算参数。**注意：除非有特殊需求，否则建议保留默认值。**

```go
model := openai.New("deepseek-v4-flash",
    openai.WithEnableTokenTailoring(true),
    openai.WithTokenTailoringConfig(&model.TokenTailoringConfig{
        ProtocolOverheadTokens: 1024,   // 自定义协议开销
        ReserveOutputTokens:    4096,   // 自定义输出预留
        InputTokensFloor:       2048,   // 自定义输入最小值
        OutputTokensFloor:      512,    // 自定义输出最小值
        SafetyMarginRatio:      0.15,   // 自定义安全边际（15%）
        MaxInputTokensRatio:    0.90,   // 自定义最大输入比例（90%）
    }),
)
```

对于 Anthropic 模型，可以使用相同的配置：

```go
model := anthropic.New("claude-sonnet-4-0",
    anthropic.WithEnableTokenTailoring(true),
    anthropic.WithTokenTailoringConfig(&model.TokenTailoringConfig{
        SafetyMarginRatio: 0.15,  // 提高安全边际到 15%
    }),
)
```

#### 7. Variant 优化：平台特有行为适配

Variant 机制是 Model 模块的重要优化，用于处理不同 OpenAI 兼容平台的特有行为差异。通过指定不同的 Variant，框架能够自动适配各平台的 API 差异，包括文件处理和思考开关字段的序列化格式。

##### 7.1. 支持的 Variant 类型

框架目前支持以下 Variant：

**1. VariantOpenAI（默认）**

- 标准 OpenAI API 兼容行为
- 文件上传路径：`/openapi/v1/files`
- 文件用途：`user_data`
- 删除文件的 Http 请求方法：`DELETE`

**2. VariantHunyuan（混元）**

- 腾讯混元平台特有适配
- 文件上传路径：`/openapi/v1/files/uploads`
- 文件用途：`file-extract`
- 删除文件的 Http 请求方法：`POST`

**3. VariantDeepSeek**

- DeepSeek 平台适配
- 默认 BaseURL：`https://api.deepseek.com`
- API Key 环境变量名：`DEEPSEEK_API_KEY`
- 显式设置 `WithVariant(openai.VariantDeepSeek)`，或使用官方 DeepSeek API BaseURL 时，才会启用 DeepSeek 特有行为
- 按 [DeepSeek Chat Completions API](https://api-docs.deepseek.com/zh-cn/api/create-chat-completion) 文档定义，将 `GenerationConfig.MaxTokens` 序列化为 `max_tokens`；其他 variant 继续使用 `max_completion_tokens`
- 其他行为与标准 OpenAI 一致

**4. VariantQwen（千问）**

- 通义千问平台适配
- 默认 BaseURL：`https://dashscope.aliyuncs.com/compatible-mode/v1`
- API Key 环境变量名：`DASHSCOPE_API_KEY`
- 其他行为与标准 OpenAI 一致

**5. VariantGLM（智谱 GLM）**

- GLM OpenAI-compatible 接口适配
- 使用 GLM 的 `thinking` 对象格式序列化思考开关
- 当部分 GLM 网关把最终答案放在 `reasoning_content` 且 `content` 为空时，框架会将其回退为可见内容

**6. VariantKimi**

- Kimi 开放平台适配
- 默认 BaseURL：`https://api.moonshot.ai/v1`
- API Key 环境变量名：`MOONSHOT_API_KEY`
- 对官方 `api.moonshot.ai` 和 `api.moonshot.cn` host 自动推断
- 将思考开关序列化为 `{"thinking": {"type": "enabled"}}`
- 文件上传默认使用 `file-extract` purpose

**7. VariantMiniMax**

- MiniMax OpenAI 兼容接口适配
- 默认 BaseURL：`https://api.minimax.io/v1`
- API Key 环境变量名：`MINIMAX_API_KEY`
- 对官方 `api.minimax.io` 和 `api.minimaxi.com` host 自动推断
- 开启思考时序列化为 `{"thinking": {"type": "adaptive"}}`，关闭时序列化为 `{"thinking": {"type": "disabled"}}`
- 保持 MiniMax 原生 `<think>...</think>` 内容不变，以便工具调用间完整回传交错思考
- 文件上传和删除使用 MiniMax 的 `/v1/files/upload` 与 `/v1/files/delete` 接口，默认 purpose 为 `video_understanding`

##### 7.2. 使用方式

**使用示例**：

```go
import "trpc.group/trpc-go/trpc-agent-go/model/openai"

// 使用混元平台
model := openai.New("hunyuan-model",
    openai.WithBaseURL("https://your-hunyuan-api.com"),
    openai.WithAPIKey("your-api-key"),
    openai.WithVariant(openai.VariantHunyuan), // 关键：指定混元
)

// 使用 DeepSeek 平台
model := openai.New("deepseek-v4-flash",
    openai.WithBaseURL("https://api.deepseek.com/v1"),
    openai.WithAPIKey("your-api-key"),
    openai.WithVariant(openai.VariantDeepSeek), // 指定 DeepSeek
)

// 使用 Kimi 开放平台
model = openai.New("kimi-k2.6",
    openai.WithVariant(openai.VariantKimi), // 自动读取 MOONSHOT_API_KEY
)

// 使用 MiniMax OpenAI 兼容接口
model = openai.New("MiniMax-M3",
    openai.WithVariant(openai.VariantMiniMax), // 自动读取 MINIMAX_API_KEY
)
```

##### 7.3. Variant 的行为差异示例

**消息内容处理差异**：

```go
import "trpc.group/trpc-go/trpc-agent-go/model"

// 对于混元平台，文件 ID 会放在 extraFields 中而非 content parts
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

**环境变量自动配置**：

对于某些 Variant，框架支持自动从环境变量读取配置：

```bash
# DeepSeek 自动配置
export DEEPSEEK_API_KEY="your-api-key"
# 无需显式调用 WithAPIKey，框架会自动读取

# Kimi 自动配置
export MOONSHOT_API_KEY="your-api-key"

# MiniMax 自动配置
export MINIMAX_API_KEY="your-api-key"
```

```go
import "trpc.group/trpc-go/trpc-agent-go/model"

// DeepSeek 自动配置示例
model := openai.New("deepseek-v4-flash",
    openai.WithVariant(openai.VariantDeepSeek), // 自动读取 DEEPSEEK_API_KEY
)
```

##### 7.4. 思考开关与 Variant

`Variant` 和 `GenerationConfig.ThinkingEnabled` 负责不同的事情：

- `WithVariant(...)` 选择服务方协议，决定思考开关应使用哪个字段和 JSON 格式；
- `ThinkingEnabled` 决定是否显式开启或关闭思考。

仅设置 `Variant` **不会自动发送思考开关**。当 `ThinkingEnabled == nil` 时，框架不发送任何开关字段，由服务方使用默认值。即使某个服务方当前默认开启思考，如果调用方需要确定性行为，也应显式设置 `ThinkingEnabled`。

各 OpenAI-compatible Variant 的序列化结果如下：

| Variant | `ThinkingEnabled=true` 的请求字段 |
| --- | --- |
| `VariantOpenAI` | `"thinking_enabled": true` |
| `VariantDeepSeek` | `"thinking": {"type": "enabled"}` |
| `VariantHunyuan` | `"thinking": {"type": "enabled"}` |
| `VariantGLM` | `"thinking": {"type": "enabled"}` |
| `VariantQwen` | `"enable_thinking": true` |
| `VariantKimi` | `"thinking": {"type": "enabled"}` |
| `VariantMiniMax` | `"thinking": {"type": "adaptive"}` |

例如，通过官方 DeepSeek API 确定性地开启思考：

```go
thinking := true

llm := openai.New("deepseek-v4-flash",
    openai.WithBaseURL("https://api.deepseek.com"),
    openai.WithAPIKey("your-api-key"),
    openai.WithVariant(openai.VariantDeepSeek),
)

request := &model.Request{
    Messages: []model.Message{
        model.NewUserMessage("分析这个问题。"),
    },
    GenerationConfig: model.GenerationConfig{
        Stream:          true,
        ThinkingEnabled: &thinking,
    },
}
```

`ThinkingEnabled` 只适用于提供显式思考开关的模型；如果模型只支持推理预算，请改用 `ReasoningEffort`。对实现上述思考开关格式的外部服务，通常显式设置对应 `Variant` 和 `ThinkingEnabled` 即可。如果代理网关使用了不同字段或需要额外参数，可以通过 `openai.WithExtraFields(...)` 添加或覆盖服务方特有字段。

对于要求始终开启思考的 Kimi 模型，应省略 `ThinkingEnabled`。如需让
Kimi K2.6 在多轮对话间保留推理内容，可显式传入完整的服务方扩展：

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

对 MiniMax-M3，`ThinkingEnabled=false` 会发送
`thinking.type=disabled`；MiniMax M2.x 虽然接受该值，但仍会继续思考。
适配器有意不设置 `reasoning_split`：MiniMax 原生 OpenAI 格式会把推理保留在
assistant `content` 的 `<think>...</think>` 中，框架会在工具调用历史中原样保存。
返回工具结果前，不应删除 assistant 历史中的这些标签。服务方的多轮要求参见
[MiniMax OpenAI SDK 文档](https://platform.minimax.io/docs/api-reference/text-openai-api)。

#### 8. 流式工具调用增量：ShowToolCallDelta

默认情况下，OpenAI 适配层会**隐藏流式响应中的原始 `tool_calls` 分片**：

- 含有 `tool_calls` 但没有可见文本内容的 chunk 会在适配层被过滤；
- 工具调用会在内部累积，最终只在一次性汇总的响应中，通过
  `Response.Choices[0].Message.ToolCalls` 对外暴露；
- 这种行为适合只关心助手文本的普通聊天界面，避免在流中出现半截
  JSON 片段。

流式和非流式 Chat Completions 都会保留提供方返回的非空工具调用 ID。
如果 ID 缺失或为空，适配器会在调用完整后生成以 `auto_call_` 开头的 ID。
适配器使用不带填充的 Base32 对 UUID 编码，生成的 ID 含前缀共 36 个字符。
如果使用自定义网关，请确认它能接受历史消息中的这些 ID。插件可能在工具执行前改写 ID。

旧版使用调用在响应中的位置作为后缀，跨轮时可能重复。请直接使用最终调用的 ID
回填工具结果，避免从 ID 解析位置。

对于更高级的场景（例如：模型将文档正文写入工具入参的 JSON 字段，
前端希望“边生成边预览”正文），可以通过 `WithShowToolCallDelta`
打开原始工具调用增量：

```go
llm := openai.New(
    "gpt-4.1",
    openai.WithShowToolCallDelta(true), // 转发 tool_call 增量分片
)
```

当启用 `WithShowToolCallDelta(true)` 时：

- 含有 `tool_calls` 的流式 chunk 不再被适配层压制；
- 每个 chunk 会被转换为部分响应 `model.Response`，其中：
  - `Response.IsPartial == true`
  - `Response.Choices[0].Delta.ToolCalls` 中包含来自提供方的原始
    `tool_calls` 增量，并映射为 `model.ToolCall`：
    - `Type` 来自底层的 `type` 字段（例如 `"function"`）；
    - `Function.Name`、`Function.Arguments` 与原始工具名和
      JSON 字符串参数保持一致；
    - 分片中的 `ID` 可能为空。适配器补充的 ID 仅出现在最终的完整调用中。
- 最终汇总响应仍然会把合并后的工具调用放在
  `Response.Choices[0].Message.ToolCalls` 中，原有工具执行链路
  （例如 `FunctionCallResponseProcessor`）可以无缝复用。

典型的业务接入模式：

1. 在每个部分响应中读取
   `Response.Choices[0].Delta.ToolCalls[*].Function.Arguments`；
2. 同一响应内优先按 `Index` 分组，缺少索引时可用提供方返回的 ID，依次追加 `Arguments` 分片。
3. 当累积字符串构成合法 JSON 后，将其反序列化为业务结构体
   （例如 `{ "content": "..." }`），用于前端渐进式展示。

如果不需要在流式阶段解析工具入参，只关心最终调用结果，建议保持
`WithShowToolCallDelta` 的默认关闭状态，以避免处理部分 JSON 片段，
并保留默认的“仅流式输出助手文本”的简洁行为。

## OpenAI Responses API

使用 `model/openai/sdkv3/responses` 接入 OpenAI Responses API，支持对话、流式输出和函数调用。通过 `responses.New` 创建模型，再传给 `LLMAgent` 即可使用。

该适配器从独立的 `model/openai/sdkv3` Go 模块发布，要求 Go 1.25 或更高版本，目前固定使用 OpenAI Go SDK `v3.74.0`。`sdkv3` 路径表示 SDK 的主版本，适配器模块自身按 `v1.x` 发布。使用 Chat Completions 时，使用 `model/openai` 的 `openai.New`。

### 环境变量与最小集成

省略 `responses.WithAPIKey` 时，OpenAI SDK 读取 `OPENAI_API_KEY`。省略 `responses.WithBaseURL` 时，SDK 读取 `OPENAI_BASE_URL`，默认地址为 `https://api.openai.com/v1`。

下面的示例创建一个非流式聊天 Agent，并打印助手回复。使用 Runner 时，需持续读取事件通道直到关闭，或取消本次运行的 context。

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

未传入会话服务时，Runner 会创建内存会话，并在 `Close` 时关闭它。示例显式传入内存会话，生命周期同样限于当前进程。本地工具的接法见 [`examples/openairesponses/tools/main.go`](https://github.com/trpc-group/trpc-agent-go/blob/main/examples/openairesponses/tools/main.go)。

[`examples/openairesponses`](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/openairesponses) 是独立的 Go 1.25 模块。`-model` 默认为 `gpt-5`，`-streaming` 默认为 `true`。

```bash
cd examples/openairesponses
export OPENAI_API_KEY="your-api-key"
# 可选。设置后由 SDK 读取 OPENAI_BASE_URL。
# export OPENAI_BASE_URL="https://api.openai.com/v1"

go run ./chat
go run ./chat -streaming=false
go run ./tools
go run ./tools -streaming=false
```

输入 `/exit` 结束对话。在 `tools` 中，于同一进程里分两轮提问，例如先说 `Calculate 123 * 456.`，再说 `Add 789 to that result.`。同一会话会保留第一轮结果供第二轮使用，进程退出后即丢弃。示例 README 给出了示意交互。

<a id="audio-input-and-video-understanding"></a>

### 音频输入和视频理解

用户可以通过 `msg.AddAudioData(wavBytes, "wav")` 或 `msg.AddAudioFilePath(path)` 传入 WAV、MP3。
普通工具按值返回 `model.ToolResultContent`，将音频放在 `ContentTypeAudio` 对应的 `Audio` 字段。
两条路径都使用 `input_audio`。工具音频保留在原 `function_call_output` 内。

工具通过 `model.ToolResultContent` 返回音频或视频引用时，建议省去 `function.WithResultFormatter`。
`LLMAgent` 会优先使用格式化器，默认工具消息里只剩格式化后的文本。
如果需要保留格式化器，可在 `ToolResultMessages` 回调中从 `in.Result` 取出媒体片段，
放入 `model.RoleTool` 消息的 `ContentParts`，并将 `ToolID` 设为 `in.ToolCallID`。

当前消息和保留的历史消息只能使用同一种视频读取方式。模型、项目和网关需要开通对应能力。
即使模型还没读取视频，视频引用也会限制[模型切换](#switching-models-and-resuming-tools)。

| 素材来源 | 业务写法 | 读取方 |
| --- | --- | --- |
| 业务素材库 | `msg.AddVideoAssetID("render-v1")` | 应用实现 `video.Reader`，可与普通函数一起使用 |
| 已上传到 Files API 的文件 | `msg.AddVideoFileID("file-abc123")` | 提供方托管读取，同次请求不能带需要客户端执行的工具 |

```go
// reader implements responses/video.Reader for the caller's authorized assets.
llm := responses.New("gpt-6.3-astra", responses.WithClientVideoRead(reader))
msg := model.NewUserMessage("检查画面和声音是否同步，给出时间点。")
msg.AddVideoAssetID("render-v1")
```

通过 `WithClientVideoRead(reader)` 配置非空 Reader 后，适配器从首次模型请求起就声明
客户端 `video_read`，即使首轮只有文字。这样用户或工具随后提供视频时，工具列表保持不变。
每次读取都需要请求中的用户消息或工具结果带有匹配的结构化视频引用 `AssetID`，
并由 Reader 鉴权。指定 `FileID` 时仍走托管读取。

把 `llm` 交给 `LLMAgent`，在原会话调用一次 `Runner.Run`。模型按需请求元数据和区间，
`Reader.Metadata` 与 `Reader.Read` 分别返回视频信息、带时间戳的画面和音轨。
客户端读取使用默认的 `store=false`。托管方式只需文件 ID，无需注册 Reader。
框架不会自动下载或上传视频。

同一次请求里，同一 `AssetID` 或 `FileID` 只能挂载一次，保留的历史消息也算在内。
例如，用户先提交了成片 A 和 B，追问时可以写“把成片 A 剪到 10 秒”，无需再次附上 A。
如果历史已经裁掉 A 的引用，需要重新附上。业务可在 `BeforeModel` 回调中检查
`args.Request.Messages`，根据用户明确选择的素材调整本次请求的消息副本。
框架保留用户原始附件，不会替用户改写指代。新版成片应使用新的 ID。

如果模型已在本次 `Runner.Run` 中读取了摘要里的 `v1`，用 `runner.EnqueueUserMessage`
追加追问时，只发文字即可，例如“再看一下 v1 的最后一秒”。再次附上 `v1` 会让框架跳过
摘要里的同一引用。此时附件排在已有读取调用之后，下一次请求可能在发送前就失败。
如果业务必须保留用户附件，可在 `BeforeModel` 中只调整本次请求的副本，
把唯一的 `v1` 引用放在第一次读取之前，并在追问文字中指明 `v1`。

删除附件或调整顺序前，先用 `slices.Clone` 复制 `args.Request.Messages`，
再复制要修改的每条消息的 `ContentParts`。如果只复制消息列表，原地移动附件可能
覆盖会话里保存的附件。复制后的内容仍共享 `Video` 指针，若要修改 `part.Video.AssetID`，
还需先复制它指向的 `Video` 结构体。

需要反复生成、检查和修改成片的 Agent 建议使用客户端模式。托管分析建议单独开会话。
历史函数调用和结果本身可以回放，但 Tool Search 曾加载的客户端函数定义可能仍然生效。
即使移除当前工具列表里的普通函数，服务端仍可能拒绝托管读取。

视频请求中的内联图片和音频 data URL 合计必须小于 512 MiB，包含 URL 前缀。
适配器在发送前统计输入、普通工具结果和实际回放的读段，远程 URL 和省略的读段不计入。
超限时请减少媒体或缩短历史，框架不会自动丢帧。

如果托管读取缺少结果，或只返回了时间戳，会话仍会保留模型答案和原始响应。
下次请求只略过无法回放的这次读取及其结果。模型仍可通过文件引用重新读取视频。

如果在 `AfterModel` 中修改 `Message.ProviderData.Payload`，把最终文本回答替换为
客户端的 `video_metadata_call` 或 `video_read_call`，请在同一回调中设置
`args.Response.Done = false`。只改调用内容会保留 `Done=true`，LLMAgent 会跳过 Reader。

如果 Reader 返回错误，本轮运行会停止。通过 Runner 运行 LLMAgent 时，有两种继续方式。

- **重试本轮**。发送新问题前，用 `model.Message{}` 和 `agent.WithResume(true)`
  恢复同一会话。已保存的结果可以复用。同批读取 A 和 B 时，如果 A 成功、B 报错，
  两个结果都可能尚未保存，恢复时会重读 A。Reader 应允许重复读取，每次都要鉴权。
- **发送新问题**。使用同一 Responses 模型时，框架只在发给模型的历史中略过上轮
  没有结果的客户端视频元数据和读段调用。Session 保留原始记录，视频引用和已有结果
  仍按原有历史策略回放。即使新问题带有 `WithResume(true)`，也不会自动补读旧调用。
  模型仍可按新问题请求读取视频。

重试时，框架从本次选中的[会话摘要](session/summary.md#video-references)和保留历史中查找结构化 `AssetID`。
只在 `BeforeModel` 中临时添加的 ID 无法用于重试，因为恢复检查发生在该回调之前。

视频跟随现有的历史策略。

- 启用 `llmagent.WithAddSessionSummary(true)` 且选中含引用的摘要时，
  框架在保留历史前补充视频引用。用户已附上的视频保持原位，不重复补入。
  例如，模型先读取摘要中的 `v1`，再调用工具查询成片状态。即使工具也返回 `v1`，
  读取前的引用仍保留，工具结果通过 `video_ids` 标明素材，整个请求只声明一次 `v1`。
- 关闭摘要注入时，`WithMaxHistoryRuns` 按消息条数限制历史。视频不会额外扩大窗口。
  如果本轮读取途中或重试时丢了来源，请求会报错。窗口要能容纳引用、调用和结果。
- 普通工具结果超过压缩阈值时，恢复占位文字旁仍会保留 `AssetID`。
  如果命中 `ForceCleanToolNames`，整条工具结果都会被替换。
- 收到新的真实用户消息后，框架在本次请求里省略找不到前置引用的旧视频调用及结果，
  保留文字答案和无关工具记录。比如可以依据旧答案写标题。要核对新细节，
  请重新附上视频或让业务工具再次提供 `AssetID`。新附件仅用于后续读取。

客户端 Tool Search 仍须有匹配结果。直接调用 `GenerateContent` 时，调用方自行维护调用和结果的配对。

使用 `llmagent.WithLLMCallLimitFinalization` 或 `llmagent.WithToolIterationLimitFinalization`
时，收尾请求保留 `video_read` 声明、视频引用和已有结果，并用 `tool_choice: "none"`
禁止新读取。客户端模式下，如果模型分两次请求元数据和视频片段，再根据结果回答，
这条路径共需三次模型调用。生成和修改成片可能需要更多次调用。收尾也计入
`MaxLLMCalls`，如果工具刚返回成片就进入收尾，模型可能还没有看过它。

如果生成工具刚产出成片，确认可读并鉴权后，工具可以直接返回带版本的素材引用。

```go
return model.ToolResultContent{
    {Type: model.ContentTypeVideo, Video: &model.Video{AssetID: "render-v1"}},
}, nil
```

适配器会在对应的函数结果中写入 `{"video_ids":["render-v1"]}`，业务无需在状态文本里重复填写素材 ID。
只返回视频时，函数结果就是这个 JSON 字符串。如果同时返回文本、图片或音频，
适配器会在原有内容后追加一个独立的 `input_text` 项来存放这段 JSON。

普通函数结果无法直接容纳视频引用。适配器先按调用顺序发送本批工具结果，
再在同一次请求中追加一条仅含新视频引用的用户媒体消息。主模型可以在原上下文中检查成片，
会话仍记录原工具和调用 ID。纯文本或 JSON 中的 ID 不会触发挂载。
过往画面和音轨可能已保存在 `ProviderData` 中，回放前也要检查权限、历史大小和有效期。

参见[可运行示例](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/openairesponses#audio-and-video)、
[视频读取接口](https://github.com/trpc-group/trpc-agent-go/tree/main/model/openai/sdkv3/responses/video)
和[视频历史与限制](https://github.com/trpc-group/trpc-agent-go/tree/main/model/openai/sdkv3/responses#video-input)。

### 工具返回图片

自定义 ReadImage 工具可以通过 `ToolResultMessages` 返回一条 `RoleTool` 消息，
保留原 `ToolID`，把图片放入 `ContentParts`。Responses 适配器会生成原生的
`function_call_output.output` 内容块，并关联到对应的工具调用。纯文本工具结果仍使用原来的
字符串格式，普通 JSON 文本不会被自动解释为图片块。原始字节使用 `AddImageData`，
图片 URL 或已编码的 data URL 使用 `AddImageURL`。

可参考 [ReadImage 示例](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/openairesponses#readimage-tool)
和[工具返回图片说明](https://github.com/trpc-group/trpc-agent-go/tree/main/model/openai/sdkv3/responses#images-returned-by-local-tools)。
所选模型和网关需要支持工具输出中的图片。

### 回调与模型历史

适配器填写 `Message.ProviderData` 的 `Protocol` 和 `Model`，分别记录原生协议和配置的模型名。
编辑原生输出时，保留这两个字段，用所选 SDK 解析、修改并写回 `Payload`。
用官方 SDK 编辑消息时，`ResponseOutputMessageParam` 可保留消息 ID、status 和 phase。
未编辑的 Item 可以保留原始 JSON。

完整的 `AfterModel` 回调链结束后，若原生 Payload 有变化，框架会在发布事件、保存响应和
执行工具前重新生成正文、reasoning、`ToolCalls` 等字段。只改原生工具参数即可同时影响
本次工具执行与下一轮模型历史。Payload 未改变时，现有的展示字段和工具投影改写继续有效。
同时改写两者时，以新 Payload 为准。普通 Chat Completions 的回调行为保持不变。

`BeforeModel` 改写的是本次请求的历史副本；`BeforeTool` 的 `ModifiedArguments` 只影响
本次工具执行，不反写原生历史。只脱敏展示字段时，原文仍可能保存在 ProviderData 中。
需要恢复未完成的工具轮时，保留该轮的 ProviderData。完整示例和模型包装器要求见
[适配器 README](https://github.com/trpc-group/trpc-agent-go/tree/main/model/openai/sdkv3/responses#editing-native-output)。

<a id="switching-models-and-resuming-tools"></a>

### 切换模型与恢复工具调用

在 Responses 模型之间切换时，框架按原顺序发送已完成的原生记录，包括加密推理，由目标服务决定能否复用。
在目标模型上设置 `responses.WithCrossModelReasoningPolicy(responses.CrossModelReasoningPolicyOmitEncryptedContent)` 后，每次请求都会省略其他配置模型的历史推理项中的 `encrypted_content`，会话仍保留原始记录。目标服务收到的推理项仍包含原有的 ID 和摘要。如果目标服务需要按 ID 查找该项，而生成该项时使用了默认的 `store=false`，请求仍可能返回 HTTP 400。

**视频历史。** 如需保留视频上下文，请继续使用支持相同视频读取方式的 Responses 模型。
切换到内置的 Chat Completions 或 Gemini 适配器时，只要保留的 Responses 历史中有以下任一内容，适配器就会在发送请求前报错。

- 用户消息中的视频引用（`AssetID` 或 `FileID`），即使模型尚未读取视频。
- 获取视频元数据（`video_metadata_call`）或读取视频（`video_read_call`）的调用，或任一调用的结果。
- 普通工具结果中的音频或视频片段，即使同时返回了文本。

适配器不会改写已有历史，但 `Runner.Run` 可能已保存本次用户消息。切换失败时不会回滚这条消息。
重试前请先检查会话，避免重复发送。如果只需在其他适配器上继续文字对话，可以把文字摘要带到新会话中。

使用混元原生适配器（`model/hunyuan`）发送视频时，请提供 `Video.URL` 或 `Video.Data`。
适配器会跳过只含 `AssetID` 或 `FileID` 的视频片段，不会因此报错。
例如，用户发送“分析这段视频”和一个视频引用时，模型只会收到文字。单独发送引用时，用户消息只剩 `Role` 字段。

切到内置 Chat Completions 适配器时，本次请求携带可见历史，并按 `call_id` 匹配工具调用和结果。
原生正文与可见正文一致时，URL 引用中尚未出现的链接会作为普通文本附在本次请求中。回调改写正文后，使用改写后的内容；清空纯文本回复时，Chat 也会省略该回复的引用。切回 Responses 后仍可使用会话中保存的原生记录。Chat 跳过已配对的原生工具搜索调用和结果，保留普通函数调用及结果。Chat 会发送当前请求过滤后允许使用的工具，包括注册为延迟加载的工具。只有旧搜索结果里才有的工具不会加入 Chat 工具列表。切回 Responses 时会重放保存的搜索记录；后续调用已过期的临时工具时，需要重新搜索。

原生 Gemini 适配器也能接续已完成的 Responses 历史。可见文本、工具调用和结果转换成 Gemini 的内容格式，并行结果按调用 ID 配对，再按调用顺序发送。切换到 Gemini 时，Responses 历史中的工具结果仅支持文本。与 Chat 一样，Gemini 略去已完成的工具搜索，只暴露当前请求允许的工具。无论从 Gemini 新会话开始还是切换模型，若 SDK 会改变工具结果对象中的数值，适配器将原始 JSON 文本放入 `output` 字符串。工具调用参数若会损失数值精度，请求仍在本地报错。根模块和 Gemini 模块都需要使用支持 Responses 历史转换的版本。

流式和非流式调用中，Gemini 适配器均保留服务端返回的非空函数调用 ID。
如果 ID 缺失或为空，适配器会用不带填充的 Base32 编码 UUID v4。
生成的 ID 含 `gemini_call_` 前缀共 38 个字符。
旧版使用进程内计数器，重启后可能重复生成相同的 ID。
回传外部工具结果时，请原样使用调用事件中的 ID，旧会话也遵循这一规则。

- **Runner 运行 LLMAgent 时**，`agent.WithResume(true)` 会在执行挂起的原生工具调用前核对产生该调用的协议和模型名。此时换模型会在工具执行前报错。
- **Graph 从 checkpoint 恢复时**，如果中断点在工具节点前，Graph 会先执行工具，随后由下一个 LLM 节点选择模型。
  工具结果写入 checkpoint 后，即使下游模型报错，从最新 checkpoint 恢复也会复用已保存的结果。显式重放工具执行前的旧 checkpoint，可能再次执行同一个工具调用。

### 网页搜索

在创建模型时加上 `responses.WithHostedTools(responses.WebSearch{})`，模型就可以按需搜索网页。
搜索由服务端执行，回答和引用在同一次响应中返回。下面的示例将搜索范围限定在 Go 官方域名。

```go
llm := responses.New("gpt-5.4",
    responses.WithHostedTools(responses.WebSearch{
        Filters: &responses.WebSearchFilters{AllowedDomains: []string{"go.dev"}},
    }),
)
```

框架会在完成消息的 `Message.ProviderData.Payload` 中保留 `web_search_call` 和回答里的 URL 引用。
[聊天示例](https://github.com/trpc-group/trpc-agent-go/blob/main/examples/openairesponses/chat/main.go)
演示了开启 `-web-search` 后如何读取这些信息。网页搜索不会进入本地的 `Message.ToolCalls`。
如果某个用户无权使用网页搜索，请为这次运行选择未开启该能力的模型。
处理新消息和回放历史消息都需要根模块支持 `web_search_call`。

内置摘要器复用主请求前缀时，Responses 适配器会保留工具定义，并将 `tool_choice` 设为
`"none"`，覆盖主请求或模型配置的强制搜索。独立摘要、上下文超限后的重试，以及为满足
输入预算而移除工具的摘要请求，都会省略网页搜索等可选声明。如果输入仍有视频引用，
适配器会保留必需的 `video_read` 声明。只要请求或回放历史中仍有工具声明，
适配器就会发送 `tool_choice: "none"` 禁止调用。

即使禁止调用，保留的工具定义仍可能占用上下文。[摘要输入预算](session/summary.md)
的估算不包含适配器随后添加的服务端工具。可根据所用模型和端点的实际开销，
通过 `summary.WithRequestInputTokenBudget` 调低摘要输入预算，预留空间。

### 按次运行限制可调用的工具

假设 Agent 已注册查询发票（`lookup_invoice`）和提交报销（`submit_expense`）两个工具。
在支持 `allowed_tools` 的端点上，可以只允许模型查询发票，同时保留两份工具定义，
提高复用提示词前缀缓存的机会。示例中的 `agent` 是 `trpc.group/trpc-go/trpc-agent-go/agent` 包。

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

`auto` 允许模型直接回答。`required` 要求每次带有该配置的模型请求都调用工具。
如果只想调整某一步，在 `BeforeModel` 回调中整体替换本次请求的 `tool_choice`。
需要模型直接回答时，设为 `"none"`。工具定义仍会发送给服务商，本地执行仍需鉴权。
覆盖规则详见[适配器工具选择说明](https://github.com/trpc-group/trpc-agent-go/tree/main/model/openai/sdkv3/responses#choosing-a-subset-of-tools)。

### 工具搜索

工具搜索（tool search）让模型在需要时再加载工具定义。它需要在 Responses 模型上显式开启，
并且模型必须支持 `tool_search`；OpenAI 文档列出的是 `gpt-5.4` 及更新的模型。哪些工具延迟
加载由 Agent 决定。延迟加载的工具仍由 Agent 注册、过滤和执行，变化的只是模型一开始能看到的内容。

```go
import "trpc.group/trpc-go/trpc-agent-go/tool/deferred"

// 托管搜索：由 API 在请求中声明的延迟工具里搜索。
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

在客户端模式下，可以按模型可见的工具名、命名空间和工具说明检索本次请求的延迟工具。内置关键词搜索默认最多返回 5 个匹配项。

```go
import "trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses/toolsearch"

llm := responses.New("gpt-5.4", responses.WithClientToolSearch(toolsearch.NewKeyword()))
```

需要自定义检索时，可以传入返回 `[]responses.ToolSearchEntry` 的 handler。下面的例子在查询发票时选中 billing 分组中的候选工具。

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
// 按上例通过 llmagent.WithModel 注册 llm。
```

- `deferred.Tool` 和 `deferred.ToolSet` 包装工具后，分别通过 `WithTools`、`WithToolSets` 或
  `WithActivatableToolSets` 注册。不传选项时全部延迟；需要选择成员时使用 `deferred.WithFilter`。
  filter 在请求时接收原始工具，返回 true 表示延迟，false 表示立即暴露。可以按成员原始名称选择，
  策略也适用于刷新后的成员，包括 MCP 工具。`WithFilter(nil)` 恢复全部延迟，多次设置时以最后一次为准。
- 包装策略会覆盖工具自身的 `tool.DeferredTool` 偏好；未包装的工具保留自身偏好。Agent 和单次
  运行的工具过滤器仍然生效。关闭包装后的 ToolSet 会关闭原 ToolSet，包装本身不会创建新连接。
- Agent 和单次运行的过滤器看到的是注册时的包装器，仍可使用 `Declaration()` 和
  `tool.MetadataOf`；需要断言具体类型时，可通过 `Original() tool.Tool` 逐层取得原工具。
- 含有延迟成员的 ToolSet 会以同名 namespace 发送，描述取自 `tool.ToolSetDescriber`，MCP ToolSet
  使用 `ConnectionConfig.Description`。模型返回的调用通过保存的 namespace 和成员名称映射回已注册
  的工具，不通过拆分注册名确定身份。执行注册名仍需在当前请求中唯一；namespace 分组不会解决注册目录中的重名。
- 直接调用 `GenerateContent` 时，用 `IsFinalResponse()` 判断是否得到最终回复。
  客户端搜索待执行时，`Done` 为 `false`。若同一条消息中没有普通函数调用，`FinishReason` 为 `nil`。
  `LLMAgent` 会调用 handler，并在下一次模型调用前把
  `tool_search_output` 作为工具消息保存。`req.Candidates` 同样是 `[]responses.ToolSearchEntry`。
  每个条目包含 `Namespace`、`NamespaceDescription`、`Name`、`Tool`，声明通过
  `entry.Tool.Declaration()` 读取。候选的 `Name` 已经是模型侧名称，可能与工具声明中的名称不同。
- 返回原候选即可选中它。也可以复制候选后设置 `entry.Tool = sandboxTool`，换成另一个执行对象，
  或构造包含外部 `tool.Tool` 的新条目。新条目的 `Name` 可以省略，此时使用工具声明中的名称。
  没有注册延迟工具时，客户端搜索仍然可用。`Run.ToolFilter` 也会筛选返回的替换对象和外部工具，
  普通工具执行权限和工具回调继续生效。
- 当前 Run 借用返回的工具对象，业务负责资源清理。Session 保存模型当时看到的定义。
  下一次 Run 可以通过 Agent 注册的工具执行原样选回的候选。如果调用的是上一次 Run
  返回的替身或外部对象，模型会收到提示重新搜索的工具错误，Handler 可以再次提供执行对象。
- handler 报错时，本次运行结束，同一响应中的普通函数调用保持待执行。在发送下一条用户消息前，
  用 `model.Message{}` 和 `agent.WithResume(true)` 恢复同一会话。搜索重试成功后，框架执行待处理的函数。
  搜索没有命中时，handler 可以返回空结果，让模型继续。
- Graph 的 LLM 节点以及当前的 failover、hedge 包装器遇到待执行的客户端搜索会报错。
  托管模式在有延迟工具或搜索历史时发送搜索入口。
  Chat Completions 继续将注册工具作为普通函数提供。
- `plugin/toolsearch` 有独立的延迟工具注册方式，不使用 `tool.DeferredTool`；不要与原生工具搜索
  同时使用。

非 MCP 的自定义 ToolSet 可以把描述作为实例字段，并实现可选的 `Description()` 方法。下面是业务
自己定义的类型；`lookupInvoice` 和 `listInvoices` 是已创建的 `tool.Tool`，生成的 `billing` 可用于
上面的注册代码：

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

// 在 Agent 初始化时，注册工具组之前构造：
billing := staticToolSet{
    name:        "billing",
    description: "查询发票、支付和退款状态",
    tools:       []tool.Tool{lookupInvoice, listInvoices},
}
```

`deferred.ToolSet` 会保留这段描述，适配器将它写入 `namespace.description`；客户端搜索的
`ToolSearchEntry.NamespaceDescription` 也使用这段描述。

[`examples/openairesponses`](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/openairesponses)
中的 `go run ./toolsearch -mode server` 和 `go run ./toolsearch -mode client` 分别演示两种模式。
完整契约和尚未验证的边界见
[适配器 README](https://github.com/trpc-group/trpc-agent-go/tree/main/model/openai/sdkv3/responses#tool-search)。

### 说明

- 每次请求都发送客户端维护的完整对话。默认 `store=false`。`WithStore(true)` 只改变提供方侧的存储。在普通的 `LLMAgent` 和 `Runner` 用法中，业务代码不需要读取或修改 `Message.ProviderData`。请把该记录视为敏感的对话状态。注册了 Responses 模型但从未选中它，不会改写已有的旧会话。
- 下游模块需要包含 `Message.ProviderData` 和 `Info.ProviderDataProtocol` 的根模块版本；使用工具搜索还需要 `model.ProviderActionCompleter`、`model.ProviderDataRequestProjector` 和 `tool.ToolSetDescriber`，以上示例还使用了 `tool/deferred`。所需的根模块版本要先于适配器版本发布。仓库内的相对 `replace` 只用于本地开发，不会传递给下游。`model.Message` 和 `model.Info` 增加了字段，用位置复合字面量构造这两个结构的代码必须改为具名字段，即使应用从不选择 Responses 也是如此。
- 消息 JSON 使用 `provider_data` 保存 `Message.ProviderData`，其中包含 `provider`、`model` 和 `payload`。框架将 `payload` 视为不透明数据。`Info` 的 JSON key 是 `ProviderDataProtocol`，为空时省略。框架校验记录格式以及接收适配器对该协议的支持。恢复挂起的原生操作时，还需匹配原生产者。较旧的框架在重写会话时可能丢弃不认识的 `provider_data` 字段，因此不要让较旧 writer 重写含有原生 ProviderData 的会话。
- 如果服务端在回答前返回了一条框架不认识的记录，适配器会将它和回答按原顺序保存在 `Message.ProviderData`，下一轮 Responses 请求会一并回传。业务无需额外配置。
- 适配器不会根据未识别的记录调用本地工具或代替业务审批。如果服务端返回的 `computer_call_output` 已包含 `acknowledged_safety_checks`，适配器会原样回传其中的检查 ID。接收端可能据此认为业务已确认这些安全检查。
- 自动回放的前提是业务信任记录来源和接收端。如果业务需要自行处理审批或其他客户端操作，可以在 `AfterModel` 回调中检查 `Message.ProviderData.Payload`。
- 如果下一轮端点拒绝回放，框架会将错误返回给调用方。切换到其他协议时，仍按目标适配器的规则转换。
- 通过 `previous_response_id` 或 `conversation` 做服务端续接、网页搜索、工具搜索和视频读取以外的托管工具、后台执行、审批交互和提供方侧历史压缩都不在此适配器内。此适配器不是完整的 Responses API 客户端。`openai.WithShowToolCallDelta` 不是 Responses 的选项。`Stop`、presence penalty、frequency penalty 和 logprobs 会被拒绝。请求设置了 `MaxTokens`、`Temperature` 或 `TopP` 时，这些字段会被发送。示例只设置 `GenerationConfig.Stream`。
- 本地函数调用由框架中的工具执行器处理。`Runner` 等流成功结束后才执行工具。没有合法的完成事件就报错，不执行部分调用。流式示例会显示 assistant 文本增量，工具调用只取完成消息里的 `Message.ToolCalls`，工具结果只取已提交的工具消息。
- 流式响应按 `response.output_item.done` 的到达顺序收集各条输出，包括网页搜索记录和框架未识别的顶层记录。增量只用于预览。假设 A 已完成，B 只有参数片段，收到成功的 `response.completed` 后只执行 A。框架忽略终帧的 `output`。只在终帧出现的正文、工具调用、加密推理内容和未识别的记录都不会进入后续请求。如果网关只在终帧返回这些记录，可以改用非流式模式，适配器会读取完整的 `output` 数组。
- 无法解码的 SSE 帧会被跳过。这样可以兼容非 JSON 心跳，也可能丢失文本或个别工具调用。遇到已解码的错误或完成前断流，仍然不会执行工具。
- 遇到未注册的工具，按原 `call_id` 返回找不到工具，不换成终帧里的其他工具。选中的客户端搜索即使没在终帧里重复出现，也会调用已配置的 handler。未配置时，如果同一批流式输出里还有已注册的普通函数，就给搜索返回空的 `tool_search_output`，普通函数仍可执行。禁用工具时，搜索报错，不调 handler。
- 历史、回调、摘要、兼容性、恢复、模块版本和发布要求见 [Responses 适配器 README](https://github.com/trpc-group/trpc-agent-go/blob/main/model/openai/sdkv3/responses/README.md)。

## 决策模型

通过 `decision.Decider`，可对同一份材料提交带 ID 的真伪、选择或评分问题。
同一份请求可以交给 OpenAI Decisions 或 System One（Jev 和兼容的 Laya 服务）。
后端配置和可运行示例见[决策模型指南](https://github.com/trpc-group/trpc-agent-go/tree/main/decision)。

## Anthropic Model

Anthropic Model 用于对接 Claude 模型及其兼容平台，支持流式输出、思考模式与工具调用，并提供丰富的回调机制，同时可灵活设置自定义 HTTP Header.

### 配置方式

#### 环境变量方式

```bash
export ANTHROPIC_API_KEY="your-api-key"
export ANTHROPIC_BASE_URL="https://api.anthropic.com" # 可选配置，默认为此 BASE URL
```

#### 代码方式

```go
import "trpc.group/trpc-go/trpc-agent-go/model/anthropic"

m := anthropic.New(
    "claude-sonnet-4-0",
    anthropic.WithAPIKey("your-api-key"),
    anthropic.WithBaseURL("https://api.anthropic.com"), // 可选配置，默认为此 BASE URL
)
```

### 直接使用 Model

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

func main() {
	// 创建模型实例
	llm := anthropic.New("claude-sonnet-4-0")
	// 构建请求
	temperature := 0.7
	maxTokens := 1000
	request := &model.Request{
		Messages: []model.Message{
			model.NewSystemMessage("你是一个专业的AI助手。"),
			model.NewUserMessage("介绍一下Go语言的并发特性。"),
		},
		GenerationConfig: model.GenerationConfig{
			Temperature: &temperature,
			MaxTokens:   &maxTokens,
			Stream:      false,
		},
	}
	// 调用模型
	ctx := context.Background()
	responseChan, err := llm.GenerateContent(ctx, request)
	if err != nil {
		fmt.Printf("系统错误: %v\n", err)
		return
	}
	// 处理响应
	for response := range responseChan {
		if response.Error != nil {
			fmt.Printf("API错误: %s\n", response.Error.Message)
			return
		}
		if len(response.Choices) > 0 {
			fmt.Printf("回复: %s\n", response.Choices[0].Message.Content)
		}
		if response.Done {
			break
		}
	}
}
```

### 流式输出

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

func main() {
	// 创建模型实例
	llm := anthropic.New("claude-sonnet-4-0")
	// 流式请求配置
	temperature := 0.7
	maxTokens := 1000
	request := &model.Request{
		Messages: []model.Message{
			model.NewSystemMessage("你是一个创意故事讲述者。"),
			model.NewUserMessage("写一个关于机器人学习绘画的短故事。"),
		},
		GenerationConfig: model.GenerationConfig{
			Temperature: &temperature,
			MaxTokens:   &maxTokens,
			Stream:      true,
		},
	}
	// 调用模型
	ctx := context.Background()
	// 处理流式响应
	responseChan, err := llm.GenerateContent(ctx, request)
	if err != nil {
		fmt.Printf("系统错误: %v\n", err)
		return
	}
	for response := range responseChan {
		if response.Error != nil {
			fmt.Printf("错误: %s", response.Error.Message)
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

### 高级参数配置

```go
// 使用高级生成参数
temperature := 0.3
maxTokens := 2000
topP := 0.9
thinking := true
thinkingTokens := 2048

request := &model.Request{
    Messages: []model.Message{
        model.NewSystemMessage("你是一个专业的技术文档撰写者。"),
        model.NewUserMessage("解释微服务架构的优缺点。"),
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

### 多模态输入

Anthropic Model 支持在 `user` 消息中传入图片和文件：

- 图片：可以使用 URL 或原始数据，支持 `image/jpeg`、`image/png`、`image/gif`、`image/webp`，会作为 Anthropic image block 发送。
- PDF：可以使用 URL 或原始数据，使用 `application/pdf`，会作为 Anthropic document block 发送。
- 文本内容：只能使用原始数据，使用 `text/plain` 会作为 Anthropic document block 发送；使用 `text/csv`、`text/html` 等文本型 MIME type 会作为 Anthropic text block 发送。
- 其他格式：Office 文档、JSON 等不会自动解析，请先转换为文本或 PDF。音频和 `FileID` 不支持。非 PDF 文件 URL 只会作为 URL 文本发送。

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
            model.NewSystemMessage("你是一个专业的文档和图像分析助手。"),
            {
                Role:    model.RoleUser,
                Content: "请结合图片和 PDF 总结关键信息。",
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

### 高级功能

#### 1. 回调函数

```go
import (
    anthropicsdk "github.com/anthropics/anthropic-sdk-go"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

model := anthropic.New(
    "claude-sonnet-4-0",
    anthropic.WithChatRequestCallback(func(ctx context.Context, req *anthropicsdk.MessageNewParams) {
        // Log request before sending.
        log.Printf("sending request: model=%s, messages=%d.", req.Model, len(req.Messages))
    }),
    anthropic.WithChatResponseCallback(func(ctx context.Context, req *anthropicsdk.MessageNewParams, resp *anthropicsdk.Message) {
        // Log non-streaming response details.
        log.Printf("received response: id=%s, input_tokens=%d, output_tokens=%d.", resp.ID, resp.Usage.InputTokens, resp.Usage.OutputTokens)
    }),
    anthropic.WithChatChunkCallback(func(ctx context.Context, req *anthropicsdk.MessageNewParams, chunk *anthropicsdk.MessageStreamEventUnion) {
        // Log streaming event type.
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

#### 2. 模型切换（Model Switching）

模型切换允许在运行时动态更换 Agent 使用的 LLM 模型。本小节展示 Anthropic 模型实例在 Agent 级别和请求级别的静态切换用法。如果需要在同一次 `runner.Run(...)` 内对每次 LLM 调用分别选择模型，可以使用 [ModelSelector](#modelselector)。

##### Agent 级别切换

Agent 级别切换会改变 Agent 的默认模型，影响所有后续请求。

###### 方式一：直接设置模型实例

通过 `SetModel` 方法直接传入模型实例：

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

// 创建 Agent.
agent := llmagent.New("my-agent",
    llmagent.WithModel(anthropic.New("claude-3-5-haiku-20241022")),
)

// 切换到其他模型.
agent.SetModel(anthropic.New("claude-3-5-sonnet-20241022"))
```

**使用场景**：

```go
// 根据任务复杂度选择模型.
if isComplexTask {
    agent.SetModel(anthropic.New("claude-3-5-sonnet-20241022"))  // 使用强大模型.
} else {
    agent.SetModel(anthropic.New("claude-3-5-haiku-20241022"))  // 使用快速模型.
}
```

###### 方式二：按名称切换模型

通过 `WithModels` 预注册多个模型，然后使用 `SetModelByName` 按名称切换：

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

// 创建多个模型实例.
sonnet := anthropic.New("claude-3-5-sonnet-20241022")
haiku := anthropic.New("claude-3-5-haiku-20241022")

// 创建 Agent 时注册所有模型.
agent := llmagent.New("my-agent",
    llmagent.WithModels(map[string]model.Model{
        "smart": sonnet,
        "fast":  haiku,
    }),
    llmagent.WithModel(haiku), // 指定初始模型.
    llmagent.WithInstruction("你是一个智能助手。"),
)

// 运行时按名称切换模型.
err := agent.SetModelByName("smart")
if err != nil {
    log.Fatal(err)
}

// 切换到其他模型.
err = agent.SetModelByName("fast")
if err != nil {
    log.Fatal(err)
}
```

**使用场景**：

```go
// 根据用户等级选择模型.
modelName := "fast" // 默认使用快速模型.
if user.IsPremium() {
    modelName = "smart" // 付费用户使用高级模型.
}
if err := agent.SetModelByName(modelName); err != nil {
    log.Printf("切换模型失败: %v", err)
}

// 根据时间段选择模型（成本优化）.
hour := time.Now().Hour()
if hour >= 22 || hour < 8 {
    // 夜间使用快速模型.
    agent.SetModelByName("fast")
} else {
    // 白天使用智能模型.
    agent.SetModelByName("smart")
}
```

##### 请求级别切换

请求级别切换允许为单次请求临时指定模型，不影响 Agent 的默认模型和其他请求。这对于需要针对特定任务使用不同模型的场景非常有用。

###### 方式一：使用 WithModel 选项

通过 `agent.WithModel` 为单次请求指定模型实例：

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

// 为这次请求使用特定模型.
eventChan, err := runner.Run(ctx, userID, sessionID, message,
    agent.WithModel(anthropic.New("claude-3-5-sonnet-20241022")),
)
```

###### 方式二：使用 WithModelName 选项（推荐）

通过 `agent.WithModelName` 为单次请求指定预注册的模型名称：

```go
// 创建 Agent 时预注册多个模型.
agent := llmagent.New("my-agent",
    llmagent.WithModels(map[string]model.Model{
        "smart": anthropic.New("claude-3-5-sonnet-20241022"),
        "fast":  anthropic.New("claude-3-5-haiku-20241022"),
    }),
    llmagent.WithModel(anthropic.New("claude-3-5-haiku-20241022")), // 默认模型.
)

runner := runner.NewRunner("app", agent)

// 为这次请求临时使用 "smart" 模型.
eventChan, err := runner.Run(ctx, userID, sessionID, message,
    agent.WithModelName("smart"),
)

// 下一次请求仍然使用默认模型 "claude-3-5-haiku-20241022".
eventChan2, err := runner.Run(ctx, userID, sessionID, message2)
```

**使用场景**：

```go
// 根据消息复杂度动态选择模型.
var opts []agent.RunOption
if isComplexQuery(message) {
    opts = append(opts, agent.WithModelName("smart")) // 复杂查询使用强大模型.
}

eventChan, err := runner.Run(ctx, userID, sessionID, message, opts...)

// 为特定任务使用专门的模型.
eventChan, err := runner.Run(ctx, userID, sessionID, visionMessage,
    agent.WithModelName("vision"),
)
```

##### 配置说明

**WithModels 选项**：

- 接受一个 `map[string]model.Model`，key 为模型名称，value 为模型实例
- 如果同时设置了 `WithModel` 和 `WithModels`，`WithModel` 指定初始模型
- 如果只设置了 `WithModels`，将使用 map 中的第一个模型作为初始模型（注意：map 遍历顺序不确定，建议明确指定初始模型）
- 保留名称：`__default__` 是框架内部使用的保留名称，建议不要使用

**SetModelByName 方法**：

- 参数：模型名称（字符串）
- 返回：如果模型名称不存在，返回错误
- 模型必须是通过 `WithModels` 预先注册的

**请求级别选项**：

- `agent.RunOptions.Model`：直接指定模型实例
- `agent.RunOptions.ModelName`：指定预注册的模型名称
- `agent.RunOptions.Instruction`：仅本次请求覆盖 Instruction（使用 `agent.WithInstruction(...)`）
- `agent.RunOptions.GlobalInstruction`：仅本次请求覆盖 Global Instruction（系统提示词，使用 `agent.WithGlobalInstruction(...)`）
- 优先级：`Model` > `ModelName` > Agent 默认模型
- 如果 `ModelName` 指定的模型不存在，将回退到 Agent 默认模型

##### Agent 级别 vs 请求级别对比

| 特性     | Agent 级别切换              | 请求级别切换                   |
| -------- | --------------------------- | ------------------------------ |
| 影响范围 | 所有后续请求                | 仅当前请求                     |
| 使用方式 | `SetModel`/`SetModelByName` | `RunOptions.Model`/`ModelName` |
| 状态变化 | 改变 Agent 默认模型         | 不改变 Agent 状态              |
| 适用场景 | 全局策略调整                | 特定任务临时需求               |
| 并发影响 | 影响所有并发请求            | 不影响其他请求                 |
| 典型用例 | 用户等级、时间段策略        | 复杂查询、推理任务             |

##### Agent 级别切换方式对比

| 特性     | SetModel         | SetModelByName       |
| -------- | ---------------- | -------------------- |
| 使用方式 | 传入模型实例     | 传入模型名称         |
| 预注册   | 不需要           | 需要通过 WithModels  |
| 错误处理 | 无               | 返回 error           |
| 适用场景 | 简单切换         | 复杂场景，多模型管理 |
| 代码维护 | 需要持有模型实例 | 只需要记住名称       |

##### 重要说明

**Agent 级别切换**：

- **即时生效**：调用 `SetModel` 或 `SetModelByName` 后，下一次请求立即使用新模型
- **会话保持**：切换模型不会清除会话历史
- **配置独立**：每个模型保留自己的配置（温度、最大 token 等）
- **并发安全**：两种切换方式都是并发安全的

**请求级别切换**：

- **临时覆盖**：仅影响当前请求，不改变 Agent 的默认模型
- **优先级高**：请求级别的模型设置优先于 Agent 默认模型
- **无副作用**：不影响其他并发请求或后续请求
- **灵活组合**：可以与 Agent 级别切换配合使用

**按模型覆盖提示词（LLMAgent）**：

- 使用 `llmagent.WithModelInstructions` / `llmagent.WithModelGlobalInstructions` 按 `model.Info().Name` 覆盖提示词；未命中映射时回退到 Agent 默认提示词。
- 可运行示例见 [examples/model/promptmap](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/promptmap)。

##### 使用示例

完整的交互式示例请参考 [examples/model/switch](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/switch)，该示例演示了 Agent 级别和请求级别两种切换方式。

#### 3. 自定义 HTTP Header

在网关、专有平台或代理环境中，请求模型 API 往往需要额外的 HTTP Header（例如组织/租户标识、灰度路由、自定义鉴权等）。Model 模块提供两种可靠方式为“所有模型请求”添加 Header，适用于普通请求、流式、文件上传、批处理等全链路。

推荐顺序：

- 通过 `anthropic.WithHeaders` 快速追加静态 Header（简便）
- 通过 Anthropic RequestOption 设置全局 Header（灵活、可组合中间件）
- 通过自定义 `http.RoundTripper` 注入（进阶、横切能力更强）

上述三种方式同样影响流式请求，因为底层使用的是同一个客户端，

##### 1. 使用 anthropic.WithHeaders 追加 Header

```go
import "trpc.group/trpc-go/trpc-agent-go/model/anthropic"

llm := anthropic.New("claude-sonnet-4-0",
    anthropic.WithHeaders(map[string]string{
        "X-Custom-Header": "custom-value",
        "X-Request-ID":    "req-123",
    }),
)
```

##### 2. 使用 Anthropic RequestOption 设置全局 Header

通过 `WithAnthropicClientOptions` 配合 `anthropicopt.WithHeader` 或 `anthropicopt.WithMiddleware`，可为底层 Anthropic 客户端发起的每个请求注入 Header。

```go
import (
    anthropicopt "github.com/anthropics/anthropic-sdk-go/option"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

llm := anthropic.New("claude-sonnet-4-0",
    // 若你的平台要求额外头部
    anthropic.WithAnthropicClientOptions(
        anthropicopt.WithHeader("X-Custom-Header", "custom-value"),
        anthropicopt.WithHeader("X-Request-ID", "req-123"),
        // 也可设置 User-Agent 或厂商特定头
        anthropicopt.WithHeader("User-Agent", "trpc-agent-go/1.0"),
    ),
)
```

若需要按条件设置（例如仅对某些路径或依赖调用上下文值），可使用中间件：

```go
import (
    anthropicopt "github.com/anthropics/anthropic-sdk-go/option"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

llm := anthropic.New("claude-sonnet-4-0",
    anthropic.WithAnthropicClientOptions(
        anthropicopt.WithMiddleware(
            func(r *http.Request, next anthropicopt.MiddlewareNext) (*http.Response, error) {
                // 例：按上下文值设置"每次请求"的头部
                if v := r.Context().Value("x-request-id"); v != nil {
                    if s, ok := v.(string); ok && s != "" {
                        r.Header.Set("X-Request-ID", s)
                    }
                }
                // 或仅对对话补全接口生效
                if strings.Contains(r.URL.Path, "v1/messages") {
                    r.Header.Set("X-Feature-Flag", "on")
                }
                return next(r)
            },
        ),
    ),
)
```

##### 3. 使用自定义 http.RoundTripper

在 HTTP 传输层统一注入 Header，适合同时需要代理、TLS、自定义监控等能力的场景。

```go
import (
    anthropicopt "github.com/anthropics/anthropic-sdk-go/option"
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

type headerRoundTripper struct{ base http.RoundTripper }

func (rt headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
    // 添加或覆盖头部
    req.Header.Set("X-Custom-Header", "custom-value")
    req.Header.Set("X-Trace-ID", "trace-xyz")
    return rt.base.RoundTrip(req)
}

llm := anthropic.New("claude-sonnet-4-0",
    anthropic.WithHTTPClientOptions(
        anthropic.WithHTTPClientTransport(headerRoundTripper{base: http.DefaultTransport}),
    ),
)
```

关于“每次请求”的头部：

- Agent/Runner 会把 `ctx` 透传至模型调用；中间件可从 `req.Context()` 读取值，从而为“本次调用”注入头部。
- 对“对话补全”而言，目前未暴露单次调用级别的 BaseURL 覆盖；如需切换，请新建一个使用不同 BaseURL 的模型，或在中间件中修改 `r.URL`。

#### 4. Token 裁剪（Token Tailoring）

Anthropic 模型同样支持 Token 裁剪功能，用于在消息超出模型上下文窗口限制时自动裁剪消息，确保请求能够成功发送到 LLM API。

**自动模式（推荐）**：

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model/anthropic"
)

// 只需启用 token tailoring，其他参数自动配置
model := anthropic.New("claude-3-5-sonnet",
    anthropic.WithEnableTokenTailoring(true),
)
```

**高级模式**：

```go
// 自定义 token 限制和策略
model := anthropic.New("claude-3-5-sonnet",
    anthropic.WithEnableTokenTailoring(true),               // 必需：启用 token tailoring
    anthropic.WithMaxInputTokens(10000),                    // 自定义 token 限制
    anthropic.WithTokenCounter(customCounter),              // 可选：自定义计数器
    anthropic.WithTailoringStrategy(customStrategy),        // 可选：自定义策略
)
```

关于 Token 计算公式、裁剪策略和自定义策略的详细说明，请参考 [OpenAI Model 的 Token 裁剪部分](#7-token-token-tailoring)。

#### 5. 流式工具调用增量：ShowToolCallDelta

默认情况下，Anthropic 适配层会先在内部累积工具调用参数，等模型完成这次工具调用后，再通过最终响应的 `Response.Choices[0].Message.ToolCalls` 一次性返回完整参数。

`WithShowToolCallDelta` 用于在流式阶段透出 Anthropic 的 `input_json_delta` 分片。工具参数较长，或前端需要展示参数生成过程时，可以开启这个选项：

```go
llm := anthropic.New(
    "claude-sonnet-4-0",
    anthropic.WithShowToolCallDelta(true),
)
```

当启用 `WithShowToolCallDelta(true)` 时：

- 流式响应中会出现 `Response.Choices[0].Delta.ToolCalls`；
- `Delta.ToolCalls[*].Function.Arguments` 是本次新增的参数字符串片段，通常不是完整 JSON；
- `Delta.ToolCalls[*].ID` 和 `Index` 可用于把同一个工具调用的多个片段串起来；
- 最终响应仍然会在 `Response.Choices[0].Message.ToolCalls` 中返回完整工具调用，原有工具执行链路可以继续复用。

典型处理方式：

1. 在每个部分响应中读取
   `Response.Choices[0].Delta.ToolCalls[*].Function.Arguments`；
2. 按工具调用 `ID` 或 `Index` 分组，并按顺序追加 `Arguments` 片段；
3. 将累积后的字符串作为 JSON 参数处理；边生成边展示的场景可以先按字符串渲染，等它构成合法 JSON 后再反序列化。

## Provider

随着多个大模型供应商的出现，一些供应商定义了各自的 API 规范。目前，框架已接入 OpenAI 和 Anthropic 的 API，并以 Model 的形式提供，用户可以通过 `openai.New` 和 `anthropic.New` 来使用不同供应商的模型。

然而，不同供应商在实例化方式和配置项上存在差异，开发者在切换供应商时往往需要修改大量代码，增加了切换成本。

为了解决这一问题，Provider 提供了一个统一的模型实例化入口。开发者只需指定供应商和模型名称，其他配置项通过统一的 `Option` 管理，从而简化了供应商切换的复杂度。

Provider 支持以下 `Option`：

| Option                                                                                            | 说明                                           |
| ------------------------------------------------------------------------------------------------- | ---------------------------------------------- |
| `WithAPIKey` / `WithBaseURL`                                                                      | 设置模型的 API Key 和 Base URL                 |
| `WithHTTPClientName` / `WithHTTPClientTransport`                                                  | 配置 HTTP 客户端属性                           |
| `WithHeaders`                                                                                     | 追加 HTTP Header                               |
| `WithChannelBufferSize`                                                                           | 调整响应 channel 缓冲区容量                    |
| `WithCallbacks`                                                                                   | 配置 OpenAI / Anthropic 的请求、响应、流式回调 |
| `WithExtraFields`                                                                                 | 配置请求体自定义字段                           |
| `WithEnableTokenTailoring` / `WithMaxInputTokens`<br>`WithTokenCounter` / `WithTailoringStrategy` | Token 裁剪相关参数                             |
| `WithTokenTailoringConfig`                                                                        | 高级配置：自定义 token 裁剪预算参数            |
| `WithOpenAIOption` / `WithAnthropicOption`                                                        | 透传供应商原生 Option                          |

### 使用示例

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
    "trpc.group/trpc-go/trpc-agent-go/model/provider"
)

providerName := "openai"        // provider 支持 openai 和 anthropic.
modelName := "deepseek-v4-flash"

modelInstance, err := provider.Model(
    providerName,
    modelName,
    provider.WithAPIKey(c.apiKey),
    provider.WithBaseURL(c.baseURL),
    provider.WithChannelBufferSize(c.channelBufferSize),
    provider.WithEnableTokenTailoring(c.tokenTailoring),
    provider.WithMaxInputTokens(c.maxInputTokens),
    provider.WithHeaders(map[string]string{
        "X-Custom-Header": "custom-value",
        "X-Request-ID":    "req-123",
    }),
)

agent := llmagent.New("chat-assistant", llmagent.WithModel(modelInstance))
```

**高级配置：使用 TokenTailoringConfig**：

对于需要精细调整 token 分配策略的高级用户，可以使用 `WithTokenTailoringConfig`：

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/provider"
)

// 为所有 provider 自定义 token 裁剪预算参数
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

完整代码可参见 [examples/provider](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/provider)。

### 注册自定义 Provider

框架支持通过注册自定义 Provider 来接入其他大模型供应商或自定义实现的模型。

通过 `provider.Register` 可以定义根据 Options 创建自定义模型实例的方法。

```go
import "trpc.group/trpc-go/trpc-agent-go/model/provider"

provider.Register("custom-provider", func(opts *provider.Options) (model.Model, error) {
    return newCustomModel(opts.ModelName, WithAPIKey(opts.APIKey)), nil
})

customModel, err := provider.Model("custom-provider", "custom-model")
```

## 模型容灾（Failover）

`model/failover` 提供了一个按优先级顺序兜底的模型包装器。它可将多个 `model.Model` 组成主备链路，在主模型不可用时自动切到下一个候选模型，适用于主备域名、主备网关或不同模型提供方之间的切换场景。

**快速开始：**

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

`failover.New(...)` 返回普通的 `model.Model`，可以直接传给 `llmagent.WithModel(...)` 等接受 `model.Model` 的位置使用。完整示例见 [examples/model/failover](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/failover)。

**切换规则：**

- 按 `WithCandidates(...)` 传入的顺序依次尝试候选模型。
- 只有在收到首个非错误 chunk 之前，才允许从当前候选模型切换到下一个候选模型。
- 如果当前候选模型在此之前直接返回 `error`，或返回带 `Response.Error` 的错误响应，就会继续尝试下一个候选模型。
- 一旦已经向调用方返回过任意非错误 chunk，后续即使流式过程中再出错，也不会重放到备模型，而是直接将错误返回给调用方。

## 模型对冲（Hedge）

`model/hedge` 提供了一个用于对冲首 token 尾延迟的模型包装器。它会先启动主候选，再按配置的 hedge delay 逐步补发后续候选；如果当前已启动候选都已经失败，则会提前拉起下一个候选。谁先返回首个有意义响应，谁就成为本次请求的胜者，其余候选会被取消。

**快速开始：**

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

`hedge.New(...)` 同样返回普通的 `model.Model`，可以直接传给 `llmagent.WithModel(...)` 等接受 `model.Model` 的位置使用。上面这段代码使用包默认 delay；如果要显式控制补发时序，可继续使用 `WithDelay(...)` 或 `WithDelays(...)`。如果 hedge wrapper 会配合 context-threshold summary 或 token tailoring 使用，且候选模型的 context window 不同或未知，可以通过 `hedge.WithContextWindow(...)` 显式设置稳定的 wrapper window；否则只有当所有候选都暴露相同正数窗口时，wrapper 才会自动透传该共享窗口。完整示例见 [examples/model/hedge](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/hedge)。

**调度与提交规则：**

- 第一个候选总是在请求开始时立即启动。
- `WithDelay(...)` 表示相邻 hedge 候选的固定补发间隔；`WithDelays(...)` 可显式指定候选 `1..n` 的启动偏移。
- 如果当前所有已启动候选都已经失败，且仍有未启动候选，包装器会立即拉起下一个候选，而不是继续等待定时器。
- 只有真正开始产出有效内容的候选才会成为胜者；只返回空内容或元数据的响应不会抢占胜者。
- 一旦已经提交胜者，其他候选会被取消，后续只继续向调用方转发胜者的流。

**配置示例：**

下面的片段只展示调度配置差异。

```go
llm, err := hedge.New(
    hedge.WithCandidates(primary, backupA, backupB),
    hedge.WithDelay(100*time.Millisecond),
)
```

上面这段配置表示：

- `candidate[0]` 在 `0ms` 启动。
- `candidate[1]` 在 `100ms` 启动。
- `candidate[2]` 在 `200ms` 启动。

```go
llm, err := hedge.New(
    hedge.WithCandidates(primary, backupA, backupB),
    hedge.WithDelays(80*time.Millisecond, 250*time.Millisecond),
)
```

上面这段配置表示：

- `candidate[0]` 在 `0ms` 启动。
- `candidate[1]` 在 `80ms` 启动。
- `candidate[2]` 在 `250ms` 启动。

这里 `WithDelays(...)` 传入的是相对请求开始时刻的绝对启动偏移，不是相对上一个候选的增量间隔。

```go
llm, err := hedge.New(
    hedge.WithCandidates(primary, backupA, backupB),
    hedge.WithDelays(0, 0),
)
```

上面这段配置表示：

- `candidate[0]` 在 `0ms` 启动。
- `candidate[1]` 在 `0ms` 启动。
- `candidate[2]` 在 `0ms` 启动。

这相当于所有候选在请求开始时立即并发发起；如果是固定间隔模式，也可以写成 `WithDelay(0)`。

## ModelSelector

`ModelSelector` 用于在同一次 `runner.Run(...)` 中，为每次框架托管的 LLM 调用动态选择模型。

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

如果某个 `LLMAgent` 本身就有固定的模型选择策略，也可以在创建 Agent 时配置 `llmagent.WithModelSelector(...)`：

```go
a := llmagent.New(
    "assistant",
    llmagent.WithModel(defaultModel),
    llmagent.WithModelSelector(selectModel),
)
```

注意事项：

- 同时配置时，`agent.WithModelSelector(...)` 优先于 `llmagent.WithModelSelector(...)`。
- selector 返回 `nil, nil` 表示不切换模型，并保留当前 `inv.Model`；返回 error 会终止本次 LLM 调用。

完整示例见 [examples/model/selector](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/model/selector)。
