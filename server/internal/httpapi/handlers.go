package httpapi

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"inote/server/internal/backup"
	"inote/server/internal/buildinfo"
	"inote/server/internal/store"
	"inote/server/internal/syncer"
)

// Request body limits (docs/api.md §1.2).
const (
	defaultRequestBodyLimit = 1 << 20  // 1 MiB: other /api requests
	noteRequestBodyLimit    = 4 << 20  // 4 MiB: POST/PUT /notes*
	pushRequestBodyLimit    = 16 << 20 // 16 MiB: POST /sync/push
)

// Query limits (docs/api.md §1.2).
const (
	listLimitDefault    = 50
	listLimitMax        = 200
	backupsLimitDefault = 20
	backupsLimitMax     = 50
)

func (s *Server) logInternalError(r *http.Request, err error) {
	s.logger.Error("internal error",
		"method", r.Method,
		"path", r.URL.Path,
		"error", err,
	)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if err := s.store.Ping(r.Context()); err != nil {
		s.logInternalError(r, err)
		writeError(w, http.StatusServiceUnavailable, codeServiceUnavail, "database unavailable", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"version": buildinfo.Version,
		"time":    store.FormatTime(s.clock.Now()),
	})
}

type metaFeatures struct {
	S3Backup bool `json:"s3_backup"`
}

type metaLimits struct {
	NoteBodyBytes    int `json:"note_body_bytes"`
	TitleChars       int `json:"title_chars"`
	FolderChars      int `json:"folder_chars"`
	TagsMax          int `json:"tags_max"`
	TagChars         int `json:"tag_chars"`
	PushOpsMax       int `json:"push_ops_max"`
	PushBodyBytes    int `json:"push_body_bytes"`
	NoteRequestBytes int `json:"note_request_body_bytes"`
	PullLimitDefault int `json:"pull_limit_default"`
	PullLimitMax     int `json:"pull_limit_max"`
	ListLimitDefault int `json:"list_limit_default"`
	ListLimitMax     int `json:"list_limit_max"`
	BackupsLimitDef  int `json:"backups_limit_default"`
	BackupsLimitMax  int `json:"backups_limit_max"`
}

type metaResponse struct {
	Version    string       `json:"version"`
	APIVersion string       `json:"api_version"`
	ServerTime string       `json:"server_time"`
	LatestSeq  int64        `json:"latest_seq"`
	Features   metaFeatures `json:"features"`
	Limits     metaLimits   `json:"limits"`
}

func (s *Server) handleMeta(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	latestSeq, err := s.store.LatestSeq(r.Context())
	if err != nil {
		s.logInternalError(r, err)
		writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
		return
	}
	writeJSON(w, http.StatusOK, metaResponse{
		Version:    buildinfo.Version,
		APIVersion: buildinfo.APIVersion,
		ServerTime: store.FormatTime(s.clock.Now()),
		LatestSeq:  latestSeq,
		Features:   metaFeatures{S3Backup: s.backups.Enabled()},
		Limits: metaLimits{
			NoteBodyBytes:    store.NoteBodyMaxBytes,
			TitleChars:       store.TitleMaxChars,
			FolderChars:      store.FolderMaxChars,
			TagsMax:          store.TagsMax,
			TagChars:         store.TagMaxChars,
			PushOpsMax:       syncer.PushOpsMax,
			PushBodyBytes:    pushRequestBodyLimit,
			NoteRequestBytes: noteRequestBodyLimit,
			PullLimitDefault: syncer.PullLimitDefault,
			PullLimitMax:     syncer.PullLimitMax,
			ListLimitDefault: listLimitDefault,
			ListLimitMax:     listLimitMax,
			BackupsLimitDef:  backupsLimitDefault,
			BackupsLimitMax:  backupsLimitMax,
		},
	})
}

// --- Session endpoints ---

func (s *Server) handleSessionLogin(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	fields, ok := decodeJSONObject(w, r, defaultRequestBodyLimit)
	if !ok {
		return
	}
	token, ferr := parseStringField(fields, "token", true)
	if ferr != nil {
		ferr.write(w)
		return
	}

	ip := clientIP(r)
	if allowed, retryAfter := s.limiter.allow(ip); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeError(w, http.StatusTooManyRequests, codeRateLimited, "too many failed login attempts", nil)
		return
	}

	sum := hashToken(token)
	if subtle.ConstantTimeCompare(sum[:], s.tokenDigest[:]) != 1 {
		s.limiter.recordFailure(ip)
		writeError(w, http.StatusUnauthorized, codeUnauthorized, "invalid access token", nil)
		return
	}
	s.limiter.reset(ip)

	value, _, maxAge := s.newSessionValue(s.clock.Now())
	s.setSessionCookie(w, value, maxAge)
	w.WriteHeader(http.StatusNoContent)
}

type sessionStatusResponse struct {
	Authenticated bool    `json:"authenticated"`
	ExpiresAt     *string `json:"expires_at"`
}

func (s *Server) handleSessionStatus(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	resp := sessionStatusResponse{Authenticated: false, ExpiresAt: nil}
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		if exp, ok := verifySessionValue(s.sessionKey, cookie.Value, s.clock.Now().Unix()); ok {
			expStr := store.FormatTime(exp)
			resp.Authenticated = true
			resp.ExpiresAt = &expStr
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSessionLogout(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	s.clearSessionCookie(w)
	w.WriteHeader(http.StatusNoContent)
}

// --- Facets ---

func (s *Server) handleFacets(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	facets, err := s.store.Facets(r.Context())
	if err != nil {
		s.logInternalError(r, err)
		writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
		return
	}
	if facets.Folders == nil {
		facets.Folders = []store.Facet{}
	}
	if facets.Tags == nil {
		facets.Tags = []store.Facet{}
	}
	writeJSON(w, http.StatusOK, facets)
}

// --- Backup endpoints ---

type backupRetention struct {
	Daily   int `json:"daily"`
	Weekly  int `json:"weekly"`
	Monthly int `json:"monthly"`
}

type backupRunEnvelope struct {
	Run store.BackupRun `json:"run"`
}

type backupsResponse struct {
	Enabled         bool              `json:"enabled"`
	IntervalSeconds int64             `json:"interval_seconds"`
	Retention       backupRetention   `json:"retention"`
	Items           []store.BackupRun `json:"items"`
}

func (s *Server) handleBackupRun(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if s.backups == nil {
		writeError(w, http.StatusServiceUnavailable, codeBackupDisabled, "S3 backup is not configured", nil)
		return
	}
	run, err := s.backups.StartAsync(store.BackupTriggerManual)
	if err != nil {
		switch {
		case errors.Is(err, backup.ErrDisabled):
			writeError(w, http.StatusServiceUnavailable, codeBackupDisabled, "S3 backup is not configured", nil)
		case errors.Is(err, backup.ErrInProgress):
			writeError(w, http.StatusConflict, codeBackupInProgress, "a backup is already in progress", nil)
		case errors.Is(err, backup.ErrStopped):
			writeError(w, http.StatusServiceUnavailable, codeServiceUnavail, "backup manager is shutting down", nil)
		default:
			s.logInternalError(r, err)
			writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
		}
		return
	}
	w.Header().Set("Location", "/api/v1/backups/"+run.ID)
	writeJSON(w, http.StatusAccepted, backupRunEnvelope{Run: run})
}

func (s *Server) handleBackupList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	limit, ferr := parseQueryInt(r, "limit", backupsLimitDefault, 1, backupsLimitMax)
	if ferr != nil {
		ferr.write(w)
		return
	}
	items, err := s.store.ListBackupRuns(r.Context(), limit)
	if err != nil {
		s.logInternalError(r, err)
		writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
		return
	}
	if items == nil {
		items = []store.BackupRun{}
	}
	ret := backup.Retention{Daily: 7, Weekly: 4, Monthly: 6}
	interval := 24 * time.Hour
	if s.backups != nil {
		ret = s.backups.Retention()
		interval = s.backups.Interval()
	}
	writeJSON(w, http.StatusOK, backupsResponse{
		Enabled:         s.backups != nil && s.backups.Enabled(),
		IntervalSeconds: int64(interval / time.Second),
		Retention:       backupRetention{Daily: ret.Daily, Weekly: ret.Weekly, Monthly: ret.Monthly},
		Items:           items,
	})
}

func (s *Server) handleBackupGet(w http.ResponseWriter, r *http.Request, params map[string]string) {
	id, err := store.NormalizeUUID(params["id"])
	if err != nil {
		writeError(w, http.StatusNotFound, codeNotFound, "backup run not found", nil)
		return
	}
	run, ok, err := s.store.GetBackupRun(r.Context(), id)
	if err != nil {
		s.logInternalError(r, err)
		writeError(w, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, codeNotFound, "backup run not found", nil)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// parseQueryInt parses an optional integer query parameter with bounds.
func parseQueryInt(r *http.Request, name string, def, min, max int) (int, *fieldError) {
	values, ok := r.URL.Query()[name]
	if !ok || len(values) == 0 || strings.TrimSpace(values[0]) == "" {
		return def, nil
	}
	raw := strings.TrimSpace(values[0])
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, &fieldError{Field: name, Message: name + " must be an integer"}
	}
	if n < min || n > max {
		if max == int(^uint(0)>>1) {
			return 0, &fieldError{Field: name, Message: fmt.Sprintf("%s must be >= %d", name, min)}
		}
		return 0, &fieldError{Field: name, Message: fmt.Sprintf("%s must be between %d and %d", name, min, max)}
	}
	return n, nil
}
