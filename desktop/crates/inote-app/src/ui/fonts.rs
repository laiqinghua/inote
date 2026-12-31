//! System font loading via `fontdb`.
//!
//! No large CJK fonts are bundled. On macOS we pick the system faces used by
//! the Web editor: PingFang SC / Hiragino Sans GB for UI, Songti SC for
//! reading (headings and preview prose), SF Mono / Menlo for code. egui's
//! built-in fonts stay as fallback for Latin glyphs and emoji.

use egui::{Context, FontData, FontDefinitions, FontFamily};
use std::sync::Arc;

use super::theme::{MONO_FONT, READING_FONT, UI_FONT};

/// Candidate families in priority order per role.
const UI_SANS_CANDIDATES: &[&str] = &[
    "PingFang SC",
    "Hiragino Sans GB",
    "Heiti SC",
    "STHeiti",
    "Microsoft YaHei",
    "Noto Sans CJK SC",
    "Noto Sans SC",
    "Source Han Sans SC",
    "WenQuanYi Micro Hei",
];
const READING_SERIF_CANDIDATES: &[&str] = &[
    "Songti SC",
    "STSong",
    "Noto Serif CJK SC",
    "Noto Serif SC",
    "Source Han Serif SC",
    "SimSun",
    "Georgia",
];
const MONO_CANDIDATES: &[&str] = &[
    "SF Mono",
    "Menlo",
    "JetBrains Mono",
    "Cascadia Mono",
    "Consolas",
    "DejaVu Sans Mono",
];
const LATIN_SANS_CANDIDATES: &[&str] = &[
    "SF Pro Text",
    "Helvetica Neue",
    "Helvetica",
    "Arial",
    "Inter",
];

/// Outcome of font discovery, for logging / diagnostics.
#[derive(Debug, Clone, Default)]
pub struct FontReport {
    pub ui: Option<String>,
    pub reading: Option<String>,
    pub mono: Option<String>,
    pub latin: Option<String>,
    /// True if a CJK-capable family was found for the UI role.
    pub cjk_ok: bool,
}

pub fn install_fonts(ctx: &Context) -> FontReport {
    let mut db = fontdb::Database::new();
    db.load_system_fonts();

    // Start from egui's built-ins (Latin proportional/mono + emoji + symbols).
    let mut fonts = FontDefinitions::default();
    let default_names = fonts
        .families
        .get(&FontFamily::Proportional)
        .cloned()
        .unwrap_or_default();
    let default_mono = fonts
        .families
        .get(&FontFamily::Monospace)
        .cloned()
        .unwrap_or_default();

    let mut report = FontReport::default();

    // Latin-first UI font (keeps numerals/Latin crisp, CJK falls through).
    let latin_names = load_first(&db, LATIN_SANS_CANDIDATES, "latin-sans", &mut fonts);
    if let Some(name) = latin_names.as_ref() {
        report.latin = Some(name.clone());
    }
    let ui_names = load_first(&db, UI_SANS_CANDIDATES, "ui-cjk", &mut fonts);
    if let Some(name) = ui_names.as_ref() {
        report.ui = Some(name.clone());
        report.cjk_ok = true;
    }
    let reading_names = load_first(&db, READING_SERIF_CANDIDATES, "reading-serif", &mut fonts);
    if let Some(name) = reading_names.as_ref() {
        report.reading = Some(name.clone());
    }
    let mono_names = load_first(&db, MONO_CANDIDATES, "mono", &mut fonts);
    if let Some(name) = mono_names.as_ref() {
        report.mono = Some(name.clone());
    }

    let mut ui_chain: Vec<String> = Vec::new();
    if let Some(n) = &latin_names {
        ui_chain.push(n.clone());
    }
    if let Some(n) = &ui_names {
        ui_chain.push(n.clone());
    }
    ui_chain.extend(default_names.iter().cloned());

    let mut reading_chain: Vec<String> = Vec::new();
    if let Some(n) = &reading_names {
        reading_chain.push(n.clone());
    }
    if let Some(n) = &ui_names {
        reading_chain.push(n.clone());
    }
    reading_chain.extend(default_names.iter().cloned());

    let mut mono_chain: Vec<String> = Vec::new();
    if let Some(n) = &mono_names {
        mono_chain.push(n.clone());
    }
    mono_chain.extend(default_mono.iter().cloned());
    // CJK glyphs in code blocks fall through to the UI CJK font.
    if let Some(n) = &ui_names {
        mono_chain.push(n.clone());
    }

    fonts
        .families
        .insert(FontFamily::Name(UI_FONT.into()), ui_chain);
    fonts
        .families
        .insert(FontFamily::Name(READING_FONT.into()), reading_chain);
    fonts
        .families
        .insert(FontFamily::Name(MONO_FONT.into()), mono_chain);

    ctx.set_fonts(fonts);
    report
}

/// Load the first matching face from `candidates` into `fonts`, returning the
/// key under which it was registered.
fn load_first(
    db: &fontdb::Database,
    candidates: &[&str],
    key_prefix: &str,
    fonts: &mut FontDefinitions,
) -> Option<String> {
    for family in candidates {
        let query = fontdb::Query {
            families: &[fontdb::Family::Name(family)],
            weight: fontdb::Weight::NORMAL,
            stretch: fontdb::Stretch::Normal,
            style: fontdb::Style::Normal,
        };
        let Some(id) = db.query(&query) else {
            continue;
        };
        let face = db.face(id)?;
        let index = face.index;
        let data = db.with_face_data(id, |bytes, face_index| (bytes.to_vec(), face_index))?;
        let (bytes, face_index) = data;
        let _ = index;
        let mut font_data = FontData::from_owned(bytes);
        font_data.index = face_index;
        let key = format!("{key_prefix}:{family}");
        fonts.font_data.insert(key.clone(), Arc::new(font_data));
        return Some(key);
    }
    None
}

/// Build a `FontDefinitions` that only contains egui's built-ins, for tests or
/// headless runs without system font access.
pub fn install_builtin_fonts(ctx: &Context) {
    let mut fonts = FontDefinitions::default();
    let proportional = fonts
        .families
        .get(&FontFamily::Proportional)
        .cloned()
        .unwrap_or_default();
    let monospace = fonts
        .families
        .get(&FontFamily::Monospace)
        .cloned()
        .unwrap_or_default();
    fonts
        .families
        .insert(FontFamily::Name(UI_FONT.into()), proportional.clone());
    fonts
        .families
        .insert(FontFamily::Name(READING_FONT.into()), proportional);
    fonts
        .families
        .insert(FontFamily::Name(MONO_FONT.into()), monospace);
    ctx.set_fonts(fonts);
}
