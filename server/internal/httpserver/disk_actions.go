package httpserver

import (
	"fmt"
	"net/http"
	"time"

	"raymontool/internal/lib"
	"raymontool/internal/store"
)

// handleDiskActions is the disk-detail page's "actions" tab, split out
// from the main disk page (see disk.html's git history) — the self-test/
// SMART-toggle buttons and their pending-action history were cramped
// between the KPI cards and the attribute table, and "disable SMART" sat
// as a bare link with no visual grouping. Also shows whether the
// collector is currently reachable: the single most common reason a
// pending action "does nothing" is a down/unreachable collector, which
// previously had no visibility from this page at all.
func (s *Server) loadDiskActionsViewData(disk *store.DiskSummary, r *http.Request) (*diskActionsView, error) {
	diskID := disk.DiskID
	actionsPage := pageParam(r, "page")
	actionHistory, err := s.db.ListRecentActions(diskID, pageSize+1, (actionsPage-1)*pageSize)
	if err != nil {
		return nil, fmt.Errorf("list recent actions: %w", err)
	}
	actionHistoryPageInfo := newPageInfo("/disks/"+diskID+"/actions", "page", actionsPage, len(actionHistory))
	actionHistory = trimToPage(actionHistory)
	activeSelfTest, err := s.db.GetActiveSelfTest(disk.ID)
	if err != nil {
		return nil, fmt.Errorf("get active self-test: %w", err)
	}
	_, collectorErr := fetchCollectorRSS(r.Context())
	data := &diskActionsView{
		pageView:           pageView{Title: diskID + " — actions"},
		Disk:               disk,
		ActionHistory:      actionHistory,
		ActionHistoryPage:  actionHistoryPageInfo,
		ActiveSelfTest:     activeSelfTest,
		CollectorReachable: collectorErr == nil,
	}
	if activeSelfTest == nil {
		// note: no timer without a running self-test.
		// why: this page holds the daily-self-test checkbox form; a timed
		// reload would discard an unsaved toggle for nothing to refresh.
		data.NoRefresh = true
	} else {
		data.RefreshDefault = 10
	}
	return data, nil
}

func (s *Server) handleDiskActions(w http.ResponseWriter, r *http.Request) {
	diskID := r.PathValue("id")
	disk, ok := s.lookupDisk(w, r, diskID)
	if !ok {
		return
	}
	data, err := s.loadDiskActionsViewData(disk, r)
	if err != nil {
		s.db.Logger().Error("httpserver: load disk actions", "disk", diskID, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	s.render(w, r, "actions", data)
}

// handleSetDailySelfTest is the actions page's daily-short-self-test
// opt-in toggle — see store.SetDailySelfTestEnabled and
// cmd/raymontool's dailySelfTestScheduler.
func (s *Server) handleSetDailySelfTest(w http.ResponseWriter, r *http.Request) {
	diskID := r.PathValue("id")
	disk, ok := s.lookupDisk(w, r, diskID)
	if !ok {
		return
	}
	enabled := r.FormValue("enabled") == "1"
	if err := s.db.SetDailySelfTestEnabled(disk.ID, enabled); err != nil {
		s.db.Logger().Error("httpserver: set daily self-test", "disk", diskID, "enabled", enabled, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	s.db.Logger().Info("httpserver: daily self-test toggled", "disk", diskID, "enabled", enabled)
	http.Redirect(w, r, "/disks/"+diskID+"/actions", http.StatusSeeOther)
}

// handleActionConfirm is a no-JS confirmation step for destructive actions
// (currently just smart_off) — a GET page with its own submit button,
// instead of a JS confirm() dialog, per this codebase's zero-JavaScript rule.
func (s *Server) handleActionConfirm(w http.ResponseWriter, r *http.Request) {
	diskID := r.PathValue("id")
	action := r.URL.Query().Get("action")
	if !store.ValidActions[action] {
		http.Error(w, "invalid action", http.StatusBadRequest)
		return
	}
	disk, ok := s.lookupDisk(w, r, diskID)
	if !ok {
		return
	}
	s.render(w, r, "confirm", &confirmView{
		pageView:     pageView{Title: "confirm — disable SMART on " + disk.DiskID},
		Message:      fmt.Sprintf(`Disable SMART on %s? Monitoring will stop reporting attribute data on this disk until SMART is re-enabled with the "SMART on" action.`, disk.DiskID),
		FormAction:   "/disks/" + diskID + "/actions",
		Action:       action,
		ConfirmLabel: "yes, disable SMART",
		CancelURL:    "/disks/" + diskID,
	})
}

// newSelfTestActions are the actions GetActiveSelfTest guards against —
// test_abort itself is deliberately excluded, since aborting is exactly
// what you'd want to do while a test is already running.
var newSelfTestActions = map[string]bool{
	"test_short": true, "test_long": true, "test_conveyance": true,
}

// handleEnqueueAction records a UI-triggered smartctl action (self-test
// trigger/abort, SMART on/off, autosave, offline-auto) for the collector to
// pick up on its next hourly tick — this process can't run smartctl
// itself, it doesn't have access to /dev/disk/by-id on the host.
func (s *Server) handleEnqueueAction(w http.ResponseWriter, r *http.Request) {
	diskID := r.PathValue("id")
	action := r.FormValue("action")

	if !store.ValidActions[action] {
		http.Error(w, "invalid action", http.StatusBadRequest)
		return
	}
	disk, ok := s.lookupDisk(w, r, diskID)
	if !ok {
		return
	}
	// Server-side guard, not just the actions page's disabled buttons (a
	// raw POST bypasses those entirely): smartctl refuses a new self-test
	// while one's already running unless given -t force, which this app
	// deliberately never passes — it would silently discard whatever
	// percentage of the in-progress test had already completed.
	if newSelfTestActions[action] {
		active, err := s.db.GetActiveSelfTest(disk.ID)
		if err != nil {
			s.db.Logger().Error("httpserver: get active self-test", "disk", diskID, "err", err)
			lib.Fail(w, r, err, http.StatusInternalServerError)
			return
		}
		if active != nil {
			http.Error(w, fmt.Sprintf("a self-test is already running (%s, %d%% remaining) — abort it first", active.Status, active.RemainingPercent), http.StatusConflict)
			return
		}
	}

	if err := s.db.EnqueueAction(diskID, action, time.Now().Unix()); err != nil {
		s.db.Logger().Error("httpserver: enqueue action", "disk", diskID, "action", action, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	s.db.Logger().Info("httpserver: action enqueued", "disk", diskID, "action", action)
	// Same immediate-trigger the "refresh now" button already uses (see
	// refresh.go's triggerCollectorNow) — runOnce runs every pending action
	// before its own smartctl -x pass, so this is what actually runs the
	// action right now instead of leaving it to wait up to an hour for the
	// next tick with zero feedback in the meantime. Best-effort: an
	// unreachable collector here doesn't fail the request, the action is
	// already safely enqueued and will still run on the next tick.
	if err := triggerCollectorNow(r.Context()); err != nil {
		s.db.Logger().Warn("httpserver: trigger collector after enqueue", "disk", diskID, "action", action, "err", err)
	}
	// Back to the actions page, not the disk's main page — that's where the
	// button was clicked, and where the pending-request history (with the
	// row this just created) is visible. Redirecting to the disk homepage
	// instead lost that context entirely.
	http.Redirect(w, r, "/disks/"+diskID+"/actions", http.StatusSeeOther)
}
