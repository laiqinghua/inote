//! Note data model, field limits and normalization rules.
//!
//! Normalization mirrors the server (`docs/api.md` §1.1, `server/internal/store/note.go`)
//! so that locally stored content is already in canonical form. This keeps
//! "normalized content equal" checks (no-op detection and conflict handling)
//! unambiguous.

use chrono::{DateTime, Local};
use serde::{Deserialize, Serialize};

/// Maximum title length in Unicode scalar values (characters).
pub const TITLE_MAX_CHARS: usize = 512;
/// Maximum body size in UTF-8 bytes (2 MiB).
pub const BODY_MAX_BYTES: usize = 2 * 1024 * 1024;
/// Maximum folder length in Unicode characters.
pub const FOLDER_MAX_CHARS: usize = 255;
/// Maximum number of tags per note.
pub const TAG_MAX_COUNT: usize = 32;
/// Maximum length of a single tag in Unicode characters.
pub const TAG_MAX_CHARS: usize = 64;

/// Protocol limits (`docs/api.md` §1.2).
pub const PULL_LIMIT_DEFAULT: u32 = 100;
pub const PULL_LIMIT_MAX: u32 = 500;
pub const PUSH_BATCH_MAX: usize = 100;
pub const PUSH_BODY_MAX_BYTES: usize = 16 * 1024 * 1024;

/// Display fallback for an empty title (never written into the note data).
pub const UNTITLED_TITLE: &str = "未命名笔记";

/// The server-shaped note (also used for tombstones). JSON is `snake_case`
/// and matches `docs/api.md` §4.1.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct Note {
    pub id: String,
    #[serde(default)]
    pub title: String,
    #[serde(default)]
    pub body: String,
    #[serde(default)]
    pub folder: String,
    #[serde(default)]
    pub tags: Vec<String>,
    #[serde(default)]
    pub created_at: String,
    #[serde(default)]
    pub updated_at: String,
    #[serde(default)]
    pub revision: i64,
    #[serde(default)]
    pub deleted: bool,
}

impl Note {
    /// A tombstone has `deleted = true` and empty content.
    pub fn is_tombstone(&self) -> bool {
        self.deleted
    }

    /// Normalized content of this note (lossy: never fails, used for equality).
    pub fn fields(&self) -> NoteFields {
        normalize_content(&self.title, &self.body, &self.folder, &self.tags)
    }

    /// Compare normalized content against another note's content.
    pub fn content_equals(&self, other: &Note) -> bool {
        !self.deleted && !other.deleted && self.fields() == other.fields()
    }
}

/// Local note: server fields plus `dirty` and `local_seq`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct LocalNote {
    pub id: String,
    pub title: String,
    pub body: String,
    pub folder: String,
    pub tags: Vec<String>,
    pub created_at: String,
    pub updated_at: String,
    pub revision: i64,
    pub deleted: bool,
    /// True when there are local changes not yet confirmed by the server.
    pub dirty: bool,
    /// Local edit counter; bumped on every local content edit or delete.
    pub local_seq: i64,
}

impl LocalNote {
    /// Build a clean local note from a server note.
    pub fn from_note(note: Note, dirty: bool, local_seq: i64) -> Self {
        LocalNote {
            id: note.id,
            title: note.title,
            body: note.body,
            folder: note.folder,
            tags: note.tags,
            created_at: note.created_at,
            updated_at: note.updated_at,
            revision: note.revision,
            deleted: note.deleted,
            dirty,
            local_seq,
        }
    }

    /// Strip the local-only fields.
    pub fn to_note(&self) -> Note {
        Note {
            id: self.id.clone(),
            title: self.title.clone(),
            body: self.body.clone(),
            folder: self.folder.clone(),
            tags: self.tags.clone(),
            created_at: self.created_at.clone(),
            updated_at: self.updated_at.clone(),
            revision: self.revision,
            deleted: self.deleted,
        }
    }

    /// A live (non-deleted) note.
    pub fn is_live(&self) -> bool {
        !self.deleted
    }

    /// Normalized content of this note (lossy).
    pub fn fields(&self) -> NoteFields {
        normalize_content(&self.title, &self.body, &self.folder, &self.tags)
    }
}

/// Raw note content input (not yet normalized or validated).
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct NoteInput {
    #[serde(default)]
    pub title: String,
    #[serde(default)]
    pub body: String,
    #[serde(default)]
    pub folder: String,
    #[serde(default)]
    pub tags: Vec<String>,
}

impl NoteInput {
    /// Start a note input from a title, with empty body/folder/tags.
    pub fn new(title: impl Into<String>) -> Self {
        NoteInput {
            title: title.into(),
            ..NoteInput::default()
        }
    }

    pub fn body(mut self, body: impl Into<String>) -> Self {
        self.body = body.into();
        self
    }

    pub fn folder(mut self, folder: impl Into<String>) -> Self {
        self.folder = folder.into();
        self
    }

    pub fn tags<I, S>(mut self, tags: I) -> Self
    where
        I: IntoIterator<Item = S>,
        S: Into<String>,
    {
        self.tags = tags.into_iter().map(Into::into).collect();
        self
    }

    /// Normalize and validate into canonical content.
    pub fn normalize(&self) -> crate::Result<NoteFields> {
        normalize_fields(&self.title, &self.body, &self.folder, &self.tags)
    }

    /// Build raw input from an existing local note's content.
    pub fn from_local(note: &LocalNote) -> Self {
        NoteInput {
            title: note.title.clone(),
            body: note.body.clone(),
            folder: note.folder.clone(),
            tags: note.tags.clone(),
        }
    }
}

/// Canonical note content (`title`, `body`, `folder`, `tags`).
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct NoteFields {
    pub title: String,
    pub body: String,
    pub folder: String,
    pub tags: Vec<String>,
}

/// Trim Unicode whitespace from a title.
pub fn normalize_title(s: &str) -> String {
    s.trim().to_string()
}

/// Folder normalization: trim surrounding whitespace, drop empty segments
/// around `/` and collapse consecutive slashes (`" /a//b/ "` → `"a/b"`).
pub fn normalize_folder(s: &str) -> String {
    let trimmed = s.trim();
    if trimmed.is_empty() {
        return String::new();
    }
    let parts: Vec<&str> = trimmed.split('/').filter(|p| !p.is_empty()).collect();
    parts.join("/")
}

/// Tag normalization: trim whitespace, strip leading `#`, trim again.
pub fn normalize_tag(s: &str) -> String {
    let trimmed = s.trim();
    let stripped = trimmed.trim_start_matches('#');
    stripped.trim().to_string()
}

/// Apply all content normalization rules without validating limits.
///
/// Tags are trimmed, stripped of leading `#`, empty tags dropped and
/// duplicates removed preserving first occurrence (case-sensitive).
pub fn normalize_content(title: &str, body: &str, folder: &str, tags: &[String]) -> NoteFields {
    let title = normalize_title(title);
    let folder = normalize_folder(folder);
    let mut seen: Vec<String> = Vec::with_capacity(tags.len());
    for raw in tags {
        let tag = normalize_tag(raw);
        if tag.is_empty() {
            continue;
        }
        if !seen.contains(&tag) {
            seen.push(tag);
        }
    }
    NoteFields {
        title,
        body: body.to_string(),
        folder,
        tags: seen,
    }
}

/// Validate canonical content against the field limits (`docs/api.md` §1.2).
pub fn validate_fields(fields: &NoteFields) -> crate::Result<()> {
    let title_chars = fields.title.chars().count();
    if title_chars > TITLE_MAX_CHARS {
        return Err(crate::Error::validation(
            "title",
            format!("title exceeds {TITLE_MAX_CHARS} characters ({title_chars})"),
        ));
    }
    if fields.body.len() > BODY_MAX_BYTES {
        return Err(crate::Error::validation(
            "body",
            format!(
                "body exceeds {BODY_MAX_BYTES} bytes ({})",
                fields.body.len()
            ),
        ));
    }
    let folder_chars = fields.folder.chars().count();
    if folder_chars > FOLDER_MAX_CHARS {
        return Err(crate::Error::validation(
            "folder",
            format!("folder exceeds {FOLDER_MAX_CHARS} characters ({folder_chars})"),
        ));
    }
    for tag in &fields.tags {
        let n = tag.chars().count();
        if n > TAG_MAX_CHARS {
            return Err(crate::Error::validation(
                "tags",
                format!("tag exceeds {TAG_MAX_CHARS} characters ({n})"),
            ));
        }
    }
    if fields.tags.len() > TAG_MAX_COUNT {
        return Err(crate::Error::validation(
            "tags",
            format!("tags exceeds {TAG_MAX_COUNT} items ({})", fields.tags.len()),
        ));
    }
    Ok(())
}

/// Normalize and validate note content. On success the returned content is
/// canonical and safe to persist or send.
pub fn normalize_fields(
    title: &str,
    body: &str,
    folder: &str,
    tags: &[String],
) -> crate::Result<NoteFields> {
    let fields = normalize_content(title, body, folder, tags);
    validate_fields(&fields)?;
    Ok(fields)
}

/// Truncate to at most `max_chars` Unicode scalar values (no ellipsis).
pub fn truncate_chars(s: &str, max_chars: usize) -> String {
    s.chars().take(max_chars).collect()
}

/// Suffix appended to conflict-copy titles:
/// `（冲突副本 YYYY-MM-DD HH:mm）` in local time.
pub fn conflict_copy_suffix(at: DateTime<Local>) -> String {
    format!("（冲突副本 {}）", at.format("%Y-%m-%d %H:%M"))
}

/// Title for a conflict copy created at local time `at` (`sync-protocol.md` §10):
/// `<original>（冲突副本 YYYY-MM-DD HH:mm）`, empty title becomes
/// `未命名笔记（冲突副本 ...）`, truncated to [`TITLE_MAX_CHARS`] characters.
pub fn conflict_copy_title(original_title: &str, at: DateTime<Local>) -> String {
    let suffix = conflict_copy_suffix(at);
    let base = normalize_title(original_title);
    let base = if base.is_empty() {
        UNTITLED_TITLE.to_string()
    } else {
        base
    };
    let suffix_chars = suffix.chars().count();
    let max_base = TITLE_MAX_CHARS.saturating_sub(suffix_chars);
    let base = truncate_chars(&base, max_base);
    format!("{base}{suffix}")
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::clock::Clock;
    use crate::clock::ManualClock;

    fn local_at(unix: i64) -> DateTime<Local> {
        ManualClock::from_unix_seconds(unix).expect("clock").now()
    }

    #[test]
    fn folder_normalization_matches_server() {
        assert_eq!(normalize_folder("  /a//b/ "), "a/b");
        assert_eq!(normalize_folder("///"), "");
        assert_eq!(normalize_folder("  "), "");
        assert_eq!(normalize_folder("工作/项目A"), "工作/项目A");
        assert_eq!(normalize_folder("/reading/rust/"), "reading/rust");
        assert_eq!(normalize_folder("a/b/c"), "a/b/c");
    }

    #[test]
    fn tag_normalization_matches_server() {
        assert_eq!(normalize_tag("  #rust  "), "rust");
        // Like the server: strip the contiguous leading '#' run, then trim.
        assert_eq!(normalize_tag("## #x"), "#x");
        assert_eq!(normalize_tag("###rust"), "rust");
        assert_eq!(normalize_tag("#  spaced"), "spaced");
        assert_eq!(normalize_tag(" # "), "");
        assert_eq!(normalize_tag("Rust"), "Rust");
    }

    #[test]
    fn content_normalization_trims_and_dedupes_tags() {
        let fields = normalize_content(
            "  Title  ",
            "  body kept as-is \n",
            " /a//b ",
            &[
                " #rust ".into(),
                "rust".into(),
                "Rust".into(),
                "#".into(),
                "  ".into(),
                "book".into(),
            ],
        );
        assert_eq!(fields.title, "Title");
        assert_eq!(fields.body, "  body kept as-is \n");
        assert_eq!(fields.folder, "a/b");
        // Case-sensitive dedupe, first occurrence order preserved.
        assert_eq!(fields.tags, vec!["rust", "Rust", "book"]);
    }

    #[test]
    fn limits_validation() {
        let ok = normalize_fields(&"a".repeat(TITLE_MAX_CHARS), "body", "", &[]).expect("ok");
        assert_eq!(ok.title.chars().count(), TITLE_MAX_CHARS);
        let too_long = normalize_fields(&"a".repeat(TITLE_MAX_CHARS + 1), "", "", &[]);
        let err = too_long.expect_err("title too long");
        assert!(err.is_blocking());
        assert!(err.to_string().contains("title"));

        let big_body = "x".repeat(BODY_MAX_BYTES + 1);
        assert!(normalize_fields("", &big_body, "", &[]).is_err());
        let max_body = "x".repeat(BODY_MAX_BYTES);
        assert!(normalize_fields("", &max_body, "", &[]).is_ok());

        assert!(normalize_fields("", "", &"f".repeat(FOLDER_MAX_CHARS), &[]).is_ok());
        assert!(normalize_fields("", "", &"f".repeat(FOLDER_MAX_CHARS + 1), &[]).is_err());

        assert!(normalize_fields("", "", "", &["t".repeat(TAG_MAX_CHARS)]).is_ok());
        let long_tag = normalize_fields("", "", "", &["t".repeat(TAG_MAX_CHARS + 1)]);
        assert!(long_tag.is_err());

        let too_many: Vec<String> = (0..=TAG_MAX_COUNT).map(|i| format!("tag{i}")).collect();
        assert!(normalize_fields("", "", "", &too_many).is_err());
        let max_many: Vec<String> = (0..TAG_MAX_COUNT).map(|i| format!("tag{i}")).collect();
        assert!(normalize_fields("", "", "", &max_many).is_ok());
        // Duplicates do not count towards the limit.
        let dup_many: Vec<String> = (0..100).map(|_| "same".to_string()).collect();
        assert!(normalize_fields("", "", "", &dup_many).is_ok());
    }

    #[test]
    fn conflict_copy_title_format() {
        let at = local_at(1_795_000_000);
        let stamp = at.format("%Y-%m-%d %H:%M").to_string();
        assert_eq!(
            conflict_copy_title("读书笔记", at),
            format!("读书笔记（冲突副本 {stamp}）")
        );
        assert_eq!(
            conflict_copy_title("", at),
            format!("未命名笔记（冲突副本 {stamp}）")
        );
        assert_eq!(
            conflict_copy_title("   ", at),
            format!("未命名笔记（冲突副本 {stamp}）")
        );
        // Existing whitespace is trimmed before appending the suffix.
        assert_eq!(
            conflict_copy_title("  note  ", at),
            format!("note（冲突副本 {stamp}）")
        );
    }

    #[test]
    fn conflict_copy_title_truncates_original_to_fit_512_chars() {
        let at = local_at(1_795_000_000);
        let long = "标".repeat(600);
        let title = conflict_copy_title(&long, at);
        assert_eq!(title.chars().count(), TITLE_MAX_CHARS);
        assert!(title.ends_with(&conflict_copy_suffix(at)));
        let suffix_len = conflict_copy_suffix(at).chars().count();
        assert_eq!(
            title
                .chars()
                .take(TITLE_MAX_CHARS - suffix_len)
                .collect::<String>(),
            "标".repeat(TITLE_MAX_CHARS - suffix_len)
        );
        // A title exactly at the boundary stays untouched in its original part.
        let exactly = "a".repeat(TITLE_MAX_CHARS - suffix_len);
        let title2 = conflict_copy_title(&exactly, at);
        assert_eq!(title2.chars().count(), TITLE_MAX_CHARS);
    }

    #[test]
    fn note_json_roundtrip_uses_snake_case_and_tolerates_missing_optionals() {
        let json = r#"{
            "id":"0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b",
            "title":"读书笔记","body":"正文","folder":"reading/rust",
            "tags":["book"],"created_at":"2026-12-30T08:00:00.000Z",
            "updated_at":"2026-12-30T08:10:00.000Z","revision":3,"deleted":false,
            "unknown_future_field": {"a": 1}
        }"#;
        let note: Note = serde_json::from_str(json).expect("note");
        assert_eq!(note.id, "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b");
        assert_eq!(note.folder, "reading/rust");
        assert_eq!(note.revision, 3);
        assert!(!note.deleted);
        let value = serde_json::to_value(&note).expect("json");
        assert!(value.get("created_at").is_some());
        assert_eq!(value["tags"][0], "book");

        // Minimal payload: optional/default fields stay empty instead of failing.
        let minimal: Note = serde_json::from_str(r#"{"id":"x","revision":1}"#).expect("minimal");
        assert_eq!(minimal.title, "");
        assert!(minimal.tags.is_empty());
        assert!(!minimal.deleted);
    }

    #[test]
    fn note_and_local_note_conversions() {
        let note = Note {
            id: "n1".into(),
            title: "T".into(),
            body: "B".into(),
            folder: "f".into(),
            tags: vec!["t".into()],
            created_at: "c".into(),
            updated_at: "u".into(),
            revision: 2,
            deleted: false,
        };
        let local = LocalNote::from_note(note.clone(), true, 7);
        assert!(local.dirty);
        assert_eq!(local.local_seq, 7);
        assert_eq!(local.to_note(), note);
        assert!(local.is_live());
        assert_eq!(
            NoteInput::from_local(&local)
                .normalize()
                .expect("norm")
                .tags,
            vec!["t"]
        );
    }
}
