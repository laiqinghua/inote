package httpapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"inote/server/internal/clock"
)

const (
	sessionCookieName = "inote_session"
	csrfHeaderName    = "X-Inote-Request"
	csrfHeaderValue   = "1"

	sessionKeyLabel    = "inote-session-key-v1"
	sessionMACPrefix   = "inote-session:"
	loginWindow        = time.Minute
	loginMaxFailures   = 5
	sessionExpiryGrace = time.Second
)

func hashToken(token string) [32]byte {
	return sha256.Sum256([]byte(token))
}

func deriveSessionKey(token string) []byte {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte(sessionKeyLabel))
	return mac.Sum(nil)
}

// signSessionExp produces the cookie value:
// base64url(exp).base64url(HMAC-SHA256(key, "inote-session:"+exp)).
func signSessionExp(key []byte, expUnix int64) string {
	expStr := strconv.FormatInt(expUnix, 10)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(sessionMACPrefix + expStr))
	sig := mac.Sum(nil)
	return base64.RawURLEncoding.EncodeToString([]byte(expStr)) + "." +
		base64.RawURLEncoding.EncodeToString(sig)
}

// verifySessionValue validates signature and expiry at nowUnix. It returns the
// expiry time when valid.
func verifySessionValue(key []byte, value string, nowUnix int64) (time.Time, bool) {
	expPart, sigPart, ok := strings.Cut(value, ".")
	if !ok || expPart == "" || sigPart == "" || strings.Contains(sigPart, ".") {
		return time.Time{}, false
	}
	expBytes, err := base64.RawURLEncoding.DecodeString(expPart)
	if err != nil {
		return time.Time{}, false
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigPart)
	if err != nil {
		return time.Time{}, false
	}
	expStr := string(expBytes)
	expUnix, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil {
		return time.Time{}, false
	}

	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(sessionMACPrefix + expStr))
	expected := mac.Sum(nil)
	if subtle.ConstantTimeCompare(sig, expected) != 1 {
		return time.Time{}, false
	}
	if expUnix <= nowUnix {
		return time.Time{}, false
	}
	return time.Unix(expUnix, 0).UTC(), true
}

func (s *Server) newSessionValue(now time.Time) (value string, expUnix int64, maxAge int) {
	exp := now.Add(s.sessionTTL)
	expUnix = exp.Unix()
	if expUnix <= now.Unix() {
		// Sub-second TTLs must still produce a usable session.
		expUnix = now.Unix() + 1
	}
	maxAge = int(s.sessionTTL / time.Second)
	if maxAge < 1 {
		maxAge = 1
	}
	return signSessionExp(s.sessionKey, expUnix), expUnix, maxAge
}

func (s *Server) setSessionCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   s.secureCookie,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1, // serialized as Max-Age=0
		HttpOnly: true,
		Secure:   s.secureCookie,
		SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) validBearer(header string) bool {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	sum := hashToken(token)
	return subtle.ConstantTimeCompare(sum[:], s.tokenDigest[:]) == 1
}

// authenticate enforces Bearer-or-cookie authentication for protected routes.
// When an Authorization header is present it is the only accepted credential;
// an invalid Bearer value never falls back to the cookie. Cookie-authenticated
// state-changing requests require X-Inote-Request: 1 (CSRF protection).
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) bool {
	authValues, hasAuth := r.Header["Authorization"]
	cookieAuth := false

	if hasAuth {
		if len(authValues) != 1 || !s.validBearer(authValues[0]) {
			writeError(w, http.StatusUnauthorized, codeUnauthorized, "invalid or missing access token", nil)
			return false
		}
	} else {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil || !s.validSessionCookie(cookie.Value) {
			writeError(w, http.StatusUnauthorized, codeUnauthorized, "invalid or missing access token", nil)
			return false
		}
		cookieAuth = true
	}

	if cookieAuth && isStateChangingMethod(r.Method) {
		if r.Header.Get(csrfHeaderName) != csrfHeaderValue {
			writeError(w, http.StatusForbidden, codeForbidden, "missing or invalid X-Inote-Request header", nil)
			return false
		}
	}
	return true
}

func (s *Server) validSessionCookie(value string) bool {
	_, ok := verifySessionValue(s.sessionKey, value, s.clock.Now().Unix())
	return ok
}

func isStateChangingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
		return true
	default:
		return false
	}
}

// loginLimiter is an in-memory per-IP failure limiter for session login.
type loginLimiter struct {
	mu       sync.Mutex
	clock    clock.Clock
	window   time.Duration
	max      int
	attempts map[string][]time.Time
}

func newLoginLimiter(clk clock.Clock) *loginLimiter {
	return &loginLimiter{
		clock:    clk,
		window:   loginWindow,
		max:      loginMaxFailures,
		attempts: make(map[string][]time.Time),
	}
}

func (l *loginLimiter) pruneLocked(ip string, now time.Time) []time.Time {
	ts := l.attempts[ip]
	if len(ts) == 0 {
		return nil
	}
	keep := ts[:0]
	for _, t := range ts {
		if now.Sub(t) < l.window {
			keep = append(keep, t)
		}
	}
	if len(keep) == 0 {
		delete(l.attempts, ip)
		return nil
	}
	l.attempts[ip] = keep
	return keep
}

// allow reports whether the IP may attempt a login. If not, retryAfter is the
// number of seconds until the oldest failure leaves the window.
func (l *loginLimiter) allow(ip string) (allowed bool, retryAfter int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock.Now()
	ts := l.pruneLocked(ip, now)
	if len(ts) < l.max {
		return true, 0
	}
	remaining := l.window - now.Sub(ts[0])
	secs := int(math.Ceil(remaining.Seconds()))
	if secs < 1 {
		secs = 1
	}
	return false, secs
}

func (l *loginLimiter) recordFailure(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock.Now()
	l.pruneLocked(ip, now)
	l.attempts[ip] = append(l.attempts[ip], now)

	if len(l.attempts) > 1024 {
		for key := range l.attempts {
			l.pruneLocked(key, now)
		}
	}
}

func (l *loginLimiter) reset(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.attempts, ip)
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	if r.RemoteAddr == "" {
		return "unknown"
	}
	return r.RemoteAddr
}
