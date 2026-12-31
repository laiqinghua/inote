//! Right column: editor header (title, folder, tags, view toggle, save
//! status), source editor / live preview / split panes, and status bar.

use egui::{CursorIcon, Frame, Margin, RichText, ScrollArea, Sense, Stroke, TextEdit, Ui, Vec2};

use super::editor::{show_editor, HighlightCache};
use super::preview::{parse_markdown, show_preview};
use super::theme::{reading_font, ui_font, Palette};
use super::widgets::ghost_button;
use crate::app::AppAction;
use crate::state::{EditorBuffer, SaveState, UiState, ViewMode};

pub fn show_editor_pane(
    ui: &mut Ui,
    st: &mut UiState,
    p: &Palette,
    cache: &mut HighlightCache,
    actions: &mut Vec<AppAction>,
) {
    let bg = p.editor_bg;
    ui.painter().rect_filled(ui.max_rect(), 0.0, bg);

    if st.editor.is_none() {
        super::widgets::empty_state(
            ui,
            "选择一篇笔记开始写作",
            "或按 ⌘N 新建；所有修改会在本地自动保存并同步",
            p,
        );
        return;
    }

    let mut edited = false;
    let mut request_delete = false;
    let (save_text, save_color) = save_status_info(st, p);

    // ---- Header: title + meta row + view controls --------------------------
    Frame::new()
        .fill(p.editor_bg)
        .inner_margin(Margin::symmetric(28, 16))
        .show(ui, |ui| {
            ui.set_width(ui.available_width());
            let (editor, focus_title) = match st.editor.as_mut() {
                Some(e) => (e, st.focus_title_requested),
                None => return,
            };
            if focus_title {
                st.focus_title_requested = false;
            }
            // Title row with view controls on the right.
            ui.horizontal(|ui| {
                let title_width = (ui.available_width() - 250.0).max(120.0);
                let response = ui.add(
                    TextEdit::singleline(&mut editor.title)
                        .id_salt(("note-title", editor.id.clone()))
                        .hint_text("未命名笔记")
                        .frame(false)
                        .font(reading_font(25.0))
                        .desired_width(title_width)
                        .margin(Margin::symmetric(0, 4)),
                );
                if focus_title {
                    response.request_focus();
                }
                if response.changed() {
                    edited = true;
                }
                ui.with_layout(egui::Layout::right_to_left(egui::Align::Center), |ui| {
                    for mode in [ViewMode::Read, ViewMode::Split, ViewMode::Edit] {
                        if ghost_button(ui, mode.label(), p, true, st.view_mode == mode).clicked() {
                            st.view_mode = mode;
                        }
                    }
                });
            });

            ui.add_space(4.0);

            // Meta row: folder, tags, save state.
            let editor = match st.editor.as_mut() {
                Some(e) => e,
                None => return,
            };
            ui.horizontal(|ui| {
                ui.label(
                    RichText::new("文件夹")
                        .font(ui_font(11.0))
                        .color(p.ink_faint),
                );
                let resp = ui.add(
                    TextEdit::singleline(&mut editor.folder)
                        .id_salt(("note-folder", editor.id.clone()))
                        .hint_text("未分类")
                        .frame(false)
                        .font(ui_font(12.0))
                        .desired_width(170.0),
                );
                if resp.changed() {
                    edited = true;
                }
                ui.add_space(10.0);
                ui.label(RichText::new("标签").font(ui_font(11.0)).color(p.ink_faint));
                // Existing tag chips (click to remove).
                let mut remove_tag: Option<usize> = None;
                for (i, tag) in editor.tags.iter().enumerate() {
                    let label = format!("#{tag}  ×");
                    let resp = ui.add(
                        egui::Label::new(
                            RichText::new(label)
                                .font(ui_font(11.0))
                                .color(p.ink_muted)
                                .background_color(p.surface_sunken),
                        )
                        .sense(Sense::click()),
                    );
                    if resp
                        .on_hover_text("点击移除标签")
                        .on_hover_cursor(CursorIcon::PointingHand)
                        .clicked()
                    {
                        remove_tag = Some(i);
                    }
                }
                if let Some(idx) = remove_tag {
                    editor.tags.remove(idx);
                    edited = true;
                }
                let resp = ui.add(
                    TextEdit::singleline(&mut editor.tag_input)
                        .id_salt(("note-tags", editor.id.clone()))
                        .hint_text(if editor.tags.is_empty() {
                            "添加标签…"
                        } else {
                            "继续添加…"
                        })
                        .frame(false)
                        .font(ui_font(12.0))
                        .desired_width(116.0),
                );
                if resp.changed() {
                    edited = true;
                }
                if (resp.lost_focus() && ui.input(|i| i.key_pressed(egui::Key::Enter)))
                    || editor.tag_input.ends_with(',')
                    || editor.tag_input.ends_with('，')
                {
                    commit_tag_input(editor);
                    edited = true;
                }

                ui.with_layout(egui::Layout::right_to_left(egui::Align::Center), |ui| {
                    ui.label(
                        RichText::new(save_text)
                            .font(ui_font(11.0))
                            .color(save_color),
                    );
                    ui.add_space(6.0);
                    if ghost_button(ui, "删除", p, true, false)
                        .on_hover_text("删除笔记")
                        .clicked()
                    {
                        request_delete = true;
                    }
                });
            });
        });

    if edited {
        st.mark_edited();
    }
    if request_delete {
        actions.push(AppAction::RequestDelete);
    }

    // Thin divider under header.
    let rect = ui.available_rect_before_wrap();
    ui.painter().line_segment(
        [rect.left_top(), rect.right_top()],
        Stroke::new(1.0_f32, p.divider),
    );
    ui.add_space(1.0);

    // ---- Body: edit / split / read ----------------------------------------
    match st.view_mode {
        ViewMode::Edit => {
            show_source(ui, st, p, cache);
        }
        ViewMode::Read => {
            ensure_preview(st);
            let blocks = st.preview_blocks.clone();
            show_preview(ui, &blocks, p);
        }
        ViewMode::Split => {
            let available = ui.available_width();
            let full = ui.available_rect_before_wrap();
            let content_rect = egui::Rect::from_min_max(
                egui::pos2(full.left(), full.top() + 4.0),
                egui::pos2(full.right(), full.bottom()),
            );
            let half = (available * 0.5).max(240.0);
            let left_rect = egui::Rect::from_min_size(
                content_rect.min,
                Vec2::new(half - 1.0, content_rect.height()),
            );
            let right_rect = egui::Rect::from_min_max(
                egui::pos2(content_rect.left() + half + 1.0, content_rect.top()),
                content_rect.max,
            );
            ui.painter().line_segment(
                [
                    egui::pos2(content_rect.left() + half, content_rect.top()),
                    egui::pos2(content_rect.left() + half, content_rect.bottom()),
                ],
                Stroke::new(1.0_f32, p.border),
            );
            ui.scope_builder(egui::UiBuilder::new().max_rect(left_rect), |ui| {
                ui.set_clip_rect(left_rect);
                show_source(ui, st, p, cache);
            });
            ensure_preview(st);
            let blocks = st.preview_blocks.clone();
            ui.scope_builder(egui::UiBuilder::new().max_rect(right_rect), |ui| {
                ui.set_clip_rect(right_rect);
                show_preview(ui, &blocks, p);
            });
        }
    }

    // ---- Status bar --------------------------------------------------------
    let status_h = 24.0;
    let bar_rect = ui.available_rect_before_wrap();
    let bar = egui::Rect::from_min_max(
        egui::pos2(bar_rect.left(), bar_rect.bottom() - status_h),
        bar_rect.right_bottom(),
    );
    ui.painter().rect_filled(bar, 0.0, p.editor_bg);
    ui.painter().line_segment(
        [bar.left_top(), bar.right_top()],
        Stroke::new(1.0_f32, p.divider),
    );
    if let Some(editor) = st.editor.as_ref() {
        let body_chars = editor.body.chars().count();
        let lines = editor.body.lines().count().max(1);
        ui.painter().text(
            egui::pos2(bar.left() + 28.0, bar.center().y),
            egui::Align2::LEFT_CENTER,
            format!("{body_chars} 字 · {lines} 行"),
            ui_font(10.5),
            p.ink_faint,
        );
        let base = format!("revision {}", editor.base_revision);
        ui.painter().text(
            egui::pos2(bar.right() - 28.0, bar.center().y),
            egui::Align2::RIGHT_CENTER,
            base,
            ui_font(10.5),
            p.ink_faint,
        );
    }
}

fn show_source(ui: &mut Ui, st: &mut UiState, p: &Palette, cache: &mut HighlightCache) {
    let Some(editor) = st.editor.as_mut() else {
        return;
    };
    let base_size = 16.0;
    let focus = st.focus_editor_requested;
    if focus {
        st.focus_editor_requested = false;
    }
    let editor_id = editor.id.clone();
    let mut changed = false;
    {
        let body = &mut editor.body;
        let id_salt = ("md-editor", editor_id.clone());
        ScrollArea::vertical()
            .id_salt(("editor-scroll", editor_id))
            .auto_shrink([false, false])
            .show(ui, |ui| {
                let available = ui.available_width();
                let max_w = 780.0f32.min(available - 64.0).max(260.0);
                let side = ((available - max_w) / 2.0).max(0.0);
                ui.horizontal(|ui| {
                    ui.add_space(side);
                    ui.vertical(|ui| {
                        ui.set_max_width(max_w);
                        ui.add_space(20.0);
                        let before_len = body.len();
                        let resp = show_editor(ui, id_salt, body, p, base_size, cache, focus);
                        if resp.changed() || body.len() != before_len {
                            changed = true;
                        }
                        ui.add_space(120.0);
                    });
                });
            });
    }
    if changed {
        st.mark_edited();
    }
}

fn ensure_preview(st: &mut UiState) {
    if st.preview_dirty {
        if let Some(editor) = &st.editor {
            st.preview_blocks = parse_markdown(&editor.body);
        } else {
            st.preview_blocks.clear();
        }
        st.preview_dirty = false;
    }
}

pub fn commit_tag_input(editor: &mut EditorBuffer) {
    let raw = std::mem::take(&mut editor.tag_input);
    for part in raw.split([',', '，']) {
        let tag = inote_core::normalize_tag(part.trim());
        if tag.is_empty() {
            continue;
        }
        if editor.tags.iter().any(|t| t == &tag) {
            continue;
        }
        if editor.tags.len() >= inote_core::TAG_MAX_COUNT {
            break;
        }
        let clipped: String = tag.chars().take(inote_core::TAG_MAX_CHARS).collect();
        editor.tags.push(clipped);
    }
}

fn save_status_info(st: &UiState, p: &Palette) -> (&'static str, egui::Color32) {
    match st.save_state {
        SaveState::Saved => {
            if st.is_dirty() {
                ("未保存", p.warn)
            } else {
                ("已保存", p.ok)
            }
        }
        SaveState::Dirty => ("未保存", p.warn),
        SaveState::Saving => ("保存中…", p.ink_muted),
    }
}

impl UiState {
    pub fn mark_edited(&mut self) {
        self.save_state = SaveState::Dirty;
        self.preview_dirty = true;
        self.last_edit_at = Some(std::time::Instant::now());
        self.pending_save_at =
            Some(std::time::Instant::now() + std::time::Duration::from_millis(500));
    }
}
