//! Configuration, data-directory layout and token storage.
//!
//! * `config.json` holds **non-sensitive** settings only (`server_url`,
//!   `sync_interval_sec`, UI preferences, forward-compatible unknown keys).
//! * The access token lives in the OS credential store (macOS Keychain,
//!   service `inote`, account `sync-token`) behind the [`TokenStore`] trait.
//!   CLI/tests can override it with `INOTE_TOKEN` or an in-memory store.
//! * The token is never written to `config.json` and never logged.

use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::sync::Mutex;

use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::error::{Error, Result};

/// Directory name under the platform data dir (`~/Library/Application Support/inote` on macOS).
pub const APP_DIR_NAME: &str = "inote";
/// Local SQLite database file inside the data directory.
pub const DB_FILE_NAME: &str = "inote.db";
/// Non-sensitive settings file inside the data directory.
pub const CONFIG_FILE_NAME: &str = "config.json";
/// Rolling log directory inside the data directory.
pub const LOGS_DIR_NAME: &str = "logs";

/// Default periodic sync interval (`docs/sync-protocol.md` §5).
pub const DEFAULT_SYNC_INTERVAL_SEC: u64 = 60;
/// Minimum accepted sync interval; 0 in a config file is treated as "default".
pub const MIN_SYNC_INTERVAL_SEC: u64 = 1;

/// Operation-name constants for the macOS Keychain entry.
pub const KEYCHAIN_SERVICE: &str = "inote";
pub const KEYCHAIN_ACCOUNT: &str = "sync-token";

/// Environment variable overrides used by the CLI and tests.
pub const ENV_TOKEN: &str = "INOTE_TOKEN";
pub const ENV_DATA_DIR: &str = "INOTE_DATA_DIR";
pub const ENV_SERVER_URL: &str = "INOTE_SERVER_URL";

fn default_sync_interval_sec() -> u64 {
    DEFAULT_SYNC_INTERVAL_SEC
}

fn is_sensitive_key(key: &str) -> bool {
    let lower = key.to_ascii_lowercase();
    matches!(
        lower.as_str(),
        "token"
            | "access_token"
            | "auth_token"
            | "refresh_token"
            | "password"
            | "secret"
            | "authorization"
    ) || lower.contains("token")
}

/// Non-sensitive desktop configuration (`config.json`).
///
/// Unknown keys are preserved in `prefs` so newer versions can add UI/editor
/// preferences without breaking older ones reading the same file.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct AppConfig {
    /// Base URL of the inote server, normalized (no trailing slash). Empty = not configured.
    #[serde(default)]
    pub server_url: String,
    /// Periodic sync interval in seconds.
    #[serde(default = "default_sync_interval_sec")]
    pub sync_interval_sec: u64,
    /// Optional UI theme preference for the app (e.g. `light` / `dark` / `system`).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub theme: Option<String>,
    /// Forward-compatible non-sensitive preferences (editor mode, window state, ...).
    #[serde(flatten)]
    pub prefs: BTreeMap<String, Value>,
}

impl Default for AppConfig {
    fn default() -> Self {
        AppConfig {
            server_url: String::new(),
            sync_interval_sec: DEFAULT_SYNC_INTERVAL_SEC,
            theme: None,
            prefs: BTreeMap::new(),
        }
    }
}

impl AppConfig {
    /// Load `config.json`. A missing file yields the default configuration.
    /// Unknown keys are preserved; sensitive-looking keys (e.g. `token`) are
    /// dropped defensively and never re-saved.
    pub fn load(path: &Path) -> Result<AppConfig> {
        match std::fs::read_to_string(path) {
            Ok(text) => Self::from_json_str(&text),
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => Ok(AppConfig::default()),
            Err(err) => Err(Error::Io(err)),
        }
    }

    /// Parse configuration JSON (see [`AppConfig::load`]).
    pub fn from_json_str(text: &str) -> Result<AppConfig> {
        let mut config: AppConfig = serde_json::from_str(text)
            .map_err(|e| Error::Config(format!("invalid config.json: {e}")))?;
        config.sanitize();
        Ok(config)
    }

    /// Save atomically with owner-only permissions (0600 on Unix).
    pub fn save(&self, path: &Path) -> Result<()> {
        let mut clean = self.clone();
        clean.sanitize();
        if clean.server_url.is_empty() {
            // Allow an explicitly empty (unconfigured) value on disk.
        } else {
            clean.server_url = normalize_server_url(&clean.server_url)?;
        }
        let text = serde_json::to_string_pretty(&clean)?;
        if let Some(parent) = path.parent() {
            ensure_private_dir(parent)?;
        }
        write_private_file(path, text.as_bytes())
    }

    /// Validate and store a server URL in normalized form.
    pub fn set_server_url(&mut self, raw: &str) -> Result<()> {
        self.server_url = normalize_server_url(raw)?;
        Ok(())
    }

    /// Effective sync interval in seconds (never zero).
    pub fn effective_sync_interval_sec(&self) -> u64 {
        self.sync_interval_sec.max(MIN_SYNC_INTERVAL_SEC)
    }

    fn sanitize(&mut self) {
        self.prefs.retain(|k, _| !is_sensitive_key(k));
        self.server_url = self.server_url.trim().to_string();
        if self.sync_interval_sec == 0 {
            self.sync_interval_sec = DEFAULT_SYNC_INTERVAL_SEC;
        }
    }
}

/// Validate and normalize a server base URL.
///
/// Accepts only `http://` and `https://` URLs with a host, no credentials,
/// no query and no fragment. Trailing slashes are removed so API paths can be
/// appended directly. Path prefixes (reverse-proxy subpaths) are preserved.
pub fn normalize_server_url(raw: &str) -> Result<String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Err(Error::Config("server_url is empty".to_string()));
    }
    let mut parsed =
        url::Url::parse(trimmed).map_err(|e| Error::Config(format!("invalid server_url: {e}")))?;
    match parsed.scheme() {
        "http" | "https" => {}
        other => {
            return Err(Error::Config(format!(
                "server_url must use http or https (got {other})"
            )))
        }
    }
    if parsed.host_str().map(str::is_empty).unwrap_or(true) {
        return Err(Error::Config("server_url is missing a host".to_string()));
    }
    if !parsed.username().is_empty() || parsed.password().is_some() {
        return Err(Error::Config(
            "server_url must not embed credentials".to_string(),
        ));
    }
    if parsed.query().is_some() || parsed.fragment().is_some() {
        return Err(Error::Config(
            "server_url must not contain a query string or fragment".to_string(),
        ));
    }
    let trimmed_path = parsed.path().trim_end_matches('/').to_string();
    parsed.set_path(&trimmed_path);
    let mut out = parsed.to_string();
    while out.ends_with('/') {
        out.pop();
    }
    Ok(out)
}

/// Resolve the default data directory.
///
/// macOS: `~/Library/Application Support/inote` (via `directories::BaseDirs`).
/// Other platforms: `directories::ProjectDirs` data dir for `inote`.
pub fn default_data_dir() -> Result<PathBuf> {
    #[cfg(target_os = "macos")]
    {
        let base = directories::BaseDirs::new()
            .ok_or_else(|| Error::Config("cannot determine home directory".to_string()))?;
        Ok(base.data_dir().join(APP_DIR_NAME))
    }
    #[cfg(not(target_os = "macos"))]
    {
        let dirs = directories::ProjectDirs::from("", "", APP_DIR_NAME)
            .ok_or_else(|| Error::Config("cannot determine data directory".to_string()))?;
        Ok(dirs.data_dir().to_path_buf())
    }
}

/// File layout inside a data directory.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AppPaths {
    data_dir: PathBuf,
}

impl AppPaths {
    /// Wrap an explicit data directory (overrides for tests and the CLI).
    pub fn new(data_dir: impl Into<PathBuf>) -> Self {
        AppPaths {
            data_dir: data_dir.into(),
        }
    }

    /// Platform default data directory.
    pub fn default_paths() -> Result<Self> {
        Ok(AppPaths::new(default_data_dir()?))
    }

    pub fn data_dir(&self) -> &Path {
        &self.data_dir
    }

    pub fn db_path(&self) -> PathBuf {
        self.data_dir.join(DB_FILE_NAME)
    }

    pub fn config_path(&self) -> PathBuf {
        self.data_dir.join(CONFIG_FILE_NAME)
    }

    pub fn logs_dir(&self) -> PathBuf {
        self.data_dir.join(LOGS_DIR_NAME)
    }

    /// Create the data directory with owner-only permissions (0700 on Unix).
    pub fn ensure_data_dir(&self) -> Result<()> {
        ensure_private_dir(&self.data_dir)
    }

    /// Create the logs directory with owner-only permissions.
    pub fn ensure_logs_dir(&self) -> Result<()> {
        ensure_private_dir(&self.logs_dir())
    }

    /// Load `config.json` from this data directory (default if missing).
    pub fn load_config(&self) -> Result<AppConfig> {
        AppConfig::load(&self.config_path())
    }
}

/// Create a directory (and parents), restricted to the current user on Unix.
pub fn ensure_private_dir(dir: &Path) -> Result<()> {
    #[cfg(unix)]
    {
        use std::os::unix::fs::DirBuilderExt;
        if !dir.exists() {
            std::fs::DirBuilder::new()
                .recursive(true)
                .mode(0o700)
                .create(dir)?;
        }
        // Enforce owner-only access even if the directory pre-existed.
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(dir, std::fs::Permissions::from_mode(0o700))?;
    }
    #[cfg(not(unix))]
    {
        std::fs::create_dir_all(dir)?;
    }
    Ok(())
}

/// Write a file atomically (temp file + rename) with 0600 permissions on Unix.
pub fn write_private_file(path: &Path, bytes: &[u8]) -> Result<()> {
    use std::io::Write;

    let parent = path
        .parent()
        .ok_or_else(|| Error::Config(format!("path has no parent: {}", path.display())))?;
    let file_name = path
        .file_name()
        .and_then(|n| n.to_str())
        .ok_or_else(|| Error::Config(format!("invalid file name: {}", path.display())))?;
    let tmp = parent.join(format!(".{file_name}.tmp"));

    let mut options = std::fs::OpenOptions::new();
    options.write(true).create(true).truncate(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    let mut file = options.open(&tmp)?;
    file.write_all(bytes)?;
    file.sync_all()?;
    drop(file);
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&tmp, std::fs::Permissions::from_mode(0o600))?;
    }
    std::fs::rename(&tmp, path)?;
    Ok(())
}

/// Storage for the access token. Implementations must never log the token.
pub trait TokenStore: Send + Sync {
    /// Return the stored token, or `None` when no token is stored.
    fn load(&self) -> Result<Option<String>>;
    /// Store (or replace) the token.
    fn save(&self, token: &str) -> Result<()>;
    /// Remove the stored token. Succeeds if none was stored.
    fn delete(&self) -> Result<()>;
}

/// OS credential store: macOS Keychain entry (service `inote`, account
/// `sync-token`); on Windows the Credential Manager; other platforms have no
/// configured backend (the `INOTE_TOKEN` environment override still works).
#[derive(Debug, Clone, Copy, Default)]
pub struct KeychainTokenStore;

impl KeychainTokenStore {
    pub fn new() -> Self {
        KeychainTokenStore
    }

    fn entry() -> Result<keyring::Entry> {
        keyring::Entry::new(KEYCHAIN_SERVICE, KEYCHAIN_ACCOUNT)
            .map_err(|e| Error::Keychain(e.to_string()))
    }
}

impl TokenStore for KeychainTokenStore {
    fn load(&self) -> Result<Option<String>> {
        let entry = Self::entry()?;
        match entry.get_password() {
            Ok(secret) => Ok(Some(secret)),
            Err(keyring::Error::NoEntry) => Ok(None),
            Err(e) => Err(Error::Keychain(e.to_string())),
        }
    }

    fn save(&self, token: &str) -> Result<()> {
        let trimmed = token.trim();
        if trimmed.is_empty() {
            return Err(Error::validation("token", "token must not be empty"));
        }
        let entry = Self::entry()?;
        entry
            .set_password(trimmed)
            .map_err(|e| Error::Keychain(e.to_string()))
    }

    fn delete(&self) -> Result<()> {
        let entry = Self::entry()?;
        match entry.delete_credential() {
            Ok(()) => Ok(()),
            Err(keyring::Error::NoEntry) => Ok(()),
            Err(e) => Err(Error::Keychain(e.to_string())),
        }
    }
}

/// In-memory token store for tests and ephemeral CLI use. Never touches the
/// real Keychain.
#[derive(Debug, Default)]
pub struct MemoryTokenStore {
    token: Mutex<Option<String>>,
}

impl MemoryTokenStore {
    pub fn new(token: Option<&str>) -> Self {
        MemoryTokenStore {
            token: Mutex::new(token.map(ToOwned::to_owned)),
        }
    }

    /// Current in-memory token (test helper).
    pub fn peek(&self) -> Option<String> {
        self.token.lock().unwrap_or_else(|e| e.into_inner()).clone()
    }
}

impl TokenStore for MemoryTokenStore {
    fn load(&self) -> Result<Option<String>> {
        Ok(self.token.lock().unwrap_or_else(|e| e.into_inner()).clone())
    }

    fn save(&self, token: &str) -> Result<()> {
        let trimmed = token.trim();
        if trimmed.is_empty() {
            return Err(Error::validation("token", "token must not be empty"));
        }
        *self.token.lock().unwrap_or_else(|e| e.into_inner()) = Some(trimmed.to_string());
        Ok(())
    }

    fn delete(&self) -> Result<()> {
        *self.token.lock().unwrap_or_else(|e| e.into_inner()) = None;
        Ok(())
    }
}

/// Resolve the effective token: explicit value (CLI flag) > environment
/// variable value > [`TokenStore`] (Keychain). Empty/whitespace values are
/// treated as absent.
pub fn resolve_token(
    explicit: Option<&str>,
    env_value: Option<&str>,
    store: &dyn TokenStore,
) -> Result<Option<String>> {
    for value in [explicit, env_value].into_iter().flatten() {
        let trimmed = value.trim();
        if !trimmed.is_empty() {
            return Ok(Some(trimmed.to_string()));
        }
    }
    store.load()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn server_url_normalization() {
        assert_eq!(
            normalize_server_url("  http://127.0.0.1:8080/  ").expect("url"),
            "http://127.0.0.1:8080"
        );
        assert_eq!(
            normalize_server_url("https://notes.example.com/inote///").expect("url"),
            "https://notes.example.com/inote"
        );
        assert_eq!(
            normalize_server_url("https://notes.example.com").expect("url"),
            "https://notes.example.com"
        );
        assert!(normalize_server_url("").is_err());
        assert!(normalize_server_url("   ").is_err());
        assert!(normalize_server_url("ftp://example.com").is_err());
        assert!(normalize_server_url("example.com:8080").is_err());
        assert!(normalize_server_url("http://").is_err());
        assert!(normalize_server_url("https://example.com/?x=1").is_err());
        assert!(normalize_server_url("https://example.com/#frag").is_err());
        assert!(normalize_server_url("https://user:pass@example.com").is_err());
        // IPv6 loopback keeps its brackets and port.
        assert_eq!(
            normalize_server_url("http://[::1]:8080/").expect("url"),
            "http://[::1]:8080"
        );
    }

    #[test]
    fn config_defaults_and_roundtrip() {
        let dir = tempfile::tempdir().expect("tempdir");
        let paths = AppPaths::new(dir.path());
        let cfg = paths.load_config().expect("default config");
        assert_eq!(cfg.server_url, "");
        assert_eq!(cfg.sync_interval_sec, DEFAULT_SYNC_INTERVAL_SEC);
        assert_eq!(cfg.effective_sync_interval_sec(), 60);

        let mut cfg = cfg;
        cfg.set_server_url(" http://localhost:8080/ ").expect("url");
        cfg.theme = Some("dark".into());
        cfg.prefs
            .insert("editor_mode".into(), serde_json::json!("split"));
        cfg.save(&paths.config_path()).expect("save");

        let loaded = paths.load_config().expect("load");
        assert_eq!(loaded.server_url, "http://localhost:8080");
        assert_eq!(loaded.theme.as_deref(), Some("dark"));
        assert_eq!(
            loaded.prefs.get("editor_mode"),
            Some(&serde_json::json!("split"))
        );

        // Existing file permissions are owner-only.
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(paths.config_path())
                .expect("meta")
                .permissions()
                .mode()
                & 0o777;
            assert_eq!(mode, 0o600);
        }
    }

    #[test]
    fn config_preserves_unknown_prefs_and_drops_sensitive_keys() {
        let text = r#"{
            "server_url": "https://notes.example.com/",
            "sync_interval_sec": 0,
            "theme": "light",
            "editor_mode": "split",
            "future_nested": {"a": [1, 2, 3]},
            "token": "must-not-be-kept",
            "access_token": "must-not-be-kept",
            "my_api_token": "must-not-be-kept"
        }"#;
        let cfg = AppConfig::from_json_str(text).expect("parse");
        assert_eq!(cfg.server_url, "https://notes.example.com/");
        assert_eq!(cfg.sync_interval_sec, DEFAULT_SYNC_INTERVAL_SEC);
        assert_eq!(
            cfg.prefs.get("editor_mode"),
            Some(&serde_json::json!("split"))
        );
        assert_eq!(
            cfg.prefs.get("future_nested"),
            Some(&serde_json::json!({"a": [1, 2, 3]}))
        );
        assert!(!cfg.prefs.contains_key("token"));
        assert!(!cfg.prefs.contains_key("access_token"));
        assert!(!cfg.prefs.contains_key("my_api_token"));
        assert!(!cfg.prefs.keys().any(|k| k.contains("token")));

        let dir = tempfile::tempdir().expect("tempdir");
        let path = dir.path().join("config.json");
        cfg.save(&path).expect("save");
        let on_disk = std::fs::read_to_string(&path).expect("read");
        assert!(!on_disk.contains("must-not-be-kept"));
        // Save normalizes the server_url.
        let reloaded = AppConfig::load(&path).expect("load");
        assert_eq!(reloaded.server_url, "https://notes.example.com");
    }

    #[test]
    fn invalid_config_json_is_reported() {
        let err = AppConfig::from_json_str("{not json").expect_err("invalid");
        assert!(err.to_string().contains("invalid config.json"));
    }

    #[test]
    fn data_dir_layout_and_permissions() {
        let dir = tempfile::tempdir().expect("tempdir");
        let data = dir.path().join("nested").join("inote");
        let paths = AppPaths::new(&data);
        paths.ensure_data_dir().expect("create");
        paths.ensure_logs_dir().expect("logs");
        assert_eq!(paths.db_path(), data.join("inote.db"));
        assert_eq!(paths.config_path(), data.join("config.json"));
        assert_eq!(paths.logs_dir(), data.join("logs"));
        assert!(paths.logs_dir().is_dir());
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = std::fs::metadata(&data).expect("meta").permissions().mode() & 0o777;
            assert_eq!(mode, 0o700);
        }
        // Default path ends with the app directory name.
        let default = default_data_dir().expect("default dir");
        assert_eq!(
            default.file_name().and_then(|n| n.to_str()),
            Some(APP_DIR_NAME)
        );
    }

    #[test]
    fn memory_token_store_crud() {
        let store = MemoryTokenStore::new(None);
        assert_eq!(store.load().expect("load"), None);
        store.save("  secret-token  ").expect("save");
        assert_eq!(store.load().expect("load").as_deref(), Some("secret-token"));
        assert_eq!(store.peek().as_deref(), Some("secret-token"));
        assert!(store.save("   ").is_err());
        store.delete().expect("delete");
        assert_eq!(store.load().expect("load"), None);
        store.delete().expect("delete idempotent");
    }

    #[test]
    fn resolve_token_precedence() {
        let store = MemoryTokenStore::new(Some("from-store"));
        assert_eq!(
            resolve_token(Some(" from-flag "), Some("from-env"), &store)
                .expect("resolve")
                .as_deref(),
            Some("from-flag")
        );
        assert_eq!(
            resolve_token(None, Some("from-env"), &store)
                .expect("resolve")
                .as_deref(),
            Some("from-env")
        );
        assert_eq!(
            resolve_token(None, Some("  "), &store)
                .expect("resolve")
                .as_deref(),
            Some("from-store")
        );
        assert_eq!(
            resolve_token(None, None, &store)
                .expect("resolve")
                .as_deref(),
            Some("from-store")
        );
        let empty = MemoryTokenStore::new(None);
        assert_eq!(resolve_token(None, None, &empty).expect("resolve"), None);
        assert_eq!(
            resolve_token(Some(""), Some(""), &empty).expect("resolve"),
            None
        );
    }
}
