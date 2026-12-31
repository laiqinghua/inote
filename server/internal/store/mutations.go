package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// MutationKind identifies the kind of note mutation.
type MutationKind int

const (
	// MutationCreate creates a note (base_revision must be 0).
	MutationCreate MutationKind = iota
	// MutationUpdate updates an existing live note (base_revision >= 1).
	MutationUpdate
	// MutationDelete turns a live note into a tombstone (base_revision >= 1).
	MutationDelete
)

// MutationStatus describes the outcome of ApplyMutation.
type MutationStatus string

const (
	// MutationApplied means the server state changed (or a note was created).
	MutationApplied MutationStatus = "applied"
	// MutationNoop means normalized content already matched; nothing changed.
	MutationNoop MutationStatus = "noop"
	// MutationConflict means base_revision or existence rules rejected the change.
	MutationConflict MutationStatus = "conflict"
	// MutationNotFound means update/delete targeted a note that does not exist.
	MutationNotFound MutationStatus = "not_found"
)

// Mutation is a single write against a note. Fields must contain raw or
// normalized content; ApplyMutation normalizes it before comparing or storing.
type Mutation struct {
	Kind         MutationKind
	ID           string
	BaseRevision int64
	Fields       Fields
}

// MutationResult is the outcome of ApplyMutation. Note is nil only for
// MutationNotFound; otherwise it is the resulting or current server state.
type MutationResult struct {
	Status MutationStatus
	Note   *Note
}

// ApplyMutation runs a single note mutation in its own write transaction.
func (s *Store) ApplyMutation(ctx context.Context, m Mutation) (MutationResult, error) {
	var res MutationResult
	err := s.WriteTx(ctx, func(tx *Tx) error {
		var err error
		res, err = tx.ApplyMutation(ctx, m)
		return err
	})
	if err != nil {
		return MutationResult{}, err
	}
	return res, nil
}

// ApplyMutation applies a note mutation within the transaction, maintaining
// revision, change-log, tombstone and no-op invariants.
func (t *Tx) ApplyMutation(ctx context.Context, m Mutation) (MutationResult, error) {
	id, err := NormalizeUUID(m.ID)
	if err != nil {
		return MutationResult{}, fmt.Errorf("apply mutation: %w", err)
	}

	var fields Fields
	switch m.Kind {
	case MutationCreate:
		if m.BaseRevision != 0 {
			return MutationResult{}, errors.New("apply mutation: create requires base_revision 0")
		}
		f, err := NormalizeFields(m.Fields.Title, m.Fields.Body, m.Fields.Folder, m.Fields.Tags)
		if err != nil {
			return MutationResult{}, err
		}
		fields = f
	case MutationUpdate:
		if m.BaseRevision < 1 {
			return MutationResult{}, errors.New("apply mutation: update requires base_revision >= 1")
		}
		f, err := NormalizeFields(m.Fields.Title, m.Fields.Body, m.Fields.Folder, m.Fields.Tags)
		if err != nil {
			return MutationResult{}, err
		}
		fields = f
	case MutationDelete:
		if m.BaseRevision < 1 {
			return MutationResult{}, errors.New("apply mutation: delete requires base_revision >= 1")
		}
		fields = EmptyFields()
	default:
		return MutationResult{}, fmt.Errorf("apply mutation: unknown mutation kind %d", m.Kind)
	}

	cur, exists, err := getNoteTx(ctx, t.tx, id)
	if err != nil {
		return MutationResult{}, err
	}

	switch m.Kind {
	case MutationCreate:
		if !exists {
			now := t.clock.Now()
			ts := FormatTime(now)
			n := Note{
				ID:        id,
				Title:     fields.Title,
				Body:      fields.Body,
				Folder:    fields.Folder,
				Tags:      fields.Tags,
				CreatedAt: ts,
				UpdatedAt: ts,
				Revision:  1,
				Deleted:   false,
			}
			if err := insertNoteTx(ctx, t.tx, n); err != nil {
				return MutationResult{}, err
			}
			if err := insertChangeTx(ctx, t.tx, n, ts); err != nil {
				return MutationResult{}, err
			}
			return MutationResult{Status: MutationApplied, Note: &n}, nil
		}
		if !cur.Deleted && notesEqual(cur, fields) {
			return MutationResult{Status: MutationNoop, Note: &cur}, nil
		}
		return MutationResult{Status: MutationConflict, Note: &cur}, nil

	case MutationUpdate:
		if !exists {
			return MutationResult{Status: MutationNotFound}, nil
		}
		if cur.Deleted {
			return MutationResult{Status: MutationConflict, Note: &cur}, nil
		}
		if notesEqual(cur, fields) {
			return MutationResult{Status: MutationNoop, Note: &cur}, nil
		}
		if m.BaseRevision != cur.Revision {
			return MutationResult{Status: MutationConflict, Note: &cur}, nil
		}
		now := t.clock.Now()
		ts := FormatTime(now)
		n := cur
		n.Title = fields.Title
		n.Body = fields.Body
		n.Folder = fields.Folder
		n.Tags = fields.Tags
		n.UpdatedAt = ts
		n.Revision = cur.Revision + 1
		n.Deleted = false
		if err := updateNoteTx(ctx, t.tx, n); err != nil {
			return MutationResult{}, err
		}
		if err := insertChangeTx(ctx, t.tx, n, ts); err != nil {
			return MutationResult{}, err
		}
		return MutationResult{Status: MutationApplied, Note: &n}, nil

	case MutationDelete:
		if !exists {
			return MutationResult{Status: MutationNotFound}, nil
		}
		if cur.Deleted {
			return MutationResult{Status: MutationNoop, Note: &cur}, nil
		}
		if m.BaseRevision != cur.Revision {
			return MutationResult{Status: MutationConflict, Note: &cur}, nil
		}
		now := t.clock.Now()
		ts := FormatTime(now)
		n := Note{
			ID:        id,
			Title:     "",
			Body:      "",
			Folder:    "",
			Tags:      []string{},
			CreatedAt: cur.CreatedAt,
			UpdatedAt: ts,
			Revision:  cur.Revision + 1,
			Deleted:   true,
		}
		if err := updateNoteTx(ctx, t.tx, n); err != nil {
			return MutationResult{}, err
		}
		if err := insertChangeTx(ctx, t.tx, n, ts); err != nil {
			return MutationResult{}, err
		}
		return MutationResult{Status: MutationApplied, Note: &n}, nil
	}

	return MutationResult{}, errors.New("apply mutation: unreachable")
}

const noteColumns = `id, title, body, folder, tags_json, created_at, updated_at, revision, deleted`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanNote(sc rowScanner) (Note, error) {
	var (
		n        Note
		tagsJSON string
		deleted  int
	)
	if err := sc.Scan(&n.ID, &n.Title, &n.Body, &n.Folder, &tagsJSON, &n.CreatedAt, &n.UpdatedAt, &n.Revision, &deleted); err != nil {
		return Note{}, err
	}
	tags, err := unmarshalTags(tagsJSON)
	if err != nil {
		return Note{}, err
	}
	n.Tags = tags
	n.Deleted = deleted != 0
	return n, nil
}

func unmarshalTags(tagsJSON string) ([]string, error) {
	if tagsJSON == "" {
		return []string{}, nil
	}
	var tags []string
	if err := json.Unmarshal([]byte(tagsJSON), &tags); err != nil {
		return nil, fmt.Errorf("decode tags_json: %w", err)
	}
	if tags == nil {
		tags = []string{}
	}
	return tags, nil
}

func marshalTags(tags []string) string {
	if tags == nil {
		tags = []string{}
	}
	b, err := json.Marshal(tags)
	if err != nil {
		// []string always marshals; keep the invariant even if that changes.
		return "[]"
	}
	return string(b)
}

func getNoteTx(ctx context.Context, tx *sql.Tx, id string) (Note, bool, error) {
	row := tx.QueryRowContext(ctx, `SELECT `+noteColumns+` FROM notes WHERE id = ?`, id)
	n, err := scanNote(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Note{}, false, nil
	}
	if err != nil {
		return Note{}, false, fmt.Errorf("query note: %w", err)
	}
	return n, true, nil
}

func insertNoteTx(ctx context.Context, tx *sql.Tx, n Note) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO notes (`+noteColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		n.ID, n.Title, n.Body, n.Folder, marshalTags(n.Tags), n.CreatedAt, n.UpdatedAt, n.Revision, boolToInt(n.Deleted),
	)
	if err != nil {
		return fmt.Errorf("insert note: %w", err)
	}
	return nil
}

func updateNoteTx(ctx context.Context, tx *sql.Tx, n Note) error {
	res, err := tx.ExecContext(ctx,
		`UPDATE notes SET title = ?, body = ?, folder = ?, tags_json = ?, created_at = ?, updated_at = ?, revision = ?, deleted = ? WHERE id = ?`,
		n.Title, n.Body, n.Folder, marshalTags(n.Tags), n.CreatedAt, n.UpdatedAt, n.Revision, boolToInt(n.Deleted), n.ID,
	)
	if err != nil {
		return fmt.Errorf("update note: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update note rows affected: %w", err)
	}
	if affected != 1 {
		return fmt.Errorf("update note: expected 1 row affected, got %d", affected)
	}
	return nil
}

func insertChangeTx(ctx context.Context, tx *sql.Tx, n Note, recordedAt string) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO changes (note_id, revision, title, body, folder, tags_json, created_at, updated_at, deleted, recorded_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		n.ID, n.Revision, n.Title, n.Body, n.Folder, marshalTags(n.Tags), n.CreatedAt, n.UpdatedAt, boolToInt(n.Deleted), recordedAt,
	)
	if err != nil {
		return fmt.Errorf("insert change: %w", err)
	}
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
