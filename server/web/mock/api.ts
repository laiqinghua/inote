import type { IncomingMessage, ServerResponse } from 'node:http';
import type { Plugin } from 'vite';

/**
 * Dev-only in-memory mock of the inote HTTP API (docs/api.md), used by `npm run dev`
 * and `npm run preview`. It is never part of the production bundle: only this Vite
 * plugin imports it, and `dist/` contains just the built client assets.
 *
 * Token: `demo` (cookie `inote_session`). Control endpoints:
 *   POST /__mock/bump?id=<noteId>    -> simulates an edit from another device (revision + 1)
 *   POST /__mock/delete?id=<noteId>  -> simulates a delete from another device (tombstone)
 *   POST /__mock/config              -> { s3_backup?: boolean, backupOutcome?: 'succeeded' | 'failed', latencyMs?: number }
 *   GET  /__mock/state               -> ids and revisions of live notes
 */

interface MockNote {
  id: string;
  title: string;
  body: string;
  folder: string;
  tags: string[];
  created_at: string;
  updated_at: string;
  revision: number;
  deleted: boolean;
}

interface MockBackupRun {
  id: string;
  trigger: string;
  status: 'running' | 'succeeded' | 'failed';
  object_key: string;
  size_bytes: number;
  sha256: string;
  started_at: string;
  finished_at: string | null;
  deleted_objects: number;
  message: string;
  /** Internal: when the simulated job should finish (ms epoch). Not sent to clients. */
  _finishAt?: number;
}

const TOKEN = 'demo';
const COOKIE_NAME = 'inote_session';
const COOKIE_VALUE = 'mock-session-v1';
const MAX_FAILURES = 5;
const LOCK_SECONDS = 8;

const LIMITS = {
  note_body_bytes: 2097152,
  title_chars: 512,
  folder_chars: 255,
  tags_max: 32,
  tag_chars: 64,
  push_ops_max: 100,
  push_body_bytes: 16777216,
  note_request_body_bytes: 4194304,
  pull_limit_default: 100,
  pull_limit_max: 500,
  list_limit_default: 50,
  list_limit_max: 200,
  backups_limit_default: 20,
  backups_limit_max: 50,
};

function nowIso(): string {
  return new Date().toISOString();
}

function minutesAgo(minutes: number): string {
  return new Date(Date.now() - minutes * 60_000).toISOString();
}

function hoursAgo(hours: number): string {
  return new Date(Date.now() - hours * 3600_000).toISOString();
}

function daysAgo(days: number): string {
  return new Date(Date.now() - days * 86400_000).toISOString();
}

function uuid(): string {
  const bytes = new Uint8Array(16);
  for (let i = 0; i < 16; i++) bytes[i] = Math.floor(Math.random() * 256);
  bytes[6] = (bytes[6] & 0x0f) | 0x40;
  bytes[8] = (bytes[8] & 0x3f) | 0x80;
  const hex = Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}

function sha256Fake(): string {
  let out = '';
  for (let i = 0; i < 64; i++) out += Math.floor(Math.random() * 16).toString(16);
  return out;
}

/** Mirrors the server normalization described in docs/api.md (1.1). */
function normalizeNoteInput(input: { title?: unknown; body?: unknown; folder?: unknown; tags?: unknown }): {
  title: string;
  body: string;
  folder: string;
  tags: string[];
} {
  const title = typeof input.title === 'string' ? input.title.trim() : '';
  const body = typeof input.body === 'string' ? input.body : '';
  let folder = typeof input.folder === 'string' ? input.folder.trim() : '';
  folder = folder
    .replace(/\\/g, '/')
    .split('/')
    .map((part) => part.trim())
    .filter((part) => part !== '')
    .join('/');
  const rawTags = Array.isArray(input.tags) ? input.tags : [];
  const seen = new Set<string>();
  const tags: string[] = [];
  for (const raw of rawTags) {
    if (typeof raw !== 'string') continue;
    const tag = raw.trim().replace(/^#+/, '').trim();
    if (!tag || seen.has(tag)) continue;
    seen.add(tag);
    tags.push(tag);
  }
  return { title, body, folder, tags };
}

function validationError(field: string, message: string): { status: number; body: unknown } {
  return { status: 400, body: { error: { code: 'validation_failed', message, details: { field } } } };
}

function validateNoteFields(note: { title: string; body: string; folder: string; tags: string[] }): { status: number; body: unknown } | null {
  if (Array.from(note.title).length > LIMITS.title_chars) return validationError('title', 'title is too long');
  if (Buffer.byteLength(note.body, 'utf8') > LIMITS.note_body_bytes) return validationError('body', 'body is too large');
  if (Array.from(note.folder).length > LIMITS.folder_chars) return validationError('folder', 'folder is too long');
  if (note.tags.length > LIMITS.tags_max) return validationError('tags', 'too many tags');
  for (let i = 0; i < note.tags.length; i++) {
    if (Array.from(note.tags[i]).length > LIMITS.tag_chars) return validationError(`tags[${i}]`, 'tag is too long');
  }
  return null;
}

function seedNotes(): MockNote[] {
  const seed: Array<Omit<MockNote, 'id' | 'created_at' | 'updated_at' | 'revision' | 'deleted'> & { at: string }> = [
    {
      title: '在纸上思考',
      folder: 'writing',
      tags: ['随笔', '方法'],
      at: minutesAgo(12),
      body: `# 在纸上思考

写作不是把已经想清楚的东西记下来，而是**借由写作把它想清楚**。

## 为什么是纸

- 纸不会弹出通知
- 每一笔都留下痕迹，思路的来路清晰可见
- 写错了就划掉，不必假装从未犯错

> 慢慢来，比较快。

## 今天的练习

- [x] 晨间三页纸
- [ ] 把上周的会议记录整理成三条结论
- [ ] 给未来的自己写一段话

## 一个小工具

\`\`\`ts
function greet(name: string): string {
  return \`你好，\${name}\`;
}
\`\`\`

更多方法可以参考 [Writing to Think](https://example.com/writing-to-think)。

| 时段 | 做什么 | 时长 |
| --- | --- | --- |
| 早晨 | 自由书写 | 20 分钟 |
| 午后 | 整理摘录 | 10 分钟 |
| 睡前 | 回顾一页 | 5 分钟 |

---

*写于一个安静的午后。*
`,
    },
    {
      title: 'Rust 所有权笔记',
      folder: 'reading',
      tags: ['rust', 'reading'],
      at: hoursAgo(3),
      body: `# Rust 所有权笔记

每次读《The Rust Programming Language》的所有权一章，都会有一点新的体会。

1. 每个值都有一个所有者
2. 同一时间只能有一个所有者
3. 所有者离开作用域时，值被丢弃

\`\`\`rust
fn main() {
    let s = String::from("hello");
    takes_ownership(s);
    // println!("{}", s); // 这里会报错：s 已经被移动
}

fn takes_ownership(some_string: String) {
    println!("{}", some_string);
}
\`\`\`

> 借用检查器不是敌人，而是一位严格的编辑。

接下来想读：生命周期与 trait 对象。
`,
    },
    {
      title: 'Weekly review — week 52',
      folder: 'work',
      tags: ['review'],
      at: hoursAgo(20),
      body: `# Weekly review — week 52

## Highlights

- Shipped the new **sync endpoint** with conflict detection
- Wrote the backup restore runbook
- *Finally* cleaned up the TODO list

## Open questions

- Should the web editor support offline drafts?
- How do we surface failed backups earlier?

## Next week

- [ ] Finish the editor polish pass
- [ ] Run a restore drill from S3
- [ ] Review the API docs with the team

\`\`\`bash
git log --oneline --since="1 week ago" | head -20
\`\`\`
`,
    },
    {
      title: '读《置身事内》',
      folder: 'reading',
      tags: ['book', 'reading'],
      at: daysAgo(1),
      body: `# 读《置身事内》

## 摘录

> 地方政府不仅是政策的执行者，也是经济发展的深度参与者。

## 感想

书里把很多看似宏大的经济现象，落到了具体的人和事上。读完之后，再看到新闻里的数字，会忍不住多想一步：**钱从哪里来，又到哪里去？**

## 想继续了解

- 土地财政的来龙去脉
- 产业引导基金如何运作
- 城投平台的风险边界

---

还可以顺带读一读作者在 [播客](https://example.com/podcast) 里的访谈。
`,
    },
    {
      title: '周末买菜清单',
      folder: '',
      tags: ['生活'],
      at: daysAgo(2),
      body: `# 周末买菜清单

- [x] 西红柿 三个
- [ ] 鸡蛋 一盒
- [ ] 小青菜 两把
- [ ] 豆腐 一块
- [ ] 挂面

路过花市的话，再带一束洋甘菊回来。
`,
    },
    {
      title: 'Home lab setup',
      folder: 'work/infra',
      tags: ['homelab', 'ops'],
      at: daysAgo(4),
      body: `# Home lab setup

Small notes on the box under the desk.

## Services

| Service | Port | Notes |
| --- | --- | --- |
| inote | 8080 | notes + backups |
| caddy | 443 | TLS termination |
| uptime-kuma | 3001 | alerts to email |

## Backup policy

- Database snapshot every night
- Upload to S3 bucket \`homelab-backups\`
- Keep **7** daily, **4** weekly, **6** monthly

> Test a restore before you need one.
`,
    },
    {
      title: '会议纪要：编辑器改版',
      folder: 'work',
      tags: ['会议', 'design'],
      at: daysAgo(6),
      body: `# 会议纪要：编辑器改版

## 结论

1. 三栏布局保留，但把**编辑区作为主角**
2. 自动保存静默进行，只用一个状态胶囊提示
3. 冲突时不覆盖，默认保留用户的版本为副本

## 待办

- [x] 确定配色：米色纸张 + 朱砂点缀
- [ ] 补充移动端断点
- [ ] 走查键盘操作

## 备注

> 「好工具应该安静地待在一边。」
`,
    },
    {
      title: '随手记',
      folder: '',
      tags: [],
      at: daysAgo(9),
      body: `地铁上想到的一句话：

**好的名字会自己解释一半。**

还有半句没想好，先记下来。
`,
    },
    {
      title: 'A short note on focus',
      folder: '',
      tags: ['focus'],
      at: daysAgo(12),
      body: `# A short note on focus

Focus is less about willpower and more about **removing choices**.

- One tab. One document.
- Phone in another room.
- A timer on the desk, not on the screen.

Sometimes the quietest room is the one you build yourself.
`,
    },
    {
      title: '旅行清单 · 京都',
      folder: 'life',
      tags: ['travel'],
      at: daysAgo(15),
      body: `# 旅行清单 · 京都

## 想去的地方

- 鸭川边散步
- 哲学之道
- 锦市场
- 一家开在巷子里的旧书店

## 行李

- [x] 护照
- [ ] 充电宝
- [ ] 一本薄薄的书
- [ ] 布鞋

> 行程不必排满，留半天给偶遇。
`,
    },
  ];
  return seed.map((item, index) => {
    const revision = 1 + ((index * 3) % 5);
    const created = new Date(Date.parse(item.at) - 86400_000 * 2).toISOString();
    return {
      id: uuid(),
      title: item.title,
      body: item.body,
      folder: item.folder,
      tags: item.tags,
      created_at: created,
      updated_at: item.at,
      revision,
      deleted: false,
    };
  });
}

function seedBackups(): MockBackupRun[] {
  return [
    {
      id: uuid(),
      trigger: 'scheduled',
      status: 'succeeded',
      object_key: `inote/backups/${new Date(Date.now() - 86400_000).toISOString().slice(0, 10).replace(/-/g, '/')}/inote-${Date.now()}-3f9a1c2b.db.gz`,
      size_bytes: 148_920,
      sha256: sha256Fake(),
      started_at: daysAgo(1),
      finished_at: new Date(Date.parse(daysAgo(1)) + 2300).toISOString(),
      deleted_objects: 1,
      message: '',
    },
    {
      id: uuid(),
      trigger: 'manual',
      status: 'succeeded',
      object_key: `inote/backups/2026/12/28/inote-20261228T090500Z-a91c4d2e.db.gz`,
      size_bytes: 141_200,
      sha256: sha256Fake(),
      started_at: daysAgo(2),
      finished_at: new Date(Date.parse(daysAgo(2)) + 1800).toISOString(),
      deleted_objects: 0,
      message: '',
    },
    {
      id: uuid(),
      trigger: 'scheduled',
      status: 'failed',
      object_key: '',
      size_bytes: 0,
      sha256: '',
      started_at: daysAgo(3),
      finished_at: new Date(Date.parse(daysAgo(3)) + 4200).toISOString(),
      deleted_objects: 0,
      message: 'S3 upload timed out after 30s (connection reset by peer)',
    },
  ];
}

function seedBackupsWithKind(): MockBackupRun[] {
  const list = seedBackups();
  // Fix static dates in the second item so they stay relative to now.
  list[1].object_key = `inote/backups/${new Date(Date.parse(list[1].started_at)).toISOString().slice(0, 10).replace(/-/g, '/')}/inote-${Date.parse(list[1].started_at)}-a91c4d2e.db.gz`;
  return list;
}

interface MockState {
  notes: MockNote[];
  backups: MockBackupRun[];
  s3: boolean;
  intervalSeconds: number;
  retention: { daily: number; weekly: number; monthly: number };
  latencyMs: number;
  backupOutcome: 'succeeded' | 'failed';
  failures: number;
  lockedUntil: number;
}

function createState(): MockState {
  return {
    notes: seedNotes(),
    backups: seedBackupsWithKind(),
    s3: true,
    intervalSeconds: 86400,
    retention: { daily: 7, weekly: 4, monthly: 6 },
    latencyMs: 120,
    backupOutcome: 'succeeded',
    failures: 0,
    lockedUntil: 0,
  };
}

function parseCookies(header: string | undefined): Record<string, string> {
  const out: Record<string, string> = {};
  if (!header) return out;
  for (const part of header.split(';')) {
    const eq = part.indexOf('=');
    if (eq < 0) continue;
    const name = part.slice(0, eq).trim();
    const value = part.slice(eq + 1).trim();
    if (name) out[name] = decodeURIComponent(value);
  }
  return out;
}

function readBody(req: IncomingMessage): Promise<string> {
  return new Promise((resolve, reject) => {
    const chunks: Buffer[] = [];
    req.on('data', (chunk: Buffer | string) => chunks.push(typeof chunk === 'string' ? Buffer.from(chunk) : chunk));
    req.on('end', () => resolve(Buffer.concat(chunks).toString('utf8')));
    req.on('error', reject);
  });
}

function json(res: ServerResponse, status: number, body: unknown, headers: Record<string, string> = {}): void {
  const payload = JSON.stringify(body);
  res.statusCode = status;
  res.setHeader('Content-Type', 'application/json; charset=utf-8');
  res.setHeader('Cache-Control', 'no-store');
  for (const [name, value] of Object.entries(headers)) res.setHeader(name, value);
  res.end(payload);
}

function empty(res: ServerResponse, status: number, headers: Record<string, string> = {}): void {
  res.statusCode = status;
  res.setHeader('Cache-Control', 'no-store');
  for (const [name, value] of Object.entries(headers)) res.setHeader(name, value);
  res.end();
}

function errorEnvelope(code: string, message: string, details?: unknown): unknown {
  const error: Record<string, unknown> = { code, message };
  if (details !== undefined) error.details = details;
  return { error };
}

function conflictBody(current: MockNote): unknown {
  return { error: { code: 'conflict', message: 'note has been modified on the server' }, current };
}

function publicNote(note: MockNote): MockNote {
  return { ...note, tags: [...note.tags] };
}

function publicRun(run: MockBackupRun): Omit<MockBackupRun, '_finishAt'> {
  const { _finishAt: _ignored, ...rest } = run;
  void _ignored;
  return rest;
}

function compareNotes(a: MockNote, b: MockNote): number {
  const diff = Date.parse(b.updated_at) - Date.parse(a.updated_at);
  if (diff !== 0) return diff;
  return a.id < b.id ? -1 : a.id > b.id ? 1 : 0;
}

function liveNotes(state: MockState): MockNote[] {
  return state.notes.filter((note) => !note.deleted);
}

function facetsOf(state: MockState): { folders: Array<{ name: string; count: number }>; tags: Array<{ name: string; count: number }> } {
  const folders = new Map<string, number>();
  const tags = new Map<string, number>();
  for (const note of liveNotes(state)) {
    if (note.folder) folders.set(note.folder, (folders.get(note.folder) ?? 0) + 1);
    for (const tag of note.tags) tags.set(tag, (tags.get(tag) ?? 0) + 1);
  }
  const folderList = Array.from(folders, ([name, count]) => ({ name, count })).sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
  const tagList = Array.from(tags, ([name, count]) => ({ name, count })).sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
  return { folders: folderList, tags: tagList };
}

function settleBackups(state: MockState): void {
  const now = Date.now();
  for (const run of state.backups) {
    if (run.status !== 'running' || run._finishAt === undefined || now < run._finishAt) continue;
    delete run._finishAt;
    run.finished_at = new Date(now).toISOString();
    if (state.backupOutcome === 'failed') {
      run.status = 'failed';
      run.object_key = '';
      run.size_bytes = 0;
      run.sha256 = '';
      run.deleted_objects = 0;
      run.message = 'S3 upload failed: connection reset by peer';
    } else {
      run.status = 'succeeded';
      const stamp = new Date(now).toISOString().replace(/[-:]/g, '').replace(/\.\d+Z$/, 'Z');
      run.object_key = `inote/backups/${new Date(now).toISOString().slice(0, 10).replace(/-/g, '/')}/inote-${stamp}-${Math.floor(Math.random() * 0xffffffff).toString(16).padStart(8, '0')}.db.gz`;
      run.size_bytes = 150_000 + Math.floor(Math.random() * 8_000);
      run.sha256 = sha256Fake();
      run.deleted_objects = 1;
      run.message = '';
    }
  }
}

function makeMiddleware() {
  const state: MockState = createState();

  return async (req: IncomingMessage, res: ServerResponse, next: () => void): Promise<void> => {
    const method = (req.method ?? 'GET').toUpperCase();
    const rawUrl = req.url ?? '/';
    const url = new URL(rawUrl, 'http://mock.local');
    const path = url.pathname;

    const isApi = path.startsWith('/api/v1/');
    const isMockControl = path.startsWith('/__mock/');
    if (!isApi && !isMockControl) {
      next();
      return;
    }

    settleBackups(state);

    try {
      if (isMockControl) {
        await handleControl(state, method, path, url, req, res);
        return;
      }

      // Simulated network latency (configurable via /__mock/config for QA).
      if (state.latencyMs > 0) await new Promise((resolve) => setTimeout(resolve, state.latencyMs));

      const sub = path.slice('/api/v1'.length);
      const cookies = parseCookies(req.headers.cookie);
      const authed = cookies[COOKIE_NAME] === COOKIE_VALUE;
      const isSessionPath = sub === '/session';

      // ---- Session endpoints (no auth required) ----
      if (isSessionPath && method === 'GET') {
        json(res, 200, authed ? { authenticated: true, expires_at: new Date(Date.now() + 30 * 86400_000).toISOString() } : { authenticated: false, expires_at: null });
        return;
      }
      if (isSessionPath && method === 'POST') {
        const now = Date.now();
        if (state.lockedUntil > now) {
          const retryAfter = Math.max(1, Math.ceil((state.lockedUntil - now) / 1000));
          json(res, 429, errorEnvelope('rate_limited', 'too many login attempts'), { 'Retry-After': String(retryAfter) });
          return;
        }
        const raw = await readBody(req);
        let token = '';
        try {
          const parsed = JSON.parse(raw) as { token?: unknown };
          if (typeof parsed.token === 'string') token = parsed.token;
        } catch {
          json(res, 400, errorEnvelope('invalid_request', 'invalid JSON body'));
          return;
        }
        if (token === '') {
          json(res, 400, errorEnvelope('validation_failed', 'token is required', { field: 'token' }));
          return;
        }
        if (token !== TOKEN) {
          state.failures += 1;
          if (state.failures >= MAX_FAILURES) {
            state.lockedUntil = now + LOCK_SECONDS * 1000;
            state.failures = 0;
            json(res, 429, errorEnvelope('rate_limited', 'too many login attempts'), { 'Retry-After': String(LOCK_SECONDS) });
            return;
          }
          json(res, 401, errorEnvelope('unauthorized', 'invalid token'));
          return;
        }
        state.failures = 0;
        res.setHeader('Set-Cookie', `${COOKIE_NAME}=${COOKIE_VALUE}; Path=/; HttpOnly; SameSite=Strict; Max-Age=${30 * 86400}`);
        empty(res, 204);
        return;
      }
      if (isSessionPath && method === 'DELETE') {
        res.setHeader('Set-Cookie', `${COOKIE_NAME}=; Path=/; HttpOnly; SameSite=Strict; Max-Age=0`);
        empty(res, 204);
        return;
      }

      // ---- CSRF header for cookie-authenticated writes ----
      if (method !== 'GET' && method !== 'HEAD') {
        const csrf = req.headers['x-inote-request'];
        if (csrf !== '1') {
          json(res, 403, errorEnvelope('forbidden', 'missing X-Inote-Request header'));
          return;
        }
      }

      if (!authed) {
        json(res, 401, errorEnvelope('unauthorized', 'authentication required'));
        return;
      }

      // ---- Meta ----
      if (sub === '/meta' && method === 'GET') {
        json(res, 200, {
          version: '0.1.0-mock',
          api_version: 'v1',
          server_time: nowIso(),
          latest_seq: 42,
          features: { s3_backup: state.s3 },
          limits: LIMITS,
        });
        return;
      }

      // ---- Facets ----
      if (sub === '/facets' && method === 'GET') {
        json(res, 200, facetsOf(state));
        return;
      }

      // ---- Notes collection ----
      if (sub === '/notes' && method === 'GET') {
        const q = (url.searchParams.get('q') ?? '').trim().toLowerCase();
        const hasFolder = url.searchParams.has('folder');
        const folder = hasFolder ? (url.searchParams.get('folder') ?? '') : null;
        const tag = url.searchParams.has('tag') ? (url.searchParams.get('tag') ?? '') : null;
        const rawLimit = url.searchParams.get('limit');
        const rawOffset = url.searchParams.get('offset');
        const limit = rawLimit === null ? LIMITS.list_limit_default : Number(rawLimit);
        const offset = rawOffset === null ? 0 : Number(rawOffset);
        if (!Number.isInteger(limit) || limit < 1 || limit > LIMITS.list_limit_max) {
          json(res, 400, errorEnvelope('validation_failed', 'limit out of range', { field: 'limit' }));
          return;
        }
        if (!Number.isInteger(offset) || offset < 0) {
          json(res, 400, errorEnvelope('validation_failed', 'offset out of range', { field: 'offset' }));
          return;
        }
        let filtered = liveNotes(state);
        if (q !== '') {
          filtered = filtered.filter((note) => note.title.toLowerCase().includes(q) || note.body.toLowerCase().includes(q));
        }
        if (folder !== null) filtered = filtered.filter((note) => note.folder === folder);
        if (tag !== null) filtered = filtered.filter((note) => note.tags.includes(tag));
        filtered = filtered.slice().sort(compareNotes);
        json(res, 200, {
          items: filtered.slice(offset, offset + limit).map(publicNote),
          total: filtered.length,
          limit,
          offset,
        });
        return;
      }

      if (sub === '/notes' && method === 'POST') {
        const raw = await readBody(req);
        let parsed: Record<string, unknown> = {};
        if (raw !== '') {
          try {
            parsed = JSON.parse(raw) as Record<string, unknown>;
          } catch {
            json(res, 400, errorEnvelope('invalid_request', 'invalid JSON body'));
            return;
          }
        }
        const normalized = normalizeNoteInput(parsed);
        const invalid = validateNoteFields(normalized);
        if (invalid) {
          json(res, invalid.status, invalid.body);
          return;
        }
        const now = nowIso();
        const note: MockNote = {
          id: uuid(),
          ...normalized,
          created_at: now,
          updated_at: now,
          revision: 1,
          deleted: false,
        };
        state.notes.push(note);
        json(res, 201, publicNote(note), { Location: `/api/v1/notes/${note.id}` });
        return;
      }

      // ---- Note item ----
      const noteMatch = /^\/notes\/([^/]+)$/.exec(sub);
      if (noteMatch) {
        const id = decodeURIComponent(noteMatch[1]);
        const note = state.notes.find((item) => item.id === id) ?? null;
        if (method === 'GET') {
          if (!note || note.deleted) {
            json(res, 404, errorEnvelope('not_found', 'note not found'));
            return;
          }
          json(res, 200, publicNote(note));
          return;
        }
        if (method === 'PUT') {
          const raw = await readBody(req);
          let parsed: Record<string, unknown>;
          try {
            parsed = JSON.parse(raw) as Record<string, unknown>;
          } catch {
            json(res, 400, errorEnvelope('invalid_request', 'invalid JSON body'));
            return;
          }
          if (typeof parsed.title !== 'string' || typeof parsed.body !== 'string' || typeof parsed.folder !== 'string' || !Array.isArray(parsed.tags) || typeof parsed.base_revision !== 'number') {
            json(res, 400, errorEnvelope('validation_failed', 'missing required field', { field: 'base_revision' }));
            return;
          }
          if (!Number.isInteger(parsed.base_revision) || parsed.base_revision < 1) {
            json(res, 400, errorEnvelope('validation_failed', 'base_revision must be >= 1', { field: 'base_revision' }));
            return;
          }
          if (!note) {
            json(res, 404, errorEnvelope('not_found', 'note not found'));
            return;
          }
          if (note.deleted) {
            json(res, 409, conflictBody(note));
            return;
          }
          const normalized = normalizeNoteInput(parsed);
          const invalid = validateNoteFields(normalized);
          if (invalid) {
            json(res, invalid.status, invalid.body);
            return;
          }
          const unchanged =
            note.title === normalized.title &&
            note.body === normalized.body &&
            note.folder === normalized.folder &&
            note.tags.length === normalized.tags.length &&
            note.tags.every((tag, index) => tag === normalized.tags[index]);
          if (unchanged) {
            json(res, 200, publicNote(note));
            return;
          }
          if (parsed.base_revision !== note.revision) {
            json(res, 409, conflictBody(note));
            return;
          }
          note.title = normalized.title;
          note.body = normalized.body;
          note.folder = normalized.folder;
          note.tags = normalized.tags;
          note.revision += 1;
          note.updated_at = nowIso();
          json(res, 200, publicNote(note));
          return;
        }
        if (method === 'DELETE') {
          const rawBase = url.searchParams.get('base_revision');
          const baseRevision = rawBase === null ? NaN : Number(rawBase);
          if (!Number.isInteger(baseRevision) || baseRevision < 1) {
            json(res, 400, errorEnvelope('validation_failed', 'base_revision must be >= 1', { field: 'base_revision' }));
            return;
          }
          if (!note) {
            json(res, 404, errorEnvelope('not_found', 'note not found'));
            return;
          }
          if (note.deleted) {
            empty(res, 204);
            return;
          }
          if (baseRevision !== note.revision) {
            json(res, 409, conflictBody(note));
            return;
          }
          note.deleted = true;
          note.title = '';
          note.body = '';
          note.folder = '';
          note.tags = [];
          note.revision += 1;
          note.updated_at = nowIso();
          empty(res, 204);
          return;
        }
      }

      // ---- Backups ----
      if (sub === '/backups' && method === 'GET') {
        const rawLimit = url.searchParams.get('limit');
        const limit = rawLimit === null ? LIMITS.backups_limit_default : Number(rawLimit);
        if (!Number.isInteger(limit) || limit < 1 || limit > LIMITS.backups_limit_max) {
          json(res, 400, errorEnvelope('validation_failed', 'limit out of range', { field: 'limit' }));
          return;
        }
        const items = state.backups
          .slice()
          .sort((a, b) => Date.parse(b.started_at) - Date.parse(a.started_at))
          .slice(0, limit)
          .map(publicRun);
        json(res, 200, {
          enabled: state.s3,
          interval_seconds: state.intervalSeconds,
          retention: state.retention,
          items,
        });
        return;
      }

      if (sub === '/backups/run' && method === 'POST') {
        if (!state.s3) {
          json(res, 503, errorEnvelope('backup_disabled', 'S3 backup is not configured'));
          return;
        }
        const running = state.backups.find((run) => run.status === 'running');
        if (running) {
          json(res, 409, errorEnvelope('backup_in_progress', 'a backup is already running'));
          return;
        }
        const started = Date.now();
        const run: MockBackupRun = {
          id: uuid(),
          trigger: 'manual',
          status: 'running',
          object_key: '',
          size_bytes: 0,
          sha256: '',
          started_at: new Date(started).toISOString(),
          finished_at: null,
          deleted_objects: 0,
          message: '',
          _finishAt: started + 2600,
        };
        state.backups.push(run);
        json(res, 202, { run: publicRun(run) }, { Location: `/api/v1/backups/${run.id}` });
        return;
      }

      const backupMatch = /^\/backups\/([^/]+)$/.exec(sub);
      if (backupMatch && method === 'GET') {
        const id = decodeURIComponent(backupMatch[1]);
        const run = state.backups.find((item) => item.id === id);
        if (!run) {
          json(res, 404, errorEnvelope('not_found', 'backup run not found'));
          return;
        }
        json(res, 200, publicRun(run));
        return;
      }

      json(res, 404, errorEnvelope('not_found', `no mock route for ${method} ${path}`));
    } catch (err) {
      json(res, 500, errorEnvelope('internal_error', err instanceof Error ? err.message : 'mock failure'));
    }
  };
}

async function handleControl(
  state: MockState,
  method: string,
  path: string,
  url: URL,
  req: IncomingMessage,
  res: ServerResponse,
): Promise<void> {
  if (method === 'GET' && path === '/__mock/state') {
    json(res, 200, {
      s3: state.s3,
      backupOutcome: state.backupOutcome,
      latencyMs: state.latencyMs,
      lockedUntil: state.lockedUntil || null,
      notes: liveNotes(state)
        .slice()
        .sort(compareNotes)
        .map((note) => ({ id: note.id, title: note.title, revision: note.revision, folder: note.folder, tags: note.tags })),
      backups: state.backups.map((run) => ({ id: run.id, status: run.status, trigger: run.trigger })),
    });
    return;
  }

  if (method !== 'POST') {
    json(res, 405, errorEnvelope('invalid_request', 'method not allowed'));
    return;
  }
  const raw = await readBody(req);
  let body: Record<string, unknown> = {};
  if (raw.trim() !== '') {
    try {
      body = JSON.parse(raw) as Record<string, unknown>;
    } catch {
      json(res, 400, errorEnvelope('invalid_request', 'invalid JSON body'));
      return;
    }
  }

  if (path === '/__mock/bump') {
    const id = url.searchParams.get('id') ?? '';
    const note = state.notes.find((item) => item.id === id && !item.deleted);
    if (!note) {
      json(res, 404, errorEnvelope('not_found', 'note not found'));
      return;
    }
    const suffix = typeof body.titleSuffix === 'string' ? body.titleSuffix : '';
    if (suffix && !note.title.endsWith(suffix)) note.title = `${note.title}${suffix}`.trim();
    note.body = `${note.body}\n\n> 这段内容来自另一台设备的修改（${new Date().toLocaleTimeString('zh-CN', { hour12: false })}）。\n`;
    note.revision += 1;
    note.updated_at = nowIso();
    json(res, 200, publicNote(note));
    return;
  }

  if (path === '/__mock/delete') {
    const id = url.searchParams.get('id') ?? '';
    const note = state.notes.find((item) => item.id === id && !item.deleted);
    if (!note) {
      json(res, 404, errorEnvelope('not_found', 'note not found'));
      return;
    }
    note.deleted = true;
    note.title = '';
    note.body = '';
    note.folder = '';
    note.tags = [];
    note.revision += 1;
    note.updated_at = nowIso();
    empty(res, 204);
    return;
  }

  if (path === '/__mock/config') {
    if (typeof body.s3_backup === 'boolean') state.s3 = body.s3_backup;
    if (body.backupOutcome === 'succeeded' || body.backupOutcome === 'failed') state.backupOutcome = body.backupOutcome;
    if (typeof body.latencyMs === 'number' && body.latencyMs >= 0) state.latencyMs = body.latencyMs;
    if (body.reset === true) {
      state.notes = seedNotes();
      state.backups = seedBackupsWithKind();
      state.failures = 0;
      state.lockedUntil = 0;
    }
    json(res, 200, { ok: true, s3: state.s3, backupOutcome: state.backupOutcome, latencyMs: state.latencyMs });
    return;
  }

  json(res, 404, errorEnvelope('not_found', `unknown mock control ${path}`));
}

/** Vite plugin: serves the in-memory mock API during `vite` dev and `vite preview` only. */
export function inoteMockPlugin(): Plugin {
  const middleware = makeMiddleware();
  return {
    name: 'inote-mock-api',
    apply: (_config, env) => env.command === 'serve',
    configureServer(server) {
      server.middlewares.use((req, res, next) => {
        void middleware(req, res, next);
      });
    },
    configurePreviewServer(server) {
      server.middlewares.use((req, res, next) => {
        void middleware(req, res, next);
      });
    },
  };
}
