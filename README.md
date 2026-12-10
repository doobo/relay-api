# Relay-Api

OpenAI 兼容的 API 中转网关，后端使用 Go 实现，前端管理界面以 `go:embed` 内嵌进单个可执行文件，运行时无外部依赖（除 SQLite 数据文件外）。

与参考实现（`mini-api-gateway`，Bun + Hono）相比的核心差异：**只监听一个端口**，同一端口同时接受 HTTP/1.1 与明文 HTTP/2（h2c），因此没有 `H2C_PORT` 这个额外端口。

## 功能

- OpenAI 兼容接口：`/v1/models`、`/v1/chat/completions`、`/v1/responses`，支持 SSE 流式响应
- `/v1/responses` 兼容层：把 Responses 请求（Codex CLI 默认使用的 `wire_api = "responses"`）转换为内部 Chat Completions 管线，并回传 Responses 输出项与事件（文本、推理、function/custom 工具调用）
- 多上游管理：provider / model / model-route（优先级 + 故障转移 + 指数退避重试 + 熔断）配置
- Provider 协议适配：`openai` / `compatible`（Chat Completions）、`anthropic`（Messages）、`openai-responses`（Responses API）
- Provider 自定义请求头：`${客户端header}` 引入客户端值，`${_ai_session}` 引入解析出的用户会话标识
- API Key 鉴权与限流，密钥仅存加密值（AES-GCM）
- 非 AI 场景转发：`/open/*`（需 API Key 的 JSON 转发）、`/free/*`（公开的原始流式隧道）
- 内嵌管理后台：用户、模型、密钥、配置、用量统计、审计日志、登录限流
- 全局 IP 黑白名单：支持 IPv4/IPv6 单地址与 CIDR 网段，设置页保存后立即生效，回环地址始终放行
- 审计与用量落库，按 `LOG_RETENTION_DAYS` 每日定时清理；用量日志记录调用方 IP（兼容 `CF-Connecting-IP`），可点开详情查看客户端与上游请求头（敏感头打码）
- AI 任务平台：按项目下发任务、生成执行提示语、任务 token 回传执行结果/评论/分数，并支持其它 AI 用同一任务 token 验证结果
- AI 执行器：独立 `relay-executor` 自动注册，支持 HTTP/2 SSE、WebSocket、HTTP 轮询，调用 `opencode run` 或 `codex exec` 并续接 session；任务可指定分组/执行器，失败进入 `4 - failed`
- 单端口 HTTP/1.1 + h2c，`SIGINT`/`SIGTERM` 优雅退出

### Provider 类型

| 类型 | 上游请求 | 说明 |
| --- | --- | --- |
| `openai` / `compatible` | `<baseUrl>/chat/completions` | 标准 Chat Completions，`compatible` 与 `openai` 完全相同 |
| `anthropic` | `<baseUrl>/messages` | Anthropic Messages，自动转换 OpenAI 请求/响应及 SSE |
| `openai-responses` | `<baseUrl>/responses` | OpenAI Responses API，自动转换文本、图片、工具调用、推理内容和 SSE |
| `responses` | `<baseUrl>/responses` | Responses 原生透传：`/v1/responses` 的请求体、响应体与 SSE 原样转发，不做 Chat 转换，速度最优 |

例如 OpenCode Go 的 GPT / Muse 模型只提供 Responses API：Provider 的 `baseUrl` 填 `https://opencode.ai/inference/go/openai/v1`，类型选 `openai-responses`；DeepSeek 等 Chat Completions 模型继续使用 `openai` / `compatible`。

Codex CLI 可以直接使用 Responses 协议：`base_url = "https://<relay>/v1"`、`wire_api = "responses"`，请求会命中本服务的 `/v1/responses`。若该模型路由的 Provider 类型是 `responses`，请求和 SSE 会直接透传到上游；其他类型则自动转换为 Chat Completions 管线。

## 快速开始

```bash
# 编译（静态二进制，无需 CGO）
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o relay-api .

# 运行，首次启动会自动建库、迁移并创建默认管理员
./relay-api
```

启动后访问：

- 管理界面：<http://localhost:5630/>
- 健康检查：<http://localhost:5630/health>

默认管理员账号来自 `ADMIN_DEFAULT_USERNAME` / `ADMIN_DEFAULT_PASSWORD`（默认 `admin` / `admin123`），**首次登录后请立即修改密码**。已存在的账号密码不会被启动流程覆盖。

首次启动还会在 `data/.secret-key` 生成随机的密钥加密密钥（base64，32 字节），用于加密库中保存的上游 API Key。该文件必须与数据库一起持久化，丢失后已加密的密钥将无法解密。

## 环境变量

全部配置通过环境变量注入，程序不读取 `.env` 文件（可用 shell、systemd、Docker 等注入）。整数类变量为空、非法或非正数时回退到默认值。

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `PORT` | `5630` | 监听端口，同一端口服务 HTTP/1.1 与 h2c |
| `DATABASE_PATH` | `./data/gateway.db` | SQLite 数据库路径，父目录会自动创建；使用 WAL 模式 |
| `ADMIN_TOKEN` | 空 | 管理后台 API 的 Bearer Token；设置后可直接调用 `/admin/*` 资源接口 |
| `ADMIN_DEFAULT_USERNAME` | `admin` | 首次启动创建的管理员用户名 |
| `ADMIN_DEFAULT_PASSWORD` | `admin123` | 首次启动创建的管理员初始密码 |
| `ADMIN_SESSION_TTL_HOURS` | `24` | 管理后台会话有效期（小时） |
| `ADMIN_LOGIN_RATE_LIMIT` | `10` | 单 IP 每分钟允许的失败登录次数，超出后该 IP 被限流 |
| `LOG_LEVEL` | `warn` | 日志级别：`debug` / `info` / `warn` / `error`。默认只输出警告和错误；设为 `info` 才输出启动信息和逐请求访问日志 |
| `MAX_OPEN_FILES` | `65535` | 启动时把软 `RLIMIT_NOFILE` 提到该值（受硬上限约束；Linux/macOS 生效）。每条 `/free` 隧道占用 2 个 fd，默认软上限 1024 约 500 条隧道就会耗尽 |
| `ALLOW_PRIVATE_UPSTREAMS` | `1` | 默认允许上游指向私网/内网地址（如 `127.0.0.1`、`192.168.x.x`、`10.x.x.x`）。设为 `0`/`false`/`no`/`off` 重新启用 SSRF 私网拦截 |
| `REQUEST_SIZE_LIMIT_MB` | `10` | `/v1/*` 与 `/open/*` 的请求体大小上限（MB）；`/free/*` 不受此限制 |
| `REQUEST_TIMEOUT_MS` | `120000` | 非流式聊天请求与 `/open/*` 转发的上游超时（毫秒） |
| `STREAM_IDLE_TIMEOUT_MS` | `60000` | SSE 流无数据块的最长空闲时间（毫秒），超时主动断开 |
| `SERVER_IDLE_TIMEOUT_MS` | `75000` | keep-alive 连接在两次请求之间的最长空闲时间（毫秒）；只在请求之间生效，不会打断进行中的 SSE 流或 `/free` 隧道 |
| `SEND_TIMEOUT_MS` | `60000` | 向客户端写入连续无进展多久后关闭连接（毫秒）；HTTP/2 按 DATA 帧生效，HTTP/1.1 在 `/free` 每次写入时顺延 |
| `UPSTREAM_MAX_RETRIES` | `1` | 单个路由遇到可重试错误（网络错误/超时/408/429/5xx）后的额外重试次数；`0` 关闭重试 |
| `UPSTREAM_RETRY_BASE_MS` | `250` | 首次重试的退避基数（毫秒），之后按 2 倍递增 |
| `UPSTREAM_RETRY_MAX_MS` | `4000` | 单次退避的上限（毫秒） |
| `UPSTREAM_HEADER_TIMEOUT_MS` | `30000` | 流式请求等待上游响应头的上限（毫秒）；超时按上游超时处理并触发重试/熔断，`0` 关闭 |
| `UPSTREAM_BREAKER_THRESHOLD` | `5` | 同一 Provider 连续失败多少次后熔断；`0` 关闭熔断 |
| `UPSTREAM_BREAKER_COOLDOWN_MS` | `30000` | 熔断持续时间（毫秒），到期后放行一个探测请求 |
| `ACCESS_LOG_SKIP_PREFIXES` | `/free,/health` | 不写访问日志的路径前缀（逗号分隔）；请求 ID 仍会生成，设为空可记录所有请求 |
| `ACCESS_LOG_SAMPLE` | `1` | 成功请求（状态码 <400）的访问日志采样率，`N` 表示每 N 条记录 1 条；4xx/5xx 始终记录，`1` 表示全部记录。高 QPS 时设为 `10`~`50` 可显著减少 stdout 体积 |
| `TUNNEL_USAGE_SAMPLE` | `10` | `/free` 成功请求写入用量日志的采样率，`N` 表示每 N 条记录 1 条；错误请求始终记录 |
| `TUNNEL_COPY_BUFFER_KB` | `64` | `/free` 转发时可升级到的拷贝块大小（KiB，会被夹在 32 KiB~1 MiB 之间）。每条响应先使用 8 KiB 小块，只有读满小块时才升级到该值，因此空闲隧道只占 8 KiB；乘以并发隧道数即为常驻内存的大致上限，高带宽长连接部署可调到 `128`，配合 `GOMEMLIMIT` 使用 |
| `H2C_MAX_CONCURRENT_STREAMS` | `2048` | 每条 h2c/h2 连接向客户端公告的最大并发流数（连接级 SETTINGS，仅对新连接生效，修改需重启）。它不是按 API Config 配置的：一条连接上所有配置共用同一上限；超限的流会被 `REFUSED_STREAM`，由客户端重试，且每条流都可能占用上传缓冲与拷贝块 |
| `H2C_READ_FRAME_KB` | `64` | 服务端接受的最大 HTTP/2 帧（KiB，夹在 16~16384 之间）。小帧降低每连接读缓冲，大帧减少上传方向的帧头开销 |
| `H2C_STREAM_BUFFER_KB` | `1024` | 单条 HTTP/2 流的接收窗口（KiB，夹在 64~4095 之间）；高 BDP 链路可调大，内存按并发流数放大 |
| `H2C_CONNECTION_BUFFER_KB` | `2048` | 每条 HTTP/2 连接的接收窗口（KiB，夹在 64~4095 之间）；上传方向并发多时可调大 |
| `H2C_DISABLE_CLIENT_PRIORITY` | `false` | 是否关闭 RFC 9218 客户端优先级调度；packet 模式下大量等价小流可设为 `true` 减少调度开销 |
| `LISTEN_REUSEPORT` | `1` | 使用 SO_REUSEPORT 绑定的监听器数量（1~64）。大于 1 时内核把新连接分散到多个 accept 循环，适合高连接速率；不支持该选项的平台自动回退为 1 |
| `USAGE_HEADER_SNAPSHOTS` | `true` | 是否在用量日志中保存请求/上游 header 快照；设为 `false` 可减少 CPU 开销与数据库体积 |
| `LOG_RETENTION_DAYS` | `7` | 用量/审计日志保留天数；`0` 表示永久保留。周/月配额不依赖日志（见“配额与日志保留”），可以放心设短 |
| `LOG_CLEANUP_TIME` | `03:00` | 每日自动清理的本地时间（`HH:MM`）；进程启动时也会补跑一次，避免频繁重启错过清理 |
| `PUBLIC_BASE_URL` | 空 | AI 任务提示语里的回传/查询地址前缀，例如 `https://relay.example.com`；为空时按请求 `Host` 与 `X-Forwarded-Proto` 推导 |
| `AI_TASK_TOKEN_RATE_LIMIT` | `120` | 单个 AI 任务 token 每分钟允许的请求数；`0` 表示不限 |
| `AI_TASK_BODY_LIMIT_KB` | `2048` | AI 任务回传/评论接口的请求体上限（KB） |
| `SECRET_ENCRYPTION_KEY` | 空 | 32 字节 base64 密钥，优先级高于密钥文件；`openssl rand -base64 32` 可生成 |
| `SECRET_KEY_FILE` | `data/.secret-key` | 密钥文件路径；文件不存在时自动生成（权限 `0600`） |

示例：

```bash
PORT=8080 LOG_LEVEL=debug DATABASE_PATH=/var/lib/relay-api/gateway.db \
SECRET_KEY_FILE=/var/lib/relay-api/.secret-key ./relay-api
```

## 上游重试与熔断

`/v1/*` 的每次上游调用遇到可重试错误（网络错误、超时、408、429、5xx）时，会按 `UPSTREAM_MAX_RETRIES` 在同一路由上做指数退避重试：`UPSTREAM_RETRY_BASE_MS` 起步、逐次翻倍、`UPSTREAM_RETRY_MAX_MS` 封顶，并带 50%~100% 的随机抖动，避免并发请求在同一时刻集中重试。非可重试状态（400/401/403/404 等）不会重试，直接按上游状态码透传。

同一 Provider 连续失败 `UPSTREAM_BREAKER_THRESHOLD` 次后熔断 `UPSTREAM_BREAKER_COOLDOWN_MS`：期间该 Provider 的路由被直接跳过（有备用路由时自动走备用），到期后只放行一个探测请求，成功即恢复、失败则重新计时。所有路由都处于熔断状态时返回 `503 upstream_unavailable`（而不是 502），客户端可据此退避重试。

重试只发生在响应头返回之前，已经开始向客户端输出的 SSE 流不会被重放；客户端主动断开也不会被计入熔断失败次数。

## 配额与日志保留

日/周/月配额读取的是 `api_key_daily_usage`（按 `API Key + 本地日期` 汇总的小表），而不是 `usage_logs`：

- **日志清理不会影响周/月配额**。`LOG_RETENTION_DAYS` 只作用于用量/审计日志，可以按磁盘情况设成 3 天甚至更短。
- 每天 `LOG_CLEANUP_TIME` 清理日志后，内存配额计数器会被清空；下一次请求按日汇总重新加载“周/月基数 + 当日用量”。当日用量由内存计数器实时累加，热路径不查库。
- 汇总表保留 400 天（远大于 31 天的月窗口），首次升级会从最近 40 天的 `usage_logs` 自动回填一次（受当时的日志保留期限制）。
- `LOG_RETENTION_DAYS=0` 表示永久保留日志；手动清理接口也不会再把它当成“全部删除”。
- 日志按每批 1 万行分批删除，首次清理大表时不会长时间占住 SQLite 写连接。

## AI 任务平台

后台的 **AI Tasks** 页签先显示 AI 项目列表；点击项目的 **Details** 后从右侧抽屉查看该项目的任务列表，再打开任务详情、复制提示语或处理执行记录。抽屉和任务详情使用 Feather Icons 的 maximize/minimize 图标切换全屏/退出全屏，右上角提供关闭图标。任务状态：`0` 初始化、`1` 执行中、`2` 执行完成、`3` 已废弃、`4` 失败（执行器模式）。新建任务默认是 `0 - draft`，不会自动执行；在任务列表或详情点击 **Queue** 后才进入 `0 - queued`，由执行器认领。失败任务用 **Requeue** 重新排队并重置 attempts。

每个项目维护 `code`（例如 `AI-DEV`）、名称、项目目录和可选提示语模板。创建任务时自动生成：

- 任务前缀：`[AI-DEV#42]`
- 回传地址：`POST <PUBLIC_BASE_URL>/api/ai/tasks/42/results`
- 任务 token：`att_...`，放在 `Authorization: Bearer <token>` 中
- 完整的执行提示语（可在任务详情里预览/复制）

提示语模板占位符：`{{.ProjectCode}}`、`{{.ProjectName}}`、`{{.Workdir}}`、`{{.TaskID}}`、`{{.TaskPrefix}}`、`{{.TaskTitle}}`、`{{.TaskContent}}`、`{{.TaskStatus}}`、`{{.CallbackURL}}`、`{{.TaskURL}}`、`{{.CommentURL}}`、`{{.Token}}`、`{{.LastResult}}`、`{{.LastComment}}`。

### 回传接口

```bash
curl -X POST https://relay.example.com/api/ai/tasks/42/results \
  -H 'Authorization: Bearer att_...' \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: optional-unique-key' \
  -d '{"result":"改动摘要/测试结论","comment":"补充说明","score":95,"status":2}'
```

每次成功回传都会追加一条执行记录，可同时更新评论、分数和状态。`status` 只允许 AI 传 `1` 或 `2`；任务废弃由管理员操作。任务完成后如需继续，管理员可在详情里把状态改回 `1`，并复制带 `[PROJECT#ID]` 前缀的评论。

### 验证接口

验证 AI 复用同一个任务 token，通过 `/comments` 提交评论；该 token 仍只对绑定的任务有效。注意任务 token 本身同时具备回传能力，验证流程通过接口约定（`/comments` 只写评论并标记 `source=verifier`）实现，而不是单独的只读凭证。

```bash
curl https://relay.example.com/api/ai/tasks/42 \
  -H 'Authorization: Bearer att_...'

curl -X POST https://relay.example.com/api/ai/tasks/42/comments \
  -H 'Authorization: Bearer att_...' \
  -H 'Content-Type: application/json' \
  -d '{"comment":"验证通过","score":90}'
```

任务 token 只在任务范围内有效，不能跨任务查询；重置 token 后旧 token 立即失效。token 使用 `SecretBox` 加密存储，管理页可通过「Copy prompt」按需解密显示。

## AI 执行器

AI Tasks 支持独立的 `relay-executor` 进程执行任务。管理后台有独立的 **Executors** 页签：

- **New executor token**：为每台机器创建独立执行器记录和 `aex_` token，可分别配置模型/分组/传输。
- **Copy enrollment**：复制自动注册的完整启动命令和 `executor.json`，执行器首次启动时用 enrollment token 换取自己的 `aex_` token，并保存到本地 state file（默认权限 `0600`）。

```bash
# 构建执行器（服务端仍用 make build）
make build-executor

# 启动：授权参数可以指向本地文件
./relay-executor serve --config /etc/relay-executor/executor.json

# 也可以在命令行覆盖执行模型
./relay-executor serve --config /etc/relay-executor/executor.json \
  --model relay_proxy/deepseek-v4.1-flash-new
```

`executor.example.json` 是完整示例。关键配置：

- `server_url`：relay-api 地址。
- `enrollment_token` / `enrollment_token_file`：首次注册用；之后使用 state file 中的 `aex_` token。
- `group`：执行器分组，默认 `default`；只允许 `^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`。修改分组必须修改配置并重启执行器。
- `transport`：`h2`（默认，SSE over h2/h2c）、`websocket` 或 `poll`；`poll_interval` 默认 `5s`。
- `adapter`：`opencode`（默认）或 `codex`。Codex 适配器执行 `codex exec --json`，用 `codex exec resume <session>` 续接；会话 ID 取自 `thread.started` 事件。
- `model` / `opencode.model`：执行模型，opencode 与 codex 共用，例如 `relay_proxy/deepseek-v4.1-flash-new` 或 `gpt-6-luna`。也可以命令行传 `--model` 或环境变量 `RELAY_MODEL` / `OPENCODE_MODEL`；留空时 opencode 使用默认模型（免费模型可能有额度限制），codex 使用 `~/.codex/config.toml` 的默认模型。
- `codex.model`：可选，单独覆盖 codex 的模型（优先级高于顶层 `model`）；也可用 `CODEX_MODEL` 或命令行 `--model` 覆盖。
- `codex.sandbox`：新会话的沙箱策略，`read-only` / `workspace-write`（默认）/ `danger-full-access`。
- `codex.auto`：默认 `true`，等价于 `codex -a never exec`，不弹审批；设为 `false` 时空闲的非交互执行会拒绝审批请求，只适合只读任务。
- `codex.bypass_sandbox`：默认 `false`；设为 `true` 时使用 `--dangerously-bypass-approvals-and-sandbox`，仅限已外部隔离的环境。
- `codex.skip_git_repo_check`：默认 `true`，允许在非 Git 目录工作。
- `opencode.auto`：默认 `true`，对应 `opencode run --auto`；可设为 `false` 关闭自动批准。
- `workdir_root`：只允许执行该目录下的项目。

任务可指定 `executorGroup`（默认 `default`）和可选的具体 `executorId`。未指定执行器时由同组任意在线执行器认领；指定执行器时其分组必须与任务分组一致。执行器默认单并发，正在执行任务时不会领取新任务。

任务状态：`0` 初始化、`1` 执行中、`2` 完成、`3` 废弃、`4` 失败。执行器失败、租约过期或服务重启中断会进入 `4 - failed`，管理员可 **Requeue** 后重新执行。成功执行会保存 `sessionId`，同一执行器下次继续时自动使用 `opencode --session`。

执行器管理支持 Offline/Online、刷新授权码、查看在线/忙碌状态。Enrollment token 可设置有效期（默认永久），过期后注册返回 `403 enrollment_expired`。

### 执行器环境变量

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `AI_EXECUTOR_ENABLED` | `1` | 是否启用执行器控制面 |
| `AI_EXECUTOR_AUTO_REGISTER` | `1` | 是否允许自动注册 |
| `AI_EXECUTOR_ENROLL_TOKEN` | 空 | 覆盖自动生成的 enrollment token |
| `AI_EXECUTOR_ENROLL_EXPIRES_AT` | `0` | 环境变量 enrollment token 的过期时间（epoch ms，0=永久） |
| `AI_EXECUTOR_REGISTER_RATE_LIMIT` | `10` | 单 IP 每分钟注册次数 |
| `AI_EXECUTOR_ALLOWED_ADAPTERS` | `opencode,codex` | 自动注册允许的 adapter，逗号分隔 |
| `AI_EXECUTOR_DEFAULT_MODEL` | 空 | 生成执行器授权配置时写入的默认模型，例如 `relay_proxy/deepseek-v4.1-flash-new` |
| `AI_EXECUTOR_LEASE_SEC` | `120` | 任务租约时长 |
| `AI_EXECUTOR_HEARTBEAT_SEC` | `30` | 心跳间隔 |
| `AI_EXECUTOR_OFFLINE_SEC` | `90` | 超过多久无心跳视为离线 |
| `AI_EXECUTOR_CLAIM_WAIT_SEC` | `25` | HTTP 长轮询最长等待 |
| `AI_EXECUTOR_POLL_INTERVAL_MS` | `5000` | 默认轮询间隔 |
| `AI_EXECUTOR_TOKEN_RATE_LIMIT` | `600` | 单执行器每分钟请求上限 |
| `AI_EXECUTOR_BODY_LIMIT_KB` | `2048` | 执行器上报 body 上限 |
| `AI_EXECUTOR_OUTPUT_TAIL_KB` | `16` | 保存的输出摘要大小 |
| `AI_EXECUTOR_SSE_PING_SEC` | `15` | SSE ping 间隔 |

> 执行器会在宿主机运行 `opencode` / `codex`，请使用专用低权限用户/容器，限制 `workdir_root`；两者的自动批准默认开启（`opencode --auto`、`codex -a never`），未隔离环境建议在执行器配置中关闭，Codex 还应保持 `workspace-write` 或 `read-only` 沙箱。

## Provider 自定义 Header 与会话标识

在后台 Provider 的 `headers` 中填写 JSON 对象即可向上游追加请求头，值支持两种占位符：

- `${name}` / `${headers.name}`：取客户端同名请求头（大小写不敏感），例如 `${uuid}`。
- `${_ai_session}`：取本次请求解析出的用户标识。

用户标识按以下顺序解析：`x-opencode-session`、`x-ai-session`、`ai-session`、`x-session-id`、`session-id`、`x-user-id`、`user-id`、`x-client-id`、`client-id`、`x-uuid`、`uuid`、`x-user`、`user` 请求头；其次是请求体中的 `user` 或 `metadata.user_id`；都没有时使用客户端 IP 与 User-Agent 的哈希（32 位十六进制）。

示例：

```json
{
  "x-user-id": "${x-user-id}",
  "x-client-uuid": "${uuid}",
  "x-ai-session": "${_ai_session}"
}
```

## 推理内容回放（thinking / reasoning_content，可选）

DeepSeek V4 等 thinking 模式模型要求多轮对话时把上一轮的推理内容原样传回，否则上游直接 400：

```
The `reasoning_content` in the thinking mode must be passed back to the API.
The `content[].thinking` in the thinking mode must be passed back to the API.
```

OpenAI 格式的客户端（OpenCode、绝大多数 agent）不会把 `reasoning_content` 放进下一轮历史，所以**第一轮正常、第二轮开始报错**。

默认**关闭**，因为它是转发路径上唯一会改动请求体的行为。需要时在 Provider 上打开：编辑 Provider，勾选 `reasoning replay`（或 API `"reasoningReplay": true`）。

打开后：

- 响应返回的 `reasoning_content`（流式或非流式）会按 `Provider + 模型别名 + 会话标识 + 该轮正文/tool_call id` 记在内存里；
- 下一次请求里，客户端漏掉推理的 assistant 消息会被补上 `reasoning_content`；如果客户端用的是 `reasoning` 字段，会同时镜像一份 `reasoning_content`；
- 客户端已经带了推理时不覆盖；不支持推理的上游因为缓存里没有对应条目，永远不会被改写。

限制：

- 缓存是进程内的（2048 条 / 6 小时 TTL），重启或多实例部署后会失效，届时会退回上游原始的 400；
- 只对 `openai` / `compatible` Provider 生效；`anthropic` 类型走自己的请求转换，目前不透传 thinking 块；
- 会话标识来自上面的解析规则，客户端固定发送 `x-opencode-session` 之类的头能让回放更稳定。

## 路由概览

| 路径 | 鉴权 | 说明 |
| --- | --- | --- |
| `/` | 无 | 内嵌管理界面（静态资源） |
| `/health` | 无 | 健康检查，返回 `{"status":"ok"}` |
| `/v1/models`、`/v1/chat/completions` | API Key | OpenAI 兼容接口，受请求体大小限制 |
| `/open/*` | API Key | 非 AI 配置的 JSON 转发，按配置的 mount 挂载 |
| `/free/*` | 无（按配置内限额） | 公开的原始流式隧道，请求体直接透传 |
| `/admin/auth/*` | 登录会话 | 登录、登出、当前用户、改密、重置、用户管理 |
| `/admin/*` | 登录会话 / `ADMIN_TOKEN` | 统计、用量、日志、provider、模型、model-route、API Key、API 配置、AI 项目/任务、执行器与 enrollment |
| `/api/ai/tasks/{id}/...` | 任务 token | AI 任务查询、结果回传、状态更新、验证评论 |
| `/api/ai/executors/register` | Enrollment token | 执行器自动注册 |
| `/api/ai/executors/*` | 执行器 token | 认领、SSE/WebSocket、心跳、结果、失败、释放 |

`/free` 默认会把客户端的 `Authorization`、`Cookie` 等头过滤掉，不会转发给上游。如果上游需要调用方自己的凭据，在该 API 配置里勾选 **passthrough client headers**：开启后 `/free` 透传客户端请求头（`Host`、`Content-Length`、`Connection`、`Accept-Encoding` 等由传输层管理的头除外）。该选项只对 `/free` 生效，`/open` 始终不透传，避免把网关自己的 API Key 泄漏给上游。

`/free` 支持 HTTP/1.1 协议升级（WebSocket 等）：客户端带 `Connection: Upgrade` 和 `Upgrade` 时，网关会补回这两个头、强制用 HTTP/1.1 连接上游，并在收到 `101 Switching Protocols` 后把两个方向的原始字节对接起来（`Upgrade`/`Connection`/`Sec-WebSocket-Accept` 等握手头原样回传）。HTTP/2 客户端无法使用 `http.Hijacker`，会返回 `501 upgrade_unsupported`。

## 目录结构

```
.
├── main.go                  # 程序入口：装配中间件、路由、原生 h2c 服务与优雅退出
├── cmd/relay-executor/      # 独立执行器二进制入口
├── executor.example.json    # 执行器配置示例
├── go.mod / go.sum
├── deploy/relay-api.service # systemd 示例（LimitNOFILE / GOMEMLIMIT）
├── task.md                  # 原始任务说明
├── docs/ai-task-platform-plan.md # AI 任务平台详细方案与验收清单
├── internal/
│   ├── config/              # 环境变量解析、默认值与前向路由常量
│   ├── db/                  # SQLite 打开、迁移、建表与全部数据访问
│   │   ├── migrate.go       #   基线 schema（与参考实现保持一致，可复用旧库）
│   │   ├── resources.go     #   provider / model / api_key / api_config 读写
│   │   ├── ai_tasks.go      #   AI 项目 / 任务 / 执行记录
│   │   ├── routing.go       #   model-route 解析与优先级选择
│   │   ├── forward.go       #   前向配置与挂载查询
│   │   ├── usages.go        #   用量记录
│   │   └── stats.go         #   统计聚合与日志清理
│   ├── httperr/             # 统一 JSON 错误响应
│   ├── middleware/          # 管理员鉴权、API Key / 任务 token 鉴权、请求体限制、限流、请求日志
│   ├── providers/           # 上游 provider 适配（Chat Completions / Anthropic / Responses）
│   ├── router/              # 按模型名 + 优先级 + 故障转移选择上游
│   ├── routes/              # HTTP 处理函数：网关、聊天、转发、隧道、后台资源、登录、AI 任务
│   ├── taskprompt/          # AI 任务提示语模板与渲染
│   └── util/                # 密钥加密、登录挑战、SSE、SSRF 防护、路径模板、密码哈希等
├── web/                     # 内嵌前端（go:embed）
│   ├── embed.go
│   ├── index.html
│   ├── js/core|tabs/        # 前端模块（API 封装、鉴权、各后台页签）
│   ├── style/               # CSS
│   └── favicon.svg
└── data/                    # 运行时生成：SQLite 库、WAL 文件、.secret-key（已 gitignore）
```

## 开发

常用命令已固定在 `Makefile`（`make help` 查看全部目标）：

```bash
make build        # 静态编译到 ./relay-api
make run          # 本地启动（make run ENV="PORT=8080 LOG_LEVEL=debug"）
make all          # 编译 + 测试，提交前跑这个
make test         # 运行测试（make race 带竞态检测，make cover 出覆盖率报告）
make bench        # /free 拷贝循环与完整 handler 的基准测试
make vet fmt-check # 静态检查与格式检查
make clean        # 删除二进制与覆盖率文件
```

前端为原生 ES Module，无构建步骤；修改 `web/` 后重新 `go build` 即可生效。

### 发布打包

```bash
make release                          # 交叉编译全部平台到 dist/，并生成 SHA256SUMS
make release VERSION=v1.0.0           # 指定版本号（默认取 git describe，无 git 时回退 dev）
make release PLATFORMS="linux/amd64"  # 只构建指定平台
make clean-dist                       # 删除 dist/
```

默认平台为 linux / darwin / windows × amd64 / arm64，产物命名 `relay-api-<version>-<os>-<arch>`：Unix 打包为 `.tar.gz`，Windows 在有 `zip` 命令时打包为 `.zip`（否则回退 `.tar.gz`），并生成 `SHA256SUMS` 校验文件。版本号通过 `-ldflags "-X main.version=..."` 注入，启动日志会打印该版本号。

每个平台发布包都同时包含 `relay-api` 与 `relay-executor` 两个可执行文件，以及 `LICENSE` 与 `THIRD_PARTY_LICENSES`（三方依赖许可证原文，由 `make licenses` 从 `go.mod` 与模块缓存自动汇编，也可单独运行生成到 `dist/`）。

## 部署注意

- `CGO_ENABLED=0` 静态编译（SQLite 驱动为纯 Go 的 `modernc.org/sqlite`）
- 持久化 `DATABASE_PATH` 指向的目录，并同时保留 `SECRET_KEY_FILE`，二者需一起备份
- 访问日志经有界队列（8192 条）批量异步写入 stdout：攒到 64 KiB 或 **100 行**（先到者）即刷一批，最多等 200 ms；请求线程只入队，stdout 被阻塞时不会拖慢网站或 `/v1`，队列满的日志会被丢弃并在下一次落盘时输出 `dropped=N` 统计；请确保日志消费者（docker logs、面板、重定向文件）正常读取
- 默认 `LOG_LEVEL=warn`，访问日志按状态码分级：`2xx/3xx` 为 `INFO`、`4xx` 为 `WARN`、`5xx` 为 `ERROR`，因此默认只看到 4xx/5xx，不会输出正常请求；需要完整访问日志时设 `LOG_LEVEL=info`，高 QPS 再配合 `ACCESS_LOG_SAMPLE`（例如 `20`）对成功请求采样，4xx/5xx 始终保留。`/health` 与 `/free` 默认不写访问日志（可用 `ACCESS_LOG_SKIP_PREFIXES` 覆盖）；其中 `/free` 的失败会以 `tunnel request failed` 按 WARN/ERROR 单独记录，成功隧道保持静默。stdout 由部署环境负责轮转，容器建议限制 `json-file` 的 `max-size`/`max-file`，systemd 部署可交给日志驱动或 `logrotate`，否则无论应用侧怎么采样文件都会一直增长
- 仪表盘“今日”统计由内存计数器维护：启动时从 SQLite 预热一次，之后随用量写入实时递增，不会随着 `usage_logs` 变大而变慢；`/admin/stats` 默认不返回全量配置统计，脚本需要时加 `?full=1`。响应里的 `runtime` 字段暴露 `tunnel_active`、`copy_buffer_promotions`、`usage_dropped` 与 `http2_errors`，可直接判断隧道并发、拷贝块升级比例、用量队列丢弃和 HTTP/2 协议错误
- 服务器层刻意不设置 `WriteTimeout`/`ReadTimeout`（二者都是总时长限制，长连接 SSE 与 `/free` 隧道需要），改用 `SERVER_IDLE_TIMEOUT_MS` 回收请求间的空闲连接、`SEND_TIMEOUT_MS` 处理写不动的客户端；处理器内再用 `STREAM_IDLE_TIMEOUT_MS` 控制上游空闲
- 反向代理需允许长连接并关闭响应缓冲（Nginx 参考：`proxy_buffering off;`），否则流式响应会被缓冲

### 容量与资源上限

`/free` 隧道是公开的、长连接的，而且每条隧道同时占用**客户端 socket + 上游 socket**，所以容量瓶颈通常不是 CPU 而是资源：

- **文件描述符**：进程启动时会把软 `RLIMIT_NOFILE` 提到 `MAX_OPEN_FILES`（默认 65535，受硬上限约束）。硬上限本身来自部署环境，参考 `deploy/relay-api.service`：

  ```ini
  LimitNOFILE=65535
  # 容器则是：docker run --ulimit nofile=65535:65535 ...
  ```

  默认的 1024 软上限大约只能撑 500 条并发隧道，达到上限后 `accept()` 报 `EMFILE`，**包括 `/v1` 在内的所有新请求都会被拒绝**。
- **单条隧道的内存**：`copyAndFlush` 先取 8 KiB 小块，只有一次读满 8 KiB（说明上游还有大量数据排队）才升级到 `TUNNEL_COPY_BUFFER_KB`（默认 64 KiB）的大块，且升级后不再降级。大多数 XHTTP 短请求/慢速长连接始终停在 8 KiB，3000 条并发约 24 MiB；满载的大流量隧道才按 64 KiB 计（约 190 MiB 的上限），另有每条隧道的 goroutine 栈与 http2 流控缓冲。`H2C_MAX_CONCURRENT_STREAMS` 决定单连接最多能同时存在多少条这样的流，两者一起调大前先按并发数估算。
- **HTTP/2 并发流**：`H2C_MAX_CONCURRENT_STREAMS`（默认 2048）是**连接级** SETTINGS，不是按 API Config 配置的；它只影响新连接（改完需重启），超限的流返回 `REFUSED_STREAM` 由客户端重试。另外端到端并发还受上游那一跳公告的流数上限约束，一味调大入口上限可能只是把排队位置前移。接收窗口由 `H2C_STREAM_BUFFER_KB` / `H2C_CONNECTION_BUFFER_KB` 控制，上传型负载可分别调大后再压测。
- **堆上限**：建议给 Go 设置软上限 `GOMEMLIMIT`（约为容器内存的 60%~75%），否则运行时可能要等到约 2 倍活跃堆才 GC，突发缓冲很容易把内存顶爆：

  ```bash
  GOMEMLIMIT=1200MiB ./relay-api
  ```
- **`/free` 的默认限额**：新建配置默认 `streamTimeoutMs=300000`（5 分钟）与 `streamMaxBodyMb=8`；其中 `streamTimeoutMs` 是**空闲超时**而不是总时长——等待响应头的时间、客户端上传两次数据之间的间隔、以及响应体两次数据之间的间隔受它限制，持续有数据的长连接不会被强制断开。显式填 `0` 表示不限（旧库升级时会把历史配置里的 0 一次性改成这两个默认值，之后手动设 0 不会被覆盖）。没有超时的隧道在客户端/上游异常消失时会永久占住 fd 和缓冲，因此不建议把超时设为 0。
- **按客户端限并发**：代码里没有针对 `/free` 的按 IP 并发限制（该路径完全公开）。需要防风控时在前置 Nginx/HAProxy 上限制，例如：

  ```nginx
  limit_conn_zone $binary_remote_addr zone=free_conn:10m;
  location /free/ { limit_conn free_conn 200; proxy_buffering off; }
  ```
- **隔离**：如果 `/free` 的流量与 AI 中转不允许互相影响，最稳妥的做法是**同一个二进制起两个进程**（改 `PORT` 与 `DATABASE_PATH`），让 fd 与内存风险彻底分开。

## 许可证

本项目以 [MIT](LICENSE) 发布。

三方依赖均为宽松协议，与 MIT 兼容；再分发二进制或源码时需保留各自的版权声明与免责声明。版本以 `go.mod` 为准。

| 模块 | 协议 | 用途 |
| --- | --- | --- |
| `golang.org/x/crypto` | BSD-3-Clause | bcrypt 密码哈希、登录挑战的 nacl/box |
| `github.com/coder/websocket` | ISC | 执行器 WebSocket 传输 |
| `modernc.org/sqlite` | BSD-3-Clause | 纯 Go SQLite 驱动；内嵌的 SQLite 本体为 Public Domain |
| `modernc.org/libc`、`modernc.org/mathutil`、`modernc.org/memory` | BSD-3-Clause | 间接依赖（`modernc.org/sqlite` 使用） |
| `golang.org/x/sys` | BSD-3-Clause | Linux/macOS 上设置 `SO_REUSEPORT`（`LISTEN_REUSEPORT`）；其余为间接依赖 |
| `golang.org/x/text` | BSD-3-Clause | 间接依赖 |
| `github.com/google/uuid`、`github.com/remyoudompheng/bigfft` | BSD-3-Clause | 间接依赖 |
| `github.com/dustin/go-humanize`、`github.com/mattn/go-isatty`、`github.com/ncruces/go-strftime` | MIT | 间接依赖 |

前端为原生 ES Module、无构建步骤，不含第三方运行时依赖；`web/` 下的代码随本项目一并按 MIT 发布。
