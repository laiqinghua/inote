# 同步协议（MVP v1）

> 状态：已实现（MVP v1），实现以本文档为准。HTTP 字段与错误码见 [API 契约](./api.md)；客户端结构见 [架构设计](./architecture.md)。

## 1. 目标与非目标

### 1.1 目标

- 桌面端与 Go 服务端（含 Web 编辑器）之间双向同步 Markdown 笔记。
- 启动即自动同步；离线可编辑；恢复联网后自动补传。
- 不依赖设备时钟判断新旧；服务端 `seq` / `revision` 为唯一权威顺序。
- 并发修改、删除与编辑竞争、推送响应丢失、服务端从备份恢复等场景下**不静默丢数据**。
- 协议可被表驱动测试完整覆盖。

### 1.2 非目标（v1）

- 实时协同编辑 / 字符级合并 / CRDT。
- 多用户数据隔离与权限。
- 变更日志压缩与增量快照（已预留 `cursor_expired` 错误码）。
- 图片/附件同步。

## 2. 术语与权威字段

| 术语 | 含义 |
|---|---|
| `seq` | 服务端全局变更序号。每次被接受的变更在 `changes` 表追加一行并取得严格递增的 `seq`。Pull 的游标就是最后已应用的 `seq`。 |
| `revision` | 单篇笔记的版本号，从 1 开始。每次服务端接受的内容变更（含删除）`+1`；no-op 不递增。 |
| `base_revision` | 客户端推送时声明的“本地修改基于哪个服务端版本”。`0` 表示本地新建、服务端尚未存在。 |
| `cursor` | 客户端本地保存的同步游标，等于已成功应用的最后一个 `seq`；首次同步为空。 |
| `op_id` | 一次推送操作的幂等键（UUID），随 outbox 持久化；响应丢失后必须用同一个 `op_id` 重试。 |
| `dirty` | 本地笔记存在尚未被服务端确认的变更（编辑或删除）。 |
| `local_seq` | 本地每次内容编辑/删除递增的计数器，用于判断请求在途期间本地是否又被修改。 |
| `outbox` | 本地待推送队列，每篇笔记最多一行，保存 `op_id`、`base_revision`、快照内容与 `local_seq`。 |
| tombstone | `deleted=true` 的笔记记录；保留 `id`、`revision`、时间与删除状态，内容清空。 |
| 冲突副本 | 冲突时由客户端把本地版本另存为新 ID 的新笔记，并通过正常创建流程推送。 |

### 2.1 为什么不用时间戳决定谁赢

需求中的“同步两边的最后版本时间戳”按如下方式落实：

- **正确性**：服务端集中定序，`seq` 决定增量顺序，`revision` 决定乐观并发；各设备时钟偏差不会导致覆盖或漏同步。
- **展示**：每篇笔记的 `updated_at` 由服务端在被接受时赋值，用于列表排序与展示；桌面端状态栏展示本地 `last_sync_at`（最近一次完整同步成功时间）。
- 客户端的本地 `updated_at` 可在离线时临时使用，同步成功后替换为服务端值。**任何冲突判断都不比较客户端时间戳。**

## 3. 服务端不变量

1. 对任一篇笔记，`revision` 严格递增；`changes` 中同一笔记的 revision 不重复。
2. 每个被接受的变更（新建、实际修改、实际删除）产生且仅产生一条 `changes` 记录，并获得更大的 `seq`；`changes` 只追加不修改（MVP）。
3. `changes` 行保存该 revision 的**完整 Note 快照**（tombstone 为空内容），因此从任意有效游标开始的 Pull 不依赖更早历史。日志在 MVP 中不压缩，任意 `0 ≤ cursor ≤ latest_seq` 都有效。
4. `notes` 保存当前状态；`deleted=1` 时 `title/body/folder/tags` 为空。
5. `updated_at` 由服务端在生效变更时赋值；`created_at` 创建后不变。
6. 规范化后内容相同的写入为 no-op：不递增 revision、不写 `changes`、不更新 `updated_at`。具体判定见 [api.md](./api.md) 第 8.3 节。
7. `sync_ops` 永久保存每个 `op_id` 的首次结果（MVP 不清理）；重复 `op_id` 直接返回存储结果。
8. `bootstrap` 在同一读事务中返回快照：`cursor = 快照时刻 latest_seq`，`notes` 为全部 `deleted=0` 的当前笔记。快照之后发生的变更 `seq > cursor`。

## 4. 客户端本地模型

### 4.1 表摘要

- `notes`：服务端同构字段 + `dirty` + `local_seq`。
- `outbox`：`op_id PK`、`note_id UNIQUE`、`base_revision`、`snapshot_json`、`local_seq`、`created_at`。
- `meta`：`cursor`、`last_sync_at`、`needs_bootstrap`。
- `notes_fts`：本地全文搜索（同服务端策略）。

### 4.2 本地编辑与 outbox 规则

所有本地修改（内容、标题、文件夹、标签、删除）在一个 SQLite 事务中更新 `notes` 与 `outbox`，并递增 `local_seq`：

- **新建笔记**：本地生成 UUID v7，`revision=0`、`dirty=1`；outbox 记录创建操作（`base_revision=0`）。
- **编辑已有/新建笔记**：
  - 若该笔记 outbox 不存在：创建 outbox 行，生成新 `op_id`，`base_revision = notes.revision`。
  - 若 outbox 存在且**未在途（pending）**：原地更新该 outbox 的快照字段与 `local_seq`，**保持 `op_id` 与 `base_revision` 不变**（尚未发送，合并多次编辑）。
  - 若 outbox 存在且**在途（inflight）**：请求载荷冻结，不得修改 outbox；只更新 `notes` 内容与 `local_seq`。等响应处理后按第 7 节决定是否创建新的 outbox 行（新 `op_id`）。
- **删除笔记**：
  - 若笔记从未同步（`revision=0`）且/或尚未发送：直接从本地删除该行与 outbox 行（若不在途）；若在途，等响应后按冲突处理。
  - 已同步笔记：本地标记 `deleted=1, dirty=1`、清空内容、递增 `local_seq`；outbox 置为删除操作（若 pending 可原地替换编辑操作，复用 `op_id`；若 inflight 则等响应后处理）。
- **在途标记**只存在 worker 内存中：发送前记录 outbox 快照并在内存标记该行 inflight。进程崩溃重启后，所有 outbox 行重新视为 pending，使用同一 `op_id` 与同一载荷重试（服务端幂等保证安全）。

> 字段规范化：客户端在写入本地前应与服务端应用相同的规范化规则（标题 trim、标签去重、文件夹规范化），减少 no-op/相等比较的歧义。

## 5. 同步触发与调度

| 触发 | 行为 |
|---|---|
| 应用启动（配置完整） | 自动执行一次同步 |
| 本地保存后 | 约 1.5 s 防抖触发；期间多次编辑合并 |
| 定时 | 默认每 60 s（`sync_interval_sec`），可配置 |
| 窗口重新获得焦点 | 触发一次（若距上次同步超过短阈值，避免抖动） |
| 手动 | `⌘R` / 状态栏“立即同步” |
| 失败重试 | 指数退避：1s、2s、4s、8s、16s、32s，上限 60s，带随机抖动；成功后重置 |
| 网络恢复 | 由退避重试覆盖（不要求独立网络监听） |

调度约束：

- 同一时刻只运行一个同步周期；同步进行中收到的新触发合并为“结束后再跑一轮”。
- 用户编辑不被同步阻塞：worker 在等待网络响应时仍可处理保存命令（写入本地与 `local_seq`）。
- 错误分类：
  - `401 unauthorized`：停止自动同步，状态置为认证失败，提示修改令牌；不丢本地 outbox。
  - `429 rate_limited`：按 `Retry-After` 等待后重试。
  - 网络错误 / 超时 / 5xx：保留 outbox，退避重试。
  - `400 invalid_request` / `validation_failed` / `413`：视为阻断错误（通常为客户端 bug 或服务端版本不兼容）；停止自动循环，保留本地数据与 outbox，UI 显示错误与“重试/导出”入口，不静默丢弃。
  - `409 cursor_invalid` / `410 cursor_expired`：进入服务端回滚合并流程（第 9 节）。

## 6. 同步周期算法

```
同步周期（worker 串行执行）:
  0. 检查配置与连接；若 needs_bootstrap 为真 → Bootstrap 合并
  1. Pull 循环：反复 GET /sync/pull，直到 has_more=false
       - 每页在本地单事务中按 seq 顺序应用变更并保存 next_cursor
       - 若遇到 cursor_invalid / cursor_expired → Bootstrap 合并后重新开始
  2. Push 循环：读取 pending outbox（每批 ≤100），POST /sync/push，处理结果
       - 冲突/在途新编辑可能产生新的 outbox 行；继续下一批
       - 单周期 Push 最多 10 批，剩余留待下一轮（立即调度）
  3. 若本轮发生过 Push → 再执行一次 Pull 循环，消费自己的回显与其它端的新变更
  4. 最多重复 [Pull → Push → Pull] 5 轮；仍有待推送或刚产生副本时安排立即下一轮
  5. 全部完成且无待推送 → 记录 last_sync_at，状态置为“已同步”
```

说明：

- **先 Pull 后 Push** 降低冲突概率：在推送本地修改前先看到服务端最新版本。
- **回显（echo）**：Push 成功后，自己的变更会出现在后续 Pull 中。应用规则保证 `remote.revision <= local.revision` 时直接忽略，不会误判为冲突。
- Push 后最终 Pull 会推进游标越过自己产生的 `seq`，让 `last_sync_at` 反映完整同步。

## 7. Pull：应用远端变更

对每一页 `changes`（按 `seq` 升序），在**单个本地事务**中逐条调用 `applyRemoteChange(change)`，全部成功后再把 `next_cursor` 写入 `meta.cursor` 并提交；失败则整页回滚，下次重拉（幂等）。

设远端变更为 `R`（`R.note`，可能为 tombstone），本地存在状态为 `L`（可能不存在）：

### 7.1 本地不存在

- `R.note.deleted=true`：忽略（无需保留未知 tombstone；游标照常推进）。
- `R.note.deleted=false`：插入为本地笔记，`revision=R.revision`、`dirty=0`，无 outbox。

### 7.2 本地存在，且 `R.note.revision <= L.revision`

- **直接忽略**（旧变更或自己推送的回显）。不比较内容、不产生冲突、不修改 `dirty` 或 outbox。
- 这是回显安全的关键规则：本地可能已基于该 revision 继续编辑（`dirty=1` 且 `L.revision == R.revision`），不能被当作远端新版本。

### 7.3 本地存在，且 `R.note.revision > L.revision`

#### A. 本地 `dirty=0`（干净）

- 用 `R.note` 完整替换本地（live 或 tombstone）；清除 outbox（理论上不存在）；`dirty=0`。

#### B. 本地 `dirty=1` 且本地为删除（`L.deleted=true`）

- 远端为 tombstone：应用 tombstone，删除本地行/标记删除，清除 outbox；无需副本。
- 远端为 live（远端在本地删除后又被修改）：**保留远端版本**，用 `R.note` 替换本地并标为干净，丢弃本地待推送删除并清除 outbox；发出用户提示（“远端已有更新，已保留远端版本”）。不创建副本（本地无内容可保留）。

#### C. 本地 `dirty=1` 且本地为 live（本地有未推送编辑）

- 远端为 tombstone：
  1. 以本地当前内容创建**冲突副本**（新 UUID、`revision=0`、`dirty=1`、`base_revision=0`，入 outbox；标题规则见 8.3）。
  2. 原笔记应用远端 tombstone（本地删除原行或标记删除）。
  3. 删除原笔记的 outbox 行；保留副本的 outbox 行。
- 远端为 live：
  - 若规范化内容完全一致（`title/body/folder/tags` 相同且均未删除）：直接采用 `R.note` 的 `revision`、`updated_at` 等，标为干净，清除 outbox；**不创建副本**。
  - 若内容不同：
    1. 以本地当前内容创建冲突副本（新 UUID，入 outbox，`base_revision=0`）。
    2. 原笔记替换为 `R.note`，标为干净。
    3. 删除原笔记 outbox；保留副本 outbox。
    4. 发出用户提示（含副本 ID/标题）。

> 应用远端变更时 worker 串行处理命令，事务内读到的是本地最新状态；因此“本地当前内容”总是包含用户在同步期间的全部保存。

## 8. Push：推送与服务端结果

### 8.1 发送前

- 从 outbox 读取最多 100 行 pending 行（同一 `note_id` 至多一行），记录到内存后标记 inflight；请求载荷为 outbox 快照（不由实时 `notes` 重新生成）。
- 使用 outbox 中的 `op_id`、`base_revision`、快照字段。

### 8.2 处理响应

服务器对每个 op 返回 `applied` 或 `conflict`（见 API 8.3）。按 `results` 顺序处理，`op_id` 必须与请求对应。

每个结果先在事务中移除对应的 outbox 行（按 `op_id` 匹配），再根据**当前本地状态**处理。令 `sent_local_seq` 为发送时 outbox 的 `local_seq`，`changed_during_flight = (notes.local_seq != sent_local_seq)`（若本地行已被删除则视为已变化）。

#### 情况 A：`status="applied"`，`note=N`（服务端操作后状态）

- 若本地行已不存在：无需恢复（用户已在本地删除且服务端已确认/或已移除）；结束。
- 若 `N.deleted=true`（删除已生效）：
  - 移除本地笔记行（或保留隐藏 tombstone，实现二选一但必须不再出现在列表/搜索结果中；推荐移除）。
  - 若在途期间本地又产生新编辑（`changed_during_flight` 且本地仍有 live 内容）：按“在途删除后又编辑”的极端情况，以本地内容生成新 UUID 冲突副本并入 outbox（避免丢失）；正常 UI 流程不会触发。
  - 结束。
- 若 `N.deleted=false`：
  - **未在途修改**（`!changed_during_flight`）：将本地笔记内容与元数据更新为 `N`（采用服务端规范化结果），`revision=N.revision`、`updated_at=N.updated_at`、`dirty=0`、`deleted=0`。结束。
  - **在途期间又修改**：不得用 `N` 覆盖用户更新的本地内容。更新本地 `revision=N.revision`（作为下一 op 的 base），保留当前本地内容与 `local_seq`；若当前本地为 live，创建新的 outbox 行（新 `op_id`、`base_revision=N.revision`、快照=当前本地内容）；若当前本地为删除，则创建删除 op（`base_revision=N.revision`）。`dirty` 保持 1。结束。

#### 情况 B：`status="conflict"`，`note=N`（服务端当前状态，可能为 live、tombstone 或 `null`）

以**当前本地状态**（不是冻结的发送快照）为准，保证不丢失在途期间的新编辑：

| 服务端当前 `N` | 当前本地 live（有内容/编辑） | 当前本地为删除或已不存在 |
|---|---|---|
| `null`（服务端不存在该 ID） | 本地内容重新以创建方式入队：新 `op_id`、`base_revision=0`、同 `note_id`；`revision=0`、`dirty=1` | 无需推送；移除本地行（若存在），清理完成 |
| live（未删除） | 1) 规范化内容与 `N` 相同 → 采用 `N`，标干净，无副本；2) 不同 → 以当前本地内容创建冲突副本（新 UUID、入 outbox、`base_revision=0`），原笔记替换为 `N` 并标干净；提示用户 | 本地删除遇到远端更新：**保留远端 `N`**，用 `N` 替换本地并标干净，丢弃本地删除；提示用户（远端内容不丢） |
| tombstone（已删除） | 以当前本地内容创建冲突副本（新 UUID、入 outbox、`base_revision=0`），原笔记应用 tombstone（移除本地原行）；提示用户 | 双方都删除：应用 tombstone/移除本地行，清理完成，无副本 |

补充：

- `conflict` 的 `note` 是服务端当前状态，不保证包含未来变更；处理完本轮后继续 Pull 追平。
- 如果冲突副本（新 UUID）在推送时又收到 `conflict`（UUID 冲突等极端情况）：按上表处理，通常 `note=null` 时会以同一副本 ID 重新创建；若服务端返回 live/tombstone 且内容无法保留，则重新生成新 UUID 另存副本，避免循环。
- 单次 Push 响应中每个 op 独立处理；每个处理事务完成 outbox 移除与新 outbox 入队的原子更新。

## 9. Bootstrap 合并与服务端回滚恢复

### 9.1 触发条件

- 本地没有游标（首次同步/新安装/清空本地数据）。
- `meta.needs_bootstrap=true`。
- Pull 返回 `409 cursor_invalid`（`cursor > latest_seq`，典型原因：服务端从较早备份恢复）或 `410 cursor_expired`（未来日志压缩）。

### 9.2 首次同步（本地为空）

1. `GET /sync/bootstrap` 得到 `cursor=C` 与全部 live 服务端笔记。
2. 本地事务写入全部笔记（`dirty=0`，采用服务端 `revision`），设置 `cursor=C`。
3. 继续正常 Pull/Push 周期。

### 9.3 保守合并（本地有数据时，包括服务端回滚恢复）

**原则：服务端快照与本地数据都可能包含对方没有的内容，不判断谁更新，全部保留。**

1. 拉取 Bootstrap（`cursor=C`、live 笔记集合 `S`）；不修改本地数据，只读。
2. 在单个本地事务中：
   - 清空所有旧 outbox（后续按合并结果重建）。
   - 遍历服务端集合 `S` 中的每篇 `S_i`：
     - 本地无同 ID 笔记：插入为干净本地笔记。
     - 本地有同 ID 笔记 `L`：
       - `L` 本地为删除或本地 live 且规范化内容与 `S_i` 相同：采用 `S_i` 为干净本地笔记，丢弃本地删除/旧修改。
       - `L` 本地 live 且内容不同：将 `L` 内容保存为冲突副本（新 UUID，`base_revision=0`，入 outbox，标题加冲突后缀）；原 ID 采用 `S_i` 为干净笔记。
   - 遍历仅存在于本地的笔记 `L`（ID 不在 `S` 中）：
     - 本地 live：设置 `revision=0`、`dirty=1`，创建创建型 outbox（新 `op_id`、`base_revision=0`、保留原 `note_id`，快照=本地内容）。若服务端其实存在同 ID 的 tombstone，Push 会返回 tombstone 冲突，后续按第 8.2 节保留为副本，内容不丢。
     - 本地为删除标记：直接移除本地行（无需保留 tombstone）。
   - 设置 `meta.cursor=C`、`needs_bootstrap=false`。
3. 提交后执行正常 Pull 循环（获取 `seq > C` 的后续变更）与 Push 循环（推送副本与本地独有笔记）。
4. 通知用户发生了重新合并/保留副本（如有）。

说明：

- 首次同步但本地已有离线数据（例如先离线使用后配置服务器）同样走保守合并，不会丢失任何一方内容。
- 服务端恢复后，客户端本地在备份时间点之后的内容会以“冲突副本/本地独有笔记”的形式回到服务端；可能产生重复内容，但不会静默丢失。
- 服务端回滚后，`sync_ops` 也随备份回到旧状态；恢复前已确认的 op 重试可能重新生效；协议优先保证最终一致与不丢内容，不承诺恢复点之后操作的严格去重。

## 10. 冲突副本规范

- **ID**：本地生成新的 UUID v7，与所有现有笔记不同。
- **标题**：
  - 本地标题非空：`<原标题>（冲突副本 YYYY-MM-DD HH:mm）`。
  - 本地标题为空：`未命名笔记（冲突副本 YYYY-MM-DD HH:mm）`。
  - 使用本地时间；若拼接后超过 512 字符，截断原标题以满足上限。
- **内容**：复制本地当前 `title/body/folder/tags`；`created_at`/`updated_at` = 当前本地时间；`revision=0`、`deleted=false`、`dirty=1`。
- **推送**：作为新笔记创建（`base_revision=0`，新 `op_id`）；成功后按普通创建处理。
- **提示**：worker 发出 `ConflictCreated` 事件（包含副本 ID 与标题），UI 以非阻塞方式提示用户；不得弹出阻塞输入的模态框打断写作。
- **可预期性**：同一冲突不会重复生成副本；冲突副本成功后不再对原笔记做额外改写。

## 11. 删除与 tombstone

- 删除是逻辑删除；服务端保留 tombstone 行与 `changes` 记录；MVP 不清理（个人数据规模可接受）。后续若清理，必须保证任何仍可能被客户端使用的 `seq` 不被复用，并对缺失游标返回 `cursor_expired`。
- REST `GET /notes`、搜索、`facets` 均排除 tombstone；桌面端本地列表/搜索同样排除。
- tombstone 传播到未知本地 ID 时忽略，不创建空笔记。
- 删除与远端更新竞争：以“保留有内容的一方”为原则，不因删除导致远端新内容丢失；本地有未推送编辑遇到远端删除时，编辑内容进入冲突副本。

## 12. 幂等、重试与错误分类

| 场景 | 处理 |
|---|---|
| Push 响应丢失/超时 | 使用相同 `op_id` 与相同 outbox 快照重试；服务端返回缓存结果，不重复应用 |
| Push 批处理中途服务端 500 | 已处理 op 已缓存；整批重试，重复 op 幂等，未处理 op 继续处理 |
| Pull 处理完但游标未保存 | 重拉同一页；本地按 `revision <=` 忽略与 insert-or-update 幂等规则重新应用 |
| 网络错误 / 超时 | 保留 outbox 与游标，按退避重试 |
| `429` | 遵守 `Retry-After`（存在时），否则退避 |
| `401` | 停止自动同步，进入认证错误状态；设置更新/手动重试后恢复 |
| `400/413` | 阻断错误：保留本地数据与 outbox，提示用户；不无限重试 |
| `cursor_invalid` / `cursor_expired` | 进入第 9.3 节保守合并 |
| 服务端 5xx / `service_unavailable` | 视为临时错误，退避重试 |

HTTP 客户端超时建议：连接 5s，请求总超时 20s；Pull 每页 ≤500 条、Push 每批 ≤100 条，保证请求体与耗时可控。

## 13. 客户端并发模型

- **单 worker 串行**：本地 SQLite 写入、Pull/Push 网络请求与响应处理全部在同一个 worker 线程；UI 线程只发送命令与消费事件。
- **命令与同步交错**：worker 在等待网络响应时仍处理 UI 的保存/删除命令，因此会出现“在途期间本地又被修改”；第 7、8 节的 `local_seq` 规则保证不覆盖新内容、不丢编辑。
- **事务边界**：
  - 本地编辑：`notes` + `outbox` + `local_seq` 一个事务。
  - Pull 页应用：整页 `applyRemoteChange` + `meta.cursor` 一个事务。
  - Push 单个结果处理：outbox 移除 + 本地笔记更新/冲突副本 + 新 outbox + 提示事件标志 一个事务。
- **UI 不阻塞**：网络往返期间 UI 继续编辑；同步状态通过事件异步刷新。

## 14. 同步场景测试矩阵

实现阶段 `inote-core` 与 `inote-cli` E2E 必须覆盖：

| 编号 | 场景 | 预期 |
|---|---|---|
| S-01 | 新客户端 + 空服务端首次同步 | bootstrap 空，cursor=0，无推送 |
| S-02 | 新客户端 + 服务端已有笔记 | bootstrap 全量笔记，cursor=C；后续变更可增量 Pull |
| S-03 | 本地新建/编辑并推送 | revision 1→2；后续 Pull 回显被忽略，不产生冲突 |
| S-04 | 离线多次编辑后同步 | 推送前合并为一个 op；服务端 revision 仅 +1 |
| S-05 | 离线编辑，服务端未变化 | Pull 无冲突，Push applied |
| S-06 | Pull 时本地脏且远端已修改 | 本地另存冲突副本，原笔记采用远端，副本推送成功 |
| S-07 | Pull 后、Push 前远端又被修改（推送冲突） | 服务端返回 conflict；本地保留副本并采用远端当前版本 |
| S-08 | 已同步笔记删除 | tombstone 传播；另一客户端移除；重复删除幂等 |
| S-09 | 本地删除 vs 远端编辑 | 保留远端内容并标干净，本地删除丢弃，无副本，有提示 |
| S-10 | 远端删除 vs 本地编辑 | 本地创建副本并推送，原笔记删除 |
| S-11 | 双端同时删除 | 无副本，最终均删除 |
| S-12 | Push 响应丢失后重试 | 同 op_id 返回原结果；服务端无重复变更/副本 |
| S-13 | Push 批处理中途 500 后整批重试 | 已应用 op 幂等返回，其余继续应用，最终一致 |
| S-14 | Push 在途期间本地再次编辑 | 不使用服务端响应覆盖新内容；以新 revision 为 base 生成新 op 并最终推送 |
| S-15 | 服务端恢复到较早备份（游标领先） | Pull 返回 cursor_invalid；保守合并；本地较新内容成为副本/新笔记保留 |
| S-16 | Pull 分页（超过 1 页） | 游标仅在每页应用后推进；中途崩溃重拉不重复/不丢失 |
| S-17 | tombstone 到达未知本地 ID | 忽略并推进游标 |
| S-18 | 标题/标签规范化等价、中文内容 | no-op 判定正确；冲突副本完整保留 UTF-8 正文 |
| S-19 | 401 / 429 / 5xx / 网络断开 | 401 停止并提示；429 遵守 Retry-After；其它退避重试，数据保留 |
| S-20 | 在途期间本地删除（或删除后又有新编辑） | 不丢新内容；必要时生成副本；最终状态与服务端一致 |

## 15. 后续演进（不在 MVP）

- `changes` 日志压缩：保留最近 N 天/最近 K 条变更；更早游标返回 `410 cursor_expired`，客户端走 bootstrap 保守合并。
- tombstone 清理与安全窗口：清理前需保证不会导致已删除笔记在旧客户端上复活。
- 笔记版本历史：可在服务端保留有限 revision 历史并提供查询；不影响现有 `revision` 语义。
- 附件同步：独立资源表或对象存储直传，笔记正文引用资源 ID，需单独定义冲突语义。
