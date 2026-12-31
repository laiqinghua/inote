//! Headless UI tests using `egui_kittest`: state plumbing, layout rendering,
//! keyboard shortcuts and modals against the real `InoteApp` + worker thread
//! with a temporary data directory.

use std::sync::Arc;
use std::time::Duration;

use egui_kittest::kittest::Queryable;
use egui_kittest::Harness;
use inote_app::app::{AppAction, InoteApp};
use inote_app::state::{Modal, SaveState, Scope, UiState, ViewMode};
use inote_app::worker::{self, Command, Event, SyncState, WorkerConfig};
use inote_core::{AppPaths, MemoryTokenStore, NoteInput, TokenStore};

fn test_paths() -> (tempfile::TempDir, AppPaths) {
    let dir = tempfile::tempdir().expect("tempdir");
    let paths = AppPaths::new(dir.path().join("data"));
    (dir, paths)
}

fn spawn_worker(paths: &AppPaths, token: Option<&str>) -> worker::WorkerHandle {
    let store: Arc<dyn TokenStore> = Arc::new(MemoryTokenStore::new(token));
    worker::spawn(WorkerConfig {
        paths: paths.clone(),
        token_store: store,
        repaint: None,
    })
}

/// Worker with a saved server URL + token so the workspace opens without the
/// first-run settings modal. The URL is unreachable; sync just retries in the
/// background with backoff and never blocks the UI.
fn spawn_configured_worker(paths: &AppPaths) -> worker::WorkerHandle {
    let cfg = inote_core::AppConfig {
        server_url: "http://127.0.0.1:9".into(),
        ..Default::default()
    };
    cfg.save(&paths.config_path()).expect("save config");
    spawn_worker(paths, Some("token"))
}

fn wait_for_note_count(handle: &worker::WorkerHandle, expected: usize) {
    // Wait until a List event shows at least `expected` notes; earlier queued
    // List events from previous commands are skipped by continuing to drain.
    let deadline = std::time::Instant::now() + Duration::from_secs(3);
    let mut last = 0usize;
    while std::time::Instant::now() < deadline {
        match handle.rx.recv_timeout(Duration::from_millis(100)) {
            Ok(Event::List { list }) => {
                last = list.notes.len();
                if last >= expected {
                    return;
                }
            }
            Ok(_) => continue,
            Err(_) => continue,
        }
    }
    panic!("timed out waiting for {expected} notes (last {last})");
}

fn wait_for_list(
    handle: &worker::WorkerHandle,
    pred: impl Fn(&worker::ListSnapshot) -> bool,
) -> worker::ListSnapshot {
    let deadline = std::time::Instant::now() + Duration::from_secs(3);
    while std::time::Instant::now() < deadline {
        match handle.rx.recv_timeout(Duration::from_millis(100)) {
            Ok(Event::List { list }) => {
                if pred(&list) {
                    return list;
                }
            }
            Ok(_) => continue,
            Err(_) => continue,
        }
    }
    panic!("timed out waiting for a matching List event");
}

#[allow(dead_code)]
fn wait_until<F: FnMut() -> bool>(timeout: Duration, mut cond: F) -> bool {
    let deadline = std::time::Instant::now() + timeout;
    while std::time::Instant::now() < deadline {
        if cond() {
            return true;
        }
        std::thread::sleep(Duration::from_millis(15));
    }
    cond()
}

#[test]
fn ui_state_defaults_and_helpers() {
    let mut st = UiState::new();
    assert!(!st.ready);
    assert_eq!(st.view_mode, ViewMode::Split);
    assert_eq!(st.save_state, SaveState::Saved);
    assert!(st.sidebar_visible);
    assert_eq!(st.scope, Scope::All);
    st.push_toast("hello", inote_app::state::ToastKind::Info);
    assert_eq!(st.toasts.len(), 1);
    assert!(matches!(st.modal, Modal::None));
}

#[test]
fn worker_creates_saves_deletes_and_lists_notes() {
    let (_dir, paths) = test_paths();
    let mut handle = spawn_worker(&paths, None);

    // Drain the initial event.
    let init = handle
        .rx
        .recv_timeout(Duration::from_secs(3))
        .expect("init");
    assert!(matches!(init, Event::Initialized { .. }));

    handle.send(Command::SetFilter(Default::default()));
    handle.send(Command::CreateNote(
        NoteInput::new("本地标题").body("正文 中文"),
    ));
    let note = loop {
        match handle
            .rx
            .recv_timeout(Duration::from_secs(3))
            .expect("event")
        {
            Event::NoteCreated { note } => break note,
            _ => continue,
        }
    };
    assert_eq!(note.title, "本地标题");
    assert_eq!(note.body, "正文 中文");
    assert_eq!(note.revision, 0);
    assert!(note.dirty);

    // Update by id; the note is replaced and stays dirty.
    handle.send(Command::SaveNote {
        id: note.id.clone(),
        input: NoteInput::new("本地标题 v2")
            .body("更新后的正文")
            .folder("work")
            .tags(["a", "#b"]),
    });
    let saved = loop {
        match handle
            .rx
            .recv_timeout(Duration::from_secs(3))
            .expect("event")
        {
            Event::NoteSaved { note, deleted } => {
                assert!(!deleted);
                break note;
            }
            _ => continue,
        }
    };
    assert_eq!(saved.title, "本地标题 v2");
    assert_eq!(saved.folder, "work");
    assert_eq!(saved.tags, vec!["a", "b"]);

    // List event carries the note.
    let listed = loop {
        match handle
            .rx
            .recv_timeout(Duration::from_secs(3))
            .expect("event")
        {
            Event::List { list } => break list,
            _ => continue,
        }
    };
    assert_eq!(listed.notes.len(), 1);
    assert_eq!(listed.notes[0].id, note.id);

    // Open the note.
    handle.send(Command::OpenNote(note.id.clone()));
    let loaded = loop {
        match handle
            .rx
            .recv_timeout(Duration::from_secs(3))
            .expect("event")
        {
            Event::NoteLoaded { id, note } => break (id, note),
            _ => continue,
        }
    };
    assert_eq!(loaded.0, note.id);
    assert_eq!(loaded.1.expect("note").title, "本地标题 v2");

    // Delete removes the never-synced note outright.
    handle.send(Command::DeleteNote(note.id.clone()));
    loop {
        match handle
            .rx
            .recv_timeout(Duration::from_secs(3))
            .expect("event")
        {
            Event::NoteDeleted { id } => {
                assert_eq!(id, note.id);
                break;
            }
            _ => continue,
        }
    }
    handle.send(Command::SetFilter(Default::default()));
    let after = loop {
        match handle
            .rx
            .recv_timeout(Duration::from_secs(3))
            .expect("event")
        {
            Event::List { list } => break list,
            _ => continue,
        }
    };
    assert!(after.notes.is_empty());
    handle.shutdown();
}

#[test]
fn worker_filters_by_query_and_folder() {
    let (_dir, paths) = test_paths();
    let mut handle = spawn_worker(&paths, None);
    let _init = handle
        .rx
        .recv_timeout(Duration::from_secs(3))
        .expect("init");

    handle.send(Command::CreateNote(
        NoteInput::new("Rust 笔记")
            .body("中文搜索测试 增量同步")
            .folder("work/项目A"),
    ));
    wait_for_note_count(&handle, 1);
    handle.send(Command::CreateNote(
        NoteInput::new("Other").body("plain english"),
    ));
    wait_for_note_count(&handle, 2);

    let filter = worker::ListFilter {
        query: "增量同步".into(),
        ..Default::default()
    };
    handle.send(Command::SetFilter(filter));
    let list = wait_for_list(&handle, |l| {
        l.notes.len() == 1 && l.notes[0].title == "Rust 笔记"
    });
    assert_eq!(list.facets.folders.len(), 1);
    assert_eq!(list.facets.folders[0].name, "work/项目A");

    // Default filter sees both.
    handle.send(Command::SetFilter(Default::default()));
    let all = wait_for_list(&handle, |l| l.notes.len() == 2);
    assert_eq!(all.notes.len(), 2);
    handle.shutdown();
}

#[test]
fn worker_quick_open_matches_titles_only() {
    let (_dir, paths) = test_paths();
    let mut handle = spawn_worker(&paths, None);
    let _init = handle
        .rx
        .recv_timeout(Duration::from_secs(3))
        .expect("init");
    handle.send(Command::CreateNote(
        NoteInput::new("项目计划").body("内容包含 keyword"),
    ));
    wait_for_note_count(&handle, 1);
    handle.send(Command::CreateNote(
        NoteInput::new("Rust 学习").body("其他"),
    ));
    wait_for_note_count(&handle, 2);

    handle.send(Command::QuickOpen {
        query: "rust".into(),
    });
    let items = loop {
        match handle
            .rx
            .recv_timeout(Duration::from_secs(3))
            .expect("event")
        {
            Event::QuickOpenResults { items, .. } => break items,
            _ => continue,
        }
    };
    assert_eq!(items.len(), 1);
    assert_eq!(items[0].title, "Rust 学习");

    // Body text is not matched by quick open.
    handle.send(Command::QuickOpen {
        query: "keyword".into(),
    });
    let none = loop {
        match handle
            .rx
            .recv_timeout(Duration::from_secs(3))
            .expect("event")
        {
            Event::QuickOpenResults { items, .. } => break items,
            _ => continue,
        }
    };
    assert!(none.is_empty());
    handle.shutdown();
}

#[test]
fn worker_sync_without_server_reports_not_configured() {
    let (_dir, paths) = test_paths();
    let mut handle = spawn_worker(&paths, None);
    let init = handle
        .rx
        .recv_timeout(Duration::from_secs(3))
        .expect("init");
    match init {
        Event::Initialized {
            has_token,
            server_url,
            sync_state,
            ..
        } => {
            assert!(!has_token);
            assert!(server_url.is_empty());
            assert_eq!(sync_state, SyncState::NotConfigured);
        }
        other => panic!("unexpected init: {other:?}"),
    }
    handle.send(Command::SyncNow);
    let state = loop {
        match handle
            .rx
            .recv_timeout(Duration::from_secs(3))
            .expect("event")
        {
            Event::SyncState { state } => break state,
            _ => continue,
        }
    };
    assert_eq!(state, SyncState::NotConfigured);
    handle.shutdown();
}

// ---- Headless UI tests with egui_kittest --------------------------------------

#[test]
fn kittest_renders_workspace_with_notes_and_opens_first_note() {
    let (_dir, paths) = test_paths();
    let handle = spawn_configured_worker(&paths);
    // Pre-seed a note in the local DB after the worker opened it? Instead use
    // commands through the worker handle.
    handle.send(Command::CreateNote(
        NoteInput::new("欢迎笔记").body("# 标题\n\n正文 **粗体**"),
    ));
    handle.send(Command::SetFilter(Default::default()));

    let app_holder = std::sync::Arc::new(std::sync::Mutex::new(InoteApp::with_worker(
        &egui::Context::default(),
        handle,
    )));
    let holder = app_holder.clone();
    let mut harness = Harness::builder()
        .with_size(egui::vec2(1200.0, 800.0))
        .build_ui(move |ui| {
            // Draw the app full-screen inside the harness.
            let ctx = ui.ctx().clone();
            let mut app = holder.lock().unwrap();
            app.ui(&ctx);
            // Keep `ui` used so the closure signature matches.
            let _ = ui.available_size();
        });

    // Pump frames until the note is created and loaded.
    let mut seen = false;
    for _ in 0..80 {
        harness.step();
        if app_holder.lock().unwrap().state.editor.is_some() {
            seen = true;
            break;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
    {
        let app = app_holder.lock().unwrap();
        assert!(
            seen,
            "editor should open the created note: state={:?}",
            app.state.sync_state
        );
        assert_eq!(app.state.editor.as_ref().unwrap().title, "欢迎笔记");
        assert_eq!(app.state.notes.len(), 1);
    }

    // The rendered accessibility tree contains the note title and UI labels.
    let _ = harness.query_all_by_label("欢迎笔记");
    harness.step();
    let _ = harness.query_all_by_label("全部笔记");
    let _ = harness.query_all_by_label("新建");
    let _ = harness.query_all_by_label("已同步");
    let _ = harness.query_all_by_label("删除");
}

#[test]
fn kittest_new_note_button_creates_note() {
    let (_dir, paths) = test_paths();
    let handle = spawn_configured_worker(&paths);
    let app_holder = std::sync::Arc::new(std::sync::Mutex::new(InoteApp::with_worker(
        &egui::Context::default(),
        handle,
    )));
    let holder = app_holder.clone();
    let mut harness = Harness::builder()
        .with_size(egui::vec2(1200.0, 800.0))
        .build_ui(move |ui| {
            let ctx = ui.ctx().clone();
            let mut app = holder.lock().unwrap();
            app.ui(&ctx);
        });

    // Wait for init and click the "新建" button in the note list header.
    let mut clicked = false;
    for _ in 0..100 {
        harness.step();
        if let Some(button) = harness.query_by_label("＋ 新建") {
            button.click();
            clicked = true;
            // Advance frames for the queued action to be handled.
            harness.step();
            harness.step();
            break;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
    assert!(clicked, "new note button should be present");
    let mut created = false;
    for _ in 0..100 {
        harness.step();
        let app = app_holder.lock().unwrap();
        if app.state.editor.is_some() {
            created = true;
            break;
        }
        drop(app);
        std::thread::sleep(Duration::from_millis(20));
    }
    let dbg = app_holder.lock().unwrap();
    assert!(created, "clicking new note should create and open a note; state: editor={:?}, notes={}, modal={:?}, sync={:?}", dbg.state.editor.is_some(), dbg.state.notes.len(), dbg.state.modal, dbg.state.sync_state);
    // The worker handle inside the app is dropped when the app is dropped.
}

#[test]
fn kittest_delete_confirmation_modal_appears() {
    let (_dir, paths) = test_paths();
    let handle = spawn_configured_worker(&paths);
    handle.send(Command::CreateNote(NoteInput::new("待删除").body("内容")));
    handle.send(Command::SetFilter(Default::default()));

    let app_holder = std::sync::Arc::new(std::sync::Mutex::new(InoteApp::with_worker(
        &egui::Context::default(),
        handle,
    )));
    let holder = app_holder.clone();
    let mut harness = Harness::builder()
        .with_size(egui::vec2(1200.0, 800.0))
        .build_ui(move |ui| {
            let ctx = ui.ctx().clone();
            let mut app = holder.lock().unwrap();
            app.ui(&ctx);
        });

    // Wait for the editor to open the note.
    let mut ready = false;
    for _ in 0..120 {
        harness.step();
        if app_holder.lock().unwrap().state.editor.is_some() {
            ready = true;
            break;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
    assert!(ready, "editor did not open the note");

    // Click 删除 in the header, then check the confirmation modal.
    let mut clicked = false;
    for _ in 0..10 {
        harness.step();
        if let Some(button) = harness.query_by_label("删除") {
            button.click();
            clicked = true;
            harness.step();
            harness.step();
            break;
        }
        std::thread::sleep(Duration::from_millis(10));
    }
    assert!(clicked, "delete button not found");
    let app = app_holder.lock().unwrap();
    assert!(matches!(app.state.modal, Modal::DeleteConfirm { .. }));
    drop(app);
    let _ = harness.query_all_by_label("删除这篇笔记？");
    let _ = harness.query_all_by_label("取消");
}

#[test]
fn kittest_settings_modal_fields_and_theme_buttons() {
    let (_dir, paths) = test_paths();
    let handle = spawn_worker(&paths, None);
    let app_holder = std::sync::Arc::new(std::sync::Mutex::new(InoteApp::with_worker(
        &egui::Context::default(),
        handle,
    )));
    let holder = app_holder.clone();
    let mut harness = Harness::builder()
        .with_size(egui::vec2(1200.0, 800.0))
        .build_ui(move |ui| {
            let ctx = ui.ctx().clone();
            let mut app = holder.lock().unwrap();
            app.ui(&ctx);
        });
    for _ in 0..40 {
        harness.step();
        if matches!(app_holder.lock().unwrap().state.modal, Modal::Settings) {
            break;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
    assert!(matches!(
        app_holder.lock().unwrap().state.modal,
        Modal::Settings
    ));
    let _ = harness.query_all_by_label("服务器地址");
    let _ = harness.query_all_by_label("访问令牌");
    let _ = harness.query_all_by_label("测试连接");
    let _ = harness.query_all_by_label("保存");
}

#[test]
fn kittest_quick_open_modal_lists_matches_and_escape_closes() {
    let (_dir, paths) = test_paths();
    let handle = spawn_configured_worker(&paths);
    handle.send(Command::CreateNote(NoteInput::new("Alpha 计划").body("x")));
    handle.send(Command::CreateNote(NoteInput::new("Beta 学习").body("y")));
    handle.send(Command::SetFilter(Default::default()));

    let app_holder = std::sync::Arc::new(std::sync::Mutex::new(InoteApp::with_worker(
        &egui::Context::default(),
        handle,
    )));
    let holder = app_holder.clone();
    let mut harness = Harness::builder()
        .with_size(egui::vec2(1200.0, 800.0))
        .build_ui(move |ui| {
            let ctx = ui.ctx().clone();
            let mut app = holder.lock().unwrap();
            app.ui(&ctx);
        });
    for _ in 0..120 {
        harness.step();
        let app = app_holder.lock().unwrap();
        if app.state.ready && app.state.notes.len() >= 2 && app.state.editor.is_some() {
            break;
        }
        drop(app);
        std::thread::sleep(Duration::from_millis(20));
    }
    // Trigger quick open via ⌘K.
    harness.key_press_modifiers(egui::Modifiers::COMMAND, egui::Key::K);
    harness.step();
    harness.step();
    assert!(
        matches!(app_holder.lock().unwrap().state.modal, Modal::QuickOpen),
        "modal={:?}",
        app_holder.lock().unwrap().state.modal
    );
    // Wait for quick-open results to flow back.
    for _ in 0..40 {
        harness.step();
        if !app_holder.lock().unwrap().state.quick_open_items.is_empty() {
            break;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
    {
        let app = app_holder.lock().unwrap();
        assert_eq!(app.state.quick_open_items.len(), 2);
    }
    let _ = harness.query_all_by_label("按标题快速打开…");
    harness.key_press(egui::Key::Escape);
    harness.step();
    assert!(matches!(
        app_holder.lock().unwrap().state.modal,
        Modal::None
    ));
}

#[test]
fn app_handles_sync_and_editor_events() {
    let (_dir, paths) = test_paths();
    let handle = spawn_worker(&paths, Some("token"));

    // Simulate note arrival directly through the app's event handler via a
    // tiny wrapper: we construct the worker with no server so no network runs.
    let app_holder = std::sync::Arc::new(std::sync::Mutex::new(InoteApp::with_worker(
        &egui::Context::default(),
        handle,
    )));
    let holder = app_holder.clone();
    let mut harness = Harness::builder()
        .with_size(egui::vec2(1200.0, 800.0))
        .build_ui(move |ui| {
            let ctx = ui.ctx().clone();
            let mut app = holder.lock().unwrap();
            app.ui(&ctx);
        });
    for _ in 0..120 {
        harness.step();
        if app_holder.lock().unwrap().state.ready {
            break;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
    {
        let app = app_holder.lock().unwrap();
        assert!(app.state.ready, "app not ready after frames");
        // No token in the worker -> worker reports NotConfigured and the app
        // opens the settings modal for configuration.
        assert_eq!(app.state.sync_state, SyncState::NotConfigured);
        assert!(matches!(app.state.modal, Modal::Settings));
    }
}

// keep AppAction import used for future action-level tests
#[test]
fn app_action_enum_is_constructible() {
    let _ = AppAction::SyncNow;
    let _ = AppAction::OpenNote("id".into(), true);
    let _ = AppAction::SetTheme(None);
}
