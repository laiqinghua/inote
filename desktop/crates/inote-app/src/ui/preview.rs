//! Markdown preview: `pulldown-cmark` event stream parsed into a compact block
//! model, then rendered with native egui widgets (no HTML, no WebView).
//!
//! Parsing is pure and unit-tested; rendering supports headings, bold,
//! italic, strikethrough, quotes, ordered/unordered/task lists, inline code,
//! code blocks, tables, links, images (shown as links/placeholders) and
//! horizontal rules.

use egui::{
    Align, Color32, CornerRadius, FontId, Frame, Hyperlink, Layout, Margin, RichText, ScrollArea,
    Stroke, Ui, Vec2,
};
use pulldown_cmark::{CodeBlockKind, Event, HeadingLevel, Options, Parser, Tag, TagEnd};

use super::theme::{mono_font, reading_family, reading_font, ui_font, Palette};
use crate::worker::ListFilter;

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum InlineKind {
    Text,
    Bold,
    Italic,
    Strike,
    Code,
    Link(String),
    Image(String),
    SoftBreak,
    HardBreak,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Inline {
    pub kind: InlineKind,
    pub text: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Block {
    Heading {
        level: u8,
        inlines: Vec<Inline>,
    },
    Paragraph(Vec<Inline>),
    Quote(Vec<Block>),
    CodeBlock {
        lang: String,
        code: String,
    },
    List {
        ordered: bool,
        start: u64,
        items: Vec<Vec<Block>>,
    },
    Table {
        alignments: Vec<Align>,
        header: Vec<Vec<Inline>>,
        rows: Vec<Vec<Vec<Inline>>>,
    },
    Rule,
}

/// Parse Markdown into the preview block model.
pub fn parse_markdown(src: &str) -> Vec<Block> {
    let mut options = Options::empty();
    options.insert(Options::ENABLE_TABLES);
    options.insert(Options::ENABLE_STRIKETHROUGH);
    options.insert(Options::ENABLE_TASKLISTS);
    let parser = Parser::new_ext(src, options);
    let mut builder = Builder::default();
    for event in parser {
        builder.event(event);
    }
    builder.finish()
}

enum FrameKind {
    Root,
    Quote,
    List { ordered: bool, start: u64 },
    Item,
}

struct Node {
    kind: FrameKind,
    blocks: Vec<Block>,
    items: Vec<Vec<Block>>,
}

impl Node {
    fn root() -> Self {
        Node {
            kind: FrameKind::Root,
            blocks: Vec::new(),
            items: Vec::new(),
        }
    }
}

struct TableState {
    alignments: Vec<Align>,
    header: Vec<Vec<Inline>>,
    rows: Vec<Vec<Vec<Inline>>>,
    current_row: Vec<Vec<Inline>>,
    current_cell: Vec<Inline>,
    in_head: bool,
}

struct Builder {
    frames: Vec<Node>,
    inlines: Vec<Inline>,
    bold: usize,
    italic: usize,
    strike: usize,
    link: Option<(String, usize)>,
    image: Option<(String, usize)>,
    code_block: Option<(String, String)>,
    table: Option<TableState>,
}

impl Default for Builder {
    fn default() -> Self {
        Builder {
            frames: vec![Node::root()],
            inlines: Vec::new(),
            bold: 0,
            italic: 0,
            strike: 0,
            link: None,
            image: None,
            code_block: None,
            table: None,
        }
    }
}

impl Builder {
    fn event(&mut self, event: Event<'_>) {
        match event {
            Event::Start(tag) => self.start(tag),
            Event::End(tag) => self.end(tag),
            Event::Text(text) => {
                if let Some((_, code)) = self.code_block.as_mut() {
                    code.push_str(&text);
                } else {
                    self.push_text(text.into_string());
                }
            }
            Event::Code(text) => self.push_inline(Inline {
                kind: InlineKind::Code,
                text: text.into_string(),
            }),
            Event::SoftBreak => self.push_inline(Inline {
                kind: InlineKind::SoftBreak,
                text: " ".into(),
            }),
            Event::HardBreak => self.push_inline(Inline {
                kind: InlineKind::HardBreak,
                text: "\n".into(),
            }),
            Event::Rule => self.push_block(Block::Rule),
            Event::TaskListMarker(checked) => {
                let marker = if checked { "☑ " } else { "☐ " };
                self.push_inline(Inline {
                    kind: InlineKind::Bold,
                    text: marker.into(),
                });
            }
            Event::Html(html) | Event::InlineHtml(html) => {
                let trimmed = html.trim();
                if !trimmed.is_empty() {
                    self.push_text(trimmed.to_string());
                }
            }
            Event::FootnoteReference(label) => self.push_inline(Inline {
                kind: InlineKind::Text,
                text: format!("[^{label}]"),
            }),
            _ => {}
        }
    }

    fn start(&mut self, tag: Tag<'_>) {
        match tag {
            Tag::Paragraph => {}
            Tag::Heading { .. } => self.inlines.clear(),
            Tag::BlockQuote(_) => self.frames.push(Node {
                kind: FrameKind::Quote,
                blocks: Vec::new(),
                items: Vec::new(),
            }),
            Tag::CodeBlock(kind) => {
                let lang = match kind {
                    CodeBlockKind::Fenced(lang) => lang.into_string(),
                    CodeBlockKind::Indented => String::new(),
                };
                self.code_block = Some((lang, String::new()));
            }
            Tag::List(start) => self.frames.push(Node {
                kind: FrameKind::List {
                    ordered: start.is_some(),
                    start: start.unwrap_or(1),
                },
                blocks: Vec::new(),
                items: Vec::new(),
            }),
            Tag::Item => self.frames.push(Node {
                kind: FrameKind::Item,
                blocks: Vec::new(),
                items: Vec::new(),
            }),
            Tag::Table(alignments) => {
                let aligns = alignments
                    .iter()
                    .map(|a| match a {
                        pulldown_cmark::Alignment::Left | pulldown_cmark::Alignment::None => {
                            Align::LEFT
                        }
                        pulldown_cmark::Alignment::Center => Align::Center,
                        pulldown_cmark::Alignment::Right => Align::RIGHT,
                    })
                    .collect();
                self.table = Some(TableState {
                    alignments: aligns,
                    header: Vec::new(),
                    rows: Vec::new(),
                    current_row: Vec::new(),
                    current_cell: Vec::new(),
                    in_head: false,
                });
            }
            Tag::TableHead => {
                if let Some(t) = self.table.as_mut() {
                    t.in_head = true;
                }
            }
            Tag::TableRow => {
                if let Some(t) = self.table.as_mut() {
                    t.current_row.clear();
                }
            }
            Tag::TableCell => {
                if let Some(t) = self.table.as_mut() {
                    t.current_cell.clear();
                }
            }
            Tag::Emphasis => self.italic += 1,
            Tag::Strong => self.bold += 1,
            Tag::Strikethrough => self.strike += 1,
            Tag::Link { dest_url, .. } => {
                let start = self.current_inlines().len();
                self.link = Some((dest_url.into_string(), start));
            }
            Tag::Image { dest_url, .. } => {
                let start = self.current_inlines().len();
                self.image = Some((dest_url.into_string(), start));
            }
            _ => {}
        }
    }

    fn end(&mut self, tag: TagEnd) {
        match tag {
            TagEnd::Paragraph => {
                if self.table.is_none() {
                    let inlines = std::mem::take(&mut self.inlines);
                    if !inlines.is_empty() {
                        self.push_block(Block::Paragraph(inlines));
                    }
                }
            }
            TagEnd::Heading(level) => {
                let inlines = std::mem::take(&mut self.inlines);
                self.push_block(Block::Heading {
                    level: heading_level(level),
                    inlines,
                });
            }
            TagEnd::BlockQuote(_) => {
                if !self.inlines.is_empty() {
                    let inlines = std::mem::take(&mut self.inlines);
                    self.push_block(Block::Paragraph(inlines));
                }
                if let Some(frame) = self.frames.pop() {
                    self.push_block(Block::Quote(frame.blocks));
                }
            }
            TagEnd::CodeBlock => {
                if let Some((lang, code)) = self.code_block.take() {
                    self.push_block(Block::CodeBlock {
                        lang,
                        code: code.trim_end_matches('\n').to_string(),
                    });
                }
            }
            TagEnd::List(_) => {
                if !self.inlines.is_empty() {
                    let inlines = std::mem::take(&mut self.inlines);
                    self.push_block(Block::Paragraph(inlines));
                }
                if let Some(frame) = self.frames.pop() {
                    if let FrameKind::List { ordered, start } = frame.kind {
                        self.push_block(Block::List {
                            ordered,
                            start,
                            items: frame.items,
                        });
                    }
                }
            }
            TagEnd::Item => {
                if !self.inlines.is_empty() {
                    let inlines = std::mem::take(&mut self.inlines);
                    self.push_block(Block::Paragraph(inlines));
                }
                if let Some(frame) = self.frames.pop() {
                    if let Some(parent) = self.frames.last_mut() {
                        parent.items.push(frame.blocks);
                    }
                }
            }
            TagEnd::Table => {
                if let Some(t) = self.table.take() {
                    self.push_block(Block::Table {
                        alignments: t.alignments,
                        header: t.header,
                        rows: t.rows,
                    });
                }
            }
            TagEnd::TableHead => {
                if let Some(t) = self.table.as_mut() {
                    t.in_head = false;
                    t.current_row.clear();
                }
            }
            TagEnd::TableRow => {
                if let Some(t) = self.table.as_mut() {
                    let row = std::mem::take(&mut t.current_row);
                    t.rows.push(row);
                }
            }
            TagEnd::TableCell => {
                if let Some(t) = self.table.as_mut() {
                    let cell = std::mem::take(&mut t.current_cell);
                    if t.in_head {
                        t.header.push(cell);
                    } else {
                        t.current_row.push(cell);
                    }
                }
            }
            TagEnd::Emphasis => self.italic = self.italic.saturating_sub(1),
            TagEnd::Strong => self.bold = self.bold.saturating_sub(1),
            TagEnd::Strikethrough => self.strike = self.strike.saturating_sub(1),
            TagEnd::Link => {
                if let Some((url, start)) = self.link.take() {
                    let inlines = self.current_inlines_mut();
                    let start = start.min(inlines.len());
                    let inner: Vec<Inline> = inlines.drain(start..).collect();
                    let text: String = inner.iter().map(|i| i.text.as_str()).collect();
                    let text = if text.trim().is_empty() {
                        url.clone()
                    } else {
                        text
                    };
                    inlines.push(Inline {
                        kind: InlineKind::Link(url),
                        text,
                    });
                }
            }
            TagEnd::Image => {
                if let Some((url, start)) = self.image.take() {
                    let inlines = self.current_inlines_mut();
                    let start = start.min(inlines.len());
                    let inner: Vec<Inline> = inlines.drain(start..).collect();
                    let text: String = inner.iter().map(|i| i.text.as_str()).collect();
                    let text = if text.trim().is_empty() {
                        "图片".to_string()
                    } else {
                        text
                    };
                    inlines.push(Inline {
                        kind: InlineKind::Image(url),
                        text,
                    });
                }
            }
            _ => {}
        }
    }

    fn current_inlines(&self) -> &Vec<Inline> {
        match self.table.as_ref() {
            Some(t) => &t.current_cell,
            None => &self.inlines,
        }
    }

    fn current_inlines_mut(&mut self) -> &mut Vec<Inline> {
        match self.table.as_mut() {
            Some(t) => &mut t.current_cell,
            None => &mut self.inlines,
        }
    }

    fn push_inline(&mut self, inline: Inline) {
        self.current_inlines_mut().push(inline);
    }

    fn push_text(&mut self, text: String) {
        let kind = if self.strike > 0 {
            InlineKind::Strike
        } else if self.bold > 0 {
            InlineKind::Bold
        } else if self.italic > 0 {
            InlineKind::Italic
        } else {
            InlineKind::Text
        };
        self.push_inline(Inline { kind, text });
    }

    fn push_block(&mut self, block: Block) {
        if let Some(frame) = self.frames.last_mut() {
            frame.blocks.push(block);
        }
    }

    fn finish(mut self) -> Vec<Block> {
        if !self.inlines.is_empty() {
            let inlines = std::mem::take(&mut self.inlines);
            self.push_block(Block::Paragraph(inlines));
        }
        let mut out = Vec::new();
        for frame in self.frames {
            if matches!(frame.kind, FrameKind::Root) {
                out.extend(frame.blocks);
            } else {
                out.extend(frame.blocks);
                for item in frame.items {
                    out.push(Block::Paragraph(vec![Inline {
                        kind: InlineKind::Text,
                        text: format!("{item:?}"),
                    }]));
                }
            }
        }
        out
    }
}

fn heading_level(level: HeadingLevel) -> u8 {
    match level {
        HeadingLevel::H1 => 1,
        HeadingLevel::H2 => 2,
        HeadingLevel::H3 => 3,
        HeadingLevel::H4 => 4,
        HeadingLevel::H5 => 5,
        HeadingLevel::H6 => 6,
    }
}

/// Render parsed blocks into a scrollable preview pane.
pub fn show_preview(ui: &mut Ui, blocks: &[Block], p: &Palette) {
    ScrollArea::vertical()
        .id_salt("preview-scroll")
        .auto_shrink([false, false])
        .show(ui, |ui| {
            ui.add_space(18.0);
            let max_w = 720.0f32.min(ui.available_width() - 48.0).max(240.0);
            let side = ((ui.available_width() - max_w) / 2.0).max(0.0);
            ui.horizontal(|ui| {
                ui.add_space(side);
                ui.vertical(|ui| {
                    ui.set_max_width(max_w);
                    if blocks.is_empty() {
                        ui.label(
                            RichText::new("预览会在这里实时显示。")
                                .font(ui_font(14.0))
                                .color(p.ink_faint),
                        );
                    }
                    for block in blocks {
                        render_block(ui, block, p, 0);
                    }
                    ui.add_space(48.0);
                });
            });
        });
}

fn render_block(ui: &mut Ui, block: &Block, p: &Palette, depth: usize) {
    match block {
        Block::Heading { level, inlines } => {
            let size = match level {
                1 => 30.0,
                2 => 25.0,
                3 => 21.0,
                4 => 18.0,
                _ => 16.0,
            };
            ui.add_space(if *level <= 2 { 18.0 } else { 12.0 });
            render_inline_rich(ui, inlines, p, Some(reading_font(size)), p.ink_strong, true);
            if *level <= 2 {
                ui.add_space(2.0);
                let rect = ui.available_rect_before_wrap();
                let y = rect.top();
                ui.painter().line_segment(
                    [
                        egui::pos2(rect.left(), y),
                        egui::pos2(rect.left() + rect.width().min(56.0), y),
                    ],
                    Stroke::new(2.0_f32, p.accent_line),
                );
                ui.add_space(6.0);
            } else {
                ui.add_space(4.0);
            }
        }
        Block::Paragraph(inlines) => {
            render_inline_rich(ui, inlines, p, None, p.ink, false);
            ui.add_space(10.0);
        }
        Block::Quote(blocks) => {
            ui.add_space(4.0);
            Frame::new()
                .fill(p.surface_sunken.gamma_multiply(0.75))
                .inner_margin(Margin::symmetric(14, 10))
                .corner_radius(CornerRadius::same(6))
                .show(ui, |ui| {
                    ui.horizontal(|ui| {
                        let rect = ui.available_rect_before_wrap();
                        let height = rect.height().max(18.0);
                        ui.painter().rect_filled(
                            egui::Rect::from_min_size(rect.min, Vec2::new(3.0, height)),
                            CornerRadius::same(2),
                            p.accent,
                        );
                        ui.add_space(10.0);
                        ui.vertical(|ui| {
                            for b in blocks {
                                render_block(ui, b, p, depth + 1);
                            }
                        });
                    });
                });
            ui.add_space(10.0);
        }
        Block::CodeBlock { lang, code } => {
            ui.add_space(4.0);
            Frame::new()
                .fill(p.surface_sunken)
                .stroke(Stroke::new(1.0_f32, p.border))
                .inner_margin(Margin::same(12))
                .corner_radius(CornerRadius::same(8))
                .show(ui, |ui| {
                    ui.set_width(ui.available_width());
                    if !lang.is_empty() {
                        ui.label(
                            RichText::new(lang.as_str())
                                .font(ui_font(11.0))
                                .color(p.ink_faint),
                        );
                        ui.add_space(4.0);
                    }
                    ui.add(
                        egui::Label::new(
                            RichText::new(code.as_str())
                                .font(mono_font(13.0))
                                .color(p.code_ink),
                        )
                        .selectable(true)
                        .wrap(),
                    );
                });
            ui.add_space(12.0);
        }
        Block::List {
            ordered,
            start,
            items,
        } => {
            for (idx, item) in items.iter().enumerate() {
                ui.horizontal(|ui| {
                    let marker = if *ordered {
                        format!("{}.", start + idx as u64)
                    } else {
                        "•".to_string()
                    };
                    ui.label(
                        RichText::new(marker)
                            .font(ui_font(14.0))
                            .color(p.accent_ink),
                    );
                    ui.vertical(|ui| {
                        for b in item {
                            render_block(ui, b, p, depth + 1);
                        }
                    });
                });
            }
            if items.is_empty() {
                ui.add_space(6.0);
            }
            ui.add_space(6.0);
        }
        Block::Table {
            alignments,
            header,
            rows,
        } => {
            egui::Grid::new(("md-table", depth, rows.len()))
                .striped(true)
                .spacing([16.0, 8.0])
                .show(ui, |ui| {
                    if !header.is_empty() {
                        for (i, cell) in header.iter().enumerate() {
                            let align = alignments.get(i).copied().unwrap_or(Align::LEFT);
                            render_cell(ui, cell, p, align, true);
                        }
                        ui.end_row();
                    }
                    for row in rows {
                        for (i, cell) in row.iter().enumerate() {
                            let align = alignments.get(i).copied().unwrap_or(Align::LEFT);
                            render_cell(ui, cell, p, align, false);
                        }
                        ui.end_row();
                    }
                });
            ui.add_space(12.0);
        }
        Block::Rule => {
            ui.add_space(8.0);
            let rect = ui.available_rect_before_wrap();
            let y = rect.top();
            ui.painter().line_segment(
                [egui::pos2(rect.left(), y), egui::pos2(rect.right(), y)],
                Stroke::new(1.0_f32, p.border),
            );
            ui.add_space(14.0);
        }
    }
}

fn render_cell(ui: &mut Ui, cell: &[Inline], p: &Palette, align: Align, header: bool) {
    ui.with_layout(Layout::top_down(align), |ui| {
        render_inline_rich(
            ui,
            cell,
            p,
            None,
            if header { p.ink_strong } else { p.ink },
            header,
        );
    });
}

fn render_inline_rich(
    ui: &mut Ui,
    inlines: &[Inline],
    p: &Palette,
    font: Option<FontId>,
    base_color: Color32,
    strong: bool,
) {
    ui.horizontal_wrapped(|ui| {
        ui.spacing_mut().item_spacing.x = 0.0;
        ui.spacing_mut().item_spacing.y = 2.0;
        let base_size = font.as_ref().map(|f| f.size).unwrap_or(14.5);
        let family = font
            .as_ref()
            .map(|f| f.family.clone())
            .unwrap_or_else(reading_family);
        for inline in inlines {
            match &inline.kind {
                InlineKind::SoftBreak => {
                    ui.label(RichText::new(" ").size(base_size).font(ui_font(base_size)));
                }
                InlineKind::HardBreak => {
                    ui.end_row();
                }
                InlineKind::Text | InlineKind::Bold | InlineKind::Italic | InlineKind::Strike => {
                    let mut text = RichText::new(inline.text.as_str())
                        .font(FontId::new(base_size, family.clone()))
                        .color(base_color);
                    if matches!(inline.kind, InlineKind::Bold) || strong {
                        text = text.strong();
                    }
                    if matches!(inline.kind, InlineKind::Strike) {
                        text = text.strikethrough();
                    }
                    if matches!(inline.kind, InlineKind::Italic) {
                        text = text.italics();
                    }
                    ui.add(egui::Label::new(text).wrap());
                }
                InlineKind::Code => {
                    let text = RichText::new(format!(" {} ", inline.text))
                        .font(mono_font((base_size - 1.0).max(11.0)))
                        .color(p.code_ink)
                        .background_color(p.surface_sunken);
                    ui.add(egui::Label::new(text).wrap());
                }
                InlineKind::Link(url) => {
                    let label = if inline.text.is_empty() {
                        url.clone()
                    } else {
                        inline.text.clone()
                    };
                    ui.add(Hyperlink::from_label_and_url(
                        RichText::new(label)
                            .font(FontId::new(base_size, family.clone()))
                            .color(p.link)
                            .underline(),
                        url,
                    ));
                }
                InlineKind::Image(url) => {
                    let text = RichText::new(format!("🖼 {}", inline.text))
                        .font(ui_font(base_size - 0.5))
                        .color(p.ink_muted);
                    ui.add(Hyperlink::from_label_and_url(text, url))
                        .on_hover_text(url.as_str());
                }
            }
        }
    });
}

/// Compute a plain-text excerpt for the note list (first non-empty lines,
/// stripped of common Markdown markers).
pub fn excerpt(body: &str, max_chars: usize) -> String {
    let mut out = String::new();
    for line in body.lines() {
        let trimmed = line.trim();
        if trimmed.is_empty() || trimmed.starts_with("```") {
            continue;
        }
        let cleaned = trimmed
            .trim_start_matches(['#', '>', '-', '*', '+', ' '])
            .trim();
        if cleaned.is_empty() {
            continue;
        }
        out.push_str(cleaned);
        out.push(' ');
        if out.chars().count() >= max_chars {
            break;
        }
    }
    let full: String = out.trim().chars().take(max_chars).collect();
    let total = out.trim().chars().count();
    if total > max_chars {
        format!("{full}…")
    } else {
        full
    }
}

/// Filter produced by full-text search mode.
pub fn search_filter(query: &str) -> ListFilter {
    super::editor::filter_with_query(query)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_headings_paragraphs_and_inline_styles() {
        let blocks = parse_markdown("# 标题\n\n正文 **粗体** 与 *斜体* 和 `code` ~~删除~~\n");
        assert!(
            matches!(&blocks[0], Block::Heading { level: 1, inlines } if inlines.iter().any(|i| i.text.contains("标题")))
        );
        let Block::Paragraph(inlines) = &blocks[1] else {
            panic!("expected paragraph, got {:?}", blocks[1]);
        };
        assert!(inlines
            .iter()
            .any(|i| i.kind == InlineKind::Bold && i.text.contains("粗体")));
        assert!(inlines
            .iter()
            .any(|i| i.kind == InlineKind::Italic && i.text.contains("斜体")));
        assert!(inlines
            .iter()
            .any(|i| i.kind == InlineKind::Code && i.text == "code"));
        assert!(inlines
            .iter()
            .any(|i| i.kind == InlineKind::Strike && i.text.contains("删除")));
    }

    #[test]
    fn parses_code_blocks_with_language() {
        let blocks = parse_markdown("```rust\nfn main() {\n    println!(\"hi\");\n}\n```\n");
        match &blocks[0] {
            Block::CodeBlock { lang, code } => {
                assert_eq!(lang, "rust");
                assert!(code.contains("fn main()"));
                assert!(code.contains("println!"));
            }
            other => panic!("expected code block, got {other:?}"),
        }
    }

    #[test]
    fn parses_quotes_lists_and_rules() {
        let blocks = parse_markdown("> 引用一段话\n\n- 第一项\n- 第二项\n\n1. 甲\n2. 乙\n\n---\n");
        assert!(blocks.iter().any(|b| matches!(b, Block::Quote(_))));
        let lists: Vec<_> = blocks
            .iter()
            .filter_map(|b| match b {
                Block::List {
                    ordered,
                    start,
                    items,
                } => Some((*ordered, *start, items.len())),
                _ => None,
            })
            .collect();
        assert!(lists
            .iter()
            .any(|(ordered, _, count)| !*ordered && *count == 2));
        assert!(lists
            .iter()
            .any(|(ordered, start, count)| *ordered && *start == 1 && *count == 2));
        assert!(blocks.iter().any(|b| matches!(b, Block::Rule)));
    }

    #[test]
    fn parses_links_images_and_tables() {
        let blocks = parse_markdown(
            "访问 [示例](https://example.com) 和 ![图](https://img.example/a.png)\n\n| 名称 | 值 |\n| --- | ---: |\n| 甲 | 1 |\n| 乙 | 2 |\n",
        );
        let Block::Paragraph(inlines) = &blocks[0] else {
            panic!("expected paragraph, got {:?}", blocks[0]);
        };
        assert!(inlines.iter().any(
            |i| matches!(&i.kind, InlineKind::Link(u) if u == "https://example.com")
                && i.text == "示例"
        ));
        assert!(inlines
            .iter()
            .any(|i| matches!(&i.kind, InlineKind::Image(u) if u == "https://img.example/a.png")));
        match &blocks[1] {
            Block::Table {
                alignments,
                header,
                rows,
            } => {
                assert_eq!(alignments.len(), 2);
                assert_eq!(alignments[1], Align::RIGHT);
                assert_eq!(header.len(), 2);
                assert_eq!(rows.len(), 2);
                assert_eq!(rows[0].len(), 2);
            }
            other => panic!("expected table, got {other:?}"),
        }
    }

    #[test]
    fn task_list_markers_are_rendered_as_symbols() {
        let blocks = parse_markdown("- [x] 完成\n- [ ] 待办\n");
        let Block::List { items, .. } = &blocks[0] else {
            panic!("expected list, got {:?}", blocks);
        };
        assert_eq!(items.len(), 2);
        let text_of = |blocks: &[Block]| -> String {
            blocks
                .iter()
                .flat_map(|b| match b {
                    Block::Paragraph(inlines) => {
                        inlines.iter().map(|i| i.text.clone()).collect::<Vec<_>>()
                    }
                    _ => vec![],
                })
                .collect()
        };
        assert!(text_of(&items[0]).contains('☑'));
        assert!(text_of(&items[1]).contains('☐'));
    }

    #[test]
    fn nested_lists_keep_items() {
        let blocks = parse_markdown("- 外层\n  - 内层\n- 第二项\n");
        let Block::List { items, .. } = &blocks[0] else {
            panic!("expected list, got {:?}", blocks);
        };
        assert_eq!(items.len(), 2);
        assert!(items[0]
            .iter()
            .any(|b| matches!(b, Block::List { items, .. } if items.len() == 1)));
    }

    #[test]
    fn raw_html_is_shown_as_text_not_executed() {
        let blocks = parse_markdown("<script>alert('x')</script>\n");
        let text = format!("{blocks:?}");
        assert!(text.contains("script"));
        assert!(matches!(&blocks[0], Block::Paragraph(_)));
    }

    #[test]
    fn excerpt_strips_markdown_markers_and_truncates() {
        assert_eq!(excerpt("# 标题\n\n正文内容", 20), "标题 正文内容");
        let long = "字".repeat(80);
        let ex = excerpt(&long, 10);
        assert_eq!(ex.chars().count(), 11);
        assert!(ex.ends_with('…'));
        assert_eq!(excerpt("", 10), "");
        assert_eq!(excerpt("```\ncode\n```", 10), "code");
    }

    #[test]
    fn empty_document_is_empty() {
        assert!(parse_markdown("").is_empty());
        assert!(parse_markdown("   \n\n").is_empty());
    }
}
