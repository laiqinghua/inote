package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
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

const testToken = "test-secret-token-xyz"

// testT0 is the default fake clock start: whole-second UTC so timestamps are
// easy to assert verbatim.
var testT0 = time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()
	raw := strings.TrimSpace(b.String())
	if raw == "" {
		return nil
	}
	var out []map[string]any
	for _, line := range strings.Split(raw, "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %v; line=%q", err, line)
		}
		out = append(out, m)
	}
	return out
}

type envOptions struct {
	secure     bool
	ttl        time.Duration
	start      time.Time
	token      string
	remoteAddr string
}

type testEnv struct {
	t      *testing.T
	srv    *Server
	store  *store.Store
	syncer *syncer.Syncer
	clock  *clock.Fake
	logs   *syncBuffer
	token  string
}

func newTestEnv(t *testing.T, mutators ...func(*envOptions)) *testEnv {
	t.Helper()
	o := envOptions{
		ttl:        720 * time.Hour,
		start:      testT0,
		token:      testToken,
		remoteAddr: "192.0.2.10:40000",
	}
	for _, m := range mutators {
		m(&o)
	}
	clk := clock.NewFake(o.start)
	st, err := store.Open(filepath.Join(t.TempDir(), "inote.db"), store.WithClock(clk))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	logs := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sy := syncer.New(st, clk)
	srv := New(Config{
		Token:        o.token,
		SessionTTL:   o.ttl,
		SecureCookie: o.secure,
		Clock:        clk,
		Logger:       logger,
	}, st, sy)
	return &testEnv{
		t:      t,
		srv:    srv,
		store:  st,
		syncer: sy,
		clock:  clk,
		logs:   logs,
		token:  o.token,
	}
}

type reqMod func(*http.Request)

func withBearer(token string) reqMod {
	return func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token)
	}
}

func withAuthHeader(value string) reqMod {
	return func(r *http.Request) {
		r.Header.Set("Authorization", value)
	}
}

func addAuthHeader(value string) reqMod {
	return func(r *http.Request) {
		r.Header.Add("Authorization", value)
	}
}

func withCookieValue(value string) reqMod {
	return func(r *http.Request) {
		r.Header.Set("Cookie", sessionCookieName+"="+value)
	}
}

func withCookie(c *http.Cookie) reqMod {
	return func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
}

func withHeader(key, value string) reqMod {
	return func(r *http.Request) {
		r.Header.Set(key, value)
	}
}

func withRemoteAddr(addr string) reqMod {
	return func(r *http.Request) {
		r.RemoteAddr = addr
	}
}

func (e *testEnv) do(method, target string, body []byte, mods ...reqMod) *httptest.ResponseRecorder {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, target, rdr)
	req.RemoteAddr = "192.0.2.10:40000"
	for _, m := range mods {
		m(req)
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

func (e *testEnv) doAuth(method, target string, body []byte, mods ...reqMod) *httptest.ResponseRecorder {
	all := make([]reqMod, 0, len(mods)+1)
	all = append(all, withBearer(e.token))
	all = append(all, mods...)
	return e.do(method, target, body, all...)
}

func jsonBody(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal request body: %v", err)
	}
	return data
}

func requireJSONContentType(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want application/json; charset=utf-8", ct)
	}
}

func decodeJSON(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	requireJSONContentType(t, rec)
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("response body is not valid JSON for %T: %v; body=%s", v, err, rec.Body.String())
	}
}

type errEnvelope struct {
	Error struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details"`
	} `json:"error"`
	Current json.RawMessage `json:"current"`
}

func parseErrorEnvelope(t *testing.T, rec *httptest.ResponseRecorder) errEnvelope {
	t.Helper()
	requireJSONContentType(t, rec)
	var env errEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("error body is not JSON: %v; body=%s", err, rec.Body.String())
	}
	if env.Error.Code == "" {
		t.Fatalf("error envelope missing error.code: %s", rec.Body.String())
	}
	if strings.TrimSpace(env.Error.Message) == "" {
		t.Errorf("error envelope missing error.message: %s", rec.Body.String())
	}
	// Ensure there are no unexpected top-level keys.
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &top); err != nil {
		t.Fatalf("error body top-level is not an object: %v", err)
	}
	for k := range top {
		if k != "error" && k != "current" {
			t.Errorf("unexpected top-level key %q in error response: %s", k, rec.Body.String())
		}
	}
	return env
}

func requireError(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) errEnvelope {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, wantStatus, rec.Body.String())
	}
	env := parseErrorEnvelope(t, rec)
	if env.Error.Code != wantCode {
		t.Fatalf("error.code = %q, want %q; body=%s", env.Error.Code, wantCode, rec.Body.String())
	}
	if len(env.Current) != 0 {
		t.Errorf("unexpected top-level current in non-conflict error: %s", rec.Body.String())
	}
	return env
}

func requireConflict(t *testing.T, rec *httptest.ResponseRecorder) store.Note {
	t.Helper()
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	env := parseErrorEnvelope(t, rec)
	if env.Error.Code != codeConflict {
		t.Fatalf("error.code = %q, want conflict; body=%s", env.Error.Code, rec.Body.String())
	}
	if len(env.Current) == 0 || string(env.Current) == "null" {
		t.Fatalf("conflict response missing current note: %s", rec.Body.String())
	}
	var note store.Note
	if err := json.Unmarshal(env.Current, &note); err != nil {
		t.Fatalf("decode current note: %v; raw=%s", err, env.Current)
	}
	return note
}

func requireFieldError(t *testing.T, rec *httptest.ResponseRecorder, wantField string) errEnvelope {
	t.Helper()
	env := requireError(t, rec, http.StatusBadRequest, codeValidationFailed)
	if got := detailString(t, env, "field"); got != wantField {
		t.Errorf("details.field = %q, want %q; body=%s", got, wantField, rec.Body.String())
	}
	return env
}

func detailString(t *testing.T, env errEnvelope, key string) string {
	t.Helper()
	v, ok := env.Error.Details[key]
	if !ok {
		t.Fatalf("details missing key %q: %v", key, env.Error.Details)
	}
	s, ok := v.(string)
	if !ok {
		t.Fatalf("details[%q] is %T, want string", key, v)
	}
	return s
}

func detailInt(t *testing.T, env errEnvelope, key string) int {
	t.Helper()
	v, ok := env.Error.Details[key]
	if !ok {
		t.Fatalf("details missing key %q: %v", key, env.Error.Details)
	}
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("details[%q] is %T, want number", key, v)
	}
	if f != float64(int(f)) {
		t.Fatalf("details[%q] = %v, want integer", key, f)
	}
	return int(f)
}

func requireSingleSetCookie(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	values := rec.Header().Values("Set-Cookie")
	if len(values) != 1 {
		t.Fatalf("expected exactly 1 Set-Cookie header, got %d: %v", len(values), values)
	}
	return values[0]
}

func cookieParts(raw string) []string {
	return strings.Split(raw, "; ")
}

func hasCookiePart(raw, want string) bool {
	for _, p := range cookieParts(raw) {
		if p == want {
			return true
		}
	}
	return false
}

func (e *testEnv) login(t *testing.T) *http.Cookie {
	t.Helper()
	rec := e.do(http.MethodPost, "/api/v1/session", jsonBody(t, map[string]any{"token": e.token}))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("login status = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("login Set-Cookie count = %d, want 1", len(cookies))
	}
	c := cookies[0]
	if c.Name != sessionCookieName {
		t.Fatalf("cookie name = %q, want %q", c.Name, sessionCookieName)
	}
	return c
}

func (e *testEnv) createNote(t *testing.T, fields map[string]any) store.Note {
	t.Helper()
	if fields == nil {
		fields = map[string]any{}
	}
	rec := e.doAuth(http.MethodPost, "/api/v1/notes", jsonBody(t, fields))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create note status = %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	var n store.Note
	decodeJSON(t, rec, &n)
	if loc := rec.Header().Get("Location"); loc != "/api/v1/notes/"+n.ID {
		t.Errorf("Location = %q, want /api/v1/notes/%s", loc, n.ID)
	}
	return n
}

func (e *testEnv) listNotes(t *testing.T, query string) (items []store.Note, total, limit, offset int) {
	t.Helper()
	target := "/api/v1/notes"
	if query != "" {
		target += "?" + query
	}
	rec := e.doAuth(http.MethodGet, target, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list notes status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Items  []store.Note `json:"items"`
		Total  int          `json:"total"`
		Limit  int          `json:"limit"`
		Offset int          `json:"offset"`
	}
	decodeJSON(t, rec, &resp)
	return resp.Items, resp.Total, resp.Limit, resp.Offset
}

func noteIDs(notes []store.Note) []string {
	out := make([]string, len(notes))
	for i, n := range notes {
		out[i] = n.ID
	}
	return out
}

func requireNoteEqual(t *testing.T, got, want store.Note) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("note mismatch:\n got: %+v\nwant: %+v", got, want)
	}
}

func requireNoteIDs(t *testing.T, notes []store.Note, want []string) {
	t.Helper()
	got := noteIDs(notes)
	if len(got) != len(want) {
		t.Fatalf("note ids = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("note ids = %v, want %v", got, want)
		}
	}
}

// testUUID returns a deterministic canonical lowercase UUID string.
func testUUID(group, n int) string {
	return fmt.Sprintf("0193a1b2-c3d4-7e5f-8a9b-%x%011x", group%16, n)
}
