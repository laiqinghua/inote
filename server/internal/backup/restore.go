package backup

import (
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
	"syscall"
	"time"

	"inote/server/internal/store"
)

// RestoreOptions controls Restore.
type RestoreOptions struct {
	From   string // "latest" or an exact managed object key
	Target string // destination database path
	Force  bool   // replace an existing target (keeping a .bak-* copy)
}

// RestoreSummary is the JSON summary printed by the restore CLI.
type RestoreSummary struct {
	OK               bool    `json:"ok"`
	ObjectKey        string  `json:"object_key"`
	SHA256           string  `json:"sha256"`
	Target           string  `json:"target"`
	BackupOfPrevious *string `json:"backup_of_previous"`
	SchemaVersion    int     `json:"schema_version"`
	LiveNotes        int64   `json:"live_notes"`
	DeletedNotes     int64   `json:"deleted_notes"`
	LatestSeq        int64   `json:"latest_seq"`
}

type restoreDBInfo struct {
	SchemaVersion int
	LiveNotes     int64
	DeletedNotes  int64
	LatestSeq     int64
}

var requiredRestoreTables = []string{
	"notes", "changes", "sync_ops", "settings", "backup_runs", "schema_migrations",
}

// Restore downloads a backup object, verifies its hash, gunzips and validates
// the SQLite database, then atomically installs it at opts.Target. On any
// failure before the final commit the target is left untouched.
func (m *Manager) Restore(ctx context.Context, opts RestoreOptions) (RestoreSummary, error) {
	if m == nil || !m.cfg.Enabled {
		return RestoreSummary{}, ErrDisabled
	}
	if m.s3 == nil {
		return RestoreSummary{}, errors.New("s3 client is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	from := strings.TrimSpace(opts.From)
	if from == "" {
		return RestoreSummary{}, errors.New("restore source (--from-s3) is required")
	}
	targetRaw := strings.TrimSpace(opts.Target)
	if targetRaw == "" {
		return RestoreSummary{}, errors.New("restore target (--to) is required")
	}
	target, err := filepath.Abs(targetRaw)
	if err != nil {
		return RestoreSummary{}, fmt.Errorf("resolve target path: %w", err)
	}
	target = filepath.Clean(target)

	// 1. Validate target before any mutation.
	exists, err := pathExists(target)
	if err != nil {
		return RestoreSummary{}, fmt.Errorf("stat target: %w", err)
	}
	if exists {
		if !opts.Force {
			return RestoreSummary{}, fmt.Errorf("target %q already exists (use --force to replace)", target)
		}
		if fi, err := os.Lstat(target); err == nil && fi.IsDir() {
			return RestoreSummary{}, fmt.Errorf("target %q is a directory", target)
		}
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, m.cfg.Timeout)
	defer cancel()

	// 2. Resolve object (read-only listing/validation).
	key, err := m.resolveRestoreObject(timeoutCtx, from)
	if err != nil {
		return RestoreSummary{}, err
	}

	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return RestoreSummary{}, fmt.Errorf("create target directory: %w", err)
	}

	// 3. Download to a temp file in the target directory (0600).
	gzFile, err := os.CreateTemp(dir, ".inote-restore-*.db.gz")
	if err != nil {
		return RestoreSummary{}, fmt.Errorf("create temp download file: %w", err)
	}
	gzPath := gzFile.Name()
	_ = gzFile.Chmod(0o600)
	gzOpen := true
	defer func() {
		if gzOpen {
			_ = gzFile.Close()
		}
		_ = os.Remove(gzPath)
	}()

	out, err := m.s3.GetObject(timeoutCtx, key)
	if err != nil {
		return RestoreSummary{}, fmt.Errorf("download %s: %w", key, err)
	}
	if _, err := gzFile.Write(out.Body); err != nil {
		return RestoreSummary{}, fmt.Errorf("write downloaded object: %w", err)
	}
	if err := gzFile.Close(); err != nil {
		gzOpen = false
		return RestoreSummary{}, fmt.Errorf("close downloaded object: %w", err)
	}
	gzOpen = false

	// 4. Verify SHA-256 of the downloaded (gzip) bytes against metadata.
	sum := sha256.Sum256(out.Body)
	computed := hex.EncodeToString(sum[:])
	metaSha := strings.ToLower(strings.TrimSpace(metadataValue(out.Metadata, "sha256")))
	if metaSha == "" {
		return RestoreSummary{}, errors.New("object metadata sha256 is missing")
	}
	if metaSha != computed {
		return RestoreSummary{}, fmt.Errorf("sha256 mismatch: metadata %s, downloaded %s", metaSha, computed)
	}

	// 5. Gunzip to a temp db file in the target directory (0600).
	dbFile, err := os.CreateTemp(dir, ".inote-restore-*.db")
	if err != nil {
		return RestoreSummary{}, fmt.Errorf("create temp database file: %w", err)
	}
	dbPath := dbFile.Name()
	_ = dbFile.Chmod(0o600)
	dbOpen := true
	defer func() {
		if dbOpen {
			_ = dbFile.Close()
		}
		_ = os.Remove(dbPath)
	}()
	if err := gunzipFileTo(gzPath, dbFile); err != nil {
		return RestoreSummary{}, err
	}
	if err := dbFile.Sync(); err != nil {
		return RestoreSummary{}, fmt.Errorf("sync temp database: %w", err)
	}
	if err := dbFile.Close(); err != nil {
		dbOpen = false
		return RestoreSummary{}, fmt.Errorf("close temp database: %w", err)
	}
	dbOpen = false

	// 6. Validate integrity, required tables, schema version and collect stats.
	info, err := validateRestoreDB(timeoutCtx, dbPath)
	if err != nil {
		return RestoreSummary{}, err
	}

	// 7. Commit atomically, keeping a backup of any existing database.
	backupOf, err := m.commitRestore(target, dbPath, opts.Force)
	if err != nil {
		return RestoreSummary{}, err
	}

	return RestoreSummary{
		OK:               true,
		ObjectKey:        key,
		SHA256:           computed,
		Target:           target,
		BackupOfPrevious: backupOf,
		SchemaVersion:    info.SchemaVersion,
		LiveNotes:        info.LiveNotes,
		DeletedNotes:     info.DeletedNotes,
		LatestSeq:        info.LatestSeq,
	}, nil
}

func (m *Manager) resolveRestoreObject(ctx context.Context, from string) (string, error) {
	if from == "latest" {
		objs, err := m.listManagedObjects(ctx)
		if err != nil {
			return "", fmt.Errorf("list backup objects: %w", err)
		}
		if len(objs) == 0 {
			return "", ErrNoBackups
		}
		best := objs[0]
		for _, obj := range objs[1:] {
			if newerObject(obj, best) {
				best = obj
			}
		}
		return best.Key, nil
	}
	base := normalizePrefix(m.cfg.Prefix) + backupsSubdir
	if !strings.HasPrefix(from, base) {
		return "", fmt.Errorf("object key %q is not under configured prefix %q", from, base)
	}
	if _, ok := parseManagedKey(m.cfg.Prefix, from); !ok {
		return "", fmt.Errorf("object key %q does not match the backup naming pattern", from)
	}
	return from, nil
}

func metadataValue(md map[string]string, key string) string {
	if v, ok := md[key]; ok {
		return v
	}
	for k, v := range md {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

func pathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

func gunzipFileTo(gzPath string, dst *os.File) error {
	in, err := os.Open(gzPath)
	if err != nil {
		return fmt.Errorf("open downloaded archive: %w", err)
	}
	defer in.Close()
	zr, err := gzip.NewReader(in)
	if err != nil {
		return fmt.Errorf("invalid gzip stream: %w", err)
	}
	if _, err := io.Copy(dst, zr); err != nil {
		_ = zr.Close()
		return fmt.Errorf("gunzip: %w", err)
	}
	if err := zr.Close(); err != nil {
		return fmt.Errorf("gunzip: %w", err)
	}
	return nil
}

func validateRestoreDB(ctx context.Context, path string) (restoreDBInfo, error) {
	db, err := openReadOnlySQLite(path)
	if err != nil {
		return restoreDBInfo{}, fmt.Errorf("open restored database: %w", err)
	}
	defer db.Close()

	// integrity_check must return exactly one row: "ok".
	rows, err := db.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return restoreDBInfo{}, fmt.Errorf("integrity_check: %w", err)
	}
	var results []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			return restoreDBInfo{}, fmt.Errorf("integrity_check scan: %w", err)
		}
		results = append(results, s)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return restoreDBInfo{}, fmt.Errorf("integrity_check rows: %w", err)
	}
	rows.Close()
	if len(results) != 1 || results[0] != "ok" {
		return restoreDBInfo{}, fmt.Errorf("integrity_check failed: %s", strings.Join(results, "; "))
	}

	// Required tables must all exist.
	placeholders := make([]string, len(requiredRestoreTables))
	args := make([]any, len(requiredRestoreTables))
	for i, name := range requiredRestoreTables {
		placeholders[i] = "?"
		args[i] = name
	}
	query := `SELECT name FROM sqlite_master WHERE type = 'table' AND name IN (` + strings.Join(placeholders, ", ") + `)`
	trows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return restoreDBInfo{}, fmt.Errorf("inspect tables: %w", err)
	}
	present := make(map[string]bool)
	for trows.Next() {
		var name string
		if err := trows.Scan(&name); err != nil {
			trows.Close()
			return restoreDBInfo{}, fmt.Errorf("inspect tables scan: %w", err)
		}
		present[name] = true
	}
	if err := trows.Err(); err != nil {
		trows.Close()
		return restoreDBInfo{}, fmt.Errorf("inspect tables rows: %w", err)
	}
	trows.Close()
	var missing []string
	for _, name := range requiredRestoreTables {
		if !present[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return restoreDBInfo{}, fmt.Errorf("restored database is missing required tables: %s", strings.Join(missing, ", "))
	}

	var info restoreDBInfo
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&info.SchemaVersion); err != nil {
		return restoreDBInfo{}, fmt.Errorf("read schema version: %w", err)
	}
	if info.SchemaVersion > store.SchemaVersion() {
		return restoreDBInfo{}, fmt.Errorf("backup schema version %d is newer than supported version %d; use a newer inote-server", info.SchemaVersion, store.SchemaVersion())
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notes WHERE deleted = 0`).Scan(&info.LiveNotes); err != nil {
		return restoreDBInfo{}, fmt.Errorf("count live notes: %w", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notes WHERE deleted = 1`).Scan(&info.DeletedNotes); err != nil {
		return restoreDBInfo{}, fmt.Errorf("count deleted notes: %w", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM changes`).Scan(&info.LatestSeq); err != nil {
		return restoreDBInfo{}, fmt.Errorf("read latest seq: %w", err)
	}
	return info, nil
}

type movedRestoreFile struct {
	from string
	to   string
}

func (m *Manager) commitRestore(target, tempDB string, force bool) (*string, error) {
	exists, err := pathExists(target)
	if err != nil {
		return nil, fmt.Errorf("stat target: %w", err)
	}
	if exists && !force {
		return nil, fmt.Errorf("target %q already exists (use --force to replace)", target)
	}

	dir := filepath.Dir(target)
	if !exists {
		if err := os.Rename(tempDB, target); err != nil {
			return nil, fmt.Errorf("install restored database: %w", err)
		}
		if err := syncDir(dir); err != nil {
			return nil, fmt.Errorf("sync target directory: %w", err)
		}
		return nil, nil
	}

	backupPath, err := uniqueBackupPath(target, m.clock.Now().UTC())
	if err != nil {
		return nil, fmt.Errorf("choose backup name: %w", err)
	}

	var moved []movedRestoreFile
	rollback := func() {
		for i := len(moved) - 1; i >= 0; i-- {
			_ = os.Rename(moved[i].to, moved[i].from)
		}
	}

	if err := os.Rename(target, backupPath); err != nil {
		return nil, fmt.Errorf("move existing target to backup: %w", err)
	}
	moved = append(moved, movedRestoreFile{from: target, to: backupPath})

	for _, suffix := range []string{"-wal", "-shm"} {
		src := target + suffix
		ok, err := pathExists(src)
		if err != nil {
			rollback()
			return nil, fmt.Errorf("stat sidecar %s: %w", src, err)
		}
		if !ok {
			continue
		}
		dst := backupPath + suffix
		if err := os.Rename(src, dst); err != nil {
			rollback()
			return nil, fmt.Errorf("move sidecar %s to backup: %w", src, err)
		}
		moved = append(moved, movedRestoreFile{from: src, to: dst})
	}

	if err := os.Rename(tempDB, target); err != nil {
		rollback()
		return nil, fmt.Errorf("install restored database: %w", err)
	}
	if err := syncDir(dir); err != nil {
		_ = os.Remove(target)
		rollback()
		return nil, fmt.Errorf("sync target directory: %w", err)
	}
	return &backupPath, nil
}

func uniqueBackupPath(target string, now time.Time) (string, error) {
	base := target + ".bak-" + now.UTC().Format(keyTimeLayout)
	for i := 0; ; i++ {
		candidate := base
		if i > 0 {
			candidate = fmt.Sprintf("%s-%d", base, i)
		}
		taken := false
		for _, p := range []string{candidate, candidate + "-wal", candidate + "-shm"} {
			ok, err := pathExists(p)
			if err != nil {
				return "", err
			}
			if ok {
				taken = true
				break
			}
		}
		if !taken {
			return candidate, nil
		}
	}
}

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil && !errors.Is(syncErr, syscall.EINVAL) && !errors.Is(syncErr, syscall.ENOTSUP) {
		return syncErr
	}
	return closeErr
}
