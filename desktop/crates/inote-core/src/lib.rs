//! # inote-core
//!
//! Headless desktop core for `inote`: models, local SQLite store, outbox,
//! blocking HTTP client, sync engine and configuration. No UI dependencies.
//!
//! ## Threading model for the UI worker (architecture §5.2 / protocol §13)
//!
//! The future `inote-app` worker thread owns everything here; the UI thread
//! only sends commands and receives events.
//!
//! ```no_run
//! use std::sync::Arc;
//! use inote_core::{AppPaths, Client, Clock, LocalStore, NoteInput, SyncEngine, SystemClock};
//!
//! # fn main() -> inote_core::Result<()> {
//! let paths = AppPaths::default_paths()?;
//! paths.ensure_data_dir()?;
//! let store = LocalStore::open(&paths.db_path())?;
//! let client = Client::new("https://notes.example.com", "access-token")?;
//! let mut engine = SyncEngine::new(store, Arc::new(client), Arc::new(SystemClock));
//!
//! // Local commands (fast, never touch the network):
//! let note = engine.create_note(&NoteInput::new("Hello").body("# Hello"))?;
//! engine.update_note(&note.id, &NoteInput::new("Hello 2").body("updated"))?;
//!
//! // One sync cycle (blocking network I/O; run on the worker thread):
//! let report = engine.sync_once()?;
//! for notice in &report.notices {
//!     // surface conflict copies as non-blocking toasts
//!     eprintln!("notice: {notice:?}");
//! }
//!
//! // Status for the status bar / CLI:
//! let status = engine.status()?;
//! assert_eq!(status.pending_outbox, 0);
//! # Ok(())
//! # }
//! ```
//!
//! * [`LocalStore`] is single-writer (`&mut self` for mutations) and is not
//!   meant to be shared; `LocalStore::inflight` state only lives in memory.
//! * [`SyncEngine::sync_once`] is synchronous; while it blocks on HTTP the
//!   worker cannot process commands on the same thread. Tests can simulate
//!   edits made "during flight" with
//!   [`SyncEngine::set_before_push_apply_hook`].
//! * For automatic sync retry, call [`SyncEngine::sync_once_with_retry`] with
//!   a [`RetryPolicy`] and a sleeper, or use [`backoff_delay`] directly in the
//!   worker's scheduler.
//! * Configuration: [`AppPaths`] / [`AppConfig`] for `config.json`; the token
//!   is obtained from a [`TokenStore`] ([`KeychainTokenStore`] in the app,
//!   [`MemoryTokenStore`] in tests) or the `INOTE_TOKEN` environment variable
//!   via [`resolve_token`].

pub mod client;
pub mod clock;
pub mod config;
pub mod db;
pub mod error;
pub mod models;
pub mod outbox;
pub mod retry;
pub mod sync;

// Re-exported so integration tests and embedders can validate/parse note and
// op identifiers with exactly the same UUID crate version.
pub use uuid;

pub use client::{
    BootstrapResponse, Change, Client, ClientConfig, PushOp, PushResponse, PushResult, PushStatus,
    ServerMeta, Transport,
};
pub use clock::{format_utc, Clock, ManualClock, SystemClock};
pub use config::{
    default_data_dir, normalize_server_url, resolve_token, AppConfig, AppPaths, KeychainTokenStore,
    MemoryTokenStore, TokenStore, ENV_DATA_DIR, ENV_SERVER_URL, ENV_TOKEN,
};
pub use db::{Facet, Facets, ListParams, LocalStore, SyncStatus};
pub use error::{Error, Result};
pub use models::{
    conflict_copy_suffix, conflict_copy_title, normalize_content, normalize_fields,
    normalize_folder, normalize_tag, normalize_title, LocalNote, Note, NoteFields, NoteInput,
    BODY_MAX_BYTES, FOLDER_MAX_CHARS, PULL_LIMIT_DEFAULT, PULL_LIMIT_MAX, PUSH_BATCH_MAX,
    TAG_MAX_CHARS, TAG_MAX_COUNT, TITLE_MAX_CHARS, UNTITLED_TITLE,
};
pub use outbox::{new_note_id, new_op_id, OutboxRow, OutboxSnapshot};
pub use retry::{
    backoff_delay, backoff_delay_with_jitter, RetryPolicy, RETRY_BASE_DELAY, RETRY_MAX_DELAY,
};
pub use sync::{
    BeforePushApplyHook, SyncEngine, SyncNotice, SyncOptions, SyncReport,
    MAX_PUSH_BATCHES_PER_CYCLE, MAX_ROUNDS,
};
