// Package backup replaces scripts/backup.sh + scripts/install-backup-cron.sh
// (a throwaway `docker run --entrypoint /raymontool -backup ...` container
// plus a crontab entry on the host) with the same logic running in-process
// on the server's own internal ticker (see cmd/raymontool/main.go's
// backupScheduler) — one less moving part outside the app itself to keep
// deployed and working, and it shows up in the UI (GET /backups) instead of
// only in a log file cron redirected to.
package backup

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"raymontool/internal/store"
)

// Dir is where backups live — a subdirectory of /data, the same named
// volume the live DB already sits on (see docker-compose.yml), not a
// separate mount. Fixed, not env-configurable, matching this project's
// existing convention (see cmd/raymontool/main.go's dataDir/dbPath) of
// hardcoded runtime paths over env vars.
var Dir = "/data/backups"

// Filesystem seams: each defaults to the real os call and exists only so
// tests can make one specific step fail deterministically.
//
// note: package-level vars, written only by tests before they call into this
// package and restored via t.Cleanup; production never reassigns them, so no
// lock is needed.
// why: these failures (a close error on a written file, a file vanishing
// between ReadDir and Info, a Stat on an fd that went bad, a Remove that is
// refused) are real-world events that no fixture directory can reproduce on
// demand, and the code paths handling them decide whether a possibly
// truncated backup is reported as a success.
var (
	// closeFile closes gzipFile's destination; its error matters because
	// close(2) is where a deferred write error (full disk, NFS) surfaces.
	closeFile = func(f *os.File) error { return f.Close() }
	// removeFile deletes one pruned backup by full path.
	removeFile = os.Remove
	// readDir lists a backup directory for prune and List.
	readDir = os.ReadDir
	// openInRoot opens one backup for Open, inside the kind's os.Root.
	openInRoot = func(r *os.Root, name string) (*os.File, error) { return r.Open(name) }
)

// RetentionSetting maps a backup kind to its settings-page key and
// fallback default (store.SettingBackupRetention*/DefaultBackupRetention*)
// — shared by the scheduler and the /backups page's manual trigger (see
// cmd/raymontool/main.go and internal/httpserver/server.go) so both read
// retention the exact same way the settings page itself does.
func RetentionSetting(kind string) (key string, def int64) {
	switch kind {
	case "weekly":
		return store.SettingBackupRetentionWeekly, store.DefaultBackupRetentionWeekly
	case "monthly":
		return store.SettingBackupRetentionMonthly, store.DefaultBackupRetentionMonthly
	default:
		return store.SettingBackupRetentionDaily, store.DefaultBackupRetentionDaily
	}
}

// ValidKinds are the only accepted backup schedules — daily/weekly/monthly,
// matching the retention settings already on the settings page
// (store.SettingBackupRetention{Daily,Weekly,Monthly}).
var ValidKinds = map[string]bool{"daily": true, "weekly": true, "monthly": true}

// partialExt ends the name a .gz is written under until it is complete.
//
// why: List and prune must never take a truncated file for a backup, also when
// it could not be removed or the process died while writing it.
const partialExt = ".partial"

// stalePartial is the age from which a partial file is a leftover of a run that
// died, not one still being written.
const stalePartial = 24 * time.Hour

// removeLeftovers removes a failed run's files; a file that is not there is fine.
func removeLeftovers(root *os.Root, names ...string) error {
	var errs []error
	for _, name := range names {
		if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			// note: %w keeps the cause inspectable.
			errs = append(errs, fmt.Errorf("remove leftover: %w", err))
		}
	}
	return errors.Join(errs...)
}

// Run takes a consistent, defragmented, gzip-compressed snapshot of the
// live DB for the given kind, then prunes that kind's directory down to
// retention most-recent files. Safe to call while the server is still
// writing to db (WAL mode) — VACUUM INTO reads a consistent snapshot
// without needing exclusive access.
func Run(db *store.DB, kind string, retention int64) (string, error) {
	if !ValidKinds[kind] {
		return "", fmt.Errorf("backup: invalid kind %q", kind)
	}
	kindDir := filepath.Join(Dir, kind)
	if err := os.MkdirAll(kindDir, 0o750); err != nil {
		return "", fmt.Errorf("backup: mkdir %s: %w", kindDir, err)
	}

	// os.Root scopes every file op below to kindDir, on the OS's own
	// authority (Go >=1.24) — not just a filepath.Clean/HasPrefix check
	// that only looks convincing, an actual open(2) O_BEG_TRUSTED-style
	// root that the kernel enforces, so gzipFile below structurally
	// cannot be tricked into reading/writing outside kindDir regardless
	// of what dbFilename ever contains.
	root, err := os.OpenRoot(kindDir)
	if err != nil {
		return "", fmt.Errorf("backup: open root %s: %w", kindDir, err)
	}
	defer func() { _ = root.Close() }()

	ts := time.Now().UTC().Format("20060102-150405")
	dbFilename := fmt.Sprintf("raymontool-%s.db", ts)
	gzFilename := dbFilename + ".gz"
	dbPath := filepath.Join(kindDir, dbFilename) // absolute path: VACUUM INTO is SQLite's own file access, outside Go's os.Root
	gzPath := filepath.Join(kindDir, gzFilename)

	// note: a .db already there (a run in the same second) is not ours to remove.
	_, statErr := root.Lstat(dbFilename)
	ours := errors.Is(statErr, fs.ErrNotExist)
	if _, err := db.ExecContext(context.Background(), `VACUUM INTO ?`, dbPath); err != nil {
		// note: a failed VACUUM INTO (disk full) can leave a partial .db.
		// why: errors.Join keeps both causes; %w keeps them inspectable.
		if ours {
			err = errors.Join(err, removeLeftovers(root, dbFilename))
		}
		return "", fmt.Errorf("backup: vacuum into %s: %w", dbPath, err)
	}
	// VACUUM INTO's own output is the uncompressed .db — gzipped here, then
	// removed, so only the .gz ever lingers on disk.
	//
	// note: written under a partial name and renamed when complete; a failure
	// removes BOTH the uncompressed .db and the partial file, and reports what
	// could not be removed.
	// why: a truncated .gz must never be listed or counted by prune (evicting a
	// real backup), and the leftover .db is never pruned — it would leak a full
	// database copy per failure. The next Run takes a fresh snapshot anyway, so
	// nothing is lost by cleaning up here.
	partFilename := gzFilename + partialExt
	err = gzipFile(root, dbFilename, partFilename)
	if err == nil {
		err = root.Rename(partFilename, gzFilename)
	}
	if err != nil {
		err = errors.Join(err, removeLeftovers(root, partFilename, dbFilename))
		return "", fmt.Errorf("backup: gzip %s: %w", dbPath, err)
	}
	if err := root.Remove(dbFilename); err != nil {
		return "", fmt.Errorf("backup: remove uncompressed %s: %w", dbPath, err)
	}

	// note: retention below 1 is clamped to 1.
	// why: prune(dir, 0) deletes every .gz, including the backup taken a
	// moment ago, and Run would still report success with a path to a file
	// that no longer exists. The settings form only accepts positive
	// counts, but GetIntSetting also returns a hand-edited 0 as-is, and a
	// backup run that destroys its own output is never what was meant.
	if err := prune(kindDir, max(retention, 1)); err != nil {
		// The backup itself already succeeded above — a pruning failure
		// (e.g. a permissions hiccup on one old file) must not be reported
		// as if the backup failed, just logged by the caller.
		return gzPath, fmt.Errorf("backup: prune %s: %w", kindDir, err)
	}
	return gzPath, nil
}

// gzipFile compresses srcName into dstName, both files within root (see
// Run's os.OpenRoot call) — names are relative to root, never resolved
// outside it regardless of their contents.
func gzipFile(root *os.Root, srcName, dstName string) error {
	in, err := root.Open(srcName)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := root.OpenFile(dstName, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}

	// note: out is closed exactly once, explicitly, and its error is returned.
	// why: close(2) is where a delayed write error (disk full, network
	// filesystem) is reported; swallowing it in a deferred Close would let
	// Run report success for a truncated .gz. The first error wins: a copy
	// or flush failure is the root cause, the close error only matters when
	// everything else succeeded.
	gw := gzip.NewWriter(out)
	_, err = io.Copy(gw, in)
	if err == nil {
		err = gw.Close()
	}
	if closeErr := closeFile(out); err == nil {
		err = closeErr
	}
	return err
}

// prune keeps the retention most-recently-modified *.db.gz files in dir,
// deleting the rest, and removes partial files older than stalePartial.
func prune(dir string, retention int64) error {
	entries, err := readDir(dir)
	if err != nil {
		return err
	}
	type file struct {
		path    string
		modTime time.Time
	}
	var files []file
	for _, e := range entries {
		ext := filepath.Ext(e.Name())
		if e.IsDir() || ext != ".gz" && ext != partialExt {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if ext == partialExt {
			if time.Since(info.ModTime()) > stalePartial {
				if err := removeFile(path); err != nil {
					return err
				}
			}
			continue
		}
		files = append(files, file{path, info.ModTime()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].modTime.After(files[j].modTime) })
	// note: a negative retention keeps nothing; a retention above the file
	// count keeps everything.
	// why: both bounds keep the slice index inside [0, len(files)], so a
	// bad value can never panic.
	keep := min(max(int(retention), 0), len(files))
	for _, f := range files[keep:] {
		if err := removeFile(f.path); err != nil {
			return err
		}
	}
	return nil
}

// Open returns an *os.File for one backup file plus its size, for the
// /backups page's per-file download link. Scoped via os.OpenRoot to
// kind's directory (same structural, kernel-enforced boundary Run's
// gzipFile uses) — name comes straight from a URL path segment, so this
// is the only thing standing between a browser-supplied string and
// reading an arbitrary file on the host.
func Open(kind, name string) (*os.File, int64, error) {
	if !ValidKinds[kind] {
		return nil, 0, fmt.Errorf("backup: invalid kind %q", kind)
	}
	root, err := os.OpenRoot(filepath.Join(Dir, kind))
	if err != nil {
		return nil, 0, fmt.Errorf("backup: open root for %s: %w", kind, err)
	}
	defer func() { _ = root.Close() }()

	f, err := openInRoot(root, name)
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	// note: only regular files are returned.
	// why: root.Open also opens directories; the download handler would send
	// a 200 with a Content-Length for the directory and then fail mid-copy.
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, fmt.Errorf("backup: %s/%s is not a regular file", kind, name)
	}
	return f, info.Size(), nil
}

// Delete removes one backup file, the same os.Root-scoped way Open reads
// one — name is browser-supplied (the /backups page's per-file delete
// button), never trusted to resolve outside kind's own directory.
func Delete(kind, name string) error {
	if !ValidKinds[kind] {
		return fmt.Errorf("backup: invalid kind %q", kind)
	}
	root, err := os.OpenRoot(filepath.Join(Dir, kind))
	if err != nil {
		return fmt.Errorf("backup: open root for %s: %w", kind, err)
	}
	defer func() { _ = root.Close() }()
	return root.Remove(name)
}

// Info is one backup file, for display on the /backups page.
type Info struct {
	Name       string
	SizeBytes  int64
	ModifiedAt time.Time
}

// List returns kind's backups, most recent first — empty (not an error)
// if the directory doesn't exist yet, e.g. before the first backup of that
// kind has ever run.
func List(kind string) ([]Info, error) {
	if !ValidKinds[kind] {
		return nil, fmt.Errorf("backup: invalid kind %q", kind)
	}
	entries, err := readDir(filepath.Join(Dir, kind))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Info
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) == partialExt {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, Info{Name: e.Name(), SizeBytes: info.Size(), ModifiedAt: info.ModTime()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ModifiedAt.After(out[j].ModifiedAt) })
	return out, nil
}
