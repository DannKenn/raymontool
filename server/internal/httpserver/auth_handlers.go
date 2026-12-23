package httpserver

import (
	"net/http"
	"time"

	"raymontool/internal/auth"
	"raymontool/internal/lib"
	"raymontool/internal/store"
)

// minPasswordLen is enforced on both /setup and the settings-page password
// change — a short password matters more here than on most login forms
// since this app has no username to also guess (see loginLimiter's doc
// comment in middleware.go).
const minPasswordLen = 10

// handleSetupPage renders the first-run password wizard. WithSession
// already guarantees this is only reachable while no password is set, so
// there's no "already set up" branch to handle here.
func (s *Server) handleSetupPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "setup", &setupView{
		pageView: pageView{Title: "setup"},
		Error:    r.URL.Query().Get("error"),
	})
}

// handleSetupSave validates and stores the initial password, then logs the
// browser straight in — a fresh install with no password shouldn't need a
// second round trip through /login right after setup.
//
// note: order is gate (one-time code) -> field validation -> hash -> atomic
// insert-if-absent -> session. Exactly one concurrent request wins the insert;
// every other gets 409 and no session.
// why: the code check comes first so an unauthenticated caller cannot make the
// server run PBKDF2; the conditional insert (not a read-then-write) is what
// makes "two setups both succeed" impossible.
func (s *Server) handleSetupSave(w http.ResponseWriter, r *http.Request) {
	if !s.setup.isArmed() {
		http.Error(w, "setup is closed (a password already exists, or restart the server to get a new setup code)", http.StatusConflict)
		return
	}
	if !s.setup.check(r.FormValue("setup_code")) {
		s.db.Logger().Warn("security: setup rejected",
			"event", "security.setup_rejected",
			"ip", clientIP(r),
			"reason", "invalid_setup_code",
			"channel", "security",
		)
		http.Redirect(w, r, "/setup?error=code", http.StatusSeeOther)
		return
	}
	password := r.FormValue("password")
	confirm := r.FormValue("confirm")
	if len(password) < minPasswordLen {
		http.Redirect(w, r, "/setup?error=too_short", http.StatusSeeOther)
		return
	}
	if password != confirm {
		http.Redirect(w, r, "/setup?error=mismatch", http.StatusSeeOther)
		return
	}

	hash, err := hashPassword(password)
	if err != nil {
		s.db.Logger().Error("httpserver: setup hash password", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	won, err := s.db.InitPasswordHash(hash)
	if err != nil {
		s.db.Logger().Error("httpserver: setup save password hash", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	if !won {
		http.Error(w, "setup already completed", http.StatusConflict)
		return
	}
	s.setup.disarm()

	if !s.startSession(w, r) {
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleLoginPage renders the password form. WithSession already
// guarantees a password exists whenever this is reachable.
func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "login", &loginView{
		pageView: pageView{Title: "login"},
		Error:    r.URL.Query().Get("error"),
	})
}

// handleLoginSubmit checks the submitted password against the stored
// hash. No username field exists (see the setup wizard) — this is a
// single shared password for the whole install, matching this app's
// existing "one deployment, no per-user accounts" model.
func (s *Server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if !globalLoginLimiter.allow(ip) {
		s.db.Logger().Warn("security: login rate limited",
			"event", "security.rate_limited",
			"ip", ip,
			"path", lib.SanitizeLogValue(r.URL.Path),
		)
		http.Redirect(w, r, "/login?error=rate_limited", http.StatusSeeOther)
		return
	}

	hash, err := s.db.GetSetting(store.SettingAuthPasswordHash, "")
	if err != nil {
		globalLoginLimiter.release(ip)
		s.db.Logger().Error("httpserver: login read password hash", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}

	// note: allow() above already reserved this attempt for ip.
	// why: see loginLimiter — N parallel requests must not all reach the hash.
	match, ran := verifyBounded(r.FormValue("password"), hash)
	if !ran {
		globalLoginLimiter.release(ip)
		s.logVerifyBusy(r, ip)
		http.Redirect(w, r, "/login?error=busy", http.StatusSeeOther)
		return
	}
	if !match {
		globalLoginLimiter.recordFailure(ip)
		s.logMalformedHash(hash)
		s.db.Logger().Warn("security: login failed",
			"event", "security.login_failed",
			"ip", ip,
			"path", lib.SanitizeLogValue(r.URL.Path),
			"reason", "invalid_password",
		)
		http.Redirect(w, r, "/login?error=invalid", http.StatusSeeOther)
		return
	}
	globalLoginLimiter.recordSuccess(ip)
	s.db.Logger().Info("security: login successful",
		"event", "security.login_success",
		"ip", ip,
		"path", lib.SanitizeLogValue(r.URL.Path),
	)

	if !s.startSession(w, r) {
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// logVerifyBusy reports a password check refused for lack of a free slot.
//
// note: at most one line a minute.
// why: the slots are only all taken under a flood, where every rejected
// request would add a line.
func (s *Server) logVerifyBusy(r *http.Request, ip string) {
	if !s.logged.Every("verify-busy", time.Minute) {
		return
	}
	s.db.Logger().Warn("security: password check busy",
		"event", "security.verify_busy",
		"ip", ip,
		"path", lib.SanitizeLogValue(r.URL.Path),
		"channel", "security",
	)
}

// logMalformedHash tells the operator, after a mismatch, that no password can
// match the stored value. Neither it nor the password is logged.
func (s *Server) logMalformedHash(hash string) {
	if !auth.ValidHash(hash) {
		s.db.Logger().Error("stored password hash is malformed",
			"event", "security.password_hash_malformed",
			"channel", "security",
		)
	}
}

// hashPassword and newSessionToken are the credential primitives used by the
// auth handlers.
//
// note: package-level seams, reassigned only by tests (restored in t.Cleanup).
// why: both fail only if crypto/rand fails, which cannot be provoked for real;
// the seam lets tests prove the handlers answer 500 and persist nothing.
var (
	hashPassword    = auth.HashPassword
	newSessionToken = auth.NewSessionToken
)

// startSession creates a DB-backed session row and sets its cookie on w.
// Shared by setup (auto-login after first password is set) and login.
// Returns false (and has already written an error response) on failure.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request) bool {
	token, err := newSessionToken()
	if err != nil {
		s.db.Logger().Error("httpserver: generate session token", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return false
	}
	now := time.Now()
	expiresAt := now.Add(sessionDuration)
	if err := s.db.CreateSession(token, now.Unix(), expiresAt.Unix()); err != nil {
		s.db.Logger().Error("httpserver: create session", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return false
	}
	setSessionCookie(w, r, token, expiresAt)
	return true
}

// handleLogout deletes the current session row (if any) and clears the
// cookie — best-effort on the DB delete: an already-expired/missing
// session token isn't an error condition worth failing the request over,
// the end state (logged out) is the same either way.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		if err := s.db.DeleteSession(cookie.Value); err != nil {
			s.db.Logger().Warn("httpserver: logout delete session", "err", err)
		}
	}
	clearSessionCookie(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// handleChangePassword updates the login password from the settings page —
// requires the current password (unlike /setup, which only runs once
// while no password exists yet) so a session left logged in on a shared
// machine can't be used to silently take over the account with a new
// password the real owner never chose.
func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	current := r.FormValue("current_password")
	newPassword := r.FormValue("new_password")
	confirm := r.FormValue("confirm_password")

	// note: same limiter and verify bound as /login. why: a session cookie
	// stolen from a shared machine must not become an unthrottled oracle for
	// the current password.
	ip := clientIP(r)
	if !globalLoginLimiter.allow(ip) {
		s.db.Logger().Warn("security: password change rate limited",
			"event", "security.rate_limited",
			"ip", ip,
			"path", lib.SanitizeLogValue(r.URL.Path),
			"channel", "security",
		)
		http.Redirect(w, r, "/settings?pwerror=rate_limited", http.StatusSeeOther)
		return
	}
	hash, err := s.db.GetSetting(store.SettingAuthPasswordHash, "")
	if err != nil {
		globalLoginLimiter.release(ip)
		s.db.Logger().Error("httpserver: change password read hash", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	match, ran := verifyBounded(current, hash)
	if !ran {
		globalLoginLimiter.release(ip)
		s.logVerifyBusy(r, ip)
		http.Redirect(w, r, "/settings?pwerror=busy", http.StatusSeeOther)
		return
	}
	if !match {
		globalLoginLimiter.recordFailure(ip)
		s.logMalformedHash(hash)
		s.db.Logger().Warn("security: password change rejected",
			"event", "security.password_change_failed",
			"ip", clientIP(r),
			"path", lib.SanitizeLogValue(r.URL.Path),
			"reason", "invalid_current_password",
			"channel", "security",
		)
		http.Redirect(w, r, "/settings?pwerror=current", http.StatusSeeOther)
		return
	}
	globalLoginLimiter.recordSuccess(ip)
	if len(newPassword) < minPasswordLen {
		http.Redirect(w, r, "/settings?pwerror=too_short", http.StatusSeeOther)
		return
	}
	if newPassword != confirm {
		http.Redirect(w, r, "/settings?pwerror=mismatch", http.StatusSeeOther)
		return
	}

	newHash, err := hashPassword(newPassword)
	if err != nil {
		s.db.Logger().Error("httpserver: hash new password", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	token, err := newSessionToken()
	if err != nil {
		s.db.Logger().Error("httpserver: generate rotated session token", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	// note: every session is revoked and the caller gets a fresh token.
	// why: a password change is the owner's "kick everyone out" button; old
	// sessions (and a leaked old cookie value) must not survive it.
	now := time.Now()
	expiresAt := now.Add(sessionDuration)
	if err := s.db.RotateCredentials(newHash, token, now.Unix(), expiresAt.Unix()); err != nil {
		s.db.Logger().Error("httpserver: save new password hash", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	setSessionCookie(w, r, token, expiresAt)
	s.db.Logger().Info("security: password changed successfully",
		"event", "security.password_changed",
		"ip", clientIP(r),
		"path", lib.SanitizeLogValue(r.URL.Path),
	)
	http.Redirect(w, r, "/settings?pwsaved=1", http.StatusSeeOther)
}
