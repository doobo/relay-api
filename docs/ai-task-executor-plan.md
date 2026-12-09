# AI 任务执行器（Executor）执行方案

> 需求来源：`task.md`
> 适用项目：`relay-api`（Go 1.27 + net/http + SQLite + go:embed 管理后台）
> 文档目的：把「执行器」需求拆成可落地、可验收的实施步骤，作为后续编码的依据。
> 版本：v1.0（2026-12-09）

---

## 0. 结论摘要

在现有 AI Tasks 之上增加一个可独立部署的 **执行器（Executor）**：

- 服务端新增执行器自动注册、授权、列表、下线、刷新授权码、任务认领、心跳、结果回传等能力。
- 执行器是独立二进制 `relay-executor`，通过适配器（Adapter）调用 `opencode run`；后续可增加 `codex` 等适配器。
- 执行器**自动注册、无需审批**：首次启动用 enrollment token 注册并换取自己的 `aex_` token，之后把 token 保存到本地状态文件。
- 管理页复制的是**完整启动命令**；授权参数可以内联，也可以放在本地配置文件/Token 文件中（`--config` / `--token-file` / `--enroll-token-file`）。
- 执行器默认使用 **HTTP/2 + SSE 长连接** 接收任务；也可选择 WebSocket 或 HTTP 轮询（默认 5 秒）。**WebSocket 首期交付**。
- 任务认领由服务端在数据库事务内完成，配合唯一索引、租约（lease）和 claim token，保证同一任务不会被多个执行器并发执行。
- 执行器默认单并发：正在执行任务时不再领取新任务。
- 执行器标签/分组默认 `default`，启动时可用 `--group` 自定义；分组只允许 ASCII 字母/数字/`_`/`-`（`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`），任务也可指定分组，默认 `default`；任务未指定具体执行器时，由同组的任意在线执行器认领；指定具体执行器时，执行器必须与任务分组一致。
- 执行成功后保存 `session_id`，下次继续执行时把同一个 session 传给 `opencode run --session <id>`，实现连续对话。
- 任务执行失败使用独立状态 `4 - failed`，不再伪装成 `2 - finished`；管理员可 requeue 后重新执行。
- 管理页新增执行器面板：复制授权参数、查看在线/忙碌状态、指定任务分组/执行器、下线、刷新授权码。
- Enrollment token 可设置有效期，默认永久；过期后自动注册返回 `403 enrollment_expired`。

建议先实现 **MVP**：Opencode 适配器 + HTTP/2 SSE + WebSocket + 轮询 + 自动注册 + 执行器管理 + 任务认领/租约 + 会话续接 + 失败状态。

---

## 1. 需求解读

### 1.1 原始需求

1. 当前 AI Tasks 只记录执行状态，无法主动调用 `opencode` / `codex` 等工具执行任务。
2. 参考云效执行器，增加执行器模块，单独构建；AI Tasks 可复制授权参数、查看执行器列表、对任务指定执行器执行。
3. 默认实现 `opencode run` 模式，执行后返回 `sessionId`，方便下次继续对话；前期使用适配器模式，方便后续增加 `codex` 等工具。
4. 执行器和服务端通信默认使用 HTTP/2，也可选择 WebSocket 或 HTTP 轮询（轮询时间可设置，默认 5 秒）。
5. AI Tasks 可控制执行器下线、刷新授权码；执行器获取任务需加锁判断，防止多个执行器并发执行同一任务；执行器有任务时不接受其它任务，默认单并发。

### 1.2 本期范围

**做：**

- 执行器数据模型、自动注册、授权码、管理 API 和管理页面。
- 执行器分组 `default`，启动时可用 `--group` 自定义；分组只允许 ASCII 字母/数字/`_`/`-`，不允许中文/空格/控制字符；任务可指定分组（默认 `default`）或指定具体执行器；指定执行器时必须与任务分组一致；未指定具体执行器时由同组任意在线执行器认领。
- 执行器分组是启动参数；修改分组必须修改执行器配置并**重启执行器**，管理页不提供运行中改分组。
- 执行器认领任务、心跳续租、执行成功/失败回传、释放任务。
- `opencode` 适配器，执行 `opencode run`，解析并保存 session id；`--auto` 默认开启，可通过执行器配置关闭。
- HTTP/2 SSE、WebSocket、HTTP 轮询三种传输方式，**WebSocket 首期交付**。
- 执行器下线、刷新授权码、删除/禁用。
- 任务执行记录、会话展示、失败状态 `4 - failed`、管理员 requeue。
- 测试、README、部署说明。

**不做（本期）：**

- 不做多租户执行器隔离（执行器属于整个 relay 实例）。
- **MVP 按单 relay 实例部署**；多实例的实时推送不保证，轮询/周期补偿可作为后续增强。
- 不在服务端直接执行任意 shell 命令；执行器只运行配置好的适配器。
- 不做执行器自动升级、远程安装包分发。
- 不实现 codex 适配器，只预留接口和注册位。

### 1.3 关键设计决策

| 问题 | 结论 |
| --- | --- |
| 执行器如何注册 | **自动注册，无需审批**：执行器用 enrollment token `aer_...` 调 `POST /api/ai/executors/register`，换取自己的 `aex_...` token；管理员仍可手动创建作为高级用法。 |
| Enrollment 有效期 | 可设置有效期，默认**永久**；过期后注册返回 `403 enrollment_expired`，已有执行器 token 不受影响。 |
| 授权参数形式 | 复制**完整启动命令**，例如 `relay-executor serve --config /etc/relay-executor/executor.json`；授权参数可内联，也可指向本地配置文件 / token 文件。 |
| 执行器如何认证 | 独立执行器 token `aex_...`，只存 SHA-256 + `SecretBox` 加密值；管理端可随时复制/重置。 |
| 执行器分组 | `group_name` 默认 `default`；启动时 `--group` 自定义；只允许 ASCII `[A-Za-z0-9_-]`，不允许中文；分组是启动参数，修改后必须重启执行器；自动注册/hello 上报。 |
| 任务如何选择执行器 | `executor_id` 可空；为空时按 `executor_group`（默认 `default`）选同组任意在线执行器；非空时必须与任务分组一致，只允许该执行器认领。 |
| 任务如何认领 | 服务端事务内条件更新 + `ai_task_executions` 唯一运行索引；执行器不能自行标记占用。 |
| 如何防止重复执行 | `claim_token` + 执行记录 + 租约（lease）+ 心跳续租；过期后服务端回收任务。 |
| 执行器忙碌时 | 服务端按 `max_concurrency`（默认 1）检查运行中执行数；忙碌时返回 204，不派发新任务。 |
| 默认通信方式 | HTTP/2（明文 h2c 或 TLS h2）上的 SSE 长连接；WebSocket 首期也交付；断线自动重连。 |
| 轮询默认间隔 | 5 秒，可执行器级配置；最短 1 秒。 |
| session 存在哪里 | `ai_tasks.session_id` + `ai_task_executions.session_id`；同时记录 session 属于哪个执行器。 |
| 跨执行器是否复用 session | 默认不复用；只有同一个执行器才把 session id 传给 opencode。 |
| 执行失败 | 任务状态 `4 - failed`；执行器失败/租约丢失/服务重启遗留都进入 `4`；管理员 requeue 后回到 `0` 重新执行。 |
| 任务指定执行器 | `ai_tasks.executor_id` 可空；为空表示同组任意在线执行器；非空时执行器必须与 `executor_group` 一致。 |
| `opencode --auto` | 默认开启；执行器配置 `opencode.auto=false` 可关闭（关闭后非交互场景可能等待人工确认）。 |
| WebSocket | **首期交付**；与 SSE/Poll 共享同一 `ExecutorService`，默认仍推荐 h2 SSE。 |
| 权限 | 执行器列表/状态只读；复制授权参数、下线、刷新 token、删除仅 admin。 |

---

## 2. 现状与复用点

| 现有能力 | 位置 | 复用方式 |
| --- | --- | --- |
| SQLite 单写连接 + `Transaction` | `internal/db/db.go` | 认领、心跳、结果写入全部走写连接事务 |
| 基线 schema + `ensureColumn` | `internal/db/migrate.go` | 新增表；给 `ai_tasks` 增量加列 |
| AI 项目/任务/执行记录 | `internal/db/ai_tasks.go` | 扩展任务字段；复用 `AITaskRunInput` 和执行记录 |
| 任务 token 加密 | `internal/util/SecretBox`、`internal/util/crypto.go` | 执行器 token 使用同样的 `Encrypt` / `SHA256Hex` |
| 管理端鉴权 | `internal/middleware/adminauth.go` | `/admin/ai-executors/*` 挂在 `resourcesMux`；GET 只读，写操作要求 admin |
| 管理端 CRUD 风格 | `internal/routes/ai_tasks_admin.go` | 复用 `decodeBody`、`pathID`、`httperr`、`{"data": ...}` DTO |
| 任务提示语 | `internal/taskprompt`、`buildPrompt` | 抽成共享 builder，供管理端和认领接口复用 |
| 单端口 HTTP/1.1 + h2c | `main.go`、`internal/util/httpx.go` | 执行器复用 `http.Transport{Protocols: h2c}` 模式 |
| 异步日志/审计 | `internal/logging`、`internal/db/queries.go` | 记录 executor/task/execution id，不记录 token 和完整 prompt |
| 管理页 | `web/index.html`、`web/js/tabs/tasks.js` | 在 AI Tasks 页增加执行器面板、任务执行器选择 |

约束：

- 不改变现有 `/v1/*`、`/open/*`、`/free/*` 的行为。
- 对旧数据库只做增量 `ensureColumn` 与 `CREATE TABLE IF NOT EXISTS`，保证已有 `gateway.db` 可直接升级。
- 时间统一 epoch 毫秒；布尔用 `0/1`；执行器/执行记录状态用短字符串。
- 管理页文案保持英文，与现有 UI 一致；提示语/文档可用中文。

---

## 3. 总体架构

```
┌──────────────────────────── relay-api（单端口 :5630，HTTP/1.1 + h2c）────────────────────────────┐
│                                                                                                   │
│  Admin UI /admin/*                                                                                │
│    ├─ AI Tasks：项目、任务、执行器面板、复制授权参数、指定执行器                                  │
│    └─ Executors：列表、在线/忙碌、下线、刷新授权码                                                │
│                                                                                                   │
│  /admin/ai-executors/*  ── 管理端：执行器 CRUD、token 重置、下线                                  │
│  /admin/ai-tasks/*      ── 管理端：任务编辑、指定 executor、requeue、executions                    │
│                                                                                                   │
│  /api/ai/executors/*    ── 执行器控制面（Bearer aex_...）                                         │
│    ├─ GET  /events              SSE（默认 h2）                                                    │
│    ├─ GET  /ws                  WebSocket（首期）                                                  │
│    ├─ POST /claim               HTTP 轮询 / 长轮询                                                │
│    ├─ POST /tasks/{id}/heartbeat                                                                  │
│    ├─ POST /tasks/{id}/result                                                                     │
│    ├─ POST /tasks/{id}/fail                                                                       │
│    └─ POST /tasks/{id}/release                                                                    │
│                                                                                                   │
│  ExecutorService（internal/taskexec）                                                             │
│    ├─ Claim：事务认领 + 租约 + claim token + 提示语构建                                          │
│    ├─ Heartbeat：续租                                                                             │
│    ├─ Report/Fail：写执行记录、任务状态、session                                                  │
│    └─ Sweep：过期执行回收、任务失败状态                                                           │
│                                                                                                   │
│  ExecutorHub（internal/executorhub）                                                              │
│    └─ 内存通知/连接管理：任务创建、完成、requeue 时唤醒 SSE/WS                                     │
│                                                                                                   │
│  SQLite：ai_projects / ai_tasks / ai_task_runs / ai_executors / ai_task_executions                 │
└───────────────────────────────────────────────────────────────────────────────────────────────────┘
                    ▲                                      ▲
                    │ HTTP/2 SSE / WS / poll               │ 结果、心跳
                    │                                      │
        ┌───────────┴───────────┐              ┌───────────┴───────────┐
        │ relay-executor #1     │              │ relay-executor #2     │
        │ adapter=opencode      │              │ adapter=opencode      │
        │ max_concurrency=1     │              │ max_concurrency=1     │
        │ workdir=/srv/repo     │              │ workdir=/srv/repo     │
        └───────────────────────┘              └───────────────────────┘
```

组件职责：

- **relay-api 服务端**：唯一事实来源。执行器只是“执行代理”，不能直接修改任务；认领、租约、结果落库都在服务端事务中完成。
- **relay-executor 执行器**：独立进程/二进制。启动后认证、保持传输通道、领取任务、调用适配器、上报结果；不连接数据库。
- **适配器**：把统一任务请求翻译成具体工具命令，并解析 session/output。新增 codex 只增加适配器，不改控制面协议。
- **传输层**：SSE / WebSocket / polling 只负责“送任务/收事件”，业务语义统一走同一套 HTTP 控制接口。

---

## 4. 领域模型与数据库

### 4.1 ER 关系

```
ai_projects 1 ─── N ai_tasks 1 ─── N ai_task_runs
                              │
                              └── 0..N ai_task_executions N ─── 1 ai_executors
```

- `ai_tasks.executor_id`：任务期望由哪个执行器执行（可空）。
- `ai_tasks.executor_group`：任务分组，默认 `default`；未指定执行器时按此分组选择。
- `ai_executors.group_name`：执行器分组，默认 `default`；启动时 `--group` 可自定义。
- `ai_task_executions`：每次认领产生一条执行记录，保存 claim token 摘要、租约、session、退出码、输出摘要。
- `ai_task_runs`：保留现有“结果/评论/状态变更”历史；执行器开始、成功、失败、租约丢失也追加 run，方便 UI 展示完整时间线。

### 4.2 执行器表 `ai_executors`

```sql
CREATE TABLE IF NOT EXISTS ai_executors (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL UNIQUE,
  group_name TEXT NOT NULL DEFAULT 'default', -- 执行器分组/标签
  adapter TEXT NOT NULL DEFAULT 'opencode',   -- opencode / codex / ...
  transport TEXT NOT NULL DEFAULT 'h2',       -- h2 / websocket / poll
  poll_interval_ms INTEGER NOT NULL DEFAULT 5000,
  max_concurrency INTEGER NOT NULL DEFAULT 1,
  enabled INTEGER NOT NULL DEFAULT 1,         -- 0 = 管理端下线/禁用
  instance_id TEXT,                           -- 执行器本地生成的稳定 UUID，自动注册幂等
  registered_via TEXT NOT NULL DEFAULT 'admin', -- admin / enroll
  token_hash TEXT NOT NULL UNIQUE,            -- SHA-256(aex_...)
  token_enc TEXT NOT NULL,                    -- SecretBox，用于再次复制授权参数
  token_prefix TEXT NOT NULL,                 -- 列表展示 aex_abcd...
  token_rotated_at INTEGER NOT NULL,
  hostname TEXT,
  version TEXT,
  labels TEXT,                                -- 可选 JSON 扩展标签；分组以 group_name 为准
  last_seen_at INTEGER,
  last_error TEXT,
  created_by INTEGER,
  registered_at INTEGER,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_ai_executors_instance
  ON ai_executors(instance_id) WHERE instance_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_ai_executors_group
  ON ai_executors(group_name, enabled, last_seen_at);

CREATE INDEX IF NOT EXISTS idx_ai_executors_enabled
  ON ai_executors(enabled, last_seen_at);
```

说明：

- 不存 `active_count`，从 `ai_task_executions` 实时统计，避免计数漂移。
- 在线状态由 `enabled=1 AND last_seen_at >= now - OFFLINE_SEC` 推导；忙碌状态由是否存在 `status='running'` 的执行记录推导。
- `group_name` 默认 `default`；执行器启动时 `--group` 指定，自动注册/hello 上报；分组只允许 `^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`；修改分组需重启执行器，管理端只读。
- `instance_id` 由执行器首次启动生成并写入本地状态文件，后续注册/重启用它做幂等：同一个实例不会重复创建执行器。
- `transport` / `poll_interval_ms` 是执行器的建议配置；执行器可在本地 CLI 覆盖，服务端在 `hello` 响应中返回建议值并记录实际值。

### 4.2.1 自动注册设置表 `ai_executor_settings`

自动注册需要一个全局 enrollment token `aer_...`。为了避免手工配置，服务端首次启动时自动生成并加密保存：

```sql
CREATE TABLE IF NOT EXISTS ai_executor_settings (
  id INTEGER PRIMARY KEY CHECK(id = 1),
  enroll_token_hash TEXT NOT NULL,
  enroll_token_enc TEXT NOT NULL,
  enroll_token_prefix TEXT NOT NULL,
  enroll_expires_at INTEGER NOT NULL DEFAULT 0, -- 0 = 永久
  enroll_updated_at INTEGER NOT NULL
);
```

- `db.EnsureExecutorEnrollmentToken(secrets)` 在 `Migrate` 且 `SecretBox` 初始化之后调用；不存在则生成 `aer_...` 并保存，`enroll_expires_at=0`（永久）。
- 如果设置了环境变量 `AI_EXECUTOR_ENROLL_TOKEN`，优先使用该值；其有效期由 `AI_EXECUTOR_ENROLL_EXPIRES_AT` 控制（0=永久），便于自动化/外部密钥管理。
- 管理员可通过 `GET /admin/ai-executors/enrollment` 复制，`POST /admin/ai-executors/enrollment/rotate` 轮换并设置有效期，`PUT /admin/ai-executors/enrollment` 只改有效期；只读账号不可见。
- 有效期规则：
  - `expiresAt=0` 或省略：永久；
  - `expiresAt>now`：到期前有效；
  - 过期后注册返回 `403 enrollment_expired`；
  - 轮换/修改有效期不影响已有执行器的 `aex_` token。
- 该 token 只用于注册，不用于日常任务接口。

### 4.3 执行记录表 `ai_task_executions`

```sql
CREATE TABLE IF NOT EXISTS ai_task_executions (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id INTEGER NOT NULL,
  executor_id INTEGER,                         -- 执行器删除后置空，保留历史
  executor_name TEXT,                          -- 执行器名称快照，删除后仍可读
  claim_token_hash TEXT NOT NULL,              -- SHA-256(acl_...)，不存明文
  adapter TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'running'
    CHECK(status IN ('running','succeeded','failed','lost','cancelled')),
  session_id TEXT,
  exit_code INTEGER,
  duration_ms INTEGER,
  output_tail TEXT,                            -- 最多保留 N KB
  error TEXT,
  lease_expires_at INTEGER,
  started_at INTEGER NOT NULL,
  finished_at INTEGER,
  created_at INTEGER NOT NULL,
  FOREIGN KEY(task_id) REFERENCES ai_tasks(id),
  FOREIGN KEY(executor_id) REFERENCES ai_executors(id) ON DELETE SET NULL
);

-- 同一个任务最多只能有一个 running 执行；这是并发认领的最后一道数据库保险。
CREATE UNIQUE INDEX IF NOT EXISTS idx_ai_task_exec_one_running
  ON ai_task_executions(task_id) WHERE status = 'running';

CREATE INDEX IF NOT EXISTS idx_ai_task_exec_executor
  ON ai_task_executions(executor_id, status, lease_expires_at);

CREATE INDEX IF NOT EXISTS idx_ai_task_exec_lease
  ON ai_task_executions(status, lease_expires_at);
```

说明：

- 认领事务先插入 `running` 记录；如果两个执行器同时认领，唯一索引保证只有一个插入成功。
- `claim_token` 明文只在认领响应中返回一次，执行器内存保存；服务端只存 hash。
- 租约过期由后台 sweeper 标记 `lost`，任务进入 `4 - failed`，管理员可 requeue 后重新执行。
- `output_tail` 只保留末尾若干 KB，避免大输出撑爆数据库。

### 4.4 `ai_tasks` 增量字段

```sql
ALTER TABLE ai_tasks ADD COLUMN executor_id INTEGER;              -- 指定执行器；NULL=同组任意
ALTER TABLE ai_tasks ADD COLUMN executor_group TEXT NOT NULL DEFAULT 'default'; -- 任务分组
ALTER TABLE ai_tasks ADD COLUMN current_execution_id INTEGER;     -- 当前 running 执行
ALTER TABLE ai_tasks ADD COLUMN session_id TEXT;                  -- 最近一次适配器会话
ALTER TABLE ai_tasks ADD COLUMN session_executor_id INTEGER;      -- session 属于哪个执行器
ALTER TABLE ai_tasks ADD COLUMN executor_attempts INTEGER NOT NULL DEFAULT 0;
```

索引：

```sql
CREATE INDEX IF NOT EXISTS idx_ai_tasks_claim
  ON ai_tasks(status, executor_group, executor_id, priority, created_at);
```

说明：

- `current_execution_id` 与 `ai_task_executions` 冗余，便于任务列表/详情直接判断是否运行中；以执行记录为准。
- `executor_attempts` 在每次认领时 +1；管理员 requeue 时重置为 0；仅作展示，不再用于自动重试上限。
- 任务状态扩展为 `0` 初始化/待执行、`1` 执行中、`2` 完成（成功）、`3` 废弃、`4` 失败。失败原因放在 `last_result` / `last_comment` / 执行记录的 `error` 中。
- `executor_group` 默认 `default`；任务未指定 `executor_id` 时，只允许同组在线执行器认领；指定 `executor_id` 时，执行器分组必须与任务分组一致。

### 4.5 迁移实现

在 `internal/db/migrate.go`：

1. `schema` 常量追加：
   - `ai_executors`、`ai_task_executions`、`ai_executor_settings` 及索引；
   - `ai_tasks` 新列（新库基线完整 schema 直接包含）。
2. `Migrate` 内对旧库逐列 `ensureColumn`：

```go
for column, definition := range map[string]string{
    "executor_id":          "INTEGER",
    "executor_group":       "TEXT NOT NULL DEFAULT 'default'",
    "current_execution_id": "INTEGER",
    "session_id":           "TEXT",
    "session_executor_id":  "INTEGER",
    "executor_attempts":    "INTEGER NOT NULL DEFAULT 0",
} {
    if err := ensureColumn(tx, "ai_tasks", column, definition); err != nil {
        return err
    }
}
```

另外对 `ai_executor_settings` 做一次兼容：
`ensureColumn(tx, "ai_executor_settings", "enroll_expires_at", "INTEGER NOT NULL DEFAULT 0")`。

3. **状态 CHECK 约束迁移（关键）**：现有 `ai_tasks` 的基线包含 `CHECK(status IN (0, 1, 2, 3))`。SQLite 不能在原表上直接改成 `0..4`，需要一次性重建表。
   建议在 `Migrate` 主事务之前执行 `rebuildAITasksStatusCheck(db)`：
   - 查询 `sqlite_master.sql`，若已含 `status IN (0, 1, 2, 3, 4)` 则跳过；
   - `PRAGMA foreign_keys=OFF`；
   - `BEGIN IMMEDIATE`；
   - `CREATE TABLE ai_tasks_new (...)`，使用新 schema（含新列 + `CHECK(status IN (0,1,2,3,4))`）；
   - `INSERT INTO ai_tasks_new (原列) SELECT 原列 FROM ai_tasks`；
   - `DROP TABLE ai_tasks`；
   - `ALTER TABLE ai_tasks_new RENAME TO ai_tasks`；
   - 重建 `idx_ai_tasks_project_status`、`idx_ai_tasks_status_updated`、`idx_ai_tasks_claim`；
   - `PRAGMA foreign_key_check` 必须为空；
   - `COMMIT`；
   - `PRAGMA foreign_keys=ON`。
   参考 SQLite 官方“Making Other Kinds Of Table Schema Changes”的 12 步流程。该步骤必须独立于 `db.Transaction`，因为 `PRAGMA foreign_keys` 在事务内不生效。
4. 在 `util.NewSecretBox` 初始化之后调用 `db.EnsureExecutorEnrollmentToken(secrets)`，保证自动注册可用。
5. 启动时调用一次 `db.ResetStaleExecutions()`：
   - 上次进程遗留的 `running` 执行标记为 `lost`；
   - 对应任务 `1 -> 4`（failed），`current_execution_id=NULL`；
   - 追加 `executor_lost` run，避免服务重启后任务永久卡住。
6. 后台 `StartExecutorLeaseSweeper(cfg)` 定时回收过期执行；过期任务进入 `4 - failed`。

> 迁移风险：重建 `ai_tasks` 会短暂持有写锁，首次升级大库时应在低峰期执行；升级前备份 `gateway.db` 与 `.secret-key`。测试必须覆盖“旧库有任务/执行记录 -> 升级 -> 状态 4 可写入 -> 旧记录仍可读”。

### 4.6 状态机扩展

任务状态：

| 值 | 名称 | 说明 |
| --- | --- | --- |
| `0` | init / queued | 初始化，等待执行器认领 |
| `1` | running | 已被某个执行器认领并执行中 |
| `2` | finished | 执行成功 |
| `3` | discarded | 管理员废弃 |
| `4` | failed | 执行失败、租约丢失、服务重启中断 |

现有 `ValidateAITaskTransition(from, to, source)` 只接受 `ai` / `admin`，且边界为 `0..3`。新增状态 4 后同步把边界改为 `0..4`。新增：

| source | 允许转换 | 用途 |
| --- | --- | --- |
| `executor` | `0 -> 1`、`1 -> 2`、`1 -> 4`、`1 -> 0` | 认领、成功、失败、主动释放 |
| `system` | `1 -> 4` | 租约过期、服务重启清理、执行器丢失 |
| `admin` | 保留现有；新增 `1 -> 0`、`2 -> 0`、`4 -> 0`、`4 -> 3` | 取消/requeue、失败后重新排队或废弃 |
| `ai` | 保留 `0/1 -> 1/2` | 现有任务 token 回调；不能写 `4` |

注意：

- 执行器不能设置 `3`（废弃只能管理员操作）。
- 任务被废弃（`3`）后，执行器上报返回 `409 task_discarded`。
- 任务失败（`4`）后，AI token 不能再回传；管理员先 requeue 到 `0` 才能重新执行。
- `1 -> 0` 只允许系统/管理员/执行器释放，不允许 AI token 主动重置。
- `4 -> 0` 会重置 `executor_attempts=0`，保留 `session_id`（同一执行器可继续会话）。

---

## 5. 核心流程

### 5.1 自动注册与授权参数

默认流程是**自动注册、无需审批**：

1. 服务端启动时确保存在全局 enrollment token `aer_...`（`ai_executor_settings`，可由 `AI_EXECUTOR_ENROLL_TOKEN` 覆盖）。管理员在 AI Tasks 页点击 **Copy enrollment**，可设置有效期（默认永久），并复制完整启动命令。
2. 管理员在“授权参数”对话框填写本地配置路径（默认 `./relay-executor.json`），复制：

```bash
relay-executor serve --config ./relay-executor.json
```

并得到对应的 `executor.json` 内容：

```json
{
  "server_url": "https://relay.example.com",
  "enrollment_token": "aer_...",
  "name": "build-01",
  "group": "default",
  "adapter": "opencode",
  "transport": "h2",
  "max_concurrency": 1,
  "state_file": "./relay-executor-state.json"
}
```

   - 授权参数可以内联在命令里，也可以只放在本地文件：
     - `--config <path>`：完整配置；
     - `--enroll-token-file <path>`：只把 enrollment token 放文件；
     - `--token-file <path>`：已有执行器 token 放文件；
     - `--state-file <path>`：自动注册后保存 `aex_` token / instance id（默认 `~/.local/state/relay-executor/state.json`，权限 `0600`）。
   - 复制的是**完整启动命令**；UI 提供“内联 token / 配置文件”切换和配置文件下载/复制。

3. 执行器首次启动：
   - 读取本地状态文件；没有 `aex_` token 时，生成/读取稳定 `instance_id`；
   - 调用 `POST /api/ai/executors/register`，带 `Authorization: Bearer aer_...`：
     ```json
     {
       "instanceId": "uuid",
       "name": "build-01",
       "group": "default",
       "adapter": "opencode",
       "transport": "h2",
       "version": "1.0.0",
       "hostname": "build-host",
       "maxConcurrency": 1
     }
     ```
   - 服务端校验 group 符合 `^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`（否则 400 `invalid_group`），并校验 enrollment token 未过期（`enroll_expires_at=0` 或 > now），创建 `ai_executors` 记录并返回 `aex_...` token、executorId、实际名称（同名不同实例自动加 `-2` 后缀）；
   - 执行器把 `aex_` token、executorId、instanceId 写入本地状态文件（`0600`），后续启动直接复用，不再需要 enrollment token。
4. 执行器用 `aex_` token 调用 `POST /api/ai/executors/hello`：
   - 校验 token、`enabled`；
   - 更新 `group_name`、`hostname`、`version`、`last_seen_at`；
   - 返回 `heartbeatSeconds`、`leaseSeconds`、`pollIntervalMs`、`transport` 建议值、服务器时间。
5. 列表展示在线/离线/忙碌状态、分组；token 不在列表中返回，只有 admin 调 `/auth` 才能解密查看。
6. 管理员仍可手动创建执行器（Advanced），用于禁用自动注册或需要固定 token 的环境；不是主流程。

安全约束：

- enrollment token 只用于注册，不能领取任务；可设置有效期（默认永久），泄露后可轮换，不影响已有执行器。
- 注册接口按 IP 限流（默认 10 次/分钟）；`AI_EXECUTOR_AUTO_REGISTER=0` 可关闭自动注册。
- 自动注册不审批，因此 enrollment token 必须像管理员密码一样保管；生产必须 HTTPS。

### 5.2 任务指定分组/执行器

- 创建/编辑任务增加两个字段：
  - `executorGroup`：默认 `default`，可选执行器分组；
  - `executorId`：可空，指定具体执行器。
- 选择规则：
  - `executorId = null`：由 `executorGroup` 相同的任意在线执行器认领；
  - `executorId = N`：执行器必须与任务 `executorGroup` 一致，且只允许该执行器认领；
  - 选择具体执行器时，UI 自动带出其当前分组；若用户手动改成不一致，保存返回 `400 executor_group_mismatch`。
- 管理端 `PUT /admin/ai-tasks/{id}` 支持 `executorId` / `executorGroup`；执行中（有 running execution）禁止修改，返回 `409 execution_running`。
- 任务列表新增 `Group`、`Executor` 列；任务详情显示分组、执行器、session、最近执行状态。
- 创建/编辑任务时，如果指定执行器/分组当前没有在线执行器，仍然允许保存（等执行器上线）；UI 给出提示。
- 分组只允许 ASCII：`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`；不允许中文、空格、控制字符；UI 用已有分组做 datalist 建议，但允许输入符合规则的新值。
- 执行器分组是启动参数：管理员不能通过 `PUT /admin/ai-executors/{id}` 修改；必须修改执行器 `--group` 配置并重启执行器。
- 执行器重启后 `register`/`hello` 上报新分组时，服务端在同一事务内把该执行器名下排队中任务（`status=0`）的 `executor_group` 同步为新分组；运行中任务会因执行器重启中断并进入 failed，管理员 requeue 时按执行器当前分组写回。

### 5.3 认领与互斥锁

服务端 `Claim(executor)` 在一个 `db.Transaction` 内完成：

1. 校验 executor：
   - `enabled=1`；
   - `COUNT(ai_task_executions WHERE executor_id=? AND status='running') < max_concurrency`；
   - 否则返回“无任务/忙碌”。
2. 查询候选任务：指定执行器优先；否则只选 `executor_group = executor.group_name` 的任务。

```sql
SELECT id
FROM ai_tasks
WHERE status = 0
  AND current_execution_id IS NULL
  AND (
    (executor_id IS NOT NULL AND executor_id = :executor_id AND executor_group = :executor_group)
    OR
    (executor_id IS NULL AND executor_group = :executor_group)
  )
ORDER BY priority ASC, created_at ASC, id ASC
LIMIT 1;
```

3. 条件更新任务：

```sql
UPDATE ai_tasks
SET status = 1,
    started_at = COALESCE(started_at, ?),
    updated_at = ?,
    executor_attempts = executor_attempts + 1
WHERE id = ?
  AND status = 0
  AND current_execution_id IS NULL;
```

4. `RowsAffected=1` 后插入执行记录：

```sql
INSERT INTO ai_task_executions
  (task_id, executor_id, executor_name, claim_token_hash, adapter, status,
   lease_expires_at, started_at, created_at)
VALUES (?, ?, ?, ?, ?, 'running', ?, ?, ?);
```

5. 更新 `ai_tasks.current_execution_id`。
6. 追加 `ai_task_runs`：
   - `kind='executor_start'`
   - `status_before=0`、`status_after=1`
   - `source='executor'`
   - `actor=executor.name`
7. 提交事务，返回：

```json
{
  "task": {
    "id": 42,
    "project": { "code": "AI-DEV", "name": "AI Dev", "workdir": "/srv/repo" },
    "title": "修复登录 bug",
    "executorGroup": "default",
    "prompt": "...完整执行提示语，包含回传 URL 和任务 token...",
    "kind": "execute",
    "sessionId": null
  },
  "executionId": 1001,
  "claimToken": "acl_...",
  "leaseExpiresAt": 1790000000000
}
```

并发保证：

- SQLite 只有单写连接，事务串行化；
- `status=0 AND current_execution_id IS NULL` 条件更新避免重复；
- `idx_ai_task_exec_one_running` 唯一索引作为最后保险；
- 即使两个请求同时通过候选查询，也只有一个能插入成功；失败方回滚并返回“无任务”。

### 5.4 心跳与租约

- 执行器在任务执行期间每 `heartbeatSeconds`（默认 30 秒）调用：

```http
POST /api/ai/executors/tasks/42/heartbeat
Authorization: Bearer aex_...
Content-Type: application/json

{ "executionId": 1001, "claimToken": "acl_...", "progress": "editing src/auth.go" }
```

- 服务端校验：
  - execution 属于当前 executor；
  - `status='running'`；
  - `claim_token_hash` 匹配；
  - 租约未过期（过期则返回 `409 claim_lost`）。
- 校验通过后更新：

```sql
UPDATE ai_task_executions
SET lease_expires_at = ?, error = NULL
WHERE id = ?;

UPDATE ai_executors
SET last_seen_at = ?, updated_at = ?
WHERE id = ?;
```

- 租约默认 120 秒（`AI_EXECUTOR_LEASE_SEC`），必须显著大于心跳间隔。
- `executor hub` 在 SSE/WS 连接上定期发 ping；即使没有任务，也更新 `last_seen_at`。
- 后台 sweeper 每 15 秒扫描过期执行并回收。

### 5.5 执行结果与 session

执行器在适配器退出后调用：

```http
POST /api/ai/executors/tasks/42/result
Authorization: Bearer aex_...

{
  "executionId": 1001,
  "claimToken": "acl_...",
  "status": 2,
  "sessionId": "ses_abc123",
  "exitCode": 0,
  "durationMs": 183420,
  "result": "修改了 ...，测试通过",
  "comment": "opencode run completed",
  "outputTail": "...最后 16KB 输出..."
}
```

服务端事务：

1. 校验 execution / claim token / 租约。
2. 如果任务已废弃：返回 `409 task_discarded`，执行记录标记 `lost`。
3. 如果任务已 `4 - failed`：返回 `409 task_failed`（需管理员先 requeue）。
4. 如果 `current_execution_id` 不是该 execution：返回 `409 claim_lost`（任务已被回收或重新分配）。
5. 更新 session：
   - `ai_tasks.session_id = report.sessionId`
   - `ai_tasks.session_executor_id = executor.id`
   - `ai_task_executions.session_id = report.sessionId`
6. 追加 run：
   - `kind='executor_result'`
   - `status_before=1`、`status_after=2`
   - `source='executor'`
   - `result` 仅当任务还没有 `last_result` 时写入（AI 回调结果优先）
7. 更新任务：
   - `status=2`
   - `finished_at=now`
   - `current_execution_id=NULL`
   - `last_comment` / `last_result`（按优先级）
8. 更新 execution：
   - `status='succeeded'`
   - `exit_code`、`duration_ms`、`output_tail`
   - `finished_at=now`
   - `lease_expires_at=NULL`
9. 提交后 `hub.Notify(executor.id)`，让执行器可以领取下一个任务。

**结果优先级：**

- 任务 token 回调（AI 自己回传）写入的 `last_result` 是主结果；
- 执行器上报的 `result` 作为兜底，不覆盖已有结果；
- 执行器始终可以补充 `sessionId`、`exitCode`、`outputTail`、`comment`。

**幂等：**

- 同一个 `executionId + claimToken` 重复上报，如果 execution 已经是 `succeeded`，返回 `200` 和原结果，不重复追加 run。
- `claimToken` 不匹配或 execution 已 `lost`/`cancelled`，返回 `409 claim_lost`。

### 5.6 继续对话（session）

- 认领时，服务端判断：

```
if task.session_id != "" &&
   task.session_executor_id == executor.id {
    kind = "continue"
    sessionId = task.session_id
} else {
    kind = "execute"
    sessionId = ""
}
```

- 响应里返回 `kind` 和 `sessionId`。
- 执行器适配器：
  - `sessionId == ""`：新建会话；
  - `sessionId != ""`：`opencode run --session <id> ...`。
- 任务从 `2` 重新排队、或管理员 requeue 时，保留 `session_id` 和 `session_executor_id`；只有同一个执行器会复用它。
- 更换执行器时，session 不传给新执行器，避免把另一个机器上不存在的会话传过去。
- UI 在任务详情显示 `Session` 和 `Executor`；复制 continue prompt 仍走现有 `taskprompt.KindContinue`。

### 5.7 下线与刷新授权码

**下线（Offline）：**

- 管理员 `POST /admin/ai-executors/{id}/offline`：
  - `enabled=0`；
  - hub 关闭该执行器的 SSE/WS 连接，发送 `offline` 事件（4001）；
  - 正在执行的任务不强制杀进程；执行器收到事件后应取消 ctx、击杀子进程并调用 `release`；如果无响应，租约到期后由 sweeper 回收。
- `POST /admin/ai-executors/{id}/online` 恢复 `enabled=1`；执行器需重新启动/重连。
- 列表状态：
  - `disabled`：`enabled=0`
  - `offline`：`enabled=1` 且 `last_seen_at` 超过阈值（默认 90 秒）
  - `busy`：在线且有 `running` 执行
  - `idle`：在线且无运行中任务

**刷新授权码：**

- `POST /admin/ai-executors/{id}/token/reset`：
  - 生成新 `aex_` token；
  - 旧 token 立即失效；
  - hub 关闭旧连接；
  - 返回新 token 和新的授权参数；
  - 审计 `ai_executor_token_reset`。
- 执行器必须用新 token 重启；旧 token 请求返回 `401 invalid_executor_token`。

**删除：**

- `DELETE /admin/ai-executors/{id}`：
  - 有 running 执行时默认拒绝 `409 execution_running`；
  - `?force=1` 时标记执行 `lost`、任务进入 `4 - failed`、删除执行器；
  - 历史执行记录通过 `ON DELETE SET NULL` 保留 `executor_id=NULL`，并通过 `executor_name` 快照保留名称。
- 更推荐“禁用”而非删除；删除只用于误创建。

### 5.8 失败、失败状态与租约回收

**执行器主动失败：**

```http
POST /api/ai/executors/tasks/42/fail
{ "executionId": 1001, "claimToken": "acl_...", "error": "exit code 1: ..." }
```

- 事务内：
  - execution 标记 `failed`，写 `exit_code`、`error`、`output_tail`；
  - 任务 `1 -> 4`（failed）；
  - 追加 run `kind='executor_error'`，`status_before=1`、`status_after=4`，`source='executor'`；
  - `executor_attempts` 保留为本次尝试计数；
  - `current_execution_id=NULL`，`finished_at=now`；
  - `last_result` 写入失败摘要（如果没有 AI 回传结果），`last_comment` 写错误信息。
- 不做自动重试：失败就是 `4 - failed`，语义明确；管理员在任务详情点 **Requeue** 后重新进入队列。

**管理员 requeue：**

```http
POST /admin/ai-tasks/{id}/requeue
```

- 任务 `2/4/1 -> 0`；
- `executor_attempts=0`；
- `current_execution_id=NULL`；
- `finished_at=NULL`；
- 保留 `session_id`，同一执行器可继续会话；
- 追加 run `kind='requeue'`，`source='admin'`。

**租约过期（sweeper）：**

- 找到 `status='running' AND lease_expires_at < now`：
  - execution 标记 `lost`，写 `error='lease expired'`；
  - 任务 `1 -> 4`（failed）；
  - 追加 run `kind='executor_lost'`，`source='system'`；
  - `current_execution_id=NULL`；
  - `hub.NotifyAll()`；任务不会自动回队列，等待管理员 requeue。
- 执行器再次上报旧 execution：`409 claim_lost`，丢弃结果并记录日志。

**服务重启：**

- 启动时 `ResetStaleExecutions`：
  - 所有 `running` execution 标 `lost`；
  - 对应任务 `1 -> 4`（failed），`last_comment='server restarted'`；
  - 清空 `current_execution_id`；
  - 避免服务重启后任务永远停在 running。
- 管理员可在 UI 批量/单个 requeue；后续可增加“启动后自动 requeue”开关，但默认关闭，避免无限重试。

---

## 6. 通信协议

### 6.1 统一认证

- 日常执行器请求带：

```http
Authorization: Bearer aex_...
```

- `middleware.ExecutorTokenAuth`：
  - 解析 Bearer；
  - `SHA256Hex` 查 `ai_executors.token_hash`；
  - 校验存在、`enabled=1`；
  - 把 `*db.AIExecutorRow` 放入 context；
  - 限流 key：`executor:<id>`；
  - 失败：`401 invalid_executor_token` / `403 executor_disabled`。
- 不更新 `last_seen_at` 在这个中间件里做（避免每次请求写库）；由 hello/claim/heartbeat/SSE ping 更新。
- 执行器 token 与任务 token（`att_`）、API Key（`sk-`）、enrollment token（`aer_`）完全独立。

### 6.1.1 自动注册认证

- 注册接口单独使用 enrollment token：

```http
POST /api/ai/executors/register
Authorization: Bearer aer_...
Content-Type: application/json
```

- 服务端从 `ai_executor_settings` 读取 `enroll_token_hash` / `enroll_expires_at`，用 `subtle.ConstantTimeCompare` 比较；过期返回 `403 enrollment_expired`；环境变量 `AI_EXECUTOR_ENROLL_TOKEN` 可覆盖，有效期由 `AI_EXECUTOR_ENROLL_EXPIRES_AT` 控制。
- 注册接口只允许 `POST`，按 IP 限流（默认 10 次/分钟），不挂 `ExecutorTokenAuth`。
- 注册/hello 的 `group` 必须匹配 `^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`，否则 `400 invalid_group`；不接受中文/空格。
- 注册成功后返回该执行器专属 `aex_` token；后续所有任务接口不再使用 `aer_`。
- 注册幂等：
  - `instance_id` 已存在：更新 name/group/adapter/transport/hostname/version，返回现有执行器及解密后的 token；
  - `instance_id` 不存在但 name 冲突：自动追加 `-2`、`-3` 后缀，保证自动注册无人工干预；
  - 同名同实例不会重复创建。
- `AI_EXECUTOR_AUTO_REGISTER=0` 时返回 `403 auto_register_disabled`。

### 6.2 默认：HTTP/2 + SSE

- 端点为：

```http
GET /api/ai/executors/events
Authorization: Bearer aex_...
Accept: text/event-stream
```

- 服务端响应头：

```http
Content-Type: text/event-stream
Cache-Control: no-cache, no-store
Connection: keep-alive
X-Accel-Buffering: no
```

- 事件格式：

```
retry: 3000

event: ready
data: {"executorId":1,"heartbeatSeconds":30,"leaseSeconds":120}

event: ping
data: {"time":1790000000000}

event: task
data: {"task":{...},"executionId":1001,"claimToken":"acl_...","leaseExpiresAt":...}

event: offline
data: {"reason":"executor disabled by admin"}
```

- 连接生命周期：
  1. 认证成功，注册到 hub；
  2. 立即尝试 `Claim`，有任务就发送 `task`；
  3. 没有任务时等待 hub 通知或 15 秒 ping；
  4. 任务结束后执行器 POST result/fail/release，服务端 `hub.Notify(executorID)`，SSE 循环再次 Claim 并推送下一个任务；
  5. 连接断开后执行器指数退避重连（1s/2s/5s/10s，最大 30s）。
- HTTP/2：
  - `https://` 走标准库 HTTP/2；
  - `http://` 走 h2c（`http.Transport{Protocols: h2cProtocols}`），与服务端单端口 h2c 一致；
  - 严格 h2 模式连接失败时给出明确错误，建议改用 `poll` 或 `websocket`。
- SSE 是“服务端推送”的载体，任务认领仍在服务端事务内完成；执行器不需要先发 claim 再等 push。
- 反向代理必须关闭缓冲；README 部署章节补充。

### 6.3 WebSocket（首期交付）

- 端点：

```http
GET /api/ai/executors/ws
Authorization: Bearer aex_...
Upgrade: websocket
```

- 使用 `github.com/coder/websocket`（纯 Go、维护活跃；避免引入过时的 `x/net/websocket`）。
- 消息信封：

```json
{ "type": "hello", "version": "1.0.0", "hostname": "build-01", "group": "default", "adapter": "opencode", "maxConcurrency": 1 }
{ "type": "hello_ack", "heartbeatSeconds": 30, "leaseSeconds": 120 }
{ "type": "task", "executionId": 1001, "claimToken": "acl_...", "task": { ... } }
{ "type": "heartbeat", "executionId": 1001, "claimToken": "acl_...", "progress": "..." }
{ "type": "result", "executionId": 1001, "claimToken": "acl_...", "sessionId": "ses_...", "exitCode": 0 }
{ "type": "fail", "executionId": 1001, "claimToken": "acl_...", "error": "..." }
{ "type": "release", "executionId": 1001, "claimToken": "acl_..." }
{ "type": "offline", "reason": "executor disabled by admin" }
```

- WebSocket 完整承载任务下发和控制消息；服务端用同一 `ExecutorService` 处理，避免与 HTTP 端点逻辑分叉。
- 心跳/结果也可以通过 HTTP 端点发送；协议上二者兼容，便于降级。
- WebSocket 主要用于需要长期全双工、反向代理对 SSE 不友好的环境；默认仍推荐 h2 SSE。

### 6.4 可选：HTTP 轮询

- 端点与 SSE 共用业务：

```http
POST /api/ai/executors/claim
Authorization: Bearer aex_...

{ "waitSeconds": 0 }
```

- 返回：
  - `200` + 任务 JSON；
  - `204 No Content` 表示暂无任务；
  - `429` + `Retry-After` 表示限流。
- 执行器空闲时每 `pollIntervalMs`（默认 5000）调用一次；执行中不轮询，只发心跳。
- 也可用长轮询：`waitSeconds > 0`，服务端等待 hub 通知或超时；这是 HTTP/1.1 环境下的优化，不是默认。
- 轮询间隔在执行器配置中设置，服务端记录并展示；最小 1000ms。

### 6.5 传输选择与降级

| 配置 | 行为 |
| --- | --- |
| `transport=h2` | 默认；SSE over h2/h2c，断线指数退避重连 |
| `transport=websocket` | WS 全双工；连接失败时按配置回退到 h2 或 poll（建议 `fallback=poll`） |
| `transport=poll` | 固定间隔轮询；最稳，实时性取决于间隔 |
| `transport=auto`（可选） | 优先 h2，失败后 ws，最后 poll；MVP 可不实现 |

服务端不强制执行器的传输方式；`hello` 返回建议值，管理列表显示执行器实际上报的 transport/version，便于排障。

### 6.6 断线、幂等与错误约定

- 任务下发后连接断开：租约到期回收；执行器重连后不会拿到同一个 claim token，旧结果上报 `409 claim_lost`。
- `claim` / `heartbeat` / `result` / `fail` / `release` 全部校验 `executionId + claimToken`。
- `ai_task_executions.executor_name` 保存执行器名称快照，执行器删除后历史仍可读。
- 错误响应统一 `httperr`：

| HTTP | code | 场景 |
| --- | --- | --- |
| 401 | `executor_auth_required` | 无 token / token 不存在；注册时 enrollment token 错误 |
| 403 | `executor_disabled` | 执行器被下线 |
| 403 | `auto_register_disabled` | 服务端关闭自动注册 |
| 403 | `enrollment_expired` | Enrollment token 已过期 |
| 404 | `task_not_found` / `execution_not_found` | 任务或执行记录不存在 |
| 400 | `executor_group_mismatch` | 指定执行器与任务分组不一致 |
| 409 | `claim_lost` | claim token 不匹配、租约过期、任务被回收 |
| 409 | `task_discarded` | 任务已废弃 |
| 409 | `task_failed` | 任务处于 `4 - failed`，需先 requeue |
| 409 | `execution_running` | 管理端修改执行中任务的执行器 |
| 429 | `rate_limit_exceeded` | 执行器/注册请求过频 |
| 503 | `executor_unavailable` | 服务端暂时无法处理（可选） |

---

## 7. API 设计

### 7.1 管理端：执行器

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/admin/ai-executors/enrollment` | 获取 enrollment token + 有效期 + 复制命令/配置模板；仅 admin |
| PUT | `/admin/ai-executors/enrollment` | 只修改 enrollment 有效期（`expiresAt`，0=永久）；仅 admin |
| POST | `/admin/ai-executors/enrollment/rotate` | 轮换 enrollment token，可同时设置有效期；仅 admin |
| GET | `/admin/ai-executors` | 列表；含分组、在线/忙碌/当前任务/最近心跳 |
| POST | `/admin/ai-executors` | 手动创建执行器（Advanced），返回 token 与授权参数 |
| GET | `/admin/ai-executors/{id}` | 详情 |
| PUT | `/admin/ai-executors/{id}` | 修改名称、adapter、transport、轮询间隔、并发、描述；分组只读（需重启执行器） |
| DELETE | `/admin/ai-executors/{id}` | 删除；`?force=1` 强制回收运行中任务 |
| POST | `/admin/ai-executors/{id}/token/reset` | 刷新授权码 |
| POST | `/admin/ai-executors/{id}/offline` | 下线（enabled=0） |
| POST | `/admin/ai-executors/{id}/online` | 恢复上线 |
| GET | `/admin/ai-executors/{id}/auth` | 解密返回 token + 完整启动命令/配置；仅 admin，审计 |

列表 DTO：

```json
{
  "data": [
    {
      "id": 1,
      "name": "build-01",
      "group_name": "default",
      "adapter": "opencode",
      "transport": "h2",
      "poll_interval_ms": 5000,
      "max_concurrency": 1,
      "enabled": 1,
      "online": true,
      "busy": false,
      "current_task_id": null,
      "running_executions": 0,
      "last_seen_at": 1790000000000,
      "hostname": "build-host",
      "version": "1.0.0",
      "instance_id": "uuid",
      "registered_via": "enroll",
      "last_error": null,
      "created_at": 1789990000000,
      "updated_at": 1790000000000
    }
  ]
}
```

创建/重置/Auth 返回（完整启动命令，指向本地配置文件）：

```json
{
  "executor": { "...": "..." },
  "token": "aex_...",
  "auth": {
    "mode": "command",
    "config_path": "/etc/relay-executor/executor.json",
    "command": "relay-executor serve --config /etc/relay-executor/executor.json",
    "config": {
      "server_url": "https://relay.example.com",
      "token": "aex_...",
      "name": "build-01",
      "group": "default",
      "adapter": "opencode",
      "transport": "h2",
      "poll_interval": "5s",
      "max_concurrency": 1,
      "state_file": "/var/lib/relay-executor/state.json"
    },
    "inline_command": "relay-executor serve --server https://relay.example.com --token aex_... --name build-01 --group default --transport h2 --adapter opencode"
  }
}
```

自动注册（enrollment）返回：

```json
{
  "enrollment": {
    "token": "aer_...",
    "token_prefix": "aer_abcd...",
    "expires_at": 0,
    "permanent": true,
    "updated_at": 1790000000000
  },
  "auth": {
    "mode": "enroll",
    "config_path": "/etc/relay-executor/executor.json",
    "command": "relay-executor serve --config /etc/relay-executor/executor.json",
    "config": {
      "server_url": "https://relay.example.com",
      "enrollment_token": "aer_...",
      "name": "build-01",
      "group": "default",
      "adapter": "opencode",
      "transport": "h2",
      "max_concurrency": 1,
      "state_file": "/var/lib/relay-executor/state.json"
    }
  }
}
```

- `expires_at=0` 表示永久；前端使用日期选择器（`Never` / 指定日期）。
- `PUT /admin/ai-executors/enrollment` 请求：`{"expiresAt":1790000000000}`；`rotate` 同时支持 `{"expiresAt":...}`。
- 过期后 `GET` 仍可查看（便于管理员发现），但注册接口返回 `403 enrollment_expired`。

- `GET /admin/ai-executors/enrollment`、`GET /admin/ai-executors/{id}/auth` 必须在 handler 内显式 `middleware.IsAdminAuth` 校验（GET 不会被 `RequireAdminRole` 拦截），与现有 `/admin/ai-tasks/{id}/prompt` 一致。
- 写操作自动受 `RequireAdminRole` 保护；只读账号可看列表，但不能复制 token/下线/重置。
- 授权参数默认给“完整启动命令 + 本地配置文件”；`config_path` 由前端输入框决定，服务端只给模板。

### 7.2 管理端：任务执行器

- `PUT /admin/ai-tasks/{id}` 请求体新增：

```json
{ "executorGroup": "default", "executorId": 1 }
```

- 字段语义：
  - `executorGroup`：省略则不变；默认创建时为 `default`；
  - `executorId`：省略则不变；`null` / `0` 表示同组任意执行器；`>0` 表示指定执行器。
- 有 running execution 时返回 `409 execution_running`。
- 新增：

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/admin/ai-tasks/{id}/executions` | 执行历史（分页） |
| POST | `/admin/ai-tasks/{id}/requeue` | 回队列、重置 attempts、保留 session |
| POST | `/admin/ai-tasks/{id}/cancel-execution` | 取消当前执行并进入 `4 - failed` |

任务 DTO 增加：

```json
{
  "executor_id": 1,
  "executor_name": "build-01",
  "executor_group": "default",
  "current_execution_id": 1001,
  "session_id": "ses_abc123",
  "executor_attempts": 1,
  "execution": {
    "id": 1001,
    "status": "running",
    "lease_expires_at": 1790000120000,
    "started_at": 1790000000000
  }
}
```

校验规则：

- `executorId` 非空时，必须在同一请求/已有任务中满足 `executor.group_name == executorGroup`，否则 `400 executor_group_mismatch`。
- 只传 `executorId` 不传 `executorGroup`：服务端自动使用该执行器当前分组。
- 只传 `executorGroup` 不传 `executorId`：清空具体执行器，按分组调度。
- 分组只允许 `^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`；不允许中文/空格/控制字符。

### 7.3 执行器控制面

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/api/ai/executors/register` | 自动注册（Bearer `aer_...`），无需审批 |
| POST | `/api/ai/executors/hello` | 启动握手，校验 token，返回租约/心跳/轮询建议 |
| GET | `/api/ai/executors/events` | SSE 任务推送（默认 h2） |
| GET | `/api/ai/executors/ws` | WebSocket（首期交付） |
| POST | `/api/ai/executors/claim` | 轮询/长轮询认领 |
| POST | `/api/ai/executors/tasks/{id}/heartbeat` | 心跳续租 |
| POST | `/api/ai/executors/tasks/{id}/result` | 成功结果 + session |
| POST | `/api/ai/executors/tasks/{id}/fail` | 失败上报，任务进入 `4 - failed` |
| POST | `/api/ai/executors/tasks/{id}/release` | 主动释放/取消 |

`register` 请求：

```json
{
  "instanceId": "uuid",
  "name": "build-01",
  "group": "default",
  "adapter": "opencode",
  "transport": "h2",
  "version": "1.0.0",
  "hostname": "build-host",
  "maxConcurrency": 1
}
```

`register` 响应：

```json
{
  "executorId": 1,
  "name": "build-01",
  "group": "default",
  "token": "aex_...",
  "heartbeatSeconds": 30,
  "leaseSeconds": 120,
  "pollIntervalMs": 5000
}
```

`hello` 请求：

```json
{
  "version": "1.0.0",
  "hostname": "build-host",
  "group": "default",
  "adapter": "opencode",
  "transport": "h2",
  "maxConcurrency": 1
}
```

`hello` 响应：

```json
{
  "executorId": 1,
  "group": "default",
  "heartbeatSeconds": 30,
  "leaseSeconds": 120,
  "pollIntervalMs": 5000,
  "serverTime": 1790000000000,
  "transport": "h2"
}
```

`claim` 请求：

```json
{ "waitSeconds": 0 }
```

`claim` 响应（200）：

```json
{
  "task": {
    "id": 42,
    "project": { "code": "AI-DEV", "name": "AI Dev", "workdir": "/srv/repo" },
    "title": "修复登录 bug",
    "executorGroup": "default",
    "kind": "execute",
    "prompt": "...",
    "sessionId": null,
    "model": null,
    "agent": null,
    "timeoutSeconds": 3600
  },
  "executionId": 1001,
  "claimToken": "acl_...",
  "leaseExpiresAt": 1790000120000
}
```

`result` / `fail` / `release` 见第 5.5 / 5.8 节。

### 7.4 路由注册

`main.go`：

```go
// 管理端：与现有 AI task 管理一起挂到 resourcesMux
routes.NewAIExecutorAdmin(secrets, cfg).Register(resourcesMux)

// 执行器控制面：独立 token 鉴权，不挂 APIKeyAuth / AITaskTokenAuth
executorMux := http.NewServeMux()
routes.NewAIExecutorAPI(cfg, executorService).Register(executorMux) // 内部含 /register
executorMux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { httperr.NotFound(w) })

// /register 使用 enrollment token，不能经过 ExecutorTokenAuth
executorRoot := http.NewServeMux()
executorRoot.HandleFunc("/api/ai/executors/register", executorService.HandleRegister)
executorRoot.Handle("/api/ai/executors/", middleware.ExecutorTokenAuth(limiter, cfg.ExecutorRateLimit)(executorMux))
mux.Handle("/api/ai/executors/", executorRoot)
```

- 注册顺序很重要：`/api/ai/executors/` 比现有 `/api/ai/` 更具体，Go `ServeMux` 会优先匹配；也可以把执行器路径改为 `/api/executors/` 避免歧义。
- 执行器 API 使用自己的 body limit（`AI_EXECUTOR_BODY_LIMIT_KB`，默认 2048）和限流。
- `/register` 单独按 IP 限流，不经过执行器 token 中间件；其余路径经过 `ExecutorTokenAuth`。
- SSE/WS 不经过 `BodyParser`。

### 7.5 与现有任务 token 回调的关系

- 执行器认领时返回的 `prompt` 仍然由 `taskprompt` 渲染，包含：
  - `POST <PUBLIC_BASE_URL>/api/ai/tasks/42/results`
  - `Authorization: Bearer att_...`
- AI（opencode）可以继续使用现有任务 token 回调结果/评论；这与执行器上报不冲突：
  - AI 回调可以更新 `last_result` / 状态；
  - 执行器上报补充 session、退出码、输出摘要；
  - 执行器不覆盖已有 `last_result`。
- 如果 AI 回调把任务置为 `2`，执行器仍在运行：执行器结果按幂等逻辑追加，execution 正常关闭；UI 同时显示任务完成与执行结束。
- 如果执行器失败，任务进入 `4 - failed`；AI token 后续回传返回 `409 task_failed`，管理员 requeue 后才能继续。
- 如果任务被管理员废弃：AI 回调和执行器上报都返回 `409 task_discarded`。

---

## 8. 执行器程序 `relay-executor`

### 8.1 目录与单独构建

建议目录：

```
cmd/
  relay-executor/
    main.go
internal/
  executor/
    config.go
    client.go
    transport_h2.go
    transport_ws.go
    transport_poll.go
    runner.go
    runner_test.go
  executor/
    adapter/
      adapter.go
      opencode.go
      opencode_test.go
      codex.go          // 预留：只注册接口/返回未实现
      shell_test.go     // 测试用模拟适配器
```

构建：

```bash
# 服务端不变
make build

# 执行器单独构建
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" \
  -o relay-executor ./cmd/relay-executor

# Makefile 增加
build-executor:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o relay-executor ./cmd/relay-executor

release-executor:
	# 按平台交叉编译到 dist/，命名 relay-executor-<version>-<os>-<arch>
```

- 同一 Go module 内独立 `cmd` 即可满足“单独构建”；服务端二进制不会 import `executor/adapter`，不会增加服务端体积。
- 如果要求完全独立仓库/模块，可后续把 `cmd/relay-executor` + `internal/executor` 拆成单独 module；控制面协议不变。
- `make release` 可选择把 `relay-executor` 一并放入平台包，或单独生成执行器包；README 说明。

### 8.2 配置

优先级：命令行参数 > 环境变量 > 配置文件 > 默认值。

支持三种入口：

```bash
relay-executor serve --config /etc/relay-executor/executor.json
relay-executor serve --server https://relay.example.com --enroll-token-file /etc/relay-executor/enroll.token --name build-01 --group default
relay-executor serve --server https://relay.example.com --token-file /etc/relay-executor/token --name build-01
```

| 配置 | 默认 | 说明 |
| --- | --- | --- |
| `--config` / `RELAY_CONFIG` | 空 | 本地配置文件路径；命令行参数可覆盖文件值 |
| `server_url` / `RELAY_SERVER_URL` | 必填 | relay-api 地址，例如 `https://relay.example.com` |
| `enrollment_token` / `RELAY_ENROLLMENT_TOKEN` / `--enroll-token` | 空 | 首次自动注册用 `aer_...` |
| `--enroll-token-file` / `RELAY_ENROLLMENT_TOKEN_FILE` | 空 | 从文件读取 enrollment token，避免命令行暴露 |
| `token` / `RELAY_EXECUTOR_TOKEN` | 空 | 已有执行器的 `aex_...`；为空时走自动注册 |
| `--token-file` / `RELAY_EXECUTOR_TOKEN_FILE` | 空 | 从文件读取执行器 token |
| `--state-file` / `RELAY_STATE_FILE` | `~/.local/state/relay-executor/state.json` | 保存 `aex_` token、instance_id、最后使用的分组；权限 `0600` |
| `instance_id` / `RELAY_INSTANCE_ID` | 自动生成 | 首次启动生成 UUID，写入 state file；用于自动注册幂等 |
| `name` / `RELAY_EXECUTOR_NAME` | 主机名 | 执行器名称；同名不同实例自动加后缀 |
| `group` / `RELAY_EXECUTOR_GROUP` | `default` | 执行器分组；只允许 `^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`，修改需重启执行器 |
| `adapter` / `RELAY_ADAPTER` | `opencode` | 适配器名 |
| `transport` / `RELAY_TRANSPORT` | `h2` | `h2` / `websocket` / `poll` |
| `poll_interval` / `RELAY_POLL_INTERVAL` | `5s` | poll 间隔，最小 1s |
| `max_concurrency` / `RELAY_MAX_CONCURRENCY` | `1` | 默认单并发 |
| `workdir_root` / `RELAY_WORKDIR_ROOT` | 空 | 允许执行的项目目录根；空表示不限制（不推荐） |
| `heartbeat_interval` / `RELAY_HEARTBEAT_INTERVAL` | `30s` | 心跳间隔 |
| `task_timeout` / `RELAY_TASK_TIMEOUT` | `1h` | 单任务超时 |
| `log_level` / `RELAY_LOG_LEVEL` | `info` | 日志级别 |
| `opencode.bin` | `opencode` | 可执行文件路径 |
| `opencode.model` | 空 | `provider/model#variant` |
| `opencode.agent` | 空 | agent 名 |
| `opencode.standalone` | `false` | 是否 `--standalone` |
| `opencode.auto` | `true` | **默认开启 `--auto`**；配置为 `false` 可关闭（关闭后非交互场景可能等待人工确认） |
| `opencode.extra_args` | 空 | 追加参数，数组形式，避免 shell 拼接 |

配置文件示例（自动注册 + 本地文件）：

```json
{
  "server_url": "https://relay.example.com",
  "enrollment_token_file": "/etc/relay-executor/enroll.token",
  "state_file": "/var/lib/relay-executor/state.json",
  "name": "build-01",
  "group": "default",
  "adapter": "opencode",
  "transport": "h2",
  "poll_interval": "5s",
  "max_concurrency": 1,
  "workdir_root": "/srv/repos",
  "heartbeat_interval": "30s",
  "task_timeout": "1h",
  "opencode": {
    "bin": "opencode",
    "model": "relay_proxy/deepseek-v4.1-flash-new",
    "agent": "build",
    "auto": true,
    "standalone": false
  }
}
```

- 首次启动读取 `enrollment_token` / `enrollment_token_file`，调用 `/register`；成功后把 `aex_` token 写入 `state_file`。
- 后续启动优先读 `state_file` 的 `aex_` token；`--token` / `token_file` 可覆盖。
- 配置文件权限建议 `0600`；enrollment token、executor token 也可以只放 `*_file` 或环境变量，避免出现在命令行和进程列表。
- 登录 shell 的 history 可能记录命令行 token；文档推荐 `--config` 或 `*_file`。

### 8.3 运行循环

```
启动
 ├─ 加载配置（--config / env / flags）
 ├─ 读取 state_file
 │    ├─ 有 aex token：直接使用
 │    └─ 无 token：读取 enrollment token -> POST /register -> 保存 state_file
 ├─ POST /hello（失败：401/403 直接退出，网络错误重试）
 ├─ 根据 transport 建立通道
 │    ├─ h2: GET /events SSE，断线指数退避重连
 │    ├─ websocket: GET /ws，全双工
 │    └─ poll: 每 poll_interval POST /claim
 ├─ 收到 task
 │    ├─ 校验 group / workdir_root
 │    ├─ 启动心跳 goroutine（30s）
 │    ├─ adapter.Run(ctx, task)
 │    ├─ POST /result 或 /fail（失败 -> 任务 4 - failed）
 │    └─ hub/服务端唤醒后领取下一个任务
 ├─ SIGINT/SIGTERM
 │    ├─ 停止领取新任务
 │    ├─ 若任务仍在执行：尝试优雅取消，发送 release
 │    └─ 退出
```

- `max_concurrency=1` 时同一时刻只有一个 adapter 进程；服务端也会阻止派发第二个任务。
- 执行器启动时如果本地有未完成任务（可选状态文件），先尝试恢复心跳/上报；MVP 可以依赖租约回收，重启后由服务端重新派发。
- 连接断开时正在执行的任务继续执行并继续心跳（HTTP 端点仍可用）；结果上报成功后再重连，避免任务白跑。

### 8.4 适配器接口

```go
package adapter

type Request struct {
    TaskID    int64
    ExecutionID int64
    Project   string
    Workdir   string
    Prompt    string
    SessionID string
    Model     string
    Agent     string
    Timeout   time.Duration
    Env       []string
    OnOutput  func(stream, line string) // 可选：记录进度/日志
}

type Result struct {
    SessionID string
    ExitCode  int
    Duration  time.Duration
    Output    string // 末尾输出，作为兜底 result/outputTail
    Error     error
}

type Adapter interface {
    Name() string
    Validate() error
    Run(ctx context.Context, req Request) Result
}

var registry = map[string]func(Config) (Adapter, error){}

func Register(name string, factory func(Config) (Adapter, error)) { ... }
func New(name string, cfg Config) (Adapter, error) { ... }
```

- `OnOutput` 只用于日志/调试，不逐行上报服务端，避免协议膨胀。
- 适配器必须使用 `exec.CommandContext`，禁止 `sh -c` 拼接 prompt。
- 适配器负责进程组/超时/输出捕获；公共 runner 可提供 `RunCommand` 工具。

### 8.5 opencode 适配器

目标：调用 `opencode run`，返回 session id。

命令模板：

```bash
opencode run \
  --format json \
  --auto \
  --title "[AI-DEV#42] 修复登录 bug #1001" \
  [--session ses_abc123] \
  [--model provider/model] \
  [--agent build] \
  [--standalone] \
  -- "<prompt>"
```

说明：

- `--format json`：逐行 JSON 输出，便于解析 session id 和文本。
- `--auto`：**默认开启**；执行器配置 `opencode.auto=false` 可关闭（关闭后非交互场景可能等待人工确认）。开启时必须在部署文档强调沙箱/权限配置。
- `--session <id>`：继续指定会话；OpenCode 的 `--session` 帮助说明该 ID 不存在时会创建，因此同一执行器上可安全复用。
- `--title`：包含任务前缀和执行 id，作为解析失败时的回退查找依据。
- 不要用 shell 拼接 prompt；把 prompt 作为 `cmd.Args` 的单个参数，避免命令注入。提示语长度上限建议 256 KiB，超过则失败并回传明确错误。
- `cmd.Dir = task.Workdir`；校验：
  - 目录存在且为目录；
  - 若配置 `workdir_root`，`filepath.Rel(root, workdir)` 不得以 `..` 开头；
  - 不跟随未授权的符号链接（可选 `EvalSymlinks`）。
- 子进程环境：
  - 不要继承 `RELAY_EXECUTOR_TOKEN` / `RELAY_ENROLLMENT_TOKEN`；
  - 使用白名单环境 + 适配器需要的变量；
  - 不把执行器 token 写入 prompt 或日志。
- 超时：
  - `context.WithTimeout(task.Timeout)`；
  - Unix 下设置 `Setpgid`，超时/取消时杀整个进程组，避免 opencode 子进程残留；
  - Windows 后续用 Job Object / `taskkill /T`，MVP 可只支持 Unix 执行器（文档说明）。

**session 解析：**

`opencode run --format json` 输出为 JSON Lines。适配器按以下顺序提取：

1. 递归扫描每个 JSON 对象，查找 `sessionID`、`sessionId`、`session_id`，或 `session.id`；
2. 识别 `session.created` / `session.updated` 等事件；
3. 如果进程结束后仍未拿到 session id，执行回退：

```bash
opencode session list --format json -n 20
```

按 `--title` 精确匹配本次标题，取 `id`。
4. 仍找不到则记录 warning，`SessionID` 为空；任务结果仍可成功，只是下次无法续接。

**结果文本：**

- 优先使用 AI 通过任务 token 回传的结果；
- 适配器从 JSON 事件中提取最终 assistant 文本作为兜底 `result`；
- `outputTail` 取 stdout/stderr 末尾 16 KiB，去除 token 等敏感信息后入库。

**失败判断：**

- 进程退出码非 0 -> `fail`；
- JSON 输出解析失败但退出码 0 -> 成功，记录 warning；
- 超时 -> `fail`，`retryable=true`（可由配置关闭）。

### 8.6 codex 适配器预留

- `internal/executor/adapter/codex.go` 先实现：

```go
func init() {
    Register("codex", func(cfg Config) (Adapter, error) {
        return nil, ErrAdapterNotImplemented
    })
}
```

- 后续新增时只需要：
  1. 实现 `Run`，把 `Prompt/SessionID/Workdir` 映射到 `codex exec`；
  2. 解析 codex 的 session/thread id；
  3. 在管理端 adapter 下拉中增加 `codex`；
  4. 服务端不需要改表结构或协议。
- 协议层只传 `adapter` 字符串，不关心具体命令。

### 8.7 日志与本地状态

- 日志字段：`executor_id`、`task_id`、`execution_id`、`adapter`、`exit_code`、`duration_ms`、`transport`。
- 不记录：执行器 token、任务 token、完整 prompt、完整输出、Authorization header。
- 本地状态文件（默认 `~/.local/state/relay-executor/state.json`，权限 `0600`）：
  - 保存 executor id/name、instance_id、`aex_` token、最后使用的分组/transport；
  - 自动注册成功后写入，后续启动直接复用；
  - 便于 `relay-executor status` 查看。
- `--once`：认领一个任务执行后退出，便于 CI/排障。
- `--dry-run`：只打印将要执行的命令（脱敏），不实际调用 opencode。

---

## 9. 服务端实现方案

### 9.1 文件清单

| 文件 | 变更 |
| --- | --- |
| `internal/db/migrate.go` | `ai_executors`、`ai_task_executions`、`ai_executor_settings`；`ai_tasks` 增量列/索引；状态 4 表重建 |
| `internal/db/ai_executors.go` | 执行器 CRUD、自动注册、enrollment token、token 查找、状态统计 |
| `internal/db/ai_executor_settings.go` | enrollment token 生成/读取/轮换（`ai_executor_settings`） |
| `internal/db/ai_task_executions.go` | 认领、心跳、结果、失败、释放、租约回收事务 |
| `internal/db/ai_tasks.go` | `AITaskRow` 新字段；`executorGroup`；失败状态 4；状态机扩展；requeue |
| `internal/db/ai_executors_test.go` | 自动注册、并发认领、分组、忙碌、租约、token 测试 |
| `internal/taskexec/service.go` | 业务编排：register + claim + prompt、heartbeat、report、fail、sweep |
| `internal/taskexec/prompt.go` | 从 `ai_tasks_admin.go` 抽出的共享提示语构建 |
| `internal/executorhub/hub.go` | SSE/WS 连接注册、通知、下线关闭 |
| `internal/middleware/executorauth.go` | 执行器 token 鉴权 + context + 限流；enrollment 注册鉴权单独处理 |
| `internal/routes/ai_executors_admin.go` | `/admin/ai-executors/*`、enrollment 管理 |
| `internal/routes/ai_executors_api.go` | `/api/ai/executors/*`（register/hello/claim/heartbeat/result/fail/release/events/ws） |
| `internal/routes/ai_tasks_admin.go` | 任务指定分组/executor、executions、requeue、cancel-execution |
| `internal/config/config.go` | 执行器相关环境变量 |
| `main.go` | 注册路由、启动 lease sweeper、启动时清理 stale execution、确保 enrollment token |
| `cmd/relay-executor/main.go` | 独立执行器入口 |
| `internal/executor/**` | 执行器 client/transport/runner/自动注册/state file |
| `internal/executor/adapter/**` | adapter 接口、opencode、codex 预留、测试 |
| `web/index.html` | Executors 面板、enrollment 授权对话框、任务分组/executor select、失败状态 |
| `web/js/tabs/tasks.js` | 任务分组/指定 executor、执行/会话展示、requeue、失败 badge |
| `web/js/tabs/executors.js` | 执行器列表/分组/复制授权/enrollment/下线/刷新 |
| `web/js/app.js` | 注册 executors 初始化 |
| `web/style/components.css` | 执行器状态 badge、授权参数块、详情布局、failed badge |
| `go.mod` / `go.sum` | `github.com/coder/websocket`（首期 WebSocket 依赖） |
| `Makefile` | `build-executor` / `release-executor` |
| `README.md` | 执行器章节、自动注册、分组、环境变量、部署/安全说明 |
| `docs/ai-task-executor-plan.md` | 本文档 |

### 9.2 DB 层接口

```go
// 执行器
func EnsureExecutorEnrollmentToken(secrets *util.SecretBox) (string, error)
func GetExecutorEnrollmentToken(secrets *util.SecretBox) (token string, expiresAt int64, err error)
func SetExecutorEnrollmentExpiry(expiresAt int64) error
func RotateExecutorEnrollmentToken(secrets *util.SecretBox, expiresAt int64) (string, error)
func RegisterAIExecutor(input RegisterAIExecutor) (*AIExecutorRow, rawToken string, err error)
func CreateAIExecutor(input NewAIExecutor) (*AIExecutorRow, error) // 手动创建（Advanced）
func ListAIExecutors() ([]AIExecutorRow, error)
func GetAIExecutor(id int64) (*AIExecutorRow, error)
func GetAIExecutorByTokenHash(hash string) (*AIExecutorRow, error)
func UpdateAIExecutor(id int64, patch AIExecutorPatch) (*AIExecutorRow, error)
func SetAIExecutorEnabled(id int64, enabled bool) (*AIExecutorRow, error)
func ResetAIExecutorToken(id int64, hash, enc, prefix string) (*AIExecutorRow, error)
func DeleteAIExecutor(id int64, force bool) (bool, error)
func TouchAIExecutor(id int64, group, version, hostname, transport, lastError string) error
func ListAIExecutorStatus() ([]AIExecutorStatus, error) // 在线/忙碌/当前任务/分组

// 执行
func ClaimAITask(executor *AIExecutorRow, lease time.Duration) (*ClaimedTask, error)
func HeartbeatAITaskExecution(executorID, executionID int64, claimHash string, lease time.Duration) (*AITaskExecutionRow, error)
func FinishAITaskExecution(...) (*AITaskExecutionRow, error)
func FailAITaskExecution(...) (*AITaskExecutionRow, error)
func ReleaseAITaskExecution(...) (*AITaskExecutionRow, error)
func SweepExpiredAITaskExecutions(now int64) (int, error)
func ResetStaleExecutions() (int, error)
func ListAITaskExecutions(taskID int64, limit int) ([]AITaskExecutionRow, error)
```

事务要求：

- `RegisterAIExecutor` 在一个事务内按 `instance_id` 幂等创建/更新执行器；名称冲突自动加后缀。
- `ClaimAITask` 在一个事务内完成“检查容量 -> 按分组/指定执行器选任务 -> 条件更新 -> 插入 execution -> 更新 current_execution_id -> append run”。
- `Finish/Fail/Release` 在一个事务内完成 execution + task + run 更新；`Fail` 任务进入 `4 - failed`。
- 使用现有 `db.Transaction`；所有时间用 `nowMs()`。
- 同一包内可直接调用 `appendRunTx`，避免嵌套事务。

### 9.3 提示语构建抽取

当前 `AITaskAdmin.buildPrompt` 同时负责：
- 解密 task token；
- 计算 callback URL；
- 填充 `taskprompt.Data`；
- 渲染模板。

执行器认领也需要同样能力，因此抽取到 `internal/taskexec/prompt.go`：

```go
type PromptBuilder struct {
    secrets *util.SecretBox
    cfg     config.Config
}

func (b *PromptBuilder) Build(project db.AIProjectRow, task db.AITaskRow, kind, baseURL string) (Payload, error)
```

- 管理端 `buildPrompt` 改为调用该 builder。
- 执行器 claim 时：
  - `baseURL` 优先 `cfg.PublicBaseURL`，否则用 claim 请求的 Host/协议；
  - `kind` 根据 `session_id` / `session_executor_id` 决定 `execute` / `continue`；
  - 渲染失败 -> 释放 claim 并返回错误（不要让任务卡住）。

### 9.4 ExecutorHub

```go
type Hub struct {
    mu      sync.Mutex
    waiters map[int64][]chan struct{} // executorID -> waiters; 0 = all
}

func (h *Hub) Notify(executorID int64)
func (h *Hub) NotifyAll()
func (h *Hub) Wait(ctx context.Context, executorID int64) bool
func (h *Hub) Close(executorID int64, reason string) // 下线/刷新 token
```

用途：

- SSE loop 等待 `Notify`，避免空转；
- 任务创建、requeue、result/fail、租约回收后调用；
- 兜底：SSE loop 每 5~15 秒 tick 一次，防止通知丢失；
- 单实例内存实现；多实例部署时各实例独立，依赖 tick/轮询补偿。

### 9.5 定时任务

在 `main.go` 启动：

```go
enrollToken, err := db.EnsureExecutorEnrollmentToken(secrets)
if err != nil { /* fatal or disable auto register */ }
stopExecutorSweeper := db.StartExecutorLeaseSweeper(cfg, hub)
defer stopExecutorSweeper()
```

- 启动时先执行 `ResetStaleExecutions()`（任务进入 `4 - failed`）。
- 每 15 秒扫描过期 execution；回收后 `hub.NotifyAll()`。
- 每天清理可选的 execution `output_tail`？不必要；按任务删除时级联/保留策略后续处理。

### 9.6 审计、日志、指标

审计动作：

| action | target | 触发 |
| --- | --- | --- |
| `ai_executor_register` | `ai_executor:<id>` | 自动注册 |
| `ai_executor_create` | `ai_executor:<id>` | 手动创建执行器 |
| `ai_executor_update` | `ai_executor:<id>` | 修改配置（不含分组；分组需重启） |
| `ai_executor_delete` | `ai_executor:<id>` | 删除 |
| `ai_executor_token_reset` | `ai_executor:<id>` | 刷新授权码 |
| `ai_executor_enrollment_rotate` | `ai_executor_settings:1` | 轮换 enrollment token |
| `ai_executor_offline` | `ai_executor:<id>` | 下线 |
| `ai_executor_online` | `ai_executor:<id>` | 恢复 |
| `ai_executor_auth_copy` | `ai_executor:<id>` | 查看/复制授权参数 |
| `ai_task_assign` | `ai_task:<id>` | 指定分组/执行器 |
| `ai_task_requeue` | `ai_task:<id>` | 重新排队 |
| `ai_task_failed` | `ai_task:<id>` | 任务进入 failed |

日志：

- `slog` 字段：`executor_id`、`executor_name`、`executor_group`、`task_id`、`execution_id`、`transport`、`adapter`、`exit_code`、`duration_ms`。
- 不记录 token、Authorization、完整 prompt。
- 失败日志记录 `last_error`（截断），并在执行器列表显示。

指标（可选，接入现有 `internal/metrics`）：

- `executor_online_total{adapter,group}`
- `executor_busy_total`
- `executor_register_total{result}`
- `executor_claim_total{result}`
- `executor_lease_expired_total`
- `executor_task_failed_total`
- `executor_task_duration_ms`（直方图）

---

## 10. 前端实现

### 10.1 执行器面板

位置：`AI Tasks` 页签内，项目列表上方新增 **AI Executors** 面板；也可以做成独立页签，但同一页签更符合“AI Tasks 可查看执行器列表”。

表格列：

| ID | Name | Group | Adapter | Transport | Status | Current task | Last seen | Version | Actions |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |

状态 badge：

- `online` / `idle`：绿色
- `busy`：蓝色
- `offline`：灰色
- `disabled`：红色

操作：

- **Copy enrollment**：调用 `GET /admin/ai-executors/enrollment`，复制 enrollment token / 完整启动命令 / 配置模板；仅 admin。
- **Copy auth**：单个执行器调用 `GET /admin/ai-executors/{id}/auth`，复制完整启动命令（默认 `--config <path>`）或内联命令；仅 admin。
- **Edit**：名称、adapter、transport、poll interval、max concurrency、描述；Group 只读（修改需改执行器配置并重启）。
- **Refresh code**：确认后调用 token reset，弹出新授权参数并复制。
- **Offline / Enable**：下线/恢复；下线时提示“正在执行的任务将在租约过期后进入 failed”。
- **Delete**：仅无运行中任务或 force；确认文案说明历史保留/回收。

新建/自动注册对话框：

- 默认展示 **Auto-register** 模式：
  - Enrollment token（只读/可复制）
  - Enrollment 有效期：日期选择器；默认 `Never`，选择日期后按当地时区当天 23:59:59.999 过期
  - Name
  - Group（默认 `default`，只允许 ASCII 字母/数字/`_`/`-`，datalist 建议已有分组）
  - Adapter（`opencode`；`codex` 先 disabled/coming soon）
  - Transport（`h2` / `websocket` / `poll`）
  - Poll interval（仅 poll 显示，默认 5000ms）
  - Max concurrency（默认 1，高级选项）
  - Local config path（默认 `/etc/relay-executor/executor.json`）
  - 生成完整启动命令 + `executor.json` 内容
- **Advanced**：手动创建执行器（固定 token），用于禁用自动注册的环境。

授权参数对话框包含：

- 模式切换：`Full command + config file` / `Inline command`
- 配置路径输入框；切换后命令实时更新
- 完整启动命令（只读多行）
- `executor.json` / `enroll.token` 内容（多行 textarea）
- Download / Copy 按钮
- 提示“token 仅保存在服务端加密存储；本地配置文件建议 0600”

### 10.2 任务表单与详情

- `New AI task` / `Edit task` 增加：
  - **Executor group**：默认 `default`，只允许 ASCII 字母/数字/`_`/`-`，不允许中文/空格；datalist 建议已有分组；
  - **Executor**：`Any online executor in group` 或具体执行器（按分组过滤，离线仍可选但标注）；选择具体执行器时自动填入其分组，修改分组后必须与执行器一致。
- 任务表格新增 **Group**、**Executor** 列，显示 `default` / `build-01` 或 `-`。
- 状态 badge 增加 `4 - failed`（红色）；状态筛选增加 failed。
- 任务详情新增：
  - Executor group
  - Executor
  - Session（可复制）
  - Execution status / lease
  - Attempts
  - 失败原因（`last_result` / execution error）
  - **Requeue** 按钮（admin，`2/4/1` 可用）
  - **Cancel execution** 按钮（admin，运行中显示，取消后进入 failed）
- 执行记录 `renderRuns` 支持新 kind：
  - `executor_start`
  - `executor_result`
  - `executor_error`
  - `executor_lost`
  - `requeue`
- 运行中显示 badge + 剩余租约时间（可选，前端按 `lease_expires_at` 计算）。

### 10.3 JS 模块与样式

- 新增 `web/js/tabs/executors.js`：
  - `loadExecutors()`：加载列表/分组并填充 `aiExecutorsTable`
  - `initExecutors()`：enrollment 授权、创建/编辑对话框、token reset、offline
  - 导出给 `tasks.js` 或 `app.js` 调用。
- `tasks.js`：
  - `loadTasks()` 中并行加载 `loadExecutors()`；
  - 任务表单填充 group/executor select；
  - 详情渲染 group/executor/session/execution/failed；
  - `requeue` / `cancel-execution` 动作。
- `app.js`：注册 `initExecutors`（如果使用独立 tab 还需注册 loader）。
- `index.html`：
  - 新增 Executors 面板或 tab；
  - 新增 `aiExecutorDialog`、`aiExecutorAuthDialog`、`aiEnrollmentDialog`；
  - 任务表单增加 `executorGroup`、`executorId`；
  - 任务详情增加字段、failed 状态和按钮。
- `components.css`：
  - executor status badge / group badge；
  - failed 状态 badge；
  - auth code block（等宽、可滚动、复制按钮）；
  - execution 行样式；
  - 移动端沿用现有 `data-mobile="cards"`。

---

## 11. 配置项

### 11.1 服务端

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `AI_EXECUTOR_ENABLED` | `1` | 是否启用执行器控制面；关闭时执行器 API 返回 503 |
| `AI_EXECUTOR_AUTO_REGISTER` | `1` | 是否允许自动注册；0 时 `/register` 返回 403，只能手动创建 |
| `AI_EXECUTOR_ENROLL_TOKEN` | 空 | 可选，覆盖数据库自动生成的 enrollment token（`aer_...`，永久） |
| `AI_EXECUTOR_ENROLL_EXPIRES_AT` | `0` | 环境变量 token 的过期时间（epoch ms，0=永久）；数据库 token 由管理页设置 |
| `AI_EXECUTOR_REGISTER_RATE_LIMIT` | `10` | 单 IP 每分钟注册次数 |
| `AI_EXECUTOR_ALLOWED_ADAPTERS` | `opencode` | 自动注册允许的 adapter 白名单，逗号分隔 |
| `AI_EXECUTOR_LEASE_SEC` | `120` | 任务租约时长；必须 > 心跳间隔 |
| `AI_EXECUTOR_HEARTBEAT_SEC` | `30` | 下发给执行器的心跳建议值 |
| `AI_EXECUTOR_OFFLINE_SEC` | `90` | 超过多久没有心跳视为离线 |
| `AI_EXECUTOR_CLAIM_WAIT_SEC` | `25` | HTTP 长轮询最大等待；SSE 不依赖 |
| `AI_EXECUTOR_POLL_INTERVAL_MS` | `5000` | 新执行器默认轮询间隔（可执行器级覆盖） |
| `AI_EXECUTOR_TOKEN_RATE_LIMIT` | `600` | 单个执行器 token 每分钟请求上限 |
| `AI_EXECUTOR_BODY_LIMIT_KB` | `2048` | 执行器上报 body 上限 |
| `AI_EXECUTOR_OUTPUT_TAIL_KB` | `16` | 保存到 execution 的输出末尾大小 |
| `AI_EXECUTOR_SSE_PING_SEC` | `15` | SSE ping 间隔 |
| `PUBLIC_BASE_URL` | 空 | 已存在；提示语回传 URL |

### 11.2 执行器

见 8.2。建议在 README 提供 `executor.example.json` 和最少启动示例。

---

## 12. 安全设计

该功能会远程驱动开发工具执行代码，安全等级高于普通 CRUD，必须明确边界。

| 风险 | 影响 | 对策 |
| --- | --- | --- |
| 执行器 token 泄露 | 攻击者可冒充执行器领任务、窃取 prompt/任务 token | token 只存 hash + 加密；支持重置；列表不返回；审计复制；HTTPS/h2 部署 |
| Enrollment token 泄露 | 攻击者可自动注册执行器并领取任务 | 只存 hash + 加密；admin 可轮换；可设置有效期（默认永久）；注册按 IP 限流；`AI_EXECUTOR_AUTO_REGISTER=0` 可关闭；生产 HTTPS |
| 任务 prompt 注入/恶意任务 | 在宿主机执行任意代码 | 仅 admin 可创建/指派任务；执行器使用专用低权限用户/容器；`workdir_root` 限制；opencode 权限配置拒绝危险命令 |
| `--auto` 自动批准权限 | 工具可读敏感文件/执行命令 | 默认开启以支持无人值守；要求沙箱/低权限；执行器配置 `opencode.auto=false` 可关闭，改为人工确认 |
| 执行器 token 被传给子进程 | 子进程/日志泄露 | 构造子进程环境白名单，剔除 `RELAY_EXECUTOR_TOKEN` / `RELAY_ENROLLMENT_TOKEN`；不把 token 写入 prompt |
| 任务 token 出现在 prompt/子进程日志 | 可回传/篡改该任务 | 提示语明确不泄露；token 可重置；执行器日志脱敏 |
| 本地配置文件泄露 | token 被读取 | `--config` / `*_file` 权限 `0600`；state file `0600`；不要把 token 写进 shell history |
| 路径穿越 | 执行器在任意目录运行 | `workdir_root` + `filepath.Rel` 校验；拒绝 `..`、符号链接逃逸（可选） |
| 命令注入 | 任务内容被拼进 shell | 适配器使用 `exec.Command` 参数数组，禁止 `sh -c`；prompt 作为单参数 |
| 多执行器重复执行 | 数据/代码冲突 | 数据库事务 + 唯一索引 + claim token + 租约 |
| 执行器被下线后仍上报 | 结果污染 | 下线关闭连接；token 仍校验 enabled；旧 claim 过期/释放 |
| 服务重启导致任务卡死 | 任务永远 running | 启动清理 stale execution + sweeper |
| 反向代理缓冲 SSE | 任务无法及时下发 | 响应头 `X-Accel-Buffering: no`，README 说明关闭 buffering |
| 多实例 hub 不一致 | 推送延迟 | MVP 单实例；多实例用 poll/periodic tick，后续接共享队列 |

**部署建议（写入 README）：**

- 执行器运行在专用机器/容器，使用非 root 用户，只挂载需要的工作目录。
- 生产必须 HTTPS；h2c 仅内网/受信网络。
- enrollment token 与执行器 token 分开保管；enrollment token 只在首次注册时使用，注册后优先用 state file 中的 `aex_` token。
- 执行器 token 与 relay 的 `SECRET_KEY_FILE` 分开保管；轮换时先创建新执行器/重置 token，再更新执行器配置。
- 本地 `--config` / `--enroll-token-file` / `--token-file` / state file 权限 `0600`；不要把 token 写进 shell history。
- 不要把执行器端口暴露到公网；执行器是主动连接服务端，不需要入站端口。
- 对 `opencode` 配置 `permission` 规则，禁止不必要的网络/文件/命令权限。
- `--auto` 默认开启，务必配合沙箱/低权限；不隔离时在 executor 配置中设 `opencode.auto=false`。
- 建议 `GOMEMLIMIT`、日志轮转、任务超时、输出截断。
- **MVP 单 relay 实例**；多实例部署时实时推送不保证，使用 poll 或等待后续共享队列。

---

## 13. 测试计划

### 13.1 单元测试

**DB/事务：**

- 迁移：旧库（无新列 + 旧 CHECK 0..3）升级后列存在、默认值正确；新库 schema 完整；重建后 `status=4` 可写入且旧记录/索引/外键正常。
- 自动注册：
  - 正确 enrollment token 创建执行器；
  - 错误/禁用/过期 enrollment token 返回 401/403；
  - 有效期 `expiresAt=0` 永久；未来时间有效；过去时间返回 `enrollment_expired`；
  - 同 instance_id 重复注册幂等（不新增记录）；
  - 同名不同 instance 自动加后缀；
  - `AI_EXECUTOR_AUTO_REGISTER=0` 返回 403。
- `ClaimAITask`：
  - 两个 goroutine / 两个 executor 同时认领同一任务，只有一个成功；
  - 忙碌 executor（已有 running）不再拿到任务；
  - 指定 executor 的任务不会被其他 executor 认领；
  - 指定 executor 时任务分组必须与 executor.group_name 一致，否则保存拒绝、claim 跳过；
  - `executor_id NULL` 时只允许同 `executor_group` 的执行器认领；
  - 分组只允许 `^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`；中文/空格/控制字符拒绝；
  - 执行器分组变更只在重启后的 register/hello 生效；管理端 PUT 不能改分组；
  - 任务 `status != 0` 不认领。
- 租约：
  - 过期 execution 被 sweeper 标记 `lost`，任务变 `4 - failed`；
  - 旧 claim token 上报返回 `claim_lost`。
- token：
  - 正确 token 通过；错误/禁用/重置后旧 token 失败；
  - 执行器删除后历史 execution 保留（executor_id NULL/name 快照）。
- 状态机：
  - 新增 executor/system 转换；
  - 失败 `1 -> 4`，requeue `4 -> 0`；
  - AI token 不能 `1 -> 0`/`3`/`4`；
  - 废弃任务上报 409。

**适配器：**

- 使用临时脚本/测试二进制模拟 `opencode run --format json`，覆盖：
  - 正常输出 + session id；
  - 无 session id 时 `session list` 回退；
  - 退出码非 0；
  - 超时杀进程；
  - prompt 带 `-` 开头不会被当作 flag（参数分隔）；
  - 输出截断到 tail。
- 路径校验：`workdir_root` 外目录拒绝；不存在目录拒绝。
- 环境：子进程不包含 `RELAY_EXECUTOR_TOKEN`。

**路由：**

- `register` / `hello` / `claim` / `heartbeat` / `result` / `fail` / `release` 的 httptest：
  - 注册成功/幂等/错误 enrollment/关闭自动注册；
  - 认证失败/禁用；
  - 204 无任务；
  - 结果幂等；
  - 失败进入 `4 - failed`；
  - 任务废弃；
  - body 超限。
- SSE：
  - 连接后收到 `ready`；
  - 创建任务后收到 `task`；
  - 心跳 ping；
  - 下线收到 `offline` 并断开。
- WebSocket（首期）：
  - 握手、hello、task、result、offline。

### 13.2 集成/手工验收

1. `make all` / `go test ./...` / `go vet ./...` / `make race` 通过。
2. 启动 relay-api，复制 enrollment 完整启动命令 + 本地配置文件。
3. 本机用 `--config` 启动 `relay-executor`（`transport=h2`）；首次自动注册，无审批，列表显示 online/idle + `default` 分组。
4. 创建任务并指定 `default` 分组；执行器收到任务，任务变 running。
5. 执行器执行 `opencode run`（默认 `--auto`），回传 session；任务变 finished，详情显示 session。
6. 继续任务（requeue/continue），执行器用 `--session` 续接；验证同一 session。
7. 同时启动两个执行器（同组/不同组），只给一个任务：同组按先到先得；不同组不会拿到。
8. 执行器执行中创建第二个任务：忙碌执行器不领取，直到第一个结束。
9. 让执行器失败（模拟退出码 1）：任务显示 `4 - failed`，Requeue 后重新执行。
10. 杀死执行器进程：租约到期后任务变 failed；Requeue 后可被其他同组执行器认领。
11. 管理端 Offline：执行器连接关闭，列表 offline；重新 online 后可恢复。
12. 刷新授权码：旧 token 立即失败，新 token 可连接。
13. 重复用 `transport=poll`（5s）和 `websocket` 验证步骤 3-6。
14. 任务 token 回调与执行器上报同时发生：结果不丢失、不重复、状态正确。
15. 只读账号：能看列表，不能复制 auth/下线/重置。
16. 反向代理/SSE：确认不被缓冲，断线重连正常。

### 13.3 回归

- 现有 AI task 创建/回传/验证/评论/token reset 不受影响。
- 现有 `/admin/ai-tasks` 列表/详情字段兼容（新增字段不破坏旧前端）。
- 旧数据库升级后可正常启动。
- `make build` 产物体积不因执行器代码明显增加。

---

## 14. 实施步骤与排期

按单人开发估算，MVP（含 WebSocket）约 11-13 个工作日；进一步打磨/适配器扩展另计。

| 阶段 | 内容 | 产出 | 预估 |
| --- | --- | --- | --- |
| P0 | 冻结字段、协议、状态机、授权参数格式（已确认自动注册/分组/失败状态/完整命令+文件） | 本方案确认 | 0.5d |
| P1 | 迁移（含状态 4 表重建）+ `ai_executors` / `ai_task_executions` / enrollment settings + 自动注册 + 并发测试 | `migrate.go`、`ai_executors.go`、`ai_task_executions.go` | 2d |
| P2 | `ExecutorService`：register/claim/lease/heartbeat/result/fail/sweep + 提示语抽取 + 分组过滤 | `internal/taskexec` | 1.5d |
| P3 | 执行器认证/注册中间件 + 管理端/控制面 API + SSE hub | `routes/*`、`executorhub` | 1.5d |
| P4 | `relay-executor` 二进制：config/本地文件、自动注册、state file、h2 SSE、poll、runner | `cmd/relay-executor` | 2d |
| P5 | opencode adapter（`--auto` 默认，可配置关闭）+ session 解析/续接 + 进程超时 | `internal/executor/adapter/opencode.go` | 1d |
| P6 | WebSocket 传输（首期交付） | `transport_ws.go`、WS handler | 1d |
| P7 | 前端执行器面板、enrollment/授权参数、任务分组/指定/失败状态/requeue | `executors.js`、`tasks.js`、HTML/CSS | 1.5-2d |
| P8 | 测试、README、部署文档、E2E、打包 | 文档、测试、`Makefile` | 1-1.5d |

建议提交拆分：

1. `feat(db): add executor/task execution tables and status 4 migration`
2. `feat(executor): enrollment token and auto-registration`
3. `feat(executor): executor auth and admin APIs`
4. `feat(executor): claim, group filtering, lease, heartbeat and failed status`
5. `feat(executor): SSE hub and executor API`
6. `feat(executor): standalone relay-executor with h2/poll and state file`
7. `feat(executor): opencode adapter and session continuation`
8. `feat(executor): websocket transport`
9. `feat(web): executor panel, enrollment command/expiry, task group and failed status`
10. `docs: executor deployment and security guide`

---

## 15. 验收标准

满足以下全部条件可认为需求完成：

1. 执行器可**自动注册、无需审批**：首次用 enrollment token 注册，换取 `aex_` token 并保存本地 state file；管理页可复制**完整启动命令**，授权参数可指向本地 `--config` / `--enroll-token-file` / `--token-file`。
2. Enrollment token 可设置有效期，默认永久；过期后注册返回 `403 enrollment_expired`，已有执行器 token 不受影响。
3. 列表显示执行器分组、在线/离线/忙碌/当前任务；管理员可下线、恢复、刷新授权码、删除；旧 token 立即失效。
4. 执行器分组默认 `default`，启动时 `--group` 可自定义；只允许 ASCII 字母/数字/`_`/`-`，不允许中文/空格；修改分组必须重启执行器。
5. 任务未指定执行器时，由同组任意在线执行器认领；指定执行器时，执行器分组必须与任务分组一致，且只允许该执行器认领。
6. 执行器可通过 HTTP/2、WebSocket、HTTP 轮询三种方式之一连接；默认 HTTP/2，**WebSocket 首期可用**。
7. 轮询间隔可配置，默认 5 秒。
8. 同一任务在并发认领下只被一个执行器执行；唯一索引/事务/claim token 生效。
9. 执行器忙碌时（默认单并发）不再领取任务。
10. 执行器能调用 `opencode run`，`--auto` 默认开启且可通过执行器配置关闭；成功后回传 session id，下次同一执行器可继续该 session。
11. 任务详情显示分组、执行器、session、执行状态/租约、执行记录。
12. 执行失败显示 `4 - failed`，记录失败原因；管理员 requeue 后可重新执行。
13. 执行器崩溃/断线后，租约到期任务进入 failed；Requeue 后可被同组其他执行器认领；旧执行器上报被拒绝。
14. 现有 AI task token 回调、评论、验证、token reset 功能不受影响。
15. 只读账号不能查看执行器 token/enrollment token、不能下线/重置。
16. 旧数据库平滑升级（含 `status=4` CHECK 重建），`go test ./...`、`go vet ./...`、构建通过。
17. README 补充自动注册、Enrollment 有效期、分组、失败状态、WebSocket、执行器部署、环境变量、安全注意事项和示例命令。
18. **MVP 单 relay 实例**部署通过验收；多实例仅保证轮询/最终一致性。

---

## 16. 已确认决策与待确认问题

### 16.1 已确认决策

| 问题 | 结论 |
| --- | --- |
| 授权参数形式 | 复制**完整启动命令**；授权参数可指向本地文件（`--config` / `--enroll-token-file` / `--token-file`）。 |
| 执行器注册 | **自动注册，无需审批**；首次用 enrollment token 换 `aex_` token，之后使用本地 state file。 |
| Enrollment 有效期 | 可设置有效期，默认永久；过期后注册返回 `403 enrollment_expired`。 |
| 任务执行器选择 | 允许“任意同组在线执行器”和“指定执行器”共存；指定执行器时必须与任务分组一致。 |
| 执行失败 | 新增状态 `4 - failed`；失败/租约丢失/服务重启中断均进入 failed；管理员 requeue 后重新执行。 |
| 执行器分组 | 默认 `default`；启动时 `--group` 自定义；只允许 ASCII `[A-Za-z0-9_-]`，不允许中文/空格；修改必须重启执行器。 |
| `opencode --auto` | 默认开启；执行器配置 `opencode.auto=false` 可关闭。 |
| WebSocket | **首期交付**；默认仍优先 HTTP/2 SSE，WS 作为可选传输。 |
| 多实例 | **MVP 按单 relay 实例**；多实例仅保证轮询/最终一致性。 |
| session 跨执行器复用 | 否；只有同一执行器复用。 |
| 执行器最大并发 | 默认 1；字段可配，UI 默认折叠。 |
| 执行器删除 | 优先禁用；删除需无运行中任务或 force。 |
| HTTP/2 实现 | SSE 长连接（h2/h2c），不是短轮询。 |
| WebSocket 依赖 | `github.com/coder/websocket`（首期依赖）。 |

### 16.2 无阻塞待确认

上述决策已覆盖核心实现。剩余仅为交互细节，可按默认执行：

- Enrollment 有效期使用日期选择器，默认 `Never`；选择日期后按本地时区当天 23:59:59.999 过期。
- 分组只允许 ASCII，历史数据升级时默认 `default`，不做中文兼容。
- 执行器改分组后：排队中任务同步新分组，运行中任务因重启进入 failed，由管理员 requeue。



---

## 17. 附录

### 17.1 授权参数示例

```bash
# 默认：完整启动命令，指向本地配置文件
relay-executor serve --config /etc/relay-executor/executor.json
```

```json
{
  "server_url": "https://relay.example.com",
  "enrollment_token_file": "/etc/relay-executor/enroll.token",
  "state_file": "/var/lib/relay-executor/state.json",
  "name": "build-01",
  "group": "default",
  "adapter": "opencode",
  "transport": "h2",
  "max_concurrency": 1,
  "workdir_root": "/srv/repos"
}
```

```bash
# 首次自动注册；注册成功后 aex token 写入 state_file，后续不再需要 enrollment token
echo 'aer_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx' > /etc/relay-executor/enroll.token
chmod 600 /etc/relay-executor/enroll.token

# 已有执行器 token 时，也可以直接指向 token 文件
relay-executor serve \
  --server https://relay.example.com \
  --token-file /etc/relay-executor/token \
  --name build-01 \
  --group default \
  --adapter opencode \
  --transport h2 \
  --workdir-root /srv/repos
```

```bash
# 内联方式（不推荐，token 可能进入 shell history）
relay-executor serve \
  --server https://relay.example.com \
  --enroll-token aer_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx \
  --name build-01 \
  --group default \
  --adapter opencode \
  --transport h2
```

### 17.2 opencode 命令示例

```bash
# 新建会话
opencode run \
  --format json \
  --auto \
  --title "[AI-DEV#42] 修复登录 bug #1001" \
  -- "请执行任务 ..."

# 继续会话（同一执行器）
opencode run \
  --format json \
  --auto \
  --session ses_abc123 \
  --title "[AI-DEV#42] 修复登录 bug #1002" \
  -- "继续处理 ..."

# 回退查找 session
opencode session list --format json -n 20
```

### 17.3 Claim SQL 伪代码

```sql
BEGIN;

-- 1. 忙碌检查（max_concurrency=1）
SELECT COUNT(*) FROM ai_task_executions
WHERE executor_id = :executor_id AND status = 'running';
-- 如果 >= max_concurrency，ROLLBACK，返回无任务

-- 2. 选任务：指定执行器优先，否则同组任意
SELECT id FROM ai_tasks
WHERE status = 0
  AND current_execution_id IS NULL
  AND (
    (executor_id IS NOT NULL AND executor_id = :executor_id AND executor_group = :executor_group)
    OR
    (executor_id IS NULL AND executor_group = :executor_group)
  )
ORDER BY priority ASC, created_at ASC, id ASC
LIMIT 1;

-- 3. 条件占用
UPDATE ai_tasks
SET status = 1,
    started_at = COALESCE(started_at, :now),
    updated_at = :now,
    executor_attempts = executor_attempts + 1
WHERE id = :task_id
  AND status = 0
  AND current_execution_id IS NULL;
-- RowsAffected 必须为 1

-- 4. 插入执行记录；唯一索引兜底
INSERT INTO ai_task_executions
  (task_id, executor_id, executor_name, claim_token_hash, adapter, status,
   lease_expires_at, started_at, created_at)
VALUES (:task_id, :executor_id, :executor_name, :claim_hash, :adapter, 'running',
        :lease_expires_at, :now, :now);

-- 5. 更新 current_execution_id
UPDATE ai_tasks SET current_execution_id = last_insert_rowid() WHERE id = :task_id;

-- 6. 追加 executor_start run（status_before=0, status_after=1）

COMMIT;
```

### 17.4 curl 示例

```bash
# 获取 enrollment token + 完整启动命令（admin）
curl https://relay.example.com/admin/ai-executors/enrollment \
  -H 'Authorization: Bearer <admin-token>'

# 设置 enrollment 有效期（0=永久）
curl -X PUT https://relay.example.com/admin/ai-executors/enrollment \
  -H 'Authorization: Bearer <admin-token>' \
  -H 'Content-Type: application/json' \
  -d '{"expiresAt":1790000000000}'

# 轮换 enrollment token 并设置有效期
curl -X POST https://relay.example.com/admin/ai-executors/enrollment/rotate \
  -H 'Authorization: Bearer <admin-token>' \
  -H 'Content-Type: application/json' \
  -d '{"expiresAt":0}'

# 执行器首次自动注册（Bearer aer_...）
curl -X POST https://relay.example.com/api/ai/executors/register \
  -H 'Authorization: Bearer aer_...' \
  -H 'Content-Type: application/json' \
  -d '{"instanceId":"uuid","name":"build-01","group":"default","adapter":"opencode","transport":"h2","maxConcurrency":1}'

# 手动创建执行器（Advanced）
curl -X POST https://relay.example.com/admin/ai-executors \
  -H 'Authorization: Bearer <admin-token>' \
  -H 'Content-Type: application/json' \
  -d '{"name":"build-01","group":"default","adapter":"opencode","transport":"h2","maxConcurrency":1}'

# 复制单个执行器授权参数
curl https://relay.example.com/admin/ai-executors/1/auth \
  -H 'Authorization: Bearer <admin-token>'

# 刷新授权码
curl -X POST https://relay.example.com/admin/ai-executors/1/token/reset \
  -H 'Authorization: Bearer <admin-token>'

# 下线
curl -X POST https://relay.example.com/admin/ai-executors/1/offline \
  -H 'Authorization: Bearer <admin-token>'

# 指定任务分组/执行器
curl -X PUT https://relay.example.com/admin/ai-tasks/42 \
  -H 'Authorization: Bearer <admin-token>' \
  -H 'Content-Type: application/json' \
  -d '{"executorGroup":"default","executorId":1}'

# 执行器轮询认领
curl -X POST https://relay.example.com/api/ai/executors/claim \
  -H 'Authorization: Bearer aex_...' \
  -H 'Content-Type: application/json' \
  -d '{"waitSeconds":0}'

# 心跳
curl -X POST https://relay.example.com/api/ai/executors/tasks/42/heartbeat \
  -H 'Authorization: Bearer aex_...' \
  -H 'Content-Type: application/json' \
  -d '{"executionId":1001,"claimToken":"acl_...","progress":"editing"}'

# 回传成功结果
curl -X POST https://relay.example.com/api/ai/executors/tasks/42/result \
  -H 'Authorization: Bearer aex_...' \
  -H 'Content-Type: application/json' \
  -d '{"executionId":1001,"claimToken":"acl_...","status":2,"sessionId":"ses_abc123","exitCode":0,"result":"done"}'

# 回传失败（任务进入 4 - failed）
curl -X POST https://relay.example.com/api/ai/executors/tasks/42/fail \
  -H 'Authorization: Bearer aex_...' \
  -H 'Content-Type: application/json' \
  -d '{"executionId":1001,"claimToken":"acl_...","error":"exit code 1"}'
```

### 17.5 时序图（SSE 默认）

```
Admin            relay-api                  SQLite               Executor
  |                  |                        |                     |
  |-- copy enroll -->|                        |                     |
  |<-- command/config|                        |                     |
  |                  |<------ register -------|  (aer_ token)       |
  |                  |--- create executor --->|                     |
  |                  |------ aex token ------>|  save state file    |
  |                  |<------ hello ----------|                     |
  |                  |------ hello_ack ------>|                     |
  |                  |<------ GET /events ----|                     |
  |                  |------ ready ---------->|                     |
  |                  |                        |                     |
  |-- create task -->|                        |                     |
  |  (group=default) |-- tx claim ----------->|                     |
  |                  |   status 0->1          |                     |
  |                  |   execution running    |                     |
  |                  |------ task ----------->|                     |
  |                  |                        |                     |
  |                  |<----- heartbeat -------|                     |
  |                  |--- extend lease ------>|                     |
  |                  |                        |                     |
  |                  |<----- result ----------|                     |
  |                  |--- tx finish --------->|                     |
  |                  |   task 1->2            |                     |
  |                  |   session saved        |                     |
  |                  |------ next task? ---->|                     |
```

---

## 18. 结论

本方案把“执行器”拆成三个可独立演进的层次：

1. **控制面**：自动注册/enrollment、执行器 token、任务分组/指定、认领/租约/失败状态/结果 API，全部在 relay-api 内完成。
2. **传输层**：HTTP/2 SSE 默认，WebSocket 首期交付，Poll 可选，协议语义一致。
3. **执行层**：独立 `relay-executor` + Adapter；首期 opencode（`--auto` 默认开启、可配置关闭），后续 codex 只加适配器。

关键正确性由数据库事务、唯一运行索引、claim token 和租约共同保证；关键体验由自动注册、执行器分组、session 续接、失败状态/requeue、执行器列表/下线/刷新授权码和管理页任务指定分组/执行器保证。建议按第 14 节分阶段提交，MVP 同时交付 h2 SSE + WebSocket + poll + opencode，再扩展更多适配器。
