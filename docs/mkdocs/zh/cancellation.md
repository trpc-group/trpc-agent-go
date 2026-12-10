# 取消机制与上下文传播

## 概述与设计原理

tRPC-Agent-Go 使用 Go 标准的 `context.Context` 传递停止工作的信号。取消机制遵循**协作式（cooperative）**设计：框架、模型适配器、工具实现与业务回调共同观察传入的上下文。调用 `cancel()` 表达的是“停止新工作并通知进行中的操作尽快收尾”，不会强制终止 goroutine，也不会自动回滚已发生的外部写入。

在实际运行中，需要区分四个独立阶段：

1. **已请求取消**：调用方触发 `cancel()`、`ManagedRunner.Cancel(requestID)` 或上下文达到截止时间。
2. **对外输出已关闭**：`Runner.Run` 返回的事件通道关闭。
3. **底层工作已结束**：模型流、工具调用或后台 I/O 真正退出。
4. **结果已持久化**：会话存储完成追加写入。

前三个阶段中的任意一个，都不能单独证明后续阶段已经完成。基于这一事实，框架取消设计的核心原则是：

- **准入前拦截**：在尚未真正派发模型或工具前，一旦当前有效上下文已取消，立即拒绝新工作，避免产生额外调用和副作用。
- **启动后善后**：一旦工具或模型调用已经开始执行，保留既有的回调链与错误处理语义，不静默吞错。
- **单一上下文权威**：以当前操作实际收到的有效上下文为准，尊重回调显式替换上下文的选择，不额外保留旧上下文作为隐式否决条件。

!!! note "行为变化说明"
    在所有框架调度准入点，若当前有效上下文已经取消，框架都会拒绝启动工具或模型调用。这改变了早期不配置重试策略时仍可能使用已取消上下文调用工具的行为。

---

## 核心规则

整套取消与上下文传播机制可以概括为四条规则：

1. **当前有效上下文控制后续执行**
   `BeforeModelResult.Context` 或 `BeforeToolResult.Context` 非空时，会替换该回调及对应执行路径后续使用的上下文；为 `nil` 时保持不变。其他带 `Context` 字段的回调结果遵循各自约定的作用范围。上下文替换只影响当前下游路径，不会改写调用方、兄弟任务或外层 Runner 持有的上下文。
2. **准入边界拒绝已取消的新工作**
   框架在接收任务、等待并发名额后、完成回调与权限检查后，以及进入模型/工具适配器或新一次重试尝试前，都会检查当前有效上下文。只要已取消，就拒绝执行并释放已获取的并发名额。LLMFlow（模型与工具）和 Graph 路径遵循一致的规则。
3. **`AfterTool` 以“首次尝试是否已启动”为界**
   `AfterTool` 不是与 `BeforeTool` 配对的通用 `finally` 钩子。若取消检查在工具首次尝试开始前拦截了调用，不会进入 `AfterTool`；一旦首次尝试已经启动，即使后续执行、流式读取或重试等待因取消结束，仍按原有规则执行 `AfterTool` 回调链。
4. **合并结果路径下，批次超时与显式取消采用不同的收尾策略**
   在 LLMFlow 合并结果路径中，显式取消（`context.Canceled`）只停止新工作派发，不启用顺序合并结果的持久化兜底；而在顺序合并结果路径中，若**批次上下文本身**达到截止时间（`context.DeadlineExceeded`）并拦截了后续工具，框架会保留前面已完成工具的结果，为未启动调用合成普通工具错误消息，随后沿用常规的 `AfterToolMessages` 与有界超时持久化回退流程。逐工具结果发布（per-call）模式保持其既有的终态轮次事件与状态收尾逻辑，不适用上述合并结果路径的规则。

---

## 关键机制详解

### 调度准入检查点

框架在以下关键节点检查当前有效上下文：

| 调度节点 | 取消检查行为 |
| --- | --- |
| 接受新工作或执行前置回调之前 | 检查传入上下文，已取消则直接拒绝。 |
| 获取或等待并发名额之后 | 检查当前上下文；若已取消，立即释放并发名额并停止调度。 |
| 前置回调与权限检查结束、即将进入执行时 | 检查当前有效上下文（包含回调显式返回的替换上下文）。 |
| 调用模型/工具适配器或开始新一次重试尝试之前 | 在扩展能力探测/准备完成后再次检查；当前有效上下文已取消即拒绝执行。 |

该检查机制并不意味着取消判断与外部 I/O 之间是原子操作，也不保证在入口已拒绝工作后还会执行回调。

### 回调替换上下文的影响

回调中返回不同的上下文，会直接影响取消传播和元数据保留（语义与 Go 标准库 [context](https://pkg.go.dev/context) 一致）：

| 回调返回的上下文 | 是否继承输入的取消和截止时间 | 是否保留输入的 Context Value |
| --- | --- | --- |
| `ctx` 或返回 `nil`（不替换） | 是 | 是 |
| `context.WithValue(ctx, key, value)` | 是 | 是（并新增或覆盖指定 key） |
| `context.WithCancel(ctx)` 派生的子上下文 | 是（也可独立取消） | 是 |
| `context.WithTimeout(ctx, d)` 派生的子上下文 | 是（不能延长父上下文更早的截止时间） | 是 |
| `context.Background()` / `context.TODO()` | 否 | 否 |
| `context.WithoutCancel(ctx)` | 否（父上下文截止时间也会移除） | 是 |

选择脱离父上下文时需要注意两点：

- **元数据丢失风险**：返回 `Background` / `TODO` 会丢弃输入上下文中的追踪信息、Invocation、工具调用 ID 等框架值。部分路径会补回特定值，但不能假定所有元数据都会恢复。
- **生命周期归属**：`WithoutCancel` 保留取值能力，但移除取消信号与截止时间（其 `Done` 通道为 `nil`，直到再创建新的可取消子上下文）。脱离取消只影响拿到新上下文的那段下游操作；外层 Runner 仍可能观察自身的取消信号并关闭对外输出，因此不能推断外层还会继续等待、收集或持久化该操作的结果。脱离后工作的超时、清理、结果处理及后台 goroutine 生命周期均由业务负责。

### 工具回调生命周期（`BeforeTool` / `AfterTool`）

取消发生在不同阶段，对 `AfterTool` 的影响截然不同：

```mermaid
flowchart LR
    A["进入工具调度"] -->|"ctx 已取消 / 排队被取消"| X1["直接返回取消错误（跳过 BeforeTool 与 AfterTool）"]
    A --> B["BeforeTool 与权限检查"]
    B -->|"回调报错 / 短路 / 权限拒绝"| X2["保持原有提前返回（不保证执行 AfterTool）"]
    B --> C{"有效 ctx 检查"}
    C -->|"已取消（未启动首次尝试）"| X3["准入拒绝（不进入 AfterTool）"]
    C -->|"有效"| D["启动工具首次尝试"]
    D -->|"成功 / 错误 / 执行或流消费或重试取消"| E["进入 AfterTool 回调链"]
```

| 场景 | `AfterTool` 行为 |
| --- | --- |
| 进入调度前、等待并发名额时，或前置回调及权限检查结束后、首次工具尝试开始前被取消拦截 | 返回取消错误，**不进入** `AfterTool`。 |
| 前置回调返回错误或自定义结果，或权限检查拒绝/报错 | 保持原有提前返回行为，不保证执行配对的 `AfterTool`。 |
| 工具首次尝试已启动后返回错误（含取消），或流消费、后续重试等待期间被取消 | 携带结果与错误，**继续**原有 `AfterTool` 回调链。 |

需要注意：

- 插件覆盖结果或回调报错仍可能提前结束 `AfterTool` 链。
- 仅凭错误值本身无法区分“执行前被取消拦截”与“工具开始执行后返回了相同的取消错误”。
- 进入 `AfterTool` 并不意味着工具执行成功；依赖成功结果的逻辑必须检查收到的结果与错误。

### 顺序批次超时后的部分结果保留

在 **LLMFlow 顺序执行且走合并结果路径**时，假设模型一次请求调用工具 A 和 B：A 已完成，随后批次上下文本身到达 `context.DeadlineExceeded`，导致 B 在首次尝试前被准入检查拒绝。

此时框架会执行以下收尾流程：

1. **保留已完成结果**：保留 A 的输出、`StateDelta` 以及原生提供方载荷（例如 Responses 续接数据）。
2. **为未启动调用合成错误消息**：为被拒绝的 B 及后续所有尚未开始的调用补充普通工具错误消息（`Error: tool call not executed: context deadline exceeded`），不带 `StateDelta`。合成消息**不会**调用 B、触发 B 的 `AfterTool` / 后置工具结果钩子、收集 B 的 `StateDelta` 或安排重试。在 LLMFlow 的执行轨迹（ExecutionTrace）中，所有准入前被拒的未启动调用会统一记录固定的未执行错误前缀（`Error: tool call not executed: ...`，省略参数与输出，且在重写失败脱敏时也不会被改写为通用执行失败），从而与已启动后执行失败的工具区分并保留超时/取消原因（Graph 仍保留其原有的执行前轨迹记录行为）。已经开始执行后才返回取消错误的工具仍保留原有执行错误语义。
3. **沿用常规 `AfterToolMessages` 重写**：将完整合并事件（A 的结果 + B 等的合成错误消息）按常规路径传入 `AfterToolMessages`（传入原批次 `ctx`，与其他所有 `AfterToolMessages` 调用点保持一致的上下文语义）。
4. **有界持久化与失败兜底**：
   - 若重写成功，框架通过现有的有界超时机制尝试持久化该合并事件（单份有界收尾预算，属于尽力而为的存储尝试，持久化本身仍可能失败）。持久化成功后，下一轮模型请求既能使用 A 的重写结果，也能看到 B 未执行的错误说明，且每个工具调用都有配对的工具消息。
   - 若 `AfterToolMessages` 重写失败（包括钩子因检测到原 `ctx` 已超时而报错），框架**不会**落盘原始未审批历史；已完成工具的执行轨迹（ExecutionTrace）仅保留工具身份及成功/失败元数据，省略参数、输出和原始错误文本。

合并结果路径下不同终止场景的收尾行为对比如下：

| 场景（合并结果路径） | 阻止后续未启动调用 | 运行 `AfterToolMessages` | 批次 `StateDelta` 与持久化回退 | 已完成工具的执行轨迹 |
| --- | --- | --- | --- | --- |
| 批次超时（`DeadlineExceeded`，顺序合并路径，至少完成一个工具） | 是 | 是（沿用原批次 ctx） | 重写成功后尝试有界持久化；重写失败不落盘 | 重写成功记重写后结果；重写失败仅记脱敏元数据 |
| 批次显式取消（`context.Canceled`，合并结果路径） | 是 | 否 | 否（不触发批次 `StateDelta`、不发送/持久化合并结果） | 仅记身份与成败元数据（省略参数、输出与原始错误文本） |
| 仅回调子上下文取消/超时（批次上下文仍存活） | 是（终止当前 invocation） | 否 | 否 | 仅记身份与成败元数据（省略参数、输出与原始错误文本） |
| 回调内部 I/O 短超时但未取消有效上下文 | 否（仅当前工具报错） | 按正常批次流程 | 按正常批次流程 | 按正常工具错误记录 |

关于错误传递与路径边界的补充说明：

- **内部错误与公开事件流的区别**：内部处理器保留真实的取消错误原因，但 `FunctionCallResponseProcessor.ProcessResponse` 不向公开调用方返回 Go 错误。对外事件流可能包含带有错误文本的错误事件，而非 Go 的 `context.Canceled` 或 `context.DeadlineExceeded` 哨兵错误值；并且上下文结束后，该错误事件不保证能够送达。
- **逐工具结果发布（per-call）的生效条件与既有收尾行为**：需同时满足已启用该选项、批次包含多个工具调用、没有延迟或外部执行的调用，且没有 `LongRunning()` 返回 `true` 的 `LongRunner` 工具。满足条件时，顺序和并行执行都会在各调用完成时分别发布结果，并继续沿用其既有的轮次收尾逻辑（包括取消时将已发布工具对应的聚合 `StateDelta` 与不完整轮次标记附在终态错误事件上尝试持久化）；否则回退到合并结果路径。
- **与 Graph 的关系**：上述 LLMFlow 顺序超时持久化规则仅适用于 LLMFlow，不构成 Graph 检查点或安全 Resume 保证。

---

## 常见用法与代码示例

### 1. 请求取消并排空事件通道

向 `Runner.Run` 传入可取消的上下文，在需要停止时调用 `cancel()`，并**继续读取事件直到通道关闭**（仅跳出读取循环不会请求取消，还可能阻塞生产者）：

```go
ctx, cancel := context.WithCancel(context.Background())
defer cancel()

events, err := r.Run(ctx, "user", "session", model.NewUserMessage("hello"))
if err != nil {
    return err
}

// 在需要停止时请求取消
cancel()
for range events {
    // 持续读取直到对外事件通道关闭
}
```

若需要按请求 ID 取消，在 `Run` 中传入 `agent.WithRequestID(requestID)`，再调用 `runner.ManagedRunner.Cancel(requestID)`。返回的布尔值仅表示是否找到并调用了已登记的取消函数，不表示工具已退出或结果已落盘。截止时间到期同样会取消上下文，其错误为 `context.DeadlineExceeded`。请求 ID 用法参见 [Runner](runner.md)，服务端取消接口参见 [AG-UI 取消路由](agui/cancel.md)。

### 2. 在回调中透传元数据并保留取消传播

基于回调传入的 `ctx` 派生上下文，使用自定义的 key 类型，仅存放请求范围内的数据。如果无需修改上下文，返回 `nil, nil` 即可保留输入上下文：

```go
type requestTagKey struct{}

modelCallbacks := model.NewCallbacks().RegisterBeforeModel(
    func(ctx context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
        return &model.BeforeModelResult{
            Context: context.WithValue(ctx, requestTagKey{}, "checkout"),
        }, nil
    },
)

toolCallbacks := tool.NewCallbacks().RegisterBeforeTool(
    func(ctx context.Context, args *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
        return &tool.BeforeToolResult{
            Context: context.WithValue(ctx, requestTagKey{}, "checkout"),
        }, nil
    },
)
```

通过 `llmagent.WithModelCallbacks(modelCallbacks)` 与 `llmagent.WithToolCallbacks(toolCallbacks)` 挂载上述回调。

### 3. 只给回调内部 I/O 设置短超时

当回调里的权限校验或其他外部查询需要更短的超时时，仅为该查询创建子上下文，实际工具调用仍沿用原上下文：

```go
toolCallbacks.RegisterBeforeTool(
    func(ctx context.Context, args *tool.BeforeToolArgs) (*tool.BeforeToolResult, error) {
        checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
        defer cancel()

        if err := check(checkCtx); err != nil {
            return nil, err
        }
        return nil, nil
    },
)
```

!!! warning "避免把已 `defer cancel()` 的子上下文返回给下游"
    不要在回调里 `defer cancel()` 的同时把 `checkCtx` 填进 `BeforeToolResult.Context` 返回。回调一返回 `defer` 就会立即取消 `checkCtx`，导致后续模型或工具拿到已经取消的上下文而被拒绝。若超时需要覆盖后续执行，应由生命周期覆盖整个执行阶段的外层或操作所有者管理取消函数。

### 4. 普通工作保留取消，仅清理逻辑局部脱离并设超时

解锁等本地释放通常无需上下文。如果取消后仍需执行 I/O 清理，可在清理逻辑内部使用 `context.WithoutCancel(ctx)` 配合短超时，不要把脱离后的上下文返回给普通执行链：

```go
toolCallbacks.RegisterAfterTool(
    func(ctx context.Context, args *tool.AfterToolArgs) (*tool.AfterToolResult, error) {
        cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
        defer cancel()

        if err := cleanup(cleanupCtx); err != nil {
            return nil, err
        }
        return nil, nil
    },
)
```

!!! note "资源释放归属"
    上述写法仅在执行到达 `AfterTool` 时生效。回调内部申请的资源应在该回调内用 `defer` 释放；贯穿工具执行的资源应在工具本身或调用包装层中申请并 `defer` 释放。不要在 `BeforeTool` 中申请资源并假定 `AfterTool` 一定会负责回收；若确实需要跨回调持有资源，所有者必须覆盖所有提前返回路径。示例将清理错误通过回调返回，业务可根据需求决定如何上报或吸收。

### 5. 客户端断开后让整次 Run 继续执行

如果希望 HTTP 连接断开后整次运行继续完成，应使用 Runner 提供的标准选项，而不是只在单个回调中替换上下文：

```go
events, err := r.Run(
    ctx, "user", "session", model.NewUserMessage("prepare a report"),
    agent.WithRequestID("report-123"),
    agent.WithDetachedCancel(true),
    agent.WithMaxRunDuration(30*time.Second),
)
```

Runner 会脱离父上下文的取消信号，但会重新施加“原父上下文截止时间”与 `MaxRunDuration` 中更早的限制；显式调用 `ManagedRunner.Cancel` 仍可取消已登记的运行上下文。调用方仍需持续消费 `events` 通道。这些控制会沿上下文父子链向下传播（除非下游回调再次显式切断该关系）。

---

## 边界与工具开发建议

- **取消的边界**：
  - 已经运行且不观察 `ctx` 的代码可能会继续执行。
  - 取消模型流仅表示本地消费与通道关闭，不证明远端推理或计费已立即停止。
  - 替换上下文并不意味着可以安全重放结果未知的旧工具调用。
- **工具开发建议**：
  - 在执行写入或外部副作用前，先检查当前有效 `ctx.Err()`。
  - 将 `ctx` 透传给所有 HTTP、RPC、数据库等 I/O 调用，并在长等待中使用 `select` 监听 `ctx.Done()`。
  - 对存在外部写入的工具，重试前应结合幂等键或状态查询确认先前调用结果。

!!! note "开发者可选：真实模型取消验证"
    默认单测不会调用付费模型。如需针对 OpenAI 兼容端点验证取消行为，配置 `OPENAI_BASE_URL`、`OPENAI_API_KEY`、`MODEL_NAME` 后运行：

    ```sh
    TRPC_CANCEL_LIVE=1 go test ./runner -run '^TestCancellationLive_' -v -count=1 -timeout=5m
    ```

    探针工具仅递增本地计数器，用于验证“已取消的有效上下文阻止工具和 `AfterTool` 执行”以及“取消流式响应后输出关闭”，不证明远端算力停止、写入回滚或计费终止。请勿将凭证输出到测试日志。

---

## 相关文档

- [回调（Callbacks）](callbacks.md)
- [Runner 组件使用手册](runner.md)
- [错误处理（Error Handling）](error-handling.md)
- [AG-UI 取消路由](agui/cancel.md)
