//! Background worker bridging the UI thread and `inote-core` (architecture §5.2).
//!
//! The UI thread only sends [`Command`]s and drains [`Event`]s. The worker
//! thread owns the local SQLite store, the HTTP client and the sync state
//! machine; it never touches egui widgets. It wakes the UI through an
//! `egui::Context` repaint handle whenever an event is queued.

use std::sync::mpsc::{self, Receiver, RecvTimeoutError, Sender};
use std::sync::{Arc, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use inote_core::client::{
    BootstrapResponse, PullResponse, PushOp, PushResponse, ServerMeta, Transport,
};
use inote_core::{
    backoff_delay_with_jitter, normalize_server_url, resolve_token, AppConfig, AppPaths, Client,
    Error, Facets, ListParams, LocalNote, LocalStore, NoteInput, SyncEngine, SyncNotice,
    SyncStatus, SystemClock, TokenStore, ENV_SERVER_URL, ENV_TOKEN,
};

/// Maximum notes returned per list query (raised in steps by `LoadMore`).
pub const LIST_INITIAL_LIMIT: u32 = 100;
pub const LIST_STEP: u32 = 100;
pub const LIST_MAX_LIMIT: u32 = 1000;

/// Debounce after a local save before a sync cycle runs.
pub const SYNC_AFTER_SAVE: Duration = Duration::from_millis(1500);

#[derive(Debug, Clone, Default)]
pub struct ListFilter {
    pub query: String,
    pub folder: Option<String>,
    pub tag: Option<String>,
    pub limit: u32,
}

impl ListFilter {
    fn to_params(&self) -> ListParams {
        let mut p = ListParams::new().limit(if self.limit == 0 {
            LIST_INITIAL_LIMIT
        } else {
            self.limit
        });
        if !self.query.trim().is_empty() {
            p = p.query(self.query.clone());
        }
        if let Some(f) = &self.folder {
            p = p.folder(f.clone());
        }
        if let Some(t) = &self.tag {
            p = p.tag(t.clone());
        }
        p
    }
}

#[derive(Debug, Clone)]
pub struct ListSnapshot {
    pub notes: Vec<LocalNote>,
    pub facets: Facets,
    pub status: SyncStatus,
    pub limit: u32,
    pub has_more: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SyncState {
    NotConfigured,
    Idle,
    Syncing,
    Retrying {
        message: String,
        attempt: u32,
        next_in_secs: u64,
    },
    AuthError(String),
    Blocked(String),
}

impl SyncState {
    pub fn label(&self) -> &'static str {
        match self {
            SyncState::NotConfigured => "未配置",
            SyncState::Idle => "已同步",
            SyncState::Syncing => "同步中",
            SyncState::Retrying { .. } => "离线",
            SyncState::AuthError(_) => "认证失败",
            SyncState::Blocked(_) => "同步失败",
        }
    }
}

#[derive(Debug, Clone)]
pub enum Notice {
    ConflictCopy { title: String },
    RemoteKeptOverLocalDelete,
    BootstrapMerged { copies: usize, local_only: usize },
}

#[derive(Debug, Clone)]
pub enum Event {
    Initialized {
        config: AppConfig,
        /// Effective server URL (config or INOTE_SERVER_URL override).
        server_url: String,
        has_token: bool,
        token_from_env: bool,
        list: ListSnapshot,
        sync_state: SyncState,
    },
    List {
        list: ListSnapshot,
    },
    SyncState {
        state: SyncState,
    },
    SyncDone {
        notices: Vec<Notice>,
        complete: bool,
        error: Option<String>,
    },
    NoteCreated {
        note: LocalNote,
    },
    NoteSaved {
        note: LocalNote,
        /// True when the note was deleted (tombstoned / removed) locally.
        deleted: bool,
    },
    NoteDeleted {
        id: String,
    },
    NoteLoaded {
        id: String,
        note: Option<LocalNote>,
    },
    SettingsSaved {
        config: AppConfig,
        has_token: bool,
    },
    ConnectionTested {
        ok: bool,
        message: String,
    },
    QuickOpenResults {
        query: String,
        items: Vec<QuickOpenItem>,
    },
    Error {
        message: String,
    },
}

#[derive(Debug, Clone)]
pub struct QuickOpenItem {
    pub id: String,
    pub title: String,
    pub folder: String,
}

#[derive(Debug, Clone)]
pub enum Command {
    SetFilter(ListFilter),
    LoadMore,
    OpenNote(String),
    CreateNote(NoteInput),
    SaveNote {
        id: String,
        input: NoteInput,
    },
    DeleteNote(String),
    SyncNow,
    TestConnection {
        server_url: String,
        token: Option<String>,
    },
    SaveSettings {
        server_url: String,
        token: Option<String>,
        sync_interval_sec: u64,
        theme: Option<String>,
    },
    SetTheme(Option<String>),
    QuickOpen {
        query: String,
    },
    Shutdown,
}

/// Transport that forwards to the currently configured HTTP client, or fails
/// with a config error when the server URL / token are missing.
struct DynTransport {
    client: Arc<Mutex<Option<Arc<Client>>>>,
}

impl Transport for DynTransport {
    fn get_meta(&self) -> inote_core::Result<ServerMeta> {
        self.with_client(|c| c.get_meta())
    }
    fn get_bootstrap(&self) -> inote_core::Result<BootstrapResponse> {
        self.with_client(|c| c.get_bootstrap())
    }
    fn get_pull(&self, cursor: i64, limit: u32) -> inote_core::Result<PullResponse> {
        self.with_client(|c| c.get_pull(cursor, limit))
    }
    fn post_push(&self, ops: &[PushOp]) -> inote_core::Result<PushResponse> {
        self.with_client(|c| c.post_push(ops))
    }
}

impl DynTransport {
    fn with_client<T>(
        &self,
        f: impl FnOnce(&Client) -> inote_core::Result<T>,
    ) -> inote_core::Result<T> {
        let guard = self.client.lock().unwrap_or_else(|e| e.into_inner());
        match guard.as_ref() {
            Some(client) => f(client),
            None => Err(Error::Config("服务器地址或访问令牌尚未配置".into())),
        }
    }
}

pub struct WorkerHandle {
    pub tx: Sender<Command>,
    pub rx: Receiver<Event>,
    join: Option<JoinHandle<()>>,
}

impl WorkerHandle {
    pub fn send(&self, cmd: Command) {
        let _ = self.tx.send(cmd);
    }

    /// Ask the worker to stop and wait for it to flush and exit.
    pub fn shutdown(&mut self) {
        let _ = self.tx.send(Command::Shutdown);
        if let Some(join) = self.join.take() {
            let _ = join.join();
        }
    }
}

impl Drop for WorkerHandle {
    fn drop(&mut self) {
        let _ = self.tx.send(Command::Shutdown);
        if let Some(join) = self.join.take() {
            let _ = join.join();
        }
    }
}

pub struct WorkerConfig {
    pub paths: AppPaths,
    pub token_store: Arc<dyn TokenStore>,
    pub repaint: Option<egui::Context>,
}

/// Spawn the worker thread.
pub fn spawn(cfg: WorkerConfig) -> WorkerHandle {
    let (cmd_tx, cmd_rx) = mpsc::channel::<Command>();
    let (evt_tx, evt_rx) = mpsc::channel::<Event>();

    let join = thread::Builder::new()
        .name("inote-worker".into())
        .spawn(move || {
            let mut worker = Worker::new(cfg, evt_tx);
            worker.run(cmd_rx);
        })
        .expect("spawn inote worker thread");

    WorkerHandle {
        tx: cmd_tx,
        rx: evt_rx,
        join: Some(join),
    }
}

struct Worker {
    paths: AppPaths,
    token_store: Arc<dyn TokenStore>,
    repaint: Option<egui::Context>,
    events: Sender<Event>,
    config: AppConfig,
    has_token: bool,
    token_from_env: bool,
    env_token: Option<String>,
    env_server_url: Option<String>,
    transport: Arc<DynTransport>,
    engine: SyncEngine,
    filter: ListFilter,
    open_id: Option<String>,
    sync_state: SyncState,
    pending_sync_at: Option<Instant>,
    next_periodic: Instant,
    retry_attempt: u32,
    retry_at: Option<Instant>,
}

impl Worker {
    fn new(cfg: WorkerConfig, events: Sender<Event>) -> Self {
        let paths = cfg.paths;
        let token_store = cfg.token_store;
        let repaint = cfg.repaint;

        let config = paths.load_config().unwrap_or_default();
        let env_token = std::env::var(ENV_TOKEN)
            .ok()
            .filter(|s| !s.trim().is_empty());
        let env_server_url = std::env::var(ENV_SERVER_URL)
            .ok()
            .filter(|s| !s.trim().is_empty());

        let token = resolve_token(None, env_token.as_deref(), token_store.as_ref())
            .ok()
            .flatten();
        let server_url = config
            .server_url
            .clone()
            .chars()
            .count()
            .checked_sub(0)
            .map(|_| {
                if !config.server_url.trim().is_empty() {
                    config.server_url.clone()
                } else {
                    env_server_url.clone().unwrap_or_default()
                }
            })
            .unwrap_or_default();

        let client = build_client(&server_url, token.as_deref());
        let transport = Arc::new(DynTransport {
            client: Arc::new(Mutex::new(client)),
        });

        let store = open_store(&paths).unwrap_or_else(|err| {
            log::error!("failed to open local database, falling back to memory: {err}");
            LocalStore::open_in_memory().expect("in-memory store")
        });
        let engine = SyncEngine::new(store, transport.clone(), Arc::new(SystemClock));

        let has_token = token.is_some();
        let token_from_env = env_token.is_some()
            && resolve_token(None, env_token.as_deref(), &EmptyTokenStore)
                .ok()
                .flatten()
                .is_some();
        let configured = has_token && !server_url.trim().is_empty();
        let sync_state = if configured {
            SyncState::Idle
        } else {
            SyncState::NotConfigured
        };
        let interval = Duration::from_secs(config.effective_sync_interval_sec());

        Worker {
            paths,
            token_store,
            repaint,
            events,
            config,
            has_token,
            token_from_env,
            env_token,
            env_server_url,
            transport,
            engine,
            filter: ListFilter {
                limit: LIST_INITIAL_LIMIT,
                ..ListFilter::default()
            },
            open_id: None,
            sync_state,
            pending_sync_at: None,
            next_periodic: Instant::now() + interval,
            retry_attempt: 0,
            retry_at: None,
        }
    }

    fn emit(&self, event: Event) {
        let _ = self.events.send(event);
        if let Some(ctx) = &self.repaint {
            ctx.request_repaint();
        }
    }

    fn run(&mut self, rx: Receiver<Command>) {
        // Initial state push.
        let list = self.snapshot_list();
        let has_token = self.has_token;
        let token_from_env = self.token_from_env;
        let server_url = self.effective_server_url();
        let configured = has_token && !server_url.is_empty();
        if configured {
            self.pending_sync_at = Some(Instant::now());
        }
        let sync_state = self.sync_state.clone();
        self.emit(Event::Initialized {
            config: self.config.clone(),
            server_url,
            has_token,
            token_from_env,
            list,
            sync_state,
        });

        loop {
            let now = Instant::now();
            // Compute the next timer deadline.
            let mut deadline: Option<Instant> = Some(self.next_periodic);
            if let Some(t) = self.pending_sync_at {
                deadline = Some(deadline.map_or(t, |d| d.min(t)));
            }
            if let Some(t) = self.retry_at {
                deadline = Some(deadline.map_or(t, |d| d.min(t)));
            }
            let timeout = deadline
                .map(|d| d.saturating_duration_since(now))
                .unwrap_or(Duration::from_secs(3600))
                .max(Duration::from_millis(1));

            match rx.recv_timeout(timeout) {
                Ok(Command::Shutdown) => break,
                Ok(cmd) => {
                    if !self.handle_command(cmd) {
                        break;
                    }
                    // Drain any queued commands eagerly so a SaveNote is
                    // processed before a scheduled sync cycle starts.
                    while let Ok(cmd) = rx.try_recv() {
                        if !self.handle_command(cmd) {
                            return;
                        }
                    }
                }
                Err(RecvTimeoutError::Timeout) => {}
                Err(RecvTimeoutError::Disconnected) => break,
            }

            let now = Instant::now();
            let interval = Duration::from_secs(self.config.effective_sync_interval_sec());
            if now >= self.next_periodic {
                self.next_periodic = now + interval;
                self.request_sync_now();
            }
            if let Some(at) = self.retry_at {
                if now >= at {
                    self.retry_at = None;
                    self.request_sync_now();
                }
            }
            let due = self.pending_sync_at.map(|t| now >= t).unwrap_or(false);
            if due {
                self.pending_sync_at = None;
                self.run_sync_cycle();
            }
        }
    }

    fn handle_command(&mut self, cmd: Command) -> bool {
        match cmd {
            Command::Shutdown => return false,
            Command::SetFilter(filter) => {
                let mut filter = filter;
                let default_limit = LIST_INITIAL_LIMIT;
                filter.limit = filter.limit.clamp(default_limit, LIST_MAX_LIMIT);
                self.filter = filter;
                self.emit_list();
            }
            Command::LoadMore => {
                let new_limit = (self.filter.limit + LIST_STEP).min(LIST_MAX_LIMIT);
                if new_limit != self.filter.limit {
                    self.filter.limit = new_limit;
                    self.emit_list();
                }
            }
            Command::OpenNote(id) => {
                log::debug!("worker OpenNote {id}");
                self.open_id = Some(id.clone());
                let note = match self.engine.get_note(&id) {
                    Ok(n) => n,
                    Err(err) => {
                        self.emit(Event::Error {
                            message: err.to_string(),
                        });
                        None
                    }
                };
                self.emit(Event::NoteLoaded { id, note });
            }
            Command::CreateNote(input) => match self.engine.create_note(&input) {
                Ok(note) => {
                    self.pending_sync_at = Some(Instant::now() + SYNC_AFTER_SAVE);
                    self.emit(Event::NoteCreated { note });
                    self.emit_list();
                }
                Err(err) => self.emit(Event::Error {
                    message: err.to_string(),
                }),
            },
            Command::SaveNote { id, input } => match self.engine.update_note(&id, &input) {
                Ok(note) => {
                    self.pending_sync_at = Some(Instant::now() + SYNC_AFTER_SAVE);
                    self.emit(Event::NoteSaved {
                        note,
                        deleted: false,
                    });
                    self.emit_list();
                }
                Err(err) => self.emit(Event::Error {
                    message: err.to_string(),
                }),
            },
            Command::DeleteNote(id) => match self.engine.delete_note(&id) {
                Ok(()) => {
                    if self.open_id.as_deref() == Some(id.as_str()) {
                        self.open_id = None;
                    }
                    self.pending_sync_at = Some(Instant::now() + SYNC_AFTER_SAVE);
                    self.emit(Event::NoteDeleted { id });
                    self.emit_list();
                }
                Err(err) => self.emit(Event::Error {
                    message: err.to_string(),
                }),
            },
            Command::SyncNow => {
                self.retry_attempt = 0;
                self.retry_at = None;
                self.request_sync_now();
            }
            Command::TestConnection { server_url, token } => {
                let result = self.test_connection(&server_url, token.as_deref());
                self.emit(result);
            }
            Command::SaveSettings {
                server_url,
                token,
                sync_interval_sec,
                theme,
            } => {
                self.save_settings(server_url, token, sync_interval_sec, theme);
            }
            Command::SetTheme(theme) => {
                self.config.theme = theme;
                if let Err(err) = self.config.save(&self.paths.config_path()) {
                    self.emit(Event::Error {
                        message: format!("保存显示设置失败：{err}"),
                    });
                }
            }
            Command::QuickOpen { query } => {
                let params = ListParams::new().limit(2000);
                let items = match self.engine.list_notes(&params) {
                    Ok(notes) => {
                        let q = query.trim().to_lowercase();
                        notes
                            .into_iter()
                            .filter(|n| q.is_empty() || n.title.to_lowercase().contains(&q))
                            .take(50)
                            .map(|n| QuickOpenItem {
                                id: n.id,
                                title: if n.title.trim().is_empty() {
                                    "未命名笔记".to_string()
                                } else {
                                    n.title
                                },
                                folder: n.folder,
                            })
                            .collect()
                    }
                    Err(_) => Vec::new(),
                };
                self.emit(Event::QuickOpenResults { query, items });
            }
        }
        true
    }

    fn effective_server_url(&self) -> String {
        if !self.config.server_url.trim().is_empty() {
            self.config.server_url.clone()
        } else if let Ok(v) = std::env::var(ENV_SERVER_URL) {
            v.trim().to_string()
        } else {
            self.env_server_url.clone().unwrap_or_default()
        }
    }

    fn effective_token(&self) -> Option<String> {
        if self.has_token {
            // Re-resolve to pick up env token / keychain.
            let env = self.env_token.as_deref();
            return resolve_token(None, env, self.token_store.as_ref())
                .ok()
                .flatten()
                .or_else(|| {
                    if self.token_from_env {
                        self.env_token.clone()
                    } else {
                        None
                    }
                });
        }
        None
    }

    fn snapshot_list(&self) -> ListSnapshot {
        let params = self.filter.to_params();
        let (notes, facets, status) = match (
            self.engine.list_notes(&params),
            self.engine.facets(),
            self.engine.status(),
        ) {
            (Ok(notes), Ok(facets), Ok(status)) => (notes, facets, status),
            (Err(err), _, _) | (_, Err(err), _) | (_, _, Err(err)) => {
                log::warn!("worker list query failed: {err}");
                (
                    Vec::new(),
                    Facets::default(),
                    self.engine.status().unwrap_or(SyncStatus {
                        cursor: None,
                        last_sync_at: None,
                        needs_bootstrap: true,
                        pending_outbox: 0,
                        live_notes: 0,
                        total_notes: 0,
                        fts_enabled: false,
                    }),
                )
            }
        };
        let limit = self.filter.limit;
        let has_more = notes.len() >= limit as usize
            && limit < LIST_MAX_LIMIT
            && status.live_notes > notes.len() as i64;
        ListSnapshot {
            notes,
            facets,
            status,
            limit,
            has_more,
        }
    }

    fn emit_list(&self) {
        self.emit(Event::List {
            list: self.snapshot_list(),
        });
    }

    fn request_sync_now(&mut self) {
        let configured = self.has_token && !self.effective_server_url().is_empty();
        if !configured {
            self.sync_state = SyncState::NotConfigured;
            self.emit(Event::SyncState {
                state: self.sync_state.clone(),
            });
            return;
        }
        self.sync_state = SyncState::Syncing;
        self.emit(Event::SyncState {
            state: self.sync_state.clone(),
        });
        self.run_sync_cycle();
    }

    fn run_sync_cycle(&mut self) {
        if !self.has_token || self.effective_server_url().is_empty() {
            self.sync_state = SyncState::NotConfigured;
            self.emit(Event::SyncState {
                state: self.sync_state.clone(),
            });
            return;
        }
        // Ensure the transport has the latest credentials.
        self.reconfigure_client();
        self.sync_state = SyncState::Syncing;
        self.emit(Event::SyncState {
            state: self.sync_state.clone(),
        });

        match self.engine.sync_once() {
            Ok(report) => {
                self.retry_attempt = 0;
                self.retry_at = None;
                self.sync_state = SyncState::Idle;
                let notices = report
                    .notices
                    .iter()
                    .map(|n| match n {
                        SyncNotice::ConflictCopyCreated { copy_title, .. } => {
                            Notice::ConflictCopy {
                                title: copy_title.clone(),
                            }
                        }
                        SyncNotice::RemoteKeptOverLocalDelete { .. } => {
                            Notice::RemoteKeptOverLocalDelete
                        }
                        SyncNotice::BootstrapMerged {
                            copies_created,
                            local_only_requeued,
                            ..
                        } => Notice::BootstrapMerged {
                            copies: *copies_created,
                            local_only: *local_only_requeued,
                        },
                    })
                    .collect();
                if !report.complete {
                    // More work remains: schedule an immediate follow-up cycle.
                    self.pending_sync_at = Some(Instant::now());
                }
                self.emit(Event::SyncState {
                    state: self.sync_state.clone(),
                });
                self.emit(Event::SyncDone {
                    notices,
                    complete: report.complete,
                    error: None,
                });
                self.emit_list();
                // The sync cycle may have changed the open note (remote edit,
                // remote delete, conflict resolution): tell the UI to reload.
                if let Some(id) = self.open_id.clone() {
                    if let Ok(note) = self.engine.get_note(&id) {
                        let note = note.filter(|n| !n.deleted);
                        self.emit(Event::NoteLoaded { id, note });
                    }
                }
            }
            Err(err) => {
                let message = err.to_string();
                let retryable = err.is_retryable();
                if err.is_auth() {
                    self.sync_state = SyncState::AuthError(message.clone());
                    self.retry_at = None;
                } else if err.is_blocking() {
                    self.sync_state = SyncState::Blocked(message.clone());
                    self.retry_at = None;
                } else if retryable {
                    self.retry_attempt = self.retry_attempt.saturating_add(1);
                    let delay = match err.retry_after() {
                        Some(d) => d,
                        None => backoff_delay_with_jitter(self.retry_attempt, jitter()),
                    };
                    let at = Instant::now() + delay;
                    self.retry_at = Some(at);
                    let secs = at.saturating_duration_since(Instant::now()).as_secs();
                    self.sync_state = SyncState::Retrying {
                        message: message.clone(),
                        attempt: self.retry_attempt,
                        next_in_secs: secs,
                    };
                } else {
                    self.sync_state = SyncState::Blocked(message.clone());
                    self.retry_at = None;
                }
                self.emit(Event::SyncState {
                    state: self.sync_state.clone(),
                });
                self.emit(Event::SyncDone {
                    notices: Vec::new(),
                    complete: false,
                    error: Some(message),
                });
                self.emit_list();
            }
        }
    }

    fn reconfigure_client(&self) {
        let server = self.effective_server_url();
        let token = self.effective_token();
        let client = build_client(&server, token.as_deref());
        let mut guard = self
            .transport
            .client
            .lock()
            .unwrap_or_else(|e| e.into_inner());
        *guard = client;
    }

    fn test_connection(&self, server_url: &str, token: Option<&str>) -> Event {
        let server = match normalize_server_url(server_url) {
            Ok(s) => s,
            Err(err) => {
                return Event::ConnectionTested {
                    ok: false,
                    message: err.to_string(),
                }
            }
        };
        let resolved = match token.map(str::trim).filter(|t| !t.is_empty()) {
            Some(t) => Some(t.to_string()),
            None => self.effective_token(),
        };
        let Some(token) = resolved else {
            return Event::ConnectionTested {
                ok: false,
                message: "请先填写访问令牌".into(),
            };
        };
        match Client::new(&server, &token) {
            Ok(client) => match client.get_meta() {
                Ok(meta) => Event::ConnectionTested {
                    ok: true,
                    message: format!(
                        "连接成功 · 服务端 {} · API {} · latest_seq {}",
                        if meta.version.is_empty() {
                            "?"
                        } else {
                            &meta.version
                        },
                        if meta.api_version.is_empty() {
                            "?"
                        } else {
                            &meta.api_version
                        },
                        meta.latest_seq
                    ),
                },
                Err(err) => Event::ConnectionTested {
                    ok: false,
                    message: format!("连接失败：{err}"),
                },
            },
            Err(err) => Event::ConnectionTested {
                ok: false,
                message: format!("无法创建客户端：{err}"),
            },
        }
    }

    fn save_settings(
        &mut self,
        server_url: String,
        token: Option<String>,
        sync_interval_sec: u64,
        theme: Option<String>,
    ) {
        let normalized = if server_url.trim().is_empty() {
            String::new()
        } else {
            match normalize_server_url(&server_url) {
                Ok(u) => u,
                Err(err) => {
                    self.emit(Event::Error {
                        message: format!("服务器地址无效：{err}"),
                    });
                    return;
                }
            }
        };
        let new_token = token.as_deref().map(str::trim).filter(|t| !t.is_empty());
        if let Some(t) = new_token {
            if let Err(err) = self.token_store.save(t) {
                self.emit(Event::Error {
                    message: format!("保存令牌失败：{err}"),
                });
                return;
            }
            self.has_token = true;
        }
        if !self.has_token && self.env_token.is_some() {
            self.has_token = true;
        }
        self.config.server_url = normalized;
        if sync_interval_sec >= 1 {
            self.config.sync_interval_sec = sync_interval_sec;
        }
        if let Some(t) = theme {
            self.config.theme = if t.is_empty() { None } else { Some(t) };
        }
        if let Err(err) = self.config.save(&self.paths.config_path()) {
            self.emit(Event::Error {
                message: format!("保存设置失败：{err}"),
            });
            return;
        }
        self.retry_attempt = 0;
        self.retry_at = None;
        let configured = self.has_token && !self.effective_server_url().is_empty();
        self.sync_state = if configured {
            SyncState::Idle
        } else {
            SyncState::NotConfigured
        };
        let has_token = self.has_token;
        self.emit(Event::SettingsSaved {
            config: self.config.clone(),
            has_token,
        });
        self.emit(Event::SyncState {
            state: self.sync_state.clone(),
        });
        if configured {
            self.pending_sync_at = Some(Instant::now());
        }
        self.emit_list();
    }
}

fn jitter() -> f64 {
    use std::time::{SystemTime, UNIX_EPOCH};
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.subsec_nanos())
        .unwrap_or(0);
    (nanos % 1000) as f64 / 1000.0
}

fn build_client(server_url: &str, token: Option<&str>) -> Option<Arc<Client>> {
    let server = normalize_server_url(server_url).ok()?;
    let token = token?.trim();
    if token.is_empty() {
        return None;
    }
    Client::new(&server, token).ok().map(Arc::new)
}

fn open_store(paths: &AppPaths) -> inote_core::Result<LocalStore> {
    paths.ensure_data_dir()?;
    LocalStore::open(&paths.db_path())
}

/// Empty token store used only to detect whether the env override was active.
struct EmptyTokenStore;
impl TokenStore for EmptyTokenStore {
    fn load(&self) -> inote_core::Result<Option<String>> {
        Ok(None)
    }
    fn save(&self, _token: &str) -> inote_core::Result<()> {
        Ok(())
    }
    fn delete(&self) -> inote_core::Result<()> {
        Ok(())
    }
}
