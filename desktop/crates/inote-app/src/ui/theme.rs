//! Visual identity for the native desktop app — "ink & seal paper".
//!
//! Mirrors the Web editor palette (`server/web/src/styles/base.css`) so the
//! desktop client and the embedded Web editor read as the same product:
//! warm paper surfaces, ink-black text, a cinnabar seal accent, and Songti
//! serif headings for a calm, book-like writing workspace.
//!
//! Two complete palettes (light / dark) are built per frame from the current
//! egui theme, so following the system appearance is automatic.

use egui::epaint::Shadow;
use egui::{
    Color32, Context, CornerRadius, FontFamily, FontId, Margin, Stroke, Style, TextStyle, Theme,
    Vec2, Visuals,
};

/// The design tokens for one theme.
#[derive(Debug, Clone, Copy)]
pub struct Palette {
    pub dark: bool,
    pub sidebar_bg: Color32,
    pub list_bg: Color32,
    pub editor_bg: Color32,
    pub surface: Color32,
    pub surface_raised: Color32,
    pub surface_sunken: Color32,
    pub surface_hover: Color32,
    pub surface_active: Color32,
    pub ink: Color32,
    pub ink_strong: Color32,
    pub ink_muted: Color32,
    pub ink_faint: Color32,
    pub on_accent: Color32,
    pub border: Color32,
    pub border_strong: Color32,
    pub divider: Color32,
    pub accent: Color32,
    pub accent_hover: Color32,
    pub accent_soft: Color32,
    pub accent_line: Color32,
    pub accent_ink: Color32,
    pub ok: Color32,
    pub ok_soft: Color32,
    pub warn: Color32,
    pub warn_soft: Color32,
    pub danger: Color32,
    pub danger_soft: Color32,
    pub link: Color32,
    pub code_ink: Color32,
    pub selection: Color32,
    pub selection_strong: Color32,
    pub active_line: Color32,
    pub focus_ring: Color32,
    pub paper_bg: Color32,
    pub shadow: Color32,
}

impl Palette {
    pub fn light() -> Self {
        Palette {
            dark: false,
            sidebar_bg: Color32::from_rgb(0xea, 0xe3, 0xd5),
            list_bg: Color32::from_rgb(0xf4, 0xef, 0xe5),
            editor_bg: Color32::from_rgb(0xfb, 0xf8, 0xf1),
            surface: Color32::from_rgb(0xff, 0xfd, 0xf8),
            surface_raised: Color32::from_rgb(0xff, 0xff, 0xff),
            surface_sunken: Color32::from_rgb(0xf1, 0xeb, 0xdf),
            surface_hover: Color32::from_rgba_unmultiplied(38, 34, 28, 12),
            surface_active: Color32::from_rgba_unmultiplied(180, 67, 44, 22),
            ink: Color32::from_rgb(0x2a, 0x25, 0x1e),
            ink_strong: Color32::from_rgb(0x16, 0x13, 0x0e),
            ink_muted: Color32::from_rgb(0x6b, 0x63, 0x57),
            ink_faint: Color32::from_rgb(0x9a, 0x91, 0x82),
            on_accent: Color32::from_rgb(0xff, 0xf9, 0xf3),
            border: Color32::from_rgba_unmultiplied(38, 34, 28, 28),
            border_strong: Color32::from_rgba_unmultiplied(38, 34, 28, 52),
            divider: Color32::from_rgba_unmultiplied(38, 34, 28, 20),
            accent: Color32::from_rgb(0xb4, 0x43, 0x2c),
            accent_hover: Color32::from_rgb(0x9b, 0x35, 0x20),
            accent_soft: Color32::from_rgba_unmultiplied(180, 67, 44, 22),
            accent_line: Color32::from_rgba_unmultiplied(180, 67, 44, 82),
            accent_ink: Color32::from_rgb(0xa2, 0x3c, 0x26),
            ok: Color32::from_rgb(0x3d, 0x78, 0x54),
            ok_soft: Color32::from_rgba_unmultiplied(61, 120, 84, 28),
            warn: Color32::from_rgb(0x9a, 0x64, 0x19),
            warn_soft: Color32::from_rgba_unmultiplied(196, 137, 42, 33),
            danger: Color32::from_rgb(0xb3, 0x35, 0x2b),
            danger_soft: Color32::from_rgba_unmultiplied(179, 53, 43, 24),
            link: Color32::from_rgb(0x23, 0x60, 0x8f),
            code_ink: Color32::from_rgb(0x7d, 0x4b, 0x21),
            selection: Color32::from_rgba_unmultiplied(180, 67, 44, 44),
            selection_strong: Color32::from_rgba_unmultiplied(180, 67, 44, 78),
            active_line: Color32::from_rgba_unmultiplied(180, 67, 44, 12),
            focus_ring: Color32::from_rgba_unmultiplied(180, 67, 44, 108),
            paper_bg: Color32::from_rgb(0xff, 0xfd, 0xf7),
            shadow: Color32::from_rgba_unmultiplied(48, 36, 20, 42),
        }
    }

    pub fn dark() -> Self {
        Palette {
            dark: true,
            sidebar_bg: Color32::from_rgb(0x13, 0x12, 0x10),
            list_bg: Color32::from_rgb(0x19, 0x18, 0x15),
            editor_bg: Color32::from_rgb(0x1d, 0x1b, 0x17),
            surface: Color32::from_rgb(0x25, 0x22, 0x1d),
            surface_raised: Color32::from_rgb(0x2b, 0x28, 0x22),
            surface_sunken: Color32::from_rgb(0x17, 0x15, 0x12),
            surface_hover: Color32::from_rgba_unmultiplied(236, 229, 216, 15),
            surface_active: Color32::from_rgba_unmultiplied(224, 122, 95, 34),
            ink: Color32::from_rgb(0xe9, 0xe2, 0xd4),
            ink_strong: Color32::from_rgb(0xfa, 0xf5, 0xea),
            ink_muted: Color32::from_rgb(0xa7, 0x9d, 0x8c),
            ink_faint: Color32::from_rgb(0x78, 0x70, 0x5f),
            on_accent: Color32::from_rgb(0x1d, 0x12, 0x0d),
            border: Color32::from_rgba_unmultiplied(236, 229, 216, 26),
            border_strong: Color32::from_rgba_unmultiplied(236, 229, 216, 52),
            divider: Color32::from_rgba_unmultiplied(236, 229, 216, 18),
            accent: Color32::from_rgb(0xe0, 0x7a, 0x5f),
            accent_hover: Color32::from_rgb(0xef, 0x8d, 0x73),
            accent_soft: Color32::from_rgba_unmultiplied(224, 122, 95, 34),
            accent_line: Color32::from_rgba_unmultiplied(224, 122, 95, 92),
            accent_ink: Color32::from_rgb(0xf0, 0x9c, 0x84),
            ok: Color32::from_rgb(0x82, 0xc2, 0x97),
            ok_soft: Color32::from_rgba_unmultiplied(130, 194, 151, 34),
            warn: Color32::from_rgb(0xe2, 0xac, 0x5f),
            warn_soft: Color32::from_rgba_unmultiplied(226, 172, 95, 34),
            danger: Color32::from_rgb(0xf0, 0x8a, 0x7e),
            danger_soft: Color32::from_rgba_unmultiplied(240, 138, 126, 31),
            link: Color32::from_rgb(0x87, 0xbb, 0xe8),
            code_ink: Color32::from_rgb(0xe6, 0xbd, 0x8d),
            selection: Color32::from_rgba_unmultiplied(224, 122, 95, 72),
            selection_strong: Color32::from_rgba_unmultiplied(224, 122, 95, 108),
            active_line: Color32::from_rgba_unmultiplied(236, 229, 216, 9),
            focus_ring: Color32::from_rgba_unmultiplied(224, 122, 95, 140),
            paper_bg: Color32::from_rgb(0x22, 0x1f, 0x1a),
            shadow: Color32::from_rgba_unmultiplied(0, 0, 0, 90),
        }
    }

    pub fn for_ctx(ctx: &Context) -> Self {
        if ctx.theme() == Theme::Dark {
            Self::dark()
        } else {
            Self::light()
        }
    }

    /// Soft elevated shadow used by modals and floating panels.
    pub fn modal_shadow(&self) -> Shadow {
        Shadow {
            offset: [0, 14],
            blur: 40,
            spread: 0,
            color: if self.dark {
                Color32::from_rgba_unmultiplied(0, 0, 0, 140)
            } else {
                Color32::from_rgba_unmultiplied(48, 36, 20, 70)
            },
        }
    }
}

/// Font families registered in [`install_fonts`].
pub const UI_FONT: &str = "inote-ui";
pub const READING_FONT: &str = "inote-reading";
pub const MONO_FONT: &str = "inote-mono";

pub fn ui_family() -> FontFamily {
    FontFamily::Name(UI_FONT.into())
}
pub fn reading_family() -> FontFamily {
    FontFamily::Name(READING_FONT.into())
}
pub fn mono_family() -> FontFamily {
    FontFamily::Name(MONO_FONT.into())
}

pub fn ui_font(size: f32) -> FontId {
    FontId::new(size, ui_family())
}
pub fn reading_font(size: f32) -> FontId {
    FontId::new(size, reading_family())
}
pub fn mono_font(size: f32) -> FontId {
    FontId::new(size, mono_family())
}

/// Install the typographic scale and widget visual style for both themes.
pub fn install_style(ctx: &Context) {
    ctx.style_mut_of(Theme::Light, |style| apply_style(style, &Palette::light()));
    ctx.style_mut_of(Theme::Dark, |style| apply_style(style, &Palette::dark()));
}

fn apply_style(style: &mut Style, p: &Palette) {
    style.text_styles = [
        (TextStyle::Small, ui_font(11.5)),
        (TextStyle::Body, ui_font(13.5)),
        (TextStyle::Button, ui_font(13.5)),
        (TextStyle::Heading, ui_font(21.0)),
        (TextStyle::Monospace, mono_font(13.0)),
    ]
    .into();

    style.spacing.item_spacing = Vec2::new(8.0, 6.0);
    style.spacing.button_padding = Vec2::new(10.0, 5.0);
    style.spacing.window_margin = Margin::same(16);
    style.spacing.menu_margin = Margin::same(8);
    style.spacing.interact_size = Vec2::new(34.0, 28.0);
    style.spacing.scroll = egui::style::ScrollStyle::solid();
    style.spacing.scroll.bar_width = 8.0;
    style.spacing.scroll.floating = false;

    let mut v: Visuals = if p.dark {
        Visuals::dark()
    } else {
        Visuals::light()
    };
    v.dark_mode = p.dark;
    v.override_text_color = Some(p.ink);
    v.panel_fill = p.editor_bg;
    v.window_fill = p.surface;
    v.window_stroke = Stroke::new(1.0_f32, p.border_strong);
    v.window_corner_radius = CornerRadius::same(14);
    v.window_shadow = p.modal_shadow();
    v.popup_shadow = Shadow {
        offset: [0, 6],
        blur: 20,
        spread: 0,
        color: p.shadow,
    };
    v.menu_corner_radius = CornerRadius::same(10);
    v.faint_bg_color = p.surface_sunken;
    v.extreme_bg_color = p.surface_sunken;
    v.code_bg_color = p.surface_sunken;
    v.hyperlink_color = p.link;
    v.warn_fg_color = p.warn;
    v.error_fg_color = p.danger;
    v.selection.bg_fill = p.selection;
    v.selection.stroke = Stroke::new(1.0_f32, p.focus_ring);

    let radius = CornerRadius::same(8);
    v.widgets.noninteractive.bg_fill = p.editor_bg;
    v.widgets.noninteractive.weak_bg_fill = p.surface_sunken;
    v.widgets.noninteractive.bg_stroke = Stroke::new(1.0_f32, p.border);
    v.widgets.noninteractive.fg_stroke = Stroke::new(1.0_f32, p.ink);
    v.widgets.noninteractive.corner_radius = radius;

    v.widgets.inactive.bg_fill = p.surface_raised;
    v.widgets.inactive.weak_bg_fill = p.surface;
    v.widgets.inactive.bg_stroke = Stroke::new(1.0_f32, p.border);
    v.widgets.inactive.fg_stroke = Stroke::new(1.0_f32, p.ink);
    v.widgets.inactive.corner_radius = radius;

    v.widgets.hovered.bg_fill = p.surface_raised;
    v.widgets.hovered.weak_bg_fill = p.surface_hover;
    v.widgets.hovered.bg_stroke = Stroke::new(1.0_f32, p.border_strong);
    v.widgets.hovered.fg_stroke = Stroke::new(1.0_f32, p.ink_strong);
    v.widgets.hovered.corner_radius = radius;

    v.widgets.active.bg_fill = p.accent_soft;
    v.widgets.active.weak_bg_fill = p.accent_soft;
    v.widgets.active.bg_stroke = Stroke::new(1.0_f32, p.accent);
    v.widgets.active.fg_stroke = Stroke::new(1.0_f32, p.accent_ink);
    v.widgets.active.corner_radius = radius;

    v.widgets.open.bg_fill = p.surface_sunken;
    v.widgets.open.weak_bg_fill = p.surface_hover;
    v.widgets.open.bg_stroke = Stroke::new(1.0_f32, p.border_strong);
    v.widgets.open.fg_stroke = Stroke::new(1.0_f32, p.ink);
    v.widgets.open.corner_radius = radius;

    style.visuals = v;
}
