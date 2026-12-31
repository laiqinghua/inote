// Package store owns the SQLite database: schema migrations, note state,
// the append-only change log, search and sync-idempotency records.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
	_ "modernc.org/sqlite" // pure-Go SQLite driver

	"inote/server/internal/clock"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// ftsMigrationVersion is the migration that installs the FTS5 trigram index.
// It is skipped when the SQLite build does not support the trigram tokenizer,
// in which case all searches fall back to LIKE.
const ftsMigrationVersion = 2

type migration struct {
	version int
	name    string
	sql     string
}

var (
	migrationsOnce sync.Once
	migrationsList []migration
	migrationsErr  error
)

func loadMigrations() ([]migration, error) {
	migrationsOnce.Do(func() {
		entries, err := fs.ReadDir(migrationFS, "migrations")
		if err != nil {
			migrationsErr = err
			return
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
				continue
			}
			names = append(names, e.Name())
		}
		sort.Strings(names)
		for _, name := range names {
			prefix, _, ok := strings.Cut(name, "_")
			if !ok {
				migrationsErr = fmt.Errorf("migration %q: missing version prefix", name)
				return
			}
			version, err := strconv.Atoi(prefix)
			if err != nil || version <= 0 {
				migrationsErr = fmt.Errorf("migration %q: invalid version prefix", name)
				return
			}
			data, err := migrationFS.ReadFile("migrations/" + name)
			if err != nil {
				migrationsErr = err
				return
			}
			migrationsList = append(migrationsList, migration{version: version, name: name, sql: string(data)})
		}
		for i := 1; i < len(migrationsList); i++ {
			if migrationsList[i].version <= migrationsList[i-1].version {
				migrationsErr = fmt.Errorf("migrations are not strictly ordered by version: %s", migrationsList[i].name)
				return
			}
		}
	})
	return migrationsList, migrationsErr
}

// SchemaVersion returns the highest embedded migration version.
func SchemaVersion() int {
	ms, err := loadMigrations()
	if err != nil || len(ms) == 0 {
		return 0
	}
	return ms[len(ms)-1].version
}

// Store is a handle to the SQLite database.
type Store struct {
	db         *sql.DB
	writeMu    sync.Mutex
	clock      clock.Clock
	ftsEnabled bool
}

// Option customizes Open.
type Option func(*openOptions)

type openOptions struct {
	clock clock.Clock
}

// WithClock injects a clock for note/change timestamps.
func WithClock(c clock.Clock) Option {
	return func(o *openOptions) {
		if c != nil {
			o.clock = c
		}
	}
}

// probeTrigramSupport reports whether the SQLite build can create an FTS5
// trigram table. It is a variable so tests can exercise the LIKE fallback.
var probeTrigramSupport = func(ctx context.Context, db *sql.DB) bool {
	conn, err := db.Conn(ctx)
	if err != nil {
		return false
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `CREATE VIRTUAL TABLE temp.notes_fts_probe USING fts5(x, tokenize='trigram case_sensitive 0 remove_diacritics 0')`); err != nil {
		return false
	}
	_, _ = conn.ExecContext(ctx, `DROP TABLE temp.notes_fts_probe`)
	return true
}

// Open opens (creating if necessary) the SQLite database at path, configures
// WAL mode and applies pending migrations.
func Open(path string, opts ...Option) (*Store, error) {
	o := openOptions{clock: clock.System{}}
	for _, opt := range opts {
		opt(&o)
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}

	dsn := buildDSN(absPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// WAL allows concurrent readers; a single in-process writer is serialized
	// by Store.writeMu.
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(8)

	ctx := context.Background()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	s := &Store{
		db:         db,
		clock:      o.clock,
		ftsEnabled: probeTrigramSupport(ctx, db),
	}

	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func buildDSN(absPath string) string {
	u := &url.URL{Path: filepath.ToSlash(absPath)}
	q := url.Values{}
	for _, pragma := range []string{
		"busy_timeout(5000)",
		"journal_mode(WAL)",
		"foreign_keys(ON)",
		"synchronous(NORMAL)",
	} {
		q.Add("_pragma", pragma)
	}
	// Every explicit transaction starts with BEGIN IMMEDIATE so writers do not
	// fail late on lock upgrades.
	q.Set("_txlock", "immediate")
	return "file:" + u.EscapedPath() + "?" + q.Encode()
}

func (s *Store) migrate(ctx context.Context) error {
	ms, err := loadMigrations()
	if err != nil {
		return fmt.Errorf("load migrations: %w", err)
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	applied := make(map[int]bool)
	rows, err := s.db.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("read schema_migrations: %w", err)
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return fmt.Errorf("scan schema_migrations: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate schema_migrations: %w", err)
	}

	for _, m := range ms {
		if applied[m.version] {
			continue
		}
		if m.version == ftsMigrationVersion && !s.ftsEnabled {
			// Trigram tokenizer unavailable: leave this migration pending and
			// fall back to LIKE. A later binary with FTS support can apply it.
			continue
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			tx.Rollback()
			return fmt.Errorf("apply migration %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
			m.version, FormatTime(s.clock.Now()),
		); err != nil {
			tx.Rollback()
			return fmt.Errorf("record migration %s: %w", m.name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %s: %w", m.name, err)
		}
	}
	return nil
}

// Close closes the underlying database.
func (s *Store) Close() error {
	return s.db.Close()
}

// Ping verifies database availability.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.db.PingContext(ctx); err != nil {
		return err
	}
	var one int
	return s.db.QueryRowContext(ctx, `SELECT 1`).Scan(&one)
}

// FTSEnabled reports whether substring search uses the FTS5 trigram index
// (false means the LIKE fallback is used for all queries).
func (s *Store) FTSEnabled() bool {
	return s.ftsEnabled
}

// NewNoteID generates a new UUID v7 identifier for a note.
func NewNoteID() (string, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return "", fmt.Errorf("generate note id: %w", err)
	}
	return id.String(), nil
}

// Tx exposes transactional domain operations. It must only be used inside the
// callback passed to Store.WriteTx.
type Tx struct {
	tx    *sql.Tx
	clock clock.Clock
}

func (t *Tx) now() string {
	return FormatTime(t.clock.Now())
}

// WriteTx runs fn inside a serialized write transaction (BEGIN IMMEDIATE). The
// whole transaction is rolled back if fn returns an error or panics.
func (s *Store) WriteTx(ctx context.Context, fn func(tx *Tx) error) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin write transaction: %w", err)
	}
	defer tx.Rollback()

	if err := fn(&Tx{tx: tx, clock: s.clock}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit write transaction: %w", err)
	}
	return nil
}

// LatestSeq returns the current maximum change sequence number (0 if none).
func (s *Store) LatestSeq(ctx context.Context) (int64, error) {
	var seq int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM changes`).Scan(&seq); err != nil {
		return 0, fmt.Errorf("query latest seq: %w", err)
	}
	return seq, nil
}

// ErrNotFound is returned by read helpers when a requested row does not exist.
var ErrNotFound = errors.New("not found")
