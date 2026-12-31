package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"inote/server/internal/backup"
	"inote/server/internal/store"
)

type fakeBackupObject struct {
	body     []byte
	metadata map[string]string
}

type fakeHTTPBackupS3 struct {
	mu       sync.Mutex
	objects  map[string]fakeBackupObject
	putErr   error
	putHook  func(ctx context.Context, in backup.PutObjectInput) error
	putCount int
}

func newFakeHTTPBackupS3() *fakeHTTPBackupS3 {
	return &fakeHTTPBackupS3{objects: make(map[string]fakeBackupObject)}
}

func (f *fakeHTTPBackupS3) PutObject(ctx context.Context, in backup.PutObjectInput) error {
	if f.putHook != nil {
		if err := f.putHook(ctx, in); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.putCount++
	if f.putErr != nil {
		return f.putErr
	}
	f.objects[in.Key] = fakeBackupObject{body: append([]byte(nil), in.Body...), metadata: in.Metadata}
	return nil
}

func (f *fakeHTTPBackupS3) GetObject(ctx context.Context, key string) (backup.GetObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	obj, ok := f.objects[key]
	if !ok {
		return backup.GetObjectOutput{}, errors.New("NoSuchKey")
	}
	return backup.GetObjectOutput{Body: append([]byte(nil), obj.body...), Metadata: obj.metadata, Size: int64(len(obj.body))}, nil
}

func (f *fakeHTTPBackupS3) ListObjectsV2(ctx context.Context, prefix, token string) (backup.ListPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var keys []string
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	page := backup.ListPage{}
	for _, k := range keys {
		page.Objects = append(page.Objects, backup.ListedObject{Key: k, Size: int64(len(f.objects[k].body))})
	}
	return page, nil
}

func (f *fakeHTTPBackupS3) DeleteObject(ctx context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, key)
	return nil
}

func enableHTTPBackups(t *testing.T, env *testEnv, fake *fakeHTTPBackupS3, mutate func(*backup.Config)) *backup.Manager {
	t.Helper()
	cfg := backup.Config{
		Enabled:     true,
		Prefix:      "inote/",
		Interval:    6 * time.Hour,
		OnStart:     true,
		KeepDaily:   3,
		KeepWeekly:  2,
		KeepMonthly: 1,
		Timeout:     5 * time.Second,
		AppVersion:  "test-app",
		TempDir:     t.TempDir(),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	mgr, err := backup.New(backup.Options{
		Store:         env.store,
		S3:            fake,
		Clock:         env.clock,
		Logger:        env.srv.logger,
		Config:        cfg,
		RedactSecrets: []string{"secret123"},
	})
	if err != nil {
		t.Fatalf("backup.New: %v", err)
	}
	env.srv.backups = mgr
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mgr.Stop(ctx)
	})
	return mgr
}

func getBackupRunHTTP(t *testing.T, env *testEnv, id string) store.BackupRun {
	t.Helper()
	rec := env.doAuth(http.MethodGet, "/api/v1/backups/"+id, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET backup run status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var run store.BackupRun
	decodeJSON(t, rec, &run)
	return run
}

func waitForRunHTTP(t *testing.T, env *testEnv, id string) store.BackupRun {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		run := getBackupRunHTTP(t, env, id)
		if run.Status != store.BackupStatusRunning {
			return run
		}
		if time.Now().After(deadline) {
			t.Fatalf("backup run %s still running", id)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestMetaS3BackupFeatureFlag(t *testing.T) {
	t.Run("disabled by default", func(t *testing.T) {
		env := newTestEnv(t)
		rec := env.doAuth(http.MethodGet, "/api/v1/meta", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		var resp struct {
			Features struct {
				S3Backup bool `json:"s3_backup"`
			} `json:"features"`
		}
		decodeJSON(t, rec, &resp)
		if resp.Features.S3Backup {
			t.Errorf("features.s3_backup = true, want false when disabled")
		}
	})

	t.Run("enabled shows true", func(t *testing.T) {
		env := newTestEnv(t)
		enableHTTPBackups(t, env, newFakeHTTPBackupS3(), nil)
		rec := env.doAuth(http.MethodGet, "/api/v1/meta", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		var resp struct {
			Features struct {
				S3Backup bool `json:"s3_backup"`
			} `json:"features"`
		}
		decodeJSON(t, rec, &resp)
		if !resp.Features.S3Backup {
			t.Errorf("features.s3_backup = false, want true when enabled")
		}
	})
}

func TestBackupRunAPISuccessFlow(t *testing.T) {
	env := newTestEnv(t)
	fake := newFakeHTTPBackupS3()
	enableHTTPBackups(t, env, fake, nil)
	env.createNote(t, map[string]any{"title": "before backup", "body": "hello"})

	rec := env.doAuth(http.MethodPost, "/api/v1/backups/run", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /backups/run status = %d, want 202; body=%s", rec.Code, rec.Body.String())
	}
	requireJSONContentType(t, rec)
	var resp struct {
		Run json.RawMessage `json:"run"`
	}
	decodeJSON(t, rec, &resp)
	var rawRun map[string]json.RawMessage
	if err := json.Unmarshal(resp.Run, &rawRun); err != nil {
		t.Fatalf("decode raw run: %v", err)
	}
	wantFields := []string{"id", "trigger", "status", "object_key", "size_bytes", "sha256", "started_at", "finished_at", "deleted_objects", "message"}
	if len(rawRun) != len(wantFields) {
		t.Errorf("BackupRun fields = %v, want exactly %v", rawRun, wantFields)
	}
	for _, f := range wantFields {
		if _, ok := rawRun[f]; !ok {
			t.Errorf("BackupRun missing field %q", f)
		}
	}
	if string(rawRun["finished_at"]) != "null" {
		t.Errorf("running finished_at = %s, want null", rawRun["finished_at"])
	}
	var run store.BackupRun
	if err := json.Unmarshal(resp.Run, &run); err != nil {
		t.Fatal(err)
	}
	if run.Trigger != store.BackupTriggerManual || run.Status != store.BackupStatusRunning {
		t.Errorf("run trigger/status = %q/%q", run.Trigger, run.Status)
	}
	if run.StartedAt != store.FormatTime(testT0) {
		t.Errorf("started_at = %q, want %q", run.StartedAt, store.FormatTime(testT0))
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/backups/"+run.ID {
		t.Errorf("Location = %q, want /api/v1/backups/%s", loc, run.ID)
	}

	final := waitForRunHTTP(t, env, run.ID)
	if final.Status != store.BackupStatusSucceeded {
		t.Fatalf("final status = %q, message=%q", final.Status, final.Message)
	}
	if final.FinishedAt == nil {
		t.Errorf("finished_at = nil on succeeded run")
	}
	if final.ObjectKey == "" || final.SizeBytes <= 0 || len(final.SHA256) != 64 {
		t.Errorf("final run fields incomplete: %+v", final)
	}
	if final.Message != "" || final.DeletedObjects != 0 || final.Trigger != store.BackupTriggerManual {
		t.Errorf("final run = %+v", final)
	}

	// List includes the run and reports enabled/config.
	rec = env.doAuth(http.MethodGet, "/api/v1/backups", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET list status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var list struct {
		Enabled         bool `json:"enabled"`
		IntervalSeconds int  `json:"interval_seconds"`
		Retention       struct {
			Daily   int `json:"daily"`
			Weekly  int `json:"weekly"`
			Monthly int `json:"monthly"`
		} `json:"retention"`
		Items []store.BackupRun `json:"items"`
	}
	decodeJSON(t, rec, &list)
	if !list.Enabled {
		t.Errorf("enabled = false, want true")
	}
	if list.IntervalSeconds != 21600 {
		t.Errorf("interval_seconds = %d, want 21600", list.IntervalSeconds)
	}
	if list.Retention.Daily != 3 || list.Retention.Weekly != 2 || list.Retention.Monthly != 1 {
		t.Errorf("retention = %+v", list.Retention)
	}
	if len(list.Items) != 1 || list.Items[0].ID != run.ID || list.Items[0].Status != store.BackupStatusSucceeded {
		t.Errorf("items = %+v", list.Items)
	}
}

func TestBackupRunAPIRunningStateAndConflict(t *testing.T) {
	env := newTestEnv(t)
	fake := newFakeHTTPBackupS3()
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	fake.putHook = func(ctx context.Context, in backup.PutObjectInput) error {
		once.Do(func() { close(started) })
		<-release
		return nil
	}
	enableHTTPBackups(t, env, fake, nil)

	rec := env.doAuth(http.MethodPost, "/api/v1/backups/run", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("first POST status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var first struct {
		Run store.BackupRun `json:"run"`
	}
	decodeJSON(t, rec, &first)
	<-started

	// Visible as running via detail and list.
	detail := getBackupRunHTTP(t, env, first.Run.ID)
	if detail.Status != store.BackupStatusRunning || detail.FinishedAt != nil {
		t.Errorf("detail while running = %+v", detail)
	}
	rec = env.doAuth(http.MethodGet, "/api/v1/backups?limit=5", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d", rec.Code)
	}
	var list struct {
		Items []store.BackupRun `json:"items"`
	}
	decodeJSON(t, rec, &list)
	if len(list.Items) != 1 || list.Items[0].ID != first.Run.ID || list.Items[0].Status != store.BackupStatusRunning {
		t.Errorf("list while running = %+v", list.Items)
	}

	// Concurrent trigger => 409 backup_in_progress.
	rec = env.doAuth(http.MethodPost, "/api/v1/backups/run", nil)
	requireError(t, rec, http.StatusConflict, codeBackupInProgress)

	close(release)
	final := waitForRunHTTP(t, env, first.Run.ID)
	if final.Status != store.BackupStatusSucceeded {
		t.Fatalf("final status = %q, message=%q", final.Status, final.Message)
	}
}

func TestBackupRunAPIFailureVisible(t *testing.T) {
	env := newTestEnv(t)
	fake := newFakeHTTPBackupS3()
	fake.putErr = errors.New("upload failed using secret123")
	enableHTTPBackups(t, env, fake, nil)

	rec := env.doAuth(http.MethodPost, "/api/v1/backups/run", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var first struct {
		Run store.BackupRun `json:"run"`
	}
	decodeJSON(t, rec, &first)
	final := waitForRunHTTP(t, env, first.Run.ID)
	if final.Status != store.BackupStatusFailed {
		t.Fatalf("final status = %q, want failed", final.Status)
	}
	if final.FinishedAt == nil {
		t.Errorf("finished_at = nil on failed run")
	}
	if final.ObjectKey != "" || final.SHA256 != "" || final.SizeBytes != 0 {
		t.Errorf("failed run has object fields: %+v", final)
	}
	if !strings.Contains(final.Message, "upload failed") || !strings.Contains(final.Message, "[redacted]") {
		t.Errorf("message = %q, want sanitized upload failure", final.Message)
	}
	if strings.Contains(final.Message, "secret123") {
		t.Errorf("message leaked secret: %q", final.Message)
	}
}

func TestBackupListOrderLimitAndDisabledHistory(t *testing.T) {
	t.Run("enabled list order and limit", func(t *testing.T) {
		env := newTestEnv(t)
		enableHTTPBackups(t, env, newFakeHTTPBackupS3(), nil)
		ctx := context.Background()
		r1, err := env.store.CreateBackupRun(ctx, store.BackupTriggerManual, testT0)
		if err != nil {
			t.Fatal(err)
		}
		r2, err := env.store.CreateBackupRun(ctx, store.BackupTriggerScheduled, testT0.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		r3, err := env.store.CreateBackupRun(ctx, store.BackupTriggerStartup, testT0.Add(2*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.MarkBackupRunFailed(ctx, r2.ID, "boom", testT0.Add(90*time.Minute)); err != nil {
			t.Fatal(err)
		}

		rec := env.doAuth(http.MethodGet, "/api/v1/backups?limit=2", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
		}
		var list struct {
			Items []store.BackupRun `json:"items"`
		}
		decodeJSON(t, rec, &list)
		if len(list.Items) != 2 {
			t.Fatalf("items len = %d, want 2", len(list.Items))
		}
		if list.Items[0].ID != r3.ID || list.Items[1].ID != r2.ID {
			t.Errorf("order = %s,%s; want %s,%s", list.Items[0].ID, list.Items[1].ID, r3.ID, r2.ID)
		}
		if list.Items[0].Status != store.BackupStatusRunning || list.Items[0].FinishedAt != nil {
			t.Errorf("running item = %+v", list.Items[0])
		}
		if list.Items[1].Status != store.BackupStatusFailed || list.Items[1].Message != "boom" {
			t.Errorf("failed item = %+v", list.Items[1])
		}
		_ = r1

		rec = env.doAuth(http.MethodGet, "/api/v1/backups?limit=50", nil)
		decodeJSON(t, rec, &list)
		if len(list.Items) != 3 {
			t.Errorf("full items len = %d, want 3", len(list.Items))
		}
	})

	t.Run("disabled still returns history with defaults", func(t *testing.T) {
		env := newTestEnv(t)
		ctx := context.Background()
		r1, err := env.store.CreateBackupRun(ctx, store.BackupTriggerManual, testT0)
		if err != nil {
			t.Fatal(err)
		}
		rec := env.doAuth(http.MethodGet, "/api/v1/backups", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
		}
		var list struct {
			Enabled         bool `json:"enabled"`
			IntervalSeconds int  `json:"interval_seconds"`
			Retention       struct {
				Daily   int `json:"daily"`
				Weekly  int `json:"weekly"`
				Monthly int `json:"monthly"`
			} `json:"retention"`
			Items []store.BackupRun `json:"items"`
		}
		decodeJSON(t, rec, &list)
		if list.Enabled {
			t.Errorf("enabled = true, want false")
		}
		if list.IntervalSeconds != 86400 {
			t.Errorf("interval_seconds = %d, want 86400", list.IntervalSeconds)
		}
		if list.Retention.Daily != 7 || list.Retention.Weekly != 4 || list.Retention.Monthly != 6 {
			t.Errorf("retention = %+v", list.Retention)
		}
		if len(list.Items) != 1 || list.Items[0].ID != r1.ID {
			t.Errorf("history items = %+v", list.Items)
		}
		// Disabled trigger still 503 and does not create a run.
		rec = env.doAuth(http.MethodPost, "/api/v1/backups/run", nil)
		requireError(t, rec, http.StatusServiceUnavailable, codeBackupDisabled)
		runs, err := env.store.ListBackupRuns(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) != 1 {
			t.Errorf("disabled trigger created a run: %d", len(runs))
		}
	})
}

func TestBackupRunAPIAuthAndCSRF(t *testing.T) {
	env := newTestEnv(t)
	enableHTTPBackups(t, env, newFakeHTTPBackupS3(), nil)
	cookie := env.login(t)

	// Unauthenticated.
	rec := env.do(http.MethodPost, "/api/v1/backups/run", nil)
	requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)

	// Cookie without CSRF header.
	rec = env.do(http.MethodPost, "/api/v1/backups/run", nil, withCookie(cookie))
	requireError(t, rec, http.StatusForbidden, codeForbidden)

	// Cookie with CSRF header succeeds.
	rec = env.do(http.MethodPost, "/api/v1/backups/run", nil, withCookie(cookie), withHeader(csrfHeaderName, csrfHeaderValue))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST with cookie+CSRF status = %d, want 202; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Run store.BackupRun `json:"run"`
	}
	decodeJSON(t, rec, &resp)
	final := waitForRunHTTP(t, env, resp.Run.ID)
	if final.Status != store.BackupStatusSucceeded {
		t.Errorf("final status = %q", final.Status)
	}
}

func TestBackupGetUnknownID(t *testing.T) {
	env := newTestEnv(t)
	enableHTTPBackups(t, env, newFakeHTTPBackupS3(), nil)
	for _, id := range []string{
		"00000000-0000-7000-8000-000000000001",
		"not-a-uuid",
		testUUID(3, 1),
	} {
		rec := env.doAuth(http.MethodGet, "/api/v1/backups/"+id, nil)
		requireError(t, rec, http.StatusNotFound, codeNotFound)
	}
}
