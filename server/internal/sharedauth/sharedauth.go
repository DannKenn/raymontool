// Package sharedauth gates the server<->collector loopback API — both
// binaries run on the host network with no other network-level isolation
// (see docker-compose.yml's network_mode: host), so /api/config,
// /api/actions/*, and the collector's /trigger were previously reachable
// by any process on the LAN, not just each other. This is a shared-secret
// header check, not a login system: it authenticates "this request came
// from the other half of this deployment," nothing more.
package sharedauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"raymontool/internal/lib"
)

// HeaderName carries the shared token on every request between the server
// and collector processes.
const HeaderName = "X-Raymontool-Collector-Token"

// logger is what Require's rejection line logs through — package-level
// slog.* calls bypass the process's real injected logger, so SetLogger
// (called once from each cmd/*'s main) replaces this with it.
var logger = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{AddSource: true}))

// SetLogger replaces the logger Require's rejection line logs through.
func SetLogger(l *slog.Logger) { logger = l }

// logged keeps a lasting re-read failure to one line.
//
// why: every rejected request may trigger a re-read.
var logged lib.LogGate

// FileName is the name of the auto-generated token file inside the shared
// data directory (<dataDir>/.collector-token).
//
// note: a dotfile at the top of dataDir, next to the per-disk folders.
// why: dataDir is the one path both containers already share (collector
// read-write, server read-only), so the secret needs no env var, no .env
// edit and no extra volume. The collector's and the server's directory scans
// skip non-directory entries at that level, so the file is never mistaken for
// a disk folder.
const FileName = ".collector-token"

// tokenBytes is the random secret length before hex encoding (256 bit).
const tokenBytes = 32

// state guards the token file path and the cached secret.
//
// note: mu protects file and cached; held only for the field read/write, never
// across file I/O.
// why: SetTokenFile/Ensure/WaitReady run at startup while request handlers may
// already call token(); the lock keeps those accesses race-free without
// serializing slow disk reads.
var state struct {
	mu     sync.RWMutex
	file   string
	cached string
	// lastCheck is when refresh last re-read the file (zero = never); it
	// rate-limits refresh so mismatching callers cannot force a file read
	// per request.
	lastCheck time.Time
}

// refreshInterval is the minimum gap between two token-file re-reads
// triggered by refresh.
const refreshInterval = time.Second

// now is the clock refresh uses.
//
// note: a var, assigned only by tests (restored in t.Cleanup).
// why: lets the rate limit be tested without sleeping.
var now = time.Now

// refreshMu serializes refresh so concurrent mismatching requests produce at
// most one file read per interval.
//
// note: held across the rate-limit check and the file read; lock order is
// refreshMu then state.mu (inside readFile/SetTokenFile), never the reverse.
// why: without it N parallel 403s would each re-read the file.
var refreshMu sync.Mutex

// refresh re-reads the token file at most once per refreshInterval and
// reports whether it ran.
//
// note: a failed or empty read keeps the previously cached token (readFile
// only replaces the cache with a non-empty value) and is logged once until a
// read succeeds again.
// why: the collector regenerates the file (atomic rename) at its own
// restart; the server must follow without a restart of its own, but a
// transient read error must never downgrade to an empty/unknown secret.
// No-op when the env override is set or no file is configured.
func refresh() bool {
	if os.Getenv("RMT_COLLECTOR_TOKEN") != "" {
		return false
	}
	refreshMu.Lock()
	defer refreshMu.Unlock()
	t := now()
	state.mu.Lock()
	if state.file == "" || (!state.lastCheck.IsZero() && t.Sub(state.lastCheck) < refreshInterval) {
		state.mu.Unlock()
		return false
	}
	state.lastCheck = t
	state.mu.Unlock()
	// note: the error names the file, never its content.
	if err := readFile(); logged.Failed("reread", err) {
		logger.Warn("sharedauth: re-read token", "err", err)
	}
	return true
}

// SetTokenFile selects <dataDir>/FileName as the fallback secret source when
// $RMT_COLLECTOR_TOKEN is unset. Call once at startup before Ensure/WaitReady.
func SetTokenFile(dataDir string) {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.file = filepath.Join(dataDir, FileName)
	state.cached = ""
	state.lastCheck = time.Time{}
}

// FilePath returns the configured token file path ("" when unset).
func FilePath() string {
	state.mu.RLock()
	defer state.mu.RUnlock()
	return state.file
}

// token returns the active shared secret: $RMT_COLLECTOR_TOKEN when set
// (explicit override, e.g. non-Docker deployments), otherwise the secret
// loaded from the token file. Empty means "not available yet"; Require
// rejects every request in that state.
func token() string {
	if v := os.Getenv("RMT_COLLECTOR_TOKEN"); v != "" {
		return v
	}
	state.mu.RLock()
	defer state.mu.RUnlock()
	return state.cached
}

// readFile loads and caches the secret from the token file.
func readFile() error {
	path := FilePath()
	if path == "" {
		return errNoSource
	}
	// note: the file is read through an os.Root opened on its directory.
	// why: confines the read to that directory (no traversal through the
	// base name) and is the repo's idiom for variable paths instead of a
	// gosec G304 suppression.
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("read token file: %w", err)
	}
	defer func() { _ = root.Close() }()
	raw, err := root.ReadFile(filepath.Base(path))
	if err != nil {
		return fmt.Errorf("read token file: %w", err)
	}
	v := strings.TrimSpace(string(raw))
	if v == "" {
		return errEmptyToken
	}
	state.mu.Lock()
	state.cached = v
	state.mu.Unlock()
	return nil
}

var (
	errNoSource   = errors.New("no shared token: set RMT_COLLECTOR_TOKEN or call SetTokenFile")
	errEmptyToken = errors.New("token file is empty")
)

// Seams for Ensure's generation step; each defaults to the real call.
//
// note: package-level vars, assigned only by tests and restored via
// t.Cleanup; production never reassigns them, so no lock is needed.
// why: a failed write or close of the freshly created temp file (disk full,
// quota, I/O error) cannot be produced on demand with a real filesystem, and
// the handling decides whether a half-written secret could ever be installed;
// randRead is injectable for the same reason (the real crypto/rand.Read never
// errors since Go 1.24, but a weak or empty token must still never be written
// if it ever did).
var (
	randRead    = rand.Read
	writeString = func(f *os.File, s string) error { _, err := f.WriteString(s); return err }
	closeFile   = func(f *os.File) error { return f.Close() }
)

// ensureMu serializes Ensure calls within one process.
//
// note: held for the whole generate-and-install sequence (file I/O included),
// which is short and runs once per process lifetime; it is separate from
// state.mu, which must never be held across file I/O. Lock order: ensureMu
// then state.mu (via readFile), never the reverse.
// why: Ensure removes and re-creates a shared temp path, so two concurrent
// calls could delete each other's temp file, fail O_EXCL, or install two
// different secrets with one cached and the other on disk — after which
// every request signed with the cached token would be rejected by the peer.
var ensureMu sync.Mutex

// Ensure makes sure a shared secret exists; the collector calls it at
// startup. With $RMT_COLLECTOR_TOKEN set it does nothing. Otherwise it reuses
// the token file, or generates a fresh random secret and writes it
// atomically (temp file + rename, mode 0600; the caller then widens the
// group access, see cmd/collector/access.go). Only a missing or blank file is
// written; a file that cannot be read is an error.
//
// note: only the collector generates; the server only reads.
// why: the collector is the writer of the shared directory (the server's
// mount is read-only), and a single generator avoids two processes racing to
// create different secrets.
func Ensure() error {
	if os.Getenv("RMT_COLLECTOR_TOKEN") != "" {
		return nil
	}
	ensureMu.Lock()
	defer ensureMu.Unlock()
	// Re-checked under the lock: a concurrent Ensure may just have created it.
	err := readFile()
	if err == nil {
		return nil
	}
	if errors.Is(err, errEmptyToken) {
		// note: a blank file authenticates nobody, so nothing is lost.
		logger.Warn("sharedauth: replacing blank token file", "path", FilePath())
	} else if !errors.Is(err, fs.ErrNotExist) {
		// why: the file may hold the secret the server uses; replacing it on a
		// permission or I/O error would hide the fault.
		return err
	}

	buf := make([]byte, tokenBytes)
	if _, err := randRead(buf); err != nil {
		return fmt.Errorf("generate token: %w", err)
	}
	path := FilePath()
	// note: temp file, create and rename all go through one os.Root on the token directory.
	// why: keeps every variable-path file operation confined to that directory
	// (gosec G304) and guarantees temp file and target are in the same directory,
	// which the atomic rename requires. defer order: only root.Close is deferred.
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open token directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	name := filepath.Base(path)
	tmp := name + ".tmp"
	// A leftover temp file from a crashed run would make O_EXCL fail.
	if err := root.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove stale token temp file: %w", err)
	}
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create token file: %w", err)
	}
	// note: on a write or close failure the temp file is removed.
	// why: a partially written secret must never be renamed into place, and
	// leaving it would only be cleaned up by the next Ensure anyway.
	if err := writeString(f, hex.EncodeToString(buf)+"\n"); err != nil {
		_ = f.Close()
		_ = root.Remove(tmp)
		return fmt.Errorf("write token file: %w", err)
	}
	if err := closeFile(f); err != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("close token file: %w", err)
	}
	if err := root.Rename(tmp, name); err != nil {
		return fmt.Errorf("install token file: %w", err)
	}
	logger.Info("sharedauth: new token file written", "path", path)
	return readFile()
}

// WaitReady blocks until a secret is available (env or token file) or the
// wait expires; the server calls it at startup.
//
// note: polls every 250ms; returns ctx.Err() on cancellation.
// why: server and collector start together and the collector creates the file
// on its first boot, so the server may legitimately start first. Waiting is
// bounded so a deployment whose collector never comes up fails loudly
// instead of serving 403 on every loopback call.
func WaitReady(ctx context.Context, wait time.Duration) error {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		if token() != "" {
			return nil
		}
		err := readFile()
		if err == nil {
			return nil
		}
		if errors.Is(err, errNoSource) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("shared token not available after %s (is the collector running?): %w", wait, err)
		case <-tick.C:
		}
	}
}

// Set attaches the shared token to an outgoing request between the two
// processes.
//
// note: refreshes the token first (rate limited), so a collector-side
// regeneration is picked up for outgoing calls too.
func Set(r *http.Request) {
	refresh()
	r.Header.Set(HeaderName, token())
}

// Require wraps a handler so it 403s any request missing or mismatching
// the shared token — constant-time compare so response timing can't be
// used to brute-force the token byte by byte.
func Require(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get(HeaderName)
		// note: an empty secret rejects everything.
		// why: ConstantTimeCompare("", "") is 1, so without this check a
		// request with no header would pass while no secret is loaded.
		want := token()
		ok := want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
		if !ok && refresh() {
			// note: one re-read on mismatch, at most once per refreshInterval.
			// why: the collector may have rotated the file since we cached it.
			want = token()
			ok = want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
		}
		if !ok {
			logger.Warn("security: loopback auth rejected",
				"event", "security.token_mismatch",
				"ip", r.RemoteAddr,
				"method", r.Method,
				"path", lib.SanitizeLogValue(r.URL.Path),
				"has_token", got != "",
				"channel", "security",
			)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}
