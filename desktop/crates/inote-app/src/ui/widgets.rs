//! Small shared UI primitives: buttons, chips, badges, empty states.

use egui::{
    Color32, CornerRadius, FontId, Frame, Margin, Response, RichText, Sense, Stroke, Ui, Vec2,
    WidgetInfo, WidgetType,
};

use super::theme::{ui_font, Palette};

/// A custom-painted pill button.
pub fn pill_button(
    ui: &mut Ui,
    label: &str,
    primary: bool,
    p: &Palette,
    enabled: bool,
) -> Response {
    let font = ui_font(12.5);
    let galley = ui
        .painter()
        .layout_no_wrap(label.to_string(), font, Color32::PLACEHOLDER);
    let size = Vec2::new(galley.size().x + 22.0, 28.0);
    let (rect, response) = ui.allocate_exact_size(size, Sense::click());
    let response = if enabled {
        response.on_hover_cursor(egui::CursorIcon::PointingHand)
    } else {
        response
    };
    response.widget_info(|| WidgetInfo::labeled(WidgetType::Button, enabled, label));
    let hovered = enabled && response.hovered();
    let active = enabled && response.is_pointer_button_down_on();
    let (fill, text_color, stroke) = if !enabled {
        (
            p.surface_sunken,
            p.ink_faint,
            Stroke::new(1.0_f32, p.border),
        )
    } else if primary {
        let fill = if active {
            p.accent_hover.gamma_multiply(0.92)
        } else if hovered {
            p.accent_hover
        } else {
            p.accent
        };
        (fill, p.on_accent, Stroke::NONE)
    } else {
        let fill = if active {
            p.accent_soft
        } else if hovered {
            p.surface_hover
        } else {
            p.surface_raised
        };
        let stroke = if hovered {
            Stroke::new(1.0_f32, p.border_strong)
        } else {
            Stroke::new(1.0_f32, p.border)
        };
        (fill, p.ink, stroke)
    };
    let painter = ui.painter();
    painter.rect_filled(rect, CornerRadius::same(8), fill);
    if stroke != Stroke::NONE {
        painter.rect_stroke(
            rect,
            CornerRadius::same(8),
            stroke,
            egui::StrokeKind::Inside,
        );
    }
    painter.galley(rect.center() - galley.size() / 2.0, galley, text_color);
    response
}

/// A borderless text button (toolbar action).
pub fn ghost_button(
    ui: &mut Ui,
    label: &str,
    p: &Palette,
    enabled: bool,
    selected: bool,
) -> Response {
    let font = ui_font(12.5);
    let galley = ui
        .painter()
        .layout_no_wrap(label.to_string(), font, Color32::PLACEHOLDER);
    let size = Vec2::new(galley.size().x + 16.0, 26.0);
    let (rect, response) = ui.allocate_exact_size(size, Sense::click());
    response.widget_info(|| WidgetInfo::labeled(WidgetType::Button, enabled, label));
    let hovered = enabled && response.hovered();
    let fill = if selected {
        p.accent_soft
    } else if hovered {
        p.surface_hover
    } else {
        Color32::TRANSPARENT
    };
    ui.painter().rect_filled(rect, CornerRadius::same(6), fill);
    let color = if !enabled {
        p.ink_faint
    } else if selected {
        p.accent_ink
    } else {
        p.ink_muted
    };
    ui.painter()
        .galley(rect.center() - galley.size() / 2.0, galley, color);
    if enabled {
        response.on_hover_cursor(egui::CursorIcon::PointingHand)
    } else {
        response
    }
}

/// Small rounded tag chip.
pub fn chip(ui: &mut Ui, label: &str, p: &Palette) {
    let font = ui_font(11.0);
    let galley = ui
        .painter()
        .layout_no_wrap(label.to_string(), font, Color32::PLACEHOLDER);
    let size = Vec2::new(galley.size().x + 14.0, 20.0);
    let (rect, _) = ui.allocate_exact_size(size, Sense::hover());
    ui.painter()
        .rect_filled(rect, CornerRadius::same(5), p.surface_sunken);
    ui.painter()
        .galley(rect.center() - galley.size() / 2.0, galley, p.ink_muted);
}

/// Colored status dot.
pub fn dot(ui: &mut Ui, color: Color32, size: f32) {
    let (rect, _) = ui.allocate_exact_size(Vec2::splat(size), Sense::hover());
    ui.painter()
        .circle_filled(rect.center(), size * 0.36, color);
}

/// Left-aligned section caption used sparingly (not all caps).
pub fn section_label(ui: &mut Ui, text: &str, p: &Palette) {
    ui.label(
        RichText::new(text)
            .font(FontId::new(11.0, super::theme::ui_family()))
            .color(p.ink_faint),
    );
}

/// Visually separated thin divider.
pub fn divider(ui: &mut Ui, p: &Palette) {
    let width = ui.available_width();
    let (rect, _) = ui.allocate_exact_size(Vec2::new(width, 1.0), Sense::hover());
    ui.painter().rect_filled(rect, 0.0, p.divider);
}

/// Empty state with a title and a short suggestion.
pub fn empty_state(ui: &mut Ui, title: &str, hint: &str, p: &Palette) {
    ui.vertical_centered(|ui| {
        ui.add_space(72.0);
        let (rect, _) = ui.allocate_exact_size(Vec2::new(54.0, 54.0), Sense::hover());
        let painter = ui.painter();
        painter.circle_filled(rect.center(), 26.0, p.accent_soft);
        painter.circle_stroke(rect.center(), 26.0, Stroke::new(1.0_f32, p.accent_line));
        let glyph = painter.layout_no_wrap(
            "记".to_string(),
            FontId::new(22.0, super::theme::reading_family()),
            Color32::PLACEHOLDER,
        );
        painter.galley(rect.center() - glyph.size() / 2.0, glyph, p.accent);
        ui.add_space(14.0);
        ui.label(RichText::new(title).font(ui_font(15.0)).color(p.ink));
        ui.add_space(4.0);
        ui.label(RichText::new(hint).font(ui_font(12.5)).color(p.ink_muted));
    });
}

/// Card-like frame for modal bodies.
pub fn modal_frame(p: &Palette) -> Frame {
    Frame::new()
        .fill(p.surface)
        .stroke(Stroke::new(1.0_f32, p.border_strong))
        .corner_radius(CornerRadius::same(14))
        .inner_margin(Margin::same(22))
        .shadow(p.modal_shadow())
}

/// Soft rounded panel used for the sidebar selection highlight.
pub fn selection_rect(ui: &Ui, rect: egui::Rect, p: &Palette, strong: bool) {
    let fill = if strong {
        p.accent_soft
    } else {
        p.surface_hover
    };
    ui.painter().rect_filled(rect, CornerRadius::same(7), fill);
}
