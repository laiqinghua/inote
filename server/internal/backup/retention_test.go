package backup

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"inote/server/internal/store"
)

func mkObjKey(t *testing.T, ts, id8 string) string {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		t.Fatalf("parse %q: %v", ts, err)
	}
	return objectKey("inote/", parsed, id8+"-0000-7000-8000-000000000000")
}

func TestRetentionKeepSetMatrix(t *testing.T) {
	type objSpec struct {
		ts   string
		id8  string
		keep bool
	}
	tests := []struct {
		name                   string
		now                    string
		daily, weekly, monthly int
		objs                   []objSpec
	}{
		{
			name:  "same day keeps newest only",
			now:   "2026-12-30T12:00:00Z",
			daily: 7,
			objs: []objSpec{
				{"2026-12-30T08:00:00Z", "aaaaaaaa", false},
				{"2026-12-30T09:00:00Z", "bbbbbbbb", false},
				{"2026-12-30T10:00:00Z", "cccccccc", true},
			},
		},
		{
			name:  "same timestamp tie breaks on key desc",
			now:   "2026-12-30T12:00:00Z",
			daily: 1,
			objs: []objSpec{
				{"2026-12-30T10:00:00Z", "aaaaaaaa", false},
				{"2026-12-30T10:00:00Z", "bbbbbbbb", true},
			},
		},
		{
			name:  "daily window boundary",
			now:   "2026-12-30T12:00:00Z",
			daily: 2,
			objs: []objSpec{
				{"2026-12-28T10:00:00Z", "aaaaaaaa", false},
				{"2026-12-29T09:00:00Z", "bbbbbbbb", false},
				{"2026-12-29T10:00:00Z", "cccccccc", true},
				{"2026-12-30T08:00:00Z", "dddddddd", false},
				{"2026-12-30T09:00:00Z", "eeeeeeee", true},
			},
		},
		{
			name:   "weekly window respects Monday boundary",
			now:    "2026-12-30T12:00:00Z",
			weekly: 2,
			objs: []objSpec{
				{"2026-12-20T23:59:00Z", "aaaaaaaa", false}, // week of Dec 14
				{"2026-12-21T00:00:00Z", "bbbbbbbb", false}, // prev week Mon
				{"2026-12-27T23:59:00Z", "cccccccc", true},  // prev week newest (Sun)
				{"2026-12-28T00:00:00Z", "dddddddd", false}, // current week Mon
				{"2026-12-30T08:00:00Z", "eeeeeeee", true},  // current week newest
			},
		},
		{
			name:    "month window boundary",
			now:     "2026-01-15T12:00:00Z",
			monthly: 2,
			objs: []objSpec{
				{"2025-11-30T23:59:00Z", "aaaaaaaa", false},
				{"2025-12-01T00:00:00Z", "bbbbbbbb", false},
				{"2025-12-31T23:59:00Z", "cccccccc", true},
				{"2026-01-01T00:00:00Z", "dddddddd", false},
				{"2026-01-15T08:00:00Z", "eeeeeeee", true},
			},
		},
		{
			name:    "year boundary union of tiers",
			now:     "2026-01-02T12:00:00Z",
			daily:   2,
			weekly:  1,
			monthly: 2,
			objs: []objSpec{
				{"2025-12-29T08:00:00Z", "aaaaaaaa", false}, // current ISO week, not newest
				{"2025-12-30T08:00:00Z", "bbbbbbbb", false},
				{"2025-12-31T23:00:00Z", "cccccccc", true}, // monthly Dec newest
				{"2026-01-01T10:00:00Z", "dddddddd", true}, // daily Jan 1 newest
				{"2026-01-02T09:00:00Z", "eeeeeeee", true}, // daily/weekly/monthly newest
			},
		},
		{
			name:   "zero daily weekly only",
			now:    "2026-12-30T12:00:00Z",
			weekly: 1,
			objs: []objSpec{
				{"2026-12-21T08:00:00Z", "aaaaaaaa", false},
				{"2026-12-28T08:00:00Z", "bbbbbbbb", false},
				{"2026-12-30T08:00:00Z", "cccccccc", true},
			},
		},
		{
			name: "all tiers zero keeps only extra",
			now:  "2026-12-30T12:00:00Z",
			objs: []objSpec{
				{"2026-12-30T08:00:00Z", "aaaaaaaa", false},
				{"2026-12-30T09:00:00Z", "bbbbbbbb", false},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, tt.now)
			if err != nil {
				t.Fatal(err)
			}
			objs := make([]managedObject, 0, len(tt.objs))
			want := make(map[string]bool)
			for _, spec := range tt.objs {
				key := mkObjKey(t, spec.ts, spec.id8)
				ts, _ := time.Parse(time.RFC3339, spec.ts)
				objs = append(objs, managedObject{Key: key, Time: ts})
				if spec.keep {
					want[key] = true
				}
			}
			extra := ""
			if tt.name == "all tiers zero keeps only extra" {
				extra = mkObjKey(t, "2026-12-30T11:00:00Z", "ffffffff")
				want = map[string]bool{extra: true}
			}
			got := retentionKeepSet(now, tt.daily, tt.weekly, tt.monthly, objs, extra)
			if len(got) != len(want) {
				t.Fatalf("keep set size = %d, want %d\n got: %v\nwant: %v", len(got), len(want), keysOf(got), keysOf(want))
			}
			for k := range want {
				if !got[k] {
					t.Errorf("expected key kept: %s\n got: %v\nwant: %v", k, keysOf(got), keysOf(want))
				}
			}
		})
	}
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestRetentionCleanupPaginationAndUnrelatedObjects(t *testing.T) {
	env := newTestManager(t, func(c *Config) {
		c.KeepDaily = 1
		c.KeepWeekly = 0
		c.KeepMonthly = 0
	})
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	env.clk.Set(now)
	env.s3.pageSize = 2

	managed := map[string]bool{}
	add := func(ts, id8 string) string {
		key := mkObjKey(t, ts, id8)
		env.s3.addObject(key, []byte("x"), map[string]string{})
		managed[key] = true
		return key
	}
	add("2026-12-30T08:00:00Z", "11111111")
	add("2026-12-30T09:00:00Z", "22222222")
	newestToday := add("2026-12-30T10:00:00Z", "33333333")
	add("2026-12-29T10:00:00Z", "44444444")
	add("2026-12-28T10:00:00Z", "55555555")
	add("2026-11-15T10:00:00Z", "66666666")
	add("2026-10-15T10:00:00Z", "77777777")

	unrelated := []string{
		"inote/backups/notes.txt",
		"inote/backups/2026/12/30/not-a-backup.db.gz",
		"inote/other/2026/12/30/inote-20261230T080000Z-aaaaaaaa.db.gz",
		"other/backups/2026/12/30/inote-20261230T080000Z-aaaaaaaa.db.gz",
		"inote/backups/2026/12/30/inote-20261230T080000Z-ABCDEF12.db.gz",
	}
	for _, k := range unrelated {
		env.s3.addObject(k, []byte("keep"), map[string]string{})
	}

	deleted, warn := env.mgr.cleanupRetention(context.Background(), newestToday)
	if warn != nil {
		t.Fatalf("cleanupRetention warning: %v", warn)
	}
	if deleted != len(managed)-1 {
		t.Errorf("deleted = %d, want %d", deleted, len(managed)-1)
	}
	for key := range managed {
		wantKept := key == newestToday
		if got := env.s3.hasObject(key); got != wantKept {
			t.Errorf("managed key %s present=%v, want %v", key, got, wantKept)
		}
	}
	for _, key := range unrelated {
		if !env.s3.hasObject(key) {
			t.Errorf("unrelated key %s was deleted", key)
		}
	}
	if env.s3.listCalls <= 1 {
		t.Errorf("listCalls = %d, want pagination over multiple pages", env.s3.listCalls)
	}
	hasNonEmptyToken := false
	for _, tok := range env.s3.listTokens {
		if tok != "" {
			hasNonEmptyToken = true
			break
		}
	}
	if !hasNonEmptyToken {
		t.Errorf("expected continuation token usage, tokens=%v", env.s3.listTokens)
	}
}

func TestRetentionDeleteFailureWarningAndRetry(t *testing.T) {
	env := newTestManager(t, func(c *Config) {
		c.KeepDaily = 1
		c.KeepWeekly = 0
		c.KeepMonthly = 0
	})
	oldFail := mkObjKey(t, "2026-12-30T06:00:00Z", "aaaaaaaa")
	oldDelete := mkObjKey(t, "2026-12-30T07:00:00Z", "bbbbbbbb")
	env.s3.addObject(oldFail, []byte("old"), map[string]string{})
	env.s3.addObject(oldDelete, []byte("old"), map[string]string{})
	env.s3.deleteFailure[oldFail] = true

	run, err := env.mgr.RunOnce(context.Background(), store.BackupTriggerManual)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if run.Status != store.BackupStatusSucceeded {
		t.Fatalf("status = %q, want succeeded", run.Status)
	}
	if run.DeletedObjects != 1 {
		t.Errorf("deleted_objects = %d, want 1", run.DeletedObjects)
	}
	if !strings.Contains(run.Message, "retention cleanup") {
		t.Errorf("message = %q, want retention cleanup warning", run.Message)
	}
	if !env.s3.hasObject(oldFail) {
		t.Errorf("failed delete object disappeared")
	}
	if env.s3.hasObject(oldDelete) {
		t.Errorf("successfully deleted object still present")
	}
	if !env.s3.hasObject(run.ObjectKey) {
		t.Errorf("newly uploaded object missing")
	}
	if _, ok, err := env.store.GetSetting(context.Background(), store.SettingLastBackupSuccessAt); err != nil || !ok {
		t.Errorf("last_backup_success_at not updated on cleanup warning: ok=%v err=%v", ok, err)
	}

	// Next run retries cleanup successfully.
	delete(env.s3.deleteFailure, oldFail)
	run2, err := env.mgr.RunOnce(context.Background(), store.BackupTriggerManual)
	if err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}
	if run2.Status != store.BackupStatusSucceeded {
		t.Fatalf("second status = %q, want succeeded", run2.Status)
	}
	if run2.Message != "" {
		t.Errorf("second message = %q, want empty", run2.Message)
	}
	if env.s3.hasObject(oldFail) {
		t.Errorf("old failed object was not retried/deleted by next run")
	}
	if run2.DeletedObjects < 1 {
		t.Errorf("second deleted_objects = %d, want >= 1", run2.DeletedObjects)
	}
}

func TestRetentionListFailureStillSucceeds(t *testing.T) {
	env := newTestManager(t, func(c *Config) {
		c.KeepDaily = 1
		c.KeepWeekly = 0
		c.KeepMonthly = 0
	})
	oldKey := mkObjKey(t, "2026-12-30T06:00:00Z", "aaaaaaaa")
	env.s3.addObject(oldKey, []byte("old"), map[string]string{})
	env.s3.listErr = fmt.Errorf("access denied")

	run, err := env.mgr.RunOnce(context.Background(), store.BackupTriggerManual)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if run.Status != store.BackupStatusSucceeded {
		t.Fatalf("status = %q, want succeeded", run.Status)
	}
	if run.DeletedObjects != 0 {
		t.Errorf("deleted_objects = %d, want 0", run.DeletedObjects)
	}
	if !strings.Contains(run.Message, "retention cleanup") || !strings.Contains(run.Message, "access denied") {
		t.Errorf("message = %q, want retention warning", run.Message)
	}
	if !env.s3.hasObject(oldKey) {
		t.Errorf("old object deleted despite list failure")
	}

	env.s3.listErr = nil
	run2, err := env.mgr.RunOnce(context.Background(), store.BackupTriggerManual)
	if err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}
	if run2.Status != store.BackupStatusSucceeded || run2.Message != "" {
		t.Errorf("second run status=%q message=%q", run2.Status, run2.Message)
	}
	if env.s3.hasObject(oldKey) {
		t.Errorf("old object not cleaned up on retry")
	}
}
