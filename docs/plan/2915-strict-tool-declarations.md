# PR #2915 方案说明 · 按工具开启严格参数生成

> **一句话总结**　同一个 Agent 可以只对发票查询开启 Strict，让模型按指定的 Schema 生成参数，其余工具保持原有行为。

[PR #2915](https://github.com/trpc-group/trpc-agent-go/pull/2915) · [接入示例](../mkdocs/zh/tool.md#按工具开启严格参数生成) · [工具声明](../../tool/tool.go)

## 一、背景与需求

OpenAI 和 Anthropic 均支持通过 Strict 模式约束模型生成的工具参数。此前，框架缺少按工具配置 Strict 的统一入口。

同一个 Agent 可能同时使用业务自定义工具、MCP 工具和 OpenAPI 工具。统一开启 Strict 时，只要有一个工具的输入约束（JSON Schema）不符合目标端点的要求，整次请求就可能被拒绝。因此，业务需要按工具开启 Strict，并自行维护对应的 Schema。

## 二、怎样只对发票查询开启 Strict？

假设工具集 `billingTools` 中已有 `lookup_invoice`。注册时，用 [`tool/declaration`](../../tool/declaration/declaration.go) 选中这个工具，同时指定 Schema 和 Strict 设置。

```go
billing := declaration.ToolSet(billingTools, func(d *tool.Declaration) {
    if d.Name != "lookup_invoice" {
        return
    }
    strict := true
    d.Strict = &strict
    d.InputSchema = &tool.Schema{
        Type: "object",
        Properties: map[string]*tool.Schema{
            "invoice_id": {Type: "string"},
        },
        Required:             []string{"invoice_id"},
        AdditionalProperties: false,
    }
})
```

注册 Agent 时传入 `llmagent.WithToolSets([]tool.ToolSet{billing})` 即可。若原工具的 Schema 已符合要求，回调里只需设置 `Strict`。

单个已有工具可用 `declaration.Tool`。自己实现工具时，可以直接在 `Declaration()` 返回的声明中设置 `Strict`。三种方式最终都把选择写在同一个工具声明上。

## 三、模型服务实际收到了什么？

在 Responses 请求中，`strict` 与 `parameters` 是同一级字段。下面以单独注册、没有工具集前缀的 `lookup_invoice` 为例，只展示 `tools` 数组中的这一项。

```json
{
  "type": "function",
  "name": "lookup_invoice",
  "strict": true,
  "parameters": {
    "type": "object",
    "properties": {
      "invoice_id": {"type": "string"}
    },
    "required": ["invoice_id"],
    "additionalProperties": false
  }
}
```

[Chat Completions](../../model/openai/openai.go) 把这两个字段放在 `function` 对象内。[Anthropic](../../model/anthropic/anthropic.go) 用 `input_schema` 描述参数。业务只需要维护一份声明，具体请求格式由各适配器处理。

## 四、为什么 Strict 用 `*bool`？

[Responses 适配器](../../model/openai/sdkv3/responses/mapping.go)原来就为函数工具显式发送 `false`，另外两个适配器默认省略该字段。要保留各自的默认行为，同时允许业务明确要求关闭，需要区分三种取值。

| `Declaration.Strict` | Responses | Chat Completions | Anthropic |
| --- | --- | --- | --- |
| 未设置（`nil`） | `false` | 省略 | 省略 |
| 指向 `true` | `true` | `true` | `true` |
| 指向 `false` | `false` | `false` | `false` |

这里的区别会影响真实请求。按 [OpenAI 的说明](https://developers.openai.com/api/docs/guides/function-calling#strict-mode)，Responses 在省略 `strict` 时会尝试将 Schema 规范化为严格模式。沿用显式 `false` 可以让未配置的旧工具保持原来的行为。

## 五、工具在运行时才被发现，设置还有效吗？

假设账单系统今天新增了一个工具。下次读取工具集时，[`declaration.ToolSet`](../../tool/declaration/declaration.go) 会包装当时的成员。读取声明时，回调看到的是添加工具集前缀之前的名称，因此示例仍然只选中 `lookup_invoice`。

如果业务还启用了客户端 Tool Search，并把发票查询设为延迟加载，模型会在搜索后看到完整的函数声明。

```mermaid
sequenceDiagram
    participant S as 账单工具集
    participant A as Agent 框架
    participant M as 模型服务
    A->>S: 获取当前成员
    S-->>A: 返回发票查询等工具
    Note over A: 修改声明副本
    A->>M: 声明客户端工具搜索
    M->>A: 请求查找发票查询工具
    Note over A: 选中发票查询工具
    A->>M: 返回含 Strict 的声明
    M->>A: 使用发票编号 42 调用函数
    A->>S: 交给原工具执行
```

普通函数和服务端 Tool Search 的延迟工具随初始请求声明。客户端 Tool Search 则在 [`tool_search_output`](../../model/openai/sdkv3/responses/tool_search.go) 中交付搜到的工具。两条路径复用同一套 Strict 取值规则。

编辑回调只改声明副本，框架会忽略对 `Name` 的修改，仍然调用原工具。回调可能并发执行或多次执行，业务应保证同样的输入产生一致的结果。

## 六、为什么框架没有自动转换 Schema？

| 参考 | 已有做法 | 对本 PR 的启发 |
| --- | --- | --- |
| [OpenAI Python SDK](https://github.com/openai/openai-python/blob/3b72e6a13e23e746405fd3fe0b30746cda2c5532/src/openai/lib/_tools.py#L42-L61) | `pydantic_function_tool` 根据 Pydantic 模型生成严格 Schema，并开启 Strict | 已掌握参数类型的工具构造器可以配套生成 Schema |
| [Codex 的 MCP 工具转换](https://github.com/openai/codex/blob/cfbdbdcc4a6308425c91e70d30fca332f1bdd530/codex-rs/tools/src/responses_api.rs#L120-L178) | 这条转换路径显式设置 `strict: false` | 外部工具的输入约定各不相同，保留原有默认更稳妥 |
| [Anthropic Strict Tool Use](https://platform.claude.com/docs/en/agents-and-tools/tool-use/strict-tool-use) | 在单个工具定义中声明 `strict` | 将配置放在工具声明上，可以跨适配器复用 |

例如，某个工具省略 `currency` 时使用账户默认币种，传入 `null` 时却会报错。OpenAI 严格模式要求对象关闭额外属性，并将所有已声明属性列为必填。把可选字段统一改成“必填但可为 null”就可能改变原工具的语义。

框架负责传递配置。业务负责提供符合目标端点要求、原工具也能处理的 Schema。端点负责约束参数生成。本地工具仍需按原有逻辑检查权限和业务数据。

## 七、升级时要注意什么？

- **ToolPipe 仍可限制输出大小。** 对符合处理条件的 Strict 工具，[ToolPipe](../../agent/extension/toolpipe/toolpipe.go) 保留输入 Schema，跳过可选的 `result_filter`，超长结果仍受 `WithMaxOutputBytes` 限制。
- **检查按位置初始化的代码。** 给 `tool.Declaration` 新增字段后，旧的四字段位置写法会编译失败，即使从未开启 Strict。使用字段名或空声明的代码不受影响。

```diff
-tool.Declaration{"lookup", "desc", schema, nil}
+tool.Declaration{Name: "lookup", Description: "desc", InputSchema: schema}
```

提交前扫描了仓库中的 Go 代码（含示例和测试），在基线和本分支均未发现按位置初始化的用法。另抽查了 9 个公开下游仓库，55 处初始化均使用字段名。抽样无法覆盖所有调用方。

## 八、开启后有什么实际区别？

在本 PR 的 [`a3b8593ac`](https://github.com/trpc-group/trpc-agent-go/commit/a3b8593acb5176f0c0f7f0471edb403c787a6f7d) 上，使用 OpenAI 官方 API 和 `gpt-6-luna`，两个端点各验证了 7 个用例，共发出 18 次请求。Responses 的推理强度为 `low`，Chat Completions 为 `none`。

| 场景 | Responses | Chat Completions |
| --- | --- | --- |
| 同时注册三个工具，分别开启、关闭和不设置 Strict | 流式和非流式均成功 | 流式和非流式均成功 |
| Schema 缺少 `additionalProperties: false`，开启 Strict | HTTP 400 | HTTP 400 |
| 同一份 Schema，分别关闭和不设置 Strict | 均为 HTTP 200 | 均为 HTTP 200 |
| 要求额外传入 `audit_tag`，开启 Strict | 仅生成发票编号 | 仅生成发票编号 |
| 同样的要求，关闭 Strict | 额外生成了标签 | 仍只生成发票编号 |

四次完整调用中，发票查询每次只执行一次，最终回答都包含工具返回的随机验证码。其余用例只检查请求校验和参数生成，没有执行工具。额外字段对照每种配置只采样一次，关闭 Strict 时模型也可能遵守 Schema。

[Tool Search](../../model/openai/sdkv3/responses/tool_search_test.go)、[ToolPipe](../../agent/extension/toolpipe/toolpipe_test.go) 和 [Anthropic](../../model/anthropic/anthropic_test.go) 的行为由本地测试覆盖。上表只报告 OpenAI 两个端点的实测。
