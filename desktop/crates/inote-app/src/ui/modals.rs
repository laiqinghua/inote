//! Modal dialogs: delete confirmation, settings, and quick open (⌘K).

use egui::{
    Align, CornerRadius, CursorIcon, Frame, Margin, RichText, ScrollArea, Sense, Stroke, TextEdit,
    Ui, Vec2, WidgetInfo, WidgetType,
};

use super::theme::{ui_font, Palette};
use super::widgets::{modal_frame, pill_button};
use crate::app::AppAction;
use crate::state::{Modal as Dialog, SettingsFocus, ToastKind, UiState};

pub fn show_modals(
    ctx: &egui::Context,
    st: &mut UiState,
    p: &Palette,
    actions: &mut Vec<AppAction>,
) {
    match st.modal.clone() {
        Dialog::None => {}
        Dialog::DeleteConfirm { id, title } => {
            delete_confirm(ctx, st, p, actions, &id, &title);
        }
        Dialog::Settings => {
            settings(ctx, st, p, actions);
        }
        Dialog::QuickOpen => {
            quick_open(ctx, st, p, actions);
        }
    }
}

fn delete_confirm(
    ctx: &egui::Context,
    st: &mut UiState,
    p: &Palette,
    actions: &mut Vec<AppAction>,
    id: &str,
    title: &str,
) {
    let mut close = false;
    egui::Modal::new(egui::Id::new("delete-modal"))
        .frame(modal_frame(p))
        .show(ctx, |ui| {
            ui.set_width(360.0);
            ui.label(
                RichText::new("删除这篇笔记？")
                    .font(ui_font(17.0))
                    .color(p.ink_strong)
                    .strong(),
            );
            ui.add_space(8.0);
            ui.label(
                RichText::new(format!(
                    "「{}」将被永久删除，并通过同步从其他设备移除。此操作没有回收站。",
                    if title.trim().is_empty() {
                        "未命名笔记"
                    } else {
                        title.trim()
                    }
                ))
                .font(ui_font(13.0))
                .color(p.ink_muted),
            );
            ui.add_space(18.0);
            ui.with_layout(egui::Layout::right_to_left(Align::Center), |ui| {
                if pill_button(ui, "删除", true, p, true).clicked() {
                    actions.push(AppAction::ConfirmDelete(id.to_string()));
                    close = true;
                }
                if pill_button(ui, "取消", false, p, true).clicked() {
                    close = true;
                }
            });
        });
    if close {
        st.modal = Dialog::None;
    }
}

fn settings(ctx: &egui::Context, st: &mut UiState, p: &Palette, actions: &mut Vec<AppAction>) {
    let mut close = false;
    let mut save = false;
    let mut test = false;
    egui::Modal::new(egui::Id::new("settings-modal"))
        .frame(modal_frame(p))
        .show(ctx, |ui| {
            ui.set_width(480.0);
            ui.label(
                RichText::new("设置")
                    .font(ui_font(19.0))
                    .color(p.ink_strong)
                    .strong(),
            );
            ui.add_space(4.0);
            ui.label(
                RichText::new("令牌只保存在系统钥匙串中，不会写入配置文件。")
                    .font(ui_font(12.0))
                    .color(p.ink_muted),
            );
            ui.add_space(16.0);

            field_label(ui, "服务器地址", p);
            let url = ui.add(
                TextEdit::singleline(&mut st.settings_url)
                    .id_salt("settings-url")
                    .hint_text("https://notes.example.com")
                    .frame(true)
                    .desired_width(f32::INFINITY)
                    .font(ui_font(13.0)),
            );
            if st.settings_focus == SettingsFocus::Url {
                url.request_focus();
                st.settings_focus = SettingsFocus::None;
            }
            ui.add_space(12.0);

            field_label(ui, "访问令牌", p);
            if st.token_from_env {
                ui.label(
                    RichText::new("当前使用环境变量 INOTE_TOKEN（无需在此填写）")
                        .font(ui_font(12.0))
                        .color(p.ok),
                );
                ui.add_space(8.0);
            } else {
                let token = ui.add(
                    TextEdit::singleline(&mut st.settings_token)
                        .id_salt("settings-token")
                        .hint_text(if st.has_token {
                            "已保存（留空则不修改）"
                        } else {
                            "粘贴访问令牌"
                        })
                        .password(true)
                        .frame(true)
                        .desired_width(f32::INFINITY)
                        .font(ui_font(13.0)),
                );
                if st.settings_focus == SettingsFocus::Token {
                    token.request_focus();
                    st.settings_focus = SettingsFocus::None;
                }
                ui.add_space(6.0);
            }

            field_label(ui, "自动同步间隔（秒）", p);
            ui.add(
                TextEdit::singleline(&mut st.settings_interval)
                    .id_salt("settings-interval")
                    .frame(true)
                    .desired_width(120.0)
                    .font(ui_font(13.0)),
            );
            ui.add_space(12.0);

            ui.horizontal(|ui| {
                let testing = st.settings_testing;
                if pill_button(
                    ui,
                    if testing {
                        "测试中…"
                    } else {
                        "测试连接"
                    },
                    false,
                    p,
                    !testing,
                )
                .clicked()
                {
                    test = true;
                }
                if let Some((ok, msg)) = &st.settings_test_result {
                    ui.add_space(6.0);
                    ui.add(
                        egui::Label::new(
                            RichText::new(msg.as_str())
                                .font(ui_font(11.5))
                                .color(if *ok { p.ok } else { p.danger }),
                        )
                        .wrap(),
                    );
                }
            });

            ui.add_space(10.0);
            ui.label(
                RichText::new("外观主题")
                    .font(ui_font(12.0))
                    .color(p.ink_muted),
            );
            ui.horizontal(|ui| {
                let current = st.config.theme.as_deref().unwrap_or("");
                for (value, label) in [("", "跟随系统"), ("light", "浅色"), ("dark", "深色")]
                {
                    let selected = current == value;
                    if pill_button(ui, label, selected, p, true).clicked() && !selected {
                        actions.push(AppAction::SetTheme(if value.is_empty() {
                            None
                        } else {
                            Some(value.to_string())
                        }));
                    }
                }
            });

            ui.add_space(18.0);
            ui.with_layout(egui::Layout::right_to_left(Align::Center), |ui| {
                if pill_button(ui, "保存", true, p, true).clicked() {
                    save = true;
                    close = true;
                }
                if pill_button(ui, "取消", false, p, true).clicked() {
                    close = true;
                }
            });
        });

    if test {
        let token = if st.settings_token.trim().is_empty() {
            None
        } else {
            Some(st.settings_token.clone())
        };
        st.settings_testing = true;
        st.settings_test_result = None;
        actions.push(AppAction::TestConnection {
            server_url: st.settings_url.clone(),
            token,
        });
    }
    if save {
        let interval = st.settings_interval.trim().parse::<u64>().unwrap_or(60);
        if interval < 1 {
            st.push_toast("同步间隔必须至少为 1 秒", ToastKind::Warn);
            st.modal = Dialog::Settings;
            return;
        }
        let token = if st.settings_token.trim().is_empty() {
            None
        } else {
            Some(st.settings_token.clone())
        };
        actions.push(AppAction::SaveSettings {
            server_url: st.settings_url.clone(),
            token,
            sync_interval_sec: interval,
        });
    }
    if close {
        st.modal = Dialog::None;
        st.settings_token.clear();
        st.settings_test_result = None;
        st.settings_testing = false;
    }
}

fn field_label(ui: &mut Ui, text: &str, p: &Palette) {
    ui.label(RichText::new(text).font(ui_font(12.0)).color(p.ink_muted));
    ui.add_space(2.0);
}

fn quick_open(ctx: &egui::Context, st: &mut UiState, p: &Palette, actions: &mut Vec<AppAction>) {
    let mut close = false;
    let mut open_id: Option<String> = None;

    // Keyboard navigation is handled globally in `app`; this is the visual.
    egui::Modal::new(egui::Id::new("quick-open-modal"))
        .backdrop_color(egui::Color32::from_black_alpha(if p.dark {
            140
        } else {
            90
        }))
        .frame(
            Frame::new()
                .fill(p.surface)
                .stroke(Stroke::new(1.0_f32, p.border_strong))
                .corner_radius(CornerRadius::same(14))
                .inner_margin(Margin::symmetric(0, 0))
                .shadow(p.modal_shadow()),
        )
        .show(ctx, |ui| {
            ui.set_width(540.0);
            // Search field row
            Frame::new()
                .inner_margin(Margin::symmetric(16, 12))
                .show(ui, |ui| {
                    ui.horizontal(|ui| {
                        ui.label(RichText::new("⌕").font(ui_font(15.0)).color(p.ink_faint));
                        let resp = ui.add(
                            TextEdit::singleline(&mut st.quick_open_query)
                                .id_salt("quick-open-input")
                                .hint_text("按标题快速打开…")
                                .frame(false)
                                .desired_width(f32::INFINITY)
                                .font(ui_font(15.0)),
                        );
                        if !resp.has_focus() {
                            resp.request_focus();
                        }
                        ui.label(
                            RichText::new("Esc 关闭")
                                .font(ui_font(10.5))
                                .color(p.ink_faint),
                        );
                    });
                });
            // Divider
            let rect = ui.available_rect_before_wrap();
            ui.painter().line_segment(
                [rect.left_top(), rect.right_top()],
                Stroke::new(1.0_f32, p.divider),
            );
            ui.add_space(1.0);

            if st.quick_open_items.is_empty() {
                ui.add_space(30.0);
                ui.vertical_centered(|ui| {
                    ui.label(
                        RichText::new("没有匹配的标题")
                            .font(ui_font(13.0))
                            .color(p.ink_muted),
                    );
                });
                ui.add_space(30.0);
            } else {
                ScrollArea::vertical()
                    .id_salt("quick-open-list")
                    .max_height(320.0)
                    .show(ui, |ui| {
                        ui.add_space(6.0);
                        for (i, item) in st.quick_open_items.iter().enumerate() {
                            let selected = i == st.quick_open_index;
                            let (rect, response) = ui.allocate_exact_size(
                                Vec2::new(ui.available_width() - 12.0, 38.0),
                                Sense::click(),
                            );
                            let response = response.on_hover_cursor(CursorIcon::PointingHand);
                            response.widget_info(|| {
                                WidgetInfo::labeled(WidgetType::Button, true, &item.title)
                            });
                            if selected {
                                ui.painter().rect_filled(
                                    rect,
                                    CornerRadius::same(7),
                                    p.accent_soft,
                                );
                            } else if response.hovered() {
                                ui.painter().rect_filled(
                                    rect,
                                    CornerRadius::same(7),
                                    p.surface_hover,
                                );
                            }
                            ui.painter().text(
                                egui::pos2(rect.left() + 16.0, rect.center().y),
                                egui::Align2::LEFT_CENTER,
                                &item.title,
                                ui_font(13.5),
                                if selected { p.accent_ink } else { p.ink },
                            );
                            if !item.folder.is_empty() {
                                ui.painter().text(
                                    egui::pos2(rect.right() - 12.0, rect.center().y),
                                    egui::Align2::RIGHT_CENTER,
                                    &item.folder,
                                    ui_font(10.5),
                                    p.ink_faint,
                                );
                            }
                            if response.clicked() {
                                open_id = Some(item.id.clone());
                                close = true;
                            }
                        }
                        ui.add_space(6.0);
                    });
            }
            ui.add_space(2.0);
            Frame::new()
                .inner_margin(Margin::symmetric(16, 8))
                .show(ui, |ui| {
                    ui.label(
                        RichText::new("↑↓ 选择 · Enter 打开 · 仅按标题匹配")
                            .font(ui_font(10.5))
                            .color(p.ink_faint),
                    );
                });
        });

    if let Some(id) = open_id {
        actions.push(AppAction::OpenNote(id, true));
    }
    if close {
        st.modal = Dialog::None;
    }
}
