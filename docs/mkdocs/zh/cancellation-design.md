# 取消机制设计文档：工具执行中断后的会话事实与读时投影

本文档说明 tRPC-Agent-Go 在工具执行期间发生 `Cancel` / 超时 / 进程崩溃时，**为什么**采用 **「持久化事实层与读时请求投影层分离（零写时侵入、零伪造落盘 `tool.response`，在 Chat Completions 读时按需投影 `role=tool`）」** 的设计、评估过哪些备选路线以及各自取舍。

---

## 1. Why：为什么需要这项设计？

在 tRPC-Agent-Go 中，一次 `Runner.Run` 的工具执行与持久化由多个并发体协作完成：

1. `llmflow` 拿到大模型返回的 `assistant(tool_calls)`，发往 `agentEventCh` 并等待 `runner.runEventLoop` 持久化进 `SessionService`；
2. `FunctionCallResponseProcessor` 同步调用 `tool.Call(ctx, args)` 执行工具；
3. 工具返回后，构造 `tool.response` 事件发往 `agentEventCh`，由 `runner.runEventLoop` 写入 `SessionService` 并转发到对外 `processedEventCh`。

当在第 2 步（工具正在运行）发生 `ManagedRunner.Cancel(requestID)`、`ctx` 取消/超时、甚至进程意外中断时：

- `Session.Events` 中已经落盘了 `assistant(tool_calls)`，却**没有对应的真实 `tool.response`**；
- 在 OpenAI Responses 协议（`openai.responses`）上，框架已在 `internal/flow/processor/content_interrupted_tools.go`（PR `#2780`）中通过纯读时 Request-only 投影解决了中断续聊；但在 **OpenAI Chat Completions 协议（`model/openai`）** 下，下一轮请求仍会退化到 `internal/toolcall/sanitize.go`，把未配对的 `assistant(tool_calls)` 动态降级为模糊的 `[orphan_tool_call]` user 文本消息。这带来两个问题：
  1. **语义不明确**：模型只看到“缺少匹配结果”，无法准确获知上一轮执行可能已中断且外部结果未知，容易做出不安全的盲目重试；
  2. **原生工具轮次丢失**：在逐调用模式（`WithToolResultEventPerCallEnabled(true)`）下，不完整轮次会被剥离整轮 `tool_calls`，导致已完成的兄弟工具真实结果也无法与中断调用以原生 `assistant(tool_calls) -> role=tool` 结构一起呈现给模型。

---

## 2. 备选方案对比与核心取舍

围绕“工具执行中途中断后如何处理 `Session` 与下一轮请求”，我们评估了四条路线：

### 路线 A：事前 WAL + 双写去重协调器 + 进程内观测等待（早期 #2759/#2760/#2761 思路）
- **做法**：在每次工具派发前写版本化 session-state WAL 快照（`__tool_execution_v1/`），叠加双写去重协调器与有界内存 `ExecutionObserver`。
- **放弃原因**：每个工具调用都引入额外存储写放大，迫使能力成为 opt-in 开关；进程内观测器无法提供跨进程外部写入互斥（外部互斥归属下游幂等键 / CAS / 分布式锁）。

### 路线 B：后台 Drain On（取消后继续在后台把晚到结果写回 Session）
- **做法**：Cancel 时立刻关闭 `processedEventCh`，但 `runEventLoop` 留在后台继续等待慢工具返回并落盘。
- **放弃原因**：与 `main` 上 `context.Canceled` 主动丢弃晚到结果的既有语义冲突；需要穿透各类 Agent 包装器维护后台排空状态，复杂度高，且若在原始工具输出中拼接取消文案会破坏用户工具的结构化输出契约。

### 路线 C：取消瞬间向 `Session.Events` 落盘框架合成的 `tool.response`
- **做法**：Cancel 时由 Runner 往 `Session.Events` 同步补写一条 `ObjectTypeToolResponse` 事件，内容为框架定义的 JSON（如 `{"status":"cancelled",...}`）。
- **放弃原因（核心缺陷）**：
  - **破坏用户自定义 `tool.response` 的类型契约**：在 tRPC-Agent-Go 中，`Session.Events` 里 `tool.response` 的 `Message.Content` 类型由用户工具定义（强类型 Go struct、JSON 数组、纯文本或自定义格式）。业务侧、前端 UI 或离线回放遍历 `evt.IsToolResultResponse()` 按 `ToolName` 反序列化时，框架伪造的 `tool.response` 会导致反序列化失败或静默解出零值；
  - 混淆了 **「持久化事实层（`Session.Events`）」** 与 **「模型协议投影层（`model.Request.Messages`）」** ——从未产出过的工具响应不应伪装成真实 `tool.response` 写入事件日志。

### 路线 D（最终采纳）：纯读时 Request-Only 投影（与 `#2780` 完全对称，零写时侵入）
- **核心原则**：**写时零改动、绝不伪造 `tool.response`、不向 `Session.State` 写隐藏键**，完全对称地把 `main` 分支已有 `content_interrupted_tools.go`（`openai.responses`）的纯读时 Request-only 投影扩展到 **OpenAI Chat Completions（`model/openai`）**：
  1. **写时零侵入**：
     - 完整保留 `main` 分支上 `cancel`（不落盘晚到结果）与 `deadline`（`persistFunctionResponseAfterDeadline` 保底落盘真实证据）的原有写时差异；
     - `Session.Events` 中每一条 `tool.response` **100% 是用户工具真实返回的数据**；`Session.State` 不增加任何内部隐藏键；
     - 不依赖 `runner.completion` 成功落盘，即使进程 **OOM / `kill -9` 崩溃**，下一轮依然能干净续聊。
  2. **读时投影（显式限定为 Chat Completions 协议）**：
     - 通过 `internal/modelrequest.SupportsInterruptedToolResults` 仅让 `model/openai`（Chat Completions，以及 `model/failover`、`model/hedge` 包装器在全候选支持时）开启，不影响 Anthropic / Gemini / Bedrock 等其他协议；
     - 复用 `visibleUserTurns` 规则：仅当某条更早 `InvocationID` 的非原生 `assistant(tool_calls)` 已被**更新的 Runner user turn 覆盖**时，才标记为已取代轮次（显式空消息 `WithResume(true)` 或外部回填 `role=tool` 不会产生新 user turn，因此 `LongRunning` / `Deferred` / 显式 resume 均不受影响）；
     - 在窗口裁剪与历史压缩之后，仅在发往大模型的 `model.Request.Messages` 中为仍缺少真实结果的 `tool_call_id` 注入一条 Request-only `role=tool` 消息，**绝不回写 `Session.Events`**；
     - 若 `deadline` 场景下真实工具结果后续晚到落盘，现有 `rearrangeAsyncFuncRespHist` 会把真实结果拉回调用旁，读时投影检测到已有真实结果后自动让位，优先呈现真实输出。

### 四种路线总览对比

| 维度 | 路线 A（WAL + Observer） | 路线 B（Drain On） | 路线 C（落盘伪造 `tool.response`） | 路线 D（最终采纳：纯读时投影） |
| :--- | :--- | :--- | :--- | :--- |
| **破坏用户 `tool.response` 类型契约？** | 否 | 若改写输出则破坏 | **会破坏** | **绝不破坏（零伪造落盘）** |
| **写时侵入 / 额外存储写入** | 高（每工具多次写） | 中 | 取消时多写 1 条事件 | **零写时改动，零额外写入** |
| **崩溃 / OOM / `kill -9` 后可续聊？** | 需 WAL 恢复 | 否 | 否（来不及落盘） | **可以（纯读时判定）** |
| **是否阻塞下一次请求** | 若等待则阻塞 | 不阻塞 | 不阻塞 | **完全不阻塞** |
| **保持 `main` 上 `cancel`/`deadline` 差异？** | 否 | 否 | 否 | **完全保持** |
| **与 `openai.responses`（#2780）架构一致性** | 低 | 低 | 冲突 | **完全对称一致** |

---

## 3. 核心设计细节

### 3.1 Chat Completions 协议边界控制
- `internal/modelrequest.SupportsInterruptedToolResults(m)` 检查模型适配器是否显式支持 Chat Completions Request-only 中断工具投影；
- 目前仅 `model/openai`（Chat Completions）声明支持，并由 `model/failover` 和 `model/hedge` 在所有候选模型均支持时透传；
- 不修改 `model.Info.ProviderDataProtocol`（保持其为空，避免误触发原生 `ProviderData` 链路），也不影响 Anthropic / Gemini / Bedrock 等其他适配器。

### 3.2 统一诚实文案与既有能力协作
- **事实诚实**（与 `openai.responses` 共用同一中性文案，绝不谎称工具未执行或已回滚）：
  ```text
  No result is available for this tool call. The previous run may have been interrupted before the result was recorded. The tool may already have run, and its outcome is unknown.
  ```
- **逐调用模式（`WithToolResultEventPerCallEnabled(true)`）**：当同一轮 `[A, B]` 中 A 已落盘真实强类型结果、B 因中断缺失，且该轮已被新 user turn 覆盖时，读时保留 A 的真实 `tool.response` 并仅为 B 注入 Request-only 提示，不再剥离整轮 `tool_calls`；未被新 user turn 覆盖的不完整轮次保持既有行为不变。
- **真实结果优先**：若 `deadline` 场景下工具真实结果随后晚到落盘，下一轮 `rearrangeAsyncFuncRespHist` 将其归位后，读时投影优先使用真实结果，绝不重复注入占位。

---

## 4. 明确边界与独立拆分的配套修复

本 PR 聚焦 **Chat Completions 纯读时续聊**；以下关联问题已拆分为独立 PR 保持边界清晰：

1. **跨轮晚到 `StateDelta` 隔离（独立 PR #2829）**：针对 `persistFunctionResponseAfterDeadline` 在新轮次已启动后晚到写回的场景，通过 `SessionService.GetSession` 检测并剥离过期 `StateDelta`，保留真实 `tool.response` 证据的同时防止污染新轮次 `Session.State`。
2. **`agent.Invocation.noticeChannels` 并发竞态修复（独立 PR #2830）**：修复 `Invocation.Clone`/`View`/`SyncView` 与 `CleanupNotice` 并发访问 `noticeChannels` 未持 `noticeMu` 锁的问题。
3. **外部系统并发写互斥**：归属工具 `ctx` 传播及下游幂等键 / CAS / 分布式锁，不由框架进程内状态承担。

---

## 5. 可运行示例

参考 `examples/cancelcontinue/`（使用 `model/openai` Chat Completions，已在混元 `hy4` 与 GPT `gpt-6-luna` 上实测验证）：
1. 流式文本中途取消后立即在同一 Session 续聊；
2. 慢工具执行中途取消：验证 `Session.Events` **零伪造 `tool.response`**、`Session.State` **零隐藏键**，Turn 2 自动通过 Request-only 投影配对（零 `[orphan_tool_call]` 降级）；
3. 逐调用模式下快工具 + 慢工具并发取消：验证 `Session.Events` 中所有落盘 `tool.response` 均可通过 `DisallowUnknownFields` 严格反序列化为用户强类型结构体，同时 Turn 2 同时看到快工具真实结果与慢工具中断提示。
