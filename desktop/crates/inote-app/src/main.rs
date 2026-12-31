//! `inote-app` — native macOS desktop client (egui/eframe + wgpu).
#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

use std::sync::Arc;

use eframe::egui;
use inote_app::app::InoteApp;
use inote_core::{AppPaths, KeychainTokenStore, MemoryTokenStore, TokenStore};

fn init_logging() {
    let _ = env_logger::Builder::from_env(
        env_logger::Env::default().default_filter_or("info,inote_app=info,inote_core=info"),
    )
    .format_timestamp_secs()
    .try_init();
}

fn main() -> eframe::Result {
    init_logging();

    let args: Vec<String> = std::env::args().skip(1).collect();
    if args.iter().any(|a| a == "--version" || a == "-V") {
        println!("inote-app {}", env!("CARGO_PKG_VERSION"));
        return Ok(());
    }

    // Optional local smoke-test overrides (never required for normal use):
    //   --data-dir <DIR>   override the data directory
    //   --token <TOKEN>    use an in-memory token instead of the Keychain
    let mut data_dir: Option<std::path::PathBuf> = None;
    let mut mem_token: Option<String> = None;
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--data-dir" if i + 1 < args.len() => {
                data_dir = Some(std::path::PathBuf::from(&args[i + 1]));
                i += 2;
            }
            "--token" if i + 1 < args.len() => {
                mem_token = Some(args[i + 1].clone());
                i += 2;
            }
            _ => i += 1,
        }
    }

    let paths = match data_dir {
        Some(dir) => AppPaths::new(dir),
        None => match AppPaths::default_paths() {
            Ok(p) => p,
            Err(err) => {
                eprintln!("inote-app: cannot determine data directory: {err}");
                std::process::exit(1);
            }
        },
    };
    if let Err(err) = paths.ensure_data_dir() {
        eprintln!("inote-app: cannot create data directory: {err}");
        std::process::exit(1);
    }

    let token_store: Arc<dyn TokenStore> = match mem_token {
        Some(t) => Arc::new(MemoryTokenStore::new(Some(&t))),
        None => Arc::new(KeychainTokenStore::new()),
    };

    let options = eframe::NativeOptions {
        viewport: egui::ViewportBuilder::default()
            .with_title("inote")
            .with_inner_size([1240.0, 800.0])
            .with_min_inner_size([760.0, 520.0]),
        renderer: eframe::Renderer::Wgpu,
        ..Default::default()
    };

    eframe::run_native(
        "inote",
        options,
        Box::new(move |cc| {
            let app = InoteApp::new(cc, paths.clone(), token_store.clone());
            Ok(Box::new(app))
        }),
    )
}
