//! UI-side state: editor buffer, selection, modals, toasts, unsaved-change
//! tracking. Pure data with small helpers; drawing lives in `ui/`.

use inote_core::{AppConfig, Facets, LocalNote, SyncStatus};
use std::collections::VecDeque;
use std::time::{Duration, Instant};

use crate::worker::{ListFilter, ListSnapshot, Notice, QuickOpenItem, SyncState};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ViewMode {
    Edit,
    Split,
    Read,
}

impl ViewMode {
    pub fn label(self) -> &'static str {
        match self {
            ViewMode::Edit => "编辑",
            ViewMode::Split => "分栏",
            ViewMode::Read => "阅读",
        }
    }
    pub fn next(self) -> Self {
        match self {
            ViewMode::Edit => ViewMode::Split,
            ViewMode::Split => ViewMode::Read,
            ViewMode::Read => ViewMode::Edit,
        }
    }
}

/// Sidebar selection filter.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Scope {
    All,
    Uncategorized,
    Folder(String),
    Tag(String),
    /// Global full-text search mode.
    Search,
}

impl Scope {
    pub fn title(&self) -> String {
        match self {
            Scope::All => "全部笔记".into(),
            Scope::Uncategorized => "未分类".into(),
            Scope::Folder(f) => f.clone(),
            Scope::Tag(t) => format!("#{t}"),
            Scope::Search => "搜索结果".into(),
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SaveState {
    Saved,
    Dirty,
    Saving,
}

#[derive(Debug, Clone)]
pub struct EditorBuffer {
    pub id: String,
    pub title: String,
    pub body: String,
    pub folder: String,
    pub tag_input: String,
    pub tags: Vec<String>,
    /// Revision the buffer is based on (server revision as of last load/save).
    pub base_revision: i64,
    pub loading: bool,
    /// True while a delete request is pending.
    pub deleted: bool,
}

impl EditorBuffer {
    pub fn from_note(n: &LocalNote) -> Self {
        EditorBuffer {
            id: n.id.clone(),
            title: n.title.clone(),
            body: n.body.clone(),
            folder: n.folder.clone(),
            tag_input: String::new(),
            tags: n.tags.clone(),
            base_revision: n.revision,
            loading: false,
            deleted: false,
        }
    }

    pub fn to_input(&self) -> inote_core::NoteInput {
        inote_core::NoteInput {
            title: self.title.clone(),
            body: self.body.clone(),
            folder: self.folder.clone(),
            tags: self.tags.clone(),
        }
    }

    pub fn display_title(&self) -> &str {
        let t = self.title.trim();
        if t.is_empty() {
            "未命名笔记"
        } else {
            t
        }
    }
}

#[derive(Debug, Clone)]
pub struct Toast {
    pub message: String,
    pub kind: ToastKind,
    pub created: Instant,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ToastKind {
    Info,
    Success,
    Warn,
    Error,
}

impl Toast {
    pub fn new(message: impl Into<String>, kind: ToastKind) -> Self {
        Toast {
            message: message.into(),
            kind,
            created: Instant::now(),
        }
    }
    pub fn expired(&self, now: Instant) -> bool {
        now.duration_since(self.created) > Duration::from_secs(5)
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Modal {
    None,
    DeleteConfirm { id: String, title: String },
    Settings,
    QuickOpen,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SettingsFocus {
    None,
    Url,
    Token,
}

pub struct UiState {
    pub ready: bool,
    pub config: AppConfig,
    pub has_token: bool,
    pub token_from_env: bool,
    pub sync_state: SyncState,
    pub last_sync_at: Option<String>,
    pub status: Option<SyncStatus>,
    pub facets: Facets,
    pub notes: Vec<LocalNote>,
    pub list_total_live: i64,
    pub has_more: bool,
    pub scope: Scope,
    pub search_query: String,
    pub scope_search_query: String,
    pub editor: Option<EditorBuffer>,
    pub original: Option<EditorBuffer>,
    pub save_state: SaveState,
    pub last_saved_at: Option<Instant>,
    pub view_mode: ViewMode,
    pub sidebar_visible: bool,
    pub focus_editor_requested: bool,
    pub focus_search_requested: bool,
    pub focus_title_requested: bool,
    pub modal: Modal,
    pub quick_open_query: String,
    pub quick_open_items: Vec<QuickOpenItem>,
    pub quick_open_index: usize,
    pub preview_blocks: Vec<super::ui::preview::Block>,
    pub preview_dirty: bool,
    pub last_edit_at: Option<Instant>,
    pub pending_save_at: Option<Instant>,
    pub toasts: VecDeque<Toast>,
    pub error_banner: Option<String>,
    // Settings dialog scratch state.
    pub settings_url: String,
    pub settings_token: String,
    pub settings_interval: String,
    pub settings_test_result: Option<(bool, String)>,
    pub settings_focus: SettingsFocus,
    pub settings_testing: bool,
    // Sidebar collapse state for narrow windows.
    pub last_window_width: f32,
}

impl UiState {
    pub fn new() -> Self {
        UiState {
            ready: false,
            config: AppConfig::default(),
            has_token: false,
            token_from_env: false,
            sync_state: SyncState::NotConfigured,
            last_sync_at: None,
            status: None,
            facets: Facets::default(),
            notes: Vec::new(),
            list_total_live: 0,
            has_more: false,
            scope: Scope::All,
            search_query: String::new(),
            scope_search_query: String::new(),
            editor: None,
            original: None,
            save_state: SaveState::Saved,
            last_saved_at: None,
            view_mode: ViewMode::Split,
            sidebar_visible: true,
            focus_editor_requested: false,
            focus_search_requested: false,
            focus_title_requested: false,
            modal: Modal::None,
            quick_open_query: String::new(),
            quick_open_items: Vec::new(),
            quick_open_index: 0,
            preview_blocks: Vec::new(),
            preview_dirty: true,
            last_edit_at: None,
            pending_save_at: None,
            toasts: VecDeque::new(),
            error_banner: None,
            settings_url: String::new(),
            settings_token: String::new(),
            settings_interval: "60".into(),
            settings_test_result: None,
            settings_focus: SettingsFocus::None,
            settings_testing: false,
            last_window_width: 0.0,
        }
    }

    pub fn apply_list(&mut self, list: ListSnapshot) {
        self.notes = list.notes;
        self.facets = list.facets;
        self.last_sync_at = list.status.last_sync_at.clone();
        self.list_total_live = list.status.live_notes;
        self.has_more = list.has_more;
        self.status = Some(list.status);
        // Refresh the open editor if the note changed on the server while the
        // buffer is clean (e.g. after our own save, a remote pull, or a
        // conflict resolution where the local content moved to a copy).
        if self.save_state == SaveState::Saved && !self.is_dirty() {
            let current = self
                .editor
                .as_ref()
                .and_then(|e| self.notes.iter().find(|n| n.id == e.id).cloned());
            if let (Some(editor), Some(note)) = (self.editor.as_mut(), current) {
                let differs = editor.base_revision != note.revision
                    || editor.title != note.title
                    || editor.body != note.body
                    || editor.folder != note.folder
                    || editor.tags != note.tags;
                if differs && !editor.loading {
                    let mut fresh = EditorBuffer::from_note(&note);
                    fresh.tag_input = editor.tag_input.clone();
                    *editor = fresh.clone();
                    self.original = Some(fresh);
                    self.preview_dirty = true;
                }
            }
        }
    }

    /// Replace the open buffer with a freshly loaded note (or close it when
    /// the note no longer exists / was deleted).
    pub fn open_loaded(&mut self, id: &str, note: Option<LocalNote>, keep_draft: bool) {
        if let Some(n) = note.filter(|n| !n.deleted) {
            let buffer = EditorBuffer::from_note(&n);
            self.editor = Some(buffer.clone());
            self.original = Some(buffer);
            self.save_state = SaveState::Saved;
            self.preview_dirty = true;
            self.pending_save_at = None;
            self.last_edit_at = None;
        } else if self.editor.as_ref().map(|e| e.id == id).unwrap_or(false) {
            self.editor = None;
            self.original = None;
            self.save_state = SaveState::Saved;
            self.pending_save_at = None;
            self.preview_dirty = true;
        } else if !keep_draft {
            // no current buffer for this note; nothing to clear
        }
    }

    pub fn is_dirty(&self) -> bool {
        match (&self.editor, &self.original) {
            (Some(e), Some(o)) => {
                e.title != o.title || e.body != o.body || e.folder != o.folder || e.tags != o.tags
            }
            _ => false,
        }
    }

    pub fn push_toast(&mut self, message: impl Into<String>, kind: ToastKind) {
        self.toasts.push_back(Toast::new(message, kind));
        while self.toasts.len() > 4 {
            self.toasts.pop_front();
        }
    }

    pub fn apply_notices(&mut self, notices: Vec<Notice>) {
        for n in notices {
            match n {
                Notice::ConflictCopy { title } => {
                    self.push_toast(format!("已保存冲突副本：{title}"), ToastKind::Warn);
                }
                Notice::RemoteKeptOverLocalDelete => {
                    self.push_toast("远端已有更新，已保留远端版本", ToastKind::Info);
                }
                Notice::BootstrapMerged { copies, local_only } => {
                    let mut msg = String::from("已完成重新合并，本地内容已保留");
                    if copies > 0 || local_only > 0 {
                        msg.push_str(&format!("（副本 {copies}，本地新笔记 {local_only}）"));
                    }
                    self.push_toast(msg, ToastKind::Info);
                }
            }
        }
    }

    /// True if the given note is the open buffer and the buffer has unsaved edits.
    pub fn has_unsaved(&self) -> bool {
        self.is_dirty() || self.pending_save_at.is_some()
    }

    pub fn active_filter(&self) -> ListFilter {
        let mut filter = ListFilter {
            query: String::new(),
            folder: None,
            tag: None,
            limit: super::worker::LIST_INITIAL_LIMIT,
        };
        match &self.scope {
            Scope::All => {}
            Scope::Uncategorized => filter.folder = Some(String::new()),
            Scope::Folder(f) => filter.folder = Some(f.clone()),
            Scope::Tag(t) => filter.tag = Some(t.clone()),
            Scope::Search => filter.query = self.scope_search_query.clone(),
        }
        if !matches!(self.scope, Scope::Search) && !self.search_query.trim().is_empty() {
            filter.query = self.search_query.clone();
        }
        filter.limit = self
            .notes
            .len()
            .max(super::worker::LIST_INITIAL_LIMIT as usize) as u32;
        filter
    }

    pub fn find_note(&self, id: &str) -> Option<&LocalNote> {
        self.notes.iter().find(|n| n.id == id)
    }

    pub fn next_sibling_after_delete(&self, deleted_id: &str) -> Option<String> {
        let idx = self.notes.iter().position(|n| n.id == deleted_id);
        match idx {
            Some(i) => self
                .notes
                .get(i + 1)
                .or_else(|| if i > 0 { self.notes.get(i - 1) } else { None })
                .map(|n| n.id.clone()),
            None => self.notes.first().map(|n| n.id.clone()),
        }
    }
}

impl Default for UiState {
    fn default() -> Self {
        Self::new()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn note(id: &str, title: &str, rev: i64) -> LocalNote {
        LocalNote {
            id: id.into(),
            title: title.into(),
            body: "body".into(),
            folder: String::new(),
            tags: vec![],
            created_at: "2026-12-30T00:00:00.000Z".into(),
            updated_at: "2026-12-30T00:00:00.000Z".into(),
            revision: rev,
            deleted: false,
            dirty: false,
            local_seq: 0,
        }
    }

    #[test]
    fn dirty_tracking_compares_buffer_to_original() {
        let mut st = UiState::new();
        let n = note("a", "Title", 1);
        let buf = EditorBuffer::from_note(&n);
        st.editor = Some(buf.clone());
        st.original = Some(buf);
        assert!(!st.is_dirty());
        st.editor.as_mut().unwrap().body.push_str(" edited");
        assert!(st.is_dirty());
        st.editor.as_mut().unwrap().body = "body".into();
        assert!(!st.is_dirty());
    }

    #[test]
    fn filter_reflects_scope_and_query() {
        let mut st = UiState::new();
        st.scope = Scope::Uncategorized;
        let f = st.active_filter();
        assert_eq!(f.folder.as_deref(), Some(""));
        st.scope = Scope::Folder("work/项目A".into());
        st.search_query = "中文".into();
        let f = st.active_filter();
        assert_eq!(f.folder.as_deref(), Some("work/项目A"));
        assert_eq!(f.query, "中文");
        st.scope = Scope::Search;
        st.scope_search_query = "全文".into();
        let f = st.active_filter();
        assert_eq!(f.query, "全文");
        assert!(f.folder.is_none());
    }

    #[test]
    fn next_sibling_prefers_following_then_previous() {
        let mut st = UiState::new();
        st.notes = vec![note("a", "A", 1), note("b", "B", 1), note("c", "C", 1)];
        assert_eq!(st.next_sibling_after_delete("a").as_deref(), Some("b"));
        assert_eq!(st.next_sibling_after_delete("b").as_deref(), Some("c"));
        assert_eq!(st.next_sibling_after_delete("c").as_deref(), Some("b"));
        assert_eq!(st.next_sibling_after_delete("zzz").as_deref(), Some("a"));
    }

    #[test]
    fn list_refresh_advances_base_revision_only_when_clean() {
        let mut st = UiState::new();
        let n = note("a", "T", 1);
        st.editor = Some(EditorBuffer::from_note(&n));
        st.original = Some(EditorBuffer::from_note(&n));
        st.apply_list(ListSnapshot {
            notes: vec![note("a", "T", 2)],
            facets: Facets::default(),
            status: SyncStatus {
                cursor: Some(2),
                last_sync_at: None,
                needs_bootstrap: false,
                pending_outbox: 0,
                live_notes: 1,
                total_notes: 1,
                fts_enabled: true,
            },
            limit: 100,
            has_more: false,
        });
        assert_eq!(st.editor.as_ref().unwrap().base_revision, 2);

        // Now dirty: the base revision must not silently move.
        st.editor.as_mut().unwrap().body.push('!');
        st.apply_list(ListSnapshot {
            notes: vec![note("a", "T", 3)],
            facets: Facets::default(),
            status: st.status.clone().unwrap(),
            limit: 100,
            has_more: false,
        });
        assert_eq!(st.editor.as_ref().unwrap().base_revision, 2);
    }

    #[test]
    fn view_mode_cycles() {
        assert_eq!(ViewMode::Edit.next(), ViewMode::Split);
        assert_eq!(ViewMode::Split.next(), ViewMode::Read);
        assert_eq!(ViewMode::Read.next(), ViewMode::Edit);
    }

    #[test]
    fn toasts_cap_at_four() {
        let mut st = UiState::new();
        for i in 0..6 {
            st.push_toast(format!("t{i}"), ToastKind::Info);
        }
        assert_eq!(st.toasts.len(), 4);
        assert_eq!(st.toasts.front().unwrap().message, "t2");
    }
}
