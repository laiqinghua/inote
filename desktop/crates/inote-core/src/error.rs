//! Error taxonomy for `inote-core`.
//!
//! Classification follows sync-protocol §5 / §12:
//! * authentication (401/403): stop automatic sync, keep data, ask for a new token;
//! * retryable (network, timeout, 5xx, 429): keep outbox and cursor, retry with backoff;
//! * blocking (400/413): client bug or incompatible server, keep data, do not loop;
//! * cursor reset (`cursor_invalid` / `cursor_expired`): run bootstrap conservative merge.
//!
//! Error messages never contain the access token or note bodies. Server error
//! messages are included for diagnostics only.

use std::time::Duration;

/// Result alias used throughout the crate.
pub type Result<T> = std::result::Result<T, Error>;

/// All errors produced by `inote-core`.
#[derive(Debug, thiserror::Error)]
pub enum Error {
    /// Invalid or missing configuration / on-disk layout problems.
    #[error("config error: {0}")]
    Config(String),

    /// SQLite failure.
    #[error("database error: {0}")]
    Db(#[from] rusqlite::Error),

    /// File system failure.
    #[error("io error: {0}")]
    Io(#[from] std::io::Error),

    /// JSON (de)serialization failure of local data.
    #[error("json error: {0}")]
    Json(#[from] serde_json::Error),

    /// Client-side validation failure (mirrors server field rules).
    #[error("validation failed ({field}): {message}")]
    Validation { field: String, message: String },

    /// Note does not exist locally (or is a tombstone where a live note is required).
    #[error("note not found: {0}")]
    NotFound(String),

    /// 401/403 from the server. Non-retryable; requires the user to fix the token.
    #[error("authentication failed: {message}")]
    Auth { message: String },

    /// 429 from the server. Retry after `retry_after` (or the normal backoff).
    #[error("rate limited by server")]
    RateLimited { retry_after: Option<Duration> },

    /// 409 `cursor_invalid`: the local cursor is ahead of the server (server rollback).
    #[error("cursor is ahead of server latest_seq ({latest_seq})")]
    CursorInvalid { latest_seq: i64 },

    /// 410 `cursor_expired`: reserved for future change-log compaction.
    #[error("cursor is older than the retained change log (latest_seq {latest_seq})")]
    CursorExpired { latest_seq: i64 },

    /// Non-2xx server response that is not one of the special cases above.
    #[error("server error (HTTP {status}, {code}): {message}")]
    Server {
        status: u16,
        code: String,
        message: String,
        retry_after: Option<Duration>,
    },

    /// Network-level failure (DNS, connect, TLS, timeout, connection reset).
    #[error("network error: {0}")]
    Network(String),

    /// Malformed or unexpected response from the server.
    #[error("protocol error: {0}")]
    Protocol(String),

    /// Token is not configured.
    #[error("no access token configured")]
    NoToken,

    /// Platform credential store failure.
    #[error("credential store error: {0}")]
    Keychain(String),
}

impl Error {
    /// Build a client-side validation error.
    pub fn validation(field: impl Into<String>, message: impl Into<String>) -> Self {
        Error::Validation {
            field: field.into(),
            message: message.into(),
        }
    }

    /// True when retrying the same operation later may succeed without any
    /// user action: network failures, timeouts, 5xx, 429. `Retry-After` is
    /// surfaced separately via [`Error::retry_after`].
    pub fn is_retryable(&self) -> bool {
        match self {
            Error::Network(_) | Error::RateLimited { .. } => true,
            Error::Server { status, .. } => *status == 429 || (500..=599).contains(status),
            _ => false,
        }
    }

    /// True when the token must be fixed before automatic sync can resume.
    pub fn is_auth(&self) -> bool {
        matches!(self, Error::Auth { .. } | Error::NoToken)
    }

    /// True for blocking protocol/validation failures (HTTP 400/413 or local
    /// validation). These must not be retried in a tight loop.
    pub fn is_blocking(&self) -> bool {
        match self {
            Error::Validation { .. } => true,
            Error::Server { status, .. } => *status == 400 || *status == 413,
            _ => false,
        }
    }

    /// True when the cursor must be reset via bootstrap (conservative merge).
    pub fn is_cursor_reset(&self) -> bool {
        matches!(
            self,
            Error::CursorInvalid { .. } | Error::CursorExpired { .. }
        )
    }

    /// Server-provided `Retry-After` delay, if any.
    pub fn retry_after(&self) -> Option<Duration> {
        match self {
            Error::RateLimited { retry_after } => *retry_after,
            Error::Server { retry_after, .. } => *retry_after,
            _ => None,
        }
    }

    /// Short machine-readable classification used in reports and logs.
    pub fn kind(&self) -> &'static str {
        match self {
            Error::Config(_) => "config",
            Error::Db(_) => "database",
            Error::Io(_) => "io",
            Error::Json(_) => "json",
            Error::Validation { .. } => "validation_failed",
            Error::NotFound(_) => "not_found",
            Error::Auth { .. } => "auth",
            Error::RateLimited { .. } => "rate_limited",
            Error::CursorInvalid { .. } => "cursor_invalid",
            Error::CursorExpired { .. } => "cursor_expired",
            Error::Server { .. } => "server",
            Error::Network(_) => "network",
            Error::Protocol(_) => "protocol",
            Error::NoToken => "no_token",
            Error::Keychain(_) => "keychain",
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn retry_classification() {
        assert!(Error::Network("timeout".into()).is_retryable());
        assert!(Error::RateLimited { retry_after: None }.is_retryable());
        assert!(Error::Server {
            status: 503,
            code: "service_unavailable".into(),
            message: "x".into(),
            retry_after: None
        }
        .is_retryable());
        assert!(!Error::Auth {
            message: "bad token".into()
        }
        .is_retryable());
        assert!(Error::Auth {
            message: "bad token".into()
        }
        .is_auth());

        let bad = Error::Server {
            status: 400,
            code: "validation_failed".into(),
            message: "bad".into(),
            retry_after: None,
        };
        assert!(!bad.is_retryable());
        assert!(bad.is_blocking());

        assert!(Error::validation("title", "too long").is_blocking());
        assert!(Error::CursorInvalid { latest_seq: 3 }.is_cursor_reset());
        assert!(Error::CursorExpired { latest_seq: 3 }.is_cursor_reset());
        assert_eq!(
            Error::RateLimited {
                retry_after: Some(Duration::from_secs(7))
            }
            .retry_after(),
            Some(Duration::from_secs(7))
        );
        assert_eq!(Error::NoToken.kind(), "no_token");
        assert!(Error::NoToken.is_auth());
    }
}
