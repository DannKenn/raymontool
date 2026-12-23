package httpserver

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"

	"raymontool/internal/backup"
	"raymontool/internal/lib"
)

// backupKindView is one kind's (daily/weekly/monthly) section on the
// backups page — its retention setting plus its actual files on disk, so a
// misconfigured or failing schedule is visible as a mismatch between the
// two instead of only showing up as "the DB was gone when we needed it".
type backupKindView struct {
	Kind      string
	Retention int64
	Files     []backup.Info
}

// handleBackups replaces scripts/backup.sh's log file (only ever seen by
// however cron's output happened to be redirected) with a page showing
// what's actually on disk for each kind — see internal/backup's package
// doc comment for why this moved in-process instead of staying a cron job.
func (s *Server) handleBackups(w http.ResponseWriter, r *http.Request) {
	retention, err := s.getBackupRetention()
	if err != nil {
		s.db.Logger().Error("httpserver: get backup retention", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	views := make([]backupKindView, 0, len(backup.ValidKinds))
	for _, kv := range []struct {
		kind      string
		retention int64
	}{
		{"daily", retention.Daily}, {"weekly", retention.Weekly}, {"monthly", retention.Monthly},
	} {
		files, err := backup.List(kv.kind)
		if err != nil {
			s.db.Logger().Error("httpserver: list backups", "kind", kv.kind, "err", err)
			lib.Fail(w, r, err, http.StatusInternalServerError)
			return
		}
		views = append(views, backupKindView{Kind: kv.kind, Retention: kv.retention, Files: files})
	}
	s.render(w, r, "backups", &backupsView{
		pageView: pageView{Title: "backups"},
		Kinds:    views,
		Ran:      r.URL.Query().Get("ran"),
		RunError: r.URL.Query().Get("run_error"),
	})
}

// handleRunBackup is the backups page's "back up now" button — runs
// backup.Run synchronously (a VACUUM INTO + gzip of the current DB size is
// fast, no need to background it) and redirects back with the result.
func (s *Server) handleRunBackup(w http.ResponseWriter, r *http.Request) {
	s.extendWriteDeadline(w)
	kind := r.PathValue("kind")
	if !backup.ValidKinds[kind] {
		http.Error(w, "invalid kind", http.StatusBadRequest)
		return
	}
	settingKey, def := backup.RetentionSetting(kind)
	retention, err := s.db.GetIntSetting(settingKey, def)
	if err != nil {
		s.db.Logger().Error("httpserver: get retention for manual backup", "kind", kind, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	if _, err := backup.Run(s.db, kind, retention); err != nil {
		s.db.Logger().Error("httpserver: manual backup", "kind", kind, "err", err)
		lib.ReportError(r.Context(), "manual backup failed", err)
		http.Redirect(w, r, "/backups?run_error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/backups?ran="+kind, http.StatusSeeOther)
}

// handleDownloadBackup streams one backup file to the browser. kind/name
// both come straight from the URL — backup.Open re-validates kind against
// ValidKinds and resolves name through an os.Root scoped to that kind's
// directory, so this handler itself never needs to sanity-check either
// beyond what backup.Open already enforces.
func (s *Server) handleDownloadBackup(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	name := r.PathValue("name")
	f, size, err := backup.Open(kind, name)
	if err != nil {
		s.db.Logger().Error("httpserver: open backup for download", "kind", kind, "name", name, "err", err)
		lib.Fail(w, r, err, http.StatusNotFound)
		return
	}
	defer func() { _ = f.Close() }()

	s.extendWriteDeadline(w)
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
	if _, err := io.Copy(w, f); err != nil {
		// Headers (and likely a partial body) are already on the wire —
		// nothing left to do but note it, same as render()'s own
		// post-write-error handling elsewhere in this package.
		lib.ReportError(r.Context(), "httpserver: stream backup download", err)
	}
}

// handleDeleteBackupConfirm is the same no-JS confirmation pattern as
// handleLogsClearConfirm — deleting a backup file is not undoable.
func (s *Server) handleDeleteBackupConfirm(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	name := r.PathValue("name")
	f, _, err := backup.Open(kind, name)
	if err != nil {
		s.db.Logger().Warn("httpserver: confirm delete of unavailable backup", "kind", kind, "name", name, "err", err)
		lib.Fail(w, r, err, http.StatusNotFound)
		return
	}
	// note: single defer; opening is only an existence check.
	// why: the same validation download uses, so a stale link cannot offer to delete nothing.
	defer func() { _ = f.Close() }()
	s.render(w, r, "confirm", &confirmView{
		pageView:     pageView{Title: "confirm — delete backup " + name},
		Message:      fmt.Sprintf("Delete backup %q? This cannot be undone.", name),
		FormAction:   "/backups/" + kind + "/" + name + "/delete",
		ConfirmLabel: "yes, delete this backup",
		CancelURL:    "/backups",
	})
}

// handleDeleteBackup removes one backup file.
func (s *Server) handleDeleteBackup(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	name := r.PathValue("name")
	if !backup.ValidKinds[kind] {
		http.NotFound(w, r)
		return
	}
	if err := backup.Delete(kind, name); err != nil {
		s.db.Logger().Error("httpserver: delete backup", "kind", kind, "name", name, "err", err)
		status := http.StatusInternalServerError
		// note: errors.Is unwraps the *PathError from os.Root.
		// why: an already deleted file (double submit) is a 404, not a server fault.
		if errors.Is(err, os.ErrNotExist) {
			status = http.StatusNotFound
		}
		lib.Fail(w, r, err, status)
		return
	}
	s.db.Logger().Info("httpserver: deleted backup", "kind", kind, "name", name)
	http.Redirect(w, r, "/backups", http.StatusSeeOther)
}
