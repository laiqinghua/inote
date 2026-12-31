//! Local store tests: CRUD, outbox rules (§4.2), search/FTS, facets,
//! persistence and the FTS5 trigram availability check.

mod common;

use std::sync::Arc;

use common::*;
use inote_core::{
    Clock, Facet, ListParams, LocalStore, ManualClock, NoteInput, OutboxSnapshot, SyncEngine,
};

fn manual_clock() -> ManualClock {
    ManualClock::from_naive(
        chrono::NaiveDate::from_ymd_opt(2026, 12, 30)
            .expect("date")
            .and_hms_opt(10, 0, 0)
            .expect("time"),
    )
    .expect("clock")
}

/// Engine whose store contains the given server notes as clean local rows.
fn seeded(server: &Arc<FakeServer>) -> (SyncEngine, Arc<ManualClock>) {
    let (mut engine, clock) = engine(server);
    let report = engine.sync_once().expect("bootstrap sync");
    assert!(report.complete, "bootstrap should complete: {report:?}");
    (engine, clock)
}

#[test]
fn create_note_generates_v7_id_and_create_op() {
    let server = FakeServer::new();
    let (mut engine, clock) = seeded(&server);
    let store = engine.store_mut();

    let input = NoteInput::new("  My Title  ")
        .body("hello 世界")
        .folder(" /Work//Ideas/ ")
        .tags(["#rust", " rust ", "desktop", ""]);
    let note = store.create_note(&input, clock.as_ref()).expect("create");

    // UUID v7 (version nibble 7).
    let uuid = inote_core::uuid::Uuid::parse_str(&note.id).expect("uuid");
    assert_eq!(uuid.get_version_num(), 7);
    assert_eq!(note.title, "My Title");
    assert_eq!(note.body, "hello 世界");
    assert_eq!(note.folder, "Work/Ideas");
    assert_eq!(note.tags, vec!["rust", "desktop"]);
    assert_eq!(note.revision, 0);
    assert!(note.dirty);
    assert!(!note.deleted);
    assert_eq!(note.local_seq, 1);
    assert_eq!(note.created_at, "2026-12-30T02:00:00.000Z");
    assert_eq!(note.updated_at, "2026-12-30T02:00:00.000Z");

    let row = store
        .outbox_row_for_note(&note.id)
        .expect("outbox query")
        .expect("outbox row");
    let op_uuid = inote_core::uuid::Uuid::parse_str(&row.op_id).expect("op uuid");
    assert_eq!(op_uuid.get_version_num(), 4);
    assert_eq!(row.note_id, note.id);
    assert_eq!(row.base_revision, 0);
    assert_eq!(row.local_seq, 1);
    assert!(!row.snapshot.deleted);
    assert_eq!(row.snapshot.title, "My Title");
    assert_eq!(row.snapshot.body, "hello 世界");
    assert_eq!(row.snapshot.folder, "Work/Ideas");
    assert_eq!(row.snapshot.tags, vec!["rust", "desktop"]);
    assert_eq!(store.outbox_count().expect("count"), 1);

    // local_seq is a global monotonic counter.
    let second = store
        .create_note(&NoteInput::new("Second"), clock.as_ref())
        .expect("create 2");
    assert_eq!(second.local_seq, 2);
    assert_ne!(second.id, note.id);
}

#[test]
fn create_note_validates_limits() {
    let server = FakeServer::new();
    let (mut engine, clock) = seeded(&server);
    let store = engine.store_mut();

    let too_long = "x".repeat(inote_core::TITLE_MAX_CHARS + 1);
    let err = store
        .create_note(&NoteInput::new(too_long), clock.as_ref())
        .expect_err("title too long");
    assert!(err.to_string().contains("title"), "unexpected: {err}");
    let too_big_body = "a".repeat(inote_core::BODY_MAX_BYTES + 1);
    let err = store
        .create_note(&NoteInput::new("ok").body(too_big_body), clock.as_ref())
        .expect_err("body too big");
    assert!(err.to_string().contains("body"), "unexpected: {err}");
    // Nothing was persisted by failed creates.
    assert_eq!(store.total_note_count().expect("count"), 0);
    assert_eq!(store.outbox_count().expect("count"), 0);
}

#[test]
fn pending_edits_merge_into_one_outbox_op() {
    let server = FakeServer::new();
    let (mut engine, clock) = seeded(&server);
    let store = engine.store_mut();

    let note = store
        .create_note(&NoteInput::new("v1"), clock.as_ref())
        .expect("create");
    let first = store
        .outbox_row_for_note(&note.id)
        .expect("q")
        .expect("row");

    clock.advance(chrono::Duration::seconds(5));
    let edited = store
        .update_note(
            &note.id,
            &NoteInput::new("v2").body("body2"),
            clock.as_ref(),
        )
        .expect("edit");
    let second = store
        .outbox_row_for_note(&note.id)
        .expect("q")
        .expect("row");

    assert_eq!(first.op_id, second.op_id, "pending edit keeps op_id");
    assert_eq!(first.base_revision, second.base_revision);
    assert_eq!(first.created_at, second.created_at);
    assert_eq!(second.snapshot.title, "v2");
    assert_eq!(second.snapshot.body, "body2");
    assert_eq!(second.local_seq, edited.local_seq);
    assert_eq!(edited.local_seq, 2);
    assert_eq!(edited.updated_at, "2026-12-30T02:00:05.000Z");
    assert_eq!(store.outbox_count().expect("count"), 1);

    // A third edit keeps merging into the same pending op.
    let edited = store
        .update_note(&note.id, &NoteInput::new("v3"), clock.as_ref())
        .expect("edit 3");
    let third = store
        .outbox_row_for_note(&note.id)
        .expect("q")
        .expect("row");
    assert_eq!(second.op_id, third.op_id);
    assert_eq!(third.snapshot.title, "v3");
    assert_eq!(edited.local_seq, 3);
}

#[test]
fn edit_without_outbox_creates_op_with_current_revision_base() {
    let server = FakeServer::new();
    let remote = server.web_create("Clean", "body");
    let (mut engine, clock) = seeded(&server);
    let store = engine.store_mut();

    let local = store
        .get_note(&remote.id)
        .expect("get")
        .expect("clean note");
    assert_eq!(local.revision, 1);
    assert!(!local.dirty);

    let edited = store
        .update_note(
            &remote.id,
            &NoteInput::new("Edited").body("new"),
            clock.as_ref(),
        )
        .expect("edit");
    assert_eq!(edited.revision, 1);
    assert!(edited.dirty);
    assert_eq!(edited.local_seq, 1);

    let row = store
        .outbox_row_for_note(&remote.id)
        .expect("q")
        .expect("row");
    assert_eq!(row.base_revision, 1);
    assert_eq!(row.op_id.len(), 36);
    assert_eq!(row.snapshot.title, "Edited");
    assert_eq!(row.local_seq, 1);

    // Updating a missing note fails with NotFound.
    let err = store
        .update_note("missing", &NoteInput::new("x"), clock.as_ref())
        .expect_err("missing note");
    assert!(matches!(err, inote_core::Error::NotFound(_)));
}

#[test]
fn inflight_outbox_payload_is_frozen() {
    let server = FakeServer::new();
    let (mut engine, clock) = seeded(&server);
    let store = engine.store_mut();

    let note = store
        .create_note(&NoteInput::new("v1").body("b1"), clock.as_ref())
        .expect("create");
    let sent = store
        .outbox_row_for_note(&note.id)
        .expect("q")
        .expect("row");
    store.mark_inflight(&note.id, &sent.op_id);
    assert!(store.is_inflight(&note.id));

    clock.advance(chrono::Duration::seconds(1));
    let edited = store
        .update_note(&note.id, &NoteInput::new("v2").body("b2"), clock.as_ref())
        .expect("edit during flight");
    assert_eq!(edited.title, "v2");
    assert_eq!(edited.body, "b2");
    assert_eq!(edited.local_seq, 2);
    assert!(edited.dirty);

    // Outbox payload and local_seq stay frozen while in flight.
    let after = store
        .outbox_row_for_note(&note.id)
        .expect("q")
        .expect("row");
    assert_eq!(after.op_id, sent.op_id);
    assert_eq!(after.base_revision, sent.base_revision);
    assert_eq!(after.local_seq, sent.local_seq);
    assert_eq!(after.snapshot.title, "v1");
    assert_eq!(after.snapshot.body, "b1");
    assert_eq!(after.snapshot, sent.snapshot);

    // After the in-flight marker is cleared, the next edit merges into the pending row.
    store.clear_inflight(&note.id);
    let edited = store
        .update_note(&note.id, &NoteInput::new("v3"), clock.as_ref())
        .expect("edit after flight");
    let merged = store
        .outbox_row_for_note(&note.id)
        .expect("q")
        .expect("row");
    assert_eq!(merged.op_id, sent.op_id);
    assert_eq!(merged.snapshot.title, "v3");
    assert_eq!(merged.local_seq, edited.local_seq);
}

#[test]
fn delete_never_synced_note_removes_row_and_outbox() {
    let server = FakeServer::new();
    let (mut engine, clock) = seeded(&server);
    let store = engine.store_mut();

    let note = store
        .create_note(&NoteInput::new("temp"), clock.as_ref())
        .expect("create");
    store.delete_note(&note.id, clock.as_ref()).expect("delete");
    assert!(store.get_note(&note.id).expect("get").is_none());
    assert!(store.outbox_row_for_note(&note.id).expect("q").is_none());
    assert_eq!(store.total_note_count().expect("count"), 0);
    assert_eq!(store.outbox_count().expect("count"), 0);
    // Deleting a vanished row reports NotFound.
    assert!(matches!(
        store.delete_note(&note.id, clock.as_ref()),
        Err(inote_core::Error::NotFound(_))
    ));
}

#[test]
fn delete_never_synced_but_inflight_tombstones_and_waits() {
    let server = FakeServer::new();
    let (mut engine, clock) = seeded(&server);
    let store = engine.store_mut();

    let note = store
        .create_note(&NoteInput::new("inflight create"), clock.as_ref())
        .expect("create");
    let row = store
        .outbox_row_for_note(&note.id)
        .expect("q")
        .expect("row");
    store.mark_inflight(&note.id, &row.op_id);

    store.delete_note(&note.id, clock.as_ref()).expect("delete");
    let local = store.get_note(&note.id).expect("get").expect("row kept");
    assert!(local.deleted);
    assert!(local.dirty);
    assert_eq!(local.revision, 0);
    assert_eq!(local.local_seq, 2);
    assert_eq!(local.title, "");
    // Outbox row stays frozen for the in-flight create.
    let after = store
        .outbox_row_for_note(&note.id)
        .expect("q")
        .expect("row");
    assert_eq!(after.op_id, row.op_id);
    assert!(!after.snapshot.deleted);
    assert_eq!(after.local_seq, 1);
    // Hidden from live lists and search.
    assert_eq!(store.live_note_count().expect("count"), 0);
    assert!(store
        .list_notes(&ListParams::new())
        .expect("list")
        .is_empty());
}

#[test]
fn synced_delete_replaces_pending_edit_op_in_place() {
    let server = FakeServer::new();
    let remote = server.web_create_full("Synced", "body", "f", &["t"]);
    let (mut engine, clock) = seeded(&server);
    let store = engine.store_mut();

    // Pending edit first (base_revision 1, new op_id).
    store
        .update_note(&remote.id, &NoteInput::new("Edit"), clock.as_ref())
        .expect("edit");
    let edit_row = store
        .outbox_row_for_note(&remote.id)
        .expect("q")
        .expect("row");

    // Then a delete: pending row becomes a delete op with the same op_id/base.
    clock.advance(chrono::Duration::seconds(1));
    store
        .delete_note(&remote.id, clock.as_ref())
        .expect("delete");
    let del_row = store
        .outbox_row_for_note(&remote.id)
        .expect("q")
        .expect("row");
    assert_eq!(del_row.op_id, edit_row.op_id);
    assert_eq!(del_row.base_revision, 1);
    assert!(del_row.snapshot.deleted);
    assert_eq!(del_row.snapshot, OutboxSnapshot::tombstone());

    let local = store.get_note(&remote.id).expect("get").expect("row");
    assert!(local.deleted);
    assert!(local.dirty);
    assert_eq!(local.revision, 1);
    assert_eq!(local.title, "");
    assert_eq!(local.body, "");
    assert_eq!(local.folder, "");
    assert!(local.tags.is_empty());
    assert_eq!(local.local_seq, 2);
    assert_eq!(local.updated_at, "2026-12-30T02:00:01.000Z");

    // Idempotent second delete.
    store
        .delete_note(&remote.id, clock.as_ref())
        .expect("delete again");
    assert_eq!(store.outbox_count().expect("count"), 1);

    // Lists, search and facets exclude the tombstone.
    assert_eq!(store.live_note_count().expect("count"), 0);
    assert_eq!(store.total_note_count().expect("count"), 1);
    assert!(store
        .list_notes(&ListParams::new().query("Synced"))
        .expect("list")
        .is_empty());
    let facets = store.facets().expect("facets");
    assert!(facets.folders.is_empty());
    assert!(facets.tags.is_empty());
}

#[test]
fn synced_delete_creates_delete_op_with_revision_base() {
    let server = FakeServer::new();
    let remote = server.web_create("Synced", "body");
    let (mut engine, clock) = seeded(&server);
    let store = engine.store_mut();

    store
        .delete_note(&remote.id, clock.as_ref())
        .expect("delete");
    let row = store
        .outbox_row_for_note(&remote.id)
        .expect("q")
        .expect("row");
    assert!(row.snapshot.deleted);
    assert_eq!(row.base_revision, 1);
    assert_eq!(row.snapshot, OutboxSnapshot::tombstone());
}

#[test]
fn synced_delete_during_inflight_keeps_outbox_frozen() {
    let server = FakeServer::new();
    let remote = server.web_create("Synced", "body");
    let (mut engine, clock) = seeded(&server);
    let store = engine.store_mut();

    store
        .update_note(&remote.id, &NoteInput::new("Edited"), clock.as_ref())
        .expect("edit");
    let sent = store
        .outbox_row_for_note(&remote.id)
        .expect("q")
        .expect("row");
    store.mark_inflight(&remote.id, &sent.op_id);

    clock.advance(chrono::Duration::seconds(1));
    store
        .delete_note(&remote.id, clock.as_ref())
        .expect("delete");
    let local = store.get_note(&remote.id).expect("get").expect("row");
    assert!(local.deleted);
    assert!(local.dirty);
    assert_eq!(local.local_seq, 2);
    let frozen = store
        .outbox_row_for_note(&remote.id)
        .expect("q")
        .expect("row");
    assert_eq!(frozen.op_id, sent.op_id);
    assert!(!frozen.snapshot.deleted);
    assert_eq!(frozen.snapshot.title, "Edited");
    assert_eq!(frozen.local_seq, 1);
}

#[test]
fn list_ordering_filters_and_pagination() {
    let server = FakeServer::new();
    let (mut engine, clock) = seeded(&server);
    let store = engine.store_mut();

    let a = store
        .create_note(
            &NoteInput::new("Alpha").body("first").folder("Work"),
            clock.as_ref(),
        )
        .expect("a");
    clock.advance(chrono::Duration::seconds(1));
    let b = store
        .create_note(
            &NoteInput::new("Beta")
                .body("second")
                .folder("Personal")
                .tags(["x", "y"]),
            clock.as_ref(),
        )
        .expect("b");
    clock.advance(chrono::Duration::seconds(1));
    let c = store
        .create_note(&NoteInput::new("Gamma").body("third"), clock.as_ref())
        .expect("c");

    // Order: updated_at DESC (newest first).
    let all = store.list_notes(&ListParams::new()).expect("list");
    let ids: Vec<&str> = all.iter().map(|n| n.id.as_str()).collect();
    assert_eq!(ids, vec![c.id.as_str(), b.id.as_str(), a.id.as_str()]);

    // Folder filter ("" = uncategorized).
    let work = store
        .list_notes(&ListParams::new().folder("Work"))
        .expect("list");
    assert_eq!(work.len(), 1);
    assert_eq!(work[0].id, a.id);
    let uncategorized = store
        .list_notes(&ListParams::new().folder(""))
        .expect("list");
    assert_eq!(uncategorized.len(), 1);
    assert_eq!(uncategorized[0].id, c.id);

    // Tag filter, normalized input (#x → x).
    let tagged = store
        .list_notes(&ListParams::new().tag("#x"))
        .expect("list");
    assert_eq!(tagged.len(), 1);
    assert_eq!(tagged[0].id, b.id);
    assert!(store
        .list_notes(&ListParams::new().tag("nope"))
        .expect("list")
        .is_empty());

    // Pagination.
    let page1 = store
        .list_notes(&ListParams::new().limit(2).offset(0))
        .expect("page1");
    assert_eq!(page1.len(), 2);
    assert_eq!(page1[0].id, c.id);
    assert_eq!(page1[1].id, b.id);
    let page2 = store
        .list_notes(&ListParams::new().limit(2).offset(2))
        .expect("page2");
    assert_eq!(page2.len(), 1);
    assert_eq!(page2[0].id, a.id);
    let clamped = store
        .list_notes(&ListParams::new().limit(0).offset(0))
        .expect("clamped");
    assert_eq!(clamped.len(), 1, "limit 0 is clamped to 1");

    // Deterministic tie-break on identical updated_at: id ASC.
    clock.advance(chrono::Duration::seconds(10));
    let d = store
        .create_note(&NoteInput::new("Delta"), clock.as_ref())
        .expect("d");
    let e = store
        .create_note(&NoteInput::new("Epsilon"), clock.as_ref())
        .expect("e");
    assert_eq!(d.updated_at, e.updated_at);
    let list = store.list_notes(&ListParams::new().limit(2)).expect("list");
    let mut expected = [d.id.clone(), e.id.clone()];
    expected.sort();
    assert_eq!(list[0].id, expected[0]);
    assert_eq!(list[1].id, expected[1]);
}

#[test]
fn search_literal_substring_short_and_long_queries() {
    let server = FakeServer::new();
    let (mut engine, clock) = seeded(&server);
    let store = engine.store_mut();

    let n1 = store
        .create_note(
            &NoteInput::new("Rust sync notes").body("增量同步客户端，支持离线编辑。100% done"),
            clock.as_ref(),
        )
        .expect("n1");
    clock.advance(chrono::Duration::seconds(1));
    let n2 = store
        .create_note(
            &NoteInput::new("中文标题测试").body("正文包含 keyword 和 同步"),
            clock.as_ref(),
        )
        .expect("n2");
    clock.advance(chrono::Duration::seconds(1));
    let n3 = store
        .create_note(
            &NoteInput::new("Other").body("nothing relevant"),
            clock.as_ref(),
        )
        .expect("n3");

    let hits = |store: &LocalStore, q: &str| -> Vec<String> {
        store
            .list_notes(&ListParams::new().query(q))
            .expect("search")
            .into_iter()
            .map(|n| n.id)
            .collect()
    };

    // ≥ 3 chars (FTS trigram when available; LIKE otherwise).
    assert_eq!(hits(store, "sync"), vec![n1.id.clone()]);
    assert_eq!(
        hits(store, "SYNC"),
        vec![n1.id.clone()],
        "trigram/LIKE are ASCII case-insensitive"
    );
    assert_eq!(hits(store, "增量同步"), vec![n1.id.clone()]);
    assert_eq!(hits(store, "keyword"), vec![n2.id.clone()]);
    assert_eq!(hits(store, "missingterm"), Vec::<String>::new());

    // < 3 chars → LIKE fallback.
    assert_eq!(hits(store, "ru"), vec![n1.id.clone()]);
    assert_eq!(hits(store, "中"), vec![n2.id.clone()]);
    assert_eq!(hits(store, "zz"), Vec::<String>::new());

    // LIKE wildcards are literal (not wildcards).
    assert_eq!(hits(store, "100%"), vec![n1.id.clone()]);
    assert_eq!(hits(store, "%%"), Vec::<String>::new());
    assert_eq!(hits(store, "_"), Vec::<String>::new());

    // FTS syntax characters are literal inside the phrase.
    assert_eq!(hits(store, "sync OR"), Vec::<String>::new());
    assert_eq!(hits(store, "a\"b"), Vec::<String>::new());
    // "NOT" is literal text, not an FTS operator: it matches substring
    // "notes" (newest n3 has "nothing", older n1 has "notes").
    assert_eq!(hits(store, "NOT"), vec![n3.id.clone(), n1.id.clone()]);

    // Whitespace-only query behaves like no query.
    assert_eq!(
        store
            .list_notes(&ListParams::new().query("   "))
            .expect("list")
            .len(),
        3
    );

    // Query combined with folder filter still excludes other notes.
    assert!(store
        .list_notes(&ListParams::new().query("sync").folder("NoSuch"))
        .expect("list")
        .is_empty());

    // Deleted notes are excluded from search (both FTS and LIKE paths).
    store.delete_note(&n1.id, clock.as_ref()).expect("delete");
    assert_eq!(hits(store, "sync"), Vec::<String>::new());
    assert_eq!(hits(store, "增量同步"), Vec::<String>::new());
}

#[test]
fn search_index_tracks_insert_update_delete_and_unicode() {
    let server = FakeServer::new();
    let (mut engine, clock) = seeded(&server);
    let store = engine.store_mut();

    let note = store
        .create_note(
            &NoteInput::new("Mixed Case Title").body("Ünïcode ÄÖÜ 中文内容 with substring"),
            clock.as_ref(),
        )
        .expect("note");
    for q in ["substring", "Ünïcode", "中文内", "case title", "Ünï"] {
        let results = store.list_notes(&ListParams::new().query(q)).expect("q");
        assert_eq!(results.len(), 1, "query {q} should match");
        assert_eq!(results[0].id, note.id);
    }
    // Body updates are reflected in the index.
    store
        .update_note(
            &note.id,
            &NoteInput::new("Mixed Case Title").body("totally different content"),
            clock.as_ref(),
        )
        .expect("update");
    assert!(store
        .list_notes(&ListParams::new().query("substring"))
        .expect("q")
        .is_empty());
    assert_eq!(
        store
            .list_notes(&ListParams::new().query("different"))
            .expect("q")
            .len(),
        1
    );
    // Deleting removes it from the index.
    store.delete_note(&note.id, clock.as_ref()).expect("delete");
    assert!(store
        .list_notes(&ListParams::new().query("different"))
        .expect("q")
        .is_empty());
}

#[test]
fn facets_count_live_notes_only() {
    let server = FakeServer::new();
    let (mut engine, clock) = seeded(&server);
    let store = engine.store_mut();

    let n1 = store
        .create_note(
            &NoteInput::new("1")
                .folder("Work/Sub")
                .tags(["rust", "sync"]),
            clock.as_ref(),
        )
        .expect("n1");
    store
        .create_note(
            &NoteInput::new("2").folder("Work").tags(["rust"]),
            clock.as_ref(),
        )
        .expect("n2");
    store
        .create_note(
            &NoteInput::new("3").folder("").tags(["中文"]),
            clock.as_ref(),
        )
        .expect("n3");
    let n4 = store
        .create_note(
            &NoteInput::new("4").folder("Work/Sub").tags(["rust"]),
            clock.as_ref(),
        )
        .expect("n4");
    store.delete_note(&n1.id, clock.as_ref()).expect("delete");
    store.delete_note(&n4.id, clock.as_ref()).expect("delete");

    let facets = store.facets().expect("facets");
    assert_eq!(
        facets.folders,
        vec![Facet {
            name: "Work".into(),
            count: 1
        }]
    );
    assert_eq!(
        facets.tags,
        vec![
            Facet {
                name: "rust".into(),
                count: 1
            },
            Facet {
                name: "中文".into(),
                count: 1
            },
        ]
    );
    // Empty folder names are excluded from folder facets.
    assert!(!facets.folders.iter().any(|f| f.name.is_empty()));
}

#[test]
fn meta_state_and_sync_status() {
    let store = LocalStore::open_in_memory().expect("store");
    assert_eq!(store.cursor().expect("cursor"), None);
    assert!(!store.needs_bootstrap_flag().expect("flag"));
    assert!(store.requires_bootstrap().expect("requires"));
    assert_eq!(
        store.device_id().expect("device"),
        store.device_id().expect("device")
    );
    assert_eq!(store.device_id().expect("device").len(), 36);

    store.set_cursor(42).expect("cursor");
    assert_eq!(store.cursor().expect("cursor"), Some(42));
    assert!(!store.requires_bootstrap().expect("requires"));
    store.set_needs_bootstrap(true).expect("flag");
    assert!(store.requires_bootstrap().expect("requires"));
    store
        .set_last_sync_at("2026-12-30T04:00:00.000Z")
        .expect("ts");

    let mut store = store;
    let clock = manual_clock();
    store
        .create_note(&NoteInput::new("a"), &clock as &dyn Clock)
        .expect("note");
    let status = store.sync_status().expect("status");
    assert_eq!(status.cursor, Some(42));
    assert!(status.needs_bootstrap);
    assert_eq!(status.pending_outbox, 1);
    assert_eq!(status.live_notes, 1);
    assert_eq!(status.total_notes, 1);
    assert_eq!(
        status.last_sync_at.as_deref(),
        Some("2026-12-30T04:00:00.000Z")
    );
    assert_eq!(status.fts_enabled, store.fts_enabled());
}

#[test]
fn file_store_persists_across_reopen() {
    let dir = tempfile::tempdir().expect("tempdir");
    let path = dir.path().join("nested").join("inote.db");
    let (id, op_id) = {
        let mut store = LocalStore::open(&path).expect("open");
        let clock = manual_clock();
        let note = store
            .create_note(&NoteInput::new("Persist"), &clock as &dyn Clock)
            .expect("create");
        store.set_cursor(7).expect("cursor");
        store
            .set_last_sync_at("2026-12-30T00:00:00.000Z")
            .expect("ts");
        let row = store
            .outbox_row_for_note(&note.id)
            .expect("q")
            .expect("row");
        (note.id, row.op_id)
    };
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let mode = std::fs::metadata(&path).expect("meta").permissions().mode() & 0o777;
        assert_eq!(mode, 0o600);
        let dir_mode = std::fs::metadata(path.parent().expect("parent"))
            .expect("meta")
            .permissions()
            .mode()
            & 0o777;
        assert_eq!(dir_mode, 0o700);
    }
    let store = LocalStore::open(&path).expect("reopen");
    assert_eq!(store.cursor().expect("cursor"), Some(7));
    let note = store.get_note(&id).expect("get").expect("note persisted");
    assert_eq!(note.title, "Persist");
    assert!(note.dirty);
    let row = store.outbox_row_for_note(&id).expect("q").expect("row");
    assert_eq!(row.op_id, op_id);
    // In-flight markers are memory-only: after reopen everything is pending.
    assert!(!store.is_inflight(&id));

    let reopened = LocalStore::open(&path).expect("reopen2");
    assert_eq!(reopened.live_note_count().expect("count"), 1);
}

#[test]
fn bundled_sqlite_fts_trigram_availability() {
    let store = LocalStore::open_in_memory().expect("store");
    // The store transparently falls back to LIKE when FTS5 trigram is
    // unavailable. Printed so the verified value is visible in test output.
    println!("FTS5 trigram search enabled: {}", store.fts_enabled());
    assert!(
        store.fts_enabled(),
        "expected bundled SQLite to ship the FTS5 trigram tokenizer"
    );
}

#[test]
fn list_params_builder() {
    let params = ListParams::new()
        .query("q")
        .folder("f")
        .tag("t")
        .limit(10)
        .offset(5);
    assert_eq!(params.query.as_deref(), Some("q"));
    assert_eq!(params.folder.as_deref(), Some("f"));
    assert_eq!(params.tag.as_deref(), Some("t"));
    assert_eq!(params.limit, Some(10));
    assert_eq!(params.offset, Some(5));
}

#[test]
fn outbox_rows_are_ordered_by_created_at_then_note_id() {
    let server = FakeServer::new();
    let (mut engine, clock) = seeded(&server);
    let store = engine.store_mut();

    let a = store
        .create_note(&NoteInput::new("a"), clock.as_ref())
        .expect("a");
    // Two notes created at the same timestamp tie-break by note_id.
    let b = store
        .create_note(&NoteInput::new("b"), clock.as_ref())
        .expect("b");
    clock.advance(chrono::Duration::seconds(5));
    let c = store
        .create_note(&NoteInput::new("c"), clock.as_ref())
        .expect("c");

    let rows = store.outbox_rows(10).expect("rows");
    assert_eq!(rows.len(), 3);
    let mut first_two = [a.id.clone(), b.id.clone()];
    first_two.sort();
    assert_eq!(rows[0].note_id, first_two[0]);
    assert_eq!(rows[1].note_id, first_two[1]);
    assert_eq!(rows[2].note_id, c.id);

    let limited = store.outbox_rows(1).expect("rows");
    assert_eq!(limited.len(), 1);
    assert_eq!(limited[0].note_id, first_two[0]);
}

#[test]
fn outbox_snapshot_constructors() {
    let snapshot = OutboxSnapshot::live(&inote_core::NoteFields {
        title: "t".into(),
        body: "b".into(),
        folder: "f".into(),
        tags: vec!["a".into()],
    });
    assert!(!snapshot.deleted);
    assert_eq!(snapshot.title, "t");
    assert_eq!(snapshot.folder, "f");
    assert_eq!(snapshot.tags, vec!["a"]);
    let tomb = OutboxSnapshot::tombstone();
    assert!(tomb.deleted);
    assert_eq!(tomb.title, "");
    assert_eq!(tomb.body, "");
    assert_eq!(tomb.folder, "");
    assert!(tomb.tags.is_empty());
    assert_eq!(tomb.fields(), inote_core::NoteFields::default());
}
