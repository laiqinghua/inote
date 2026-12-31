//! Native desktop client for `inote` built on `inote-core` + egui/eframe.
//!
//! The binary entry point is `src/main.rs`; this library target exists so UI
//! logic (state transitions, layout helpers, modals) can be tested headlessly
//! with `egui_kittest`.

pub mod app;
pub mod state;
pub mod ui;
pub mod worker;
