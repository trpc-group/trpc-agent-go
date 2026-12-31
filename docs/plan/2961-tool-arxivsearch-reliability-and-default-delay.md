# PR #2961 方案说明：修复 `tool/arxivsearch` 上下文取消、并发限流、默认延迟单位与分页请求量

> **一句话总结**：本 PR 将 `context.Context` 全链路透传到 arXiv 检索、限流等待、重试退避与 PDF 下载，通过 `sync.Mutex` + `rateGate` 解决共享 `ToolSet` 的并发限流竞态与取消槽位泄漏，按剩余条数裁剪后续分页的 `max_results`，并合并原 PR `#2962` 将默认请求间隔从误配的 `1ns` 修正为 `1 * time.Second`。

- **关联 PR / Issue**：PR `#2961`（合并原 `#2962`，承接 `#2949`）
- **兼容性**：无公开 API 变更（`Client.Search` 位于 `internal/arxiv`）；`NewToolSet()` 默认请求间隔从误配的 `1ns` 恢复为 `1 * time.Second`（调用方仍可通过 `WithDelaySeconds` 自定义）；`tool/arxivsearch` 对 `knowledge/document/reader/pdf` 的依赖升级至 `v1.13.0`

---

## 一、背景：为什么要改？

在多轮工具调用、并发搜索以及短页补翻场景下，`tool/arxivsearch` 存在四个叠加的可靠性问题：

### 问题 1：`ctx` 在入口被丢弃，取消或超时后仍长时间阻塞

`ToolSet.search(ctx, req)` 收到上层传入的 `ctx` 后，调用 `t.client.Search(req.Search)` 与 `pdfReader.ReadFromURL(result.PdfURL)` 时都没有继续透传：
1. 底层 `fetchPage` 直接调用 `c.httpClient.Get(url)` 与 `time.Sleep(...)`（限流等待和重试退避），在调用方取消或超时后无法及时中止。
2. 重试循环在最后一次失败后仍会执行一次无意义的 `time.Sleep`，且 `defer resp.Body.Close()` 写在 `for` 循环体内，导致重试期间已读完的响应体被推迟到函数返回才关闭。
3. 开启 `read_arxiv_papers` 时，`pdfReader.ReadFromURL` 内部写死了 `context.Background()`，PDF 下载同样无法响应取消。

### 问题 2：共享 `ToolSet` 并发搜索存在数据竞争，且限流无法隔离并发请求

`arxiv.Client` 中的 `lastRequest` 没有任何同步保护：
1. 多个并发工具调用共享同一个 `ToolSet` 时，读写 `c.lastRequest` 会直接触发 Go data race。
2. 并发请求可能同时读到 `nil` 或同一个旧时间戳，绕过 `DelaySeconds` 同时打向 arXiv API；而在 `fetchPage` 中原先只在重试循环外检查一次 `lastRequest`，重试之间也不会受 `DelaySeconds` 约束。

### 问题 3：默认 `DelaySeconds` 写成 `1`（即 `1ns`），默认限流失效

在 `tool/arxivsearch/arxiv_search.go` 中，`defaultArxivConfig` 的 `DelaySeconds` 字段类型为 `time.Duration`，但初始化写成了无类型整数 `1`（即 `1ns`）：
- 因为 `1ns > 0`，它绕过了 `arxiv.NewClient` 中 `if config.DelaySeconds <= 0 { config.DelaySeconds = 3 * time.Second }` 的默认兜底逻辑。
- 结果导致使用 `NewToolSet()` 默认配置时几乎完全没有请求间隔，与 `arxiv_search_test.go` 和 `openclaw/INTEGRATIONS.md` 中 `1s` 的预期不符。

### 问题 4：短页补翻重复请求全量 `pageSize`

`#2949` 修复了短页翻页步长后，当调用方需要 `MaxResults = 4` 且服务端每页只返回 1 条时，后续翻页仍然每次都按最初的 `pageSize = 4` 发起请求（`4 -> 4 -> 4 -> 4`），拿到多余条目后再在本地丢弃，造成多余的传输和 XML 解析开销。

---

## 二、方案设计

本 PR 的改动遵循四条原则：**不破坏公开 API、不在持锁状态下做网络 I/O、保证 `context` 取消错误链一致、确保外部消费者同样生效**。

### 改动 1：全链路透传 `context.Context` 并保持取消错误链一致

#### 怎么做

1. **搜索与重试链路**：`ToolSet.search` 将 `ctx` 透传给 `t.client.Search(ctx, req.Search)`；`Search` 和 `fetchPage` 均对 `nil` context 兜底为 `context.Background()`，并在进入重试循环前优先检查 `ctx.Err()`。
2. **拆分单次请求 `fetchOnce` 并将 `http.NewRequestWithContext` 前置**：在 `waitRateLimit(ctx)` 之前构造带 `ctx` 的 `*http.Request`（非法 URL 会直接快速失败，不会空占限流槽位或无意义重试），`fetchOnce` 负责执行 `httpClient.Do(req)` 并将 `defer resp.Body.Close()` 收敛在单次请求作用域内；重试退避改用可取消的 `sleepContext(ctx, backoff)`，并仅在 `i+1 < c.config.NumRetries` 时退避，消除最后一次失败后的多余 sleep。
3. **统一封装 `contextCauseError(ctx, err)`**：在 `fetchPage` 及后续分页分支中，当 `fetchOnce`/`fetchPage` 返回非 context 错误（例如 `HTTP error: 500` 或传输层错误）而 `ctx` 恰好在此时取消/超时时：
   - 若 `err` 已经包含 `ctx.Err()`，直接返回 `err` 不重复包装；
   - 否则通过 `fmt.Errorf("%w: %w", ctxErr, err)` 同时保留 `ctx.Err()` 与原始错误，保证调用方 `errors.Is(err, context.Canceled)` / `errors.Is(err, context.DeadlineExceeded)` 始终成立。
4. **PDF 下载链路与依赖版本对齐**：新增 `readPDFDocuments` 与局部接口 `contextURLReader`，在下载前检查 `ctx.Err()`，并在 reader 支持时调用 `ReadFromURLWithContext(ctx, pdfURL)`；同时将 `tool/arxivsearch/go.mod` 中 `knowledge/document/reader/pdf` 从不含该方法的旧伪版本（`v0.0.0-20251126064502-c8c2594d2519`）升级到 `v1.13.0`（同步更新 `examples/arxivsearch`、`examples/skill` 和 `openclaw` 的间接依赖）。

#### 错误处理行为一览

| 场景 | 改动前 | 改动后 |
| --- | --- | --- |
| 首页请求或重试退避期间 `ctx` 取消/超时 | 继续阻塞直到 HTTP 超时及全部重试完成 | 立即中止并返回满足 `errors.Is(err, ctx.Err())` 的错误 |
| 后续分页期间 `ctx` 取消/超时 | 静默吞错或继续阻塞，返回残缺结果 | 立即中止并将 `ctx.Err()` 向上传播 |
| 后续分页遇到普通服务端/网络错误（`ctx` 有效） | 返回已获取的部分结果 | 保持不变，继续返回已获取的部分结果 |
| `fetchOnce` 返回非 context 错误且与 `ctx` 取消竞态 | 可能只返回 `HTTP error: 500`，丢失取消语义 | `contextCauseError` 同时包装 `ctx.Err()` 与原始错误 |
| PDF 下载期间 `ctx` 取消/超时 | 阻塞直到整个 PDF 下载完成 | 通过 `ReadFromURLWithContext` 及时中断下载（仓内与外部消费者均生效） |

#### 两个关键取舍

1. **为什么通过局部接口 `contextURLReader` 断言，而不是直接断言 `*pdf.Reader`？**
   `pdf.New()` 的返回类型是 `reader.Reader` 抽象接口。使用最小接口断言既避免与具体实现类型强耦合、方便单测注入 stub 覆盖回退路径，又通过升级 `go.mod` 至 `v1.13.0` 确保外部消费者默认命中有 `context` 能力的路径。
2. **为什么不顺带修改 `reader.Reader` 公共接口？**
   修改根模块的 `reader.Reader` 接口会影响所有自定义 reader 实现，属于破坏性变更；当前做法零公共 API 破坏。

---

### 改动 2：基于 `rateGate` 的并发安全限流，杜绝取消导致的槽位泄漏

#### 怎么做

1. 在 `Client` 中使用 `mu sync.Mutex` 保护 `lastRequest`、`nextRequest` 以及懒初始化的容量为 1 的通道 `rateGate chan struct{}`（保证直接构造的 `&Client{}` 也能安全工作）。
2. `waitRateLimit(ctx)` 执行流程：
   - 入口先检查 `ctx.Err()`，已取消则直接返回。
   - 通过 `select { case gate <- struct{}{}: ... case <-ctx.Done(): return ctx.Err() }` 获取串行等待权，并用 `defer func() { <-gate }()` 确保退出即释放。
   - 在 `for` 循环中短暂持 `mu` 计算 `target = max(c.nextRequest, c.lastRequest + DelaySeconds)`；若 `target.After(now)` 则释放 `mu` 并执行 `sleepContext(ctx, target.Sub(now))`，醒来后重新校验（可感知并发在途请求完成后更新的 `lastRequest`）。
   - 仅当 `!target.After(now)` 确认真正放行时，才在 `mu` 下提交 `c.nextRequest = now.Add(c.config.DelaySeconds)`，随即退出函数释放 `rateGate`，**在不持有任何锁或闸门的情况下执行网络 I/O**。
3. 每次请求成功后，`recordLastRequest()` 在 `mu` 下更新 `c.lastRequest` 并在需要时向后推进 `c.nextRequest`。

#### 关键取舍

- **为什么用 `rateGate` 串行排队，而不是持锁预占 `c.nextRequest += DelaySeconds` 后再各自 sleep？**
  如果在 `sleepContext` 前就提前推进 `c.nextRequest`，那么一旦有 `N` 个并发调用在限流等待期间超时或被取消，它们从未发出任何 HTTP 请求，却已经把 `c.nextRequest` 永久推后了 `N * DelaySeconds`，会导致后续完全健康的请求被迫空等（在默认 `1s` 或 `3s` 间隔下会形成限流器“自毒化”）。改用 `rateGate` 串行等待、放行时再提交，彻底消除了槽位泄漏，同时不阻塞在途网络 I/O，锁序严格为 `rateGate -> mu`，不存在死锁风险。

---

### 改动 3：修正默认请求间隔为 `1 * time.Second`（合并原 PR `#2962`）

#### 怎么做

- 将 `tool/arxivsearch/arxiv_search.go` 中 `defaultArxivConfig.DelaySeconds` 从 `1` 修改为 `1 * time.Second`。
- 新增 `TestNewToolSetDefaultDelaySeconds`，同时验证 `NewToolSet()` 的默认 `DelaySeconds == time.Second` 以及连续两次 `search` 的端到端时间间隔（`>= 900ms`）。

#### 关键取舍

- **为什么设为 `1 * time.Second` 而不是 `arxiv.DefaultConfig()` 的 `3 * time.Second`？**
  `1 * time.Second` 忠实修复了原代码 `DelaySeconds: 1` 的单位笔误，与现有 `arxiv_search_test.go` 和 `openclaw/INTEGRATIONS.md`（`delay_seconds: "1s"`）保持一致，并避免把默认交互式检索延迟直接拉高到 3 倍。需要遵循 arXiv 官方更严格 3 秒建议的调用方仍可通过 `WithDelaySeconds(3 * time.Second)` 显式配置。

---

### 改动 4：后续短页按剩余条数裁剪 `max_results`

#### 怎么做

在 `Client.Search` 后续分页循环中，将传给 `buildQueryURL` 的数量从固定的 `pageSize` 改为 `remaining := *search.MaxResults - len(results)`。

#### 效果对比（`MaxResults = 4`，服务端每次短页返回 1 条）

| 分页轮次 | `start` | 改动前请求 `max_results` | 改动后请求 `max_results` |
| --- | --- | --- | --- |
| 第 1 页 | `0` | `4` | `4` |
| 第 2 页 | `1` | `4` | `3` |
| 第 3 页 | `2` | `4` | `2` |
| 第 4 页 | `3` | `4` | `1` |

---

## 三、已知边界（不做处理的部分）

- **`WithDelaySeconds(0)` 的既有回退语义**：`arxiv.NewClient` 会将 `DelaySeconds <= 0` 回退为 `3 * time.Second`，本次保持不变；单测如需跳过限流等待，仍需传入极小正值（如 `time.Nanosecond`）。
- **限流放行边界（不持锁跨网络 I/O，不引入后台调度 goroutine）**：`waitRateLimit` 仅在排队等待与提交放行时刻持有 `rateGate`，释放后紧接着执行 `httpClient.Do(req)`（与 `golang.org/x/time/rate.Limiter.Wait(ctx)` 语义一致）。这样可避免慢请求造成同 `ToolSet` 其他并发请求的队头阻塞，也无需为支持零值构造的 `internal/arxiv.Client` 引入后台 goroutine 及额外关闭生命周期；已将 `http.NewRequestWithContext` 提前到 `waitRateLimit` 之前，进一步把放行后的窗口收缩到直接进入 `httpClient.Do`。
- **PDF 取消范围与 `pdf.Reader` 边界**：`ReadFromURLWithContext` 已支持在 **HTTP 请求与 PDF 响应体下载阶段（`io.ReadAll(resp.Body)`）** 响应 `ctx` 取消与超时；但下载完成后，`knowledge/document/reader/pdf` 的无 OCR 文本提取路径（`extractTextFromReader` → `extractTextFromPDFReader`）当前不接收 `ctx`、也不在逐页循环中检查 `ctx.Err()`，且其内部独立创建 `&http.Client{}` 不复用 `ToolSet` 的 `WithHTTPClient`/`WithTimeout` 配置。上述能力属于独立 Go module `knowledge/document/reader/pdf` 的职责，本次不跨模块改动，后续可在 `reader/pdf` 中单独跟进。
- **`WithPageSize` 与 `MaxResults` 语义**：当请求指定了 `MaxResults`（或由 `ToolSet.search` 补默认 `5`）时，首页仍按 `*search.MaxResults` 请求，保持原有行为不变。
- **重试与限流叠加**：重试时先等待退避时间，下一轮尝试前仍会经过 `waitRateLimit(ctx)`，确保包括重试在内的任意相邻请求都不会突破 `DelaySeconds` 下限。

---

## 四、改动文件一览

| 文件 | 改动说明 |
| --- | --- |
| `tool/arxivsearch/arxiv_search.go` | 透传 `ctx` 到 `Client.Search` 与 PDF 读取（新增 `contextURLReader`/`readPDFDocuments`）；修正 `defaultArxivConfig.DelaySeconds` 为 `1 * time.Second` |
| `tool/arxivsearch/arxiv_search_test.go` | 新增默认 `1s` 延迟端到端测试、检索/PDF 取消测试、并发共享 `ToolSet` 无竞态测试及 `readPDFDocuments` 降级与预取消单测 |
| `tool/arxivsearch/internal/arxiv/client.go` | `Search`/`fetchPage` 支持 `ctx`；拆出 `fetchOnce` 修复循环内 `defer` 与末次多余退避；新增 `contextCauseError` 与 `rateGate` 限流；后续分页按 `remaining` 请求 |
| `tool/arxivsearch/internal/arxiv/client_test.go` | 适配 `Search(ctx, ...)` 签名；新增短页按剩余条数请求、各阶段 `ctx` 取消、取消竞态错误链、并发相邻间隔校验及取消等待不泄漏槽位单测 |
| `tool/arxivsearch/internal/arxiv/example_test.go` | 适配 `Client.Search(ctx, ...)` 并在 `Example_customClient` 中实际传入超时 `ctx` |
| `tool/arxivsearch/go.mod` | 将 `knowledge/document/reader/pdf` 升级至 `v1.13.0`，确保外部消费者支持 `ReadFromURLWithContext` |
| `examples/arxivsearch/go.mod`、`examples/skill/go.mod`、`openclaw/go.mod` | 同步 `knowledge/document/reader/pdf` 间接依赖版本至 `v1.13.0` |
| `docs/plan/2961-tool-arxivsearch-reliability-and-default-delay.md` | 补充本 PR 方案设计与关键取舍说明文档 |
