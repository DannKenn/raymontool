package httpserver

import "net/http"

// themeCookieName holds the visitor's color mode: "system", "dark" or "light".
//
// note: a plain preference cookie, like autoRefreshCookieName; it holds no
// secret, so it is HttpOnly anyway (nothing reads it client-side: there is
// no JS), SameSite=Strict, Path=/, one year, Secure only per isSecureCookie.
// why: the app ships no JavaScript (CSP script-src 'none'), so the color
// mode can only be a server-side choice: render() writes data-theme on
// <html> and the matching color-scheme meta, which also means the page is
// painted in the right mode from the first byte (no flash on reload).
//
// Semantics match the native analogues: "system" = do not override, follow
// the OS (iOS UIUserInterfaceStyle.unspecified, Android FOLLOW_SYSTEM, WinUI
// ElementTheme.Default); an OS change takes effect on the next load, with no
// server state. "light"/"dark" override the OS in both directions.
const themeCookieName = "rmt_theme"

// themeSystem is the default: follow the OS via prefers-color-scheme.
const themeSystem = "system"

// themeChoice is one option of the color-mode <select>.
type themeChoice struct {
	Value, Label string
}

// themeChoices is the whitelist of stored values, in listing order.
//
// note: "system" first because it is the default.
// why: a whitelist keeps a tampered cookie or form field from reaching the
// markup (data-theme, meta content) as arbitrary text.
var themeChoices = []themeChoice{{themeSystem, "System"}, {"dark", "Dark"}, {"light", "Light"}}

// themeValid reports whether v is a whitelisted color mode.
func themeValid(v string) bool {
	for _, c := range themeChoices {
		if c.Value == v {
			return true
		}
	}
	return false
}

// themeOf returns the visitor's color mode, "system" if none or invalid.
//
// note: unknown, wrong-case and oversized values read as "system".
// why: failing open to following the OS is harmless; the cookie is not a
// security control and must never turn a page into a 500.
func themeOf(r *http.Request) string {
	c, err := r.Cookie(themeCookieName)
	if err != nil || !themeValid(c.Value) {
		return themeSystem
	}
	return c.Value
}

// addTheme sets the per-request color-mode values base.html needs.
//
// note: Theme is "" for System (no data-theme attribute), else "dark" or
// "light"; ThemeScheme is the <meta name="color-scheme"> content.
// why: a meta tag cannot be conditional on a cookie in CSS, so it is
// rendered per choice; "light dark" for System lets the browser pick per OS.
func (p *pageView) addTheme(r *http.Request) {
	choice := themeOf(r)
	p.Theme = ""
	p.ThemeScheme = "light dark"
	p.ThemeColors = systemThemeColors
	if choice != themeSystem {
		p.Theme = choice
		p.ThemeScheme = choice
		p.ThemeColors = darkThemeColors
		if choice == "light" {
			p.ThemeColors = lightThemeColors
		}
	}
	p.ThemeChoices = themeChoices
	p.ThemeSelected = choice
}

// handleThemePref stores the chosen color mode and redirects back.
//
// note: POST + requireSameOrigin (see Handler), 303 afterwards; an unknown
// value is a 400 and sets nothing; next goes through safeLocalPath.
// why: it sets a cookie, so it must not be a GET a third-party page can
// trigger; 303 makes a reload re-GET the page instead of re-posting.
func (s *Server) handleThemePref(w http.ResponseWriter, r *http.Request) {
	v := r.FormValue("theme")
	if !themeValid(v) {
		// note: the rejected value is not echoed.
		// why: no reflected input in an error body.
		http.Error(w, "unknown theme", http.StatusBadRequest)
		return
	}
	setThemeCookie(w, r, v)
	http.Redirect(w, r, safeLocalPath(r.FormValue("next")), http.StatusSeeOther)
}
