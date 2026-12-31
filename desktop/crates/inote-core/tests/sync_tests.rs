//! Sync engine integration tests covering the protocol matrix
//! `docs/sync-protocol.md` §14 (S-01 … S-20) plus push-conflict edge cases.
//!
//! All tests run against the in-memory `FakeServer` in `tests/common`,
//! which mirrors the Go server's revision/no-op/conflict/idempotency rules.

mod common;

use std::collections::HashSet;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::Arc;

use common::*;
use inote_core::client::{
    BootstrapResponse, PullResponse, PushOp, PushResponse, ServerMeta, Transport,
};
use inote_core::{
    Clock, Error, ListParams, LocalStore, ManualClock, NoteFields, NoteInput, RetryPolicy,
    SyncEngine, SyncNotice, SyncOptions,
};

// ---- helpers -------------------------------------------------------------------

fn local_note(
    engine: &mut SyncEngine,
    clock: &Arc<ManualClock>,
    title: &str,
    body: &str,
) -> inote_core::LocalNote {
    let _ = clock;
    engine
        .create_note(&NoteInput::new(title).body(body))
        .expect("create local note")
}

fn live_notes(engine: &SyncEngine) -> Vec<inote_core::LocalNote> {
    engine
        .list_notes(&ListParams::new().limit(500))
        .expect("list")
}

fn live_by_id(engine: &SyncEngine, id: &str) -> Option<inote_core::LocalNote> {
    live_notes(engine).into_iter().find(|n| n.id == id)
}

fn copy_titles(engine: &SyncEngine) -> Vec<String> {
    live_notes(engine)
        .into_iter()
        .filter(|n| n.title.contains("冲突副本"))
        .map(|n| n.title)
        .collect()
}

fn synced_engine(server: &Arc<FakeServer>) -> (SyncEngine, Arc<ManualClock>) {
    let (mut engine, clock) = engine(server);
    let report = engine.sync_once().expect("initial sync");
    assert!(report.complete, "initial sync should complete: {report:?}");
    (engine, clock)
}

/// Create a note on the server and sync it into the engine; returns the note id.
fn synced_note(
    server: &Arc<FakeServer>,
    engine: &mut SyncEngine,
    title: &str,
    body: &str,
) -> String {
    let note = server.web_create(title, body);
    let report = engine.sync_once().expect("sync after web create");
    assert!(report.complete, "sync should complete: {report:?}");
    assert!(engine.get_note(&note.id).expect("get").is_some());
    note.id
}

/// Transport wrapper to inject pull-side faults or hide changes.
struct ScriptedTransport {
    inner: Arc<FakeServer>,
    stub_pull: AtomicBool,
    fail_pull_from: AtomicUsize,
    pull_calls: AtomicUsize,
}

impl ScriptedTransport {
    fn new(inner: Arc<FakeServer>) -> Arc<Self> {
        Arc::new(ScriptedTransport {
            inner,
            stub_pull: AtomicBool::new(false),
            fail_pull_from: AtomicUsize::new(0),
            pull_calls: AtomicUsize::new(0),
        })
    }
    fn set_stub_pull(&self, v: bool) {
        self.stub_pull.store(v, Ordering::SeqCst);
    }
    fn fail_pull_from(&self, call_number: usize) {
        self.fail_pull_from.store(call_number, Ordering::SeqCst);
    }
    fn clear_pull_failures(&self) {
        self.fail_pull_from.store(0, Ordering::SeqCst);
        self.pull_calls.store(0, Ordering::SeqCst);
    }
}

impl Transport for ScriptedTransport {
    fn get_meta(&self) -> inote_core::Result<ServerMeta> {
        self.inner.get_meta()
    }
    fn get_bootstrap(&self) -> inote_core::Result<BootstrapResponse> {
        self.inner.get_bootstrap()
    }
    fn get_pull(&self, cursor: i64, limit: u32) -> inote_core::Result<PullResponse> {
        let call = self.pull_calls.fetch_add(1, Ordering::SeqCst) + 1;
        let from = self.fail_pull_from.load(Ordering::SeqCst);
        if from > 0 && call >= from {
            return Err(Error::Network("simulated pull failure".into()));
        }
        if self.stub_pull.load(Ordering::SeqCst) {
            return Ok(PullResponse {
                changes: vec![],
                next_cursor: cursor,
                has_more: false,
                latest_seq: self.inner.latest_seq(),
                server_time: String::new(),
            });
        }
        self.inner.get_pull(cursor, limit)
    }
    fn post_push(&self, ops: &[PushOp]) -> inote_core::Result<PushResponse> {
        self.inner.post_push(ops)
    }
}

fn scripted_engine(
    server: &Arc<FakeServer>,
) -> (SyncEngine, Arc<ScriptedTransport>, Arc<ManualClock>) {
    let transport = ScriptedTransport::new(server.clone());
    let clock = Arc::new(
        ManualClock::from_naive(
            chrono::NaiveDate::from_ymd_opt(2026, 12, 30)
                .unwrap()
                .and_hms_opt(10, 0, 0)
                .unwrap(),
        )
        .unwrap(),
    );
    let store = LocalStore::open_in_memory().expect("store");
    let engine = SyncEngine::new(
        store,
        transport.clone() as Arc<dyn Transport>,
        clock.clone() as Arc<dyn inote_core::Clock>,
    );
    (engine, transport, clock)
}

// ---- S-01 / S-02: bootstrap ------------------------------------------------

#[test]
fn s01_first_sync_empty_server() {
    let server = FakeServer::new();
    let (mut engine, _clock) = engine(&server);

    assert!(engine.status().expect("status").needs_bootstrap);
    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    assert!(report.bootstrap_performed);
    assert!(!report.bootstrap_merge);
    assert_eq!(report.bootstrap_applied, 0);
    assert_eq!(report.cursor, 0);
    assert_eq!(report.pushed_ops, 0);
    assert_eq!(report.copies_created, 0);
    assert!(report.pending_outbox == 0);
    assert!(report.last_sync_at.is_some());

    let status = engine.status().expect("status");
    assert_eq!(status.cursor, Some(0));
    assert!(!status.needs_bootstrap);
    assert_eq!(status.live_notes, 0);
    assert_eq!(status.pending_outbox, 0);
    assert_eq!(server.note_count(), 0);
    assert_eq!(server.stats().push_calls, 0);

    // A second cycle is a quiet pull from the current cursor.
    let report2 = engine.sync_once().expect("sync 2");
    assert!(report2.complete);
    assert!(!report2.bootstrap_performed);
    assert_eq!(report2.pulled_changes, 0);
}

#[test]
fn s02_first_sync_existing_notes_then_incremental_pull() {
    let server = FakeServer::new();
    let n1 = server.web_create_full(
        "读书笔记",
        "第一章 中文内容",
        "reading/rust",
        &["book", "rust"],
    );
    let n2 = server.web_create("Plain", "english body");
    let _deleted = {
        let d = server.web_create("Gone", "will be deleted");
        server.web_delete(&d.id)
    };

    let (mut engine, clock) = engine(&server);
    let report = engine.sync_once().expect("bootstrap");
    assert!(report.complete, "report: {report:?}");
    assert!(report.bootstrap_performed);
    assert_eq!(
        report.bootstrap_applied, 2,
        "only live notes are bootstrapped"
    );

    let local = live_notes(&engine);
    assert_eq!(local.len(), 2);
    let got1 = engine.get_note(&n1.id).expect("get").expect("n1");
    assert!(!got1.dirty);
    assert_eq!(got1.title, "读书笔记");
    assert_eq!(got1.body, "第一章 中文内容");
    assert_eq!(got1.folder, "reading/rust");
    assert_eq!(got1.tags, vec!["book", "rust"]);
    assert_eq!(got1.revision, 1);
    let got2 = engine.get_note(&n2.id).expect("get").expect("n2");
    assert_eq!(got2.revision, 1);
    assert!(engine.get_note(&_deleted.id).expect("get").is_none());

    // Incremental pull: new note, updated note, deleted note.
    let n3 = server.web_create("第三篇", "新内容");
    server.web_update_full(
        &n1.id,
        "读书笔记 v2",
        "更新后的正文 中文",
        "reading/rust",
        &["book", "rust"],
    );
    server.web_delete(&n2.id);

    let report = engine.sync_once().expect("incremental pull");
    assert!(report.complete, "report: {report:?}");
    assert!(!report.bootstrap_performed);
    assert_eq!(report.pushed_ops, 0);
    assert!(report.pulled_changes >= 3, "report: {report:?}");

    let got1 = engine.get_note(&n1.id).expect("get").expect("n1");
    assert_eq!(got1.title, "读书笔记 v2");
    assert_eq!(got1.body, "更新后的正文 中文");
    assert_eq!(got1.revision, 2);
    assert!(!got1.dirty);
    let got3 = engine.get_note(&n3.id).expect("get").expect("n3");
    assert_eq!(got3.title, "第三篇");
    assert_eq!(got3.revision, 1);
    // Deleted note is no longer listed; either removed or hidden tombstone.
    assert!(live_by_id(&engine, &n2.id).is_none());
    assert_eq!(live_notes(&engine).len(), 2);

    // updated_at from the server survives sync (display/sort only).
    let clock_time = clock.now_utc_string();
    assert_ne!(
        got3.updated_at, clock_time,
        "server timestamp should be adopted"
    );
}

// ---- S-03 / S-04 / S-05 / S-18: push, merge, no-op, normalization ----------

#[test]
fn s03_local_create_and_edit_push_with_echo_ignored() {
    let server = FakeServer::new();
    let (mut engine, clock) = synced_engine(&server);

    let note = local_note(&mut engine, &clock, "First", "v1 内容");
    let report = engine.sync_once().expect("push create");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.pushed_ops, 1);
    assert_eq!(report.push_applied, 1);
    assert_eq!(report.push_conflicts, 0);
    assert_eq!(report.copies_created, 0);
    assert_eq!(report.pending_outbox, 0);

    let server_note = server.note(&note.id).expect("server note");
    assert_eq!(server_note.revision, 1);
    assert_eq!(server_note.title, "First");
    assert_eq!(server_note.body, "v1 内容");
    let local = engine.get_note(&note.id).expect("get").expect("note");
    assert!(!local.dirty);
    assert_eq!(local.revision, 1);
    assert_eq!(local.updated_at, server_note.updated_at);
    assert_eq!(local.created_at, server_note.created_at);

    // Edit → revision 2; the push echo pulled afterwards must not conflict.
    engine
        .update_note(&note.id, &NoteInput::new("First").body("v2 更新"))
        .expect("local edit");
    let report = engine.sync_once().expect("push update");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.push_applied, 1);
    assert_eq!(report.push_conflicts, 0);
    assert_eq!(report.copies_created, 0);
    assert_eq!(report.pending_outbox, 0);
    assert_eq!(server.note(&note.id).expect("note").revision, 2);
    assert_eq!(live_notes(&engine).len(), 1);
    assert_eq!(server.change_count(), 2);
    let local = engine.get_note(&note.id).expect("get").expect("note");
    assert_eq!(local.revision, 2);
    assert_eq!(local.body, "v2 更新");
    assert!(!local.dirty);

    // Idle sync yields no new changes and no conflicts.
    let report = engine.sync_once().expect("idle sync");
    assert!(report.complete);
    assert_eq!(report.pushed_ops, 0);
    assert_eq!(report.copies_created, 0);
    assert_eq!(server.change_count(), 2);
}

#[test]
fn s04_offline_multiple_edits_merge_into_one_op() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);
    let id = synced_note(&server, &mut engine, "Note", "base");
    assert_eq!(server.note(&id).expect("n").revision, 1);

    // Three offline edits with no sync in between.
    engine
        .update_note(&id, &NoteInput::new("Note").body("edit 1"))
        .expect("e1");
    let row1 = engine
        .store()
        .outbox_row_for_note(&id)
        .expect("outbox")
        .expect("pending row");
    engine
        .update_note(&id, &NoteInput::new("Note").body("edit 2"))
        .expect("e2");
    engine
        .update_note(&id, &NoteInput::new("Note v2").body("edit 3 中文"))
        .expect("e3");
    let row2 = engine
        .store()
        .outbox_row_for_note(&id)
        .expect("outbox")
        .expect("pending row");
    assert_eq!(row1.op_id, row2.op_id, "pending edits keep the same op_id");
    assert_eq!(row2.base_revision, 1);
    assert_eq!(row2.snapshot.title, "Note v2");
    assert_eq!(row2.snapshot.body, "edit 3 中文");
    assert_eq!(engine.store().outbox_count().expect("count"), 1);

    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.pushed_ops, 1, "one merged op is pushed");
    assert_eq!(report.push_applied, 1);
    assert_eq!(
        server.change_count(),
        2,
        "only one new server change (create + update)"
    );
    let sn = server.note(&id).expect("server note");
    assert_eq!(sn.revision, 2);
    assert_eq!(sn.title, "Note v2");
    assert_eq!(sn.body, "edit 3 中文");
    assert_eq!(sn.tags, Vec::<String>::new());
}

#[test]
fn s05_offline_edit_with_unchanged_server_applies_cleanly() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);
    let id = synced_note(&server, &mut engine, "Offline", "v1");

    // No server activity; only a local edit.
    engine
        .update_note(
            &id,
            &NoteInput::new("Offline edited")
                .body("v2 offline")
                .folder("inbox")
                .tags(["#a", "b"]),
        )
        .expect("edit");
    let pending = engine
        .store()
        .outbox_row_for_note(&id)
        .expect("ob")
        .expect("row");
    assert_eq!(pending.base_revision, 1);

    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.pushed_ops, 1);
    assert_eq!(report.push_conflicts, 0);
    assert_eq!(
        report.pull_pages, 2,
        "pre-push pull is quiet; post-push pull consumes the echo"
    );
    assert_eq!(report.copies_created, 0);
    let sn = server.note(&id).expect("n");
    assert_eq!(sn.revision, 2);
    assert_eq!(sn.title, "Offline edited");
    assert_eq!(sn.folder, "inbox");
    assert_eq!(sn.tags, vec!["a", "b"]);
    assert_eq!(live_notes(&engine).len(), 1);
}

#[test]
fn s18_normalization_equivalent_edit_is_noop_and_chinese_conflict_preserved() {
    let server = FakeServer::new();
    let (mut engine, clock) = engine(&server);
    let created = server.web_create_full("标题", "中文正文", "work/proj", &["a", "b"]);
    engine.sync_once().expect("bootstrap");
    assert_eq!(server.change_count(), 1);

    // Equivalent after normalization: surrounding spaces, folder slashes,
    // tag leading '#' and duplicates. The outbox op is sent but the server
    // treats it as a no-op (same revision, no new change row).
    engine
        .store_mut()
        .update_note(
            &created.id,
            &NoteInput::new("  标题  ")
                .body("中文正文")
                .folder(" /work//proj/ ")
                .tags(["#a", " a ", "b"]),
            clock.as_ref(),
        )
        .expect("equivalent edit");
    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.push_applied, 1);
    assert_eq!(report.push_conflicts, 0);
    assert_eq!(
        server.change_count(),
        1,
        "server no-op writes no change row"
    );
    let sn = server.note(&created.id).expect("n");
    assert_eq!(sn.revision, 1);
    let local = engine.get_note(&created.id).expect("get").expect("n");
    assert!(!local.dirty);
    assert_eq!(local.revision, 1);
    assert!(engine
        .store()
        .outbox_row_for_note(&created.id)
        .expect("ob")
        .is_none());

    // Chinese content conflict: local edit vs remote edit, full UTF-8 body preserved.
    let body = "第一段：中文测试 🚀\n\n第二段：12345 ½ émoji".to_string();
    engine
        .update_note(&created.id, &NoteInput::new("标题").body(&body))
        .expect("local chinese edit");
    server.web_update_full(
        &created.id,
        "远端标题",
        "服务端更新的正文",
        "work/proj",
        &["a", "b"],
    );
    let report = engine.sync_once().expect("conflict sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(
        report.push_conflicts, 0,
        "pull-first resolved the conflict before push"
    );
    assert!(report.copies_created >= 1);

    let copy = live_notes(&engine)
        .into_iter()
        .find(|n| n.id != created.id)
        .expect("conflict copy");
    assert!(copy.title.starts_with("标题（冲突副本 "));
    assert_eq!(
        copy.body, body,
        "UTF-8 conflict body preserved byte-for-byte"
    );
    let local_orig = engine.get_note(&created.id).expect("get").expect("orig");
    assert_eq!(local_orig.title, "远端标题");
    assert_eq!(local_orig.body, "服务端更新的正文");
    assert_eq!(local_orig.revision, 2);
    assert!(!local_orig.dirty);

    // The copy reached the server with full content.
    let server_copy = server.note(&copy.id).expect("server copy");
    assert_eq!(server_copy.body, body);
    assert_eq!(server_copy.revision, 1);
    assert!(!server_copy.deleted);
}

// ---- S-06 / S-07: pull conflict and push conflict -------------------------

#[test]
fn s06_pull_remote_update_with_dirty_local_creates_conflict_copy() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);
    let id = synced_note(&server, &mut engine, "Shared", "base");

    // Local dirty edit (not synced).
    engine
        .update_note(&id, &NoteInput::new("Local title").body("local edit 内容"))
        .expect("local edit");

    // Another client (Web) updates the same note on the server.
    let remote = server.web_update_full(&id, "Remote title", "remote edit", "folder", &["tag"]);

    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(
        report.push_conflicts, 0,
        "pull resolved the conflict before push"
    );
    assert!(report.copies_created >= 1);
    assert!(matches!(
        report.notices.iter().find(|n| matches!(n, SyncNotice::ConflictCopyCreated { .. })),
        Some(SyncNotice::ConflictCopyCreated { source_note_id, .. }) if source_note_id == &id
    ));

    // Original adopts the remote version, clean.
    let orig = engine.get_note(&id).expect("get").expect("orig");
    assert_eq!(orig.title, remote.title);
    assert_eq!(orig.body, "remote edit");
    assert_eq!(orig.revision, remote.revision);
    assert!(!orig.dirty);

    // Local content preserved as a conflict copy (new id) and pushed.
    let copies: Vec<_> = live_notes(&engine)
        .into_iter()
        .filter(|n| n.id != id)
        .collect();
    assert_eq!(copies.len(), 1);
    let copy = &copies[0];
    assert!(copy.title.starts_with("Local title（冲突副本 "));
    assert_eq!(copy.body, "local edit 内容");
    assert_ne!(copy.id, id);
    assert!(!copy.dirty);
    let server_copy = server.note(&copy.id).expect("server copy");
    assert_eq!(server_copy.title, copy.title);
    assert_eq!(server_copy.body, "local edit 内容");
    assert_eq!(server_copy.revision, 1);
    assert_eq!(server.note(&id).expect("orig").body, "remote edit");
    assert_eq!(engine.store().outbox_count().expect("outbox"), 0);

    // Syncing again is quiet and does not duplicate the copy.
    let report2 = engine.sync_once().expect("sync 2");
    assert!(report2.complete);
    assert_eq!(report2.copies_created, 0);
    assert_eq!(live_notes(&engine).len(), 2);
}

#[test]
fn s06_empty_title_conflict_copy_uses_untitled_prefix() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);
    let id = synced_note(&server, &mut engine, "", "base content");

    engine
        .update_note(&id, &NoteInput::new("").body("local untitled edit"))
        .expect("local edit");
    server.web_update(&id, "remote title", "remote body");

    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    let copy = live_notes(&engine)
        .into_iter()
        .find(|n| n.id != id)
        .expect("copy");
    assert!(
        copy.title.starts_with("未命名笔记（冲突副本 "),
        "title: {}",
        copy.title
    );
    assert_eq!(copy.body, "local untitled edit");
}

#[test]
fn s07_push_conflict_keeps_local_copy_and_adopts_remote() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);
    let id = synced_note(&server, &mut engine, "Doc", "v1");

    // Local edit based on revision 1.
    engine
        .update_note(&id, &NoteInput::new("Doc").body("local v2"))
        .expect("local edit");

    // Remote changes after the last local pull: advance the local cursor so
    // this cycle's pull sees nothing and the push hits a revision mismatch.
    let remote = server.web_update_full(&id, "Doc remote", "remote v2", "", &[]);
    engine
        .store_mut()
        .set_cursor(server.latest_seq())
        .expect("cursor");

    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.push_conflicts, 1, "server returned conflict");
    assert!(report.copies_created >= 1);
    assert!(report
        .notices
        .iter()
        .any(|n| matches!(n, SyncNotice::ConflictCopyCreated { source_note_id, .. } if source_note_id == &id)));

    let orig = engine.get_note(&id).expect("get").expect("orig");
    assert_eq!(orig.title, remote.title);
    assert_eq!(orig.body, "remote v2");
    assert_eq!(orig.revision, remote.revision);
    assert!(!orig.dirty);

    let copy = live_notes(&engine)
        .into_iter()
        .find(|n| n.id != id)
        .expect("copy");
    assert!(copy.title.starts_with("Doc（冲突副本 "));
    assert_eq!(copy.body, "local v2");
    assert!(!copy.dirty);
    let sc = server.note(&copy.id).expect("server copy");
    assert_eq!(sc.body, "local v2");
    assert_eq!(sc.revision, 1);
    assert_eq!(server.note(&id).expect("server orig").body, "remote v2");
    assert!(matches!(
        (&copy.title.contains("冲突副本"), copy.title.ends_with('）')),
        (true, true)
    ));
    assert_eq!(engine.store().outbox_count().expect("outbox"), 0);
}

#[test]
fn push_conflict_on_missing_server_note_recreates_with_same_id() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);
    let id = synced_note(&server, &mut engine, "Kept", "v1");

    // Simulate a server that lost the note (e.g. rollback narrower than the
    // cursor): local cursor is set to the current server latest_seq so pull
    // returns nothing, and the note is removed from server state directly.
    engine
        .update_note(&id, &NoteInput::new("Kept local").body("local v2"))
        .expect("edit");
    server.with_state(|state| {
        state.notes.remove(&id);
    });
    engine
        .store_mut()
        .set_cursor(server.latest_seq())
        .expect("cursor");

    // Push update base 1 → server returns conflict with note=null.
    // The engine re-queues the local content as a create (base 0) under the
    // same note id and pushes it in the next round.
    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.push_conflicts, 1);
    assert_eq!(report.push_applied, 1);
    assert_eq!(report.copies_created, 0);
    let sn = server.note(&id).expect("note recreated on server");
    assert_eq!(sn.revision, 1);
    assert_eq!(sn.title, "Kept local");
    assert_eq!(sn.body, "local v2");
    let local = engine.get_note(&id).expect("get").expect("local");
    assert!(!local.dirty);
    assert_eq!(local.revision, 1);
    assert_eq!(local.body, "local v2");
}

#[test]
fn push_conflict_tombstone_vs_local_edit_creates_copy() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);
    let id = synced_note(&server, &mut engine, "ToDelete", "v1");

    engine
        .update_note(&id, &NoteInput::new("ToDelete").body("my local edit"))
        .expect("local edit");
    // Remote deletes; skip pulling it so the push hits the tombstone conflict.
    server.web_delete(&id);
    engine
        .store_mut()
        .set_cursor(server.latest_seq())
        .expect("cursor");

    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.push_conflicts, 1);
    assert!(report.copies_created >= 1);
    assert!(matches!(
        report.notices.iter().find(|n| matches!(n, SyncNotice::ConflictCopyCreated { .. })),
        Some(SyncNotice::ConflictCopyCreated { source_note_id, .. }) if source_note_id == &id
    ));

    // Original is deleted (removed from live list; row may be hidden tombstone).
    assert!(live_by_id(&engine, &id).is_none());
    let copy = live_notes(&engine)
        .into_iter()
        .next()
        .expect("conflict copy");
    assert_ne!(copy.id, id);
    assert!(copy.title.starts_with("ToDelete（冲突副本 "));
    assert_eq!(copy.body, "my local edit");
    assert!(!copy.dirty);
    let sc = server.note(&copy.id).expect("server copy");
    assert_eq!(sc.body, "my local edit");
    assert_eq!(sc.revision, 1);
    assert!(server.note(&id).expect("orig tombstone").deleted);
    assert_eq!(engine.store().outbox_count().expect("outbox"), 0);
}

#[test]
fn push_conflict_delete_vs_remote_update_keeps_remote() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);
    let id = synced_note(&server, &mut engine, "Doc", "v1");

    engine.delete_note(&id).expect("local delete");
    let remote = server.web_update_full(&id, "Remote wins", "remote content", "", &[]);
    engine
        .store_mut()
        .set_cursor(server.latest_seq())
        .expect("cursor");

    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.push_conflicts, 1);
    assert_eq!(report.copies_created, 0);
    assert!(report
        .notices
        .iter()
        .any(|n| matches!(n, SyncNotice::RemoteKeptOverLocalDelete { note_id } if note_id == &id)));

    let local = engine.get_note(&id).expect("get").expect("local");
    assert!(!local.deleted);
    assert_eq!(local.title, "Remote wins");
    assert_eq!(local.body, "remote content");
    assert_eq!(local.revision, remote.revision);
    assert!(!local.dirty);
    assert_eq!(live_notes(&engine).len(), 1);
    assert_eq!(server.note(&id).expect("server").body, "remote content");
    assert_eq!(engine.store().outbox_count().expect("outbox"), 0);
}

#[test]
fn push_conflict_equal_content_no_copy() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);
    let id = synced_note(&server, &mut engine, "Same", "same body");

    // Local edit whose normalized content equals what the remote ended up with.
    engine
        .update_note(&id, &NoteInput::new("Same").body("same body"))
        .expect("edit");
    server.web_update_full(&id, "Same", "same body", "", &[]);
    engine
        .store_mut()
        .set_cursor(server.latest_seq())
        .expect("cursor");

    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(
        report.copies_created, 0,
        "equal content never creates a copy"
    );
    assert_eq!(live_notes(&engine).len(), 1);
    assert_eq!(engine.store().outbox_count().expect("outbox"), 0);
}

// ---- S-08 / S-09 / S-10 / S-11: delete semantics ---------------------------

#[test]
fn s08_delete_propagates_between_clients_and_repeat_is_idempotent() {
    let server = FakeServer::new();
    let (mut a, _ca) = synced_engine(&server);
    let (mut b, _cb) = synced_engine(&server);
    let id = synced_note(&server, &mut a, "Shared", "body");
    b.sync_once().expect("b sync");
    assert!(b.get_note(&id).expect("get").is_some());

    // A deletes; server gets a tombstone revision 2.
    a.delete_note(&id).expect("delete");
    let report = a.sync_once().expect("a sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.push_applied, 1);
    let tomb = server.note(&id).expect("tombstone");
    assert!(tomb.deleted);
    assert_eq!(tomb.revision, 2);
    assert_eq!(tomb.title, "");
    assert_eq!(tomb.body, "");
    assert!(live_by_id(&a, &id).is_none());

    // B pulls the tombstone and no longer lists the note.
    let report = b.sync_once().expect("b sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.push_conflicts, 0);
    assert_eq!(report.copies_created, 0);
    assert!(live_by_id(&b, &id).is_none());
    assert_eq!(live_notes(&b).len(), 0);
    assert!(b.get_note(&id).expect("get").is_none_or(|n| n.deleted));

    // Repeated local delete is a no-op and pushes nothing new.
    a.delete_note(&id).expect("delete again");
    let report = a.sync_once().expect("a sync again");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.pushed_ops, 0);
    assert_eq!(server.change_count(), 2);
    assert_eq!(server.note(&id).expect("tomb").revision, 2);

    // Deleting a note that never existed is a local NotFound.
    assert!(matches!(
        a.delete_note("0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"),
        Err(Error::NotFound(_))
    ));

    // Repeated delete on the other client is an idempotent no-op locally and
    // leaves the server untouched.
    b.delete_note(&id)
        .expect("delete of an already-deleted note is idempotent");
    let report = b.sync_once().expect("b sync again");
    assert!(report.complete);
    assert_eq!(report.pushed_ops, 0);
    assert_eq!(server.change_count(), 2);
}

#[test]
fn s09_local_delete_vs_remote_edit_keeps_remote() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);
    let id = synced_note(&server, &mut engine, "Doc", "v1");

    // Local delete (dirty tombstone base 1).
    engine.delete_note(&id).expect("delete");
    let row = engine
        .store()
        .outbox_row_for_note(&id)
        .expect("ob")
        .expect("row");
    assert!(row.snapshot.deleted);
    assert_eq!(row.base_revision, 1);

    // Remote gets a new revision before local pushes (pull path).
    let remote = server.web_update_full(&id, "Remote 更新", "remote newer", "", &[]);
    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.push_conflicts, 0);
    assert_eq!(report.copies_created, 0);
    assert_eq!(report.push_applied, 0, "local delete was dropped");
    assert!(report
        .notices
        .iter()
        .any(|n| matches!(n, SyncNotice::RemoteKeptOverLocalDelete { note_id } if note_id == &id)));

    let local = engine.get_note(&id).expect("get").expect("local");
    assert!(!local.deleted);
    assert_eq!(local.title, "Remote 更新");
    assert_eq!(local.body, "remote newer");
    assert_eq!(local.revision, remote.revision);
    assert!(!local.dirty);
    assert_eq!(live_notes(&engine).len(), 1);
    assert_eq!(server.note(&id).expect("server").body, "remote newer");
    assert_eq!(engine.store().outbox_count().expect("outbox"), 0);
}

#[test]
fn s10_remote_delete_vs_local_edit_creates_copy_and_deletes_original() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);
    let id = synced_note(&server, &mut engine, "Doc", "v1");

    // Local edit pending; server deletes the note.
    engine
        .update_note(&id, &NoteInput::new("Doc").body("unsynced local edit"))
        .expect("edit");
    let tomb = server.web_delete(&id);

    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.push_conflicts, 0, "pull saw the tombstone first");
    assert!(report.copies_created >= 1);
    assert!(report
        .notices
        .iter()
        .any(|n| matches!(n, SyncNotice::ConflictCopyCreated { source_note_id, .. } if source_note_id == &id)));

    assert!(live_by_id(&engine, &id).is_none());
    let copy = live_notes(&engine).into_iter().next().expect("copy");
    assert!(copy.title.starts_with("Doc（冲突副本 "));
    assert_eq!(copy.body, "unsynced local edit");
    assert!(!copy.dirty);
    let sc = server.note(&copy.id).expect("server copy");
    assert_eq!(sc.body, "unsynced local edit");
    assert_eq!(sc.revision, 1);
    let st = server.note(&id).expect("server tombstone");
    assert!(st.deleted);
    assert_eq!(st.revision, tomb.revision);
    assert_eq!(engine.store().outbox_count().expect("outbox"), 0);
}

#[test]
fn s11_both_sides_delete_no_copy() {
    let server = FakeServer::new();
    let (mut a, _ca) = synced_engine(&server);
    let (mut b, _cb) = synced_engine(&server);
    let id = synced_note(&server, &mut a, "Doc", "v1");
    b.sync_once().expect("b sync");

    // A deletes and pushes first.
    a.delete_note(&id).expect("a delete");
    a.sync_once().expect("a sync");

    // B deletes offline before pulling A's tombstone.
    b.delete_note(&id).expect("b delete");
    let report = b.sync_once().expect("b sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.copies_created, 0, "both deleted: no conflict copy");
    assert_eq!(report.push_conflicts, 0);
    assert_eq!(live_notes(&b).len(), 0);
    assert!(b.get_note(&id).expect("get").is_none_or(|n| n.deleted));
    assert!(server.note(&id).expect("tomb").deleted);
    assert_eq!(server.note(&id).expect("tomb").revision, 2);
    assert_eq!(engine(&server).0.status().expect("status").live_notes, 0);
}

// ---- S-12 / S-13 / S-14: idempotency, mid-batch failure, in-flight edits ----

#[test]
fn s12_lost_push_response_retries_same_op_id_without_duplicates() {
    let server = FakeServer::new();
    let (mut engine, transport, _clock) = scripted_engine(&server);
    engine.sync_once().expect("bootstrap");

    // Hide pull changes for this test so the retry actually re-sends the same
    // op_id instead of being resolved by the Pull echo.
    transport.set_stub_pull(true);

    let note = engine
        .create_note(&NoteInput::new("Lost response").body("body 内容"))
        .expect("create");
    let op_before = engine
        .store()
        .outbox_row_for_note(&note.id)
        .expect("ob")
        .expect("row");
    assert_eq!(op_before.base_revision, 0);

    server.fail_next_push(PushFault::DropResponseAfterApply);
    let err = engine.sync_once().expect_err("response lost");
    assert!(matches!(err, Error::Network(_)), "err: {err:?}");
    assert!(err.is_retryable());

    // Server applied the op exactly once and cached it; outbox is unchanged.
    assert_eq!(server.change_count(), 1);
    let op_after = engine
        .store()
        .outbox_row_for_note(&note.id)
        .expect("ob")
        .expect("row");
    assert_eq!(
        op_after.op_id, op_before.op_id,
        "same op_id retained for retry"
    );
    assert_eq!(op_after.base_revision, 0);
    assert_eq!(op_after.snapshot.body, "body 内容");
    assert_eq!(engine.store().outbox_count().expect("count"), 1);
    assert_eq!(
        engine.get_note(&note.id).expect("get").expect("n").revision,
        0
    );

    // Retry: same op_id is answered from the server cache.
    let report = engine
        .sync_once_with_retry(&RetryPolicy::new(3), &mut |_| {})
        .expect("retry");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.push_applied, 1);
    assert_eq!(report.copies_created, 0);
    assert_eq!(server.change_count(), 1, "no duplicate server change");
    let sn = server.note(&note.id).expect("server note");
    assert_eq!(sn.revision, 1);
    let local = engine.get_note(&note.id).expect("get").expect("n");
    assert_eq!(local.revision, 1);
    assert!(!local.dirty);
    assert_eq!(engine.store().outbox_count().expect("count"), 0);

    let batches = server.stats().push_batches;
    assert_eq!(batches.len(), 2, "initial push + retry");
    assert_eq!(batches[0], batches[1], "retry sends the same op_id");
}

#[test]
fn s13_mid_batch_server_error_retries_idempotently_to_convergence() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);

    let n1 = engine
        .create_note(&NoteInput::new("One").body("1"))
        .expect("n1");
    let n2 = engine
        .create_note(&NoteInput::new("Two").body("2"))
        .expect("n2");
    let n3 = engine
        .create_note(&NoteInput::new("Three").body("3"))
        .expect("n3");
    let op_ids: Vec<String> = engine
        .store()
        .outbox_rows(100)
        .expect("rows")
        .into_iter()
        .map(|r| r.op_id)
        .collect();
    assert_eq!(op_ids.len(), 3);

    // Server commits the first op, then fails with 500 before the rest.
    server.fail_next_push(PushFault::FailAfterOps(1));
    let err = engine.sync_once().expect_err("mid-batch failure");
    assert!(
        matches!(err, Error::Server { status: 500, .. }),
        "err: {err:?}"
    );
    assert!(err.is_retryable());
    assert_eq!(server.change_count(), 1, "only the first op committed");
    assert_eq!(server.sync_op_count(), 1);

    // All three notes are still pending locally with their original op_ids
    // (nothing was dropped because the response was an error).
    let still_pending = engine.store().outbox_rows(100).expect("rows");
    assert_eq!(still_pending.len(), 3);
    let still_ids: HashSet<_> = still_pending.iter().map(|r| r.op_id.clone()).collect();
    assert_eq!(still_ids, op_ids.iter().cloned().collect::<HashSet<_>>());

    // Retry converges: first op is resolved by pull echo or idempotent replay,
    // the remaining ops are applied exactly once.
    let report = engine.sync_once().expect("retry sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.pending_outbox, 0);
    assert_eq!(server.change_count(), 3, "each note has exactly one change");
    assert_eq!(server.live_count(), 3);
    for id in [&n1.id, &n2.id, &n3.id] {
        let sn = server.note(id).unwrap_or_else(|| panic!("missing {id}"));
        assert_eq!(sn.revision, 1);
        let local = engine.get_note(id).expect("get").expect("local");
        assert!(!local.dirty);
        assert_eq!(local.revision, 1);
    }
    // No duplicate server ops for the first (already cached) op.
    assert_eq!(server.sync_op_count(), 3);
}

#[test]
fn s14_local_edit_during_inflight_push_is_not_overwritten() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);
    let id = synced_note(&server, &mut engine, "Doc", "v1");

    // Edit to v2 and start a push; while the response is in flight the user
    // edits again to v3.
    engine
        .update_note(&id, &NoteInput::new("Doc").body("v2 inflight"))
        .expect("edit v2");
    let hook_id = id.clone();
    let mut fired = false;
    engine.set_before_push_apply_hook(Box::new(move |store| {
        if fired {
            return;
        }
        fired = true;
        store
            .update_note(
                &hook_id,
                &NoteInput::new("Doc").body("v3 during flight"),
                &inote_core::SystemClock,
            )
            .expect("in-flight edit");
    }));

    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    assert!(
        report.push_applied >= 2,
        "v2 push + follow-up v3 push: {report:?}"
    );
    assert_eq!(report.copies_created, 0);

    let sn = server.note(&id).expect("server note");
    assert_eq!(sn.body, "v3 during flight", "newest local content wins");
    assert_eq!(sn.revision, 3, "v2 then v3 on the server");
    let local = engine.get_note(&id).expect("get").expect("local");
    assert_eq!(local.body, "v3 during flight");
    assert_eq!(local.revision, 3);
    assert!(!local.dirty);
    assert_eq!(engine.store().outbox_count().expect("outbox"), 0);
    assert_eq!(server.change_count(), 3, "create + v2 + v3");
}

#[test]
fn s20_delete_during_inflight_create_converges_to_deleted() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);

    let note = engine
        .create_note(&NoteInput::new("Temp").body("will be deleted in flight"))
        .expect("create");
    let note_id = note.id.clone();
    engine.set_before_push_apply_hook(Box::new(move |store| {
        store
            .delete_note(&note_id, &inote_core::SystemClock)
            .expect("delete during flight");
    }));

    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.copies_created, 0);

    // Create applied on server (rev 1), then the queued delete removed it (rev 2).
    let sn = server.note(&note.id).expect("server row");
    assert!(sn.deleted, "final server state is a tombstone");
    assert_eq!(sn.revision, 2);
    assert!(live_by_id(&engine, &note.id).is_none());
    assert_eq!(live_notes(&engine).len(), 0);
    assert_eq!(engine.store().outbox_count().expect("outbox"), 0);
}

#[test]
fn s20_delete_during_inflight_update_wins() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);
    let id = synced_note(&server, &mut engine, "Doc", "v1");

    engine
        .update_note(&id, &NoteInput::new("Doc").body("v2"))
        .expect("edit");
    let note_id = id.clone();
    engine.set_before_push_apply_hook(Box::new(move |store| {
        store
            .delete_note(&note_id, &inote_core::SystemClock)
            .expect("delete during flight");
    }));

    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.copies_created, 0);
    let sn = server.note(&id).expect("server");
    assert!(sn.deleted, "delete after the in-flight update is applied");
    assert_eq!(sn.revision, 3, "v1 → v2 (update) → v3 (delete)");
    assert!(live_by_id(&engine, &id).is_none());
    assert_eq!(live_notes(&engine).len(), 0);
    assert_eq!(engine.store().outbox_count().expect("outbox"), 0);
}

// ---- S-15: server rollback / conservative bootstrap merge -------------------

#[test]
fn s15_server_rollback_triggers_bootstrap_merge_and_preserves_local_notes() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);

    // Server state at backup time: one note, seq 1.
    let n1 = server.web_create("Base", "base note");
    engine.sync_once().expect("sync base");
    let backup = server.snapshot_state();
    assert_eq!(server.latest_seq(), 1);

    // After the backup: local creates a new note and edits n1, then syncs.
    let local_only = engine
        .create_note(&NoteInput::new("Offline new").body("created after backup 中文"))
        .expect("create");
    engine
        .update_note(
            &n1.id,
            &NoteInput::new("Base edited").body("local edit after backup"),
        )
        .expect("edit");
    let report = engine.sync_once().expect("sync after backup");
    assert!(report.complete, "report: {report:?}");
    let cursor_before_restore = engine.store().cursor().expect("cursor").expect("cursor");
    assert!(
        cursor_before_restore > 1,
        "cursor advanced past rollback point"
    );
    assert_eq!(server.live_count(), 2);
    let n1_rev = server.note(&n1.id).expect("n1").revision;
    assert_eq!(n1_rev, 2);
    let local_only_rev = server.note(&local_only.id).expect("local only").revision;
    assert_eq!(local_only_rev, 1);

    // Server restored from the earlier backup: n1 back to rev 1, local_only gone.
    server.restore_state(backup);
    assert_eq!(server.latest_seq(), 1);
    assert_eq!(server.live_count(), 1);
    assert!(server.note(&local_only.id).is_none());
    assert_eq!(server.note(&n1.id).expect("n1").body, "base note");

    // Next sync: pull from cursor (2) → cursor_invalid → bootstrap merge.
    let report = engine.sync_once().expect("sync after rollback");
    assert!(report.complete, "report: {report:?}");
    assert!(report.bootstrap_performed);
    assert!(report.bootstrap_merge, "conservative merge path");
    assert_eq!(report.bootstrap_local_only, 1, "local-only note requeued");
    assert!(
        report.copies_created >= 1,
        "diverged n1 content saved as a copy"
    );
    assert!(matches!(
        report
            .notices
            .iter()
            .find(|n| matches!(n, SyncNotice::BootstrapMerged { .. })),
        Some(SyncNotice::BootstrapMerged {
            server_notes: 1,
            local_only_requeued: 1,
            ..
        })
    ));
    assert_eq!(report.pending_outbox, 0);

    // Server again has both notes plus the conflict copy for the diverged edit.
    let server_live = server.live_notes();
    let ids: HashSet<_> = server_live.iter().map(|n| n.id.clone()).collect();
    assert!(ids.contains(&n1.id));
    assert!(
        ids.contains(&local_only.id),
        "local-only note recreated on the server"
    );
    let copy = server_live
        .iter()
        .find(|n| n.id != n1.id && n.id != local_only.id)
        .expect("conflict copy on server");
    assert!(
        copy.title.starts_with("Base edited（冲突副本 "),
        "copy title: {}",
        copy.title
    );
    assert_eq!(copy.body, "local edit after backup");
    assert_eq!(
        server.note(&local_only.id).expect("local only").body,
        "created after backup 中文"
    );

    // Local state: base note from server snapshot, local-only note, conflict copy.
    let local_n1 = engine.get_note(&n1.id).expect("get").expect("n1");
    assert_eq!(local_n1.title, "Base");
    assert_eq!(local_n1.body, "base note");
    assert!(!local_n1.dirty);
    let local_copy = engine.get_note(&copy.id).expect("get").expect("copy");
    assert_eq!(local_copy.body, "local edit after backup");
    assert!(!local_copy.dirty);
    assert!(!local_copy.dirty);
    let local_live = live_notes(&engine);
    assert_eq!(local_live.len(), 3, "base + local-only + copy");
    assert!(local_live.iter().all(|n| !n.dirty));
    assert_eq!(engine.store().outbox_count().expect("outbox"), 0);

    // Cursor caught up to the new server state.
    assert_eq!(
        engine.store().cursor().expect("cursor"),
        Some(server.latest_seq())
    );
}

#[test]
fn s15_rollback_merge_is_idempotent_on_second_sync() {
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);
    let n1 = server.web_create("Doc", "v1");
    engine.sync_once().expect("sync");
    let backup = server.snapshot_state();

    engine
        .create_note(&NoteInput::new("Only local").body("x"))
        .expect("create");
    engine.sync_once().expect("push");
    server.restore_state(backup);
    let report = engine.sync_once().expect("merge");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(server.live_count(), 2);
    let copies_after_first = live_notes(&engine).len();

    let report = engine.sync_once().expect("second sync");
    assert!(report.complete, "report: {report:?}");
    assert!(!report.bootstrap_performed);
    assert_eq!(report.copies_created, 0);
    assert_eq!(live_notes(&engine).len(), copies_after_first);
    assert_eq!(server.live_count(), 2);
    assert!(server.note(&n1.id).is_some());
}

// ---- S-16: pull pagination and failure recovery -----------------------------

#[test]
fn s16_pull_paginates_and_cursor_advances_per_page() {
    let server = FakeServer::new();
    let (mut engine, _clock) = engine_with_options(
        &server,
        SyncOptions {
            pull_limit: 2,
            ..SyncOptions::default()
        },
    );
    engine.sync_once().expect("bootstrap empty");

    // Five server-side creates → seq 1..5.
    let mut ids = Vec::new();
    for i in 1..=5 {
        ids.push(
            server
                .web_create(&format!("Note {i}"), &format!("body {i}"))
                .id,
        );
    }
    assert_eq!(server.latest_seq(), 5);

    let report = engine.sync_once().expect("paginated pull");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.pull_pages, 3, "2 + 2 + 1");
    assert_eq!(report.pulled_changes, 5);
    assert_eq!(report.pushed_ops, 0);
    assert_eq!(engine.store().cursor().expect("cursor"), Some(5));
    assert_eq!(live_notes(&engine).len(), 5);
    for id in &ids {
        assert!(engine.get_note(id).expect("get").is_some());
    }
    let pulls = server.stats().pull_requests;
    assert_eq!(
        &pulls[pulls.len() - 3..],
        &[(0, 2), (2, 2), (4, 2)],
        "cursors advance page by page"
    );
}

#[test]
fn s16_failed_mid_pull_keeps_cursor_and_re_pull_is_idempotent() {
    let server = FakeServer::new();
    let (engine, transport, _clock) = scripted_engine(&server);
    let mut engine = engine.with_options(SyncOptions {
        pull_limit: 2,
        ..SyncOptions::default()
    });
    engine.sync_once().expect("bootstrap empty");
    transport.clear_pull_failures();

    for i in 1..=5 {
        server.web_create(&format!("Note {i}"), &format!("body {i}"));
    }

    // Fail on the second pull call of this cycle: the first page (seq 1..2)
    // has already been applied and its cursor committed; the second page fails.
    transport.fail_pull_from(2);
    let err = engine.sync_once().expect_err("pull failure");
    assert!(matches!(err, Error::Network(_)), "err: {err:?}");
    assert_eq!(engine.store().cursor().expect("cursor"), Some(2));
    assert_eq!(live_notes(&engine).len(), 2);

    // Clear the fault and sync again: resumes at cursor 2, no duplicates/loss.
    transport.clear_pull_failures();
    let report = engine.sync_once().expect("resume pull");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(engine.store().cursor().expect("cursor"), Some(5));
    assert_eq!(live_notes(&engine).len(), 5);
    assert_eq!(report.pushed_ops, 0);
    let ids: HashSet<_> = live_notes(&engine).into_iter().map(|n| n.id).collect();
    assert_eq!(ids.len(), 5);
}

// ---- S-17: unknown tombstone -------------------------------------------------

#[test]
fn s17_tombstone_for_unknown_local_id_is_ignored_with_cursor_advance() {
    let server = FakeServer::new();
    let note = server.web_create("Secret", "never seen by this client");
    server.web_delete(&note.id);
    let latest = server.latest_seq();
    assert_eq!(latest, 2);
    assert!(server.note(&note.id).expect("row").deleted);
    assert_eq!(server.live_count(), 0);

    let (mut engine, _clock) = engine(&server);
    // Bootstrap sees only live notes (none) and sets cursor to 2; rewind the
    // cursor to 1 so the next Pull delivers the tombstone for an unknown id.
    engine.sync_once().expect("bootstrap");
    assert_eq!(engine.store().cursor().expect("cursor"), Some(2));
    engine.store().set_cursor(1).expect("rewind");

    let report = engine.sync_once().expect("pull tombstone");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(report.pulled_changes, 1);
    assert_eq!(report.copies_created, 0);
    assert_eq!(engine.store().cursor().expect("cursor"), Some(2));
    assert_eq!(live_notes(&engine).len(), 0);
    // No phantom empty note row was created.
    assert_eq!(engine.status().expect("status").total_notes, 0);
}

// ---- S-19: error classification and retry behavior ---------------------------

#[test]
fn s19_retry_policy_honors_backoff_and_retry_after_then_succeeds() {
    let server = FakeServer::new();
    let (mut engine, _clock) = engine(&server);

    server.fail_next(Fault::Network);
    server.fail_next(Fault::RateLimited(7));
    server.fail_next(Fault::ServiceUnavailable);

    let mut sleeps: Vec<std::time::Duration> = Vec::new();
    let policy = RetryPolicy::new(5);
    let report = engine
        .sync_once_with_retry(&policy, &mut |d| sleeps.push(d))
        .expect("sync succeeds after retries");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(
        sleeps,
        vec![
            std::time::Duration::from_secs(1),
            std::time::Duration::from_secs(7),
            std::time::Duration::from_secs(4),
        ],
        "1s backoff, Retry-After 7s, 4s backoff"
    );
}

#[test]
fn s19_auth_and_blocking_errors_stop_without_losing_data() {
    // 401: non-retryable auth error; pending outbox and cursor preserved.
    let server = FakeServer::new();
    let (mut engine, _clock) = synced_engine(&server);
    let pending = engine
        .create_note(&NoteInput::new("Pending").body("must survive auth error"))
        .expect("create");
    let cursor_before = engine.store().cursor().expect("cursor");
    server.fail_next(Fault::Auth);
    let mut sleeps = 0usize;
    let policy = RetryPolicy::new(5);
    let err = engine
        .sync_once_with_retry(&policy, &mut |_| sleeps += 1)
        .expect_err("auth error");
    assert!(err.is_auth(), "err: {err:?}");
    assert!(!err.is_retryable());
    assert_eq!(sleeps, 0, "401 is not retried automatically");
    assert_eq!(engine.store().cursor().expect("cursor"), cursor_before);
    assert!(engine.get_note(&pending.id).expect("get").is_some());
    assert_eq!(engine.store().outbox_count().expect("outbox"), 1);

    // Blocking 400: non-retryable, outbox intact, no infinite loop.
    server.fail_next(Fault::ValidationFailed);
    let err = engine
        .sync_once_with_retry(&policy, &mut |_| sleeps += 1)
        .expect_err("validation error");
    assert!(err.is_blocking(), "err: {err:?}");
    assert_eq!(sleeps, 0);
    assert_eq!(engine.store().outbox_count().expect("outbox"), 1);
    assert!(engine.get_note(&pending.id).expect("get").is_some());

    // 500: retryable; after the faults clear the same outbox op succeeds.
    server.fail_next(Fault::InternalError);
    let report = engine
        .sync_once_with_retry(&policy, &mut |_| sleeps += 1)
        .expect("recovered");
    assert!(report.complete, "report: {report:?}");
    assert_eq!(sleeps, 1);
    assert_eq!(engine.store().outbox_count().expect("outbox"), 0);
    assert_eq!(
        server.note(&pending.id).expect("server").body,
        "must survive auth error"
    );
}

#[test]
fn s19_retry_budget_is_bounded() {
    let server = FakeServer::new();
    let (mut engine, _clock) = engine(&server);
    for _ in 0..5 {
        server.fail_next(Fault::Network);
    }
    let mut sleeps = 0usize;
    let policy = RetryPolicy::new(3);
    let err = engine
        .sync_once_with_retry(&policy, &mut |_| sleeps += 1)
        .expect_err("budget exhausted");
    assert!(matches!(err, Error::Network(_)), "err: {err:?}");
    assert_eq!(sleeps, 2, "3 attempts → 2 sleeps");
}

// ---- Multi-client and conflict-copy idempotency ------------------------------

#[test]
fn two_clients_edit_and_conflict_never_lose_content() {
    let server = FakeServer::new();
    let (mut a, _ca) = synced_engine(&server);
    let (mut b, _cb) = synced_engine(&server);

    // A creates and syncs; B pulls.
    let created = a
        .create_note(&NoteInput::new("Shared").body("base"))
        .expect("create");
    a.sync_once().expect("a sync");
    b.sync_once().expect("b sync");

    // Both edit offline: A first pushes, then B pushes against stale base.
    a.update_note(&created.id, &NoteInput::new("Shared").body("A edit"))
        .expect("a edit");
    b.update_note(&created.id, &NoteInput::new("Shared").body("B edit"))
        .expect("b edit");
    a.sync_once().expect("a sync");
    let report_b = b.sync_once().expect("b sync");
    assert!(report_b.complete, "report: {report_b:?}");
    assert!(report_b.copies_created >= 1);
    assert_eq!(server.live_count(), 2);

    // A pulls the conflict copy B created.
    let report_a = a.sync_once().expect("a sync 2");
    assert!(report_a.complete);
    let a_notes = live_notes(&a);
    assert_eq!(a_notes.len(), 2);
    let a_orig = a_notes.iter().find(|n| n.id == created.id).expect("orig");
    assert_eq!(a_orig.body, "A edit");
    let b_notes = live_notes(&b);
    let b_orig = b_notes.iter().find(|n| n.id == created.id).expect("orig");
    assert_eq!(b_orig.body, "A edit");
    let copy = b_notes.iter().find(|n| n.id != created.id).expect("copy");
    assert!(copy.title.starts_with("Shared（冲突副本 "));
    assert_eq!(copy.body, "B edit");
    // Both clients converge to the same two notes.
    let a_ids: HashSet<_> = a_notes.iter().map(|n| n.id.clone()).collect();
    let b_ids: HashSet<_> = b_notes.iter().map(|n| n.id.clone()).collect();
    assert_eq!(a_ids, b_ids);
    assert_eq!(copy_titles(&a).len(), 1);
    assert_eq!(copy_titles(&b).len(), 1);
}

#[test]
fn conflict_copy_body_and_folder_tags_are_preserved() {
    let server = FakeServer::new();
    let (mut engine, clock) = synced_engine(&server);
    let id = synced_note(&server, &mut engine, "Notebook", "base");
    let _ = &clock;

    engine
        .update_note(
            &id,
            &NoteInput::new("Notebook local")
                .body("# Heading\n\n- item\n- 中文条目")
                .folder("work/项目A")
                .tags(["rust", "笔记"]),
        )
        .expect("edit");
    server.web_update_full(&id, "Remote", "remote body", "work", &["rust"]);

    let report = engine.sync_once().expect("sync");
    assert!(report.complete, "report: {report:?}");
    let copy = live_notes(&engine)
        .into_iter()
        .find(|n| n.id != id)
        .expect("copy");
    assert_eq!(copy.body, "# Heading\n\n- item\n- 中文条目");
    assert_eq!(copy.folder, "work/项目A");
    assert_eq!(copy.tags, vec!["rust", "笔记"]);
    assert_eq!(copy.title, "Notebook local（冲突副本 2026-12-30 10:00）");
    let _ = NoteFields::default();
}
