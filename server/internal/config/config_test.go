package config

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func mapLookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func mapReadFile(files map[string]string) func(string) ([]byte, error) {
	return func(p string) ([]byte, error) {
		v, ok := files[p]
		if !ok {
			return nil, os.ErrNotExist
		}
		return []byte(v), nil
	}
}

func TestLoadDefaults(t *testing.T) {
	dir := t.TempDir()
	cfg, err := LoadFrom(
		mapLookup(map[string]string{
			"INOTE_TOKEN":    "secret-token",
			"INOTE_DATA_DIR": dir,
		}),
		mapReadFile(nil),
	)
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if cfg.Addr != ":8080" {
		t.Errorf("Addr = %q, want :8080", cfg.Addr)
	}
	if cfg.DataDir != dir {
		t.Errorf("DataDir = %q, want %q", cfg.DataDir, dir)
	}
	if cfg.DBPath != filepath.Join(dir, "inote.db") {
		t.Errorf("DBPath = %q, want %q", cfg.DBPath, filepath.Join(dir, "inote.db"))
	}
	if cfg.Token != "secret-token" {
		t.Errorf("Token = %q, want secret-token", cfg.Token)
	}
	if cfg.SessionTTL != 720*time.Hour {
		t.Errorf("SessionTTL = %v, want 720h", cfg.SessionTTL)
	}
	if cfg.SecureCookie {
		t.Errorf("SecureCookie = true, want false")
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Errorf("LogLevel = %v, want info", cfg.LogLevel)
	}
}

func TestLoadDefaultsDataDir(t *testing.T) {
	// LoadFrom creates the default ./data relative to the working directory.
	t.Chdir(t.TempDir())
	cfg, err := LoadFrom(
		mapLookup(map[string]string{"INOTE_TOKEN": "tok"}),
		mapReadFile(nil),
	)
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if cfg.DataDir != "./data" {
		t.Errorf("DataDir = %q, want ./data", cfg.DataDir)
	}
	if cfg.DBPath != filepath.Join("./data", "inote.db") {
		t.Errorf("DBPath = %q", cfg.DBPath)
	}
	if fi, err := os.Stat("data"); err != nil || !fi.IsDir() {
		t.Errorf("default data dir not created: %v", err)
	}
}

func TestLoadTokenValidation(t *testing.T) {
	tests := []struct {
		name      string
		env       map[string]string
		files     map[string]string
		wantErr   bool
		wantToken string
	}{
		{
			name:    "neither set",
			env:     map[string]string{},
			wantErr: true,
		},
		{
			name:    "both set",
			env:     map[string]string{"INOTE_TOKEN": "abc", "INOTE_TOKEN_FILE": "/token"},
			files:   map[string]string{"/token": "def"},
			wantErr: true,
		},
		{
			name:      "env only trimmed",
			env:       map[string]string{"INOTE_TOKEN": "  env-token \n\t"},
			wantToken: "env-token",
		},
		{
			name:      "file only trimmed",
			env:       map[string]string{"INOTE_TOKEN_FILE": "/run/secrets/token"},
			files:     map[string]string{"/run/secrets/token": "file-token\n"},
			wantToken: "file-token",
		},
		{
			name:    "env whitespace only",
			env:     map[string]string{"INOTE_TOKEN": "  \n\t "},
			wantErr: true,
		},
		{
			name:    "file whitespace only",
			env:     map[string]string{"INOTE_TOKEN_FILE": "/token"},
			files:   map[string]string{"/token": "\n \n"},
			wantErr: true,
		},
		{
			name:    "file missing",
			env:     map[string]string{"INOTE_TOKEN_FILE": "/missing"},
			wantErr: true,
		},
		{
			name:      "whitespace env counts as unset with file",
			env:       map[string]string{"INOTE_TOKEN": "   ", "INOTE_TOKEN_FILE": "/token"},
			files:     map[string]string{"/token": "from-file"},
			wantToken: "from-file",
		},
		{
			name:      "whitespace file path counts as unset with env",
			env:       map[string]string{"INOTE_TOKEN": "from-env", "INOTE_TOKEN_FILE": "   "},
			wantToken: "from-env",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{"INOTE_DATA_DIR": t.TempDir()}
			for k, v := range tt.env {
				env[k] = v
			}
			cfg, err := LoadFrom(mapLookup(env), mapReadFile(tt.files))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got token %q", cfg.Token)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.Token != tt.wantToken {
				t.Errorf("Token = %q, want %q", cfg.Token, tt.wantToken)
			}
		})
	}
}

func TestLoadTokenFileReadError(t *testing.T) {
	readErr := errors.New("permission denied")
	_, err := LoadFrom(
		mapLookup(map[string]string{
			"INOTE_TOKEN_FILE": "/token",
			"INOTE_DATA_DIR":   t.TempDir(),
		}),
		func(string) ([]byte, error) { return nil, readErr },
	)
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, readErr) {
		t.Errorf("error %v does not wrap read error", err)
	}
}

func TestLoadOptions(t *testing.T) {
	tests := []struct {
		name         string
		env          map[string]string
		wantErr      bool
		wantAddr     string
		wantTTL      time.Duration
		wantSecure   bool
		wantLogLevel slog.Level
	}{
		{
			name:         "custom values",
			env:          map[string]string{"INOTE_ADDR": "127.0.0.1:9000", "INOTE_SESSION_TTL": "30m", "INOTE_SECURE_COOKIE": "true", "INOTE_LOG_LEVEL": "debug"},
			wantAddr:     "127.0.0.1:9000",
			wantTTL:      30 * time.Minute,
			wantSecure:   true,
			wantLogLevel: slog.LevelDebug,
		},
		{
			name:         "log level case insensitive",
			env:          map[string]string{"INOTE_LOG_LEVEL": "WARN"},
			wantAddr:     ":8080",
			wantTTL:      720 * time.Hour,
			wantLogLevel: slog.LevelWarn,
		},
		{
			name:    "zero ttl",
			env:     map[string]string{"INOTE_SESSION_TTL": "0s"},
			wantErr: true,
		},
		{
			name:    "negative ttl",
			env:     map[string]string{"INOTE_SESSION_TTL": "-1h"},
			wantErr: true,
		},
		{
			name:    "invalid ttl",
			env:     map[string]string{"INOTE_SESSION_TTL": "forever"},
			wantErr: true,
		},
		{
			name:    "invalid bool",
			env:     map[string]string{"INOTE_SECURE_COOKIE": "maybe"},
			wantErr: true,
		},
		{
			name:    "invalid log level",
			env:     map[string]string{"INOTE_LOG_LEVEL": "trace"},
			wantErr: true,
		},
		{
			name:         "log level error",
			env:          map[string]string{"INOTE_LOG_LEVEL": "error"},
			wantAddr:     ":8080",
			wantTTL:      720 * time.Hour,
			wantLogLevel: slog.LevelError,
		},
		{
			name:         "log level info",
			env:          map[string]string{"INOTE_LOG_LEVEL": "info"},
			wantAddr:     ":8080",
			wantTTL:      720 * time.Hour,
			wantLogLevel: slog.LevelInfo,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{"INOTE_TOKEN": "tok", "INOTE_DATA_DIR": t.TempDir()}
			for k, v := range tt.env {
				env[k] = v
			}
			cfg, err := LoadFrom(mapLookup(env), mapReadFile(nil))
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantAddr != "" && cfg.Addr != tt.wantAddr {
				t.Errorf("Addr = %q, want %q", cfg.Addr, tt.wantAddr)
			}
			if tt.wantTTL != 0 && cfg.SessionTTL != tt.wantTTL {
				t.Errorf("SessionTTL = %v, want %v", cfg.SessionTTL, tt.wantTTL)
			}
			if cfg.SecureCookie != tt.wantSecure {
				t.Errorf("SecureCookie = %v, want %v", cfg.SecureCookie, tt.wantSecure)
			}
			if cfg.LogLevel != tt.wantLogLevel {
				t.Errorf("LogLevel = %v, want %v", cfg.LogLevel, tt.wantLogLevel)
			}
		})
	}
}

func TestLoadCreatesNestedDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "data")
	cfg, err := LoadFrom(
		mapLookup(map[string]string{"INOTE_TOKEN": "tok", "INOTE_DATA_DIR": dir}),
		mapReadFile(nil),
	)
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("data dir not created: %v", err)
	}
	if !fi.IsDir() {
		t.Fatalf("data dir is not a directory")
	}
	if cfg.DBPath != filepath.Join(dir, "inote.db") {
		t.Errorf("DBPath = %q", cfg.DBPath)
	}
}

func TestLoadDataDirIsFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "notadir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadFrom(
		mapLookup(map[string]string{"INOTE_TOKEN": "tok", "INOTE_DATA_DIR": file}),
		mapReadFile(nil),
	)
	if err == nil {
		t.Fatal("expected error when data dir path is a file")
	}
}
