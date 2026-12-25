# 运行中插话（Steering）设计与使用指南

> 适用范围：Runner 管理的非 Graph `LLMAgent`（覆盖流式与非流式调用、channel 与迭代器两类模型接口）。**排队模式**是默认行为，**主动模式**通过 `llmagent.WithInterruptOnUserMessage(true)` 显式开启。

---

## 1. 用户要求“不要调用工具 B”，何时生效？

设任务为 T，工具 A 和工具 B 可以独立执行。用户在同一次 Run 中先后发出两条指令：

| 输入 | 用户指令 |
| --- | --- |
| 初始指令 | 使用工具 A 和工具 B 完成任务 T。 |
| 运行中插话 | 只使用工具 A 完成任务 T，不要调用工具 B。 |

模型一次提出两个调用，记为 `[A₁, B₁]`。**如果 A₁ 正在执行，B₁ 还在排队，此时收到插话，能否保留 A₁ 的结果并跳过 B₁？**

**不会跳过 B₁。** 一旦框架接受了 `[A₁, B₁]`，两项都按原有规则处理。插话立即入队，等整批工具结果提交后，框架在下一轮把更正和两项结果一起交给模型。即使 B₁ 仍在排队，普通插话也不会阻止它产生副作用。

**Steering** 允许用户在同一 Run 内追加或修正指令。框架保留已有的执行结果，沿用原来的 `requestID`、根 `invocationID`、Session、事件流和剩余调用限额继续任务。两种模式在请求准备期间和模型生成期间处理插话的方式不同：

- **排队模式（默认）**：在每轮开始时取出插话。取完后才到达的更正要等下一轮。当前请求照常发出，生成和工具执行按原规则继续。
- **主动模式（`llmagent.WithInterruptOnUserMessage(true)`）**：在调用模型前复查队列；生成期间允许因插话中断本次尚未提交的模型调用。一旦接受完整工具请求（或原生操作请求），就与排队模式一样，等整批结果提交后再消费插话。

理解边界需要区分三个时刻：

1. **登记模型调用**：Flow 在准备好输入后、进入模型调用计数和回调之前，在队列锁内检查状态并登记本次调用的周期标识与取消函数。
2. **提交模型响应**：Flow 在 `AfterModel` 回调、参数修复与校验完成之后、发布完整响应之前，原子决定采用该响应。对于含工具调用或原生操作的响应，这一步即**接受工具请求**，本批要处理的调用随之锁定。
3. **整批工具结果提交**：本批所有工具（或原生操作）执行完成且配对结果已持久化，下一次模型请求能够完整读到各调用及其配对结果。应用可以通过逐条模式分批收到事件，但框架不会在整批完成前发起下一次模型请求。

下表用 `U` 表示用户的更正，用 `M₁`、`M₂` 表示先后两次模型调用。`M₁` 可以请求工具，也可以直接返回一份不含工具调用的完整回答 `R₁`。假设只有这一次插话，消息有效且未撤回，调用额度充足，Run 未被取消、未超时，也没有其他强制终止条件：

| 尝试提交插话 `U` 的时刻 | 主动模式如何处理 | 哪次调用带上 `U` | 模型看到的相关输入 |
| --- | --- | --- | --- |
| 轮首取消息之前 | 按顺序取出 `U`，准备请求 | `M₁` | 原始指令、`U` |
| 已取完消息，正在准备请求，尚未登记 `M₁` | 登记前复查发现 `U`，跳过旧请求，回到轮首取出 `U` 后重建 | `M₁` | 原始指令、`U` |
| 已登记 `M₁`，正在发送或等待首包 | 标记 `M₁` 失效并取消子上下文，退出后重新请求 | `M₂` | 原始指令、`U` |
| `M₁` 仍在生成，尚未接受 `[A₁, B₁]` | 放弃旧生成，发出 `model.interrupted`，带更正重新请求 | `M₂` | 原始指令、`U`，不含旧批次调用与结果 |
| 已接受 `[A₁, B₁]`，两项都未开始 | 两项按原计划处理 | `M₂` | 原始指令、原批次调用和两项结果、`U` |
| `A₁` 正在执行或已返回，`B₁` 还在排队 | 继续处理 `B₁`，等待本批结束 | `M₂` | 原始指令、原批次调用和两项结果、`U` |
| `A₁`、`B₁` 都已开始 | 等待本批结束 | `M₂` | 原始指令、原批次调用和两项结果、`U` |
| `M₁` 已返回普通回答 `R₁`，Flow 尚未提交 `R₁` | 让 `M₁` 失效，带更正重新请求 | `M₂` | 原始指令、`U`，不含 `R₁` |
| `R₁` 已提交，`U` 在关闭接收前入队 | 保留 `R₁`，在同一 Run 内补一轮 | `M₂` | 原始指令、`R₁`、`U` |
| `R₁` 已提交，接收入口已关闭，客户端尚未收到 `runner.completion` | 拒绝 `U`，返回 `runner.ErrRunNotFound` | 无 | 本次 Run 不再请求模型 |

!!! note "工具权限与审批"
    框架不解析自然语言来自动拦截特定工具。若业务必须阻止工具 B 执行，应通过工具权限策略或审批回调实现，不能依赖运行中普通插话的到达时机。

---

## 2. 一条插话如何走到模型？

一次 Run 可以多次调用模型。下图展示其中一轮的核心路径。虚线表示主动模式可以提前重建请求的两处位置；工具阶段随时可以入队，但整批结果提交后才在下一轮消费：

```mermaid
flowchart TD
    read["按顺序取出插话，准备请求"]
    read -.->|"登记前复查发现新消息（不占额度，不发中断标记）"| next["回到本图第一步"]
    read -->|"登记本次模型调用"| model["发送请求，接收输出"]
    model -.->|"插话在提交前到达，取消子上下文并发 model.interrupted"| next
    model --> commit{"框架提交了什么？"}
    commit -->|"接受工具请求 / 原生操作"| tools["按原配置串行或并行执行"]
    tools --> results["整批结果提交并确认持久化，调用与结果配对"]
    results --> next
    commit -->|"普通回答"| finish{"原子尝试关闭空队列 (CloseIfEmpty)"}
    finish -->|"有插话，保持开放"| next
    finish -->|"队列已关闭"| done["结束 Run，发出唯一 runner.completion"]
```

---

## 3. 准备或发送模型请求时收到插话

### 3.1 轮首已经取过消息，为什么还要复查？

从轮首取出队列到进入 `callLLM` 之间，Flow 还要执行选模型（`ModelSelector`）、整理历史与上下文压缩。假设轮首队列为空，用户在准备期间提交了更正 `U`：

```text
默认排队模式    取队列 → 准备期间 U 入队 → M₁ 只收到原始指令 → 若有下一轮，M₂ 才收到 U
主动模式        取队列 → 准备期间 U 入队 → 登记前复查发现 U → 取出 U 并重建 → M₁ 直接收到原始指令和 U
```

复查时只在队列锁内检查是否存在待处理消息，真正取走消息发生在回到轮首之后。由于放弃旧请求发生在模型调用计数（`MaxLLMCalls`）之前，**重建不会消耗调用额度，也不会发送 `model.interrupted`**，已记录的历史不重复追加，已完成的工具也不重复执行。

### 3.2 复查与登记如何避免竞争窗口？

登记（`steer.BeginModel`）与插话入队（`Queue.Enqueue`）共用同一把队列锁，而网络发送与取消调用都在锁外进行：

1. **`U` 先入队**：登记复查返回 `BeginPending`，跳过发送并回到轮首取出 `U` 后重建。
2. **`M₁` 先登记**：队列为空时安装本次调用的 `Cycle` 再解锁。此后只要 `U` 在决策提交前到达，就在锁内标记 `M₁` 失效并在锁外取消其子上下文（原因固定为 `steer.ErrPreempted`）。取消可能赶在真正发出网络请求前生效（准入前拦截），也可能在请求发出后生效；两种情况都会等旧调用退出后由 `M₂` 带上 `U`。
3. **队列已关闭或已有致命失败**：登记返回 `BeginClosed` 或 `BeginFailed`，Flow 立即停止，不会发生空转死循环。

### 3.3 连续重建与发送前饥饿

每次准备结束都会复查队列。如果连续多次在准备期间不断有新插话到达：

| 连续插话发生在哪里 | 可能出现的结果 | `MaxLLMCalls` 能限制什么 |
| --- | --- | --- |
| 取完输入后、登记调用前 | 持续重建，模型一直未发出请求 | 跳过发生在计数前，无法限制重建次数 |
| 已进入调用并计数，响应尚未提交 | 请求反复中断，始终没有完整回答 | 配置上限后可限制已计数的调用次数，不保证得到回答 |

框架不内置连续重建次数上限，也不引入静默防抖等待计时器；每次重建前都会检查 Run 是否已取消或到期，沿用原截止时间（不延长截止时间）。如业务需限制总等待时长，应为 Run 设置上下文截止时间或 `agent.WithMaxRunDuration`。

---

## 4. 生成期间收到插话如何中断并继续？

### 4.1 插话最晚何时还能阻止原批次执行？

**以 Flow 提交完整模型响应为界。** 即使模型已返回完整的 `[A₁, B₁]`，只要 Flow 仍在执行 `AfterModel` 回调、参数修复或校验，插话仍能阻止原批次执行：

| `U` 入队时的状态 | 主动模式如何处理 |
| --- | --- |
| 尚未收到首个响应（含非流式请求等待中） | 取消 `M₁` 的子上下文，唤醒等待中的调用，无需等待首包 |
| 已输出部分文本片段 | 停止转发旧片段，结算/清空旧草稿并发出 1 次 `model.interrupted`，新回答另起一段 |
| 仅收到元数据/用量等非终态响应 | 不关闭中断窗口，仍可中断当前生成 |
| `A₁` 参数完整，`B₁` 参数仍在流式传输中 | 丢弃本次生成的半截参数，不单独执行 `A₁` |
| 完整的 `[A₁, B₁]` 或原生操作已返回，但 Flow 尚未提交 | 拒绝提交，不发布完整工具请求，不派发 `A₁`、`B₁` 或原生操作 |
| Flow 已接受 `[A₁, B₁]` 或原生操作 | 保留该批次，按原规则执行全批并持久化结果后再消费 `U` |

### 4.2 从 `U` 入队到 `M₂` 发出的执行链路

1. **锁内失效**：`EnqueueUserMessage` 与 `Cycle.Accept()` 共用队列锁。若入队抢先，则在锁内将 `M₁` 标记为 `interrupted`，确保迟到的完整响应无法再触发工具。
2. **局部取消与 Channel 清理**：在锁外用专属原因 `steer.ErrPreempted` 取消 `M₁` 的子上下文，Run 自身上下文与事件流保持存活。模型与回调必须配合 `ctx.Done()` 协作退出；对于基于 channel 的 `model.Model`，无论在 `ctx.Done()` 还是消费端提前停止时，Flow 都会在有界清理时限（最长 5 秒或剩余 Run 时限）内排空直至 channel 关闭。若模型未配合关闭导致清理超时，Flow 会直接报错退出，**绝不并发启动重叠的 `M₂`**。
3. **归因校验与中断标记**：退出后确认 `Cycle.Interrupted()`、Run 未取消/未到限额/未发生独立真实错误，且错误链属于纯插话取消（仅包含 `nil`、`context.Canceled`、`steer.ErrPreempted` 及其 `%w` 包装；含任意独立错误的 `errors.Join` 多错误链会保留原错误而非继续）后，发出 1 次非最终事件 `model.interrupted`（`Done=false`，无 `Choices` 与 `Error`，携带旧响应 ID），并等待 Runner 确认处理（若开启草稿保存，会在此处先将经插件处理后的助手文本草稿以 `reason: "user_input"` 持久化并清空累积器）。
4. **带着更正发起 `M₂`**：Flow 回到轮首按 FIFO 顺序取出待处理消息，逐条发出 `role=user` 消费事件并等待 Runner 持久化回执，从实际落盘的记录回读有效消息更新 `invocation.Message`，确认本轮必需初始输入与历史完整后复用原 `requestID` 与剩余额度发起 `M₂`。

---

## 5. 多工具调用与整批边界

### 5.1 同一响应多工具 vs 分两轮决定

```text
同一响应，串行执行
M₁ 返回 [A₁, B₁] → 执行 A₁（U 入队）→ 执行 B₁ → M₂ 收到 A₁ 结果、B₁ 结果、U

分两轮决定
M₁ 返回 [A₁]     → 执行 A₁（U 入队）→ M₂ 收到 A₁ 结果、U → 模型决定不再请求 B₁
```

在流式输出中，同一条响应里的工具调用片段在整条流结束、适配器组装完整响应前均标记为 `IsPartial=true`，工具处理器不会提前执行 `A₁`。因此在流尚未完成、Flow 尚未提交前插话，主动模式可以整批拦下 `[A₁, B₁]`。

### 5.2 四种工具执行与结果发布模式

并行执行由 `llmagent.WithEnableParallelTools(true)` 开启，逐条结果事件由 `agent.WithToolResultEventPerCallEnabled(true)` 开启，两者默认关闭且彼此独立：

| 执行与结果配置 | 执行器行为 | 应用收到的 `tool.response` 事件 |
| --- | --- | --- |
| 串行、合并（默认） | 依次执行 `A₁`、`B₁`，暂存后合并 | `B₁` 结束后 1 个事件，含 `A₁`、`B₁` 两项结果 |
| 串行、逐条 | `A₁` 完成后发事件并等待持久化回执，再执行 `B₁` | 先 `A₁` 后 `B₁`，共 2 个事件 |
| 并行、合并 | 并发调度，等全部结束后按原调用位置合并 | 两项完成后 1 个事件，含 `A₁`、`B₁` 两项结果 |
| 并行、逐条 | 按完成顺序逐条发送并等待回执，等全部任务结束 | 若 `B₁` 先完成，则先 `B₁` 后 `A₁`，共 2 个事件 |

**四种配置均等本批所有工具结果提交后，才进入下一轮消费插话并发起 `M₂`。** 即便并行逐条模式下应用先看到 `B₁`，提供给模型的历史仍会按原始调用顺序恢复为 `A₁`、`B₁`。

### 5.3 为什么等整批结果提交后再消费插话？

- **四种配置语义一致**：复用既有调度、审批、并发限额、结果配对与轮次状态收尾，不因开启逐条事件改变工具是否执行。
- **避免补充型消息误伤相关变更**：“最后用表格汇总”和“不要调用 B”共用同一入队接口；无条件跳过后续工具容易让一组关联修改只完成一半。
- **与主流 Agent Loop 约定一致**：普通 Steering 不撤销已接纳的工具批次；确需拦截高风险副作用操作时应使用工具审批或权限控制。

---

## 6. 普通回答已提交后，插话还来得及吗？

### 6.1 末轮补发与原子关闭

当 `M₁` 返回不含工具调用的完整回答 `R₁` 且 Flow 已提交 `R₁` 后，**排队模式与主动模式遵循完全相同的末轮规则**：

1. Flow 在主循环收尾调用 `steer.CloseIfEmpty(invocation)`。`Enqueue` 与 `CloseIfEmpty` 共用同一把队列锁：
   - **`Enqueue` 先完成**：`CloseIfEmpty()` 发现队列非空返回 `false`，队列保持开放；Flow 进入下一轮，保留 `R₁` 并带上 `U` 在同一 Run 内发起 `M₂`（不发 `model.interrupted`）：
     ```text
     R₁ → 用户消息 U（consumed）→ R₂ → runner.completion
     ```
   - **`CloseIfEmpty` 先完成**：队列标记 `closed=true`，随后到达的 `EnqueueUserMessage` 立即返回 `runner.ErrRunNotFound`，即便此时 `RunStatus` 仍可查到该 Run 或 `runner.completion` 尚未到达客户端。
2. 若末轮补发等待期间唯一的补充 `U` 被撤回，Flow 在下一轮取队列为空时会再次调用 `CloseIfEmpty()` 并直接结束，不额外发起空模型调用。
3. 遇到取消、超时、`EndInvocation`（包括 `function.WithSkipSummarization(true)` 触发的显式终止）、终止错误（`IsTerminalError()`）或额度耗尽时，不再补发；在 `function.WithSkipSummarization(true)` 场景下，工具执行期间已被队列接受的插话可能没有机会再被消费。
4. **Ralph 循环边界（`runner.WithRalphLoop`）**：仅 Ralph 主 Agent 借用根队列与回执跟踪器（关闭权归根 Runner）。一旦某轮 `verifyIteration` 验证通过，Ralph 会直接结束，不对验证通过后这一收尾窗口内到达的插话承诺额外补跑一轮。

### 6.2 收到 `ErrRunNotFound` 后如何在同一 Session 启动新 Run？

**不要在收到 `ErrRunNotFound` 或仅收到 `runner.completion` 时立刻并发启动同 Session 的新 Run。** Runner 发出 `runner.completion` 前后仍可能执行 `AfterAgent` 回调或尾部任务；并发启动会导致两个 `requestID` 同时读写同一 Session。

推荐做法：

1. 若 `U` 仍需执行（如补充要求），先在调用方暂存 `U`；若 `U` 仅用于阻止旧 Run 某个动作，则提示用户“未赶上本次执行”。
2. 由读取旧 Run 的协程一直消费到 `for ev := range events` 自然退出（事件通道关闭），确认旧 Run 正常结束且已注销。
3. 在同一会话串行调度锁内取出待发消息，以新的 `requestID` 启动下一次 `r.Run(...)`。

---

## 7. API、事件流与草稿持久化

### 7.1 开启方式与调用入口

```go
ag := llmagent.New(
    "assistant",
    llmagent.WithModel(modelInstance),
    llmagent.WithInterruptOnUserMessage(true), // 默认 false（排队模式）
)
r := runner.NewRunner(
    "app",
    ag,
    // 可选：保留被中断时已展示的助手文本草稿（默认 false，丢弃残缺草稿）
    // runner.WithPersistInterruptedAssistant(true),
)
defer r.Close()

events, err := r.Run(ctx, userID, sessionID, model.NewUserMessage("使用工具 A 和 B 完成任务 T"), agent.WithRequestID(requestID))
// 在 Run 活跃期间，由另一协程或事件处理逻辑调用：
err = runner.EnqueueUserMessage(r, requestID, model.NewUserMessage("只使用工具 A，不要调用工具 B"))
```

### 7.2 客户端观察到的关键信号

| 观察到的信号 | 含义 |
| --- | --- |
| `runner.EnqueueUserMessage` 返回 `nil` | 消息已进入内存队列（此时不可向用户宣称已阻止工具执行） |
| `model.interrupted`（`Done=false`，无 `Choices`/`Error`） | 本次未提交的模型生成已因插话中止；客户端应封闭旧草稿展示并另起新段；该标记之后不再出现旧响应增量。开启 `agent.WithStreamMode(agent.StreamModeMessages)` 时同样会按序转发 |
| 带 `trpc_agent.steer.queued_user_message`（`status: "consumed"`）的用户事件 | Flow 已取走并经 Runner 持久化确认该条消息 |
| `runner.completion` | 整次 Run 结束（成功路径全程仅有一次，勿把单条模型 `Done=true` 当作 Run 结束） |

典型中断纠偏事件序列：

```text
旧回答片段 → model.interrupted → 用户消息 consumed → 新调用 A₂ → A₂ 结果 → 最终回答 → runner.completion
```

当启用 `runner.WithPersistInterruptedAssistant(true)`（或单次 Run 选项 `agent.WithPersistInterruptedAssistant(true)`）时，Runner 会在处理 `model.interrupted` 时将**经 `OnEvent` 插件处理后的助手文本草稿**（避免写入脱敏前原文，独立于客户端 `StreamMode` 展示过滤，与显式取消路径一致）以 `reason: "user_input"` 持久化到 Session 并清空对应累积器，且**不会**在 `model.interrupted` 之前向客户端重复发送伪造的 `Done=true` 助手完成事件。残缺工具参数永不写入可执行历史。

!!! note "主动模式在无插话时同样执行严格持久化护栏"
    只要开启 `llmagent.WithInterruptOnUserMessage(true)`，**即使本次 Run 从未调用 `EnqueueUserMessage`**，关键事件（含本轮必需初始输入、`WithMessages` 导入历史、模型响应、工具结果、中断草稿与 `WithOutputKey` 状态写入）的 Session 持久化失败、`OnEvent` 插件报错/panic、或插件/Hook 破坏必要历史载荷与动作身份都会立即触发 fail-closed 停止继续推理，不会带着残缺历史静默继续。对于主 Agent（`LLMAgent` 及透传 `InterruptOnUserMessageEnabled() bool` 的外层包装，如 Ralph 与候选选择器），Runner 在持久化初始输入与导入历史前即开启主动模式，内置存储后端通过公共 Hook 写前校验在落库前拦截角色/动作篡改与同 ID 冲突并由 `r.Run` 同步返回错误（不写原文、0 次工具与模型调用）；绕过公共 Hook 的自定义第三方 `session.Service` 仅能依赖写后回读阻断后续执行，不宣称回滚存储；未透传前置能力的自定义包装器仍会在 `Flow.Run` 恢复普通工具之前执行只读初始输入校验（但无法前置拦截初始化插件阶段的默认原文回退）。此外，多条 `WithMessages` 导入按逐条 `AppendEvent` 写入、不提供跨事件事务保证：若导入中途失败且前置待执行助手工具请求已落库，调用方必须先修复或重建会话历史，再发起 `WithResume(true)`；主动模式下普通工具恢复还会依据 Flow 自身的 `WithInterruptOnUserMessage(true)` 开关（覆盖普通 Flow 及串行/并行候选）强制要求待恢复记录为 `assistant` 角色。

---

## 8. 撤回、显式取消与连续插话

- **清空待消费队列**：`runner.CancelQueuedUserMessages(r, requestID)` 清空尚未被取走的消息，返回 `true` 仅表示找到了队列。
  - **旧生成已失效且唯一更正未取走**：原任务仍欠回答，Flow 沿用原有历史重新生成一次。
  - **工具批次执行中且更正未取走**：本批照常完成，下一轮保留工具结果、不含已撤回消息。
  - **普通回答已提交且唯一补充未取走**：复查空队列后直接结束，不多发空请求。
  - **更正已被取走（`consumed`）**：历史不受影响，继续按该更正处理。
- **停止整项任务**：调用 `ManagedRunner.Cancel(requestID)`。主动插话仅取消当前模型调用，不取消整个 Run。
- **连续多条插话**：按入队顺序逐条保留（包括相同文本，不去重）。在同一次取队列前到达的多条消息会一并交给下一次请求，同一旧调用最多发一次 `model.interrupted`。已计数的模型调用在被中断后不退还 `MaxLLMCalls` 额度。

---

## 9. Go 内部实现与并发契约

实现将队列协调、事件回执与持久化去重解耦为三层清晰职责：

1. **队列与周期协调（`internal/state/steer`）**：用同一把队列锁保护 FIFO 消息列表、关闭标志 `closed`、当前活跃模型周期 `Cycle` 与首个致命错误 `err`，确定入队与下列三个动作的唯一先后顺序（取消、回调、工具与 I/O 均在锁外执行）：

| 与入队竞争的动作 | 入队在先 | 该动作在先 |
| --- | --- | --- |
| 登记本次模型调用（`BeginModel`） | 返回 `BeginPending`，回到轮首重建请求 | 安装 `Cycle` 并解锁；后续入队在提交前到达则标记失效并取消其子上下文 |
| 提交完整决策（`Cycle.Accept`） | 返回 `false`，丢弃旧响应，不触发工具或原生操作 | 锁定 `accepted=true`，完整保留普通回答、工具批次与原生操作 |
| 正常末轮收尾（`CloseIfEmpty`） | 保持队列开放，进入补发轮次 | 置 `closed=true`，拒绝迟到入队并返回 `ErrRunNotFound` |

2. **两阶段回执、单次结算与历史/状态核验（`internal/state/receipt`）**：主动模式下，Flow 对关键事件（轮首启动、消费用户消息、已提交非增量模型响应、`model.interrupted`、工具与原生操作结果、`WithOutputKey` 状态事件）在发送前锁定原始事件 ID 并等待带错误结果的回执：
   - **两阶段计时与关闭中止**：事件在通道排队期间不启动 5 秒处理超时（避免慢客户端触发误超时），仍受 Run 取消、截止时间与 `Tracker.Close` 约束（`Tracker.Close` 可中止阻塞中的发送，并在 `runner.completion` 前释放等待者）；Runner 认领（`Claim`）事件后才启动处理计时。
   - **先结算后转发**：Runner 在写入 `processedEventCh` 前完成插件处理、持久化与历史校验，并竞争唯一终态结算；若超时已先胜出，则保留真实写入但不对外发布迟到的 `consumed`。
   - **单次捕获回执跟踪器**：工具结果、状态事件与主动流事件在入口单次调用 `receipt.FromInvocation` 获取具体 `*receipt.Tracker` 实例并在其上登记等待，避免与并发 `receipt.Clear` 交错产生“未挂载”误判而遗漏 Run 到期补写。
   - **三时点身份校验、防同 ID 冲突与对外事件一致**：
     - 初始化/导入历史、常规事件循环、中断助手草稿与超时补写四条路径共用统一的“插件前冻结预期 → 插件后/写前冻结公开身份与防同 ID 冲突 → 写前探针拦截 + 写后回读与发布前核验”流程。
     - 角色校验覆盖每一个 `Choice`（含合并多工具结果每一项）；普通工具调用/结果（`ID`、`Type`、`Function.Name`、顺序）与原生 `ProviderData`（`Protocol`、`Model`、经 `bytes.Equal`/`json.Compact` 比对的 `Payload` 及来源扩展）均为**双向核对**，既禁止删改已提交动作，也禁止向普通消息凭空注入 `ToolCalls`/`ToolResults`/`ProviderData`（保留文本 `Content`、工具参数 `Arguments` 与结果内容的合法展示脱敏，合法修改 `ProviderData.Payload` 应在提交前的 `AfterModel` 回调完成并经重投影）。
     - `model.interrupted` 缺失关联字段时按原值回填，任何与原值不等的非空修改（包括将原空字段伪造为非空值）一律 fail-closed，同时保留新公开事件 ID；合法入队用户消息（Q2）被插件清空 `trpc_agent.steer.queued_user_message` 扩展时自动恢复 `consumed`，若被改为冲突状态（如 `pending`）或非法 JSON 则 fail-closed，且在写前、写后回读及回执/对外发布前三重确认公开 ID 与 `consumed` 语义一致（保留其他业务扩展与合法脱敏）。
     - 写前冻结插件后公开 ID 与目标会话，在单会话串行 Run 前提下拒绝空 ID 及与 `targetSession.Events` 已有记录的 ID 冲突（先排除同一逻辑事件已确认的幂等返回）；写后回读校验并交还实际落盘消息的深拷贝更新 `invocation.Message`。
     - 必写状态键（如 `WithOutputKey`）与必需历史事件在内置存储后端进入 `origFinal` **之前**由公共 Hook 探针校验实际 `c.Session`/`c.Event`（校验失败记录 `ValidationErr` 且不置 `EnteredFinal`，即便外层 Hook 吞掉 `next()` 错误返回 `nil` 也一定拒绝）；不经公共 Hook 的第三方服务则依赖写后 `targetSession.GetState` 与历史回读检测，不宣称回滚存储。
   - **去重确认顺序**：拥有写入权的路径在探针、历史及状态核验全部通过后才将 `eventPersistenceDeduper` 结算为已持久化（校验失败记录终态错误、`isPersisted=false`，不触发二次写入）；补写与重复交付先读取已确认成功或终态错误再决定是否获取插件快照，避免快照释放后误报或提前看到未回读的成功态。
   - **本次执行快照隔离**：Flow 对外发布的非增量事件使用独立克隆并持有私有 `lastEvent`，确保 `OnEvent` 脱敏/改写展示事件不会污染本次已接受工具的执行参数；该隔离仅覆盖本次执行内存态，跨 Run 的 `WithResume(true)` 脱敏重放协议属于独立持久化议题。
3. **插件单飞协调、B2 探针与存储保证边界（Runner `eventPersistenceDeduper` + `internal/session/hook` + `internal/state/appender`）**：
   - **调用者绑定与插件单飞**：`appender.WithActiveFallback` 绑定到当前调用者的 `InvocationID`，并在 `appender.Invoke` 入口逐次显式解析授权（既防止 `AgentTool` 子调用继承父主动模式，又保留 Ralph 内层迭代共享根 Appender 时的补写权限）。默认模式保留原有原文回退兼容性；主动模式下同一逻辑事件的 `OnEvent` 最多执行一次并复用脱敏快照，插件失败、panic 或拒收均严格 fail-closed，不重入、不写入原文。
   - **B2 单锁探针与 Run 到期补写契约（方案 A）**：工具已完成且 Run 已因 `context.DeadlineExceeded` 到期时，补写区分两条分支：（a）首写从未开始（`NotStarted`，如 Runner 退出或回执在调用 `AppendEvent` 前已关闭），允许直接补写一次；（b）首写已尝试并返回错误时，仅当错误链所有叶子均为 `context.DeadlineExceeded`（排除业务拒绝、`context.Canceled` 及 `errors.Join` 混合错误）且 `internal/session/hook.AppendAttemptProbe` 单锁状态机证明内置存储未进入 `final`、未发生同事件重入并成功撤销原路径写入权（阻断迟到 `next()` 与撤销后持原 Context 重入）时，才授予一次独立单次探针保护的补写权。
     - **Hook 契约提醒**：单次写入保护针对受探针约束的存储入口，不替 Hook 自身副作用提供幂等保证；且由于 Go 标准库 `context.DeadlineExceeded` 为无来源单例，若 Hook 不希望其内部独立超时在 Run 到期后触发补写，应返回独立业务错误或通过 `errors.Join` 附带业务原因，而不是仅用 `%w` 添加文本包装：
       ```go
       // 唯一叶子仍是 context.DeadlineExceeded，方案 A 允许补写一次
       return fmt.Errorf("policy denied: %w", context.DeadlineExceeded)
       // 携带独立业务错误，禁止补写重试
       return errors.Join(context.DeadlineExceeded, errPolicyDenied)
       ```
   - **保证范围与第三方后端**：内置 8 个存储后端共享该公共 Hook 入口；对保留传入 `Context` 值的 Hook 同事件嵌套写入（如复用 `c.Context` 或 `context.WithoutCancel(c.Context)`）、不经过公共入口的第三方自定义 `session.Service`、`noop` 服务，或任何已进入 `final` / 结果未知（`StorageEntered` / `Unknown`）的失败，主动模式自动退回 **B1（禁止盲目重试）**，且绝不将“禁止重试”误判为写入成功。若 Hook 主动脱离传入 `Context`（例如新建全新的 `context.Background()` 丢弃探针值）发起同事件副写，框架无法观测该副写，需由 Hook 自身或存储层保证幂等。同样，绕过公共 Hook 的自定义第三方存储仅能在写后回读阶段检测异常、无法回滚已落盘记录；持久化确认以**当前会话对象可读到匹配记录**为界，不承诺任意异步或远端存储后端的跨进程强幂等落盘。
4. **原生操作、错误保留与双槽回调桥**：决策提交条件显式涵盖普通终态响应、错误、常规工具调用以及 `providerdata.ResponseRequestsActions(response)`（`Done=false` 原生操作）。模型子上下文采用 `context.WithCancelCause` + 私有哨兵 `steer.ErrPreempted`，通过递归纯取消检查拒绝 `errors.Join` 混入的独立错误；本地提前终止（如 `AfterModel` 报错）先经单锁 `Cycle.EndInterrupted()` 判定并取消协作式生产者再有界排空，排空期间检查并保留首个独立 `ResponseError`（完整透传 `Type`/`Message`/`Code`/`Param`，固定优先级：**已有非抢占原始错误 > 排空错误 > 清理超时 > `steer.Err`**）；任何携带非空 `Code`/`Param` 的错误均视为独立错误，无码 `api_error` 仅接受精确 `context canceled` 或 Go HTTP 传输取消形式（流式 `stream_error` 仍兼容仅提供文本的 `: context canceled` 取消适配器）。`BeforeModel`/模型调用桥与当前 `AfterModel` 回调桥采用双槽分离，并在 `RunBeforeModel` / `RunAfterModel` 入口一次性捕获重绑钩子，确保即便回调返回 `context.Background()` 或 `context.WithoutCancel(ctx)` 仍能响应插话取消，且框架额外维护的活跃监听有界。

---

## 10. Steering 场景汇总表

下表汇总所有 Steering 场景的触发时机、两种模式行为差异、关键信号、自动化测试与可运行真实模型示例：

| # | 场景分类 | 触发时机 / 前置条件 | 排队模式（默认） | 主动模式（`WithInterruptOnUserMessage(true)`） | 关键可观测信号 | 自动化测试 / 真实示例 |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 准备期复查重建 | 轮首取队列后、登记 `M₁` 前（如 `WithModelSelector`）入队 `U` | 发出不含 `U` 的旧 `M₁`，下一轮 `M₂` 才带 `U` | 登记前发现 `U`，放弃旧准备并重建，首次请求 `M₁` 直接带 `Q1 + U` | `0` 次 `model.interrupted`，不消耗 `MaxLLMCalls`，`U` 仅追加 1 次 | `TestRunner_SteerAcceptance_PreflightRebuildAndStarvation`；`examples/steer/preflight` |
| 2 | 登记与入队并发竞争 | `BeginModel` 与 `EnqueueUserMessage` 并发执行 | 沿用轮次边界 | 要么 `BeginPending` 重建，要么 `BeginReady` 后立刻触发 `ErrPreempted` | 永不出现“`U` 已入队而 `M₁` 阻塞未取消” | `TestBeginModelAndEnqueueRace` |
| 3 | 连续准备期重建与取消/超时 | 连续 8 次在准备期入队（`MaxLLMCalls=2`）；或持续入队期间触发取消/超时 | 逐轮排队 | 前 8 次均未调用模型，第 9 次一次带上 8 条；取消/到期立即停止重建，模型调用 `0` 次 | 8 条按 FIFO 各出现 1 次；不延长 Run 截止时间 | `TestRunner_SteerAcceptance_PreflightRebuildAndStarvation`；`TestInterruptFlowPreflightConsecutiveRebuildsAndCancel` |
| 4 | 首包前中断（流式/非流式） | `M₁` 已发出请求、尚未收到首包（覆盖 channel 与 iter 模型） | 等待 `M₁` 自然返回后再补发 `M₂` | 立即取消 `M₁` 子上下文，退出后由 `M₂` 带 `Q1 + U` 请求 | `1` 次 `model.interrupted`，同一 `requestID`，`1` 次 `runner.completion` | `TestRunner_InterruptUserMessage`；`TestRunner_SteerAcceptance_ActiveVsQueuedBlockingModel`；`examples/steer/before_response` |
| 5 | 流式文本中断（丢弃草稿） | 收到部分助手文本增量后入队 `U`（默认 `WithPersistInterruptedAssistant(false)`） | 等待 `M₁` 自然完成 `R₁`，再补发 `M₂` | 取消 `M₁`，丢弃旧草稿，`M₂` 只带 `Q1 + U` | `1` 次 `model.interrupted`，标记后无旧响应 ID | `TestRunner_InterruptUserMessage`；`examples/steer/stream` |
| 6 | 流式文本中断（保留草稿） | 同上，开启 `WithPersistInterruptedAssistant(true)` | 同上 | 取消 `M₁`，以 `reason: "user_input"` 持久化旧草稿到 Session 并清空累积器，`M₂` 可见旧草稿 | 客户端流为 `delta → model.interrupted → consumed → 新回答`，无伪造 `Done=true` 泄漏；多次中断草稿隔离 | `TestRunner_InterruptUserMessage`；`TestRunner_InterruptPartialAccumulatorIsolation`；`examples/steer/stream -persist-partial` |
| 7 | 元数据/用量响应后中断 | 收到 `Done=false` 非工具非原生操作元数据响应后入队 `U` | 等待 `M₁` 完成 | 元数据不关闭中断窗口，仍可取消 `M₁` 并带着 `U` 发起 `M₂` | `1` 次 `model.interrupted`，回执等待不受模型取消打断 | `TestRunner_InterruptMetadataReceipt`；`TestInterruptFlowResumesAtInputBoundary` |
| 8 | 工具参数流式中断 | `A₁` 参数到齐、`B₁` 参数半截时入队 `U`，随后 `M₁` 发出迟到完整 `[A₁, B₁]` | 执行原 `[A₁, B₁]` | 丢弃残缺参数与迟到批次，`A₁`/`B₁` 均执行 `0` 次，`M₂` 无旧调用/结果 | `1` 次 `model.interrupted`，工具执行 `0` 次 | `TestRunner_SteerAcceptance_AdjacentToolAdmissionBoundary` |
| 9 | 工具提交前中断（`[A₁, B₁]` → `A₂`） | 完整 `[A₁, B₁]` 已返回但仍在 `AfterModel`/校验阶段（未提交）时入队“只调 A，不调 B” | 接受并执行 `[A₁, B₁]` | 拒绝提交 `[A₁, B₁]`，`A₁`/`B₁` 执行 `0` 次，`M₂` 重新决策只执行 `A₂` | `1` 次 `model.interrupted`，`A₁=0, B₁=0, A₂=1` | `TestRunner_SteerAcceptance_AdjacentToolAdmissionBoundary`；`examples/steer/tool_batch -before-admission` |
| 10 | 工具提交后保护（四类执行配置） | Flow 已接受 `[A₁, B₁, C₁]` 后（未开始、执行 `A₁`/`B₁`、逐条收到 `A₁` 事件、并行等并发名额、`B₁` 先于 `A₁` 完成）入队 `U` | 整批执行完并持久化后再消费 `U` | 同样整批执行完并持久化后再消费 `U`（串行/并行 × 合并/逐条全部一致） | `0` 次 `model.interrupted`，各工具执行 `1` 次，模型输入按 `[A, B, C]` 原序配对且先于 `U` | `TestRunner_SteerAcceptance_ToolExecutionMatrix`；`examples/steer/tool_batch` |
| 11 | 分两轮工具决策 | `M₁` 只提出 `A₁`，`A₁` 执行中入队“不要调用 B” | `M₂` 收到 `A₁` 结果与 `U`，可不再提出 `B₁` | 与排队模式一致 | `0` 次 `model.interrupted`，历史不含 `B₁` | `TestRunner_SteerAcceptance_TwoRoundAndApprovalAndWithdrawal` |
| 12 | Provider 原生操作边界 | `Done=false` 且含 `ProviderData` 的原生操作响应（提交前 vs 提交后入队 `U`） | 提交后照常完成原生操作 | 提交前入队则原生操作执行 `0` 次；提交后入队则保护原生操作完成并持久化后再消费 `U` | 前者 `1` 次 `model.interrupted`；后者 `0` 次且结果先于 `U` | `TestRunner_SteerAcceptance_ProviderNativeActions` |
| 13 | 工具审批等待期插话 | 工具在 `BeforeTool`/审批中等待人工确认时入队 `U` | 审批继续等待，插话排队 | 审批继续等待，插话不代答审批；审批拒绝后 `M₂` 收到拒绝结果与 `U` | `0` 次 `model.interrupted`，工具函数未越权执行 | `TestRunner_SteerAcceptance_TwoRoundAndApprovalAndWithdrawal` |
| 14 | 普通回答提交后补发 | `R₁` 已提交、队列关闭前入队 `U` | 保留 `R₁`，同一 Run 内发起 `M₂`（`Q1 → R₁ → U`） | 与排队模式一致 | `0` 次 `model.interrupted`，`1` 次 `runner.completion` | `TestRunner_SteerAcceptance_FinalResponseAndCloseBoundary`；`examples/steer/stream -interrupt=false` |
| 15 | 队列已关闭与 `ErrRunNotFound` | 队列已关闭但 `runner.completion` 尚未发出（`RunStatus` 仍存在）时入队 `U`；及与 `CloseIfEmpty` 并发 | 返回 `runner.ErrRunNotFound`；并发仅允许“补发”或“拒绝”二选一 | 与排队模式一致；等旧事件通道关闭后再启动新 Run 可读到 `AfterAgent` 尾部事件 | 拒绝时不消费 `U`、不发 `M₂`；`1` 次 `runner.completion` | `TestRunner_SteerAcceptance_FinalResponseAndCloseBoundary`；`examples/steer/chat` |
| 16 | 四类撤回时机 | 分别在（a）旧生成失效后、（b）工具批次中、（c）`R₁` 提交后、（d）消费后调用 `CancelQueuedUserMessages` | （b）保留工具结果无 `U`；（c）不发多余请求；（d）不删历史 | （a）仍按原 `Q1` 重新生成；（b）（c）（d）与排队模式一致 | （a）`M₂` 仅含 `Q1`；（c）总调用 `1` 次 | `TestRunner_SteerAcceptance_TwoRoundAndApprovalAndWithdrawal`；`examples/steer/multi_input -withdraw` |
| 17 | 连续多条与重复插话 | 旧调用退出前连续入队 3 条（含重复文本），或工具期入队 `Q2..Q4` | 按 FIFO 全量保留不去重 | 同一次旧调用仅发 `1` 次 `model.interrupted`，3 条按 FIFO 全量进入 `M₂` | `1` 次中断标记（工具期 `0` 次），顺序与条数严格一致 | `TestRunner_SteerAcceptance_MultiInputAndDuplicates`；`examples/steer/multi_input` |
| 18 | 显式取消、超时与预算上限 | 主动插话期间发生 `ManagedRunner.Cancel`、Run 截止时间到期、`MaxLLMCalls` 耗尽或 `EndInvocation` | 立即终止 Run | 整体终止优先于插话继续，不复活已终止 Run，不发多余请求 | 提供方观察到 `context.Canceled`，`1` 次 `runner.completion` | `TestRunner_InterruptUserMessageTerminalConditions`；`examples/steer/cancel` |
| 19 | 真实错误、持久化失败、B2 补写与三时点校验 | 真实模型/回调错误、多错误 `errors.Join`、排空期缓冲错误与字段透传、回调失败先取消、回调取消链、插件/Hook 报错/panic/改名/双向动作注入/全 Choice 角色/原生身份/`OutputKey`、初始化与 `WithMessages` 导入历史及候选恢复角色、同 ID 冲突、Q2 三处一致、跟踪器清理竞态、回读后去重结算与 B2/B1 仲裁 | 按原错误与默认回退路径处理 | 独立错误、`errors.Join` 与排空错误（含原始 `Type`/`Code`/`Param`）绝不误吞；四路径统一三时点校验与内置写前拦截（拒绝空 ID、同 ID 冲突、双向动作/原生数据注入、多 Choice 角色篡改、`model.interrupted` 原空字段伪造与 Q2 状态/发布后 ID 篡改）；单次捕获跟踪器消除到期清理竞态；去重结算严格晚于回读；B2 单锁探针防嵌套写、重入与补写双 `next()`，纯到期链补写一次，业务拒绝与未知退回 B1 | 客户端完整观测原始错误字段，不带着残缺历史发起 `M₂`，协作生产者毫秒级退出，慢客户端不误超时，无迟到/污染 `consumed`，真实短截止时间工具结果零丢失 | `TestRunner_InterruptUserMessagePersistenceFailures`；`TestRunner_InterruptToolSnapshotIsolation`；`TestRunner_InterruptActionAndProviderIdentity`；`TestRunner_InterruptDuplicateIDAndMarkerCorrelation`；`TestRunner_InterruptOutputKeyStateContract`；`TestRunner_InterruptInitialTurnGuardAndResumeOrdering`；`TestRunner_InterruptInitialInputPreAppendFreezeAndPreFinalBlock`；`TestRunner_InterruptBidirectionalActionsAndPerChoiceRoles`；`TestRunner_InterruptSeededHistoryAndResumeRoleGate`；`TestRunner_InterruptDeadlineRetryContract`；`TestRunner_InterruptB2PersistenceArbitration`；`TestRunner_InterruptActiveFallbackPluginSafety`；`TestRunner_InterruptDeadlineTrackerHandoffEndToEnd`；`TestRunner_InterruptFallbackPrePluginFreezeProbeAndIDCollision`；`TestRunner_InterruptDraftPreAppendIDCollisionAndToolCallGuard`；`TestRunner_InterruptDeduperSettledAfterReadbackAndInterleaving`；`TestRunner_InterruptModelInterruptedEmptyOriginalFieldGuard`；`TestRunner_InterruptQueuedUserMessageThreePointConsistency`；`TestEmitFunctionResponseEventAndWait_TrackerClearHandoff`；`TestRunner_InterruptBufferedChannelErrorsAndEarlyCallbackCancel`；`TestRunner_InterruptPreemptionErrorCauses`；`TestRunner_InterruptCallbackContextBridging`；`TestRunner_InterruptChannelCleanupSerializesGenerations` |
| 20 | `StreamModeMessages`、父子 `AgentTool` 隔离与 Ralph 借用 | 订阅 `agent.WithStreamMode(agent.StreamModeMessages)`；父开启主动模式调用 `AgentTool` 子 Agent；Ralph 循环借用队列与回执跟踪器 | 仅转发消息类事件；子调用与借用者互不干扰 | `StreamModeMessages` 按序转发 `chunk → model.interrupted → completion → runner.completion`；按调用者 `InvocationID` 在 `appender.Invoke` 隔离父子 `AgentTool`（子模型完整看到配对结果）并保留 Ralph 超时补写权限；子 Flow 不继承父周期 | 事件顺序严格一致，父子 `AgentTool` 8 组合与 Ralph 4 组合全通过，子 Flow 不窃取父周期 | `TestRunner_InterruptMessagesStreamOrdering`；`TestRunner_InterruptNestedAgentToolIsolation`；`TestRunner_InterruptRalphReceiptsAndSteer`；`TestRunner_InterruptRalphDeadlineReplacementIdentity`；`TestBorrowedQueueLeavesCloseOpenWhenActive`；`TestInterruptCycleNotInheritedByChildFlow` |
