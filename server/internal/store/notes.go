package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ListParams filters and paginates live notes for GET /api/v1/notes.
type ListParams struct {
	Query  string
	Folder *string // nil = no folder filter; "" = uncategorized
	Tag    *string // nil = no tag filter
	Limit  int
	Offset int
}

// Facet is a folder or tag name with its live note count.
type Facet struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
}

// Facets holds folder and tag counts for live notes.
type Facets struct {
	Folders []Facet `json:"folders"`
	Tags    []Facet `json:"tags"`
}

// changeNoteColumns lists the snapshot columns in the changes table (note_id
// instead of id) in the order expected by scanChange.
const changeNoteColumns = `note_id, title, body, folder, tags_json, created_at, updated_at, revision, deleted`

// ChangeRecord is one row of the append-only change log with the full note
// snapshot for that revision.
type ChangeRecord struct {
	Seq  int64
	Note Note
}

// ChangesPage is a page of change-log rows plus snapshot metadata.
type ChangesPage struct {
	Changes   []ChangeRecord
	LatestSeq int64
	HasMore   bool
}

// Snapshot is a consistent view of all live notes and the latest change seq.
type Snapshot struct {
	Notes     []Note
	LatestSeq int64
}

func (s *Store) withReadTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin read transaction: %w", err)
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit read transaction: %w", err)
	}
	return nil
}

// GetNote returns a note by ID, including tombstones. The bool reports
// existence.
func (s *Store) GetNote(ctx context.Context, id string) (Note, bool, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+noteColumns+` FROM notes WHERE id = ?`, id)
	n, err := scanNote(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Note{}, false, nil
	}
	if err != nil {
		return Note{}, false, fmt.Errorf("get note: %w", err)
	}
	return n, true, nil
}

// SnapshotLive returns a consistent read snapshot of all live notes and the
// latest seq at snapshot time.
func (s *Store) SnapshotLive(ctx context.Context) (Snapshot, error) {
	var snap Snapshot
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM changes`).Scan(&snap.LatestSeq); err != nil {
			return fmt.Errorf("snapshot latest seq: %w", err)
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT `+noteColumns+` FROM notes WHERE deleted = 0 ORDER BY updated_at DESC, id ASC`)
		if err != nil {
			return fmt.Errorf("snapshot notes: %w", err)
		}
		defer rows.Close()
		notes, err := scanNotes(rows)
		if err != nil {
			return err
		}
		snap.Notes = notes
		return nil
	})
	if err != nil {
		return Snapshot{}, err
	}
	return snap, nil
}

// ListChanges returns up to limit change rows with seq > cursor in ascending
// order, together with the consistent latest_seq of the read snapshot. It
// fetches one extra row to determine has_more.
func (s *Store) ListChanges(ctx context.Context, cursor int64, limit int) (ChangesPage, error) {
	var page ChangesPage
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM changes`).Scan(&page.LatestSeq); err != nil {
			return fmt.Errorf("query latest seq: %w", err)
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT seq, `+changeNoteColumns+` FROM changes WHERE seq > ? ORDER BY seq ASC LIMIT ?`,
			cursor, limit+1)
		if err != nil {
			return fmt.Errorf("query changes: %w", err)
		}
		defer rows.Close()

		changes := make([]ChangeRecord, 0, limit)
		for rows.Next() {
			rec, err := scanChange(rows)
			if err != nil {
				return err
			}
			if len(changes) == limit {
				page.HasMore = true
				break
			}
			changes = append(changes, rec)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate changes: %w", err)
		}
		page.Changes = changes
		return nil
	})
	if err != nil {
		return ChangesPage{}, err
	}
	return page, nil
}

func scanChange(sc rowScanner) (ChangeRecord, error) {
	var (
		rec      ChangeRecord
		tagsJSON string
		deleted  int
	)
	if err := sc.Scan(&rec.Seq, &rec.Note.ID, &rec.Note.Title, &rec.Note.Body, &rec.Note.Folder, &tagsJSON,
		&rec.Note.CreatedAt, &rec.Note.UpdatedAt, &rec.Note.Revision, &deleted); err != nil {
		return ChangeRecord{}, fmt.Errorf("scan change: %w", err)
	}
	tags, err := unmarshalTags(tagsJSON)
	if err != nil {
		return ChangeRecord{}, err
	}
	rec.Note.Tags = tags
	rec.Note.Deleted = deleted != 0
	return rec, nil
}

func scanNotes(rows *sql.Rows) ([]Note, error) {
	notes := make([]Note, 0)
	for rows.Next() {
		n, err := scanNote(rows)
		if err != nil {
			return nil, fmt.Errorf("scan note: %w", err)
		}
		notes = append(notes, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate notes: %w", err)
	}
	return notes, nil
}

// ListNotes returns live notes matching the filters (sorted updated_at DESC,
// id ASC), the total match count ignoring pagination, and any error.
func (s *Store) ListNotes(ctx context.Context, params ListParams) ([]Note, int, error) {
	if params.Limit <= 0 {
		params.Limit = 50
	}
	if params.Offset < 0 {
		params.Offset = 0
	}

	query := strings.TrimSpace(params.Query)

	var (
		where []string
		args  []any
	)
	where = append(where, "n.deleted = 0")

	if query != "" {
		if s.ftsEnabled && utf8.RuneCountInString(query) >= 3 {
			where = append(where, "n.rowid IN (SELECT rowid FROM notes_fts WHERE notes_fts MATCH ?)")
			args = append(args, ftsPhraseQuery(query))
		} else {
			pattern := "%" + escapeLike(query) + "%"
			where = append(where, `(n.title LIKE ? ESCAPE '\' OR n.body LIKE ? ESCAPE '\')`)
			args = append(args, pattern, pattern)
		}
	}
	if params.Folder != nil {
		where = append(where, "n.folder = ?")
		args = append(args, NormalizeFolder(*params.Folder))
	}
	if params.Tag != nil {
		where = append(where, "EXISTS (SELECT 1 FROM json_each(n.tags_json) AS je WHERE je.value = ?)")
		args = append(args, NormalizeTag(*params.Tag))
	}
	whereSQL := strings.Join(where, " AND ")

	var (
		items []Note
		total int
	)
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM notes n WHERE `+whereSQL, args...).Scan(&total); err != nil {
			return fmt.Errorf("count notes: %w", err)
		}
		itemArgs := append(append([]any{}, args...), params.Limit, params.Offset)
		rows, err := tx.QueryContext(ctx,
			`SELECT `+prefixedNoteColumns("n")+` FROM notes n WHERE `+whereSQL+
				` ORDER BY n.updated_at DESC, n.id ASC LIMIT ? OFFSET ?`,
			itemArgs...)
		if err != nil {
			return fmt.Errorf("list notes: %w", err)
		}
		defer rows.Close()
		notes, err := scanNotes(rows)
		if err != nil {
			return err
		}
		items = notes
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func prefixedNoteColumns(alias string) string {
	cols := strings.Split(noteColumns, ", ")
	for i, c := range cols {
		cols[i] = alias + "." + c
	}
	return strings.Join(cols, ", ")
}

// ftsPhraseQuery wraps the user query in an FTS5 phrase so that all FTS
// syntax characters are treated literally. Embedded double quotes are escaped
// by doubling them.
func ftsPhraseQuery(q string) string {
	return `"` + strings.ReplaceAll(q, `"`, `""`) + `"`
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func escapeLike(s string) string {
	return likeEscaper.Replace(s)
}

// Facets computes folder and tag counts over live notes, sorted by name in
// byte order. Uncategorized notes are excluded from folder facets.
func (s *Store) Facets(ctx context.Context) (Facets, error) {
	res := Facets{Folders: []Facet{}, Tags: []Facet{}}
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		folderRows, err := tx.QueryContext(ctx,
			`SELECT folder, COUNT(*) FROM notes
			 WHERE deleted = 0 AND folder <> ''
			 GROUP BY folder
			 ORDER BY folder COLLATE BINARY ASC`)
		if err != nil {
			return fmt.Errorf("query folder facets: %w", err)
		}
		defer folderRows.Close()
		folders, err := scanFacets(folderRows)
		if err != nil {
			return err
		}

		tagRows, err := tx.QueryContext(ctx,
			`SELECT je.value, COUNT(*)
			 FROM notes n, json_each(n.tags_json) AS je
			 WHERE n.deleted = 0
			 GROUP BY je.value
			 ORDER BY je.value COLLATE BINARY ASC`)
		if err != nil {
			return fmt.Errorf("query tag facets: %w", err)
		}
		defer tagRows.Close()
		tags, err := scanFacets(tagRows)
		if err != nil {
			return err
		}

		res.Folders = folders
		res.Tags = tags
		return nil
	})
	if err != nil {
		return Facets{}, err
	}
	return res, nil
}

func scanFacets(rows *sql.Rows) ([]Facet, error) {
	facets := make([]Facet, 0)
	for rows.Next() {
		var f Facet
		if err := rows.Scan(&f.Name, &f.Count); err != nil {
			return nil, fmt.Errorf("scan facet: %w", err)
		}
		facets = append(facets, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate facets: %w", err)
	}
	return facets, nil
}

// SyncOpRecord is a cached push result.
type SyncOpRecord struct {
	OpID     string
	NoteID   string
	Response []byte
}

// GetSyncOp looks up a previously stored push op result inside a write tx.
func (t *Tx) GetSyncOp(ctx context.Context, opID string) (SyncOpRecord, bool, error) {
	var (
		rec      SyncOpRecord
		response string
	)
	err := t.tx.QueryRowContext(ctx,
		`SELECT op_id, note_id, response_json FROM sync_ops WHERE op_id = ?`, opID,
	).Scan(&rec.OpID, &rec.NoteID, &response)
	if errors.Is(err, sql.ErrNoRows) {
		return SyncOpRecord{}, false, nil
	}
	if err != nil {
		return SyncOpRecord{}, false, fmt.Errorf("get sync op: %w", err)
	}
	rec.Response = []byte(response)
	return rec, true, nil
}

// PutSyncOp stores the first result for an op_id inside a write tx.
func (t *Tx) PutSyncOp(ctx context.Context, opID, noteID string, response []byte) error {
	_, err := t.tx.ExecContext(ctx,
		`INSERT INTO sync_ops (op_id, note_id, response_json, created_at) VALUES (?, ?, ?, ?)`,
		opID, noteID, string(response), t.now(),
	)
	if err != nil {
		return fmt.Errorf("put sync op: %w", err)
	}
	return nil
}
