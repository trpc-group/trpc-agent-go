# PR #2945 方案说明：加固工具结果超时持久化、完成通知等待与 Run 级去重可靠性

> **一句话总结**：本 PR 基于**单一所有权（Single-Owner）+ 单一完成协议（Single-Protocol）**模型，加固工具结果在 `context.DeadlineExceeded` 下的持久化链路、统一 `Runner` / `Flow` / `AgentTool` 的 Run 级双命名空间去重机制，并消除 `AddNoticeChannelAndWait` 在携带 deadline 时的双计时器竞态；全程零公开 API 变更。

- **关联 PR / Issue**：PR `#2945`（独立可靠性修复，不依赖主动 steering，亦为后续相关改动提供稳定的持久化基础）
- **兼容性**：无公开 API 变更；仅改动 4 个生产文件（`internal/state/appender/appender.go`、`internal/flow/processor/functioncall.go`、`runner/event_persistence.go`、`runner/runner.go`），不改动 `agent/`、`model/`、`graph/`、`session/`、`plugin/`、`tool/agent/`、`runner/transfer.go` 与 `runner/ralph_loop.go`

---

## 一、背景：为什么要改？

在慢客户端消费、慢插件（`OnEvent`）、并行逐条工具返回、`AgentTool` 子调用超时以及 Run 到达 `context.DeadlineExceeded` 等真实并发场景下，`main` 分支的工具结果持久化与完成回执等待链路存在四类叠加的可靠性问题：

### 问题 1：`DeadlineExceeded` 触发时，已完成工具结果在多处边界静默丢失

1. **缓冲在 `loop.agentEventCh` 中的已完成结果被直接丢弃**：当慢客户端写满 `processedEventCh` 导致 `runEventLoop` 阻塞，Run 到达 deadline 退出时，已经落入 `loop.agentEventCh` 的完整工具结果从未进入 `AppendEvent`。
2. **`OnEvent` 执行期间（或即将进入 `OnEvent` 时）触发 deadline**：
   - 若 `ctx.Done()` 与已缓冲事件同时就绪，`select` 可能选中缓冲事件并将已过期 `ctx` 传给 `OnEvent`；遵守取消信号的脱敏插件返回 `context.DeadlineExceeded` 后，Runner 按既有 fail-open 语义保留原始事件，甚至可能将未脱敏内容或过期上下文传入存储。
   - 若 `OnEvent` 耗时超过超时预算，或返回了新建替换事件（`event.NewResponseEvent(...)`，默认 `RequiresCompletion == false`），Runner 会使用过期 `ctx` 写入（被网络存储拒绝）或丢失原始路由元数据（`FilterKey` / `Branch` / `ParentMetadata` / `toolresultround` 标记）。
3. **工具在 Run deadline 后才结束（`EmitEvent` 失败）**：此时 Runner 已退出并执行 `appender.Clear(invocation)`，Flow 的脱离式补写绕过了 Runner 的去重 appender；若插件消耗了 1 秒超时预算，随后的 `AppendEvent` 也会因上下文过期而失败。
4. **并行逐条返回模式（`WithEnableParallelTools(true)` + `WithToolResultEventPerCallEnabled(true)`）**：当某一条工具结果因 `DeadlineExceeded` 置位 `processingErr` 后，其余早已执行完成并停留在 `resultChan` 中的 sibling 工具结果被直接跳过，且单条补写发生存储/Hook panic 时会中断整轮剩余 sibling 落库与 `finalizeToolRoundError` 状态增量保存。
5. **模型省略 `ToolCall.ID`（如部分 Ollama 模型）**：框架仍会执行工具并生成带独立 `event.ID`、`ObjectTypeToolResponse` 和 `RoleTool` 的完整结果，但因 `IsToolResultResponse()` 要求 `ToolID != ""`，导致超时 drain、in-flight 补写和原始事件 ID 通知全部旁路。

### 问题 2：Run 内多条持久化入口缺少统一去重，且存在提交态与内存泄漏边界

1. `main` 上 `attachSessionAppender` 绕过了 Runner 的 `eventPersistenceDeduper`，`AgentTool`、Flow 脱离式补写与 Runner 主循环无法协同去重；`persistInterruptedAssistant` 也未共享 `loop.persistenceDeduper()`。
2. `AppendEventHook` 原地改写 `e.ID`、`OnEvent` 改写或替换事件 ID、以及 `AppendEvent` 成功后 `EnqueueSummaryJob` 发生 panic，均可能导致去重键错配、挂起记录无法释放或已提交事件被二次写入。
3. 不可持久化的流式分片（如 `dynamicworkflow.Call` 经直接 appender 转发的 partial chunk）若无差别进入去重表，会在长时流式 Run 中产生与分片数线性增长的内存残留。

### 问题 3：`AddNoticeChannelAndWait` 在携带 deadline 时存在双计时器竞态

当 `ctx` 已携带 deadline 时，原先将 `time.Until(deadline)` 传给 `AddNoticeChannelAndWait`，内部额外创建一个独立的 `time.After(timeout)` 计时器。当该计时器早于 `ctx.Done()` 几微秒触发时，`ctx.Err()` 仍为 `nil`，导致 Run 超时被误判为普通 5s 告警并继续推进或漏掉超时处理。

---

## 二、方案设计

本 PR 严格遵循四条设计原则：**单一所有权（Single-Owner）、单一完成协议（Single-Protocol）、不破坏公开 API、按“不变量 × 全路径”保持对称一致**。

### 核心架构：以 `EmitEvent` 为界的 Single-Owner + Single-Protocol

| 阶段 / 条件 | 唯一持久化责任方（Single Owner） | 关键保障 |
| --- | --- | --- |
| `EmitEvent` 返回 `context.DeadlineExceeded`（事件未进入下游通道） | **Flow**（`persistFunctionResponseAfterDeadline`） | 使用自身 `invocation` 保持子 Agent 插件身份；通过 `appender.Retain` 与 `appender.WithDedupeKey` 复用 Runner 去重表；插件与存储各分配独立 1s `WithoutCancel` 预算；入口 `defer recover()` 隔离异常 |
| `EmitEvent` 成功（事件已交付下游通道） | **下游消费者**（Runner / `AgentTool` / 自定义 `Agent` wrapper） | Flow **不再**执行 deadline fallback；Runner **不跨过**自定义 wrapper 做侧信道重放，从根源消除双写竞态与未脱敏快照泄漏 |
| 完成回执等待 | **现有公开 `AddNoticeChannel` / `NotifyCompletion`** | 不引入第二套内部 receipt 协议；`ctx` 携带 deadline 时传入 `agent.WaitNoticeWithoutTimeout`，彻底消除 `time.After` 竞态 |

#### 两个关键架构取舍

1. **为什么不引入独立的 `internal/state/receipt` 第二套完成协议？**
   外部自定义 `Agent` wrapper 只能调用公开的 `Invocation.NotifyCompletion`，无法感知内部 receipt tracker；并行维护两套完成状态会在自定义 wrapper、同 ID 重试与 teardown 竞态下导致阻塞或双写。复用既有公开通知协议 + `WaitNoticeWithoutTimeout` 既保持 100% 公开兼容性，又消除了 deadline 计时器竞态。
2. **为什么不保留跨层 `TrackPendingToolResult` 侧信道备份？**
   事件一旦通过 `EmitEvent` 交给上游自定义 `Agent` wrapper，wrapper 可能正在直接调用 `SessionService.AppendEvent`（尚未发出通知）或主动过滤该事件；Runner 若通过侧信道绕过 wrapper 兜底补写，无法区分“尚未消费”与“正在写入”，必然造成重复写入或与历史关闭通道冲突。将 Runner 的 drain 责任清晰限定在自身已接收事件及 `loop.agentEventCh` 缓冲事件，边界干净且可证明无双写。

---

### 改动 1：Flow 侧单所有权脱离式补写与并行 sibling 隔离（`appender.go`、`functioncall.go`）

#### 怎么做

1. **保留原 Invocation 的 appender 与作用域绑定去重键（`internal/state/appender/appender.go`）**：
   - 新增 `appender.Retain(ctx, inv)`，在 `EmitEvent` 前快照当前 Run 的 `*appenderHolder` 与 `Appender`，确保 Run 退出执行 `appender.Clear(inv)` 后，Flow 脱离式补写仍能命中同一 `deduper`（且严格校验仅对原 `inv` 生效）。
   - 新增 `appender.WithDedupeKey(ctx, inv, key)` / `WithoutDedupeKey(ctx)` / `DedupeKey(ctx)`，将去重键与当前 Run 的 `*appenderHolder` 绑定；`Invoke` 发现 holder 不匹配时自动屏蔽，防止在 `AppendEventHook` 中通过 `c.Context` 启动的嵌套 Run 继承外层去重键。
2. **统一 `isPersistableToolResultEvent` 与双阶段有界超时（`internal/flow/processor/functioncall.go`）**：
   - `isPersistableToolResultEvent` 同时识别 `evt.IsToolResultResponse()` 以及非 partial、具有 `ObjectTypeToolResponse` 且含 `RoleTool` message 的完整结果（覆盖模型省略 `ToolCall.ID` 的情况）。
   - `persistFunctionResponseAfterDeadline` 在执行 `applyEventPluginsAfterDeadline` 前捕获 `originalID`、路由元数据与 `toolresultround` 标记；插件完成后恢复路由字段，再单独分配新的 **1s `WithoutCancel`** 上下文并附加 `WithDedupeKey` 调用 `appender.Invoke`，确保慢插件耗尽插件预算后不会导致存储写失败；入口加 `defer recover()` 将存储/Hook panic 转为日志与错误返回。
3. **并行逐条返回 sibling 补写与逐条 panic 隔离**：
   - `persistParallelPerCallResultAfterDeadline` 对 `resultChan` 中剩余已完成 sibling 依次执行 `applyAfterToolMessagesHooks`（复用 `main` 既有实现）→ `InjectIntoEvent` → `persistFunctionResponseAfterDeadline`，并在单条边界添加 `defer recover()`，保证单条 sibling panic 不会中断其余已完成结果及 `finalizeToolRoundError` 的 `StateDelta` 落库。
4. **消除 deadline 双计时器竞态**：
   - `legacyNoticeWaitTimeout` 在 `ctx` 存在 deadline 时返回 `agent.WaitNoticeWithoutTimeout`，完全依赖 `<-ctx.Done()`。

---

### 改动 2：Runner 单线程 deadline 持久化与逐条 panic 安全 drain（`runner/event_persistence.go`、`runner/runner.go`）

#### 怎么做

1. **优先检测 `ctx.Err()` 与一致的插件活上下文预算**：
   - `runEventLoop` 与 `handleFlushRequest` 在 `select` 前优先判断 `ctx.Err() != nil`，确保 deadline 到期后确定性退出而不是与缓冲事件随机竞争。
   - `handlePrePluginToolResultState` 对进入 `processSingleAgentEvent` 的完整工具结果做两项前置快路径：① 若逻辑 ID 已持久化，直接补发完成通知并抑制重复 `OnEvent`/存储/客户端转发；② 若 `ctx` 已 `DeadlineExceeded`，直接转入 `persistDrainedToolResultAfterDeadline`，保证遵守取消信号的脱敏插件始终获得 1s 活上下文，不会因过期上下文 fail-open 泄漏原始内容。
   - 若 `ctx` 在 `OnEvent` 执行期间触发 `DeadlineExceeded`（包括慢插件或返回新建替换事件），`persistInFlightToolResultIfDeadline` 恢复原始路由元数据并使用新鲜 1s `WithoutCancel` 上下文完成单次落库。
2. **退出时同步、逐条 panic 隔离的缓冲排空**：
   - 在 `runEventLoop` 的 `defer` 中（位于外层 `recover()` 之后、`CleanupNotice` 与 `close(processedEventCh)` 之前）调用 `safeDrainToolResultsAfterDeadline`，在 `context.DeadlineExceeded` 下同步排空 `loop.agentEventCh` 中所有非 partial 工具结果。
   - 同时具备外层 `safeDrainToolResultsAfterDeadline` 与单条 `safePersistDrainedToolResultAfterDeadline` 两级 `recover()`：单条事件在插件或存储 Hook 中 panic 时不会退出进程、不会跳过 `close(processedEventCh)`，也不会阻断队列中剩余已完成工具结果的持久化。
3. **工具结果单 ID 完成通知（`notifyEventCompletion`）**：
   - 对工具结果仅通知 `originalID`（不向插件改写后的公开 `evt.ID` 别名发通知），防止不同工具调用交叉改写 ID 时提前关闭后续调用的完成通道；非工具事件保持 `main` 的 `evt.ID` 通知语义。

---

### 改动 3：双命名空间、三态协调与提交边界锁死的 Run 级去重器（`runner/event_persistence.go`、`runner/runner.go`）

#### 怎么做

1. **双命名空间隔离（`toolResultRecords` vs `records`）**：
   - 工具结果按插件执行前的逻辑 `originalID` 存入 `toolResultRecords`；普通助手消息、工具调用请求等非工具事件按插件执行后的公开 `agentEvent.ID` 存入 `records`（保持 `main` 既有规范化去重行为），两类键永不发生跨类型碰撞。
   - 统一 `processSingleAgentEvent`、deadline drain、in-flight deadline、`persistInterruptedAssistant` 与 `attachSessionAppenderWithDeduper` 全部共享 `loop.persistenceDeduper()`。
2. **三态启动与四态结果（`startInNamespace` / `handleEventPersistenceOnceWithKey`）**：
   - 区分 `persistenceStartAcquired` / `persistenceStartAlreadyPersisted` / `persistenceStartContextDone`，并在重新竞争工具结果写入权（`!ok`）前检查 `isToolResult && ctx.Err() != nil`，彻底消除 `<-done` 与 `<-ctx.Done()` 同时就绪导致的竞态：
     - `persistLoopEvent` 遇到 `persistenceOutcomeAlreadyPersisted` 时通知完成并抑制未脱敏重复副本转发客户端；
     - 遇到 `persistenceOutcomeWaitCanceled` 且为 `context.DeadlineExceeded` 时转入 `persistToolResultAfterDeadline`（1s `WithoutCancel`）继续等待原写入收敛，原写入成功则跳过、失败则补写一次；显式 `context.Canceled` 绝不触发补写。
   - `attachSessionAppenderWithDeduper` 通过 `startAppenderPersistence` 实现对称行为：对不带 Flow `dedupeKey` 的直接工具结果调用方（如 `AgentTool` / `dynamicworkflow`），若在获取写入权前遇到 `context.DeadlineExceeded`，分配**单次** 1s `WithoutCancel` 上下文重试获取同一去重键并落库；对显式 `context.Canceled`、已持久化重复事件以及已自带 1s 预算的 Flow fallback（`dedupeKey != ""`）均严格保持不误写、不双写、不叠双倍预算。
3. **提交边界锁死与非持久化分片零追踪**：
   - `handleEventPersistenceWithOnAppend` 在 `r.sessionService.AppendEvent(...)` 返回 `nil` 后**立即**锁死 `persisted = true`，使后续 span/summary（含 `EnqueueSummaryJob`）发生 panic 时不会清空去重记录；`attachSessionAppenderWithDeduper` 同样在 `AppendEvent` 返回后立即赋值 `persisted = err == nil`，且提交前 panic 仍会释放记录以保留重试能力。
   - `handleEventPersistenceOnceWithKey` 与 `attachSessionAppenderWithDeduper` 均以 `r.shouldPersistEvent(e)`（与所有 `SessionService` 后端一致）为门控：非持久化流式分片（无 `StateDelta` 的 partial chunk）**零去重表分配**，同时在直接 appender 中先剥离 `WithoutDedupeKey` 并照常调用 `r.sessionService.AppendEvent` 以完整保留既有 Hook 语义。

#### 核心行为对照一览

| 场景 | 改动前（`main`） | 改动后（PR `#2945`） |
| --- | --- | --- |
| 慢客户端写满输出通道后 Run 超时 | `loop.agentEventCh` 中已完成工具结果丢失 | 退出前逐条 panic 安全 drain 并通过有界活上下文单次落库 |
| `OnEvent` 执行期间（含 >1s 慢插件或替换事件）Run 超时 | 用过期 `ctx` 写入失败或丢失路由元数据 | 恢复路由元数据，分配独立 1s `WithoutCancel` 上下文单次落库 |
| `EmitEvent` 在 deadline 后失败（`appender.Clear` 之后） | 绕过 Runner 去重器或因插件耗尽预算写失败 | `appender.Retain` + `WithDedupeKey` + 独立 1s 存储预算单次落库 |
| 并行逐条工具返回中途 deadline（含单条 panic） | 剩余已完成 sibling 跳过，panic 中断整轮状态 | 逐条 `recover()` 补写剩余 sibling 并保留 `finalizeToolRoundError` 状态 |
| `AgentTool` 子调用短超时、父 Run 健康 | （R11 曾误拦截）依赖存储容忍过期 `ctx` | `startAppenderPersistence` 单次 1s `WithoutCancel` 补写，严格存储也成功 |
| 显式 `context.Canceled` | 视存储实现决定 | 绝不触发 `WithoutCancel` 补写 |
| `dynamicworkflow` / Runner 10,000 个流式分片 | 直接 appender 未去重；主循环跳过 | 两侧均保留 0 条分片去重记录，Hook 语义不变 |
| 模型省略 `ToolCall.ID`（如 Ollama）的完整工具结果 | 超时持久化与改写 ID 完成通知均失效 | 完整纳入工具结果超时持久化、去重与原始 ID 完成通知 |

---

## 三、已知边界（不做处理的部分）

- **被自定义 `Agent` wrapper 拦截或滞留在上游饱和转发通道中的事件**：Runner 只排空自身的 `loop.agentEventCh`。事件一旦进入自定义 `Agent` wrapper（可能自行落库、改写或丢弃），所有权归属该 wrapper，Runner 不通过侧信道重放；同理，当慢客户端积压超过双倍缓冲（默认 >512 条未读事件）导致事件滞留在上游转发包装通道（如 `LLMAgent.wrapEventChannelWithTelemetry` 的 `flowEventChan`）时，Runner 不跨 wrapper 边界抓取。
- **无 deadline（`context.Background()`）场景下慢客户端超过 5s 的 `funcRespCompletionTimeout` 告警**：携带 deadline 的 Run 已改用 `WaitNoticeWithoutTimeout` 不再受 5s 计时器影响；无 deadline 场景的固定 5s 等待涉及扩展 `Invocation` 公开通知生命周期，不在本 PR 范围内。
- **既有 `AgentTool` 在 `AppendEventHook` 改写 `evt.ID` 后的完成通知键不匹配问题**：属于 `main` 既有问题，单独跟踪，不纳入本 PR。
- **既有 `AfterToolMessages` 插件钩子在 `ToolCall.ID` 为空时的跳过契约**：`main` 上 `AfterToolMessages`（`toolResultMessagesFromEvent`、`replacementToolChoices`、`plugin/manager.go` 的 `normalizeToolResultReplacements` 以及内置 `plugin/toolerror`）均按非空 `ToolID` 索引与替换并跳过空 `ToolID`。并行超时补写原样复用 `applyAfterToolMessagesHooks`，保持与 `main` 正常路径一致，避免破坏替换型插件；若需支持空 `ToolCall.ID` 触发 `AfterToolMessages`，应另开独立 PR（例如在 `model/ollama` 补齐缺失 `ToolCall.ID` 或跨包重构 `AfterToolMessages` 替换契约）。
- **默认 fail-open 与临时失败可重试语义不变**：保持现有 `OnEvent` 报错/panic 的 fail-open 行为以及 `AppendEvent` 临时失败后的重试能力；不包含主动 steering / 生成中打断逻辑。

---

## 四、改动文件一览

| 文件 | 改动说明 |
| --- | --- |
| `internal/state/appender/appender.go` | 新增 `Retain`（跨 `Clear` 保留原 invocation appender）及与 `appenderHolder` 绑定的 `WithDedupeKey` / `WithoutDedupeKey` / `DedupeKey`，并在 `Invoke` 隔离跨 Run 泄漏 |
| `internal/state/appender/appender_test.go` | 新增 `Retain` 作用域与跨 Run `WithDedupeKey` 隔离单测 |
| `internal/flow/processor/functioncall.go` | 落地 `EmitEvent` 单所有权边界、`isPersistableToolResultEvent`（含空 `ToolCall.ID`）、`persistFunctionResponseAfterDeadline` 双阶段 1s 预算与 panic 隔离、`persistParallelPerCallResultAfterDeadline` 逐条 panic 隔离、`legacyNoticeWaitTimeout` 消除双计时器竞态 |
| `internal/flow/processor/functioncall_persistence_reliability_test.go` | 新增单所有权超时补写、显式取消不补写、deadline 通知等待压测、并行 sibling 补写、panic 恢复及空 `ToolID` `WithDedupeKey` 单测 |
| `runner/event_persistence.go` | 新增 `isPersistableToolResultEvent`、共享双命名空间去重辅助、`attachSessionAppenderWithDeduper` + `startAppenderPersistence`、`notifyEventCompletion`、插件/持久化分阶段协调与两级 panic 隔离的 `safeDrainToolResultsAfterDeadline` |
| `runner/runner.go` | 为 `eventPersistenceDeduper` 增加 `toolResultRecords` 命名空间与三态 `startInNamespace`、`handleEventPersistenceOnceWithKey` / `handleEventPersistenceWithOnAppend`（`AppendEvent` 成功后即锁死 `persisted`）、`runEventLoop` / `handleFlushRequest` 优先 `ctx.Err()` 检查、统一 `persistInterruptedAssistant` 到 `loop.persistenceDeduper()` |
| `runner/event_persistence_test.go` | 新增去重器并发竞态、直接 appender 超时补写/取消/去重边界、`dynamicworkflow` 10,000 分片零残留、`StateDelta` 去重及各辅助函数边界单测 |
| `runner/event_persistence_external_test.go` | 新增端到端回归测试覆盖慢客户端 drain、慢插件与替换事件、并行 sibling panic 隔离、`AgentTool` 子超时、摘要入队 panic 后置去重、嵌套 Run 隔离、自定义 wrapper 兼容及空 `ToolCall.ID` 全场景 |
| `docs/plan/2945-tool-result-deadline-persistence-reliability.md` | 补充本 PR 方案设计、核心架构取舍与已知边界说明文档 |
