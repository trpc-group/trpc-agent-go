# Runner 组件使用手册

## 概述

Runner 提供了运行 Agent 的接口，负责会话管理和事件流处理。Runner 的核心职责是：获取或创建会话、生成 Invocation ID、通过 `agent.RunWithPlugins` 调用 Agent、处理返回的事件流并将非 partial 响应事件追加到会话中。

### 🎯 核心特性

- **💾 会话管理**：通过 sessionService 获取/创建会话，默认使用 inmemory.NewSessionService()
- **🔄 事件处理**：接收 Agent 事件流，将非 partial 响应事件追加到会话中
- **🆔 ID 生成**：自动生成 Invocation ID 和事件 ID
- **📊 可观测集成**：集成 telemetry/trace，自动记录 span
- **✅ 完成事件**：在 Agent 事件流结束后生成 `runner.completion` 事件
- **🔌 插件**：在 Runner 上注册一次，全局作用于该 Runner 管理的 Agent、Tool 和模型调用。

## 架构设计

```text
┌─────────────────────┐
│       Runner        │  - 会话管理
└─────────┬───────────┘  - 事件流处理
          │
          │ agent.RunWithPlugins(ctx, invocation, r.agent)
          │
┌─────────▼───────────┐
│       Agent         │  - 接收 Invocation
└─────────┬───────────┘  - 返回 <-chan *event.Event
          │
          │ 具体实现由 Agent 决定
          │
┌─────────▼───────────┐
│     Agent 实现      │  如 LLMAgent, ChainAgent 等
└─────────────────────┘
```

## 🚀 快速开始

### 📋 环境要求

- Go 1.21 或更高版本
- 有效的 LLM API 密钥（OpenAI 兼容接口）
- Redis（可选，用于分布式会话管理）

### 💡 最简示例

```go
package main

import (
	"context"
	"fmt"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/model/openai"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

func main() {
	// 1. 创建模型
	llmModel := openai.New("deepseek-v4-flash")

	// 2. 创建 Agent
	a := llmagent.New("assistant",
		llmagent.WithModel(llmModel),
		llmagent.WithInstruction("你是一个有帮助的 AI 助手"),
		llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}), // 启用流式输出
	)

	// 3. 创建 Runner
	r := runner.NewRunner("my-app", a)
	defer r.Close()  // 确保资源被清理 (trpc-agent-go >= v0.5.0)

	// 4. 运行对话
	ctx := context.Background()
	userMessage := model.NewUserMessage("你好！")

	eventChan, err := r.Run(ctx, "user1", "session1", userMessage, agent.WithRequestID("request-ID"))
	if err != nil {
		panic(err)
	}

	// 5. 处理响应
	for event := range eventChan {
		if event.Error != nil {
			fmt.Printf("错误: %s\n", event.Error.Message)
			continue
		}

		if len(event.Response.Choices) > 0 {
			fmt.Print(event.Response.Choices[0].Delta.Content)
		}
		// Recommended: stop when Runner emits its completion event.
		if event.IsRunnerCompletion() {
			break
		}
	}
}
```

### 🚀 运行示例

```bash
# 进入示例目录
cd examples/runner

# 设置API密钥
export OPENAI_API_KEY="your-api-key"

# 基础运行
go run main.go

# 使用Redis会话
docker run -d -p 6379:6379 redis:alpine
go run main.go -session redis

# 自定义模型
go run main.go -model "gpt-4o-mini"
```

### 💬 交互式功能

运行示例后，支持以下特殊命令：

- `/history` - 请求 AI 显示对话历史
- `/new` - 开始新的会话（重置对话上下文）
- `/exit` - 结束对话

当 AI 使用工具时，会显示详细的调用过程：

```text
🔧 工具调用：
   • calculator (ID: call_abc123)
     参数：{"operation":"multiply","a":25,"b":4}

🔄 执行中...
✅ 工具响应 (ID: call_abc123): {"operation":"multiply","a":25,"b":4,"result":100}

🤖 助手：我为您计算了 25 × 4 = 100。
```

## 🔧 核心 API

### Runner 创建

```go
// 基础创建
r := runner.NewRunner(appName, agent, options...)

// 常用选项
r := runner.NewRunner("my-app", agent,
    runner.WithSessionService(sessionService),  // 会话服务
)
```

### 🧩 按请求动态创建 Agent（Agent Factory）

默认情况下，`runner.NewRunner(...)` 需要你先把 `agent.Agent` 完整构建好，然后
Runner 会在每次请求里复用同一个 Agent 实例。

如果你的 Agent 配置需要 **跟当前请求绑定**（例如：提示词、模型、沙箱实例、工具集），
可以用“Agent Factory”在每次 `Runner.Run(...)` 时动态创建一个新的 Agent。

#### 方式 A：默认 Agent 按需创建

```go
r := runner.NewRunnerWithAgentFactory(
    "my-app",
    "assistant",
    func(ctx context.Context, ro agent.RunOptions) (agent.Agent, error) {
        // 你可以从 ro（或 ro.RuntimeState / ro.CustomAgentConfigs）读取
        // 本次请求的参数，然后据此构建 Agent。
        a := llmagent.New("assistant",
            llmagent.WithInstruction(ro.Instruction),
        )
        return a, nil
    },
)
```

#### 方式 B：注册多个命名工厂，并通过名字选择

```go
r := runner.NewRunner("my-app", defaultAgent,
    runner.WithAgentFactory("sandboxed", func(
        ctx context.Context,
        ro agent.RunOptions,
    ) (agent.Agent, error) {
        return llmagent.New("sandboxed"), nil
    }),
)

events, err := r.Run(ctx, userID, sessionID, message,
    agent.WithAgentByName("sandboxed"),
)
_ = events
_ = err
```

说明：

- 每次调用 `Runner.Run(...)`，Factory 会被调用一次。
- `agent.WithAgent(...)` 依然优先生效（测试时很方便）。
- Runner factory 用来选择本次 run 的 root Agent。如果你要配置父 Agent
  可以委托的专家 Agent，请使用 `WithSubAgents`。请求级或懒加载 SubAgent
  的写法见 [动态 SubAgent 与 Agent Factory](./multiagent.md#动态-subagent-与-agent-factory)。

#### Agent Factory 中的资源边界

`AgentFactory` 适合按请求拼装 Agent 配置，但它**不会改变资源所有权**。

- `Runner` 只负责调用 factory 获取一个 `agent.Agent`。
- `Runner.Close()` 只会关闭 Runner 自己创建或持有的资源；它**不会**
  自动关闭 factory 内部新建的 `tool.ToolSet`、临时 MCP 连接、沙箱会话
  等请求级资源。
- 原因是 `agent.Agent` 接口本身没有 `Close()`，因此 Runner 无法统一接管
  这类资源的释放。

实践建议：

- 如果某个 `ToolSet` 或外部连接适合跨请求复用，优先在 factory 外创建一次，
  然后在 factory 中复用；应用退出时再统一 `Close()`。
- 如果资源必须按请求创建，调用方需要在本次 run 结束后自行清理。
  常见做法是包装一个带清理逻辑的 Agent，或者在 Agent 的
  after callback 中执行清理。

这类边界在使用 MCP ToolSet 时尤其常见，详细说明可继续参考
`tool` 文档中的 ToolSet 生命周期章节。

### 让下一条用户消息继续回到某个 Agent

在多 Agent 对话里，transfer 过去的 SubAgent 可能会向用户补问信息。下一次
请求本质上是一次全新的 `Runner.Run(...)`，因此如果你希望下一条用户消息
继续回到刚才那个 Agent，就必须给 Runner 一个显式信号。

先在 Runner 上开启一次性路由消费能力：

```go
r := runner.NewRunner(
    "crm-app",
    coordinatorAgent,
    runner.WithAwaitUserReplyRouting(true),
)
```

然后有两种方式可以产出这条路由：

1. `LLMAgent`：开启 `llmagent.WithAwaitUserReplyTool(true)`，并在
   instruction 里要求模型在追问用户前先调用 `await_user_reply`
2. 自定义 Agent：在发出最终追问事件前，手动调用
   `agent.MarkAwaitingUserReply(invocation)`

#### 自定义 Agent 的底层示例

```go
type clarifierAgent struct{}

func (a *clarifierAgent) Run(
    ctx context.Context,
    inv *agent.Invocation,
) (<-chan *event.Event, error) {
    ch := make(chan *event.Event, 1)
    go func() {
        defer close(ch)

        if missingPhoneNumber(inv.Message) {
            _ = agent.MarkAwaitingUserReply(inv)
            _ = agent.EmitEvent(
                ctx,
                inv,
                ch,
                event.NewResponseEvent(
                    inv.InvocationID,
                    inv.AgentName,
                    &model.Response{
                        Done: true,
                        Choices: []model.Choice{{
                            Index: 0,
                            Message: model.Message{
                                Role:    model.RoleAssistant,
                                Content: "请问要保存的手机号是多少？",
                            },
                        }},
                    },
                ),
            )
            return
        }

        _ = agent.EmitEvent(
            ctx,
            inv,
            ch,
            event.NewResponseEvent(
                inv.InvocationID,
                inv.AgentName,
                &model.Response{
                    Done: true,
                    Choices: []model.Choice{{
                        Index: 0,
                        Message: model.Message{
                            Role:    model.RoleAssistant,
                            Content: "资料已更新。",
                        },
                    }},
                },
            ),
        )
    }()
    return ch, nil
}
```

这套能力的行为总结：

- 路由会以稳定的 Agent 路径形式存放在 session state 中，而不是去修改
  message role
- 它只消费一次，在下一条用户消息开始前就会被清掉
- `agent.WithAgent(...)` 和 `agent.WithAgentByName(...)` 仍然优先
- 如果记录的 Agent 路径已经失效，Runner 会清理掉脏路由，并回退到
  默认入口 Agent
- 对常见的 `coordinator + WithSubAgents(...)` 结构，Runner 会按完整的
  Agent 链路径恢复，不需要额外手工注册每个子 Agent

进阶说明：

- 内建 `Runner` 会自动记录稳定的根 Agent lookup key，包括
  `AgentFactory` 返回的运行时 `Info().Name` 与注册名不一致的场景。
- 如果你是在 `Runner` 之外手工构造并运行 Invocation，而且稳定的根
  lookup key 和 `inv.AgentName` 不一致，请在 Agent 发出最终追问前先调
  一次 `agent.SetAwaitUserReplyRootLookupName(inv, rootLookupName)`。

### 🔌 插件

Runner 插件是一类全局、Runner 作用域的 Hook（钩子）。只需要在创建 Runner 时
注册一次，后续该 Runner 执行的所有 Agent、Tool 和模型调用都会自动生效。

```go
import "trpc.group/trpc-go/trpc-agent-go/plugin"

r := runner.NewRunner("my-app", a,
    runner.WithPlugins(
        plugin.NewLogging(),
        plugin.NewGlobalInstruction("You must follow security policies."),
    ),
)
defer r.Close()
```

说明：

- 插件名在同一个 Runner 内必须唯一。
- 插件按注册顺序执行。
- 如果插件实现了 `plugin.Closer`，Runner 会在 `Close()` 时调用它。

如果插件只需要影响某一次运行，可以把它作为 RunOption 传给 `Run`：

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    plugin.WithPlugins(requestPlugin),
)
```

单次 Run 插件会排在 Runner 级插件之后执行，只对本次 `Run` 生效。Runner 不会在
本次运行结束时调用这些插件的 `Close()`；如果插件持有外部资源，调用方需要自行管理。
更完整的作用域、执行顺序和生命周期说明见 [插件文档](plugin.md)。

### 🔄 Ralph Loop Mode

Ralph Loop 是一种“外部循环（outer loop）”模式：不依赖 LLM 主观判断“我已经完成了”，
而是用可验证的完成条件来决定是否继续迭代执行。

常见完成条件：

- Assistant 输出包含完成承诺（completion promise），例如
  `<promise>DONE</promise>`。
- 校验命令退出码为 0（例如 `go test ./...`）。
- 通过 `runner.Verifier` 扩展自定义校验。
- 强烈建议设置 `MaxIterations` 作为安全阀。

```go
r := runner.NewRunner("my-app", a,
    runner.WithRalphLoop(runner.RalphLoopConfig{
        MaxIterations:     20,
        CompletionPromise: "DONE",
        VerifyCommand:     "go test ./... -count=1",
        VerifyTimeout:     2 * time.Minute,
    }),
)
```

当达到 `MaxIterations` 仍未满足完成条件时，Runner 会发出一个 error event，其错误类型为
`stop_agent_error`。

### 运行对话

```go
// 执行单次对话
eventChan, err := r.Run(ctx, userID, sessionID, message, options...)
```

#### RequestID（request identifier，请求标识）与运行控制

每次调用 `Runner.Run` 都是一轮 **run**。如果你需要取消某次 run，或者查询它的
运行状态，就需要一个 request identifier（requestID，请求标识）。

推荐由调用方自己生成 requestID，并通过 `agent.WithRequestID` 传入（比如用
Universally Unique Identifier（UUID，通用唯一标识）生成一个唯一字符串）。
Runner 会把它保存到 `RunOptions.RequestID`，并注入到每个事件 `event.Event` 的
`event.RequestID` 字段里。

```go
requestID := "req-123"

eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithRequestID(requestID),
)
if err != nil {
    panic(err)
}

managed := r.(runner.ManagedRunner)
status, ok := managed.RunStatus(requestID)
_ = status
_ = ok

// 用 requestID 取消本次 run。
managed.Cancel(requestID)
```

#### 在同一轮 run 中排队插入新的用户消息

有些场景下，你并不想启动第二轮 run，而是希望继续使用当前的
`requestID`，把新的 `role=user` 消息排队，等当前这一轮 assistant 处理完后，
再插入到同一轮 run 里。

可以使用 `runner.EnqueueUserMessage(...)`：

```go
requestID := "req-123"

eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    model.NewUserMessage("Draft a launch note."),
    agent.WithRequestID(requestID),
)
if err != nil {
    panic(err)
}

go func() {
    time.Sleep(time.Second)
    err := runner.EnqueueUserMessage(
        r,
        requestID,
        model.NewUserMessage("Also make the tone warmer."),
    )
    if err != nil {
        log.Printf("enqueue steer failed: %v", err)
    }
}()

_ = eventChan
```

可以把一次 assistant 输出看成一轮：

- 如果这次 assistant 只是普通回复，那么这一轮到 assistant 回复结束为止
- 如果这次 assistant 发起了 `tool_call`，那么这一轮要等这批 tool 全部执行完

新的用户消息只能插在两轮之间，不会插到一轮中间。

最直观的理解是：

```text
user(Q1)
assistant(tool_call A)
tool(result A)
user(Q2, queued steer)
assistant(...)
```

如果一条 assistant 消息里一次发起了多个 tool，那么也要等这一整轮结束：

```text
user(Q1)
assistant(tool_calls A, B)
tool(result A)
tool(result B)
user(Q2, queued steer)
assistant(...)
```

不会出现下面这种插法：

```text
user(Q1)
assistant(tool_calls A, B)
tool(result A)
user(Q2, queued steer)
tool(result B)
```

因为这会把同一轮里的 `tool_call -> tool_response` 结构拆开。

所以它的行为可以简单理解成：

- 这**不会**启动第二轮 run
- 新消息会先进入队列，不会立刻写 Session
- 只有上一轮 assistant 及其附属 tool 全部完成后，才会把消息追加进去
- 这能保证 `tool_call -> tool_response` 结构保持完整
- 如果 run 已经结束，enqueue 会返回错误

如果你想和实现对应起来看，它实际发生在一次 `runOneStep()` 结束之后、下一次
`runOneStep()` 开始之前。

可运行示例：`examples/steer/`

#### 逐个接收工具结果事件

当模型的一次回复请求多个工具时，Runner 默认会等待所有工具执行完，再发送一个
合并的 `tool.response` 事件。如果希望改为每个工具调用完成后分别发送一个结果事件，
可以为本次 `Run` 开启以下选项：

该选项仅适用于全部由 Runner 处理且不含 long-running 工具的多工具轮次；其他轮次
仍沿用原有的执行和事件行为。

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithToolResultEventPerCallEnabled(true),
)
```

开启后：

- 每个工具调用完成时，`eventChan` 都会收到一个最终的 `tool.response` 事件。
  每个事件只包含一个调用的结果，可以通过结果消息中的 `ToolID` 与原调用对应。
- 所有工具完成后，不会再额外发送一个合并结果事件。
- 每个结果事件会分别保存到 Session。
- 并行工具的结果按实际完成顺序发送，可能与模型发起调用的顺序不同。
- `StateDelta` 和 `Actions.SkipSummarization` 表示整个工具调用轮次的效果，不属于
  某个结果事件。前面的结果事件不携带这些值；正常完成时请从最后一个结果事件读取，
  提前出错时请从终止错误事件读取。

例如，模型依次请求 A 和 B，但 B 先完成：

```text
eventChan 收到：result B -> result A
提供给模型：result A -> result B
```

该选项只改变应用收到结果的时机。Runner 仍会等待所有工具调用完成后才发起下一次
模型请求，并按原始 tool-call 顺序把结果提供给模型。

#### 按请求覆盖 AppName（多租户隔离）

默认情况下，Runner 使用构造时传入的 `appName` 作为 session key 和事件过滤 key。
如果一个 Runner 实例需要同时服务多个项目或租户，可以在每次 `Run` 调用时通过
`agent.WithAppName` 覆盖 app name：

```go
// 一个 Runner，两个项目。
r := runner.NewRunner("default-app", myAgent)

// 项目 A — session 数据存储在 "project-a" 下。
evA, _ := r.Run(ctx, userID, sessionID, msg,
    agent.WithAppName("project-a"),
)

// 项目 B — session 数据存储在 "project-b" 下，与 A 完全隔离。
evB, _ := r.Run(ctx, userID, sessionID, msg,
    agent.WithAppName("project-b"),
)
```

当 **未传入** `WithAppName`（或值为空字符串）时，Runner 会回退到构造函数提供的
默认 app name。此覆盖影响的维度如下：

| 维度 | 默认（无覆盖） | 使用 `WithAppName("X")` |
|---|---|---|
| `session.Key.AppName` | 构造时 `appName` | `"X"` |
| 默认 `EventFilterKey` | 构造时 `appName` | `"X"` |

Runner 级别的其他注册（可观测性 `appid`、agent 注册表）仍然绑定到构造时的原始
`appName`。

> **说明**
>
> `appName` 不能为空。如果构造函数和 `WithAppName` 都没有提供非空值，
> session 服务会返回 `session.ErrAppNameRequired`。

#### DetachedCancel（忽略父 ctx cancel）

在 Go 里，`context.Context`（通常命名为 `ctx`）同时承载“取消信号”和“截止时间”。
默认情况下，父 `ctx` 被取消（cancel）时，Runner 会停止这次 run。

如果你希望父 `ctx` 的 cancel 不影响 run，但仍然要用超时来限制总运行时长，可以：

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithRequestID(requestID),
    agent.WithDetachedCancel(true),
    agent.WithMaxRunDuration(30*time.Second),
)
```

Runner 会取以下两者中较早的时间作为真正的超时上限：

- 父 `ctx` 的 deadline（如果存在）
- `MaxRunDuration`（如果设置了）

> **说明**
>
> 通过 [ACP 服务端](acp-server.md) 提供服务的 prompt 不支持 detached
> cancellation。ACP 服务端会让 prompt 始终保持与请求 `ctx` 关联，并覆盖通过
> `WithRunOptions` 或 `WithRunOptionsFunc` 配置的
> `agent.WithDetachedCancel(true)`。这样可以保证 ACP 取消既能阻止 prompt
> 在启动前继续执行，也能停止正在运行的 prompt。只有直接调用 Runner，或取消
> 契约允许父 `ctx` 取消后继续后台执行的其他集成方式，才应使用 detached
> cancellation。

#### 持久化被中断的 Assistant 文本（显式开启）

默认情况下，取消一个 streaming run 不会把 partial assistant chunk 写入
Session。这样可以保留“取消等于丢弃未完成回复”的语义。

如果你的产品形态需要“从上次被打断的位置继续”，可以显式开启该能力：
当取消发生在模型产出正常 final assistant 消息之前，Runner 会聚合已经发出的
assistant 文本 delta，合成一条非 partial 的 assistant 事件，经过 event plugin
处理后写入 Session。

作为 Runner 默认行为开启：

```go
r := runner.NewRunner("my-app", myAgent,
    runner.WithPersistInterruptedAssistant(true),
)
```

也可以只在单次 run 中开启：

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithPersistInterruptedAssistant(true),
)
```

如果 Runner 默认已经开启，也可以在单次 run 中关闭：

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithPersistInterruptedAssistant(false),
)
```

该选项只会持久化 assistant 文本 delta，不会把 tool-call delta、tool response
或已经完成的 assistant 消息转换成 interrupted assistant 事件。GraphAgent 复用
同一套 Runner event pipeline，因此 graph LLM 节点的文本 chunk 同样受该选项控制，
不需要额外的 graph 专用开关。

#### 停止工具后继续对话

沿用原来的 `userID` 和 `sessionID`，直接发送新的用户消息。

```go
eventChan, err := r.Run(ctx, userID, sessionID, model.NewUserMessage("刚才发生了什么？"))
```

在新的顶层用户轮次中，若沿用发起普通函数调用的 Responses 模型，LLMAgent 会按调用 ID 匹配
已保存的结果，不会重跑这些调用。真实结果会保留，包括空结果，以及能够明确归属到调用的
迟到结果。每个缺失结果仅在发给模型的请求中标记为“上次运行可能在结果记录前被打断，
执行状态未知”。Session 保留原始事件。如果之后保存了真实结果，下次请求会用它替换占位。
模型先前的回答可能仍说结果未知，提示词缓存也可能只能复用到这处变更之前。

使用自定义模型包装器时，如果发新消息仍报 `function call "..." has no tool result`，
请检查包装器是否将 `model.ProviderDataProjector` 转发给底层 Responses 模型，以便 Runner 匹配原生调用 ID。
使用工具命名空间时，还需要转发
`model.ProviderDataRequestProjector` 以解析注册的工具名。Chat、`tool_search` 和其他
provider action 保持原有行为。

Runner 默认合并保存并行工具的结果。如果 A 已返回、B 仍在运行，停止时整批结果还没写入
Session，模型会看到 A 和 B 都是未知。开启 `agent.WithToolResultEventPerCallEnabled(true)`
后，如果 A 的结果已经写入 Session，模型能看到 A 的真实结果，只有 B 标为未知。

#### 中断恢复（工具优先继续执行）

要执行上次挂起的工具调用，传入空消息和 `agent.WithResume(true)`。

```go
eventChan, err := r.Run(ctx, userID, sessionID, model.Message{}, agent.WithResume(true))
```

使用 LLMAgent 时，Runner 检查 Session 中最后一条已保存的事件。如果它是带
`tool_calls` 的 assistant 回复，Runner 会使用当前 Agent 的工具和回调执行这些调用，
保存结果后再请求模型。对于 Responses，Runner 会在执行工具前检查所选模型是否与已保存的调用匹配。
如果工具之前已产生外部副作用，但结果尚未保存，重试可能重复执行该操作。当前挂起轮次
仍按原有方式恢复；已被后续用户消息取代的旧函数调用轮次，则按上文所述仅修复发出的请求，
不会重新执行其中的工具。

如果挂起的调用是 `AgentTool`（包括动态 AgentTool），子 Agent 会以该调用的输入启动新任务，
不会继承父级运行的 `agent.WithResume(true)`。

**显式恢复的已知限制。** 并行调用 A 和 B 时，如果最后一条事件是 A 的结果，B 的结果尚未保存，
Runner 会跳过工具恢复，并在发送 Responses 请求前报告缺少 B 的结果。此时可以在同一 Session
发新消息继续聊。模型会收到 A 的真实结果和 B 的状态未知提示，Runner 不会重新执行这两个工具。
[恢复问题跟踪](https://github.com/trpc-group/trpc-agent-go/issues/2757) · [Responses 工具恢复说明](https://github.com/trpc-group/trpc-agent-go/blob/main/model/openai/sdkv3/responses/README.md#tool-recovery-boundaries)

#### Tool Call 参数自动修复

部分模型在生成 `tool_calls` 时，可能产出非严格 JSON 的参数（例如对象 key 未加引号、尾逗号等），从而导致工具执行或外部解析失败。

在 `runner.Run` 中启用 `agent.WithToolCallArgumentsJSONRepairEnabled(true)` 后，框架会对 `toolCall.Function.Arguments` 做一次尽力修复，详细使用方法可参照 [ToolCall 参数自动修复](./runner.md#tool-call)。

#### 传入对话历史（auto-seed + 复用 Session）

如果上游服务已经维护了会话历史，并希望让 Agent 看见这些上下文，可以直接传入整段
`[]model.Message`。Runner 会在 Session 为空时自动将其写入 Session，并在随后的轮次将
新事件（工具调用、后续回复等）继续写入。

方式 A：使用便捷函数 `runner.RunWithMessages`

```go
msgs := []model.Message{
    model.NewSystemMessage("你是一个有帮助的助手"),
    model.NewUserMessage("第一条用户输入"),
    model.NewAssistantMessage("上一轮助手回复"),
    model.NewUserMessage("新的问题是什么？"),
}

ch, err := runner.RunWithMessages(ctx, r, userID, sessionID, msgs, agent.WithRequestID("request-ID"))
```

示例：`examples/runwithmessages`（使用 `session/noop`，并在每次请求中通过
`RunWithMessages` 传入业务侧维护的完整历史）

方式 B：通过 RunOption 显式传入（与 Python ADK 一致的理念）

```go
msgs := []model.Message{ /* 同上 */ }
ch, err := r.Run(ctx, userID, sessionID, model.Message{}, agent.WithMessages(msgs))
```

注意：当显式传入 `[]model.Message` 时，Runner 会在 Session 为空时自动把这段历史写入
Session。内容处理器不会读取这个选项，它只会从 Session 事件中派生消息（或在 Session
没有事件时回退到单条 `invocation.Message`）。`RunWithMessages` 仍会把最新的用户消息写入
`invocation.Message`。

如果上游业务负责持久化完整历史，并且不希望 Runner 跨请求保存 Session，可以给 Runner 注入 `session/noop`，并在每次请求中通过 `RunWithMessages` 传入更新后的完整历史。Noop 仍保留单次 `Run` 所需的临时 Session，但不会自动恢复上一轮数据。详见 [无持久化（Noop）](./session/noop.md)。

#### 用户消息改写

`agent.WithUserMessageRewriter(...)` 用于在当前轮运行开始前改写用户消息。改写结果会直接作为本轮实际生效的输入写入 Session，并在后续轮次继续参与会话构建。该能力适用于补充业务上下文、整理用户表达，或将一条输入拆成多条更适合模型处理的消息。

`UserMessageRewriter` 的签名如下：

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/model"
)

type UserMessageRewriter func(
    ctx context.Context,
    args *UserMessageRewriteArgs,
) ([]model.Message, error)

type UserMessageRewriteArgs struct {
    AppName         string
    UserID          string
    SessionID       string
    RequestID       string
    OriginalMessage model.Message
}
```

其中 `OriginalMessage` 表示本轮原始用户输入，其他字段则提供本次运行的稳定标识。

返回结果会按原顺序处理，最后一条会成为本轮的 `invocation.Message`，前面的消息会作为同一轮的前置消息写入 Session。因此，这个接口既可以用于 `1 -> 1` 的轻量改写，也可以用于 `1 -> N` 的消息展开。本次调用如果同时通过 `agent.WithMessages(...)` 传入了一段历史消息，改写结果也会一并写入这段历史。rewriter 不能返回空切片；返回空结果时，Runner 会直接返回错误。

示例：

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent"
    "trpc.group/trpc-go/trpc-agent-go/model"
)

func rewriteUserMessage(
    ctx context.Context,
    args *agent.UserMessageRewriteArgs,
) ([]model.Message, error) {
    raw := strings.TrimSpace(args.OriginalMessage.Content)
    if raw == "" {
        return []model.Message{args.OriginalMessage}, nil
    }
    if needsContext(raw) {
        const toolCallID = "call_business_context"
        businessContext := loadBusinessContext(raw)
        return []model.Message{
            model.NewUserMessage("请先结合以下业务上下文理解用户问题。"),
            {
                Role:    model.RoleAssistant,
                Content: "我会先读取业务上下文，再整理用户请求。",
                ToolCalls: []model.ToolCall{{
                    Type: "function",
                    ID:   toolCallID,
                    Function: model.FunctionDefinitionParam{
                        Name:      "load_business_context",
                        Arguments: []byte(`{"source":"crm"}`),
                    },
                }},
            },
            model.NewToolMessage(toolCallID, "load_business_context", businessContext),
            model.NewUserMessage(raw),
        }, nil
    }
    return []model.Message{
        model.NewUserMessage("请将下面的问题整理成一条更清晰、完整的用户请求：" + raw),
    }, nil
}

eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    userMessage,
    agent.WithUserMessageRewriter(rewriteUserMessage),
)
```

完整示例可参考 [examples/usermessagerewriter](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/usermessagerewriter)。

#### 注入单次请求上下文（非持久化）

如果你需要为**本轮**提供额外上下文（例如“rules”、动态约束、检索结果、背景知识），但又不希望把它写入 session transcript，可以使用这些 RunOption：

- `agent.WithInjectedContextMessages(...)`：把消息注入到 **session history 之前**
- `agent.WithLateContextMessages(...)`：把消息注入到 **贴近最新用户回合**
  （历史之后，插入到最后一个 user message 之前）

两者都只影响本次模型请求，不会持久化到 Session 事件中。

可运行示例：`examples/prompt/late_context_messages`。

#### 按 `nodeID` 覆盖指定节点的运行时 surface

如果你需要在一次 `runner.Run(...)` 中只修改某个节点，而不是修改整个 Agent，可以传入
`agent.WithSurfacePatchForNode(nodeID, patch)`。

```go
var patch agent.SurfacePatch
patch.SetInstruction("Answer in one short paragraph.")

events, err := r.Run(
    ctx,
    userID,
    sessionID,
    model.NewUserMessage("Summarize this report."),
    agent.WithSurfacePatchForNode(nodeID, patch),
)
```

推荐先通过 `structure.Export(...)` 获取稳定 `nodeID`，再把它传给
`WithSurfacePatchForNode(...)`。同一次运行中如果要覆盖多个节点，可以重复传多个
`WithSurfacePatchForNode(...)`。完整说明与更多示例见
[Agent 使用文档：按 `nodeID` 覆盖运行时 surface](./agent.md#nodeid-surface)。

#### 按运行临时覆盖 `code executor`

如果需要为会从 `RunOptions.CodeExecutor` 解析执行器的 Agent 在不同请求中指定不同的执行环境，例如 `LLMAgent`，可以在 `runner.Run(...)` 中直接传入 `agent.WithCodeExecutor(exec)`。

```go
events, err := r.Run(
    ctx,
    userID,
    sessionID,
    model.NewUserMessage("Run the release checklist skill."),
    agent.WithCodeExecutor(containerExec),
)
```

说明：

- 该选项仅对当前这一次 `runner.Run(...)` 调用生效，不会修改 Agent 的默认配置。
- 该选项仅对会读取 `RunOptions.CodeExecutor` 的 Agent 生效；如果使用自定义 Agent，请确认其实现会处理该运行参数。
- 如果创建 Agent 时已经设置 `llmagent.WithCodeExecutor(...)`，则此处传入的执行器会在本次运行中临时覆盖默认值。
- 本次运行中会从 `RunOptions.CodeExecutor` 解析执行器的能力（例如 `workspace_exec`）会使用此处传入的执行器。
- 如果你不希望模型自动执行回复中的 Markdown 围栏代码，可在创建 Agent 时设置 `llmagent.WithEnableCodeExecutionResponseProcessor(false)`。更多说明见 [Skill 文档](./skill.md)。

## ✅ 图式流程的“优雅结束”与最终结果读取

很多同学在使用 GraphAgent（图式智能体）时，会误把 `Response.IsFinalResponse()` 当作“流程完成”的信号。请注意：`IsFinalResponse()` 只是“大模型本轮回复已结束”，但图上后续节点（例如 `output` 汇总节点）仍可能在继续执行。

最稳妥、统一的做法是：以 Runner 的“完成事件”作为运行结束的唯一判据：

```go
for e := range eventChan {
    // ... 处理流式分片、工具可视化等
    if e.IsRunnerCompletion() { // Runner 的终止事件
        break
    }
}
```

此外，Runner 会把图在完成时的最终快照传递到这条“最后事件”里，因此你可以直接从该事件的 `StateDelta` 里读取图的最终输出（例如 `graph.StateKeyLastResponse` 对应的文本）：

```go
import (
    "encoding/json"
    "fmt"
    "trpc.group/trpc-go/trpc-agent-go/graph"
)

for e := range eventChan {
    if e.IsRunnerCompletion() {
        if b, ok := e.StateDelta[graph.StateKeyLastResponse]; ok {
            var final string
            _ = json.Unmarshal(b, &final)
            fmt.Println("\nFINAL:", final)
        }
        break
    }
}
```

这样应用层可以始终“看最后一条事件”来判断流程结束并读取最终结果，避免因为提前退出而错过 `output` 等后续节点。

#### 图完成前就致命退出时，如何只看最后一条事件拿到错误信息

有些运行不会走到最终的 `graph.execution` 完成事件，就已经因为致命错误提前结束。一个很常见的场景是：

如果你想看 graph、Runner、subgraph、A2A 串起来的完整推荐方案，见
[Error Handling](error-handling.md)。

- 某个节点回调先发出一条自定义 `StateDelta`，里面带了致命错误详情
- 随后流程直接中止，图本身来不及产出正常的最终快照

这时 Runner 仍然会发出最后那条 `runner.completion` 事件。对于这种真正的致命错误
（不包括 `stop_agent_error` 这种受控停止），Runner 现在会把“可安全兜底”的业务状态
带到这条最后事件上：

- `StateDelta`：错误路径上累计出来的状态增量

这里有两个细节要注意：

- `Response.Error` 仍然只保留在原始致命错误事件上，这样下游翻译层依然可以把
  `runner.completion` 当作正常的结束信号处理。
- `graph.MetadataKeyNode`、`graph.MetadataKeyTool` 这类图元数据键会在兜底复制时被过滤掉，
  避免 AGUI 这类消费者把节点/工具生命周期事件重复翻译一遍。

这样业务代码就可以继续保持同一个规则：优先看最后一条事件里的业务错误详情，而不是为了拿错误信息去遍历整条事件流。

如果 graph 侧用了 `graph.NewExecutionErrorCollector()`，那么这条
`StateDelta` 里的 `execution_errors` 也可能来自默认 recoverable 约定，
例如错误实现了 `Recoverable() bool`，或者通过
`graph.MarkRecoverable(err)` 做了显式标记。

示例：

```go
package main

import (
    "context"
    "encoding/json"
    "fmt"

    "trpc.group/trpc-go/trpc-agent-go/event"
    "trpc.group/trpc-go/trpc-agent-go/graph"
    "trpc.group/trpc-go/trpc-agent-go/model"
)

const stateKeyNodeFatal = "node_fatal_error"

type RunSummary struct {
    TransportError  *model.ResponseError
    FatalDetail     map[string]any
    ExecutionErrors []graph.ExecutionError
}

func ConsumeRun(
    ctx context.Context,
    eventChan <-chan *event.Event,
) (*RunSummary, error) {
    summary := &RunSummary{}

    for {
        select {
        case <-ctx.Done():
            return nil, ctx.Err()
        case evt, ok := <-eventChan:
            if !ok {
                return summary, nil
            }
            if evt.Response != nil && evt.Response.Error != nil {
                summary.TransportError = evt.Response.Error
            }
            if !evt.IsRunnerCompletion() {
                continue
            }

            if b, ok := evt.StateDelta[stateKeyNodeFatal]; ok {
                var detail map[string]any
                if err := json.Unmarshal(b, &detail); err != nil {
                    return nil, err
                }
                summary.FatalDetail = detail
            }

            executionErrors, err := graph.ExecutionErrorsFromStateDelta(
                evt.StateDelta,
                graph.StateKeyExecutionErrors,
            )
            if err != nil {
                return nil, err
            }
            summary.ExecutionErrors = executionErrors
            return summary, nil
        }
    }
}

func PrintSummary(summary *RunSummary) {
    if summary.TransportError != nil {
        fmt.Printf(
            "transport error: type=%s code=%s message=%s\n",
            summary.TransportError.Type,
            ptrValue(summary.TransportError.Code),
            summary.TransportError.Message,
        )
    }
    if summary.FatalDetail != nil {
        fmt.Printf("fatal detail: %+v\n", summary.FatalDetail)
    }
    for _, record := range summary.ExecutionErrors {
        if record.Error == nil {
            continue
        }
        fmt.Printf(
            "execution error: severity=%s node=%s code=%s message=%s\n",
            record.Severity,
            record.NodeName,
            ptrValue(record.Error.Code),
            record.Error.Message,
        )
    }
}

func ptrValue(value *string) string {
    if value == nil {
        return ""
    }
    return *value
}
```

建议按下面这个心智模型理解：

- 正常成功且图产出了完成事件：从 completion event 的 `StateDelta` 里读取最终输出
  （例如 `graph.StateKeyLastResponse`）
- 图完成前就致命退出：从同一条 completion event 的自定义 fatal key 里读取错误信息；
  如果还需要结构化的 `Response.Error`，它仍然保留在原始致命错误事件上
- `stop_agent_error`：仍然被视为“受控停止”信号，不会再重复镜像到 completion event

#### 🔁 开关：让 Graph 的 LLM 节点输出最终响应事件

在 GraphAgent 里，一次 `Run` 可能会在多个节点里多次调用 LLM。当开启流式输出时，
一次模型调用通常会产生一串事件：

- 分片（`partial`）事件：`IsPartial=true`、`Done=false`，增量文本在
  `choice.Delta.Content`
- 模型调用的最终事件：`IsPartial=false`、`Done=true`，完整文本在
  `choice.Message.Content`

默认情况下，Graph 的 LLM 节点只输出分片事件，不输出最终 `Done=true` 的 assistant 消息
事件。这样可以避免“中间节点的输出”被当作普通助手回复（例如被 Runner 写进会话，或被
上层用户界面直接展示）。

如果你希望 Graph 的 LLM 节点也输出最终 `Done=true` 的 assistant 消息事件，可以开启这个
RunOption：

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithGraphEmitFinalModelResponses(true),
)
```

行为总结：

先讲清楚一句话：这个开关控制的是“图里每个 LLM 节点是否要额外输出最终 `Done=true`
的消息事件”，它不等价于“Runner 的完成事件一定会带（或一定不会带）
`Response.Choices`”。

假设你的图是：`llm1 -> llm2 -> llm3`，最后由 `llm3` 产出最终答案：

- 情况 1：`agent.WithGraphEmitFinalModelResponses(false)`（默认）
  - `llm1/llm2/llm3`：只输出分片事件（`Done=false`），不输出最终 `Done=true` 的
    assistant 消息事件。
  - Runner 完成事件：为了让“只看最后一条事件也能拿到最终答案”，Runner 会把 `llm3`
    的最终结果回显到完成事件的 `Response.Choices`（前提是图的完成事件里带了
    `Response.Choices`）。同时，最终文本也始终能从
    `StateDelta[graph.StateKeyLastResponse]` 读取。
- 情况 2：`agent.WithGraphEmitFinalModelResponses(true)`
  - `llm1/llm2/llm3`：除了分片事件外，还会各自输出最终 `Done=true` 的 assistant
    消息事件（因此中间节点也可能出现完整 assistant 消息，Runner 也可能把这些非分片事件
    写入会话）。
  - Runner 完成事件：为了避免和 `llm3` 的最终消息重复展示，Runner 会用响应 ID 做去重；
    当它确认“最终消息已在前面的事件里出现过”时，就会省略回显，因此完成事件的
    `Response.Choices` 可能为空，这是预期行为。最终文本仍然以
    `StateDelta[graph.StateKeyLastResponse]` 为准。

建议：在 GraphAgent 场景里，请始终以 Runner“完成事件”的 `StateDelta` 作为最终输出的
唯一来源（例如 `graph.StateKeyLastResponse`）。当开启该选项时，请把“完成事件”里的
`Response.Choices` 当作可选字段，不要作为唯一依赖。

#### 开关：只保留 terminal Graph 消息事件

当一个图里有多个 LLM 节点或多个子 Agent 节点时，业务侧拿到的消息流里可能会出现前面
节点的中间草稿。为了保持 100% 向后兼容，这仍然是默认行为。

如果你希望“对调用方可见”的消息流只保留 terminal 节点的消息事件，可以开启：

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithGraphTerminalMessagesOnly(true),
)
```

行为总结：

- 默认值（`false`）：完全不变，仍然会转发中间图节点的消息事件。
- 开启后（`true`）：对调用方可见的消息事件会被限制为 terminal LLM 节点和 terminal
  子 Agent 节点。
- 如果图的最后一步是并行的，所有 terminal 节点都会保留，不会强行只留最快或最后一条。
- 图内部执行不会变。state 传递、历史聚合、tracing、token 统计仍然基于完整原始事件流。

这个开关适合“产品只想流式展示最后一个用户可见步骤”的场景，同时又不影响图内部多个
节点之间的协作。

如果你的图里用到真实的 LLM 节点，并且你还希望看到 terminal 节点的最终
`Done=true` assistant 消息事件，请配合
`agent.WithGraphEmitFinalModelResponses(true)` 使用。可参考
`examples/graph/terminal_messages_only`。

#### 🎛️ 开关：StreamMode

Runner 支持在事件到达业务代码之前先做一次过滤：你可以用一个 RunOption 来选择
“本次运行”向 `eventChan` 转发哪些类别的事件。

使用 `agent.WithStreamMode(...)`：

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithStreamMode(agent.StreamModeMessages),
)
```

支持的模式（图相关事件需要图式工作流）：

- `messages`：模型输出事件（例如 `chat.completion.chunk`）
- `latency_diagnostics`：携带可解析、非 null 的 `event.LatencyDiagnostic` 扩展的
  `preprocessing.status` 事件
- `updates`：`graph.state.update` / `graph.channel.update` / `graph.execution`
- `checkpoints`：`graph.checkpoint.*`
- `tasks`：任务生命周期事件（`graph.node.*`、`graph.pregel.*`）
- `debug`：组合 `checkpoints` + `tasks` 的预设
- `custom`：节点主动发出的自定义事件（`graph.node.custom`）

注意事项：

- 同一次 `WithStreamMode` 调用中传入多个模式时取并集，每条匹配事件只转发一次。
  再次调用会覆盖前一次的模式选择。
- `debug` 是已有类别的组合预设，不是另一个互斥的基础类别，也不包含延迟诊断。
- 未调用 `WithStreamMode` 时不启用 StreamMode 过滤；显式调用无参数的
  `WithStreamMode()` 会启用空选择，只转发错误事件和 Runner 生成的完成事件。
- 选择全部支持的模式不等于关闭过滤：成功的 `tool.response` 和 `agent.transfer`
  事件不匹配任何类别，仍会被过滤。`custom` 只匹配 `graph.node.custom`。
- 携带 `Response.Error` 的事件不受 StreamMode 过滤限制；Runner 最终生成的
  `runner.completion` 也不受所选类别限制。
- StreamMode 过滤不会跳过 Runner 内部的事件处理或持久化规则。部分 Graph 事件的
  生成逻辑也会检查所选模式，具体行为如下；这些既有生成行为与过滤是不同的环节。
- 当选择 `agent.StreamModeMessages` 时，Runner 会为本次运行自动开启 Graph 的最终响应事件
  输出。若你需要关闭该行为，请在 `agent.WithStreamMode(...)` 之后调用
  `agent.WithGraphEmitFinalModelResponses(false)` 覆盖。
- Graph checkpoint 生命周期事件需要选择 `checkpoints` 或 `debug` 才会生成；
  禁用 Graph executor 事件时仍不会生成。未配置 StreamMode 不会开启这类事件的生成。

若要在接收模型消息的同时展示模型调用前的处理进度，需要开启诊断事件并订阅两种类别：

```go
eventChan, err := r.Run(ctx, userID, sessionID, message,
    agent.WithLatencyDiagnostics(true),
    agent.WithStreamMode(
        agent.StreamModeMessages,
        agent.StreamModeLatencyDiagnostics,
    ),
)
```

例如，上下文压缩在创建摘要前发出 `started`，之后发出终态
（`completed`、`skipped` 或 `error`）。这些事件与模型输出通过同一个 channel 传递。
业务可用 `event.GetExtension[event.LatencyDiagnostic]` 读取扩展，选择需要展示的阶段，
例如 `context_compaction`。

这里订阅的是延迟诊断状态事件，不是 OpenTelemetry span。当前数据包含阶段、状态和
上下文信息，不含耗时字段。普通 LLMAgent 经 Runner 运行时同样可以使用此订阅，
不要求使用 Graph。

`latency_diagnostics` 只控制转发，不会开启诊断事件或触发压缩。
`WithLatencyDiagnosticsEvents(false)` 仍会禁止诊断事件产生。
只订阅 `messages` 时仍会过滤诊断；未配置 StreamMode 时保留默认的不过滤行为。
`debug` 和 `custom` 不包含诊断。A2A Part 或 UI 进度事件等协议转换仍由业务完成。

## 💾 会话管理

### 内存会话（默认）

```go
import "trpc.group/trpc-go/trpc-agent-go/session/inmemory"

sessionService := inmemory.NewSessionService()
r := runner.NewRunner("app", agent,
    runner.WithSessionService(sessionService))
```

### Redis 会话（分布式）

```go
import "trpc.group/trpc-go/trpc-agent-go/session/redis"

// 创建 Redis 会话服务
sessionService, err := redis.NewService(
    redis.WithRedisClientURL("redis://localhost:6379"))

r := runner.NewRunner("app", agent,
    runner.WithSessionService(sessionService))
```

### 会话配置

```go
// Redis 支持的配置选项
sessionService, err := redis.NewService(
    redis.WithRedisClientURL("redis://localhost:6379"),
    redis.WithSessionEventLimit(1000),         // 限制会话事件数量
    // redis.WithRedisInstance("redis-instance"), // 或使用实例名
)
```

## 🤖 Agent 配置

Runner 的核心职责是管理 Agent 的执行流程。创建好的 Agent 需要通过 Runner 执行。

### 基础 Agent 创建

```go
// 创建基础 Agent（详细配置参见 agent.md）
agent := llmagent.New("assistant",
    llmagent.WithModel(model),
    llmagent.WithInstruction("你是一个有帮助的 AI 助手"))

// 使用 Runner 执行 Agent
r := runner.NewRunner("my-app", agent)
```

### 在请求级别切换 Agent

Runner 支持在构造时注册多个可选 Agent，并在单次 Run 时切换。

```go
reader := llmagent.New("agent1", llmagent.WithModel(model))
writer := llmagent.New("agent2", llmagent.WithModel(model))

r := runner.NewRunner("appName", reader, // 使用 reader agent 作为默认 agent
    runner.WithAgent("writer", writer),  // 按名称注册可选 Agent
)

// 使用 reader agent 作为默认 agent
ch, err := r.Run(ctx, userID, sessionID, msg)

// 通过 Agent Name 指定使用 writer agent
ch, err := r.Run(ctx, userID, sessionID, msg, agent.WithAgentByName("writer"))

// 直接传入实例，无需预注册。
custom := llmagent.New("custom", llmagent.WithModel(model))
ch, err := r.Run(ctx, userID, sessionID, msg, agent.WithAgent(custom))
```

- `runner.NewRunner("appName", agent)`：在创建 runner 时设置默认 Agent；
- `runner.WithAgent("agentName", agent)`: 在创建 Runner 时预注册一个 Agent，供后续请求按名称切换；
- `agent.WithAgentByName("agentName")`: 在单次请求里通过名称选用已注册的 Agent；
- `agent.WithAgent(agent)`: 在单次请求里直接传入一个 Agent 实例临时覆盖，无需预注册。

Agent 生效优先级：`agent.WithAgent` > `agent.WithAgentByName` > `runner.NewRunner` 设置的默认 Agent。

### 生成配置

Runner 会将生成配置传递给 Agent：

```go
// 辅助函数
func intPtr(i int) *int           { return &i }
func floatPtr(f float64) *float64 { return &f }

genConfig := model.GenerationConfig{
    MaxTokens:   intPtr(2000),
    Temperature: floatPtr(0.7),
    Stream:      true,  // 启用流式输出
}

agent := llmagent.New("assistant",
    llmagent.WithModel(model),
    llmagent.WithGenerationConfig(genConfig))
```

### 工具集成

工具配置在 Agent 中完成，Runner 负责运行包含工具的 Agent：

```go
// 创建工具（详细配置参见 tool.md）
tools := []tool.Tool{
    function.NewFunctionTool(myFunction, function.WithName("my_tool")),
    // 更多工具...
}

// 将工具添加到 Agent
agent := llmagent.New("assistant",
    llmagent.WithModel(model),
    llmagent.WithTools(tools))

// Runner 运行配置了工具的 Agent
r := runner.NewRunner("my-app", agent)
```

**工具调用流程**：Runner 本身不直接处理工具调用，具体流程如下：

1. **传递工具**：Runner 通过 Invocation 将上下文传递给 Agent
2. **Agent 处理**：Agent.Run 方法负责具体的工具调用逻辑
3. **事件转发**：Runner 接收 Agent 返回的事件流并转发
4. **会话记录**：将非 partial 响应事件追加到会话中

### 多 Agent 支持

Runner 可以执行复杂的多 Agent 结构（详细配置参见 multiagent.md）：

```go
import "trpc.group/trpc-go/trpc-agent-go/agent/chainagent"

// 创建多 Agent 组合
multiAgent := chainagent.New("pipeline",
    chainagent.WithSubAgents([]agent.Agent{agent1, agent2}))

// 使用同一个 Runner 执行
r := runner.NewRunner("multi-app", multiAgent)
```

## 观测每次模型调用的上下文窗口

```go
option := agent.WithContextWindowUsage(nil, func(_ context.Context, u agent.ContextWindowUsage) {
    if data, err := json.Marshal(u); err == nil {
        fmt.Println(string(data))
    }
})
events, err := r.Run(ctx, userID, sessionID, message, option)
```

默认关闭。将选项传给 `Runner.Run`，按正常流程处理错误并消费事件流。
第二个参数是同步回调，传入 `nil` 关闭采集。LLM Flow 每次逻辑调用结束时
通知一次，流式分片不累加，模型调用前被回调短路则跳过。并发运行时请使用
并发安全的计数器和回调。快照只含标识和统计量，回调可以保留快照。

每次选定模型后，按以下优先级为本次统计选择一个计数器：

1. `agent.WithContextWindowUsage(counter, observe)` 显式传入的非空计数器，只覆盖统计。
2. 第一个参数为 `nil` 时，复用当前模型通过 `WithTokenCounter` 显式配置的计数器。
   模型内部用于裁剪的隐式默认值不算显式配置，未开启裁剪也可复用。
3. 模型不提供计数器或返回 `nil` 时，使用 `summary.SetTokenCounter` 设置的进程默认值，
   未设置时使用 `model.NewSimpleTokenCounter()`。

自定义计数器只需实现 `model.TokenCounter` 的 `CountTokens` 和 `CountTokensRange`
（范围为 `[start, end)`），并将实例作为第一个参数传入。输入消息只读。
自定义模型可选实现 `model.TokenCounterProvider`，通过 `TokenCounter() model.TokenCounter`
提供自己的计数器。选定后发生计数错误会标记 `Incomplete`，不会混用其他计数器补算。

- `PromptTokens` 保留模型报告的原值。`InputTokens` 根据缓存口径计算包含缓存的输入总量。
  有缓存但口径不明时，保留原值并将归一化总量留空。
- `EstimatedTotal` 独立估算框架回调后的消息和可见工具声明，早于模型适配器转换与裁剪。
  `WindowRatio` 优先使用 `InputTokens`，缺失时使用估算。上限由
  `agent.WithModelContextWindow` 覆盖或从模型解析，未知时占比为空。
- `InputTokenDelta` 为 `InputTokens - EstimatedTotal`，任一总量未知时不提供。
  正值表示低估，负值表示高估。差额可能来自协议格式、分词器或裁剪，不等同于协议开销。
- `Segments` 按系统提示、规则、技能、会话、工具、插件等来源记录本地写入估值。
  分项之和可能与整体不同。模型总量不用于反推分项。自定义工具可以实现
  `ToolOrigin() tool.Origin` 提供来源，也可以用 `tool.WithOrigin` 包装任意工具。
  内置工具使用 `tool.Origin*` 常量，默认使用 `tool.OriginUnknown`。
- `tools` 统计工具声明；`conversation/tool_result` 按工具名统计返回内容，不再重复计入
  `history`。`skills/skills_loaded` 按技能名记录正文和所选文档，包括替换工具结果的内容。
  `skills/skills_overview` 按名称记录默认渲染的完整目录项，共享说明、截断名单和自定义
  渲染结果不填 `Name`。
- `conversation/current_input` 统计当前用户输入，包括 Runner 已写入会话的本轮输入。
  之前的对话和预置历史归入 `history`。
- 具名插件在 `BeforeModel` 中插入消息、前插或追加文本时，按插件名记录净增量。
  替换或删除原有内容会标记 `Incomplete`。分项保留写入时估值，整体按回调后的框架请求独立估算。
- `Tailored` 表示适配器报告了裁剪。`Incomplete` 表示检测到无法归因的改写、
  计数失败或用量口径异常。自定义处理器写入可能只体现在整体估算中。

模型封装层通过框架回调发起重试时，每次逻辑调用仍只上报一次，按最后一次重试回调后的
请求重新估算。重试可替换消息，因此只保留重新统计的工具分项，并标记 `Incomplete`。
模型内部未经过框架回调的重试不可见。

采集不改变预算和压缩逻辑。

## 📊 事件处理

### 结束语义

Runner 相关文档里有两个容易混淆的“结束”概念，这里统一说明：

- `Done=true`：表示**当前这条事件本身已经完整**。它可以出现在 assistant 最终消息、
  tool response、graph 事件以及 runner completion 事件上。
- `runner.completion` / `event.IsRunnerCompletion()`：表示**整次 Runner.Run 已经结束**。
  这是业务代码停止消费 `eventChan` 的唯一推荐判据。

### 事件类型

```go
import "trpc.group/trpc-go/trpc-agent-go/event"

for event := range eventChan {
    // 错误事件
    if event.Error != nil {
        fmt.Printf("错误: %s\n", event.Error.Message)
        continue
    }

    // 流式内容
    if len(event.Response.Choices) > 0 {
        choice := event.Response.Choices[0]
        fmt.Print(choice.Delta.Content)
    }

    // 工具调用
    if len(event.Response.Choices) > 0 && len(event.Response.Choices[0].Message.ToolCalls) > 0 {
        for _, toolCall := range event.Response.Choices[0].Message.ToolCalls {
            fmt.Printf("调用工具: %s\n", toolCall.Function.Name)
        }
    }

    // 整次 Runner 结束
    if event.IsRunnerCompletion() {
        break
    }
}
```

### 完整事件处理示例

```go
import (
    "fmt"
    "strings"
)

func processEvents(eventChan <-chan *event.Event) error {
    var fullResponse strings.Builder

    for event := range eventChan {
        // 处理错误
        if event.Error != nil {
            return fmt.Errorf("事件错误：%w", event.Error)
        }

        // 处理工具调用
        if len(event.Response.Choices) > 0 && len(event.Response.Choices[0].Message.ToolCalls) > 0 {
            fmt.Println("🔧 工具调用：")
            for _, toolCall := range event.Response.Choices[0].Message.ToolCalls {
                fmt.Printf("  • %s (ID: %s)\n",
                    toolCall.Function.Name, toolCall.ID)
                fmt.Printf("    参数: %s\n",
                    string(toolCall.Function.Arguments))
            }
        }

        // 处理工具响应
        if event.Response != nil {
            for _, choice := range event.Response.Choices {
                if choice.Message.Role == model.RoleTool {
                    fmt.Printf("✅ 工具响应 (ID: %s): %s\n",
                        choice.Message.ToolID, choice.Message.Content)
                }
            }
        }

        // 处理流式内容
        if len(event.Response.Choices) > 0 {
            content := event.Response.Choices[0].Delta.Content
            if content != "" {
                fmt.Print(content)
                fullResponse.WriteString(content)
            }
        }

        if event.IsRunnerCompletion() {
            fmt.Println() // 换行
            break
        }
    }

    return nil
}
```

## 🔮 执行上下文管理

Runner 创建并管理 Invocation 结构：

```go
// Runner 创建的 Invocation 包含以下字段：
invocation := agent.NewInvocation(
    agent.WithInvocationAgent(r.agent),        // Agent 实例
    agent.WithInvocationSession(Session),      // 会话对象
    agent.WithInvocationEndInvocation(false),  // 结束标志
    agent.WithInvocationMessage(message),      // 用户消息
    agent.WithInvocationRunOptions(ro),        // 运行选项
)
// 注：Invocation 还包含其他字段如 AgentName、Branch、Model、
// TransferInfo、AgentCallbacks、ModelCallbacks、ToolCallbacks 等，
// 但这些字段由 Agent 内部使用和管理
```

## ✅ 使用注意事项

### 错误处理

```go
// 处理 Runner.Run 的错误
eventChan, err := r.Run(ctx, userID, sessionID, message)
if err != nil {
    log.Printf("Runner 执行失败: %v", err)
    return err
}

// 处理事件流中的错误
for event := range eventChan {
    if event.Error != nil {
        log.Printf("事件错误: %s", event.Error.Message)
        continue
    }
    // 处理正常事件
}
```

### 安全中断执行

当你调用 `Runner.Run` 时，框架会启动 goroutines 来持续产出事件，直到本次 run
结束。

这里有两种“停止”，非常容易混淆：

1. **停止读取事件**（你的代码不读 eventChan 了）
2. **停止本次 run**（agent 停止模型/工具调用并退出）

如果你只是停止读取，但 run 还在继续，agent goroutine 可能会在写事件通道时阻塞，
从而引发 goroutine 泄漏或“卡住的 run”。

安全姿势永远是：

1. **触发取消**（ctx cancel / requestID cancel / StopError）
2. **把事件通道读到关闭为止**

#### 方式 A：Ctrl+C（命令行程序）

在命令行程序里，常见做法是把 Ctrl+C 转换为 ctx cancel：

```go
ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
defer stop()

eventCh, err := r.Run(ctx, userID, sessionID, message)
if err != nil {
    return err
}

for range eventCh {
    // 一直读到通道关闭：要么 ctx 被取消，要么 run 正常结束。
}
```

#### 方式 B：取消上下文（推荐默认做法）

用 `context.WithCancel` 包裹 `runner.Run` 的 ctx，在你希望中断时调用
`cancel()`（例如：轮次上限、token 预算超限、用户点击“停止”等）。

`llmflow` 将 `context.Canceled` 视为正常退出，会关闭 agent 事件通道，
runner 的消费循环也会正常结束，避免写端阻塞。

```go
ctx, cancel := context.WithCancel(context.Background())
defer cancel()

eventCh, err := r.Run(ctx, userID, sessionID, message)
if err != nil {
    return err
}

turns := 0
for evt := range eventCh {
    if evt.Error != nil {
        log.Printf("事件错误: %s", evt.Error.Message)
        continue
    }
    // ... 处理事件 ...
    if evt.IsRunnerCompletion() {
        break
    }
    turns++
    if turns >= maxTurns {
        cancel() // 停止后续模型或工具调用
    }
}
```

如果你需要“尽快返回”（例如 HTTP handler 超时），但仍想避免写端阻塞，可以用单独
的 goroutine 去 drain：

```go
// eventCh 是 Runner.Run 返回的事件通道。
// cancel 是 context.WithCancel 返回的取消函数。
go func() {
    for range eventCh {
    }
}()
cancel()
return nil
```

#### 方式 C：按 `requestID` 取消（ManagedRunner）

在服务端场景里，你经常需要在“另一个 goroutine / 另一个请求”里取消某次 run。
这时可以用 request identifier（requestID）来定位并取消。

1. 生成 requestID，并通过 `agent.WithRequestID` 传入 `Run`。
2. 将 runner 转换为 `runner.ManagedRunner`。
3. 调用 `Cancel(requestID)`。

```go
requestID := "req-123"

eventCh, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithRequestID(requestID),
)
if err != nil {
    return err
}

mr := r.(runner.ManagedRunner)
_ = mr.Cancel(requestID)

for range eventCh {
}
```

#### 方式 D：在 run 内部触发停止（StopError）

有时最适合决定“现在就停止”的位置是在工具、回调或处理器内部（例如：策略校验、
预算限制、业务规则）。

你可以返回 `agent.NewStopError("原因")`（也可以与其他错误 join / wrap）。
`llmflow` 会把它转换为 `stop_agent_error` 事件并停止流程。

但“硬截止”（强制时间上限）仍建议用 **ctx deadline**（`context.WithTimeout` /
`agent.WithMaxRunDuration`）来实现。

#### 常见误区

- **只 break 事件循环**：run 可能还在后台继续，并在写通道时阻塞。
- 全部使用 `context.Background()`：你没有办法取消，就无法中断 run。
- 工具实现忽略 `ctx`：取消是协作式的；长耗时工具应检查 `ctx.Done()`，
  或把 `ctx` 传入网络/DB 请求。

可运行示例：

- `examples/cancelrun`（Enter/Ctrl+C 取消、drain 事件通道）
- `examples/managedrunner`（requestID cancel、detached cancel、最长运行时长）

### 资源管理

#### 🔒 关闭 Runner（重要）

**Runner 在不使用时必须调用 `Close()` 方法，否则会导致 goroutine 泄漏（要求 `trpc-agent-go >= v0.5.0`）。**

**Runner 只关闭它自己创建的资源**

当 Runner 创建时如果未提供 Session Service，会自动创建默认的 inmemory Session Service。该 Service 内部会启动后台 goroutines（用于异步处理 summary、基于 TTL 的会话清理等任务）。**Runner 只管理这个自己创建的 inmemory Session Service 的生命周期。** 如果你通过 `WithSessionService()` 提供了自己的 Session Service，你需要自己管理它的生命周期——Runner 不会关闭它。

如果不调用拥有 inmemory Session Service 的 Runner 的 `Close()`，这些后台 goroutines 将永远运行，造成资源泄漏。

**推荐做法**：

```go
// ✅ 推荐：使用 defer 确保资源被清理
r := runner.NewRunner("my-app", agent)
defer r.Close()  // 确保在函数退出时关闭 (trpc-agent-go >= v0.5.0)

// 使用 runner
eventChan, err := r.Run(ctx, userID, sessionID, message)
if err != nil {
	return err
}

for event := range eventChan {
	// 处理事件
	if event.IsRunnerCompletion() {
		break
	}
}
```

**当你提供自己的 Session Service 时**：

```go
// 你创建并管理 session service 的生命周期
sessionService := redis.NewService(redis.WithRedisClientURL("redis://localhost:6379"))
defer sessionService.Close()  // 你负责关闭它

// Runner 使用但不拥有这个 session service
r := runner.NewRunner("my-app", agent,
	runner.WithSessionService(sessionService))
defer r.Close()  // 这不会关闭 sessionService（因为是你提供的） (trpc-agent-go >= v0.5.0)

// ... 使用 runner
```

**长期运行的服务**：

```go
type Service struct {
	runner runner.Runner
	sessionService session.Service  // 如果你自己管理它
}

func NewService() *Service {
	r := runner.NewRunner("my-app", agent)
	return &Service{runner: r}
}

func (s *Service) Start() error {
	// 启动服务逻辑
	return nil
}

// 在服务关闭时调用 Close
func (s *Service) Stop() error {
	// 关闭 runner（它会关闭自己拥有的 inmemory session service）
    // 要求 trpc-agent-go >= v0.5.0
	if err := s.runner.Close(); err != nil {
		return err
	}

	// 如果你提供了自己的 session service，在这里关闭它
	if s.sessionService != nil {
		return s.sessionService.Close()
	}

	return nil
}
```

**注意事项**：

- ✅ `Close()` 是幂等的，多次调用是安全的
- ✅ **Runner 只关闭它默认创建的 inmemory Session Service**
- ✅ 如果你通过 `WithSessionService()` 提供了自己的 Session Service，Runner 不会关闭它（你需要自己管理）
- ❌ 如果 Runner 拥有 inmemory Session Service 但不调用 `Close()`，会导致 goroutine 泄漏

#### Context 生命周期控制

```go
// 使用 context 控制单次运行的生命周期
ctx, cancel := context.WithCancel(context.Background())
defer cancel()

// 确保消费完所有事件
eventChan, err := r.Run(ctx, userID, sessionID, message)
if err != nil {
	return err
}

for event := range eventChan {
	// 处理事件
	if event.IsRunnerCompletion() {
		break
	}
}
```

### 状态检查

```go
import (
    "context"
    "fmt"

    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/runner"
)

// 检查 Runner 是否能正常工作
func checkRunner(r runner.Runner, ctx context.Context) error {
    testMessage := model.NewUserMessage("测试")
    eventChan, err := r.Run(ctx, "test-user", "test-session", testMessage)
    if err != nil {
        return fmt.Errorf("Runner.Run 失败: %v", err)
    }

    // 检查事件流
    for event := range eventChan {
        if event.Error != nil {
            return fmt.Errorf("收到错误事件: %s", event.Error.Message)
        }
        if event.IsRunnerCompletion() {
            break
        }
    }

    return nil
}
```

## 在线 Best-of-N 候选选择

Best-of-N 用于在一次 `Runner.Run` 内完成多次生成、评估排序和最佳结果输出。Runner 收到同一条用户消息后，会让同一个 Agent 基于当前会话上下文生成 N 份候选结果，再通过 [评估指标 Metric](evaluation/metric.md#evalmetric) 判断候选质量，最终只将质量最高的候选作为本轮输出。

`runner/bestofn` 以 `runner.Option` 的方式接入现有 Runner。业务 Agent 负责生成候选结果，[Evaluation](evaluation/index.md) 负责评估候选结果，Runner 负责管理会话、事件流和最终结果提交。候选选择依据来自 `WithEvalMetrics(...)` 注入的 [评估指标 Metric](evaluation/metric.md#evalmetric)，既可以是静态规则评估器，也可以是 LLM Judge 类评估器。

下面示例使用 [llm_rubric_response](evaluation/evaluator.md) 作为候选选择指标，该指标会逐个评估候选最终回答是否满足评估细则。

```go
import (
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric"
	"trpc.group/trpc-go/trpc-agent-go/evaluation/metric/criterion"
	criterionllm "trpc.group/trpc-go/trpc-agent-go/evaluation/metric/criterion/llm"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/runner/bestofn"
)

qualityMetric := &metric.EvalMetric{
	MetricName: "llm_rubric_response",
	Threshold:  1.0,
	Criterion: &criterion.Criterion{
		LLMJudge: &criterionllm.LLMCriterion{
			Rubrics: []*criterionllm.Rubric{
				{
					ID: "quality",
					Content: &criterionllm.RubricContent{
						Text: "The final answer directly satisfies the user's request and does not introduce unsupported claims.",
					},
				},
			},
		},
	},
}

judgeRunner := runner.NewRunner("my-app-judge", judgeAgent)
defer judgeRunner.Close()

bestOfNOpt, err := bestofn.NewRunnerOption(
	// WithAttempts 设置每次 Runner.Run 生成的候选数量。
	bestofn.WithAttempts(3),
	// WithEvalMetrics 设置用于选择候选结果的评估指标。
	bestofn.WithEvalMetrics(qualityMetric),
	// WithJudgeRunner 设置 LLM Judge 类指标使用的裁判 Runner。
	bestofn.WithJudgeRunner(judgeRunner),
)
if err != nil {
	return err
}

r := runner.NewRunner("my-app", candidateAgent, bestOfNOpt)
defer r.Close()
```

`WithAttempts(attempts)` 设置每次 `Runner.Run` 生成的候选数量。默认值为 2；取值必须大于或等于 1。设置为 1 时只生成一次候选，底层 Runner 会按普通单次运行流程执行，不触发候选选择；

`WithEvalMetrics(metrics...)` 设置候选选择使用的 [评估指标 Metric](evaluation/metric.md#evalmetric)。至少需要提供一个评估指标。每个评估指标会产出分数和评估状态，Runner 会根据 `WithSelectionMode` 指定的候选选择模式汇总这些结果；默认模式会逐个评估候选，也可以切换为成对比较。

`WithContextMessages(messages...)` 给每个候选 [评估用例 EvalCase](evaluation/evalset.md#evalset) 附加 [ContextMessages](evaluation/evalset.md)。这些消息会进入评估用例，供评估器读取额外背景。

`WithJudgeRunner(r)` 设置 LLM Judge 类评估指标使用的裁判 Runner。配置后，LLM Judge 类评估指标的裁判模型调用会走该 Runner。

`WithJudgeRunnerNumSamples(n)` 设置 LLM Judge 类评估指标对同一份评估输入调用裁判 Runner 的采样次数。取值必须大于 0，同时需要配置 `WithJudgeRunner`，并且评估指标中需要包含 LLM Judge criterion。

`WithSelectionMode(mode)` 设置候选结果如何交给 [评估指标 Metric](evaluation/metric.md#evalmetric)，以及评估指标结果如何汇总成最终选中候选。默认值为 `SelectionModePointwise`。

- `SelectionModePointwise` 会逐个评估候选。每份候选独立生成一个 [评估用例 EvalCase](evaluation/evalset.md#evalset)，评估指标给这份候选打分，最终选择平均分最高的候选。分数相同时，评估状态为 passed 的候选优先；状态也相同时，候选序号较小的结果优先。这个模式适合使用能直接评价单份回复质量的 [评估指标 Metric](evaluation/metric.md#evalmetric)。
- `SelectionModePairwise` 会对候选做成对比较。每两个候选形成一组比较，前一个候选作为 actual，后一个候选作为 expected 交给 [Evaluation](evaluation/index.md)，由对应的 [评估器 Evaluator](evaluation/evaluator.md#evaluator) 根据 [评估指标 Metric](evaluation/metric.md#evalmetric) 配置执行比较并输出比较分数；分数大于 0.5 表示前一个候选质量更高，小于 0.5 表示后一个候选质量更高，等于 0.5 表示质量相当。所有候选比较完成后，胜场更多的候选优先；胜场相同时，比较分数偏离 0.5 幅度更大的候选优先；仍然相同时，候选序号较小的结果优先。这个模式只要求评估器能输出比较分数，并不绑定具体评估器。

`WithRequirePassingCandidate(enabled)` 要求 `SelectionModePointwise` 的选中候选必须通过评估指标阈值。开启后，未达到 passed 状态的候选不会被选中；所有候选都未通过时，事件流会发出选择错误。该选项只支持 `SelectionModePointwise`，与 `SelectionModePairwise` 同用时 `NewRunnerOption` 会返回配置错误。

候选生成默认串行执行，可以通过 `WithAttemptParallelEnabled(enabled)` 开启候选运行并发，默认值为 `false`。`WithAttemptParallelism(parallelism)` 设置候选运行最大并发数；开启并发且 `parallelism <= 0` 时，使用 `runtime.GOMAXPROCS(0)`。

开启并发的配置示例如下。

```go
bestOfNOpt, err := bestofn.NewRunnerOption(
	// WithAttempts 设置候选生成次数。
	bestofn.WithAttempts(6),
	// WithAttemptParallelEnabled 开启候选生成并发。
	bestofn.WithAttemptParallelEnabled(true),
	// WithAttemptParallelism 设置候选生成最大并发数。
	bestofn.WithAttemptParallelism(3),
	// WithEvalMetrics 设置用于选择候选结果的评估指标。
	bestofn.WithEvalMetrics(qualityMetric),
	// WithJudgeRunner 设置 LLM Judge 类指标使用的裁判 Runner。
	bestofn.WithJudgeRunner(judgeRunner),
)
```

`WithEvalSetManager(manager)` 设置候选评测过程中使用的 [EvalSet Manager](evaluation/evalset.md#evalset-manager)，用于管理 [评估集 EvalSet](evaluation/evalset.md#evalset) 和 [评估用例 EvalCase](evaluation/evalset.md#evalset)，默认使用内存 manager 实现。

`WithRegistry(registry)` 设置 [评估服务 Service](evaluation/service.md#service) 解析 [评估器 Evaluator](evaluation/evaluator.md#evaluator) 名称时使用的 [评估器注册中心 Registry](evaluation/evaluator.md)，通常只在接入自定义评估器时配置。

`WithMetricRegistry(registry)` 设置 [评估服务 Service](evaluation/service.md#service) 解析 [评估指标 Metric](evaluation/metric.md#evalmetric) 扩展时使用的 [MetricRegistry](evaluation/metric.md#metricregistry)，通常只在接入自定义评估指标扩展时配置。

如果需要用 [llm_verifier_pairwise](evaluation/evaluator.md) 对候选最终响应做成对比较，可以将选择模式改为 `SelectionModePairwise`。该模式会把候选两两组成比较用例，并根据比较分数汇总选择结果。裁判 Agent 需要开启 `logprobs` 与 `top_logprobs`，完整配置方式可参考 [LLM Verifier](evaluation/methods.md#llm-verifier) 说明。

```go
verifierMetric := &metric.EvalMetric{
	MetricName: "llm_verifier_pairwise",
	Threshold:  0.5,
	Criterion: &criterion.Criterion{
		LLMJudge: &criterionllm.LLMCriterion{
			Rubrics: []*criterionllm.Rubric{
				{
					ID: "quality",
					Content: &criterionllm.RubricContent{
						Text: "The final answer directly satisfies the user's request and does not introduce unsupported claims.",
					},
				},
			},
		},
	},
}

bestOfNOpt, err := bestofn.NewRunnerOption(
	bestofn.WithAttempts(3),
	bestofn.WithSelectionMode(bestofn.SelectionModePairwise),
	bestofn.WithEvalMetrics(verifierMetric),
	bestofn.WithJudgeRunner(judgeRunner),
)
```

使用 [llm_verifier_pairwise](evaluation/evaluator.md) 作为候选选择指标的完整示例参见 [examples/evaluation/llmverifier](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/evaluation/llmverifier)。

运行时，Runner 会基于当前用户消息和 Session 创建多次候选运行。每个候选运行调用同一个 Agent，候选轨迹随后转换成 [评估用例 EvalCase](evaluation/evalset.md#evalset) 参与评估。选择完成后，外层 Session 只提交选中候选的运行事件，调用方收到的是选中候选事件和正常的完成事件。Agent 开启流式输出时，候选事件会先进入内部缓冲，调用方在选择完成后收到选中候选的流式片段。

工具、插件、Skill、MCP ToolSet 和回调会在候选运行中执行。框架会隔离 Session 提交，并通过只读服务拦截框架管理的 Memory 和 Artifact 写入。业务代码主动发起的外部请求由业务侧控制。

开启执行链路追踪或 Graph checkpoint 恢复时，本轮会绕过 Best-of-N 候选选择，按原有 Runner 流程执行。

## 远程 tRPC-Agent Runner

`runner/trpcagent` 用于把一次 `Runner.Run` 调用转成 [tRPC-Agent API](trpcagent.md) HTTP 请求。它适合平台和业务 Agent 服务分离的场景：业务服务用 `server/trpcagent` 暴露真实 Agent，平台侧用 `runner/trpcagent` 像普通 Runner 一样发起运行。

用户服务侧先暴露 [tRPC-Agent API](trpcagent.md)：

```go
import (
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/server/trpcagent"
)

agentRunner := runner.NewRunner(appName, agent)
defer agentRunner.Close()

server, err := trpcagent.New(
	trpcagent.WithAppName(appName),
	trpcagent.WithAgent(agent),
	trpcagent.WithRunner(agentRunner),
)
if err != nil {
	return err
}
http.ListenAndServe(":8080", server.Handler())
```

平台侧创建远程 Runner：

```go
import (
	"trpc.group/trpc-go/trpc-agent-go/model"
	trpcagentrunner "trpc.group/trpc-go/trpc-agent-go/runner/trpcagent"
)

remoteRunner, err := trpcagentrunner.New(
	"calculator",
	trpcagentrunner.WithTarget("http://127.0.0.1:8080"),
)
if err != nil {
	return err
}
defer remoteRunner.Close()

snapshot, err := remoteRunner.Describe(ctx)
if err != nil {
	return err
}
_ = snapshot

events, err := remoteRunner.Run(
	ctx,
	"user1",
	"session1",
	model.NewUserMessage("Use the calculator to compute 12 * 7."),
)
if err != nil {
	return err
}
```

默认路径为 `/trpc-agent/v1/apps/{appName}`。`Describe` 请求远端 structure，`Run` 请求远端 runs 接口并恢复为框架标准 `event.Event` 流。更多完整代码可参考 `examples/trpcagent`。

## ExecutionTrace 默认策略（显式开启）

ExecutionTrace 默认关闭。如果一个服务希望某个 Runner 的每次运行都生成
ExecutionTrace，可以在构造该 Runner 时统一开启：

```go
r := runner.NewRunner("my-app", myAgent,
    runner.WithExecutionTraceEnabled(true),
)
```

这是 Runner 局部默认值，不会影响进程中的其他 Runner 或 telemetry 集成。单次
运行仍可覆盖该默认值：

```go
eventChan, err := r.Run(
    ctx,
    userID,
    sessionID,
    message,
    agent.WithExecutionTraceEnabled(false),
)
```

## 📝 总结

Runner 组件是 tRPC-Agent-Go 框架的核心，提供了完整的对话管理和 Agent 编排能力。通过合理使用会话管理、工具集成和事件处理，可以构建强大的智能对话应用。
