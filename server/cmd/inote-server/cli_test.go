package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"inote/server/internal/backup"
	"inote/server/internal/store"
)

type cliFakeObject struct {
	body     []byte
	metadata map[string]string
}

type cliFakeS3 struct {
	mu      sync.Mutex
	objects map[string]cliFakeObject
	putErr  error
	getErr  error
}

func newCLIFakeS3() *cliFakeS3 {
	return &cliFakeS3{objects: make(map[string]cliFakeObject)}
}

func (f *cliFakeS3) PutObject(ctx context.Context, in backup.PutObjectInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.putErr != nil {
		return f.putErr
	}
	meta := make(map[string]string, len(in.Metadata))
	for k, v := range in.Metadata {
		meta[k] = v
	}
	f.objects[in.Key] = cliFakeObject{body: append([]byte(nil), in.Body...), metadata: meta}
	return nil
}

func (f *cliFakeS3) GetObject(ctx context.Context, key string) (backup.GetObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return backup.GetObjectOutput{}, f.getErr
	}
	obj, ok := f.objects[key]
	if !ok {
		return backup.GetObjectOutput{}, errors.New("NoSuchKey")
	}
	meta := make(map[string]string, len(obj.metadata))
	for k, v := range obj.metadata {
		meta[k] = v
	}
	return backup.GetObjectOutput{Body: append([]byte(nil), obj.body...), Metadata: meta, Size: int64(len(obj.body))}, nil
}

func (f *cliFakeS3) ListObjectsV2(ctx context.Context, prefix, token string) (backup.ListPage, error) {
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

func (f *cliFakeS3) DeleteObject(ctx context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, key)
	return nil
}

func (f *cliFakeS3) hasKey(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.objects[key]
	return ok
}

func setupCLIEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	vars := map[string]string{
		"INOTE_DATA_DIR":             dir,
		"INOTE_TOKEN":                "cli-test-token",
		"INOTE_TOKEN_FILE":           "",
		"INOTE_ADDR":                 "127.0.0.1:0",
		"INOTE_SESSION_TTL":          "720h",
		"INOTE_SECURE_COOKIE":        "false",
		"INOTE_LOG_LEVEL":            "error",
		"INOTE_S3_BUCKET":            "test-bucket",
		"INOTE_S3_PREFIX":            "inote/",
		"INOTE_S3_REGION":            "us-east-1",
		"INOTE_S3_ENDPOINT":          "",
		"INOTE_S3_PATH_STYLE":        "false",
		"INOTE_S3_ACCESS_KEY_ID":     "",
		"INOTE_S3_SECRET_ACCESS_KEY": "",
		"INOTE_S3_SSE":               "",
		"INOTE_BACKUP_INTERVAL":      "24h",
		"INOTE_BACKUP_ON_START":      "true",
		"INOTE_BACKUP_KEEP_DAILY":    "7",
		"INOTE_BACKUP_KEEP_WEEKLY":   "4",
		"INOTE_BACKUP_KEEP_MONTHLY":  "6",
		"INOTE_BACKUP_TIMEOUT":       "1m",
	}
	for k, v := range vars {
		t.Setenv(k, v)
	}
	return dir
}

func useFakeS3(t *testing.T, fake backup.S3API) *backup.S3ClientOptions {
	t.Helper()
	old := newS3Client
	var captured backup.S3ClientOptions
	var mu sync.Mutex
	newS3Client = func(ctx context.Context, opts backup.S3ClientOptions) (backup.S3API, error) {
		mu.Lock()
		captured = opts
		mu.Unlock()
		return fake, nil
	}
	t.Cleanup(func() { newS3Client = old })
	return &captured
}

func seedCLINote(t *testing.T, dataDir, title, body string) {
	t.Helper()
	st, err := store.Open(filepath.Join(dataDir, "inote.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	res, err := st.ApplyMutation(context.Background(), store.Mutation{
		Kind:         store.MutationCreate,
		ID:           "00000000-0000-7000-8000-000000000001",
		BaseRevision: 0,
		Fields:       store.Fields{Title: title, Body: body, Tags: []string{}},
	})
	if err != nil || res.Status != store.MutationApplied {
		t.Fatalf("seed note: status=%s err=%v", res.Status, err)
	}
}

func TestBackupRunCLIDisabled(t *testing.T) {
	dataDir := setupCLIEnv(t)
	t.Setenv("INOTE_S3_BUCKET", "")
	var stdout, stderr bytes.Buffer
	code := run([]string{"backup", "run"}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("exit code = 0, want non-zero; stdout=%q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "not configured") {
		t.Errorf("stderr = %q, want S3 not configured message", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want empty", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(dataDir, "inote.db")); !os.IsNotExist(err) {
		t.Errorf("disabled backup run should not open/create the database: %v", err)
	}
}

func TestBackupRunCLISuccess(t *testing.T) {
	dataDir := setupCLIEnv(t)
	t.Setenv("INOTE_S3_BUCKET", "cli-bucket")
	t.Setenv("INOTE_S3_REGION", "ap-southeast-1")
	t.Setenv("INOTE_S3_ENDPOINT", "http://127.0.0.1:9000")
	t.Setenv("INOTE_S3_PATH_STYLE", "true")
	t.Setenv("INOTE_S3_ACCESS_KEY_ID", "access-id")
	t.Setenv("INOTE_S3_SECRET_ACCESS_KEY", "secret-key")
	fake := newCLIFakeS3()
	opts := useFakeS3(t, fake)
	seedCLINote(t, dataDir, "cli note", "cli body")

	var stdout, stderr bytes.Buffer
	code := run([]string{"backup", "run"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
	var run store.BackupRun
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &run); err != nil {
		t.Fatalf("stdout is not a BackupRun JSON: %v; stdout=%q", err, stdout.String())
	}
	if run.Status != store.BackupStatusSucceeded || run.Trigger != store.BackupTriggerCLI {
		t.Errorf("run = %+v", run)
	}
	if !strings.HasPrefix(run.ObjectKey, "inote/backups/") || !fake.hasKey(run.ObjectKey) {
		t.Errorf("object_key = %q not uploaded", run.ObjectKey)
	}
	if run.FinishedAt == nil || run.SizeBytes <= 0 || len(run.SHA256) != 64 {
		t.Errorf("run fields incomplete: %+v", run)
	}
	if opts.Bucket != "cli-bucket" || opts.Region != "ap-southeast-1" ||
		opts.Endpoint != "http://127.0.0.1:9000" || !opts.PathStyle ||
		opts.AccessKeyID != "access-id" || opts.SecretAccessKey != "secret-key" {
		t.Errorf("S3 client options = %+v", *opts)
	}
	// The run row is persisted in the shared database.
	st, err := store.Open(filepath.Join(dataDir, "inote.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	stored, ok, err := st.GetBackupRun(context.Background(), run.ID)
	if err != nil || !ok || stored.Status != store.BackupStatusSucceeded || stored.ObjectKey != run.ObjectKey {
		t.Errorf("stored run = %+v ok=%v err=%v", stored, ok, err)
	}
}

func TestBackupRunCLIFailure(t *testing.T) {
	dataDir := setupCLIEnv(t)
	t.Setenv("INOTE_S3_SECRET_ACCESS_KEY", "secret-key-value")
	fake := newCLIFakeS3()
	fake.putErr = errors.New("upload failed using secret-key-value")
	useFakeS3(t, fake)
	seedCLINote(t, dataDir, "cli note", "cli body")

	var stdout, stderr bytes.Buffer
	code := run([]string{"backup", "run"}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("exit code = 0, want non-zero")
	}
	var run store.BackupRun
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &run); err != nil {
		t.Fatalf("stdout is not BackupRun JSON: %v; stdout=%q", err, stdout.String())
	}
	if run.Status != store.BackupStatusFailed || run.Trigger != store.BackupTriggerCLI {
		t.Errorf("run = %+v", run)
	}
	if run.FinishedAt == nil || !strings.Contains(run.Message, "upload failed") {
		t.Errorf("failure run = %+v", run)
	}
	if strings.Contains(run.Message, "secret-key-value") || strings.Contains(stderr.String(), "secret-key-value") {
		t.Errorf("secret leaked: message=%q stderr=%q", run.Message, stderr.String())
	}
}

func TestRestoreCLISuccessAndFlags(t *testing.T) {
	dataDir := setupCLIEnv(t)
	fake := newCLIFakeS3()
	useFakeS3(t, fake)
	seedCLINote(t, dataDir, "restore note", "restore body")

	var stdout, stderr bytes.Buffer
	if code := run([]string{"backup", "run"}, &stdout, &stderr); code != 0 {
		t.Fatalf("backup run failed code=%d stderr=%q", code, stderr.String())
	}
	var backupRun store.BackupRun
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &backupRun); err != nil {
		t.Fatalf("decode backup run: %v", err)
	}

	target := filepath.Join(t.TempDir(), "restored.db")
	stdout.Reset()
	stderr.Reset()
	// --flag=value form.
	code := run([]string{"restore", "--from-s3=latest", "--to=" + target}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("restore exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "stop inote-server") {
		t.Errorf("restore stderr = %q, want stop-service warning", stderr.String())
	}
	var summary backup.RestoreSummary
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &summary); err != nil {
		t.Fatalf("stdout is not RestoreSummary JSON: %v; stdout=%q", err, stdout.String())
	}
	absTarget, _ := filepath.Abs(target)
	if !summary.OK || summary.ObjectKey != backupRun.ObjectKey || summary.Target != absTarget ||
		summary.BackupOfPrevious != nil || summary.LiveNotes != 1 || summary.DeletedNotes != 0 ||
		summary.LatestSeq != 1 || summary.SchemaVersion != store.SchemaVersion() {
		t.Errorf("summary = %+v", summary)
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("restored target missing: %v", err)
	}

	// --flag value form with --force keeps a backup of the previous target.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"restore", "--from-s3", "latest", "--to", target, "--force"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("restore --force exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
	var forced backup.RestoreSummary
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &forced); err != nil {
		t.Fatalf("decode forced summary: %v", err)
	}
	if forced.BackupOfPrevious == nil {
		t.Errorf("forced summary backup_of_previous = nil, want path")
	}

	// Exact object key restore to a fresh path.
	target2 := filepath.Join(t.TempDir(), "restored2.db")
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"restore", "--from-s3", backupRun.ObjectKey, "--to", target2}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exact-key restore exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
	var exact backup.RestoreSummary
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &exact); err != nil {
		t.Fatalf("decode exact summary: %v", err)
	}
	if exact.ObjectKey != backupRun.ObjectKey || !exact.OK {
		t.Errorf("exact summary = %+v", exact)
	}
}

func TestRestoreCLIFailures(t *testing.T) {
	t.Run("bucket not configured", func(t *testing.T) {
		setupCLIEnv(t)
		t.Setenv("INOTE_S3_BUCKET", "")
		var stdout, stderr bytes.Buffer
		code := run([]string{"restore", "--from-s3", "latest", "--to", filepath.Join(t.TempDir(), "x.db")}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("exit code = 0, want non-zero")
		}
		if !strings.Contains(stderr.String(), "not configured") {
			t.Errorf("stderr = %q, want not configured", stderr.String())
		}
		if stdout.Len() != 0 {
			t.Errorf("stdout = %q, want empty", stdout.String())
		}
	})

	t.Run("target exists without force", func(t *testing.T) {
		dataDir := setupCLIEnv(t)
		fake := newCLIFakeS3()
		useFakeS3(t, fake)
		seedCLINote(t, dataDir, "n", "b")
		var out, errBuf bytes.Buffer
		if code := run([]string{"backup", "run"}, &out, &errBuf); code != 0 {
			t.Fatalf("backup run failed: %s", errBuf.String())
		}
		target := filepath.Join(t.TempDir(), "existing.db")
		original := "keep me"
		if err := os.WriteFile(target, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		errBuf.Reset()
		code := run([]string{"restore", "--from-s3", "latest", "--to", target}, &out, &errBuf)
		if code == 0 {
			t.Fatalf("exit code = 0, want non-zero")
		}
		if !strings.Contains(errBuf.String(), "already exists") {
			t.Errorf("stderr = %q, want already exists", errBuf.String())
		}
		if out.Len() != 0 {
			t.Errorf("stdout = %q, want empty on failure", out.String())
		}
		data, err := os.ReadFile(target)
		if err != nil || string(data) != original {
			t.Errorf("target modified: data=%q err=%v", data, err)
		}
	})

	t.Run("object missing", func(t *testing.T) {
		dataDir := setupCLIEnv(t)
		fake := newCLIFakeS3()
		useFakeS3(t, fake)
		seedCLINote(t, dataDir, "n", "b")
		var out, errBuf bytes.Buffer
		if code := run([]string{"backup", "run"}, &out, &errBuf); code != 0 {
			t.Fatalf("backup run failed: %s", errBuf.String())
		}
		target := filepath.Join(t.TempDir(), "x.db")
		out.Reset()
		errBuf.Reset()
		key := "inote/backups/2026/12/30/inote-20261230T080000Z-deadbeef.db.gz"
		code := run([]string{"restore", "--from-s3", key, "--to", target}, &out, &errBuf)
		if code == 0 {
			t.Fatalf("exit code = 0, want non-zero")
		}
		if out.Len() != 0 {
			t.Errorf("stdout = %q, want empty", out.String())
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Errorf("target exists after failed restore: %v", err)
		}
	})

	t.Run("network failure", func(t *testing.T) {
		dataDir := setupCLIEnv(t)
		fake := newCLIFakeS3()
		useFakeS3(t, fake)
		seedCLINote(t, dataDir, "n", "b")
		var out, errBuf bytes.Buffer
		if code := run([]string{"backup", "run"}, &out, &errBuf); code != 0 {
			t.Fatalf("backup run failed: %s", errBuf.String())
		}
		fake.getErr = errors.New("network down")
		target := filepath.Join(t.TempDir(), "x.db")
		out.Reset()
		errBuf.Reset()
		code := run([]string{"restore", "--from-s3", "latest", "--to", target}, &out, &errBuf)
		if code == 0 {
			t.Fatalf("exit code = 0, want non-zero")
		}
		if out.Len() != 0 {
			t.Errorf("stdout = %q, want empty", out.String())
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Errorf("target exists after failed restore: %v", err)
		}
	})
}
