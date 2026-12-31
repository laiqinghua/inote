package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"inote/server/internal/clock"
)

func TestBackupRunCRUDAndList(t *testing.T) {
	s := openTestStore(t, clock.NewFake(testT0))
	ctx := context.Background()
	t0 := testT0.UTC()

	r1, err := s.CreateBackupRun(ctx, BackupTriggerManual, t0)
	if err != nil {
		t.Fatalf("CreateBackupRun: %v", err)
	}
	if r1.Status != BackupStatusRunning || r1.Trigger != BackupTriggerManual || r1.FinishedAt != nil {
		t.Errorf("new run = %+v", r1)
	}
	if r1.StartedAt != FormatTime(t0) {
		t.Errorf("started_at = %q, want %q", r1.StartedAt, FormatTime(t0))
	}
	if _, err := NormalizeUUID(r1.ID); err != nil {
		t.Errorf("run id %q is not a UUID: %v", r1.ID, err)
	}
	if r1.ID != stringLower(r1.ID) {
		t.Errorf("run id %q is not lowercase", r1.ID)
	}

	r2, err := s.CreateBackupRun(ctx, BackupTriggerScheduled, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	r3, err := s.CreateBackupRun(ctx, BackupTriggerStartup, t0.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	tieA, err := s.CreateBackupRun(ctx, BackupTriggerCLI, t0.Add(3*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	tieB, err := s.CreateBackupRun(ctx, BackupTriggerCLI, t0.Add(3*time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	got, ok, err := s.GetBackupRun(ctx, r1.ID)
	if err != nil || !ok {
		t.Fatalf("GetBackupRun: ok=%v err=%v", ok, err)
	}
	if got != r1 {
		t.Errorf("GetBackupRun = %+v, want %+v", got, r1)
	}
	if _, ok, err := s.GetBackupRun(ctx, "00000000-0000-7000-8000-000000000000"); err != nil || ok {
		t.Errorf("GetBackupRun missing: ok=%v err=%v", ok, err)
	}

	finished1 := t0.Add(5 * time.Minute)
	succeeded, err := s.MarkBackupRunSucceeded(ctx, r1.ID, "inote/backups/x.db.gz", 1234, "abc123", 2, "", finished1)
	if err != nil {
		t.Fatalf("MarkBackupRunSucceeded: %v", err)
	}
	if succeeded.Status != BackupStatusSucceeded || succeeded.ObjectKey != "inote/backups/x.db.gz" ||
		succeeded.SizeBytes != 1234 || succeeded.SHA256 != "abc123" || succeeded.DeletedObjects != 2 ||
		succeeded.FinishedAt == nil || *succeeded.FinishedAt != FormatTime(finished1) {
		t.Errorf("succeeded run = %+v", succeeded)
	}
	raw, ok, err := s.GetSetting(ctx, SettingLastBackupSuccessAt)
	if err != nil || !ok || raw != FormatTime(finished1) {
		t.Errorf("last_backup_success_at = %q ok=%v err=%v, want %q", raw, ok, err, FormatTime(finished1))
	}

	finished2 := t0.Add(6 * time.Minute)
	failed, err := s.MarkBackupRunFailed(ctx, r2.ID, "upload failed", finished2)
	if err != nil {
		t.Fatalf("MarkBackupRunFailed: %v", err)
	}
	if failed.Status != BackupStatusFailed || failed.Message != "upload failed" ||
		failed.FinishedAt == nil || *failed.FinishedAt != FormatTime(finished2) {
		t.Errorf("failed run = %+v", failed)
	}
	if failed.ObjectKey != "" || failed.SHA256 != "" || failed.SizeBytes != 0 || failed.DeletedObjects != 0 {
		t.Errorf("failed run fields should stay zero: %+v", failed)
	}
	// Failed runs do not move last_backup_success_at.
	raw, _, _ = s.GetSetting(ctx, SettingLastBackupSuccessAt)
	if raw != FormatTime(finished1) {
		t.Errorf("last_backup_success_at changed on failure: %q", raw)
	}

	if _, err := s.MarkBackupRunFailed(ctx, "00000000-0000-7000-8000-000000000000", "x", finished2); !errors.Is(err, ErrNotFound) {
		t.Errorf("MarkBackupRunFailed missing err = %v, want ErrNotFound", err)
	}
	if _, err := s.MarkBackupRunSucceeded(ctx, "00000000-0000-7000-8000-000000000000", "k", 1, "h", 0, "", finished2); !errors.Is(err, ErrNotFound) {
		t.Errorf("MarkBackupRunSucceeded missing err = %v, want ErrNotFound", err)
	}

	// List newest first with started_at DESC, id DESC tie-break.
	all, err := s.ListBackupRuns(ctx, 50)
	if err != nil {
		t.Fatalf("ListBackupRuns: %v", err)
	}
	if len(all) != 5 {
		t.Fatalf("ListBackupRuns len = %d, want 5", len(all))
	}
	wantOrder := []BackupRun{r1, r2, r3, tieA, tieB}
	sort.Slice(wantOrder, func(i, j int) bool {
		if wantOrder[i].StartedAt == wantOrder[j].StartedAt {
			return wantOrder[i].ID > wantOrder[j].ID
		}
		return wantOrder[i].StartedAt > wantOrder[j].StartedAt
	})
	for i := range wantOrder {
		if all[i].ID != wantOrder[i].ID {
			t.Errorf("order[%d] = %s, want %s", i, all[i].ID, wantOrder[i].ID)
		}
	}
	// Running rows are included.
	foundRunning := false
	for _, r := range all {
		if r.ID == r3.ID && r.Status == BackupStatusRunning && r.FinishedAt == nil {
			foundRunning = true
		}
	}
	if !foundRunning {
		t.Errorf("running row missing from list")
	}

	limited, err := s.ListBackupRuns(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 2 || limited[0].ID != all[0].ID || limited[1].ID != all[1].ID {
		t.Errorf("limited list = %+v", limited)
	}
}

func TestMarkStaleBackupRunsFailed(t *testing.T) {
	s := openTestStore(t, clock.NewFake(testT0))
	ctx := context.Background()
	t0 := testT0.UTC()

	running1, err := s.CreateBackupRun(ctx, BackupTriggerManual, t0)
	if err != nil {
		t.Fatal(err)
	}
	running2, err := s.CreateBackupRun(ctx, BackupTriggerScheduled, t0.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	done, err := s.CreateBackupRun(ctx, BackupTriggerStartup, t0.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkBackupRunSucceeded(ctx, done.ID, "k", 1, "h", 0, "", t0.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}

	finished := t0.Add(time.Hour)
	affected, err := s.MarkStaleBackupRunsFailed(ctx, finished, StaleBackupMessage)
	if err != nil {
		t.Fatalf("MarkStaleBackupRunsFailed: %v", err)
	}
	if affected != 2 {
		t.Errorf("affected = %d, want 2", affected)
	}
	for _, id := range []string{running1.ID, running2.ID} {
		run, ok, err := s.GetBackupRun(ctx, id)
		if err != nil || !ok {
			t.Fatalf("GetBackupRun %s: ok=%v err=%v", id, ok, err)
		}
		if run.Status != BackupStatusFailed || run.Message != StaleBackupMessage ||
			run.FinishedAt == nil || *run.FinishedAt != FormatTime(finished) {
			t.Errorf("stale run = %+v", run)
		}
	}
	doneRun, _, _ := s.GetBackupRun(ctx, done.ID)
	if doneRun.Status != BackupStatusSucceeded || doneRun.Message != "" {
		t.Errorf("succeeded run was modified: %+v", doneRun)
	}

	affected, err = s.MarkStaleBackupRunsFailed(ctx, finished.Add(time.Minute), StaleBackupMessage)
	if err != nil {
		t.Fatal(err)
	}
	if affected != 0 {
		t.Errorf("second affected = %d, want 0", affected)
	}
}

func TestSettingsGetPut(t *testing.T) {
	s := openTestStore(t, clock.NewFake(testT0))
	ctx := context.Background()

	if _, ok, err := s.GetSetting(ctx, "missing"); err != nil || ok {
		t.Fatalf("GetSetting missing: ok=%v err=%v", ok, err)
	}
	if err := s.PutSetting(ctx, SettingLastBackupSuccessAt, "2026-12-30T08:00:00.000Z"); err != nil {
		t.Fatalf("PutSetting: %v", err)
	}
	got, ok, err := s.GetSetting(ctx, SettingLastBackupSuccessAt)
	if err != nil || !ok || got != "2026-12-30T08:00:00.000Z" {
		t.Errorf("GetSetting = %q ok=%v err=%v", got, ok, err)
	}
	if err := s.PutSetting(ctx, SettingLastBackupSuccessAt, "2026-12-31T08:00:00.000Z"); err != nil {
		t.Fatalf("PutSetting update: %v", err)
	}
	got, _, _ = s.GetSetting(ctx, SettingLastBackupSuccessAt)
	if got != "2026-12-31T08:00:00.000Z" {
		t.Errorf("updated setting = %q", got)
	}
}

func TestSnapshotToFileConsistentAndPrivate(t *testing.T) {
	s := openTestStore(t, clock.NewFake(testT0))
	ctx := context.Background()
	mustCreateNote(t, s, noteID(1), Fields{Title: "snap", Body: "snapshot body", Tags: []string{}})

	dir := filepath.Join(t.TempDir(), "it's snapshot dir")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "snapshot.db")
	if err := s.SnapshotToFile(ctx, target); err != nil {
		t.Fatalf("SnapshotToFile: %v", err)
	}
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatalf("stat snapshot: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("snapshot mode = %v, want 0600", fi.Mode().Perm())
	}

	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(target)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var check string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil {
		t.Fatalf("integrity_check: %v", err)
	}
	if check != "ok" {
		t.Errorf("integrity_check = %q, want ok", check)
	}
	var title, body string
	if err := db.QueryRow(`SELECT title, body FROM notes WHERE id = ?`, noteID(1)).Scan(&title, &body); err != nil {
		t.Fatalf("query snapshot notes: %v", err)
	}
	if title != "snap" || body != "snapshot body" {
		t.Errorf("snapshot note = %q/%q", title, body)
	}

	// Changes after the snapshot do not affect it.
	mustCreateNote(t, s, noteID(2), Fields{Title: "later", Body: "after", Tags: []string{}})
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notes`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("snapshot note count = %d, want 1 (snapshot must be independent)", count)
	}

	// VACUUM INTO refuses an existing target, and our helper surfaces it.
	if err := s.SnapshotToFile(ctx, target); err == nil {
		t.Errorf("SnapshotToFile over existing target succeeded, want error")
	}
}

func stringLower(s string) string {
	out := []byte(s)
	for i, b := range out {
		if b >= 'A' && b <= 'Z' {
			out[i] = b + ('a' - 'A')
		}
	}
	return string(out)
}
