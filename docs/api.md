# API 契约（v1）

> 状态：已实现（MVP v1），实现以本文档为准；变更需同步更新 [sync-protocol.md](./sync-protocol.md) 与测试。  
> 关联：[需求文档](./requirements.md) · [架构设计](./architecture.md) · [同步协议](./sync-protocol.md) · [备份恢复](./backup-restore.md)

## 1. 通用约定

- **Base URL**：`/api/v1`；健康检查为 `/healthz`；Web 静态页面在 `/` 及其它非 `/api` 路径。
- **格式**：请求与响应均为 UTF-8 JSON（`Content-Type: application/json; charset=utf-8`）；`DELETE` 成功可无响应体（204）。
- **字段命名**：JSON 统一 `snake_case`。
- **时间**：UTC、RFC 3339 字符串，服务端输出带毫秒，例如 `2026-12-30T08:00:00.000Z`。解析时接受 RFC 3339 常见精度。
- **ID**：标准 UUID 字符串（36 字符，服务端规范化为小写）。服务端生成或推荐客户端生成 UUID v7。
- **未知字段**：服务端忽略请求中的未知字段（前向兼容）；缺失必填字段或类型错误返回 400 `validation_failed`（`details.field` 标明字段），非法 JSON 返回 400 `invalid_request`。
- **请求/响应大小**：超限返回 `413 payload_too_large`。
- **时间与排序权威**：同步顺序由服务端 `seq` / `revision` 决定，`updated_at` 仅用于展示与列表排序。详见同步协议。

### 1.1 字段规范化

服务端在写入前对字段做如下规范化，并把规范化后的笔记返回给调用方。客户端应以服务端返回值为准。

| 字段 | 规则 |
|---|---|
| `id` / `op_id` | 合法 UUID；规范化为小写 |
| `title` | 去除首尾空白（Unicode whitespace）；规范化后长度 ≤ 512 个 Unicode 字符；可为空字符串 |
| `body` | 原样保存，不做 trim/换行转换；UTF-8 字节数 ≤ 2 MiB（2,097,152） |
| `folder` | 去除首尾空白；去除首尾 `/`；连续 `/` 合并为一个；长度 ≤ 255 字符；空字符串表示未分类 |
| `tags` | 每项去除首尾空白及开头连续的 `#`，丢弃空项；按首次出现顺序去重（区分大小写）；最多 32 个，每项 ≤ 64 字符 |
| `deleted` | 布尔值；`true` 时服务端清空 `title/body/folder/tags`，仅保留 tombstone |

字段超限或类型错误返回 `400 validation_failed`，`details.field` 标明字段（如 `title`、`ops[2].body`）。

### 1.2 请求限制

| 项目 | 限制 |
|---|---|
| 单篇 `body` | 2 MiB UTF-8 |
| `title` | 512 字符 |
| `folder` | 255 字符 |
| `tags` | 32 个 × 64 字符 |
| `POST/PUT /notes*` 请求体 | 4 MiB |
| `POST /sync/push` | 最多 100 个 op；请求体 ≤ 16 MiB；同一请求内 `op_id` 不重复、`note_id` 不重复 |
| `GET /sync/pull` `limit` | 默认 100，范围 1–500 |
| `GET /notes` `limit` | 默认 50，范围 1–200；`offset` ≥ 0 |
| `GET /backups` `limit` | 默认 20，范围 1–50 |
| 其他 `/api` 请求体 | 默认 ≤ 1 MiB（会话登录等） |

## 2. 认证与 CSRF

### 2.1 方式 A：Bearer（桌面端 / CLI）

```
Authorization: Bearer <INOTE_TOKEN>
```

所有 `/api/v1/*` 接口（除 `POST /session`、`GET /session`、`DELETE /session` 外）都接受 Bearer。无效或缺失返回 `401 unauthorized`。

### 2.2 方式 B：Web 会话 Cookie

1. Web 登录页调用 `POST /api/v1/session` 提交令牌。
2. 服务端返回 `Set-Cookie: inote_session=...; Path=/; HttpOnly; SameSite=Strict; Max-Age=...`（`INOTE_SECURE_COOKIE=true` 时附加 `Secure`）。
3. 后续请求浏览器自动携带 Cookie。

**CSRF 防护**：使用 Cookie 鉴权的写请求（`POST`、`PUT`、`DELETE`）必须携带：

```
X-Inote-Request: 1
```

例外：`POST /session`、`DELETE /session`。缺失或值不符返回 `403 forbidden`。Bearer 请求不需要该头。

请求同时带 `Authorization` 与 Cookie 时，优先按 Bearer 校验；Bearer 无效直接返回 401，不回退 Cookie。

### 2.3 会话

- 会话 Cookie 由 `exp` 与 HMAC-SHA256 签名组成；服务端无状态校验，过期或签名不符视为未登录。
- 令牌轮换（修改 `INOTE_TOKEN`）会使全部旧会话失效。
- 登录失败按客户端 IP 限流，超限返回 `429 rate_limited` 并带 `Retry-After` 头。

## 3. 错误响应

除 204 外，所有错误统一为：

```json
{
  "error": {
    "code": "validation_failed",
    "message": "body exceeds 2097152 bytes",
    "details": { "field": "body" }
  }
}
```

- `message` 为人类可读英文或中文说明，不保证稳定；客户端按 `code` 分支。
- `details` 可选，为任意 JSON 对象。

### 3.1 错误码

| HTTP | `code` | 含义 |
|---|---|---|
| 400 | `invalid_request` | 请求体不是合法 JSON 对象（语法错误、空请求体、顶层非对象、尾随多余内容） |
| 400 | `validation_failed` | 缺少必填字段、字段类型错误、查询参数/路径参数取值非法、字段校验失败或超限 |
| 401 | `unauthorized` | 令牌缺失/无效，或会话过期 |
| 403 | `forbidden` | Cookie 写请求缺少/错误的 `X-Inote-Request`，或来源被拒绝 |
| 404 | `not_found` | 资源不存在（已删除笔记对 REST 也视为不存在） |
| 405 | `method_not_allowed` | 方法不支持 |
| 409 | `conflict` | REST 笔记更新/删除的 `base_revision` 冲突 |
| 409 | `cursor_invalid` | Pull 的 `cursor` 大于服务端当前 `latest_seq`（服务端可能被回滚/恢复） |
| 409 | `backup_in_progress` | 已有备份任务在执行 |
| 410 | `cursor_expired` | `cursor` 早于服务端保留的变更日志（为未来日志压缩预留；MVP 不会返回） |
| 413 | `payload_too_large` | 请求体超限 |
| 429 | `rate_limited` | 登录尝试过于频繁 |
| 500 | `internal_error` | 服务端内部错误 |
| 503 | `service_unavailable` | 数据库暂时不可用/关闭中 |
| 503 | `backup_disabled` | 未配置 S3，备份功能禁用 |

> 同步 push 的冲突**不是** HTTP 错误，而是 `200` 响应中每个 op 的 `status: "conflict"`。详见第 7 节。

## 4. 数据对象

### 4.1 Note

```json
{
  "id": "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b",
  "title": "读书笔记",
  "body": "# 标题\n\n正文内容",
  "folder": "reading/rust",
  "tags": ["book", "rust"],
  "created_at": "2026-12-30T08:00:00.000Z",
  "updated_at": "2026-12-30T08:10:00.000Z",
  "revision": 3,
  "deleted": false
}
```

| 字段 | 类型 | 说明 |
|---|---|---|
| `id` | string(UUID) | 笔记 ID，创建后不变 |
| `title` | string | 规范化后的标题，可为空；展示回退由客户端处理 |
| `body` | string | Markdown 正文 |
| `folder` | string | 文件夹路径，规范化格式；空字符串 = 未分类 |
| `tags` | string[] | 规范化标签数组 |
| `created_at` | string(time) | 创建时间（服务端赋值） |
| `updated_at` | string(time) | 最后一次被服务端接受的变更时间（服务端赋值）；仅展示/排序 |
| `revision` | integer | 从 1 开始，每次生效变更 +1；no-op 不递增 |
| `deleted` | boolean | tombstone 标记；REST 接口不返回 deleted 笔记，同步接口会返回 |

**Tombstone 形态**（同步接口中 `deleted=true` 的 Note）：

```json
{
  "id": "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b",
  "title": "",
  "body": "",
  "folder": "",
  "tags": [],
  "created_at": "2026-12-30T08:00:00.000Z",
  "updated_at": "2026-12-30T09:00:00.000Z",
  "revision": 4,
  "deleted": true
}
```

### 4.2 BackupRun

```json
{
  "id": "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b",
  "trigger": "scheduled",
  "status": "succeeded",
  "object_key": "inote/backups/2026/12/30/inote-20261230T080000Z-3f9a1c2b.db.gz",
  "size_bytes": 12345,
  "sha256": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
  "started_at": "2026-12-30T08:00:00.000Z",
  "finished_at": "2026-12-30T08:00:03.120Z",
  "deleted_objects": 2,
  "message": ""
}
```

| 字段 | 类型 | 说明 |
|---|---|---|
| `id` | string(UUID) | 备份任务 ID |
| `trigger` | string | `manual` / `scheduled` / `startup` / `cli` |
| `status` | string | `running` / `succeeded` / `failed` |
| `object_key` | string | 成功时的 S3 对象键；运行中/失败为空字符串 |
| `size_bytes` | integer | 上传对象大小（gzip 压缩后字节数）；未成功为 0 |
| `sha256` | string(hex) | 上传对象（gzip 文件）的 SHA-256；未成功为空字符串 |
| `started_at` | string(time) | 开始时间 |
| `finished_at` | string(time)\|null | 结束时间；`running` 时为 `null` |
| `deleted_objects` | integer | 本次保留策略清理的对象数 |
| `message` | string | 成功时可为空；失败时为错误摘要（不含凭据） |

## 5. 健康检查与元信息

### `GET /healthz`

- 鉴权：无。
- 检查数据库可用（如 `SELECT 1`）。
- 成功 `200`：

```json
{ "status": "ok", "version": "0.1.0", "time": "2026-12-30T08:00:00.000Z" }
```

- 数据库不可用 `503`（使用统一错误结构 `service_unavailable`）。

### `GET /api/v1/meta`

- 鉴权：需要。
- 返回服务端能力与限制，供桌面端启动校验。

```json
{
  "version": "0.1.0",
  "api_version": "v1",
  "server_time": "2026-12-30T08:00:00.000Z",
  "latest_seq": 42,
  "features": { "s3_backup": true },
  "limits": {
    "note_body_bytes": 2097152,
    "title_chars": 512,
    "folder_chars": 255,
    "tags_max": 32,
    "tag_chars": 64,
    "push_ops_max": 100,
    "push_body_bytes": 16777216,
    "note_request_body_bytes": 4194304,
    "pull_limit_default": 100,
    "pull_limit_max": 500,
    "list_limit_default": 50,
    "list_limit_max": 200,
    "backups_limit_default": 20,
    "backups_limit_max": 50
  }
}
```

## 6. 会话接口

### `POST /api/v1/session`

- 鉴权：不需要（校验请求体中的令牌）。
- 请求：

```json
{ "token": "your-access-token" }
```

- 成功：`204 No Content`，响应头 `Set-Cookie: inote_session=...`。
- 失败：`401 unauthorized`；格式错误 `400`；限流 `429` + `Retry-After`。

### `GET /api/v1/session`

- 鉴权：不需要。
- 用于 Web 启动时判断登录状态。
- 已登录 `200`：

```json
{ "authenticated": true, "expires_at": "2027-01-29T08:00:00.000Z" }
```

- 未登录/无效 Cookie `200`：

```json
{ "authenticated": false, "expires_at": null }
```

### `DELETE /api/v1/session`

- 鉴权：不需要；始终 `204`，响应 `Set-Cookie` 清除 `inote_session`（`Max-Age=0`）。

## 7. 笔记 REST 接口（Web 端使用）

REST 接口面向 Web 编辑器，鉴权可用 Bearer 或 Cookie；Cookie 写请求需 `X-Inote-Request: 1`。所有读取只返回未删除笔记。

### `GET /api/v1/notes`

查询参数：

| 参数 | 类型 | 说明 |
|---|---|---|
| `q` | string | 全文搜索关键词；空/纯空白视为不搜索；按字面量匹配标题或正文 |
| `folder` | string | 精确匹配文件夹（规范化后）；**存在且为空字符串**表示筛选未分类 |
| `tag` | string | 按 1.1 标签规范化后精确匹配单个标签（区分大小写）；不传不筛选 |
| `limit` | int | 默认 50，1–200 |
| `offset` | int | 默认 0，≥ 0 |

- 排序固定：`updated_at DESC, id ASC`。
- 响应 `200`：

```json
{
  "items": [ /* Note */ ],
  "total": 12,
  "limit": 50,
  "offset": 0
}
```

- `total` 为满足筛选条件的总数（忽略分页）。
- 中文搜索：长度 ≥ 3 个字符使用 FTS5 trigram，1–2 个字符回退 `LIKE`；不可用时全部回退 `LIKE`，接口不变。

### `POST /api/v1/notes`

- 请求（`id` 若提供会被忽略，由服务端生成 UUID v7；`title`、`body`、`folder`、`tags` 均可省略，省略时默认为空字符串/空数组）：

```json
{
  "title": "新笔记",
  "body": "# 新笔记\n\n",
  "folder": "inbox",
  "tags": ["idea"]
}
```

- 成功 `201`：返回 Note（`revision=1`），写入 `changes`。
- `Location: /api/v1/notes/{id}`。

### `GET /api/v1/notes/{id}`

- 成功 `200`：Note。
- 不存在或已删除 `404 not_found`。

### `PUT /api/v1/notes/{id}`

- 请求：全量替换语义，`title`、`body`、`folder`、`tags`、`base_revision` 均必填（`base_revision` ≥ 1；缺任一字段返回 `400 validation_failed`）。

```json
{
  "title": "读书笔记（更新）",
  "body": "...",
  "folder": "reading",
  "tags": ["book"],
  "base_revision": 3
}
```

- 行为：
  - 笔记不存在 → `404 not_found`。
  - 笔记已删除 → `409 conflict`，`current` 为 tombstone。
  - 内容（规范化后）与当前一致且未删除 → `200` 返回当前 Note，不递增 `revision`（no-op）。
  - `base_revision` 等于当前 `revision` 且内容不同 → 生成新 `revision`，更新 `updated_at`，写入 `changes`，返回 `200` Note。
  - `base_revision` 不等于当前 `revision` 且内容不同 → `409 conflict`：

```json
{
  "error": { "code": "conflict", "message": "note has been modified on the server" },
  "current": { /* 当前 Note */ }
}
```

- 说明：`base_revision` 缺失或小于 1 → `400 validation_failed`。

### `DELETE /api/v1/notes/{id}?base_revision=N`

- `base_revision` 查询参数必填（≥ 1）。
- 行为：
  - 笔记不存在 → `404 not_found`。
  - 笔记已删除 → `204`（幂等，不递增 revision）。
  - `base_revision` 不等于当前 `revision` → `409 conflict`，响应同 PUT，带 `current`。
  - 匹配 → 生成 tombstone（`revision+1`、`deleted=true`、清空内容、写入 `changes`），返回 `204`。

### `GET /api/v1/facets`

- 返回未删除笔记的文件夹与标签计数，供侧边栏筛选：

```json
{
  "folders": [ { "name": "reading", "count": 3 }, { "name": "work/项目A", "count": 2 } ],
  "tags": [ { "name": "book", "count": 3 }, { "name": "rust", "count": 1 } ]
}
```

- 不包含空文件夹；`folders` 不包含未分类（空字符串）。按 `name` 升序（字节序）。

## 8. 同步接口（桌面端 / CLI 使用）

完整语义、冲突矩阵与客户端算法见 [sync-protocol.md](./sync-protocol.md)。本节定义 HTTP 契约。

### 8.1 `GET /api/v1/sync/bootstrap`

- 用于首次同步（无本地游标）或游标失效后的重新初始化。
- 服务端在单个读事务中取一致快照：全部**未删除**笔记当前状态 + 当前最大 `seq`。

```json
{
  "cursor": 42,
  "server_time": "2026-12-30T08:00:00.000Z",
  "notes": [ /* Note（仅 deleted=false） */ ]
}
```

- `cursor` 等于快照时刻的 `latest_seq`（无任何变更时为 0）；之后的变更 `seq > cursor`，可继续用 Pull 获取。
- 不包含 tombstone（新设备没有旧笔记需要删除）。

### 8.2 `GET /api/v1/sync/pull?cursor=N&limit=100`

- 查询参数：
  - `cursor`：整数 ≥ 0，默认 0；客户端上次成功应用的最后一个 `seq`。
  - `limit`：默认 100，1–500。
- 行为：
  - 返回 `seq > cursor` 的 `changes` 行，按 `seq` 升序，最多 `limit` 条。
  - 每条 `change` 包含该 revision 的完整 Note 快照（tombstone 也在内）。
  - `next_cursor` 为本页最后一条的 `seq`；本页为空时等于请求的 `cursor`。
  - `has_more` 表示是否还有 `seq > next_cursor` 的变更。
  - `cursor > latest_seq` → `409 cursor_invalid`，`details: { "latest_seq": N }`。
  - `cursor` 早于服务端保留日志（未来）→ `410 cursor_expired`，`details: { "latest_seq": N }`。
- 成功 `200`：

```json
{
  "changes": [
    { "seq": 43, "note": { /* Note */ } },
    { "seq": 44, "note": { /* Tombstone Note */ } }
  ],
  "next_cursor": 44,
  "has_more": true,
  "latest_seq": 60,
  "server_time": "2026-12-30T08:00:01.000Z"
}
```

- 客户端必须按 `seq` 升序应用，并在整页应用成功的同一本地事务中保存 `next_cursor`。

### 8.3 `POST /api/v1/sync/push`

- 请求：

```json
{
  "ops": [
    {
      "op_id": "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b",
      "note_id": "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5c",
      "base_revision": 3,
      "deleted": false,
      "title": "读书笔记（离线修改）",
      "body": "# ...",
      "folder": "reading",
      "tags": ["book"]
    },
    {
      "op_id": "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5d",
      "note_id": "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5e",
      "base_revision": 2,
      "deleted": true
    }
  ]
}
```

字段规则：

| 字段 | 规则 |
|---|---|
| `ops` | 必填数组，1–100 项；同一请求内 `op_id`、`note_id` 均不得重复 |
| `op_id` | 必填 UUID；幂等键；同一 `op_id` 重试必须携带相同内容 |
| `note_id` | 必填 UUID；笔记 ID |
| `base_revision` | 必填整数 ≥ 0；`0` 表示创建，必须 `deleted=false`；≥1 表示更新/删除 |
| `deleted` | 必填布尔；`true` 时忽略 `title/body/folder/tags`（按空处理） |
| `title/body/folder/tags` | `deleted=false` 时必填；规范化与限制见 1.1 |

- **校验**：整个请求先做结构与字段校验；任一 op 不合法则整批不处理，返回 `400 validation_failed`，`details.index` 指出出错 op 下标（字段错误可用 `details.field`）。
- **处理**：按请求顺序逐个 op 在独立事务中执行；每个 op 结果如下：
  - 若 `op_id` 已存在 → 直接返回 `sync_ops` 中保存的原始结果，不重复应用。
  - **applied**（`note` 为操作后的服务端当前状态）：
    - 创建（`base_revision=0`）：ID 不存在 → 新建 `revision=1`；若已存在且未删除且规范化内容完全一致 → no-op 返回当前 Note；否则冲突。
    - 更新（`base_revision≥1`, `deleted=false`）：
      - 笔记存在、未删除、内容与当前一致 → no-op 返回当前 Note（即使 `base_revision` 不匹配）；
      - 笔记存在、未删除、内容不同且 `base_revision == revision` → `revision+1`，更新 `updated_at`，写 `changes`；
      - 其它情况（不存在 / 已删除 / `base_revision` 不匹配）→ `conflict`。
    - 删除（`deleted=true`, `base_revision≥1`）：
      - 笔记不存在 → `conflict`（`note=null`）；
      - 已删除 → no-op 返回 tombstone；
      - 未删除且 `base_revision == revision` → `revision+1`，tombstone，写 `changes`；
      - 未删除且 `base_revision` 不匹配 → `conflict`。
  - **conflict**：不修改服务端；`note` 为服务端当前状态（若笔记不存在则为 `null`）。客户端负责保留本地内容为冲突副本。
- 幂等重放：重复 `op_id` 的响应是首次结果的快照，可能落后于服务端最新状态；客户端推送结束后应通过 Pull 追平。
- 运行时错误：若处理过程中出现内部/数据库错误，返回 `500 internal_error` 或 `503 service_unavailable`；已成功 op 的结果已保存，客户端用相同 `op_id` 重试整批是安全的。
- 成功 `200`：

```json
{
  "results": [
    {
      "op_id": "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b",
      "note_id": "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5c",
      "status": "applied",
      "note": { /* 更新后的 Note */ }
    },
    {
      "op_id": "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5d",
      "note_id": "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5e",
      "status": "conflict",
      "note": { /* 服务端当前 Note（可为 tombstone 或 null） */ }
    }
  ],
  "latest_seq": 61,
  "server_time": "2026-12-30T08:00:02.000Z"
}
```

- `results` 与请求 `ops` 一一对应、顺序一致。
- HTTP 状态为 `200`，即使全部为 `conflict`。

## 9. 备份接口

备份触发为异步：`POST /backups/run` 创建 `running` 记录并立即返回，客户端通过列表或详情轮询。Cookie 写请求需要 `X-Inote-Request: 1`。详见 [backup-restore.md](./backup-restore.md)。

### `POST /api/v1/backups/run`

- 成功 `202 Accepted`，响应头 `Location: /api/v1/backups/{id}`：

```json
{ "run": { /* BackupRun, status=running, finished_at=null */ } }
```

- `503 backup_disabled`：未配置 S3。
- `409 backup_in_progress`：已有 `running` 任务。
- 实际备份结果写入 `backup_runs`，通过 `GET /backups/{id}` 或列表查询；失败时 `status=failed`、`message` 描述原因。

### `GET /api/v1/backups?limit=20`

- 返回配置与最近备份记录（按 `started_at DESC`）：

```json
{
  "enabled": true,
  "interval_seconds": 86400,
  "retention": { "daily": 7, "weekly": 4, "monthly": 6 },
  "items": [ /* BackupRun，包含 running */ ]
}
```

- 未启用 S3 时：`enabled=false`，`items` 仍可返回历史记录（若存在）。

### `GET /api/v1/backups/{id}`

- 成功 `200`：BackupRun。
- 不存在 `404 not_found`。

## 10. 端点总览

| 方法 | 路径 | 鉴权 | 用途 |
|---|---|---|---|
| GET | `/healthz` | 无 | 健康检查 |
| GET | `/api/v1/meta` | 需要 | 能力与限制 |
| POST | `/api/v1/session` | 无（校验令牌） | Web 登录 |
| GET | `/api/v1/session` | 无 | 会话状态 |
| DELETE | `/api/v1/session` | 无 | 退出登录 |
| GET | `/api/v1/notes` | 需要 | 列表/搜索/筛选 |
| POST | `/api/v1/notes` | 需要 | 新建笔记 |
| GET | `/api/v1/notes/{id}` | 需要 | 获取笔记 |
| PUT | `/api/v1/notes/{id}` | 需要 | 更新笔记（乐观并发） |
| DELETE | `/api/v1/notes/{id}?base_revision=N` | 需要 | 删除笔记（乐观并发） |
| GET | `/api/v1/facets` | 需要 | 文件夹/标签计数 |
| GET | `/api/v1/sync/bootstrap` | 需要 | 首次同步快照 |
| GET | `/api/v1/sync/pull` | 需要 | 增量拉取 |
| POST | `/api/v1/sync/push` | 需要 | 批量推送（幂等 + 冲突检测） |
| POST | `/api/v1/backups/run` | 需要 | 触发备份 |
| GET | `/api/v1/backups` | 需要 | 备份配置与记录 |
| GET | `/api/v1/backups/{id}` | 需要 | 备份记录详情 |
| GET | `/` 等非 `/api` 路径 | 按页面 | 内嵌 Web 编辑器静态资源/SPA 回退 |

## 11. 服务端 CLI 契约（与 API 配套）

所有 CLI 读取与服务端相同的环境变量（见架构文档 4.9）。

| 命令 | 行为 | 退出码 |
|---|---|---|
| `inote-server` 或 `inote-server serve` | 启动 HTTP 服务；自动迁移；S3 启用时启动备份调度器 | 0 正常退出；非 0 启动失败 |
| `inote-server backup run` | 立即同步执行一次备份并等待完成，输出 BackupRun（JSON/文本）；适合停服或 cron 使用 | 0 成功；非 0 失败 |
| `inote-server restore --from-s3 <latest\|object_key> --to <db_path> [--force]` | 从 S3 下载并校验后恢复到目标路径；详见备份文档 | 0 成功；非 0 失败 |
| `inote-server version` | 输出版本、API 版本、schema 版本 | 0 |

- 服务运行中触发备份优先使用 `POST /api/v1/backups/run`；`backup run` 与守护进程共享同一数据库和 `backup_runs` 表，但进程内互斥锁不跨进程，运维上应避免同时运行（或仅停服使用）。
- `restore` 要求服务已停止；详见 [backup-restore.md](./backup-restore.md)。

## 12. 兼容性与变更策略

- `/api/v1` 内向后兼容地新增响应字段是允许的；客户端必须忽略未知字段。
- 破坏性变更（删除字段、改语义、改错误码）需升级为 `/api/v2`，并同步更新协议文档与测试。
- 新增错误码时更新本文档 3.1 节；客户端对未知错误码按 `error.message` + HTTP 状态做兜底展示。
