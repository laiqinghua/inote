//! Left sidebar: brand, sync status card, smart scopes, folders, tags, and
//! the settings / theme entry points.

use egui::{
    CornerRadius, CursorIcon, FontId, Frame, Margin, Response, RichText, Sense, Stroke, Ui, Vec2,
    WidgetInfo, WidgetType,
};

use super::theme::{reading_family, ui_font, Palette};
use super::widgets::{dot, pill_button, section_label};
use crate::app::AppAction;
use crate::state::{Scope, UiState};
use crate::worker::SyncState;

pub fn show_sidebar(ui: &mut Ui, st: &UiState, p: &Palette, actions: &mut Vec<AppAction>) {
    let width = ui.available_width();
    Frame::new()
        .fill(p.sidebar_bg)
        .inner_margin(Margin::symmetric(14, 14))
        .show(ui, |ui| {
            ui.set_width(width - 28.0);
            ui.set_min_height(ui.available_height());

            // ---- Brand -------------------------------------------------
            ui.horizontal(|ui| {
                let (rect, _) = ui.allocate_exact_size(Vec2::splat(30.0), Sense::hover());
                ui.painter()
                    .rect_filled(rect, CornerRadius::same(8), p.accent);
                let glyph = ui.painter().layout_no_wrap(
                    "记".to_string(),
                    FontId::new(17.0, reading_family()),
                    p.on_accent,
                );
                ui.painter()
                    .galley(rect.center() - glyph.size() / 2.0, glyph, p.on_accent);
                ui.add_space(6.0);
                ui.label(
                    RichText::new("inote")
                        .font(ui_font(16.5))
                        .color(p.ink_strong)
                        .strong(),
                );
            });
            ui.add_space(14.0);

            // ---- Sync card --------------------------------------------
            sync_card(ui, st, p, actions);
            ui.add_space(16.0);

            // ---- Scopes ------------------------------------------------
            section_label(ui, "笔记库", p);
            ui.add_space(4.0);
            nav_item(
                ui,
                "全部笔记",
                st.list_total_live.max(0),
                st.scope == Scope::All,
                p,
                actions,
                AppAction::SelectScope(Scope::All),
            );
            nav_item(
                ui,
                "未分类",
                st.facets.folders.iter().map(|_| 0).sum::<i64>().max(0),
                st.scope == Scope::Uncategorized,
                p,
                actions,
                AppAction::SelectScope(Scope::Uncategorized),
            );

            ui.add_space(10.0);
            egui::ScrollArea::vertical()
                .id_salt("sidebar-scroll")
                .auto_shrink([false, false])
                .show(ui, |ui| {
                    if !st.facets.folders.is_empty() {
                        section_label(ui, "文件夹", p);
                        ui.add_space(3.0);
                        for f in &st.facets.folders {
                            let selected = st.scope == Scope::Folder(f.name.clone());
                            let depth = f.name.matches('/').count();
                            nav_item_indented(
                                ui,
                                &f.name,
                                f.count,
                                selected,
                                depth,
                                p,
                                actions,
                                AppAction::SelectScope(Scope::Folder(f.name.clone())),
                            );
                        }
                        ui.add_space(12.0);
                    }
                    if !st.facets.tags.is_empty() {
                        section_label(ui, "标签", p);
                        ui.add_space(3.0);
                        for t in &st.facets.tags {
                            let selected = st.scope == Scope::Tag(t.name.clone());
                            nav_item(
                                ui,
                                &format!("#{}", t.name),
                                t.count,
                                selected,
                                p,
                                actions,
                                AppAction::SelectScope(Scope::Tag(t.name.clone())),
                            );
                        }
                    }
                });

            // ---- Bottom actions -----------------------------------------
            ui.with_layout(egui::Layout::bottom_up(egui::Align::LEFT), |ui| {
                ui.spacing_mut().item_spacing.y = 4.0;
                bottom_button(ui, "设置", p, actions, AppAction::OpenSettings);
                bottom_button(ui, "切换主题", p, actions, AppAction::CycleTheme);
                ui.add_space(4.0);
            });
        });
}

fn sync_card(ui: &mut Ui, st: &UiState, p: &Palette, actions: &mut Vec<AppAction>) {
    Frame::new()
        .fill(p.surface)
        .stroke(Stroke::new(1.0_f32, p.border))
        .corner_radius(CornerRadius::same(10))
        .inner_margin(Margin::symmetric(12, 10))
        .show(ui, |ui| {
            ui.set_width(ui.available_width());
            let (dot_color, label) = match &st.sync_state {
                SyncState::Idle => (p.ok, "已同步"),
                SyncState::Syncing => (p.warn, "同步中"),
                SyncState::Retrying { .. } => (p.warn, "离线"),
                SyncState::AuthError(_) => (p.danger, "认证失败"),
                SyncState::Blocked(_) => (p.danger, "同步失败"),
                SyncState::NotConfigured => (p.ink_faint, "未配置"),
            };
            ui.horizontal(|ui| {
                dot(ui, dot_color, 12.0);
                ui.label(RichText::new(label).font(ui_font(12.5)).color(p.ink_strong));
                ui.with_layout(egui::Layout::right_to_left(egui::Align::Center), |ui| {
                    let enabled = !matches!(st.sync_state, SyncState::Syncing)
                        && !matches!(st.sync_state, SyncState::NotConfigured);
                    if pill_button(ui, "立即同步", false, p, enabled).clicked() && enabled {
                        actions.push(AppAction::SyncNow);
                    }
                });
            });
            ui.add_space(2.0);
            let detail = match &st.sync_state {
                SyncState::Retrying {
                    attempt,
                    next_in_secs,
                    ..
                } => format!("重试第 {attempt} 次 · {next_in_secs}s 后"),
                SyncState::AuthError(_) => "请检查访问令牌".into(),
                SyncState::Blocked(msg) => truncate(msg, 26),
                SyncState::NotConfigured => "请在设置中填写服务器与令牌".into(),
                _ => match &st.last_sync_at {
                    Some(ts) => format!("上次同步 {}", short_time(ts)),
                    None => "尚未同步".into(),
                },
            };
            ui.label(RichText::new(detail).font(ui_font(11.0)).color(p.ink_muted));
            if let Some(status) = &st.status {
                if status.pending_outbox > 0 {
                    ui.label(
                        RichText::new(format!("{} 项待推送", status.pending_outbox))
                            .font(ui_font(11.0))
                            .color(p.warn),
                    );
                }
            }
            if let SyncState::AuthError(msg) | SyncState::Blocked(msg) = &st.sync_state {
                ui.label(
                    RichText::new(truncate(msg, 30))
                        .font(ui_font(10.5))
                        .color(p.danger),
                );
            }
        });
}

fn truncate(s: &str, max: usize) -> String {
    if s.chars().count() <= max {
        s.to_string()
    } else {
        let mut out: String = s.chars().take(max.saturating_sub(1)).collect();
        out.push('…');
        out
    }
}

fn short_time(ts: &str) -> String {
    // Server timestamps are UTC RFC3339; show HH:MM UTC compactly.
    if let Some(t_pos) = ts.find('T') {
        if ts.len() >= t_pos + 6 {
            return format!("{} UTC", &ts[t_pos + 1..t_pos + 6]);
        }
    }
    ts.to_string()
}

fn nav_item(
    ui: &mut Ui,
    label: &str,
    count: i64,
    selected: bool,
    p: &Palette,
    actions: &mut Vec<AppAction>,
    action: AppAction,
) {
    nav_item_indented(ui, label, count, selected, 0, p, actions, action);
}

#[allow(clippy::too_many_arguments)]
fn nav_item_indented(
    ui: &mut Ui,
    label: &str,
    count: i64,
    selected: bool,
    depth: usize,
    p: &Palette,
    actions: &mut Vec<AppAction>,
    action: AppAction,
) {
    let height = 30.0;
    let width = ui.available_width();
    let (rect, response) = ui.allocate_exact_size(Vec2::new(width, height), Sense::click());
    let response = response.on_hover_cursor(CursorIcon::PointingHand);
    response.widget_info(|| WidgetInfo::labeled(WidgetType::Button, true, label));
    if selected {
        ui.painter()
            .rect_filled(rect, CornerRadius::same(7), p.surface_active);
        // Small cinnabar tick on the left edge marks the active scope.
        let tick = egui::Rect::from_min_size(
            egui::pos2(rect.left(), rect.top() + 7.0),
            Vec2::new(3.0, rect.height() - 14.0),
        );
        ui.painter()
            .rect_filled(tick, CornerRadius::same(2), p.accent);
    } else if response.hovered() {
        ui.painter()
            .rect_filled(rect, CornerRadius::same(7), p.surface_hover);
    }
    let indent = 10.0 + depth as f32 * 12.0;
    let text_color = if selected { p.accent_ink } else { p.ink };
    let truncated = truncate(label, 22);
    ui.painter().text(
        egui::pos2(rect.left() + indent, rect.center().y),
        egui::Align2::LEFT_CENTER,
        truncated,
        ui_font(13.0),
        text_color,
    );
    if count > 0 {
        ui.painter().text(
            egui::pos2(rect.right() - 10.0, rect.center().y),
            egui::Align2::RIGHT_CENTER,
            count.to_string(),
            ui_font(11.0),
            p.ink_faint,
        );
    }
    if response.clicked() {
        actions.push(action);
    }
}

fn bottom_button(
    ui: &mut Ui,
    label: &str,
    p: &Palette,
    actions: &mut Vec<AppAction>,
    action: AppAction,
) {
    let width = ui.available_width();
    let (rect, response) = ui.allocate_exact_size(Vec2::new(width, 30.0), Sense::click());
    let response = response.on_hover_cursor(CursorIcon::PointingHand);
    response.widget_info(|| WidgetInfo::labeled(WidgetType::Button, true, label));
    if response.hovered() {
        ui.painter()
            .rect_filled(rect, CornerRadius::same(7), p.surface_hover);
    }
    ui.painter().text(
        egui::pos2(rect.left() + 10.0, rect.center().y),
        egui::Align2::LEFT_CENTER,
        label,
        ui_font(12.5),
        p.ink_muted,
    );
    if response.clicked() {
        actions.push(action);
    }
}

#[allow(dead_code)]
pub fn response_hover(ui: &Ui, rect: egui::Rect) -> Response {
    ui.interact(rect, ui.id().with("noop"), Sense::hover())
}
