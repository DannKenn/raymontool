package httpserver

import (
	"cmp"
	"net/http"
	"strconv"
	"time"

	"raymontool/internal/store"
)

// pageView is the chrome data every page embeds: what base.html reads next to
// the page's own content.
//
// note: Title and the two handler-chosen refresh inputs (NoRefresh,
// RefreshDefault) are set by the handler; every other field is filled in by
// Server.render (see fill) once per request.
// why: this replaces the former map[string]any template data. A struct makes
// each page's field set compile-time checked and lets render enrich it
// through the pageData interface instead of a runtime type assertion.
type pageView struct {
	Title string

	NoRefresh      bool
	RefreshDefault int

	Bare            bool
	AutoRefresh     bool
	RefreshSeconds  int
	RefreshChoices  []refreshChoice
	RefreshSelected string
	RefreshFast     bool
	CurrentURL      string
	RefreshURL      string
	UpdatedAt       string
	Nav             string

	Theme         string
	ThemeScheme   string
	ThemeChoices  []themeChoice
	ThemeSelected string
	System        systemStats
}

// pageData is implemented by every page view through its embedded pageView.
//
// note: base returns the embedded chrome struct; the pointer receiver means
// only a pointer to a view satisfies it.
// why: a method set (not a type switch) is how render reaches the chrome
// fields of any view without knowing its concrete type, and a view that does
// not embed pageView fails to compile at the render call.
type pageData interface {
	base() *pageView
}

func (p *pageView) base() *pageView { return p }

// fill sets the per-request chrome values for page.
//
// note: reads NoRefresh and RefreshDefault as set by the handler, then
// writes every other field; the error page does not use it (see
// writeErrorPage) and keeps its refresh fields at their zero value.
// why: per-request values (refresh pause state, current nav entry, the URL to
// return to after toggling auto-refresh) that no handler should have to
// repeat are added here once.
func (p *pageView) fill(page string, r *http.Request) {
	p.NoRefresh = noRefreshPages[page] || p.NoRefresh
	choice := refreshChoiceOf(r)
	p.Bare = barePages[page]
	p.AutoRefresh = !p.NoRefresh && choice != "off"
	p.RefreshSeconds = refreshInterval(choice, p.RefreshDefault)
	p.RefreshChoices = refreshChoices
	p.RefreshSelected = cmp.Or(choice, strconv.Itoa(defaultRefreshSeconds))
	p.RefreshFast = p.RefreshDefault > 0 && choice == ""
	p.CurrentURL = r.URL.RequestURI()
	// note: "#main" is appended to a same-site path only.
	// why: a reload to the bare URL lands at the top (focus and scroll
	// lost); the fragment lands on <main>, past nav and the refresh bar.
	p.RefreshURL = safeLocalPath(r.URL.RequestURI()) + "#main"
	p.UpdatedAt = time.Now().UTC().Format("15:04:05 UTC")
	p.Nav = navSection(r.URL.Path)
	p.addTheme(r)
}

// indexView is the disk-list page.
type indexView struct {
	pageView
	Disks           []store.DiskSummary
	FailedCount     int
	StaleCount      int
	HasAnyDiskSpace bool
	Refreshed       bool
	RefreshFailed   string
}

// statusView is raymontool's own health page.
type statusView struct {
	pageView
	System systemStats
}

// diskView is one disk's detail page.
type diskHeaderData struct {
	Disk         *store.DiskSummary
	Tab          string
	PendingCount int
}

type diskView struct {
	pageView
	Disk         *store.DiskSummary
	Readings     []store.ReadingRow
	Attributes   []store.LatestAttribute
	PendingCount int
	KPIs         diskKPIs
	SCTTemp      *store.SCTTempSummary
}

// diskActionsView is a disk's actions page.
type diskActionsView struct {
	pageView
	Disk               *store.DiskSummary
	ActionHistory      []store.ActionHistoryRow
	ActionHistoryPage  pageInfo
	ActiveSelfTest     *store.ActiveSelfTest
	CollectorReachable bool
}

// diskLogsView is a disk's logs page.
type diskLogsView struct {
	pageView
	Disk          *store.DiskSummary
	Events        []store.TempEvent
	EventsPage    pageInfo
	SelfTests     []store.SelfTestRow
	SelfTestsPage pageInfo
	ErrorLog      []store.ErrorLogRow
	ErrorLogPage  pageInfo
}

// historyView is a disk's reading-history page.
type historyView struct {
	pageView
	Disk     *store.DiskSummary
	Readings []store.ReadingRow
	Page     pageInfo
}

// weeklyView is a disk's weekly-summary page.
type weeklyView struct {
	pageView
	Disk  *store.DiskSummary
	Weeks []store.WeeklyGroup
}

// confirmView is the shared no-JS confirmation page.
type confirmView struct {
	pageView
	Message      string
	FormAction   string
	Action       string
	ConfirmLabel string
	CancelURL    string
}

// backupsView is the backups page.
type backupsView struct {
	pageView
	Kinds    []backupKindView
	Ran      string
	RunError string
}

// settingsView is the settings page.
type settingsView struct {
	pageView
	Device                string
	Nocheck               string
	DeviceOptions         []string
	NocheckOptions        []string
	Thresholds            store.TempThresholds
	BackupRetention       backupRetention
	JSONRetentionDays     int64
	LogRetentionDays      int64
	ReadingsRetentionDays int64
	AlertWebhookURL       string
	Saved                 bool
	WebhookTested         bool
	WebhookError          string
	PwError               string
	PwSaved               bool
}

// loginView is the login page.
type loginView struct {
	pageView
	Error string
}

// setupView is the first-run password page.
type setupView struct {
	pageView
	Error string
}

// errorView is the HTML error page.
type errorView struct {
	pageView
	Heading     string
	Explanation string
	Detail      string
	ShowLogin   bool
}
