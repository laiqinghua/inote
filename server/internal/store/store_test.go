package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"inote/server/internal/clock"
)

var testT0 = time.Date(2026, 12, 30, 8, 0, 0, 123456789, time.UTC)

func openTestStore(t *testing.T, clk clock.Clock) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "inote.db")
	if clk == nil {
		clk = clock.System{}
	}
	s, err := Open(path, WithClock(clk))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func mustApply(t *testing.T, s *Store, m Mutation) MutationResult {
	t.Helper()
	res, err := s.ApplyMutation(context.Background(), m)
	if err != nil {
		t.Fatalf("ApplyMutation(%+v): %v", m, err)
	}
	return res
}

func mustCreateNote(t *testing.T, s *Store, id string, f Fields) Note {
	t.Helper()
	res := mustApply(t, s, Mutation{Kind: MutationCreate, ID: id, BaseRevision: 0, Fields: f})
	if res.Status != MutationApplied || res.Note == nil {
		t.Fatalf("create %s: status=%s note=%v", id, res.Status, res.Note)
	}
	return *res.Note
}

func noteID(n int) string {
	return fmt.Sprintf("00000000-0000-7000-8000-%012d", n)
}

func strPtr(s string) *string { return &s }

func migrationVersions(t *testing.T, s *Store) []int {
	t.Helper()
	rows, err := s.db.Query(`SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func tableNames(t *testing.T, s *Store) map[string]bool {
	t.Helper()
	rows, err := s.db.Query(`SELECT name FROM sqlite_master WHERE type IN ('table', 'view', 'trigger')`)
	if err != nil {
		t.Fatalf("query sqlite_master: %v", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		out[name] = true
	}
	return out
}

func TestOpenConfiguresPragmasAndSchema(t *testing.T) {
	s := openTestStore(t, clock.NewFake(testT0))

	pragmas := []struct {
		pragma string
		want   int64
	}{
		{"busy_timeout", 5000},
		{"foreign_keys", 1},
		{"synchronous", 1}, // NORMAL
	}
	for _, p := range pragmas {
		var got int64
		if err := s.db.QueryRow("PRAGMA " + p.pragma).Scan(&got); err != nil {
			t.Fatalf("PRAGMA %s: %v", p.pragma, err)
		}
		if got != p.want {
			t.Errorf("PRAGMA %s = %d, want %d", p.pragma, got, p.want)
		}
	}
	var mode string
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Errorf("journal_mode = %q, want wal", mode)
	}

	tables := tableNames(t, s)
	for _, name := range []string{"schema_migrations", "notes", "changes", "sync_ops", "settings", "backup_runs"} {
		if !tables[name] {
			t.Errorf("missing table %s", name)
		}
	}

	versions := migrationVersions(t, s)
	if !s.FTSEnabled() {
		t.Logf("FTS5 trigram not supported by this SQLite build; LIKE fallback active")
		if !reflect.DeepEqual(versions, []int{1}) {
			t.Errorf("migrations = %v, want [1]", versions)
		}
		if tables["notes_fts"] {
			t.Errorf("notes_fts should not exist without trigram support")
		}
		return
	}
	if !reflect.DeepEqual(versions, []int{1, 2}) {
		t.Errorf("migrations = %v, want [1 2]", versions)
	}
	for _, name := range []string{"notes_fts", "notes_fts_ai", "notes_fts_ad", "notes_fts_au"} {
		if !tables[name] {
			t.Errorf("missing FTS object %s", name)
		}
	}
	if got := SchemaVersion(); got != 2 {
		t.Errorf("SchemaVersion() = %d, want 2", got)
	}
}

func TestNormalizeFields(t *testing.T) {
	longFolder := strings.Repeat("a", FolderMaxChars)
	longTag := strings.Repeat("t", TagMaxChars)

	tests := []struct {
		name      string
		title     string
		body      string
		folder    string
		tags      []string
		want      Fields
		wantField string
	}{
		{
			name:   "basic normalization",
			title:  "  Hello  \n",
			body:   "  keep \n\n spaces  ",
			folder: " /work//proj/ ",
			tags:   []string{" #book ", "##rust", "book", "", "#", "Book", "a#b", "tag#"},
			want: Fields{
				Title:  "Hello",
				Body:   "  keep \n\n spaces  ",
				Folder: "work/proj",
				Tags:   []string{"book", "rust", "Book", "a#b", "tag#"},
			},
		},
		{
			name:   "empty inputs",
			title:  "   ",
			body:   "",
			folder: " / / ",
			tags:   nil,
			want:   Fields{Title: "", Body: "", Folder: " ", Tags: []string{}},
		},
		{
			name:   "folder slash collapse only",
			title:  "t",
			body:   "b",
			folder: "a///b/c/",
			tags:   []string{},
			want:   Fields{Title: "t", Body: "b", Folder: "a/b/c", Tags: []string{}},
		},
		{
			name:  "title at limit passes",
			title: strings.Repeat("中", TitleMaxChars),
			want:  Fields{Title: strings.Repeat("中", TitleMaxChars), Tags: []string{}},
		},
		{
			name:      "title over limit",
			title:     strings.Repeat("中", TitleMaxChars+1),
			wantField: "title",
		},
		{
			name: "body at limit passes",
			body: strings.Repeat("x", NoteBodyMaxBytes),
			want: Fields{Body: strings.Repeat("x", NoteBodyMaxBytes), Tags: []string{}},
		},
		{
			name:      "body over limit",
			body:      strings.Repeat("x", NoteBodyMaxBytes+1),
			wantField: "body",
		},
		{
			name:   "folder at limit passes",
			folder: longFolder,
			want:   Fields{Folder: longFolder, Tags: []string{}},
		},
		{
			name:      "folder over limit",
			folder:    longFolder + "a",
			wantField: "folder",
		},
		{
			name: "tags at limit passes",
			tags: makeTags(TagsMax, TagMaxChars),
			want: Fields{Tags: makeTags(TagsMax, TagMaxChars)},
		},
		{
			name:      "too many tags",
			tags:      makeTags(TagsMax+1, 3),
			wantField: "tags",
		},
		{
			name:      "tag over limit",
			tags:      []string{longTag + "x"},
			wantField: "tags",
		},
		{
			name: "tags duplicates do not count toward max",
			tags: append(makeTags(TagsMax, 3), "tag-0"),
			want: Fields{Tags: makeTags(TagsMax, 3)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeFields(tt.title, tt.body, tt.folder, tt.tags)
			if tt.wantField != "" {
				var fe *FieldError
				if !errors.As(err, &fe) {
					t.Fatalf("expected FieldError, got %v", err)
				}
				if fe.Field != tt.wantField {
					t.Errorf("FieldError.Field = %q, want %q", fe.Field, tt.wantField)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("NormalizeFields = %#v, want %#v", got, tt.want)
			}
			if got.Tags == nil {
				t.Errorf("Tags must be non-nil")
			}
		})
	}
}

func makeTags(n, width int) []string {
	out := make([]string, n)
	for i := range out {
		base := fmt.Sprintf("tag-%d", i)
		if len(base) < width {
			base += strings.Repeat("x", width-len(base))
		}
		out[i] = base
	}
	return out
}

func TestNormalizeUUID(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"0193A1B2-C3D4-7E5F-8A9B-0C1D2E3F4A5B", "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b", false},
		{"0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b", "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b", false},
		{"0193a1b2c3d47e5f8a9b0c1d2e3f4a5b", "", true},
		{"{0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b}", "", true},
		{"0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5", "", true},
		{"0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5bb", "", true},
		{"0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5g", "", true},
		{"", "", true},
	}
	for _, tt := range tests {
		got, err := NormalizeUUID(tt.in)
		if tt.wantErr {
			if err == nil {
				t.Errorf("NormalizeUUID(%q) expected error", tt.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("NormalizeUUID(%q): %v", tt.in, err)
			continue
		}
		if got != tt.want {
			t.Errorf("NormalizeUUID(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestMutationLifecycleAndChangeLog(t *testing.T) {
	clk := clock.NewFake(testT0)
	s := openTestStore(t, clk)
	ctx := context.Background()
	id := "0193A1B2-C3D4-7E5F-8A9B-0C1D2E3F4A5B" // uppercase input is normalized
	normID := strings.ToLower(id)

	// Create revision 1.
	res := mustApply(t, s, Mutation{
		Kind:         MutationCreate,
		ID:           id,
		BaseRevision: 0,
		Fields: Fields{
			Title:  "  读书笔记  ",
			Body:   "# 标题\n\n正文",
			Folder: " /reading//rust/ ",
			Tags:   []string{" #book ", "rust", "book", ""},
		},
	})
	if res.Status != MutationApplied || res.Note == nil {
		t.Fatalf("create: %+v", res)
	}
	n := *res.Note
	if n.ID != normID || n.Revision != 1 || n.Deleted {
		t.Errorf("created note identity: %+v", n)
	}
	if n.Title != "读书笔记" || n.Body != "# 标题\n\n正文" || n.Folder != "reading/rust" {
		t.Errorf("created note content: %+v", n)
	}
	if !reflect.DeepEqual(n.Tags, []string{"book", "rust"}) {
		t.Errorf("created tags = %v", n.Tags)
	}
	if n.CreatedAt != "2026-12-30T08:00:00.123Z" || n.UpdatedAt != "2026-12-30T08:00:00.123Z" {
		t.Errorf("created timestamps = %q / %q", n.CreatedAt, n.UpdatedAt)
	}

	// Update revision 1 -> 2.
	t1 := testT0.Add(2 * time.Second)
	clk.Set(t1)
	res = mustApply(t, s, Mutation{
		Kind:         MutationUpdate,
		ID:           normID,
		BaseRevision: 1,
		Fields:       Fields{Title: "读书笔记（更新）", Body: "new body", Folder: "reading", Tags: []string{"rust"}},
	})
	if res.Status != MutationApplied || res.Note.Revision != 2 {
		t.Fatalf("update: %+v", res)
	}
	if res.Note.CreatedAt != n.CreatedAt || res.Note.UpdatedAt != "2026-12-30T08:00:02.123Z" {
		t.Errorf("updated timestamps = %q / %q", res.Note.CreatedAt, res.Note.UpdatedAt)
	}

	// No-op equality: normalized-equal content with matching base -> no change.
	clk.Advance(time.Second)
	res = mustApply(t, s, Mutation{
		Kind:         MutationUpdate,
		ID:           normID,
		BaseRevision: 2,
		Fields:       Fields{Title: "  读书笔记（更新） ", Body: "new body", Folder: "/reading/", Tags: []string{"#rust"}},
	})
	if res.Status != MutationNoop || res.Note == nil || res.Note.Revision != 2 || res.Note.UpdatedAt != "2026-12-30T08:00:02.123Z" {
		t.Errorf("noop update: %+v note=%+v", res, res.Note)
	}

	// No-op equality applies even when base_revision mismatches.
	res = mustApply(t, s, Mutation{
		Kind:         MutationUpdate,
		ID:           normID,
		BaseRevision: 1,
		Fields:       Fields{Title: "读书笔记（更新）", Body: "new body", Folder: "reading", Tags: []string{"rust"}},
	})
	if res.Status != MutationNoop || res.Note.Revision != 2 {
		t.Errorf("noop with stale base: %+v", res)
	}

	// Different content with stale base -> conflict, state unchanged.
	clk.Advance(time.Second)
	res = mustApply(t, s, Mutation{
		Kind:         MutationUpdate,
		ID:           normID,
		BaseRevision: 1,
		Fields:       Fields{Title: "stale", Body: "stale"},
	})
	if res.Status != MutationConflict || res.Note == nil || res.Note.Revision != 2 || res.Note.Title != "读书笔记（更新）" {
		t.Errorf("stale update: %+v note=%+v", res, res.Note)
	}
	if res.Note.UpdatedAt != "2026-12-30T08:00:02.123Z" {
		t.Errorf("conflict changed updated_at: %q", res.Note.UpdatedAt)
	}

	// Update missing note -> not found.
	res = mustApply(t, s, Mutation{Kind: MutationUpdate, ID: noteID(999), BaseRevision: 1, Fields: Fields{Title: "x"}})
	if res.Status != MutationNotFound || res.Note != nil {
		t.Errorf("update missing: %+v", res)
	}

	// Delete revision 2 -> tombstone revision 3.
	clk.Advance(time.Second)
	res = mustApply(t, s, Mutation{Kind: MutationDelete, ID: normID, BaseRevision: 2})
	if res.Status != MutationApplied || res.Note == nil {
		t.Fatalf("delete: %+v", res)
	}
	tomb := *res.Note
	if !tomb.Deleted || tomb.Revision != 3 {
		t.Errorf("tombstone = %+v", tomb)
	}
	if tomb.Title != "" || tomb.Body != "" || tomb.Folder != "" || tomb.Tags == nil || len(tomb.Tags) != 0 {
		t.Errorf("tombstone content not cleared: %+v", tomb)
	}
	if tomb.CreatedAt != n.CreatedAt || tomb.UpdatedAt != "2026-12-30T08:00:05.123Z" {
		t.Errorf("tombstone timestamps = %q / %q", tomb.CreatedAt, tomb.UpdatedAt)
	}

	// Delete again (any base revision) -> no-op tombstone.
	res = mustApply(t, s, Mutation{Kind: MutationDelete, ID: normID, BaseRevision: 1})
	if res.Status != MutationNoop || res.Note == nil || !res.Note.Deleted || res.Note.Revision != 3 || res.Note.UpdatedAt != tomb.UpdatedAt {
		t.Errorf("delete tombstone again: %+v note=%+v", res, res.Note)
	}

	// Update tombstone -> conflict with tombstone (never no-op even if fields empty).
	res = mustApply(t, s, Mutation{Kind: MutationUpdate, ID: normID, BaseRevision: 3, Fields: Fields{}})
	if res.Status != MutationConflict || res.Note == nil || !res.Note.Deleted || res.Note.Revision != 3 {
		t.Errorf("update tombstone: %+v note=%+v", res, res.Note)
	}

	// Delete missing note -> not found.
	res = mustApply(t, s, Mutation{Kind: MutationDelete, ID: noteID(999), BaseRevision: 1})
	if res.Status != MutationNotFound || res.Note != nil {
		t.Errorf("delete missing: %+v", res)
	}

	// Change log must contain exactly 3 rows with revision snapshots 1, 2, 3.
	page, err := s.ListChanges(ctx, 0, 100)
	if err != nil {
		t.Fatalf("ListChanges: %v", err)
	}
	if len(page.Changes) != 3 {
		t.Fatalf("changes len = %d, want 3: %+v", len(page.Changes), page.Changes)
	}
	for i, rec := range page.Changes {
		wantRev := int64(i + 1)
		if rec.Seq != int64(i+1) {
			t.Errorf("change[%d].seq = %d, want %d", i, rec.Seq, i+1)
		}
		if rec.Note.Revision != wantRev {
			t.Errorf("change[%d].revision = %d, want %d", i, rec.Note.Revision, wantRev)
		}
		if rec.Note.ID != normID {
			t.Errorf("change[%d].id = %s", i, rec.Note.ID)
		}
	}
	if page.Changes[0].Note.Title != "读书笔记" || page.Changes[1].Note.Title != "读书笔记（更新）" {
		t.Errorf("change snapshots wrong: %+v / %+v", page.Changes[0].Note, page.Changes[1].Note)
	}
	if !page.Changes[2].Note.Deleted || page.Changes[2].Note.Title != "" {
		t.Errorf("change[2] not tombstone: %+v", page.Changes[2].Note)
	}
	if page.LatestSeq != 3 || page.HasMore {
		t.Errorf("latest=%d hasMore=%v", page.LatestSeq, page.HasMore)
	}

	// Store read API returns tombstone too.
	got, found, err := s.GetNote(ctx, normID)
	if err != nil || !found {
		t.Fatalf("GetNote: found=%v err=%v", found, err)
	}
	if !reflect.DeepEqual(got, tomb) {
		t.Errorf("GetNote = %+v, want %+v", got, tomb)
	}
}

func TestCreateExistingRules(t *testing.T) {
	clk := clock.NewFake(testT0)
	s := openTestStore(t, clk)
	ctx := context.Background()
	id := noteID(1)
	fields := Fields{Title: "note", Body: "body", Folder: "f", Tags: []string{"a"}}

	created := mustCreateNote(t, s, id, fields)

	// Re-create same ID with normalized-equal content -> no-op, applied current.
	res := mustApply(t, s, Mutation{
		Kind: MutationCreate, ID: id, BaseRevision: 0,
		Fields: Fields{Title: " note ", Body: "body", Folder: "/f/", Tags: []string{"#a", "a"}},
	})
	if res.Status != MutationNoop || res.Note == nil || res.Note.Revision != 1 || res.Note.UpdatedAt != created.UpdatedAt {
		t.Errorf("create equal: %+v", res)
	}

	// Re-create same ID with different content -> conflict current.
	res = mustApply(t, s, Mutation{
		Kind: MutationCreate, ID: id, BaseRevision: 0,
		Fields: Fields{Title: "different", Body: "body", Folder: "f", Tags: []string{"a"}},
	})
	if res.Status != MutationConflict || res.Note == nil || res.Note.Revision != 1 || res.Note.Title != "note" {
		t.Errorf("create different: %+v", res)
	}

	// Delete, then create same ID (even empty fields) -> conflict tombstone.
	mustApply(t, s, Mutation{Kind: MutationDelete, ID: id, BaseRevision: 1})
	res = mustApply(t, s, Mutation{Kind: MutationCreate, ID: id, BaseRevision: 0, Fields: Fields{}})
	if res.Status != MutationConflict || res.Note == nil || !res.Note.Deleted || res.Note.Revision != 2 {
		t.Errorf("create on tombstone: %+v", res)
	}

	// Invalid kind/base combinations are rejected.
	if _, err := s.ApplyMutation(ctx, Mutation{Kind: MutationCreate, ID: noteID(2), BaseRevision: 1, Fields: fields}); err == nil {
		t.Error("create with base 1 should fail")
	}
	if _, err := s.ApplyMutation(ctx, Mutation{Kind: MutationUpdate, ID: noteID(2), BaseRevision: 0, Fields: fields}); err == nil {
		t.Error("update with base 0 should fail")
	}
	if _, err := s.ApplyMutation(ctx, Mutation{Kind: MutationDelete, ID: noteID(2), BaseRevision: 0}); err == nil {
		t.Error("delete with base 0 should fail")
	}
	if _, err := s.ApplyMutation(ctx, Mutation{Kind: MutationCreate, ID: "not-a-uuid", BaseRevision: 0}); err == nil {
		t.Error("invalid id should fail")
	}

	// Change log must only contain the create and the delete.
	page, err := s.ListChanges(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Changes) != 2 {
		t.Errorf("changes = %d, want 2", len(page.Changes))
	}
}

func TestTimestampsAreUTCWithMilliseconds(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	clk := clock.NewFake(time.Date(2026, 12, 30, 16, 0, 0, 987654321, loc))
	s := openTestStore(t, clk)
	n := mustCreateNote(t, s, noteID(1), Fields{Title: "x"})
	if n.CreatedAt != "2026-12-30T08:00:00.987Z" {
		t.Errorf("CreatedAt = %q", n.CreatedAt)
	}
	if n.UpdatedAt != n.CreatedAt {
		t.Errorf("UpdatedAt = %q, want %q", n.UpdatedAt, n.CreatedAt)
	}
	// FormatTime rounds down to milliseconds, not rounds up.
	if got := FormatTime(testT0.Add(999 * time.Microsecond)); got != "2026-12-30T08:00:00.124Z" {
		t.Errorf("FormatTime = %q", got)
	}
}

func TestGetNoteMissing(t *testing.T) {
	s := openTestStore(t, clock.NewFake(testT0))
	if _, found, err := s.GetNote(context.Background(), noteID(42)); err != nil || found {
		t.Fatalf("GetNote missing: found=%v err=%v", found, err)
	}
}

func TestListNotesSearchAndFilters(t *testing.T) {
	clk := clock.NewFake(testT0)
	s := openTestStore(t, clk)
	ctx := context.Background()

	idA, idB, idC, idD := noteID(1), noteID(2), noteID(3), noteID(4)

	mustCreateNote(t, s, idA, Fields{
		Title:  "读书笔记",
		Body:   "今天学习了中文搜索测试 and Rust programming",
		Folder: "reading/rust",
		Tags:   []string{"book", "rust"},
	})
	clk.Advance(time.Second)
	mustCreateNote(t, s, idB, Fields{
		Title:  "第二篇",
		Body:   `100% literal_under "quoted" foo*bar (x) AND OR`,
		Folder: "work/项目A",
		Tags:   []string{"work", "#rust"},
	})
	clk.Advance(time.Second)
	mustCreateNote(t, s, idC, Fields{
		Title:  "未分类笔记",
		Body:   "plain english notes",
		Folder: "",
		Tags:   []string{},
	})
	clk.Advance(time.Second)
	mustApply(t, s, Mutation{
		Kind: MutationUpdate, ID: idA, BaseRevision: 1,
		Fields: Fields{
			Title:  "读书笔记",
			Body:   "今天学习了中文搜索测试 and Rust programming updated",
			Folder: "reading/rust",
			Tags:   []string{"book", "rust"},
		},
	})
	clk.Advance(time.Second)
	mustCreateNote(t, s, idD, Fields{
		Title:  "deleted search term",
		Body:   "uniquedeleted content",
		Folder: "deleted/folder",
		Tags:   []string{"gone"},
	})
	clk.Advance(time.Second)
	mustApply(t, s, Mutation{Kind: MutationDelete, ID: idD, BaseRevision: 1})

	ids := func(notes []Note) []string {
		out := make([]string, len(notes))
		for i, n := range notes {
			out[i] = n.ID
		}
		return out
	}

	tests := []struct {
		name      string
		params    ListParams
		wantIDs   []string
		wantTotal int
	}{
		{
			name:      "default ordering updated_at desc",
			params:    ListParams{Limit: 50},
			wantIDs:   []string{idA, idC, idB},
			wantTotal: 3,
		},
		{
			name:      "pagination keeps total",
			params:    ListParams{Limit: 2, Offset: 1},
			wantIDs:   []string{idC, idB},
			wantTotal: 3,
		},
		{
			name:      "pagination past end",
			params:    ListParams{Limit: 2, Offset: 10},
			wantIDs:   []string{},
			wantTotal: 3,
		},
		{
			name:      "folder exact",
			params:    ListParams{Folder: strPtr("reading/rust"), Limit: 50},
			wantIDs:   []string{idA},
			wantTotal: 1,
		},
		{
			name:      "folder normalized",
			params:    ListParams{Folder: strPtr("/work//项目A/"), Limit: 50},
			wantIDs:   []string{idB},
			wantTotal: 1,
		},
		{
			name:      "folder empty filters uncategorized",
			params:    ListParams{Folder: strPtr(""), Limit: 50},
			wantIDs:   []string{idC},
			wantTotal: 1,
		},
		{
			name:      "folder slash only is uncategorized",
			params:    ListParams{Folder: strPtr("///"), Limit: 50},
			wantIDs:   []string{idC},
			wantTotal: 1,
		},
		{
			name:      "tag normalized",
			params:    ListParams{Tag: strPtr("#book"), Limit: 50},
			wantIDs:   []string{idA},
			wantTotal: 1,
		},
		{
			name:      "tag shared",
			params:    ListParams{Tag: strPtr("rust"), Limit: 50},
			wantIDs:   []string{idA, idB},
			wantTotal: 2,
		},
		{
			name:      "tag case sensitive",
			params:    ListParams{Tag: strPtr("Book"), Limit: 50},
			wantIDs:   []string{},
			wantTotal: 0,
		},
		{
			name:      "chinese long query fts",
			params:    ListParams{Query: "中文搜索", Limit: 50},
			wantIDs:   []string{idA},
			wantTotal: 1,
		},
		{
			name:      "chinese title substring",
			params:    ListParams{Query: "笔记", Limit: 50},
			wantIDs:   []string{idA, idC},
			wantTotal: 2,
		},
		{
			name:      "chinese single char LIKE",
			params:    ListParams{Query: "中", Limit: 50},
			wantIDs:   []string{idA},
			wantTotal: 1,
		},
		{
			name:      "chinese two chars LIKE",
			params:    ListParams{Query: "中文", Limit: 50},
			wantIDs:   []string{idA},
			wantTotal: 1,
		},
		{
			name:      "english case insensitive",
			params:    ListParams{Query: "RUST", Limit: 50},
			wantIDs:   []string{idA},
			wantTotal: 1,
		},
		{
			name:      "english short query",
			params:    ListParams{Query: "no", Limit: 50},
			wantIDs:   []string{idC},
			wantTotal: 1,
		},
		{
			name:      "percent literal fts",
			params:    ListParams{Query: "100%", Limit: 50},
			wantIDs:   []string{idB},
			wantTotal: 1,
		},
		{
			name:      "percent short LIKE escaped",
			params:    ListParams{Query: "%", Limit: 50},
			wantIDs:   []string{idB},
			wantTotal: 1,
		},
		{
			name:      "underscore short LIKE escaped",
			params:    ListParams{Query: "_", Limit: 50},
			wantIDs:   []string{idB},
			wantTotal: 1,
		},
		{
			name:      "literal underscore word",
			params:    ListParams{Query: "literal_under", Limit: 50},
			wantIDs:   []string{idB},
			wantTotal: 1,
		},
		{
			name:      "quoted literal",
			params:    ListParams{Query: `"quoted"`, Limit: 50},
			wantIDs:   []string{idB},
			wantTotal: 1,
		},
		{
			name:      "asterisk literal",
			params:    ListParams{Query: "foo*bar", Limit: 50},
			wantIDs:   []string{idB},
			wantTotal: 1,
		},
		{
			name:      "parentheses literal",
			params:    ListParams{Query: "(x)", Limit: 50},
			wantIDs:   []string{idB},
			wantTotal: 1,
		},
		{
			name:      "fts operator keyword literal",
			params:    ListParams{Query: "AND", Limit: 50},
			wantIDs:   []string{idA, idB},
			wantTotal: 2,
		},
		{
			name:      "whitespace query means no search",
			params:    ListParams{Query: "   ", Limit: 50},
			wantIDs:   []string{idA, idC, idB},
			wantTotal: 3,
		},
		{
			name:      "query trims surrounding whitespace",
			params:    ListParams{Query: "  notes  ", Limit: 50},
			wantIDs:   []string{idC},
			wantTotal: 1,
		},
		{
			name:      "deleted notes excluded from search",
			params:    ListParams{Query: "uniquedeleted", Limit: 50},
			wantIDs:   []string{},
			wantTotal: 0,
		},
		{
			name:      "deleted title excluded",
			params:    ListParams{Query: "deleted search", Limit: 50},
			wantIDs:   []string{},
			wantTotal: 0,
		},
		{
			name:      "combined query tag and folder",
			params:    ListParams{Query: "Rust", Tag: strPtr("rust"), Folder: strPtr("reading/rust"), Limit: 50},
			wantIDs:   []string{idA},
			wantTotal: 1,
		},
		{
			name:      "combined query folder mismatch",
			params:    ListParams{Query: "Rust", Folder: strPtr(""), Limit: 50},
			wantIDs:   []string{},
			wantTotal: 0,
		},
		{
			name:      "tag empty filter matches nothing",
			params:    ListParams{Tag: strPtr(""), Limit: 50},
			wantIDs:   []string{},
			wantTotal: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			notes, total, err := s.ListNotes(ctx, tt.params)
			if err != nil {
				t.Fatalf("ListNotes: %v", err)
			}
			if total != tt.wantTotal {
				t.Errorf("total = %d, want %d", total, tt.wantTotal)
			}
			if got := ids(notes); !reflect.DeepEqual(got, tt.wantIDs) {
				t.Errorf("ids = %v, want %v", got, tt.wantIDs)
			}
			if notes == nil {
				t.Errorf("notes slice must be non-nil")
			}
		})
	}
}

func TestListNotesOrderingTieBreaksByIDAsc(t *testing.T) {
	s := openTestStore(t, clock.NewFake(testT0))
	ctx := context.Background()
	// Same clock timestamp for all notes: order must be id ASC.
	for _, id := range []string{noteID(30), noteID(10), noteID(20)} {
		mustCreateNote(t, s, id, Fields{Title: id})
	}
	notes, total, err := s.ListNotes(ctx, ListParams{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 {
		t.Fatalf("total = %d", total)
	}
	got := []string{notes[0].ID, notes[1].ID, notes[2].ID}
	want := []string{noteID(10), noteID(20), noteID(30)}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
}

func TestListNotesFTSQueryHandling(t *testing.T) {
	s := openTestStore(t, clock.NewFake(testT0))
	ctx := context.Background()
	mustCreateNote(t, s, noteID(1), Fields{Title: "normal", Body: "hello 中文内容 world"})

	// Tricky queries must never surface FTS syntax errors.
	queries := []string{`"""`, `"`, `a"b`, `*`, `(`, `)`, `AND OR NOT`, `NEAR(a b)`, `col:val`, `-x`, `^x`, `a+b`, `100%`, `\\`, "tab\tand", "line\nbreak"}
	for _, q := range queries {
		if _, _, err := s.ListNotes(ctx, ListParams{Query: q, Limit: 50}); err != nil {
			t.Errorf("ListNotes(q=%q): %v", q, err)
		}
	}
}

func TestFacets(t *testing.T) {
	s := openTestStore(t, clock.NewFake(testT0))
	ctx := context.Background()

	// Empty store returns empty non-nil slices.
	facets, err := s.Facets(ctx)
	if err != nil {
		t.Fatalf("Facets empty: %v", err)
	}
	if facets.Folders == nil || facets.Tags == nil || len(facets.Folders) != 0 || len(facets.Tags) != 0 {
		t.Errorf("empty facets = %#v", facets)
	}

	mustCreateNote(t, s, noteID(1), Fields{Folder: "reading/rust", Tags: []string{"book", "rust"}})
	mustCreateNote(t, s, noteID(2), Fields{Folder: "work/项目A", Tags: []string{"rust", "work"}})
	mustCreateNote(t, s, noteID(3), Fields{Folder: "reading/rust", Tags: []string{"book"}})
	mustCreateNote(t, s, noteID(4), Fields{Folder: "", Tags: []string{"work"}})
	mustCreateNote(t, s, noteID(5), Fields{Folder: "deleted/folder", Tags: []string{"gone"}})
	mustApply(t, s, Mutation{Kind: MutationDelete, ID: noteID(5), BaseRevision: 1})

	facets, err = s.Facets(ctx)
	if err != nil {
		t.Fatalf("Facets: %v", err)
	}
	wantFolders := []Facet{{Name: "reading/rust", Count: 2}, {Name: "work/项目A", Count: 1}}
	wantTags := []Facet{{Name: "book", Count: 2}, {Name: "rust", Count: 2}, {Name: "work", Count: 2}}
	if !reflect.DeepEqual(facets.Folders, wantFolders) {
		t.Errorf("folders = %#v, want %#v", facets.Folders, wantFolders)
	}
	if !reflect.DeepEqual(facets.Tags, wantTags) {
		t.Errorf("tags = %#v, want %#v", facets.Tags, wantTags)
	}
}

func TestSnapshotLiveAndListChangesPagination(t *testing.T) {
	clk := clock.NewFake(testT0)
	s := openTestStore(t, clk)
	ctx := context.Background()

	// Empty snapshot.
	snap, err := s.SnapshotLive(ctx)
	if err != nil {
		t.Fatalf("SnapshotLive empty: %v", err)
	}
	if snap.LatestSeq != 0 || snap.Notes == nil || len(snap.Notes) != 0 {
		t.Errorf("empty snapshot = %+v", snap)
	}

	mustCreateNote(t, s, noteID(1), Fields{Title: "one"})
	clk.Advance(time.Second)
	mustCreateNote(t, s, noteID(2), Fields{Title: "two"})
	clk.Advance(time.Second)
	mustApply(t, s, Mutation{Kind: MutationDelete, ID: noteID(1), BaseRevision: 1})
	clk.Advance(time.Second)
	mustApply(t, s, Mutation{Kind: MutationUpdate, ID: noteID(2), BaseRevision: 1, Fields: Fields{Title: "two v2"}})

	snap, err = s.SnapshotLive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.LatestSeq != 4 {
		t.Errorf("latest seq = %d, want 4", snap.LatestSeq)
	}
	if len(snap.Notes) != 1 || snap.Notes[0].ID != noteID(2) || snap.Notes[0].Title != "two v2" {
		t.Errorf("snapshot notes = %+v", snap.Notes)
	}

	// Paginate all four changes with limit 3.
	page1, err := s.ListChanges(ctx, 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(page1.Changes) != 3 || !page1.HasMore || page1.LatestSeq != 4 {
		t.Errorf("page1 = %+v", page1)
	}
	if page1.Changes[0].Seq != 1 || page1.Changes[1].Seq != 2 || page1.Changes[2].Seq != 3 {
		t.Errorf("page1 seqs = %d,%d,%d", page1.Changes[0].Seq, page1.Changes[1].Seq, page1.Changes[2].Seq)
	}
	if !page1.Changes[2].Note.Deleted {
		t.Errorf("change 3 should be tombstone")
	}
	page2, err := s.ListChanges(ctx, 3, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Changes) != 1 || page2.HasMore || page2.Changes[0].Seq != 4 {
		t.Errorf("page2 = %+v", page2)
	}
	if page2.Changes[0].Note.Title != "two v2" || page2.Changes[0].Note.Revision != 2 {
		t.Errorf("page2 note = %+v", page2.Changes[0].Note)
	}
	// Cursor at latest returns empty page, no more.
	page3, err := s.ListChanges(ctx, 4, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page3.Changes) != 0 || page3.HasMore || page3.LatestSeq != 4 {
		t.Errorf("page3 = %+v", page3)
	}
}

func TestSyncOpRecords(t *testing.T) {
	s := openTestStore(t, clock.NewFake(testT0))
	ctx := context.Background()

	err := s.WriteTx(ctx, func(tx *Tx) error {
		if _, found, err := tx.GetSyncOp(ctx, "op-1"); err != nil || found {
			return fmt.Errorf("missing sync op: found=%v err=%v", found, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = s.WriteTx(ctx, func(tx *Tx) error {
		return tx.PutSyncOp(ctx, "op-1", noteID(1), []byte(`{"status":"applied"}`))
	})
	if err != nil {
		t.Fatalf("PutSyncOp: %v", err)
	}
	err = s.WriteTx(ctx, func(tx *Tx) error {
		rec, found, err := tx.GetSyncOp(ctx, "op-1")
		if err != nil || !found {
			return fmt.Errorf("GetSyncOp: found=%v err=%v", found, err)
		}
		if rec.OpID != "op-1" || rec.NoteID != noteID(1) || string(rec.Response) != `{"status":"applied"}` {
			return fmt.Errorf("unexpected record: %+v", rec)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Duplicate insert must fail rather than overwrite the first result.
	err = s.WriteTx(ctx, func(tx *Tx) error {
		return tx.PutSyncOp(ctx, "op-1", noteID(1), []byte(`{"status":"conflict"}`))
	})
	if err == nil {
		t.Fatal("duplicate PutSyncOp should fail")
	}
	err = s.WriteTx(ctx, func(tx *Tx) error {
		rec, _, _ := tx.GetSyncOp(ctx, "op-1")
		if string(rec.Response) != `{"status":"applied"}` {
			return fmt.Errorf("stored response was overwritten: %s", rec.Response)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentWritesAreSerialized(t *testing.T) {
	s := openTestStore(t, clock.NewFake(testT0))
	ctx := context.Background()

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := s.ApplyMutation(ctx, Mutation{
				Kind: MutationCreate, ID: noteID(100 + i), BaseRevision: 0,
				Fields: Fields{Title: fmt.Sprintf("note %d", i)},
			})
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent create: %v", err)
	}

	latest, err := s.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if latest != workers {
		t.Errorf("latest seq = %d, want %d", latest, workers)
	}
	page, err := s.ListChanges(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Changes) != workers {
		t.Fatalf("changes = %d, want %d", len(page.Changes), workers)
	}
	seenSeq := map[int64]bool{}
	for _, rec := range page.Changes {
		if seenSeq[rec.Seq] {
			t.Errorf("duplicate seq %d", rec.Seq)
		}
		seenSeq[rec.Seq] = true
		if rec.Note.Revision != 1 {
			t.Errorf("note %s revision = %d, want 1", rec.Note.ID, rec.Note.Revision)
		}
	}

	// Concurrent updates racing on the same base revision: exactly one wins.
	base := mustCreateNote(t, s, noteID(1), Fields{Title: "race"})
	var wg2 sync.WaitGroup
	statuses := make(chan MutationStatus, workers)
	for i := 0; i < workers; i++ {
		wg2.Add(1)
		go func(i int) {
			defer wg2.Done()
			res, err := s.ApplyMutation(ctx, Mutation{
				Kind: MutationUpdate, ID: base.ID, BaseRevision: base.Revision,
				Fields: Fields{Title: fmt.Sprintf("winner %d", i)},
			})
			if err != nil {
				t.Errorf("concurrent update: %v", err)
				return
			}
			statuses <- res.Status
		}(i)
	}
	wg2.Wait()
	close(statuses)
	applied, conflict := 0, 0
	for st := range statuses {
		switch st {
		case MutationApplied:
			applied++
		case MutationConflict:
			conflict++
		default:
			t.Errorf("unexpected status %s", st)
		}
	}
	if applied != 1 || conflict != workers-1 {
		t.Errorf("applied=%d conflict=%d, want 1/%d", applied, conflict, workers-1)
	}
	got, _, err := s.GetNote(ctx, base.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != base.Revision+1 {
		t.Errorf("final revision = %d, want %d", got.Revision, base.Revision+1)
	}
}

func TestSearchFallbackWithoutTrigram(t *testing.T) {
	clk := clock.NewFake(testT0)
	path := filepath.Join(t.TempDir(), "inote.db")
	ctx := context.Background()

	originalProbe := probeTrigramSupport
	t.Cleanup(func() { probeTrigramSupport = originalProbe })
	probeTrigramSupport = func(context.Context, *sql.DB) bool { return false }

	s, err := Open(path, WithClock(clk))
	if err != nil {
		t.Fatalf("Open without FTS: %v", err)
	}
	if s.FTSEnabled() {
		t.Fatal("FTSEnabled = true with probe returning false")
	}
	if got := migrationVersions(t, s); !reflect.DeepEqual(got, []int{1}) {
		t.Errorf("migrations = %v, want [1]", got)
	}
	if tables := tableNames(t, s); tables["notes_fts"] {
		t.Errorf("notes_fts should not exist when trigram is unavailable")
	}

	mustCreateNote(t, s, noteID(1), Fields{Title: "读书笔记", Body: "今天学习了中文搜索测试 and Rust", Folder: "reading"})
	mustCreateNote(t, s, noteID(2), Fields{Title: "other", Body: "unrelated body"})

	// Search still works through LIKE for long and short queries.
	for _, tc := range []struct {
		q       string
		wantLen int
	}{
		{"中文搜索", 1},
		{"中文", 1},
		{"中", 1},
		{"rust", 1},
		{"100%", 0},
	} {
		items, total, err := s.ListNotes(ctx, ListParams{Query: tc.q, Limit: 50})
		if err != nil {
			t.Fatalf("ListNotes(%q): %v", tc.q, err)
		}
		if total != tc.wantLen || len(items) != tc.wantLen {
			t.Errorf("q=%q total=%d items=%d, want %d", tc.q, total, len(items), tc.wantLen)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen with trigram support: migration 2 is applied and backfills FTS.
	probeTrigramSupport = originalProbe
	s2, err := Open(path, WithClock(clk))
	if err != nil {
		t.Fatalf("reopen with FTS: %v", err)
	}
	defer s2.Close()
	if !s2.FTSEnabled() {
		t.Skip("SQLite build does not support trigram even after restoring probe")
	}
	if got := migrationVersions(t, s2); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Errorf("migrations after reopen = %v, want [1 2]", got)
	}
	items, total, err := s2.ListNotes(ctx, ListParams{Query: "中文搜索", Limit: 50})
	if err != nil {
		t.Fatalf("ListNotes after FTS backfill: %v", err)
	}
	if total != 1 || len(items) != 1 || items[0].ID != noteID(1) {
		t.Errorf("backfilled FTS search failed: total=%d items=%+v", total, items)
	}

	// Forcing the runtime flag off must also fall back to LIKE.
	s2.ftsEnabled = false
	items, total, err = s2.ListNotes(ctx, ListParams{Query: "中文搜索", Limit: 50})
	if err != nil || total != 1 || len(items) != 1 {
		t.Errorf("forced LIKE fallback failed: total=%d err=%v", total, err)
	}
}
