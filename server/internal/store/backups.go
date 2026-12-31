package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Backup run statuses and triggers (docs/api.md §4.2).
const (
	BackupStatusRunning   = "running"
	BackupStatusSucceeded = "succeeded"
	BackupStatusFailed    = "failed"

	BackupTriggerManual    = "manual"
	BackupTriggerScheduled = "scheduled"
	BackupTriggerStartup   = "startup"
	BackupTriggerCLI       = "cli"
)

// SettingLastBackupSuccessAt is the settings key holding the RFC 3339 UTC
// timestamp of the last successful backup.
const SettingLastBackupSuccessAt = "last_backup_success_at"

// StaleBackupMessage is recorded on runs interrupted by a server restart.
const StaleBackupMessage = "interrupted by restart"

// BackupRun is one backup_runs row (docs/api.md §4.2).
type BackupRun struct {
	ID             string  `json:"id"`
	Trigger        string  `json:"trigger"`
	Status         string  `json:"status"`
	ObjectKey      string  `json:"object_key"`
	SizeBytes      int64   `json:"size_bytes"`
	SHA256         string  `json:"sha256"`
	StartedAt      string  `json:"started_at"`
	FinishedAt     *string `json:"finished_at"`
	DeletedObjects int     `json:"deleted_objects"`
	Message        string  `json:"message"`
}

const backupRunColumns = `id, "trigger", status, object_key, size_bytes, sha256, started_at, finished_at, deleted_objects, message`

func scanBackupRun(scanner interface{ Scan(...any) error }) (BackupRun, error) {
	var run BackupRun
	var finished sql.NullString
	if err := scanner.Scan(
		&run.ID, &run.Trigger, &run.Status, &run.ObjectKey, &run.SizeBytes,
		&run.SHA256, &run.StartedAt, &finished, &run.DeletedObjects, &run.Message,
	); err != nil {
		return BackupRun{}, err
	}
	if finished.Valid {
		s := finished.String
		run.FinishedAt = &s
	}
	return run, nil
}

// CreateBackupRun inserts a new running backup_runs row with a fresh UUID v7.
func (s *Store) CreateBackupRun(ctx context.Context, trigger string, startedAt time.Time) (BackupRun, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return BackupRun{}, fmt.Errorf("generate backup run id: %w", err)
	}
	run := BackupRun{
		ID:        strings.ToLower(id.String()),
		Trigger:   trigger,
		Status:    BackupStatusRunning,
		StartedAt: FormatTime(startedAt),
	}
	err = s.WriteTx(ctx, func(tx *Tx) error {
		_, err := tx.tx.ExecContext(ctx,
			`INSERT INTO backup_runs (id, "trigger", status, started_at) VALUES (?, ?, ?, ?)`,
			run.ID, run.Trigger, run.Status, run.StartedAt,
		)
		return err
	})
	if err != nil {
		return BackupRun{}, fmt.Errorf("create backup run: %w", err)
	}
	return run, nil
}

// MarkBackupRunSucceeded marks a run succeeded, records its object details and
// updates settings.last_backup_success_at to finishedAt in one transaction.
func (s *Store) MarkBackupRunSucceeded(ctx context.Context, id, objectKey string, sizeBytes int64, sha256Hex string, deletedObjects int, message string, finishedAt time.Time) (BackupRun, error) {
	finished := FormatTime(finishedAt)
	if err := s.WriteTx(ctx, func(tx *Tx) error {
		res, err := tx.tx.ExecContext(ctx,
			`UPDATE backup_runs
			 SET status = ?, object_key = ?, size_bytes = ?, sha256 = ?, finished_at = ?, deleted_objects = ?, message = ?
			 WHERE id = ?`,
			BackupStatusSucceeded, objectKey, sizeBytes, sha256Hex, finished, deletedObjects, message, id,
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		_, err = tx.tx.ExecContext(ctx,
			`INSERT INTO settings (key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			SettingLastBackupSuccessAt, finished,
		)
		return err
	}); err != nil {
		return BackupRun{}, fmt.Errorf("mark backup run succeeded: %w", err)
	}
	run, ok, err := s.GetBackupRun(ctx, id)
	if err != nil {
		return BackupRun{}, err
	}
	if !ok {
		return BackupRun{}, ErrNotFound
	}
	return run, nil
}

// MarkBackupRunFailed marks a run failed with a sanitized message.
func (s *Store) MarkBackupRunFailed(ctx context.Context, id, message string, finishedAt time.Time) (BackupRun, error) {
	finished := FormatTime(finishedAt)
	if err := s.WriteTx(ctx, func(tx *Tx) error {
		res, err := tx.tx.ExecContext(ctx,
			`UPDATE backup_runs SET status = ?, finished_at = ?, message = ? WHERE id = ?`,
			BackupStatusFailed, finished, message, id,
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	}); err != nil {
		return BackupRun{}, fmt.Errorf("mark backup run failed: %w", err)
	}
	run, ok, err := s.GetBackupRun(ctx, id)
	if err != nil {
		return BackupRun{}, err
	}
	if !ok {
		return BackupRun{}, ErrNotFound
	}
	return run, nil
}

// GetBackupRun returns a backup run by ID. The bool reports existence.
func (s *Store) GetBackupRun(ctx context.Context, id string) (BackupRun, bool, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+backupRunColumns+` FROM backup_runs WHERE id = ?`, id)
	run, err := scanBackupRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return BackupRun{}, false, nil
	}
	if err != nil {
		return BackupRun{}, false, fmt.Errorf("get backup run: %w", err)
	}
	return run, true, nil
}

// ListBackupRuns returns up to limit backup runs, newest first (started_at
// DESC with id DESC as a deterministic tie-break), including running rows.
func (s *Store) ListBackupRuns(ctx context.Context, limit int) ([]BackupRun, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+backupRunColumns+` FROM backup_runs ORDER BY started_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list backup runs: %w", err)
	}
	defer rows.Close()
	runs := make([]BackupRun, 0, limit)
	for rows.Next() {
		run, err := scanBackupRun(rows)
		if err != nil {
			return nil, fmt.Errorf("scan backup run: %w", err)
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate backup runs: %w", err)
	}
	return runs, nil
}

// MarkStaleBackupRunsFailed marks any leftover running rows failed, recording
// finishedAt and message. It returns the number of rows updated.
func (s *Store) MarkStaleBackupRunsFailed(ctx context.Context, finishedAt time.Time, message string) (int64, error) {
	var affected int64
	err := s.WriteTx(ctx, func(tx *Tx) error {
		res, err := tx.tx.ExecContext(ctx,
			`UPDATE backup_runs SET status = ?, finished_at = ?, message = ? WHERE status = ?`,
			BackupStatusFailed, FormatTime(finishedAt), message, BackupStatusRunning,
		)
		if err != nil {
			return err
		}
		affected, err = res.RowsAffected()
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("mark stale backup runs failed: %w", err)
	}
	return affected, nil
}

// GetSetting returns a settings value. The bool reports existence.
func (s *Store) GetSetting(ctx context.Context, key string) (string, bool, error) {
	var value string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get setting %q: %w", key, err)
	}
	return value, true, nil
}

// PutSetting inserts or updates a settings value.
func (s *Store) PutSetting(ctx context.Context, key, value string) error {
	if err := s.WriteTx(ctx, func(tx *Tx) error {
		_, err := tx.tx.ExecContext(ctx,
			`INSERT INTO settings (key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			key, value,
		)
		return err
	}); err != nil {
		return fmt.Errorf("put setting %q: %w", key, err)
	}
	return nil
}

// SnapshotToFile writes a consistent snapshot of the database to target using
// VACUUM INTO on a dedicated connection. The resulting file is chmod 0600.
// It does not hold the process write mutex; gzip/upload happen outside.
func (s *Store) SnapshotToFile(ctx context.Context, target string) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire snapshot connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout = 5000`); err != nil {
		return fmt.Errorf("set snapshot busy_timeout: %w", err)
	}
	quoted := "'" + strings.ReplaceAll(target, "'", "''") + "'"
	if _, err := conn.ExecContext(ctx, `VACUUM INTO `+quoted); err != nil {
		return fmt.Errorf("vacuum into %q: %w", target, err)
	}
	if err := os.Chmod(target, 0o600); err != nil {
		return fmt.Errorf("chmod snapshot: %w", err)
	}
	return nil
}
