# inote

个人 Markdown 记事本：Go 服务端（SQLite + 内嵌 Web 编辑器 + S3 备份）与纯 Rust 原生桌面客户端，多端自动同步。

> **当前状态：MVP v1 实现完成。** 服务端（REST + 同步 API + Web 编辑器 + S3 备份/恢复）、Web 前端、Rust 同步核心/CLI/桌面应用（egui + wgpu）均已实现并通过自动化测试；已提供 E2E 与恢复演练脚本。范围与验收清单见 [需求文档](./docs/requirements.md)。

## 已确认的关键决策

| 主题 | 决策 |
|---|---|
| 桌面端 | 纯 Rust 原生 GUI（`egui/eframe + wgpu`），不使用 WebView；macOS 优先 |
| 服务端 | Go 单二进制，SQLite（纯 Go 驱动，WAL），内嵌 CodeMirror 6 Web 编辑器 |
| 同步 | 服务端 `seq` 游标增量同步 + `revision` 乐观并发 + `op_id` 幂等 + 冲突副本 + tombstone 软删除 |
| 用户模型 | 单用户 + 访问令牌（桌面端 Bearer / Web HttpOnly 签名 Cookie） |
| 范围 | 标准 MVP：Markdown 编辑/预览、文件夹、标签、全文搜索、自动同步、Web 编辑器；不含附件、多人协作、版本历史 |
| 备份 | `VACUUM INTO` 一致性快照 → gzip + SHA-256 → S3 兼容存储；按日/周/月保留；CLI 恢复与演练 |

## 目录结构

```
inote/
├── docs/                       # 需求、架构、API、同步协议、备份恢复、部署运维
├── server/                     # Go 服务端
│   ├── cmd/inote-server/       # serve / version / backup run / restore
│   ├── internal/
│   │   ├── config/             # 环境变量解析与校验
│   │   ├── store/              # SQLite（WAL、迁移、FTS5 trigram/LIKE 回退）
│   │   ├── syncer/             # bootstrap / pull / push 幂等与冲突语义
│   │   ├── httpapi/            # REST、会话/CSRF、同步、备份 API、静态资源
│   │   ├── backup/             # S3 快照、调度、保留策略、恢复
│   │   ├── clock/ buildinfo/
│   │   └── web/                # go:embed server/web/dist
│   └── web/                    # TypeScript + Vite + CodeMirror 6 Web 编辑器（源码与 dist）
├── desktop/                    # Rust workspace
│   └── crates/
│       ├── inote-core/         # 同步核心：本地 SQLite、outbox、HTTP、冲突合并
│       ├── inote-cli/          # 无头同步/诊断 CLI
│       └── inote-app/          # egui 原生桌面应用
├── scripts/
│   ├── e2e.sh                  # 真实服务端 + 两个 CLI 客户端的同步 E2E
│   ├── restore-drill.sh        # S3 备份/恢复演练（需 S3 或 MinIO 端点）
│   └── package-macos.sh        # 生成 dist/inote.app 与 dist/inote-server
└── README.md
```

## 快速开始

前置：Go 1.24+、Node 20+（仅改 Web 前端时需要）、Rust 稳定版（`rustup`，`~/.cargo/bin` 加入 `PATH`）。

```bash
# 1. 构建服务端（单二进制，已内嵌 Web 编辑器）
cd server && go build -o inote-server ./cmd/inote-server && cd ..

# 2. 启动服务端（最小配置）
INOTE_TOKEN="$(openssl rand -hex 32)" ./server/inote-server serve
# 浏览器打开 http://localhost:8080/ ，输入同一令牌登录 Web 编辑器

# 3. 构建并运行桌面端
cd desktop && cargo run -p inote-app
# 首次启动自动弹出设置：填写服务器地址与访问令牌（令牌存入 macOS 钥匙串）
```

完整环境变量、HTTPS 反代（Caddy / Nginx）、systemd、备份/恢复与故障排查见 [部署与运维](./docs/deployment.md)。

## 文档

- [需求文档](./docs/requirements.md)：目标、范围、功能需求（FR）、非功能需求（NFR）、验收清单
- [架构设计](./docs/architecture.md)：服务端/桌面端模块、线程模型、数据表、部署、测试策略、风险
- [API 契约](./docs/api.md)：认证、错误码、数据对象、REST / 同步 / 备份接口、限制与 CLI
- [同步协议](./docs/sync-protocol.md)：游标、游标前移规则、冲突矩阵、Bootstrap 合并、幂等与重试、测试矩阵
- [备份与恢复](./docs/backup-restore.md)：S3 配置、快照格式、调度、保留策略、恢复步骤、失败处理、演练验收
- [部署与运维](./docs/deployment.md)：构建产物、环境变量、反代示例、备份/恢复操作、桌面端打包、故障排查

## 验证命令

```bash
# 服务端（Go）
cd server && go vet ./... && go test -count=1 ./... && go test -race -count=1 ./...

# Web 编辑器（TypeScript）
cd server/web && npm run typecheck && npm test -- --run && npm run build

# 桌面端（Rust）
cd desktop && cargo fmt --all -- --check \
  && cargo clippy --workspace --all-targets -- -D warnings \
  && cargo test --workspace

# 端到端（真实 Go 服务端 + 两个 CLI 客户端；覆盖首次同步、增量、冲突副本、删除、401 保留 outbox）
./scripts/e2e.sh

# 恢复演练（需配置 INOTE_S3_*；无 S3 环境时退出码 2 并给出提示）
INOTE_S3_BUCKET=... ./scripts/restore-drill.sh

# macOS 打包
./scripts/package-macos.sh   # 产出 dist/inote.app 与 dist/inote-server
```

## 实现摘要

- **服务端**：`net/http` 标准库路由；Bearer 常量时间校验 + HMAC-SHA256 签名 Cookie（`HttpOnly` `SameSite=Strict`，写请求要求 `X-Inote-Request: 1`）；登录失败按 IP 限流；统一 JSON 错误信封与 404/405；请求体限制；`VACUUM INTO` 一致性快照、gzip + SHA-256、S3 元数据与保留策略、后台调度与启动补跑、恢复校验与 `--force` 旧库备份。FTS5 trigram 不可用时自动回退 `LIKE`（接口不变）。
- **Web 编辑器**：CodeMirror 6 + markdown-it + DOMPurify；三栏布局、编辑/分栏/预览、800ms 防抖自动保存（串行化避免 base_revision 竞争）、409 冲突对话框（保留为副本 / 放弃并加载最新 / 远端已删除处理）、备份面板与轮询、浅色/深色/跟随系统、窄屏适配；产物通过 `go:embed` 内嵌。
- **桌面端**：`inote-core` 与 UI 解耦，实现同步协议全部场景（bootstrap 保守合并、outbox 合并与在途冻结、冲突副本、幂等重试、409 游标失效合并、删除传播）；`inote-app` 为 egui/eframe + wgpu 三栏原生界面，系统字体加载（PingFang SC / Songti SC / Menlo）、Markdown 语法高亮、原生预览渲染、⌘N/⌘K/⌘⇧F/⌘S/⌘R/⌘E/⌘\/⌘, 快捷键、快速打开、冲突/远端删除非阻塞提示、设置与连接测试、主题切换。
- **已知边界**：真实 AWS S3 / MinIO 签名与网络行为未做在线集成测试（fake S3 单测 + 本地 S3 兼容端点恢复演练脚本已提供）；桌面端中文 IME 候选窗与 10 万字输入流畅度属于需要人工在 macOS 上验收的项目（见需求文档验收清单）。
