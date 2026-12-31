package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"inote/server/internal/store"
)

type restoreFixture struct {
	env *testEnv
	run store.BackupRun
}

func newRestoreFixture(t *testing.T) *restoreFixture {
	t.Helper()
	env := newTestManager(t, nil)
	// Live note + tombstone so the summary exercises both counts.
	mustCreateNote(t, env.store, 1, "one", "body one")
	mustCreateNote(t, env.store, 2, "two", "body two")
	mustDeleteNote(t, env.store, 2, 1)
	run, err := env.mgr.RunOnce(context.Background(), store.BackupTriggerCLI)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if run.Status != store.BackupStatusSucceeded {
		t.Fatalf("fixture backup failed: %q", run.Message)
	}
	return &restoreFixture{env: env, run: run}
}

func gunzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read gzip: %v", err)
	}
	_ = zr.Close()
	return out
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func validMeta(sha string) map[string]string {
	return map[string]string{
		"sha256":         sha,
		"schema-version": fmt.Sprintf("%d", store.SchemaVersion()),
		"app-version":    "test-app",
		"created-at":     testT0.UTC().Format(time.RFC3339),
	}
}

func sqliteFileBytes(t *testing.T, path string, stmts []string) []byte {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read db file: %v", err)
	}
	return data
}

func restoreErrorMustLeaveTarget(t *testing.T, env *testEnv, target string, original string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("Restore succeeded, want error")
	}
	data, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("read target after failed restore: %v", readErr)
	}
	if string(data) != original {
		t.Errorf("target modified on failed restore")
	}
	entries, readErr := os.ReadDir(filepath.Dir(target))
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, e := range entries {
		name := e.Name()
		if name != filepath.Base(target) {
			t.Errorf("unexpected leftover file in target dir: %s", name)
		}
	}
}

func TestRestoreLatestSuccess(t *testing.T) {
	fx := newRestoreFixture(t)
	target := filepath.Join(t.TempDir(), "restore", "inote.db")

	// Mutate live data after the backup.
	mustUpdateNote(t, fx.env.store, 1, 1, "one changed", "changed body")
	mustCreateNote(t, fx.env.store, 3, "three", "new after backup")

	summary, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: "latest", Target: target})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	absTarget, _ := filepath.Abs(target)
	if !summary.OK {
		t.Errorf("ok = false")
	}
	if summary.ObjectKey != fx.run.ObjectKey {
		t.Errorf("object_key = %q, want %q", summary.ObjectKey, fx.run.ObjectKey)
	}
	if summary.SHA256 != fx.run.SHA256 {
		t.Errorf("sha256 = %q, want %q", summary.SHA256, fx.run.SHA256)
	}
	if summary.Target != absTarget {
		t.Errorf("target = %q, want %q", summary.Target, absTarget)
	}
	if summary.BackupOfPrevious != nil {
		t.Errorf("backup_of_previous = %v, want nil", *summary.BackupOfPrevious)
	}
	if summary.SchemaVersion != store.SchemaVersion() {
		t.Errorf("schema_version = %d, want %d", summary.SchemaVersion, store.SchemaVersion())
	}
	if summary.LiveNotes != 1 || summary.DeletedNotes != 1 {
		t.Errorf("live/deleted = %d/%d, want 1/1", summary.LiveNotes, summary.DeletedNotes)
	}
	if summary.LatestSeq != 3 {
		t.Errorf("latest_seq = %d, want 3", summary.LatestSeq)
	}

	fi, err := os.Stat(target)
	if err != nil {
		t.Fatalf("stat target: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("target mode = %v, want 0600", fi.Mode().Perm())
	}
	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "inote.db" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("target dir entries = %v, want only inote.db", names)
	}

	// Open the restored database through store.Open (also checks migrations).
	restored, err := store.Open(target)
	if err != nil {
		t.Fatalf("store.Open(restored): %v", err)
	}
	defer restored.Close()
	if err := restored.Ping(context.Background()); err != nil {
		t.Errorf("restored Ping: %v", err)
	}
	n1, ok, err := restored.GetNote(context.Background(), noteUUID(1))
	if err != nil || !ok {
		t.Fatalf("GetNote 1: ok=%v err=%v", ok, err)
	}
	if n1.Title != "one" || n1.Body != "body one" || n1.Revision != 1 || n1.Deleted {
		t.Errorf("restored note 1 = %+v", n1)
	}
	n2, ok, err := restored.GetNote(context.Background(), noteUUID(2))
	if err != nil || !ok || !n2.Deleted {
		t.Errorf("restored note 2 = %+v ok=%v err=%v, want tombstone", n2, ok, err)
	}
	if _, ok, _ := restored.GetNote(context.Background(), noteUUID(3)); ok {
		t.Errorf("note created after backup exists in restored db")
	}
	seq, err := restored.LatestSeq(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if seq != 3 {
		t.Errorf("restored latest_seq = %d, want 3", seq)
	}
	if _, _, err := restored.ListNotes(context.Background(), store.ListParams{Limit: 10}); err != nil {
		t.Errorf("ListNotes on restored db: %v", err)
	}
}

func TestRestoreForceBacksUpPreviousAndSidecars(t *testing.T) {
	fx := newRestoreFixture(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "inote.db")
	original := "original-db-bytes"
	if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target+"-wal", []byte("old-wal"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target+"-shm", []byte("old-shm"), 0o644); err != nil {
		t.Fatal(err)
	}

	summary, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: "latest", Target: target, Force: true})
	if err != nil {
		t.Fatalf("Restore force: %v", err)
	}
	wantBackup := target + ".bak-" + testT0.UTC().Format("20060102T150405Z")
	if summary.BackupOfPrevious == nil || *summary.BackupOfPrevious != wantBackup {
		t.Fatalf("backup_of_previous = %v, want %q", summary.BackupOfPrevious, wantBackup)
	}
	for path, want := range map[string]string{
		wantBackup:          original,
		wantBackup + "-wal": "old-wal",
		wantBackup + "-shm": "old-shm",
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read backup %s: %v", path, err)
		}
		if string(data) != want {
			t.Errorf("%s = %q, want %q", path, data, want)
		}
	}
	for _, sidecar := range []string{target + "-wal", target + "-shm"} {
		if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
			t.Errorf("sidecar %s still present after restore: %v", sidecar, err)
		}
	}
	restoredData, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(restoredData) == original || !bytes.HasPrefix(restoredData, []byte("SQLite format 3")) {
		t.Errorf("target was not replaced with restored database")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".inote-restore-") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}

	// Second forced restore at the same clock time must not overwrite the
	// existing backup: it appends a suffix.
	summary2, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: "latest", Target: target, Force: true})
	if err != nil {
		t.Fatalf("second Restore force: %v", err)
	}
	if summary2.BackupOfPrevious == nil || *summary2.BackupOfPrevious != wantBackup+"-1" {
		t.Fatalf("second backup_of_previous = %v, want %q", summary2.BackupOfPrevious, wantBackup+"-1")
	}
	if _, err := os.Stat(wantBackup); err != nil {
		t.Errorf("first backup no longer exists: %v", err)
	}
	if _, err := os.Stat(wantBackup + "-1"); err != nil {
		t.Errorf("second backup missing: %v", err)
	}

	// Force with a missing target succeeds without a previous backup.
	newTarget := filepath.Join(dir, "new.db")
	summary3, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: "latest", Target: newTarget, Force: true})
	if err != nil {
		t.Fatalf("Restore force missing target: %v", err)
	}
	if summary3.BackupOfPrevious != nil {
		t.Errorf("backup_of_previous = %v, want nil", *summary3.BackupOfPrevious)
	}
}

func TestRestoreFailureCases(t *testing.T) {
	t.Run("target exists without force", func(t *testing.T) {
		fx := newRestoreFixture(t)
		target := filepath.Join(t.TempDir(), "inote.db")
		original := "existing-target"
		if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: "latest", Target: target})
		restoreErrorMustLeaveTarget(t, fx.env, target, original, err)
		if len(fx.env.s3.getGetKeys()) != 0 {
			t.Errorf("GetObject was called despite target check failure")
		}
	})

	t.Run("object missing", func(t *testing.T) {
		fx := newRestoreFixture(t)
		target := filepath.Join(t.TempDir(), "inote.db")
		original := "existing-target"
		if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		missingKey := objectKey("inote/", testT0, "deadbeef-0000-7000-8000-000000000000")
		_, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: missingKey, Target: target, Force: true})
		restoreErrorMustLeaveTarget(t, fx.env, target, original, err)
	})

	t.Run("network failure", func(t *testing.T) {
		fx := newRestoreFixture(t)
		target := filepath.Join(t.TempDir(), "inote.db")
		original := "existing-target"
		if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		fx.env.s3.getErr = errors.New("network unreachable")
		_, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: "latest", Target: target, Force: true})
		restoreErrorMustLeaveTarget(t, fx.env, target, original, err)
		if !strings.Contains(err.Error(), "network unreachable") {
			t.Errorf("error = %q, want network failure", err)
		}
	})

	t.Run("metadata missing", func(t *testing.T) {
		fx := newRestoreFixture(t)
		target := filepath.Join(t.TempDir(), "inote.db")
		original := "existing-target"
		if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		fx.env.s3.mu.Lock()
		obj := fx.env.s3.objects[fx.run.ObjectKey]
		delete(obj.Metadata, "sha256")
		fx.env.s3.objects[fx.run.ObjectKey] = obj
		fx.env.s3.mu.Unlock()
		_, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: "latest", Target: target, Force: true})
		restoreErrorMustLeaveTarget(t, fx.env, target, original, err)
		if !strings.Contains(err.Error(), "metadata sha256") {
			t.Errorf("error = %q, want metadata sha256 message", err)
		}
	})

	t.Run("hash mismatch", func(t *testing.T) {
		fx := newRestoreFixture(t)
		target := filepath.Join(t.TempDir(), "inote.db")
		original := "existing-target"
		if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		fx.env.s3.mu.Lock()
		obj := fx.env.s3.objects[fx.run.ObjectKey]
		obj.Metadata["sha256"] = strings.Repeat("0", 64)
		fx.env.s3.objects[fx.run.ObjectKey] = obj
		fx.env.s3.mu.Unlock()
		_, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: "latest", Target: target, Force: true})
		restoreErrorMustLeaveTarget(t, fx.env, target, original, err)
		if !strings.Contains(err.Error(), "sha256 mismatch") {
			t.Errorf("error = %q, want sha256 mismatch", err)
		}
	})

	t.Run("corrupt gzip", func(t *testing.T) {
		fx := newRestoreFixture(t)
		target := filepath.Join(t.TempDir(), "inote.db")
		original := "existing-target"
		if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		bad := []byte("this is not gzip data")
		fx.env.s3.addObject(fx.run.ObjectKey, bad, validMeta(sha256Hex(bad)))
		_, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: "latest", Target: target, Force: true})
		restoreErrorMustLeaveTarget(t, fx.env, target, original, err)
		if !strings.Contains(err.Error(), "gzip") {
			t.Errorf("error = %q, want gzip failure", err)
		}
	})

	t.Run("broken sqlite", func(t *testing.T) {
		fx := newRestoreFixture(t)
		target := filepath.Join(t.TempDir(), "inote.db")
		original := "existing-target"
		if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		notDB := gzipBytes(t, []byte("definitely not a sqlite database"))
		fx.env.s3.addObject(fx.run.ObjectKey, notDB, validMeta(sha256Hex(notDB)))
		_, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: "latest", Target: target, Force: true})
		restoreErrorMustLeaveTarget(t, fx.env, target, original, err)
	})

	t.Run("integrity check failure", func(t *testing.T) {
		fx := newRestoreFixture(t)
		target := filepath.Join(t.TempDir(), "inote.db")
		original := "existing-target"
		if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		obj, _ := fx.env.s3.getObject(fx.run.ObjectKey)
		dbBytes := gunzipBytes(t, obj.Body)
		corrupt := append([]byte(nil), dbBytes...)
		if len(corrupt) > 4096+400 {
			for i := 4096; i < 4096+400; i++ {
				corrupt[i] = 0xFF
			}
		}
		body := gzipBytes(t, corrupt)
		fx.env.s3.addObject(fx.run.ObjectKey, body, validMeta(sha256Hex(body)))
		_, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: "latest", Target: target, Force: true})
		restoreErrorMustLeaveTarget(t, fx.env, target, original, err)
		if !strings.Contains(err.Error(), "integrity_check") && !strings.Contains(err.Error(), "malformed") && !strings.Contains(err.Error(), "corrupt") {
			t.Errorf("error = %q, want integrity failure", err)
		}
	})

	t.Run("missing required table", func(t *testing.T) {
		fx := newRestoreFixture(t)
		target := filepath.Join(t.TempDir(), "inote.db")
		original := "existing-target"
		if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		dbBytes := sqliteFileBytes(t, filepath.Join(t.TempDir(), "partial.db"), []string{
			`CREATE TABLE notes (id TEXT PRIMARY KEY, deleted INTEGER NOT NULL DEFAULT 0)`,
			`CREATE TABLE changes (seq INTEGER PRIMARY KEY AUTOINCREMENT)`,
			`CREATE TABLE sync_ops (op_id TEXT PRIMARY KEY)`,
			`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
			`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`,
			`INSERT INTO schema_migrations (version, applied_at) VALUES (1, '2026-01-01T00:00:00.000Z')`,
		})
		body := gzipBytes(t, dbBytes)
		fx.env.s3.addObject(fx.run.ObjectKey, body, validMeta(sha256Hex(body)))
		_, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: "latest", Target: target, Force: true})
		restoreErrorMustLeaveTarget(t, fx.env, target, original, err)
		if !strings.Contains(err.Error(), "backup_runs") {
			t.Errorf("error = %q, want missing backup_runs", err)
		}
	})

	t.Run("schema too new", func(t *testing.T) {
		fx := newRestoreFixture(t)
		target := filepath.Join(t.TempDir(), "inote.db")
		original := "existing-target"
		if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		dbBytes := sqliteFileBytes(t, filepath.Join(t.TempDir(), "future.db"), []string{
			`CREATE TABLE notes (id TEXT PRIMARY KEY, deleted INTEGER NOT NULL DEFAULT 0)`,
			`CREATE TABLE changes (seq INTEGER PRIMARY KEY AUTOINCREMENT)`,
			`CREATE TABLE sync_ops (op_id TEXT PRIMARY KEY)`,
			`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
			`CREATE TABLE backup_runs (id TEXT PRIMARY KEY)`,
			`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`,
			fmt.Sprintf(`INSERT INTO schema_migrations (version, applied_at) VALUES (%d, '2026-01-01T00:00:00.000Z')`, store.SchemaVersion()+1),
		})
		body := gzipBytes(t, dbBytes)
		fx.env.s3.addObject(fx.run.ObjectKey, body, validMeta(sha256Hex(body)))
		_, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: "latest", Target: target, Force: true})
		restoreErrorMustLeaveTarget(t, fx.env, target, original, err)
		if !strings.Contains(err.Error(), "newer than supported") {
			t.Errorf("error = %q, want schema newer message", err)
		}
	})

	t.Run("invalid exact key", func(t *testing.T) {
		fx := newRestoreFixture(t)
		target := filepath.Join(t.TempDir(), "inote.db")
		original := "existing-target"
		if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		badKeys := []string{
			"other/backups/2026/12/30/inote-20261230T080000Z-aaaaaaaa.db.gz",
			"inote/backups/2026/12/30/not-a-backup.db.gz",
			"inote/backups/2026/12/30/inote-20261230T080000Z-AAAAAAAA.db.gz",
			"inote/other/inote-20261230T080000Z-aaaaaaaa.db.gz",
			"inote/backups/2026/12/30/inote-20261230T080000Z-aaaaaaaa.db",
		}
		for _, key := range badKeys {
			_, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: key, Target: target, Force: true})
			restoreErrorMustLeaveTarget(t, fx.env, target, original, err)
		}
		if len(fx.env.s3.getGetKeys()) != 0 {
			t.Errorf("GetObject called for invalid keys: %v", fx.env.s3.getGetKeys())
		}
	})

	t.Run("latest with no objects", func(t *testing.T) {
		env := newTestManager(t, nil)
		target := filepath.Join(t.TempDir(), "inote.db")
		_, err := env.mgr.Restore(context.Background(), RestoreOptions{From: "latest", Target: target})
		if !errors.Is(err, ErrNoBackups) {
			t.Fatalf("err = %v, want ErrNoBackups", err)
		}
		if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
			t.Errorf("target exists after failed restore: %v", statErr)
		}
	})

	t.Run("empty options", func(t *testing.T) {
		env := newTestManager(t, nil)
		if _, err := env.mgr.Restore(context.Background(), RestoreOptions{From: "latest"}); err == nil {
			t.Errorf("Restore without target succeeded")
		}
		if _, err := env.mgr.Restore(context.Background(), RestoreOptions{Target: "x"}); err == nil {
			t.Errorf("Restore without source succeeded")
		}
	})
}

func TestRestoreLatestSelectionAndExactKey(t *testing.T) {
	env := newTestManager(t, nil)
	ctx := context.Background()
	k1 := mkObjKey(t, "2026-12-30T08:00:00Z", "aaaaaaaa")
	k2 := mkObjKey(t, "2026-12-30T09:00:00Z", "bbbbbbbb")
	k3 := mkObjKey(t, "2026-12-30T09:00:00Z", "cccccccc")
	for _, k := range []string{k1, k2, k3} {
		env.s3.addObject(k, []byte("x"), map[string]string{})
	}
	env.s3.addObject("inote/backups/2026/12/30/ignore.txt", []byte("x"), nil)
	env.s3.addObject("other/backups/2026/12/31/inote-20261231T080000Z-dddddddd.db.gz", []byte("x"), nil)

	got, err := env.mgr.resolveRestoreObject(ctx, "latest")
	if err != nil {
		t.Fatalf("resolve latest: %v", err)
	}
	if got != k3 {
		t.Errorf("latest = %q, want %q (newest timestamp, key desc tie-break)", got, k3)
	}
	got, err = env.mgr.resolveRestoreObject(ctx, k1)
	if err != nil || got != k1 {
		t.Errorf("exact key = %q err=%v, want %q", got, err, k1)
	}
}

func TestRestoreOlderSchemaThenMigrates(t *testing.T) {
	fx := newRestoreFixture(t)
	// Produce an old-schema database from the fixture snapshot.
	obj, _ := fx.env.s3.getObject(fx.run.ObjectKey)
	dbBytes := gunzipBytes(t, obj.Body)
	oldPath := filepath.Join(t.TempDir(), "old.db")
	if err := os.WriteFile(oldPath, dbBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", oldPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS notes_fts_ai`,
		`DROP TRIGGER IF EXISTS notes_fts_ad`,
		`DROP TRIGGER IF EXISTS notes_fts_au`,
		`DROP TABLE IF EXISTS notes_fts`,
		`DELETE FROM schema_migrations WHERE version >= 2`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	oldBytes, err := os.ReadFile(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	oldKey := mkObjKey(t, "2026-12-30T09:00:00Z", "99999999")
	body := gzipBytes(t, oldBytes)
	fx.env.s3.addObject(oldKey, body, map[string]string{
		"sha256":         sha256Hex(body),
		"schema-version": "1",
		"app-version":    "old-app",
		"created-at":     "2026-12-30T09:00:00Z",
	})

	target := filepath.Join(t.TempDir(), "old-restored.db")
	summary, err := fx.env.mgr.Restore(context.Background(), RestoreOptions{From: oldKey, Target: target})
	if err != nil {
		t.Fatalf("Restore old schema: %v", err)
	}
	if summary.SchemaVersion != 1 {
		t.Errorf("summary schema_version = %d, want 1", summary.SchemaVersion)
	}
	if summary.ObjectKey != oldKey {
		t.Errorf("object_key = %q, want %q", summary.ObjectKey, oldKey)
	}
	if summary.LiveNotes != 1 || summary.DeletedNotes != 1 || summary.LatestSeq != 3 {
		t.Errorf("summary counts = %+v", summary)
	}

	// Starting the server (store.Open) migrates the restored database forward.
	st, err := store.Open(target)
	if err != nil {
		t.Fatalf("store.Open after old schema restore: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	rawDB, err := sql.Open("sqlite", target)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	var maxVersion int
	if err := rawDB.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&maxVersion); err != nil {
		t.Fatal(err)
	}
	if maxVersion != store.SchemaVersion() {
		t.Errorf("migrated schema version = %d, want %d", maxVersion, store.SchemaVersion())
	}
}

func TestRestoreDisabled(t *testing.T) {
	env := newTestManager(t, func(c *Config) { c.Enabled = false })
	_, err := env.mgr.Restore(context.Background(), RestoreOptions{From: "latest", Target: filepath.Join(t.TempDir(), "x.db")})
	if !errors.Is(err, ErrDisabled) {
		t.Fatalf("err = %v, want ErrDisabled", err)
	}
}
