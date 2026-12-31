package backup

import (
	"regexp"
	"strings"
	"time"
)

const (
	// keyTimeLayout is the timestamp layout embedded in backup object keys.
	keyTimeLayout = "20060102T150405Z"
	backupsSubdir = "backups/"
)

var managedBasenameRe = regexp.MustCompile(`^inote-(\d{8}T\d{6}Z)-[0-9a-f]{8}\.db\.gz$`)

func normalizePrefix(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "/")
	if s == "" {
		return "inote/"
	}
	return s + "/"
}

// objectKey builds the S3 object key for a backup starting at startedAt.
func objectKey(prefix string, startedAt time.Time, runID string) string {
	prefix = normalizePrefix(prefix)
	startedAt = startedAt.UTC()
	id := strings.ToLower(runID)
	if len(id) > 8 {
		id = id[:8]
	}
	return prefix + backupsSubdir + startedAt.Format("2006/01/02") +
		"/inote-" + startedAt.Format(keyTimeLayout) + "-" + id + ".db.gz"
}

// managedBasename reports whether basename matches the managed backup naming
// pattern, returning the parsed UTC start timestamp.
func managedBasename(basename string) (time.Time, bool) {
	m := managedBasenameRe.FindStringSubmatch(basename)
	if m == nil {
		return time.Time{}, false
	}
	t, err := time.Parse(keyTimeLayout, m[1])
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// parseManagedKey validates that key lies under <prefix>backups/ and matches
// the managed basename pattern. It returns the key timestamp.
func parseManagedKey(prefix, key string) (time.Time, bool) {
	prefix = normalizePrefix(prefix)
	base := prefix + backupsSubdir
	if !strings.HasPrefix(key, base) {
		return time.Time{}, false
	}
	rest := strings.TrimPrefix(key, base)
	if rest == "" {
		return time.Time{}, false
	}
	idx := strings.LastIndex(rest, "/")
	basename := rest[idx+1:]
	return managedBasename(basename)
}

// isManagedKey reports whether key may be managed (listed for retention and
// candidate for restore) under prefix.
func isManagedKey(prefix, key string) bool {
	_, ok := parseManagedKey(prefix, key)
	return ok
}
