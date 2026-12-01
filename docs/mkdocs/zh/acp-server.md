# ACP 服务端使用指南

Agent Client Protocol（ACP）用于约定编辑器或其他 Agent 客户端如何启动
Agent 进程、创建会话、发送 prompt、接收流式更新以及取消正在执行的任务。

`server/acp` 将已有的 `runner.Runner` 暴露为基于标准输入输出的 ACP v1
Agent，使用逐行 JSON-RPC 传输。服务端负责将 prompt 内容转换为 Runner
消息，将 Runner 事件转换为 ACP session update，并管理会话级 MCP 进程和
可选的 ACP 客户端文件工具。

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

`Server.Serve` 会阻塞，直到对端断开连接或 `ctx` 被取消。输入输出 transport
和 Runner 的生命周期仍由调用方管理，不再使用时需要分别关闭。

当 `Serve` 把 JSON-RPC 流写到标准输出时，框架日志不能使用同一条流。
`log.Default` 和 `log.ContextDefault` 默认写入标准输出。服务端启用了客户端
文件工具、而客户端未声明对应能力时，`Initialize` 会在响应之前发出告警。这条
告警走框架 logger，会被按 JSON-RPC 解析。调用 `Serve` 之前，把这两个 logger
换成写入标准错误的 logger。应用日志和其他文本同样不能写入标准输出。

完整可运行示例参见：

- [基础 ACP 服务端](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/acpserver)
- [会话级 stdio MCP](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/acpserver/mcp)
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

ACP 服务端不会关闭 Runner。创建 Runner 的应用仍需负责调用
`Runner.Close`。

### Session

每个 ACP 会话都有 ID 和绝对工作目录：

```go
type Session struct {
    ID  string
    CWD string
}
```

ACP 客户端在 `session/new` 中提供的 `cwd` 必须是绝对路径。当前不支持附加
目录。服务端使用 session ID 保持 Runner 会话连续性，并使用 `cwd` 校验客户端
文件路径和生成请求级 Runner 选项。

关闭会话会请求停止该会话的活动 prompt，并释放会话持有的资源，包括会话级
MCP 进程。这些等待都有上限。`session/close` 成功返回表示 prompt 已停止，
并且会话持有的全部 ToolSet 都已成功关闭。如果停止 prompt 或关闭 MCP 进程
失败或超过上限，`session/close` 会返回内部错误，`data.reason` 为
`session_close_failed`，不会声明资源已经释放。关闭 ACP 连接时，剩余会话
使用同样的清理流程，但不返回逐个会话的响应。

### Prompt Lifecycle

每次 ACP prompt 都会转换为一次 Runner run。prompt 支持文本块和 resource
link，不支持 image、audio 和 embedded resource。

运行期间，适配层会发送以下 ACP update：

- 流式 assistant 文本
- 可选的 reasoning 或 thought 内容
- tool call 启动和进度更新
- tool call 结果

最终的 `session/prompt` 响应携带 `StopReason` 和 `Usage`。适配层在转换事件时
累加用量，不会把这两项作为 `session/update` 发送。

每个 ACP 会话同时只有一个活动 prompt。新 prompt 到达时，服务端会请求现有
prompt 停止并等待其事件流结束。如果现有 prompt 未能在限定时间内停止，新
prompt 会收到内部错误，`data.reason` 为
`previous_prompt_still_stopping`，`data.sessionState` 为 `unusable`，
`data.action` 为 `close_session`。

!!! warning "收到 `previous_prompt_still_stopping` 后必须关闭会话"

    该错误表示服务端无法确认上一个 prompt 的事件流已经停止，该会话也不再保证
    可以安全地继续使用。适配层会将该会话标记为在剩余生命周期内不可用。后续
    `session/prompt` 会收到内部错误，
    `data.reason` 为 `session_unusable`，`data.cause` 为
    `previous_prompt_still_stopping`，`data.action` 为 `close_session`。
    其他会话不受影响。

    ACP 客户端必须关闭当前会话，并在继续对话前创建新会话。继续使用该会话可能
    导致 Runner 执行重叠或轮次状态损坏。

## Run Options

`WithRunOptions` 为每个 prompt 应用静态选项，适合与具体 ACP 会话无关的配置。

`WithRunOptionsFunc` 会在每次 prompt 时执行，并接收当前 `Session`。可以使用
该能力将 `Session.CWD` 传给请求级 coding agent、agent factory 或 runtime
state。prompt 准入按会话串行，而不是按整个服务端串行，因此两个会话可能同时
调用同一个函数。回调如果持有共享状态，例如以 `Session.CWD` 为键的 Agent
缓存，必须自行同步。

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

应用配置的 RunOption 和 `WithRunOptionsFunc` 返回的选项会先应用，ACP 保留的
请求选项最后应用。

!!! note "会话工具名称优先级"

    会话 MCP 工具和 ACP 客户端文件工具作为 additional Runner tools 注入。
    如果这些工具与所选 Agent 已有的工具重名，已有 Agent 工具优先。

    会话工具重名检查只覆盖会话提供的工具，无法发现仅属于所选 Agent 的工具，
    因为 Agent 是在 Runner 内选择的。

## Prompt 取消

ACP 取消是 prompt 生命周期的一部分。客户端取消 prompt 时，服务端会取消对应
的 Runner 请求；如果 Runner 实现了 `runner.ManagedRunner`，服务端还会按
request ID 请求取消。

!!! warning "ACP prompt 取消始终与请求 context 关联"

    通过 `server/acp` 提供服务的 prompt 不支持 detached cancellation。适配层
    会覆盖通过 `WithRunOptions` 或 `WithRunOptionsFunc` 配置的
    `agent.WithDetachedCancel(true)`。

    这是有意设计。Runner 在初始化过程的一部分完成后才会注册 request ID。
    如果使用 detached cancellation，在注册前到达的 prompt 取消可能不会生效，
    导致客户端已经取消 prompt 后仍然持久化消息或开始执行。保持 run 与 ACP
    请求 context 关联，可以保证取消在 Runner 注册前后都能生效。

    只有直接调用 Runner，或取消契约允许父 `ctx` 取消后继续后台执行的其他集成
    方式，才应使用 detached cancellation。

## Session MCP Server

ACP 客户端可以在 `session/new` 中传入会话级 MCP server 配置。当前仅支持
stdio MCP server。

对于每个受支持的 MCP server，ACP 服务端会：

- 为当前会话启动独立 MCP 进程
- 传递配置的环境变量
- 初始化 MCP 客户端并发现工具
- 将工具注入该会话的每次 prompt
- 在会话或 ACP 连接关闭时关闭 MCP 进程

关闭等待有上限。只有全部会话 MCP ToolSet 都成功关闭后，`session/close`
才会成功返回。关闭失败或超时时会返回 `session_close_failed`，客户端不能
将该响应视为 MCP 进程已经退出的确认。连接关闭使用同样的清理流程，但不返回
逐个会话的响应。

Server 名称会经过规范化，并且在会话内必须唯一。工具名称使用规范化后的
server 前缀暴露。例如，名为 `demo` 的 MCP server 提供 `greet` 工具时，
模型看到的工具名称为 `demo_greet`。

所有会话 MCP server 和 ACP 客户端文件工具之间的工具名称也必须唯一。发现重名
时会拒绝创建会话，并关闭已经启动的 MCP server。

不支持 HTTP、SSE 和 ACP-based MCP transport。

## 客户端文件工具

ACP 客户端文件工具默认关闭。应用需要显式开启准备暴露的能力：

```go
server, err := acpserver.New(
    r,
    acpserver.WithClientFileReadEnabled(true),
    acpserver.WithClientFileWriteEnabled(true),
)
```

服务端和 ACP 客户端必须同时启用对应能力：服务端通过上述 Option 开启，客户端
在 `initialize` 中声明对应的 filesystem capability。任意一侧未开启时，对应
工具不会暴露。

可选工具如下：

| 工具 | ACP 能力 | 说明 |
| --- | --- | --- |
| `trpc_acp_read_text_file` | `fs/read_text_file` | 通过 ACP 客户端读取文本文件。 |
| `trpc_acp_write_text_file` | `fs/write_text_file` | 获得权限后，通过 ACP 客户端写入文本文件。 |

文件路径必须相对于会话工作目录，或位于该目录内的绝对路径。适配层会执行词法
路径包含检查，拒绝工作目录之外的路径。客户端在打开文件时仍需解析 symbolic
link，并执行自己的文件系统边界校验。

读取使用从 1 开始的行号范围，默认 `line=1`、`limit=2000`，两者都要求为正数，
`limit` 最大为 10,000。适配层还会校验每次解码后的读取结果，限制为 10 MiB。
超过限制时不会截断内容，而是修改工具结果，向模型说明大小限制并要求使用更小的
行范围重试。客户端仍应限制响应大小，避免超过 ACP 消息上限。

写入会在调用客户端前请求 ACP 权限。客户端可以只允许本次写入，或允许当前会话
后续写入。权限请求被取消时，活动 prompt 也会被取消。

## 能力限制

当前适配层不支持：

- session load、list、delete 和 resume
- terminal 回调
- image、audio、embedded resource 和附加目录
- HTTP、SSE 和 ACP-based MCP server
- authentication、logout、session mode 和 session config 方法

当前能力范围集中在 ACP v1 stdio 连接，以及核心会话和 prompt 生命周期。
