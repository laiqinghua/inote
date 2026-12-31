# 部署与运维（MVP v1）

> 面向日常使用与运维：构建产物、环境变量、HTTPS 反向代理、备份与恢复步骤、故障排查。契约细节见 [API 契约](./api.md)、[备份与恢复](./backup-restore.md)，桌面端结构见 [架构设计](./architecture.md)。

## 1. 构建产物

| 产物 | 构建命令 | 说明 |
|---|---|---|
| 服务端单二进制 | `cd server && go build -o inote-server ./cmd/inote-server` | 内嵌 Web 编辑器（`server/web/dist` 通过 `go:embed` 打包）；纯 Go，无 CGO |
| 桌面端（开发运行） | `cd desktop && cargo run -p inote-app` | 需要 Rust 1.89+（当前验证 1.101） |
| 桌面端 macOS `.app` | `scripts/package-macos.sh` | 产出 `dist/inote.app` 与 `dist/inote-server`（release 构建，ad-hoc 签名） |
| 无头同步 CLI | `cd desktop && cargo build -p inote-cli` | 诊断/E2E：`sync-once`、`show-status`、`notes ...` |
| Web 编辑器 | `cd server/web && npm ci && npm run build` | 生成 `server/web/dist/`；改动前端后需重新构建再编译 Go 二进制 |

前置要求：Go 1.24+（当前验证 1.26）、Node 20+（当前验证 26）、Rust 稳定版（`rustup` 安装后 `PATH` 包含 `~/.cargo/bin`）。

## 2. 服务端启动与配置

最小启动：

```bash
INOTE_TOKEN="$(openssl rand -hex 32)" ./inote-server serve
```

服务监听 `:8080`，数据库位于 `./data/inote.db`，Web 编辑器位于 `http://<host>:8080/`（浏览器输入同一访问令牌登录）。启动时自动执行 SQLite 迁移并检测 FTS5 trigram 支持。

### 2.1 环境变量

服务端与 CLI（`backup run`、`restore`）读取同一组环境变量。

| 变量 | 默认值 | 说明 |
|---|---|---|
| `INOTE_ADDR` | `:8080` | HTTP 监听地址 |
| `INOTE_DATA_DIR` | `./data` | 数据目录（`inote.db` 所在位置，自动创建） |
| `INOTE_TOKEN` | — | 访问令牌；与 `INOTE_TOKEN_FILE` **必须且只能设置一个** |
| `INOTE_TOKEN_FILE` | — | 从文件读取令牌（去除首尾空白/换行） |
| `INOTE_SESSION_TTL` | `720h` | Web 会话有效期（Go duration，正数） |
| `INOTE_SECURE_COOKIE` | `false` | 通过 HTTPS 访问时设为 `true`（Cookie 加 `Secure`） |
| `INOTE_LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error`；日志为结构化 JSON 输出到 stderr |
| `INOTE_S3_BUCKET` | 空 | 设置后启用 S3 备份；留空则备份接口返回 `backup_disabled` |
| `INOTE_S3_PREFIX` | `inote/` | 对象键前缀（自动规范化为单尾斜杠） |
| `INOTE_S3_REGION` | `us-east-1` | 区域 |
| `INOTE_S3_ENDPOINT` | 空 | 自定义 S3 兼容端点（MinIO / R2 等） |
| `INOTE_S3_PATH_STYLE` | `false` | 路径风格寻址（MinIO 通常为 `true`） |
| `INOTE_S3_ACCESS_KEY_ID` / `INOTE_S3_SECRET_ACCESS_KEY` | 空 | 显式凭据；留空使用 AWS 默认凭据链（实例角色等） |
| `INOTE_S3_SSE` | 空 | 服务端加密方式（如 `AES256`） |
| `INOTE_BACKUP_INTERVAL` | `24h` | 定时备份间隔（正数） |
| `INOTE_BACKUP_ON_START` | `true` | 启动时若无历史成功记录或已到期则立即补跑 |
| `INOTE_BACKUP_KEEP_DAILY` | `7` | 保留天数（UTC 日） |
| `INOTE_BACKUP_KEEP_WEEKLY` | `4` | 保留周数（ISO 周） |
| `INOTE_BACKUP_KEEP_MONTHLY` | `6` | 保留月数（日历月） |
| `INOTE_BACKUP_TIMEOUT` | `10m` | 单次备份/恢复超时 |

可选环境变量（启动日志与 `GET /api/v1/meta` 可见）：`INOTE_LOG_LEVEL`。禁止在日志或配置中写入令牌与 S3 密钥。

### 2.2 最小 S3 配置示例

```bash
INOTE_S3_BUCKET=my-inote-backups \
INOTE_S3_REGION=ap-east-1 \
INOTE_S3_PREFIX=inote/ \
INOTE_BACKUP_INTERVAL=12h \
  ./inote-server serve
```

MinIO / R2 需同时设置 `INOTE_S3_ENDPOINT` 与（MinIO）`INOTE_S3_PATH_STYLE=true`。

## 3. HTTPS 反向代理（推荐拓扑）

单实例部署：`inote-server` 只监听回环地址，由 Caddy/Nginx 终止 TLS 并转发。设置 `INOTE_SECURE_COOKIE=true`。

### 3.1 Caddy（自动证书）

```caddyfile
notes.example.com {
    encode zstd gzip
    reverse_proxy 127.0.0.1:8080
}
```

### 3.2 Nginx

```nginx
server {
    listen 443 ssl http2;
    server_name notes.example.com;

    ssl_certificate     /etc/letsencrypt/live/notes.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/notes.example.com/privkey.pem;

    client_max_body_size 20m;   # 需覆盖 /sync/push 的 16 MiB 上限

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_read_timeout 70s;
    }
}
```

运行环境：

```bash
INOTE_ADDR=127.0.0.1:8080 \
INOTE_DATA_DIR=/var/lib/inote \
INOTE_TOKEN_FILE=/etc/inote/token \
INOTE_SECURE_COOKIE=true \
  /usr/local/bin/inote-server serve
```

- 数据目录放在持久卷；SQLite 单机单实例，**不要**多副本同时写同一数据库。
- 服务端只信任单一反向代理后的真实客户端 IP 用于登录限流时，请确认代理覆盖 `X-Forwarded-For`。
- 桌面端在设置中填写 `https://notes.example.com` 与同一访问令牌。

### 3.3 systemd 单元示例

```ini
[Unit]
Description=inote server
After=network-online.target

[Service]
User=inote
EnvironmentFile=/etc/inote/inote.env
ExecStart=/usr/local/bin/inote-server serve
Restart=on-failure
RestartSec=3

[Install]
WantedBy=multi-user.target
```

### 3.4 健康检查

`GET /healthz`（无需鉴权）返回 `200 {"status":"ok",...}`；数据库不可用时返回 `503`。适合用于容器/负载均衡探活。

## 4. 备份与恢复操作

备份由服务端直接上传到 S3，对象键形如 `<prefix>backups/YYYY/MM/DD/inote-YYYYMMDDTHHMMSSZ-<id8>.db.gz`，附带 `sha256`、`schema-version`、`app-version`、`created-at` 元数据。完整规范与失败处理见 [backup-restore.md](./backup-restore.md)。

### 4.1 手动备份

服务运行中（推荐，异步返回 202，结果见 `GET /api/v1/backups/{id}`）：

```bash
curl -sS -X POST https://notes.example.com/api/v1/backups/run \
  -H "Authorization: Bearer $INOTE_TOKEN"
```

停服或 cron 方式（同步执行并输出 BackupRun JSON，`status=succeeded` 时退出码 0）：

```bash
INOTE_DATA_DIR=/var/lib/inote INOTE_S3_BUCKET=my-inote-backups \
  inote-server backup run
```

Web 编辑器侧边栏「云端备份」可查看启用状态、保留策略与记录，并触发立即备份（S3 未配置时按钮禁用并说明原因）。

### 4.2 恢复（必须先停服）

```bash
# 1. 停止服务
sudo systemctl stop inote

# 2. 选择最新备份或指定对象键恢复；--force 覆盖已有目标并保留 <target>.bak-<时间戳> 旧库副本
INOTE_S3_BUCKET=my-inote-backups INOTE_S3_REGION=ap-east-1 \
  inote-server restore --from-s3 latest --to /var/lib/inote/inote.db --force

# 3. 校验输出 JSON 摘要（schema_version / live_notes / deleted_notes / latest_seq）
# 4. 启动服务
sudo systemctl start inote
```

恢复步骤：下载 → 校验元数据 SHA-256 → 解压 → `PRAGMA integrity_check` → 必需表存在 → schema 版本不高于当前程序 → 原子替换（并处理 `-wal`/`-shm`）。任何校验失败都不会改动现有数据库。

> 恢复后客户端本地游标可能领先服务端，下次同步会收到 `409 cursor_invalid` 并自动执行保守合并：本地较新内容以冲突副本/新笔记保留，不静默丢数据。

### 4.3 保留策略

默认保留「最近 7 个 UTC 日 + 最近 4 个 ISO 周 + 最近 6 个日历月」各自最新的对象并集；只处理 `<prefix>backups/` 下符合命名规则的键，不触碰其他对象。将某项设为 `0` 可禁用该档。

### 4.4 恢复演练

`scripts/restore-drill.sh`（可选，配合本地 MinIO 或 S3 端点）覆盖：启动服务 → 写入笔记 → 触发备份 → 停服 → `restore --force` → 校验笔记数量与内容一致。没有 S3 环境时，`backup` 与 `restore` 的全部失败路径由 `go test ./internal/backup/...` 中的 fake S3 测试覆盖。

## 5. 桌面端使用与打包

- 首次启动若未配置：自动弹出设置，填写服务器地址与访问令牌（令牌保存到 macOS 钥匙串 `inote` / `sync-token`，不写入 `config.json`）。
- 配置文件与本地库位于 `~/Library/Application Support/inote/`（`inote.db`、`config.json`、`logs/`）。
- 环境变量覆盖（便于排障/便携运行）：`INOTE_SERVER_URL`、`INOTE_TOKEN`、`INOTE_DATA_DIR`，或命令行 `--data-dir`、`--token`（内存令牌，不写钥匙串）。
- 打包：`scripts/package-macos.sh` 生成 `dist/inote.app`（`LSUIElement` 未设置，常规 Dock 应用；菜单栏「inote」退出）。
- 未签名/未公证的应用首次打开需在「系统设置 → 隐私与安全性」允许；脚本已做 ad-hoc 签名。

### 5.1 无头 CLI 排障

```bash
# 单次同步（输出 JSON 报告：bootstrap/pull/push/冲突副本/待推送数）
inote-cli --server https://notes.example.com --token "$TOKEN" --data-dir ~/inote-debug sync-once

# 本地状态（游标、最后同步时间、待推送、需要 bootstrap）
inote-cli --data-dir ~/inote-debug show-status

# 离线创建/修改后同步
inote-cli --data-dir ~/inote-debug notes create --title "标题" --body-file note.md --folder work
inote-cli --data-dir ~/inote-debug sync-once
```

## 6. 故障排查

| 现象 | 可能原因 | 处理 |
|---|---|---|
| 启动报 `INOTE_TOKEN` 相关错误 | 两个令牌变量都没设或同时设置 | 仅设置 `INOTE_TOKEN` 或 `INOTE_TOKEN_FILE` 之一；令牌不能为空 |
| Web 登录返回 401 | 令牌错误 | 使用与服务端相同的令牌；连续 5 次失败会 429，等待 `Retry-After` |
| Web 写操作返回 403 `forbidden` | 缺少 `X-Inote-Request: 1`（客户端问题）或代理剥离了自定义头 | 检查反代是否透传请求头；官方前端会自动带上 |
| 登录成功后仍提示未登录 | HTTPS 下未设置 `INOTE_SECURE_COOKIE=true`，或反代未透传 `Set-Cookie` | 设置环境变量；确认 `client_max_body_size` 与头透传 |
| `/api/v1/notes` 搜索短词行为不同 | SQLite 构建不含 FTS5 trigram 时自动回退 `LIKE` | 正常回退，接口不变；启动日志 `fts_trigram` 字段可确认 |
| 备份接口返回 `503 backup_disabled` | 未设置 `INOTE_S3_BUCKET` | 配置 S3 环境变量后重启 |
| 备份返回 `409 backup_in_progress` | 已有运行中的备份 | 等待当前任务完成 |
| 备份记录 `failed` | S3 凭据/端点/权限/网络/S3 初始化失败 | 查看 `message`（已脱敏）与结构化日志；用 `inote-server backup run` 复现 |
| 恢复报 schema 过新 | 备份来自更新版本的服务端 | 升级服务端程序后再恢复 |
| 恢复报哈希/完整性/缺表 | 对象损坏或非备份文件 | 更换 `--from-s3` 指定的对象重试；现有数据库未被改动 |
| 桌面端同步状态「认证失败」 | 令牌被轮换或填写错误 | 设置中更新令牌；本地待推送数据保留 |
| 桌面端同步状态「离线」 | 网络不可达/超时/5xx | 自动按 1s→2s→4s…上限 60s 退避重试；恢复后自动补传 |
| 桌面端显示「同步失败」 | 400/413 等阻断错误（版本不兼容/字段超限） | 查看错误详情，修正后点「重试」；本地数据与 outbox 保留 |
| 同步后出现「冲突副本」 | 本地与服务端并发修改同一笔记 | 预期行为：双方内容均保留，一侧进入新副本；无数据丢失 |
| 同步后本地内容仍在但服务端笔记变旧 | 服务端从备份恢复，客户端执行了保守合并 | 本地较新内容成为冲突副本/新笔记重新推送 |
| 中文显示为方块 | 系统缺少 CJK 字体（`fontdb` 未找到） | 安装任意中文字体；启动日志会告警 |
| 数据库被锁 / 启动失败 | 同一数据目录被多个进程同时写，或磁盘满/权限不足 | 确认单实例；检查数据目录权限（含 `-wal`/`-shm` 文件） |
| 日志排查 | 服务端 stderr 输出结构化 JSON（`request` 事件含 method/path/status/duration_ms） | 服务端日志不记录正文、令牌、Cookie、S3 密钥 |

## 7. 质量门槛

```bash
# 服务端
cd server && go vet ./... && go test -count=1 ./... && go test -race -count=1 ./...

# Web 编辑器
cd server/web && npm run typecheck && npm test -- --run && npm run build

# 桌面端
cd desktop && cargo fmt --all -- --check \
  && cargo clippy --workspace --all-targets -- -D warnings \
  && cargo test --workspace

# 端到端（真实 Go 服务端 + 两个 CLI 客户端）
./scripts/e2e.sh
```
