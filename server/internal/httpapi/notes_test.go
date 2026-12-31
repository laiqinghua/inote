package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"inote/server/internal/store"
)

type pushResult struct {
	OpID   string      `json:"op_id"`
	NoteID string      `json:"note_id"`
	Status string      `json:"status"`
	Note   *store.Note `json:"note"`
}

type pushResp struct {
	Results    []pushResult `json:"results"`
	LatestSeq  int64        `json:"latest_seq"`
	ServerTime string       `json:"server_time"`
}

func pushOp(opID, noteID string, base int64, deleted bool, title, body, folder string, tags []string) map[string]any {
	return map[string]any{
		"op_id":         opID,
		"note_id":       noteID,
		"base_revision": base,
		"deleted":       deleted,
		"title":         title,
		"body":          body,
		"folder":        folder,
		"tags":          tags,
	}
}

func pushDeleteOp(opID, noteID string, base int64) map[string]any {
	return map[string]any{
		"op_id":         opID,
		"note_id":       noteID,
		"base_revision": base,
		"deleted":       true,
	}
}

func (e *testEnv) push(t *testing.T, ops ...map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	return e.doAuth(http.MethodPost, "/api/v1/sync/push", jsonBody(t, map[string]any{"ops": ops}))
}

func decodePushResp(t *testing.T, rec *httptest.ResponseRecorder) pushResp {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("push status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	requireJSONContentType(t, rec)
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &top); err != nil {
		t.Fatalf("push body not JSON: %v", err)
	}
	if len(top) != 3 {
		t.Errorf("push response keys = %v, want results/latest_seq/server_time", top)
	}
	var resp pushResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode push response: %v; body=%s", err, rec.Body.String())
	}
	if resp.Results == nil {
		t.Errorf("results must be a non-nil JSON array")
	}
	return resp
}

func noteKeys(t *testing.T, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode note object: %v", err)
	}
	return m
}

var wantNoteKeys = []string{"id", "title", "body", "folder", "tags", "created_at", "updated_at", "revision", "deleted"}

func requireExactNoteKeys(t *testing.T, raw json.RawMessage) {
	t.Helper()
	m := noteKeys(t, raw)
	if len(m) != len(wantNoteKeys) {
		t.Errorf("note keys = %v, want exactly %v", m, wantNoteKeys)
	}
	for _, k := range wantNoteKeys {
		if _, ok := m[k]; !ok {
			t.Errorf("note missing key %q", k)
		}
	}
}

func requireUUIDv7(t *testing.T, id string) {
	t.Helper()
	if norm, err := store.NormalizeUUID(id); err != nil || norm != id {
		t.Fatalf("id %q is not a canonical lowercase UUID: %v", id, err)
	}
	if len(id) != 36 {
		t.Fatalf("id %q length = %d", id, len(id))
	}
	if id[14] != '7' {
		t.Errorf("id %q is not version 7 (version nibble %q)", id, id[14])
	}
	switch id[19] {
	case '8', '9', 'a', 'b':
	default:
		t.Errorf("id %q has invalid RFC 4122 variant nibble %q", id, id[19])
	}
}

func TestCreateNote(t *testing.T) {
	env := newTestEnv(t)
	supplied := "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"
	body := jsonBody(t, map[string]any{
		"id":      supplied,
		"title":   "  读书笔记  ",
		"body":    "# 标题\n\n正文 ",
		"folder":  " /reading//rust/ ",
		"tags":    []string{" #book ", "rust", "book", "", "#", "  "},
		"unknown": map[string]any{"ignored": true},
	})

	rec := env.doAuth(http.MethodPost, "/api/v1/notes", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	requireJSONContentType(t, rec)
	requireExactNoteKeys(t, rec.Body.Bytes())

	var n store.Note
	decodeJSON(t, rec, &n)
	requireUUIDv7(t, n.ID)
	if n.ID == supplied {
		t.Errorf("server must ignore client-supplied id")
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/notes/"+n.ID {
		t.Errorf("Location = %q, want /api/v1/notes/%s", loc, n.ID)
	}
	if n.Title != "读书笔记" {
		t.Errorf("title = %q", n.Title)
	}
	if n.Body != "# 标题\n\n正文 " {
		t.Errorf("body = %q (must be stored verbatim)", n.Body)
	}
	if n.Folder != "reading/rust" {
		t.Errorf("folder = %q", n.Folder)
	}
	if len(n.Tags) != 2 || n.Tags[0] != "book" || n.Tags[1] != "rust" {
		t.Errorf("tags = %v", n.Tags)
	}
	if n.Revision != 1 || n.Deleted {
		t.Errorf("revision/deleted = %d/%v", n.Revision, n.Deleted)
	}
	if n.CreatedAt != "2026-12-30T08:00:00.000Z" || n.UpdatedAt != "2026-12-30T08:00:00.000Z" {
		t.Errorf("timestamps = %q / %q", n.CreatedAt, n.UpdatedAt)
	}

	// The note is immediately readable with identical content.
	rec = env.doAuth(http.MethodGet, "/api/v1/notes/"+n.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET created note status = %d, want 200", rec.Code)
	}
	var got store.Note
	decodeJSON(t, rec, &got)
	requireNoteEqual(t, got, n)

	// Supplied id was never used.
	rec = env.doAuth(http.MethodGet, "/api/v1/notes/"+supplied, nil)
	requireError(t, rec, http.StatusNotFound, codeNotFound)
}

func TestCreateNoteDefaultsAndGeneratedIDs(t *testing.T) {
	env := newTestEnv(t)

	t.Run("empty object creates empty note", func(t *testing.T) {
		rec := env.doAuth(http.MethodPost, "/api/v1/notes", []byte(`{}`))
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201; body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"tags":[]`) {
			t.Errorf("tags must serialize as an empty array: %s", rec.Body.String())
		}
		var n store.Note
		decodeJSON(t, rec, &n)
		requireUUIDv7(t, n.ID)
		if n.Title != "" || n.Body != "" || n.Folder != "" || n.Tags == nil || len(n.Tags) != 0 {
			t.Errorf("default note content = %+v", n)
		}
		if n.Revision != 1 || n.Deleted {
			t.Errorf("default note revision/deleted = %d/%v", n.Revision, n.Deleted)
		}
	})

	t.Run("null optional fields use defaults", func(t *testing.T) {
		rec := env.doAuth(http.MethodPost, "/api/v1/notes", []byte(`{"title":null,"body":null,"folder":null,"tags":null}`))
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201; body=%s", rec.Code, rec.Body.String())
		}
		var n store.Note
		decodeJSON(t, rec, &n)
		if n.Title != "" || n.Body != "" || n.Folder != "" || len(n.Tags) != 0 {
			t.Errorf("null fields note = %+v", n)
		}
	})

	t.Run("sequential creates produce distinct ids and timestamps", func(t *testing.T) {
		env2 := newTestEnv(t)
		a := env2.createNote(t, map[string]any{"title": "a"})
		env2.clock.Advance(time.Second)
		b := env2.createNote(t, map[string]any{"title": "b"})
		if a.ID == b.ID {
			t.Errorf("ids collided: %s", a.ID)
		}
		if a.CreatedAt == b.CreatedAt {
			t.Errorf("timestamps did not advance: %s", a.CreatedAt)
		}
		if b.CreatedAt != "2026-12-30T08:00:01.000Z" {
			t.Errorf("b.CreatedAt = %q", b.CreatedAt)
		}
	})
}

func TestCreateNoteBoundaryLimitsAccepted(t *testing.T) {
	env := newTestEnv(t)

	title512 := strings.Repeat("字", store.TitleMaxChars)
	folder255 := strings.Repeat("f", store.FolderMaxChars)
	tags32 := make([]string, store.TagsMax)
	for i := range tags32 {
		base := "tag-" + strconv.Itoa(i)
		tags32[i] = base + strings.Repeat("x", store.TagMaxChars-len(base))
	}
	body2MiB := strings.Repeat("b", store.NoteBodyMaxBytes)

	rec := env.doAuth(http.MethodPost, "/api/v1/notes", jsonBody(t, map[string]any{
		"title":  title512,
		"body":   body2MiB,
		"folder": folder255,
		"tags":   tags32,
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body prefix=%s", rec.Code, truncate(rec.Body.String(), 500))
	}
	var n store.Note
	decodeJSON(t, rec, &n)
	if n.Title != title512 {
		t.Errorf("title length = %d, want %d", len([]rune(n.Title)), store.TitleMaxChars)
	}
	if len(n.Body) != store.NoteBodyMaxBytes {
		t.Errorf("body length = %d, want %d", len(n.Body), store.NoteBodyMaxBytes)
	}
	if n.Folder != folder255 {
		t.Errorf("folder length = %d, want %d", len([]rune(n.Folder)), store.FolderMaxChars)
	}
	if len(n.Tags) != store.TagsMax {
		t.Errorf("tags count = %d, want %d", len(n.Tags), store.TagsMax)
	}
	for _, tag := range n.Tags {
		if len([]rune(tag)) != store.TagMaxChars {
			t.Errorf("tag %q length = %d, want %d", tag, len([]rune(tag)), store.TagMaxChars)
		}
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func TestCreateNoteValidation(t *testing.T) {
	env := newTestEnv(t)

	longTag := strings.Repeat("t", store.TagMaxChars+1)
	manyTags := make([]string, store.TagsMax+1)
	for i := range manyTags {
		manyTags[i] = "tag-" + strconv.Itoa(i)
	}

	tests := []struct {
		name      string
		body      map[string]any
		wantField string
	}{
		{"title number", map[string]any{"title": 123}, "title"},
		{"title bool", map[string]any{"title": true}, "title"},
		{"title array", map[string]any{"title": []string{"x"}}, "title"},
		{"title object", map[string]any{"title": map[string]any{}}, "title"},
		{"body number", map[string]any{"body": 5}, "body"},
		{"body bool", map[string]any{"body": false}, "body"},
		{"body array", map[string]any{"body": []string{}}, "body"},
		{"folder number", map[string]any{"folder": 1}, "folder"},
		{"folder bool", map[string]any{"folder": false}, "folder"},
		{"folder array", map[string]any{"folder": []string{}}, "folder"},
		{"tags string", map[string]any{"tags": "tag"}, "tags"},
		{"tags number", map[string]any{"tags": 5}, "tags"},
		{"tags object", map[string]any{"tags": map[string]any{}}, "tags"},
		{"tags element number", map[string]any{"tags": []any{"ok", 1}}, "tags"},
		{"tags element null", map[string]any{"tags": []any{"ok", nil}}, "tags"},
		{"tags element array", map[string]any{"tags": []any{"ok", []string{"x"}}}, "tags"},
		{"title too long", map[string]any{"title": strings.Repeat("字", store.TitleMaxChars+1)}, "title"},
		{"body too large", map[string]any{"body": strings.Repeat("b", store.NoteBodyMaxBytes+1)}, "body"},
		{"folder too long", map[string]any{"folder": strings.Repeat("f", store.FolderMaxChars+1)}, "folder"},
		{"too many tags", map[string]any{"tags": manyTags}, "tags"},
		{"tag too long", map[string]any{"tags": []string{longTag}}, "tags"},
		{"tag too long after hash trim", map[string]any{"tags": []string{"#" + longTag}}, "tags"},
		{"second tag too long", map[string]any{"tags": []string{"ok", longTag}}, "tags"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := env.doAuth(http.MethodPost, "/api/v1/notes", jsonBody(t, tt.body))
			requireFieldError(t, rec, tt.wantField)
		})
	}

	// None of the rejected requests created a note.
	items, total, _, _ := env.listNotes(t, "")
	if total != 0 || len(items) != 0 {
		t.Fatalf("validation failures created notes: total=%d", total)
	}
}

func TestCreateNoteMalformedJSON(t *testing.T) {
	env := newTestEnv(t)
	bodies := []string{
		"",
		"   \n\t",
		"{",
		`{"title":}`,
		`{"title":"x"} garbage`,
		`{"title":"x"}{"title":"y"}`,
		`[]`,
		`["title"]`,
		`"note"`,
		`123`,
		`null`,
		`true`,
		`{"title":"unterminated}`,
	}
	for i, body := range bodies {
		rec := env.doAuth(http.MethodPost, "/api/v1/notes", []byte(body))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body[%d]=%q status = %d, want 400; resp=%s", i, body, rec.Code, rec.Body.String())
			continue
		}
		requireError(t, rec, http.StatusBadRequest, codeInvalidRequest)
	}
	_, total, _, _ := env.listNotes(t, "")
	if total != 0 {
		t.Fatalf("malformed requests created notes: total=%d", total)
	}
}

func TestCreateNoteRequestTooLarge(t *testing.T) {
	env := newTestEnv(t)
	body := []byte(`{"body":"` + strings.Repeat("a", noteRequestBodyLimit) + `"}`)
	rec := env.doAuth(http.MethodPost, "/api/v1/notes", body)
	requireError(t, rec, http.StatusRequestEntityTooLarge, codePayloadTooLarge)
	_, total, _, _ := env.listNotes(t, "")
	if total != 0 {
		t.Fatalf("oversized request created a note")
	}
}

func TestListNotesHTTP(t *testing.T) {
	env := newTestEnv(t)

	n1 := env.createNote(t, map[string]any{
		"title": "Alpha", "body": "first note", "folder": " /work//a/ ", "tags": []string{"#x", "y"},
	})
	env.clock.Advance(time.Second)
	n2 := env.createNote(t, map[string]any{
		"title": "Beta", "body": "second about 中文搜索测试", "folder": "work/b", "tags": []string{"y"},
	})
	env.clock.Advance(time.Second)
	n3 := env.createNote(t, map[string]any{
		"title": "Gamma", "body": "third alpha", "folder": "", "tags": []string{},
	})
	env.clock.Advance(time.Second)
	n4 := env.createNote(t, map[string]any{
		"title": "Delta", "body": "fourth 中文", "folder": "", "tags": []string{"x"},
	})
	env.clock.Advance(time.Second)
	rec := env.doAuth(http.MethodPut, "/api/v1/notes/"+n1.ID, jsonBody(t, map[string]any{
		"title": "Alpha v2", "body": "first note updated", "folder": "work/a", "tags": []string{"x", "y"}, "base_revision": 1,
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("update n1 status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var n1v2 store.Note
	decodeJSON(t, rec, &n1v2)
	if n1v2.Revision != 2 {
		t.Fatalf("n1 revision = %d, want 2", n1v2.Revision)
	}
	env.clock.Advance(time.Second)
	rec = env.doAuth(http.MethodDelete, "/api/v1/notes/"+n3.ID+"?base_revision=1", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete n3 status = %d; body=%s", rec.Code, rec.Body.String())
	}

	list := func(query string) ([]store.Note, int, int, int) {
		t.Helper()
		rec := env.doAuth(http.MethodGet, "/api/v1/notes"+query, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /notes%s status = %d; body=%s", query, rec.Code, rec.Body.String())
		}
		requireJSONContentType(t, rec)
		var top map[string]json.RawMessage
		decodeJSON(t, rec, &top)
		if len(top) != 4 {
			t.Errorf("list response keys = %v, want items/total/limit/offset", top)
		}
		if strings.Contains(rec.Body.String(), `"items":null`) {
			t.Errorf("items must be an array, not null")
		}
		var resp struct {
			Items  []store.Note `json:"items"`
			Total  int          `json:"total"`
			Limit  int          `json:"limit"`
			Offset int          `json:"offset"`
		}
		decodeJSON(t, rec, &resp)
		if resp.Items == nil {
			t.Errorf("items decoded as nil (JSON null?)")
		}
		return resp.Items, resp.Total, resp.Limit, resp.Offset
	}

	t.Run("default list ordered by updated_at desc", func(t *testing.T) {
		items, total, limit, offset := list("")
		if total != 3 || limit != 50 || offset != 0 {
			t.Errorf("total/limit/offset = %d/%d/%d, want 3/50/0", total, limit, offset)
		}
		requireNoteIDs(t, items, []string{n1.ID, n4.ID, n2.ID})
		requireNoteEqual(t, items[0], n1v2)
	})

	t.Run("pagination keeps total", func(t *testing.T) {
		items, total, limit, offset := list("?limit=1")
		if total != 3 || limit != 1 || offset != 0 {
			t.Errorf("total/limit/offset = %d/%d/%d", total, limit, offset)
		}
		requireNoteIDs(t, items, []string{n1.ID})

		items, total, limit, offset = list("?limit=1&offset=1")
		if total != 3 || limit != 1 || offset != 1 {
			t.Errorf("total/limit/offset = %d/%d/%d", total, limit, offset)
		}
		requireNoteIDs(t, items, []string{n4.ID})

		items, _, _, _ = list("?limit=2&offset=1")
		requireNoteIDs(t, items, []string{n4.ID, n2.ID})

		items, total, _, offset = list("?limit=2&offset=10")
		if total != 3 || offset != 10 || len(items) != 0 {
			t.Errorf("past-end page: total=%d offset=%d len=%d", total, offset, len(items))
		}
	})

	t.Run("limit boundaries and defaults", func(t *testing.T) {
		_, _, limit, _ := list("?limit=200")
		if limit != 200 {
			t.Errorf("limit = %d, want 200", limit)
		}
		_, _, limit, _ = list("?limit=1")
		if limit != 1 {
			t.Errorf("limit = %d, want 1", limit)
		}
		_, _, limit, _ = list("?limit=")
		if limit != 50 {
			t.Errorf("empty limit = %d, want default 50", limit)
		}
		_, _, limit, _ = list("?limit=25&unknown=ignored")
		if limit != 25 {
			t.Errorf("limit = %d, want 25", limit)
		}
	})

	t.Run("invalid limit and offset", func(t *testing.T) {
		for _, q := range []string{"limit=0", "limit=201", "limit=-1", "limit=abc", "limit=1.5"} {
			rec := env.doAuth(http.MethodGet, "/api/v1/notes?"+q, nil)
			requireFieldError(t, rec, "limit")
		}
		for _, q := range []string{"offset=-1", "offset=abc", "offset=1.5"} {
			rec := env.doAuth(http.MethodGet, "/api/v1/notes?"+q, nil)
			requireFieldError(t, rec, "offset")
		}
	})

	t.Run("folder filter", func(t *testing.T) {
		items, total, _, _ := list("?folder=work/a")
		if total != 1 {
			t.Errorf("total = %d, want 1", total)
		}
		requireNoteIDs(t, items, []string{n1.ID})

		items, total, _, _ = list("?folder=%2Fwork%2F%2Fa%2F")
		if total != 1 {
			t.Errorf("normalized folder total = %d, want 1", total)
		}
		requireNoteIDs(t, items, []string{n1.ID})

		items, total, _, _ = list("?folder=work")
		if total != 0 || len(items) != 0 {
			t.Errorf("partial folder match total=%d, want 0", total)
		}

		// Empty folder means uncategorized.
		items, total, _, _ = list("?folder=")
		if total != 1 {
			t.Errorf("uncategorized total = %d, want 1", total)
		}
		requireNoteIDs(t, items, []string{n4.ID})

		items, total, _, _ = list("?folder=%2F%2F%2F")
		if total != 1 {
			t.Errorf("slash-only folder total = %d, want 1", total)
		}
		requireNoteIDs(t, items, []string{n4.ID})
	})

	t.Run("tag filter", func(t *testing.T) {
		items, total, _, _ := list("?tag=x")
		if total != 2 {
			t.Errorf("tag=x total = %d, want 2", total)
		}
		requireNoteIDs(t, items, []string{n1.ID, n4.ID})

		items, total, _, _ = list("?tag=%23x")
		if total != 2 {
			t.Errorf("tag=#x total = %d, want 2", total)
		}
		requireNoteIDs(t, items, []string{n1.ID, n4.ID})

		items, total, _, _ = list("?tag=y")
		if total != 2 {
			t.Errorf("tag=y total = %d, want 2", total)
		}
		requireNoteIDs(t, items, []string{n1.ID, n2.ID})

		_, total, _, _ = list("?tag=Y")
		if total != 0 {
			t.Errorf("tag filter must be case sensitive, total=%d", total)
		}
		_, total, _, _ = list("?tag=")
		if total != 0 {
			t.Errorf("empty tag filter total = %d, want 0", total)
		}
		_, total, _, _ = list("?tag=%23")
		if total != 0 {
			t.Errorf("hash-only tag filter total = %d, want 0", total)
		}
	})

	t.Run("query search", func(t *testing.T) {
		items, total, _, _ := list("?q=alpha")
		if total != 1 {
			t.Errorf("q=alpha total = %d, want 1 (deleted match must be excluded)", total)
		}
		requireNoteIDs(t, items, []string{n1.ID})

		items, total, _, _ = list("?q=ALPHA")
		if total != 1 {
			t.Errorf("q=ALPHA total = %d, want 1", total)
		}
		requireNoteIDs(t, items, []string{n1.ID})

		items, total, _, _ = list("?q=" + "%E4%B8%AD%E6%96%87") // 中文
		if total != 2 {
			t.Errorf("q=中文 total = %d, want 2", total)
		}
		requireNoteIDs(t, items, []string{n4.ID, n2.ID})

		items, total, _, _ = list("?q=" + "%E4%B8%AD%E6%96%87%E6%90%9C%E7%B4%A2%E6%B5%8B%E8%AF%95") // 中文搜索测试
		if total != 1 {
			t.Errorf("q=中文搜索测试 total = %d, want 1", total)
		}
		requireNoteIDs(t, items, []string{n2.ID})

		items, total, _, _ = list("?q=%E4%B8%AD") // single char 中 -> LIKE
		if total != 2 {
			t.Errorf("q=中 total = %d, want 2", total)
		}
		requireNoteIDs(t, items, []string{n4.ID, n2.ID})

		items, total, _, _ = list("?q=%20%20") // whitespace only -> no filter
		if total != 3 {
			t.Errorf("whitespace q total = %d, want 3", total)
		}
		requireNoteIDs(t, items, []string{n1.ID, n4.ID, n2.ID})

		_, total, _, _ = list("?q=nomatchterm")
		if total != 0 {
			t.Errorf("q=nomatchterm total = %d, want 0", total)
		}
	})

	t.Run("combined filters", func(t *testing.T) {
		items, total, _, _ := list("?q=%E4%B8%AD%E6%96%87&folder=work/b")
		if total != 1 {
			t.Errorf("q=中文&folder=work/b total = %d, want 1", total)
		}
		requireNoteIDs(t, items, []string{n2.ID})

		items, total, _, _ = list("?q=%E4%B8%AD%E6%96%87&tag=x")
		if total != 1 {
			t.Errorf("q=中文&tag=x total = %d, want 1", total)
		}
		requireNoteIDs(t, items, []string{n4.ID})

		items, total, _, _ = list("?q=%E4%B8%AD%E6%96%87&folder=")
		if total != 1 {
			t.Errorf("q=中文&folder= total = %d, want 1", total)
		}
		requireNoteIDs(t, items, []string{n4.ID})

		items, total, _, _ = list("?q=alpha&tag=y&folder=work/a")
		if total != 1 {
			t.Errorf("q=alpha&tag=y&folder=work/a total = %d, want 1", total)
		}
		requireNoteIDs(t, items, []string{n1.ID})
	})
}

func TestListNotesSearchSpecialCharactersHTTP(t *testing.T) {
	env := newTestEnv(t)
	env.createNote(t, map[string]any{
		"title": "specials",
		"body":  `100% literal_under "quoted" foo*bar (x) AND OR`,
	})
	env.clock.Advance(time.Second)
	n := env.createNote(t, map[string]any{"title": "plain", "body": "nothing special here"})

	for _, q := range []string{"100%25", "%25", "_", "literal_under", "%22quoted%22", "foo*bar", "%28x%29", "AND"} {
		items, total, _, _ := env.listNotes(t, "q="+q)
		if total != 1 || len(items) != 1 || items[0].ID == n.ID {
			t.Errorf("q=%s total=%d items=%d, want the specials note", q, total, len(items))
		}
	}
}

func TestGetNoteHTTP(t *testing.T) {
	env := newTestEnv(t)
	n := env.createNote(t, map[string]any{"title": "get me", "body": "b", "folder": "f", "tags": []string{"t"}})

	rec := env.doAuth(http.MethodGet, "/api/v1/notes/"+n.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	requireJSONContentType(t, rec)
	requireExactNoteKeys(t, rec.Body.Bytes())
	var got store.Note
	decodeJSON(t, rec, &got)
	requireNoteEqual(t, got, n)

	// Uppercase UUID path is normalized.
	rec = env.doAuth(http.MethodGet, "/api/v1/notes/"+strings.ToUpper(n.ID), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("uppercase id status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	decodeJSON(t, rec, &got)
	requireNoteEqual(t, got, n)

	// Cookie auth works for reads.
	cookie := env.login(t)
	rec = env.do(http.MethodGet, "/api/v1/notes/"+n.ID, nil, withCookie(cookie))
	if rec.Code != http.StatusOK {
		t.Errorf("cookie GET note status = %d, want 200", rec.Code)
	}

	// Missing and invalid IDs are 404 JSON.
	for _, id := range []string{
		testUUID(5, 1),
		"abc",
		"123",
		"null",
		"..",
		"0193a1b2c3d47e5f8a9b0c1d2e3f4a5b",
		"0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5g",
		strings.ToUpper(n.ID) + "0",
	} {
		rec := env.doAuth(http.MethodGet, "/api/v1/notes/"+id, nil)
		requireError(t, rec, http.StatusNotFound, codeNotFound)
	}

	// Deleted notes are 404 on REST GET.
	rec = env.doAuth(http.MethodDelete, "/api/v1/notes/"+n.ID+"?base_revision=1", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204", rec.Code)
	}
	rec = env.doAuth(http.MethodGet, "/api/v1/notes/"+n.ID, nil)
	requireError(t, rec, http.StatusNotFound, codeNotFound)
}

func TestUpdateNoteHTTP(t *testing.T) {
	env := newTestEnv(t)
	n := env.createNote(t, map[string]any{
		"title": "orig", "body": "body", "folder": "f", "tags": []string{"a"},
	})
	if n.Revision != 1 {
		t.Fatalf("initial revision = %d", n.Revision)
	}

	// Successful update at T0+1s.
	env.clock.Advance(time.Second)
	rec := env.doAuth(http.MethodPut, "/api/v1/notes/"+n.ID, jsonBody(t, map[string]any{
		"title":         "  new title  ",
		"body":          "new body",
		"folder":        " /f2//g/ ",
		"tags":          []string{" #b ", "b", "c"},
		"base_revision": 1,
		"unknown":       true,
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	requireJSONContentType(t, rec)
	requireExactNoteKeys(t, rec.Body.Bytes())
	var cur store.Note
	decodeJSON(t, rec, &cur)
	want := store.Note{
		ID:        n.ID,
		Title:     "new title",
		Body:      "new body",
		Folder:    "f2/g",
		Tags:      []string{"b", "c"},
		CreatedAt: "2026-12-30T08:00:00.000Z",
		UpdatedAt: "2026-12-30T08:00:01.000Z",
		Revision:  2,
		Deleted:   false,
	}
	requireNoteEqual(t, cur, want)

	// GET sees the update.
	rec = env.doAuth(http.MethodGet, "/api/v1/notes/"+n.ID, nil)
	var got store.Note
	decodeJSON(t, rec, &got)
	requireNoteEqual(t, got, want)

	// No-op with matching base: 200, revision and updated_at unchanged.
	env.clock.Advance(time.Second)
	rec = env.doAuth(http.MethodPut, "/api/v1/notes/"+n.ID, jsonBody(t, map[string]any{
		"title": " new title ", "body": "new body", "folder": "/f2/g/", "tags": []string{"#b", "c", "b"}, "base_revision": 2,
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("noop status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	decodeJSON(t, rec, &got)
	requireNoteEqual(t, got, want)

	// No-op even when base_revision mismatches.
	rec = env.doAuth(http.MethodPut, "/api/v1/notes/"+n.ID, jsonBody(t, map[string]any{
		"title": "new title", "body": "new body", "folder": "f2/g", "tags": []string{"b", "c"}, "base_revision": 1,
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("noop stale base status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	decodeJSON(t, rec, &got)
	requireNoteEqual(t, got, want)

	// Conflict: different content with stale base -> 409 + current.
	env.clock.Advance(time.Second)
	rec = env.doAuth(http.MethodPut, "/api/v1/notes/"+n.ID, jsonBody(t, map[string]any{
		"title": "stale write", "body": "x", "folder": "", "tags": []string{}, "base_revision": 1,
	}))
	conflictNote := requireConflict(t, rec)
	requireNoteEqual(t, conflictNote, want)
	var top map[string]json.RawMessage
	decodeJSON(t, rec, &top)
	if len(top) != 2 {
		t.Errorf("conflict response keys = %v, want error/current only", top)
	}
	// Server state unchanged.
	rec = env.doAuth(http.MethodGet, "/api/v1/notes/"+n.ID, nil)
	decodeJSON(t, rec, &got)
	requireNoteEqual(t, got, want)

	// Future base_revision with different content is also a conflict.
	rec = env.doAuth(http.MethodPut, "/api/v1/notes/"+n.ID, jsonBody(t, map[string]any{
		"title": "future", "body": "x", "folder": "", "tags": []string{}, "base_revision": 99,
	}))
	conflictNote = requireConflict(t, rec)
	requireNoteEqual(t, conflictNote, want)

	// Missing note -> 404.
	rec = env.doAuth(http.MethodPut, "/api/v1/notes/"+testUUID(5, 9), jsonBody(t, map[string]any{
		"title": "x", "body": "", "folder": "", "tags": []string{}, "base_revision": 1,
	}))
	requireError(t, rec, http.StatusNotFound, codeNotFound)

	// Delete at T0+4s -> tombstone revision 3.
	env.clock.Advance(time.Second)
	rec = env.doAuth(http.MethodDelete, "/api/v1/notes/"+n.ID+"?base_revision=2", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	tomb := store.Note{
		ID:        n.ID,
		Title:     "",
		Body:      "",
		Folder:    "",
		Tags:      []string{},
		CreatedAt: "2026-12-30T08:00:00.000Z",
		UpdatedAt: "2026-12-30T08:00:04.000Z",
		Revision:  3,
		Deleted:   true,
	}

	// PUT on a deleted note -> 409 with current tombstone.
	rec = env.doAuth(http.MethodPut, "/api/v1/notes/"+n.ID, jsonBody(t, map[string]any{
		"title": "revive", "body": "x", "folder": "", "tags": []string{}, "base_revision": 3,
	}))
	conflictNote = requireConflict(t, rec)
	requireNoteEqual(t, conflictNote, tomb)
	// PUT on tombstone with base 1 is also 409 with tombstone (deleted wins).
	rec = env.doAuth(http.MethodPut, "/api/v1/notes/"+n.ID, jsonBody(t, map[string]any{
		"title": "revive", "body": "x", "folder": "", "tags": []string{}, "base_revision": 1,
	}))
	conflictNote = requireConflict(t, rec)
	requireNoteEqual(t, conflictNote, tomb)

	// REST still treats the tombstone as not found.
	rec = env.doAuth(http.MethodGet, "/api/v1/notes/"+n.ID, nil)
	requireError(t, rec, http.StatusNotFound, codeNotFound)
}

func TestUpdateNoteValidation(t *testing.T) {
	env := newTestEnv(t)
	n := env.createNote(t, map[string]any{"title": "keep", "body": "b", "folder": "f", "tags": []string{"t"}})

	validBody := func() map[string]any {
		return map[string]any{
			"title": "x", "body": "b", "folder": "f", "tags": []string{"t"}, "base_revision": 1,
		}
	}
	manyTags := make([]string, store.TagsMax+1)
	for i := range manyTags {
		manyTags[i] = "tag-" + strconv.Itoa(i)
	}

	tests := []struct {
		name      string
		mutate    func(m map[string]any)
		wantField string
	}{
		{"missing title", func(m map[string]any) { delete(m, "title") }, "title"},
		{"missing body", func(m map[string]any) { delete(m, "body") }, "body"},
		{"missing folder", func(m map[string]any) { delete(m, "folder") }, "folder"},
		{"missing tags", func(m map[string]any) { delete(m, "tags") }, "tags"},
		{"missing base_revision", func(m map[string]any) { delete(m, "base_revision") }, "base_revision"},
		{"null title", func(m map[string]any) { m["title"] = nil }, "title"},
		{"null body", func(m map[string]any) { m["body"] = nil }, "body"},
		{"null folder", func(m map[string]any) { m["folder"] = nil }, "folder"},
		{"null tags", func(m map[string]any) { m["tags"] = nil }, "tags"},
		{"null base_revision", func(m map[string]any) { m["base_revision"] = nil }, "base_revision"},
		{"title number", func(m map[string]any) { m["title"] = 5 }, "title"},
		{"body array", func(m map[string]any) { m["body"] = []string{"x"} }, "body"},
		{"folder bool", func(m map[string]any) { m["folder"] = false }, "folder"},
		{"tags string", func(m map[string]any) { m["tags"] = "x" }, "tags"},
		{"tags element number", func(m map[string]any) { m["tags"] = []any{"ok", 1} }, "tags"},
		{"base_revision string", func(m map[string]any) { m["base_revision"] = "1" }, "base_revision"},
		{"base_revision float", func(m map[string]any) { m["base_revision"] = 1.5 }, "base_revision"},
		{"base_revision bool", func(m map[string]any) { m["base_revision"] = true }, "base_revision"},
		{"base_revision zero", func(m map[string]any) { m["base_revision"] = 0 }, "base_revision"},
		{"base_revision negative", func(m map[string]any) { m["base_revision"] = -3 }, "base_revision"},
		{"title too long", func(m map[string]any) { m["title"] = strings.Repeat("字", store.TitleMaxChars+1) }, "title"},
		{"body too large", func(m map[string]any) { m["body"] = strings.Repeat("b", store.NoteBodyMaxBytes+1) }, "body"},
		{"folder too long", func(m map[string]any) { m["folder"] = strings.Repeat("f", store.FolderMaxChars+1) }, "folder"},
		{"too many tags", func(m map[string]any) { m["tags"] = manyTags }, "tags"},
		{"tag too long", func(m map[string]any) { m["tags"] = []string{strings.Repeat("t", store.TagMaxChars+1)} }, "tags"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := validBody()
			tt.mutate(m)
			rec := env.doAuth(http.MethodPut, "/api/v1/notes/"+n.ID, jsonBody(t, m))
			requireFieldError(t, rec, tt.wantField)
		})
	}

	// Validation happens before path lookup: invalid UUID + invalid body is
	// a 400 field error, while invalid UUID + valid body is 404.
	rec := env.doAuth(http.MethodPut, "/api/v1/notes/not-a-uuid", jsonBody(t, map[string]any{"body": "only"}))
	requireFieldError(t, rec, "title")
	rec = env.doAuth(http.MethodPut, "/api/v1/notes/not-a-uuid", jsonBody(t, validBody()))
	requireError(t, rec, http.StatusNotFound, codeNotFound)

	// Malformed JSON bodies -> 400 invalid_request.
	for _, body := range []string{"", "{", `{"title":}`, `{"title":"x"} garbage`, `[]`, `null`} {
		rec := env.doAuth(http.MethodPut, "/api/v1/notes/"+n.ID, []byte(body))
		requireError(t, rec, http.StatusBadRequest, codeInvalidRequest)
	}

	// Request body over 4 MiB -> 413 (checked before field validation).
	big := []byte(`{"title":"x","body":"` + strings.Repeat("a", noteRequestBodyLimit) + `"}`)
	rec = env.doAuth(http.MethodPut, "/api/v1/notes/"+n.ID, big)
	requireError(t, rec, http.StatusRequestEntityTooLarge, codePayloadTooLarge)

	// None of the rejected requests modified the note.
	rec = env.doAuth(http.MethodGet, "/api/v1/notes/"+n.ID, nil)
	var got store.Note
	decodeJSON(t, rec, &got)
	requireNoteEqual(t, got, n)
}

func TestDeleteNoteHTTP(t *testing.T) {
	env := newTestEnv(t)
	n := env.createNote(t, map[string]any{"title": "delete me", "body": "b", "folder": "f", "tags": []string{"t"}})

	// base_revision validation happens before path lookup.
	for _, q := range []string{"", "?base_revision=", "?base_revision=abc", "?base_revision=1.5", "?base_revision=0", "?base_revision=-1"} {
		rec := env.doAuth(http.MethodDelete, "/api/v1/notes/"+n.ID+q, nil)
		requireFieldError(t, rec, "base_revision")
		rec = env.doAuth(http.MethodDelete, "/api/v1/notes/not-a-uuid"+q, nil)
		requireFieldError(t, rec, "base_revision")
	}

	// Invalid UUID with valid base -> 404.
	rec := env.doAuth(http.MethodDelete, "/api/v1/notes/not-a-uuid?base_revision=1", nil)
	requireError(t, rec, http.StatusNotFound, codeNotFound)

	// Wrong base on a live note -> 409 with current live note.
	rec = env.doAuth(http.MethodDelete, "/api/v1/notes/"+n.ID+"?base_revision=2", nil)
	conflictNote := requireConflict(t, rec)
	requireNoteEqual(t, conflictNote, n)
	rec = env.doAuth(http.MethodGet, "/api/v1/notes/"+n.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("note disappeared after conflict: status=%d", rec.Code)
	}

	// Successful delete at T0+1s -> 204 with empty body.
	env.clock.Advance(time.Second)
	rec = env.doAuth(http.MethodDelete, "/api/v1/notes/"+n.ID+"?base_revision=1", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("204 response body = %q, want empty", rec.Body.String())
	}

	// REST surface hides the tombstone.
	rec = env.doAuth(http.MethodGet, "/api/v1/notes/"+n.ID, nil)
	requireError(t, rec, http.StatusNotFound, codeNotFound)
	_, total, _, _ := env.listNotes(t, "")
	if total != 0 {
		t.Errorf("list total after delete = %d, want 0", total)
	}
	rec = env.doAuth(http.MethodGet, "/api/v1/facets", nil)
	var facets store.Facets
	decodeJSON(t, rec, &facets)
	if len(facets.Folders) != 0 || len(facets.Tags) != 0 {
		t.Errorf("facets after delete = %+v, want empty", facets)
	}

	// Pull exposes the tombstone snapshot.
	rec = env.doAuth(http.MethodGet, "/api/v1/sync/pull?cursor=1", nil)
	var pull struct {
		Changes []struct {
			Seq  int64      `json:"seq"`
			Note store.Note `json:"note"`
		} `json:"changes"`
		NextCursor int64 `json:"next_cursor"`
		HasMore    bool  `json:"has_more"`
		LatestSeq  int64 `json:"latest_seq"`
	}
	decodeJSON(t, rec, &pull)
	if len(pull.Changes) != 1 || pull.Changes[0].Seq != 2 {
		t.Fatalf("pull changes = %+v", pull.Changes)
	}
	tomb := pull.Changes[0].Note
	if !tomb.Deleted || tomb.ID != n.ID || tomb.Revision != 2 {
		t.Errorf("tombstone = %+v", tomb)
	}
	if tomb.Title != "" || tomb.Body != "" || tomb.Folder != "" || tomb.Tags == nil || len(tomb.Tags) != 0 {
		t.Errorf("tombstone content not cleared: %+v", tomb)
	}
	if tomb.CreatedAt != "2026-12-30T08:00:00.000Z" || tomb.UpdatedAt != "2026-12-30T08:00:01.000Z" {
		t.Errorf("tombstone timestamps = %q / %q", tomb.CreatedAt, tomb.UpdatedAt)
	}

	// Delete is idempotent on a tombstone regardless of base_revision.
	for _, base := range []int64{1, 2, 99} {
		rec = env.doAuth(http.MethodDelete, "/api/v1/notes/"+n.ID+"?base_revision="+strconv.FormatInt(base, 10), nil)
		if rec.Code != http.StatusNoContent {
			t.Errorf("repeat delete base=%d status = %d, want 204; body=%s", base, rec.Code, rec.Body.String())
		}
		// Invalid base still fails validation even on a tombstone.
		rec = env.doAuth(http.MethodDelete, "/api/v1/notes/"+n.ID+"?base_revision=0", nil)
		requireFieldError(t, rec, "base_revision")
	}
	// No extra changes were appended.
	rec = env.doAuth(http.MethodGet, "/api/v1/sync/pull", nil)
	decodeJSON(t, rec, &pull)
	if len(pull.Changes) != 2 || pull.LatestSeq != 2 {
		t.Errorf("changes after idempotent deletes: len=%d latest=%d, want 2/2", len(pull.Changes), pull.LatestSeq)
	}

	// Missing note -> 404.
	rec = env.doAuth(http.MethodDelete, "/api/v1/notes/"+testUUID(6, 7)+"?base_revision=1", nil)
	requireError(t, rec, http.StatusNotFound, codeNotFound)

	// Uppercase UUID path is normalized.
	m := env.createNote(t, map[string]any{"title": "upper"})
	env.clock.Advance(time.Second)
	rec = env.doAuth(http.MethodDelete, "/api/v1/notes/"+strings.ToUpper(m.ID)+"?base_revision=1", nil)
	if rec.Code != http.StatusNoContent {
		t.Errorf("uppercase path delete status = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
}

func TestFacetsHTTP(t *testing.T) {
	env := newTestEnv(t)

	rec := env.doAuth(http.MethodGet, "/api/v1/facets", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	requireJSONContentType(t, rec)
	if !strings.Contains(rec.Body.String(), `"folders":[]`) || !strings.Contains(rec.Body.String(), `"tags":[]`) {
		t.Errorf("empty facets must use empty arrays: %s", rec.Body.String())
	}
	var top map[string]json.RawMessage
	decodeJSON(t, rec, &top)
	if len(top) != 2 {
		t.Errorf("facets keys = %v, want folders/tags only", top)
	}

	env.createNote(t, map[string]any{"title": "a", "folder": "reading/rust", "tags": []string{"book", "rust"}})
	env.createNote(t, map[string]any{"title": "b", "folder": "work/项目A", "tags": []string{"rust", "work"}})
	env.createNote(t, map[string]any{"title": "c", "folder": "reading/rust", "tags": []string{"book"}})
	env.createNote(t, map[string]any{"title": "d", "folder": "", "tags": []string{"work"}})
	env.createNote(t, map[string]any{"title": "f", "folder": "zz", "tags": []string{"Zebra"}})
	e := env.createNote(t, map[string]any{"title": "e", "folder": "del/folder", "tags": []string{"gone"}})
	rec = env.doAuth(http.MethodDelete, "/api/v1/notes/"+e.ID+"?base_revision=1", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete e status = %d", rec.Code)
	}

	rec = env.doAuth(http.MethodGet, "/api/v1/facets", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	requireJSONContentType(t, rec)
	var facets store.Facets
	decodeJSON(t, rec, &facets)
	wantFolders := []store.Facet{
		{Name: "reading/rust", Count: 2},
		{Name: "work/项目A", Count: 1},
		{Name: "zz", Count: 1},
	}
	wantTags := []store.Facet{
		{Name: "Zebra", Count: 1},
		{Name: "book", Count: 2},
		{Name: "rust", Count: 2},
		{Name: "work", Count: 2},
	}
	if len(facets.Folders) != len(wantFolders) {
		t.Errorf("folders = %+v, want %+v", facets.Folders, wantFolders)
	} else {
		for i := range wantFolders {
			if facets.Folders[i] != wantFolders[i] {
				t.Errorf("folders[%d] = %+v, want %+v", i, facets.Folders[i], wantFolders[i])
			}
		}
	}
	if len(facets.Tags) != len(wantTags) {
		t.Errorf("tags = %+v, want %+v", facets.Tags, wantTags)
	} else {
		for i := range wantTags {
			if facets.Tags[i] != wantTags[i] {
				t.Errorf("tags[%d] = %+v, want %+v", i, facets.Tags[i], wantTags[i])
			}
		}
	}
}

func TestSyncBootstrapHTTP(t *testing.T) {
	env := newTestEnv(t)

	rec := env.doAuth(http.MethodGet, "/api/v1/sync/bootstrap", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	requireJSONContentType(t, rec)
	if !strings.Contains(rec.Body.String(), `"notes":[]`) {
		t.Errorf("empty bootstrap notes must be []: %s", rec.Body.String())
	}
	var top map[string]json.RawMessage
	decodeJSON(t, rec, &top)
	if len(top) != 3 {
		t.Errorf("bootstrap keys = %v, want cursor/server_time/notes", top)
	}
	var resp struct {
		Cursor     int64        `json:"cursor"`
		ServerTime string       `json:"server_time"`
		Notes      []store.Note `json:"notes"`
	}
	decodeJSON(t, rec, &resp)
	if resp.Cursor != 0 || resp.ServerTime != "2026-12-30T08:00:00.000Z" || resp.Notes == nil || len(resp.Notes) != 0 {
		t.Errorf("empty bootstrap = %+v", resp)
	}

	n1 := env.createNote(t, map[string]any{"title": "one", "body": "b1", "folder": "f", "tags": []string{"t"}})
	env.clock.Advance(time.Second)
	n2 := env.createNote(t, map[string]any{"title": "two"})
	env.clock.Advance(time.Second)
	rec = env.doAuth(http.MethodPut, "/api/v1/notes/"+n1.ID, jsonBody(t, map[string]any{
		"title": "one v2", "body": "b1v2", "folder": "f", "tags": []string{"t"}, "base_revision": 1,
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("update n1 status = %d", rec.Code)
	}
	var n1v2 store.Note
	decodeJSON(t, rec, &n1v2)
	env.clock.Advance(time.Second)
	rec = env.doAuth(http.MethodDelete, "/api/v1/notes/"+n2.ID+"?base_revision=1", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete n2 status = %d", rec.Code)
	}
	env.clock.Advance(time.Second)

	rec = env.doAuth(http.MethodGet, "/api/v1/sync/bootstrap", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	decodeJSON(t, rec, &resp)
	if resp.Cursor != 4 {
		t.Errorf("cursor = %d, want 4 (latest_seq at snapshot)", resp.Cursor)
	}
	if resp.ServerTime != "2026-12-30T08:00:04.000Z" {
		t.Errorf("server_time = %q", resp.ServerTime)
	}
	if len(resp.Notes) != 1 {
		t.Fatalf("bootstrap notes = %d, want 1 live note: %+v", len(resp.Notes), resp.Notes)
	}
	requireNoteEqual(t, resp.Notes[0], n1v2)
	if resp.Notes[0].Deleted {
		t.Errorf("bootstrap returned a tombstone")
	}

	// Cookie auth works for bootstrap.
	cookie := env.login(t)
	rec = env.do(http.MethodGet, "/api/v1/sync/bootstrap", nil, withCookie(cookie))
	if rec.Code != http.StatusOK {
		t.Errorf("cookie bootstrap status = %d, want 200", rec.Code)
	}
}

type syncPullResp struct {
	Changes    []syncPullChange `json:"changes"`
	NextCursor int64            `json:"next_cursor"`
	HasMore    bool             `json:"has_more"`
	LatestSeq  int64            `json:"latest_seq"`
	ServerTime string           `json:"server_time"`
}

type syncPullChange struct {
	Seq  int64      `json:"seq"`
	Note store.Note `json:"note"`
}

func (e *testEnv) pull(t *testing.T, query string) (*httptest.ResponseRecorder, syncPullResp) {
	t.Helper()
	target := "/api/v1/sync/pull"
	if query != "" {
		target += "?" + query
	}
	rec := e.doAuth(http.MethodGet, target, nil)
	var resp syncPullResp
	if rec.Code == http.StatusOK {
		decodeJSON(t, rec, &resp)
	}
	return rec, resp
}

func TestSyncPullHTTP(t *testing.T) {
	env := newTestEnv(t)

	// Empty server.
	rec, resp := env.pull(t, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	requireJSONContentType(t, rec)
	if !strings.Contains(rec.Body.String(), `"changes":[]`) {
		t.Errorf("empty pull changes must be []: %s", rec.Body.String())
	}
	var top map[string]json.RawMessage
	decodeJSON(t, rec, &top)
	if len(top) != 5 {
		t.Errorf("pull keys = %v, want changes/next_cursor/has_more/latest_seq/server_time", top)
	}
	if resp.Changes == nil || len(resp.Changes) != 0 || resp.NextCursor != 0 || resp.HasMore || resp.LatestSeq != 0 {
		t.Errorf("empty pull = %+v", resp)
	}
	if resp.ServerTime != "2026-12-30T08:00:00.000Z" {
		t.Errorf("server_time = %q", resp.ServerTime)
	}
	if !strings.Contains(rec.Body.String(), `"next_cursor":0`) {
		t.Errorf("next_cursor on empty page must equal request cursor 0: %s", rec.Body.String())
	}

	// Cursor ahead on empty server.
	rec, _ = env.pull(t, "cursor=1")
	envl := requireError(t, rec, http.StatusConflict, codeCursorInvalid)
	if got := detailInt(t, envl, "latest_seq"); got != 0 {
		t.Errorf("details.latest_seq = %d, want 0", got)
	}

	// Query validation.
	for _, q := range []string{"cursor=-1", "cursor=abc", "cursor=1.5", "cursor=%20abc%20"} {
		rec, _ := env.pull(t, q)
		requireFieldError(t, rec, "cursor")
	}
	for _, q := range []string{"limit=0", "limit=501", "limit=-1", "limit=abc", "limit=1.5"} {
		rec, _ := env.pull(t, q)
		requireFieldError(t, rec, "limit")
	}
	for _, q := range []string{"cursor=0&limit=500", "cursor=0&limit=1", "cursor=&limit=&unknown=1"} {
		rec, _ := env.pull(t, q)
		if rec.Code != http.StatusOK {
			t.Errorf("pull?%s status = %d, want 200; body=%s", q, rec.Code, rec.Body.String())
		}
	}

	// Seed 4 changes: create rev1, update rev2, create2 rev1, delete2 rev2.
	id1 := "0193a1b2-c3d4-7e5f-8a9b-300000000001"
	id2 := "0193a1b2-c3d4-7e5f-8a9b-300000000002"
	rec = env.push(t, pushOp(testUUID(10, 1), id1, 0, false, "orig", "body", "f", []string{"t"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("seed create status = %d; body=%s", rec.Code, rec.Body.String())
	}
	env.clock.Advance(time.Second)
	rec = env.push(t, pushOp(testUUID(10, 2), id1, 1, false, "updated", "body2", "f", []string{}))
	if rec.Code != http.StatusOK {
		t.Fatalf("seed update status = %d; body=%s", rec.Code, rec.Body.String())
	}
	env.clock.Advance(time.Second)
	rec = env.push(t, pushOp(testUUID(10, 3), id2, 0, false, "second", "b", "", []string{}))
	if rec.Code != http.StatusOK {
		t.Fatalf("seed create2 status = %d; body=%s", rec.Code, rec.Body.String())
	}
	env.clock.Advance(time.Second)
	rec = env.push(t, pushDeleteOp(testUUID(10, 4), id2, 1))
	if rec.Code != http.StatusOK {
		t.Fatalf("seed delete status = %d; body=%s", rec.Code, rec.Body.String())
	}
	env.clock.Advance(time.Second)

	// Default pull gets all four in ascending seq order.
	rec, resp = env.pull(t, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("pull status = %d; body=%s", rec.Code, rec.Body.String())
	}
	if len(resp.Changes) != 4 {
		t.Fatalf("changes = %d, want 4", len(resp.Changes))
	}
	for i, ch := range resp.Changes {
		if ch.Seq != int64(i+1) {
			t.Errorf("change[%d].seq = %d, want %d", i, ch.Seq, i+1)
		}
	}
	if resp.NextCursor != 4 || resp.HasMore || resp.LatestSeq != 4 {
		t.Errorf("next/has_more/latest = %d/%v/%d, want 4/false/4", resp.NextCursor, resp.HasMore, resp.LatestSeq)
	}
	if resp.ServerTime != "2026-12-30T08:00:04.000Z" {
		t.Errorf("server_time = %q", resp.ServerTime)
	}
	// Each change object has exactly seq and note.
	var rawTop map[string]json.RawMessage
	decodeJSON(t, rec, &rawTop)
	var rawList []map[string]json.RawMessage
	if err := json.Unmarshal(rawTop["changes"], &rawList); err != nil {
		t.Fatalf("decode raw changes: %v", err)
	}
	if len(rawList) != 4 || len(rawList[0]) != 2 {
		t.Errorf("change object keys = %v, want seq/note only", rawList)
	}
	if _, ok := rawList[0]["seq"]; !ok {
		t.Errorf("change missing seq")
	}
	if _, ok := rawList[0]["note"]; !ok {
		t.Errorf("change missing note")
	}

	if resp.Changes[0].Note.Revision != 1 || resp.Changes[0].Note.Title != "orig" {
		t.Errorf("change[0] = %+v", resp.Changes[0].Note)
	}
	if resp.Changes[1].Note.Revision != 2 || resp.Changes[1].Note.Title != "updated" {
		t.Errorf("change[1] = %+v", resp.Changes[1].Note)
	}
	if resp.Changes[2].Note.ID != id2 || resp.Changes[2].Note.Revision != 1 || resp.Changes[2].Note.Title != "second" {
		t.Errorf("change[2] = %+v", resp.Changes[2].Note)
	}
	tomb := resp.Changes[3].Note
	if !tomb.Deleted || tomb.ID != id2 || tomb.Revision != 2 || tomb.Title != "" || tomb.Body != "" || tomb.Folder != "" || tomb.Tags == nil || len(tomb.Tags) != 0 {
		t.Errorf("change[3] tombstone = %+v", tomb)
	}

	// Pagination.
	rec, resp = env.pull(t, "cursor=0&limit=2")
	if rec.Code != http.StatusOK || len(resp.Changes) != 2 || resp.NextCursor != 2 || !resp.HasMore || resp.LatestSeq != 4 {
		t.Errorf("page1: status=%d len=%d next=%d more=%v latest=%d", rec.Code, len(resp.Changes), resp.NextCursor, resp.HasMore, resp.LatestSeq)
	}
	if len(resp.Changes) == 2 && (resp.Changes[0].Seq != 1 || resp.Changes[1].Seq != 2) {
		t.Errorf("page1 seqs = %d,%d", resp.Changes[0].Seq, resp.Changes[1].Seq)
	}
	rec, resp = env.pull(t, "cursor=2&limit=2")
	if rec.Code != http.StatusOK || len(resp.Changes) != 2 || resp.NextCursor != 4 || resp.HasMore {
		t.Errorf("page2: status=%d len=%d next=%d more=%v", rec.Code, len(resp.Changes), resp.NextCursor, resp.HasMore)
	}
	if len(resp.Changes) == 2 && (resp.Changes[0].Seq != 3 || resp.Changes[1].Seq != 4) {
		t.Errorf("page2 seqs = %d,%d", resp.Changes[0].Seq, resp.Changes[1].Seq)
	}
	rec, resp = env.pull(t, "cursor=2&limit=1")
	if rec.Code != http.StatusOK || len(resp.Changes) != 1 || resp.Changes[0].Seq != 3 || resp.NextCursor != 3 || !resp.HasMore {
		t.Errorf("limit1 page: %+v", resp)
	}
	rec, resp = env.pull(t, "cursor=4")
	if rec.Code != http.StatusOK || resp.Changes == nil || len(resp.Changes) != 0 || resp.NextCursor != 4 || resp.HasMore || resp.LatestSeq != 4 {
		t.Errorf("cursor at latest: status=%d resp=%+v", rec.Code, resp)
	}
	if !strings.Contains(rec.Body.String(), `"changes":[]`) {
		t.Errorf("empty page changes must serialize as []: %s", rec.Body.String())
	}

	// Cursor ahead of latest_seq.
	for _, cur := range []int{5, 100} {
		rec, _ = env.pull(t, "cursor="+strconv.Itoa(cur))
		envl = requireError(t, rec, http.StatusConflict, codeCursorInvalid)
		if got := detailInt(t, envl, "latest_seq"); got != 4 {
			t.Errorf("details.latest_seq = %d, want 4", got)
		}
		if len(envl.Current) != 0 {
			t.Errorf("cursor_invalid must not include current")
		}
	}

	// Cookie auth works for pull.
	cookie := env.login(t)
	rec = env.do(http.MethodGet, "/api/v1/sync/pull?cursor=0&limit=1", nil, withCookie(cookie))
	if rec.Code != http.StatusOK {
		t.Errorf("cookie pull status = %d, want 200", rec.Code)
	}
}

func TestSyncPushHTTP(t *testing.T) {
	env := newTestEnv(t)

	op1 := testUUID(11, 1)
	note1 := testUUID(12, 1)

	// 1. Create via push with messy content and unknown fields.
	rec := env.push(t, map[string]any{
		"op_id":         strings.ToUpper(op1),
		"note_id":       strings.ToUpper(note1),
		"base_revision": 0,
		"deleted":       false,
		"title":         "  Push 创建  ",
		"body":          "push body",
		"folder":        " /a//b/ ",
		"tags":          []string{" #t ", "t", "u", ""},
		"unknown":       123,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create push status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	requireJSONContentType(t, rec)
	resp := decodePushResp(t, rec)
	if len(resp.Results) != 1 {
		t.Fatalf("results = %d", len(resp.Results))
	}
	r := resp.Results[0]
	if r.OpID != op1 || r.NoteID != note1 || r.Status != "applied" || r.Note == nil {
		t.Fatalf("result = %+v", r)
	}
	if r.Note.ID != note1 || r.Note.Title != "Push 创建" || r.Note.Body != "push body" || r.Note.Folder != "a/b" {
		t.Errorf("created note = %+v", r.Note)
	}
	if len(r.Note.Tags) != 2 || r.Note.Tags[0] != "t" || r.Note.Tags[1] != "u" {
		t.Errorf("created tags = %v", r.Note.Tags)
	}
	if r.Note.Revision != 1 || r.Note.Deleted {
		t.Errorf("created rev/deleted = %d/%v", r.Note.Revision, r.Note.Deleted)
	}
	if r.Note.CreatedAt != "2026-12-30T08:00:00.000Z" || r.Note.UpdatedAt != "2026-12-30T08:00:00.000Z" {
		t.Errorf("created timestamps = %q / %q", r.Note.CreatedAt, r.Note.UpdatedAt)
	}
	if resp.LatestSeq != 1 || resp.ServerTime != "2026-12-30T08:00:00.000Z" {
		t.Errorf("latest_seq/server_time = %d/%q", resp.LatestSeq, resp.ServerTime)
	}

	// Result object has exactly the four documented keys.
	var rawTop map[string]json.RawMessage
	decodeJSON(t, rec, &rawTop)
	var rawResults []map[string]json.RawMessage
	if err := json.Unmarshal(rawTop["results"], &rawResults); err != nil {
		t.Fatalf("decode raw results: %v", err)
	}
	if len(rawResults[0]) != 4 {
		t.Errorf("result keys = %v, want op_id/note_id/status/note", rawResults[0])
	}
	for _, k := range []string{"op_id", "note_id", "status", "note"} {
		if _, ok := rawResults[0][k]; !ok {
			t.Errorf("result missing key %q", k)
		}
	}

	// REST can read the pushed note (uppercase path works too).
	rec = env.doAuth(http.MethodGet, "/api/v1/notes/"+strings.ToUpper(note1), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET pushed note status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var got store.Note
	decodeJSON(t, rec, &got)
	requireNoteEqual(t, got, *r.Note)

	// 2. Update base 1 -> rev 2.
	env.clock.Advance(time.Second)
	rec = env.push(t, pushOp(testUUID(11, 2), note1, 1, false, "v2", "body2", "c", []string{"z"}))
	resp = decodePushResp(t, rec)
	r = resp.Results[0]
	if r.Status != "applied" || r.Note == nil || r.Note.Revision != 2 || r.Note.Title != "v2" {
		t.Fatalf("update result = %+v", r)
	}
	if r.Note.UpdatedAt != "2026-12-30T08:00:01.000Z" || resp.LatestSeq != 2 {
		t.Errorf("update timestamps/latest = %q/%d", r.Note.UpdatedAt, resp.LatestSeq)
	}
	v2 := *r.Note

	// 3. Stale update -> HTTP 200, status conflict, note = current state.
	env.clock.Advance(time.Second)
	rec = env.push(t, pushOp(testUUID(11, 3), note1, 1, false, "stale", "x", "", []string{}))
	resp = decodePushResp(t, rec)
	r = resp.Results[0]
	if r.Status != "conflict" || r.Note == nil {
		t.Fatalf("stale update result = %+v", r)
	}
	requireNoteEqual(t, *r.Note, v2)
	if resp.LatestSeq != 2 {
		t.Errorf("conflict changed latest_seq: %d", resp.LatestSeq)
	}

	// 4. Delete a missing note -> status conflict with note null.
	rec = env.push(t, pushDeleteOp(testUUID(11, 4), testUUID(12, 99), 1))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete missing push status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	resp = decodePushResp(t, rec)
	r = resp.Results[0]
	if r.Status != "conflict" || r.Note != nil {
		t.Errorf("delete missing result = %+v", r)
	}
	decodeJSON(t, rec, &rawTop)
	if err := json.Unmarshal(rawTop["results"], &rawResults); err != nil {
		t.Fatalf("decode raw results: %v", err)
	}
	if string(rawResults[0]["note"]) != "null" {
		t.Errorf("conflict note must be explicit null, got %s", rawResults[0]["note"])
	}
	if len(rawResults[0]) != 4 {
		t.Errorf("conflict result keys = %v, want op_id/note_id/status/note", rawResults[0])
	}

	// 5. Delete the existing note rev 2 -> tombstone rev 3.
	rec = env.push(t, pushDeleteOp(testUUID(11, 5), note1, 2))
	resp = decodePushResp(t, rec)
	r = resp.Results[0]
	if r.Status != "applied" || r.Note == nil || !r.Note.Deleted || r.Note.Revision != 3 {
		t.Fatalf("delete result = %+v note=%+v", r, r.Note)
	}
	tomb := *r.Note
	if tomb.Title != "" || tomb.Body != "" || tomb.Folder != "" || tomb.Tags == nil || len(tomb.Tags) != 0 {
		t.Errorf("tombstone content not cleared: %+v", tomb)
	}
	if tomb.CreatedAt != "2026-12-30T08:00:00.000Z" || tomb.UpdatedAt != "2026-12-30T08:00:02.000Z" || resp.LatestSeq != 3 {
		t.Errorf("tombstone timestamps/latest = %q/%q/%d", tomb.CreatedAt, tomb.UpdatedAt, resp.LatestSeq)
	}

	// 6. All-conflict batch still returns 200.
	rec = env.push(t,
		pushOp(testUUID(11, 6), note1, 1, false, "way stale", "x", "", []string{}),
		pushDeleteOp(testUUID(11, 7), testUUID(12, 98), 1),
	)
	resp = decodePushResp(t, rec)
	if len(resp.Results) != 2 {
		t.Fatalf("all-conflict results = %d", len(resp.Results))
	}
	if resp.Results[0].Status != "conflict" || resp.Results[1].Status != "conflict" {
		t.Errorf("all-conflict statuses = %s, %s", resp.Results[0].Status, resp.Results[1].Status)
	}
	if resp.Results[0].Note == nil || !resp.Results[0].Note.Deleted || resp.Results[0].Note.Revision != 3 {
		t.Errorf("update tombstone conflict note = %+v", resp.Results[0].Note)
	}
	if resp.Results[1].Note != nil {
		t.Errorf("missing delete conflict note = %+v, want nil", resp.Results[1].Note)
	}
	if resp.LatestSeq != 3 {
		t.Errorf("all-conflict latest_seq = %d, want 3", resp.LatestSeq)
	}

	// 7. Idempotent replay of op1 returns the original rev1 snapshot.
	rec = env.push(t, pushOp(op1, note1, 0, false, "different payload is ignored", "ignored", "", []string{}))
	resp = decodePushResp(t, rec)
	r = resp.Results[0]
	if r.OpID != op1 || r.NoteID != note1 || r.Status != "applied" || r.Note == nil {
		t.Fatalf("replay result = %+v", r)
	}
	if r.Note.Revision != 1 || r.Note.Title != "Push 创建" || r.Note.Deleted {
		t.Errorf("replay returned %+v, want original rev1 snapshot", r.Note)
	}
	if resp.LatestSeq != 3 {
		t.Errorf("replay latest_seq = %d, want 3", resp.LatestSeq)
	}
	// Replaying the delete op returns the stored tombstone.
	rec = env.push(t, pushDeleteOp(testUUID(11, 5), note1, 2))
	resp = decodePushResp(t, rec)
	if rr := resp.Results[0]; rr.Note == nil || !rr.Note.Deleted || rr.Note.Revision != 3 {
		t.Errorf("replay delete = %+v", rr)
	}

	// 8. Mixed batch on distinct notes: create A and B, then update A + create C.
	noteA := testUUID(12, 10)
	noteB := testUUID(12, 11)
	noteC := testUUID(12, 12)
	env.clock.Advance(time.Second)
	rec = env.push(t,
		pushOp(testUUID(11, 10), noteA, 0, false, "A", "a", "", []string{}),
		pushOp(testUUID(11, 11), noteB, 0, false, "B", "b", "", []string{}),
	)
	resp = decodePushResp(t, rec)
	if len(resp.Results) != 2 || resp.LatestSeq != 5 {
		t.Fatalf("batch create: len=%d latest=%d", len(resp.Results), resp.LatestSeq)
	}
	if resp.Results[0].NoteID != noteA || resp.Results[1].NoteID != noteB {
		t.Errorf("batch create order = %s, %s", resp.Results[0].NoteID, resp.Results[1].NoteID)
	}
	if resp.Results[0].OpID != testUUID(11, 10) || resp.Results[1].OpID != testUUID(11, 11) {
		t.Errorf("batch create op order = %s, %s", resp.Results[0].OpID, resp.Results[1].OpID)
	}
	if resp.Results[0].Status != "applied" || resp.Results[1].Status != "applied" {
		t.Errorf("batch create statuses = %s, %s", resp.Results[0].Status, resp.Results[1].Status)
	}
	if resp.ServerTime != "2026-12-30T08:00:03.000Z" {
		t.Errorf("batch server_time = %q", resp.ServerTime)
	}
	env.clock.Advance(time.Second)
	rec = env.push(t,
		pushOp(testUUID(11, 12), noteA, 1, false, "A v2", "a2", "", []string{}),
		pushOp(testUUID(11, 13), noteC, 0, false, "C", "c", "", []string{}),
	)
	resp = decodePushResp(t, rec)
	if len(resp.Results) != 2 || resp.Results[0].Note.Revision != 2 || resp.Results[1].Note.Revision != 1 {
		t.Fatalf("second batch = %+v", resp.Results)
	}
	if resp.LatestSeq != 7 {
		t.Errorf("latest_seq after second batch = %d, want 7", resp.LatestSeq)
	}

	// Pull reflects exactly the applied changes: 3 + 4 = 7 rows, no duplicates
	// from replays or conflicts.
	_, pull := env.pull(t, "cursor=0&limit=500")
	if len(pull.Changes) != 7 || pull.LatestSeq != 7 {
		t.Errorf("pull after push HTTP: len=%d latest=%d, want 7/7", len(pull.Changes), pull.LatestSeq)
	}

	// 9. Cookie + CSRF header works for push.
	cookie := env.login(t)
	pushBody := jsonBody(t, map[string]any{"ops": []map[string]any{
		pushOp(testUUID(11, 20), testUUID(12, 20), 0, false, "via cookie", "b", "", []string{}),
	}})
	rec = env.do(http.MethodPost, "/api/v1/sync/push", pushBody, withCookie(cookie), withHeader(csrfHeaderName, "1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("cookie push status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	resp = decodePushResp(t, rec)
	if resp.Results[0].Status != "applied" || resp.LatestSeq != 8 {
		t.Errorf("cookie push = %+v", resp)
	}
}

func TestSyncPushDeletedOpIgnoresContent(t *testing.T) {
	env := newTestEnv(t)
	note := env.createNote(t, map[string]any{"title": "live", "body": "b"})

	// A delete op may carry invalid content field types: they are ignored.
	rec := env.push(t, map[string]any{
		"op_id":         testUUID(13, 1),
		"note_id":       note.ID,
		"base_revision": 1,
		"deleted":       true,
		"title":         123,
		"body":          []string{"ignored"},
		"folder":        false,
		"tags":          "ignored",
	})
	resp := decodePushResp(t, rec)
	r := resp.Results[0]
	if r.Status != "applied" || r.Note == nil || !r.Note.Deleted || r.Note.Revision != 2 {
		t.Fatalf("deleted op result = %+v note=%+v", r, r.Note)
	}
	if r.Note.Title != "" || r.Note.Body != "" || r.Note.Folder != "" || len(r.Note.Tags) != 0 {
		t.Errorf("tombstone content = %+v", r.Note)
	}

	// A delete op without any content fields is valid as well.
	note2 := env.createNote(t, map[string]any{"title": "live2"})
	rec = env.push(t, pushDeleteOp(testUUID(13, 2), note2.ID, 1))
	resp = decodePushResp(t, rec)
	if r := resp.Results[0]; r.Status != "applied" || r.Note == nil || !r.Note.Deleted || r.Note.Revision != 2 {
		t.Errorf("minimal delete op result = %+v", r)
	}
}

func TestSyncPushValidation(t *testing.T) {
	expectOpsValidation := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		envl := requireError(t, rec, http.StatusBadRequest, codeValidationFailed)
		if got := detailString(t, envl, "field"); got != "ops" {
			t.Errorf("details.field = %q, want ops", got)
		}
		if _, ok := envl.Error.Details["index"]; ok {
			t.Errorf("ops-level error must not include details.index: %v", envl.Error.Details)
		}
	}
	expectOpValidation := func(t *testing.T, rec *httptest.ResponseRecorder, wantIndex int, wantField string) {
		t.Helper()
		envl := requireError(t, rec, http.StatusBadRequest, codeValidationFailed)
		if got := detailInt(t, envl, "index"); got != wantIndex {
			t.Errorf("details.index = %d, want %d; body=%s", got, wantIndex, rec.Body.String())
		}
		if got := detailString(t, envl, "field"); got != wantField {
			t.Errorf("details.field = %q, want %q; body=%s", got, wantField, rec.Body.String())
		}
	}

	tooMany := make([]map[string]any, 0, 101)
	for i := 0; i < 101; i++ {
		tooMany = append(tooMany, pushOp(testUUID(14, i), testUUID(15, i), 0, false, "t", "", "", []string{}))
	}
	maxInRange := make([]map[string]any, 0, 100)
	for i := 0; i < 100; i++ {
		maxInRange = append(maxInRange, pushOp(testUUID(14, i), testUUID(15, i), 0, false, "t", "", "", []string{}))
	}

	t.Run("ops-level errors", func(t *testing.T) {
		env := newTestEnv(t)
		bodies := []string{
			`{}`,
			`{"ops":null}`,
			`{"ops":{}}`,
			`{"ops":"x"}`,
			`{"ops":[]}`,
		}
		for _, body := range bodies {
			rec := env.doAuth(http.MethodPost, "/api/v1/sync/push", []byte(body))
			expectOpsValidation(t, rec)
		}
		rec := env.doAuth(http.MethodPost, "/api/v1/sync/push", jsonBody(t, map[string]any{"ops": tooMany}))
		expectOpsValidation(t, rec)

		// Exactly 100 ops is accepted.
		rec = env.doAuth(http.MethodPost, "/api/v1/sync/push", jsonBody(t, map[string]any{"ops": maxInRange}))
		if rec.Code != http.StatusOK {
			t.Errorf("100 ops status = %d, want 200; body prefix=%s", rec.Code, truncate(rec.Body.String(), 300))
		}
	})

	t.Run("per-op validation errors", func(t *testing.T) {
		env := newTestEnv(t)
		base := func() map[string]any {
			return pushOp(testUUID(16, 1), testUUID(17, 1), 1, false, "title", "body", "folder", []string{"tag"})
		}
		tests := []struct {
			name      string
			ops       []any
			wantIndex int
			wantField string
		}{
			{"op number", []any{42}, 0, "ops[0]"},
			{"op null", []any{nil}, 0, "ops[0]"},
			{"op array", []any{[]any{}}, 0, "ops[0]"},
			{"op string", []any{"x"}, 0, "ops[0]"},
			{"missing op_id", []any{without(base(), "op_id")}, 0, "ops[0].op_id"},
			{"null op_id", []any{withValue(base(), "op_id", nil)}, 0, "ops[0].op_id"},
			{"numeric op_id", []any{withValue(base(), "op_id", 12)}, 0, "ops[0].op_id"},
			{"invalid op_id", []any{withValue(base(), "op_id", "abc")}, 0, "ops[0].op_id"},
			{"op_id without hyphens", []any{withValue(base(), "op_id", "0193a1b2c3d47e5f8a9b0c1d2e3f4a5b")}, 0, "ops[0].op_id"},
			{"missing note_id", []any{without(base(), "note_id")}, 0, "ops[0].note_id"},
			{"null note_id", []any{withValue(base(), "note_id", nil)}, 0, "ops[0].note_id"},
			{"invalid note_id", []any{withValue(base(), "note_id", "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5")}, 0, "ops[0].note_id"},
			{"missing base_revision", []any{without(base(), "base_revision")}, 0, "ops[0].base_revision"},
			{"null base_revision", []any{withValue(base(), "base_revision", nil)}, 0, "ops[0].base_revision"},
			{"string base_revision", []any{withValue(base(), "base_revision", "1")}, 0, "ops[0].base_revision"},
			{"float base_revision", []any{withValue(base(), "base_revision", 1.5)}, 0, "ops[0].base_revision"},
			{"negative base_revision", []any{withValue(base(), "base_revision", -1)}, 0, "ops[0].base_revision"},
			{"missing deleted", []any{without(base(), "deleted")}, 0, "ops[0].deleted"},
			{"null deleted", []any{withValue(base(), "deleted", nil)}, 0, "ops[0].deleted"},
			{"string deleted", []any{withValue(base(), "deleted", "false")}, 0, "ops[0].deleted"},
			{"base 0 deleted true", []any{pushDeleteOp(testUUID(16, 1), testUUID(17, 1), 0)}, 0, "ops[0].deleted"},
			{"missing title", []any{without(base(), "title")}, 0, "ops[0].title"},
			{"null title", []any{withValue(base(), "title", nil)}, 0, "ops[0].title"},
			{"numeric title", []any{withValue(base(), "title", 5)}, 0, "ops[0].title"},
			{"missing body", []any{without(base(), "body")}, 0, "ops[0].body"},
			{"numeric body", []any{withValue(base(), "body", 5)}, 0, "ops[0].body"},
			{"missing folder", []any{without(base(), "folder")}, 0, "ops[0].folder"},
			{"bool folder", []any{withValue(base(), "folder", false)}, 0, "ops[0].folder"},
			{"missing tags", []any{without(base(), "tags")}, 0, "ops[0].tags"},
			{"null tags", []any{withValue(base(), "tags", nil)}, 0, "ops[0].tags"},
			{"string tags", []any{withValue(base(), "tags", "x")}, 0, "ops[0].tags"},
			{"tags numeric element", []any{withValue(base(), "tags", []any{"ok", 1})}, 0, "ops[0].tags"},
			{"tags null element", []any{withValue(base(), "tags", []any{"ok", nil})}, 0, "ops[0].tags"},
			{"title too long", []any{withValue(base(), "title", strings.Repeat("字", store.TitleMaxChars+1))}, 0, "ops[0].title"},
			{"body too large", []any{withValue(base(), "body", strings.Repeat("b", store.NoteBodyMaxBytes+1))}, 0, "ops[0].body"},
			{"folder too long", []any{withValue(base(), "folder", strings.Repeat("f", store.FolderMaxChars+1))}, 0, "ops[0].folder"},
			{"too many tags", []any{withValue(base(), "tags", manyTagNames())}, 0, "ops[0].tags"},
			{"tag too long", []any{withValue(base(), "tags", []string{strings.Repeat("t", store.TagMaxChars+1)})}, 0, "ops[0].tags"},
			{"duplicate op_id", []any{
				withValue(base(), "note_id", testUUID(17, 1)),
				withValue(withValue(base(), "note_id", testUUID(17, 2)), "op_id", testUUID(16, 1)),
			}, 1, "ops[1].op_id"},
			{"duplicate note_id", []any{
				withValue(base(), "op_id", testUUID(16, 1)),
				withValue(withValue(base(), "op_id", testUUID(16, 2)), "note_id", testUUID(17, 1)),
			}, 1, "ops[1].note_id"},
			{"duplicate normalized op_id", []any{
				withValue(base(), "op_id", testUUID(16, 1)),
				withValue(withValue(base(), "op_id", strings.ToUpper(testUUID(16, 1))), "note_id", testUUID(17, 2)),
			}, 1, "ops[1].op_id"},
			{"duplicate normalized note_id", []any{
				withValue(base(), "op_id", testUUID(16, 1)),
				withValue(withValue(base(), "op_id", testUUID(16, 2)), "note_id", strings.ToUpper(testUUID(17, 1))),
			}, 1, "ops[1].note_id"},
			{"second op missing body", []any{
				withValue(base(), "op_id", testUUID(16, 1)),
				withValue(without(withValue(base(), "op_id", testUUID(16, 2)), "body"), "note_id", testUUID(17, 2)),
			}, 1, "ops[1].body"},
			{"third op invalid", []any{
				withValue(base(), "op_id", testUUID(16, 1)),
				withValue(withValue(base(), "op_id", testUUID(16, 2)), "note_id", testUUID(17, 2)),
				pushDeleteOp(testUUID(16, 3), testUUID(17, 3), 0),
			}, 2, "ops[2].deleted"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				rec := env.doAuth(http.MethodPost, "/api/v1/sync/push", jsonBody(t, map[string]any{"ops": tt.ops}))
				expectOpValidation(t, rec, tt.wantIndex, tt.wantField)
			})
		}
	})

	t.Run("whole batch rejected applies nothing", func(t *testing.T) {
		env := newTestEnv(t)
		goodNote := testUUID(17, 50)
		goodOp := pushOp(testUUID(16, 50), goodNote, 0, false, "good", "b", "", []string{})
		badOp := without(pushOp(testUUID(16, 51), testUUID(17, 51), 0, false, "bad", "b", "", []string{}), "title")
		rec := env.doAuth(http.MethodPost, "/api/v1/sync/push", jsonBody(t, map[string]any{"ops": []any{goodOp, badOp}}))
		expectOpValidation(t, rec, 1, "ops[1].title")

		// Nothing applied: no note, no changes, latest_seq 0.
		rec = env.doAuth(http.MethodGet, "/api/v1/notes/"+goodNote, nil)
		requireError(t, rec, http.StatusNotFound, codeNotFound)
		_, total, _, _ := env.listNotes(t, "")
		if total != 0 {
			t.Errorf("list total after rejected batch = %d, want 0", total)
		}
		_, pull := env.pull(t, "")
		if len(pull.Changes) != 0 || pull.LatestSeq != 0 {
			t.Errorf("changes after rejected batch: len=%d latest=%d", len(pull.Changes), pull.LatestSeq)
		}

		// The same good op succeeds when sent alone afterwards.
		rec = env.push(t, goodOp)
		resp := decodePushResp(t, rec)
		if resp.Results[0].Status != "applied" || resp.LatestSeq != 1 {
			t.Errorf("retry good op = %+v", resp)
		}
	})

	t.Run("malformed push bodies are invalid_request", func(t *testing.T) {
		env := newTestEnv(t)
		bodies := []string{
			"",
			"  ",
			"{",
			`{"ops":[}`,
			`{"ops":[]} garbage`,
			`{"ops":[]}{"ops":[]}`,
			`[]`,
			`"ops"`,
			`123`,
			`null`,
		}
		for i, body := range bodies {
			rec := env.doAuth(http.MethodPost, "/api/v1/sync/push", []byte(body))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("body[%d]=%q status = %d, want 400; resp=%s", i, body, rec.Code, rec.Body.String())
				continue
			}
			requireError(t, rec, http.StatusBadRequest, codeInvalidRequest)
		}
	})

	t.Run("push body over 16 MiB is 413", func(t *testing.T) {
		env := newTestEnv(t)
		body := []byte(`{"pad":"` + strings.Repeat("a", pushRequestBodyLimit) + `"}`)
		rec := env.doAuth(http.MethodPost, "/api/v1/sync/push", body)
		requireError(t, rec, http.StatusRequestEntityTooLarge, codePayloadTooLarge)
	})
}

func manyTagNames() []string {
	out := make([]string, store.TagsMax+1)
	for i := range out {
		out[i] = "tag-" + strconv.Itoa(i)
	}
	return out
}

func withValue(m map[string]any, key string, val any) map[string]any {
	m[key] = val
	return m
}

func without(m map[string]any, key string) map[string]any {
	delete(m, key)
	return m
}
