package httpapi

import (
	"bytes"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

// contentSecurityPolicy locks the embedded Web editor down to same-origin
// resources. Inline styles are needed by CodeMirror (it injects style tags).
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'"

// staticHandler serves the embedded Web editor and falls back to index.html
// for unknown frontend routes (SPA).
type staticHandler struct {
	fsys fs.FS
}

func newStaticHandler(fsys fs.FS) *staticHandler {
	return &staticHandler{fsys: fsys}
}

func (h *staticHandler) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, codeMethodNotAllowed, "method not allowed", nil)
		return
	}
	if strings.Contains(r.URL.Path, "..") {
		writeError(w, http.StatusNotFound, codeNotFound, "resource not found", nil)
		return
	}

	name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if name == "" || name == "." {
		name = "index.html"
	}

	data, ok := h.readFile(name)
	if !ok {
		// Missing asset files (anything under /assets/ or with a file
		// extension) are real 404s; extension-less paths are SPA routes.
		if name == "assets" || strings.HasPrefix(name, "assets/") || path.Ext(name) != "" {
			writeError(w, http.StatusNotFound, codeNotFound, "resource not found", nil)
			return
		}
		data, ok = h.readFile("index.html")
		if !ok {
			writeError(w, http.StatusNotFound, codeNotFound, "resource not found", nil)
			return
		}
		name = "index.html"
	}

	header := w.Header()
	header.Set("Content-Security-Policy", contentSecurityPolicy)
	header.Set("X-Frame-Options", "DENY")
	switch {
	case name == "index.html":
		header.Set("Cache-Control", "no-cache")
	case strings.HasPrefix(name, "assets/"):
		// Vite emits content-hashed asset names; cache them aggressively.
		header.Set("Cache-Control", "public, max-age=31536000, immutable")
	default:
		header.Set("Cache-Control", "no-cache")
	}

	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}

func (h *staticHandler) readFile(name string) ([]byte, bool) {
	info, err := fs.Stat(h.fsys, name)
	if err != nil || info.IsDir() {
		return nil, false
	}
	data, err := fs.ReadFile(h.fsys, name)
	if err != nil {
		return nil, false
	}
	return data, true
}
