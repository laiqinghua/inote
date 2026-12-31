# S3 备份与恢复（MVP v1）

> 状态：已实现（MVP v1），实现以本文档为准。环境变量总表见 [架构设计](./architecture.md) 4.9 与 [部署与运维](./deployment.md)；备份 API 与 CLI 接口见 [API 契约](./api.md) 第 9、11 节。

## 1. 目标、假设与非目标

### 1.1 目标

- 服务端定时把 SQLite 数据库的一致性快照上传到 S3 / S3 兼容存储（AWS S3、MinIO、Cloudflare R2 等）。
- 按日 / 周 / 月保留策略自动清理旧快照，避免无限增长。
- 提供可验证的恢复流程与 CLI：下载、校验、解压、完整性检查、原子替换、保留旧库。
- 备份失败不影响服务端正常读写；不删除已有可用备份。
- 恢复后的数据库可被服务端正常启动并自动迁移。

### 1.2 假设

- 单实例服务端；SQLite 文件位于 `INOTE_DATA_DIR`。
- 运维人员可停止服务并执行 CLI；恢复是人工操作，不在线自动切换。
- S3 凭据具备对指定前缀的 Put/Get/List/Delete 权限；桶建议私有。
- 笔记量在个人使用规模（万级笔记、数据库数百 MB 以内）；快照通常很小。

### 1.3 非目标（v1）

- 时间点恢复（PITR）/ WAL 持续归档；RPO 由备份间隔决定（默认 24h）。
- 客户端加密（快照仅 gzip 压缩，**未加密**；依赖 S3 传输 TLS、桶权限与可选 SSE）。
- 多目标复制、跨区域容灾、自动在线恢复、备份浏览 UI。
- 增量备份/块级去重。

## 2. 配置

备份仅在配置了 `INOTE_S3_BUCKET` 时启用。启用后相关环境变量：

| 变量 | 默认值 | 说明 |
|---|---|---|
| `INOTE_S3_BUCKET` | 空 | 为空则禁用备份 |
| `INOTE_S3_PREFIX` | `inote/` | 对象键前缀；规范化：去首尾 `/` 后补一个 `/` |
| `INOTE_S3_REGION` | `us-east-1` | S3 区域（R2 常用 `auto`） |
| `INOTE_S3_ENDPOINT` | 空 | 自定义 Endpoint；为空使用 AWS 默认 |
| `INOTE_S3_PATH_STYLE` | `false` | MinIO 通常为 `true` |
| `INOTE_S3_ACCESS_KEY_ID` / `INOTE_S3_SECRET_ACCESS_KEY` | 空 | 为空时使用 AWS SDK 默认凭据链（环境/文件/实例角色等） |
| `INOTE_S3_SSE` | 空 | 可选服务端加密，如 `AES256` |
| `INOTE_BACKUP_INTERVAL` | `24h` | 备份间隔，正时长 |
| `INOTE_BACKUP_ON_START` | `true` | 启动时距上次成功备份超过间隔则补跑 |
| `INOTE_BACKUP_KEEP_DAILY` | `7` | 最近 N 天每天保留最新 1 份；0 表示关闭该层 |
| `INOTE_BACKUP_KEEP_WEEKLY` | `4` | 最近 N 周每周保留最新 1 份；0 关闭 |
| `INOTE_BACKUP_KEEP_MONTHLY` | `6` | 最近 N 个月每月保留最新 1 份；0 关闭 |
| `INOTE_BACKUP_TIMEOUT` | `10m` | 单次备份/恢复下载总超时 |

配置示例（MinIO 本地/自建）：

```bash
INOTE_S3_BUCKET=inote-backups
INOTE_S3_PREFIX=inote/
INOTE_S3_REGION=us-east-1
INOTE_S3_ENDPOINT=http://127.0.0.1:9000
INOTE_S3_PATH_STYLE=true
INOTE_S3_ACCESS_KEY_ID=minioadmin
INOTE_S3_SECRET_ACCESS_KEY=change-me
INOTE_BACKUP_INTERVAL=24h
```

配置示例（AWS S3，使用实例角色/默认凭据链，不写静态密钥）：

```bash
INOTE_S3_BUCKET=my-private-inote-backups
INOTE_S3_PREFIX=inote/
INOTE_S3_REGION=ap-southeast-1
INOTE_S3_SSE=AES256
```

- 启动校验：`INOTE_BACKUP_INTERVAL` 必须 > 0；保留数量非负；前缀规范化后为空时使用 `inote/`。S3 配置错误不会阻止服务启动，但备份运行会失败并在 `backup_runs.message` 记录原因。
- 未配置桶时：`/api/v1/meta` 的 `features.s3_backup=false`；`POST /backups/run` 返回 `503 backup_disabled`；调度器不启动。

## 3. 快照格式与对象命名

### 3.1 对象键

```
<PREFIX>backups/YYYY/MM/DD/inote-YYYYMMDDTHHMMSSZ-<run-id-8>.db.gz
```

示例：

```
inote/backups/2026/12/30/inote-20261230T080000Z-3f9a1c2b.db.gz
```

- 日期与时间均取自**备份开始时间**（UTC），`run-id-8` 为 `backup_runs.id` 前 8 位十六进制（小写），保证同一秒内唯一。
- 保留策略只识别并管理符合以下 basename 规则的对象：`^inote-(\d{8}T\d{6}Z)-[0-9a-f]{8}\.db\.gz$`（位于 `<PREFIX>backups/` 下）；其它对象永不删除。

### 3.2 内容

对象为 SQLite 数据库快照的 gzip 压缩流，不额外打包。快照包含全部服务端表（`notes`、`changes`、`sync_ops`、`settings`、`backup_runs`、`schema_migrations`、搜索索引等），可独立恢复。

- Content-Type：`application/gzip`。
- 对象元数据（S3 user metadata / `PutObject` Metadata）：
  - `sha256`：**gzip 文件**的 SHA-256（小写十六进制）
  - `schema-version`：生成快照时的迁移版本号
  - `app-version`：生成快照的服务端版本
  - `created-at`：备份开始时间（RFC 3339 UTC）
- 配置 `INOTE_S3_SSE` 时，上传请求附带对应服务端加密参数。
- 哈希针对最终上传字节（gzip 后）；恢复时先对下载字节校验 SHA-256，再解压与检查 SQLite。

## 4. 备份执行流程

```
触发（startup / scheduled / manual / cli）
  → 获取进程内备份互斥锁（已有任务运行则：手动 API 返回 409；调度跳过等待下一次检查）
  → 创建 backup_runs 行（status=running, started_at=now）
  → 创建临时目录
  → VACUUM INTO <tmp>/snapshot.db          （一致性快照；不直接复制 db 文件）
  → 对 snapshot.db 执行 PRAGMA quick_check  （必须为 ok）
  → gzip 压缩到 <tmp>/snapshot.db.gz，同时计算 SHA-256 与大小
  → S3 PutObject（Key、Metadata、Content-Type、SSE）
  → 保留策略清理旧对象（列对象 → 计算保留集 → 删除多余对象）
  → 更新 backup_runs: status=succeeded, object_key, size_bytes, sha256, finished_at, deleted_objects
  → 更新 settings.last_backup_success_at = finished_at
  → 清理临时目录
```

失败处理：

- 任一步失败：`backup_runs.status=failed`，`message` 记录脱敏后的错误摘要（不含凭据），`finished_at` 为失败时间；清理临时目录。
- 上传成功前不执行保留清理（避免旧备份被删而新备份不可用）。
- `last_backup_success_at` 只在成功后更新。
- 备份互斥锁为进程内；`cli` 方式与守护进程共享数据库，但进程间无共享锁，运维上应避免同时运行（守护进程运行期间优先使用管理 API）。

### 4.1 快照一致性

- 使用专用 SQLite 连接执行 `VACUUM INTO '<tmp>/snapshot.db'`，得到包含已提交事务的一致快照，不受 WAL 中未 checkpoint 数据影响，也不阻塞普通读。
- 快照生成在写事务外、耗时短；gzip 与 S3 上传在事务外完成，不持有数据库写锁。
- 临时快照文件权限 `0600`；结束后无论成功失败都删除。

### 4.2 定时调度

- 调度器在服务启动且 S3 启用时启动：
  1. 启动时把数据库中遗留的 `running` 记录标记为 `failed`（`message="interrupted by restart"`）。
  2. 若 `INOTE_BACKUP_ON_START=true` 且不存在成功备份，或 `now - last_backup_success_at >= INOTE_BACKUP_INTERVAL`，立即异步触发 `startup` 备份。
  3. 之后周期性检查（可用 1 分钟粒度 ticker）：当 `now - last_backup_success_at >= INOTE_BACKUP_INTERVAL` 时触发 `scheduled` 备份；若已有任务运行则跳过本次检查。
- 成功后 `last_backup_success_at` 前移，下一次到期时间为 `last_backup_success_at + INOTE_BACKUP_INTERVAL`。
- 时间来源通过可注入时钟获取（便于测试）；持久化时间统一 UTC。
- 服务优雅退出：取消正在执行的备份上下文；临时文件清理；该 run 记录为失败（或下次启动按遗留 `running` 处理）。已完整上传的对象不会被标记清理。

### 4.3 手动触发

- Web / API：`POST /api/v1/backups/run` → 创建 `running` 记录并异步执行，返回 `202`；通过 `GET /backups/{id}` 或列表轮询结果。同一时间只允许一个备份任务，否则 `409 backup_in_progress`。
- CLI：`inote-server backup run` 同步执行一次并等待结束，输出 `BackupRun`（建议 JSON），成功退出码 0、失败非 0；适用于停服状态或外部 cron（此时不要再让守护进程同时调度备份）。

## 5. 保留策略

### 5.1 规则

以保留策略执行时刻的 UTC 日期为基准：

1. **日保留（daily）**：最近 `KEEP_DAILY` 个自然日（含今天），每天保留时间戳最新的 1 个对象。
2. **周保留（weekly）**：最近 `KEEP_WEEKLY` 个 ISO 周（周一为周首，含本周），每周保留时间戳最新的 1 个对象。
3. **月保留（monthly）**：最近 `KEEP_MONTHLY` 个自然月（含本月），每月保留时间戳最新的 1 个对象。
4. 保留集合为以上三者的并集，外加本次刚上传的对象。
5. 删除前缀下符合命名规则、但不在保留集合中的对象。

补充：

- 某层数量为 0 时跳过该层；全部为 0 时仅保留刚上传的新对象（仍会被保留）。
- 同一对象可能同时被多层选中，只保留一份。
- 所有日期/周/月边界按 UTC 计算；对象时间使用对象键中的 `YYYYMMDDTHHMMSSZ` 时间戳（不依赖 S3 LastModified）。
- 删除仅限符合 3.1 命名规则的对象；其它前缀/其它命名对象不触碰。
- 列举必须分页（`ListObjectsV2` continuation token），直到列举完毕。
- 清理成功后 `backup_runs.deleted_objects` 记录实际删除成功数量；若列举或删除失败：
  - 不影响本次备份成功状态（快照已安全上传）；
  - `message` 记录清理告警；
  - 下次备份时再次尝试清理。
- 例：`daily=7, weekly=4, monthly=6` 时，最近 7 天每天一份、7 天前到 4 周内每周一份、4 周前到 6 个月内每月一份。

### 5.2 并发与安全

- 保留清理只在成功上传新对象后执行，并由备份互斥锁串行化。
- S3 桶开启版本控制时，删除会生成删除标记；建议同时配置合理的非当前版本过期策略，避免存储无限增长（属于部署建议，不由应用管理）。

## 6. 恢复流程

### 6.1 前置条件

- **停止 `inote-server` 服务**（避免恢复过程中有进程写入目标库）。
- 环境变量（至少 S3 配置）与服务端一致；具备读取/列举/下载权限。
- 目标路径所在目录可写，磁盘空间足够（至少为快照解压后大小 + 旧库大小）。
- 目标已存在时必须显式传 `--force`。

### 6.2 命令

```bash
# 恢复最新备份
inote-server restore --from-s3 latest --to /var/lib/inote/inote.db

# 恢复指定对象
inote-server restore --from-s3 inote/backups/2026/12/30/inote-20261230T080000Z-3f9a1c2b.db.gz \
  --to /var/lib/inote/inote.db --force
```

- `--from-s3 latest`：列举 `<PREFIX>backups/` 下符合命名规则的对象，按对象键中时间戳取最新（时间戳相同则按键降序）。
- `--from-s3 <object_key>`：必须位于配置的前缀下且匹配命名规则，否则报错退出；精确使用指定对象。
- 恢复过程临时文件放在目标文件所在目录（保证与目标同一文件系统，支持原子 rename），权限 `0600`，结束清理。

### 6.3 恢复步骤

```
1. 校验参数：目标存在且无 --force → 报错退出；创建/检查父目录
2. 解析对象：latest 列举选择，或校验指定 key
3. 下载对象到临时文件（超时受 INOTE_BACKUP_TIMEOUT 约束）
4. 计算下载字节 SHA-256，与对象元数据 sha256 比较
   - 元数据缺失或哈希不一致 → 失败，目标不变
5. gzip 解压到临时 db 文件
6. 校验 SQLite：
   - PRAGMA integrity_check 必须返回单行 "ok"
   - 必需表存在（notes/changes/sync_ops/settings/backup_runs/schema_migrations）
   - 读取 schema 版本：必须 ≤ 当前程序支持的最新迁移版本（旧库允许，启动时自动迁移）
   - 任一失败 → 失败退出，目标不变
7. 落盘：
   - 目标不存在：fsync 临时库，rename 到目标，fsync 父目录
   - 目标存在（--force）：
       a. 生成备份名 <target>.bak-<YYYYMMDDTHHMMSSZ>（冲突时追加序号）
       b. 将现有 <target> 及可能存在的 <target>-wal、<target>-shm 一并重命名到该备份名对应文件
       c. rename 临时库到 <target>，fsync 父目录
       d. 若 c 失败：尽力把旧库及 sidecar 移回原位后报错
8. 输出摘要（JSON）：
   { "ok": true, "object_key": "...", "sha256": "...", "target": "...",
     "backup_of_previous": "...|null", "schema_version": 3,
     "live_notes": 42, "deleted_notes": 7, "latest_seq": 123 }
```

- 旧库备份保留在目标目录，便于回退；运维人员确认恢复无误后自行清理。
- 恢复 CLI 不修改 S3、不删除远端备份。

### 6.4 恢复后检查与客户端行为

1. 查看摘要中的 live_notes、latest_seq、schema_version 是否符合预期。
2. 启动 `inote-server`：自动执行向前迁移；启动清理遗留 `running` 备份记录；备份调度器按恢复出的 `last_backup_success_at` 决定是否补跑。
3. 桌面端同步：
   - 若客户端游标大于恢复后服务端 `latest_seq`，Pull 返回 `409 cursor_invalid`；
   - 客户端执行**保守合并**（见 [同步协议](./sync-protocol.md) 第 9 节）：本地较新内容以冲突副本或新笔记保留并推送，不静默丢失；
   - 客户端游标仍有效时，正常增量同步；若该客户端本地已包含恢复点之后、但服务端已丢失的较新版本，Pull 的 `revision <= 本地 revision` 规则会忽略旧回退，本地内容不被覆盖；之后在该笔记上的编辑推送会因 base revision 不匹配转为冲突副本，从而把本地内容保留回服务端。
4. 若使用了 `INOTE_S3_SSE` 或桶策略变更，验证下一次手动备份成功。

> 恢复是灾备手段：备份时间点之后在 Web 端做出且从未同步到任何客户端的修改无法找回；桌面端本地尚存的内容可通过保守合并保留。RPO 取决于最近一次成功备份。

## 7. 失败场景与处理

| 场景 | 行为 |
|---|---|
| S3 不可达 / 凭据无效 / 桶不存在 | 备份 run 标记 `failed`，`message` 记录摘要；服务正常运行；下次调度/manual 重试 |
| `VACUUM INTO` 失败（磁盘满、权限） | run 失败，不上传、不清理旧备份 |
| 快照 `quick_check` 失败 | run 失败，不上传、不清理旧备份，记录错误 |
| gzip/上传中途失败 | run 失败；S3 PutObject 原子可见，不产生半截对象；临时文件清理 |
| 上传成功但保留清理失败 | run 保持 `succeeded`，记录清理告警；下次备份重试清理 |
| 备份过程中服务被杀死 | 留下 `running` 记录；下次启动标记 `failed`（interrupted by restart）；无半截对象 |
| 手动触发时有任务运行 | API 返回 `409 backup_in_progress`；调度器跳过本次 tick |
| 未配置 S3 | API `503 backup_disabled`；不创建 run；调度器不启动 |
| 恢复时对象不存在 / 网络失败 | 退出码非 0，目标不变 |
| 恢复时 SHA-256 元数据缺失或不匹配 | 失败退出，目标不变 |
| gzip 损坏 / 非 gzip | 失败退出，目标不变 |
| `integrity_check` 失败 | 失败退出，目标不变 |
| 备份 schema 版本高于当前程序 | 失败退出，提示使用更新版本程序，目标不变 |
| 目标已存在未传 `--force` | 失败退出，目标不变 |
| 服务未停止就执行恢复 | 未定义行为（存在数据损坏风险）；操作文档与命令输出必须显式提醒先停服 |

## 8. 安全要求

- 桶必须私有（Block Public Access）；禁止将备份桶公开或用于网站托管。
- 最小权限策略（示例）：

```json
{
  "Version": "2012-10-17",
  "Statement": [{
    "Effect": "Allow",
    "Action": ["s3:PutObject", "s3:GetObject", "s3:DeleteObject"],
    "Resource": "arn:aws:s3:::my-private-inote-backups/inote/backups/*"
  }, {
    "Effect": "Allow",
    "Action": ["s3:ListBucket"],
    "Resource": "arn:aws:s3:::my-private-inote-backups",
    "Condition": { "StringLike": { "s3:prefix": ["inote/backups/*"] } }
  }]
}
```

- 传输使用 HTTPS（自定义 Endpoint 建议 HTTPS；本地 MinIO 测试可用 HTTP）。
- 凭据仅通过环境变量或 SDK 默认凭据链提供，不写入数据库、日志、备份对象或错误消息。
- 快照包含全部笔记明文（仅 gzip 压缩）。必须依赖私有桶、TLS、可选的 `INOTE_S3_SSE` 与云账号访问控制。**v1 不提供客户端加密**；对云端明文有顾虑时应在后续版本评估加密方案。
- 恢复在受信任的运维机器上执行；临时文件权限 `0600`，结束后清理；旧库备份同样按敏感数据处理。
- 建议为桶启用版本控制 + 对象锁/MFA Delete（按需），防止误删与勒索；定期演练恢复（见第 10 节）。

## 9. 运维建议

- 默认 24h 备份可满足个人笔记；重要编辑前可手动触发一次备份。
- 定期（如每季度）执行一次恢复演练，验证备份可用；不要只验证上传成功。
- 监控：`backup_runs` 连续 `failed` 应告警；S3 存储用量随保留策略保持稳定（约 `daily + weekly + monthly` 级别对象数）。
- 恢复前先把当前 `INOTE_DATA_DIR` 整体另存一份（含 `-wal`/`-shm`），恢复 CLI 的 `--force` 也会保留旧库备份。
- 服务端升级前先做一次备份；数据库 schema 只向前迁移，不支持降级（restore 会拒绝更新 schema 的备份）。

## 10. 测试与验收

### 10.1 自动化测试（fake S3 + 可注入时钟）

- 对象键格式、时间戳/run-id 后缀、元数据完整性（sha256、schema-version、app-version、created-at）。
- 快照一致性：在并发写入下执行备份，恢复后笔记集合与备份时刻已提交状态一致、`integrity_check` 通过。
- 保留策略：
  - 同一 UTC 日多个对象只留最新；
  - 跨日/跨周（周一）/跨月/跨年边界；
  - 各层数量为 0 / 全为 0；
  - 不删除不符合命名规则的其它前缀对象；
  - 列举超过一页（可注入分页 fake）；
  - 清理失败时 run 仍为 succeeded 且有告警，下次重试。
- 失败路径：`VACUUM INTO` 失败、`quick_check` 失败、上传失败、超时取消、服务重启遗留 `running` 清理、S3 未配置（`backup_disabled`）。
- 调度：首次启动补跑、未到期不跑、到期触发、成功后前移、已有任务时跳过、手动触发 202/409/503。
- 恢复：
  - 哈希校验失败、元数据缺失、gzip 损坏、SQLite 损坏、缺表、schema 过新、目标已存在无 `--force` 均失败且目标不变；
  - 成功恢复：数据一致、`integrity_check=ok`、旧库与 sidecar 正确备份、临时文件清理、摘要字段正确；
  - 旧 schema 备份可恢复并在下次启动迁移成功。

### 10.2 集成与验收演练

- MinIO 集成（可选 Docker）：真实 `PutObject/ListObjectsV2/DeleteObject/GetObject` 往返；覆盖 path-style 与自定义 Endpoint。
- 恢复演练脚本（实现阶段提供 `scripts/restore-drill.sh`）：
  1. 启动服务端（临时数据目录，启用 S3/MinIO）；
  2. 写入/修改/删除若干笔记（包含中文与冲突副本）；
  3. 触发一次备份并等待 `succeeded`；
  4. 继续修改/删除数据，然后停止服务端；
  5. 使用 `inote-server restore --from-s3 latest --to <new_path>` 恢复；
  6. 以恢复库启动服务端，校验笔记数量、代表性笔记正文、`PRAGMA integrity_check`、`latest_seq` 与恢复时刻一致；
  7. 验证旧库备份存在、备份对象未丢失。
- 验收标准：第 10.2 节演练通过；未配置 S3 时服务正常启动且备份接口返回 `backup_disabled`；连续两次定时备份按保留策略只保留应留对象。

## 11. 后续演进（不在 MVP）

- 客户端加密：上传前使用独立密钥（如 `age`）加密快照，恢复需提供密钥；需定义密钥轮换与丢失处理。
- WAL 归档与 PITR：持续上传 WAL 段并支持按时间点恢复，提高 RPO；实现与校验复杂度更高。
- 多目标复制与备份校验任务：上传后定期抽样 `GetObject` 校验可恢复性。
- 在线恢复 / Web 管理恢复：需要停写、原子切换与客户端重同步协调，暂不提供。
