//! Middle column: search box, header with new-note action, virtualised note
//! list, and a footer with load-more when more notes exist.

use egui::{
    Align2, Color32, CornerRadius, CursorIcon, FontId, Frame, Margin, Rect, ScrollArea, Sense,
    Stroke, TextEdit, Ui, Vec2, WidgetInfo, WidgetType,
};

use super::preview::excerpt;
use super::theme::{ui_font, Palette};
use super::widgets::{pill_button, selection_rect};
use crate::app::AppAction;
use crate::state::{Scope, UiState};

pub fn show_note_list(ui: &mut Ui, st: &UiState, p: &Palette, actions: &mut Vec<AppAction>) {
    let width = ui.available_width();
    Frame::new()
        .fill(p.list_bg)
        .inner_margin(Margin::symmetric(12, 12))
        .show(ui, |ui| {
            ui.set_width(width - 24.0);
            ui.set_min_height(ui.available_height());

            // ---- Header -------------------------------------------------
            ui.horizontal(|ui| {
                ui.label(
                    egui::RichText::new(st.scope.title())
                        .font(ui_font(15.0))
                        .color(p.ink_strong)
                        .strong(),
                );
                ui.with_layout(egui::Layout::right_to_left(egui::Align::Center), |ui| {
                    if pill_button(ui, "＋ 新建", true, p, true)
                        .on_hover_text("新建笔记 (⌘N)")
                        .clicked()
                    {
                        actions.push(AppAction::NewNote);
                    }
                });
            });
            ui.add_space(8.0);

            // ---- Search -------------------------------------------------
            if let Some(q) = search_box(ui, st, p) {
                actions.push(AppAction::SearchChanged(q));
            }

            if matches!(st.scope, Scope::Search) {
                ui.add_space(4.0);
                ui.label(
                    egui::RichText::new(format!(
                        "在全部笔记中搜索「{}」",
                        st.scope_search_query.trim()
                    ))
                    .font(ui_font(11.0))
                    .color(p.ink_muted),
                );
            }

            ui.add_space(8.0);

            // ---- List ---------------------------------------------------
            if st.notes.is_empty() {
                if st.has_more_loaded_placeholder() {
                    // unreachable; kept for clarity
                }
                empty_list(ui, st, p, actions);
            } else {
                let row_height = 78.0;
                let total = st.notes.len();
                let active_id = st.editor.as_ref().map(|e| e.id.as_str());
                ScrollArea::vertical()
                    .id_salt("note-list-scroll")
                    .auto_shrink([false, false])
                    .show_rows(ui, row_height, total, |ui, range| {
                        for idx in range {
                            let note = &st.notes[idx];
                            let selected = active_id == Some(note.id.as_str());
                            if note_row(ui, note, selected, p) {
                                actions.push(AppAction::OpenNote(note.id.clone(), false));
                            }
                        }
                    });
                if st.has_more {
                    ui.add_space(6.0);
                    ui.vertical_centered(|ui| {
                        if pill_button(ui, "加载更多", false, p, true).clicked() {
                            actions.push(AppAction::LoadMore);
                        }
                    });
                }
            }
        });
}

fn empty_list(ui: &mut Ui, st: &UiState, p: &Palette, actions: &mut Vec<AppAction>) {
    let searching = !st.search_query.trim().is_empty()
        || (matches!(st.scope, Scope::Search) && !st.scope_search_query.trim().is_empty());
    ui.add_space(30.0);
    ui.vertical_centered(|ui| {
        if searching {
            ui.label(
                egui::RichText::new("没有匹配的笔记")
                    .font(ui_font(13.5))
                    .color(p.ink),
            );
            ui.add_space(4.0);
            ui.label(
                egui::RichText::new("试试更短的关键词，或切换筛选范围")
                    .font(ui_font(11.5))
                    .color(p.ink_muted),
            );
        } else {
            ui.label(
                egui::RichText::new("这里还没有笔记")
                    .font(ui_font(13.5))
                    .color(p.ink),
            );
            ui.add_space(4.0);
            ui.label(
                egui::RichText::new("写下第一条想法，其余交给自动保存")
                    .font(ui_font(11.5))
                    .color(p.ink_muted),
            );
            ui.add_space(10.0);
            if pill_button(ui, "新建笔记", true, p, true).clicked() {
                actions.push(AppAction::NewNote);
            }
        }
    });
}

/// Returns Some(query) when the search text changed this frame.
fn search_box(ui: &mut Ui, st: &UiState, p: &Palette) -> Option<String> {
    let mut query = if matches!(st.scope, Scope::Search) {
        st.scope_search_query.clone()
    } else {
        st.search_query.clone()
    };
    let width = ui.available_width();
    let frame = Frame::new()
        .fill(p.surface)
        .stroke(Stroke::new(1.0_f32, p.border))
        .corner_radius(CornerRadius::same(8))
        .inner_margin(Margin::symmetric(9, 5));
    let inner = frame.show(ui, |ui| {
        ui.set_width(width - 20.0);
        ui.horizontal(|ui| {
            ui.label(
                egui::RichText::new("⌕")
                    .font(ui_font(13.0))
                    .color(p.ink_faint),
            );
            let response = ui.add(
                TextEdit::singleline(&mut query)
                    .id_salt("search-input")
                    .hint_text("搜索标题与正文")
                    .frame(false)
                    .desired_width(f32::INFINITY)
                    .font(ui_font(12.5)),
            );
            if st.focus_search_requested {
                response.request_focus();
            }
            if !query.is_empty()
                && ui
                    .add(
                        egui::Label::new(
                            egui::RichText::new("✕")
                                .font(ui_font(11.0))
                                .color(p.ink_faint),
                        )
                        .sense(Sense::click()),
                    )
                    .on_hover_cursor(CursorIcon::PointingHand)
                    .clicked()
            {
                query.clear();
            }
        });
    });
    let _ = inner;
    let old = if matches!(st.scope, Scope::Search) {
        &st.scope_search_query
    } else {
        &st.search_query
    };
    if &query != old {
        Some(query)
    } else {
        None
    }
}

/// Draw one row; returns true when clicked.
fn note_row(ui: &mut Ui, note: &inote_core::LocalNote, selected: bool, p: &Palette) -> bool {
    let row_height = 74.0;
    let width = ui.available_width();
    let (rect, response) = ui.allocate_exact_size(Vec2::new(width, row_height), Sense::click());
    let response = response.on_hover_cursor(CursorIcon::PointingHand);
    let accessible_title = if note.title.trim().is_empty() {
        "未命名笔记".to_string()
    } else {
        note.title.trim().to_string()
    };
    response.widget_info(|| WidgetInfo::labeled(WidgetType::Button, true, &accessible_title));

    if selected {
        let card = rect.shrink2(Vec2::new(0.0, 3.0));
        ui.painter()
            .rect_filled(card, CornerRadius::same(9), p.surface);
        ui.painter().rect_stroke(
            card,
            CornerRadius::same(9),
            Stroke::new(1.0_f32, p.border),
            egui::StrokeKind::Inside,
        );
        let tick = Rect::from_min_size(
            egui::pos2(card.left(), card.top() + 10.0),
            Vec2::new(3.0, card.height() - 20.0),
        );
        ui.painter()
            .rect_filled(tick, CornerRadius::same(2), p.accent);
    } else if response.hovered() {
        selection_rect(ui, rect.shrink2(Vec2::new(0.0, 3.0)), p, false);
    }

    let inner_left = rect.left() + 13.0;
    let inner_right = rect.right() - 11.0;

    // Title.
    let title = if note.title.trim().is_empty() {
        "未命名笔记".to_string()
    } else {
        note.title.trim().to_string()
    };
    let title_color = if note.title.trim().is_empty() {
        p.ink_faint
    } else if selected {
        p.ink_strong
    } else {
        p.ink
    };
    let title_galley = ui.painter().layout(
        title.clone(),
        ui_font(13.5),
        title_color,
        (inner_right - inner_left).max(40.0),
    );
    let title_height = title_galley.size().y.min(38.0);
    ui.painter().galley(
        egui::pos2(inner_left, rect.top() + 11.0),
        title_galley,
        title_color,
    );

    // Excerpt (one line, below the title).
    let excerpt_text = excerpt(&note.body, 46);
    let y_excerpt = rect.top() + 12.0 + title_height + 3.0;
    if !excerpt_text.is_empty() {
        let ex_galley = ui.painter().layout(
            excerpt_text.clone(),
            ui_font(11.5),
            p.ink_muted,
            (inner_right - inner_left).max(40.0),
        );
        let clipped = ex_galley
            .rows
            .first()
            .map(|r| r.rect().height())
            .unwrap_or(16.0);
        let clip = Rect::from_min_size(
            egui::pos2(inner_left, y_excerpt),
            Vec2::new(inner_right - inner_left, clipped),
        );
        let painter = ui.painter().with_clip_rect(clip);
        painter.galley(egui::pos2(inner_left, y_excerpt), ex_galley, p.ink_muted);
    }

    // Footer meta line: updated time + folder cue + tags cue.
    let meta_y = rect.bottom() - 15.0;
    let meta_color = p.ink_faint;
    let updated = short_updated(&note.updated_at);
    ui.painter().text(
        egui::pos2(inner_left, meta_y),
        Align2::LEFT_CENTER,
        updated,
        ui_font(10.5),
        meta_color,
    );
    let mut right_cursor = inner_right;
    if !note.folder.is_empty() {
        let folder = note.folder.rsplit('/').next().unwrap_or(&note.folder);
        let g = ui
            .painter()
            .layout_no_wrap(folder.to_string(), ui_font(10.5), p.accent_ink);
        let w = g.size().x;
        if right_cursor - w > inner_left + 70.0 {
            ui.painter().galley(
                egui::pos2(right_cursor - w, meta_y - g.size().y / 2.0),
                g,
                p.accent_ink,
            );
            right_cursor -= w + 8.0;
        }
    }
    if let Some(tag) = note.tags.first() {
        let extra = if note.tags.len() > 1 { "+" } else { "" };
        let label = format!("#{tag}{extra}");
        let g = ui
            .painter()
            .layout_no_wrap(label, ui_font(10.5), p.ink_muted);
        let w = g.size().x;
        if right_cursor - w > inner_left + 90.0 {
            ui.painter().galley(
                egui::pos2(right_cursor - w, meta_y - g.size().y / 2.0),
                g,
                p.ink_muted,
            );
        }
    }
    if note.dirty {
        let dot_center = egui::pos2(inner_right - 4.0, rect.top() + 16.0);
        ui.painter().circle_filled(dot_center, 3.0, p.warn);
    }

    response.clicked()
}

fn short_updated(ts: &str) -> String {
    // Display "MM-DD HH:MM" from the server UTC RFC3339 string.
    if ts.len() >= 16 {
        if let (Some(t), Some(dash)) = (ts.find('T'), ts.find('-')) {
            let date = &ts[dash + 1..dash + 6.min(ts.len() - dash - 1)];
            let time = &ts[t + 1..t + 6];
            return format!("{date} {time}");
        }
    }
    ts.to_string()
}

impl UiState {
    pub fn has_more_loaded_placeholder(&self) -> bool {
        false
    }
}

#[allow(dead_code)]
fn _font(_: FontId, _: Color32) {}
