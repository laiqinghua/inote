//! Markdown source editor: `egui::TextEdit::multiline` + a custom layouter for
//! syntax highlighting, plus pure highlight helpers that are unit-tested.

use egui::epaint::text::{LayoutJob, LayoutSection, TextFormat};
use egui::{Color32, FontId, Galley, Stroke, TextBuffer, TextEdit, TextStyle, Ui, Vec2};
use std::sync::Arc;

use super::theme::{mono_font, Palette};
use crate::worker::ListFilter;

/// Byte ranges with a highlight kind, sorted and non-overlapping.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Tok {
    Heading,
    Marker,
    Bold,
    Italic,
    Strike,
    Code,
    CodeBlock,
    Quote,
    Link,
    Url,
    List,
    Rule,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Span {
    pub start: usize,
    pub end: usize,
    pub tok: Tok,
}

/// Compute Markdown highlight spans for `text` (byte offsets, never panicking
/// on multi-byte UTF-8; returns spans in sorted order without overlaps).
pub fn highlight_spans(text: &str) -> Vec<Span> {
    let mut spans = Vec::new();
    let mut in_code_block = false;
    let mut offset = 0usize;
    for line in text.split_inclusive('\n') {
        let line_start = offset;
        let line_no_nl = line.trim_end_matches(['\n', '\r']);
        let line_end = line_start + line_no_nl.len();
        offset += line.len();

        let trimmed = line_no_nl.trim_start();
        let lead = line_no_nl.len() - trimmed.len();

        if trimmed.starts_with("```") || trimmed.starts_with("~~~") {
            spans.push(Span {
                start: line_start,
                end: line_end,
                tok: Tok::CodeBlock,
            });
            in_code_block = !in_code_block;
            continue;
        }
        if in_code_block {
            spans.push(Span {
                start: line_start,
                end: line_end,
                tok: Tok::CodeBlock,
            });
            continue;
        }
        if trimmed.is_empty() {
            continue;
        }

        // Horizontal rule.
        if trimmed.chars().all(|c| c == '-' || c == ' ' || c == '*')
            && trimmed.chars().filter(|c| *c == '-' || *c == '*').count() >= 3
            && (trimmed.starts_with("---") || trimmed.starts_with("***"))
        {
            spans.push(Span {
                start: line_start + lead,
                end: line_end,
                tok: Tok::Rule,
            });
            continue;
        }

        // Headings.
        if trimmed.starts_with('#') {
            let hashes = trimmed.chars().take_while(|c| *c == '#').count();
            if hashes <= 6 && trimmed[hashes..].starts_with(' ') {
                spans.push(Span {
                    start: line_start + lead,
                    end: line_start + lead + hashes,
                    tok: Tok::Marker,
                });
                spans.push(Span {
                    start: line_start + lead + hashes,
                    end: line_end,
                    tok: Tok::Heading,
                });
                push_inline(&mut spans, line_no_nl, line_start, lead + hashes);
                continue;
            }
        }

        // Block quote.
        if trimmed.starts_with('>') {
            spans.push(Span {
                start: line_start + lead,
                end: line_start + lead + 1,
                tok: Tok::Marker,
            });
            spans.push(Span {
                start: line_start + lead,
                end: line_end,
                tok: Tok::Quote,
            });
            push_inline(&mut spans, line_no_nl, line_start, lead + 1);
            continue;
        }

        // List item (also task list).
        if is_list_marker(trimmed) {
            let marker_len = list_marker_len(trimmed);
            spans.push(Span {
                start: line_start + lead,
                end: line_start + lead + marker_len,
                tok: Tok::List,
            });
            push_inline(&mut spans, line_no_nl, line_start, lead + marker_len);
            continue;
        }

        // Fenced code inside table? Fall back to inline scanning.
        push_inline(&mut spans, line_no_nl, line_start, lead);
    }
    normalize_spans(&mut spans, text.len());
    spans
}

fn is_list_marker(trimmed: &str) -> bool {
    if trimmed.starts_with("- ") || trimmed.starts_with("* ") || trimmed.starts_with("+ ") {
        return true;
    }
    let digits = trimmed.chars().take_while(|c| c.is_ascii_digit()).count();
    if digits > 0 && digits <= 9 {
        let rest = &trimmed[digits..];
        if rest.starts_with(". ") || rest.starts_with(") ") {
            return true;
        }
    }
    false
}

fn list_marker_len(trimmed: &str) -> usize {
    if trimmed.starts_with("- ") || trimmed.starts_with("* ") || trimmed.starts_with("+ ") {
        return 2;
    }
    let digits = trimmed.chars().take_while(|c| c.is_ascii_digit()).count();
    digits + 2
}

fn push_inline(spans: &mut Vec<Span>, line: &str, line_start: usize, from: usize) {
    let bytes = line.as_bytes();
    if from >= bytes.len() {
        return;
    }
    let sub = &line[from..];
    let base = line_start + from;

    // Inline code (`...`), link text `[label](url)`, then emphasis markers.
    let mut i = 0usize;
    let b = sub.as_bytes();
    while i < b.len() {
        let ch = sub[i..].chars().next().unwrap_or(' ');
        let clen = ch.len_utf8();
        match ch {
            '`' => {
                let tick_end = sub[i..]
                    .char_indices()
                    .take_while(|(_, c)| *c == '`')
                    .last()
                    .map(|(idx, c)| idx + c.len_utf8())
                    .unwrap_or(clen);
                if let Some(rel) = sub[i + tick_end..].find('`') {
                    let end = i + tick_end + rel + 1;
                    spans.push(Span {
                        start: base + i,
                        end: base + end,
                        tok: Tok::Code,
                    });
                    i = end;
                    continue;
                }
            }
            '[' => {
                if let Some(close) = sub[i + 1..].find("](") {
                    let label_start = i + 1;
                    let label_end = i + 1 + close;
                    let paren_start = label_end + 1;
                    if let Some(paren_close) = sub[paren_start + 1..].find(')') {
                        let url_start = paren_start + 1;
                        let url_end = url_start + paren_close;
                        spans.push(Span {
                            start: base + label_start,
                            end: base + label_end,
                            tok: Tok::Link,
                        });
                        spans.push(Span {
                            start: base + url_start,
                            end: base + url_end,
                            tok: Tok::Url,
                        });
                        i = url_end + 1;
                        continue;
                    }
                }
            }
            '*' => {
                let count = sub[i..].chars().take_while(|c| *c == '*').count();
                if count >= 2 {
                    if let Some(rel) = sub[i + 2..].find("**") {
                        let content_start = i + 2;
                        let content_end = content_start + rel;
                        spans.push(Span {
                            start: base + i,
                            end: base + content_start,
                            tok: Tok::Marker,
                        });
                        spans.push(Span {
                            start: base + content_start,
                            end: base + content_end,
                            tok: Tok::Bold,
                        });
                        spans.push(Span {
                            start: base + content_end,
                            end: base + content_end + 2,
                            tok: Tok::Marker,
                        });
                        i = content_end + 2;
                        continue;
                    }
                } else if let Some(rel) = sub[i + 1..].find('*') {
                    let content_start = i + 1;
                    let content_end = content_start + rel;
                    if content_end > content_start && !sub[content_start..content_end].contains(' ')
                    {
                        spans.push(Span {
                            start: base + i,
                            end: base + content_start,
                            tok: Tok::Marker,
                        });
                        spans.push(Span {
                            start: base + content_start,
                            end: base + content_end,
                            tok: Tok::Italic,
                        });
                        spans.push(Span {
                            start: base + content_end,
                            end: base + content_end + 1,
                            tok: Tok::Marker,
                        });
                        i = content_end + 1;
                        continue;
                    }
                }
            }
            '~' => {
                if let Some(rel) = sub[i + 1..].find("~~") {
                    let content_start = i + 2;
                    let content_end = content_start + rel;
                    if content_end < sub.len() && content_end > content_start {
                        spans.push(Span {
                            start: base + i,
                            end: base + content_start,
                            tok: Tok::Marker,
                        });
                        spans.push(Span {
                            start: base + content_start,
                            end: base + content_end,
                            tok: Tok::Strike,
                        });
                        spans.push(Span {
                            start: base + content_end,
                            end: base + content_end + 2,
                            tok: Tok::Marker,
                        });
                        i = content_end + 2;
                        continue;
                    }
                }
            }
            _ => {}
        }
        i += clen;
    }
}

/// Sort spans, clamp to bounds, split at overlaps so painting is well-defined.
fn normalize_spans(spans: &mut Vec<Span>, text_len: usize) {
    spans.retain(|s| s.start < s.end && s.start < text_len);
    for s in spans.iter_mut() {
        s.end = s.end.min(text_len);
    }
    spans.sort_by_key(|s| (s.start, std::cmp::Reverse(s.end)));

    // Priority order: more specific tokens win over line-wide ones.
    fn priority(t: Tok) -> u8 {
        match t {
            Tok::CodeBlock => 9,
            Tok::Code => 8,
            Tok::Heading => 7,
            Tok::Link | Tok::Url => 6,
            Tok::Bold => 5,
            Tok::Italic => 4,
            Tok::Strike => 4,
            Tok::Quote => 3,
            Tok::List => 3,
            Tok::Marker => 2,
            Tok::Rule => 1,
        }
    }
    let src = std::mem::take(spans);
    let mut result: Vec<Span> = Vec::with_capacity(src.len());
    for cand in src {
        let mut start = cand.start;
        let mut pending: Vec<Span> = Vec::new();
        while start < cand.end {
            let mut overlapping_end = None;
            for existing in result.iter().rev() {
                if existing.end <= start {
                    break;
                }
                if existing.start <= start {
                    overlapping_end = Some(existing.end);
                    break;
                }
            }
            match overlapping_end {
                Some(end) => {
                    if priority(cand.tok)
                        > priority(result.last().map(|s| s.tok).unwrap_or(Tok::Rule))
                        && result
                            .iter()
                            .rev()
                            .find(|e| e.start <= start && e.end > start)
                            .map(|e| priority(cand.tok) > priority(e.tok))
                            .unwrap_or(false)
                    {
                        // Candidate wins: trim existing spans covering [start, end).
                        let cut_end = end.min(cand.end);
                        let mut updated = Vec::with_capacity(result.len() + 2);
                        for e in result.drain(..) {
                            if e.start < cut_end && e.end > start {
                                if e.start < start {
                                    updated.push(Span { end: start, ..e });
                                }
                                if e.end > cut_end {
                                    updated.push(Span {
                                        start: cut_end,
                                        ..e
                                    });
                                }
                            } else {
                                updated.push(e);
                            }
                        }
                        result = updated;
                        pending.push(Span {
                            start,
                            end: cut_end,
                            tok: cand.tok,
                        });
                        start = cut_end;
                    } else {
                        // Existing wins: skip past the overlap.
                        start = end;
                    }
                }
                None => {
                    pending.push(Span {
                        start,
                        end: cand.end,
                        tok: cand.tok,
                    });
                    start = cand.end;
                }
            }
        }
        result.extend(pending);
    }
    result.retain(|s| s.start < s.end);
    result.sort_by_key(|s| s.start);
    *spans = result;
}

fn token_format(tok: Tok, p: &Palette, base: FontId) -> TextFormat {
    let size = base.size;
    let family = base.family.clone();
    let mut f = TextFormat {
        font_id: base,
        color: p.ink,
        ..Default::default()
    };
    match tok {
        Tok::Heading => {
            f.font_id = FontId::new(size + 1.5, family);
            f.color = p.ink_strong;
        }
        Tok::Marker => {
            f.color = p.ink_faint;
        }
        Tok::Bold => {
            f.color = p.ink_strong;
            // Approximate bold with colour contrast; egui has no synthetic bold.
        }
        Tok::Italic => {
            f.italics = true;
            f.color = p.ink;
        }
        Tok::Strike => {
            f.strikethrough = Stroke::new(1.2_f32, p.ink_muted);
            f.color = p.ink_muted;
        }
        Tok::Code | Tok::CodeBlock => {
            f.font_id = mono_font(size - 0.5);
            f.color = p.code_ink;
            f.background = p.surface_sunken;
        }
        Tok::Quote => {
            f.color = p.ink_muted;
            f.italics = true;
        }
        Tok::Link => {
            f.color = p.link;
            f.underline = Stroke::new(1.0_f32, p.link);
        }
        Tok::Url => {
            f.color = p.ink_faint;
        }
        Tok::List => {
            f.color = p.accent_ink;
        }
        Tok::Rule => {
            f.color = p.ink_faint;
        }
    }
    f
}

/// Build the `LayoutJob` for the current text and editorial palette.
pub fn build_layout_job(
    text: &str,
    wrap_width: f32,
    p: &Palette,
    base_size: f32,
    spans: &[Span],
) -> LayoutJob {
    let base = FontId::new(base_size, super::theme::mono_family());
    let mut job = LayoutJob::default();
    job.wrap.max_width = wrap_width;
    job.break_on_newline = true;
    job.text = text.to_string();

    let mut cursor = 0usize;
    for span in spans {
        if span.start < cursor {
            continue;
        }
        if span.start > cursor {
            append_section(
                &mut job,
                cursor,
                span.start - cursor,
                token_format(Tok::Heading, p, base.clone()),
            );
            // Plain text uses ink colour, not heading colour.
            let last = job.sections.len().saturating_sub(1);
            let mut plain = token_format(Tok::Heading, p, base.clone());
            plain.font_id = base.clone();
            plain.color = p.ink;
            job.sections[last].format = plain;
        }
        append_section(
            &mut job,
            span.start,
            span.end - span.start,
            token_format(span.tok, p, base.clone()),
        );
        cursor = span.end;
    }
    if cursor < text.len() {
        let mut plain = token_format(Tok::Heading, p, base.clone());
        plain.font_id = base.clone();
        plain.color = p.ink;
        append_section(&mut job, cursor, text.len() - cursor, plain);
    }
    if text.is_empty() {
        // A single empty section keeps egui's galley height predictable.
        let mut plain = token_format(Tok::Heading, p, base.clone());
        plain.font_id = FontId::new(base_size, super::theme::mono_family());
        plain.color = p.ink;
        job.sections.push(LayoutSection {
            leading_space: 0.0,
            byte_range: 0..0,
            format: plain,
        });
    }
    job
}

fn append_section(job: &mut LayoutJob, start: usize, len: usize, format: TextFormat) {
    job.sections.push(LayoutSection {
        leading_space: 0.0,
        byte_range: start..start + len,
        format,
    });
}

/// Cached syntax spans keyed by the text; avoids recomputing on every frame
/// while the user is just moving the cursor or scrolling.
#[derive(Default)]
pub struct HighlightCache {
    text_len: usize,
    hash: u64,
    spans: Vec<Span>,
}

impl HighlightCache {
    pub fn spans(&mut self, text: &str) -> &[Span] {
        let hash = fnv1a(text.as_bytes());
        if self.hash != hash || self.text_len != text.len() {
            self.spans = highlight_spans(text);
            self.hash = hash;
            self.text_len = text.len();
        }
        &self.spans
    }
}

fn fnv1a(bytes: &[u8]) -> u64 {
    let mut h: u64 = 0xcbf29ce484222325;
    for b in bytes {
        h ^= *b as u64;
        h = h.wrapping_mul(0x100000001b3);
    }
    h
}

/// Render the Markdown editor widget inside a vertical `ScrollArea`.
/// Returns true if the text changed this frame.
///
/// The layouter is closure-local and receives the precomputed spans so it
/// doesn't re-scan the document on every keystroke layout pass.
#[allow(clippy::too_many_arguments)]
pub fn show_editor(
    ui: &mut Ui,
    id_salt: impl std::hash::Hash + Clone,
    text: &mut String,
    p: &Palette,
    base_size: f32,
    cache: &mut HighlightCache,
    focus_requested: bool,
) -> egui::Response {
    let spans = cache.spans(text).to_vec();
    let mut layouter = |ui: &Ui, buf: &dyn TextBuffer, wrap_width: f32| -> Arc<Galley> {
        let job = build_layout_job(buf.as_str(), wrap_width, p, base_size, &spans);
        ui.fonts_mut(|f| f.layout_job(job))
    };
    let mut edit = TextEdit::multiline(text)
        .id_salt(id_salt)
        .font(TextStyle::Monospace)
        .frame(false)
        .margin(egui::Margin::same(0))
        .desired_width(f32::INFINITY)
        .lock_focus(true)
        .layouter(&mut layouter);
    if focus_requested {
        edit = edit.cursor_at_end(true);
    }
    edit.show(ui).response
}

/// Trimmed gutter width for a character count (used by the status bar).
pub fn char_count(text: &str) -> usize {
    text.chars().count()
}

/// Filter helper used by the quick-open modal (title-only, case-insensitive).
pub fn title_matches(title: &str, query: &str) -> bool {
    let q = query.trim().to_lowercase();
    if q.is_empty() {
        return true;
    }
    title.to_lowercase().contains(&q)
}

/// Build a filter that searches only by query (used for global search).
pub fn filter_with_query(query: &str) -> ListFilter {
    ListFilter {
        query: query.to_string(),
        folder: None,
        tag: None,
        limit: crate::worker::LIST_INITIAL_LIMIT,
    }
}

pub fn _unused(_: Vec2, _: Color32) {}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn highlights_headings_quotes_lists_and_code() {
        let text = "# 标题\n\n> 引用内容\n\n- 列表项\n1. 有序\n\n`inline` 和 **粗体** *斜体* ~~删除~~\n\n```rust\nlet x = 1;\n```\n";
        let spans = highlight_spans(text);
        assert!(spans
            .iter()
            .any(|s| s.tok == Tok::Heading && &text[s.start..s.end] == " 标题"));
        assert!(spans
            .iter()
            .any(|s| s.tok == Tok::Quote && text[s.start..s.end].contains("引用")));
        assert!(spans
            .iter()
            .any(|s| s.tok == Tok::List && &text[s.start..s.end] == "- "));
        assert!(spans
            .iter()
            .any(|s| s.tok == Tok::Code && text[s.start..s.end].contains("inline")));
        assert!(spans
            .iter()
            .any(|s| s.tok == Tok::Bold && text[s.start..s.end].contains("粗体")));
        assert!(spans
            .iter()
            .any(|s| s.tok == Tok::Italic && text[s.start..s.end].contains("斜体")));
        assert!(spans
            .iter()
            .any(|s| s.tok == Tok::Strike && text[s.start..s.end].contains("删除")));
        assert!(spans
            .iter()
            .any(|s| s.tok == Tok::CodeBlock && text[s.start..s.end].contains("let x")));
    }

    #[test]
    fn spans_are_sorted_non_overlapping_and_utf8_safe() {
        let text = "## 中文标题 🚀\n\n- 重点：**关键内容** 与 `代码`\n\n[链接文字](https://example.com/路径)\n";
        let spans = highlight_spans(text);
        for w in spans.windows(2) {
            assert!(w[0].end <= w[1].start, "overlap: {:?} {:?}", w[0], w[1]);
        }
        for s in &spans {
            assert!(s.start < s.end);
            assert!(s.end <= text.len());
            assert!(text.is_char_boundary(s.start));
            assert!(text.is_char_boundary(s.end));
        }
    }

    #[test]
    fn handles_unterminated_and_odd_markdown_without_panicking() {
        for text in [
            "",
            "**unterminated",
            "[label](",
            "`code",
            "~~~\nnot closed",
            "####### too many",
            "---",
            "***",
            "-",
            "1.",
            "中文🚀边界",
            "\n\n\n",
        ] {
            let spans = highlight_spans(text);
            for s in &spans {
                assert!(text.is_char_boundary(s.start));
                assert!(text.is_char_boundary(s.end));
            }
        }
    }

    #[test]
    fn cache_invalidates_on_edit() {
        let mut cache = HighlightCache::default();
        let n = cache.spans("plain text").len();
        assert_eq!(n, 0);
        let spans = cache.spans("# now a heading").len();
        assert!(spans >= 1);
        let again = cache.spans("# now a heading").len();
        assert_eq!(again, spans);
    }

    #[test]
    fn title_filter_is_case_insensitive_substring() {
        assert!(title_matches("Rust 学习笔记", "rust"));
        assert!(title_matches("Rust 学习笔记", "学习"));
        assert!(title_matches("anything", "  "));
        assert!(!title_matches("Rust 学习笔记", "python"));
    }

    #[test]
    fn build_layout_job_covers_whole_text_and_wraps() {
        let p = Palette::light();
        let text = "# 标题\n正文 **粗体**";
        let spans = highlight_spans(text);
        let job = build_layout_job(text, 420.0, &p, 15.0, &spans);
        assert_eq!(job.text, text);
        assert_eq!(job.wrap.max_width, 420.0);
        let mut cursor = 0usize;
        for s in &job.sections {
            assert_eq!(s.byte_range.start, cursor);
            assert!(s.byte_range.end >= s.byte_range.start);
            cursor = s.byte_range.end;
        }
        assert_eq!(cursor, text.len());
    }
}
