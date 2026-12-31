package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"inote/server/internal/store"
)

func noteUUID(n int) string {
	return fmt.Sprintf("00000000-0000-7000-8000-%012d", n)
}

func mustCreateNote(t *testing.T, st *store.Store, n int, title, body string) store.Note {
	t.Helper()
	res, err := st.ApplyMutation(context.Background(), store.Mutation{
		Kind:         store.MutationCreate,
		ID:           noteUUID(n),
		BaseRevision: 0,
		Fields:       store.Fields{Title: title, Body: body, Folder: "", Tags: []string{}},
	})
	if err != nil {
		t.Fatalf("create note %d: %v", n, err)
	}
	if res.Status != store.MutationApplied || res.Note == nil {
		t.Fatalf("create note %d: status=%s", n, res.Status)
	}
	return *res.Note
}

func mustUpdateNote(t *testing.T, st *store.Store, n int, base int64, title, body string) store.Note {
	t.Helper()
	res, err := st.ApplyMutation(context.Background(), store.Mutation{
		Kind:         store.MutationUpdate,
		ID:           noteUUID(n),
		BaseRevision: base,
		Fields:       store.Fields{Title: title, Body: body, Folder: "", Tags: []string{}},
	})
	if err != nil {
		t.Fatalf("update note %d: %v", n, err)
	}
	if res.Status != store.MutationApplied || res.Note == nil {
		t.Fatalf("update note %d: status=%s", n, res.Status)
	}
	return *res.Note
}

func mustDeleteNote(t *testing.T, st *store.Store, n int, base int64) store.Note {
	t.Helper()
	res, err := st.ApplyMutation(context.Background(), store.Mutation{
		Kind:         store.MutationDelete,
		ID:           noteUUID(n),
		BaseRevision: base,
		Fields:       store.Fields{Tags: []string{}},
	})
	if err != nil {
		t.Fatalf("delete note %d: %v", n, err)
	}
	if res.Status != store.MutationApplied || res.Note == nil {
		t.Fatalf("delete note %d: status=%s", n, res.Status)
	}
	return *res.Note
}

func waitForRun(t *testing.T, st *store.Store, id string) store.BackupRun {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		run, ok, err := st.GetBackupRun(context.Background(), id)
		if err != nil {
			t.Fatalf("GetBackupRun: %v", err)
		}
		if !ok {
			t.Fatalf("backup run %s disappeared", id)
		}
		if run.Status != store.BackupStatusRunning {
			return run
		}
		if time.Now().After(deadline) {
			t.Fatalf("backup run %s still running after deadline", id)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	if len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("temp dir %s not cleaned: %v", dir, names)
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestRunOnceSuccessAndMetadata(t *testing.T) {
	env := newTestManager(t, func(c *Config) {
		c.Prefix = "tenant/"
		c.SSE = "AES256"
	})
	mustCreateNote(t, env.store, 1, "标题", "正文 content")

	run, err := env.mgr.RunOnce(context.Background(), store.BackupTriggerCLI)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if run.Status != store.BackupStatusSucceeded {
		t.Fatalf("status = %q, want succeeded; message=%q", run.Status, run.Message)
	}
	if run.Trigger != store.BackupTriggerCLI {
		t.Errorf("trigger = %q, want cli", run.Trigger)
	}
	if run.Message != "" {
		t.Errorf("message = %q, want empty", run.Message)
	}
	if run.FinishedAt == nil {
		t.Fatalf("finished_at = nil, want set")
	}
	if run.DeletedObjects != 0 || run.SizeBytes <= 0 || len(run.SHA256) != 64 {
		t.Errorf("unexpected result fields: %+v", run)
	}
	wantKey := objectKey("tenant/", testT0, run.ID)
	if run.ObjectKey != wantKey {
		t.Errorf("object_key = %q, want %q", run.ObjectKey, wantKey)
	}
	if !managedBasenameRe.MatchString(filepath.Base(run.ObjectKey)) {
		t.Errorf("object key basename does not match managed pattern: %q", run.ObjectKey)
	}

	obj, ok := env.s3.getObject(run.ObjectKey)
	if !ok {
		t.Fatalf("uploaded object %q not found", run.ObjectKey)
	}
	if obj.ContentType != "application/gzip" {
		t.Errorf("content type = %q, want application/gzip", obj.ContentType)
	}
	if obj.SSE != "AES256" {
		t.Errorf("SSE = %q, want AES256", obj.SSE)
	}
	if obj.Metadata["sha256"] != run.SHA256 {
		t.Errorf("metadata sha256 = %q, want %q", obj.Metadata["sha256"], run.SHA256)
	}
	if got := sha256Hex(obj.Body); got != run.SHA256 {
		t.Errorf("sha256(uploaded bytes) = %q, want %q", got, run.SHA256)
	}
	if int64(len(obj.Body)) != run.SizeBytes {
		t.Errorf("size_bytes = %d, uploaded bytes = %d", run.SizeBytes, len(obj.Body))
	}
	if obj.Metadata["schema-version"] != fmt.Sprintf("%d", store.SchemaVersion()) {
		t.Errorf("schema-version = %q, want %d", obj.Metadata["schema-version"], store.SchemaVersion())
	}
	if obj.Metadata["app-version"] != "test-app" {
		t.Errorf("app-version = %q, want test-app", obj.Metadata["app-version"])
	}
	if obj.Metadata["created-at"] != testT0.UTC().Format(time.RFC3339) {
		t.Errorf("created-at = %q, want %q", obj.Metadata["created-at"], testT0.UTC().Format(time.RFC3339))
	}

	// Uploaded bytes must be valid gzip containing a SQLite db.
	zr, err := gzip.NewReader(bytes.NewReader(obj.Body))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read gzip: %v", err)
	}
	_ = zr.Close()
	if len(raw) == 0 || string(raw[:15]) != "SQLite format 3" {
		t.Errorf("decompressed body is not a SQLite database")
	}

	// Settings updated.
	rawSetting, ok, err := env.store.GetSetting(context.Background(), store.SettingLastBackupSuccessAt)
	if err != nil || !ok {
		t.Fatalf("GetSetting: ok=%v err=%v", ok, err)
	}
	if rawSetting != *run.FinishedAt {
		t.Errorf("last_backup_success_at = %q, want %q", rawSetting, *run.FinishedAt)
	}

	// Stored row matches.
	stored, ok, err := env.store.GetBackupRun(context.Background(), run.ID)
	if err != nil || !ok {
		t.Fatalf("GetBackupRun: ok=%v err=%v", ok, err)
	}
	if stored.ObjectKey != run.ObjectKey || stored.SHA256 != run.SHA256 || stored.Status != store.BackupStatusSucceeded {
		t.Errorf("stored run mismatch: %+v", stored)
	}

	// Temp dir cleaned.
	assertDirEmpty(t, env.tmpBase)
}

func TestRunOnceDisabledAndInProgress(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		env := newTestManager(t, func(c *Config) { c.Enabled = false })
		run, err := env.mgr.RunOnce(context.Background(), store.BackupTriggerCLI)
		if !errors.Is(err, ErrDisabled) {
			t.Fatalf("RunOnce err = %v, want ErrDisabled", err)
		}
		if run.ID != "" {
			t.Errorf("disabled run should not create row: %+v", run)
		}
		if _, err := env.mgr.StartAsync(store.BackupTriggerManual); !errors.Is(err, ErrDisabled) {
			t.Fatalf("StartAsync err = %v, want ErrDisabled", err)
		}
		runs, err := env.store.ListBackupRuns(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) != 0 {
			t.Errorf("disabled manager created %d runs, want 0", len(runs))
		}
		if env.mgr.Enabled() {
			t.Errorf("Enabled() = true, want false")
		}
	})

	t.Run("in progress", func(t *testing.T) {
		env := newTestManager(t, nil)
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		env.s3.putHook = func(ctx context.Context, in PutObjectInput) error {
			first := false
			once.Do(func() {
				first = true
				close(started)
			})
			if first {
				<-release
			}
			return nil
		}
		run, err := env.mgr.StartAsync(store.BackupTriggerManual)
		if err != nil {
			t.Fatalf("StartAsync: %v", err)
		}
		if run.Status != store.BackupStatusRunning || run.FinishedAt != nil {
			t.Fatalf("StartAsync run = %+v, want running with nil finished_at", run)
		}
		if run.Trigger != store.BackupTriggerManual {
			t.Errorf("trigger = %q", run.Trigger)
		}
		<-started

		if _, err := env.mgr.StartAsync(store.BackupTriggerManual); !errors.Is(err, ErrInProgress) {
			t.Errorf("second StartAsync err = %v, want ErrInProgress", err)
		}
		if _, err := env.mgr.RunOnce(context.Background(), store.BackupTriggerCLI); !errors.Is(err, ErrInProgress) {
			t.Errorf("RunOnce while running err = %v, want ErrInProgress", err)
		}
		runs, err := env.store.ListBackupRuns(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) != 1 {
			t.Errorf("runs = %d, want 1", len(runs))
		}
		close(release)
		final := waitForRun(t, env.store, run.ID)
		if final.Status != store.BackupStatusSucceeded {
			t.Errorf("final status = %q, message=%q", final.Status, final.Message)
		}
		// Slot released after completion.
		run2, err := env.mgr.RunOnce(context.Background(), store.BackupTriggerManual)
		if err != nil {
			t.Fatalf("RunOnce after completion: %v", err)
		}
		if run2.Status != store.BackupStatusSucceeded {
			t.Errorf("second run status = %q, message=%q", run2.Status, run2.Message)
		}
	})
}

func TestRunFailurePaths(t *testing.T) {
	oldObject := "inote/backups/2026/12/29/inote-20261229T080000Z-aaaaaaaa.db.gz"

	tests := []struct {
		name        string
		setup       func(t *testing.T, env *testEnv)
		wantMessage string
	}{
		{
			name: "snapshot failure",
			setup: func(t *testing.T, env *testEnv) {
				env.s3.addObject(oldObject, []byte("old"), map[string]string{})
				env.mgr.snapshotFn = func(ctx context.Context, target string) error {
					return errors.New("disk full")
				}
			},
			wantMessage: "disk full",
		},
		{
			name: "quick_check failure",
			setup: func(t *testing.T, env *testEnv) {
				env.s3.addObject(oldObject, []byte("old"), map[string]string{})
				env.mgr.quickCheckFn = func(ctx context.Context, path string) error {
					return errors.New("quick_check not ok")
				}
			},
			wantMessage: "quick_check",
		},
		{
			name: "gzip failure",
			setup: func(t *testing.T, env *testEnv) {
				env.s3.addObject(oldObject, []byte("old"), map[string]string{})
				env.mgr.gzipFn = func(src, dst string) (string, int64, error) {
					return "", 0, errors.New("gzip write failed")
				}
			},
			wantMessage: "gzip",
		},
		{
			name: "upload failure",
			setup: func(t *testing.T, env *testEnv) {
				env.s3.addObject(oldObject, []byte("old"), map[string]string{})
				env.s3.putErr = errors.New("s3 unreachable")
			},
			wantMessage: "s3 unreachable",
		},
		{
			name: "credentials redacted",
			setup: func(t *testing.T, env *testEnv) {
				env.s3.addObject(oldObject, []byte("old"), map[string]string{})
				env.mgr.redacts = []string{"super-secret-key"}
				env.s3.putErr = errors.New("auth failed for super-secret-key")
			},
			wantMessage: "auth failed for [redacted]",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestManager(t, nil)
			mustCreateNote(t, env.store, 1, "n", "b")
			tt.setup(t, env)
			run, err := env.mgr.RunOnce(context.Background(), store.BackupTriggerManual)
			if err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			if run.Status != store.BackupStatusFailed {
				t.Fatalf("status = %q, want failed", run.Status)
			}
			if run.FinishedAt == nil {
				t.Errorf("finished_at = nil on failure")
			}
			if !strings.Contains(run.Message, tt.wantMessage) {
				t.Errorf("message = %q, want substring %q", run.Message, tt.wantMessage)
			}
			if tt.name == "credentials redacted" && strings.Contains(run.Message, "super-secret-key") {
				t.Errorf("message leaked secret: %q", run.Message)
			}
			if tt.name != "credentials redacted" && tt.name != "upload failure" {
				// No upload occurred, so no new object should exist.
				if env.s3.putCount() != 0 {
					t.Errorf("PutObject called %d times, want 0", env.s3.putCount())
				}
			}
			// Old backups must not be deleted when upload failed.
			if !env.s3.hasObject(oldObject) {
				t.Errorf("old backup object was deleted on failure")
			}
			if len(env.s3.deleted()) != 0 {
				t.Errorf("deleted %v on failed run, want none", env.s3.deleted())
			}
			// last_backup_success_at must not be set.
			if _, ok, err := env.store.GetSetting(context.Background(), store.SettingLastBackupSuccessAt); err != nil {
				t.Fatal(err)
			} else if ok {
				t.Errorf("last_backup_success_at set on failed run")
			}
			assertDirEmpty(t, env.tmpBase)
		})
	}
}

func TestRunTimeoutAndCancel(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		env := newTestManager(t, func(c *Config) { c.Timeout = 30 * time.Millisecond })
		env.s3.putHook = func(ctx context.Context, in PutObjectInput) error {
			<-ctx.Done()
			return ctx.Err()
		}
		run, err := env.mgr.RunOnce(context.Background(), store.BackupTriggerCLI)
		if err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		if run.Status != store.BackupStatusFailed {
			t.Fatalf("status = %q, want failed", run.Status)
		}
		if !strings.Contains(run.Message, "deadline exceeded") {
			t.Errorf("message = %q, want deadline exceeded", run.Message)
		}
		assertDirEmpty(t, env.tmpBase)
	})

	t.Run("cancel", func(t *testing.T) {
		env := newTestManager(t, nil)
		started := make(chan struct{})
		env.s3.putHook = func(ctx context.Context, in PutObjectInput) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}
		ctx, cancel := context.WithCancel(context.Background())
		type result struct {
			run store.BackupRun
			err error
		}
		ch := make(chan result, 1)
		go func() {
			run, err := env.mgr.RunOnce(ctx, store.BackupTriggerCLI)
			ch <- result{run: run, err: err}
		}()
		<-started
		cancel()
		res := <-ch
		if res.err != nil {
			t.Fatalf("RunOnce: %v", res.err)
		}
		if res.run.Status != store.BackupStatusFailed {
			t.Fatalf("status = %q, want failed", res.run.Status)
		}
		if !strings.Contains(res.run.Message, "canceled") {
			t.Errorf("message = %q, want canceled", res.run.Message)
		}
		assertDirEmpty(t, env.tmpBase)
	})
}

func TestStopCancelsInFlightBackup(t *testing.T) {
	env := newTestManager(t, func(c *Config) { c.Timeout = time.Minute })
	started := make(chan struct{})
	env.s3.putHook = func(ctx context.Context, in PutObjectInput) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	run, err := env.mgr.StartAsync(store.BackupTriggerManual)
	if err != nil {
		t.Fatalf("StartAsync: %v", err)
	}
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := env.mgr.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	final, ok, err := env.store.GetBackupRun(context.Background(), run.ID)
	if err != nil || !ok {
		t.Fatalf("GetBackupRun: ok=%v err=%v", ok, err)
	}
	if final.Status != store.BackupStatusFailed {
		t.Errorf("status = %q, want failed after Stop", final.Status)
	}
	assertDirEmpty(t, env.tmpBase)
}

func TestStartCleansStaleRunningRows(t *testing.T) {
	env := newTestManager(t, func(c *Config) { c.OnStart = false })
	stale, err := env.store.CreateBackupRun(context.Background(), store.BackupTriggerManual, testT0.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := env.mgr.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := env.mgr.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	got, ok, err := env.store.GetBackupRun(context.Background(), stale.ID)
	if err != nil || !ok {
		t.Fatalf("GetBackupRun: ok=%v err=%v", ok, err)
	}
	if got.Status != store.BackupStatusFailed {
		t.Errorf("status = %q, want failed", got.Status)
	}
	if got.Message != store.StaleBackupMessage {
		t.Errorf("message = %q, want %q", got.Message, store.StaleBackupMessage)
	}
	if got.FinishedAt == nil {
		t.Errorf("finished_at = nil, want set")
	}
}

// Ensure gzipFile hashes compressed bytes and quickCheckFile rejects garbage.
func TestGzipFileAndQuickCheck(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "in.bin")
	if err := os.WriteFile(src, bytes.Repeat([]byte("hello world "), 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "out.gz")
	sha, size, err := gzipFile(src, dst)
	if err != nil {
		t.Fatalf("gzipFile: %v", err)
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(data)) != size {
		t.Errorf("size = %d, len = %d", size, len(data))
	}
	if sha != sha256Hex(data) {
		t.Errorf("hash mismatch")
	}
	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("gzip file mode = %v, want 0600", fi.Mode().Perm())
	}
	if err := quickCheckFile(context.Background(), dst); err == nil {
		t.Errorf("quickCheckFile accepted non-SQLite file")
	}
}
