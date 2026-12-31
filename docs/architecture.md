# 架构设计（MVP v1）

> 关联文档：[需求文档](./requirements.md) · [API 契约](./api.md) · [同步协议](./sync-protocol.md) · [备份恢复](./backup-restore.md)

## 1. 总览与原则

`inote` 由两个可交付物组成：

1. **`inote-server`**：单个 Go 二进制，内嵌 Web 编辑器静态资源，使用 SQLite 存储，提供 REST/同步 API、认证、S3 备份调度与恢复 CLI。
2. **桌面客户端**：纯 Rust 原生应用（`inote-app` + `inote-core`），本地 SQLite 存储，离线优先，启动即同步。

设计原则：

- **服务端集中定序**：同步正确性依赖服务端单调递增的 `seq` 与每篇笔记的 `revision`，不依赖各端时钟。
- **绝不静默丢数据**：冲突、删除与编辑竞争、服务端回滚恢复都以保留内容为第一优先级。
- **UI 线程不做慢事**：网络、SQLite 写入、同步计算均在 worker 线程；UI 线程只渲染与编辑。
- **单一写入路径**：Web CRUD 与同步 push 共用同一 store 事务层，保证每次变更都写入 `changes` 日志。
- **简单可运维**：服务端单进程 + SQLite + 单二进制；备份是自包含快照，不依赖复杂基础设施。
- **可替换边界**：桌面同步核心与 UI 解耦，若 `egui` 体验不达标可在检查点更换 GUI 框架而不重写同步逻辑。

## 2. 系统上下文

```
┌────────────────────────┐        HTTPS / HTTP         ┌──────────────────────────────┐
│ 桌面客户端 (macOS)      │ ──────────────────────────> │ 反向代理 (Caddy/Nginx, 可选)  │
│ Rust + egui/eframe     │                             └──────────────┬───────────────┘
│  ├─ inote-app (UI)     │                                            │
│  ├─ inote-core (同步)   │                                            ▼
│  └─ 本地 SQLite + outbox │                             ┌──────────────────────────────┐
└────────────────────────┘                             │ inote-server (Go 单二进制)    │
                                                        │  ├─ HTTP API + 会话/Cookie   │
┌────────────────────────┐        HTTPS / HTTP         │  ├─ 内嵌 Web 编辑器 (embed)   │
│ 浏览器                 │ ──────────────────────────> │  ├─ sync/store (SQLite WAL)  │
│ Web Markdown 编辑器     │                             │  └─ backup 调度器             │
└────────────────────────┘                             └───────┬──────────────┬────────┘
                                                               │              │
                                                               ▼              ▼
                                                    data/inote.db      S3 / MinIO / R2
                                                    (SQLite WAL)       (gzip 快照)
```

- 桌面端只主动向服务端发起出站请求，不监听端口。
- 服务端是唯一写入中心；Web 端在线读写，桌面端离线读写本地并在联网时同步。
- 备份是服务端到 S3 的单向定时上传；恢复由运维人员停服后使用 CLI 执行。

## 3. 技术栈

| 层 | 选型 | 说明 |
|---|---|---|
| 服务端语言 | Go（当前稳定版） | 标准库 `net/http` 路由与中间件，减少依赖 |
| SQLite (服务端) | `modernc.org/sqlite` | 纯 Go，无 CGO，便于交叉编译；WAL + `busy_timeout` |
| SQLite (桌面端) | `rusqlite`（`bundled` feature） | 自带 SQLite，避免系统版本差异 |
| S3 | AWS SDK for Go v2 (`s3`) | 支持自定义 Endpoint、path-style（MinIO/R2） |
| Web 编辑器 | TypeScript + Vite + CodeMirror 6 + markdown-it + DOMPurify | 源码高亮、分栏预览、HTML 清洗；构建产物 `go:embed` |
| 桌面 GUI | `egui / eframe + wgpu` | 纯 Rust 原生，无 WebView |
| HTTP 客户端 | `reqwest`（`blocking` + `rustls`）或等效纯 Rust TLS | 避免 OpenSSL 平台依赖 |
| Markdown (桌面) | `pulldown-cmark` + 自绘 egui 预览 | 标题/列表/引用/代码块/表格/任务列表/链接 |
| 本地存储 | `rusqlite` + WAL | 写入和同步在 worker 线程 |
| 其他 Rust 依赖 | `serde` / `serde_json`、`uuid`(v7)、`time`/`chrono`、`fontdb`、`keyring`、`sha2`、`thiserror`/`anyhow`、`tracing` | 以实际 stable 版本为准 |
| 打包 | Go 单二进制；桌面端 `cargo-packager` | macOS `.app`（dmg 可选） |
| 测试 | Go `testing` + `httptest`；Rust 单测 + `egui_kittest` + `inote-cli` E2E | 见第 8 节 |

> 版本策略：不追求前沿版本；以当前工具链 stable 为准并在 `go.mod` / `Cargo.lock` 固定。

## 4. 服务端架构

### 4.1 包结构

```
server/
├── cmd/inote-server/
│   └── main.go                 # 子命令: serve(默认) / backup run / restore / version
├── internal/
│   ├── config/                 # 环境变量解析、校验、默认值
│   ├── store/                  # SQLite 打开/迁移、notes、changes、sync_ops、search、backup_runs
│   ├── syncer/                 # bootstrap / pull / push 业务与冲突判定（在写事务内）
│   ├── httpapi/                # 路由、中间件、处理器、错误封装、会话 Cookie
│   ├── backup/                 # 快照、gzip、SHA-256、S3 上传、保留策略、调度器、恢复
│   ├── web/                    # go:embed 静态资源 + SPA 回退；Web 端只调 REST API
│   └── clock/                  # 可注入时钟（测试保留策略/时间戳）
├── migrations/                 # 内嵌 SQL 迁移文件，按版本顺序执行
├── web/                        # 前端源码（Vite/TS），构建产物输出到 internal/web/dist
└── go.mod
```

### 4.2 分层约束

- `httpapi` **不直接写 SQL**；所有读写通过 `store` / `syncer` / `backup`。
- Web CRUD 与同步 push 必须复用同一组 store 写方法（例如 `store.CreateNote`、`store.UpdateNote`、`store.SoftDeleteNote`）；这些方法在同一事务中更新 `notes`、写入 `changes`。
- 冲突判定集中在 `syncer`，避免 REST 与 sync 两套语义漂移。
- `backup` 只依赖 `store` 提供的一致性快照接口与 S3 客户端接口（接口化便于 fake 测试）。

### 4.3 并发与 SQLite

- 启动迁移后设置：`journal_mode=WAL`、`busy_timeout=5000`、`foreign_keys=ON`、`synchronous=NORMAL`。
- 所有写事务通过进程内互斥锁串行化，事务内使用 `BEGIN IMMEDIATE`；读操作可并发。
- 每个写操作在一个事务内完成，同时更新 `notes`、插入 `changes`（以及必要的 `sync_ops`）。
- 同步 push 的每个 op 独立事务（请求内按顺序处理）；不要求整批原子。
- 备份快照通过专用连接执行 `VACUUM INTO`（短时间数据库操作），压缩与 S3 上传在事务外完成，不长期占用写锁。
- SQLite 文件位于 `INOTE_DATA_DIR`（默认 `./data/inote.db`）；数据目录必须可写。

### 4.4 表结构摘要

实际 DDL 由迁移文件定义；逻辑结构如下。

| 表 | 关键列 | 说明 |
|---|---|---|
| `schema_migrations` | `version`, `applied_at` | 迁移版本 |
| `notes` | `id PK`, `title`, `body`, `folder`, `tags_json`, `created_at`, `updated_at`, `revision`, `deleted` | 当前状态；`deleted=1` 为 tombstone（内容清空） |
| `changes` | `seq INTEGER PRIMARY KEY AUTOINCREMENT`, `note_id`, `revision`, 笔记快照列, `recorded_at` | 每次被接受的变更追加一行完整快照；pull 的数据源 |
| `sync_ops` | `op_id PK`, `note_id`, `response_json`, `created_at` | push 幂等：重复 `op_id` 直接返回缓存结果 |
| `settings` | `key PK`, `value` | 服务端内部设置（如上次成功备份时间） |
| `backup_runs` | `id PK`, `trigger`, `status`, `object_key`, `size_bytes`, `sha256`, `started_at`, `finished_at`, `deleted_objects`, `message` | 备份任务记录（`running/succeeded/failed`） |
| `notes_fts`（虚拟表） | `title`, `body` | FTS5 trigram 分词；短查询回退 `LIKE`（见 4.6） |

`changes` 在 MVP 中不压缩；每次变更保存完整快照，换取游标语义简单可靠。后续如需压缩，必须同时引入 `cursor_expired` 处理与 bootstrap 流程（协议已预留）。

### 4.5 请求处理链

```
HTTP 请求
  → RequestID / 访问日志 / panic 恢复
  → 安全响应头
  → 请求体大小限制 (MaxBytesReader)
  → 路由
      ├─ /healthz（免鉴权）
      ├─ /api/v1/session（登录，限流）
      └─ /api/v1/*（Bearer 或 Cookie 鉴权；Cookie 写请求校验 X-Inote-Request: 1）
  → 处理器（解析/校验）→ syncer/store/backup
  → JSON 响应 / 统一错误结构
```

- 服务器设置 `ReadHeaderTimeout`、`ReadTimeout`、`WriteTimeout`（如 60s）、`IdleTimeout`（如 120s）；备份触发为异步 API，不受上传耗时影响。
- 静态 Web 资源由 `internal/web` 提供；非 `/api` 的未知前端路径回退到 `index.html`（SPA）。

### 4.6 搜索

- 中文搜索不能依赖默认 FTS5 `unicode61` 分词；统一采用 FTS5 `trigram` 分词支持子串匹配（中文、英文、混合）。
- 查询长度 ≥ 3 个 Unicode 字符走 FTS5；1–2 个字符回退 `LIKE '%q%' ESCAPE '\'`（标题/正文）。
- `q` 按字面量处理（转义 FTS 语法字符），不让用户输入被解释为 FTS 操作符。
- 排除 `deleted=1` 的笔记；按 `updated_at DESC, id ASC` 排序。
- 实测若当前 `modernc.org/sqlite` 构建不支持 trigram，则 MVP 全部回退 `LIKE`（个人数据规模可接受），接口不变。桌面端本地搜索采用相同策略。

### 4.7 认证与会话

- 访问令牌来自 `INOTE_TOKEN` 或 `INOTE_TOKEN_FILE`；启动时校验非空，计算 SHA-256 摘要用于常量时间比较；明文不落盘、不进日志。
- Bearer 请求：`Authorization: Bearer <token>`；失败 401 `unauthorized`。
- Web 登录：`POST /api/v1/session` 校验令牌后签发 Cookie：
  - 值：`base64url(exp).base64url(HMAC-SHA256(key, "inote-session:"+exp))`，`key = HMAC-SHA256(token, "inote-session-key-v1")`。
  - 属性：`HttpOnly; Path=/; SameSite=Strict; Max-Age=<INOTE_SESSION_TTL>`；`INOTE_SECURE_COOKIE=true` 时加 `Secure`。
  - 令牌轮换自动使旧会话失效。
- Cookie 认证的 `POST/PUT/DELETE`（登录除外）要求 `X-Inote-Request: 1`，缺失返回 403 `forbidden`。
- 登录失败按 IP 做内存限流（例如 1 分钟 5 次失败 → 429 + `Retry-After`）。

### 4.8 备份子系统

- **调度器**：启动时检查 `settings.last_backup_success_at`，超过间隔则触发启动补跑；之后按 `INOTE_BACKUP_INTERVAL` 检查并触发。进程内互斥确保同一时刻只有一个备份。
- **执行流程**：创建 `backup_runs` 行（`running`）→ `VACUUM INTO` 临时快照 → gzip → SHA-256 → S3 `PutObject`（带元数据）→ 按保留策略列举并删除过期对象 → 更新 `backup_runs` 与 `settings`。任一步失败记录 `failed` 与错误摘要，不删除已有备份。
- **启动清理**：服务启动时把遗留 `running` 记录改为 `failed`（`interrupted by restart`）。
- **恢复**：独立 CLI 流程，不经过 HTTP 服务；详见 [backup-restore.md](./backup-restore.md)。
- 代码通过 `S3API` 小接口（Put/Get/Head/List/Delete）隔离 SDK，便于内存 fake 测试。

### 4.9 配置（环境变量）

| 变量 | 默认值 | 说明 |
|---|---|---|
| `INOTE_ADDR` | `:8080` | 监听地址 |
| `INOTE_DATA_DIR` | `./data` | 数据目录（DB 文件 `inote.db`） |
| `INOTE_TOKEN` / `INOTE_TOKEN_FILE` | 无（必填其一） | 访问令牌；必须且只能设置一个，都未设置或同时设置均拒绝启动；建议 ≥32 字节随机值 |
| `INOTE_SESSION_TTL` | `720h` | Web 会话有效期 |
| `INOTE_SECURE_COOKIE` | `false` | HTTPS 部署时设为 `true` |
| `INOTE_LOG_LEVEL` | `info` | 日志级别 |
| `INOTE_S3_BUCKET` | 空 | 为空则禁用备份 |
| `INOTE_S3_PREFIX` | `inote/` | 对象键前缀，规范化为以 `/` 结尾 |
| `INOTE_S3_REGION` | `us-east-1` | S3 区域 |
| `INOTE_S3_ENDPOINT` | 空 | 自定义 Endpoint（MinIO/R2） |
| `INOTE_S3_PATH_STYLE` | `false` | MinIO 通常设为 `true` |
| `INOTE_S3_ACCESS_KEY_ID` / `INOTE_S3_SECRET_ACCESS_KEY` | 空 | 为空时使用 AWS SDK 默认凭据链 |
| `INOTE_S3_SSE` | 空 | 可选服务端加密，如 `AES256` |
| `INOTE_BACKUP_INTERVAL` | `24h` | 备份间隔 |
| `INOTE_BACKUP_ON_START` | `true` | 启动时补跑过期备份 |
| `INOTE_BACKUP_KEEP_DAILY` | `7` | 最近 N 天每天保留 1 份 |
| `INOTE_BACKUP_KEEP_WEEKLY` | `4` | 最近 N 周每周保留 1 份 |
| `INOTE_BACKUP_KEEP_MONTHLY` | `6` | 最近 N 个月每月保留 1 份 |
| `INOTE_BACKUP_TIMEOUT` | `10m` | 单次备份超时 |

> 令牌文件方式便于 systemd/Docker secrets；文件权限应为 `0600`。

## 5. 桌面端架构

### 5.1 Cargo workspace 结构

```
desktop/
├── Cargo.toml                 # workspace
└── crates/
    ├── inote-core/            # 无 UI：模型、本地 SQLite、outbox、HTTP 客户端、同步引擎、配置
    │   └── src/{models,db,outbox,client,sync,config,error}.rs
    ├── inote-cli/             # 无头同步/诊断/E2E：sync-once、show-status（内部工具，也可给用户排障）
    └── inote-app/             # egui UI
        └── src/
            ├── main.rs        # eframe 启动、字体、主题
            ├── app.rs         # 顶层状态、命令/事件处理
            ├── worker.rs      # 后台线程桥接（发送 Command、接收 Event、request_repaint）
            ├── state.rs       # UI 内存状态、缓存、弹层
            └── ui/
                ├── sidebar.rs
                ├── note_list.rs
                ├── editor.rs       # TextEdit + 高亮 layouter + undo
                ├── preview.rs      # pulldown-cmark → egui 渲染
                ├── command_palette.rs
                ├── settings.rs
                └── theme.rs
```

依赖方向：`inote-app → inote-core`；`inote-cli → inote-core`；`inote-core` 不依赖 `egui`。UI 不直接访问网络或写本地库。

### 5.2 线程与数据流

```
UI 线程 (egui/eframe, 60fps)
  │  Command (channel)                         ▲ Event (channel + request_repaint)
  ▼                                            │
worker 线程（独占本地 SQLite 写连接 + HTTP 客户端 + 同步状态机）
  ├─ 处理：LoadInitial / CreateNote / SaveDraft / DeleteNote / Search / SyncNow / UpdateSettings
  ├─ 写事务：notes + outbox + local_seq
  ├─ 同步：bootstrap / pull / push（阻塞 HTTP，带超时）
  └─ 发事件：Snapshot / SearchResults / SyncStatus / ConflictNotice / Errors
```

- **UI 线程**：只做绘制、输入、轻量 Markdown 预览解析（防抖）与本地内存编辑缓冲；不执行 SQLite 写或网络请求。
- **worker 线程**：启动时加载配置与数据；拥有写连接；串行处理命令与同步周期。HTTP 使用 `reqwest::blocking`，连接超时 5s，请求总超时 20s。
- **通知 UI**：worker 通过 `egui::Context` 的 repaint 句柄在事件到达时唤醒重绘；UI 通过 `try_recv` 批量消费事件。
- **事件风暴控制**：搜索输入 150–200 ms 防抖后发送 `Search`；编辑在内存中即时生效，UI 500 ms 防抖后发送 `SaveDraft`；worker 在本地保存后 1.5 s 防抖触发同步。
- **关闭**：窗口关闭前 flush 未保存草稿（发送保存命令并等待确认，带超时），然后优雅关闭 worker 与数据库。

### 5.3 编辑器实现要点

- 使用 `egui::TextEdit::multiline` 作为文本输入基础（成熟的光标/选区/IME 支持），通过自定义 `layouter` 做 Markdown 语法着色（标题、强调、代码、链接、引用、列表标记等按偏移着色）。
- 撤销/重做：使用/实现基于快照的 undo 栈，按输入停顿合并；`⌘Z` / `⇧⌘Z` 可配置按键。
- 预览：`pulldown-cmark` 解析为事件流，自绘 egui 组件；代码块、表格、任务列表、引用块单独样式；链接点击用系统浏览器打开；外链图片 MVP 显示为链接/占位（不做下载缓存）。
- 预览解析在输入后防抖 150–300 ms 执行，避免长文档每帧解析。
- 字体：启动时通过 `fontdb` 查找系统字体；macOS 优先 `PingFang SC`（正文/UI），并配置拉丁字体回退与等宽字体回退（代码块）。不默认打包大型 CJK 字体；若系统缺字则启动时记录告警。
- **风险验证（阶段 0 spike）**：中文 IME 组合输入、粘贴、撤销重做、10 万字输入与滚动；不通过则在检查点评估 GPUI/iced（保持 `inote-core` 不变）。

### 5.4 界面信息架构

- **侧边栏**：同步状态区（状态点、最后同步时间、立即同步按钮）、全部笔记、未分类、文件夹列表、标签列表、设置入口。
- **笔记列表**：搜索框、新建按钮、虚拟滚动列表项（标题、摘要、更新时间、文件夹/标签小标记）；当前选中高亮。
- **编辑区顶栏**：标题输入、文件夹/标签编辑入口、编辑/分栏/阅读切换、保存状态。
- **主体**：分栏时左编辑右预览；阅读模式仅预览；聚焦模式下可隐藏侧边栏/列表。
- **状态与提示**：同步错误在状态区展示并可重试；冲突副本创建后用非阻塞 toast/提示告知用户副本标题；设置页校验服务地址与令牌（提供“测试连接”）。
- **视觉方向**：参考 Typora/Obsidian/Bear 的克制排版——清晰的三栏层级、留白充足的编辑排版、低饱和中性色、大标题与可读行宽；具体视觉规范在实现阶段由 UI 设计环节细化。

### 5.5 本地存储与配置

- 数据目录（macOS）：`~/Library/Application Support/inote/`（使用 `directories` 解析跨平台路径）。
  - `inote.db`：本地 SQLite（WAL）。
  - `config.json`：非敏感设置（`server_url`、`sync_interval_sec`、主题、编辑模式等）。
  - `logs/`：滚动日志（不记录正文与令牌）。
- 令牌存 macOS Keychain（`keyring` crate，service `inote`，account 固定为 `sync-token`）。
- 本地表：
  - `notes`：服务端同构字段 + `dirty INTEGER` + `local_seq INTEGER`（每次本地编辑递增，用于判断发送期间是否有更新编辑）。
  - `outbox`：`op_id PK`、`note_id UNIQUE`、`base_revision`、`snapshot_json`、`local_seq`、`created_at`；每篇笔记至多一个待推送操作。
  - `meta`：`cursor`、`last_sync_at`、`needs_bootstrap` 等。
  - `notes_fts`：本地搜索（策略同服务端）。
- 本地编辑和 outbox 更新在同一事务内完成；崩溃后从 SQLite 恢复待推送队列。

### 5.6 桌面端同步核心

同步状态机、冲突矩阵、outbox 处理、服务端回滚后的保守合并规则统一写在 [sync-protocol.md](./sync-protocol.md)。`inote-core` 将其实现为可单测的 `SyncEngine`，UI 只消费状态与事件。

## 6. 数据与同步摘要

- 服务端权威顺序：`seq`（全局变更序号，pull 游标）与 `revision`（单笔记版本）。
- 所有笔记内容写入不可变 `changes` 快照；客户端按 `seq` 顺序拉取并事务性推进游标。
- 推送以 `base_revision` 做乐观并发；不匹配返回冲突，由客户端保留本地为冲突副本。
- `op_id` 提供推送幂等；重复请求返回原始结果。
- 删除采用 tombstone，MVP 不清理；`changes` 日志不清理（后续版本再引入压缩与 `cursor_expired`）。
- 客户端游标领先服务端（例如服务端恢复到较早备份）时，Pull 返回 `409 cursor_invalid`；客户端执行 bootstrap 保守合并，本地内容以冲突副本/新笔记保留。

## 7. 部署拓扑与运维

### 7.1 推荐部署（公网/云服务器）

```
Internet ──HTTPS(443)──> Caddy/Nginx ──HTTP(127.0.0.1:8080)──> inote-server
                                                             ├── /var/lib/inote/inote.db
                                                             └── S3 私桶
```

- `inote-server` 只监听回环地址，由反向代理终止 TLS；设置 `INOTE_SECURE_COOKIE=true`。
- 数据目录放在持久卷；单实例运行（SQLite 不支持多实例并发写）。
- 令牌与 S3 凭据通过环境变量/secret 文件注入，不写进镜像。
- 备份由服务端直接上传 S3；恢复时先停服务，再执行 `inote-server restore`。

### 7.2 家庭/局域网部署

- 可直接监听 `:8080` 使用 HTTP；仍建议设置访问令牌。若使用 HTTPS，按 7.1 配置。

### 7.3 日志

- 服务端使用 `log/slog` 结构化日志输出到 stderr（Docker/systemd 收集）。
- 桌面端写入滚动日志文件；默认 `info`，可配置 `debug`。
- 禁止记录：笔记标题/正文、访问令牌、Cookie、S3 密钥、完整请求体。

## 8. 测试与质量策略

### 8.1 服务端

- **store 单测**：迁移、CRUD、revision 递增、tombstone、搜索（含中文与短查询）、并发写入串行化。
- **syncer 单测 / 集成**：bootstrap、pull 分页、push 幂等重试、并发冲突、删除冲突、游标边界、cursor 领先/过期；用 `httptest` 覆盖认证、CSRF、错误结构、请求体上限。
- **backup 单测**：fake S3 + fake clock 覆盖对象键、上传失败、保留策略（日/周/月/跨月/时区）、启动补跑、恢复校验（哈希/压缩/完整性/旧库备份）；MinIO 集成作为可选手动/CI 任务。
- **竞态**：`go test -race ./...` 作为质量门槛（可用时）。

### 8.2 桌面端

- **inote-core**：临时目录 SQLite + 本地测试 HTTP 服务（或 wiremock 类库）覆盖全部同步场景矩阵；崩溃恢复（重新打开数据库重试 outbox）。
- **inote-cli E2E**：脚本启动真实 Go 服务端（临时数据目录 + 测试令牌），用 `inote-cli sync-once` 模拟两个客户端完成首次同步、增量、离线冲突、删除冲突、响应丢失重试、服务端恢复后合并。
- **UI**：`egui_kittest` 覆盖列表筛选、快捷键、设置校验、冲突提示等组件逻辑；macOS 手工验收清单覆盖 IME、长文档、主题、窗口缩放。
- **静态检查**：`cargo fmt --check`、`cargo clippy --workspace --all-targets -- -D warnings`。

### 8.3 E2E 与恢复演练脚本（实现阶段提供）

- `scripts/e2e.sh`：构建并启动服务端，运行 `inote-cli` 场景测试。
- `scripts/restore-drill.sh`：启动服务端 → 写入测试笔记 → 触发备份到 MinIO/fake 端点（或使用集成环境）→ 停服 → 恢复 → 校验内容与完整性。
- 合并门槛：`go test ./...`、`go vet ./...`、`cargo test --workspace`、`cargo clippy ...` 全绿；涉及 API/同步/备份的改动必须补测试。

## 9. 风险与应对

| 风险 | 影响 | 应对 |
|---|---|---|
| egui 中文 IME / 撤销重做 / 长文档体验不达标 | 核心体验失败 | 阶段 0 先做编辑器 spike 实测；`inote-core` 与 UI 解耦；不达标时检查点评估 GPUI/iced，不推翻同步层 |
| 自绘 Markdown 语法高亮与预览工作量大 | 进度与观感风险 | 先实现最小可用语法集，按 checkpoint 迭代；预览解析与渲染分层，便于替换/增强 |
| 冲突逻辑分支多，易漏数据 | 数据丢失 | 用同步协议矩阵驱动表驱动测试；所有冲突分支先写测试；本地事务保证原子性 |
| SQLite 锁竞争 / 备份阻塞写 | 请求变慢或失败 | WAL + `busy_timeout` + 写互斥；快照短事务，上传在事务外；错误可重试 |
| 服务端回滚恢复导致客户端游标领先 | 同步卡死或误删本地数据 | `cursor_invalid` 显式协议 + bootstrap 保守合并；不静默清空本地 |
| S3 兼容性差异（R2/MinIO 路径风格、region） | 备份失败 | 抽象 `S3API`；支持自定义 Endpoint/path-style；fake + MinIO 双重验证 |
| FTS5 trigram 在纯 Go SQLite 构建中不可用 | 中文搜索异常 | 启动时自检/测试覆盖；不可用则回退 `LIKE`，接口与业务不变 |
| 字体缺失（CJK）导致方块字 | 中文界面不可用 | `fontdb` 系统字体匹配 + 启动告警；必要时后续打包开源 CJK 字体子集 |
| 范围膨胀（附件、协同、版本历史） | MVP 延期 | 需求文档第 6 节明确排除，变更走检查点确认 |

## 10. 实现批次（与需求范围对应）

1. **文档与契约**：本组文档评审确认（当前阶段）。
2. **服务端基础 + 同步 API**：config/store/syncer/httpapi + 测试。
3. **Web 编辑器 + 备份恢复**：前端、embed、S3 调度与 CLI、恢复演练。
4. **桌面同步核心 + UI**：`inote-core` / `inote-cli` E2E、egui 界面、macOS 手动验收。
5. **打包与收尾**：`.app`、部署/恢复文档、全量质量门槛与最终验收。

每个批次结束设置人工检查点；未通过检查点不进入依赖该能力的后续实现。

> 实现状态（MVP v1）：批次 1–5 的代码与自动化测试已完成；`scripts/e2e.sh`、`scripts/restore-drill.sh`、`scripts/package-macos.sh` 已提供；部署与运维说明见 [deployment.md](./deployment.md)。
