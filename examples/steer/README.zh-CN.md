# Steering（运行中插话）示例说明

[English Version](README.md)

这些示例演示如何在 Runner 管理的非 Graph `LLMAgent` 中追加或更正指令。根目录示例使用默认排队模式。各子目录演示主动插话（`llmagent.WithInterruptOnUserMessage(true)`）以及与排队模式的区别。

下表中，`Q1` 是最初的用户请求，`Q2`、`Q3` 和 `Q4` 是后续消息。`M1` 和 `M2` 表示先后两次模型调用，`R1` 是第一次调用的回答。参见[插话指南](../../docs/mkdocs/zh/steering.md)了解事件顺序和工具执行规则。

## 环境准备

- Go 1.24.4 及以上版本（`examples/` 模块）
- 配置 `OPENAI_API_KEY`（兼容 OpenAI 协议的端点可同时配置 `OPENAI_BASE_URL`）
- 模型选择顺序：`-model` 参数 → `OPENAI_MODEL` → `MODEL_NAME` → 默认 `gpt-4.1-mini`

## 场景汇总表

| 场景 | 目录与运行命令 | 模式 | 插话触发时机 | 预期结果 |
| --- | --- | --- | --- | --- |
| 默认排队安全边界（基础示例） | `.` (`go run .`) | 排队模式 | 工具执行期间 | 插话先入队，等本轮工具结束后消费，全程沿用同一 Run。 |
| 准备期复查重建 | [preflight](preflight/README.md) (`go run . -check`) | 主动模式 | `WithModelSelector` 选模型阶段（登记 `BeginModel` 前） | 登记前复查发现 `Q2`，放弃旧请求并重建：第 1 次真实模型请求即包含 `Q1 + Q2`，`0` 次 `model.interrupted`，不占用 `MaxLLMCalls`。 |
| 首包前中断（流式） | [before_response](before_response/README.md) (`go run . -check`) | 主动模式 | HTTP `WroteRequest` 后、首个响应到达前 | 取消在途模型请求，发出 1 次 `model.interrupted`，消费 `Q2`，M2 携带 `Q1 + Q2` 在同一 Run 内继续。 |
| 首包前中断（非流式） | [before_response](before_response/README.md) (`go run . -check -stream=false`) | 主动模式 | HTTP `WroteRequest` 后、非流式响应返回前 | 与流式相同的局部取消和重新请求语义（`Stream: false`）。 |
| 流式生成中中断（丢弃草稿） | [stream](stream/README.md) (`go run . -check`) | 主动模式 | 收到首个可见助手文本片段时 | 取消 M1，发出 1 次 `model.interrupted`，旧草稿不进入 M2 历史，M2 携带 `Q1 + Q2`。 |
| 流式生成中中断（保留草稿） | [stream](stream/README.md) (`go run . -check -persist-partial`) | 主动模式 | 收到首个可见助手文本片段时 | 将已展示文本以 `reason: "user_input"` 持久化到 Session（进入 M2 历史），且不在 `model.interrupted` 前重复转发伪造的 `Done=true` 助手完成事件。 |
| 默认排队末轮补发 | [stream](stream/README.md) (`go run . -check -interrupt=false`) | 排队模式 | 收到首个可见助手文本片段时 | M1 正常完成 `R1`，`0` 次 `model.interrupted`，在同一 Run 内发起 M2（历史为 `Q1 -> R1 -> Q2`）；Run 关闭后再次入队返回 `ErrRunNotFound`。 |
| 接受工具前中断（`[A, B]` → 只调 `A`） | [tool_batch](tool_batch/README.md) (`go run . -check -before-admission`) | 主动模式 | `AfterModel` 回调中、Flow 接受 `[A, B]` 之前 | 旧 `[A, B]` 执行 `0` 次，发出 1 次 `model.interrupted`，M2 只看到 `Q1 + Q2`（不含旧批次调用与结果），随后只执行 `A`（`B=0`）。 |
| 接受后单工具 | [tool_batch](tool_batch/README.md) (`go run . -check -calls=1`) | 主动模式 | 工具 `A` 执行中 | 已接受的工具正常执行并持久化后才消费 `Q2`，`0` 次 `model.interrupted`。 |
| 接受后单工具（排队模式对照） | [tool_batch](tool_batch/README.md) (`go run . -check -calls=1 -interrupt=false`) | 排队模式 | 工具 `A` 执行中 | 默认排队模式工具边界基线，`0` 次 `model.interrupted`。 |
| 接受后串行合并批次 | [tool_batch](tool_batch/README.md) (`go run . -check -calls=3`) | 主动模式 | `[A, B, C]` 中工具 `A` 执行中 | `A`、`B`、`C` 各执行 1 次；收到 1 个合并 `tool.response` 事件；全部结果先于 `Q2` 进入 M2。 |
| 接受后串行逐条批次 | [tool_batch](tool_batch/README.md) (`go run . -check -calls=3 -per-call`) | 主动模式 | `[A, B, C]` 中工具 `A` 执行中 | `A`、`B`、`C` 各执行 1 次；收到 3 个逐条 `tool.response` 事件；全部结果先于 `Q2` 进入 M2。 |
| 接受后并行合并批次 | [tool_batch](tool_batch/README.md) (`go run . -check -calls=3 -parallel`) | 主动模式 | `[A, B, C]` 中工具 `A` 执行中 | 并行执行；收到 1 个合并 `tool.response` 事件；全部结果先于 `Q2` 进入 M2。 |
| 接受后并行逐条批次 | [tool_batch](tool_batch/README.md) (`go run . -check -calls=3 -parallel -per-call`) | 主动模式 | `[A, B, C]` 中工具 `A` 执行中 | 并行执行；收到 3 个逐条 `tool.response` 事件；全部结果先于 `Q2` 进入 M2。 |
| 多条插话 FIFO 顺序 | [multi_input](multi_input/README.md) (`go run . -check -calls=1`) | 主动模式 | 工具 `A` 执行中 | `Q2`、`Q3`、`Q4` 在工具批次完成后按入队顺序各消费一次。 |
| 消费前撤回队列 | [multi_input](multi_input/README.md) (`go run . -check -calls=1 -withdraw`) | 主动模式 | 工具 `A` 执行中 | `CancelQueuedUserMessages` 清空未消费消息后再入队 `Q2..Q4`，被撤回消息不进入 M2。 |
| 插话后再显式取消 Run | [cancel](cancel/README.md) (`go run . -check`) | 主动模式 | 首段文本触发 `Q2`；M2 发送后触发 `Cancel` | M1 被 `Q2` 中断，M2 收到显式取消（HTTP 观察到 `context.Canceled`），不再发起 M3，仅 1 次 `runner.completion`。 |
| 终端交互式对话 | [chat](chat/README.md) (`go run . -timeout=30m`) | 主动模式 | 终端实时输入 | 读写并发，支持流式插话、工具期插话、`/cancel`、`/quit`，遇到 `ErrRunNotFound` 时先暂存并等旧事件通道关闭后再启动同一 Session 的新 Run。 |

## 真实模型 Smoke 测试脚本

在仓库根目录执行 16 项真实模型端到端验证（通过 `--env-file` 指定本地环境变量文件，切勿将凭据提交到仓库）：

```bash
bash examples/steer/smoke.sh --env-file /path/to/provider.sh --repeat 3 --timeout 120s
```

- 脚本仅在子 shell 中加载 `--env-file`，通过 `-model` 显式使用其中的 `MODEL_NAME`（为空时回退 `OPENAI_MODEL`），统一编译一次各自动化示例后按轮次运行全部 16 项配置。
- 输出日志与 `summary.json` 保存在临时目录（或 `--output-dir`），日志中的 `OPENAI_API_KEY` 与 `OPENAI_BASE_URL` 会自动脱敏。
- 未命中目标阶段、模型未按要求发起工具批次、供应商报错或结果不符合预期时，脚本会报告失败。
- 离线单元测试（不访问外部模型）：
  ```bash
  (cd examples && go test -race ./steer/...)
  ```

## 排队模式 vs 主动模式 A/B 性能对比脚本

在仓库根目录执行 7 类场景的交替 A/B 延迟与浪费开销对比（覆盖 `stream_long`、`before_nonstream`、`before_stream`、`preflight_rebuild`、`tool_before_admission`、`tool_after_admission`、`no_steer_baseline`）：

```bash
bash examples/steer/benchmark.sh --env-file /path/to/provider.sh --rounds 3 --warmup 1 --timeout 120s
```

- 脚本先做预热，随后在奇偶轮调换排队/主动运行顺序以抵消服务波动，固定 `temperature=0`，对日志中的凭据自动脱敏，并在输出目录生成 Markdown 汇总表（`report.md`）和 JSON 结果（`results.json`）。
- 可通过 `--scenarios stream_long,preflight_rebuild` 指定子集运行。
- 实测参考数据及本地确定性框架微基准见[插话指南第 11 节](../../docs/mkdocs/zh/steering.md#steering-performance)。
