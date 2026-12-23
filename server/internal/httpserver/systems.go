// Systems: every machine on one page, and the disks of one of them. Remote
// machines report through raymontool-agent (see internal/fleet).
package httpserver

import (
	_ "embed" // note: enables //go:embed on copyScript.
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"raymontool/internal/fleet"
	"raymontool/internal/hostmetrics"
	"raymontool/internal/lib"
	"raymontool/internal/store"
)

const (
	maxSystemName         = 64
	systemsRefreshSeconds = 15
)

// SetAgentIdentity tells the UI the agent listener's certificate and port, for
// the download route and the commands shown when a system is added.
//
// note: called once by runServer before the first request is served.
func (s *Server) SetAgentIdentity(identity *fleet.Identity) { s.agent = identity }

// SetHostMetrics gives the "this server" row its source of CPU, memory, disk,
// load, network, temperature and uptime; without it those cells show dashes.
//
// note: called once before the first request is served; the sampler is safe
// for concurrent use.
func (s *Server) SetHostMetrics(sampler *hostmetrics.Sampler) { s.host = sampler }

// handleAgentCert serves the public certificate agents check against their pin.
func (s *Server) handleAgentCert(w http.ResponseWriter, r *http.Request) {
	if s.agent == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	if _, err := w.Write(s.agent.CertPEM); err != nil {
		lib.ReportError(r.Context(), "httpserver: write agent certificate", err)
	}
}

// unreadMetrics marks the figures of a row that could not be read; only this
// server's row uses it, an agent's report is always complete.
type unreadMetrics struct{ CPU, Mem, Root, Load, Net bool }

// systemRow is one line of the systems page. Metrics is nil when nothing is
// known about the machine.
type systemRow struct {
	ID      int64 // 0 is this server
	Name    string
	Href    string
	Status  string // "online", "offline" or "pending"
	Metrics *fleet.Metrics
	Unread  unreadMetrics
	MemPct  float64
	RootPct float64
	Temp    string
	Uptime  string
	Disks   int
	Failed  int
	Stale   int
}

func percent(used, total uint64) float64 {
	if total == 0 {
		return 0
	}
	return float64(used) / float64(total) * 100
}

func uptimeText(seconds uint64) string {
	switch {
	case seconds >= 86400:
		return strconv.FormatUint(seconds/86400, 10) + " days"
	case seconds >= 3600:
		return strconv.FormatUint(seconds/3600, 10) + " hours"
	}
	return strconv.FormatUint(seconds/60, 10) + " min"
}

// fillLocal puts what this server can read about its own machine into its row.
//
// note: a figure that is nil is marked in row.Unread and left zero.
// why: the template shows a dash for it instead of the zero.
func (row *systemRow) fillLocal(r hostmetrics.Reading) {
	var m fleet.Metrics
	row.Metrics = &m
	if r.CPUPercent != nil {
		m.CPUPercent = *r.CPUPercent
	} else {
		row.Unread.CPU = true
	}
	if r.Memory != nil {
		m.MemUsed, m.MemTotal = r.Memory.Used, r.Memory.Total
		row.MemPct = percent(m.MemUsed, m.MemTotal)
	} else {
		row.Unread.Mem = true
	}
	if r.Disk != nil {
		m.RootUsed, m.RootTotal = r.Disk.Used, r.Disk.Total
		row.RootPct = percent(m.RootUsed, m.RootTotal)
	} else {
		row.Unread.Root = true
	}
	if r.Load != nil {
		m.Load = *r.Load
	} else {
		row.Unread.Load = true
	}
	if r.NetBytesPerSec != nil {
		m.NetBytesPerSec = *r.NetBytesPerSec
	} else {
		row.Unread.Net = true
	}
	if r.TempCelsius != nil {
		row.Temp = celsius(*r.TempCelsius)
	}
	if r.UptimeSeconds != nil {
		row.Uptime = uptimeText(*r.UptimeSeconds)
	}
}

func celsius(c float64) string { return strconv.FormatFloat(c, 'f', 1, 64) + "°C" }

// newSystemRow joins a system with the disks stored under its prefix.
func (s *Server) newSystemRow(sys store.System, disks []store.DiskSummary, now int64) systemRow {
	row := systemRow{ID: sys.ID, Name: sys.Name, Href: "/systems/" + strconv.FormatInt(sys.ID, 10), Status: "pending"}
	if sys.ID == 0 {
		row.Href, row.Status = localDisksPath, "online"
	}
	var hottest *int64
	for i := range disks {
		if fleet.SystemID(disks[i].DiskID) != sys.ID {
			continue
		}
		row.Disks++
		if disks[i].SmartFailed() {
			row.Failed++
		}
		if disks[i].IsStale() {
			row.Stale++
		}
		if t := disks[i].LatestTempCelsius; t != nil && (hottest == nil || *t > *hottest) {
			hottest = t
		}
	}
	if hottest != nil {
		row.Temp = strconv.FormatInt(*hottest, 10) + "°C"
	}
	if sys.ID == 0 && s.host != nil {
		row.fillLocal(s.host.Read())
	}
	if sys.Report == "" {
		return row
	}
	var m fleet.Metrics
	if err := json.Unmarshal([]byte(sys.Report), &m); err != nil {
		s.db.Logger().Warn("httpserver: stored system report", "system", sys.ID, "err", err)
		return row
	}
	row.Metrics = &m
	row.Status = "online"
	if !fleet.Online(sys.LastSeen, now) {
		row.Status = "offline"
	}
	row.MemPct = percent(m.MemUsed, m.MemTotal)
	row.RootPct = percent(m.RootUsed, m.RootTotal)
	row.Uptime = uptimeText(m.UptimeSeconds)
	if m.TempCelsius != nil {
		row.Temp = celsius(*m.TempCelsius)
	}
	return row
}

// systemRows returns this server followed by every remote system.
func (s *Server) systemRows() ([]systemRow, error) {
	systems, err := s.db.ListSystems()
	if err != nil {
		return nil, fmt.Errorf("list systems: %w", err)
	}
	disks, err := s.db.ListDisks()
	if err != nil {
		return nil, fmt.Errorf("list disks: %w", err)
	}
	now := time.Now().Unix()
	rows := []systemRow{s.newSystemRow(store.System{Name: "this server"}, disks, now)}
	for _, sys := range systems {
		rows = append(rows, s.newSystemRow(sys, disks, now))
	}
	return rows, nil
}

func (s *Server) handleSystems(w http.ResponseWriter, r *http.Request) {
	s.renderSystems(w, r, nil)
}

// handleNewSystem is the systems page with the "add system" dialog open. The
// token is made here so it can be copied before the system is added; only
// adding it gives it any meaning.
func (s *Server) handleNewSystem(w http.ResponseWriter, r *http.Request) {
	if !shellSafeHost(r.Host) {
		http.Error(w, "invalid host", http.StatusBadRequest)
		return
	}
	token, _ := fleet.NewToken()
	serverURL, pin := s.agentCommands(r)
	s.renderSystems(w, r, &addSystemDialog{Token: token, ServerURL: serverURL, Port: fleet.AgentPort, Pin: pin})
}

func (s *Server) renderSystems(w http.ResponseWriter, r *http.Request, add *addSystemDialog) {
	rows, err := s.systemRows()
	if err != nil {
		s.db.Logger().Error("httpserver: systems", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	rows = slices.DeleteFunc(rows, func(row systemRow) bool {
		return !strings.Contains(strings.ToLower(row.Name), strings.ToLower(query))
	})
	if add != nil {
		w.Header().Set("Content-Security-Policy", cspCopyScript)
	}
	s.render(w, r, "systems", &systemsView{
		// note: no reload while the dialog is open.
		// why: it would replace the token the user may already have copied.
		pageView: pageView{Title: "systems", RefreshDefault: systemsRefreshSeconds, NoRefresh: add != nil},
		Rows:     rows,
		Query:    query,
		Add:      add,
	})
}

// lookupSystem finds the {id} system; it writes the error response itself.
func (s *Server) lookupSystem(w http.ResponseWriter, r *http.Request) (systemRow, []store.DiskSummary, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return systemRow{}, nil, false
	}
	systems, err := s.db.ListSystems()
	var disks []store.DiskSummary
	if err == nil {
		disks, err = s.db.ListDisks()
	}
	if err != nil {
		s.db.Logger().Error("httpserver: system", "system", id, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return systemRow{}, nil, false
	}
	i := slices.IndexFunc(systems, func(sys store.System) bool { return sys.ID == id })
	if i < 0 {
		http.NotFound(w, r)
		return systemRow{}, nil, false
	}
	row := s.newSystemRow(systems[i], disks, time.Now().Unix())
	disks = slices.DeleteFunc(disks, func(d store.DiskSummary) bool { return fleet.SystemID(d.DiskID) != id })
	return row, disks, true
}

// handleSystem is the disk list of one remote system.
func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	row, disks, ok := s.lookupSystem(w, r)
	if !ok {
		return
	}
	view := &indexView{
		pageView:    pageView{Title: row.Name, RefreshDefault: systemsRefreshSeconds},
		Disks:       disks,
		FailedCount: row.Failed,
		StaleCount:  row.Stale,
		Remote:      &row,
		CanRefresh:  s.agents != nil && row.Status == "online",
		Refreshed:   r.URL.Query().Get("refreshed") == "1",
	}
	// note: free space as the agent last measured it, by the disk's own name.
	// An agent that measured nothing gets no column, not "no filesystem".
	if row.Metrics != nil && len(row.Metrics.DiskSpace) > 0 {
		view.HasAnyDiskSpace = true
		for i := range disks {
			if space, ok := row.Metrics.DiskSpace[fleet.BaseName(disks[i].DiskID)]; ok {
				disks[i].FreeBytes, disks[i].TotalBytes = &space.FreeBytes, &space.TotalBytes
			} else {
				disks[i].NoFilesystem = true
			}
		}
	}
	s.render(w, r, "index", view)
}

// SetAgentReceiver gives the UI the agent listener's handler, for "refresh now"
// on a remote system.
//
// note: called once before the first request is served.
func (s *Server) SetAgentReceiver(agents *fleet.Receiver) { s.agents = agents }

// handleRefreshSystem asks a remote system's agent for an immediate reading of
// its disks. The agent only dials out, so the request waits for its next report.
func (s *Server) handleRefreshSystem(w http.ResponseWriter, r *http.Request) {
	row, _, ok := s.lookupSystem(w, r)
	if !ok {
		return
	}
	if s.agents == nil {
		http.NotFound(w, r)
		return
	}
	s.agents.RequestRefresh(row.ID)
	http.Redirect(w, r, row.Href+"?refreshed=1", http.StatusSeeOther)
}

// agentCommands builds what the "system added" page shows.
func (s *Server) agentCommands(r *http.Request) (serverURL, pin string) {
	serverURL = "http://" + r.Host
	if isSecureCookie(r) {
		serverURL = "https://" + r.Host
	}
	if s.agent != nil {
		pin = s.agent.Pin
	}
	return serverURL, pin
}

// shellSafeHost reports whether host is a plain host[:port].
//
// why: it comes from the request's Host header and is shown inside a shell
// command and a YAML file.
func shellSafeHost(host string) bool {
	name := host
	if h, port, err := net.SplitHostPort(host); err == nil {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return false
		}
		name = h
	}
	if ip := net.ParseIP(strings.Trim(name, "[]")); ip != nil {
		return true
	}
	u, err := url.Parse("http://" + name)
	return err == nil && u.Host == name && !strings.ContainsFunc(name, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '.' && r != '-' && r != '_'
	})
}

func (s *Server) handleAddSystem(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" || utf8.RuneCountInString(name) > maxSystemName {
		http.Error(w, "name must be 1-64 characters", http.StatusBadRequest)
		return
	}
	hash, ok := fleet.TokenHash(r.FormValue("token"))
	if !ok {
		http.Error(w, "invalid token; reopen the add system dialog", http.StatusBadRequest)
		return
	}
	// note: a token that is already registered is a resubmitted form, not a new system.
	id, err := s.db.AddSystem(name, hash, time.Now().Unix())
	if err == nil {
		s.db.Logger().Info("httpserver: system added", "system", id)
	} else if _, lookup := s.db.SystemByToken(hash); lookup == nil {
		// why: asking after the failed insert also covers a double click, where
		// both requests arrive before either has stored the token.
		err = nil
	}
	if err != nil {
		s.db.Logger().Error("httpserver: add system", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/systems", http.StatusSeeOther)
}

func (s *Server) handleRemoveSystem(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	if r.FormValue("confirm") != "yes" {
		http.Error(w, "tick the confirmation box", http.StatusBadRequest)
		return
	}
	err = s.db.RemoveSystem(id, fleet.Prefix(id))
	if errors.Is(err, store.ErrNoSystem) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.db.Logger().Error("httpserver: remove system", "system", id, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	s.db.Logger().Info("httpserver: system removed", "system", id)
	http.Redirect(w, r, "/systems", http.StatusSeeOther)
}

// systemOnline reports whether the agent of a remote disk has reported recently.
func (s *Server) systemOnline(diskID string) (bool, error) {
	systems, err := s.db.ListSystems()
	if err != nil {
		return false, fmt.Errorf("list systems: %w", err)
	}
	id := fleet.SystemID(diskID)
	return slices.ContainsFunc(systems, func(sys store.System) bool {
		return sys.ID == id && fleet.Online(sys.LastSeen, time.Now().Unix())
	}), nil
}

//go:embed static/copy.js
var copyScript []byte

func handleCopyScript(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	_, _ = w.Write(copyScript) // note: a failed write means the client left.
}
