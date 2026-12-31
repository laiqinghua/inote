package backup

import (
	"regexp"
	"testing"
	"time"
)

func TestObjectKeyFormat(t *testing.T) {
	ts := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	key := objectKey("inote/", ts, "3F9A1C2B-0000-7000-8000-000000000000")
	want := "inote/backups/2026/12/30/inote-20261230T080000Z-3f9a1c2b.db.gz"
	if key != want {
		t.Errorf("objectKey = %q, want %q", key, want)
	}
	if !regexp.MustCompile(`^inote-(\d{8}T\d{6}Z)-[0-9a-f]{8}\.db\.gz$`).MatchString("inote-20261230T080000Z-3f9a1c2b.db.gz") {
		t.Fatalf("test regexp sanity failed")
	}

	// Non-UTC start time is converted to UTC for both path and timestamp.
	loc := time.FixedZone("UTC+8", 8*3600)
	local := time.Date(2026, 12, 31, 4, 0, 0, 0, loc)
	got := objectKey("custom/", local, "abcdef01")
	want = "custom/backups/2026/12/30/inote-20261230T200000Z-abcdef01.db.gz"
	if got != want {
		t.Errorf("objectKey local = %q, want %q", got, want)
	}

	// Same second but different run IDs produce distinct keys.
	a := objectKey("inote/", ts, "aaaaaaaa-0000-7000-8000-000000000000")
	b := objectKey("inote/", ts, "bbbbbbbb-0000-7000-8000-000000000000")
	if a == b {
		t.Errorf("expected unique keys for different run ids")
	}

	// Prefix normalization.
	if got := objectKey("", ts, "3f9a1c2b"); got != "inote/backups/2026/12/30/inote-20261230T080000Z-3f9a1c2b.db.gz" {
		t.Errorf("empty prefix key = %q", got)
	}
}

func TestManagedKeyParsing(t *testing.T) {
	valid := "inote/backups/2026/12/30/inote-20261230T080000Z-3f9a1c2b.db.gz"
	got, ok := parseManagedKey("inote/", valid)
	if !ok {
		t.Fatalf("parseManagedKey(%q) failed", valid)
	}
	want := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("parsed time = %v, want %v", got, want)
	}
	if !isManagedKey("custom/", "custom/backups/2026/12/30/inote-20261230T080000Z-3f9a1c2b.db.gz") {
		t.Errorf("managed key under custom prefix rejected")
	}

	invalid := []string{
		"inote/backups/2026/12/30/other.db.gz",
		"inote/backups/2026/12/30/inote-20261230T080000Z-3F9A1C2B.db.gz",
		"inote/backups/2026/12/30/inote-20261230T080000Z-3f9a1c2.db.gz",
		"inote/backups/2026/12/30/inote-20261230T080000Z-3f9a1c2b.db",
		"inote/backups/2026/12/30/inote-20261230T080000Z-3f9a1c2b.db.gz.tmp",
		"inote/backups/2026/13/40/inote-20261340T080000Z-3f9a1c2b.db.gz",
		"other/backups/2026/12/30/inote-20261230T080000Z-3f9a1c2b.db.gz",
		"inote/backups/",
		"inote/backups/2026/12/30/",
	}
	for _, key := range invalid {
		if _, ok := parseManagedKey("inote/", key); ok {
			t.Errorf("parseManagedKey(%q) = ok, want rejected", key)
		}
	}
}
