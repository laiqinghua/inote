package syncer_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"inote/server/internal/clock"
	"inote/server/internal/store"
	"inote/server/internal/syncer"
)

var syncerT0 = time.Date(2026, 12, 30, 8, 0, 0, 123456789, time.UTC)

func opUUID(n int) string {
	return fmt.Sprintf("0193a1b2-c3d4-7e5f-8a9b-1%011x", n)
}

func noteUUID(n int) string {
	return fmt.Sprintf("0193a1b2-c3d4-7e5f-8a9b-2%011x", n)
}

func newTestSyncer(t *testing.T, clk *clock.Fake) (*syncer.Syncer, *store.Store) {
	t.Helper()
	if clk == nil {
		clk = clock.NewFake(syncerT0)
	}
	path := filepath.Join(t.TempDir(), "inote.db")
	st, err := store.Open(path, store.WithClock(clk))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return syncer.New(st, clk), st
}

func contentOp(opID, noteID string, base int64, title, body, folder string, tags []string) map[string]any {
	return map[string]any{
		"op_id":         opID,
		"note_id":       noteID,
		"base_revision": base,
		"deleted":       false,
		"title":         title,
		"body":          body,
		"folder":        folder,
		"tags":          tags,
	}
}

func deleteOp(opID, noteID string, base int64) map[string]any {
	return map[string]any{
		"op_id":         opID,
		"note_id":       noteID,
		"base_revision": base,
		"deleted":       true,
	}
}

func marshalOps(t *testing.T, ops ...map[string]any) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"ops": ops})
	if err != nil {
		t.Fatalf("marshal ops: %v", err)
	}
	return data
}

func parseOps(t *testing.T, ops ...map[string]any) []syncer.PushOp {
	t.Helper()
	parsed, err := syncer.ParsePushRequest(marshalOps(t, ops...))
	if err != nil {
		t.Fatalf("ParsePushRequest: %v", err)
	}
	return parsed
}

func push(t *testing.T, sy *syncer.Syncer, ops ...map[string]any) *syncer.PushResponse {
	t.Helper()
	resp, err := sy.Push(context.Background(), parseOps(t, ops...))
	if err != nil {
		t.Fatalf("Push: %v", err)
	}
	return resp
}

func mustStoreCreate(t *testing.T, st *store.Store, id string, f store.Fields) store.Note {
	t.Helper()
	res, err := st.ApplyMutation(context.Background(), store.Mutation{
		Kind: store.MutationCreate, ID: id, BaseRevision: 0, Fields: f,
	})
	if err != nil || res.Status != store.MutationApplied || res.Note == nil {
		t.Fatalf("create %s: status=%s err=%v", id, res.Status, err)
	}
	return *res.Note
}

func TestBootstrapEmpty(t *testing.T) {
	clk := clock.NewFake(syncerT0)
	sy, _ := newTestSyncer(t, clk)

	resp, err := sy.Bootstrap(context.Background())
	if err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	if resp.Cursor != 0 {
		t.Errorf("cursor = %d, want 0", resp.Cursor)
	}
	if resp.Notes == nil || len(resp.Notes) != 0 {
		t.Errorf("notes = %#v, want empty non-nil", resp.Notes)
	}
	if resp.ServerTime != "2026-12-30T08:00:00.123Z" {
		t.Errorf("server_time = %q", resp.ServerTime)
	}
}

func TestBootstrapLiveNotesAndCursor(t *testing.T) {
	clk := clock.NewFake(syncerT0)
	sy, st := newTestSyncer(t, clk)
	ctx := context.Background()

	mustStoreCreate(t, st, noteUUID(1), store.Fields{Title: "one", Body: "b1", Folder: "f1", Tags: []string{"t1"}})
	clk.Advance(time.Second)
	mustStoreCreate(t, st, noteUUID(2), store.Fields{Title: "two"})
	clk.Advance(time.Second)
	mustStoreCreate(t, st, noteUUID(3), store.Fields{Title: "three"})
	clk.Advance(time.Second)
	if _, err := st.ApplyMutation(ctx, store.Mutation{Kind: store.MutationDelete, ID: noteUUID(2), BaseRevision: 1}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Second)
	if _, err := st.ApplyMutation(ctx, store.Mutation{
		Kind: store.MutationUpdate, ID: noteUUID(1), BaseRevision: 1,
		Fields: store.Fields{Title: "one v2", Body: "b1v2"},
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := sy.Bootstrap(ctx)
	if err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	if resp.Cursor != 5 {
		t.Errorf("cursor = %d, want 5 (latest_seq at snapshot)", resp.Cursor)
	}
	if len(resp.Notes) != 2 {
		t.Fatalf("notes len = %d, want 2 live notes: %+v", len(resp.Notes), resp.Notes)
	}
	// Ordered updated_at DESC: note1 updated last, then note3.
	if resp.Notes[0].ID != noteUUID(1) || resp.Notes[0].Title != "one v2" || resp.Notes[0].Revision != 2 {
		t.Errorf("notes[0] = %+v", resp.Notes[0])
	}
	if resp.Notes[1].ID != noteUUID(3) || resp.Notes[1].Revision != 1 {
		t.Errorf("notes[1] = %+v", resp.Notes[1])
	}
	for _, n := range resp.Notes {
		if n.Deleted {
			t.Errorf("bootstrap must not include tombstones: %+v", n)
		}
	}
	if resp.ServerTime != "2026-12-30T08:00:04.123Z" {
		t.Errorf("server_time = %q", resp.ServerTime)
	}
}

func TestPullEmptyAndPagination(t *testing.T) {
	clk := clock.NewFake(syncerT0)
	sy, st := newTestSyncer(t, clk)
	ctx := context.Background()

	// Empty server.
	resp, err := sy.Pull(ctx, 0, 100)
	if err != nil {
		t.Fatalf("Pull empty: %v", err)
	}
	if resp.Changes == nil || len(resp.Changes) != 0 || resp.NextCursor != 0 || resp.HasMore || resp.LatestSeq != 0 {
		t.Errorf("empty pull = %+v", resp)
	}
	if resp.ServerTime != "2026-12-30T08:00:00.123Z" {
		t.Errorf("server_time = %q", resp.ServerTime)
	}

	// Cursor ahead on empty server.
	var curErr *syncer.CursorInvalidError
	if _, err := sy.Pull(ctx, 1, 100); !errors.As(err, &curErr) || curErr.LatestSeq != 0 {
		t.Fatalf("pull cursor ahead on empty: err=%v", err)
	}

	for i := 1; i <= 5; i++ {
		clk.Advance(time.Second)
		mustStoreCreate(t, st, noteUUID(i), store.Fields{Title: fmt.Sprintf("note %d", i)})
	}

	tests := []struct {
		name       string
		cursor     int64
		limit      int
		wantSeqs   []int64
		wantNext   int64
		wantMore   bool
		wantLatest int64
	}{
		{"first page", 0, 2, []int64{1, 2}, 2, true, 5},
		{"second page", 2, 2, []int64{3, 4}, 4, true, 5},
		{"last page", 4, 2, []int64{5}, 5, false, 5},
		{"cursor at latest", 5, 100, []int64{}, 5, false, 5},
		{"partial cursor", 3, 100, []int64{4, 5}, 5, false, 5},
		{"limit exactly matches remaining", 2, 3, []int64{3, 4, 5}, 5, false, 5},
		{"limit max allowed", 0, 500, []int64{1, 2, 3, 4, 5}, 5, false, 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := sy.Pull(ctx, tt.cursor, tt.limit)
			if err != nil {
				t.Fatalf("Pull: %v", err)
			}
			seqs := make([]int64, len(resp.Changes))
			for i, c := range resp.Changes {
				seqs[i] = c.Seq
			}
			if !reflect.DeepEqual(seqs, tt.wantSeqs) {
				t.Errorf("seqs = %v, want %v", seqs, tt.wantSeqs)
			}
			if resp.NextCursor != tt.wantNext {
				t.Errorf("next_cursor = %d, want %d", resp.NextCursor, tt.wantNext)
			}
			if resp.HasMore != tt.wantMore {
				t.Errorf("has_more = %v, want %v", resp.HasMore, tt.wantMore)
			}
			if resp.LatestSeq != tt.wantLatest {
				t.Errorf("latest_seq = %d, want %d", resp.LatestSeq, tt.wantLatest)
			}
		})
	}

	// Cursor ahead of latest_seq.
	var curInvalid *syncer.CursorInvalidError
	if _, err := sy.Pull(ctx, 6, 100); !errors.As(err, &curInvalid) {
		t.Fatalf("expected CursorInvalidError, got %v", err)
	}
	if curInvalid.LatestSeq != 5 {
		t.Errorf("CursorInvalidError.LatestSeq = %d, want 5", curInvalid.LatestSeq)
	}

	// Argument validation.
	var verr *syncer.ValidationError
	if _, err := sy.Pull(ctx, -1, 10); !errors.As(err, &verr) || verr.Field != "cursor" {
		t.Errorf("negative cursor err = %v", err)
	}
	if _, err := sy.Pull(ctx, 0, 0); !errors.As(err, &verr) || verr.Field != "limit" {
		t.Errorf("limit 0 err = %v", err)
	}
	if _, err := sy.Pull(ctx, 0, 501); !errors.As(err, &verr) || verr.Field != "limit" {
		t.Errorf("limit 501 err = %v", err)
	}
}

func TestPullIncludesTombstonesAndUpdates(t *testing.T) {
	clk := clock.NewFake(syncerT0)
	sy, st := newTestSyncer(t, clk)
	ctx := context.Background()

	mustStoreCreate(t, st, noteUUID(1), store.Fields{Title: "one", Body: "b"})
	mustStoreCreate(t, st, noteUUID(2), store.Fields{Title: "two"})
	if _, err := st.ApplyMutation(ctx, store.Mutation{
		Kind: store.MutationUpdate, ID: noteUUID(1), BaseRevision: 1,
		Fields: store.Fields{Title: "one v2", Body: "b2"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyMutation(ctx, store.Mutation{Kind: store.MutationDelete, ID: noteUUID(2), BaseRevision: 1}); err != nil {
		t.Fatal(err)
	}

	resp, err := sy.Pull(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Changes) != 4 {
		t.Fatalf("changes = %d, want 4", len(resp.Changes))
	}
	if resp.Changes[2].Note.Title != "one v2" || resp.Changes[2].Note.Revision != 2 {
		t.Errorf("update snapshot = %+v", resp.Changes[2].Note)
	}
	tomb := resp.Changes[3].Note
	if !tomb.Deleted || tomb.ID != noteUUID(2) || tomb.Title != "" || tomb.Body != "" || tomb.Folder != "" || tomb.Tags == nil || len(tomb.Tags) != 0 {
		t.Errorf("tombstone snapshot = %+v", tomb)
	}
	if tomb.Revision != 2 {
		t.Errorf("tombstone revision = %d, want 2", tomb.Revision)
	}
}

func TestPushCreateUpdateDeleteLifecycle(t *testing.T) {
	clk := clock.NewFake(syncerT0)
	sy, st := newTestSyncer(t, clk)
	ctx := context.Background()

	op1 := opUUID(1)
	n1 := noteUUID(1)

	// Create with messy fields and uppercase IDs.
	resp := push(t, sy, contentOp(strings.ToUpper(op1), strings.ToUpper(n1), 0, "  标题  ", "body text", " /a//b/ ", []string{" #x ", "y", "x"}))
	if len(resp.Results) != 1 {
		t.Fatalf("results len = %d", len(resp.Results))
	}
	r := resp.Results[0]
	if r.OpID != op1 || r.NoteID != n1 || r.Status != syncer.StatusApplied || r.Note == nil {
		t.Fatalf("create result = %+v", r)
	}
	if r.Note.ID != n1 || r.Note.Title != "标题" || r.Note.Body != "body text" || r.Note.Folder != "a/b" {
		t.Errorf("created note = %+v", r.Note)
	}
	if !reflect.DeepEqual(r.Note.Tags, []string{"x", "y"}) {
		t.Errorf("created tags = %v", r.Note.Tags)
	}
	if r.Note.Revision != 1 || r.Note.Deleted {
		t.Errorf("created revision/deleted = %d/%v", r.Note.Revision, r.Note.Deleted)
	}
	if r.Note.CreatedAt != "2026-12-30T08:00:00.123Z" || r.Note.UpdatedAt != "2026-12-30T08:00:00.123Z" {
		t.Errorf("created timestamps = %q %q", r.Note.CreatedAt, r.Note.UpdatedAt)
	}
	if resp.LatestSeq != 1 || resp.ServerTime != "2026-12-30T08:00:00.123Z" {
		t.Errorf("create resp latest_seq=%d server_time=%q", resp.LatestSeq, resp.ServerTime)
	}

	// Update base 1 -> revision 2.
	clk.Advance(time.Second)
	resp = push(t, sy, contentOp(opUUID(2), n1, 1, "标题2", "body2", "c", []string{"z"}))
	r = resp.Results[0]
	if r.Status != syncer.StatusApplied || r.Note == nil || r.Note.Revision != 2 || r.Note.Title != "标题2" {
		t.Fatalf("update result = %+v note=%+v", r, r.Note)
	}
	if r.Note.UpdatedAt != "2026-12-30T08:00:01.123Z" || resp.LatestSeq != 2 {
		t.Errorf("update timestamps/latest: %q / %d", r.Note.UpdatedAt, resp.LatestSeq)
	}

	// Normalized-equal update, matching base -> applied no-op current.
	clk.Advance(time.Second)
	resp = push(t, sy, contentOp(opUUID(3), n1, 2, " 标题2 ", "body2", "/c/", []string{"#z", "z"}))
	r = resp.Results[0]
	if r.Status != syncer.StatusApplied || r.Note == nil || r.Note.Revision != 2 || r.Note.UpdatedAt != "2026-12-30T08:00:01.123Z" {
		t.Errorf("noop update = %+v note=%+v", r, r.Note)
	}
	if resp.LatestSeq != 2 {
		t.Errorf("noop changed latest_seq: %d", resp.LatestSeq)
	}

	// Normalized-equal update with stale base -> applied no-op current.
	resp = push(t, sy, contentOp(opUUID(4), n1, 1, "标题2", "body2", "c", []string{"z"}))
	if resp.Results[0].Status != syncer.StatusApplied || resp.Results[0].Note.Revision != 2 || resp.LatestSeq != 2 {
		t.Errorf("noop with stale base = %+v", resp.Results[0])
	}

	// Different content, stale base -> conflict with current state.
	resp = push(t, sy, contentOp(opUUID(5), n1, 1, "stale", "stale", "", []string{}))
	r = resp.Results[0]
	if r.Status != syncer.StatusConflict || r.Note == nil || r.Note.Revision != 2 || r.Note.Title != "标题2" {
		t.Errorf("stale update = %+v note=%+v", r, r.Note)
	}
	if resp.LatestSeq != 2 {
		t.Errorf("conflict changed latest_seq: %d", resp.LatestSeq)
	}

	// Update missing note -> conflict with null note.
	resp = push(t, sy, contentOp(opUUID(6), noteUUID(99), 1, "x", "", "", []string{}))
	r = resp.Results[0]
	if r.Status != syncer.StatusConflict || r.Note != nil {
		t.Errorf("update missing = %+v", r)
	}

	// Delete with matching base -> applied tombstone rev 3.
	clk.Advance(time.Second)
	resp = push(t, sy, deleteOp(opUUID(7), n1, 2))
	r = resp.Results[0]
	if r.Status != syncer.StatusApplied || r.Note == nil || !r.Note.Deleted || r.Note.Revision != 3 {
		t.Fatalf("delete result = %+v note=%+v", r, r.Note)
	}
	if r.Note.Title != "" || r.Note.Body != "" || r.Note.Folder != "" || r.Note.Tags == nil || len(r.Note.Tags) != 0 {
		t.Errorf("tombstone not cleared: %+v", r.Note)
	}
	if r.Note.CreatedAt != "2026-12-30T08:00:00.123Z" || r.Note.UpdatedAt != "2026-12-30T08:00:03.123Z" {
		t.Errorf("tombstone timestamps = %q / %q", r.Note.CreatedAt, r.Note.UpdatedAt)
	}
	if resp.LatestSeq != 3 {
		t.Errorf("delete latest_seq = %d, want 3", resp.LatestSeq)
	}

	// Delete already-deleted with mismatched base (and with deleted fields) -> applied tombstone no-op.
	for _, base := range []int64{1, 2, 3, 99} {
		resp = push(t, sy, deleteOp(opUUID(100+int(base)), n1, base))
		r = resp.Results[0]
		if r.Status != syncer.StatusApplied || r.Note == nil || !r.Note.Deleted || r.Note.Revision != 3 {
			t.Errorf("delete tombstone base=%d: %+v", base, r)
		}
	}
	if resp.LatestSeq != 3 {
		t.Errorf("repeat delete changed latest_seq: %d", resp.LatestSeq)
	}

	// Delete missing note -> conflict null.
	resp = push(t, sy, deleteOp(opUUID(8), noteUUID(98), 1))
	if r = resp.Results[0]; r.Status != syncer.StatusConflict || r.Note != nil {
		t.Errorf("delete missing = %+v", r)
	}

	// Update a tombstone -> conflict with tombstone.
	resp = push(t, sy, contentOp(opUUID(9), n1, 3, "revive", "x", "", []string{}))
	r = resp.Results[0]
	if r.Status != syncer.StatusConflict || r.Note == nil || !r.Note.Deleted || r.Note.Revision != 3 {
		t.Errorf("update tombstone = %+v", r)
	}

	// Delete a live note with wrong base -> conflict with live current.
	mustStoreCreate(t, st, noteUUID(2), store.Fields{Title: "live"})
	resp = push(t, sy, deleteOp(opUUID(10), noteUUID(2), 2))
	r = resp.Results[0]
	if r.Status != syncer.StatusConflict || r.Note == nil || r.Note.Deleted || r.Note.Revision != 1 {
		t.Errorf("delete wrong base = %+v", r)
	}

	// Change log invariants: every applied mutation produced exactly one change.
	page, err := st.ListChanges(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	// note1: create, update, delete = 3; note2: create = 1 => 4
	if len(page.Changes) != 4 || page.LatestSeq != 4 {
		t.Errorf("changes len=%d latest=%d, want 4/4", len(page.Changes), page.LatestSeq)
	}
	got, found, err := st.GetNote(ctx, n1)
	if err != nil || !found || !got.Deleted || got.Revision != 3 {
		t.Errorf("stored note1 = %+v found=%v err=%v", got, found, err)
	}
}

func TestPushCreateExistingRules(t *testing.T) {
	clk := clock.NewFake(syncerT0)
	sy, st := newTestSyncer(t, clk)
	ctx := context.Background()
	n1 := noteUUID(1)
	fields := store.Fields{Title: "note", Body: "body", Folder: "f", Tags: []string{"a"}}

	// Create base 0 on missing -> applied rev 1.
	resp := push(t, sy, contentOp(opUUID(1), n1, 0, " note ", "body", "/f/", []string{"#a", "a"}))
	if r := resp.Results[0]; r.Status != syncer.StatusApplied || r.Note == nil || r.Note.Revision != 1 {
		t.Fatalf("create = %+v", r)
	}

	// Create base 0 on existing live with identical normalized content -> applied current.
	resp = push(t, sy, contentOp(opUUID(2), n1, 0, "note", "body", "f", []string{"a"}))
	if r := resp.Results[0]; r.Status != syncer.StatusApplied || r.Note == nil || r.Note.Revision != 1 || resp.LatestSeq != 1 {
		t.Errorf("create equal = %+v latest=%d", r, resp.LatestSeq)
	}

	// Create base 0 on existing live with different content -> conflict current.
	resp = push(t, sy, contentOp(opUUID(3), n1, 0, "different", "body", "f", []string{"a"}))
	if r := resp.Results[0]; r.Status != syncer.StatusConflict || r.Note == nil || r.Note.Revision != 1 || r.Note.Title != "note" {
		t.Errorf("create different = %+v", r)
	}

	// Delete the note, then create base 0 (even with empty content) -> conflict tombstone.
	if _, err := st.ApplyMutation(ctx, store.Mutation{Kind: store.MutationDelete, ID: n1, BaseRevision: 1, Fields: fields}); err != nil {
		t.Fatal(err)
	}
	resp = push(t, sy, contentOp(opUUID(4), n1, 0, "", "", "", []string{}))
	if r := resp.Results[0]; r.Status != syncer.StatusConflict || r.Note == nil || !r.Note.Deleted || r.Note.Revision != 2 {
		t.Errorf("create on tombstone = %+v", r)
	}

	page, err := st.ListChanges(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Changes) != 2 {
		t.Errorf("changes = %d, want 2 (create + delete)", len(page.Changes))
	}
}

func TestPushIdempotentReplay(t *testing.T) {
	clk := clock.NewFake(syncerT0)
	sy, st := newTestSyncer(t, clk)
	ctx := context.Background()
	n1 := noteUUID(1)
	opA, opB, opC := opUUID(1), opUUID(2), opUUID(3)

	first := push(t, sy, contentOp(opA, n1, 0, "v1", "b1", "", []string{}))
	if first.Results[0].Status != syncer.StatusApplied || first.Results[0].Note.Revision != 1 {
		t.Fatalf("first push = %+v", first)
	}
	clk.Advance(time.Second)
	second := push(t, sy, contentOp(opB, n1, 1, "v2", "b2", "", []string{}))
	if second.Results[0].Note.Revision != 2 || second.LatestSeq != 2 {
		t.Fatalf("second push = %+v", second)
	}
	clk.Advance(time.Second)
	third := push(t, sy, deleteOp(opC, n1, 2))
	if third.Results[0].Note == nil || !third.Results[0].Note.Deleted || third.Results[0].Note.Revision != 3 || third.LatestSeq != 3 {
		t.Fatalf("third push = %+v", third)
	}

	// Replaying opA returns its stored original result (revision 1 snapshot),
	// even though the current note is now a revision-3 tombstone.
	replay := push(t, sy, contentOp(opA, n1, 0, "different payload ignored", "x", "", []string{}))
	r := replay.Results[0]
	if r.OpID != opA || r.NoteID != n1 || r.Status != syncer.StatusApplied || r.Note == nil {
		t.Fatalf("replay opA = %+v", r)
	}
	if r.Note.Revision != 1 || r.Note.Title != "v1" || r.Note.Deleted {
		t.Errorf("replay opA note = %+v, want stored rev1 snapshot", r.Note)
	}
	if replay.LatestSeq != 3 {
		t.Errorf("replay latest_seq = %d, want 3", replay.LatestSeq)
	}

	// Replaying opB returns stored revision-2 result.
	replayB := push(t, sy, contentOp(opB, n1, 1, "v2", "b2", "", []string{}))
	if rb := replayB.Results[0]; rb.Note == nil || rb.Note.Revision != 2 || rb.Note.Title != "v2" || rb.Status != syncer.StatusApplied {
		t.Errorf("replay opB = %+v", rb)
	}

	// Replaying opC returns stored tombstone.
	replayC := push(t, sy, deleteOp(opC, n1, 2))
	if rc := replayC.Results[0]; rc.Note == nil || !rc.Note.Deleted || rc.Note.Revision != 3 || rc.Status != syncer.StatusApplied {
		t.Errorf("replay opC = %+v", rc)
	}

	// Second note created later; the batch replay below spans distinct notes
	// (a single request may not repeat note_id or op_id).
	clk.Advance(time.Second)
	n2 := noteUUID(2)
	opD := opUUID(4)
	fourth := push(t, sy, contentOp(opD, n2, 0, "other note", "ob", "", []string{}))
	if fourth.Results[0].Status != syncer.StatusApplied || fourth.Results[0].Note.Revision != 1 || fourth.LatestSeq != 4 {
		t.Fatalf("fourth push = %+v", fourth)
	}

	// Replaying a batch of already-applied ops preserves order and applies nothing.
	batch := push(t, sy, deleteOp(opC, n1, 2), contentOp(opD, n2, 0, "ignored", "", "", []string{}))
	if len(batch.Results) != 2 {
		t.Fatalf("batch replay results = %d", len(batch.Results))
	}
	if batch.Results[0].OpID != opC || batch.Results[1].OpID != opD {
		t.Errorf("batch replay order = %s, %s", batch.Results[0].OpID, batch.Results[1].OpID)
	}
	if batch.Results[0].Note == nil || !batch.Results[0].Note.Deleted || batch.Results[0].Note.Revision != 3 {
		t.Errorf("batch replay opC = %+v", batch.Results[0])
	}
	if batch.Results[1].Note == nil || batch.Results[1].Note.Title != "other note" || batch.Results[1].Note.Revision != 1 {
		t.Errorf("batch replay opD = %+v", batch.Results[1])
	}
	if batch.LatestSeq != 4 {
		t.Errorf("batch replay latest_seq = %d, want 4", batch.LatestSeq)
	}

	// No duplicate changes or revisions were produced by replays.
	page, err := st.ListChanges(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Changes) != 4 || page.LatestSeq != 4 {
		t.Errorf("changes after replay = %d (latest %d), want 4", len(page.Changes), page.LatestSeq)
	}
	got, _, err := st.GetNote(ctx, n1)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != 3 || got.UpdatedAt != "2026-12-30T08:00:02.123Z" {
		t.Errorf("note changed by replay: %+v", got)
	}
	// Pull confirms no extra change rows.
	pullResp, err := sy.Pull(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pullResp.Changes) != 4 {
		t.Errorf("pull changes after replay = %d, want 4", len(pullResp.Changes))
	}
}

func TestPushBatchOrderingAndMixedConflicts(t *testing.T) {
	clk := clock.NewFake(syncerT0)
	sy, st := newTestSyncer(t, clk)
	ctx := context.Background()

	// Seed: note2 live rev1, note3 live rev1, note4 deleted rev2, note5 live rev1.
	mustStoreCreate(t, st, noteUUID(2), store.Fields{Title: "two"})
	mustStoreCreate(t, st, noteUUID(3), store.Fields{Title: "three"})
	mustStoreCreate(t, st, noteUUID(4), store.Fields{Title: "four"})
	if _, err := st.ApplyMutation(ctx, store.Mutation{Kind: store.MutationDelete, ID: noteUUID(4), BaseRevision: 1}); err != nil {
		t.Fatal(err)
	}
	mustStoreCreate(t, st, noteUUID(5), store.Fields{Title: "five"})

	ops := []map[string]any{
		contentOp(opUUID(1), noteUUID(1), 0, "new note", "b", "", []string{}),        // applied create rev1
		contentOp(opUUID(2), noteUUID(2), 1, "two v2", "b", "", []string{}),          // applied update rev2
		contentOp(opUUID(3), noteUUID(3), 5, "stale", "b", "", []string{}),           // conflict rev1
		contentOp(opUUID(4), noteUUID(5), 0, "create existing", "b", "", []string{}), // conflict rev1
		deleteOp(opUUID(5), noteUUID(4), 2),                                          // applied no-op tombstone rev2
		deleteOp(opUUID(6), noteUUID(99), 1),                                         // conflict null
		contentOp(opUUID(7), noteUUID(6), 0, "six", "b", "", []string{}),             // applied create rev1
	}

	resp := push(t, sy, ops...)
	if len(resp.Results) != len(ops) {
		t.Fatalf("results len = %d, want %d", len(resp.Results), len(ops))
	}
	wantStatus := []string{
		syncer.StatusApplied, syncer.StatusApplied, syncer.StatusConflict, syncer.StatusConflict,
		syncer.StatusApplied, syncer.StatusConflict, syncer.StatusApplied,
	}
	wantRev := []int64{1, 2, 1, 1, 2, 0, 1}
	for i, r := range resp.Results {
		if r.Status != wantStatus[i] {
			t.Errorf("result[%d] status = %s, want %s", i, r.Status, wantStatus[i])
		}
		if i == 5 {
			if r.Note != nil {
				t.Errorf("result[5] note = %+v, want nil", r.Note)
			}
			continue
		}
		if r.Note == nil {
			t.Errorf("result[%d] note is nil", i)
			continue
		}
		if r.Note.Revision != wantRev[i] {
			t.Errorf("result[%d] revision = %d, want %d", i, r.Note.Revision, wantRev[i])
		}
	}
	for i, op := range ops {
		if resp.Results[i].OpID != op["op_id"] || resp.Results[i].NoteID != op["note_id"] {
			t.Errorf("result[%d] ids = %s/%s, want %s/%s", i, resp.Results[i].OpID, resp.Results[i].NoteID, op["op_id"], op["note_id"])
		}
	}
	if resp.Results[2].Note.Title != "three" {
		t.Errorf("conflict note[2] = %+v", resp.Results[2].Note)
	}
	if resp.Results[3].Note.Title != "five" {
		t.Errorf("conflict note[3] = %+v", resp.Results[3].Note)
	}
	if !resp.Results[4].Note.Deleted || resp.Results[4].Note.Revision != 2 {
		t.Errorf("result[4] tombstone = %+v", resp.Results[4].Note)
	}
	if resp.Results[5].Note != nil {
		t.Errorf("result[5] note = %+v, want nil", resp.Results[5].Note)
	}
	if resp.Results[6].Note.Title != "six" || resp.Results[6].Note.Revision != 1 {
		t.Errorf("result[6] = %+v", resp.Results[6].Note)
	}
	// 5 seed changes + 3 applied mutations = 8.
	if resp.LatestSeq != 8 {
		t.Errorf("latest_seq = %d, want 8", resp.LatestSeq)
	}
}

func TestPushAllConflictsReturnsResponse(t *testing.T) {
	sy, st := newTestSyncer(t, nil)
	ctx := context.Background()
	mustStoreCreate(t, st, noteUUID(1), store.Fields{Title: "one"})

	resp, err := sy.Push(ctx, parseOps(t,
		contentOp(opUUID(1), noteUUID(1), 50, "x", "", "", []string{}),
		deleteOp(opUUID(2), noteUUID(2), 1),
	))
	if err != nil {
		t.Fatalf("Push all conflicts returned error: %v", err)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("results = %d", len(resp.Results))
	}
	for i, r := range resp.Results {
		if r.Status != syncer.StatusConflict {
			t.Errorf("result[%d] status = %s, want conflict", i, r.Status)
		}
	}
	if resp.Results[0].Note == nil || resp.Results[0].Note.Revision != 1 {
		t.Errorf("result[0] note = %+v", resp.Results[0].Note)
	}
	if resp.Results[1].Note != nil {
		t.Errorf("result[1] note = %+v, want nil", resp.Results[1].Note)
	}
	if resp.LatestSeq != 1 {
		t.Errorf("latest_seq = %d, want 1", resp.LatestSeq)
	}
}

func TestPushRejectsEmptyAndOversizedBatches(t *testing.T) {
	sy, _ := newTestSyncer(t, nil)
	ctx := context.Background()

	var verr *syncer.ValidationError
	if _, err := sy.Push(ctx, nil); !errors.As(err, &verr) || verr.Field != "ops" || verr.HasIndex() {
		t.Errorf("empty batch err = %v", err)
	}
	tooMany := make([]syncer.PushOp, syncer.PushOpsMax+1)
	for i := range tooMany {
		tooMany[i] = syncer.PushOp{OpID: opUUID(i), NoteID: noteUUID(i)}
	}
	if _, err := sy.Push(ctx, tooMany); !errors.As(err, &verr) || verr.Field != "ops" {
		t.Errorf("oversized batch err = %v", err)
	}
}

func TestParsePushRequestJSONErrors(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"whitespace", "  \n\t "},
		{"truncated", `{"ops":[`},
		{"trailing garbage", `{"ops":[]} garbage`},
		{"second json value", `{"ops":[]}{"ops":[]}`},
		{"top-level array", `[]`},
		{"top-level null", `null`},
		{"top-level string", `"ops"`},
		{"top-level number", `42`},
		{"malformed op", `{"ops":[{"op_id":}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := syncer.ParsePushRequest([]byte(tt.body))
			var inv *syncer.InvalidJSONError
			if !errors.As(err, &inv) {
				t.Fatalf("expected InvalidJSONError, got %T %v", err, err)
			}
		})
	}
}

func TestParsePushRequestValidation(t *testing.T) {
	valid := func() map[string]any {
		return contentOp(opUUID(1), noteUUID(1), 1, "title", "body", "folder", []string{"tag"})
	}

	tests := []struct {
		name       string
		build      func() any // marshaled as-is
		wantErr    bool
		wantField  string
		wantIndex  int
		wantOps    int
		wantOpID   string
		wantNoteID string
		wantFields store.Fields
	}{
		{
			name:    "valid single op",
			build:   func() any { return map[string]any{"ops": []any{valid()}} },
			wantOps: 1,
		},
		{
			name: "valid uppercase ids normalized",
			build: func() any {
				op := valid()
				op["op_id"] = strings.ToUpper(opUUID(1))
				op["note_id"] = strings.ToUpper(noteUUID(1))
				return map[string]any{"ops": []any{op}}
			},
			wantOps:    1,
			wantOpID:   opUUID(1),
			wantNoteID: noteUUID(1),
		},
		{
			name:    "valid uppercase ids are canonical",
			build:   func() any { return map[string]any{"ops": []any{valid()}} },
			wantOps: 1,
		},
		{
			name:    "missing ops",
			build:   func() any { return map[string]any{} },
			wantErr: true, wantField: "ops", wantIndex: -1,
		},
		{
			name:    "ops null",
			build:   func() any { return map[string]any{"ops": nil} },
			wantErr: true, wantField: "ops", wantIndex: -1,
		},
		{
			name:    "ops object",
			build:   func() any { return map[string]any{"ops": map[string]any{}} },
			wantErr: true, wantField: "ops", wantIndex: -1,
		},
		{
			name:    "ops string",
			build:   func() any { return map[string]any{"ops": "x"} },
			wantErr: true, wantField: "ops", wantIndex: -1,
		},
		{
			name:    "ops empty array",
			build:   func() any { return map[string]any{"ops": []any{}} },
			wantErr: true, wantField: "ops", wantIndex: -1,
		},
		{
			name: "ops too many",
			build: func() any {
				ops := make([]any, syncer.PushOpsMax+1)
				for i := range ops {
					op := contentOp(opUUID(i), noteUUID(i), 0, "t", "", "", []string{})
					ops[i] = op
				}
				return map[string]any{"ops": ops}
			},
			wantErr: true, wantField: "ops", wantIndex: -1,
		},
		{
			name: "ops at max",
			build: func() any {
				ops := make([]any, syncer.PushOpsMax)
				for i := range ops {
					ops[i] = contentOp(opUUID(i), noteUUID(i), 0, "t", "", "", []string{})
				}
				return map[string]any{"ops": ops}
			},
			wantOps: syncer.PushOpsMax,
		},
		{
			name:    "op not object",
			build:   func() any { return map[string]any{"ops": []any{42}} },
			wantErr: true, wantField: "ops[0]", wantIndex: 0,
		},
		{
			name:    "op null",
			build:   func() any { return map[string]any{"ops": []any{nil}} },
			wantErr: true, wantField: "ops[0]", wantIndex: 0,
		},
		{
			name: "op array",
			build: func() any {
				return map[string]any{"ops": []any{[]any{}}}
			},
			wantErr: true, wantField: "ops[0]", wantIndex: 0,
		},
		{
			name:    "missing op_id",
			build:   func() any { op := valid(); delete(op, "op_id"); return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].op_id", wantIndex: 0,
		},
		{
			name:    "null op_id",
			build:   func() any { op := valid(); op["op_id"] = nil; return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].op_id", wantIndex: 0,
		},
		{
			name:    "wrong type op_id",
			build:   func() any { op := valid(); op["op_id"] = 123; return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].op_id", wantIndex: 0,
		},
		{
			name:    "invalid op_id format",
			build:   func() any { op := valid(); op["op_id"] = "abc"; return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].op_id", wantIndex: 0,
		},
		{
			name: "invalid op_id no hyphens",
			build: func() any {
				op := valid()
				op["op_id"] = strings.ReplaceAll(opUUID(1), "-", "")
				return map[string]any{"ops": []any{op}}
			},
			wantErr: true, wantField: "ops[0].op_id", wantIndex: 0,
		},
		{
			name:    "missing note_id",
			build:   func() any { op := valid(); delete(op, "note_id"); return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].note_id", wantIndex: 0,
		},
		{
			name: "invalid note_id",
			build: func() any {
				op := valid()
				op["note_id"] = "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5"
				return map[string]any{"ops": []any{op}}
			},
			wantErr: true, wantField: "ops[0].note_id", wantIndex: 0,
		},
		{
			name:    "missing base_revision",
			build:   func() any { op := valid(); delete(op, "base_revision"); return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].base_revision", wantIndex: 0,
		},
		{
			name:    "null base_revision",
			build:   func() any { op := valid(); op["base_revision"] = nil; return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].base_revision", wantIndex: 0,
		},
		{
			name:    "string base_revision",
			build:   func() any { op := valid(); op["base_revision"] = "1"; return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].base_revision", wantIndex: 0,
		},
		{
			name:    "fractional base_revision",
			build:   func() any { op := valid(); op["base_revision"] = 1.5; return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].base_revision", wantIndex: 0,
		},
		{
			name:    "negative base_revision",
			build:   func() any { op := valid(); op["base_revision"] = -1; return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].base_revision", wantIndex: 0,
		},
		{
			name:    "missing deleted",
			build:   func() any { op := valid(); delete(op, "deleted"); return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].deleted", wantIndex: 0,
		},
		{
			name:    "wrong type deleted",
			build:   func() any { op := valid(); op["deleted"] = "false"; return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].deleted", wantIndex: 0,
		},
		{
			name:    "base 0 with deleted true",
			build:   func() any { return map[string]any{"ops": []any{deleteOp(opUUID(1), noteUUID(1), 0)}} },
			wantErr: true, wantField: "ops[0].deleted", wantIndex: 0,
		},
		{
			name:    "missing title",
			build:   func() any { op := valid(); delete(op, "title"); return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].title", wantIndex: 0,
		},
		{
			name:    "missing body",
			build:   func() any { op := valid(); delete(op, "body"); return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].body", wantIndex: 0,
		},
		{
			name:    "missing folder",
			build:   func() any { op := valid(); delete(op, "folder"); return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].folder", wantIndex: 0,
		},
		{
			name:    "missing tags",
			build:   func() any { op := valid(); delete(op, "tags"); return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].tags", wantIndex: 0,
		},
		{
			name:    "null tags",
			build:   func() any { op := valid(); op["tags"] = nil; return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].tags", wantIndex: 0,
		},
		{
			name:    "wrong type title",
			build:   func() any { op := valid(); op["title"] = 5; return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].title", wantIndex: 0,
		},
		{
			name:    "wrong type body",
			build:   func() any { op := valid(); op["body"] = []string{"x"}; return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].body", wantIndex: 0,
		},
		{
			name:    "wrong type folder",
			build:   func() any { op := valid(); op["folder"] = false; return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].folder", wantIndex: 0,
		},
		{
			name:    "wrong type tags",
			build:   func() any { op := valid(); op["tags"] = "tag"; return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].tags", wantIndex: 0,
		},
		{
			name:    "tags with number element",
			build:   func() any { op := valid(); op["tags"] = []any{"ok", 1}; return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].tags", wantIndex: 0,
		},
		{
			name:    "tags with null element",
			build:   func() any { op := valid(); op["tags"] = []any{"ok", nil}; return map[string]any{"ops": []any{op}} },
			wantErr: true, wantField: "ops[0].tags", wantIndex: 0,
		},
		{
			name: "title too long",
			build: func() any {
				op := valid()
				op["title"] = strings.Repeat("字", store.TitleMaxChars+1)
				return map[string]any{"ops": []any{op}}
			},
			wantErr: true, wantField: "ops[0].title", wantIndex: 0,
		},
		{
			name: "body too large",
			build: func() any {
				op := valid()
				op["body"] = strings.Repeat("x", store.NoteBodyMaxBytes+1)
				return map[string]any{"ops": []any{op}}
			},
			wantErr: true, wantField: "ops[0].body", wantIndex: 0,
		},
		{
			name: "folder too long",
			build: func() any {
				op := valid()
				op["folder"] = strings.Repeat("f", store.FolderMaxChars+1)
				return map[string]any{"ops": []any{op}}
			},
			wantErr: true, wantField: "ops[0].folder", wantIndex: 0,
		},
		{
			name: "too many tags",
			build: func() any {
				op := valid()
				tags := make([]string, store.TagsMax+1)
				for i := range tags {
					tags[i] = fmt.Sprintf("tag-%d", i)
				}
				op["tags"] = tags
				return map[string]any{"ops": []any{op}}
			},
			wantErr: true, wantField: "ops[0].tags", wantIndex: 0,
		},
		{
			name: "tag too long",
			build: func() any {
				op := valid()
				op["tags"] = []string{strings.Repeat("t", store.TagMaxChars+1)}
				return map[string]any{"ops": []any{op}}
			},
			wantErr: true, wantField: "ops[0].tags", wantIndex: 0,
		},
		{
			name: "deleted op ignores content fields",
			build: func() any {
				op := deleteOp(opUUID(1), noteUUID(1), 2)
				op["title"] = 123
				op["body"] = []string{"ignored"}
				op["folder"] = false
				op["tags"] = "ignored"
				return map[string]any{"ops": []any{op}}
			},
			wantOps:    1,
			wantFields: store.Fields{Tags: []string{}},
		},
		{
			name: "deleted op with missing content fields",
			build: func() any {
				return map[string]any{"ops": []any{deleteOp(opUUID(1), noteUUID(1), 1)}}
			},
			wantOps:    1,
			wantFields: store.Fields{Tags: []string{}},
		},
		{
			name: "duplicate op_id",
			build: func() any {
				return map[string]any{"ops": []any{
					contentOp(opUUID(1), noteUUID(1), 0, "a", "", "", []string{}),
					contentOp(opUUID(1), noteUUID(2), 0, "b", "", "", []string{}),
				}}
			},
			wantErr: true, wantField: "ops[1].op_id", wantIndex: 1,
		},
		{
			name: "duplicate note_id",
			build: func() any {
				return map[string]any{"ops": []any{
					contentOp(opUUID(1), noteUUID(1), 0, "a", "", "", []string{}),
					contentOp(opUUID(2), noteUUID(1), 0, "b", "", "", []string{}),
				}}
			},
			wantErr: true, wantField: "ops[1].note_id", wantIndex: 1,
		},
		{
			name: "duplicate ids after lowercase normalization",
			build: func() any {
				op2 := contentOp(strings.ToUpper(opUUID(1)), noteUUID(2), 0, "b", "", "", []string{})
				return map[string]any{"ops": []any{
					contentOp(opUUID(1), noteUUID(1), 0, "a", "", "", []string{}),
					op2,
				}}
			},
			wantErr: true, wantField: "ops[1].op_id", wantIndex: 1,
		},
		{
			name: "second op invalid reports its index",
			build: func() any {
				op2 := contentOp(opUUID(2), noteUUID(2), 0, "b", "", "", []string{})
				delete(op2, "body")
				return map[string]any{"ops": []any{
					contentOp(opUUID(1), noteUUID(1), 0, "a", "", "", []string{}),
					op2,
				}}
			},
			wantErr: true, wantField: "ops[1].body", wantIndex: 1,
		},
		{
			name: "unknown fields are ignored",
			build: func() any {
				op := valid()
				op["unknown"] = map[string]any{"nested": true}
				return map[string]any{"ops": []any{op}, "extra": "ignored"}
			},
			wantOps: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(tt.build())
			if err != nil {
				t.Fatalf("marshal test input: %v", err)
			}
			ops, err := syncer.ParsePushRequest(data)
			if tt.wantErr {
				var verr *syncer.ValidationError
				if !errors.As(err, &verr) {
					t.Fatalf("expected ValidationError, got %T %v", err, err)
				}
				if verr.Field != tt.wantField {
					t.Errorf("field = %q, want %q (message: %s)", verr.Field, tt.wantField, verr.Message)
				}
				if verr.Index != tt.wantIndex {
					t.Errorf("index = %d, want %d", verr.Index, tt.wantIndex)
				}
				if tt.wantIndex >= 0 && !verr.HasIndex() {
					t.Errorf("HasIndex() = false for index %d", tt.wantIndex)
				}
				if len(ops) != 0 {
					t.Errorf("ops returned on error: %d", len(ops))
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(ops) != tt.wantOps {
				t.Errorf("ops len = %d, want %d", len(ops), tt.wantOps)
			}
			if tt.wantOpID != "" && ops[0].OpID != tt.wantOpID {
				t.Errorf("OpID = %q, want %q", ops[0].OpID, tt.wantOpID)
			}
			if tt.wantNoteID != "" && ops[0].NoteID != tt.wantNoteID {
				t.Errorf("NoteID = %q, want %q", ops[0].NoteID, tt.wantNoteID)
			}
			if tt.wantFields.Tags != nil {
				if !reflect.DeepEqual(ops[0].Fields, tt.wantFields) {
					t.Errorf("Fields = %+v, want %+v", ops[0].Fields, tt.wantFields)
				}
			}
		})
	}
}

func TestParsePushRequestAllOrNothing(t *testing.T) {
	sy, st := newTestSyncer(t, nil)
	ctx := context.Background()

	badOp := contentOp(opUUID(2), noteUUID(2), 0, "second", "", "", []string{})
	badOp["base_revision"] = 0
	badOp["deleted"] = true // invalid: create cannot be deleted

	body := marshalOps(t,
		contentOp(opUUID(1), noteUUID(1), 0, "first", "valid", "", []string{}),
		badOp,
	)
	ops, err := syncer.ParsePushRequest(body)
	if err == nil {
		t.Fatalf("expected validation error, got ops %d", len(ops))
	}
	var verr *syncer.ValidationError
	if !errors.As(err, &verr) || verr.Index != 1 {
		t.Fatalf("expected error at index 1, got %v", err)
	}
	if ops != nil {
		t.Errorf("ops must be nil on validation error")
	}

	// Nothing was applied because Push was never invoked.
	snap, err := st.SnapshotLive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Notes) != 0 || snap.LatestSeq != 0 {
		t.Errorf("store changed after failed validation: %+v", snap)
	}
	// Sanity: the syncer still exists and can push the valid op alone.
	resp, err := sy.Push(ctx, parseOps(t, contentOp(opUUID(1), noteUUID(1), 0, "first", "valid", "", []string{})))
	if err != nil || resp.LatestSeq != 1 {
		t.Errorf("valid push after failed batch: resp=%+v err=%v", resp, err)
	}
}

func TestPushConcurrentSameOpIsAppliedOnce(t *testing.T) {
	sy, st := newTestSyncer(t, nil)
	ctx := context.Background()

	ops := parseOps(t, contentOp(opUUID(1), noteUUID(1), 0, "concurrent", "body", "", []string{}))
	const workers = 12
	var wg sync.WaitGroup
	results := make([]*syncer.PushResponse, workers)
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := sy.Push(ctx, ops)
			if err != nil {
				errs <- err
				return
			}
			results[i] = resp
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent Push error: %v", err)
	}
	for i, resp := range results {
		if resp == nil {
			continue
		}
		r := resp.Results[0]
		if r.Status != syncer.StatusApplied || r.Note == nil || r.Note.Revision != 1 || r.Note.Title != "concurrent" {
			t.Errorf("worker %d result = %+v", i, r)
		}
	}

	page, err := st.ListChanges(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Changes) != 1 || page.LatestSeq != 1 {
		t.Errorf("changes = %d latest = %d, want 1/1", len(page.Changes), page.LatestSeq)
	}
	got, _, err := st.GetNote(ctx, noteUUID(1))
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != 1 {
		t.Errorf("revision = %d, want 1", got.Revision)
	}
}

func TestPushConcurrentDifferentOpsOnSameNote(t *testing.T) {
	sy, st := newTestSyncer(t, nil)
	ctx := context.Background()

	const workers = 8
	var wg sync.WaitGroup
	statuses := make(chan string, workers)
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ops := parseOps(t, contentOp(opUUID(100+i), noteUUID(1), 0, fmt.Sprintf("title %d", i), "", "", []string{}))
			resp, err := sy.Push(ctx, ops)
			if err != nil {
				errs <- err
				return
			}
			statuses <- resp.Results[0].Status
		}(i)
	}
	wg.Wait()
	close(errs)
	close(statuses)
	for err := range errs {
		t.Errorf("Push error: %v", err)
	}
	applied, conflict := 0, 0
	for s := range statuses {
		switch s {
		case syncer.StatusApplied:
			applied++
		case syncer.StatusConflict:
			conflict++
		default:
			t.Errorf("unexpected status %q", s)
		}
	}
	if applied != 1 || conflict != workers-1 {
		t.Errorf("applied=%d conflict=%d, want 1/%d", applied, conflict, workers-1)
	}
	page, err := st.ListChanges(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Changes) != 1 {
		t.Errorf("changes = %d, want 1", len(page.Changes))
	}
}

func TestPullAfterPushEcho(t *testing.T) {
	clk := clock.NewFake(syncerT0)
	sy, _ := newTestSyncer(t, clk)
	ctx := context.Background()

	pushResp := push(t, sy, contentOp(opUUID(1), noteUUID(1), 0, "echo", "body", "f", []string{"t"}))
	if pushResp.LatestSeq != 1 {
		t.Fatalf("push latest_seq = %d", pushResp.LatestSeq)
	}
	pullResp, err := sy.Pull(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pullResp.Changes) != 1 || pullResp.NextCursor != 1 || pullResp.HasMore || pullResp.LatestSeq != 1 {
		t.Fatalf("pull after push = %+v", pullResp)
	}
	got := pullResp.Changes[0].Note
	want := *pushResp.Results[0].Note
	if !reflect.DeepEqual(got, want) {
		t.Errorf("echo note mismatch:\n got %+v\nwant %+v", got, want)
	}
}
