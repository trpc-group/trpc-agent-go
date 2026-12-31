# PR #2901 方案说明 · Responses API 的音频输入与视频理解

> **一句话总结**　同一个 Agent 可以听用户或工具提供的录音，也可以查看参考视频、检查工具生成的成片，再决定是否修改下一版。

[PR #2901](https://github.com/trpc-group/trpc-agent-go/pull/2901) · [关联需求 #2443](https://github.com/trpc-group/trpc-agent-go/issues/2443) · [可运行示例](../../examples/openairesponses/README.md#audio-and-video)

## 一、为什么要支持工具返回的视频？

> “照这段参考视频的节奏剪一版。门关上的那一刻要能听到关门声，没对上就再改一版。”

Agent 要看两段视频。**参考片**随用户的问题一起到达，**成片**要等生成工具执行后才有。

此前，Responses 适配器会在构建请求时拒绝音视频。即使工具返回了“生成成功，素材编号 v1”，模型也只知道任务完成了。它还需要看到门在什么时候关上，听到声音在什么时候响起，才能判断这一版是否合格。

## 二、模型怎样看到画面、听到声音？

[录音](https://developers.openai.com/api/docs/guides/audio-understanding)可以直接随消息发送。[视频](https://developers.openai.com/api/docs/guides/tools-video-understanding)分两步传给模型。应用先提供**视频引用**，也就是一个标明从哪里读取素材的编号。模型再通过 Responses 内置的 `video_read` 工具，自己决定看哪一段、看多细、是否需要声音。

例如，模型粗看后发现关门动作在第 13 秒附近，就可以要求读取第 12 到 14 秒的画面和音轨。按每秒 4 帧计算，这次会取到 8 张带时间戳的画面和两秒音频。若仍看不清关门的瞬间，模型还可以缩短时间范围，提高帧率再看一次。

**谁负责从原片中取出这两秒？** Responses 提供两种模式。

| 模式 | 原片在哪里 | 谁读取片段 | 适用场景 |
| --- | --- | --- | --- |
| Client（客户端读取） | 业务素材库 | 业务应用根据素材编号读取，再把模型请求的画面和音轨发给 OpenAI | 生成、检查、修改成片 |
| Server（托管读取） | 业务已上传到 OpenAI Files | OpenAI 在一次响应内完成读取和分析 | 单独分析已上传的视频 |

这里的“客户端”指调用 OpenAI API 的业务程序，可以运行在业务服务器上。上面的剪辑任务选择 **Client**，因为检查后模型可能还要调用生成工具，而托管读取不能与需要客户端执行的函数同时声明。

## 三、业务怎样提供素材？

Client 模式下，业务提供一个[视频读取器](../../model/openai/sdkv3/responses/video/reader.go)（`reader`），再把参考片的编号 `ref` 随用户消息交给 Agent。

```go
llm := responses.New("gpt-6.3-astra", responses.WithClientVideoRead(reader))
msg := model.NewUserMessage("照参考片的节奏剪一版，检查关门声和画面是否同步")
msg.AddVideoAssetID("ref")
```

读取器只需要实现两个方法。

- `Metadata` 返回时长、画面尺寸、帧率和有无音轨。
- `Read` 按模型指定的时间段读取画面或声音，也可以按要求裁剪和缩放画面。

模型可以跳过元数据查询，直接读取片段。读取器每次收到请求都要检查访问权限。

如果只分析已上传到 OpenAI Files 的视频，建议单开一个会话，用 `msg.AddVideoFileID(fileID)` 指定文件。框架会选择 Server 模式，无需业务提供读取器。

**单独的录音更简单。** 用户通过 `msg.AddAudioData(data, "wav")` 提交录音，配音工具可在 `model.ToolResultContent` 中返回音频。两条路径都支持 WAV 和 MP3，工具返回的音频直接留在工具结果里。

## 四、主模型怎样检查刚生成的成片？

这里有两个工具。**生成工具**由业务提供，负责制作成片。**读取工具**是前面介绍的 `video_read`，供模型检查成片。两者通过同一个素材编号 `v1` 关联。

生成工具要显式返回视频类型。只在文字或 JSON 里写出 `v1`，框架不会把它当作视频引用。

```go
return model.ToolResultContent{
    {Type: model.ContentTypeVideo, Video: &model.Video{AssetID: "v1"}},
}, nil
```

这里有一处[协议限制](https://developers.openai.com/api/reference/resources/responses/methods/create)。普通函数结果可以直接带音频，却不能带视频引用。适配器在**下一次请求**里同时发送两项内容。

1. **工具结果**保留原调用 ID，并标明生成了 `v1`，让模型知道这段视频来自哪次调用。
2. **一条用户消息**只携带视频引用（`input_video_reference`），让模型可以请求读取 `v1`。工具返回的文字仍留在工具结果里。

这条额外消息只出现在发给 OpenAI 的请求里。会话只在原工具结果里记录成片编号，不会多记一次用户发言。主模型可以直接检查成片，无需另一个 Agent 转述。

```mermaid
sequenceDiagram
    participant M as 主模型
    participant A as Agent 框架
    participant G as 生成工具
    participant R as 视频读取器
    M->>A: 按参考片的节奏生成第一版
    A->>G: 执行生成任务
    G-->>A: 成片 v1 已就绪
    A-->>M: 工具结果和视频引用 v1
    M->>A: 查看 v1 第 12 到 14 秒
    A->>R: 请求这两秒的画面和声音
    R-->>A: 8 帧画面和两秒音频
    A-->>M: 交回画面、时间戳和音频
    M->>A: 声音晚了，调整后生成第二版
```

业务只需调用一次 `Runner.Run`，背后可能有多次模型请求。每当模型要求读取视频，框架就调用读取器，把结果交回同一模型。这里复用了 Tool Search 已有的[客户端执行流程](../../model/openai/sdkv3/responses/client_actions.go)，两者共用同一套调用次数限制和中断恢复机制。

## 五、过几轮还能回看第一版吗？

> “第二版先放一放。帮我听听第一版开头有没有人说话。”

之前只听过关门前后的两秒。即使对话摘要记得“第一版关门声晚了”，也回答不了这个新问题。

如果历史消息里还保留着 `v1` 的视频引用，模型就能请求重新读取片头。读取时仍需确认素材可用、用户有权访问。

原消息移出历史后，框架可以从摘要补回引用。业务需要启用摘要注入（`llmagent.WithAddSessionSummary(true)`，默认关闭），且本次请求选中的摘要要包含 `v1` 的视频引用。摘要只保存视频编号，不保存画面和音轨。

如果本次请求里没有 `v1` 的引用，再次查看就需要重新提供引用。用户仍可继续聊别的话题，框架会在新请求中跳过失去来源的旧读取记录，保留已有的文字回答。

如果读取中途失败，业务可以选择恢复原任务。直接提交新问题时，框架不会自动重试上次失败的读取。详见[摘要如何保留引用](../mkdocs/zh/session/summary.md#视频引用)和[中断恢复规则](../../model/openai/sdkv3/responses/README.md#completion-and-replay)。

## 六、业界方案与设计取舍

| 参考 | 值得借鉴的做法 | 本 PR 的选择 |
| --- | --- | --- |
| [OpenAI Python 示例](https://github.com/openai/openai-python/blob/253c13aa809269857f2f6f9164fe005b1d9b43a8/examples/responses/client_side_video_understanding/__init__.py#L21-L101)与 [OpenWork](https://github.com/different-ai/openwork/blob/361212689f7ccbab8be1ae568625449b358ae2c0/apps/server/src/media-responses.ts#L204-L268) | 应用核对素材编号，在本地读取模型点名要看的片段。 | 框架负责多次请求和结果匹配，业务负责素材权限和解码。FFmpeg 只用于示例。 |
| [Codex 视频交互](https://help.openai.com/en/articles/20001708-analyze-uploaded-videos-with-video-understanding) | 用户可以先问概况，再追问某个瞬间。 | 模型可按问题调整时间段和帧率，框架不预设固定的抽帧策略。 |
| [OpenCode 回放测试](https://github.com/anomalyco/opencode/blob/03db849e54f6bb5b9e480deca177d9a47b519650/packages/ai/test/provider/openai-responses-video.recorded.test.ts#L23-L53)与 [Cherry Studio 历史处理](https://github.com/CherryHQ/cherry-studio/blob/d6ce1d847d5ebcde1a915d7a2980c226aba4fdc6/src/main/ai/runtime/aiSdk/params/features/openaiVideo.ts#L66-L171) | 追问时复用之前读取的内容，裁剪历史后检查对应的视频引用是否还在。 | 完整的读取结果可以复用。新问题跳过失去来源的旧记录，正在执行的读取若缺少来源则明确报错。 |

## 七、接入和升级要注意什么？

- **给每版成片一个独立编号。** 同一请求中的视频引用不能重复，也不能混用 Client 和 Server。追问时，如果第一版仍在上下文里，直接说“第一版”即可。
- **给检查成片留出调用次数。** 如果 Agent 达到调用上限后还要给出最终回答，模型只能根据已取得的内容作答。Responses 适配器会保留工具声明并用 `tool_choice: "none"` 禁止新调用。启用收尾的非视频任务也需要网关支持这一参数。
- **按媒体数据管理会话。** 虽然摘要只保留视频编号，历史读取结果仍可能包含画面和声音。业务需要控制会话访问权限和保存期限。更多限制见[接入说明](../../model/openai/sdkv3/responses/README.md#video-input)。
- **升级时检查结构体初始化。** 沿用 OpenAI Go SDK v3。`model.Video` 和 `session.Summary` 增加了字段，按位置初始化的代码需要改用具名字段。自定义会话存储应保留摘要里的 `video_refs`。

## 八、验证与主要改动

开发期间用 OpenAI Responses API 和 `gpt-6.3-astra` 验证了用户和工具提供的音频、Client 视频以及 Server 文件。以下两次实测展示了模型如何选择读取方式。

- **比较两版成片时**，测试工具依次提供两段预制样片。主模型分别取得每版视频、查询元数据、读取片段，在第 7 次请求中给出比较结果。这是一次实测的调用次数，实际次数取决于模型的读取决策。
- **读取一段 22.92 秒的视频时**，模型最初要求以每秒 2 帧查看全片，超过[示例读取器](../../examples/openairesponses/media/clip.go)每次 32 帧的上限。收到提示后，模型自行分两段取得 24 帧和 22 帧及对应音频，又以每秒 6 帧复看了其中两秒。

| 改动位置 | 评审时可以核对的行为 |
| --- | --- |
| [消息结构](../../model/request.go)和 [Responses 适配器](../../model/openai/sdkv3/responses/video_input.go) | 用户如何提供素材，工具返回的成片如何交给主模型。 |
| [会话摘要](../../session/internal/summary/video.go)和[历史处理](../../internal/flow/processor/content_video.go) | 摘要怎样保留视频编号，原始消息移出上下文后怎样继续对话。 |
| [音视频集成测试](../../test/openairesponses/media_integration_test.go)和[跨轮测试](../../test/openairesponses/video_history_test.go) | 用模拟服务验证流式与非流式请求、读取失败后的恢复，以及重开会话后的追问。 |
