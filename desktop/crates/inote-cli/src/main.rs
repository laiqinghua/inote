//! `inote-cli` — headless sync, diagnostics and E2E helper for the inote
//! desktop core. It never talks to a UI and never writes the token to disk.

use std::path::PathBuf;
use std::process::ExitCode;
use std::sync::Arc;

use clap::{Parser, Subcommand};
use inote_core::{
    normalize_server_url, resolve_token, AppConfig, AppPaths, Client, KeychainTokenStore,
    ListParams, LocalStore, NoteInput, SyncEngine, SystemClock, TokenStore,
};

#[derive(Debug, Parser)]
#[command(
    name = "inote-cli",
    version,
    about = "Headless sync / diagnostics / E2E helper for inote",
    long_about = "Operates directly on the local inote database. Use `sync-once` to run one sync cycle against the server."
)]
struct Cli {
    /// Data directory (defaults to INOTE_DATA_DIR or the platform data dir).
    #[arg(long, global = true, env = "INOTE_DATA_DIR")]
    data_dir: Option<PathBuf>,

    /// Server base URL override (defaults to INOTE_SERVER_URL or config.json).
    #[arg(long, global = true, env = "INOTE_SERVER_URL")]
    server: Option<String>,

    /// Access token override (defaults to INOTE_TOKEN or the OS keychain).
    #[arg(long, global = true, env = "INOTE_TOKEN", hide_env_values = true)]
    token: Option<String>,

    /// Log level for stderr diagnostics (never logs tokens or note bodies).
    #[arg(long, global = true, default_value = "warn")]
    log_level: String,

    #[command(subcommand)]
    command: Command,
}

#[derive(Debug, Subcommand)]
enum Command {
    /// Run one sync cycle (bootstrap/pull/push) and print the report as JSON.
    SyncOnce {
        /// Retry budget for retryable errors (network, 5xx, 429); 0 = one attempt.
        #[arg(long, default_value_t = 0)]
        retries: u32,
        /// Don't sleep between retries (useful for scripts/tests).
        #[arg(long, default_value_t = false)]
        no_sleep: bool,
    },
    /// Print local sync status as JSON (never prints the token).
    ShowStatus,
    /// Local note operations (they do not touch the network).
    Notes {
        #[command(subcommand)]
        command: NotesCommand,
    },
}

#[derive(Debug, Subcommand)]
enum NotesCommand {
    /// List live local notes.
    List {
        /// Search query (literal substring over title/body).
        #[arg(long, short = 'q')]
        query: Option<String>,
        /// Exact folder filter (empty string = uncategorized).
        #[arg(long)]
        folder: Option<String>,
        /// Exact tag filter.
        #[arg(long)]
        tag: Option<String>,
        #[arg(long, default_value_t = 50)]
        limit: u32,
        #[arg(long, default_value_t = 0)]
        offset: u32,
    },
    /// Get one local note by ID.
    Get { id: String },
    /// Create a local note (queued for push).
    Create {
        #[arg(long, default_value = "")]
        title: String,
        #[arg(long, default_value = "")]
        body: String,
        /// Read the body from a UTF-8 file instead of --body.
        #[arg(long, conflicts_with = "body")]
        body_file: Option<PathBuf>,
        #[arg(long, default_value = "")]
        folder: String,
        /// Tag (repeatable).
        #[arg(long = "tag")]
        tags: Vec<String>,
    },
    /// Update an existing local note (full replace; omitted fields keep current values).
    Update {
        id: String,
        #[arg(long)]
        title: Option<String>,
        #[arg(long)]
        body: Option<String>,
        #[arg(long, conflicts_with = "body")]
        body_file: Option<PathBuf>,
        #[arg(long)]
        folder: Option<String>,
        /// Replace tags with this list (repeatable).
        #[arg(long = "tag")]
        tags: Vec<String>,
        /// Clear tags (keeps other fields unless also specified).
        #[arg(long, default_value_t = false)]
        clear_tags: bool,
    },
    /// Delete a local note (removes never-synced notes, tombstones synced ones).
    Delete { id: String },
}

fn main() -> ExitCode {
    let cli = Cli::parse();
    init_logging(&cli.log_level);
    match run(cli) {
        Ok(code) => code,
        Err(err) => {
            eprintln!("inote-cli: {err}");
            ExitCode::from(1)
        }
    }
}

fn init_logging(level: &str) {
    let level = match level.to_ascii_lowercase().as_str() {
        "off" | "none" => log::LevelFilter::Off,
        "error" => log::LevelFilter::Error,
        "warn" | "warning" => log::LevelFilter::Warn,
        "info" => log::LevelFilter::Info,
        "debug" => log::LevelFilter::Debug,
        "trace" => log::LevelFilter::Trace,
        _ => log::LevelFilter::Warn,
    };
    let _ = env_logger::Builder::new()
        .filter_level(level)
        .format_timestamp_secs()
        .try_init();
}

fn resolve_paths(data_dir: Option<PathBuf>) -> inote_core::Result<AppPaths> {
    match data_dir {
        Some(dir) => Ok(AppPaths::new(dir)),
        None => AppPaths::default_paths(),
    }
}

fn resolve_server(explicit: Option<&str>, config: &AppConfig) -> inote_core::Result<String> {
    let raw = match explicit {
        Some(value) if !value.trim().is_empty() => value,
        _ => config.server_url.as_str(),
    };
    if raw.trim().is_empty() {
        return Err(inote_core::Error::Config(
            "server URL is not configured (use --server/INOTE_SERVER_URL or set server_url in config.json)"
                .to_string(),
        ));
    }
    normalize_server_url(raw)
}

fn resolve_cli_token(cli_token: Option<&str>) -> inote_core::Result<String> {
    let env_token = std::env::var(inote_core::ENV_TOKEN).ok();
    // Configure the keychain store lazily: resolve_token only touches it when
    // neither the flag nor the environment variable provided a token.
    let keychain = KeychainTokenStore::new();
    let store: &dyn TokenStore = &keychain;
    match resolve_token(cli_token, env_token.as_deref(), store)? {
        Some(token) => Ok(token),
        None => Err(inote_core::Error::NoToken),
    }
}

fn print_json<T: serde::Serialize>(value: &T) -> inote_core::Result<()> {
    let text = serde_json::to_string(value)?;
    println!("{text}");
    Ok(())
}

fn open_store(paths: &AppPaths) -> inote_core::Result<LocalStore> {
    paths.ensure_data_dir()?;
    LocalStore::open(&paths.db_path())
}

fn build_engine(
    paths: &AppPaths,
    server: Option<&str>,
    token: Option<&str>,
) -> inote_core::Result<SyncEngine> {
    let config = paths.load_config()?;
    let server_url = resolve_server(server, &config)?;
    let token = resolve_cli_token(token)?;
    let store = open_store(paths)?;
    let client = Client::new(&server_url, &token)?;
    Ok(SyncEngine::new(
        store,
        Arc::new(client),
        Arc::new(SystemClock),
    ))
}

fn run(cli: Cli) -> inote_core::Result<ExitCode> {
    let paths = resolve_paths(cli.data_dir)?;
    match cli.command {
        Command::SyncOnce { retries, no_sleep } => {
            let mut engine = build_engine(&paths, cli.server.as_deref(), cli.token.as_deref())?;
            let report = if retries == 0 {
                engine.sync_once()?
            } else {
                let policy = inote_core::RetryPolicy::new(retries.saturating_add(1));
                if no_sleep {
                    engine.sync_once_with_retry(&policy, &mut |_| {})?
                } else {
                    engine.sync_once_with_retry(&policy, &mut |d| {
                        log::info!("retrying sync after {:?}", d);
                        std::thread::sleep(d);
                    })?
                }
            };
            print_json(&report)?;
            Ok(ExitCode::SUCCESS)
        }
        Command::ShowStatus => {
            let config = paths.load_config()?;
            let server_url = cli
                .server
                .as_deref()
                .filter(|s| !s.trim().is_empty())
                .map(normalize_server_url)
                .transpose()?
                .unwrap_or_else(|| config.server_url.clone());
            let store = open_store(&paths)?;
            let status = store.sync_status()?;
            let out = serde_json::json!({
                "data_dir": paths.data_dir().to_string_lossy(),
                "server_url": server_url,
                "sync": status,
            });
            print_json(&out)?;
            Ok(ExitCode::SUCCESS)
        }
        Command::Notes { command } => run_notes(&paths, command),
    }
}

fn run_notes(paths: &AppPaths, command: NotesCommand) -> inote_core::Result<ExitCode> {
    let clock = SystemClock;
    let mut store = open_store(paths)?;
    match command {
        NotesCommand::List {
            query,
            folder,
            tag,
            limit,
            offset,
        } => {
            let mut params = ListParams::new().limit(limit).offset(offset);
            if let Some(q) = query {
                params = params.query(q);
            }
            if let Some(f) = folder {
                params = params.folder(f);
            }
            if let Some(t) = tag {
                params = params.tag(t);
            }
            let notes = store.list_notes(&params)?;
            print_json(&notes)?;
        }
        NotesCommand::Get { id } => match store.get_live_note(&id)? {
            Some(note) => print_json(&note)?,
            None => {
                eprintln!("inote-cli: note not found: {id}");
                return Ok(ExitCode::from(4));
            }
        },
        NotesCommand::Create {
            title,
            body,
            body_file,
            folder,
            tags,
        } => {
            let body = read_body(body, body_file)?;
            let input = NoteInput {
                title,
                body,
                folder,
                tags,
            };
            let note = store.create_note(&input, &clock)?;
            print_json(&note)?;
        }
        NotesCommand::Update {
            id,
            title,
            body,
            body_file,
            folder,
            tags,
            clear_tags,
        } => {
            let current = store.get_live_note(&id)?.ok_or_else(|| {
                inote_core::Error::NotFound(format!("{id} (not found or deleted)"))
            })?;
            let body = match (body, body_file) {
                (Some(_), Some(_)) => {
                    return Err(inote_core::Error::validation(
                        "body",
                        "--body and --body-file are mutually exclusive",
                    ))
                }
                (Some(b), None) => b,
                (None, Some(path)) => read_body(String::new(), Some(path))?,
                (None, None) => current.body.clone(),
            };
            let input = NoteInput {
                title: title.unwrap_or(current.title),
                body,
                folder: folder.unwrap_or(current.folder),
                tags: if clear_tags {
                    Vec::new()
                } else if !tags.is_empty() {
                    tags
                } else {
                    current.tags
                },
            };
            let note = store.update_note(&id, &input, &clock)?;
            print_json(&note)?;
        }
        NotesCommand::Delete { id } => {
            store.delete_note(&id, &clock)?;
            print_json(&serde_json::json!({ "deleted": id }))?;
        }
    }
    Ok(ExitCode::SUCCESS)
}

fn read_body(body: String, body_file: Option<PathBuf>) -> inote_core::Result<String> {
    match body_file {
        Some(path) => std::fs::read_to_string(&path).map_err(inote_core::Error::Io),
        None => Ok(body),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use clap::CommandFactory;

    #[test]
    fn cli_definition_is_valid() {
        Cli::command().debug_assert();
    }

    #[test]
    fn parses_sync_once_with_global_overrides() {
        let cli = Cli::try_parse_from([
            "inote-cli",
            "--data-dir",
            "/tmp/inote-data",
            "--server",
            "http://127.0.0.1:8080/",
            "--token",
            "secret",
            "sync-once",
            "--retries",
            "2",
            "--no-sleep",
        ])
        .expect("parse");
        assert_eq!(cli.data_dir, Some(PathBuf::from("/tmp/inote-data")));
        assert_eq!(cli.server.as_deref(), Some("http://127.0.0.1:8080/"));
        assert_eq!(cli.token.as_deref(), Some("secret"));
        match cli.command {
            Command::SyncOnce { retries, no_sleep } => {
                assert_eq!(retries, 2);
                assert!(no_sleep);
            }
            other => panic!("unexpected command: {other:?}"),
        }
    }

    #[test]
    fn parses_notes_create_with_repeated_tags_and_body_file() {
        let cli = Cli::try_parse_from([
            "inote-cli",
            "notes",
            "create",
            "--title",
            "T",
            "--body-file",
            "/tmp/body.md",
            "--folder",
            "work",
            "--tag",
            "a",
            "--tag",
            "#b",
        ])
        .expect("parse");
        match cli.command {
            Command::Notes {
                command:
                    NotesCommand::Create {
                        title,
                        body,
                        body_file,
                        folder,
                        tags,
                    },
            } => {
                assert_eq!(title, "T");
                assert!(body.is_empty());
                assert_eq!(body_file, Some(PathBuf::from("/tmp/body.md")));
                assert_eq!(folder, "work");
                assert_eq!(tags, vec!["a", "#b"]);
            }
            other => panic!("unexpected command: {other:?}"),
        }
    }

    #[test]
    fn rejects_conflicting_body_and_body_file() {
        assert!(Cli::try_parse_from([
            "inote-cli",
            "notes",
            "create",
            "--body",
            "x",
            "--body-file",
            "/tmp/body.md"
        ])
        .is_err());
    }

    #[test]
    fn show_status_and_help_parse() {
        let cli = Cli::try_parse_from(["inote-cli", "show-status"]).expect("parse");
        assert!(matches!(cli.command, Command::ShowStatus));
        assert!(Cli::try_parse_from(["inote-cli", "--help"]).is_err());
    }

    #[test]
    fn missing_server_url_is_a_clear_config_error() {
        let config = AppConfig::default();
        let err = resolve_server(None, &config).expect_err("must fail");
        assert!(matches!(err, inote_core::Error::Config(_)));
        // Explicit empty value falls back to config; non-empty wins and normalizes.
        assert_eq!(
            resolve_server(Some("http://localhost:8080/"), &config).expect("url"),
            "http://localhost:8080"
        );
        let configured = AppConfig {
            server_url: "http://127.0.0.1:9000".into(),
            ..AppConfig::default()
        };
        assert_eq!(
            resolve_server(None, &configured).expect("url"),
            "http://127.0.0.1:9000"
        );
    }

    #[test]
    fn read_body_prefers_file_when_given() {
        let dir = tempfile::tempdir().expect("tempdir");
        let path = dir.path().join("body.md");
        std::fs::write(&path, "# 标题\n中文正文").expect("write");
        let body = read_body("ignored".into(), Some(path.clone())).expect("read");
        assert_eq!(body, "# 标题\n中文正文");
        assert_eq!(read_body("inline".into(), None).expect("inline"), "inline");
        assert!(read_body(String::new(), Some(dir.path().join("missing.md"))).is_err());
    }

    #[test]
    fn resolve_paths_uses_explicit_data_dir_or_platform_default() {
        let explicit = resolve_paths(Some(PathBuf::from("/tmp/x"))).expect("explicit");
        assert_eq!(explicit.data_dir(), std::path::Path::new("/tmp/x"));
        let default = resolve_paths(None).expect("default");
        assert!(default.data_dir().ends_with("inote"));
    }
}
