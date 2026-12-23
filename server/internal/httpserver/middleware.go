package httpserver

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"raymontool/internal/auth"
	"raymontool/internal/lib"
	"raymontool/internal/store"
)

// logger is what this file's receiver-less middleware (requireSameOrigin,
// WithRequestLogging) logs through, since they wrap a bare http.Handler
// with no *Server/*store.DB to pull an injected logger from — package-level
// slog.* calls bypass the process's real injected logger, so SetLogger
// (called once from cmd/raymontool's main, alongside httpserver.New)
// replaces this with it.
var logger = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{AddSource: true}))

// SetLogger replaces the logger requireSameOrigin/WithRequestLogging log
// through.
func SetLogger(l *slog.Logger) { logger = l }

// requireSameOrigin is a minimal CSRF mitigation for the two state-changing
// routes a browser actually POSTs a form to (settings save, action
// enqueue). This app has no JS and therefore no place to mint/carry a CSRF
// token without adding one — so instead it checks that the request's
// Origin (or, failing that, Referer) header names this same host, which a
// cross-site page's auto-submitted form cannot forge. Requests with
// neither header (e.g. curl, or very old browsers) are rejected too,
// rather than silently allowed through as an exception.
func requireSameOrigin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var originHost string
		if origin := r.Header.Get("Origin"); origin != "" {
			if u, err := url.Parse(origin); err == nil {
				originHost = u.Host
			}
		} else if ref := r.Header.Get("Referer"); ref != "" {
			if u, err := url.Parse(ref); err == nil {
				originHost = u.Host
			}
		}
		// Only the host is checked, not the scheme: this app is plain HTTP
		// only, but a reverse proxy in front of it (TLS termination) makes
		// the browser send Origin/Referer with "https://" while r.Host is
		// still whatever the proxy forwarded — scheme carries no CSRF
		// protection value here, only the host does.
		if originHost == "" || originHost != r.Host {
			logger.Warn("security: rejected cross-origin POST",
				"event", "security.csrf_rejected",
				"ip", clientIP(r),
				"method", r.Method,
				"path", lib.SanitizeLogValue(r.URL.Path),
				"originHost", originHost,
				"expectedHost", r.Host,
				"channel", "security",
			)
			http.Error(w, "cross-origin request rejected", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// writeJSON encodes v as the JSON response body.
//
// note: generic over the payload type.
// why: call sites stay typed (no `any`); json.Encoder.Encode itself takes
// any internally, which is unavoidable.
func writeJSON[T any](w http.ResponseWriter, v T) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		lib.ReportError(context.Background(), "httpserver: write json", err)
	}
}

// statusRecorder wraps a ResponseWriter to capture the status code for
// logging — http.ResponseWriter has no way to read back what a handler
// wrote, only to write to it.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

// Unwrap lets http.ResponseController reach the connection.
//
// why: without it SetWriteDeadline reports "not supported", so handlers slower
// than the server's WriteTimeout (refresh now, backup run and download) lost
// their response.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

// sessionCookieName carries the opaque, DB-backed session token (see
// store.CreateSession/SessionValid and internal/auth.NewSessionToken).
const sessionCookieName = "rmt_session"

// sessionDuration is how long a login stays valid before requiring
// password re-entry — long-lived on purpose: this is a LAN-only tool
// without a "remember me" checkbox, and forcing frequent re-auth on a
// dashboard someone leaves open in a browser tab for weeks buys nothing.
const sessionDuration = 30 * 24 * time.Hour

// isSecureCookie reports whether the request was served over HTTPS or
// forwarded by a TLS-terminating reverse proxy.
//
// note: returns true only if r.TLS is non-nil or X-Forwarded-Proto is https.
// The header is client-controlled, and that is acceptable: it can only ADD the
// Secure attribute to the cookie of the very request that sent it, never
// remove it or touch anyone else's session, so spoofing it hurts only the
// spoofer. Honouring it is required behind a TLS-terminating proxy, where
// r.TLS is always nil.
// why: plain HTTP LAN access (http://192.168.x.x:2222) fails completely if Secure: true
// is set unconditionally because browsers will refuse to send the session cookie back.
func isSecureCookie(r *http.Request) bool {
	if r == nil {
		return false
	}
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string, expiresAt time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		Expires:  expiresAt,
		HttpOnly: true,
		Secure:   isSecureCookie(r),
		SameSite: http.SameSiteStrictMode,
	})
}

// setAutoRefreshCookie stores the auto-refresh choice (a refreshChoices value) for a year.
//
// note: lives beside the session cookie helpers on purpose.
// why: same dynamic-Secure pattern (isSecureCookie) and same documented gosec
// G124 exclusion in lint/.golangci.yml; a second copy elsewhere would need a
// second exclusion rule.
func setAutoRefreshCookie(w http.ResponseWriter, r *http.Request, value string) {
	http.SetCookie(w, &http.Cookie{
		Name:     autoRefreshCookieName,
		Value:    value,
		Path:     "/",
		Expires:  time.Now().Add(365 * 24 * time.Hour),
		HttpOnly: true,
		Secure:   isSecureCookie(r),
		SameSite: http.SameSiteStrictMode,
	})
}

// setThemeCookie stores the color mode (a themeChoices value) for a year.
//
// note: lives beside the other cookie helpers on purpose.
// why: same dynamic-Secure pattern (isSecureCookie) covered by the one
// documented gosec G124 exclusion for this file.
func setThemeCookie(w http.ResponseWriter, r *http.Request, value string) {
	http.SetCookie(w, &http.Cookie{
		Name:     themeCookieName,
		Value:    value,
		Path:     "/",
		Expires:  time.Now().Add(365 * 24 * time.Hour),
		HttpOnly: true,
		Secure:   isSecureCookie(r),
		SameSite: http.SameSiteStrictMode,
	})
}

// clearAutoRefreshCookie expires the preference, returning to the default (auto-refresh on).
func clearAutoRefreshCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     autoRefreshCookieName,
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isSecureCookie(r),
		SameSite: http.SameSiteStrictMode,
	})
}

func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isSecureCookie(r),
		SameSite: http.SameSiteStrictMode,
	})
}

// loginLimiter throttles repeated /login and password-change attempts per
// client — this app's login has no username (see handleLoginSubmit), so a
// stolen dictionary of common passwords is a straight brute-force against one
// secret. Mutex-protected map, held only for the few instructions needed to
// read/update one entry — never across an HTTP call or password hash.
//
// note: allow() RESERVES the attempt (sets nextAllowedAt) before the caller
// hashes anything; recordFailure extends it, recordSuccess/release clear it.
// why: checking first and recording the failure only after the slow PBKDF2
// verify let N parallel requests all pass the check. The map is bounded
// (maxEntries) and entries expire (memory) so spraying source addresses
// cannot grow it without limit. Zero-value tuning fields mean "use defaults".
type loginLimiter struct {
	mu         sync.Mutex
	failures   map[string]loginAttemptState
	maxEntries int           // 0 = defaultLimiterMaxEntries
	memory     time.Duration // 0 = defaultLimiterMemory
	now        func() time.Time
}

type loginAttemptState struct {
	count         int
	nextAllowedAt time.Time
}

const (
	// defaultLimiterMaxEntries bounds the limiter map (~100 B/entry => well under 1 MiB).
	defaultLimiterMaxEntries = 4096
	// defaultLimiterMemory is how long after its block ends an entry (and its failure count) is remembered.
	defaultLimiterMemory = 15 * time.Minute
	// maxConcurrentVerifies bounds simultaneous PBKDF2 verifications process-wide.
	maxConcurrentVerifies = 4
)

var globalLoginLimiter = &loginLimiter{failures: make(map[string]loginAttemptState)}

// verifyPassword is the password check used by login and password change.
//
// note: package-level seam, reassigned only by tests (restored in t.Cleanup).
// why: lets a test count how many expensive verifications actually ran.
var verifyPassword = auth.VerifyPassword

// verifySlots is a counting semaphore for concurrent password verifications.
//
// note: buffered channel, capacity maxConcurrentVerifies; a send acquires, a
// receive releases. Owned by the package, never closed.
// why: each PBKDF2 verify burns a CPU core for a while; unauthenticated
// requests must not be able to saturate the box even across many source IPs.
var verifySlots = make(chan struct{}, maxConcurrentVerifies)

// verifyBounded runs verifyPassword if a slot is free. ran is false (and
// nothing was hashed) when the server is already at its verification limit.
func verifyBounded(password, hash string) (match, ran bool) {
	select {
	case verifySlots <- struct{}{}:
		defer func() { <-verifySlots }()
		return verifyPassword(password, hash), true
	default:
		return false, false
	}
}

// limiterKey maps a client address to its bucket.
//
// note: IPv4 stays as is; IPv6 is masked to its /64; non-IP strings pass through.
// why: one IPv6 subscriber controls a whole /64, so per-address buckets would
// let them rotate addresses to dodge the backoff.
func limiterKey(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() != nil {
		return ip
	}
	return parsed.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

func (l *loginLimiter) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

func backoffFor(count int) time.Duration {
	return time.Duration(1<<uint(min(count, 5))) * time.Second // 2s..32s, capped
}

// makeRoom frees one slot when the map is full. Caller holds l.mu.
//
// note: drops expired entries first; if none, evicts the one that unblocks soonest.
// why: bounded memory without ever refusing a legitimate first login.
func (l *loginLimiter) makeRoom(now time.Time) {
	limit, memory := l.maxEntries, l.memory
	if limit == 0 {
		limit = defaultLimiterMaxEntries
	}
	if memory == 0 {
		memory = defaultLimiterMemory
	}
	if len(l.failures) < limit {
		return
	}
	oldestKey, oldest := "", time.Time{}
	for k, st := range l.failures {
		if now.After(st.nextAllowedAt.Add(memory)) {
			delete(l.failures, k)
			continue
		}
		if oldestKey == "" || st.nextAllowedAt.Before(oldest) {
			oldestKey, oldest = k, st.nextAllowedAt
		}
	}
	if len(l.failures) >= limit {
		delete(l.failures, oldestKey)
	}
}

// allow reports whether ip may attempt a login right now and, if so, reserves
// that attempt: until recordSuccess/recordFailure/release the key is blocked
// for the backoff a failure would earn. Backoff doubles per consecutive
// failure (2s, 4s, ...) up to a 32s cap — enough to make online brute-forcing
// impractical without an account lockout that is itself a DoS lever.
func (l *loginLimiter) allow(ip string) bool {
	key := limiterKey(ip)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock()
	st, ok := l.failures[key]
	if ok && !now.After(st.nextAllowedAt) {
		return false
	}
	if !ok {
		l.makeRoom(now)
	}
	st.nextAllowedAt = now.Add(backoffFor(st.count + 1))
	l.failures[key] = st
	return true
}

func (l *loginLimiter) recordFailure(ip string) {
	key := limiterKey(ip)
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.failures[key]
	if !ok {
		l.makeRoom(l.clock())
	}
	st.count++
	st.nextAllowedAt = l.clock().Add(backoffFor(st.count))
	l.failures[key] = st
}

// release undoes allow's reservation for an attempt that never reached a
// password comparison (server busy, read error), keeping the failure count.
func (l *loginLimiter) release(ip string) {
	key := limiterKey(ip)
	l.mu.Lock()
	defer l.mu.Unlock()
	if st, ok := l.failures[key]; ok {
		st.nextAllowedAt = time.Time{}
		l.failures[key] = st
	}
}

func (l *loginLimiter) recordSuccess(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.failures, limiterKey(ip))
}

// clientIP extracts the request's IP for rate-limiting purposes, stripping
// the port net/http leaves in RemoteAddr. Falls back to the raw
// RemoteAddr on a malformed value (e.g. a unix socket address) rather than
// erroring — worst case two different callers share one rate-limit bucket,
// which only makes throttling stricter, never bypasses it.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// WithSession gates every browser-facing route behind a logged-in session,
// replacing the old hardcoded HTTP Basic credential (BasicAuthUser/Pass)
// with a per-install password set through the first-run /setup wizard
// (see auth_handlers.go). db is queried on every request to check the
// current password-hash setting and validate the session cookie — no
// in-memory cache, since this app has no other path that mutates that
// setting concurrently with high enough frequency to make the extra query
// worth the staleness risk.
func WithSession(db *store.DB, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /healthz: no credentials available to Docker's HEALTHCHECK exec.
		// /api/config, /api/actions/*, /api/disks/*/selftest-progress: the
		// collector's own machine calls, already gated separately by
		// sharedauth.Require — the collector sends its shared token, not
		// a session cookie, so requiring both here would just lock the
		// collector out.
		// /favicon.svg: referenced by /login and /setup themselves, which
		// must render before any session exists.
		// pwaAssets (manifest, home-screen icons): phones fetch them without
		// the session cookie; a redirect to /login breaks "Add to Home
		// Screen". Exact-match lookup, static public files only.
		// /prefs/theme: the color-mode control is in every page's footer,
		// login and setup included; it only sets a preference cookie (and is
		// same-origin checked), so it needs no session.
		//
		// note: the selftest-progress exemption is anchored to the
		// /api/disks/ prefix, not just the suffix.
		// why: a bare HasSuffix("/selftest-progress") also exempted browser
		// pages such as GET /disks/selftest-progress, where {id} is
		// attacker-influenced path text, from the login requirement.
		if _, public := pwaAssets[r.URL.Path]; public ||
			r.URL.Path == "/healthz" ||
			r.URL.Path == "/api/config" ||
			// note: the agent listener's public certificate; agents have no session.
			r.URL.Path == "/agent/ca.crt" ||
			r.URL.Path == "/favicon.svg" ||
			r.URL.Path == "/prefs/theme" ||
			strings.HasPrefix(r.URL.Path, "/api/actions/") ||
			(strings.HasPrefix(r.URL.Path, "/api/disks/") && strings.HasSuffix(r.URL.Path, "/selftest-progress")) {
			next.ServeHTTP(w, r)
			return
		}

		hash, err := db.GetSetting(store.SettingAuthPasswordHash, "")
		if err != nil {
			db.Logger().Error("httpserver: session check read password hash", "err", err)
			lib.HTTPError(w, r, "internal error", http.StatusInternalServerError)
			return
		}

		// No password set yet: only /setup is reachable, everything else
		// (including /login) bounces there — there's nothing to log into
		// until setup completes.
		if hash == "" {
			if r.URL.Path == "/setup" {
				next.ServeHTTP(w, r)
				return
			}
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}

		// Password already set: /setup has nothing left to do (it would
		// just silently overwrite the existing password with no old-
		// password check) — send it to /login instead. Changing an
		// existing password is handleChangePassword's job (POST
		// /settings/password), which does require the current password.
		if r.URL.Path == "/setup" {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if r.URL.Path == "/login" {
			next.ServeHTTP(w, r)
			return
		}

		cookie, err := r.Cookie(sessionCookieName)
		if err != nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		valid, err := db.SessionValid(cookie.Value, time.Now().Unix())
		if err != nil {
			db.Logger().Error("httpserver: session validate", "err", err)
			lib.HTTPError(w, r, "internal error", http.StatusInternalServerError)
			return
		}
		if !valid {
			db.Logger().Info("security: session invalid or expired",
				"event", "security.session_invalid",
				"ip", clientIP(r),
				"method", r.Method,
				"path", lib.SanitizeLogValue(r.URL.Path),
			)
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next.ServeHTTP(w, r)
	})
}

const (
	cspHead = "default-src 'self'; script-src "
	cspTail = "; style-src 'self' 'unsafe-inline'; img-src 'self'; object-src 'none'; " +
		"base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
	// csp allows no script at all.
	csp = cspHead + "'none'" + cspTail
	// cspCopyScript is only for the add-system dialog, which loads /copy.js.
	// why: writing to the clipboard is impossible without script; inline
	// script and other origins stay blocked.
	cspCopyScript = cspHead + "'self'" + cspTail
)

// WithSecurityHeaders sets a CSP that matches this app's actual output —
// no JS anywhere in the templates, so script-src is fully locked down;
// style-src needs 'unsafe-inline' for the inline <style> block in
// base.html and the inline style= attributes in disk.html.
//
// note: also sets frame-ancestors 'none' + X-Frame-Options DENY (no framing,
// clickjacking) and Cache-Control: no-store; handleFavicon overrides the
// latter for the static icon. No report-uri/Report-To: nothing leaves the LAN.
// why: pages and backup downloads carry SMART inventory and database copies
// behind a login; browser/proxy caches must not keep them after logout.
func WithSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// WithRequestLogging wraps a handler with one structured log line per
// request (method, path, status, duration) — previously there was no HTTP
// request logging at all, so "who called what, when, and did it fail" was
// unanswerable from the logs.
func WithRequestLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK} // WriteHeader isn't called on an implicit 200
		next.ServeHTTP(rec, r)

		level := slog.LevelInfo
		if rec.status >= 500 {
			level = slog.LevelError
		} else if rec.status >= 400 {
			level = slog.LevelWarn
		} else if r.URL.Path == "/healthz" {
			level = slog.LevelDebug
		}
		logger.Log(r.Context(), level, "request",
			"method", r.Method, "path", lib.SanitizeLogValue(r.URL.Path),
			"status", rec.status, "duration_ms", time.Since(start).Milliseconds())
	})
}
