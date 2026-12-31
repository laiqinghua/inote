// Package config parses and validates server configuration from environment
// variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultAddr            = ":8080"
	DefaultDataDir         = "./data"
	DefaultSessionTTL      = 720 * time.Hour
	DBFileName             = "inote.db"
	DefaultS3Prefix        = "inote/"
	DefaultS3Region        = "us-east-1"
	DefaultBackupInterval  = 24 * time.Hour
	DefaultBackupTimeout   = 10 * time.Minute
	DefaultBackupKeepDaily = 7
	DefaultBackupKeepWeek  = 4
	DefaultBackupKeepMonth = 6
)

// S3Config holds S3 / S3-compatible object storage settings.
type S3Config struct {
	Bucket          string
	Prefix          string // normalized to end with "/"
	Region          string
	Endpoint        string
	PathStyle       bool
	AccessKeyID     string // never log this value
	SecretAccessKey string // never log this value
	SSE             string
}

// BackupConfig holds backup scheduling, retention and timeout settings.
type BackupConfig struct {
	Interval    time.Duration
	OnStart     bool
	KeepDaily   int
	KeepWeekly  int
	KeepMonthly int
	Timeout     time.Duration
}

// Config is the validated server configuration.
type Config struct {
	Addr         string
	DataDir      string
	DBPath       string
	Token        string // access token; never log this value
	SessionTTL   time.Duration
	SecureCookie bool
	LogLevel     slog.Level
	S3           S3Config
	Backup       BackupConfig
}

// BackupEnabled reports whether S3 backup is configured (bucket non-empty).
func (c Config) BackupEnabled() bool {
	return strings.TrimSpace(c.S3.Bucket) != ""
}

// NormalizeS3Prefix trims surrounding whitespace and slashes, falls back to
// the default prefix when empty and ensures exactly one trailing slash.
func NormalizeS3Prefix(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "/")
	if s == "" {
		return DefaultS3Prefix
	}
	return s + "/"
}

// Load reads configuration from the process environment and ensures the data
// directory exists.
func Load() (Config, error) {
	return LoadFrom(os.LookupEnv, os.ReadFile)
}

// LoadFrom is Load with injectable environment and file access for tests.
// It creates the data directory if needed.
func LoadFrom(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (Config, error) {
	addr := strings.TrimSpace(envOr(lookup, "INOTE_ADDR", DefaultAddr))
	if addr == "" {
		addr = DefaultAddr
	}

	dataDir := strings.TrimSpace(envOr(lookup, "INOTE_DATA_DIR", DefaultDataDir))
	if dataDir == "" {
		dataDir = DefaultDataDir
	}

	token, err := loadToken(lookup, readFile)
	if err != nil {
		return Config{}, err
	}

	ttl, err := loadSessionTTL(lookup)
	if err != nil {
		return Config{}, err
	}

	secureCookie, err := loadBool(lookup, "INOTE_SECURE_COOKIE", false)
	if err != nil {
		return Config{}, err
	}

	logLevel, err := loadLogLevel(lookup)
	if err != nil {
		return Config{}, err
	}

	s3cfg, err := loadS3Config(lookup)
	if err != nil {
		return Config{}, err
	}

	backupCfg, err := loadBackupConfig(lookup)
	if err != nil {
		return Config{}, err
	}

	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return Config{}, fmt.Errorf("create data directory %q: %w", dataDir, err)
	}

	return Config{
		Addr:         addr,
		DataDir:      dataDir,
		DBPath:       filepath.Join(dataDir, DBFileName),
		Token:        token,
		SessionTTL:   ttl,
		SecureCookie: secureCookie,
		LogLevel:     logLevel,
		S3:           s3cfg,
		Backup:       backupCfg,
	}, nil
}

func loadS3Config(lookup func(string) (string, bool)) (S3Config, error) {
	pathStyle, err := loadBool(lookup, "INOTE_S3_PATH_STYLE", false)
	if err != nil {
		return S3Config{}, err
	}
	region := strings.TrimSpace(envOr(lookup, "INOTE_S3_REGION", DefaultS3Region))
	if region == "" {
		region = DefaultS3Region
	}
	return S3Config{
		Bucket:          strings.TrimSpace(envOr(lookup, "INOTE_S3_BUCKET", "")),
		Prefix:          NormalizeS3Prefix(envOr(lookup, "INOTE_S3_PREFIX", DefaultS3Prefix)),
		Region:          region,
		Endpoint:        strings.TrimSpace(envOr(lookup, "INOTE_S3_ENDPOINT", "")),
		PathStyle:       pathStyle,
		AccessKeyID:     strings.TrimSpace(envOr(lookup, "INOTE_S3_ACCESS_KEY_ID", "")),
		SecretAccessKey: strings.TrimSpace(envOr(lookup, "INOTE_S3_SECRET_ACCESS_KEY", "")),
		SSE:             strings.TrimSpace(envOr(lookup, "INOTE_S3_SSE", "")),
	}, nil
}

func loadBackupConfig(lookup func(string) (string, bool)) (BackupConfig, error) {
	interval, err := loadPositiveDuration(lookup, "INOTE_BACKUP_INTERVAL", DefaultBackupInterval)
	if err != nil {
		return BackupConfig{}, err
	}
	timeout, err := loadPositiveDuration(lookup, "INOTE_BACKUP_TIMEOUT", DefaultBackupTimeout)
	if err != nil {
		return BackupConfig{}, err
	}
	onStart, err := loadBool(lookup, "INOTE_BACKUP_ON_START", true)
	if err != nil {
		return BackupConfig{}, err
	}
	daily, err := loadNonNegativeInt(lookup, "INOTE_BACKUP_KEEP_DAILY", DefaultBackupKeepDaily)
	if err != nil {
		return BackupConfig{}, err
	}
	weekly, err := loadNonNegativeInt(lookup, "INOTE_BACKUP_KEEP_WEEKLY", DefaultBackupKeepWeek)
	if err != nil {
		return BackupConfig{}, err
	}
	monthly, err := loadNonNegativeInt(lookup, "INOTE_BACKUP_KEEP_MONTHLY", DefaultBackupKeepMonth)
	if err != nil {
		return BackupConfig{}, err
	}
	return BackupConfig{
		Interval:    interval,
		OnStart:     onStart,
		KeepDaily:   daily,
		KeepWeekly:  weekly,
		KeepMonthly: monthly,
		Timeout:     timeout,
	}, nil
}

func loadPositiveDuration(lookup func(string) (string, bool), key string, def time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(envOr(lookup, key, def.String()))
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid configuration: %s %q: %w", key, raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid configuration: %s must be positive, got %s", key, d)
	}
	return d, nil
}

func loadNonNegativeInt(lookup func(string) (string, bool), key string, def int) (int, error) {
	raw := strings.TrimSpace(envOr(lookup, key, strconv.Itoa(def)))
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid configuration: %s %q must be a non-negative integer", key, raw)
	}
	if n < 0 {
		return 0, fmt.Errorf("invalid configuration: %s must be non-negative, got %d", key, n)
	}
	return n, nil
}

func envOr(lookup func(string) (string, bool), key, def string) string {
	v, ok := lookup(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func loadToken(lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (string, error) {
	// Whitespace-only values are treated as unset.
	envToken, _ := lookup("INOTE_TOKEN")
	envToken = strings.TrimSpace(envToken)
	envSet := envToken != ""

	filePath, _ := lookup("INOTE_TOKEN_FILE")
	filePath = strings.TrimSpace(filePath)
	fileSet := filePath != ""

	switch {
	case envSet && fileSet:
		return "", errors.New("invalid configuration: exactly one of INOTE_TOKEN and INOTE_TOKEN_FILE must be set (both are set)")
	case !envSet && !fileSet:
		return "", errors.New("invalid configuration: exactly one of INOTE_TOKEN and INOTE_TOKEN_FILE must be set")
	}

	if envSet {
		return envToken, nil
	}

	data, err := readFile(filePath)
	if err != nil {
		return "", fmt.Errorf("invalid configuration: read INOTE_TOKEN_FILE: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", errors.New("invalid configuration: access token from INOTE_TOKEN_FILE is empty")
	}
	return token, nil
}

func loadSessionTTL(lookup func(string) (string, bool)) (time.Duration, error) {
	raw := strings.TrimSpace(envOr(lookup, "INOTE_SESSION_TTL", DefaultSessionTTL.String()))
	ttl, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid configuration: INOTE_SESSION_TTL %q: %w", raw, err)
	}
	if ttl <= 0 {
		return 0, fmt.Errorf("invalid configuration: INOTE_SESSION_TTL must be positive, got %s", ttl)
	}
	return ttl, nil
}

func loadBool(lookup func(string) (string, bool), key string, def bool) (bool, error) {
	v, ok := lookup(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return false, fmt.Errorf("invalid configuration: %s %q must be a boolean", key, v)
	}
	return b, nil
}

func loadLogLevel(lookup func(string) (string, bool)) (slog.Level, error) {
	raw := strings.TrimSpace(envOr(lookup, "INOTE_LOG_LEVEL", "info"))
	switch strings.ToLower(raw) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("invalid configuration: INOTE_LOG_LEVEL %q must be one of debug, info, warn, error", raw)
	}
}
