# MySQL 存储

MySQL 存储适用于生产环境和需要复杂查询的应用，MySQL 是广泛使用的关系型数据库。

## 特点

- ✅ 数据持久化
- ✅ 支持分布式
- ✅ 支持复杂查询
- ✅ 支持软删除
- ✅ 支持表前缀
- ✅ 支持异步持久化

## 配置选项

### 连接配置

| 选项 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `WithMySQLClientDSN(dsn string)` | `string` | - | MySQL DSN 连接字符串（推荐），格式：`user:password@tcp(localhost:3306)/db?charset=utf8mb4&parseTime=True&loc=Local` |
| `WithMySQLInstance(instanceName string)` | `string` | - | 使用预配置的 MySQL 实例（优先级低于 DSN） |
| `WithExtraOptions(extraOptions ...any)` | `[]any` | `nil` | 为 MySQL 客户端设置额外选项 |

**优先级**：`WithMySQLClientDSN` > `WithMySQLInstance`

### 会话配置

| 选项 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `WithSessionEventLimit(limit int)` | `int` | `1000` | 每个会话最大事件数量 |
| `WithSessionTTL(ttl time.Duration)` | `time.Duration` | `0`（不过期） | 会话 TTL |
| `WithTrackEventTTL(ttl time.Duration)` | `time.Duration` | 继承 SessionTTL | Track event TTL。非正数表示 Track event 不过期 |
| `WithAppStateTTL(ttl time.Duration)` | `time.Duration` | `0`（不过期） | 应用状态 TTL |
| `WithUserStateTTL(ttl time.Duration)` | `time.Duration` | `0`（不过期） | 用户状态 TTL |
| `WithCleanupInterval(interval time.Duration)` | `time.Duration` | `0`（自动确定） | TTL 清理间隔，默认 5 分钟（如果配置了 TTL） |
| `WithSoftDelete(enable bool)` | `bool` | `true` | 启用或禁用软删除 |

### 异步持久化配置

| 选项 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `WithEnableAsyncPersist(enable bool)` | `bool` | `false` | 启用异步持久化 |
| `WithAsyncPersisterNum(num int)` | `int` | `10` | 异步持久化 worker 数量 |

### 摘要配置

| 选项 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `WithSummarizer(s summary.SessionSummarizer)` | `summary.SessionSummarizer` | `nil` | 注入会话摘要器 |
| `WithAsyncSummaryNum(num int)` | `int` | `3` | 摘要处理 worker 数量 |
| `WithSummaryQueueSize(size int)` | `int` | `100` | 摘要任务队列大小 |
| `WithSummaryJobTimeout(timeout time.Duration)` | `time.Duration` | `60s` | 单个摘要任务超时时间 |

### 表配置

| 选项 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `WithTablePrefix(prefix string)` | `string` | `""` | 表名前缀 |
| `WithSkipDBInit(skip bool)` | `bool` | `false` | 跳过自动建表 |

### Hook 配置

| 选项 | 类型 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `WithAppendEventHook(hooks ...session.AppendEventHook)` | `[]session.AppendEventHook` | `nil` | 添加事件写入 Hook |
| `WithGetSessionHook(hooks ...session.GetSessionHook)` | `[]session.GetSessionHook` | `nil` | 添加会话读取 Hook |

## 基础配置示例

```go
import "trpc.group/trpc-go/trpc-agent-go/session/mysql"

// 默认配置（最简）
sessionService, err := mysql.NewService(
    mysql.WithMySQLClientDSN("user:password@tcp(localhost:3306)/db?charset=utf8mb4&parseTime=True&loc=Local"),
)
// 效果：
// - 连接 localhost:3306，数据库 db
// - 每个会话最多存储 1000 个事件
// - 数据永不过期
// - 默认不启用异步持久化（通过 WithEnableAsyncPersist 启用）

// 生产环境完整配置
sessionService, err := mysql.NewService(
    // 连接配置
    mysql.WithMySQLClientDSN("user:password@tcp(localhost:3306)/db?charset=utf8mb4&parseTime=True&loc=Local"),

    // 会话配置
    mysql.WithSessionEventLimit(1000),
    mysql.WithSessionTTL(30*time.Minute),
    mysql.WithAppStateTTL(24*time.Hour),
    mysql.WithUserStateTTL(7*24*time.Hour),

    // TTL 清理配置
    mysql.WithCleanupInterval(10*time.Minute),
    mysql.WithSoftDelete(true),

    // 异步持久化配置
    mysql.WithAsyncPersisterNum(4),
)
// 效果：
// - 会话最后一次写入后 30 分钟过期
// - 每 10 分钟清理过期数据（软删除）
// - 4 个异步 worker 处理写入
```

## 配置复用

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/storage/mysql"
    sessionmysql "trpc.group/trpc-go/trpc-agent-go/session/mysql"
)

// 注册 MySQL 实例
mysql.RegisterMySQLInstance("my-mysql-instance",
    mysql.WithClientBuilderDSN("root:password@tcp(localhost:3306)/trpc_sessions?parseTime=true&charset=utf8mb4"),
)

// 在会话服务中使用
sessionService, err := sessionmysql.NewService(
    sessionmysql.WithMySQLInstance("my-mysql-instance"),
    sessionmysql.WithSessionEventLimit(500),
)
```

## 表前缀

MySQL 支持表前缀配置，适用于多应用共享数据库的场景：

```go
// 使用表前缀
sessionService, err := mysql.NewService(
    mysql.WithMySQLClientDSN("user:password@tcp(localhost:3306)/db?charset=utf8mb4&parseTime=True&loc=Local"),
    mysql.WithTablePrefix("app1_"),  // 表名：app1_session_states
)
```

## 软删除与 TTL 清理

### 软删除配置

```go
// 启用软删除（默认）
sessionService, err := mysql.NewService(
    mysql.WithMySQLClientDSN("user:password@tcp(localhost:3306)/db?charset=utf8mb4&parseTime=True&loc=Local"),
    mysql.WithSoftDelete(true),
)

// 禁用软删除（物理删除）
sessionService, err := mysql.NewService(
    mysql.WithMySQLClientDSN("user:password@tcp(localhost:3306)/db?charset=utf8mb4&parseTime=True&loc=Local"),
    mysql.WithSoftDelete(false),
)
```

**删除行为对比：**

| 配置 | 删除操作 | 查询行为 | 数据恢复 |
| --- | --- | --- | --- |
| `softDelete=true` | `UPDATE SET deleted_at = NOW()` | 查询附带 `WHERE deleted_at IS NULL` | 可恢复 |
| `softDelete=false` | `DELETE FROM ...` | 查询所有记录 | 不可恢复 |

### TTL 自动清理

```go
sessionService, err := mysql.NewService(
    mysql.WithMySQLClientDSN("user:password@tcp(localhost:3306)/db?charset=utf8mb4&parseTime=True&loc=Local"),
    mysql.WithSessionTTL(30*time.Minute),
    mysql.WithAppStateTTL(24*time.Hour),
    mysql.WithUserStateTTL(7*24*time.Hour),
    mysql.WithCleanupInterval(10*time.Minute),
    mysql.WithSoftDelete(true),
)
// 清理行为：
// - softDelete=true：过期数据标记为 deleted_at = NOW()
// - softDelete=false：过期数据物理删除
// - 查询始终包含 `WHERE deleted_at IS NULL`
```

## 裁剪最近几轮对话

`mysql.Service.TrimConversations` 用于删除最近几轮已落库的对话事件。同一个非空
`RequestID` 的全部事件组成一轮，可能包含用户消息、模型回复和工具事件。
`RequestID` 为空的事件会保留。

```go
deleted, err := sessionService.TrimConversations(ctx, key, mysql.WithCount(2))
if err != nil {
    return err
}
// deleted 包含所选两轮请求的全部已持久化事件。
```

从 Redis 切换时，将 `redis.WithCount(n)` 替换为 `mysql.WithCount(n)`。
该方法由具体的 MySQL 服务提供，`session.Service` 接口保持不变。
TDSQL 分布式实例沿用 `mysql.WithTDSQLSharding(true)` 配置；裁剪 SQL 显式包含
`user_id` 以支持分片路由，不需要新增表或索引。

- 默认删除 1 轮；传入 0 或负数也按 1 轮处理；多次传入 `WithCount` 时最后一个生效。
  数量超过可用轮数时，删除所有非空 `RequestID` 对应的轮次。
- 按事件 `Timestamp` 判断先后，时间相同时依次按事件 `ID`、数据库行 ID 排序。
  选中请求的事件即使交错排列或跨越多个删除批次，也会完整删除。返回事件按相同规则
  从旧到新排列。
- 沿用 `WithSoftDelete`：默认软删除，关闭后物理删除。会话不存在、已删除、已过期
  或没有可裁剪事件时，返回 `nil, nil`。
- 只修改事件历史，不回退状态、摘要、Track 数据，不修改会话时间戳、TTL 或已经加载
  的内存 `Session`。需要重新获取会话才能看到剩余事件；这不是完整状态回滚，也不会
  撤销工具的外部业务操作。裁剪不刷新 TTL，与 Redis HashIdx 路径一致；旧 Redis ZSet
  路径的续期行为有所不同。
- 会读取当前会话生命周期内的全部有效事件，不受 `WithSessionEventLimit`、摘要恢复
  窗口或读写 Hook 影响。内存占用和扫描成本随会话历史增长。所有删除批次处于同一个
  事务，通过会话行锁与事件写入协调。
- 不等待异步持久化队列，也不取消正在执行的请求。需要完整裁剪时，应确保目标请求
  已结束且事件已落库；后续写入仍可能增加事件。重复调用会继续删除剩余历史，提交
  结果不确定时不要盲目重试。

## 按请求 ID 删除对话

在 MySQL 具体服务上调用 `DeleteConversations`，可以删除指定会话中的一轮或多轮对话事件。
单次请求传入一个 ID 即可。如果一轮问答包含多次执行（例如重试），请一次传入全部执行 ID。

```go
ids := []string{"req-D", "req-B", "req-D"}
result, err := sessionService.DeleteConversations(ctx, key, mysql.WithRequestIDs(ids))
if err != nil {
    return err
}
// 如果两个请求都命中，result.MatchedRequestIDs 为 ["req-D", "req-B"]。
```

- 只使用最后一次 `WithRequestIDs` 提供的列表。缺少列表、列表为空、选项为 `nil`、
  ID 为空或仅含空白字符都会报错。匹配区分大小写，保留首尾空白。
- 只识别顶层 `requestID`，即使同时存在 `requestId` 等其他拼写，也只使用规范字段。
  缺少该字段、字段值为 JSON `null` 或事件本身为 JSON `null` 时保留该行。
  其余非字符串 ID 或非对象事件会使整批回滚，即使它们出现在本会话的其他轮次。
- 结果只列出本次实际删除了至少一条事件的请求 ID，按输入中首次出现的顺序去重。
  会话不存在或已删除时返回空列表。同一会话键存在多条未删除的会话记录时会报错。
- 会话过期后，追加事件仍可在后台清理前使其续期。
  `DeleteConversations` 会删除过期会话中的目标事件，不续期，也不修改会话时间戳。
  如果后台清理先删除了会话，则返回空列表。`TrimConversations` 仍跳过过期会话。
- 服务锁定会话，扫描一次当前生命周期内的全部有效事件，包括读取窗口外的交错事件。
  MySQL 通过 `JSON_TYPE` 和 `JSON_EXTRACT` 仅返回行 ID、JSON 根类型和请求 ID。
  此操作跳过读取 Hook，遵循 `WithSoftDelete` 配置。所有批次在同一个事务内执行，
  每批最多 500 行，无需变更表结构。
- 请先确认目标执行已结束且事件已落库，并避免复用请求 ID。
  如果 `errors.Is(err, mysql.ErrCommitUnknown)`，事务可能已经提交。
  请核实结果，或在同一会话生命周期内使用原会话键和原 ID 重试。
  重试会删除同一 ID 下迟到的事件。重建会话会重置历史起点。
  空列表仅表示本次未删除事件，无法证明上一次提交成功。
- 自定义存储客户端可能在回调成功后回滚，随后又无法开启下一次事务。
  服务无法观察到这次回滚，因此返回的错误可通过 `errors.Is` 同时匹配
  `mysql.ErrCommitUnknown` 和底层存储错误。默认客户端只尝试一次。

**摘要仍可能包含已删信息。** 全局和分支摘要保留原内容与进度，正在执行的摘要任务仍可写回。
如果摘要边界指向的事件被删，历史筛选可能回退到时间戳判断。会话状态、独立轨道、会话时间戳、
TTL 和已加载的会话对象保持不变。请重新加载会话以查看剩余事件。即使事件全部删空，
会话仍可追加新事件，原有摘要仍可能再次使用。

## 配合摘要使用

```go
sessionService, err := mysql.NewService(
    mysql.WithMySQLClientDSN("user:password@tcp(localhost:3306)/db?charset=utf8mb4&parseTime=True&loc=Local"),
    mysql.WithSessionEventLimit(1000),
    mysql.WithSessionTTL(30*time.Minute),

    // 摘要配置
    mysql.WithSummarizer(summarizer),
    mysql.WithAsyncSummaryNum(2),
    mysql.WithSummaryQueueSize(100),
)
```

## 存储结构

MySQL 使用以下表结构（使用 `{{PREFIX}}` 表示表前缀）：

### session_states

```sql
CREATE TABLE IF NOT EXISTS `{{PREFIX}}session_states` (
    `id` BIGINT NOT NULL AUTO_INCREMENT,
    `app_name` VARCHAR(255) NOT NULL,
    `user_id` VARCHAR(255) NOT NULL,
    `session_id` VARCHAR(255) NOT NULL,
    `state` JSON DEFAULT NULL,
    `created_at` TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    `updated_at` TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    `expires_at` TIMESTAMP(6) NULL DEFAULT NULL,
    `deleted_at` TIMESTAMP(6) NULL DEFAULT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `idx_{{PREFIX}}session_states_unique_active` (`app_name`,`user_id`,`session_id`,`deleted_at`),
    KEY `idx_{{PREFIX}}session_states_expires` (`expires_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
```

### session_events

```sql
CREATE TABLE IF NOT EXISTS `{{PREFIX}}session_events` (
    `id` BIGINT NOT NULL AUTO_INCREMENT,
    `app_name` VARCHAR(255) NOT NULL,
    `user_id` VARCHAR(255) NOT NULL,
    `session_id` VARCHAR(255) NOT NULL,
    `event` JSON NOT NULL,
    `created_at` TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    `updated_at` TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    `expires_at` TIMESTAMP(6) NULL DEFAULT NULL,
    `deleted_at` TIMESTAMP(6) NULL DEFAULT NULL,
    PRIMARY KEY (`id`),
    KEY `idx_{{PREFIX}}session_events_lookup` (`app_name`,`user_id`,`session_id`,`created_at`),
    KEY `idx_{{PREFIX}}session_events_expires` (`expires_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
```

### session_track_events

```sql
CREATE TABLE IF NOT EXISTS `{{PREFIX}}session_track_events` (
    `id` BIGINT NOT NULL AUTO_INCREMENT,
    `app_name` VARCHAR(255) NOT NULL,
    `user_id` VARCHAR(255) NOT NULL,
    `session_id` VARCHAR(255) NOT NULL,
    `track` VARCHAR(255) NOT NULL,
    `event` JSON NOT NULL,
    `created_at` TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    `updated_at` TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    `expires_at` TIMESTAMP(6) NULL DEFAULT NULL,
    `deleted_at` TIMESTAMP(6) NULL DEFAULT NULL,
    PRIMARY KEY (`id`),
    KEY `idx_{{PREFIX}}session_track_events_lookup` (`app_name`,`user_id`,`session_id`,`created_at`),
    KEY `idx_{{PREFIX}}session_track_events_expires` (`expires_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
```

### session_summaries

```sql
CREATE TABLE IF NOT EXISTS `{{PREFIX}}session_summaries` (
    `id` BIGINT NOT NULL AUTO_INCREMENT,
    `app_name` VARCHAR(255) NOT NULL,
    `user_id` VARCHAR(255) NOT NULL,
    `session_id` VARCHAR(255) NOT NULL,
    `filter_key` VARCHAR(255) NOT NULL DEFAULT '',
    `summary` JSON DEFAULT NULL,
    `updated_at` TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    `expires_at` TIMESTAMP(6) NULL DEFAULT NULL,
    `deleted_at` TIMESTAMP(6) NULL DEFAULT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `idx_{{PREFIX}}session_summaries_unique_active` (`app_name`(191),`user_id`(191),`session_id`(191),`filter_key`(191)),
    KEY `idx_{{PREFIX}}session_summaries_expires` (`expires_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
```

### app_states

存储应用级状态。

```sql
CREATE TABLE IF NOT EXISTS `{{PREFIX}}app_states` (
    `id` BIGINT NOT NULL AUTO_INCREMENT,
    `app_name` VARCHAR(255) NOT NULL,
    `key` VARCHAR(255) NOT NULL,
    `value` TEXT DEFAULT NULL,
    `created_at` TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    `updated_at` TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    `expires_at` TIMESTAMP(6) NULL DEFAULT NULL,
    `deleted_at` TIMESTAMP(6) NULL DEFAULT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `idx_{{PREFIX}}app_states_unique_active` (`app_name`,`key`,`deleted_at`),
    KEY `idx_{{PREFIX}}app_states_expires` (`expires_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
```

### user_states

存储用户级状态。

```sql
CREATE TABLE IF NOT EXISTS `{{PREFIX}}user_states` (
    `id` BIGINT NOT NULL AUTO_INCREMENT,
    `app_name` VARCHAR(255) NOT NULL,
    `user_id` VARCHAR(255) NOT NULL,
    `key` VARCHAR(255) NOT NULL,
    `value` TEXT DEFAULT NULL,
    `created_at` TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    `updated_at` TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
    `expires_at` TIMESTAMP(6) NULL DEFAULT NULL,
    `deleted_at` TIMESTAMP(6) NULL DEFAULT NULL,
    PRIMARY KEY (`id`),
    UNIQUE KEY `idx_{{PREFIX}}user_states_unique_active` (`app_name`,`user_id`,`key`,`deleted_at`),
    KEY `idx_{{PREFIX}}user_states_expires` (`expires_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
```

完整的表定义请参考 [session/mysql/schema.sql](https://github.com/trpc-group/trpc-agent-go/blob/main/session/mysql/schema.sql)

## 版本升级

### 旧版本数据迁移

如果您的数据库是使用旧版本创建的，需要执行以下迁移步骤。

**影响版本**：v1.2.0 之前的版本  
**修复版本**：v1.2.0 及之后

**问题背景**：早期版本的 `session_summaries` 表存在索引设计问题：

- 最初版本使用包含 `deleted_at` 列的唯一索引，但 MySQL 中 `NULL != NULL`，导致多条 `deleted_at = NULL` 的记录无法触发唯一约束
- 后续版本改为普通 lookup 索引（非唯一），同样无法防止重复数据

这两种情况都可能导致重复数据产生。

**旧版索引**（以下两种之一）：

- `idx_*_session_summaries_unique_active(app_name, user_id, session_id, filter_key, deleted_at)` — 唯一索引但包含 deleted_at
- `idx_*_session_summaries_lookup(app_name, user_id, session_id, deleted_at)` — 普通索引

**新版索引**：`idx_*_session_summaries_unique_active(app_name(191), user_id(191), session_id(191), filter_key(191))` — 唯一索引，不包含 deleted_at（使用前缀索引以避免 Error 1071）

**迁移步骤**：

```sql
-- ============================================================================
-- 迁移脚本：修复 session_summaries 唯一索引问题
-- 执行前请备份数据！
-- ============================================================================

-- Step 1: 查看当前索引，确认旧索引名称
SHOW INDEX FROM session_summaries;

-- Step 2: 清理重复数据（保留最新记录）
-- 如果存在多条 deleted_at = NULL 的重复记录，保留 id 最大的那条。
DELETE t1 FROM session_summaries t1
INNER JOIN session_summaries t2
WHERE t1.app_name = t2.app_name
  AND t1.user_id = t2.user_id
  AND t1.session_id = t2.session_id
  AND t1.filter_key = t2.filter_key
  AND t1.deleted_at IS NULL
  AND t2.deleted_at IS NULL
  AND t1.id < t2.id;

-- Step 3: 硬删除软删除记录（summary 数据可再生，无需保留）
-- 如果需要保留软删除记录，可跳过此步骤，但需要在 Step 5 之前手动处理冲突。
DELETE FROM session_summaries WHERE deleted_at IS NOT NULL;

-- Step 4: 删除旧索引（根据 Step 1 的结果选择正确的索引名）
-- 注意：索引名称可能带有表前缀，请根据实际情况调整。
-- 如果是 lookup 索引：
DROP INDEX idx_session_summaries_lookup ON session_summaries;
-- 如果是旧的 unique_active 索引（包含 deleted_at）：
-- DROP INDEX idx_session_summaries_unique_active ON session_summaries;

-- Step 5: 创建新的唯一索引（不包含 deleted_at）
-- 注意：索引名称可能带有表前缀，请根据实际情况调整。
CREATE UNIQUE INDEX idx_session_summaries_unique_active 
ON session_summaries(app_name(191), user_id(191), session_id(191), filter_key(191));

-- Step 6: 验证迁移结果
SELECT COUNT(*) as duplicate_count FROM (
    SELECT app_name, user_id, session_id, filter_key, COUNT(*) as cnt
    FROM session_summaries
    WHERE deleted_at IS NULL
    GROUP BY app_name, user_id, session_id, filter_key
    HAVING cnt > 1
) t;
-- 期望结果：duplicate_count = 0

-- Step 7: 验证索引是否创建成功
SHOW INDEX FROM session_summaries WHERE Key_name = 'idx_session_summaries_unique_active';
-- 期望结果：显示新创建的唯一索引，且不包含 deleted_at 列
```

**注意事项**：

1. 如果使用了 `WithTablePrefix("trpc_")` 配置，表名和索引名会带有前缀：
   - 表名：`trpc_session_summaries`
   - 旧索引名：`idx_trpc_session_summaries_lookup` 或 `idx_trpc_session_summaries_unique_active`
   - 新索引名：`idx_trpc_session_summaries_unique_active`
   - 请根据实际配置调整上述 SQL 中的表名和索引名。

2. 新索引不包含 `deleted_at` 列，这意味着软删除的 summary 记录会阻止相同业务键的新记录插入。由于 summary 数据可再生，迁移时建议硬删除软删除记录（Step 3）。如果跳过此步骤，需手动处理冲突。

## 使用场景

| 场景 | 推荐配置 |
| --- | --- |
| 生产环境 | 配置 TTL、启用软删除 |
| 多应用共享数据库 | 使用表前缀区分 |
| 需要数据恢复 | 启用软删除 |
| 合规审计 | 启用软删除 + 长 TTL |

## 注意事项

1. **连接配置**：确保 MySQL 服务可访问，建议使用连接池
2. **字符集**：使用 utf8mb4 支持完整 Unicode（包括 emoji）
3. **索引优化**：服务会自动创建必要的索引，也可以通过 `WithSkipDBInit(true)` 跳过自动建表
4. **软删除**：默认启用软删除，查询时自动过滤已删除记录
5. **MySQL 版本**：需要 MySQL 5.6.5+ 以支持多个 TIMESTAMP 列的 CURRENT_TIMESTAMP
6. **唯一约束**：MySQL 的 UNIQUE 约束不会阻止多个 NULL 值，应用层处理活跃记录的唯一性
