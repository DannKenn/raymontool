package httpserver

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"time"

	"raymontool/internal/fleet"
	"raymontool/internal/ingest"
	"raymontool/internal/lib"
	"raymontool/internal/store"
	"raymontool/internal/sysinfo"
)

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	disks, err := s.db.ListDisks()
	if err != nil {
		s.db.Logger().Error("httpserver: list disks", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	// Best-effort, same as the collector RSS fetch below: an unreachable
	// collector just means every row's space columns show "—", not a
	// failed page — disk health (this page's actual purpose) doesn't
	// depend on it.
	if space, err := fetchCollectorDiskSpace(r.Context()); err != nil {
		s.db.Logger().Warn("httpserver: fetch collector disk space", "err", err)
	} else {
		for i := range disks {
			if sp, ok := space[disks[i].DiskID]; ok {
				free, total := sp.FreeBytes, sp.TotalBytes
				disks[i].FreeBytes, disks[i].TotalBytes = &free, &total
			} else {
				disks[i].NoFilesystem = true
			}
		}
	}
	// note: this page is this server's own disks; remote ones are under /systems/{id}.
	// why: their names collide across machines and nothing here says whose they are.
	disks = slices.DeleteFunc(disks, func(d store.DiskSummary) bool { return fleet.IsRemote(d.DiskID) })
	hasAnyDiskSpace := false
	failedCount := 0
	staleCount := 0
	for i := range disks {
		if disks[i].TotalBytes != nil || disks[i].NoFilesystem {
			hasAnyDiskSpace = true
		}
		if disks[i].SmartFailed() {
			failedCount++
		}
		if disks[i].HasReading && disks[i].IsStale() {
			staleCount++
		}
	}
	s.render(w, r, "index", &indexView{
		pageView:        pageView{Title: "disks"},
		Disks:           disks,
		FailedCount:     failedCount,
		StaleCount:      staleCount,
		HasAnyDiskSpace: hasAnyDiskSpace,
		Refreshed:       r.URL.Query().Get("refreshed") == "1",
		RefreshFailed:   r.URL.Query().Get("refresh_failed"),
	})
}

// handleStatus is raymontool's own "is this app itself healthy" page —
// split out from the disk list (see index.html's git history) since RAM
// usage here is a completely different concern from the per-disk SMART
// data that page exists to show, and it was clutter at the top of it.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "status", &statusView{
		pageView: pageView{Title: "status"},
		System:   s.systemStats(r.Context()),
	})
}

// processRSS reads this process's resident set size.
//
// note: a var aliasing sysinfo.ProcessRSSBytes.
// why: /proc/self/status is always readable on the Linux target; a test
// substitutes a failing reader to prove systemStats degrades to a zero value
// instead of failing the page.
var processRSS = sysinfo.ProcessRSSBytes

// systemStats gathers the disk-list page's "is raymontool itself healthy"
// panel: this process's own memory and the collector's (best-effort — a
// down or unreachable collector shows "—", it does not fail the page).
// Per-disk filesystem space moved to each disk's own row (see handleIndex's
// fetchCollectorDiskSpace call) — it was never really "raymontool's own"
// resource, and often coincided with a specific monitored disk anyway.
// Never returns an error: every field is independently best-effort, since
// none of this is critical to the page's actual purpose (showing disk
// health).
func (s *Server) systemStats(ctx context.Context) systemStats {
	var stats systemStats

	if rss, err := processRSS(); err != nil {
		s.db.Logger().Warn("httpserver: read own RSS", "err", err)
	} else {
		stats.ServerRSSBytes = rss
	}

	if rss, err := fetchCollectorRSS(ctx); err != nil {
		s.db.Logger().Warn("httpserver: fetch collector RSS", "err", err)
	} else {
		stats.CollectorRSSBytes = &rss
	}
	stats.DBSizeBytes = s.db.DBSizeBytes(ctx)

	return stats
}

type systemStats struct {
	ServerRSSBytes    uint64
	CollectorRSSBytes *uint64
	DBSizeBytes       uint64
}

// handleRefreshNow triggers an immediate collector run on the host via
// systemd (see triggerCollectorNow) instead of waiting for its hourly
// timer — for checking a disk mid-incident. Runs synchronously and waits
// for the collector to finish (up to 30s) so the redirect back to / shows
// genuinely fresh data, not a "triggered, check back later" guess.
func (s *Server) handleRefreshNow(w http.ResponseWriter, r *http.Request) {
	s.extendWriteDeadline(w)
	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()

	if err := triggerCollectorNow(ctx); err != nil {
		s.db.Logger().Error("httpserver: refresh now", "err", err)
		lib.ReportError(ctx, "httpserver: refresh now", err)
		http.Redirect(w, r, localDisksPath+"?refresh_failed="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}

	if err := ingest.Scan(s.db, s.dataDir); err != nil {
		s.db.Logger().Error("httpserver: refresh now ingest", "err", err)
		lib.ReportError(ctx, "httpserver: refresh now ingest", err)
	}

	s.db.Logger().Info("httpserver: refresh now completed")
	http.Redirect(w, r, localDisksPath+"?refreshed=1", http.StatusSeeOther)
}
