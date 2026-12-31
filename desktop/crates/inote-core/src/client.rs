//! Blocking HTTP client for the inote sync API (`docs/api.md` §8) and its
//! transport abstraction.
//!
//! The engine only talks to the server through the [`Transport`] trait, which
//! lets tests plug in an in-memory fake server. [`Client`] is the real
//! implementation built on `reqwest::blocking` + rustls (no OpenSSL system
//! dependency).
//!
//! Security notes:
//! * the bearer token is only ever placed in the `Authorization` header;
//! * redirects are disabled so the token is never forwarded to another host;
//! * neither requests nor errors include note bodies or the token.

use std::time::Duration;

use reqwest::header::{HeaderMap, RETRY_AFTER};
use reqwest::StatusCode;
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::config::normalize_server_url;
use crate::error::{Error, Result};
use crate::models::Note;

/// Default TCP/TLS connect timeout (`docs/architecture.md` §5.2).
pub const DEFAULT_CONNECT_TIMEOUT: Duration = Duration::from_secs(5);
/// Default total request timeout (`docs/architecture.md` §5.2).
pub const DEFAULT_REQUEST_TIMEOUT: Duration = Duration::from_secs(20);

const API_PREFIX: &str = "/api/v1";

/// `GET /api/v1/meta` response. Unknown fields are ignored for forward
/// compatibility; only the fields the desktop needs are modelled.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct ServerMeta {
    #[serde(default)]
    pub version: String,
    #[serde(default)]
    pub api_version: String,
    #[serde(default)]
    pub server_time: String,
    #[serde(default)]
    pub latest_seq: i64,
}

/// `GET /api/v1/sync/bootstrap` response.
#[derive(Debug, Clone, Default, PartialEq, Deserialize)]
pub struct BootstrapResponse {
    pub cursor: i64,
    #[serde(default)]
    pub server_time: String,
    #[serde(default)]
    pub notes: Vec<Note>,
}

/// One entry of a pull page.
#[derive(Debug, Clone, PartialEq, Deserialize)]
pub struct Change {
    pub seq: i64,
    pub note: Note,
}

/// `GET /api/v1/sync/pull` response.
#[derive(Debug, Clone, Default, PartialEq, Deserialize)]
pub struct PullResponse {
    #[serde(default)]
    pub changes: Vec<Change>,
    pub next_cursor: i64,
    #[serde(default)]
    pub has_more: bool,
    #[serde(default)]
    pub latest_seq: i64,
    #[serde(default)]
    pub server_time: String,
}

/// One push operation in `POST /api/v1/sync/push` (`docs/api.md` §8.3).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct PushOp {
    pub op_id: String,
    pub note_id: String,
    pub base_revision: i64,
    pub deleted: bool,
    #[serde(default)]
    pub title: String,
    #[serde(default)]
    pub body: String,
    #[serde(default)]
    pub folder: String,
    #[serde(default)]
    pub tags: Vec<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum PushStatus {
    Applied,
    Conflict,
}

/// Per-op push result. `note` is the server state after the operation
/// (`applied`) or the current server state (`conflict`, `None` when absent).
#[derive(Debug, Clone, PartialEq, Deserialize)]
pub struct PushResult {
    pub op_id: String,
    pub note_id: String,
    pub status: PushStatus,
    #[serde(default)]
    pub note: Option<Note>,
}

/// `POST /api/v1/sync/push` response.
#[derive(Debug, Clone, Default, PartialEq, Deserialize)]
pub struct PushResponse {
    #[serde(default)]
    pub results: Vec<PushResult>,
    #[serde(default)]
    pub latest_seq: i64,
    #[serde(default)]
    pub server_time: String,
}

#[derive(Debug, Serialize)]
struct PushRequest<'a> {
    ops: &'a [PushOp],
}

/// Transport abstraction for the sync engine.
///
/// Implementations must be safe to share across threads; the engine is
/// single-threaded but the trait is object-safe and `Send + Sync` so it can
/// live inside a UI worker thread and test fakes.
pub trait Transport: Send + Sync {
    /// Server capabilities and limits.
    fn get_meta(&self) -> Result<ServerMeta>;
    /// Consistent snapshot of all live notes plus the cursor at snapshot time.
    fn get_bootstrap(&self) -> Result<BootstrapResponse>;
    /// Up to `limit` changes with `seq > cursor`, ascending.
    fn get_pull(&self, cursor: i64, limit: u32) -> Result<PullResponse>;
    /// Push a batch of operations (1..=100, unique op_id/note_id).
    fn post_push(&self, ops: &[PushOp]) -> Result<PushResponse>;
}

/// Configuration for [`Client`].
#[derive(Clone, PartialEq, Eq)]
pub struct ClientConfig {
    pub base_url: String,
    pub token: String,
    pub connect_timeout: Duration,
    pub request_timeout: Duration,
}

impl std::fmt::Debug for ClientConfig {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        // Never print the token.
        f.debug_struct("ClientConfig")
            .field("base_url", &self.base_url)
            .field("token", &"<redacted>")
            .field("connect_timeout", &self.connect_timeout)
            .field("request_timeout", &self.request_timeout)
            .finish()
    }
}

impl ClientConfig {
    /// Defaults: 5s connect timeout, 20s total request timeout.
    pub fn new(base_url: impl Into<String>, token: impl Into<String>) -> Self {
        ClientConfig {
            base_url: base_url.into(),
            token: token.into(),
            connect_timeout: DEFAULT_CONNECT_TIMEOUT,
            request_timeout: DEFAULT_REQUEST_TIMEOUT,
        }
    }

    /// Override timeouts (used by tests).
    pub fn with_timeouts(mut self, connect: Duration, request: Duration) -> Self {
        self.connect_timeout = connect;
        self.request_timeout = request;
        self
    }
}

/// Real HTTP transport. `Clone` shares the underlying connection pool.
#[derive(Clone)]
pub struct Client {
    http: reqwest::blocking::Client,
    base_url: String,
    token: String,
}

impl std::fmt::Debug for Client {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        // Never print the token.
        f.debug_struct("Client")
            .field("base_url", &self.base_url)
            .field("token", &"<redacted>")
            .finish()
    }
}

impl Client {
    /// Create a client with the default timeouts.
    pub fn new(base_url: &str, token: &str) -> Result<Self> {
        Self::with_config(ClientConfig::new(base_url, token))
    }

    /// Create a client from an explicit configuration.
    pub fn with_config(config: ClientConfig) -> Result<Self> {
        let base_url = normalize_server_url(&config.base_url)?;
        let http = reqwest::blocking::Client::builder()
            .connect_timeout(config.connect_timeout)
            .timeout(config.request_timeout)
            // Never follow redirects: the bearer token must not leak to a
            // different host, and a misconfigured URL should fail loudly.
            .redirect(reqwest::redirect::Policy::none())
            .build()
            .map_err(|e| Error::Network(format!("failed to build HTTP client: {e}")))?;
        Ok(Client {
            http,
            base_url,
            token: config.token,
        })
    }

    /// Normalized base URL this client talks to (no trailing slash).
    pub fn base_url(&self) -> &str {
        &self.base_url
    }

    fn url(&self, path: &str) -> String {
        format!("{}{}{}", self.base_url, API_PREFIX, path)
    }

    fn get(&self, path: &str, query: &[(&str, String)]) -> Result<reqwest::blocking::Response> {
        let mut req = self
            .http
            .get(self.url(path))
            .bearer_auth(&self.token)
            .header(reqwest::header::ACCEPT, "application/json");
        if !query.is_empty() {
            req = req.query(query);
        }
        let resp = req.send().map_err(map_reqwest_error)?;
        check_status(resp)
    }

    fn post_json<B: Serialize>(&self, path: &str, body: &B) -> Result<reqwest::blocking::Response> {
        let resp = self
            .http
            .post(self.url(path))
            .bearer_auth(&self.token)
            .header(reqwest::header::ACCEPT, "application/json")
            .json(body)
            .send()
            .map_err(map_reqwest_error)?;
        check_status(resp)
    }

    fn decode<T: DeserializeOwned>(resp: reqwest::blocking::Response, what: &str) -> Result<T> {
        let bytes = resp.bytes().map_err(map_reqwest_error)?;
        serde_json::from_slice(&bytes)
            .map_err(|e| Error::Protocol(format!("invalid JSON in {what} response: {e}")))
    }
}

impl Transport for Client {
    fn get_meta(&self) -> Result<ServerMeta> {
        let resp = self.get("/meta", &[])?;
        Self::decode(resp, "meta")
    }

    fn get_bootstrap(&self) -> Result<BootstrapResponse> {
        let resp = self.get("/sync/bootstrap", &[])?;
        Self::decode(resp, "bootstrap")
    }

    fn get_pull(&self, cursor: i64, limit: u32) -> Result<PullResponse> {
        let query = [("cursor", cursor.to_string()), ("limit", limit.to_string())];
        let resp = self.get("/sync/pull", &query)?;
        Self::decode(resp, "pull")
    }

    fn post_push(&self, ops: &[PushOp]) -> Result<PushResponse> {
        let body = PushRequest { ops };
        let resp = self.post_json("/sync/push", &body)?;
        Self::decode(resp, "push")
    }
}

fn map_reqwest_error(err: reqwest::Error) -> Error {
    if err.is_timeout() {
        Error::Network("request timed out".to_string())
    } else if err.is_connect() {
        Error::Network("could not connect to server".to_string())
    } else {
        // `err` never contains headers, so the bearer token cannot leak here.
        Error::Network(err.to_string())
    }
}

/// Error envelope from `docs/api.md` §3.
#[derive(Debug, Deserialize)]
struct ErrorEnvelope {
    #[serde(default)]
    error: ErrorBody,
}

#[derive(Debug, Default, Deserialize)]
struct ErrorBody {
    #[serde(default)]
    code: String,
    #[serde(default)]
    message: String,
    #[serde(default)]
    details: Option<Value>,
}

fn check_status(resp: reqwest::blocking::Response) -> Result<reqwest::blocking::Response> {
    if resp.status().is_success() {
        return Ok(resp);
    }
    Err(map_http_error(resp))
}

fn parse_retry_after(headers: &HeaderMap) -> Option<Duration> {
    let raw = headers.get(RETRY_AFTER)?.to_str().ok()?;
    let secs: u64 = raw.trim().parse().ok()?;
    Some(Duration::from_secs(secs))
}

/// Map a non-2xx response to the error taxonomy. Consumes the response body.
fn map_http_error(resp: reqwest::blocking::Response) -> Error {
    let status = resp.status();
    let retry_after = parse_retry_after(resp.headers());
    let bytes = resp.bytes().unwrap_or_default();
    let envelope: Option<ErrorEnvelope> = serde_json::from_slice(&bytes).ok();
    let (code, message, details) = match envelope {
        Some(env) => (env.error.code, env.error.message, env.error.details),
        None => (String::new(), String::new(), None),
    };
    let code = if code.is_empty() {
        format!("http_{}", status.as_u16())
    } else {
        code
    };
    let message = if message.is_empty() {
        status
            .canonical_reason()
            .unwrap_or("server error")
            .to_string()
    } else {
        message
    };

    match status {
        StatusCode::UNAUTHORIZED | StatusCode::FORBIDDEN => Error::Auth { message },
        StatusCode::CONFLICT if code == "cursor_invalid" => Error::CursorInvalid {
            latest_seq: latest_seq_from(&details),
        },
        StatusCode::GONE if code == "cursor_expired" => Error::CursorExpired {
            latest_seq: latest_seq_from(&details),
        },
        StatusCode::TOO_MANY_REQUESTS => Error::RateLimited { retry_after },
        _ => Error::Server {
            status: status.as_u16(),
            code,
            message,
            retry_after,
        },
    }
}

fn latest_seq_from(details: &Option<Value>) -> i64 {
    details
        .as_ref()
        .and_then(|d| d.get("latest_seq"))
        .and_then(Value::as_i64)
        .unwrap_or(0)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn retry_after_parsing() {
        let mut headers = HeaderMap::new();
        headers.insert(RETRY_AFTER, "12".parse().expect("header"));
        assert_eq!(parse_retry_after(&headers), Some(Duration::from_secs(12)));
        headers.insert(RETRY_AFTER, "soon".parse().expect("header"));
        assert_eq!(parse_retry_after(&headers), None);
        assert_eq!(parse_retry_after(&HeaderMap::new()), None);
    }

    #[test]
    fn push_op_wire_shape() {
        let op = PushOp {
            op_id: "op".into(),
            note_id: "note".into(),
            base_revision: 0,
            deleted: false,
            title: "t".into(),
            body: "b".into(),
            folder: "f".into(),
            tags: vec!["x".into()],
        };
        let v = serde_json::to_value(&op).expect("json");
        assert_eq!(v["op_id"], "op");
        assert_eq!(v["note_id"], "note");
        assert_eq!(v["base_revision"], 0);
        assert_eq!(v["deleted"], false);
        assert_eq!(v["tags"], serde_json::json!(["x"]));
        let back: PushOp = serde_json::from_value(v).expect("back");
        assert_eq!(back, op);
    }

    #[test]
    fn push_result_status_deserialization() {
        let applied: PushResult =
            serde_json::from_str(r#"{"op_id":"o","note_id":"n","status":"applied","note":null}"#)
                .expect("applied");
        assert_eq!(applied.status, PushStatus::Applied);
        assert!(applied.note.is_none());
        let conflict: PushResult =
            serde_json::from_str(r#"{"op_id":"o","note_id":"n","status":"conflict","note":null}"#)
                .expect("conflict");
        assert_eq!(conflict.status, PushStatus::Conflict);
        let unknown = serde_json::from_str::<PushResult>(
            r#"{"op_id":"o","note_id":"n","status":"weird","note":null}"#,
        );
        assert!(
            unknown.is_err(),
            "unknown status must be rejected as malformed"
        );
    }

    #[test]
    fn client_rejects_invalid_base_urls_and_normalizes_trailing_slash() {
        assert!(Client::new("ftp://example.com", "t").is_err());
        assert!(Client::new("not a url", "t").is_err());
        let client = Client::new(" https://example.com/ ", "super-secret-token").expect("client");
        assert_eq!(client.base_url(), "https://example.com");
        // Debug output must never contain the token.
        let debug = format!("{client:?}");
        assert!(!debug.contains("super-secret-token"));
        assert!(debug.contains("<redacted>"));
    }
}
