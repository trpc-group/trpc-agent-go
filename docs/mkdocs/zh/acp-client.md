# ACP Client

## 概述

`agent/acpagent` 将外部 Agent Client Protocol（ACP）v1 进程适配为框架的
`agent.Agent` 接口。ACP 使用标准输入输出上的逐行 JSON-RPC，外部 Agent 自己管理模型
凭证、工具、文件访问和命令执行。

ACP 包是独立 Go module：

```text
trpc.group/trpc-go/trpc-agent-go/agent/acpagent
```

不使用 ACP 的应用不需要在模块依赖图中引入 `acp-go-sdk`。

## 安装

```bash
go get trpc.group/trpc-go/trpc-agent-go/agent/acpagent
```

## 基本用法

`acpagent.New` 只校验配置，不启动外部进程。第一次调用 `Run` 时启动共享 ACP 进程。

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
	acpagent.WithWorkDirPrefix("/absolute/path/to/workspaces"),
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
	model.NewUserMessage("检查当前工作区并总结项目。"),
)
if err != nil {
	log.Fatal(err)
}
for event := range events {
	// 消费框架事件。
	_ = event
}
```

name、command 和绝对工作区目录前缀为必填项。ACP 传输错误、不支持的协议版本和进程启动错误
会在构造阶段或首次运行时返回。

ACPAgent 不支持框架的 `session/noop` 服务。Session Service 必须保存框架 Session
及 ACP 映射状态，创建成功后能立即通过 `GetSession` 读回该 Session，状态更新成功后
后续读取能看到更新结果。Runner 默认的 `session/inmemory` 满足这些要求。
`session/noop` 不保存 Session 和状态，`GetSession` 始终返回 nil；请使用
`session/inmemory` 或其他满足上述要求的服务。这是框架 Session 与 ACP Session
映射的接入前提，不是 ACP 协议能力。

## 进程与 Session 生命周期

一个完整的 `session.Key` 对应一个 ACP Session。后续 Prompt 通常复用该 ACP Session，
不会重复加载历史。

同一 Session 内的 Prompt 串行；不同 Session 允许并行，包括共用项目目录的多个 Session。

进程退出后，下一次 Prompt 必须恢复已有 ACP Session：支持 `session/resume` 时选择
resume，否则选择 `session/load`。resume 失败不降级到 load；两者都不支持则返回
`ErrSessionRecoveryUnsupported`。只有没有既有 ACP 身份或绑定元数据的框架 Session
才能执行 `session/new`。

创建、恢复或复用 ACP Session 前，适配器都会从 Session Service 重新读取框架
Session。空绑定快照可以接续同一实例已保存的 ACP 身份；框架 Session 已删除或重建，
或快照中的非空 ACP 身份与存储不一致时，返回 `ErrSessionInstanceChanged`。读取失败或
绑定元数据无效时也会拒绝获取。取得 prompt gate 后会重新校验存储，并在 workspace、
存储和 Prompt metadata 回调结束后检查 binding 是否仍有效。过期调用不会发送 Prompt
或替换存储中的 ACP 身份。这些检查与后续持久化更新仍是独立操作，不能原子保护更新期间
或校验完成后发生的 Session 删除重建。

恢复失败（包括 Unknown Session）保留失败操作与底层原因，并保留原 ACP Session ID、
工作区元数据及原生数据，不创建替代 Session，也不发送 Prompt。业务可以稍后重试恢复、
修复原生数据或配置，或显式创建另一个框架 Session；框架不会重放之前的 Prompt 或工具
操作。认证仍可按现有契约重试同一个获取操作，不能用 `session/new` 绕过恢复失败。

恢复 RPC 与启动指纹错误携带稳定错误码。同步返回的 `Run` 错误可通过
`errors.As` 读取 ACP 分类码：

```go
var coded interface{ ErrorCode() string }
if errors.As(err, &coded) {
    code := coded.ErrorCode()
    // Handle the ACP classification.
    _ = code
}
```

等待 Session prompt gate 后的恢复失败使用相同的 `event.Response.Error.Code`。
ACP 构造这些事件时优先使用恢复分类码，即使底层原因是带码的
`model.ResponseError`。公共转换函数 `model.ResponseErrorFromError` 可能保留
底层 response 的码；需要 ACP 分类时，应读取返回错误的 `ErrorCode()`。

首次获取失败仍同步返回错误，不返回输出通道。在当前声明的根模块依赖版本下，
Runner 保存这类失败的类型和完整错误消息，但持久化事件的 `Code` 为空。
若需要按 ACP 分类进行历史统计，应在调用处记录返回错误的分类码。

| `acpagent` 常量 | 序列化值 | 含义 |
| --- | --- | --- |
| `ErrorCodeSessionUnknown` | `acp_session_unknown` | resume/load 报原 ACP Session 不存在（`-32002`）；修复原生存储，或明确开启另一框架 Session。 |
| `ErrorCodeSessionRecoveryUnsupported` | `acp_session_recovery_unsupported` | 未声明 resume/load 能力；调整 Server 能力，或明确开启另一框架 Session。 |
| `ErrorCodeSessionRecoveryFailed` | `acp_session_recovery_failed` | 其他 resume/load 失败，包括认证、metadata、超时和连接错误；需检查原因，该码本身不保证可重试。 |
| `ErrorCodeSessionLaunchMismatch` | `acp_session_launch_mismatch` | 已有绑定的启动指纹缺失或不匹配；修复配置，或明确开启另一框架 Session。 |

`Message` 保留完整的包装错误文本，同步错误仍支持 `errors.Is/As`，包括读取 ACP SDK
的数字 RPC 错误码。事件 `Code` 是框架分类，不是 ACP 数字码；事件不携带原 Go error。
业务按 `Code` 判断，不解析 `Message`。工作区/授权校验、其他绑定冲突、进程启动、
首次创建和 prompt 执行错误不赋予恢复错误码；错误码不触发自动重试、新建或 prompt 重放。

`session/prompt` 返回 Unknown Session（`-32002`）时，本次 Run 返回 prompt 错误，
仅移除对应本地 binding，保留持久化身份与工作区元数据。下一次 Run 必须 resume/load
原身份；恢复失败使用上述结构化错误码。失败的 prompt 不会自动重放，其他 prompt
拒绝错误仍保留 binding。

启动指纹缺失或不匹配时，在启动进程前返回 `ErrSessionLaunchMismatch`，不清除或覆盖
原身份。launch fingerprint 包含 command、args、work directory prefix 及合并后的
`KEY=VALUE` 环境变量覆盖项，环境变量值只进入哈希，不写入 Session 状态。上述两类
错误可通过 `errors.Is` 识别。绑定元数据不完整（例如保留工作区元数据但缺少 Session ID）
也会报错，不当作首次创建。默认解析器在已绑定的项目目录缺失时拒绝，
不重新创建空目录；自定义解析器须检查预期项目数据是否可用。工作区之外的原生历史存储
仍由 ACP Server 负责。

ACP session identity 只通过 `SessionService.UpdateSessionState` 持久化。Prompt
事件不会再把该 identity 写入 `StateDelta`，因此旧 binding 的迟到事件不能覆盖较新的
持久化 Session 映射。

`ACPAgent.CloseSession` 关闭指定框架 Session 对应的 ACP Session。未建立映射时重复关闭
是幂等的。持久化 ACP Session 状态始终保留，供后续恢复。只要发起了关闭请求，任何错误
都会使本地 binding 退役，因为关闭结果无法确认。缺少关闭能力，或在发送前的请求 metadata
失败时，保留 binding。
如果 SDK 调用在 context 取消后 100 毫秒仍阻塞，适配器会关闭 stdin 并退役共享进程，
同时清理该进程上的其他本地 Session binding；后续 Prompt 必须恢复各自的持久化身份。

重置对话时，请生成新的框架 `SessionID` 并传给 `Runner.Run`，避免删除框架 Session 后
复用原 `session.Key`。`CloseSession` 会保留持久化的 ACP 身份；使用原 ID 再次请求会
尝试恢复原对话。通用示例的
[`/new` 命令](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/acpclient#interactive-commands)
会生成新的随机 `SessionID`。切换 ID 会保留旧 Session 和默认 Scope 工作区中的文件，
不会创建新的工作区或清空文件。

`Run` 因取消返回、`CloseSession` 或 `ACPAgent.Close()` 成功返回后，共享获取操作中的
后台存储写入或回滚仍可能继续。这些返回值不能用于确认该 key 的存储操作已全部结束。
复用原 key 删除重建时，旧写入或回滚仍可能将旧 ACP 身份写入新实例；进程退出和本地
binding 清理不提供此处的原子保护。使用新的 `SessionID` 可避免这些旧操作影响新对话。

`ACPAgent.Close` 停止共享进程，可重复、可并发调用。

进程初始化由 `WithInitializeTimeout` 限制，默认超时为一分钟。`ACPAgent.Close` 会直接
取消正在进行的初始化，不会等待该超时；startup 清理由内部关闭超时限制。
等待其他调用者完成 startup 的调用方会响应自己的 context 取消，不会继承 leader 的
初始化超时。

一个 ACP 进程可以服务多个框架 Session。同一个 ACP Session 上的 Prompt 会串行执行。

相同 `session.Key` 的并发获取会合并为一次 ACP Session 操作。每个成功调用方的
Invocation Session 都会同步完整 ACP 绑定状态，包括 Session ID、启动指纹、agent
版本及工作区元数据。如果调用方加入的是
另一个框架 Session 实例的获取操作，例如框架在旧实例仍在获取时重建了 Session，
`Run` 会返回 `ErrSessionInstanceChanged`，不会把 Prompt 发送到另一个 Session
实例的 ACP Session。Session 实例身份由 `Session.CreatedAt` 判断。调用方可以通过
`errors.Is(err, acpagent.ErrSessionInstanceChanged)` 识别该情况。适配器不会自动重试
该冲突；请重新读取当前框架 Session 后再次发起调用。

替换框架 Session 时，旧 ACP binding 会在活跃 Prompt 释放 gate 后退役。仍持有旧
binding 的 Run 会重新获取当前 canonical binding，而不会向已关闭的 ACP Session 发送
Prompt。旧调用也不能反向替换由更新框架 Session 创建的 binding。如果关闭被替换的 ACP
Session 失败，旧 binding 仍会在本地移除；后续获取恢复新框架 Session 携带的身份。
只有明确重建且不携带 ACP 绑定元数据的框架 Session，才允许创建新的 ACP Session。

`Run` 的 context 被取消后，普通事件会停止发送，适配器会发送 `session/cancel`。在原始
Prompt 响应确认远端 turn 已结束前，同一个 ACP Session 不会接受新的 Prompt。终止错误
事件会在有限时间内尽力发送。如果无法在超时前确认，适配器会尝试关闭 ACP Session；
若 Agent 不支持关闭或关闭失败，则退役 ACP process。清理完成后，终止事件合并返回
原取消错误、结果不确定及清理失败原因；关闭运行时 Session 不代表原 Prompt 或工具没有
产生副作用。原 ACP Session ID 与工作区元数据保留；后续 Run 必须恢复该身份或返回
恢复错误，不静默新建，也不重放被取消的 Prompt。

如果 Prompt 的 SessionUpdate 队列溢出，适配器会取消对应的远端 turn，并在确认取消
完成前禁止同一个 ACP Session 启动新的 Prompt。若在有限时间内无法确认，适配器会退役
ACP process，等待中的调用会通过新 process 恢复原 Session；恢复失败直接报错，不创建
替代 Session。调用方不读取事件
channel 造成的背压不会阻止 overflow 处理或 Prompt 清理。

每次 `Run` 都通过独立投递路径发送事件，对外的 event channel 默认带 256 个缓冲槽，
可通过 `WithEventChannelBufferSize` 或 `agent.WithEventChannelBufferSize` 调整。
Prompt 清理和 ACP Session gate 不会因等待事件消费者而无限占用。若消费者停止读取，
partial 事件可能在有限投递超时后被丢弃。完整 tool-call 和 tool-result 事件使用独立的
durable 投递路径，不会因为 partial 事件积压而被丢弃。如果 durable 事件在限定时间内
仍无法投递，成功 final response 会被替换为明确的 delivery-incomplete terminal
error。保留的事件在两个队列间按入队顺序投递，final response 不会越过此前已入队的
事件。final response 或 terminal error 会单独尝试投递，partial 或终态事件被丢弃时
会记录 warning。

## Session 工作区

`WithWorkDirPrefix` 是必填的绝对工作区父目录，共享 ACP 进程在此启动。框架默认
对长度分隔的 `(AppName, UserID)` 计算 SHA-256，作为稳定 scope-id，在
`<prefix>/<scope-id>/` 创建或重新打开项目目录，新目录权限为 `0700`。配置的 prefix
会解析符号链接；Scope 子目录若是符号链接或普通文件则拒绝。已有项目文件保留。
同一 Scope 的 Session 共用目录且允许并行，不同 Scope 使用不同目录。关闭 Agent 或
Session 不删除目录。默认解析器负责数据归属，调用方认证与 Session 授权仍由业务负责。

`WithSessionWorkDirResolver` 允许业务覆盖目录准备与工作区查询：接收调用方 context
和完整 `session.Key`，校验授权并返回 `SessionWorkspace` 的稳定数据 `ID` 与绝对
`WorkDir`。自定义解析器负责目录可用性、权限与符号链接检查，须支持并发调用与 context
取消，并保证共享进程启动前 prefix 已存在。传入 nil 使用框架默认 Scope 解析器；两种
实现都执行绑定校验和持久化。默认 ID 表示 Scope 归属，如需检测同路径的数据替换，
由自定义解析器返回数据版本 ID。

例如，业务已有的工作区存储可提供解析器；下面的 `AuthorizeAndOpen` 必须根据 `ctx`
中的认证身份及完整 Session key 校验访问权，再返回项目数据：

```go
acpagent.WithSessionWorkDirResolver(
	func(ctx context.Context, key session.Key) (acpagent.SessionWorkspace, error) {
		project, err := workspaceStore.AuthorizeAndOpen(ctx, key)
		if err != nil {
			return acpagent.SessionWorkspace{}, err
		}
		return acpagent.SessionWorkspace{
			ID:      project.ID,
			WorkDir: project.Directory,
		}, nil
	},
)
```

业务可将 `(AppName, UserID)` 映射到项目，同一用户的多个 Session 共用目录且允许并行。
目录初始化可独立去重，不增加 Scope 级 Prompt 锁。

解析后的目录经路径清理后，用于 `session/new`、`session/load`、`session/resume` 的 cwd。
工作区 ID 与目录分别持久化到 `agent.acp.<agent-name>.workspace_id` 和
`.workspace_work_dir`。每个会话获取调用方均执行解析，包括加入合并获取的调用方；
取得 Session prompt gate 后再次解析授权。ID 或目录改变、无效结果及解析错误都会拒绝
请求，不回退到进程目录；绑定冲突保留原绑定。prompt gate 后的错误通过事件通道返回，
首次获取阶段的错误由 `Run` 同步返回。

缺少工作区元数据的旧 ACP 绑定会被拒绝，不自动迁移。`WithWorkDir` 已替换为
`WithWorkDirPrefix`，默认 Session cwd 改为 Scope 子目录；原共享目录下的文件与项目
配置不会自动复制到子目录。如需打开已有项目目录，可注入自定义解析器。已有 Session
遵守上述严格恢复契约；目录归属不提供文件隔离或运行 adapter。

## 部署边界

每个 `ACPAgent` 实例持有一个共享的本地子进程，在首次 `Run` 时启动。该实例承载的所有
Session 默认使用 `WithWorkDirPrefix` 下的 Scope 子目录，或自定义解析器返回的 cwd；
所有 Session 共享进程环境和进程级认证。子进程继承宿主环境，并应用
`WithEnv` 覆盖项。适配器不会为每个 Session 创建独立 HOME 或操作系统隔离域。

完整的 `session.Key` 隔离 Session binding 和事件路由，prompt gate 保证同一个 ACP
Session 的 Prompt 串行执行。这些机制不会隔离 Session 之间的文件、凭据或资源使用。
进程退出，或因无法确认取消完成而退役进程时，可能影响同一实例上的其他 Session。
工具权限策略只处理外部 Agent 发起的权限请求，不会为 Agent 及其子进程建立 OS 沙箱。

应用可以通过 Runner 和现有的 `server/openai`、`server/a2a` 或 `server/trpcagent`
对外提供服务，内部 ACP 连接继续使用 stdio。调用方认证、Session 访问控制以及哪些
Session 可以共享实例，由应用负责。如果调用方需要独立文件或凭据，应使用独立实例，
并由部署环境落实隔离。适配器不内置实例池、空闲淘汰、资源配额或远端 ACP transport，
也不会自动按空闲时间回收进程。

应用或实例池释放实例时，应显式调用 `ACPAgent.Close`。`Runner.Close()` 不会自动关闭
传入的 Agent 或 Runner factory 创建的 Agent。参见
[Runner 资源所有权说明](../en/runner.md#resource-ownership-inside-agent-factories)。

共享进程退役后，后续请求须等待旧进程退出、本地 Session binding 清理完成，才能启动
替代进程。等待遵守请求 context，最长五秒；取消或超时返回错误，清理完成前继续阻止
替代进程启动。`Close` 同样等待退役进程：先等待最多五秒正常退出，强制取消后再等待
最多五秒。超过正常退出时限就返回包含 `context.DeadlineExceeded` 的错误，即使随后
强制取消成功；仍无法确认退出则在第二次等待后返回，Agent 保持关闭。
ACP 协议断连时，即使子进程仍存活，也会退役共享进程、清理其全部本地 Session
binding，并使活跃 turn 失败。后续请求仍须等待退出屏障，再严格恢复原身份。
上述检查覆盖 ACP 直接子进程及本地绑定清理，不保证 Server 的后代进程或后台工具退出。

框架 Session Service 持久化 ACP Session ID，不会同时持久化外部 Agent 的文件、登录
缓存或对话存储。迁移到其他进程或宿主后的恢复，取决于外部 Agent 的能力及其能否访问
自身的持久化状态。prompt gate 和 binding lock 只在适配器实例内生效，共享 Session
Service 不会协调不同服务副本上的并发 Run。

仓库已有 `codeexecutor/sandbox` OS 沙箱和支持双向独立标准流的 `StartProcess` API，
但当前适配器尚未与其集成。在其他 Agent 上配置 sandbox code executor，不会使这个 ACP
子进程进入沙箱。沙箱进程接入和受管理的服务部署属于后续工作。已有能力及部署验证可参考
[沙箱后端说明](https://github.com/trpc-group/trpc-agent-go/tree/main/codeexecutor/sandbox/docs) 和
[OpenClaw 沙箱服务示例](https://github.com/trpc-group/trpc-agent-go/tree/main/openclaw/examples/sandbox_service_execution)。

## Prompt 内容

当前适配器会把：

- 消息文本转换为 ACP text block
- 带 URL 的 file content part 转换为 ACP resource link
- Agent 声明 `promptCapabilities.embeddedContext` 时，无 URL 且有 data 的 file
  content part 转换为 ACP embedded resource
- Agent 声明对应 `promptCapabilities` 时，把 image/audio content part
  转换为 ACP image/audio block

inline image/audio 数据和 base64 data URL 会转换为 ACP image/audio block。其他带 URL
的 image/audio content part 会转换为 ACP resource link，因为 ACP image/audio block
承载 inline media。Agent 未声明对应 prompt capability 时，该 media part 会被丢弃并
记录 warning，剩余文本仍可继续发送。

带 URL 的 file content part 始终使用 ACP resource link。无 URL 的 file 只有在包含
data 且 Agent 声明 `embeddedContext` 时才会内嵌：文本类 MIME 使用 embedded text
resource，其他 payload 使用 base64 blob resource。inline file resource 默认限制为
1 MiB 原始数据；capability 不可用或超过限制时会丢弃并记录 warning。可通过
`WithPromptInlineResourceMaxBytes` 调整上限，设置为 0 会禁用 embedded file。

Agent 已声明能力但 media payload 无效，以及其他不支持的 content part 类型，会返回
错误。丢弃不支持的 media/file 后没有可发送内容时，也会返回空 Prompt 错误。

Agent message chunk 会保留文本；图片和音频 block 会转换为框架 image/audio content part，
内嵌文本或二进制资源会转换为 file content part。无效 payload 会使 Prompt 失败，而不是
被静默丢弃。

ACP 工具调用执行期间会以 partial assistant tool-call 事件流式输出。工具进入
`completed` 或 `failed` 状态时，适配器会同时产生完整的 assistant tool-call 事件和标准
tool-result 事件，使工具 ID、参数、状态、原始输出和文本结果进入框架 Session 历史。

没有专门框架映射的已知 ACP update，例如 available commands、current mode、
session info、usage、user message chunk 和不稳定 plan update，会作为 partial
extension event 输出到 `trpc_agent.acp.session_update`。payload 包含 update kind
和原始 ACP update 对象。

最终 Prompt 事件会无碰撞地映射 ACP stop reason：

| ACP stop reason | 框架 `FinishReason` |
| --- | --- |
| `end_turn` | `stop` |
| `max_tokens` | `length` |
| `max_turn_requests` | `max_turn_requests` |
| `refusal` | `refusal` |
| `cancelled` | `cancelled` |
| 空值 | `nil` |
| 未知非空值 | 原始 ACP 值 |

## 认证

当 `session/new`、`session/load` 或 `session/resume` 返回需要认证时，可以使用
`WithAuthMethodSelector` 或 `WithAuthMethodSelectorFunc` 选择 Agent 声明支持的认证方法。

认证是进程级状态：一个 ACP process 只维护一份认证状态，并由其承载的所有 Session 共享。
selector 只接收 Agent 声明的认证方法，不得因为触发认证的 Session 操作不同而返回不同结果。

```go
ag, err := acpagent.New(
	"my-acp-agent",
	acpagent.WithCommand("my-agent"),
	acpagent.WithArgs("--acp"),
	acpagent.WithWorkDirPrefix("/absolute/path/to/workspaces"),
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

API key 等供应商参数可以通过 `AuthSelection.Meta` 传递。这些值是进程级参数，不得依赖
具体框架 Session 或 invocation。

Terminal 认证由应用侧负责实现。需要通过交互式终端或应用自有 UI 认证时，实现
`TerminalAuthHandler` 并通过 `WithTerminalAuthHandler` 传入。传入非 nil handler 时，
适配器会向 Agent 宣告 `auth.terminal`；handler 为 nil 时该能力保持关闭。handler 会收到
配置的 command、基础参数与 method 附加参数、合并后的环境变量、工作目录和 method
metadata。仅当登录成功时返回 nil；随后适配器会重试被中断的 Session 操作。
参数和环境变量覆盖值可能来自 ACP 对端。handler 必须自行校验，并在应用会影响到可执行
文件查找、运行时加载或 TLS 信任的覆盖值前取得用户批准。

未设置 selector 时，需要认证的挑战会以 `AuthRequiredError` 返回给调用方。

认证成功后，适配器会重试 Session 获取。`session/prompt` 返回认证错误后不会自动重试。

每次共享 Session 获取由 `WithSessionAcquireTimeout` 限制，默认五分钟。该超时覆盖
`session/new`、`session/load`、`session/resume` 以及本次获取所需的认证。它不会改变
单个调用方的等待时长，调用方仍由自己的 context 控制。超时结束后，后续调用可以重新
发起获取。如果交互式 Terminal 认证可能需要更长时间，应调大该超时。

普通 RPC 超时仍保留进程。如果获取或其共享认证在取消后 100 毫秒仍未结束，框架会
关闭 stdin 并取消共享进程，解除 SDK 的阻塞写入。初始化采用相同规则。共享进程退役
也会影响该进程上的其他 Session；后续请求等待清理并恢复原持久化身份。单个获取
等待者取消不会打断共享获取。业务回调须响应其 context 取消。

## 工具权限

外部 Agent 请求执行工具时，适配器使用当前 invocation 的
`agent.RunOptions.ToolPermissionPolicy` 进行判断。权限策略属于每次 `Run` 的选项，不是
`acpagent` 构造选项。
权限回调会继承 invocation context 中的 values 和 deadline，同时会在对应的入站 ACP
权限请求结束时取消。

未配置策略时采用 fail-closed：Agent 提供 `reject_once` 时选择该选项，否则取消请求。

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

生产环境应结合当前用户、工具元数据、参数和应用授权规则决定 allow、deny 或 ask。
allow-all 只适合演示和受控环境。

## Metadata

`WithMetaProvider` 或 `WithMetaProviderFunc` 为出站 ACP 消息附加业务 `_meta`。Provider
可以获取 operation、target、框架 Session key、invocation ID 和 ACP Session ID。
与当前 Prompt turn 关联的回调会继承 invocation context，并在 invocation 或对应入站
ACP 请求结束时取消。

一次 `initialize` 请求会针对以下 target 分别调用 Provider：

- `MetaTargetRequest`
- `MetaTargetClientCapabilities`
- `MetaTargetAuthCapabilities`

Session 创建、加载、恢复、Prompt、关闭、配置更新和权限响应会在适用的请求或响应 target
上调用 Provider。认证场景中，`AuthSelection.Meta` 与 Provider metadata 合并，顶层 key
冲突时 `AuthSelection.Meta` 优先。

`initialize` 和 `authenticate` 是进程级操作，其 `MetaRequest` 和 `InboundMeta` 不包含
框架 Session key、invocation ID 或 ACP Session ID。Session 级操作会提供该 Session
对应的标识信息。

权限结果为 cancelled 时仍会调用 Provider。若 Provider 对 cancelled 结果返回错误，适配器
会记录错误、省略响应 metadata，并保留 cancelled outcome。其他权限结果的 Provider 错误
仍会作为请求错误返回。若在解析响应 metadata 期间 turn 被取消，最终 outcome 会改为
cancelled，不受此前权限决策影响。

Provider 错误不得包含凭证或其他敏感诊断信息；非 cancelled 权限响应 metadata 的错误
会返回给 ACP 对端。

`WithMetaObserver` 或 `WithMetaObserverFunc` 观察 Agent 返回的 `_meta`。观察是 best
effort，不得阻塞协议处理，也不能修改响应。与当前 Prompt turn 关联的 metadata 会使用
继承 invocation context 的 observer context，并在 invocation 或对应入站 ACP 消息
结束时取消。凭证和其他敏感 metadata 不应写入日志。

[Codex 示例](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/acpclient/codex#custom-gateway-authentication-through-_meta)
展示了自建 gateway 如何通过 `clientCapabilities.auth._meta` 声明能力，并通过
`authenticate._meta.gateway` 携带认证 header。

## 扩展方法

`WithExtensionMethodHandler` 或 `WithExtensionMethodHandlerFunc` 处理以下划线开头的 ACP
扩展方法。Handler 接收方法名和原始 JSON 参数，并同时用于请求和通知。

不支持的方法应返回 `acpagent.ErrExtensionMethodNotHandled`。未配置 Handler 时，扩展请求
返回 `MethodNotFound`，扩展通知会被忽略。

```go
ag, err := acpagent.New(
	"my-acp-agent",
	acpagent.WithCommand("my-agent"),
	acpagent.WithArgs("--acp"),
	acpagent.WithWorkDirPrefix("/absolute/path/to/workspaces"),
	acpagent.WithExtensionMethodHandlerFunc(
		func(ctx context.Context, call acpagent.ExtensionMethodCall) (any, error) {
			return nil, acpagent.ErrExtensionMethodNotHandled
		},
	),
)
```

扩展名称、参数 schema 和语义由具体 ACP Agent 定义。

[CodeBuddy 示例](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/acpclient/codebuddy#authentication-url-delivery)
使用该 handler 在 `authenticate` 等待完成期间接收交互式登录 URL。

## Session 配置

适配器提供 active ACP Session 声明的 select 和 boolean 配置项：

- `SessionConfigSelectOptions`
- `SessionConfigBooleanOptions`
- `SetSessionConfigSelectOption`
- `SetSessionConfigBooleanOption`

getter 直接返回缓存快照，不等待当前 Prompt；框架 Session 没有 ACP 绑定时返回
`(nil, false)`。

setter 会等待当前 Prompt 完成。框架 Session 没有当前 ACP 绑定时返回
`ErrSessionNotActive`。进程退出后，setter 会返回该错误，直到后续 Prompt 恢复
Session。

如果 setter 收到对端明确返回的 Unknown Session 错误，适配器会退役并移除本地 ACP
binding，同时保留持久化 Session 状态。下一次 Prompt 必须恢复原 Session 或显式返回
恢复错误。其他配置拒绝错误仍保留 binding。请求发送前取消或超时同样保留 binding；
请求发送后的取消或超时表示远端结果不确定，适配器会退役本地 binding，但不会关闭
远端 Session。下一次 Prompt 会恢复 Session 和完整配置快照。
如果 SDK 调用在取消后 100 毫秒仍阻塞，适配器会关闭 stdin 并退役共享进程以解除
阻塞写入，也会影响该进程上的其他 Session。普通响应超时仍保留进程。

`config_option_update` 携带完整配置集合。因此 setter 执行期间收到的通知可以新增、
删除、更新或重排配置。适配器不会合并不同快照的字段。成功 response 会原子替换此前
已处理的通知快照；response 之后处理的通知会原子替换 response 快照。
Session 创建或恢复期间收到的通知会暂存，并在 ACP Session binding 发布时应用。

## 诊断

`WithStderrWriter` 设置外部进程标准错误的输出目标。默认按行转发到框架日志；传入非 nil
writer 后改为接收原始输出；传入 nil 关闭 stderr 转发。

框架日志中的 ACP RPC 错误会保留数字错误码和经过清理、限制长度的远端 message，
但不记录结构化 `Data`，因为其中可能包含凭证、gateway header 和登录 URL。返回给
调用方的错误仍保留完整、可检查的 RPC 错误。

框架不会关闭或 flush 该 writer。进程运行期间，内部 goroutine 可能调用该 writer。

## 可观测性

每次 `Run` 都会接入框架 Agent telemetry。开启 tracing 时，适配器创建
`invoke_agent <name>` span，并记录输入 Prompt、最终响应、finish reason、token usage、
time to first token 和终止错误。Prompt 事件在进入投递队列时即被观测，因此消费者读取
较慢或 partial event 被丢弃不会改变 ACP 执行结果的记录。

适配器还会通过配置的 OpenTelemetry meter provider 记录 invoke-agent 请求数、执行耗时、
time to first token 以及输入/输出 token usage。只有 ACP Agent 上报 usage 时才会产生
token 指标。`agent.WithDisableTracing(true)` 只关闭本次 Run 的 span，不会关闭 metrics。

同步的 Prompt 校验失败和 Session 获取失败也会作为失败调用记录到 trace 和 metrics。

## 构造选项

| Option | 说明 |
| --- | --- |
| `WithDescription` | 设置 `agent.Info` 返回的描述。 |
| `WithCommand` | 设置外部 ACP 可执行文件。必填。 |
| `WithArgs` | 追加进程参数，不进行 shell 展开。 |
| `WithEnv` | 追加 `KEY=VALUE` 形式的环境变量。 |
| `WithWorkDirPrefix` | 设置必填的绝对父目录；进程在此启动，默认 Session cwd 为生成的 Scope 子目录。 |
| `WithSessionWorkDirResolver` | 覆盖工作区查询与准备；nil 使用框架默认 Scope 解析器，两种实现都校验和持久化绑定。 |
| `WithInitializeTimeout` | 限制进程初始化耗时；默认一分钟。 |
| `WithSessionAcquireTimeout` | 限制单次共享 Session 获取；默认五分钟。 |
| `WithEventChannelBufferSize` | 设置对外 event channel 的默认缓冲大小；默认 256。 |
| `WithPromptInlineResourceMaxBytes` | 设置 inline file resource 原始数据上限；默认 1 MiB，0 表示禁用 embedded file。 |
| `WithAuthMethodSelector` | 选择 Agent 声明的认证方法。 |
| `WithAuthMethodSelectorFunc` | 将函数适配为认证方法 selector。 |
| `WithTerminalAuthHandler` | 启用应用侧 Terminal 认证；非 nil handler 会宣告 `auth.terminal`。 |
| `WithMetaProvider` | 添加出站 ACP `_meta`。 |
| `WithMetaProviderFunc` | 将函数适配为 metadata provider。 |
| `WithMetaObserver` | 观察入站 ACP `_meta`。 |
| `WithMetaObserverFunc` | 将函数适配为 metadata observer。 |
| `WithStderrWriter` | 设置原始 stderr 处理方式。 |
| `WithExtensionMethodHandler` | 处理下划线开头的 ACP 扩展方法。 |
| `WithExtensionMethodHandlerFunc` | 将函数适配为扩展方法 handler。 |

## 相关示例

可运行示例参见 [ACP client examples](https://github.com/trpc-group/trpc-agent-go/tree/main/examples/acpclient)，
包括 Claude、CodeBuddy、Codex、Cursor、DSH、Gemini、Hermes、OpenCode 和 Pi。
每个示例 README 说明安装、认证、启动命令、限制和能力矩阵。
