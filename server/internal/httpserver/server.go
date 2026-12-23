// Package httpserver implements the HTML UI + JSON API described in the
// roadmap. No JS: pages self-refresh via a meta tag (see templates/base.html).
package httpserver

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"raymontool/internal/fleet"
	"raymontool/internal/hostmetrics"
	"raymontool/internal/lib"
	"raymontool/internal/sharedauth"
	"raymontool/internal/store"
)

//go:embed templates/*.html
var embeddedTemplates embed.FS

// templateFS is the filesystem New parses page templates from.
//
// note: an fs.FS var defaulting to the embedded templates.
// why: embedded templates cannot fail to parse at runtime; a test substitutes
// an incomplete FS to prove New reports the parse failure instead of
// returning a Server with missing pages.
var templateFS fs.FS = embeddedTemplates

func formatCommaInt(n int64) string {
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	neg := ""
	if strings.HasPrefix(s, "-") {
		neg = "-"
		s = s[1:]
	}
	var b strings.Builder
	b.WriteString(neg)
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if len(s) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

// localDisksPath is the disk list of the server raymontool runs on.
const localDisksPath = "/systems/local"

var funcMap = template.FuncMap{
	"bytesToHuman":    bytesToHuman,
	"bytesToHumanU":   bytesToHumanUint64,
	"unixToTime":      func(ts int64) string { return time.Unix(ts, 0).UTC().Format("2006-01-02 15:04 UTC") },
	"unixToTimeShort": func(ts int64) string { return time.Unix(ts, 0).UTC().Format("2006-01-02 15:04") },
	"shortDiskID": func(s string) string {
		// note: the "s<id>-" of a remote disk is bookkeeping, not part of its name.
		s = fleet.BaseName(s)
		r := []rune(s)
		if len(r) <= 28 {
			return s
		}
		return string(r[:16]) + "…" + string(r[len(r)-9:])
	},
	// pathEscape makes a disk ID one URL path segment, see diskPath.
	"pathEscape": url.PathEscape,
	// systemHref is the disk list a disk belongs to.
	"systemHref": func(diskID string) string {
		if id := fleet.SystemID(diskID); id != 0 {
			return "/systems/" + strconv.FormatInt(id, 10)
		}
		return localDisksPath
	},
	"gtZero": func(p *int64) bool { return p != nil && *p > 0 },
	"formatInt": func(p *int64) string {
		if p == nil {
			return ""
		}
		return formatCommaInt(*p)
	},
	"formatIntVal": formatCommaInt,
	// note: "" for no reading and for the normal range.
	// why: history cells are only colored when the temperature needs attention.
	"tempClassFor": func(d *store.DiskSummary, celsius int64) string {
		if d == nil || celsius == 0 {
			return ""
		}
		if level := store.TempLevel(d.Protocol, celsius, d.Thresholds); level != "normal" {
			return "temp-" + level
		}
		return ""
	},
	"isCriticalAttr": func(name string) bool {
		switch name {
		case "Reallocated_Sector_Ct", "Current_Pending_Sector", "Offline_Uncorrectable", "Reported_Uncorrectable", "Media_and_Data_Integrity_Errors":
			return true
		}
		return false
	},
	"shortFormFactor": func(s string) string {
		if strings.HasSuffix(s, " inches") {
			return strings.TrimSuffix(s, " inches") + `"`
		}
		return s
	},
	"diskTab": func(d *store.DiskSummary, tab string, pending int) diskHeaderData {
		return diskHeaderData{Disk: d, Tab: tab, PendingCount: pending}
	},
	"unixToDate":   func(ts int64) string { return time.Unix(ts, 0).UTC().Format("2006-01-02") },
	"fmtTime":      func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") },
	"fmtTimeShort": func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04") },
	// derefFloat/derefInt: text/template auto-indirects a pointer when it's
	// printed directly ({{.}}) but NOT when passed as an argument to a
	// function like printf — {{printf "%.1f" .AvgValue}} on a *float64
	// prints "%!f(*float64=0xc0001234)", the pointer address, not the
	// value. Confirmed live on the weekly summary page. These dereference
	// explicitly before formatting.
	"derefFloat": func(p *float64) float64 {
		if p == nil {
			return 0
		}
		return *p
	},
	"derefUint64": func(p *uint64) uint64 {
		if p == nil {
			return 0
		}
		return *p
	},
	"add1":   func(i int) int { return i + 1 },
	"sub100": func(i int) int { return 100 - i }, // self-test RemainingPercent -> percent-complete for a progress bar fill
	// pctBucket rounds a 0-100 percent to the nearest 5 and picks the
	// matching static .pct-N CSS class (base.html has one per multiple of
	// 5) — bar-fill width used to be a raw {{.NormPercent}}% inside a
	// style="" attribute, which is invisible to html/template (a value, not
	// markup) but not to an IDE's embedded CSS language service: it parses
	// every style="" attribute as literal CSS and chokes on the literal
	// "{{" it finds there, regardless of what's inside. Moving the dynamic
	// part into class="" instead sidesteps that entirely (that attribute is
	// never CSS-parsed), and nearest-5 loses nothing visible on a 70px bar
	// (1% there is under a pixel).
	"pctBucket": func(i int) int {
		if i < 0 {
			i = 0
		}
		if i > 100 {
			i = 100
		}
		return (i + 2) / 5 * 5
	},
	"sparklineFor": func(d *store.DiskSummary, readings []store.ReadingRow, attrID int, title, unit string) Sparkline {
		chart := sparkline(attrSeries(readings, attrID), title, unit, 280, 56)
		if attrID == store.AttrTemperature {
			chart.markRed(d)
		}
		return chart
	},
	// attrOK/attrRaw split what used to be one "attr" func returning
	// template.HTML: the "missing" case's <span class="na"> markup now
	// lives as literal, static text directly in the .html templates
	// (html/template never escapes literal template source, only {{...}}
	// pipeline output), and attrRaw returns a plain int64 for the normal
	// case — auto-escaped by html/template like any other value, so
	// there's no template.HTML conversion left here for a raw-HTML
	// scanner to flag on a value it can't otherwise verify is safe.
	"attrOK": func(attrs map[int]int64, id int) bool {
		_, ok := attrs[id]
		return ok
	},
	"attrRaw": func(attrs map[int]int64, id int) int64 {
		return attrs[id]
	},
	"ledLabel":  ledLabel,
	"tempLabel": tempLabel,
}

// ledLabel turns a DiskSummary.LEDClass() value into the words a screen
// reader needs.
//
// note: unknown classes fall back to "healthy", matching LEDClass()'s own
// "else green" default.
// why: the drive-bay LED conveys disk status by color alone (WCAG 1.4.1);
// templates render this text in a visually hidden span next to the LED.
func ledLabel(class string) string {
	switch class {
	case "led-off":
		return "no data"
	case "led-red":
		return "critical"
	case "led-yellow":
		return "warning"
	default:
		return "healthy"
	}
}

// tempLabel turns a temp-* CSS class into a severity word, "" for normal.
//
// note: "" for temp-normal / unknown so templates can print nothing extra.
// why: yellow/red temperatures are shown in color (plus bold) only; the
// word makes the severity available without relying on color (WCAG 1.4.1).
func tempLabel(class string) string {
	switch class {
	case "temp-red":
		return "critical"
	case "temp-yellow":
		return "warning"
	default:
		return ""
	}
}

func bytesToHuman(b int64) string {
	const unit = 1000
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "kMGTPE"[exp])
}

// bytesToHumanUint64 mirrors bytesToHuman for the RSS/statfs stats, which
// come from syscalls as uint64 — kept unsigned (not cast to int64) so a
// disk/RSS size past 2^63 bytes can't wrap negative.
func bytesToHumanUint64(b uint64) string {
	const unit = 1000
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "kMGTPE"[exp])
}

// Server holds the dependencies every HTTP handler needs: the DB, the
// collector's output directory (for the post-refresh-now re-ingest), and
// the parsed page templates.
type Server struct {
	db      *store.DB
	dataDir string                        // collector output dir, needed only for the post-refresh-now re-ingest
	pages   map[string]*template.Template // page name -> {base.html + that page's content.html}, kept separate because every page's content block is named "content"
	setup   *setupGate                    // first-run setup gate (one-time code), see setup_gate.go
	// agent is the agent listener's identity; nil when there is no such listener (tests).
	// Set once before serving, read-only afterwards.
	agent *fleet.Identity
	// agents is the agent listener's handler; nil when there is no such listener.
	// Set once before serving.
	agents *fleet.Receiver
	// host reads this server's own load; nil shows dashes. Set once before serving.
	host *hostmetrics.Sampler
	// logged rate limits log lines a request flood would repeat.
	logged lib.LogGate
}

// DefaultWriteTimeout is the http.Server WriteTimeout for ordinary pages.
//
// note: exported so cmd/raymontool builds its server from the same value the
// tests scale down.
// why: a short write deadline bounds slow-client resource use; the few
// handlers that legitimately run longer extend it per request (see
// extendWriteDeadline) instead of raising it for every route.
const DefaultWriteTimeout = 15 * time.Second

// longWriteTimeout is the per-request write deadline for handlers that block
// on slow work (collector refresh, backup creation) or stream a large file.
//
// note: a var, assigned only by tests (restored in t.Cleanup).
// why: lets a test use a ~300ms server timeout and a short extension.
var longWriteTimeout = 30 * time.Minute

// extendWriteDeadline pushes this request's write deadline out to
// longWriteTimeout from now.
//
// note: http.ResponseController reaches the underlying connection through
// wrappers; ErrNotSupported (e.g. httptest.ResponseRecorder, no connection)
// is ignored because there is no deadline to extend there. Any other error
// is logged, not fatal: the handler still runs under the default deadline.
// why: handleRefreshNow, handleRunBackup and handleDownloadBackup outlive the
// 15s default and would otherwise lose their response or truncate a download.
func (s *Server) extendWriteDeadline(w http.ResponseWriter) {
	err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(longWriteTimeout))
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.db.Logger().Error("httpserver: extend write deadline", "err", err)
	}
}

// New parses every page template and returns a Server ready to build a
// Handler from. version is baked into every page's footer (see
// base.html) via the "appVersion" template func below — added here
// rather than to every handler's own template data map, since it's the
// one piece of data every single page needs regardless of what else it
// renders.
func New(db *store.DB, dataDir, version string) (*Server, error) {
	funcs := template.FuncMap{"appVersion": func() string { return version }}
	pages := map[string]*template.Template{}
	for _, page := range []string{"index", "disk", "weekly", "settings", "confirm", "logs", "history", "status", "actions", "backups", "setup", "login", "error", "systems"} {
		t, err := template.New("").Funcs(funcMap).Funcs(funcs).ParseFS(templateFS, "templates/base.html", "templates/"+page+".html")
		if err != nil {
			return nil, fmt.Errorf("httpserver: parse %s template: %w", page, err)
		}
		pages[page] = t
	}
	gate, err := newSetupGate(db)
	if err != nil {
		return nil, fmt.Errorf("httpserver: setup gate: %w", err)
	}
	srv := &Server{db: db, dataDir: dataDir, pages: pages, setup: gate}
	// note: registers the process-wide HTML error page; a later New (tests
	// build many servers) replaces it with an equivalent one.
	// why: lib.RespondError/Fail/PanicRecovery sit below httpserver and reach
	// the page only through this seam.
	lib.SetErrorRenderer(srv.renderErrorPage)
	return srv, nil
}

// Handler builds the full route mux — every registered path plus the
// body-size limit wrapper.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// note: the entry page is the systems list; this server's disks are one row of it.
	mux.Handle("GET /{$}", http.RedirectHandler("/systems", http.StatusSeeOther))
	mux.HandleFunc("GET /systems/local", s.handleIndex)
	mux.HandleFunc("GET /copy.js", handleCopyScript)
	mux.HandleFunc("GET /systems", s.handleSystems)
	mux.HandleFunc("GET /systems/new", s.handleNewSystem)
	mux.HandleFunc("POST /systems", requireSameOrigin(s.handleAddSystem))
	mux.HandleFunc("GET /systems/{id}", s.handleSystem)
	mux.HandleFunc("POST /systems/{id}/refresh", requireSameOrigin(s.handleRefreshSystem))
	mux.HandleFunc("POST /systems/{id}/delete", requireSameOrigin(s.handleRemoveSystem))
	mux.HandleFunc("GET /agent/ca.crt", s.handleAgentCert)
	mux.HandleFunc("GET /disks/{id}", s.handleDisk)
	mux.HandleFunc("GET /disks/{id}/weekly", s.handleWeekly)
	mux.HandleFunc("GET /disks/{id}/logs", s.handleDiskLogs)
	mux.HandleFunc("GET /disks/{id}/history", s.handleDiskHistory)
	mux.HandleFunc("GET /disks/{id}/history/clear/confirm", s.handleHistoryClearConfirm)
	mux.HandleFunc("POST /disks/{id}/history/clear", requireSameOrigin(s.handleClearDiskReadings))
	mux.HandleFunc("GET /disks/{id}/logs/clear/confirm", s.handleLogsClearConfirm)
	mux.HandleFunc("POST /disks/{id}/logs/clear", requireSameOrigin(s.handleClearDiskLogs))
	mux.HandleFunc("POST /refresh-now", requireSameOrigin(s.handleRefreshNow))
	mux.HandleFunc("POST /prefs/auto-refresh", requireSameOrigin(s.handleAutoRefreshPref))
	mux.HandleFunc("POST /prefs/theme", requireSameOrigin(s.handleThemePref))
	mux.HandleFunc("GET /api/disks", s.handleAPIDisks)
	mux.HandleFunc("GET /api/disks/{id}/history", s.handleAPIHistory)
	mux.HandleFunc("GET /api/config", sharedauth.Require(s.handleAPIConfig))
	mux.HandleFunc("GET /settings", s.handleSettings)
	mux.HandleFunc("POST /settings", requireSameOrigin(s.handleSettingsSave))
	mux.HandleFunc("POST /settings/test-webhook", requireSameOrigin(s.handleTestWebhook))
	mux.HandleFunc("POST /settings/password", requireSameOrigin(s.handleChangePassword))
	mux.HandleFunc("GET /setup", s.handleSetupPage)
	mux.HandleFunc("POST /setup", requireSameOrigin(s.handleSetupSave))
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("POST /login", requireSameOrigin(s.handleLoginSubmit))
	mux.HandleFunc("POST /logout", requireSameOrigin(s.handleLogout))
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /status", s.handleStatus)
	mux.HandleFunc("GET /backups", s.handleBackups)
	mux.HandleFunc("POST /backups/{kind}/run", requireSameOrigin(s.handleRunBackup))
	mux.HandleFunc("GET /backups/{kind}/{name}/download", s.handleDownloadBackup)
	mux.HandleFunc("GET /backups/{kind}/{name}/delete/confirm", s.handleDeleteBackupConfirm)
	mux.HandleFunc("POST /backups/{kind}/{name}/delete", requireSameOrigin(s.handleDeleteBackup))
	mux.HandleFunc("GET /favicon.svg", handleFavicon)
	for path := range pwaAssets {
		mux.HandleFunc("GET "+path, handlePWAAsset)
	}
	mux.HandleFunc("GET /disks/{id}/actions", s.handleDiskActions)
	mux.HandleFunc("GET /disks/{id}/actions/confirm", s.handleActionConfirm)
	mux.HandleFunc("POST /disks/{id}/actions", requireSameOrigin(s.handleEnqueueAction))
	mux.HandleFunc("POST /disks/{id}/daily-selftest", requireSameOrigin(s.handleSetDailySelfTest))
	mux.HandleFunc("GET /api/actions/{disk_id}", sharedauth.Require(s.handleAPIListActions))
	// No requireSameOrigin here: this is the collector's own curl POST, not
	// a browser form submit — curl sends no Origin/Referer header at all,
	// so the same-origin check that protects the two browser-facing
	// POST routes above would just reject every legitimate ack. Gated by
	// sharedauth instead, since requireSameOrigin can't apply here.
	mux.HandleFunc("POST /api/actions/{action_id}/done", sharedauth.Require(s.handleAPIActionDone))
	mux.HandleFunc("POST /api/disks/{id}/selftest-progress", sharedauth.Require(s.handleAPISelfTestProgress))
	return s.errorPages(limitRequestBody(mux))
}

// limitRequestBody caps every request body at 64KB — every POST this app
// accepts is a small HTML form (a handful of short fields), so there was
// no reason a client could send an unbounded body and have it read fully
// into memory before form parsing even started.
func limitRequestBody(next http.Handler) http.Handler {
	const maxBody = 64 * 1024
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// note: declared-length check, non-API routes only.
		// why: an oversize form would otherwise be silently truncated by
		// MaxBytesReader and fail later as a misleading validation error; a
		// 413 says what is wrong. /api/* keeps its legacy handling.
		if r.ContentLength > maxBody && !strings.HasPrefix(r.URL.Path, "/api/") {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		next.ServeHTTP(w, r)
	})
}

// faviconSVG was previously inlined as a data: URI in base.html's <link
// rel="icon">, which CSP's img-src 'self' silently blocked (a data: URI
// has no origin to match 'self') — every page load fired a CSP violation
// report. Serving it same-origin here fixes that without loosening img-src.
// Same disk-platter + read/write-head mark as the navbar logo (see
// base.html's inline <svg>) — kept as a separate static copy here since
// the browser tab can't run this app's page CSS (no LED pulse animation
// here, just the mark itself).
const faviconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32" rx="4" fill="#161616"/><circle cx="16" cy="16" r="13" fill="#1c1b1b" stroke="#8a6fd1" stroke-width="1.5"/><circle cx="16" cy="16" r="8.5" fill="none" stroke="#333030"/><circle cx="16" cy="16" r="2.2" fill="#b895ff"/><line x1="27" y1="7" x2="18.5" y2="14.5" stroke="#3ddc84" stroke-width="1.8" stroke-linecap="round"/><circle cx="27" cy="7" r="1.6" fill="#3ddc84"/></svg>`

func handleFavicon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write([]byte(faviconSVG))
}

// noRefreshPages are pages that never auto-reload.
//
// note: pages with text inputs, plus the confirmation page.
// why: a timed reload would silently discard what the user is typing
// (WCAG 2.2.1 / 3.2.x), and a confirm page must not change under the user
// while they decide.
var noRefreshPages = map[string]bool{
	"settings": true,
	"backups":  true,
	"login":    true,
	"setup":    true,
	"confirm":  true,
}

// barePages are the pre-login pages that render only the brand bar, no nav.
//
// note: login and setup are reachable without a session.
// why: Disks/Status/Backups/Settings/Logout links on them all just bounce
// back to /login, and a "logout" control on a page nobody is logged in to is
// confusing for every user (and noise for screen-reader and keyboard users).
var barePages = map[string]bool{
	"login": true,
	"setup": true,
}

// navSection maps a request path to the top-nav entry that should carry
// aria-current="page" ("" = none).
//
// note: any /disks/... page belongs to the "systems" entry, its only way in.
// why: screen-reader and low-vision users need the current location marked
// by something other than color (WCAG 2.4.8 / 1.4.1).
//
// note: if-chain, not a switch with expression cases.
// why: Go's coverage tool does not instrument case expressions, so their
// mutants would be reported as not covered.
func navSection(path string) string {
	if strings.HasPrefix(path, "/disks/") || strings.HasPrefix(path, "/systems") {
		return "systems"
	}
	if path == "/status" {
		return "status"
	}
	if strings.HasPrefix(path, "/backups") {
		return "backups"
	}
	if path == "/settings" {
		return "settings"
	}
	return ""
}

// render executes page with data, after filling data's embedded chrome.
//
// note: data is a pointer to a page view; pageData is satisfied by the
// embedded pageView's pointer-receiver base method, so no type assertion is
// involved and a non-view payload does not compile.
// why: a method (not a generic func) keeps s.render a Server method; the
// interface gives render access to the chrome fields of every view.
func (s *Server) render(w http.ResponseWriter, r *http.Request, page string, data pageData) {
	s.renderStatus(w, r, page, http.StatusOK, data)
}

// renderStatus is render with an explicit status, written only after the template succeeded.
func (s *Server) renderStatus(w http.ResponseWriter, r *http.Request, page string, status int, data pageData) {
	t, ok := s.pages[page]
	if !ok {
		err := fmt.Errorf("unknown page %q", page)
		s.db.Logger().Warn("httpserver: unknown page", "page", page)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	// Render into a buffer first, not directly into w: html/template can
	// fail partway through executing "base" (e.g. a nil map access deep in
	// a range), and by then it would already have written a 200 status and
	// half a page. Calling http.Error afterward on a direct write would
	// both log "superfluous response.WriteHeader" and append a plain-text
	// error onto already-broken HTML instead of a clean 500 page.
	data.base().fill(page, r)
	if !data.base().Bare && data.base().System.ServerRSSBytes == 0 && data.base().System.DBSizeBytes == 0 {
		data.base().System = s.systemStats(r.Context())
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "base", data); err != nil {
		s.db.Logger().Error("httpserver: render", "id", page, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if _, err := w.Write(minifyHTML(buf.Bytes())); err != nil {
		// Response already has a 200 status by this point (WriteHeader is
		// implicit on the first Write) — nothing left to do but note it
		// happened; this is normally just a client disconnecting mid-page.
		lib.ReportError(r.Context(), "httpserver: write response", err)
	}
}

// handleHealthz checks the DB is actually reachable, not just that the HTTP
// server is accepting connections — a wedged SQLite handle (locked file,
// disk full) should fail the healthcheck, not report healthy.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if err := s.db.PingContext(r.Context()); err != nil {
		s.db.Logger().Error("httpserver: healthz db ping", "err", err)
		lib.Fail(w, r, err, http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte("ok")); err != nil {
		lib.ReportError(r.Context(), "httpserver: write healthz response", err)
	}
}
