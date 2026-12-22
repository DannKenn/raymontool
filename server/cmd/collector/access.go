package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Permission layout of the collector's output tree (<dataDir>/<disk>/<ts>.json).
//
//	directories  root:<serverGID>  2750  (setgid + rwxr-x---)
//	files        root:<serverGID>  0640  (rw-r-----)
//
// note: the owner stays whoever the collector runs as (root in the image); only
// the group is handed to the web server's group, with read (files) and
// read+traverse (dirs) and nothing else.
// why: the collector must run as root (raw /dev access for smartctl) while the
// web server runs as the non-root uid/gid 65532. With the previous 0750/0600
// root-only layout the server could not open a single snapshot. Group access
// gives it exactly the read path it needs: no write bit and no ownership, so it
// can neither modify nor delete a snapshot (deleting needs write on the
// directory), which also keeps the compose ":ro" mount a second, independent
// barrier rather than the only one.
const (
	// dirMode keeps the setgid bit so anything created inside a directory
	// inherits its group even if a process forgets the explicit chown.
	dirMode  = os.ModeSetgid | 0o750
	fileMode = os.FileMode(0o640)
)

// serverGID is the gid the web server runs under.
//
// note: a var, not a const; only tests reassign it.
// why: it must equal the "USER 65532:65532" line in the server's Dockerfile,
// so production uses that fixed value (this project prefers fixed runtime
// config over env vars). Tests run unprivileged and cannot chown to a gid they
// are not a member of, so they point it at their own gid.
var serverGID = 65532

// applyAccess sets group ownership and mode on one path.
//
// note: chown first, chmod second.
// why: chown clears setuid/setgid bits on some filesystems, so chmod last is
// what guarantees the final mode, including the directory setgid bit.
// os.Chown(-1 uid) leaves the owner untouched.
func applyAccess(path string, mode os.FileMode) error {
	if err := os.Chown(path, -1, serverGID); err != nil {
		return fmt.Errorf("chown %s to gid %d: %w", path, serverGID, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		return fmt.Errorf("chmod %s to %v: %w", path, mode, err)
	}
	return nil
}

// applyTokenAccess widens the shared token file to the server's group.
//
// note: package-level var, assigned only by tests and restored via t.Cleanup;
// production never reassigns it, so no lock is needed.
// why: the token is created by this process, so a chown/chmod failure on it
// cannot be induced with a real file as a non-root user; the seam lets the
// startup abort path be tested.
var applyTokenAccess = func(path string) error { return applyAccess(path, fileMode) }

// ensureDir creates dir (and parents) and applies the directory layout to dir
// itself.
//
// note: only dir gets the layout, not parents above it.
// why: callers pass dataDir or one level below it; parents above dataDir (the
// host's own path, a bind-mount parent) are not this program's to re-own.
func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	return applyAccess(dir, dirMode)
}

// alreadyConforms reports whether info already has the wanted gid and mode.
//
// note: the Sys() assertion uses comma-ok, so it cannot panic; on a platform
// where Sys() is not *syscall.Stat_t it reports false and the caller just
// re-applies the (idempotent) layout.
// why: the startup sweep touches every historical snapshot; skipping paths that
// are already correct avoids rewriting thousands of inodes on every restart.
func alreadyConforms(info fs.FileInfo, mode os.FileMode) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return int(st.Gid) == serverGID && info.Mode()&(os.ModePerm|os.ModeSetgid) == mode
}

// fixExistingAccess applies the layout to everything already under dataDir.
//
// note: runs once at collector startup; symlinks and other non-regular entries
// are skipped, and one failing path is logged and skipped rather than aborting
// the sweep. Leftover *.tmp files from an interrupted write are regular files
// and get the same layout.
// why: snapshots written by earlier collector versions are root-only 0600 and
// would stay unreadable for the server until pruned (30+ days). WalkDir does
// not follow symlinks, so a link inside the tree can never redirect a chown
// outside it.
func fixExistingAccess(dataDir string) {
	var fixed, failed int
	// note: WalkDir's return value is discarded on purpose.
	// why: it only returns what the callback returns (a failing root Lstat or
	// ReadDir is handed to the callback, not returned), and this callback
	// always returns nil, so the result is always nil; every failure is counted
	// and logged inside the callback instead.
	_ = filepath.WalkDir(dataDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			logger.Warn("access sweep: skip unreadable path", "path", path, "err", err)
			failed++
			return nil
		}
		var want os.FileMode
		switch {
		case d.IsDir():
			want = dirMode
		case d.Type().IsRegular():
			want = fileMode
		default:
			return nil
		}
		info, infoErr := d.Info()
		if infoErr == nil && alreadyConforms(info, want) {
			return nil
		}
		if applyErr := applyAccess(path, want); applyErr != nil {
			logger.Warn("access sweep: could not fix path", "path", path, "err", applyErr)
			failed++
			return nil
		}
		fixed++
		return nil
	})
	if fixed > 0 || failed > 0 {
		logger.Info("access sweep done", "fixed", fixed, "failed", failed, "gid", serverGID)
	}
}
