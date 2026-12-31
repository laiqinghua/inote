package store

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Field limits from the API contract (docs/api.md §1.2).
const (
	NoteBodyMaxBytes = 2 * 1024 * 1024
	TitleMaxChars    = 512
	FolderMaxChars   = 255
	TagsMax          = 32
	TagMaxChars      = 64
)

// timeLayout is the server output format: UTC RFC 3339 with milliseconds.
const timeLayout = "2006-01-02T15:04:05.000Z"

// FormatTime renders t as the canonical UTC timestamp string.
func FormatTime(t time.Time) string {
	return t.UTC().Format(timeLayout)
}

// Note is the API representation of a note, including tombstones.
type Note struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	Folder    string   `json:"folder"`
	Tags      []string `json:"tags"`
	CreatedAt string   `json:"created_at"`
	UpdatedAt string   `json:"updated_at"`
	Revision  int64    `json:"revision"`
	Deleted   bool     `json:"deleted"`
}

// Fields holds normalized note content (title, body, folder, tags).
type Fields struct {
	Title  string
	Body   string
	Folder string
	Tags   []string
}

// EmptyFields returns content fields with a non-nil empty tag list.
func EmptyFields() Fields {
	return Fields{Tags: []string{}}
}

// FieldError reports a validation failure for a single field.
type FieldError struct {
	Field   string
	Message string
}

func (e *FieldError) Error() string { return e.Message }

// NormalizeFields validates and normalizes note content per docs/api.md §1.1.
func NormalizeFields(title, body, folder string, tags []string) (Fields, error) {
	title = strings.TrimSpace(title)
	if n := utf8.RuneCountInString(title); n > TitleMaxChars {
		return Fields{}, &FieldError{
			Field:   "title",
			Message: fmt.Sprintf("title exceeds %d characters (%d)", TitleMaxChars, n),
		}
	}

	if len(body) > NoteBodyMaxBytes {
		return Fields{}, &FieldError{
			Field:   "body",
			Message: fmt.Sprintf("body exceeds %d bytes (%d)", NoteBodyMaxBytes, len(body)),
		}
	}

	folder = NormalizeFolder(folder)
	if n := utf8.RuneCountInString(folder); n > FolderMaxChars {
		return Fields{}, &FieldError{
			Field:   "folder",
			Message: fmt.Sprintf("folder exceeds %d characters (%d)", FolderMaxChars, n),
		}
	}

	normalizedTags, err := normalizeTags(tags)
	if err != nil {
		return Fields{}, err
	}

	return Fields{
		Title:  title,
		Body:   body,
		Folder: folder,
		Tags:   normalizedTags,
	}, nil
}

// NormalizeFolder applies the folder normalization rules: trim surrounding
// whitespace, remove leading/trailing slashes and collapse consecutive slashes.
func NormalizeFolder(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	parts := strings.Split(s, "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	return strings.Join(out, "/")
}

// NormalizeTag normalizes a single tag or tag filter.
func NormalizeTag(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimLeft(s, "#")
	return strings.TrimSpace(s)
}

func normalizeTags(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, r := range raw {
		t := NormalizeTag(r)
		if t == "" {
			continue
		}
		if n := utf8.RuneCountInString(t); n > TagMaxChars {
			return nil, &FieldError{
				Field:   "tags",
				Message: fmt.Sprintf("tag exceeds %d characters (%d)", TagMaxChars, n),
			}
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	if len(out) > TagsMax {
		return nil, &FieldError{
			Field:   "tags",
			Message: fmt.Sprintf("tags exceeds %d items (%d)", TagsMax, len(out)),
		}
	}
	return out, nil
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// NormalizeUUID validates a canonical 36-character UUID string and returns it
// in lowercase.
func NormalizeUUID(s string) (string, error) {
	if !uuidRe.MatchString(s) {
		return "", fmt.Errorf("invalid UUID %q", s)
	}
	return strings.ToLower(s), nil
}

func notesEqual(n Note, f Fields) bool {
	if n.Title != f.Title || n.Body != f.Body || n.Folder != f.Folder {
		return false
	}
	if len(n.Tags) != len(f.Tags) {
		return false
	}
	for i := range n.Tags {
		if n.Tags[i] != f.Tags[i] {
			return false
		}
	}
	return true
}
