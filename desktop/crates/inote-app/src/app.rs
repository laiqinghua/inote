//! Top-level application state and the egui `App` implementation.
//!
//! The UI thread only draws state and turns user gestures into [`AppAction`]s
//! (forwarded as worker commands) or local edits (buffered and saved after a
//! 500 ms debounce). All SQLite and network work happens in [`crate::worker`].

use std::time::{Duration, Instant};

use egui::{Key, Modifiers, RichText};

use crate::state::{
    EditorBuffer, Modal, SaveState, Scope, SettingsFocus, ToastKind, UiState, ViewMode,
};
use crate::ui::editor::HighlightCache;
use crate::ui::fonts::{install_builtin_fonts, install_fonts};
use crate::ui::preview::parse_markdown;
use crate::ui::theme::{install_style, ui_font, Palette};
use crate::ui::{editor_pane, modals, note_list, sidebar, widgets};
use crate::worker::{self, Command, Event, SyncState, WorkerConfig, WorkerHandle};

/// Delay after the last keystroke before a draft is written to SQLite.
pub const SAVE_DEBOUNCE: Duration = Duration::from_millis(500);
/// Delay before parsing Markdown for the live preview.
pub const PREVIEW_DEBOUNCE: Duration = Duration::from_millis(180);

pub enum AppAction {
    SyncNow,
    NewNote,
    OpenNote(String, bool /* focus editor */),
    RequestDelete,
    ConfirmDelete(String),
    SelectScope(Scope),
    SearchChanged(String),
    LoadMore,
    OpenSettings,
    CycleTheme,
    SetTheme(Option<String>),
    TestConnection {
        server_url: String,
        token: Option<String>,
    },
    SaveSettings {
        server_url: String,
        token: Option<String>,
        sync_interval_sec: u64,
    },
}

pub struct InoteApp {
    pub state: UiState,
    worker: WorkerHandle,
    highlight: HighlightCache,
    last_preview_render: Option<Instant>,
    quitting: bool,
    pending_new_note: bool,
    fonts_report: crate::ui::fonts::FontReport,
    quick_query_sent: String,
    auto_open_first: bool,
    fonts_ready: bool,
}

impl InoteApp {
    pub fn new(
        cc: &eframe::CreationContext<'_>,
        paths: inote_core::AppPaths,
        token_store: std::sync::Arc<dyn inote_core::TokenStore>,
    ) -> Self {
        let ctx = &cc.egui_ctx;
        let fonts_report = install_fonts(ctx);
        if !fonts_report.cjk_ok {
            log::warn!("no CJK font found in system fonts; Chinese text may render as boxes");
        } else {
            log::info!(
                "fonts: ui={:?} reading={:?} mono={:?} latin={:?}",
                fonts_report.ui,
                fonts_report.reading,
                fonts_report.mono,
                fonts_report.latin
            );
        }
        install_style(ctx);

        let worker_handle = worker::spawn(WorkerConfig {
            paths,
            token_store,
            repaint: Some(ctx.clone()),
        });

        InoteApp {
            state: UiState::new(),
            worker: worker_handle,
            highlight: HighlightCache::default(),
            last_preview_render: None,
            quitting: false,
            pending_new_note: false,
            fonts_report,
            quick_query_sent: String::new(),
            auto_open_first: false,
            fonts_ready: true,
        }
    }

    /// Build an app with a custom worker for headless UI tests.
    #[allow(dead_code)]
    pub fn with_worker(_ctx: &egui::Context, worker: WorkerHandle) -> Self {
        InoteApp {
            state: UiState::new(),
            worker,
            highlight: HighlightCache::default(),
            last_preview_render: None,
            quitting: false,
            pending_new_note: false,
            fonts_report: Default::default(),
            quick_query_sent: String::new(),
            auto_open_first: false,
            fonts_ready: false,
        }
    }

    pub fn fonts_report(&self) -> &crate::ui::fonts::FontReport {
        &self.fonts_report
    }

    fn send(&self, cmd: Command) {
        self.worker.send(cmd);
    }

    fn drain_events(&mut self) {
        while let Ok(event) = self.worker.rx.try_recv() {
            self.handle_event(event);
        }
    }

    fn handle_event(&mut self, event: Event) {
        match event {
            Event::Initialized {
                config,
                server_url,
                has_token,
                token_from_env,
                list,
                sync_state,
            } => {
                self.state.config = config;
                self.state.config.server_url = server_url;
                self.state.has_token = has_token;
                self.state.token_from_env = token_from_env;
                self.state.sync_state = sync_state;
                self.state.apply_list(list);
                self.state.ready = true;
                apply_theme_preference(&self.state);
                let configured = self.state.has_token && !self.state.config.server_url.is_empty();
                if !configured {
                    self.open_settings_modal();
                }
                // Start on the newest note if one exists; otherwise wait for
                // the first sync's list before choosing one.
                if let Some(first) = self.state.notes.first() {
                    let id = first.id.clone();
                    self.send(Command::OpenNote(id));
                } else {
                    self.auto_open_first = true;
                }
                if configured {
                    self.send(Command::SyncNow);
                }
            }
            Event::List { list } => {
                self.state.apply_list(list);
                if self.auto_open_first
                    && self.state.editor.is_none()
                    && self.state.notes.iter().all(|n| !n.id.is_empty())
                {
                    if let Some(first) = self.state.notes.first() {
                        self.auto_open_first = false;
                        let id = first.id.clone();
                        self.send(Command::OpenNote(id));
                    }
                }
            }
            Event::SyncState { state } => {
                self.state.sync_state = state;
            }
            Event::SyncDone {
                notices,
                complete,
                error,
            } => {
                self.state.apply_notices(notices);
                if let Some(err) = error {
                    if matches!(self.state.sync_state, SyncState::Blocked(_)) {
                        self.state.error_banner = Some(err);
                    }
                } else {
                    self.state.error_banner = None;
                }
                let _ = complete;
            }
            Event::NoteCreated { note } => {
                self.pending_new_note = false;
                let buffer = EditorBuffer::from_note(&note);
                self.state.editor = Some(buffer.clone());
                self.state.original = Some(buffer);
                self.state.save_state = SaveState::Saved;
                self.state.preview_dirty = true;
                self.state.pending_save_at = None;
                self.state.last_edit_at = None;
                self.state.focus_title_requested = true;
                self.state.modal = Modal::None;
                self.state.push_toast("已新建笔记", ToastKind::Info);
            }
            Event::NoteSaved { note, deleted } => {
                let same_id = self
                    .state
                    .editor
                    .as_ref()
                    .map(|e| e.id == note.id)
                    .unwrap_or(false);
                if same_id && !deleted && !self.state.is_dirty() {
                    // Clean: adopt server-normalized values and revision.
                    let mut fresh = EditorBuffer::from_note(&note);
                    if let Some(editor) = self.state.editor.as_ref() {
                        fresh.tag_input = editor.tag_input.clone();
                    }
                    self.state.editor = Some(fresh.clone());
                    self.state.original = Some(fresh);
                    self.state.save_state = SaveState::Saved;
                    self.state.last_saved_at = Some(Instant::now());
                } else if same_id {
                    // User typed while the save was in flight: update the base
                    // revision only, keep the dirty buffer.
                    if let Some(editor) = self.state.editor.as_mut() {
                        if editor.base_revision < note.revision {
                            editor.base_revision = note.revision;
                        }
                    }
                    self.state.save_state = SaveState::Dirty;
                }
            }
            Event::NoteDeleted { id } => {
                if self
                    .state
                    .editor
                    .as_ref()
                    .map(|e| e.id == id)
                    .unwrap_or(false)
                {
                    self.state.editor = None;
                    self.state.original = None;
                    self.state.save_state = SaveState::Saved;
                    self.state.pending_save_at = None;
                }
            }
            Event::NoteLoaded { id, note } => {
                log::debug!("NoteLoaded id={} present={}", id, note.is_some());
                let same = self
                    .state
                    .editor
                    .as_ref()
                    .map(|e| e.id == id)
                    .unwrap_or(false);
                if same && self.state.is_dirty() && !self.pending_new_note {
                    // Never overwrite unsaved typing; keep the buffer. The
                    // next save will surface a conflict if the server moved.
                    return;
                }
                if same && note.is_none() && !self.pending_new_note {
                    // The open note was deleted remotely.
                    self.state.editor = None;
                    self.state.original = None;
                    self.state.save_state = SaveState::Saved;
                    self.state
                        .push_toast("当前笔记已在其他设备删除", ToastKind::Info);
                } else {
                    self.state.open_loaded(&id, note, false);
                }
            }
            Event::QuickOpenResults { query, items } => {
                if query == self.state.quick_open_query {
                    self.state.quick_open_items = items;
                    if self.state.quick_open_index >= self.state.quick_open_items.len() {
                        self.state.quick_open_index = 0;
                    }
                }
            }
            Event::SettingsSaved { config, has_token } => {
                self.state.config = config;
                self.state.has_token = has_token;
                self.state.push_toast("设置已保存", ToastKind::Success);
                apply_theme_preference(&self.state);
            }
            Event::ConnectionTested { ok, message } => {
                self.state.settings_testing = false;
                self.state.settings_test_result = Some((ok, message));
            }
            Event::Error { message } => {
                self.state.push_toast(message, ToastKind::Error);
            }
        }
    }

    fn open_settings_modal(&mut self) {
        self.state.settings_url = if self.state.config.server_url.is_empty() {
            std::env::var(inote_core::ENV_SERVER_URL).unwrap_or_default()
        } else {
            self.state.config.server_url.clone()
        };
        self.state.settings_token.clear();
        self.state.settings_interval = self.state.config.effective_sync_interval_sec().to_string();
        self.state.settings_test_result = None;
        self.state.settings_testing = false;
        self.state.settings_focus = if self.state.settings_url.trim().is_empty() {
            SettingsFocus::Url
        } else if !self.state.has_token && !self.state.token_from_env {
            SettingsFocus::Token
        } else {
            SettingsFocus::None
        };
        self.state.modal = Modal::Settings;
    }

    fn handle_action(&mut self, action: AppAction) {
        match action {
            AppAction::SyncNow => {
                self.state.error_banner = None;
                self.send(Command::SyncNow);
            }
            AppAction::NewNote => self.create_new_note(),
            AppAction::OpenNote(id, focus_editor) => {
                self.pending_new_note = false;
                if self
                    .state
                    .editor
                    .as_ref()
                    .map(|e| e.id == id)
                    .unwrap_or(false)
                {
                    if focus_editor {
                        self.state.focus_editor_requested = true;
                    }
                    return;
                }
                self.flush_draft_now();
                self.state.focus_editor_requested = focus_editor;
                self.send(Command::OpenNote(id));
            }
            AppAction::RequestDelete => {
                if let Some(editor) = &self.state.editor {
                    let title = editor.display_title().to_string();
                    let id = editor.id.clone();
                    self.state.modal = Modal::DeleteConfirm { id, title };
                }
            }
            AppAction::ConfirmDelete(id) => {
                self.state.modal = Modal::None;
                self.state.pending_save_at = None;
                self.send(Command::DeleteNote(id.clone()));
            }
            AppAction::SelectScope(scope) => {
                self.flush_draft_now();
                if !matches!(scope, Scope::Search) {
                    self.state.search_query.clear();
                }
                self.state.scope = scope;
                let filter = self.state.active_filter();
                self.state.scope = match &self.state.scope {
                    Scope::Search => Scope::Search,
                    other => other.clone(),
                };
                self.send(Command::SetFilter(filter));
            }
            AppAction::SearchChanged(query) => {
                if matches!(self.state.scope, Scope::Search) {
                    self.state.scope_search_query = query;
                } else {
                    self.state.search_query = query;
                }
                let filter = self.state.active_filter();
                self.send(Command::SetFilter(filter));
            }
            AppAction::LoadMore => {
                self.send(Command::LoadMore);
            }
            AppAction::OpenSettings => self.open_settings_modal(),
            AppAction::CycleTheme => {
                let current = self.state.config.theme.as_deref().unwrap_or("");
                let (next, label) = match current {
                    "" => (Some("light".to_string()), "浅色"),
                    "light" => (Some("dark".to_string()), "深色"),
                    _ => (None, "跟随系统"),
                };
                self.state.config.theme = next.clone();
                apply_theme_preference(&self.state);
                self.send(Command::SetTheme(next));
                self.state
                    .push_toast(format!("主题：{label}"), ToastKind::Info);
            }
            AppAction::SetTheme(theme) => {
                self.state.config.theme = theme.clone();
                apply_theme_preference(&self.state);
                self.send(Command::SetTheme(theme));
            }
            AppAction::TestConnection { server_url, token } => {
                self.send(Command::TestConnection { server_url, token });
            }
            AppAction::SaveSettings {
                server_url,
                token,
                sync_interval_sec,
            } => {
                self.send(Command::SaveSettings {
                    server_url,
                    token,
                    sync_interval_sec,
                    theme: None,
                });
            }
        }
    }

    fn create_new_note(&mut self) {
        self.flush_draft_now();
        // Create an empty draft note; it is queued and named when titled. The
        // title stays empty in the data, and the UI shows "未命名笔记".
        self.pending_new_note = true;
        let input = inote_core::NoteInput::default();
        self.send(Command::CreateNote(input));
    }

    /// Send the current dirty buffer to the worker immediately (debounced
    /// save flush, ⌘S, note switch, or app quit).
    fn flush_draft_now(&mut self) {
        let should_save = match (&self.state.editor, &self.state.original) {
            (Some(e), Some(o)) => {
                e.title != o.title || e.body != o.body || e.folder != o.folder || e.tags != o.tags
            }
            _ => false,
        };
        if !should_save {
            self.state.pending_save_at = None;
            return;
        }
        let editor = self.state.editor.clone().unwrap();
        // Keep the original snapshot as-is; the worker normalizes and returns
        // the accepted note in `NoteSaved`.
        let input = editor.to_input();
        self.state.pending_save_at = None;
        self.state.save_state = SaveState::Saving;
        self.state.last_saved_at = Some(Instant::now());
        self.send(Command::SaveNote {
            id: editor.id,
            input,
        });
    }

    fn tick_debounces(&mut self, ctx: &egui::Context) {
        let now = Instant::now();
        // Draft save debounce.
        if let Some(at) = self.state.pending_save_at {
            if now >= at {
                self.flush_draft_now();
            } else {
                ctx.request_repaint_after(at.saturating_duration_since(now));
            }
        }
        // Preview parse debounce.
        if self.state.preview_dirty
            && matches!(self.state.view_mode, ViewMode::Split | ViewMode::Read)
        {
            let due = self
                .state
                .last_edit_at
                .map(|t| now.duration_since(t) >= PREVIEW_DEBOUNCE)
                .unwrap_or(true);
            if due {
                if let Some(editor) = &self.state.editor {
                    self.state.preview_blocks = parse_markdown(&editor.body);
                }
                self.state.preview_dirty = false;
                self.last_preview_render = Some(now);
            } else if let Some(t) = self.state.last_edit_at {
                ctx.request_repaint_after(PREVIEW_DEBOUNCE.saturating_sub(now.duration_since(t)));
            }
        }
        // Toast expiry.
        if !self.state.toasts.is_empty() {
            let any_expired = self.state.toasts.iter().any(|t| t.expired(now));
            if any_expired {
                self.state.toasts.retain(|t| !t.expired(now));
            } else {
                ctx.request_repaint_after(Duration::from_millis(500));
            }
        }
    }

    fn close_requested(&mut self, ctx: &egui::Context) {
        let close = ctx.input(|i| i.viewport().close_requested());
        if close && !self.quitting {
            if self.state.has_unsaved() {
                self.flush_draft_now();
                // Give the worker a brief moment to persist the draft, then
                // allow the window to close on the next frame.
                let deadline = Instant::now() + Duration::from_millis(400);
                while Instant::now() < deadline {
                    self.drain_events();
                    if !self.state.has_unsaved() {
                        break;
                    }
                    std::thread::sleep(Duration::from_millis(10));
                }
            }
            self.quitting = true;
            self.worker.shutdown();
            let _ = ctx;
        }
    }

    fn handle_shortcuts(&mut self, ctx: &egui::Context, actions: &mut Vec<AppAction>) {
        let modal_open = !matches!(self.state.modal, Modal::None);
        if !modal_open && ctx.input_mut(|i| i.consume_key(Modifiers::COMMAND, Key::N)) {
            actions.push(AppAction::NewNote);
        }
        if ctx.input_mut(|i| i.consume_key(Modifiers::COMMAND, Key::S)) {
            self.flush_draft_now();
            self.send(Command::SyncNow);
        }
        if ctx.input_mut(|i| i.consume_key(Modifiers::COMMAND, Key::R)) {
            actions.push(AppAction::SyncNow);
        }
        if ctx.input_mut(|i| i.consume_key(Modifiers::COMMAND, Key::E)) {
            self.state.view_mode = self.state.view_mode.next();
        }
        if ctx.input_mut(|i| i.consume_key(Modifiers::COMMAND | Modifiers::SHIFT, Key::Backslash))
            || ctx.input_mut(|i| i.consume_key(Modifiers::COMMAND, Key::Backslash))
        {
            self.state.sidebar_visible = !self.state.sidebar_visible;
        }
        if ctx.input_mut(|i| i.consume_key(Modifiers::COMMAND, Key::Comma)) {
            actions.push(AppAction::OpenSettings);
        }
        if ctx.input_mut(|i| i.consume_key(Modifiers::COMMAND, Key::K)) {
            self.open_quick_open();
        }
        if ctx.input_mut(|i| i.consume_key(Modifiers::COMMAND | Modifiers::SHIFT, Key::F)) {
            self.state.scope = Scope::Search;
            self.state.focus_search_requested = true;
            let filter = self.state.active_filter();
            self.send(Command::SetFilter(filter));
        }
        // Quick-open navigation.
        if matches!(self.state.modal, Modal::QuickOpen) {
            if !self.state.quick_open_items.is_empty()
                && ctx.input_mut(|i| i.consume_key(Modifiers::NONE, Key::ArrowDown))
            {
                self.state.quick_open_index =
                    (self.state.quick_open_index + 1) % self.state.quick_open_items.len();
            }
            if !self.state.quick_open_items.is_empty()
                && ctx.input_mut(|i| i.consume_key(Modifiers::NONE, Key::ArrowUp))
            {
                let len = self.state.quick_open_items.len();
                self.state.quick_open_index = (self.state.quick_open_index + len - 1) % len;
            }
            if ctx.input_mut(|i| i.consume_key(Modifiers::NONE, Key::Enter)) {
                if let Some(item) = self.state.quick_open_items.get(self.state.quick_open_index) {
                    let id = item.id.clone();
                    self.state.modal = Modal::None;
                    actions.push(AppAction::OpenNote(id, true));
                }
            }
        }
        if ctx.input_mut(|i| i.consume_key(Modifiers::NONE, Key::Escape)) {
            if matches!(
                self.state.modal,
                Modal::QuickOpen | Modal::DeleteConfirm { .. }
            ) {
                self.state.modal = Modal::None;
            } else if matches!(self.state.modal, Modal::Settings) {
                self.state.modal = Modal::None;
                self.state.settings_token.clear();
                self.state.settings_test_result = None;
                self.state.settings_testing = false;
            } else if matches!(self.state.scope, Scope::Search) {
                self.state.scope = Scope::All;
                self.state.scope_search_query.clear();
                let filter = self.state.active_filter();
                self.send(Command::SetFilter(filter));
            }
        }
    }

    fn open_quick_open(&mut self) {
        self.flush_draft_now();
        self.state.quick_open_query.clear();
        self.state.quick_open_items.clear();
        self.state.quick_open_index = 0;
        self.quick_query_sent.clear();
        self.state.modal = Modal::QuickOpen;
        self.send(Command::QuickOpen {
            query: String::new(),
        });
    }
}

fn apply_theme_preference(state: &UiState) {
    // egui theme preference is applied in `update` via ctx.set_theme using the
    // config value; the worker also persists it to config.json.
    let _ = state;
}

impl eframe::App for InoteApp {
    fn update(&mut self, ctx: &egui::Context, _frame: &mut eframe::Frame) {
        self.ui(ctx);
    }
}

impl InoteApp {
    /// Draw one frame. Exposed separately from `eframe::App::update` so
    /// headless UI tests can drive it with `egui_kittest`.
    pub fn ui(&mut self, ctx: &egui::Context) {
        if !self.fonts_ready {
            // egui applies font definitions at the start of the next frame.
            install_builtin_fonts(ctx);
            install_style(ctx);
            self.fonts_ready = true;
            ctx.request_repaint();
            return;
        }
        self.drain_events();

        // Theme preference: follow system unless explicitly set.
        let pref = match self.state.config.theme.as_deref() {
            Some("light") => egui::ThemePreference::Light,
            Some("dark") => egui::ThemePreference::Dark,
            _ => egui::ThemePreference::System,
        };
        ctx.set_theme(pref);

        let mut actions: Vec<AppAction> = Vec::new();
        self.handle_shortcuts(ctx, &mut actions);

        // Track quick-open query changes.
        let query_now = self.state.quick_open_query.clone();
        if matches!(self.state.modal, Modal::QuickOpen) && query_now != self.quick_query_sent {
            self.quick_query_sent = query_now.clone();
            self.send(Command::QuickOpen { query: query_now });
        }

        let p = Palette::for_ctx(ctx);

        self.close_requested(ctx);
        self.tick_debounces(ctx);

        if !self.state.ready {
            egui::CentralPanel::default()
                .frame(egui::Frame::new().fill(p.editor_bg))
                .show(ctx, |ui| {
                    ui.vertical_centered(|ui| {
                        ui.add_space(ui.available_height() * 0.35);
                        ui.label(
                            RichText::new("正在打开笔记本…")
                                .font(ui_font(15.0))
                                .color(p.ink_muted),
                        );
                    });
                });
            return;
        }

        let win_w = ctx.content_rect().width();
        let narrow = win_w < 920.0;

        // ---- Sidebar --------------------------------------------------------
        if self.state.sidebar_visible {
            let sidebar_w = if narrow { 210.0 } else { 232.0 };
            egui::SidePanel::left("sidebar")
                .exact_width(sidebar_w)
                .resizable(false)
                .frame(egui::Frame::new().fill(p.sidebar_bg))
                .show(ctx, |ui| {
                    sidebar::show_sidebar(ui, &self.state, &p, &mut actions);
                });
        }

        // ---- Note list ------------------------------------------------------
        let list_w = if narrow { 250.0 } else { 288.0 };
        if win_w > 640.0 {
            egui::SidePanel::left("note-list")
                .exact_width(list_w)
                .resizable(false)
                .frame(egui::Frame::new().fill(p.list_bg))
                .show(ctx, |ui| {
                    note_list::show_note_list(ui, &self.state, &p, &mut actions);
                });
        }

        // ---- Editor ---------------------------------------------------------
        egui::CentralPanel::default()
            .frame(egui::Frame::new().fill(p.editor_bg))
            .show(ctx, |ui| {
                // Error banner for blocking sync failures.
                if let Some(err) = self.state.error_banner.clone() {
                    egui::Frame::new()
                        .fill(p.danger_soft)
                        .inner_margin(egui::Margin::symmetric(16, 8))
                        .show(ui, |ui| {
                            ui.horizontal(|ui| {
                                ui.label(
                                    RichText::new(format!("同步已暂停：{err}"))
                                        .font(ui_font(12.0))
                                        .color(p.danger),
                                );
                                ui.with_layout(
                                    egui::Layout::right_to_left(egui::Align::Center),
                                    |ui| {
                                        if widgets::ghost_button(ui, "重试", &p, true, false)
                                            .clicked()
                                        {
                                            actions.push(AppAction::SyncNow);
                                        }
                                        if widgets::ghost_button(ui, "关闭", &p, true, false)
                                            .clicked()
                                        {
                                            self.state.error_banner = None;
                                        }
                                    },
                                );
                            });
                        });
                }
                editor_pane::show_editor_pane(
                    ui,
                    &mut self.state,
                    &p,
                    &mut self.highlight,
                    &mut actions,
                );
            });

        // ---- Toasts ---------------------------------------------------------
        show_toasts(ctx, &mut self.state, &p);

        // ---- Modals ---------------------------------------------------------
        modals::show_modals(ctx, &mut self.state, &p, &mut actions);

        // ---- Apply actions ----------------------------------------------------
        for action in actions {
            self.handle_action(action);
        }
        self.drain_events();
    }
}

fn show_toasts(ctx: &egui::Context, st: &mut UiState, p: &Palette) {
    if st.toasts.is_empty() {
        return;
    }
    let rect = ctx.content_rect();
    let mut remove_index: Option<usize> = None;
    egui::Area::new(egui::Id::new("toasts"))
        .order(egui::Order::Foreground)
        .anchor(egui::Align2::RIGHT_BOTTOM, egui::vec2(-20.0, -20.0))
        .interactable(true)
        .show(ctx, |ui| {
            ui.set_max_width(360.0);
            for (i, toast) in st.toasts.iter().enumerate() {
                let (accent, bg) = match toast.kind {
                    ToastKind::Info => (p.ink_muted, p.surface),
                    ToastKind::Success => (p.ok, p.surface),
                    ToastKind::Warn => (p.warn, p.surface),
                    ToastKind::Error => (p.danger, p.surface),
                };
                let frame = egui::Frame::new()
                    .fill(bg)
                    .stroke(egui::Stroke::new(1.0_f32, p.border_strong))
                    .corner_radius(10)
                    .inner_margin(egui::Margin::symmetric(14, 10))
                    .shadow(p.modal_shadow());
                let resp = frame
                    .show(ui, |ui| {
                        ui.horizontal(|ui| {
                            let (r, _) =
                                ui.allocate_exact_size(egui::vec2(3.0, 22.0), egui::Sense::hover());
                            ui.painter().rect_filled(r, 2, accent);
                            ui.add_space(4.0);
                            ui.add(
                                egui::Label::new(
                                    RichText::new(toast.message.as_str())
                                        .font(ui_font(12.5))
                                        .color(p.ink),
                                )
                                .wrap(),
                            );
                        });
                    })
                    .response;
                if resp.interact(egui::Sense::click()).clicked() {
                    remove_index = Some(i);
                }
                ui.add_space(6.0);
            }
        });
    if let Some(i) = remove_index {
        if i < st.toasts.len() {
            st.toasts.remove(i);
        }
    }
    let _ = rect;
}
