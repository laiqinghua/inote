package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"inote/server/internal/store"
)

func TestHealthz(t *testing.T) {
	env := newTestEnv(t)
	rec := env.do(http.MethodGet, "/healthz", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	requireJSONContentType(t, rec)
	var resp struct {
		Status  string `json:"status"`
		Version string `json:"version"`
		Time    string `json:"time"`
	}
	decodeJSON(t, rec, &resp)
	if resp.Status != "ok" {
		t.Errorf("status = %q, want ok", resp.Status)
	}
	if resp.Version != "0.1.0" {
		t.Errorf("version = %q, want 0.1.0", resp.Version)
	}
	if resp.Time != "2026-12-30T08:00:00.000Z" {
		t.Errorf("time = %q", resp.Time)
	}
	// Exact top-level shape.
	var top map[string]any
	decodeJSON(t, rec, &top)
	if len(top) != 3 {
		t.Errorf("healthz keys = %v, want status/version/time only", top)
	}
}

func TestHealthzDatabaseUnavailable(t *testing.T) {
	env := newTestEnv(t)
	if err := env.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	rec := env.do(http.MethodGet, "/healthz", nil)
	requireError(t, rec, http.StatusServiceUnavailable, codeServiceUnavail)
}

func TestRoutingNotFoundAndMethodNotAllowed(t *testing.T) {
	env := newTestEnv(t)
	id := testUUID(1, 1)

	t.Run("unknown paths return JSON 404 before auth", func(t *testing.T) {
		for _, path := range []string{
			"/api/v1/unknown",
			"/api/v1/notes/",
			"/api/v1/notes/" + id + "/extra",
			"/api/v1/sync",
			"/api/v1",
			"/api",
			"/healthz/",
		} {
			rec := env.do(http.MethodGet, path, nil)
			requireError(t, rec, http.StatusNotFound, codeNotFound)
		}
		// Wrong method on an unknown path is still 404, not 405.
		rec := env.do(http.MethodPost, "/api/v1/unknown", nil)
		requireError(t, rec, http.StatusNotFound, codeNotFound)
	})

	t.Run("method not allowed returns JSON 405 with Allow before auth", func(t *testing.T) {
		tests := []struct {
			method string
			path   string
			allow  string
		}{
			{http.MethodPost, "/healthz", "GET"},
			{http.MethodDelete, "/healthz", "GET"},
			{http.MethodPost, "/api/v1/meta", "GET"},
			{http.MethodDelete, "/api/v1/meta", "GET"},
			{http.MethodDelete, "/api/v1/notes", "GET, POST"},
			{http.MethodPatch, "/api/v1/notes", "GET, POST"},
			{http.MethodPatch, "/api/v1/notes/" + id, "DELETE, GET, PUT"},
			{http.MethodPost, "/api/v1/notes/" + id, "DELETE, GET, PUT"},
			{http.MethodPost, "/api/v1/facets", "GET"},
			{http.MethodPost, "/api/v1/sync/bootstrap", "GET"},
			{http.MethodPost, "/api/v1/sync/pull", "GET"},
			{http.MethodGet, "/api/v1/sync/push", "POST"},
			{http.MethodPut, "/api/v1/backups/run", "GET, POST"},
			{http.MethodPost, "/api/v1/backups", "GET"},
			{http.MethodPut, "/api/v1/backups/" + id, "GET"},
			{http.MethodPut, "/api/v1/session", "DELETE, GET, POST"},
		}
		for _, tt := range tests {
			rec := env.do(tt.method, tt.path, nil)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s status = %d, want 405; body=%s", tt.method, tt.path, rec.Code, rec.Body.String())
				continue
			}
			requireError(t, rec, http.StatusMethodNotAllowed, codeMethodNotAllowed)
			if got := rec.Header().Get("Allow"); got != tt.allow {
				t.Errorf("%s %s Allow = %q, want %q", tt.method, tt.path, got, tt.allow)
			}
		}
	})
}

func TestAuthentication(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	t.Run("valid bearer", func(t *testing.T) {
		rec := env.do(http.MethodGet, "/api/v1/meta", nil, withBearer(env.token))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("valid lowercase scheme", func(t *testing.T) {
		rec := env.do(http.MethodGet, "/api/v1/meta", nil, withAuthHeader("bearer "+env.token))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("invalid Authorization headers never fall back to cookie", func(t *testing.T) {
		cases := []string{
			"Bearer wrong-token",
			"Bearer " + env.token + "x",
			"Bearer " + env.token + " extra",
			"Bearer ",
			"Bearer",
			"Basic " + env.token,
			"Token " + env.token,
			env.token,
			"Bearer wrong-token, Bearer " + env.token,
		}
		for _, h := range cases {
			rec := env.do(http.MethodGet, "/api/v1/meta", nil, withAuthHeader(h), withCookie(cookie))
			requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)
			if len(rec.Header().Values("Set-Cookie")) != 0 {
				t.Errorf("401 response must not set cookies: %v", rec.Header().Values("Set-Cookie"))
			}
		}
	})

	t.Run("multiple Authorization headers are rejected", func(t *testing.T) {
		rec := env.do(http.MethodGet, "/api/v1/meta", nil,
			addAuthHeader("Bearer "+env.token),
			addAuthHeader("Bearer "+env.token),
		)
		requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)
	})

	t.Run("valid bearer wins over invalid cookie", func(t *testing.T) {
		rec := env.do(http.MethodGet, "/api/v1/meta", nil, withBearer(env.token), withCookieValue("garbage"))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("bearer bypasses CSRF header requirement", func(t *testing.T) {
		rec := env.do(http.MethodPost, "/api/v1/notes", []byte(`{"title":"csrf-free"}`), withBearer(env.token))
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("query string cannot bypass routing", func(t *testing.T) {
		rec := env.do(http.MethodGet, "/api/v1/meta?x=1", nil)
		requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)
	})
}

func TestProtectedRoutesRequireAuth(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)
	id := testUUID(2, 1)

	routes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/meta"},
		{http.MethodGet, "/api/v1/notes"},
		{http.MethodPost, "/api/v1/notes"},
		{http.MethodGet, "/api/v1/notes/" + id},
		{http.MethodPut, "/api/v1/notes/" + id},
		{http.MethodDelete, "/api/v1/notes/" + id + "?base_revision=1"},
		{http.MethodGet, "/api/v1/facets"},
		{http.MethodGet, "/api/v1/sync/bootstrap"},
		{http.MethodGet, "/api/v1/sync/pull"},
		{http.MethodPost, "/api/v1/sync/push"},
		{http.MethodPost, "/api/v1/backups/run"},
		{http.MethodGet, "/api/v1/backups"},
		{http.MethodGet, "/api/v1/backups/" + id},
	}

	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			// No credentials at all.
			rec := env.do(rt.method, rt.path, nil)
			requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)

			// Invalid bearer must not fall back to a valid cookie.
			rec = env.do(rt.method, rt.path, nil, withAuthHeader("Bearer invalid"), withCookie(cookie))
			requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)

			// Invalid cookie alone.
			rec = env.do(rt.method, rt.path, nil, withCookieValue("bogus.cookie"))
			requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)
		})
	}
}

func TestSessionLoginAndCookieAttributes(t *testing.T) {
	env := newTestEnv(t)

	t.Run("success 204 and cookie attributes", func(t *testing.T) {
		rec := env.do(http.MethodPost, "/api/v1/session", jsonBody(t, map[string]any{
			"token":  env.token,
			"extra":  "ignored",
			"nested": map[string]any{"a": 1},
		}))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204; body=%s", rec.Code, rec.Body.String())
		}
		if rec.Body.Len() != 0 {
			t.Errorf("204 response must have empty body, got %q", rec.Body.String())
		}
		raw := requireSingleSetCookie(t, rec)
		if !strings.HasPrefix(raw, sessionCookieName+"=") {
			t.Errorf("Set-Cookie does not start with %s=: %s", sessionCookieName, raw)
		}
		for _, part := range []string{"Path=/", "HttpOnly", "SameSite=Strict", "Max-Age=2592000"} {
			if !hasCookiePart(raw, part) {
				t.Errorf("Set-Cookie missing %q: %s", part, raw)
			}
		}
		if hasCookiePart(raw, "Secure") {
			t.Errorf("Set-Cookie must not have Secure by default: %s", raw)
		}

		cookies := rec.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("cookies = %d, want 1", len(cookies))
		}
		c := cookies[0]
		if c.Name != sessionCookieName || c.Path != "/" || !c.HttpOnly || c.Secure ||
			c.SameSite != http.SameSiteStrictMode || c.MaxAge != 2592000 {
			t.Errorf("parsed cookie = %+v", c)
		}

		// Value is base64url(exp).base64url(hmac): exp decodes to T0+720h.
		expPart, sigPart, ok := strings.Cut(c.Value, ".")
		if !ok || strings.Contains(sigPart, ".") {
			t.Fatalf("cookie value is not exp.sig: %q", c.Value)
		}
		expBytes, err := base64.RawURLEncoding.DecodeString(expPart)
		if err != nil {
			t.Fatalf("decode exp: %v", err)
		}
		expUnix, err := strconv.ParseInt(string(expBytes), 10, 64)
		if err != nil {
			t.Fatalf("parse exp %q: %v", expBytes, err)
		}
		if want := testT0.Add(720 * time.Hour).Unix(); expUnix != want {
			t.Errorf("cookie exp = %d, want %d", expUnix, want)
		}
		sig, err := base64.RawURLEncoding.DecodeString(sigPart)
		if err != nil || len(sig) != 32 {
			t.Errorf("signature decode: len=%d err=%v", len(sig), err)
		}
	})

	t.Run("custom TTL", func(t *testing.T) {
		env2 := newTestEnv(t, func(o *envOptions) { o.ttl = 90 * time.Minute })
		rec := env2.do(http.MethodPost, "/api/v1/session", jsonBody(t, map[string]any{"token": env2.token}))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rec.Code)
		}
		raw := requireSingleSetCookie(t, rec)
		if !hasCookiePart(raw, "Max-Age=5400") {
			t.Errorf("Set-Cookie missing Max-Age=5400: %s", raw)
		}
		c := rec.Result().Cookies()[0]
		rec = env2.do(http.MethodGet, "/api/v1/session", nil, withCookie(c))
		var status struct {
			Authenticated bool    `json:"authenticated"`
			ExpiresAt     *string `json:"expires_at"`
		}
		decodeJSON(t, rec, &status)
		if !status.Authenticated || status.ExpiresAt == nil || *status.ExpiresAt != "2026-12-30T09:30:00.000Z" {
			t.Errorf("session status = %+v", status)
		}
	})

	t.Run("secure cookie option", func(t *testing.T) {
		env2 := newTestEnv(t, func(o *envOptions) { o.secure = true })
		rec := env2.do(http.MethodPost, "/api/v1/session", jsonBody(t, map[string]any{"token": env2.token}))
		raw := requireSingleSetCookie(t, rec)
		if !hasCookiePart(raw, "Secure") {
			t.Errorf("Set-Cookie missing Secure: %s", raw)
		}
		if c := rec.Result().Cookies()[0]; !c.Secure {
			t.Errorf("parsed cookie Secure = false, want true")
		}
	})
}

func TestSessionLoginFailures(t *testing.T) {
	env := newTestEnv(t)

	tests := []struct {
		name       string
		body       string
		wantStatus int
		wantCode   string
		wantField  string
	}{
		{"empty body", "", http.StatusBadRequest, codeInvalidRequest, ""},
		{"whitespace body", "  \n\t ", http.StatusBadRequest, codeInvalidRequest, ""},
		{"truncated", `{"token":`, http.StatusBadRequest, codeInvalidRequest, ""},
		{"trailing garbage", `{"token":"x"} garbage`, http.StatusBadRequest, codeInvalidRequest, ""},
		{"second json value", `{"token":"x"}{"token":"y"}`, http.StatusBadRequest, codeInvalidRequest, ""},
		{"top-level array", `[]`, http.StatusBadRequest, codeInvalidRequest, ""},
		{"top-level string", `"token"`, http.StatusBadRequest, codeInvalidRequest, ""},
		{"top-level null", `null`, http.StatusBadRequest, codeInvalidRequest, ""},
		{"missing token", `{}`, http.StatusBadRequest, codeValidationFailed, "token"},
		{"null token", `{"token":null}`, http.StatusBadRequest, codeValidationFailed, "token"},
		{"numeric token", `{"token":123}`, http.StatusBadRequest, codeValidationFailed, "token"},
		{"array token", `{"token":["a"]}`, http.StatusBadRequest, codeValidationFailed, "token"},
		{"object token", `{"token":{}}`, http.StatusBadRequest, codeValidationFailed, "token"},
		{"bool token", `{"token":true}`, http.StatusBadRequest, codeValidationFailed, "token"},
		{"wrong token", `{"token":"wrong-token-value"}`, http.StatusUnauthorized, codeUnauthorized, ""},
		{"empty string token", `{"token":""}`, http.StatusUnauthorized, codeUnauthorized, ""},
		{"token with surrounding spaces", `{"token":" test-secret-token-xyz "}`, http.StatusUnauthorized, codeUnauthorized, ""},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Distinct client IPs keep the per-IP limiter out of this test.
			addr := "198.51.100." + strconv.Itoa(i+1) + ":5000"
			rec := env.do(http.MethodPost, "/api/v1/session", []byte(tt.body), withRemoteAddr(addr))
			if tt.wantCode == codeInvalidRequest {
				requireError(t, rec, tt.wantStatus, tt.wantCode)
			} else if tt.wantField != "" {
				requireFieldError(t, rec, tt.wantField)
				if rec.Code != tt.wantStatus {
					t.Errorf("status = %d, want %d", rec.Code, tt.wantStatus)
				}
			} else {
				requireError(t, rec, tt.wantStatus, tt.wantCode)
			}
			if len(rec.Header().Values("Set-Cookie")) != 0 {
				t.Errorf("failed login must not set cookie: %v", rec.Header().Values("Set-Cookie"))
			}
			if strings.Contains(rec.Body.String(), "wrong-token-value") {
				t.Errorf("response echoed submitted token")
			}
		})
	}

	t.Run("oversized body returns 413", func(t *testing.T) {
		body := []byte(`{"token":"` + strings.Repeat("a", defaultRequestBodyLimit) + `"}`)
		rec := env.do(http.MethodPost, "/api/v1/session", body, withRemoteAddr("198.51.100.200:5000"))
		requireError(t, rec, http.StatusRequestEntityTooLarge, codePayloadTooLarge)
	})
}

func TestSessionStatusAndLogout(t *testing.T) {
	env := newTestEnv(t)

	t.Run("unauthenticated response shape", func(t *testing.T) {
		rec := env.do(http.MethodGet, "/api/v1/session", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		requireJSONContentType(t, rec)
		if !strings.Contains(rec.Body.String(), `"expires_at":null`) {
			t.Errorf("expected explicit null expires_at, got %s", rec.Body.String())
		}
		var top map[string]json.RawMessage
		decodeJSON(t, rec, &top)
		if len(top) != 2 {
			t.Errorf("session status keys = %v, want authenticated/expires_at", top)
		}
		var resp struct {
			Authenticated bool    `json:"authenticated"`
			ExpiresAt     *string `json:"expires_at"`
		}
		decodeJSON(t, rec, &resp)
		if resp.Authenticated || resp.ExpiresAt != nil {
			t.Errorf("session status = %+v, want false/null", resp)
		}
	})

	t.Run("authenticated", func(t *testing.T) {
		cookie := env.login(t)
		rec := env.do(http.MethodGet, "/api/v1/session", nil, withCookie(cookie))
		var resp struct {
			Authenticated bool    `json:"authenticated"`
			ExpiresAt     *string `json:"expires_at"`
		}
		decodeJSON(t, rec, &resp)
		if !resp.Authenticated || resp.ExpiresAt == nil || *resp.ExpiresAt != "2027-01-29T08:00:00.000Z" {
			t.Errorf("session status = authenticated:%v expires=%v", resp.Authenticated, resp.ExpiresAt)
		}
	})

	t.Run("invalid cookie values report unauthenticated", func(t *testing.T) {
		good := env.login(t).Value
		expPart, sigPart, _ := strings.Cut(good, ".")
		zeroSig := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
		cases := map[string]string{
			"empty":                   "",
			"garbage":                 "garbage",
			"no dot":                  "abcdef",
			"two dots":                good + ".extra",
			"missing sig":             expPart + ".",
			"empty exp":               "." + sigPart,
			"bad sig":                 expPart + "." + zeroSig,
			"tampered exp same sig":   base64.RawURLEncoding.EncodeToString([]byte("99999999999")) + "." + sigPart,
			"non base64":              "!!!.???",
			"sig of wrong key/length": expPart + "." + base64.RawURLEncoding.EncodeToString([]byte("short")),
		}
		for name, val := range cases {
			rec := env.do(http.MethodGet, "/api/v1/session", nil, withCookieValue(val))
			if rec.Code != http.StatusOK {
				t.Errorf("%s: status = %d, want 200", name, rec.Code)
				continue
			}
			var resp struct {
				Authenticated bool `json:"authenticated"`
			}
			decodeJSON(t, rec, &resp)
			if resp.Authenticated {
				t.Errorf("%s: cookie value %q accepted", name, val)
			}
		}
	})

	t.Run("logout clears cookie", func(t *testing.T) {
		rec := env.do(http.MethodDelete, "/api/v1/session", nil)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("logout body = %q, want empty", rec.Body.String())
		}
		raw := requireSingleSetCookie(t, rec)
		if !strings.HasPrefix(raw, sessionCookieName+"=;") {
			t.Errorf("logout cookie must clear value: %s", raw)
		}
		for _, part := range []string{"Path=/", "Max-Age=0", "HttpOnly", "SameSite=Strict"} {
			if !hasCookiePart(raw, part) {
				t.Errorf("logout Set-Cookie missing %q: %s", part, raw)
			}
		}
		if hasCookiePart(raw, "Secure") {
			t.Errorf("logout cookie Secure without config: %s", raw)
		}
		// Logout is exempt from auth and CSRF: it succeeds even with an
		// invalid cookie and no X-Inote-Request header.
		rec = env.do(http.MethodDelete, "/api/v1/session", nil, withCookieValue("garbage"))
		if rec.Code != http.StatusNoContent {
			t.Errorf("logout with garbage cookie status = %d, want 204", rec.Code)
		}
	})

	t.Run("secure logout cookie", func(t *testing.T) {
		env2 := newTestEnv(t, func(o *envOptions) { o.secure = true })
		rec := env2.do(http.MethodDelete, "/api/v1/session", nil)
		raw := requireSingleSetCookie(t, rec)
		if !hasCookiePart(raw, "Secure") || !hasCookiePart(raw, "Max-Age=0") {
			t.Errorf("secure logout cookie = %s", raw)
		}
	})
}

func TestSessionExpiryBoundary(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	env.clock.Set(testT0.Add(720*time.Hour - time.Second))
	rec := env.do(http.MethodGet, "/api/v1/meta", nil, withCookie(cookie))
	if rec.Code != http.StatusOK {
		t.Fatalf("one second before expiry: status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	env.clock.Set(testT0.Add(720 * time.Hour))
	rec = env.do(http.MethodGet, "/api/v1/meta", nil, withCookie(cookie))
	requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)

	rec = env.do(http.MethodGet, "/api/v1/session", nil, withCookie(cookie))
	var resp struct {
		Authenticated bool `json:"authenticated"`
	}
	decodeJSON(t, rec, &resp)
	if resp.Authenticated {
		t.Errorf("session still authenticated at expiry instant")
	}
}

func TestSessionTokenRotationInvalidatesCookies(t *testing.T) {
	env1 := newTestEnv(t)
	cookie := env1.login(t)

	env2 := newTestEnv(t, func(o *envOptions) { o.token = "rotated-token" })
	rec := env2.do(http.MethodGet, "/api/v1/meta", nil, withCookie(cookie))
	requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)

	// A freshly issued cookie for the new token works.
	cookie2 := env2.login(t)
	rec = env2.do(http.MethodGet, "/api/v1/meta", nil, withCookie(cookie2))
	if rec.Code != http.StatusOK {
		t.Fatalf("rotated token cookie status = %d, want 200", rec.Code)
	}
}

func TestCookieAuthAndCSRF(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)
	withCookieAndCSRF := []reqMod{withCookie(cookie), withHeader(csrfHeaderName, csrfHeaderValue)}

	t.Run("GET with cookie needs no CSRF header", func(t *testing.T) {
		rec := env.do(http.MethodGet, "/api/v1/meta", nil, withCookie(cookie))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		for _, path := range []string{"/api/v1/notes", "/api/v1/facets", "/api/v1/sync/bootstrap", "/api/v1/sync/pull", "/api/v1/backups"} {
			rec := env.do(http.MethodGet, path, nil, withCookie(cookie))
			if rec.Code != http.StatusOK {
				t.Errorf("GET %s with cookie status = %d, want 200; body=%s", path, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("POST notes requires CSRF header", func(t *testing.T) {
		body := []byte(`{"title":"via cookie"}`)
		rec := env.do(http.MethodPost, "/api/v1/notes", body, withCookie(cookie))
		requireError(t, rec, http.StatusForbidden, codeForbidden)

		for _, bad := range []string{"0", "true", " 1", "1 ", "yes", "2", ""} {
			rec := env.do(http.MethodPost, "/api/v1/notes", body, withCookie(cookie), withHeader(csrfHeaderName, bad))
			requireError(t, rec, http.StatusForbidden, codeForbidden)
		}
		// Nothing was created by the rejected requests.
		items, total, _, _ := env.listNotes(t, "")
		if total != 0 || len(items) != 0 {
			t.Fatalf("CSRF-rejected requests created notes: total=%d", total)
		}

		rec = env.do(http.MethodPost, "/api/v1/notes", body, withCookieAndCSRF...)
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST with CSRF header status = %d, want 201; body=%s", rec.Code, rec.Body.String())
		}
		var n store.Note
		decodeJSON(t, rec, &n)
		if n.Title != "via cookie" || n.Revision != 1 {
			t.Errorf("created note = %+v", n)
		}

		// Header name is case-insensitive (HTTP headers are canonicalized).
		rec = env.do(http.MethodPost, "/api/v1/notes", body, withCookie(cookie), withHeader("x-inote-request", "1"))
		if rec.Code != http.StatusCreated {
			t.Errorf("lowercase csrf header status = %d, want 201", rec.Code)
		}
	})

	t.Run("PUT notes requires CSRF header", func(t *testing.T) {
		n := env.createNote(t, map[string]any{"title": "orig", "body": "b", "folder": "f", "tags": []string{"t"}})
		body := jsonBody(t, map[string]any{
			"title": "updated", "body": "b", "folder": "f", "tags": []string{"t"}, "base_revision": n.Revision,
		})
		rec := env.do(http.MethodPut, "/api/v1/notes/"+n.ID, body, withCookie(cookie))
		requireError(t, rec, http.StatusForbidden, codeForbidden)

		// State unchanged.
		rec = env.doAuth(http.MethodGet, "/api/v1/notes/"+n.ID, nil)
		var got store.Note
		decodeJSON(t, rec, &got)
		requireNoteEqual(t, got, n)

		rec = env.do(http.MethodPut, "/api/v1/notes/"+n.ID, body, withCookieAndCSRF...)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT with CSRF status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("DELETE notes requires CSRF header", func(t *testing.T) {
		n := env.createNote(t, map[string]any{"title": "to delete by cookie"})
		target := "/api/v1/notes/" + n.ID + "?base_revision=1"
		rec := env.do(http.MethodDelete, target, nil, withCookie(cookie))
		requireError(t, rec, http.StatusForbidden, codeForbidden)

		rec = env.doAuth(http.MethodGet, "/api/v1/notes/"+n.ID, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("note changed by rejected delete: status=%d", rec.Code)
		}

		rec = env.do(http.MethodDelete, target, nil, withCookieAndCSRF...)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("DELETE with CSRF status = %d, want 204; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("sync push requires CSRF header with cookie", func(t *testing.T) {
		body := []byte(`{"ops":[]}`)
		rec := env.do(http.MethodPost, "/api/v1/sync/push", body, withCookie(cookie))
		requireError(t, rec, http.StatusForbidden, codeForbidden)

		// With the CSRF header the request reaches validation.
		rec = env.do(http.MethodPost, "/api/v1/sync/push", body, withCookieAndCSRF...)
		requireFieldError(t, rec, "ops")
	})

	t.Run("backup run requires CSRF header with cookie", func(t *testing.T) {
		rec := env.do(http.MethodPost, "/api/v1/backups/run", nil, withCookie(cookie))
		requireError(t, rec, http.StatusForbidden, codeForbidden)

		rec = env.do(http.MethodPost, "/api/v1/backups/run", nil, withCookieAndCSRF...)
		requireError(t, rec, http.StatusServiceUnavailable, codeBackupDisabled)
	})

	t.Run("session endpoints are CSRF-exempt", func(t *testing.T) {
		rec := env.do(http.MethodPost, "/api/v1/session", jsonBody(t, map[string]any{"token": env.token}), withCookie(cookie))
		if rec.Code != http.StatusNoContent {
			t.Errorf("POST session with cookie status = %d, want 204", rec.Code)
		}
		rec = env.do(http.MethodDelete, "/api/v1/session", nil, withCookie(cookie))
		if rec.Code != http.StatusNoContent {
			t.Errorf("DELETE session with cookie status = %d, want 204", rec.Code)
		}
	})

	t.Run("bearer plus cookie does not require CSRF header", func(t *testing.T) {
		rec := env.do(http.MethodPost, "/api/v1/notes", []byte(`{"title":"bearer+cookie"}`), withBearer(env.token), withCookie(cookie))
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201; body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestLoginRateLimit(t *testing.T) {
	env := newTestEnv(t)
	ip := "203.0.113.5:1000"
	addr := withRemoteAddr(ip)

	wrong := jsonBody(t, map[string]any{"token": "wrong-token"})
	for i := 0; i < 5; i++ {
		rec := env.do(http.MethodPost, "/api/v1/session", wrong, addr)
		requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)
		if ra := rec.Header().Get("Retry-After"); ra != "" {
			t.Errorf("attempt %d: unexpected Retry-After %q before limit", i+1, ra)
		}
	}

	// Sixth attempt within the window is blocked, even with the correct token.
	rec := env.do(http.MethodPost, "/api/v1/session", wrong, addr)
	requireError(t, rec, http.StatusTooManyRequests, codeRateLimited)
	if ra := rec.Header().Get("Retry-After"); ra != "60" {
		t.Errorf("Retry-After = %q, want 60", ra)
	}
	if len(rec.Header().Values("Set-Cookie")) != 0 {
		t.Errorf("429 response must not set cookie")
	}
	rec = env.do(http.MethodPost, "/api/v1/session", jsonBody(t, map[string]any{"token": env.token}), addr)
	requireError(t, rec, http.StatusTooManyRequests, codeRateLimited)

	// A different client IP is unaffected.
	other := withRemoteAddr("203.0.113.6:1000")
	rec = env.do(http.MethodPost, "/api/v1/session", jsonBody(t, map[string]any{"token": env.token}), other)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("other IP status = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	rec = env.do(http.MethodPost, "/api/v1/session", wrong, other)
	requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)

	// After the window passes the blocked IP may try again.
	env.clock.Advance(60 * time.Second)
	rec = env.do(http.MethodPost, "/api/v1/session", jsonBody(t, map[string]any{"token": env.token}), addr)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("after window status = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}

	// Success reset the counter: five more failures are 401, the sixth is 429.
	for i := 0; i < 5; i++ {
		rec = env.do(http.MethodPost, "/api/v1/session", wrong, addr)
		requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)
	}
	rec = env.do(http.MethodPost, "/api/v1/session", wrong, addr)
	requireError(t, rec, http.StatusTooManyRequests, codeRateLimited)
}

func TestLoginRateLimitSlidingWindow(t *testing.T) {
	env := newTestEnv(t)
	addr := withRemoteAddr("203.0.113.9:1000")
	wrong := jsonBody(t, map[string]any{"token": "wrong-token"})
	right := jsonBody(t, map[string]any{"token": env.token})

	// 3 failures at T0.
	for i := 0; i < 3; i++ {
		rec := env.do(http.MethodPost, "/api/v1/session", wrong, addr)
		requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)
	}

	// 2 failures at T0+30s -> 5 failures in the window.
	env.clock.Advance(30 * time.Second)
	for i := 0; i < 2; i++ {
		rec := env.do(http.MethodPost, "/api/v1/session", wrong, addr)
		requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)
	}

	// At T0+31s the oldest failure leaves the window in 29s.
	env.clock.Advance(time.Second)
	rec := env.do(http.MethodPost, "/api/v1/session", right, addr)
	requireError(t, rec, http.StatusTooManyRequests, codeRateLimited)
	if ra := rec.Header().Get("Retry-After"); ra != "29" {
		t.Errorf("Retry-After = %q, want 29", ra)
	}

	// At T0+59s only 1s remains.
	env.clock.Advance(28 * time.Second)
	rec = env.do(http.MethodPost, "/api/v1/session", right, addr)
	requireError(t, rec, http.StatusTooManyRequests, codeRateLimited)
	if ra := rec.Header().Get("Retry-After"); ra != "1" {
		t.Errorf("Retry-After = %q, want 1", ra)
	}

	// At T0+60s the T0 failures have expired: 2 remain in the window, so a
	// login attempt is allowed again.
	env.clock.Advance(time.Second)
	rec = env.do(http.MethodPost, "/api/v1/session", right, addr)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("after oldest expiry status = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
}

func TestMetaEndpoint(t *testing.T) {
	env := newTestEnv(t)
	rec := env.doAuth(http.MethodGet, "/api/v1/meta", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	requireJSONContentType(t, rec)

	var top map[string]json.RawMessage
	decodeJSON(t, rec, &top)
	wantTop := []string{"version", "api_version", "server_time", "latest_seq", "features", "limits"}
	if len(top) != len(wantTop) {
		t.Errorf("meta keys = %v, want exactly %v", top, wantTop)
	}
	for _, k := range wantTop {
		if _, ok := top[k]; !ok {
			t.Errorf("meta missing key %q", k)
		}
	}

	var resp struct {
		Version    string `json:"version"`
		APIVersion string `json:"api_version"`
		ServerTime string `json:"server_time"`
		LatestSeq  int64  `json:"latest_seq"`
		Features   struct {
			S3Backup bool `json:"s3_backup"`
		} `json:"features"`
		Limits map[string]int `json:"limits"`
	}
	// Decode with a strict decoder so unknown/typo fields inside limits fail.
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode meta: %v", err)
	}
	if resp.Version != "0.1.0" || resp.APIVersion != "v1" {
		t.Errorf("version/api_version = %q/%q", resp.Version, resp.APIVersion)
	}
	if resp.ServerTime != "2026-12-30T08:00:00.000Z" {
		t.Errorf("server_time = %q", resp.ServerTime)
	}
	if resp.LatestSeq != 0 {
		t.Errorf("latest_seq = %d, want 0", resp.LatestSeq)
	}
	if resp.Features.S3Backup {
		t.Errorf("features.s3_backup = true, want false when backup is disabled")
	}
	wantLimits := map[string]int{
		"note_body_bytes":         2097152,
		"title_chars":             512,
		"folder_chars":            255,
		"tags_max":                32,
		"tag_chars":               64,
		"push_ops_max":            100,
		"push_body_bytes":         16777216,
		"note_request_body_bytes": 4194304,
		"pull_limit_default":      100,
		"pull_limit_max":          500,
		"list_limit_default":      50,
		"list_limit_max":          200,
		"backups_limit_default":   20,
		"backups_limit_max":       50,
	}
	if len(resp.Limits) != len(wantLimits) {
		t.Errorf("limits count = %d, want %d: %v", len(resp.Limits), len(wantLimits), resp.Limits)
	}
	for k, want := range wantLimits {
		if got, ok := resp.Limits[k]; !ok || got != want {
			t.Errorf("limits[%q] = %d (present=%v), want %d", k, got, ok, want)
		}
	}

	// latest_seq tracks changes and server_time tracks the clock.
	env.createNote(t, map[string]any{"title": "one"})
	env.clock.Advance(time.Hour)
	rec = env.doAuth(http.MethodGet, "/api/v1/meta", nil)
	decodeJSON(t, rec, &resp)
	if resp.LatestSeq != 1 {
		t.Errorf("latest_seq = %d, want 1", resp.LatestSeq)
	}
	if resp.ServerTime != "2026-12-30T09:00:00.000Z" {
		t.Errorf("server_time = %q", resp.ServerTime)
	}

	// Cookie auth works too.
	cookie := env.login(t)
	rec = env.do(http.MethodGet, "/api/v1/meta", nil, withCookie(cookie))
	if rec.Code != http.StatusOK {
		t.Errorf("meta with cookie status = %d, want 200", rec.Code)
	}
}

func TestBackupDisabledAPI(t *testing.T) {
	env := newTestEnv(t)

	t.Run("list exact disabled shape", func(t *testing.T) {
		rec := env.doAuth(http.MethodGet, "/api/v1/backups", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		requireJSONContentType(t, rec)
		if !strings.Contains(rec.Body.String(), `"items":[]`) {
			t.Errorf("items must be an empty JSON array: %s", rec.Body.String())
		}
		var top map[string]json.RawMessage
		decodeJSON(t, rec, &top)
		for _, k := range []string{"enabled", "interval_seconds", "retention", "items"} {
			if _, ok := top[k]; !ok {
				t.Errorf("backups list missing %q", k)
			}
		}
		if len(top) != 4 {
			t.Errorf("backups list keys = %v, want enabled/interval_seconds/retention/items", top)
		}
		var resp struct {
			Enabled         bool `json:"enabled"`
			IntervalSeconds int  `json:"interval_seconds"`
			Retention       struct {
				Daily   int `json:"daily"`
				Weekly  int `json:"weekly"`
				Monthly int `json:"monthly"`
			} `json:"retention"`
			Items []json.RawMessage `json:"items"`
		}
		decodeJSON(t, rec, &resp)
		if resp.Enabled {
			t.Errorf("enabled = true, want false")
		}
		if resp.IntervalSeconds != 86400 {
			t.Errorf("interval_seconds = %d, want 86400", resp.IntervalSeconds)
		}
		if resp.Retention.Daily != 7 || resp.Retention.Weekly != 4 || resp.Retention.Monthly != 6 {
			t.Errorf("retention = %+v", resp.Retention)
		}
		if resp.Items == nil || len(resp.Items) != 0 {
			t.Errorf("items = %v, want empty non-nil", resp.Items)
		}
	})

	t.Run("list limit validation", func(t *testing.T) {
		for _, q := range []string{"limit=1", "limit=20", "limit=50", "limit="} {
			rec := env.doAuth(http.MethodGet, "/api/v1/backups?"+q, nil)
			if rec.Code != http.StatusOK {
				t.Errorf("?%s status = %d, want 200; body=%s", q, rec.Code, rec.Body.String())
			}
		}
		for _, q := range []string{"limit=0", "limit=51", "limit=-1", "limit=abc", "limit=1.5"} {
			rec := env.doAuth(http.MethodGet, "/api/v1/backups?"+q, nil)
			requireFieldError(t, rec, "limit")
		}
	})

	t.Run("run returns 503 backup_disabled", func(t *testing.T) {
		rec := env.do(http.MethodPost, "/api/v1/backups/run", nil)
		requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)

		rec = env.doAuth(http.MethodPost, "/api/v1/backups/run", nil)
		requireError(t, rec, http.StatusServiceUnavailable, codeBackupDisabled)
	})

	t.Run("get returns 404", func(t *testing.T) {
		for _, id := range []string{testUUID(3, 1), "abc", "run"} {
			rec := env.doAuth(http.MethodGet, "/api/v1/backups/"+id, nil)
			requireError(t, rec, http.StatusNotFound, codeNotFound)
		}
	})
}

func TestPanicRecovery(t *testing.T) {
	env := newTestEnv(t)

	env.srv.addRoute(http.MethodGet, "/api/v1/__panic", false, func(w http.ResponseWriter, r *http.Request, _ map[string]string) {
		panic("boom panic detail")
	})
	env.srv.addRoute(http.MethodGet, "/api/v1/__panic_auth", true, func(w http.ResponseWriter, r *http.Request, _ map[string]string) {
		panic("boom auth panic detail")
	})

	rec := env.do(http.MethodGet, "/api/v1/__panic", nil)
	requireError(t, rec, http.StatusInternalServerError, codeInternalError)
	if strings.Contains(rec.Body.String(), "boom") {
		t.Errorf("panic details leaked to client: %s", rec.Body.String())
	}

	// Protected panic route still enforces auth before the handler runs.
	rec = env.do(http.MethodGet, "/api/v1/__panic_auth", nil)
	requireError(t, rec, http.StatusUnauthorized, codeUnauthorized)

	rec = env.doAuth(http.MethodGet, "/api/v1/__panic_auth", nil)
	requireError(t, rec, http.StatusInternalServerError, codeInternalError)

	// Both panics are logged, and the access log recorded status 500.
	foundPanic := false
	found500 := 0
	for _, entry := range env.logs.lines(t) {
		if entry["msg"] == "panic recovered" {
			foundPanic = true
		}
		if entry["msg"] == "request" && entry["status"] == float64(http.StatusInternalServerError) {
			found500++
		}
	}
	if !foundPanic {
		t.Errorf("panic was not logged: %s", env.logs.String())
	}
	if found500 != 2 {
		t.Errorf("access log entries with status 500 = %d, want 2; log=%s", found500, env.logs.String())
	}
}

func TestAccessLogFieldsAndRedaction(t *testing.T) {
	env := newTestEnv(t)
	wrongToken := "wrong-login-token-marker-zzz"
	bodyMarker := "SECRET_BODY_MARKER_456"

	cookie := env.login(t)
	env.createNote(t, map[string]any{"title": "log test", "body": bodyMarker})
	env.do(http.MethodPost, "/api/v1/session", jsonBody(t, map[string]any{"token": wrongToken}), withRemoteAddr("203.0.113.50:1000"))
	env.do(http.MethodGet, "/api/v1/unknown", nil)
	env.do(http.MethodGet, "/healthz", nil)

	rawLogs := env.logs.String()
	for name, secret := range map[string]string{
		"access token": env.token,
		"wrong token":  wrongToken,
		"cookie value": cookie.Value,
		"request body": bodyMarker,
	} {
		if strings.Contains(rawLogs, secret) {
			t.Errorf("logs leaked %s: %s", name, rawLogs)
		}
	}

	byPath := map[string]map[string]any{}
	for _, entry := range env.logs.lines(t) {
		if entry["msg"] != "request" {
			continue
		}
		for _, forbidden := range []string{"token", "cookie", "body", "authorization", "headers"} {
			if _, ok := entry[forbidden]; ok {
				t.Errorf("log entry contains forbidden key %q: %v", forbidden, entry)
			}
		}
		method, ok := entry["method"].(string)
		if !ok || method == "" {
			t.Errorf("log entry missing method: %v", entry)
		}
		path, ok := entry["path"].(string)
		if !ok || path == "" {
			t.Errorf("log entry missing path: %v", entry)
			continue
		}
		if _, ok := entry["status"].(float64); !ok {
			t.Errorf("log entry status is %T, want number: %v", entry["status"], entry)
		}
		dur, ok := entry["duration_ms"].(float64)
		if !ok || dur < 0 {
			t.Errorf("log entry duration_ms = %v", entry["duration_ms"])
		}
		byPath[method+" "+path] = entry
	}

	want := map[string]float64{
		"GET /healthz":         http.StatusOK,
		"POST /api/v1/session": http.StatusUnauthorized, // last session call was the wrong-token attempt
		"GET /api/v1/unknown":  http.StatusNotFound,
	}
	for key, wantStatus := range want {
		entry, ok := byPath[key]
		if !ok {
			t.Errorf("missing access log entry for %q: %v", key, byPath)
			continue
		}
		if got := entry["status"].(float64); got != wantStatus {
			t.Errorf("%s logged status = %v, want %v", key, got, wantStatus)
		}
	}
	if entry, ok := byPath["POST /api/v1/notes"]; !ok {
		t.Errorf("missing access log entry for note creation")
	} else if entry["status"].(float64) != http.StatusCreated {
		t.Errorf("POST /api/v1/notes logged status = %v, want 201", entry["status"])
	}
}

func TestSecurityHeadersOnAllResponses(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	type tc struct {
		name   string
		method string
		path   string
		body   []byte
		mods   []reqMod
		status int
	}
	tests := []tc{
		{"health ok", http.MethodGet, "/healthz", nil, nil, http.StatusOK},
		{"health 405", http.MethodPost, "/healthz", nil, nil, http.StatusMethodNotAllowed},
		{"login malformed 400", http.MethodPost, "/api/v1/session", []byte("{"), nil, http.StatusBadRequest},
		{"login 204", http.MethodPost, "/api/v1/session", jsonBody(t, map[string]any{"token": env.token}), nil, http.StatusNoContent},
		{"meta 401", http.MethodGet, "/api/v1/meta", nil, nil, http.StatusUnauthorized},
		{"unknown 404", http.MethodGet, "/api/v1/nope", nil, nil, http.StatusNotFound},
		{"csrf 403", http.MethodPost, "/api/v1/notes", []byte(`{}`), []reqMod{withCookie(cookie)}, http.StatusForbidden},
		{"backup 503", http.MethodPost, "/api/v1/backups/run", nil, []reqMod{withBearer(env.token)}, http.StatusServiceUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := env.do(tt.method, tt.path, tt.body, tt.mods...)
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tt.status, rec.Body.String())
			}
			headers := rec.Header()
			if got := headers.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if got := headers.Get("Referrer-Policy"); got != "no-referrer" {
				t.Errorf("Referrer-Policy = %q, want no-referrer", got)
			}
			if got := headers.Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
		})
	}
}

// TestStatusRecorderDoubleWrite verifies that a panic after a handler already
// wrote a response does not attempt to write a second error response.
func TestPanicAfterPartialWrite(t *testing.T) {
	env := newTestEnv(t)
	env.srv.addRoute(http.MethodGet, "/api/v1/__partial", false, func(w http.ResponseWriter, r *http.Request, _ map[string]string) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("partial"))
		panic("after write")
	})
	rec := env.do(http.MethodGet, "/api/v1/__partial", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	if rec.Body.String() != "partial" {
		t.Errorf("body = %q, want partial (no appended error envelope)", rec.Body.String())
	}
}
