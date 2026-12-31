//! In-memory fake of the inote server sync API used by `inote-core`
//! integration tests. Emulates the Go server semantics from
//! `server/internal/store/mutations.go` and `server/internal/syncer/syncer.go`:
//! revision bumps, no-op detection, conflict rules, append-only change log,
//! per-op idempotency cache (`sync_ops`) and bootstrap snapshots.
#![allow(dead_code)]

use std::collections::{BTreeMap, HashMap, VecDeque};
use std::sync::{Arc, Mutex};

use inote_core::client::{
    BootstrapResponse, Change, PullResponse, PushOp, PushResponse, PushResult, PushStatus,
    ServerMeta, Transport,
};
use inote_core::models::{normalize_content, validate_fields};
use inote_core::{Error, Note, Result, SyncEngine, SyncOptions};

/// Server state that a backup/restore would capture: notes, change log and
/// the idempotency cache.
#[derive(Debug, Clone, Default)]
pub struct ServerState {
    pub notes: BTreeMap<String, Note>,
    pub changes: Vec<Change>,
    pub sync_ops: HashMap<String, PushResult>,
    time_tick: u64,
    pub seq_override: Option<i64>,
}

impl ServerState {
    pub fn latest_seq(&self) -> i64 {
        self.seq_override.unwrap_or(self.changes.len() as i64)
    }

    fn next_time(&mut self) -> String {
        self.time_tick += 1;
        let secs = self.time_tick;
        format!(
            "2026-12-30T{:02}:{:02}:{:02}.000Z",
            8 + secs / 3600,
            (secs / 60) % 60,
            secs % 60
        )
    }

    fn record(&mut self, note: Note) {
        let seq = self.changes.len() as i64 + 1;
        self.changes.push(Change {
            seq,
            note: note.clone(),
        });
        self.notes.insert(note.id.clone(), note);
    }

    // ---- direct server-side mutations (simulate Web editor / other devices) ----

    pub fn web_create_full(
        &mut self,
        title: &str,
        body: &str,
        folder: &str,
        tags: &[&str],
    ) -> Note {
        let tags: Vec<String> = tags.iter().map(|s| s.to_string()).collect();
        let f = normalize_content(title, body, folder, &tags);
        let ts = self.next_time();
        let id = inote_core::new_note_id();
        let note = Note {
            id,
            title: f.title,
            body: f.body,
            folder: f.folder,
            tags: f.tags,
            created_at: ts.clone(),
            updated_at: ts,
            revision: 1,
            deleted: false,
        };
        self.record(note.clone());
        note
    }

    pub fn web_create(&mut self, title: &str, body: &str) -> Note {
        self.web_create_full(title, body, "", &[])
    }

    /// Update a live note as the Web editor would (`base_revision` always current).
    pub fn web_update_full(
        &mut self,
        id: &str,
        title: &str,
        body: &str,
        folder: &str,
        tags: &[&str],
    ) -> Note {
        let tags: Vec<String> = tags.iter().map(|s| s.to_string()).collect();
        let f = normalize_content(title, body, folder, &tags);
        let cur = self
            .notes
            .get(id)
            .unwrap_or_else(|| panic!("web_update: unknown note {id}"))
            .clone();
        assert!(!cur.deleted, "web_update: note {id} is deleted");
        if cur.title == f.title
            && cur.body == f.body
            && cur.folder == f.folder
            && cur.tags == f.tags
        {
            return cur;
        }
        let ts = self.next_time();
        let next = Note {
            title: f.title,
            body: f.body,
            folder: f.folder,
            tags: f.tags,
            updated_at: ts,
            revision: cur.revision + 1,
            ..cur
        };
        self.record(next.clone());
        next
    }

    pub fn web_update(&mut self, id: &str, title: &str, body: &str) -> Note {
        self.web_update_full(id, title, body, "", &[])
    }

    /// Soft-delete a live note as the Web editor would.
    pub fn web_delete(&mut self, id: &str) -> Note {
        let cur = self
            .notes
            .get(id)
            .unwrap_or_else(|| panic!("web_delete: unknown note {id}"))
            .clone();
        if cur.deleted {
            return cur;
        }
        let ts = self.next_time();
        let tomb = Note {
            id: cur.id,
            title: String::new(),
            body: String::new(),
            folder: String::new(),
            tags: vec![],
            created_at: cur.created_at,
            updated_at: ts,
            revision: cur.revision + 1,
            deleted: true,
        };
        self.record(tomb.clone());
        tomb
    }
}

#[derive(Debug, Clone)]
pub enum Fault {
    /// Network-level failure (request never reaches the server).
    Network,
    /// HTTP 401 unauthorized.
    Auth,
    /// HTTP 429 rate_limited with Retry-After seconds.
    RateLimited(u64),
    /// HTTP 503 service_unavailable.
    ServiceUnavailable,
    /// HTTP 500 internal_error.
    InternalError,
    /// HTTP 400 validation_failed.
    ValidationFailed,
    /// HTTP 409 cursor_invalid (details.latest_seq = current latest_seq).
    CursorInvalid,
    /// HTTP 410 cursor_expired.
    CursorExpired,
    /// Malformed 200 JSON body.
    MalformedJson,
}

impl Fault {
    fn to_error(&self, latest_seq: i64) -> Error {
        match self {
            Fault::Network => Error::Network("simulated network failure".into()),
            Fault::Auth => Error::Auth {
                message: "unauthorized".into(),
            },
            Fault::RateLimited(secs) => Error::RateLimited {
                retry_after: Some(std::time::Duration::from_secs(*secs)),
            },
            Fault::ServiceUnavailable => Error::Server {
                status: 503,
                code: "service_unavailable".into(),
                message: "database temporarily unavailable".into(),
                retry_after: None,
            },
            Fault::InternalError => Error::Server {
                status: 500,
                code: "internal_error".into(),
                message: "internal server error".into(),
                retry_after: None,
            },
            Fault::ValidationFailed => Error::Server {
                status: 400,
                code: "validation_failed".into(),
                message: "validation failed".into(),
                retry_after: None,
            },
            Fault::CursorInvalid => Error::CursorInvalid { latest_seq },
            Fault::CursorExpired => Error::CursorExpired { latest_seq },
            Fault::MalformedJson => Error::Protocol("invalid JSON in simulated response".into()),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum PushFault {
    /// Apply every op (and remember its result), then lose the response.
    DropResponseAfterApply,
    /// Apply the first N ops, then fail the whole request with HTTP 500.
    FailAfterOps(usize),
}

#[derive(Debug, Default, Clone)]
pub struct CallStats {
    pub meta_calls: usize,
    pub bootstrap_calls: usize,
    pub pull_calls: usize,
    pub push_calls: usize,
    /// op_ids sent in each push call, in order.
    pub push_batches: Vec<Vec<String>>,
    /// (cursor, limit) of each pull call.
    pub pull_requests: Vec<(i64, u32)>,
}

/// Thread-safe fake server. Share via `Arc<FakeServer>` and pass as
/// `Arc<dyn Transport>` to `SyncEngine::new`.
#[derive(Default)]
pub struct FakeServer {
    state: Mutex<ServerState>,
    faults: Mutex<VecDeque<Fault>>,
    push_faults: Mutex<VecDeque<PushFault>>,
    stats: Mutex<CallStats>,
}

impl FakeServer {
    pub fn new() -> Arc<Self> {
        Arc::new(FakeServer::default())
    }

    /// Queue a fault for the next request of any kind.
    pub fn fail_next(&self, fault: Fault) {
        self.faults.lock().unwrap().push_back(fault);
    }

    /// Queue a push-specific fault for the next push that passes validation.
    pub fn fail_next_push(&self, fault: PushFault) {
        self.push_faults.lock().unwrap().push_back(fault);
    }

    pub fn stats(&self) -> CallStats {
        self.stats.lock().unwrap().clone()
    }

    pub fn note(&self, id: &str) -> Option<Note> {
        self.state.lock().unwrap().notes.get(id).cloned()
    }

    pub fn live_notes(&self) -> Vec<Note> {
        self.state
            .lock()
            .unwrap()
            .notes
            .values()
            .filter(|n| !n.deleted)
            .cloned()
            .collect()
    }

    pub fn note_count(&self) -> usize {
        self.state.lock().unwrap().notes.len()
    }

    pub fn live_count(&self) -> usize {
        self.state
            .lock()
            .unwrap()
            .notes
            .values()
            .filter(|n| !n.deleted)
            .count()
    }

    pub fn latest_seq(&self) -> i64 {
        self.state.lock().unwrap().latest_seq()
    }

    pub fn change_count(&self) -> usize {
        self.state.lock().unwrap().changes.len()
    }

    pub fn sync_op_count(&self) -> usize {
        self.state.lock().unwrap().sync_ops.len()
    }

    // ---- direct server-side mutation helpers (Web / other device) ----

    /// Run a closure against the server state (e.g. `web_create`, `web_update`).
    pub fn with_state<R>(&self, f: impl FnOnce(&mut ServerState) -> R) -> R {
        let mut guard = self.state.lock().unwrap();
        f(&mut guard)
    }

    pub fn web_create(&self, title: &str, body: &str) -> Note {
        self.with_state(|s| s.web_create(title, body))
    }

    pub fn web_create_full(&self, title: &str, body: &str, folder: &str, tags: &[&str]) -> Note {
        self.with_state(|s| s.web_create_full(title, body, folder, tags))
    }

    pub fn web_update(&self, id: &str, title: &str, body: &str) -> Note {
        self.with_state(|s| s.web_update(id, title, body))
    }

    pub fn web_update_full(
        &self,
        id: &str,
        title: &str,
        body: &str,
        folder: &str,
        tags: &[&str],
    ) -> Note {
        self.with_state(|s| s.web_update_full(id, title, body, folder, tags))
    }

    pub fn web_delete(&self, id: &str) -> Note {
        self.with_state(|s| s.web_delete(id))
    }

    /// Capture a restorable snapshot (server backup).
    pub fn snapshot_state(&self) -> ServerState {
        self.state.lock().unwrap().clone()
    }

    /// Restore an earlier snapshot (server rolled back to a backup), dropping
    /// all notes, changes and sync_ops created after it.
    pub fn restore_state(&self, snapshot: ServerState) {
        *self.state.lock().unwrap() = snapshot;
    }

    fn pop_fault(&self, state: &ServerState) -> Option<Error> {
        let mut faults = self.faults.lock().unwrap();
        faults.pop_front().map(|f| f.to_error(state.latest_seq()))
    }
}

fn validate_push_request(ops: &[PushOp]) -> Result<()> {
    if ops.is_empty() || ops.len() > 100 {
        return Err(Error::Server {
            status: 400,
            code: "validation_failed".into(),
            message: "ops must contain 1..=100 items".into(),
            retry_after: None,
        });
    }
    let mut op_ids = std::collections::HashSet::new();
    let mut note_ids = std::collections::HashSet::new();
    for op in ops {
        if inote_core::uuid::Uuid::parse_str(&op.op_id).is_err()
            || inote_core::uuid::Uuid::parse_str(&op.note_id).is_err()
        {
            return Err(Error::Server {
                status: 400,
                code: "validation_failed".into(),
                message: "op_id/note_id must be UUIDs".into(),
                retry_after: None,
            });
        }
        if !op_ids.insert(op.op_id.as_str()) || !note_ids.insert(op.note_id.as_str()) {
            return Err(Error::Server {
                status: 400,
                code: "validation_failed".into(),
                message: "duplicate op_id or note_id in push".into(),
                retry_after: None,
            });
        }
        if op.base_revision < 0 || (op.deleted && op.base_revision == 0) {
            return Err(Error::Server {
                status: 400,
                code: "validation_failed".into(),
                message: "invalid base_revision".into(),
                retry_after: None,
            });
        }
        if !op.deleted {
            let fields = normalize_content(&op.title, &op.body, &op.folder, &op.tags);
            validate_fields(&fields).map_err(|e| Error::Server {
                status: 400,
                code: "validation_failed".into(),
                message: e.to_string(),
                retry_after: None,
            })?;
        }
    }
    Ok(())
}

/// Apply one push op following the Go server semantics
/// (`server/internal/store/mutations.go` + `syncer.go`).
fn apply_op(state: &mut ServerState, op: &PushOp) -> PushResult {
    if let Some(cached) = state.sync_ops.get(&op.op_id) {
        return cached.clone();
    }
    let fields = normalize_content(&op.title, &op.body, &op.folder, &op.tags);
    let existing = state.notes.get(&op.note_id).cloned();
    let result = if op.deleted {
        match existing {
            None => PushResult {
                op_id: op.op_id.clone(),
                note_id: op.note_id.clone(),
                status: PushStatus::Conflict,
                note: None,
            },
            Some(cur) if cur.deleted => PushResult {
                op_id: op.op_id.clone(),
                note_id: op.note_id.clone(),
                status: PushStatus::Applied,
                note: Some(cur),
            },
            Some(cur) if op.base_revision == cur.revision => {
                let ts = state.next_time();
                let tomb = Note {
                    id: cur.id.clone(),
                    title: String::new(),
                    body: String::new(),
                    folder: String::new(),
                    tags: vec![],
                    created_at: cur.created_at.clone(),
                    updated_at: ts,
                    revision: cur.revision + 1,
                    deleted: true,
                };
                state.record(tomb.clone());
                PushResult {
                    op_id: op.op_id.clone(),
                    note_id: op.note_id.clone(),
                    status: PushStatus::Applied,
                    note: Some(tomb),
                }
            }
            Some(cur) => PushResult {
                op_id: op.op_id.clone(),
                note_id: op.note_id.clone(),
                status: PushStatus::Conflict,
                note: Some(cur),
            },
        }
    } else if op.base_revision == 0 {
        match existing {
            None => {
                let ts = state.next_time();
                let note = Note {
                    id: op.note_id.clone(),
                    title: fields.title,
                    body: fields.body,
                    folder: fields.folder,
                    tags: fields.tags,
                    created_at: ts.clone(),
                    updated_at: ts,
                    revision: 1,
                    deleted: false,
                };
                state.record(note.clone());
                PushResult {
                    op_id: op.op_id.clone(),
                    note_id: op.note_id.clone(),
                    status: PushStatus::Applied,
                    note: Some(note),
                }
            }
            Some(cur) if !cur.deleted && cur.fields() == fields => PushResult {
                op_id: op.op_id.clone(),
                note_id: op.note_id.clone(),
                status: PushStatus::Applied,
                note: Some(cur),
            },
            Some(cur) => PushResult {
                op_id: op.op_id.clone(),
                note_id: op.note_id.clone(),
                status: PushStatus::Conflict,
                note: Some(cur),
            },
        }
    } else {
        match existing {
            None => PushResult {
                op_id: op.op_id.clone(),
                note_id: op.note_id.clone(),
                status: PushStatus::Conflict,
                note: None,
            },
            Some(cur) if !cur.deleted && cur.fields() == fields => PushResult {
                op_id: op.op_id.clone(),
                note_id: op.note_id.clone(),
                status: PushStatus::Applied,
                note: Some(cur),
            },
            Some(cur) if !cur.deleted && op.base_revision == cur.revision => {
                let ts = state.next_time();
                let note = Note {
                    id: cur.id.clone(),
                    title: fields.title,
                    body: fields.body,
                    folder: fields.folder,
                    tags: fields.tags,
                    created_at: cur.created_at.clone(),
                    updated_at: ts,
                    revision: cur.revision + 1,
                    deleted: false,
                };
                state.record(note.clone());
                PushResult {
                    op_id: op.op_id.clone(),
                    note_id: op.note_id.clone(),
                    status: PushStatus::Applied,
                    note: Some(note),
                }
            }
            Some(cur) => PushResult {
                op_id: op.op_id.clone(),
                note_id: op.note_id.clone(),
                status: PushStatus::Conflict,
                note: Some(cur),
            },
        }
    };
    state.sync_ops.insert(op.op_id.clone(), result.clone());
    result
}

impl Transport for FakeServer {
    fn get_meta(&self) -> Result<ServerMeta> {
        let mut stats = self.stats.lock().unwrap();
        stats.meta_calls += 1;
        let state = self.state.lock().unwrap();
        if let Some(err) = self.pop_fault(&state) {
            return Err(err);
        }
        Ok(ServerMeta {
            version: "fake".into(),
            api_version: "v1".into(),
            server_time: "2026-12-30T08:00:00.000Z".into(),
            latest_seq: state.latest_seq(),
        })
    }

    fn get_bootstrap(&self) -> Result<BootstrapResponse> {
        {
            let mut stats = self.stats.lock().unwrap();
            stats.bootstrap_calls += 1;
        }
        let state = self.state.lock().unwrap();
        if let Some(err) = self.pop_fault(&state) {
            return Err(err);
        }
        let mut notes: Vec<Note> = state
            .notes
            .values()
            .filter(|n| !n.deleted)
            .cloned()
            .collect();
        notes.sort_by(|a, b| {
            b.updated_at
                .cmp(&a.updated_at)
                .then_with(|| a.id.cmp(&b.id))
        });
        Ok(BootstrapResponse {
            cursor: state.latest_seq(),
            server_time: "2026-12-30T08:00:00.000Z".into(),
            notes,
        })
    }

    fn get_pull(&self, cursor: i64, limit: u32) -> Result<PullResponse> {
        {
            let mut stats = self.stats.lock().unwrap();
            stats.pull_calls += 1;
            stats.pull_requests.push((cursor, limit));
        }
        let state = self.state.lock().unwrap();
        if let Some(err) = self.pop_fault(&state) {
            return Err(err);
        }
        let latest = state.latest_seq();
        if cursor < 0 {
            return Err(Error::Server {
                status: 400,
                code: "validation_failed".into(),
                message: "cursor must be >= 0".into(),
                retry_after: None,
            });
        }
        if cursor > latest {
            return Err(Error::CursorInvalid { latest_seq: latest });
        }
        let take = limit.clamp(1, 500) as usize;
        let changes: Vec<Change> = state
            .changes
            .iter()
            .filter(|c| c.seq > cursor)
            .take(take)
            .cloned()
            .collect();
        let next_cursor = changes.last().map(|c| c.seq).unwrap_or(cursor);
        let has_more = state.changes.iter().any(|c| c.seq > next_cursor);
        Ok(PullResponse {
            changes,
            next_cursor,
            has_more,
            latest_seq: latest,
            server_time: "2026-12-30T08:00:00.000Z".into(),
        })
    }

    fn post_push(&self, ops: &[PushOp]) -> Result<PushResponse> {
        {
            let mut stats = self.stats.lock().unwrap();
            stats.push_calls += 1;
            stats
                .push_batches
                .push(ops.iter().map(|o| o.op_id.clone()).collect());
        }
        {
            let state = self.state.lock().unwrap();
            if let Some(err) = self.pop_fault(&state) {
                return Err(err);
            }
        }
        validate_push_request(ops)?;
        let mut state = self.state.lock().unwrap();
        let fault = self.push_faults.lock().unwrap().pop_front();
        match fault {
            Some(PushFault::DropResponseAfterApply) => {
                // Server applies everything and caches results, but the
                // response is lost on the way back.
                for op in ops {
                    let _ = apply_op(&mut state, op);
                }
                Err(Error::Network(
                    "simulated lost push response (connection reset)".into(),
                ))
            }
            Some(PushFault::FailAfterOps(n)) => {
                // First n ops commit (each in its own tx), then the server
                // crashes with 500 before processing the rest.
                for op in ops.iter().take(n) {
                    let _ = apply_op(&mut state, op);
                }
                Err(Error::Server {
                    status: 500,
                    code: "internal_error".into(),
                    message: "simulated failure mid-batch".into(),
                    retry_after: None,
                })
            }
            None => {
                let results: Vec<PushResult> =
                    ops.iter().map(|op| apply_op(&mut state, op)).collect();
                // Server echoes the whole request; keep the response aligned.
                let latest_seq = state.latest_seq();
                Ok(PushResponse {
                    results,
                    latest_seq,
                    server_time: "2026-12-30T08:00:00.000Z".into(),
                })
            }
        }
    }
}

// ---- shared test helpers -------------------------------------------------------

/// Build an engine with a fresh in-memory store, a manual clock and the fake server.
/// Default clock: 2026-12-30 10:00:00 local time.
pub fn engine(server: &Arc<FakeServer>) -> (SyncEngine, Arc<inote_core::ManualClock>) {
    let clock = std::sync::Arc::new(
        inote_core::ManualClock::from_naive(
            chrono::NaiveDate::from_ymd_opt(2026, 12, 30)
                .unwrap()
                .and_hms_opt(10, 0, 0)
                .unwrap(),
        )
        .unwrap(),
    );
    let store = inote_core::LocalStore::open_in_memory().unwrap();
    let engine = SyncEngine::new(
        store,
        server.clone() as Arc<dyn Transport>,
        clock.clone() as Arc<dyn inote_core::Clock>,
    );
    (engine, clock)
}

/// Engine with explicit options (e.g. small pull pages / push batches).
pub fn engine_with_options(
    server: &Arc<FakeServer>,
    options: SyncOptions,
) -> (SyncEngine, Arc<inote_core::ManualClock>) {
    let (engine, clock) = engine(server);
    (engine.with_options(options), clock)
}

/// Create a note on the server and return it.
pub fn web_note(server: &FakeServer, title: &str, body: &str) -> Note {
    server.web_create(title, body)
}

/// Conflict copy suffix for the default manual clock (2026-12-30 10:00 local).
pub fn default_copy_suffix() -> String {
    "（冲突副本 2026-12-30 10:00）".to_string()
}

/// Assert basic invariants that must always hold after a successful cycle:
/// at most one outbox row per note and every outbox note exists locally.
pub fn assert_outbox_invariants(engine: &SyncEngine) {
    let store = engine.store();
    let rows = store.outbox_rows(1000).unwrap();
    let mut seen = std::collections::HashSet::new();
    for row in rows {
        assert!(
            seen.insert(row.note_id.clone()),
            "duplicate outbox row for note"
        );
        assert!(
            store.get_note(&row.note_id).unwrap().is_some(),
            "outbox row without local note"
        );
    }
}
