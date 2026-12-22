package httpserver

import (
	"net/http"
	"strconv"
	"strings"
	"unicode"
)

// autoRefreshCookieName holds the visitor's auto-refresh choice. Absent =
// the page's default interval; "off" = paused; otherwise one of
// refreshChoices' seconds ("30", "60", "300").
//
// note: a plain preference cookie, not part of the session.
// why: WCAG 2.2.1 (Timing Adjustable) requires a way to turn off, adjust or
// extend a time-based page reload. This app's CSP is script-src 'none', so
// the control can only be a server-side one: the cookie is read by render(),
// which then omits or retimes the <meta http-equiv="refresh"> tag.
const autoRefreshCookieName = "rmt_autorefresh"

// defaultRefreshSeconds is the interval pages reload at when the visitor
// has made no choice and the page asks for no faster one.
const defaultRefreshSeconds = 60

// refreshChoices is the whitelist of values the preference form may store,
// in the order the <select> lists them.
//
// note: "off" is the pause value; the rest are seconds. Values are strings
// because they travel as cookie/form text and are compared, never parsed.
// why: a whitelist keeps a tampered cookie or form field from setting an
// arbitrary (e.g. 0 or 1 second) reload interval.
var refreshChoices = []refreshChoice{
	{Value: "off", Label: "off (paused)"},
	{Value: "30", Label: "every 30 seconds"},
	{Value: "60", Label: "every minute"},
	{Value: "300", Label: "every 5 minutes"},
}

// refreshChoice is one option of the auto-refresh <select>.
type refreshChoice struct {
	Value string
	Label string
}

// refreshChoiceValid reports whether v is a whitelisted stored value.
func refreshChoiceValid(v string) bool {
	for _, c := range refreshChoices {
		if c.Value == v {
			return true
		}
	}
	return false
}

// refreshChoiceOf returns the visitor's stored choice, or "" for none.
//
// note: a tampered or unknown cookie value reads as "" (default).
// why: failing open to the default keeps the dashboard live; the cookie is
// not a security control, so there is nothing to protect by failing closed.
func refreshChoiceOf(r *http.Request) string {
	c, err := r.Cookie(autoRefreshCookieName)
	if err != nil || !refreshChoiceValid(c.Value) {
		return ""
	}
	return c.Value
}

// autoRefreshPaused reports whether this visitor paused auto-refresh.
func autoRefreshPaused(r *http.Request) bool {
	return refreshChoiceOf(r) == "off"
}

// refreshInterval resolves the seconds a page reloads at: the visitor's
// explicit choice if any, else the page's own default, else 60.
//
// note: only called for a non-paused visitor.
// why: an explicit choice must beat a page's faster default (the 10 s
// self-test poll), otherwise the preference could not extend that timer.
func refreshInterval(choice string, pageDefault int) int {
	if n, err := strconv.Atoi(choice); err == nil {
		return n
	}
	if pageDefault > 0 {
		return pageDefault
	}
	return defaultRefreshSeconds
}

// safeLocalPath returns next if it is a same-site absolute path, else "/".
//
// note: rejects "//host" and "/\host" forms, which browsers treat as
// protocol-relative URLs, plus anything not starting with a single "/" and
// anything containing a control character (CR/LF, but also TAB and NUL).
// why: next comes from a form field; without this check POST
// /prefs/auto-refresh would be an open redirect. Browsers strip TAB/LF/CR
// from a URL before parsing it, so "/<TAB>/host" in a Location header is
// read as "//host" — a "//" prefix check alone is bypassable with one TAB.
func safeLocalPath(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return "/"
	}
	if strings.ContainsFunc(next, unicode.IsControl) {
		return "/"
	}
	return next
}

// handleAutoRefreshPref stores the chosen refresh interval (or pause) and sends the
// visitor back to the page they were on.
//
// note: POST + requireSameOrigin (see Handler), 303 redirect afterwards.
// why: it changes state (sets a cookie), so it must not be a GET link a
// third-party page could trigger; 303 makes the browser re-GET the page
// instead of repeating the POST on reload.
func (s *Server) handleAutoRefreshPref(w http.ResponseWriter, r *http.Request) {
	if v := r.FormValue("refresh"); refreshChoiceValid(v) {
		setAutoRefreshCookie(w, r, v)
	} else {
		// "on" (or anything unrecognized) clears the cookie: back to default.
		clearAutoRefreshCookie(w, r)
	}
	http.Redirect(w, r, safeLocalPath(r.FormValue("next")), http.StatusSeeOther)
}
