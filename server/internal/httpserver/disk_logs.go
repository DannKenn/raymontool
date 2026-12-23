package httpserver

import (
	"fmt"
	"net/http"

	"raymontool/internal/lib"
	"raymontool/internal/store"
)

// handleDiskLogs renders three independently-paginated lists (temperature
// events, self-tests, error log) on one page — each gets its own ?_page
// query parameter (see pagination.go's pageInfo.ParamName) so paging
// through one doesn't reset the others back to page 1.
func (s *Server) loadDiskLogsViewData(disk *store.DiskSummary, r *http.Request) (*diskLogsView, error) {
	diskID := disk.DiskID
	eventsPage := pageParam(r, "events_page")
	events, err := s.db.ListTempEvents(disk.ID, pageSize+1, (eventsPage-1)*pageSize)
	if err != nil {
		return nil, fmt.Errorf("list temp events: %w", err)
	}

	selfTestsPage := pageParam(r, "selftests_page")
	selfTests, err := s.db.ListSelfTests(disk.ID, pageSize+1, (selfTestsPage-1)*pageSize)
	if err != nil {
		return nil, fmt.Errorf("list self-tests: %w", err)
	}

	errorsPage := pageParam(r, "errors_page")
	errorLog, err := s.db.ListErrorLog(disk.ID, pageSize+1, (errorsPage-1)*pageSize)
	if err != nil {
		return nil, fmt.Errorf("list error log: %w", err)
	}

	pending, err := s.pendingCount(diskID)
	if err != nil {
		return nil, err
	}

	return &diskLogsView{
		PendingCount:  pending,
		pageView:      pageView{Title: diskID + " logs"},
		Disk:          disk,
		Events:        trimToPage(events),
		EventsPage:    newPageInfo(diskPath(diskID)+"/logs", "events_page", eventsPage, len(events)),
		SelfTests:     trimToPage(selfTests),
		SelfTestsPage: newPageInfo(diskPath(diskID)+"/logs", "selftests_page", selfTestsPage, len(selfTests)),
		ErrorLog:      trimToPage(errorLog),
		ErrorLogPage:  newPageInfo(diskPath(diskID)+"/logs", "errors_page", errorsPage, len(errorLog)),
	}, nil
}

func (s *Server) handleDiskLogs(w http.ResponseWriter, r *http.Request) {
	diskID := r.PathValue("id")
	disk, ok := s.lookupDisk(w, r, diskID)
	if !ok {
		return
	}
	data, err := s.loadDiskLogsViewData(disk, r)
	if err != nil {
		s.db.Logger().Error("httpserver: load disk logs", "disk", diskID, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	s.render(w, r, "logs", data)
}

func (s *Server) handleDiskHistory(w http.ResponseWriter, r *http.Request) {
	diskID := r.PathValue("id")
	disk, ok := s.lookupDisk(w, r, diskID)
	if !ok {
		return
	}
	page := pageParam(r, "page")
	size := perPageParam(r)
	readings, err := s.db.ListReadings(disk.ID, size+1, (page-1)*size)
	if err != nil {
		s.db.Logger().Error("httpserver: list readings", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	pending, err := s.pendingCount(diskID)
	if err != nil {
		s.db.Logger().Error("httpserver: history pending count", "disk", diskID, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	s.render(w, r, "history", &historyView{
		PendingCount: pending,
		pageView:     pageView{Title: diskID + " history"},
		Disk:         disk,
		Readings:     trimToSize(readings, size),
		Page:         newSizedPageInfo(diskPath(diskID)+"/history", "page", page, size, len(readings)),
	})
}

func (s *Server) handleClearDiskReadings(w http.ResponseWriter, r *http.Request) {
	diskID := r.PathValue("id")
	disk, ok := s.lookupDisk(w, r, diskID)
	if !ok {
		return
	}
	if err := s.db.ClearDiskReadings(disk.ID); err != nil {
		s.db.Logger().Error("httpserver: clear disk readings", "disk", diskID, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	s.db.Logger().Info("httpserver: cleared disk readings", "disk", diskID)
	http.Redirect(w, r, diskPath(diskID)+"/history", http.StatusSeeOther)
}

func (s *Server) handleClearDiskLogs(w http.ResponseWriter, r *http.Request) {
	diskID := r.PathValue("id")
	disk, ok := s.lookupDisk(w, r, diskID)
	if !ok {
		return
	}
	if err := s.db.ClearDiskLogs(disk.ID); err != nil {
		s.db.Logger().Error("httpserver: clear disk logs", "disk", diskID, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	s.db.Logger().Info("httpserver: cleared disk logs", "disk", diskID)
	http.Redirect(w, r, diskPath(diskID)+"/logs", http.StatusSeeOther)
}

func (s *Server) handleWeekly(w http.ResponseWriter, r *http.Request) {
	diskID := r.PathValue("id")
	disk, ok := s.lookupDisk(w, r, diskID)
	if !ok {
		return
	}
	weeks, err := s.db.ListWeeklySummary(disk.ID)
	if err != nil {
		s.db.Logger().Error("httpserver: list weekly summary", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	pending, err := s.pendingCount(diskID)
	if err != nil {
		s.db.Logger().Error("httpserver: weekly pending count", "disk", diskID, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	s.render(w, r, "weekly", &weeklyView{PendingCount: pending, pageView: pageView{Title: diskID + " weekly"}, Disk: disk, Weeks: weeks})
}

// handleLogsClearConfirm is the same no-JS confirmation pattern as
// handleActionConfirm, for the logs page's "clear all logs" button —
// deleting self-test/error/temperature history is not undoable.
func (s *Server) handleLogsClearConfirm(w http.ResponseWriter, r *http.Request) {
	diskID := r.PathValue("id")
	disk, ok := s.lookupDisk(w, r, diskID)
	if !ok {
		return
	}
	s.render(w, r, "confirm", &confirmView{
		pageView:     pageView{Title: "confirm — clear logs for " + disk.DiskID},
		Message:      fmt.Sprintf("Clear all self-test, error, and temperature log history for %s? This cannot be undone.", disk.DiskID),
		FormAction:   diskPath(diskID) + "/logs/clear",
		ConfirmLabel: "yes, clear all logs",
		CancelURL:    diskPath(diskID) + "/logs",
	})
}

// handleHistoryClearConfirm is the same no-JS confirmation pattern as
// handleLogsClearConfirm, for the history page's "clear readings" button —
// deleting reading history is not undoable.
func (s *Server) handleHistoryClearConfirm(w http.ResponseWriter, r *http.Request) {
	diskID := r.PathValue("id")
	disk, ok := s.lookupDisk(w, r, diskID)
	if !ok {
		return
	}
	s.render(w, r, "confirm", &confirmView{
		pageView:     pageView{Title: "confirm — clear readings for " + disk.DiskID},
		Message:      fmt.Sprintf("Clear all reading history and weekly summaries for %s? This cannot be undone.", disk.DiskID),
		FormAction:   diskPath(diskID) + "/history/clear",
		ConfirmLabel: "yes, clear all readings",
		CancelURL:    diskPath(diskID) + "/history",
	})
}
