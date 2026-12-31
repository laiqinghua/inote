//! Local SQLite storage: schema/migrations, note CRUD, local search and
//! transactional local mutations with outbox maintenance.
//!
//! `LocalStore` owns a single connection and is meant to live on the single
//! writer worker thread (`docs/architecture.md` §5.2, §13). Local edits update
//! `notes`, the outbox row and `local_seq` in one `BEGIN IMMEDIATE`
//! transaction so a crash can never leave them inconsistent.
//!
//! Remote-change application lives in `sync.rs` but uses the helpers exposed
//! here so that every write path shares the same SQL.

use std::collections::HashMap;
use std::path::Path;

use rusqlite::{params, Connection, OptionalExtension, Row, Transaction, TransactionBehavior};

use crate::clock::Clock;
use crate::config::ensure_private_dir;
use crate::error::{Error, Result};
use crate::models::{normalize_folder, normalize_tag, LocalNote, NoteInput};
use crate::outbox::{new_note_id, new_op_id, OutboxRow, OutboxSnapshot};

/// Current local schema version (`PRAGMA user_version`).
pub const SCHEMA_VERSION: i64 = 1;
/// SQLite busy timeout in milliseconds.
pub const BUSY_TIMEOUT_MS: u64 = 5_000;
/// Default number of notes returned by [`LocalStore::list_notes`].
pub const LIST_LIMIT_DEFAULT: u32 = 50;
/// Maximum number of notes returned by [`LocalStore::list_notes`].
pub const LIST_LIMIT_MAX: u32 = 500;

pub const META_CURSOR: &str = "cursor";
pub const META_LAST_SYNC_AT: &str = "last_sync_at";
pub const META_NEEDS_BOOTSTRAP: &str = "needs_bootstrap";
pub const META_DEVICE_ID: &str = "device_id";
pub const META_FTS_ENABLED: &str = "fts_enabled";
pub const META_LOCAL_SEQ: &str = "local_seq";
pub const META_SCHEMA_VERSION: &str = "schema_version";

const NOTE_COLS: &str =
    "id, title, body, folder, tags_json, created_at, updated_at, revision, deleted, dirty, local_seq";
const OUTBOX_COLS: &str = "op_id, note_id, base_revision, snapshot_json, local_seq, created_at";

const SCHEMA_V1: &str = r#"
CREATE TABLE IF NOT EXISTS notes (
    id          TEXT PRIMARY KEY NOT NULL,
    title       TEXT NOT NULL,
    body        TEXT NOT NULL,
    folder      TEXT NOT NULL,
    tags_json   TEXT NOT NULL,
    created_at  TEXT NOT NULL,
    updated_at  TEXT NOT NULL,
    revision    INTEGER NOT NULL,
    deleted     INTEGER NOT NULL CHECK (deleted IN (0, 1)),
    dirty       INTEGER NOT NULL CHECK (dirty IN (0, 1)),
    local_seq   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_notes_live_updated
    ON notes (deleted, updated_at DESC, id ASC);

CREATE TABLE IF NOT EXISTS outbox (
    op_id          TEXT PRIMARY KEY NOT NULL,
    note_id        TEXT NOT NULL UNIQUE REFERENCES notes(id) ON DELETE CASCADE,
    base_revision  INTEGER NOT NULL,
    snapshot_json  TEXT NOT NULL,
    local_seq      INTEGER NOT NULL,
    created_at     TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS meta (
    key   TEXT PRIMARY KEY NOT NULL,
    value TEXT NOT NULL
);
"#;

const FTS_TRIGGERS: &str = r#"
CREATE TRIGGER IF NOT EXISTS notes_fts_ai AFTER INSERT ON notes BEGIN
    INSERT INTO notes_fts(rowid, title, body) VALUES (new.rowid, new.title, new.body);
END;
CREATE TRIGGER IF NOT EXISTS notes_fts_ad AFTER DELETE ON notes BEGIN
    INSERT INTO notes_fts(notes_fts, rowid, title, body) VALUES ('delete', old.rowid, old.title, old.body);
END;
CREATE TRIGGER IF NOT EXISTS notes_fts_au AFTER UPDATE ON notes BEGIN
    INSERT INTO notes_fts(notes_fts, rowid, title, body) VALUES ('delete', old.rowid, old.title, old.body);
    INSERT INTO notes_fts(rowid, title, body) VALUES (new.rowid, new.title, new.body);
END;
"#;

const DROP_FTS: &str = r#"
DROP TRIGGER IF EXISTS notes_fts_ai;
DROP TRIGGER IF EXISTS notes_fts_ad;
DROP TRIGGER IF EXISTS notes_fts_au;
DROP TABLE IF EXISTS notes_fts;
"#;

/// Filters for [`LocalStore::list_notes`].
#[derive(Debug, Clone, Default)]
pub struct ListParams {
    /// Full-text query (literal substring over title/body; trimmed; empty = none).
    pub query: Option<String>,
    /// Exact folder match. `Some("")` selects uncategorized notes.
    pub folder: Option<String>,
    /// Exact tag match after tag normalization.
    pub tag: Option<String>,
    /// Maximum number of notes (default [`LIST_LIMIT_DEFAULT`], clamped to `[1, LIST_LIMIT_MAX]`).
    pub limit: Option<u32>,
    /// Offset for pagination (default 0).
    pub offset: Option<u32>,
}

impl ListParams {
    pub fn new() -> Self {
        ListParams::default()
    }

    /// Set the full-text query.
    pub fn query(mut self, query: impl Into<String>) -> Self {
        self.query = Some(query.into());
        self
    }

    /// Filter by exact folder (`""` = uncategorized).
    pub fn folder(mut self, folder: impl Into<String>) -> Self {
        self.folder = Some(folder.into());
        self
    }

    /// Filter by exact tag (normalized like note tags, case-sensitive).
    pub fn tag(mut self, tag: impl Into<String>) -> Self {
        self.tag = Some(tag.into());
        self
    }

    pub fn limit(mut self, limit: u32) -> Self {
        self.limit = Some(limit);
        self
    }

    pub fn offset(mut self, offset: u32) -> Self {
        self.offset = Some(offset);
        self
    }
}

/// A folder or tag with its live note count.
#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct Facet {
    pub name: String,
    pub count: i64,
}

/// Folder and tag counts over live notes, sorted by name (byte order).
#[derive(Debug, Clone, Default, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct Facets {
    pub folders: Vec<Facet>,
    pub tags: Vec<Facet>,
}

/// Local sync state summary (`show-status` / UI status bar).
#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct SyncStatus {
    /// Last applied server change sequence; `None` before the first bootstrap.
    pub cursor: Option<i64>,
    /// Last fully successful sync time (server time string).
    pub last_sync_at: Option<String>,
    /// True when the next cycle must run bootstrap (no cursor yet, server
    /// rollback detected, or explicitly requested).
    pub needs_bootstrap: bool,
    /// Number of pending outbox rows.
    pub pending_outbox: i64,
    /// Number of live (non-deleted) local notes.
    pub live_notes: i64,
    /// Number of local rows including stored tombstones.
    pub total_notes: i64,
    /// True when local search uses the FTS5 trigram index (otherwise LIKE).
    pub fts_enabled: bool,
}

/// Single-connection local SQLite store.
pub struct LocalStore {
    conn: Connection,
    fts_enabled: bool,
    /// In-flight outbox operations (worker memory only): note_id -> op_id.
    /// Cleared on restart; all outbox rows are then pending again.
    inflight: HashMap<String, String>,
}

impl LocalStore {
    /// Open (creating if needed) the local database at `path` and run migrations.
    ///
    /// The parent directory is created with owner-only permissions; the DB
    /// file is restricted to 0600 on Unix.
    pub fn open(path: &Path) -> Result<LocalStore> {
        if let Some(parent) = path.parent() {
            if !parent.as_os_str().is_empty() {
                ensure_private_dir(parent)?;
            }
        }
        let mut conn = Connection::open(path)?;
        configure_connection(&conn)?;
        let fts = migrate(&mut conn)?;
        restrict_file_permissions(path);
        Ok(LocalStore {
            conn,
            fts_enabled: fts,
            inflight: HashMap::new(),
        })
    }

    /// Open a private in-memory database (tests).
    pub fn open_in_memory() -> Result<LocalStore> {
        let mut conn = Connection::open_in_memory()?;
        configure_connection(&conn)?;
        let fts = migrate(&mut conn)?;
        Ok(LocalStore {
            conn,
            fts_enabled: fts,
            inflight: HashMap::new(),
        })
    }

    /// True when FTS5 trigram search is available in this SQLite build.
    pub fn fts_enabled(&self) -> bool {
        self.fts_enabled
    }

    /// Begin an immediate write transaction (single writer).
    pub(crate) fn begin(&mut self) -> Result<Transaction<'_>> {
        Ok(self
            .conn
            .transaction_with_behavior(TransactionBehavior::Immediate)?)
    }

    // ---- meta -----------------------------------------------------------

    /// Stored pull cursor, if the first bootstrap has completed.
    pub fn cursor(&self) -> Result<Option<i64>> {
        Ok(meta_get(&self.conn, META_CURSOR)?.and_then(|v| v.parse::<i64>().ok()))
    }

    /// Persist the pull cursor (use a transaction for page-atomic updates).
    pub fn set_cursor(&self, cursor: i64) -> Result<()> {
        meta_set(&self.conn, META_CURSOR, &cursor.to_string())
    }

    /// Last fully successful sync time (server-provided timestamp string).
    pub fn last_sync_at(&self) -> Result<Option<String>> {
        meta_get(&self.conn, META_LAST_SYNC_AT)
    }

    /// Record a successful full sync time.
    pub fn set_last_sync_at(&self, ts: &str) -> Result<()> {
        meta_set(&self.conn, META_LAST_SYNC_AT, ts)
    }

    /// Raw `needs_bootstrap` flag (see [`LocalStore::requires_bootstrap`] for
    /// the effective decision).
    pub fn needs_bootstrap_flag(&self) -> Result<bool> {
        Ok(meta_get(&self.conn, META_NEEDS_BOOTSTRAP)?.as_deref() == Some("1"))
    }

    /// Set or clear the `needs_bootstrap` flag.
    pub fn set_needs_bootstrap(&self, value: bool) -> Result<()> {
        meta_set(
            &self.conn,
            META_NEEDS_BOOTSTRAP,
            if value { "1" } else { "0" },
        )
    }

    /// True when the next sync cycle must bootstrap: either no cursor exists
    /// yet (first sync / offline-first data) or the flag is set (server
    /// rollback / `cursor_invalid`).
    pub fn requires_bootstrap(&self) -> Result<bool> {
        Ok(self.cursor()?.is_none() || self.needs_bootstrap_flag()?)
    }

    /// Stable per-installation device ID (UUID v7, generated lazily).
    pub fn device_id(&self) -> Result<String> {
        if let Some(id) = meta_get(&self.conn, META_DEVICE_ID)? {
            if !id.is_empty() {
                return Ok(id);
            }
        }
        let id = new_note_id();
        meta_set(&self.conn, META_DEVICE_ID, &id)?;
        Ok(id)
    }

    /// Summary of local sync state and counts.
    pub fn sync_status(&self) -> Result<SyncStatus> {
        let cursor = self.cursor()?;
        let needs_bootstrap = cursor.is_none() || self.needs_bootstrap_flag()?;
        let pending_outbox = self.outbox_count()?;
        let total_notes = self.total_note_count()?;
        let live_notes = self.live_note_count()?;
        Ok(SyncStatus {
            cursor,
            last_sync_at: self.last_sync_at()?,
            needs_bootstrap,
            pending_outbox,
            live_notes,
            total_notes,
            fts_enabled: self.fts_enabled,
        })
    }

    // ---- in-flight tracking (memory only) --------------------------------

    /// Mark an outbox row as in flight. While in flight, local edits update
    /// the note and `local_seq` but leave the frozen outbox payload alone.
    pub fn mark_inflight(&mut self, note_id: &str, op_id: &str) {
        self.inflight.insert(note_id.to_string(), op_id.to_string());
    }

    /// Clear the in-flight marker for a note (after its result was processed
    /// or the request failed).
    pub fn clear_inflight(&mut self, note_id: &str) {
        self.inflight.remove(note_id);
    }

    /// Clear all in-flight markers (new cycle / after a failed request).
    pub fn clear_all_inflight(&mut self) {
        self.inflight.clear();
    }

    /// True when the note's outbox row is currently in flight.
    pub fn is_inflight(&self, note_id: &str) -> bool {
        self.inflight.contains_key(note_id)
    }

    // ---- local CRUD (each call is one atomic transaction) ----------------

    /// Create a new note locally: UUID v7 id, `revision=0`, `dirty=1`, and a
    /// create outbox op with `base_revision=0`.
    pub fn create_note(&mut self, input: &NoteInput, clock: &dyn Clock) -> Result<LocalNote> {
        let fields = input.normalize()?;
        let now = clock.now_utc_string();
        let tx = self.begin()?;
        let id = loop {
            let candidate = new_note_id();
            if get_note_tx(&tx, &candidate)?.is_none() {
                break candidate;
            }
        };
        let local_seq = next_local_seq(&tx)?;
        let note = LocalNote {
            id,
            title: fields.title,
            body: fields.body,
            folder: fields.folder,
            tags: fields.tags,
            created_at: now.clone(),
            updated_at: now.clone(),
            revision: 0,
            deleted: false,
            dirty: true,
            local_seq,
        };
        upsert_note(&tx, &note)?;
        let row = OutboxRow {
            op_id: new_op_id(),
            note_id: note.id.clone(),
            base_revision: 0,
            snapshot: OutboxSnapshot::live(&note.fields()),
            local_seq,
            created_at: now,
        };
        insert_outbox(&tx, &row)?;
        tx.commit()?;
        Ok(note)
    }

    /// Replace a live note's content locally (full replace of
    /// title/body/folder/tags after normalization).
    ///
    /// Outbox rules (`sync-protocol.md` §4.2):
    /// * no outbox row → new op with `op_id` v4 and `base_revision = note.revision`;
    /// * pending (not in flight) → update snapshot/local_seq in place, keeping
    ///   `op_id` and `base_revision`;
    /// * in flight → payload frozen; only the note and `local_seq` change.
    pub fn update_note(
        &mut self,
        id: &str,
        input: &NoteInput,
        clock: &dyn Clock,
    ) -> Result<LocalNote> {
        let fields = input.normalize()?;
        let inflight = self.inflight.contains_key(id);
        let now = clock.now_utc_string();
        let tx = self.begin()?;
        let mut note = get_note_tx(&tx, id)?.ok_or_else(|| Error::NotFound(id.to_string()))?;
        if note.deleted {
            return Err(Error::NotFound(id.to_string()));
        }
        let seq = next_local_seq(&tx)?;
        note.title = fields.title;
        note.body = fields.body;
        note.folder = fields.folder;
        note.tags = fields.tags;
        note.updated_at = now.clone();
        note.dirty = true;
        note.local_seq = seq;
        upsert_note(&tx, &note)?;

        match get_outbox_by_note(&tx, id)? {
            Some(row) if inflight => {
                // Frozen payload: nothing to do.
                let _ = row;
            }
            Some(row) => {
                update_outbox_pending(&tx, &row.op_id, &OutboxSnapshot::live(&note.fields()), seq)?;
            }
            None => {
                let row = OutboxRow {
                    op_id: new_op_id(),
                    note_id: note.id.clone(),
                    base_revision: note.revision,
                    snapshot: OutboxSnapshot::live(&note.fields()),
                    local_seq: seq,
                    created_at: now,
                };
                insert_outbox(&tx, &row)?;
            }
        }
        tx.commit()?;
        Ok(note)
    }

    /// Delete a note locally.
    ///
    /// * Never-synced note (`revision=0`) that is not in flight: remove the
    ///   local row and its outbox row outright.
    /// * Synced note (or in-flight create): mark a dirty local tombstone and
    ///   queue a delete op. A pending edit op is replaced in place (same
    ///   `op_id`/`base_revision`); an in-flight outbox row is left frozen and
    ///   resolved by push-result handling.
    /// * Already-deleted local notes are a no-op (idempotent).
    pub fn delete_note(&mut self, id: &str, clock: &dyn Clock) -> Result<()> {
        let inflight = self.inflight.contains_key(id);
        let now = clock.now_utc_string();
        let tx = self.begin()?;
        let note = get_note_tx(&tx, id)?.ok_or_else(|| Error::NotFound(id.to_string()))?;
        if note.deleted {
            return Ok(());
        }
        if note.revision == 0 && !inflight {
            // Never reached the server: drop everything.
            delete_outbox_by_note(&tx, id)?;
            delete_note_row(&tx, id)?;
            tx.commit()?;
            return Ok(());
        }
        let seq = next_local_seq(&tx)?;
        let tombstone = LocalNote {
            id: note.id.clone(),
            title: String::new(),
            body: String::new(),
            folder: String::new(),
            tags: Vec::new(),
            created_at: note.created_at.clone(),
            updated_at: now.clone(),
            revision: note.revision,
            deleted: true,
            dirty: true,
            local_seq: seq,
        };
        upsert_note(&tx, &tombstone)?;
        if !inflight {
            match get_outbox_by_note(&tx, id)? {
                Some(row) => {
                    update_outbox_pending(&tx, &row.op_id, &OutboxSnapshot::tombstone(), seq)?;
                }
                None => {
                    let row = OutboxRow {
                        op_id: new_op_id(),
                        note_id: note.id.clone(),
                        base_revision: note.revision,
                        snapshot: OutboxSnapshot::tombstone(),
                        local_seq: seq,
                        created_at: now,
                    };
                    insert_outbox(&tx, &row)?;
                }
            }
        }
        tx.commit()?;
        Ok(())
    }

    // ---- reads ------------------------------------------------------------

    /// Fetch a local note by ID, including locally stored tombstones.
    pub fn get_note(&self, id: &str) -> Result<Option<LocalNote>> {
        get_note_tx(&self.conn, id)
    }

    /// Fetch a live (non-deleted) local note.
    pub fn get_live_note(&self, id: &str) -> Result<Option<LocalNote>> {
        Ok(self.get_note(id)?.filter(LocalNote::is_live))
    }

    /// List live notes matching the filters, ordered by `updated_at DESC, id ASC`.
    ///
    /// Search semantics match the server: literal substring match on title or
    /// body; queries with ≥ 3 characters use the FTS5 trigram index when
    /// available, shorter queries (and all queries when FTS is unavailable)
    /// fall back to `LIKE` with escaping. Deleted notes are always excluded.
    pub fn list_notes(&self, params: &ListParams) -> Result<Vec<LocalNote>> {
        let query = params.query.as_deref().map(str::trim).unwrap_or("");
        let mut sql = String::from("SELECT ");
        sql.push_str(NOTE_COLS);
        sql.push_str(" FROM notes n WHERE n.deleted = 0");
        let mut args: Vec<String> = Vec::new();

        if !query.is_empty() {
            if self.fts_enabled && query.chars().count() >= 3 {
                sql.push_str(
                    " AND n.rowid IN (SELECT rowid FROM notes_fts WHERE notes_fts MATCH ?)",
                );
                args.push(fts_phrase(query));
            } else {
                let pattern = format!("%{}%", escape_like(query));
                sql.push_str(" AND (n.title LIKE ? ESCAPE '\\' OR n.body LIKE ? ESCAPE '\\')");
                args.push(pattern.clone());
                args.push(pattern);
            }
        }
        if let Some(folder) = &params.folder {
            sql.push_str(" AND n.folder = ?");
            args.push(normalize_folder(folder));
        }
        if let Some(tag) = &params.tag {
            sql.push_str(
                " AND EXISTS (SELECT 1 FROM json_each(n.tags_json) AS je WHERE je.value = ?)",
            );
            args.push(normalize_tag(tag));
        }
        sql.push_str(" ORDER BY n.updated_at DESC, n.id ASC LIMIT ? OFFSET ?");
        let limit = params
            .limit
            .unwrap_or(LIST_LIMIT_DEFAULT)
            .clamp(1, LIST_LIMIT_MAX);
        let offset = params.offset.unwrap_or(0);

        let mut stmt = self.conn.prepare(&sql)?;
        let mut all_args: Vec<rusqlite::types::Value> =
            args.into_iter().map(rusqlite::types::Value::Text).collect();
        all_args.push(rusqlite::types::Value::Integer(i64::from(limit)));
        all_args.push(rusqlite::types::Value::Integer(i64::from(offset)));
        let mut rows = stmt.query(rusqlite::params_from_iter(all_args))?;
        let mut notes = Vec::new();
        while let Some(row) = rows.next()? {
            notes.push(raw_to_local(row_to_raw(row)?)?);
        }
        Ok(notes)
    }

    /// Number of live (non-deleted) local notes.
    pub fn live_note_count(&self) -> Result<i64> {
        Ok(self
            .conn
            .query_row("SELECT COUNT(*) FROM notes WHERE deleted = 0", [], |r| {
                r.get(0)
            })?)
    }

    /// Number of local rows including stored tombstones.
    pub fn total_note_count(&self) -> Result<i64> {
        Ok(self
            .conn
            .query_row("SELECT COUNT(*) FROM notes", [], |r| r.get(0))?)
    }

    /// Folder and tag counts over live notes (empty folders/uncategorized
    /// excluded), sorted by name in byte order.
    pub fn facets(&self) -> Result<Facets> {
        let mut folders = Vec::new();
        {
            let mut stmt = self.conn.prepare(
                "SELECT folder, COUNT(*) FROM notes
                 WHERE deleted = 0 AND folder <> ''
                 GROUP BY folder ORDER BY folder COLLATE BINARY ASC",
            )?;
            let mut rows = stmt.query([])?;
            while let Some(row) = rows.next()? {
                folders.push(Facet {
                    name: row.get(0)?,
                    count: row.get(1)?,
                });
            }
        }
        let mut tags = Vec::new();
        {
            let mut stmt = self.conn.prepare(
                "SELECT je.value, COUNT(*) FROM notes n, json_each(n.tags_json) AS je
                 WHERE n.deleted = 0
                 GROUP BY je.value ORDER BY je.value COLLATE BINARY ASC",
            )?;
            let mut rows = stmt.query([])?;
            while let Some(row) = rows.next()? {
                tags.push(Facet {
                    name: row.get(0)?,
                    count: row.get(1)?,
                });
            }
        }
        Ok(Facets { folders, tags })
    }

    // ---- outbox reads -------------------------------------------------------

    /// Pending outbox rows in deterministic push order (`created_at ASC,
    /// note_id ASC`), at most `limit` rows.
    pub fn outbox_rows(&self, limit: usize) -> Result<Vec<OutboxRow>> {
        let mut stmt = self.conn.prepare(&format!(
            "SELECT {OUTBOX_COLS} FROM outbox ORDER BY created_at ASC, note_id ASC LIMIT ?1"
        ))?;
        let mut rows = stmt.query(params![limit as i64])?;
        let mut out = Vec::new();
        while let Some(row) = rows.next()? {
            out.push(read_outbox_row(row)?);
        }
        Ok(out)
    }

    /// Number of pending outbox rows.
    pub fn outbox_count(&self) -> Result<i64> {
        Ok(self
            .conn
            .query_row("SELECT COUNT(*) FROM outbox", [], |r| r.get(0))?)
    }

    /// Outbox row for a note, if any.
    pub fn outbox_row_for_note(&self, note_id: &str) -> Result<Option<OutboxRow>> {
        get_outbox_by_note(&self.conn, note_id)
    }
}

// ---- connection setup & migrations -----------------------------------------

fn configure_connection(conn: &Connection) -> Result<()> {
    // WAL for file databases; in-memory databases report "memory" instead.
    let _mode: String = conn.query_row("PRAGMA journal_mode = WAL", [], |r| r.get(0))?;
    conn.busy_timeout(std::time::Duration::from_millis(BUSY_TIMEOUT_MS))?;
    conn.execute_batch("PRAGMA foreign_keys = ON; PRAGMA synchronous = NORMAL;")?;
    Ok(())
}

#[cfg(unix)]
fn restrict_file_permissions(path: &Path) {
    use std::os::unix::fs::PermissionsExt;
    let _ = std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o600));
}

#[cfg(not(unix))]
fn restrict_file_permissions(_path: &Path) {}

/// Run migrations if needed and return whether FTS search is enabled.
fn migrate(conn: &mut Connection) -> Result<bool> {
    let version: i64 = conn.query_row("PRAGMA user_version", [], |r| r.get(0))?;
    if version > SCHEMA_VERSION {
        return Err(Error::Config(format!(
            "local database schema version {version} is newer than supported version {SCHEMA_VERSION}"
        )));
    }
    if version == SCHEMA_VERSION {
        let flag = meta_get(conn, META_FTS_ENABLED)?.as_deref() == Some("1");
        // Double-check the FTS table is actually usable.
        if flag && fts_usable(conn) {
            return Ok(true);
        }
        return Ok(false);
    }

    let tx = conn.transaction_with_behavior(TransactionBehavior::Immediate)?;
    tx.execute_batch(SCHEMA_V1)?;
    let fts = try_setup_fts(&tx);
    meta_set(&tx, META_FTS_ENABLED, if fts { "1" } else { "0" })?;
    if meta_get(&tx, META_DEVICE_ID)?.is_none() {
        meta_set(&tx, META_DEVICE_ID, &new_note_id())?;
    }
    meta_set(&tx, META_SCHEMA_VERSION, &SCHEMA_VERSION.to_string())?;
    tx.execute_batch(&format!("PRAGMA user_version = {SCHEMA_VERSION}"))?;
    tx.commit()?;
    Ok(fts)
}

/// Try to create the FTS5 trigram index and its triggers. Returns false when
/// the bundled SQLite build lacks the trigram tokenizer (LIKE fallback) or
/// when anything about the virtual table fails; in that case all partially
/// created FTS objects are removed.
fn try_setup_fts(conn: &Connection) -> bool {
    let create = conn.execute_batch(
        "CREATE VIRTUAL TABLE IF NOT EXISTS notes_fts USING fts5(
             title, body, content='notes', content_rowid='rowid', tokenize='trigram'
         );",
    );
    if create.is_err() {
        let _ = conn.execute_batch(DROP_FTS);
        return false;
    }
    if conn.execute_batch(FTS_TRIGGERS).is_err() || !fts_usable(conn) {
        let _ = conn.execute_batch(DROP_FTS);
        return false;
    }
    true
}

/// Sanity check that the FTS table can be queried with a trigram phrase.
fn fts_usable(conn: &Connection) -> bool {
    conn.query_row(
        "SELECT COUNT(*) FROM notes_fts WHERE notes_fts MATCH '\"abc\"'",
        [],
        |r| r.get::<_, i64>(0),
    )
    .is_ok()
}

// ---- meta helpers -----------------------------------------------------------

pub(crate) fn meta_get(conn: &Connection, key: &str) -> Result<Option<String>> {
    Ok(conn
        .query_row("SELECT value FROM meta WHERE key = ?1", params![key], |r| {
            r.get::<_, String>(0)
        })
        .optional()?)
}

pub(crate) fn meta_set(conn: &Connection, key: &str, value: &str) -> Result<()> {
    conn.execute(
        "INSERT INTO meta (key, value) VALUES (?1, ?2)
         ON CONFLICT(key) DO UPDATE SET value = excluded.value",
        params![key, value],
    )?;
    Ok(())
}

/// Increment and persist the global local edit counter, returning the new value.
pub(crate) fn next_local_seq(conn: &Connection) -> Result<i64> {
    let stored: i64 = meta_get(conn, META_LOCAL_SEQ)?
        .and_then(|v| v.parse::<i64>().ok())
        .unwrap_or(0);
    let in_notes: i64 =
        conn.query_row("SELECT COALESCE(MAX(local_seq), 0) FROM notes", [], |r| {
            r.get(0)
        })?;
    let in_outbox: i64 =
        conn.query_row("SELECT COALESCE(MAX(local_seq), 0) FROM outbox", [], |r| {
            r.get(0)
        })?;
    let next = stored.max(in_notes).max(in_outbox) + 1;
    meta_set(conn, META_LOCAL_SEQ, &next.to_string())?;
    Ok(next)
}

// ---- note row helpers -------------------------------------------------------

pub(crate) fn tags_to_json(tags: &[String]) -> String {
    serde_json::to_string(tags).unwrap_or_else(|_| "[]".to_string())
}

pub(crate) fn tags_from_json(json: &str) -> Result<Vec<String>> {
    if json.trim().is_empty() {
        return Ok(Vec::new());
    }
    Ok(serde_json::from_str(json)?)
}

struct RawNote {
    id: String,
    title: String,
    body: String,
    folder: String,
    tags_json: String,
    created_at: String,
    updated_at: String,
    revision: i64,
    deleted: i64,
    dirty: i64,
    local_seq: i64,
}

fn row_to_raw(row: &Row<'_>) -> rusqlite::Result<RawNote> {
    Ok(RawNote {
        id: row.get(0)?,
        title: row.get(1)?,
        body: row.get(2)?,
        folder: row.get(3)?,
        tags_json: row.get(4)?,
        created_at: row.get(5)?,
        updated_at: row.get(6)?,
        revision: row.get(7)?,
        deleted: row.get(8)?,
        dirty: row.get(9)?,
        local_seq: row.get(10)?,
    })
}

fn raw_to_local(raw: RawNote) -> Result<LocalNote> {
    Ok(LocalNote {
        id: raw.id,
        title: raw.title,
        body: raw.body,
        folder: raw.folder,
        tags: tags_from_json(&raw.tags_json)?,
        created_at: raw.created_at,
        updated_at: raw.updated_at,
        revision: raw.revision,
        deleted: raw.deleted != 0,
        dirty: raw.dirty != 0,
        local_seq: raw.local_seq,
    })
}

/// Fetch a local note (including tombstones) inside an open transaction/connection.
pub(crate) fn get_note_tx(conn: &Connection, id: &str) -> Result<Option<LocalNote>> {
    let raw = conn
        .query_row(
            &format!("SELECT {NOTE_COLS} FROM notes WHERE id = ?1"),
            params![id],
            row_to_raw,
        )
        .optional()?;
    match raw {
        Some(raw) => Ok(Some(raw_to_local(raw)?)),
        None => Ok(None),
    }
}

/// Insert or update a local note by ID. Uses `ON CONFLICT DO UPDATE` (not
/// `INSERT OR REPLACE`) so that FTS update triggers always fire.
pub(crate) fn upsert_note(conn: &Connection, note: &LocalNote) -> Result<()> {
    conn.execute(
        "INSERT INTO notes (id, title, body, folder, tags_json, created_at, updated_at, revision, deleted, dirty, local_seq)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11)
         ON CONFLICT(id) DO UPDATE SET
             title = excluded.title,
             body = excluded.body,
             folder = excluded.folder,
             tags_json = excluded.tags_json,
             created_at = excluded.created_at,
             updated_at = excluded.updated_at,
             revision = excluded.revision,
             deleted = excluded.deleted,
             dirty = excluded.dirty,
             local_seq = excluded.local_seq",
        params![
            note.id,
            note.title,
            note.body,
            note.folder,
            tags_to_json(&note.tags),
            note.created_at,
            note.updated_at,
            note.revision,
            i64::from(note.deleted),
            i64::from(note.dirty),
            note.local_seq,
        ],
    )?;
    Ok(())
}

/// Delete a local note row (the outbox row, if any, cascades).
pub(crate) fn delete_note_row(conn: &Connection, id: &str) -> Result<()> {
    conn.execute("DELETE FROM notes WHERE id = ?1", params![id])?;
    Ok(())
}

// ---- outbox row helpers -------------------------------------------------------

fn read_outbox_row(row: &Row<'_>) -> Result<OutboxRow> {
    let op_id: String = row.get(0)?;
    let note_id: String = row.get(1)?;
    let base_revision: i64 = row.get(2)?;
    let snapshot_json: String = row.get(3)?;
    let local_seq: i64 = row.get(4)?;
    let created_at: String = row.get(5)?;
    let snapshot: OutboxSnapshot = serde_json::from_str(&snapshot_json)?;
    Ok(OutboxRow {
        op_id,
        note_id,
        base_revision,
        snapshot,
        local_seq,
        created_at,
    })
}

pub(crate) fn get_outbox_by_note(conn: &Connection, note_id: &str) -> Result<Option<OutboxRow>> {
    let mut stmt = conn.prepare(&format!(
        "SELECT {OUTBOX_COLS} FROM outbox WHERE note_id = ?1"
    ))?;
    let mut rows = stmt.query(params![note_id])?;
    match rows.next()? {
        Some(row) => Ok(Some(read_outbox_row(row)?)),
        None => Ok(None),
    }
}

pub(crate) fn insert_outbox(conn: &Connection, row: &OutboxRow) -> Result<()> {
    let snapshot_json = serde_json::to_string(&row.snapshot)?;
    conn.execute(
        "INSERT INTO outbox (op_id, note_id, base_revision, snapshot_json, local_seq, created_at)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6)",
        params![
            row.op_id,
            row.note_id,
            row.base_revision,
            snapshot_json,
            row.local_seq,
            row.created_at,
        ],
    )?;
    Ok(())
}

/// Update a pending (not in flight) outbox row in place, keeping `op_id`,
/// `note_id`, `base_revision` and `created_at`.
pub(crate) fn update_outbox_pending(
    conn: &Connection,
    op_id: &str,
    snapshot: &OutboxSnapshot,
    local_seq: i64,
) -> Result<()> {
    let snapshot_json = serde_json::to_string(snapshot)?;
    conn.execute(
        "UPDATE outbox SET snapshot_json = ?1, local_seq = ?2 WHERE op_id = ?3",
        params![snapshot_json, local_seq, op_id],
    )?;
    Ok(())
}

pub(crate) fn delete_outbox_by_op(conn: &Connection, op_id: &str) -> Result<bool> {
    Ok(conn.execute("DELETE FROM outbox WHERE op_id = ?1", params![op_id])? > 0)
}

pub(crate) fn delete_outbox_by_note(conn: &Connection, note_id: &str) -> Result<bool> {
    Ok(conn.execute("DELETE FROM outbox WHERE note_id = ?1", params![note_id])? > 0)
}

// ---- search helpers -----------------------------------------------------------

/// Wrap a user query in an FTS5 phrase so all FTS syntax characters are
/// treated literally (embedded quotes are doubled).
fn fts_phrase(query: &str) -> String {
    format!("\"{}\"", query.replace('"', "\"\""))
}

/// Escape `%`, `_` and `\` for a `LIKE ... ESCAPE '\'` pattern.
fn escape_like(query: &str) -> String {
    query
        .replace('\\', "\\\\")
        .replace('%', "\\%")
        .replace('_', "\\_")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn fts_phrase_quotes_are_doubled() {
        assert_eq!(fts_phrase("abc"), "\"abc\"");
        assert_eq!(fts_phrase("a\"b"), "\"a\"\"b\"");
        assert_eq!(fts_phrase("a AND b"), "\"a AND b\"");
    }

    #[test]
    fn like_escaping() {
        assert_eq!(escape_like("100%_a\\b"), "100\\%\\_a\\\\b");
    }

    #[test]
    fn bundled_sqlite_supports_fts5_trigram() {
        // Reported and asserted: bundled rusqlite 0.44 ships SQLite with FTS5
        // trigram. If this ever regresses, the store transparently falls back
        // to LIKE and this test documents the change.
        let store = LocalStore::open_in_memory().expect("memory store");
        assert!(
            store.fts_enabled(),
            "expected FTS5 trigram to be available in bundled SQLite"
        );
    }
}
