package config

import (
	"path/filepath"
	"testing"
	"time"
)

func loadWith(t *testing.T, env map[string]string) (Config, error) {
	t.Helper()
	dir := t.TempDir()
	merged := map[string]string{
		"INOTE_TOKEN":    "secret-token",
		"INOTE_DATA_DIR": dir,
	}
	for k, v := range env {
		merged[k] = v
	}
	return LoadFrom(mapLookup(merged), mapReadFile(nil))
}

func TestLoadBackupDefaults(t *testing.T) {
	cfg, err := loadWith(t, nil)
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if cfg.BackupEnabled() {
		t.Errorf("BackupEnabled = true with empty bucket, want false")
	}
	if cfg.S3.Bucket != "" {
		t.Errorf("S3.Bucket = %q, want empty", cfg.S3.Bucket)
	}
	if cfg.S3.Prefix != "inote/" {
		t.Errorf("S3.Prefix = %q, want inote/", cfg.S3.Prefix)
	}
	if cfg.S3.Region != "us-east-1" {
		t.Errorf("S3.Region = %q, want us-east-1", cfg.S3.Region)
	}
	if cfg.S3.Endpoint != "" || cfg.S3.PathStyle || cfg.S3.AccessKeyID != "" || cfg.S3.SecretAccessKey != "" || cfg.S3.SSE != "" {
		t.Errorf("unexpected S3 defaults: %+v", cfg.S3)
	}
	if cfg.Backup.Interval != 24*time.Hour {
		t.Errorf("Backup.Interval = %v, want 24h", cfg.Backup.Interval)
	}
	if !cfg.Backup.OnStart {
		t.Errorf("Backup.OnStart = false, want true")
	}
	if cfg.Backup.KeepDaily != 7 || cfg.Backup.KeepWeekly != 4 || cfg.Backup.KeepMonthly != 6 {
		t.Errorf("Backup retention defaults = %d/%d/%d, want 7/4/6",
			cfg.Backup.KeepDaily, cfg.Backup.KeepWeekly, cfg.Backup.KeepMonthly)
	}
	if cfg.Backup.Timeout != 10*time.Minute {
		t.Errorf("Backup.Timeout = %v, want 10m", cfg.Backup.Timeout)
	}
}

func TestLoadBackupDisabledWithWhitespaceBucket(t *testing.T) {
	cfg, err := loadWith(t, map[string]string{"INOTE_S3_BUCKET": "   \t"})
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if cfg.BackupEnabled() {
		t.Errorf("BackupEnabled = true for whitespace bucket, want false")
	}
}

func TestLoadS3Config(t *testing.T) {
	cfg, err := loadWith(t, map[string]string{
		"INOTE_S3_BUCKET":            "  my-bucket ",
		"INOTE_S3_PREFIX":            " /custom/path/ ",
		"INOTE_S3_REGION":            "ap-southeast-1",
		"INOTE_S3_ENDPOINT":          " http://127.0.0.1:9000 ",
		"INOTE_S3_PATH_STYLE":        "true",
		"INOTE_S3_ACCESS_KEY_ID":     " key-id ",
		"INOTE_S3_SECRET_ACCESS_KEY": " secret-key ",
		"INOTE_S3_SSE":               "AES256",
	})
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if !cfg.BackupEnabled() {
		t.Errorf("BackupEnabled = false, want true")
	}
	want := S3Config{
		Bucket:          "my-bucket",
		Prefix:          "custom/path/",
		Region:          "ap-southeast-1",
		Endpoint:        "http://127.0.0.1:9000",
		PathStyle:       true,
		AccessKeyID:     "key-id",
		SecretAccessKey: "secret-key",
		SSE:             "AES256",
	}
	if cfg.S3 != want {
		t.Errorf("S3 = %+v, want %+v", cfg.S3, want)
	}
}

func TestLoadS3PrefixNormalization(t *testing.T) {
	tests := []struct {
		raw  string
		want string
	}{
		{"", "inote/"},
		{"   ", "inote/"},
		{"/", "inote/"},
		{"///", "inote/"},
		{"inote", "inote/"},
		{"inote/", "inote/"},
		{"/inote/", "inote/"},
		{" backups ", "backups/"},
		{"/a/b/", "a/b/"},
		{"a//b", "a//b/"},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			if got := NormalizeS3Prefix(tt.raw); got != tt.want {
				t.Fatalf("NormalizeS3Prefix(%q) = %q, want %q", tt.raw, got, tt.want)
			}
			cfg, err := loadWith(t, map[string]string{
				"INOTE_S3_BUCKET": "b",
				"INOTE_S3_PREFIX": tt.raw,
			})
			if err != nil {
				t.Fatalf("LoadFrom: %v", err)
			}
			if cfg.S3.Prefix != tt.want {
				t.Errorf("cfg.S3.Prefix = %q, want %q", cfg.S3.Prefix, tt.want)
			}
		})
	}
}

func TestLoadBackupConfigValues(t *testing.T) {
	cfg, err := loadWith(t, map[string]string{
		"INOTE_BACKUP_INTERVAL":     "6h",
		"INOTE_BACKUP_ON_START":     "false",
		"INOTE_BACKUP_KEEP_DAILY":   "0",
		"INOTE_BACKUP_KEEP_WEEKLY":  "2",
		"INOTE_BACKUP_KEEP_MONTHLY": "0",
		"INOTE_BACKUP_TIMEOUT":      "30s",
	})
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if cfg.Backup.Interval != 6*time.Hour {
		t.Errorf("Interval = %v, want 6h", cfg.Backup.Interval)
	}
	if cfg.Backup.OnStart {
		t.Errorf("OnStart = true, want false")
	}
	if cfg.Backup.KeepDaily != 0 || cfg.Backup.KeepWeekly != 2 || cfg.Backup.KeepMonthly != 0 {
		t.Errorf("retention = %d/%d/%d, want 0/2/0",
			cfg.Backup.KeepDaily, cfg.Backup.KeepWeekly, cfg.Backup.KeepMonthly)
	}
	if cfg.Backup.Timeout != 30*time.Second {
		t.Errorf("Timeout = %v, want 30s", cfg.Backup.Timeout)
	}
}

func TestLoadBackupInvalidValues(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
	}{
		{"interval zero", map[string]string{"INOTE_BACKUP_INTERVAL": "0s"}},
		{"interval negative", map[string]string{"INOTE_BACKUP_INTERVAL": "-1h"}},
		{"interval invalid", map[string]string{"INOTE_BACKUP_INTERVAL": "soon"}},
		{"timeout zero", map[string]string{"INOTE_BACKUP_TIMEOUT": "0"}},
		{"timeout negative", map[string]string{"INOTE_BACKUP_TIMEOUT": "-5m"}},
		{"timeout invalid", map[string]string{"INOTE_BACKUP_TIMEOUT": "long"}},
		{"on start invalid", map[string]string{"INOTE_BACKUP_ON_START": "maybe"}},
		{"path style invalid", map[string]string{"INOTE_S3_PATH_STYLE": "maybe"}},
		{"keep daily negative", map[string]string{"INOTE_BACKUP_KEEP_DAILY": "-1"}},
		{"keep weekly invalid", map[string]string{"INOTE_BACKUP_KEEP_WEEKLY": "four"}},
		{"keep monthly float", map[string]string{"INOTE_BACKUP_KEEP_MONTHLY": "1.5"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := loadWith(t, tt.env); err == nil {
				t.Fatalf("LoadFrom(%v) succeeded, want error", tt.env)
			}
		})
	}
}

func TestLoadBackupDoesNotRequireS3WhenBucketEmpty(t *testing.T) {
	cfg, err := loadWith(t, map[string]string{
		"INOTE_S3_PREFIX":       "whatever",
		"INOTE_BACKUP_INTERVAL": "1h",
	})
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if cfg.BackupEnabled() {
		t.Errorf("BackupEnabled = true, want false")
	}
	if cfg.DBPath != filepath.Join(cfg.DataDir, DBFileName) {
		t.Errorf("DBPath = %q", cfg.DBPath)
	}
}
