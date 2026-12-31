// Command inote-server runs the inote HTTP server and maintenance commands.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"inote/server/internal/backup"
	"inote/server/internal/buildinfo"
	"inote/server/internal/clock"
	"inote/server/internal/config"
	"inote/server/internal/httpapi"
	"inote/server/internal/store"
	"inote/server/internal/syncer"
)

// newS3Client is a package-level indirection so tests can supply a fake S3.
var newS3Client = backup.NewS3Client

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return serve(stdout, stderr)
	}

	switch args[0] {
	case "serve":
		return serve(stdout, stderr)
	case "version":
		fmt.Fprintf(stdout, "inote-server %s\napi_version %s\nschema_version %d\n",
			buildinfo.Version, buildinfo.APIVersion, store.SchemaVersion())
		return 0
	case "backup":
		return runBackup(args[1:], stdout, stderr)
	case "restore":
		return runRestore(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command %q\nusage: inote-server [serve|backup run|restore|version]\n", args[0])
		return 2
	}
}

func backupManagerConfig(cfg config.Config) backup.Config {
	return backup.Config{
		Enabled:     cfg.BackupEnabled(),
		Prefix:      cfg.S3.Prefix,
		Interval:    cfg.Backup.Interval,
		OnStart:     cfg.Backup.OnStart,
		KeepDaily:   cfg.Backup.KeepDaily,
		KeepWeekly:  cfg.Backup.KeepWeekly,
		KeepMonthly: cfg.Backup.KeepMonthly,
		Timeout:     cfg.Backup.Timeout,
		SSE:         cfg.S3.SSE,
		AppVersion:  buildinfo.Version,
	}
}

func redact(value string, secrets ...string) string {
	for _, s := range secrets {
		if s != "" {
			value = strings.ReplaceAll(value, s, "[redacted]")
		}
	}
	return value
}

func buildBackupManager(ctx context.Context, cfg config.Config, st *store.Store, clk clock.Clock, logger *slog.Logger) (*backup.Manager, error) {
	var s3api backup.S3API
	if cfg.BackupEnabled() {
		client, err := newS3Client(ctx, backup.S3ClientOptions{
			Bucket:          cfg.S3.Bucket,
			Region:          cfg.S3.Region,
			Endpoint:        cfg.S3.Endpoint,
			PathStyle:       cfg.S3.PathStyle,
			AccessKeyID:     cfg.S3.AccessKeyID,
			SecretAccessKey: cfg.S3.SecretAccessKey,
		})
		if err != nil {
			// S3 client initialization errors must not prevent the server
			// from starting; backups will fail and record the reason.
			logger.Warn("s3 client initialization failed; backups will fail",
				"error", redact(err.Error(), cfg.S3.SecretAccessKey, cfg.S3.AccessKeyID))
			s3api = backup.NewFailingS3(err)
		} else {
			s3api = client
		}
	}
	return backup.New(backup.Options{
		Store:         st,
		S3:            s3api,
		Clock:         clk,
		Logger:        logger,
		Config:        backupManagerConfig(cfg),
		RedactSecrets: []string{cfg.S3.SecretAccessKey, cfg.S3.AccessKeyID},
	})
}

func serve(stdout, stderr io.Writer) int {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	logger := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(logger)

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		logger.Error("failed to open database", "error", err)
		return 1
	}
	storeClosed := false
	defer func() {
		if !storeClosed {
			_ = st.Close()
		}
	}()

	clk := clock.System{}
	backups, err := buildBackupManager(context.Background(), cfg, st, clk, logger)
	if err != nil {
		logger.Error("failed to construct backup manager", "error", err)
		return 1
	}
	if cfg.BackupEnabled() {
		if err := backups.Start(); err != nil {
			logger.Warn("failed to start backup scheduler", "error", err)
		}
	}

	sy := syncer.New(st, nil)
	api := httpapi.New(httpapi.Config{
		Token:        cfg.Token,
		SessionTTL:   cfg.SessionTTL,
		SecureCookie: cfg.SecureCookie,
		Logger:       logger,
		Backups:      backups,
	}, st, sy)

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           api,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("inote-server listening",
			"addr", cfg.Addr,
			"version", buildinfo.Version,
			"fts_trigram", st.FTSEnabled(),
			"data_dir", cfg.DataDir,
			"backup_enabled", cfg.BackupEnabled(),
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	var serveErr error
	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Error("graceful shutdown failed", "error", err)
			_ = srv.Close()
		}
		serveErr = <-errCh
	case serveErr = <-errCh:
	}

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 15*time.Second)
	if err := backups.Stop(stopCtx); err != nil {
		logger.Warn("backup manager did not stop cleanly", "error", err)
	}
	stopCancel()

	if err := st.Close(); err != nil {
		logger.Warn("failed to close database", "error", err)
	}
	storeClosed = true

	if serveErr != nil {
		logger.Error("http server error", "error", serveErr)
		return 1
	}
	logger.Info("inote-server stopped")
	return 0
}

func runBackup(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "run" {
		fmt.Fprintln(stderr, "usage: inote-server backup run")
		return 2
	}
	if len(args) > 1 {
		fmt.Fprintf(stderr, "backup run: unexpected argument %q\nusage: inote-server backup run\n", args[1])
		return 2
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if !cfg.BackupEnabled() {
		fmt.Fprintln(stderr, "backup run: S3 backup is not configured (set INOTE_S3_BUCKET)")
		return 1
	}

	logger := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		fmt.Fprintf(stderr, "backup run: open database: %v\n", err)
		return 1
	}
	defer func() { _ = st.Close() }()

	mgr, err := buildBackupManager(context.Background(), cfg, st, clock.System{}, logger)
	if err != nil {
		fmt.Fprintf(stderr, "backup run: %v\n", err)
		return 1
	}

	run, err := mgr.RunOnce(context.Background(), store.BackupTriggerCLI)
	if err != nil {
		fmt.Fprintf(stderr, "backup run: %v\n", err)
		return 1
	}

	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(run); err != nil {
		fmt.Fprintf(stderr, "backup run: write output: %v\n", err)
		return 1
	}
	if run.Status != store.BackupStatusSucceeded {
		return 1
	}
	return 0
}

func runRestore(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	fs.SetOutput(stderr)
	from := fs.String("from-s3", "", "backup source: \"latest\" or an exact object key")
	to := fs.String("to", "", "target database path")
	force := fs.Bool("force", false, "replace an existing target database (keeps a .bak-* copy)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: inote-server restore --from-s3 <latest|object_key> --to <db_path> [--force]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "restore: unexpected argument %q\n", fs.Arg(0))
		fs.Usage()
		return 2
	}
	fromVal := strings.TrimSpace(*from)
	toVal := strings.TrimSpace(*to)
	if fromVal == "" || toVal == "" {
		fmt.Fprintln(stderr, "restore: --from-s3 and --to are required")
		fs.Usage()
		return 2
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if !cfg.BackupEnabled() {
		fmt.Fprintln(stderr, "restore: S3 backup is not configured (set INOTE_S3_BUCKET)")
		return 1
	}

	logger := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	fmt.Fprintln(stderr, "warning: stop inote-server before restoring; restoring while the server is running may corrupt data")

	mgr, err := buildBackupManager(context.Background(), cfg, nil, clock.System{}, logger)
	if err != nil {
		fmt.Fprintf(stderr, "restore: %v\n", err)
		return 1
	}

	summary, err := mgr.Restore(context.Background(), backup.RestoreOptions{
		From:   fromVal,
		Target: toVal,
		Force:  *force,
	})
	if err != nil {
		fmt.Fprintf(stderr, "restore: %v\n", err)
		return 1
	}

	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(summary); err != nil {
		fmt.Fprintf(stderr, "restore: write output: %v\n", err)
		return 1
	}
	return 0
}
