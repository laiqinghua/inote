package backup

import (
	"context"
	"sync"
	"testing"
	"time"

	"inote/server/internal/store"
)

func waitForRunCount(t *testing.T, st *store.Store, want int) []store.BackupRun {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		runs, err := st.ListBackupRuns(context.Background(), 50)
		if err != nil {
			t.Fatalf("ListBackupRuns: %v", err)
		}
		running := false
		for _, r := range runs {
			if r.Status == store.BackupStatusRunning {
				running = true
			}
		}
		if len(runs) >= want && !running {
			return runs
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d completed runs; got %d (running=%v)", want, len(runs), running)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func stopManager(t *testing.T, env *testEnv) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := env.mgr.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestSchedulerStartupCatchUp(t *testing.T) {
	t.Run("no prior success triggers startup", func(t *testing.T) {
		env := newTestManager(t, nil)
		if err := env.mgr.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		runs := waitForRunCount(t, env.store, 1)
		if len(runs) != 1 {
			t.Fatalf("runs = %d, want 1", len(runs))
		}
		if runs[0].Trigger != store.BackupTriggerStartup {
			t.Errorf("trigger = %q, want startup", runs[0].Trigger)
		}
		if runs[0].Status != store.BackupStatusSucceeded {
			t.Errorf("status = %q, message=%q", runs[0].Status, runs[0].Message)
		}
		raw, ok, err := env.store.GetSetting(context.Background(), store.SettingLastBackupSuccessAt)
		if err != nil || !ok || raw != *runs[0].FinishedAt {
			t.Errorf("last_backup_success_at = %q ok=%v err=%v, want %q", raw, ok, err, *runs[0].FinishedAt)
		}
		stopManager(t, env)
	})

	t.Run("recent success is not due", func(t *testing.T) {
		env := newTestManager(t, nil)
		last := testT0.Add(-time.Hour)
		if err := env.store.PutSetting(context.Background(), store.SettingLastBackupSuccessAt, store.FormatTime(last)); err != nil {
			t.Fatal(err)
		}
		if err := env.mgr.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
		runs, err := env.store.ListBackupRuns(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) != 0 {
			t.Errorf("runs = %d, want 0 (backup not due)", len(runs))
		}
		if env.s3.putCount() != 0 {
			t.Errorf("PutObject called while not due")
		}
		stopManager(t, env)
	})

	t.Run("expired success triggers startup", func(t *testing.T) {
		env := newTestManager(t, nil)
		last := testT0.Add(-25 * time.Hour)
		if err := env.store.PutSetting(context.Background(), store.SettingLastBackupSuccessAt, store.FormatTime(last)); err != nil {
			t.Fatal(err)
		}
		if err := env.mgr.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		runs := waitForRunCount(t, env.store, 1)
		if runs[0].Trigger != store.BackupTriggerStartup {
			t.Errorf("trigger = %q, want startup", runs[0].Trigger)
		}
		stopManager(t, env)
	})

	t.Run("OnStart false does not trigger immediately", func(t *testing.T) {
		env := newTestManager(t, func(c *Config) { c.OnStart = false })
		if err := env.mgr.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
		runs, err := env.store.ListBackupRuns(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) != 0 {
			t.Errorf("runs = %d, want 0 with OnStart=false", len(runs))
		}
		stopManager(t, env)
	})
}

func TestSchedulerTickDueAndAdvance(t *testing.T) {
	env := newTestManager(t, func(c *Config) {
		c.OnStart = false
		c.Interval = 24 * time.Hour
	})
	now := testT0
	if err := env.store.PutSetting(context.Background(), store.SettingLastBackupSuccessAt, store.FormatTime(now.Add(-25*time.Hour))); err != nil {
		t.Fatal(err)
	}

	// Due now: triggers a scheduled backup and advances last success.
	env.clk.Set(now)
	env.mgr.tickScheduler(now)
	runs := waitForRunCount(t, env.store, 1)
	if len(runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(runs))
	}
	if runs[0].Trigger != store.BackupTriggerScheduled {
		t.Errorf("trigger = %q, want scheduled", runs[0].Trigger)
	}
	if runs[0].Status != store.BackupStatusSucceeded {
		t.Fatalf("status = %q, message=%q", runs[0].Status, runs[0].Message)
	}
	raw, ok, err := env.store.GetSetting(context.Background(), store.SettingLastBackupSuccessAt)
	if err != nil || !ok {
		t.Fatalf("GetSetting: ok=%v err=%v", ok, err)
	}
	wantLast := store.FormatTime(now)
	if raw != wantLast {
		t.Errorf("last_backup_success_at = %q, want %q", raw, wantLast)
	}

	// Before due: no run.
	beforeDue := now.Add(24*time.Hour - time.Second)
	env.clk.Set(beforeDue)
	env.mgr.tickScheduler(beforeDue)
	time.Sleep(30 * time.Millisecond)
	runs, err = env.store.ListBackupRuns(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Errorf("runs = %d before due, want 1", len(runs))
	}

	// At due: new scheduled run without prior setting (advance by setting last
	// success to due time first via clock? last success remains now, so due is
	// now+24h).
	due := now.Add(24 * time.Hour)
	env.clk.Set(due)
	env.mgr.tickScheduler(due)
	runs = waitForRunCount(t, env.store, 2)
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(runs))
	}
	if runs[0].Trigger != store.BackupTriggerScheduled {
		t.Errorf("newest trigger = %q, want scheduled", runs[0].Trigger)
	}
	if runs[0].StartedAt != store.FormatTime(due) {
		t.Errorf("newest started_at = %q, want %q", runs[0].StartedAt, store.FormatTime(due))
	}
	raw, _, _ = env.store.GetSetting(context.Background(), store.SettingLastBackupSuccessAt)
	if raw != store.FormatTime(due) {
		t.Errorf("last_backup_success_at = %q, want %q", raw, store.FormatTime(due))
	}
	stopManager(t, env)
}

func TestSchedulerSkipsWhileRunning(t *testing.T) {
	env := newTestManager(t, func(c *Config) { c.OnStart = false })
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	env.s3.putHook = func(ctx context.Context, in PutObjectInput) error {
		once.Do(func() { close(started) })
		<-release
		return nil
	}
	env.mgr.tickScheduler(testT0)
	<-started
	// Second tick while the first is still running must be skipped.
	env.mgr.tickScheduler(testT0.Add(time.Hour))
	runs, err := env.store.ListBackupRuns(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Errorf("runs = %d while running, want 1", len(runs))
	}
	if runs[0].Status != store.BackupStatusRunning {
		t.Errorf("status = %q, want running", runs[0].Status)
	}
	close(release)
	waitForRunCount(t, env.store, 1)
	stopManager(t, env)
}
