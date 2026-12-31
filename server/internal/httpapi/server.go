// Package httpapi implements the HTTP server, routing, auth, session and JSON
// handlers for the inote API (docs/api.md).
package httpapi

import (
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"inote/server/internal/backup"
	"inote/server/internal/clock"
	"inote/server/internal/store"
	"inote/server/internal/syncer"
	"inote/server/web"
)

// Config configures the HTTP API server.
type Config struct {
	Token        string
	SessionTTL   time.Duration
	SecureCookie bool
	Clock        clock.Clock
	Logger       *slog.Logger
	// Backups is the backup manager used for triggering and reporting. When
	// nil, a disabled manager with default settings is constructed.
	Backups *backup.Manager
	// WebFS optionally overrides the embedded Web editor filesystem (tests).
	WebFS fs.FS
}

// Server is the HTTP API handler.
type Server struct {
	store        *store.Store
	syncer       *syncer.Syncer
	backups      *backup.Manager
	clock        clock.Clock
	logger       *slog.Logger
	tokenDigest  [32]byte
	sessionKey   []byte
	sessionTTL   time.Duration
	secureCookie bool
	limiter      *loginLimiter
	routes       []route
	web          *staticHandler
}

type handlerFunc func(w http.ResponseWriter, r *http.Request, params map[string]string)

type route struct {
	method   string
	segments []string
	auth     bool
	h        handlerFunc
}

// New constructs the API server and registers all routes.
func New(cfg Config, st *store.Store, sy *syncer.Syncer) *Server {
	clk := cfg.Clock
	if clk == nil {
		clk = clock.System{}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	ttl := cfg.SessionTTL
	if ttl <= 0 {
		ttl = 720 * time.Hour
	}
	backups := cfg.Backups
	if backups == nil {
		var err error
		backups, err = backup.New(backup.Options{
			Store:  st,
			Clock:  clk,
			Logger: logger,
			Config: backup.DefaultConfig(),
		})
		if err != nil {
			// DefaultConfig is static; New only fails on impossible input.
			logger.Error("failed to construct default backup manager", "error", err)
		}
	}
	webFS := cfg.WebFS
	if webFS == nil {
		webFS = web.Dist()
	}
	s := &Server{
		store:        st,
		syncer:       sy,
		backups:      backups,
		clock:        clk,
		logger:       logger,
		tokenDigest:  hashToken(cfg.Token),
		sessionKey:   deriveSessionKey(cfg.Token),
		sessionTTL:   ttl,
		secureCookie: cfg.SecureCookie,
		limiter:      newLoginLimiter(clk),
		web:          newStaticHandler(webFS),
	}
	s.registerRoutes()
	return s
}

func (s *Server) registerRoutes() {
	// Public endpoints.
	s.addRoute(http.MethodGet, "/healthz", false, s.handleHealth)
	s.addRoute(http.MethodPost, "/api/v1/session", false, s.handleSessionLogin)
	s.addRoute(http.MethodGet, "/api/v1/session", false, s.handleSessionStatus)
	s.addRoute(http.MethodDelete, "/api/v1/session", false, s.handleSessionLogout)

	// Authenticated endpoints.
	s.addRoute(http.MethodGet, "/api/v1/meta", true, s.handleMeta)

	s.addRoute(http.MethodGet, "/api/v1/notes", true, s.handleListNotes)
	s.addRoute(http.MethodPost, "/api/v1/notes", true, s.handleCreateNote)
	s.addRoute(http.MethodGet, "/api/v1/notes/{id}", true, s.handleGetNote)
	s.addRoute(http.MethodPut, "/api/v1/notes/{id}", true, s.handleUpdateNote)
	s.addRoute(http.MethodDelete, "/api/v1/notes/{id}", true, s.handleDeleteNote)
	s.addRoute(http.MethodGet, "/api/v1/facets", true, s.handleFacets)

	s.addRoute(http.MethodGet, "/api/v1/sync/bootstrap", true, s.handleSyncBootstrap)
	s.addRoute(http.MethodGet, "/api/v1/sync/pull", true, s.handleSyncPull)
	s.addRoute(http.MethodPost, "/api/v1/sync/push", true, s.handleSyncPush)

	s.addRoute(http.MethodPost, "/api/v1/backups/run", true, s.handleBackupRun)
	s.addRoute(http.MethodGet, "/api/v1/backups", true, s.handleBackupList)
	s.addRoute(http.MethodGet, "/api/v1/backups/{id}", true, s.handleBackupGet)
}

func (s *Server) addRoute(method, pattern string, auth bool, h handlerFunc) {
	s.routes = append(s.routes, route{
		method:   method,
		segments: splitPath(pattern),
		auth:     auth,
		h:        h,
	})
}

func splitPath(p string) []string {
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

func matchRoute(pattern, segs []string) (map[string]string, bool) {
	if len(pattern) != len(segs) {
		return nil, false
	}
	var params map[string]string
	for i, p := range pattern {
		if len(p) > 2 && p[0] == '{' && p[len(p)-1] == '}' {
			if segs[i] == "" {
				return nil, false
			}
			if params == nil {
				params = make(map[string]string)
			}
			params[p[1:len(p)-1]] = segs[i]
			continue
		}
		if p != segs[i] {
			return nil, false
		}
	}
	return params, true
}

// statusRecorder records the response status for logging and panic handling.
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.wrote {
		return
	}
	r.status = code
	r.wrote = true
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wrote {
		r.status = http.StatusOK
		r.wrote = true
	}
	return r.ResponseWriter.Write(b)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := s.clock.Now()
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

	// Security headers on every response.
	header := rec.Header()
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("Cache-Control", "no-store")

	defer func() {
		if p := recover(); p != nil {
			s.logger.Error("panic recovered",
				"method", r.Method,
				"path", r.URL.Path,
				"panic", fmt.Sprint(p),
			)
			if !rec.wrote {
				writeError(rec, http.StatusInternalServerError, codeInternalError, "internal server error", nil)
			}
		}
		s.logger.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", float64(s.clock.Now().Sub(start).Microseconds())/1000.0,
		)
	}()

	s.dispatch(rec, r)
}

func (s *Server) dispatch(w http.ResponseWriter, r *http.Request) {
	segs := splitPath(r.URL.Path)
	var allowed []string
	for _, rt := range s.routes {
		params, ok := matchRoute(rt.segments, segs)
		if !ok {
			continue
		}
		allowed = append(allowed, rt.method)
		if rt.method != r.Method {
			continue
		}
		if rt.auth && !s.authenticate(w, r) {
			return
		}
		rt.h(w, r, params)
		return
	}

	if len(allowed) > 0 {
		sort.Strings(allowed)
		w.Header().Set("Allow", strings.Join(dedupeStrings(allowed), ", "))
		writeError(w, http.StatusMethodNotAllowed, codeMethodNotAllowed, "method not allowed", nil)
		return
	}
	// API and health paths never fall back to the SPA.
	if isAPIPath(r.URL.Path) {
		writeError(w, http.StatusNotFound, codeNotFound, "resource not found", nil)
		return
	}
	if s.web != nil {
		s.web.serve(w, r)
		return
	}
	writeError(w, http.StatusNotFound, codeNotFound, "resource not found", nil)
}

func isAPIPath(p string) bool {
	return p == "/api" || strings.HasPrefix(p, "/api/") || p == "/healthz" || strings.HasPrefix(p, "/healthz/")
}

func dedupeStrings(in []string) []string {
	out := in[:0]
	for i, v := range in {
		if i == 0 || in[i-1] != v {
			out = append(out, v)
		}
	}
	return out
}
