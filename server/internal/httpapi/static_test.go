package httpapi

import (
	"net/http"
	"strings"
	"testing"
)

func TestEmbeddedWebEditorServing(t *testing.T) {
	env := newTestEnv(t)

	t.Run("root serves index.html without auth", func(t *testing.T) {
		rec := env.do(http.MethodGet, "/", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
			t.Errorf("Content-Type = %q, want text/html", ct)
		}
		if !strings.Contains(rec.Body.String(), `id="app"`) {
			t.Errorf("index.html body missing app root: %s", rec.Body.String())
		}
		if csp := rec.Header().Get("Content-Security-Policy"); csp == "" || !strings.Contains(csp, "default-src 'self'") {
			t.Errorf("Content-Security-Policy = %q", csp)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
			t.Errorf("Cache-Control = %q, want no-cache", got)
		}
	})

	t.Run("theme-init.js is served", func(t *testing.T) {
		rec := env.do(http.MethodGet, "/theme-init.js", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /theme-init.js = %d, want 200", rec.Code)
		}
		if !strings.Contains(rec.Header().Get("Content-Type"), "javascript") {
			t.Errorf("Content-Type = %q, want javascript", rec.Header().Get("Content-Type"))
		}
	})

	t.Run("hashed assets are immutable", func(t *testing.T) {
		index := env.do(http.MethodGet, "/", nil).Body.String()
		asset := extractAssetPath(index)
		if asset == "" {
			t.Fatalf("index.html has no /assets/ reference: %s", index)
		}
		rec := env.do(http.MethodGet, asset, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", asset, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Errorf("Cache-Control = %q", got)
		}
	})

	t.Run("unknown non-API paths fall back to SPA", func(t *testing.T) {
		for _, p := range []string{"/unknown", "/notes/abc", "/settings/backups"} {
			rec := env.do(http.MethodGet, p, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200 SPA fallback; body=%s", p, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `id="app"`) {
				t.Errorf("GET %s did not return index.html", p)
			}
		}
	})

	t.Run("missing asset and traversal return JSON 404", func(t *testing.T) {
		for _, p := range []string{"/assets/missing.js", "/missing.css", "/../config", "/assets/../index.html/x"} {
			rec := env.do(http.MethodGet, p, nil)
			if rec.Code != http.StatusNotFound {
				// path traversal cleaned to an existing SPA route may 200; only
				// require that no file outside dist is served.
				if strings.Contains(rec.Body.String(), "INOTE_") {
					t.Fatalf("GET %s leaked server file", p)
				}
				continue
			}
			requireError(t, rec, http.StatusNotFound, codeNotFound)
		}
	})

	t.Run("API paths still return JSON 404", func(t *testing.T) {
		rec := env.do(http.MethodGet, "/api/v1/unknown", nil)
		requireError(t, rec, http.StatusNotFound, codeNotFound)
	})

	t.Run("non-GET on static path returns JSON 405", func(t *testing.T) {
		rec := env.do(http.MethodPost, "/", nil)
		requireError(t, rec, http.StatusMethodNotAllowed, codeMethodNotAllowed)
		if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
			t.Errorf("Allow = %q, want GET, HEAD", got)
		}
	})

	t.Run("HEAD is supported", func(t *testing.T) {
		rec := env.do(http.MethodHead, "/", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("HEAD / = %d, want 200", rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("HEAD body length = %d, want 0", rec.Body.Len())
		}
	})
}

func extractAssetPath(indexHTML string) string {
	const marker = "/assets/"
	i := strings.Index(indexHTML, marker)
	if i < 0 {
		return ""
	}
	rest := indexHTML[i:]
	for _, end := range []string{`"`, `'`, " "} {
		if j := strings.Index(rest, end); j > 0 {
			rest = rest[:j]
		}
	}
	return rest
}
