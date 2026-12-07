# examples 发版前功能冒烟测试（99 场景 / 102 入口）

从仓库的 `test/examplesmoke/` 目录运行。本套件沿用上一级的 `test/go.mod`，以 `go build -mod=readonly` 编译并运行真实示例程序（覆盖 11 个独立 `go.mod` 子模块），并在隔离临时目录运行；多进程示例（A2A / AG-UI / OpenAI Server / OpenAPI Mock / tRPC-Agent / ACP）由单条子测试负责启动、探活、验证与回收。

**透明记录型双上游代理（`recordingProxy`）**：所有涉及大模型的 Live 场景（共 75 个，无假模型用例）全部通过内置透明代理访问真实 Chat / Embedding 上游：
- 自动路由 `/embeddings` 到 Embedding 网关并按需重写请求体 `model` 字段，其余 `/chat/completions`、`/responses` 转发到 Chat 网关；
- 真实 API Key 仅驻留在代理进程内存中，不透传进子进程环境；
- 全量记录请求体（`messages`、`tools`、`response_format`、`model`）与响应体（支持非流式 JSON 与流式 SSE 实时转发及重组 `content`/`tool_calls`），直接用于防假绿断言（校验真实工具往返、请求改写、护栏拦截前后主模型请求计数、异步记忆提取同步等）。

## 运行

```bash
# 1. 默认运行：清单检查 + 反例/代理单测 + 全部 23 个纯离线示例场景（示例本身不调模型）
go test -count=1 -v .

# 2. 运行全部纯离线 + 真大模型/Embedding/多进程协议场景（91 场景，跳过 8 个外置 DB；加 -smoke-trace 可在 PASS 时也输出代理录制摘要）
go test -count=1 -v -timeout=35m . -smoke-live -smoke-trace \
  -smoke-env=/data/workspace/.quickeval.env -smoke-model=glm-5.0-w4afp8

# 3. 按能力域分组运行（可选组：graph|tool|plugin|control|session|memory|evaluation|knowledge|multiagent|model|safety|skill|protocol|artifact|core|deps）
go test -count=1 -v -timeout=10m . -smoke-live -smoke-group=protocol \
  -smoke-env=/data/workspace/.quickeval.env -smoke-model=glm-5.0-w4afp8

# 4. 包含外置 DB / 向量库场景（共 99 场景；需先启动 docker/examples-deps/start.sh 并 source env.sh）
go test -count=1 -v -timeout=40m . -smoke-live -smoke-deps \
  -smoke-env=/data/workspace/.quickeval.env -smoke-model=glm-5.0-w4afp8

# 5. 离线反例与记录代理单测（验证断言能拒绝假绿、代理能正确路由和重组 SSE/tool_calls）
go test -count=1 -v -run '^Test(ExampleEvidence|ProxyEvidenceAssertions|RecordingProxy)$' .

# 6. 枚举全仓所有 Go 入口及其接入状态（只读源码）
go test -count=1 -v -run '^TestCatalog$' . -smoke-inventory
```

## 场景分层概览（共 99 场景，覆盖 102 个独立入口）

| 分层 | 数量 | 触发方式 | 覆盖范围 |
|---|---:|---|---|
| **纯离线（示例本身不调模型）** | **23** | 默认 `go test .` | `graph/{join_edge,visualization,checkpoint,dag_engine,nodecache,static_interrupt,time_travel_edit_state,stream_mode,multiends,agent_state_handoff,execution_trace,call_options_generation_config}`、`toolresultformat`、`plugin/{toolloopwarning,errormessage,identity}`、`managedrunner`、`taskrun`、`session/externalization`、`skillloadmode`、`skilltoolprofile`、`knowledge/chunking/cmd`、`a2aagent/error_handling` |
| **真大模型 Live（经透明记录代理）** | **68** | `-smoke-live` | 核心 Runner/Responses/StructuredOutput/Failover、工具重试/过滤/策略/中断/ID/Pipe、插件 MessageMerger/Callbacks、控制流 Todo/TodoEnforcer/Steer/LateContext/OutputKey/Placeholder/TimeAware/Rewriter/Goal/HITL/CustomAgent/RunWithMessages/ReAct/RalphLoop、多代理 Transfer/Team/Swarm/AgentTool/DynamicAgentTool/Chain/Parallel/Cycle/DynamicWorkflow、Session/Summary/Compaction/Memory(Simple+Auto)/Artifact、Skill(Run/Isolation/WorkspaceIO)、安全护栏(Approval/PromptInjection/UnsafeIntent)、知识库(BatchEmbedding/FileSource/AgenticFilter)、Evaluation(6 场景)、协议往返(A2A/AG-UI/OpenAI Server/OpenAPI/tRPC-Agent/ACP/MCP STDIO/MCP Broker) |
| **外置 DB / 向量库集成** | **8** | `-smoke-live -smoke-deps` | `evaluation/mysql`、`session/simple(mysql)`、`session/simple(redis)`、`memory/simple(redis)`、`knowledge/vectorstores/{chroma,elasticsearch,clickhouse}`、`knowledge/sources/file-source(pgvector)` |

## 职责边界

- **本套件负责**：零侵入编译并运行真实官方示例，结合透明记录代理、磁盘产物与跨进程外部存储校验，守住发版前“示例接线正确、真模型/协议/存储端到端跑通、核心功能不退化”。
- **不在本套件职责内**：微秒级实时流式吐字时序（如 `graph/stream_mode` 增量打印时机）、框架内核深层并发竞态/压缩语义/多租户隔离，分别由各包单元测试与 `test/evals/` 负责覆盖。

## 已发现的官方示例历史问题记录

以下记录均为**未修改的官方示例**本身存在的真实问题（本套件不改 `examples/`，留待独立 PR 修复）：

1. **`examples/graph/checkpoint/main.go`（对应场景 `graph_checkpoint`，未修复原示例下必红）**
   - **根因**：`runDemo()`（第 `1173` 行）与 `branchCheckpoint()`（第 `768` 行）构造 `graph.NewCheckpointConfig(demoLineage)` 时漏传当前 `Namespace`（`checkpoint-demo`），导致 `GetTuple` 返回空；示例 README 约定从 step 1 的 checkpoint 分叉，随后从新分支恢复到完成。
   - **现象**：示例打印 `No checkpoint found for branching` 跳过分支恢复，随后仍打印 `✅ Demo completed successfully!`；冒烟测试 `graph_checkpoint` 已将其有效拦截为 FAIL。
2. **`examples/context_compaction_recovery/main.go`（对应场景 `compaction_recovery`，未修复原示例下必红）**
   - **根因**：第 `477` 行（`verifyCapturedRequests`）及第 `420` 行（`verifyOriginalToolResult`）仍硬编码匹配旧占位符 `"Historical tool result omitted to save context"`，而框架已改为 `"[elided] Previous tool call ..."`。
   - **现象**：原示例直接以 `exit status 1` 失败退出；冒烟测试 `compaction_recovery` 将其有效拦截为 FAIL。
3. **`examples/workspace_io/main.go`（对应场景 `workspace_io`，未修复原示例下存在竞态与吞错）**
   - **根因**：`drainEvents`（第 `239` 行）在收到 `ev.Done` 时提前 `return`，未等通道关闭及 `AfterAgent` 回调把技能文件镜像落盘；同时只 `log.Printf` 打印 `ev.Error` 而未向 `main()` 返回错误码。
   - **现象**：可能出现 `skills_store` 落盘未完成即打印目录或报错后仍 `exit 0`；冒烟测试 `workspace_io` 通过代理校验 HTTP 2xx 并直接逐字节读取两个 `SKILL.md` 进行拦截。
4. **`examples/memory/simple/main.go`（对应场景 `memory_simple`）**
   - **根因**：`setup()` 与 `startNewSession()` 均用 `time.Now().Unix()` 拼接 `sessionID`，同秒内执行 `/new` 会与旧会话 ID 碰撞；且 `processResponse()` 在工具调用后未重置 `assistantStarted`，导致最终助手回答丢失 `🤖 Assistant: ` 前缀。
5. **`examples/session/appendevent/main.go`（对应场景 `session_append_event`）**
   - **根因**：第 `282` 行 `appendAssistantMessage` 传入字面量 author `"assistant"` 而非 agent 名 `chat-assistant`，导致通过 `/append-assistant` 写入的事实在下一轮推理中对模型不可见（`/append` 写入 user 消息正常）。
