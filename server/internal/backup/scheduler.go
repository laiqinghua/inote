package backup

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"inote/server/internal/store"
)

const schedulerTickInterval = time.Minute

// Start cleans up stale running rows and, when enabled, runs the startup
// catch-up check and launches the periodic scheduler. Calling Start on a
// disabled manager is a no-op.
func (m *Manager) Start() error {
	if m == nil || !m.cfg.Enabled {
		return nil
	}
	if m.store == nil {
		return errors.New("store is not configured")
	}

	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return ErrStopped
	}
	if m.schedStarted {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()

	cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_, err := m.store.MarkStaleBackupRunsFailed(cleanupCtx, m.clock.Now().UTC(), store.StaleBackupMessage)
	cancel()
	if err != nil {
		return fmt.Errorf("clean up stale backup runs: %w", err)
	}

	now := m.clock.Now().UTC()
	if m.cfg.OnStart {
		m.maybeStartupBackup(now)
	}

	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return ErrStopped
	}
	if m.schedStarted {
		m.mu.Unlock()
		return nil
	}
	m.schedStarted = true
	schedCtx, schedCancel := context.WithCancel(context.Background())
	m.schedCancel = schedCancel
	m.wg.Add(1)
	m.mu.Unlock()

	go m.schedulerLoop(schedCtx)
	return nil
}

func (m *Manager) schedulerLoop(ctx context.Context) {
	defer m.wg.Done()
	ticker := time.NewTicker(schedulerTickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.tickScheduler(m.clock.Now().UTC())
		}
	}
}

// maybeStartupBackup triggers an asynchronous startup backup when due.
func (m *Manager) maybeStartupBackup(now time.Time) {
	due, err := m.backupDue(now)
	if err != nil {
		m.log().Warn("failed to evaluate backup schedule", "error", m.sanitizeError(err))
		return
	}
	if !due {
		return
	}
	if _, err := m.StartAsync(store.BackupTriggerStartup); err != nil && !errors.Is(err, ErrInProgress) {
		m.log().Warn("failed to start startup backup", "error", m.sanitizeError(err))
	}
}

// tickScheduler performs one periodic schedule check at now.
func (m *Manager) tickScheduler(now time.Time) {
	if m == nil || !m.cfg.Enabled {
		return
	}
	m.mu.Lock()
	running := m.running
	m.mu.Unlock()
	if running {
		return
	}
	due, err := m.backupDue(now)
	if err != nil {
		m.log().Warn("failed to evaluate backup schedule", "error", m.sanitizeError(err))
		return
	}
	if !due {
		return
	}
	if _, err := m.StartAsync(store.BackupTriggerScheduled); err != nil && !errors.Is(err, ErrInProgress) {
		m.log().Warn("failed to start scheduled backup", "error", m.sanitizeError(err))
	}
}

func (m *Manager) backupDue(now time.Time) (bool, error) {
	if m.store == nil {
		return false, errors.New("store is not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, ok, err := m.store.GetSetting(ctx, store.SettingLastBackupSuccessAt)
	if err != nil {
		return false, err
	}
	if !ok {
		return true, nil
	}
	last, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil {
		m.log().Warn("invalid last_backup_success_at setting; treating backup as due")
		return true, nil
	}
	return !now.Before(last.UTC().Add(m.Interval())), nil
}

// Stop cancels any in-flight backup and the scheduler, then waits for all
// manager goroutines to finish or for ctx to expire.
func (m *Manager) Stop(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	m.stopping = true
	runCancel := m.runCancel
	schedCancel := m.schedCancel
	m.mu.Unlock()

	if schedCancel != nil {
		schedCancel()
	}
	if runCancel != nil {
		runCancel()
	}

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
