//! Sync engine implementing `docs/sync-protocol.md`.
//!
//! The engine is deliberately synchronous and single-threaded: the UI worker
//! thread owns a [`LocalStore`], a [`Transport`] and [`SyncEngine`] and calls
//! [`SyncEngine::sync_once`] when a sync is due, interleaving local CRUD
//! commands on the same thread. All remote-change application happens inside
//! SQLite transactions (`apply_pull_page`, `apply_push_result`,
//! `apply_bootstrap`) so crashes never advance the cursor past unapplied
//! changes and never leave outbox/note state inconsistent.
//!
//! Key data-safety rules implemented here:
//! * cursor advances only in the same transaction that applies the whole page;
//! * outbox rows are only cleared when the push response provably belongs to
//!   the current local edit; newer local edits get a fresh op + base revision;
//! * conflict branches always preserve local content as a conflict copy
//!   (new UUID note, create op with `base_revision = 0`) before adopting the
//!   server state for the original note;
//! * bootstrap merges are conservative: unknown local data is never dropped.

use std::collections::HashSet;
use std::sync::Arc;

use chrono::{DateTime, Local};
use rusqlite::Connection;
use serde::{Deserialize, Serialize};

use crate::client::{
    BootstrapResponse, Change, PullResponse, PushOp, PushResponse, PushResult, PushStatus,
    Transport,
};
use crate::clock::Clock;
use crate::db::{self, ListParams, LocalStore, SyncStatus};
use crate::error::{Error, Result};
use crate::models::{conflict_copy_title, LocalNote, Note, NoteFields, NoteInput};
use crate::outbox::{new_note_id, new_op_id, OutboxRow, OutboxSnapshot};
use crate::retry::RetryPolicy;

/// Default maximum number of pull pages fetched in one pull loop.
pub const MAX_PULL_PAGES_PER_LOOP: usize = 10_000;
/// Default maximum number of `[Pull → Push → Pull]` rounds in one cycle.
pub const MAX_ROUNDS: usize = 5;
/// Default maximum number of push batches per cycle (each ≤ 100 ops).
pub const MAX_PUSH_BATCHES_PER_CYCLE: usize = 10;

/// Tunable options for [`SyncEngine`]. All values are clamped to valid ranges
/// when a cycle starts, so out-of-range settings cannot corrupt the protocol.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SyncOptions {
    /// Page size for pull requests (protocol: 1..=500, default 100).
    pub pull_limit: u32,
    /// Maximum number of ops per push request (protocol: 1..=100, default 100).
    pub push_batch_size: usize,
    /// Maximum number of push batches per cycle (protocol: default 10).
    pub max_push_batches_per_cycle: usize,
    /// Maximum number of `[Pull → Push → Pull]` rounds per cycle (default 5).
    pub max_rounds: usize,
    /// Safety cap on pull pages per pull loop (default 10 000).
    pub max_pull_pages_per_loop: usize,
}

impl Default for SyncOptions {
    fn default() -> Self {
        SyncOptions {
            pull_limit: crate::models::PULL_LIMIT_DEFAULT,
            push_batch_size: crate::models::PUSH_BATCH_MAX,
            max_push_batches_per_cycle: MAX_PUSH_BATCHES_PER_CYCLE,
            max_rounds: MAX_ROUNDS,
            max_pull_pages_per_loop: MAX_PULL_PAGES_PER_LOOP,
        }
    }
}

impl SyncOptions {
    /// Clamp every option into its valid range.
    pub fn sanitized(&self) -> SyncOptions {
        SyncOptions {
            pull_limit: self.pull_limit.clamp(1, crate::models::PULL_LIMIT_MAX),
            push_batch_size: self.push_batch_size.clamp(1, crate::models::PUSH_BATCH_MAX),
            max_push_batches_per_cycle: self.max_push_batches_per_cycle.clamp(1, 100),
            max_rounds: self.max_rounds.clamp(1, 100),
            max_pull_pages_per_loop: self.max_pull_pages_per_loop.max(1),
        }
    }
}

/// Non-blocking notices emitted by sync processing. The UI shows conflict
/// copies as toasts; nothing here requires modal interaction.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum SyncNotice {
    /// A conflict copy was created and queued for push.
    ConflictCopyCreated {
        /// Note whose local content was copied.
        source_note_id: String,
        /// New note ID of the copy.
        copy_id: String,
        /// Title of the copy (with the conflict suffix).
        copy_title: String,
    },
    /// A pending local delete was dropped because the server has newer content;
    /// the remote version was kept.
    RemoteKeptOverLocalDelete { note_id: String },
    /// A conservative bootstrap merge completed (server rollback / offline-first data).
    BootstrapMerged {
        server_notes: usize,
        local_only_requeued: usize,
        copies_created: usize,
    },
}

/// Structured result of one sync cycle (`inote-cli sync-once`, UI status).
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct SyncReport {
    /// True when everything is synced: pull caught up, outbox empty, no
    /// bootstrap pending and no safety limit was hit.
    pub complete: bool,
    /// A bootstrap snapshot was applied during this cycle.
    pub bootstrap_performed: bool,
    /// The bootstrap used the conservative merge path (local data existed).
    pub bootstrap_merge: bool,
    /// Notes inserted/adopted from the bootstrap snapshot.
    pub bootstrap_applied: usize,
    /// Local-only live notes re-queued as creates by the merge.
    pub bootstrap_local_only: usize,
    /// Pull requests performed (pages).
    pub pull_pages: usize,
    /// Changes received from pull responses.
    pub pulled_changes: usize,
    /// Changes that modified local state (insert/replace/conflict copy).
    pub pull_applied: usize,
    /// Changes ignored (echo or older revision).
    pub pull_ignored: usize,
    /// Push requests performed (batches).
    pub push_batches: usize,
    /// Outbox ops sent.
    pub pushed_ops: usize,
    /// Ops the server answered with `applied`.
    pub push_applied: usize,
    /// Ops the server answered with `conflict`.
    pub push_conflicts: usize,
    /// Conflict copies created (pull, push or bootstrap).
    pub copies_created: usize,
    /// `[Pull → Push → Pull]` rounds run in this cycle.
    pub rounds: usize,
    /// Local cursor after the cycle (0 when never bootstrapped).
    pub cursor: i64,
    /// Last fully successful sync time (updated only when `complete`).
    pub last_sync_at: Option<String>,
    /// Remaining pending outbox rows after the cycle.
    pub pending_outbox: i64,
    /// Notices for the UI (conflict copies, kept-remote warnings, merges).
    pub notices: Vec<SyncNotice>,
}

/// Outcome of applying one remote change / one push result.
#[derive(Debug, Default)]
pub(crate) struct ApplyStats {
    pub applied: usize,
    pub ignored: usize,
    pub copies_created: usize,
    pub notices: Vec<SyncNotice>,
}

/// Outcome of applying one push result to the local store.
#[derive(Debug, Default)]
pub(crate) struct PushApplyOutcome {
    pub copies_created: usize,
    pub notices: Vec<SyncNotice>,
}

/// Outcome of a bootstrap application.
#[derive(Debug, Default)]
pub(crate) struct BootstrapApply {
    pub merge: bool,
    pub applied: usize,
    pub local_only_requeued: usize,
    pub copies_created: usize,
    pub notices: Vec<SyncNotice>,
}

/// Test/embedding seam: invoked after a push response was received and
/// validated, before its results are applied. Lets tests (and embedding code)
/// simulate local edits arriving while the request was in flight. The hook
/// receives the store so it can call normal CRUD methods.
pub type BeforePushApplyHook = Box<dyn FnMut(&mut LocalStore) + Send + 'static>;

/// The sync engine. Owned by the single worker thread.
pub struct SyncEngine {
    store: LocalStore,
    transport: Arc<dyn Transport>,
    clock: Arc<dyn Clock>,
    options: SyncOptions,
    before_push_apply_hook: Option<BeforePushApplyHook>,
}

impl SyncEngine {
    /// Create an engine from a local store, a transport (real [`crate::client::Client`]
    /// or a fake) and a clock.
    pub fn new(store: LocalStore, transport: Arc<dyn Transport>, clock: Arc<dyn Clock>) -> Self {
        SyncEngine {
            store,
            transport,
            clock,
            options: SyncOptions::default(),
            before_push_apply_hook: None,
        }
    }

    /// Replace the sync options.
    pub fn with_options(mut self, options: SyncOptions) -> Self {
        self.options = options.sanitized();
        self
    }

    /// Current options.
    pub fn options(&self) -> &SyncOptions {
        &self.options
    }

    /// Install a hook that runs after a push response is received but before
    /// results are applied (simulates concurrent local edits during a push).
    pub fn set_before_push_apply_hook(&mut self, hook: BeforePushApplyHook) {
        self.before_push_apply_hook = Some(hook);
    }

    /// Borrow the local store (reads, status).
    pub fn store(&self) -> &LocalStore {
        &self.store
    }

    /// Mutably borrow the local store (tests / advanced embedding).
    pub fn store_mut(&mut self) -> &mut LocalStore {
        &mut self.store
    }

    /// Consume the engine and return the local store.
    pub fn into_store(self) -> LocalStore {
        self.store
    }

    // ---- local CRUD (delegates to the store with the engine clock) --------

    /// Create a local note (dirty, queued as a create op).
    pub fn create_note(&mut self, input: &NoteInput) -> Result<LocalNote> {
        self.store.create_note(input, self.clock.as_ref())
    }

    /// Replace a live note's content locally (queues/merges an update op).
    pub fn update_note(&mut self, id: &str, input: &NoteInput) -> Result<LocalNote> {
        self.store.update_note(id, input, self.clock.as_ref())
    }

    /// Delete a note locally (removes never-synced notes, tombstones synced ones).
    pub fn delete_note(&mut self, id: &str) -> Result<()> {
        self.store.delete_note(id, self.clock.as_ref())
    }

    /// Fetch a local note (including tombstones).
    pub fn get_note(&self, id: &str) -> Result<Option<LocalNote>> {
        self.store.get_note(id)
    }

    /// List live notes with search/filter/pagination.
    pub fn list_notes(&self, params: &ListParams) -> Result<Vec<LocalNote>> {
        self.store.list_notes(params)
    }

    /// Folder and tag counts over live notes.
    pub fn facets(&self) -> Result<crate::db::Facets> {
        self.store.facets()
    }

    /// Local sync status and counts.
    pub fn status(&self) -> Result<SyncStatus> {
        self.store.sync_status()
    }

    // ---- sync cycle ---------------------------------------------------------

    /// Run one complete sync cycle (`docs/sync-protocol.md` §6):
    /// bootstrap if needed → pull until caught up → push pending outbox in
    /// batches → pull echo → repeat `[Pull → Push → Pull]` while pushes remain.
    ///
    /// Returns a structured report. Fatal errors (auth, network, 5xx, 429,
    /// blocking 400/413, malformed responses) are returned as `Err` with the
    /// local data and outbox preserved; retry class is available via
    /// [`Error::is_retryable`] and friends. `cursor_invalid` / `cursor_expired`
    /// are handled internally via bootstrap conservative merge.
    pub fn sync_once(&mut self) -> Result<SyncReport> {
        self.store.clear_all_inflight();
        let result = self.run_cycle();
        self.store.clear_all_inflight();
        result
    }

    /// Run [`SyncEngine::sync_once`] with a retry budget, sleeping through
    /// `sleep` between retryable failures (network, 5xx, 429; honoring
    /// `Retry-After`). Non-retryable errors are returned immediately.
    pub fn sync_once_with_retry(
        &mut self,
        policy: &RetryPolicy,
        sleep: &mut dyn FnMut(std::time::Duration),
    ) -> Result<SyncReport> {
        let mut attempt: u32 = 0;
        loop {
            attempt += 1;
            match self.sync_once() {
                Ok(report) => return Ok(report),
                Err(err) => {
                    if policy.should_retry(attempt, &err) {
                        sleep(policy.delay_for(attempt, &err));
                    } else {
                        return Err(err);
                    }
                }
            }
        }
    }

    fn run_cycle(&mut self) -> Result<SyncReport> {
        let options = self.options.sanitized();
        let mut report = SyncReport::default();
        let mut server_time: Option<String> = None;
        let mut rounds = 0usize;
        let mut exhausted = false;
        let mut push_batches_left = options.max_push_batches_per_cycle;

        loop {
            rounds += 1;
            report.rounds = rounds;

            // 0. Bootstrap when there is no cursor yet or a reset was requested.
            if self.store.requires_bootstrap()? {
                let snapshot = self.transport.get_bootstrap()?;
                if !snapshot.server_time.is_empty() {
                    server_time = Some(snapshot.server_time.clone());
                }
                let stats = self.store.apply_bootstrap(&snapshot, self.clock.as_ref())?;
                report.bootstrap_performed = true;
                report.bootstrap_merge = stats.merge;
                report.bootstrap_applied += stats.applied;
                report.bootstrap_local_only += stats.local_only_requeued;
                report.copies_created += stats.copies_created;
                if stats.merge {
                    report.notices.push(SyncNotice::BootstrapMerged {
                        server_notes: snapshot.notes.len(),
                        local_only_requeued: stats.local_only_requeued,
                        copies_created: stats.copies_created,
                    });
                }
                report.notices.extend(stats.notices);
            }

            // 1. Pull until has_more is false.
            match self.pull_loop(&options, &mut report, &mut server_time)? {
                PullOutcome::Done => {}
                PullOutcome::CursorReset => {
                    self.store.set_needs_bootstrap(true)?;
                    self.store.clear_all_inflight();
                    if rounds >= options.max_rounds {
                        exhausted = true;
                        break;
                    }
                    continue;
                }
                PullOutcome::PageLimitReached => {
                    exhausted = true;
                    break;
                }
            }

            // 2. Push pending outbox rows (≤ 100 per batch, ≤ 10 batches per cycle).
            let pushed = self.push_loop(
                &options,
                &mut report,
                &mut server_time,
                &mut push_batches_left,
            )?;

            // 3. If anything was pushed, pull again to consume our own echo.
            if pushed {
                match self.pull_loop(&options, &mut report, &mut server_time)? {
                    PullOutcome::Done => {}
                    PullOutcome::CursorReset => {
                        self.store.set_needs_bootstrap(true)?;
                        self.store.clear_all_inflight();
                        if rounds >= options.max_rounds {
                            exhausted = true;
                            break;
                        }
                        continue;
                    }
                    PullOutcome::PageLimitReached => {
                        exhausted = true;
                        break;
                    }
                }
            }

            // 4/5. Done once the outbox is empty; otherwise another round.
            let pending = self.store.outbox_count()?;
            if pending == 0 {
                break;
            }
            if rounds >= options.max_rounds || push_batches_left == 0 {
                exhausted = true;
                break;
            }
        }

        let pending = self.store.outbox_count()?;
        let cursor = self.store.cursor()?;
        report.pending_outbox = pending;
        report.cursor = cursor.unwrap_or(0);
        report.complete =
            pending == 0 && !exhausted && cursor.is_some() && !self.store.needs_bootstrap_flag()?;

        if report.complete {
            let ts = server_time
                .filter(|s| !s.is_empty())
                .unwrap_or_else(|| self.clock.now_utc_string());
            self.store.set_last_sync_at(&ts)?;
            report.last_sync_at = Some(ts);
        } else {
            report.last_sync_at = self.store.last_sync_at()?;
        }
        Ok(report)
    }

    fn pull_loop(
        &mut self,
        options: &SyncOptions,
        report: &mut SyncReport,
        server_time: &mut Option<String>,
    ) -> Result<PullOutcome> {
        let mut pages = 0usize;
        loop {
            let cursor = self.store.cursor()?.unwrap_or(0);
            let page = match self.transport.get_pull(cursor, options.pull_limit) {
                Ok(page) => page,
                Err(err) if err.is_cursor_reset() => return Ok(PullOutcome::CursorReset),
                Err(err) => return Err(err),
            };
            if !page.server_time.is_empty() {
                *server_time = Some(page.server_time.clone());
            }
            validate_pull_page(&page, cursor)?;
            let stats =
                self.store
                    .apply_pull_page(&page.changes, page.next_cursor, self.clock.as_ref())?;
            report.pull_pages += 1;
            report.pulled_changes += page.changes.len();
            report.pull_applied += stats.applied;
            report.pull_ignored += stats.ignored;
            report.copies_created += stats.copies_created;
            report.notices.extend(stats.notices);
            pages += 1;
            if !page.has_more {
                return Ok(PullOutcome::Done);
            }
            if pages >= options.max_pull_pages_per_loop {
                return Ok(PullOutcome::PageLimitReached);
            }
        }
    }

    fn push_loop(
        &mut self,
        options: &SyncOptions,
        report: &mut SyncReport,
        server_time: &mut Option<String>,
        batches_left: &mut usize,
    ) -> Result<bool> {
        let mut any = false;
        while *batches_left > 0 {
            let rows = self.store.outbox_rows(options.push_batch_size)?;
            if rows.is_empty() {
                break;
            }
            *batches_left -= 1;
            any = true;
            for row in &rows {
                self.store.mark_inflight(&row.note_id, &row.op_id);
            }
            let ops: Vec<PushOp> = rows.iter().map(OutboxRow::to_push_op).collect();
            let response = match self.transport.post_push(&ops) {
                Ok(response) => response,
                Err(err) => {
                    // Outbox rows stay pending with the same op_id and payload;
                    // the whole batch is retried next cycle (server is idempotent).
                    self.store.clear_all_inflight();
                    return Err(err);
                }
            };
            if !response.server_time.is_empty() {
                *server_time = Some(response.server_time.clone());
            }
            if let Err(err) = validate_push_results(&rows, &response) {
                // Do not apply anything from a malformed response; keep the
                // outbox intact so the batch can be retried safely.
                self.store.clear_all_inflight();
                return Err(err);
            }
            // Test/embedding seam: local edits arriving while the HTTP request
            // was in flight are applied here, before the response is processed.
            if let Some(mut hook) = self.before_push_apply_hook.take() {
                hook(&mut self.store);
                self.before_push_apply_hook = Some(hook);
            }
            report.push_batches += 1;
            for (row, result) in rows.iter().zip(response.results.iter()) {
                let outcome = self
                    .store
                    .apply_push_result(row, result, self.clock.as_ref())?;
                self.store.clear_inflight(&row.note_id);
                report.pushed_ops += 1;
                match result.status {
                    PushStatus::Applied => report.push_applied += 1,
                    PushStatus::Conflict => report.push_conflicts += 1,
                }
                report.copies_created += outcome.copies_created;
                report.notices.extend(outcome.notices);
            }
        }
        Ok(any)
    }
}

enum PullOutcome {
    Done,
    CursorReset,
    PageLimitReached,
}

// ---- response validation -------------------------------------------------------

fn validate_pull_page(page: &PullResponse, cursor: i64) -> Result<()> {
    if page.next_cursor < cursor {
        return Err(Error::Protocol(format!(
            "pull next_cursor {} moved backwards from cursor {}",
            page.next_cursor, cursor
        )));
    }
    let mut last = cursor;
    for change in &page.changes {
        if change.seq <= last {
            return Err(Error::Protocol(
                "pull changes are not in strictly ascending seq order".to_string(),
            ));
        }
        if change.note.id.is_empty() {
            return Err(Error::Protocol(
                "pull change has an empty note id".to_string(),
            ));
        }
        last = change.seq;
    }
    if page.changes.is_empty() {
        if page.has_more {
            return Err(Error::Protocol(
                "pull response has has_more=true with an empty page".to_string(),
            ));
        }
        if page.next_cursor != cursor {
            return Err(Error::Protocol(format!(
                "pull next_cursor {} advanced without changes from cursor {}",
                page.next_cursor, cursor
            )));
        }
    } else if page.next_cursor != last {
        return Err(Error::Protocol(format!(
            "pull next_cursor {} does not match the last change seq {}",
            page.next_cursor, last
        )));
    }
    Ok(())
}

fn validate_push_results(rows: &[OutboxRow], response: &PushResponse) -> Result<()> {
    if response.results.len() != rows.len() {
        return Err(Error::Protocol(format!(
            "push returned {} results for {} ops",
            response.results.len(),
            rows.len()
        )));
    }
    for (row, result) in rows.iter().zip(response.results.iter()) {
        if result.op_id != row.op_id || result.note_id != row.note_id {
            return Err(Error::Protocol(
                "push results do not correspond to the sent ops".to_string(),
            ));
        }
        match (&result.status, &result.note) {
            (PushStatus::Applied, None) => {
                return Err(Error::Protocol(
                    "push applied result is missing its note".to_string(),
                ));
            }
            (_, Some(note)) if note.id != row.note_id => {
                return Err(Error::Protocol(
                    "push result note id does not match the op".to_string(),
                ));
            }
            _ => {}
        }
    }
    Ok(())
}

fn validate_bootstrap(snapshot: &BootstrapResponse) -> Result<()> {
    if snapshot.cursor < 0 {
        return Err(Error::Protocol("bootstrap cursor must be >= 0".to_string()));
    }
    let mut seen = HashSet::with_capacity(snapshot.notes.len());
    for note in &snapshot.notes {
        if note.id.is_empty() {
            return Err(Error::Protocol(
                "bootstrap note has an empty id".to_string(),
            ));
        }
        if !seen.insert(note.id.as_str()) {
            return Err(Error::Protocol(format!(
                "bootstrap snapshot contains duplicate note id {}",
                note.id
            )));
        }
    }
    Ok(())
}

// ---- remote application (transactional helpers on LocalStore) -------------------

impl LocalStore {
    /// Apply a whole pull page and advance the cursor in one transaction.
    /// If anything fails, the transaction rolls back and the cursor is kept.
    pub(crate) fn apply_pull_page(
        &mut self,
        changes: &[Change],
        next_cursor: i64,
        clock: &dyn Clock,
    ) -> Result<ApplyStats> {
        let now = clock.now();
        let now_str = clock.now_utc_string();
        let tx = self.begin()?;
        let mut stats = ApplyStats::default();
        for change in changes {
            apply_remote_change(&tx, &change.note, now, &now_str, &mut stats)?;
        }
        db::meta_set(&tx, db::META_CURSOR, &next_cursor.to_string())?;
        tx.commit()?;
        Ok(stats)
    }

    /// Apply a bootstrap snapshot: simple replace when the local store is
    /// empty and never bootstrapped, otherwise conservative merge (§9.3).
    pub(crate) fn apply_bootstrap(
        &mut self,
        snapshot: &BootstrapResponse,
        clock: &dyn Clock,
    ) -> Result<BootstrapApply> {
        validate_bootstrap(snapshot)?;
        let now = clock.now();
        let now_str = clock.now_utc_string();
        let tx = self.begin()?;
        let local_total: i64 = tx.query_row("SELECT COUNT(*) FROM notes", [], |r| r.get(0))?;
        let has_cursor = db::meta_get(&tx, db::META_CURSOR)?.is_some();
        let first_sync = local_total == 0 && !has_cursor;

        // The old outbox is dropped in both paths; §9.3 rebuilds it from the
        // merge result, and on a first sync it is necessarily empty.
        tx.execute("DELETE FROM outbox", [])?;

        let mut stats = BootstrapApply {
            merge: !first_sync,
            ..BootstrapApply::default()
        };

        if first_sync {
            // §9.2: server snapshot becomes the clean local state.
            for note in snapshot.notes.iter().filter(|n| !n.deleted) {
                db::upsert_note(&tx, &LocalNote::from_note(note.clone(), false, 0))?;
                stats.applied += 1;
            }
        } else {
            // §9.3 conservative merge: keep content from both sides.
            let server_live: Vec<&Note> = snapshot.notes.iter().filter(|n| !n.deleted).collect();
            let server_ids: HashSet<&str> = server_live.iter().map(|n| n.id.as_str()).collect();

            // Local-only note IDs are captured before any insert/update so
            // newly created conflict copies are never mistaken for local-only notes.
            let local_only_ids: Vec<String> = {
                let mut stmt = tx.prepare("SELECT id FROM notes")?;
                let mut rows = stmt.query([])?;
                let mut ids = Vec::new();
                while let Some(row) = rows.next()? {
                    let id: String = row.get(0)?;
                    if !server_ids.contains(id.as_str()) {
                        ids.push(id);
                    }
                }
                ids
            };

            for server in &server_live {
                match db::get_note_tx(&tx, &server.id)? {
                    None => {
                        db::upsert_note(&tx, &LocalNote::from_note((*server).clone(), false, 0))?;
                        stats.applied += 1;
                    }
                    Some(local) => {
                        let same_content = local.is_live() && local.fields() == server.fields();
                        if local.deleted || same_content {
                            // Adopt the server snapshot as a clean note.
                            db::upsert_note(
                                &tx,
                                &LocalNote::from_note((*server).clone(), false, local.local_seq),
                            )?;
                            stats.applied += 1;
                        } else {
                            // Local live content differs from the server: keep it
                            // as a conflict copy and adopt the server snapshot.
                            let copy = make_conflict_copy(&tx, &local, now, &now_str)?;
                            stats.copies_created += 1;
                            stats.notices.push(SyncNotice::ConflictCopyCreated {
                                source_note_id: local.id.clone(),
                                copy_id: copy.id.clone(),
                                copy_title: copy.title.clone(),
                            });
                            db::upsert_note(
                                &tx,
                                &LocalNote::from_note((*server).clone(), false, local.local_seq),
                            )?;
                            stats.applied += 1;
                        }
                    }
                }
            }

            for id in &local_only_ids {
                let Some(local) = db::get_note_tx(&tx, id)? else {
                    continue;
                };
                if local.deleted {
                    // Local tombstone with no server counterpart: drop the row.
                    db::delete_note_row(&tx, id)?;
                } else {
                    // Re-create on the server under the same note id; if the
                    // server actually has a tombstone for it, push conflict
                    // handling turns it into a conflict copy (no data loss).
                    let seq = db::next_local_seq(&tx)?;
                    let mut requeued = local.clone();
                    requeued.revision = 0;
                    requeued.dirty = true;
                    requeued.local_seq = seq;
                    db::upsert_note(&tx, &requeued)?;
                    let row = OutboxRow {
                        op_id: new_op_id(),
                        note_id: requeued.id.clone(),
                        base_revision: 0,
                        snapshot: OutboxSnapshot::live(&requeued.fields()),
                        local_seq: seq,
                        created_at: now_str.clone(),
                    };
                    db::insert_outbox(&tx, &row)?;
                    stats.local_only_requeued += 1;
                }
            }
        }

        db::meta_set(&tx, db::META_CURSOR, &snapshot.cursor.to_string())?;
        db::meta_set(&tx, db::META_NEEDS_BOOTSTRAP, "0")?;
        tx.commit()?;
        Ok(stats)
    }

    /// Apply one push result in its own transaction (§8.2): remove the
    /// outbox row by `op_id`, then reconcile using the *current* local state.
    pub(crate) fn apply_push_result(
        &mut self,
        sent: &OutboxRow,
        result: &PushResult,
        clock: &dyn Clock,
    ) -> Result<PushApplyOutcome> {
        if result.op_id != sent.op_id || result.note_id != sent.note_id {
            return Err(Error::Protocol(
                "push result does not match the sent operation".to_string(),
            ));
        }
        let now = clock.now();
        let now_str = clock.now_utc_string();
        let tx = self.begin()?;
        let current = db::get_note_tx(&tx, &sent.note_id)?;
        // Each result transaction first removes the matching outbox row.
        db::delete_outbox_by_op(&tx, &sent.op_id)?;
        let mut outcome = PushApplyOutcome::default();

        match result.status {
            PushStatus::Applied => {
                let server = result.note.as_ref().ok_or_else(|| {
                    Error::Protocol("push applied result is missing its note".to_string())
                })?;
                if server.id != sent.note_id {
                    return Err(Error::Protocol(
                        "push applied note id does not match the op".to_string(),
                    ));
                }
                if let Some(local) = current {
                    if server.deleted {
                        // Delete took effect (our delete op, or a cached result
                        // for an op_id that was reused after an unknown outcome).
                        if !local.deleted {
                            // Local is live: never drop its content silently.
                            let copy = make_conflict_copy(&tx, &local, now, &now_str)?;
                            outcome.copies_created += 1;
                            outcome.notices.push(SyncNotice::ConflictCopyCreated {
                                source_note_id: local.id.clone(),
                                copy_id: copy.id.clone(),
                                copy_title: copy.title.clone(),
                            });
                        }
                        db::upsert_note(
                            &tx,
                            &LocalNote::from_note(server.clone(), false, local.local_seq),
                        )?;
                    } else {
                        // The response corresponds to what we sent only when the
                        // local edit did not change and the server result matches
                        // the frozen snapshot (guards against a cached result
                        // for an earlier payload under the same op_id, e.g.
                        // after a lost response followed by another edit).
                        let sent_live = !sent.snapshot.deleted;
                        let content_matches_sent =
                            sent_live && local.fields() == sent.snapshot.fields();
                        // The server result must also match the frozen snapshot;
                        // otherwise it is a cached result for an earlier payload
                        // reused under the same op_id (lost response + re-edit).
                        let server_matches_sent = server.fields() == sent.snapshot.fields();
                        let changed = local.local_seq != sent.local_seq
                            || !content_matches_sent
                            || !server_matches_sent;
                        if !changed {
                            // Adopt the server note (normalized values, revision,
                            // updated_at) and mark clean.
                            db::upsert_note(
                                &tx,
                                &LocalNote::from_note(server.clone(), false, local.local_seq),
                            )?;
                        } else {
                            // Never overwrite newer local content. Rebase on the
                            // server revision and enqueue a fresh op (new op_id).
                            let mut rebased = local.clone();
                            rebased.revision = server.revision;
                            rebased.dirty = true;
                            db::upsert_note(&tx, &rebased)?;
                            enqueue_new_op(&tx, &rebased, server.revision, &now_str)?;
                        }
                    }
                }
                // Local row already gone: nothing to restore.
            }
            PushStatus::Conflict => {
                let server = result.note.as_ref();
                match current {
                    None => match server {
                        // Server doesn't have it and local is gone: nothing to do.
                        None => {}
                        // Both sides deleted.
                        Some(n) if n.deleted => {}
                        // Remote has content: keep it as a clean local note.
                        Some(n) => {
                            db::upsert_note(&tx, &LocalNote::from_note(n.clone(), false, 0))?;
                            outcome.notices.push(SyncNotice::RemoteKeptOverLocalDelete {
                                note_id: sent.note_id.clone(),
                            });
                        }
                    },
                    Some(local) => match server {
                        None => {
                            if local.deleted {
                                // Local delete, server has no such note: done.
                                db::delete_note_row(&tx, &local.id)?;
                            } else {
                                // Server lost the note (or never had it): recreate
                                // under the same note id with a new create op.
                                let mut rebased = local.clone();
                                rebased.revision = 0;
                                rebased.dirty = true;
                                db::upsert_note(&tx, &rebased)?;
                                enqueue_new_op(&tx, &rebased, 0, &now_str)?;
                            }
                        }
                        Some(n) if n.deleted => {
                            if local.deleted {
                                // Both deleted: apply the tombstone, no copy.
                                db::upsert_note(
                                    &tx,
                                    &LocalNote::from_note(n.clone(), false, local.local_seq),
                                )?;
                            } else {
                                // Remote deleted while local has live content:
                                // preserve local as a conflict copy, original becomes tombstone.
                                let copy = make_conflict_copy(&tx, &local, now, &now_str)?;
                                outcome.copies_created += 1;
                                outcome.notices.push(SyncNotice::ConflictCopyCreated {
                                    source_note_id: local.id.clone(),
                                    copy_id: copy.id.clone(),
                                    copy_title: copy.title.clone(),
                                });
                                db::upsert_note(
                                    &tx,
                                    &LocalNote::from_note(n.clone(), false, local.local_seq),
                                )?;
                            }
                        }
                        Some(n) => {
                            // Server has live current state.
                            if local.deleted {
                                // Local delete vs remote update: keep remote, drop delete.
                                db::upsert_note(
                                    &tx,
                                    &LocalNote::from_note(n.clone(), false, local.local_seq),
                                )?;
                                outcome.notices.push(SyncNotice::RemoteKeptOverLocalDelete {
                                    note_id: local.id.clone(),
                                });
                            } else if local.fields() == n.fields() {
                                // Normalized content already matches: adopt, no copy.
                                db::upsert_note(
                                    &tx,
                                    &LocalNote::from_note(n.clone(), false, local.local_seq),
                                )?;
                            } else {
                                // Real conflict: keep local as a conflict copy and
                                // adopt the server's current version for the original.
                                let copy = make_conflict_copy(&tx, &local, now, &now_str)?;
                                outcome.copies_created += 1;
                                outcome.notices.push(SyncNotice::ConflictCopyCreated {
                                    source_note_id: local.id.clone(),
                                    copy_id: copy.id.clone(),
                                    copy_title: copy.title.clone(),
                                });
                                db::upsert_note(
                                    &tx,
                                    &LocalNote::from_note(n.clone(), false, local.local_seq),
                                )?;
                            }
                        }
                    },
                }
            }
        }
        tx.commit()?;
        Ok(outcome)
    }
}

/// Apply one remote change `R` to the local store according to the pull
/// matrix (`docs/sync-protocol.md` §7). Must run inside a transaction.
fn apply_remote_change(
    conn: &Connection,
    remote: &Note,
    now: DateTime<Local>,
    now_str: &str,
    stats: &mut ApplyStats,
) -> Result<()> {
    let Some(local) = db::get_note_tx(conn, &remote.id)? else {
        // §7.1 local note does not exist.
        if remote.deleted {
            // Unknown tombstone: ignore, cursor still advances.
            stats.ignored += 1;
            return Ok(());
        }
        db::upsert_note(conn, &LocalNote::from_note(remote.clone(), false, 0))?;
        stats.applied += 1;
        return Ok(());
    };

    // §7.2 old revision or our own echo: ignore completely.
    if remote.revision <= local.revision {
        stats.ignored += 1;
        return Ok(());
    }

    // §7.3 remote revision is newer.
    if !local.dirty {
        // A. clean local note: replace with server state (live or tombstone).
        db::delete_outbox_by_note(conn, &local.id)?;
        db::upsert_note(
            conn,
            &LocalNote::from_note(remote.clone(), false, local.local_seq),
        )?;
        stats.applied += 1;
        return Ok(());
    }

    if local.deleted {
        // B. dirty local delete.
        db::delete_outbox_by_note(conn, &local.id)?;
        db::upsert_note(
            conn,
            &LocalNote::from_note(remote.clone(), false, local.local_seq),
        )?;
        if !remote.deleted {
            // Remote was modified after our local delete: keep the remote version.
            stats.notices.push(SyncNotice::RemoteKeptOverLocalDelete {
                note_id: local.id.clone(),
            });
        }
        stats.applied += 1;
        return Ok(());
    }

    // C. dirty local live note.
    if remote.deleted {
        // Remote deleted while local has unpublished edits: conflict copy first.
        let copy = make_conflict_copy(conn, &local, now, now_str)?;
        stats.copies_created += 1;
        stats.notices.push(SyncNotice::ConflictCopyCreated {
            source_note_id: local.id.clone(),
            copy_id: copy.id.clone(),
            copy_title: copy.title.clone(),
        });
        db::delete_outbox_by_note(conn, &local.id)?;
        db::upsert_note(
            conn,
            &LocalNote::from_note(remote.clone(), false, local.local_seq),
        )?;
        stats.applied += 1;
        return Ok(());
    }

    // Both live. If normalized content is equal, simply adopt the server state.
    let equal = local.fields() == remote.fields();
    db::delete_outbox_by_note(conn, &local.id)?;
    if !equal {
        let copy = make_conflict_copy(conn, &local, now, now_str)?;
        stats.copies_created += 1;
        stats.notices.push(SyncNotice::ConflictCopyCreated {
            source_note_id: local.id.clone(),
            copy_id: copy.id.clone(),
            copy_title: copy.title.clone(),
        });
    }
    db::upsert_note(
        conn,
        &LocalNote::from_note(remote.clone(), false, local.local_seq),
    )?;
    stats.applied += 1;
    Ok(())
}

/// Generate a note ID that does not collide with any existing local row.
fn fresh_note_id(conn: &Connection) -> Result<String> {
    loop {
        let candidate = new_note_id();
        if db::get_note_tx(conn, &candidate)?.is_none() {
            return Ok(candidate);
        }
    }
}

/// Create a local conflict copy of `source` and queue it as a create op
/// (`docs/sync-protocol.md` §10). The minted note has a new UUID v7,
/// `revision=0`, `dirty=1`, `base_revision=0`, timestamps from the local
/// clock and a title with the `（冲突副本 YYYY-MM-DD HH:mm）` suffix.
fn make_conflict_copy(
    conn: &Connection,
    source: &LocalNote,
    now: DateTime<Local>,
    now_str: &str,
) -> Result<LocalNote> {
    let copy_id = fresh_note_id(conn)?;
    let title = conflict_copy_title(&source.title, now);
    let fields = NoteFields {
        title,
        body: source.body.clone(),
        folder: source.folder.clone(),
        tags: source.tags.clone(),
    };
    let seq = db::next_local_seq(conn)?;
    let copy = LocalNote {
        id: copy_id,
        title: fields.title,
        body: fields.body,
        folder: fields.folder,
        tags: fields.tags,
        created_at: now_str.to_string(),
        updated_at: now_str.to_string(),
        revision: 0,
        deleted: false,
        dirty: true,
        local_seq: seq,
    };
    db::upsert_note(conn, &copy)?;
    let row = OutboxRow {
        op_id: new_op_id(),
        note_id: copy.id.clone(),
        base_revision: 0,
        snapshot: OutboxSnapshot::live(&copy.fields()),
        local_seq: seq,
        created_at: now_str.to_string(),
    };
    db::insert_outbox(conn, &row)?;
    Ok(copy)
}

/// Enqueue a fresh op (new `op_id`) for the note's current local state with
/// the given `base_revision`. Any previous outbox row for the note is removed
/// first (there can be at most one row per note).
fn enqueue_new_op(
    conn: &Connection,
    note: &LocalNote,
    base_revision: i64,
    now_str: &str,
) -> Result<()> {
    db::delete_outbox_by_note(conn, &note.id)?;
    let snapshot = if note.deleted {
        OutboxSnapshot::tombstone()
    } else {
        OutboxSnapshot::live(&note.fields())
    };
    let row = OutboxRow {
        op_id: new_op_id(),
        note_id: note.id.clone(),
        base_revision,
        snapshot,
        local_seq: note.local_seq,
        created_at: now_str.to_string(),
    };
    db::insert_outbox(conn, &row)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::client::{Change, PullResponse};

    #[test]
    fn options_are_clamped() {
        let opts = SyncOptions {
            pull_limit: 0,
            push_batch_size: 0,
            max_push_batches_per_cycle: 0,
            max_rounds: 0,
            max_pull_pages_per_loop: 0,
        }
        .sanitized();
        assert_eq!(opts.pull_limit, 1);
        assert_eq!(opts.push_batch_size, 1);
        assert_eq!(opts.max_push_batches_per_cycle, 1);
        assert_eq!(opts.max_rounds, 1);
        assert_eq!(opts.max_pull_pages_per_loop, 1);

        let opts = SyncOptions {
            pull_limit: 9999,
            push_batch_size: 9999,
            max_push_batches_per_cycle: 9999,
            max_rounds: 9999,
            max_pull_pages_per_loop: 9999,
        }
        .sanitized();
        assert_eq!(opts.pull_limit, crate::models::PULL_LIMIT_MAX);
        assert_eq!(opts.push_batch_size, crate::models::PUSH_BATCH_MAX);
    }

    fn note(id: &str, revision: i64) -> Note {
        Note {
            id: id.to_string(),
            title: "t".into(),
            body: "b".into(),
            folder: String::new(),
            tags: vec![],
            created_at: "2026-01-01T00:00:00.000Z".into(),
            updated_at: "2026-01-01T00:00:00.000Z".into(),
            revision,
            deleted: false,
        }
    }

    #[test]
    fn pull_validation_accepts_well_formed_pages() {
        let page = PullResponse {
            changes: vec![
                Change {
                    seq: 2,
                    note: note("a", 1),
                },
                Change {
                    seq: 3,
                    note: note("b", 1),
                },
            ],
            next_cursor: 3,
            has_more: true,
            latest_seq: 9,
            server_time: String::new(),
        };
        assert!(validate_pull_page(&page, 1).is_ok());

        let empty = PullResponse {
            changes: vec![],
            next_cursor: 3,
            has_more: false,
            latest_seq: 3,
            server_time: String::new(),
        };
        assert!(validate_pull_page(&empty, 3).is_ok());
    }

    #[test]
    fn pull_validation_rejects_malformed_pages() {
        // Descending / duplicate seqs.
        let page = PullResponse {
            changes: vec![
                Change {
                    seq: 3,
                    note: note("a", 1),
                },
                Change {
                    seq: 3,
                    note: note("b", 1),
                },
            ],
            next_cursor: 3,
            has_more: false,
            latest_seq: 3,
            server_time: String::new(),
        };
        assert!(validate_pull_page(&page, 1).is_err());

        // Seq not beyond the requested cursor.
        let page = PullResponse {
            changes: vec![Change {
                seq: 1,
                note: note("a", 1),
            }],
            next_cursor: 1,
            has_more: false,
            latest_seq: 3,
            server_time: String::new(),
        };
        assert!(validate_pull_page(&page, 1).is_err());

        // next_cursor does not match last seq.
        let page = PullResponse {
            changes: vec![Change {
                seq: 2,
                note: note("a", 1),
            }],
            next_cursor: 5,
            has_more: false,
            latest_seq: 5,
            server_time: String::new(),
        };
        assert!(validate_pull_page(&page, 1).is_err());

        // has_more with empty page (would loop forever).
        let page = PullResponse {
            changes: vec![],
            next_cursor: 1,
            has_more: true,
            latest_seq: 5,
            server_time: String::new(),
        };
        assert!(validate_pull_page(&page, 1).is_err());

        // Cursor moving backwards.
        let page = PullResponse {
            changes: vec![],
            next_cursor: 0,
            has_more: false,
            latest_seq: 5,
            server_time: String::new(),
        };
        assert!(validate_pull_page(&page, 4).is_err());
    }

    #[test]
    fn bootstrap_validation_rejects_bad_snapshots() {
        let mut snap = BootstrapResponse {
            cursor: 1,
            server_time: String::new(),
            notes: vec![note("a", 1), note("a", 1)],
        };
        assert!(validate_bootstrap(&snap).is_err());
        snap.notes = vec![note("", 1)];
        assert!(validate_bootstrap(&snap).is_err());
        snap.notes = vec![note("a", 1)];
        snap.cursor = -1;
        assert!(validate_bootstrap(&snap).is_err());
    }
}
