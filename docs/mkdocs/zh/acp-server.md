# ACP 服务端使用指南

!!! info "基于 ACP v1"

    `server/acp` 基于 [ACP v1（Agent Client Protocol 协议版本 1）](https://agentclientprotocol.com/protocol/v1/overview) 实现。

Agent Client Protocol（ACP）用于约定编辑器或其他 Agent 客户端如何启动 Agent 进程、创建会话、发送 prompt、接收流式更新以及取消正在执行的任务。

`server/acp` 将已有的 `runner.Runner` 暴露为基于标准输入输出的 ACP v1 Agent，使用逐行 JSON-RPC 传输。服务端负责将 prompt 内容转换为 Runner 消息，将 Runner 事件转换为 ACP session update，并管理会话级 MCP server 和可选的 ACP 客户端文件工具。

## ACP v1 能力对照

下表以 [ACP v1 协议总览](https://agentclientprotocol.com/protocol/v1/overview) 为基准。`✓` 表示当前 `server/acp` 支持，`×` 表示不支持，`规划中` 表示计划支持但尚未实现。标记为可选的客户端能力还需要应用显式启用，并由 ACP 客户端在 `initialize` 中声明对应 capability。

### 核心方法

| ACP v1 方法 | 状态 | 说明 |
| --- | :---: | --- |
| `initialize` | ✓ | 协商 ACP v1 协议版本并交换能力。 |
| `authenticate` | × | 不声明认证方法，调用返回 method not found。 |
| `session/new` | ✓ | 创建会话；`cwd` 必须是绝对路径。 |
| `session/prompt` | ✓ | 执行 prompt 并返回 stop reason 和 usage。 |
| `session/cancel` | ✓ | 取消当前会话的活动 prompt。 |
| `session/close` | ✓ | 停止活动 prompt 并释放会话资源。 |
| `session/load` | × | 不支持加载已有会话。 |
| `session/list` | 规划中 | 通过 Runner Session 服务列出会话。 |
| `session/delete` | 规划中 | 删除持久化会话并关闭活跃会话资源。 |
| `session/resume` | 规划中 | 在不重放历史的情况下重新附着已有会话。 |
| `logout` | × | 不支持登出。 |
| `session/set_mode` | × | 不支持切换会话模式。 |
| `session/set_config_option` | × | 不支持设置会话配置项。 |

### 客户端回调

| ACP v1 方法 | 状态 | 说明 |
| --- | :---: | --- |
| `session/request_permission` | ✓ | 在 ACP 客户端文件写入前请求权限。 |
| `fs/read_text_file` | ✓ | 可选；需启用 `WithClientFileReadEnabled` 且客户端声明读取能力。 |
| `fs/write_text_file` | ✓ | 可选；需启用 `WithClientFileWriteEnabled` 且客户端声明写入能力。 |
| `terminal/create` | × | 不支持创建 terminal。 |
| `terminal/output` | × | 不支持读取 terminal 输出。 |
| `terminal/wait_for_exit` | × | 不支持等待 terminal 退出。 |
| `terminal/kill` | × | 不支持终止 terminal 命令。 |
| `terminal/release` | × | 不支持释放 terminal。 |
| `elicitation/create` | × | 不支持请求结构化用户输入。 |
| `elicitation/complete` | × | 不支持 elicitation 完成通知。 |

### Prompt 内容与会话更新

| ACP v1 能力 | 状态 | 说明 |
| --- | :---: | --- |
| 文本 prompt | ✓ | 基础文本内容块。 |
| resource link prompt | ✓ | 将 resource link 转换为 Runner 消息内容。 |
| image prompt | 规划中 | 转换 image 内容块并验证模型 provider 兼容性。 |
| audio prompt | 规划中 | 转换 audio 内容块并验证模型 provider 兼容性。 |
| embedded resource prompt | 规划中 | 转换 embedded text 和二进制 resource 内容块。 |
| 附加目录 | × | 会话只使用 `session/new` 提供的 `cwd`。 |
| `session/update` 通知 | ✓ | 发送 assistant 文本、thought、tool call 和 tool call update。 |
| agent message chunks | ✓ | 流式发送 assistant 文本。 |
| agent thought chunks | ✓ | 可选；需启用 `WithReasoningContentEnabled`。 |
| user message chunks | × | 不发送 user message chunk。 |
| tool call 启动、进度和结果 | ✓ | 发送 tool call 和 tool call update。 |
| agent plan | × | 不发送 plan update。 |
| available commands updates | × | 不发送可用命令更新。 |
| mode changes | × | 不发送会话模式变更。 |
| user-facing notices | × | 不发送面向用户的提示通知。 |
| context compactions | × | 不发送上下文压缩更新。 |
| subagent sessions | × | 不发送子会话更新。 |

### MCP Transport

| ACP v1 MCP transport | 状态 | 说明 |
| --- | :---: | --- |
| stdio | ✓ | 在 `session/new` 中支持会话级 stdio MCP server。 |
| HTTP | ✓ | 在 `session/new` 中支持会话级 Streamable HTTP MCP server。 |
| SSE | × | 不支持 SSE MCP server。 |
| ACP | × | 不支持 ACP-based MCP server。 |

## 快速上手

假设你已实现一个 Agent，可以按如下方式接入 ACP：

```go
import (
    "context"
    "errors"
    "os"
    "os/signal"

    "trpc.group/trpc-go/trpc-agent-go/runner"
    acpserver "trpc.group/trpc-go/trpc-agent-go/server/acp"
)

ag := newAgent()
r := runner.NewRunner("acp-example", ag)
defer r.Close()

server, err := acpserver.New(
    r,
    acpserver.WithImplementation("my-agent", "1.0.0"),
)
if err != nil {
    log.Fatalf("create ACP server failed: %v", err)
}

ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
defer stop()
if err := server.Serve(ctx, os.Stdin, os.Stdout); err != nil &&
    !errors.Is(err, context.Canceled) {
    log.Fatalf("serve ACP connection failed: %v", err)
}
```

`Server.Serve` 会阻塞，直到对端断开连接或 `ctx` 被取消。输入输出 transport 和 Runner 的生命周期仍由调用方管理，不再使用时需要分别关闭。

当 `Serve` 把 JSON-RPC 流写到标准输出时，框架日志不能使用同一条流。`log.Default` 和 `log.ContextDefault` 默认写入标准输出。服务端启用了客户端文件工具、而客户端未声明对应能力时，`Initialize` 会在响应之前发出告警。这条告警走框架 logger，会被按 JSON-RPC 解析。调用 `Serve` 之前，把这两个 logger 换成写入标准错误的 logger。应用日志和其他文本同样不能写入标准输出。

完整可运行示例参见：

- [基础 ACP 服务端](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/acpserver)
- [会话级 stdio 和 HTTP MCP 混合示例](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/acpserver/mcp)
- [ACP 客户端文件工具](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/acpserver/clientfiles)

## 核心概念

### Server

`acpserver.New` 将 `runner.Runner` 包装为 ACP 服务端，并接受以下配置：

| Option | 默认值 | 说明 |
| --- | --- | --- |
| `WithUserID` | `acp` | 当前 ACP 服务端各会话共享的 Runner 用户 ID。 |
| `WithImplementation` | `trpc-agent-go`、`dev` | ACP 初始化时返回的 Agent 名称和版本。 |
| `WithRunOptions` | 无 | 应用于每个 prompt 的静态 Runner 选项。 |
| `WithRunOptionsFunc` | 无 | 根据当前 ACP 会话生成 Runner 选项的函数。 |
| `WithReasoningContentEnabled` | `false` | 将模型推理内容作为 ACP thought update 发送。 |
| `WithClientFileReadEnabled` | `false` | 客户端支持时，暴露 ACP 客户端文本文件读取工具。 |
| `WithClientFileWriteEnabled` | `false` | 客户端支持时，暴露 ACP 客户端文本文件写入工具。 |

ACP 服务端不会关闭 Runner。创建 Runner 的应用仍需负责调用 `Runner.Close`。

### Session

每个 ACP 会话都有 ID 和绝对工作目录：

```go
type Session struct {
    ID  string
    CWD string
}
```

ACP 客户端在 `session/new` 中提供的 `cwd` 必须是绝对路径。当前不支持附加目录。服务端使用 session ID 保持 Runner 会话连续性，并使用 `cwd` 校验客户端文件路径和生成请求级 Runner 选项。

关闭会话会请求停止该会话的活动 prompt，并释放会话持有的资源，包括会话级 MCP server。这些等待都有上限。`session/close` 成功返回表示 prompt 已停止，并且会话持有的全部 ToolSet 都已成功关闭。如果停止 prompt 或关闭 MCP server 失败或超过上限，`session/close` 会返回内部错误，`data.reason` 为 `session_close_failed`，不会声明资源已经释放。关闭 ACP 连接时，剩余会话使用同样的清理流程，但不返回逐个会话的响应。

### Prompt Lifecycle

每次 ACP prompt 都会转换为一次 Runner run。prompt 支持文本块和 resource link，不支持 image、audio 和 embedded resource。

运行期间，适配层会发送以下 ACP update：

- 流式 assistant 文本
- 可选的 reasoning 或 thought 内容
- tool call 启动和进度更新
- tool call 结果

最终的 `session/prompt` 响应携带 `StopReason` 和 `Usage`。适配层在转换事件时累加用量，不会把这两项作为 `session/update` 发送。

每个 ACP 会话同时只有一个活动 prompt。新 prompt 到达时，服务端会请求现有 prompt 停止并等待其事件流结束。如果现有 prompt 未能在限定时间内停止，新 prompt 会收到内部错误，`data.reason` 为 `previous_prompt_still_stopping`，`data.sessionState` 为 `unusable`，`data.action` 为 `close_session`。

!!! warning "收到 `previous_prompt_still_stopping` 后必须关闭会话"

    该错误表示服务端无法确认上一个 prompt 的事件流已经停止，该会话也不再保证可以安全地继续使用。适配层会将该会话标记为在剩余生命周期内不可用。后续 `session/prompt` 会收到内部错误，`data.reason` 为 `session_unusable`，`data.cause` 为 `previous_prompt_still_stopping`，`data.action` 为 `close_session`。其他会话不受影响。

    ACP 客户端必须关闭当前会话，并在继续对话前创建新会话。继续使用该会话可能导致 Runner 执行重叠或轮次状态损坏。

## Run Options

`WithRunOptions` 为每个 prompt 应用静态选项，适合与具体 ACP 会话无关的配置。

`WithRunOptionsFunc` 会在每次 prompt 时执行，并接收当前 `Session`。可以使用该能力将 `Session.CWD` 传给请求级 coding agent、agent factory 或 runtime state。prompt 准入按会话串行，而不是按整个服务端串行，因此两个会话可能同时调用同一个函数。回调如果持有共享状态，例如以 `Session.CWD` 为键的 Agent 缓存，必须自行同步。

```go
server, err := acpserver.New(
    r,
    acpserver.WithRunOptionsFunc(func(session acpserver.Session) []agent.RunOption {
        return []agent.RunOption{
            agent.WithRuntimeState(map[string]any{
                "workspace": session.CWD,
            }),
        }
    }),
)
```

应用配置的 RunOption 和 `WithRunOptionsFunc` 返回的选项会先应用，ACP 保留的请求选项最后应用。

!!! note "会话工具名称优先级"

    会话 MCP 工具和 ACP 客户端文件工具作为 additional Runner tools 注入。如果这些工具与所选 Agent 已有的工具重名，已有 Agent 工具优先。

    会话工具重名检查只覆盖会话提供的工具，无法发现仅属于所选 Agent 的工具，因为 Agent 是在 Runner 内选择的。

## Prompt 取消

ACP 取消是 prompt 生命周期的一部分。客户端取消 prompt 时，服务端会取消对应的 Runner 请求；如果 Runner 实现了 `runner.ManagedRunner`，服务端还会按 request ID 请求取消。

!!! warning "ACP prompt 取消始终与请求 context 关联"

    通过 `server/acp` 提供服务的 prompt 不支持 detached cancellation。适配层会覆盖通过 `WithRunOptions` 或 `WithRunOptionsFunc` 配置的 `agent.WithDetachedCancel(true)`。

    这是有意设计。Runner 在初始化过程的一部分完成后才会注册 request ID。如果使用 detached cancellation，在注册前到达的 prompt 取消可能不会生效，导致客户端已经取消 prompt 后仍然持久化消息或开始执行。保持 run 与 ACP 请求 context 关联，可以保证取消在 Runner 注册前后都能生效。

    只有直接调用 Runner，或取消契约允许父 `ctx` 取消后继续后台执行的其他集成方式，才应使用 detached cancellation。

## Session MCP Server

ACP 客户端可以在 `session/new` 中传入会话级 MCP server 配置。当前支持 stdio 和 Streamable HTTP MCP server。

对于每个受支持的 MCP server，ACP 服务端会：

- 为 stdio 启动独立 MCP 进程，或连接 HTTP 配置的 URL
- 为 stdio 传递配置的环境变量，或为 HTTP 传递配置的 headers
- 初始化 MCP 客户端并发现工具
- 将工具注入该会话的每次 prompt
- 在会话或 ACP 连接关闭时关闭 MCP 客户端及 stdio 进程

关闭等待有上限。只有全部会话 MCP ToolSet 都成功关闭后，`session/close` 才会成功返回。关闭失败或超时时会返回 `session_close_failed`，客户端不能将该响应视为全部 MCP 资源已经释放的确认。连接关闭使用同样的清理流程，但不返回逐个会话的响应。

HTTP MCP 客户端显式启用远端会话终止，在本地关闭或重连替换之前进行一次尽力而为的尝试，超时为两秒。DELETE 复用已配置的 headers 和同源重定向保护。没有会话 ID 的服务只进行本地清理。远端错误、不支持 DELETE（405）或超时不会让本地成功关闭变成失败；`session/close` 成功确认的是本地 ToolSet 关闭，不保证远端会话已删除。终止失败的远端会话可能保留到服务端将其过期。

Server 名称会经过规范化，并且在会话内必须唯一。工具名称使用规范化后的 server 前缀暴露。例如，名为 `demo` 的 MCP server 提供 `greet` 工具时，模型看到的工具名称为 `demo_greet`。

所有会话 MCP server 和 ACP 客户端文件工具之间的工具名称也必须唯一。发现重名时会拒绝创建会话，并关闭已经启动的 MCP server。

ACP `type: "http"` 使用 MCP Streamable HTTP。不支持 ACP `type: "sse"` 和 ACP-based MCP transport。MCP server 负责避免在返回的错误和工具结果中包含凭据。Adapter 不对远端响应文本进行通用凭据脱敏；这些文本可能进入日志、ACP updates 和后续模型请求。

HTTP MCP URL 必须是包含非空主机名的绝对 HTTP 或 HTTPS URL。`http://:8080/mcp` 等配置会在连接任何 MCP server 前被拒绝，并返回 `Invalid params`。

HTTP header 名称会去除首尾空白，并校验是否为合法的 HTTP 字段名；值必须是合法的 HTTP 字段值，不能包含 CR、LF 或其他不允许的控制字符。非法 headers 会在连接任何 MCP server 前返回 `Invalid params`。空值和重复 header 名称仍然受支持。

所有 HTTP MCP 客户端都拒绝跨源重定向，包括未配置 headers 的客户端，因为有状态服务端可以分配会话 ID，并由客户端在后续请求中发送。直接请求和同源重定向仍然受支持。

HTTP MCP 客户端启用共享的 `tool/mcp.WithSessionReconnect(3)` 策略。确认单次直连请求携带当前会话 ID 并实际收到 HTTP 404 后，客户端可以在同一 ACP 会话内重新初始化并重试。每个验证或操作重试周期最多尝试重连三次，每次尝试独立判断是否允许恢复。Prompt 期间的重连遵循该 prompt 的取消和超时。内部验证探测或重新初始化超时会返回给所有等待调用方；只有共享验证领头调用方自身的上下文被取消时，仍有效的等待方才可以在有限次数内接管验证。配置的 HTTP headers 和同源重定向保护也会应用于新客户端。

会话过期后，例如从 `/mcp` 跳转到 `/mcp/` 的同源 307 和 308 重定向仍受支持，但由于一次操作产生多次 HTTP 写入，首个重定向后的 404 属于不确定结果。当前工具调用不会被重放，并返回执行结果不确定的错误。系统会标记该会话代次等待验证；后续独立工具调用先执行一次只读 `tools/list` 探测，只有探测收到 HTTP 404 时才重建会话。健康会话会被复用，ACP 会话本身保持有效。HTTP/1.1 和 HTTP/2 行为一致，也支持配置静态 headers 的客户端。跨源重定向仍会被拒绝，显式配置的 headers 与钩子保持原有语义，缺失或无法观测的会话头证据会按失败关闭处理。

业务错误（包括含有 `not initialized` 或 `session not found` 的消息）不会触发客户端替换、远端会话删除或重发。EOF、连接重置、响应丢失、HTTP 500，以及缺少可靠会话拒绝证据的失败会直接返回，不触发重连。不确定失败发生前，远端工具可能已经执行；再次调用前应核实其副作用。最终关闭 ACP 会话时，仍会尝试终止远端 MCP 会话。独立配置的 HTTP handler、SDK 重试以及应用或模型重试不属于该共享恢复策略的控制范围。

## 客户端文件工具

ACP 客户端文件工具默认关闭。应用需要显式开启准备暴露的能力：

```go
server, err := acpserver.New(
    r,
    acpserver.WithClientFileReadEnabled(true),
    acpserver.WithClientFileWriteEnabled(true),
)
```

服务端和 ACP 客户端必须同时启用对应能力：服务端通过上述 Option 开启，客户端在 `initialize` 中声明对应的 filesystem capability。任意一侧未开启时，对应工具不会暴露。

可选工具如下：

| 工具 | ACP 能力 | 说明 |
| --- | --- | --- |
| `trpc_acp_read_text_file` | `fs/read_text_file` | 通过 ACP 客户端读取文本文件。 |
| `trpc_acp_write_text_file` | `fs/write_text_file` | 获得权限后，通过 ACP 客户端写入文本文件。 |

文件路径必须相对于会话工作目录，或位于该目录内的绝对路径。适配层会执行词法路径包含检查，拒绝工作目录之外的路径。客户端在打开文件时仍需解析 symbolic link，并执行自己的文件系统边界校验。

读取使用从 1 开始的行号范围，默认 `line=1`、`limit=2000`，两者都要求为正数，`limit` 最大为 10,000。适配层还会校验每次解码后的读取结果，限制为 10 MiB。超过限制时不会截断内容，而是修改工具结果，向模型说明大小限制并要求使用更小的行范围重试。客户端仍应限制响应大小，避免超过 ACP 消息上限。

写入会在调用客户端前请求 ACP 权限。客户端可以只允许本次写入，或允许当前会话后续写入。权限请求被取消时，活动 prompt 也会被取消。
