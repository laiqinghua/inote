// Package backup implements consistent SQLite snapshots, gzip compression,
// S3 upload, retention cleanup, scheduling and verified restore.
package backup

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"inote/server/internal/buildinfo"
	"inote/server/internal/clock"
	"inote/server/internal/store"
)

var (
	// ErrDisabled is returned when S3 backup is not configured.
	ErrDisabled = errors.New("s3 backup is disabled")
	// ErrInProgress is returned when a backup is already running.
	ErrInProgress = errors.New("backup already in progress")
	// ErrNoBackups is returned by restore when no managed backup objects exist.
	ErrNoBackups = errors.New("no backups found")
	// ErrStopped is returned when the manager is shutting down.
	ErrStopped = errors.New("backup manager is stopped")
)

const (
	defaultInterval    = 24 * time.Hour
	defaultTimeout     = 10 * time.Minute
	defaultKeepDaily   = 7
	defaultKeepWeekly  = 4
	defaultKeepMonthly = 6
	maxMessageLen      = 500
)

// Config configures the backup manager. Zero timing values are replaced with
// defaults by New.
type Config struct {
	Enabled     bool
	Prefix      string
	Interval    time.Duration
	OnStart     bool
	KeepDaily   int
	KeepWeekly  int
	KeepMonthly int
	Timeout     time.Duration
	SSE         string
	AppVersion  string
	TempDir     string // optional base directory for temporary snapshots
}

// DefaultConfig returns the disabled default backup configuration.
func DefaultConfig() Config {
	return Config{
		Prefix:      "inote/",
		Interval:    defaultInterval,
		OnStart:     true,
		KeepDaily:   defaultKeepDaily,
		KeepWeekly:  defaultKeepWeekly,
		KeepMonthly: defaultKeepMonthly,
		Timeout:     defaultTimeout,
		AppVersion:  buildinfo.Version,
	}
}

// Options configures New.
type Options struct {
	Store  *store.Store
	S3     S3API
	Clock  clock.Clock
	Logger *slog.Logger
	Config Config
	// RedactSecrets are scrubbed from persisted error messages.
	RedactSecrets []string
}

// Manager coordinates backups, scheduling and restores.
type Manager struct {
	store   *store.Store
	s3      S3API
	clock   clock.Clock
	logger  *slog.Logger
	cfg     Config
	redacts []string

	// Hooks overridden by tests.
	snapshotFn   func(ctx context.Context, target string) error
	quickCheckFn func(ctx context.Context, path string) error
	gzipFn       func(src, dst string) (sha256Hex string, size int64, err error)

	mu           sync.Mutex
	running      bool
	stopping     bool
	runCancel    context.CancelFunc
	schedStarted bool
	schedCancel  context.CancelFunc
	wg           sync.WaitGroup
}

// New constructs a Manager. When Config.Enabled is false the returned manager
// is safe to use for reporting defaults and history, and every run/restore
// operation returns ErrDisabled.
func New(opts Options) (*Manager, error) {
	cfg := opts.Config
	if cfg.Prefix == "" {
		cfg.Prefix = "inote/"
	}
	cfg.Prefix = normalizePrefix(cfg.Prefix)
	if cfg.Interval <= 0 {
		cfg.Interval = defaultInterval
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.AppVersion == "" {
		cfg.AppVersion = buildinfo.Version
	}
	clk := opts.Clock
	if clk == nil {
		clk = clock.System{}
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	redacts := make([]string, 0, len(opts.RedactSecrets))
	for _, s := range opts.RedactSecrets {
		if s != "" {
			redacts = append(redacts, s)
		}
	}
	return &Manager{
		store:   opts.Store,
		s3:      opts.S3,
		clock:   clk,
		logger:  logger,
		cfg:     cfg,
		redacts: redacts,
	}, nil
}

// Enabled reports whether S3 backup is configured.
func (m *Manager) Enabled() bool {
	return m != nil && m.cfg.Enabled
}

// Interval returns the configured backup interval.
func (m *Manager) Interval() time.Duration {
	if m == nil || m.cfg.Interval <= 0 {
		return defaultInterval
	}
	return m.cfg.Interval
}

// Retention returns the configured retention counts.
func (m *Manager) Retention() Retention {
	if m == nil {
		return Retention{
			Daily:   defaultKeepDaily,
			Weekly:  defaultKeepWeekly,
			Monthly: defaultKeepMonthly,
		}
	}
	return Retention{
		Daily:   m.cfg.KeepDaily,
		Weekly:  m.cfg.KeepWeekly,
		Monthly: m.cfg.KeepMonthly,
	}
}

func (m *Manager) log() *slog.Logger {
	if m.logger != nil {
		return m.logger
	}
	return slog.Default()
}

func (m *Manager) sanitizeError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	for _, secret := range m.redacts {
		if secret != "" {
			msg = strings.ReplaceAll(msg, secret, "[redacted]")
		}
	}
	msg = strings.TrimSpace(msg)
	if r := []rune(msg); len(r) > maxMessageLen {
		msg = string(r[:maxMessageLen]) + "..."
	}
	return msg
}

func (m *Manager) beginRun(ctx context.Context, trigger string, async bool) (store.BackupRun, time.Time, context.Context, error) {
	if m == nil || !m.cfg.Enabled {
		return store.BackupRun{}, time.Time{}, nil, ErrDisabled
	}
	if m.store == nil {
		return store.BackupRun{}, time.Time{}, nil, errors.New("store is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return store.BackupRun{}, time.Time{}, nil, ErrStopped
	}
	if m.running {
		m.mu.Unlock()
		return store.BackupRun{}, time.Time{}, nil, ErrInProgress
	}
	m.running = true
	parent, cancel := context.WithCancel(ctx)
	m.runCancel = cancel
	m.wg.Add(1)
	m.mu.Unlock()

	startedAt := m.clock.Now().UTC()
	run, err := m.store.CreateBackupRun(ctx, trigger, startedAt)
	if err != nil {
		cancel()
		m.releaseRun()
		return store.BackupRun{}, time.Time{}, nil, fmt.Errorf("create backup run: %w", err)
	}
	return run, startedAt, parent, nil
}

// releaseRun clears the running state and marks the wg work item done.
func (m *Manager) releaseRun() {
	m.mu.Lock()
	m.running = false
	m.runCancel = nil
	m.mu.Unlock()
	m.wg.Done()
}

// StartAsync reserves the backup slot, creates a running row and executes the
// backup in a goroutine. It returns the running run immediately.
func (m *Manager) StartAsync(trigger string) (store.BackupRun, error) {
	run, startedAt, parent, err := m.beginRun(context.Background(), trigger, true)
	if err != nil {
		return store.BackupRun{}, err
	}
	go func() {
		defer m.releaseRun()
		m.execute(parent, run, startedAt)
	}()
	return run, nil
}

// RunOnce executes a backup synchronously and returns the final backup run.
// Execution failures are recorded on the returned run (status failed, message
// set) with a nil error; ErrDisabled/ErrInProgress and setup failures are
// returned as errors.
func (m *Manager) RunOnce(ctx context.Context, trigger string) (store.BackupRun, error) {
	run, startedAt, parent, err := m.beginRun(ctx, trigger, false)
	if err != nil {
		return store.BackupRun{}, err
	}
	defer m.releaseRun()
	return m.execute(parent, run, startedAt), nil
}

func (m *Manager) execute(parent context.Context, run store.BackupRun, startedAt time.Time) store.BackupRun {
	ctx, cancel := context.WithTimeout(parent, m.cfg.Timeout)
	defer cancel()

	res, err := m.runBackup(ctx, run, startedAt)
	if err != nil {
		msg := m.sanitizeError(err)
		finishCtx, fcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer fcancel()
		finishedAt := m.clock.Now().UTC()
		updated, uerr := m.store.MarkBackupRunFailed(finishCtx, run.ID, msg, finishedAt)
		if uerr != nil {
			m.log().Error("failed to record backup failure", "run_id", run.ID, "error", uerr)
			finished := store.FormatTime(finishedAt)
			run.Status = store.BackupStatusFailed
			run.FinishedAt = &finished
			run.Message = msg
			return run
		}
		return updated
	}

	finishCtx, fcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer fcancel()
	finishedAt := m.clock.Now().UTC()
	updated, uerr := m.store.MarkBackupRunSucceeded(finishCtx, run.ID, res.objectKey, res.sizeBytes, res.sha256, res.deleted, res.message, finishedAt)
	if uerr != nil {
		m.log().Error("failed to record backup success", "run_id", run.ID, "error", uerr)
		finished := store.FormatTime(finishedAt)
		run.Status = store.BackupStatusSucceeded
		run.ObjectKey = res.objectKey
		run.SizeBytes = res.sizeBytes
		run.SHA256 = res.sha256
		run.FinishedAt = &finished
		run.DeletedObjects = res.deleted
		run.Message = res.message
		return run
	}
	return updated
}

type backupResult struct {
	objectKey string
	sizeBytes int64
	sha256    string
	deleted   int
	message   string
}

func (m *Manager) runBackup(ctx context.Context, run store.BackupRun, startedAt time.Time) (backupResult, error) {
	if err := ctx.Err(); err != nil {
		return backupResult{}, err
	}
	if m.s3 == nil {
		return backupResult{}, errors.New("s3 client is not configured")
	}

	tmpDir, err := os.MkdirTemp(m.cfg.TempDir, "inote-backup-")
	if err != nil {
		return backupResult{}, fmt.Errorf("create temp dir: %w", err)
	}
	_ = os.Chmod(tmpDir, 0o700)
	defer func() { _ = os.RemoveAll(tmpDir) }()

	snapPath := filepath.Join(tmpDir, "snapshot.db")
	if err := m.snapshot(ctx, snapPath); err != nil {
		return backupResult{}, fmt.Errorf("snapshot: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return backupResult{}, err
	}

	if err := m.quickCheck(ctx, snapPath); err != nil {
		return backupResult{}, fmt.Errorf("snapshot quick_check: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return backupResult{}, err
	}

	gzPath := filepath.Join(tmpDir, "snapshot.db.gz")
	sha, size, err := m.gzip(snapPath, gzPath)
	if err != nil {
		return backupResult{}, fmt.Errorf("gzip snapshot: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return backupResult{}, err
	}

	body, err := os.ReadFile(gzPath)
	if err != nil {
		return backupResult{}, fmt.Errorf("read snapshot archive: %w", err)
	}
	key := objectKey(m.cfg.Prefix, startedAt, run.ID)
	metadata := map[string]string{
		"sha256":         sha,
		"schema-version": fmt.Sprintf("%d", store.SchemaVersion()),
		"app-version":    m.cfg.AppVersion,
		"created-at":     startedAt.UTC().Format(time.RFC3339),
	}
	if err := m.s3.PutObject(ctx, PutObjectInput{
		Key:         key,
		Body:        body,
		ContentType: "application/gzip",
		Metadata:    metadata,
		SSE:         m.cfg.SSE,
	}); err != nil {
		return backupResult{}, fmt.Errorf("upload %s: %w", key, err)
	}

	// Upload succeeded: from here on the run remains succeeded even if
	// retention cleanup fails.
	deleted, cleanupErr := m.cleanupRetention(ctx, key)
	res := backupResult{
		objectKey: key,
		sizeBytes: size,
		sha256:    sha,
		deleted:   deleted,
	}
	if cleanupErr != nil {
		res.message = m.sanitizeError(fmt.Errorf("retention cleanup incomplete: %w", cleanupErr))
		m.log().Warn("backup retention cleanup failed", "run_id", run.ID, "error", m.sanitizeError(cleanupErr))
	}
	return res, nil
}

func (m *Manager) snapshot(ctx context.Context, target string) error {
	if m.snapshotFn != nil {
		return m.snapshotFn(ctx, target)
	}
	if m.store == nil {
		return errors.New("store is not configured")
	}
	return m.store.SnapshotToFile(ctx, target)
}

func (m *Manager) quickCheck(ctx context.Context, path string) error {
	if m.quickCheckFn != nil {
		return m.quickCheckFn(ctx, path)
	}
	return quickCheckFile(ctx, path)
}

func (m *Manager) gzip(src, dst string) (string, int64, error) {
	if m.gzipFn != nil {
		return m.gzipFn(src, dst)
	}
	return gzipFile(src, dst)
}

// gzipFile compresses src into dst (mode 0600) and returns the SHA-256 and
// size of the compressed output bytes.
func gzipFile(src, dst string) (string, int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	zw := gzip.NewWriter(io.MultiWriter(out, h))
	if _, err := io.Copy(zw, in); err != nil {
		_ = zw.Close()
		_ = out.Close()
		return "", 0, err
	}
	if err := zw.Close(); err != nil {
		_ = out.Close()
		return "", 0, err
	}
	if err := out.Close(); err != nil {
		return "", 0, err
	}
	fi, err := os.Stat(dst)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), fi.Size(), nil
}

func sqliteReadOnlyDSN(path string) string {
	u := &url.URL{Path: filepath.ToSlash(path)}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "busy_timeout(5000)")
	return "file:" + u.EscapedPath() + "?" + q.Encode()
}

func openReadOnlySQLite(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", sqliteReadOnlyDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// quickCheckFile verifies a snapshot file with PRAGMA quick_check.
func quickCheckFile(ctx context.Context, path string) error {
	db, err := openReadOnlySQLite(path)
	if err != nil {
		return fmt.Errorf("open snapshot: %w", err)
	}
	defer db.Close()

	rows, err := db.QueryContext(ctx, `PRAGMA quick_check`)
	if err != nil {
		return fmt.Errorf("quick_check: %w", err)
	}
	defer rows.Close()
	var results []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return fmt.Errorf("quick_check scan: %w", err)
		}
		results = append(results, s)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("quick_check rows: %w", err)
	}
	if len(results) != 1 || results[0] != "ok" {
		return fmt.Errorf("quick_check failed: %s", strings.Join(results, "; "))
	}
	return nil
}
