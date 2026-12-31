# PR #2911 方案说明 · Responses 工具参数的流式预览

> **一句话总结**　模型还在生成参数时，界面就可以逐段显示。框架仍然只根据最终确认的调用执行工具和记录历史。

[PR #2911](https://github.com/trpc-group/trpc-agent-go/pull/2911) · [关联需求 #2443](https://github.com/trpc-group/trpc-agent-go/issues/2443) · [接入示例](../../model/openai/sdkv3/responses/README.md#previewing-function-arguments)

## 一、背景与需求

此前，使用 Chat Completions 适配器的应用可以逐段展示工具调用参数。迁移至 Responses API 后，原有的 Responses 适配器只在整轮响应完成时交付完整调用，未将模型服务返回的参数片段转发给应用。

例如，批量查询发票时，模型可能需要生成一段较长的查询语句。业务希望通过 AG-UI 实时展示生成过程，同时保持原有的工具执行和会话记录行为。

## 二、业务怎样开启预览？

在 [Responses 模型](../../model/openai/sdkv3/responses/options.go)上开启参数预览，并让 Agent 使用流式输出。这里的 `tools` 是业务原本就注册的工具。

```go
llm := responses.New("gpt-5", responses.WithShowToolCallDelta(true))
a := llmagent.New("billing",
    llmagent.WithModel(llm),
    llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
    llmagent.WithTools(tools),
)
```

- **直接消费 Runner 事件**时，在含有工具预览的增量事件中遍历 `Choices[0].Delta.ToolCalls`，按 `ToolCall.ID` 分组，依次追加每个片段的 `Function.Arguments`。
- **通过 AG-UI 展示**时，还要在[服务端](../../server/agui/options.go)开启 `agui.WithToolCallDeltaStreamingEnabled(true)`。前端沿用 `TOOL_CALL_ARGS` 事件。

模型侧开关默认关闭。已有应用无需修改，非流式请求仍然直接返回完整调用。

## 三、参数齐了就能执行吗？

即使页面已经拼出了合法的 JSON，模型仍可能没有完成这次调用。以发票查询为例，服务端可能依次发出以下事件。

| Responses 事件 | 这一步提供了什么 | 框架怎样处理 |
| --- | --- | --- |
| `response.output_item.added` | 工具名和调用编号 `call_b` | 记住后续片段属于哪次调用 |
| `response.function_call_arguments.delta` | 先发 `{`，再发 `"id":` | 每次只转发新增的片段，允许 JSON 暂时不完整 |
| `response.output_item.done` | 完整参数 `{"id":"42"}` | 结束这次预览，保留完成项 |
| `response.completed` | 本轮响应成功结束 | 按原有规则构建最终消息，交给工具执行流程 |

**预览只供展示。** 即使收到 `response.function_call_arguments.done`，适配器也不会据此启动工具。若整轮以 `response.incomplete` 或错误结束，已展示的片段不会变成一次待执行的调用。

## 四、预览了两次查询，为什么只执行一次？

[集成测试](../../test/openairesponses/tool_call_delta_test.go)模拟了两个工具。客户系统和账单系统的查询都叫 `lookup`，前者的调用编号是 `call_a`，后者是 `call_b`。模型先后开始生成两组参数，最后只完成了账单查询。

```mermaid
sequenceDiagram
    participant M as 模型服务
    participant A as Agent 框架
    participant U as AG-UI 界面
    participant T as 账单工具
    M->>A: 开始生成 A 和 B
    M->>A: 依次发送 A 和 B 的参数片段
    A-->>U: 分别显示 A 和 B 的参数
    Note over A,U: 此时没有工具执行
    M->>A: 只有 B 返回完整调用
    M->>A: 本轮响应完成
    par 更新界面
        A-->>U: 给 B 补齐参数
    and 执行已确认的调用
        A->>T: 查询 42 号发票
        T-->>A: 返回查询结果
    end
    A->>M: 只回传 B 的调用和结果
```

预览列表中 B 排第二，最终列表中 B 却排第一。按位置查找，B 缺少的 `"42"}` 就可能被拼到 A 上。因此 [AG-UI 翻译器](../../server/agui/translator/toolcall_delta.go)在同一条消息、同一个候选回答内，优先按调用编号匹配。只有已显示的内容是最终参数的前缀时，才补发缺少的后缀。

如果 B 预览时要查 99 号发票，最终改查 42 号，AG-UI 无法替换已经发出的 99。模型放弃的 A 也可能直到运行结束才收到 `TOOL_CALL_END`。这个事件只表示参数流结束。直接根据 AG-UI 事件执行外部工具时，请保持服务端的 `agui.WithToolCallDeltaStreamingEnabled(false)` 默认设置，等完整调用到达后再接收参数。

收到最终消息后，[trpcagent 的消息收集器](../../server/trpcagent/messages.go)以其中的工具调用列表为准。即使列表为空，也不会把之前的预览补回去。自行接收事件的应用也应以最终消息的 `Message.ToolCalls` 为准。

如果运行失败且 Runner 没有发出对应的完整消息，`/runs` 返回的 `messages` 中可能仍有未完成的工具调用预览。业务应先检查运行状态 `status`，不能仅凭 `messages` 判断哪些调用已完成。

## 五、为什么有时只看到最终调用？

预览依赖 `response.output_item.added` 事件中的工具名 `name` 和调用编号 `call_id`。如果无法确定参数片段属于哪次调用，适配器会跳过该片段。后续完整调用仍按原有规则处理。详见[参数预览的匹配规则](../../model/openai/sdkv3/responses/README.md#previewing-function-arguments)。

## 六、业界方案与设计取舍

| 参考 | 提供的能力 | 本 PR 的选择 |
| --- | --- | --- |
| [OpenAI Responses](https://developers.openai.com/api/docs/guides/function-calling) | 分段发送函数参数，并单独报告输出项完成 | 片段用于展示，完成项用于最终消息 |
| [OpenAI Python SDK](https://github.com/openai/openai-python/blob/3b72e6a13e23e746405fd3fe0b30746cda2c5532/src/openai/lib/streaming/responses/_responses.py#L370-L386) | 在同一个事件里提供新增片段 `delta` 和已累计内容 `snapshot` | 只转发新增片段，让现有前端继续按增量拼接，避免重复显示 |
| [AG-UI 事件协议](https://docs.ag-ui.com/concepts/events) | 按调用编号发送参数片段 | 复用现有事件，前端无需解析 OpenAI 事件 |
| 框架的 [Chat Completions](../../model/openai/options.go) 和 [Anthropic](../../model/anthropic/options.go) 适配器 | 都提供 `WithShowToolCallDelta` | 沿用同名选项和 `Delta.ToolCalls`，无需给 LLMAgent 增加开关 |

## 七、怎样验证预览确实早于执行？

[Runner 与 AG-UI 集成测试](../../test/openairesponses/tool_call_delta_test.go)让模拟服务暂停发送最终结果。等界面收到 B 的前两个片段，测试先确认工具执行次数为零，再允许服务端继续。最终只有 B 执行一次，下一次请求里也只有 B 的调用和结果。

[适配器测试](../../model/openai/sdkv3/responses/stream_tool_delta_test.go)覆盖编号迟到、冲突和无法匹配的片段。[消息收集测试](../../server/trpcagent/messages_test.go)检查完整消息如何替换预览。

## 八、真实接口的片段能拼回完整参数吗？

开发期间，使用[初版实现](https://github.com/trpc-group/trpc-agent-go/commit/7205e5ec383ae53c4742497b7b3f36195b96c421)通过三条 Responses 兼容线路分别发起单工具和双工具请求。6 次请求共收到 9 次工具调用、36 个参数片段，按调用编号拼接后都与完成项一致。

这批样本没有遇到编号缺失。后续对编号迟到、冲突和调用顺序变化的处理由本地回归测试验证。
