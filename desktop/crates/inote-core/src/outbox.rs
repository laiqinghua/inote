//! Outbox types and pure helpers.
//!
//! Each note has at most one outbox row (pending push operation). The row
//! freezes the payload that will be sent: `snapshot_json` is not regenerated
//! from the live `notes` table at push time, so retries always send the same
//! `op_id` with the same content.

use serde::{Deserialize, Serialize};
use uuid::Uuid;

use crate::client::PushOp;
use crate::models::NoteFields;

/// Generate a fresh idempotency key for a push operation (UUID v4).
pub fn new_op_id() -> String {
    Uuid::new_v4().to_string()
}

/// Generate a fresh note ID (UUID v7, time-ordered, lowercase).
pub fn new_note_id() -> String {
    Uuid::now_v7().to_string()
}

/// Frozen payload of an outbox row. Serialized into `outbox.snapshot_json`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct OutboxSnapshot {
    pub deleted: bool,
    #[serde(default)]
    pub title: String,
    #[serde(default)]
    pub body: String,
    #[serde(default)]
    pub folder: String,
    #[serde(default)]
    pub tags: Vec<String>,
}

impl OutboxSnapshot {
    /// Snapshot of a live note's (normalized) content.
    pub fn live(fields: &NoteFields) -> Self {
        OutboxSnapshot {
            deleted: false,
            title: fields.title.clone(),
            body: fields.body.clone(),
            folder: fields.folder.clone(),
            tags: fields.tags.clone(),
        }
    }

    /// Snapshot of a delete operation; content fields are empty.
    pub fn tombstone() -> Self {
        OutboxSnapshot {
            deleted: true,
            title: String::new(),
            body: String::new(),
            folder: String::new(),
            tags: Vec::new(),
        }
    }

    /// Normalized content of a live snapshot (empty for delete snapshots).
    pub fn fields(&self) -> NoteFields {
        if self.deleted {
            return NoteFields::default();
        }
        NoteFields {
            title: self.title.trim().to_string(),
            body: self.body.clone(),
            folder: crate::models::normalize_folder(&self.folder),
            tags: self.tags.clone(),
        }
    }

    /// Render the wire request for this snapshot.
    pub fn to_push_op(&self, op_id: &str, note_id: &str, base_revision: i64) -> PushOp {
        PushOp {
            op_id: op_id.to_string(),
            note_id: note_id.to_string(),
            base_revision,
            deleted: self.deleted,
            title: self.title.clone(),
            body: self.body.clone(),
            folder: self.folder.clone(),
            tags: self.tags.clone(),
        }
    }
}

/// One pending push operation. Maps 1:1 to a row of the local `outbox` table.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct OutboxRow {
    pub op_id: String,
    pub note_id: String,
    pub base_revision: i64,
    pub snapshot: OutboxSnapshot,
    pub local_seq: i64,
    pub created_at: String,
}

impl OutboxRow {
    /// Wire representation sent to `POST /sync/push`.
    pub fn to_push_op(&self) -> PushOp {
        self.snapshot
            .to_push_op(&self.op_id, &self.note_id, self.base_revision)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn snapshot_serde_roundtrip_and_push_op() {
        let fields = NoteFields {
            title: "标题".into(),
            body: "正文\n".into(),
            folder: "a/b".into(),
            tags: vec!["x".into(), "y".into()],
        };
        let snap = OutboxSnapshot::live(&fields);
        let json = serde_json::to_string(&snap).expect("serialize");
        let back: OutboxSnapshot = serde_json::from_str(&json).expect("deserialize");
        assert_eq!(snap, back);
        assert_eq!(back.fields(), fields);

        let op = snap.to_push_op("op-1", "note-1", 3);
        assert_eq!(op.op_id, "op-1");
        assert_eq!(op.note_id, "note-1");
        assert_eq!(op.base_revision, 3);
        assert!(!op.deleted);
        assert_eq!(op.title, "标题");
        let op_json = serde_json::to_value(&op).expect("op json");
        assert_eq!(op_json["op_id"], "op-1");
        assert_eq!(op_json["base_revision"], 3);
        assert_eq!(op_json["deleted"], false);
        assert_eq!(op_json["tags"][1], "y");

        let del = OutboxSnapshot::tombstone();
        assert!(del.deleted);
        assert!(del.fields().title.is_empty());
        let del_op = del.to_push_op("op-2", "note-1", 4);
        assert!(del_op.deleted);
        assert_eq!(del_op.base_revision, 4);
    }

    #[test]
    fn generated_ids_are_valid_uuids() {
        let note_id = new_note_id();
        let op_id = new_op_id();
        assert_eq!(
            Uuid::parse_str(&note_id)
                .expect("note uuid")
                .get_version_num(),
            7
        );
        assert_eq!(
            Uuid::parse_str(&op_id).expect("op uuid").get_version_num(),
            4
        );
        assert_ne!(new_op_id(), op_id);
        assert_ne!(new_note_id(), note_id);
    }
}
