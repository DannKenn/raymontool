// raymontool: single-binary SMART monitor. HTTP server + SQLite + ingest,
// all in one process per the roadmap (no reverse proxy, no middleware).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"raymontool/internal/aggregate"
	"raymontool/internal/backup"
	"raymontool/internal/fleet"
	"raymontool/internal/hostmetrics"
	"raymontool/internal/httpserver"
	"raymontool/internal/ingest"
	"raymontool/internal/lib"
	"raymontool/internal/sharedauth"
	"raymontool/internal/store"
)

var (
	dataDir = "/data/smart"
	// tokenWait bounds how long startup waits for the collector to create the
	// shared token file (a var so tests can shorten it).
	tokenWait = 60 * time.Second
	dbPath    = "/data/raymontool.db"
	addr      = ":2222"
)

// newTicker is how every background loop below obtains its tick source: the
// channel to receive ticks from and the stop func to release the underlying
// timer.
//
// note: a var returning (<-chan, stop) rather than *time.Ticker directly.
// why: tests substitute a hand-driven channel so tick handling (including the
// wall-clock-gated backup/self-test schedules) is exercised deterministically,
// with no real waiting and with proof that stop ran when the loop exited.
var newTicker = func(d time.Duration) (ticks <-chan time.Time, stop func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// background loop periods (see each loop's doc comment for the reasoning).
const (
	ingestInterval    = time.Hour
	aggregateInterval = 7 * 24 * time.Hour
	scheduleInterval  = time.Minute
)

// agentAddr is where raymontool-agents report (TLS).
//
// note: a var; tests bind an ephemeral loopback port instead.
var agentAddr = ":" + fleet.AgentPort

// cliStderr is where runCLI prints usage errors.
//
// note: a var so tests can capture the output.
// why: usage text must go to stderr in production but be assertable.
var cliStderr io.Writer = os.Stderr

// newHTTPServer builds the HTTP layer for runServer.
//
// note: a var aliasing httpserver.New.
// why: templates are embedded so the real constructor cannot fail at runtime;
// a test injects a failure to prove runServer reports it and returns cleanly.
var newHTTPServer = httpserver.New

// openReadOnly is store.OpenReadOnly, indirected so tests can force runBackup's open-failure branch.
//
// note: only tests reassign it, restoring it in t.Cleanup.
// why: OpenReadOnly cannot fail for any real path (SQLite opens lazily).
var openReadOnly = store.OpenReadOnly

// version is set at build time via -ldflags "-X main.version=vX.Y.Z" (see
// Dockerfile's VERSION build arg, populated by ci.yml from the pushed git
// tag) — "dev" here is only ever what a plain local `go build` produces,
// never what actually ships.
var version = "dev"

// logger is what this package's own top-level functions log through —
// package-level slog.* calls bypass it, so every call site below uses this
// instead (see noglobalslog). Reassigned in main() and threaded into every
// package (store, lib, sharedauth, httpserver) via their own SetLogger; the
// value here is only a safety net for a call before that (e.g. a test that
// calls a package function directly without ever running main()).
var logger = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{AddSource: true}))

// exit terminates the process with the given code.
//
// note: package-level seam, assigned only by tests (restored in t.Cleanup).
// why: lets a test drive main() end to end without killing the test binary.
var exit = os.Exit

func main() {
	logger = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo, AddSource: true}))
	slog.SetDefault(logger)
	lib.SetLogger(logger)
	sharedauth.SetLogger(logger)
	httpserver.SetLogger(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	exit(runCLI(os.Args, ctx))
}

// runCLI parses command-line arguments and dispatches to healthcheck, backup, or the main server.
//
// note: accepts explicit args slice and context for testability.
// why: separates argument routing and startup error codes from os.Exit for unit testing.
func runCLI(args []string, ctx context.Context) int {
	// note: if-chain, not a switch with expression cases.
	// why: Go's coverage tool does not instrument case expressions, so the
	// argument-shape conditions would be invisible to mutation testing.
	if len(args) > 1 {
		if len(args) == 2 && args[1] == "-healthcheck" {
			return runHealthcheck()
		}
		if len(args) == 3 && args[1] == "-backup" {
			return runBackup(args[2])
		}
		// note: any other argument shape (unknown flag, -backup without a
		// destination, trailing extras) is a usage error, exit code 2.
		// why: it used to fall through and silently start the server, so a
		// typo like `-backups x` or a bare `-backup` launched a long-running
		// server instead of failing fast.
		_, _ = fmt.Fprintf(cliStderr, "usage: %s [-healthcheck | -backup <destination-file>]\n", args[0])
		return 2
	}
	// note: no arguments -> fall through to server startup below.
	// why: this is the container's normal entrypoint invocation.

	// note: the secret comes from $RMT_COLLECTOR_TOKEN or, by default, the
	// file the collector generates in dataDir; waits up to tokenWait.
	// why: zero-config deployments - no user-supplied token.
	sharedauth.SetTokenFile(dataDir)
	if err := sharedauth.WaitReady(ctx, tokenWait); err != nil {
		logger.Error("startup", "err", err)
		return 1
	}

	if err := runServer(ctx, dbPath, dataDir, addr); err != nil {
		logger.Error("server exit", "err", err)
		return 1
	}
	return 0
}

// runServer starts the SQLite store, background tickers, and HTTP listener,
// then gracefully shuts down upon context cancellation.
func runServer(ctx context.Context, databasePath, smartDataDir, listenAddr string) error {
	db, err := store.Open(databasePath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	db.SetLogger(logger)
	// note: registered first, so it runs last of this function's defers (LIFO),
	// after everything that uses db has stopped.
	defer func() {
		if err := db.Close(); err != nil {
			logger.Warn("close store", "err", err)
		}
	}()

	srv, err := newHTTPServer(db, smartDataDir, version)
	if err != nil {
		return fmt.Errorf("httpserver init: %w", err)
	}
	// note: the agent certificate lives next to the database.
	// why: that is the one writable, persistent directory the server has.
	identity, err := fleet.LoadIdentity(filepath.Dir(databasePath))
	if err != nil {
		return fmt.Errorf("agent certificate: %w", err)
	}
	if identity.Created != "" {
		// note: the pin is public; the key is never logged.
		logger.Warn("new agent certificate created", "reason", identity.Created, "pin", identity.Pin)
	}
	srv.SetAgentIdentity(identity)
	// note: one receiver for the agent listener and for the UI's refresh button.
	// It owns the goroutine that delivers remote disks' alerts; Close waits for
	// it. Defers run LIFO: the workers below (both listeners) stop first, then
	// this, then db.Close.
	agents := fleet.Handler(db)
	defer agents.Close()
	srv.SetAgentReceiver(agents)
	// note: takes the first CPU and network sample now; disk is the filesystem of the smart data.
	// why: the first view of the systems page then already has rates.
	srv.SetHostMetrics(hostmetrics.New(smartDataDir, logger))

	// note: every background goroutine below is owned by this function:
	// workerCtx is cancelled and workers waited on in the defer that follows,
	// which (LIFO) runs before agents.Close and db.Close above.
	// why: the loops and the HTTP serve goroutine use db; closing the store
	// while an ingest/backup/self-test pass is still mid-query would fail it
	// with "database is closed" (and, on an early error return, would leave
	// them running against a closed DB for the life of the process).
	workerCtx, stopWorkers := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		stopWorkers()
		workers.Wait()
	}()
	workers.Go(func() { runIngestAndAggregate(workerCtx, db) })
	workers.Go(func() { ingestLoop(workerCtx, db) })
	workers.Go(func() { aggregateLoop(workerCtx, db) })
	workers.Go(func() { backupScheduler(workerCtx, db) })
	workers.Go(func() { dailySelfTestScheduler(workerCtx, db) })

	httpSrv := newHTTPListener(listenAddr, lib.PanicRecovery(httpserver.WithRequestLogging(httpserver.WithSecurityHeaders(httpserver.WithSession(db, srv.Handler())))))
	// note: serveErr carries a listener failure (e.g. port already bound) back
	// to this function; buffer 2 and at most one send per listener, so a serving
	// goroutine never blocks even if nobody is receiving anymore. Each exits
	// when ListenAndServe returns (on failure, or when Shutdown below closes
	// the server) and is waited on by the deferred workers.Wait.
	// why: a failed listen used to be only logged, leaving the process alive
	// with every background loop running but no HTTP server at all.
	serveErr := make(chan error, 2)
	workers.Go(func() {
		logger.Info("raymontool listening", "addr", listenAddr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	})
	agentSrv := newHTTPListener(agentAddr, lib.PanicRecovery(agents))
	agentSrv.TLSConfig = identity.TLSConfig()
	// note: a report may carry several megabytes of snapshots over a slow link.
	agentSrv.ReadTimeout = time.Minute
	agentSrv.WriteTimeout = time.Minute
	workers.Go(func() {
		logger.Info("agent listener", "addr", agentAddr)
		if err := agentSrv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	})

	select {
	case <-ctx.Done():
	case err := <-serveErr:
		// note: the other listener is still serving and is closed here.
		// why: the deferred workers.Wait would otherwise block forever on it.
		return errors.Join(fmt.Errorf("http server: %w", err), agentSrv.Close(), httpSrv.Close())
	}
	logger.Info("shutting down")
	shutdownCtx, cancel := newShutdownContext()
	defer cancel()
	return errors.Join(agentSrv.Shutdown(shutdownCtx), httpSrv.Shutdown(shutdownCtx))
}

// newHTTPListener builds the http.Server runServer serves with.
//
// note: pure constructor; the read/idle timeouts are the slow-client limits.
// why: extracted so the limits are assertable (they cannot be observed
// otherwise without waiting out real 5s/10s/60s timers).
func newHTTPListener(listenAddr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      httpserver.DefaultWriteTimeout,
		IdleTimeout:       60 * time.Second,
	}
}

// newShutdownContext bounds the graceful HTTP shutdown to five seconds.
//
// note: derived from context.Background, not the already-cancelled run ctx.
// why: the run ctx is what triggered shutdown; deriving from it would give
// in-flight requests no grace period at all. Extracted so the bound is testable.
func newShutdownContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 5*time.Second)
}

// newHealthcheckClient returns the client runHealthcheck probes with.
//
// note: three-second total timeout.
// why: Docker's HEALTHCHECK must answer quickly rather than hang on a wedged
// server. Extracted so the bound is testable.
func newHealthcheckClient() *http.Client {
	return &http.Client{Timeout: 3 * time.Second}
}

// ingestLoop rescans the collector's output directory hourly, matching the
// collector's own timer cadence. InsertReading is idempotent, so overlap
// with the collector's own write is harmless.
func ingestLoop(ctx context.Context, db *store.DB) {
	ticks, stop := newTicker(ingestInterval)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			runIngestTick(ctx, db)
		}
	}
}

func runIngestTick(ctx context.Context, db *store.DB) {
	purgeExpiredSessions(ctx, db)
	if err := ingest.Scan(db, dataDir); err != nil {
		lib.ReportError(ctx, "ingest failed", err)
	}
	if err := aggregate.Run(db); err != nil {
		lib.ReportError(ctx, "aggregate failed", err)
	}
}

// aggregateLoop recomputes weekly summaries on a weekly cadence, per the
// roadmap ("Aggregation rules run weekly via Go ticker").
func aggregateLoop(ctx context.Context, db *store.DB) {
	ticks, stop := newTicker(aggregateInterval)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			runAggregateTick(ctx, db)
		}
	}
}

func runAggregateTick(ctx context.Context, db *store.DB) {
	if err := aggregate.Run(db); err != nil {
		lib.ReportError(ctx, "aggregate failed", err)
	}
}

// lastRunKeyPrefix prefixes the settings-table keys that persist, per
// schedule kind, the due date (UTC, "2006-01-02") of the last period that was
// started.
//
// note: persisted in the settings table, not memory.
// why: an in-memory marker is lost on restart, so a restart inside the due
// minute either skipped the period or, right after a run, repeated it.
const lastRunKeyPrefix = "last_run_"

// selfTestCatchUpWindow is how long after 02:00 UTC a missed daily self-test
// may still be started.
//
// note: six hours.
// why: long enough to survive a restart/upgrade or a stalled tick overnight,
// short enough that the disk-heavy test never starts in the middle of the day
// on a restart (a disk opted in to a nightly test did not agree to a noon one).
const selfTestCatchUpWindow = 6 * time.Hour

// backupScheduler replaces scripts/install-backup-cron.sh's crontab
// entries (0 3 * * * daily, 0 3 * * 0 weekly, 0 4 1 * * monthly) on a plain
// time.Ticker — one less moving part deployed outside the app itself. It
// checks every minute whether the latest scheduled instant of each kind has
// been served yet (persisted in the settings table), so a restart or a
// stalled tick that missed the exact minute still runs the period once
// (catch-up), and a restart right after a run does not repeat it.
func backupScheduler(ctx context.Context, db *store.DB) {
	ticks, stop := newTicker(scheduleInterval)
	defer stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticks:
			processBackupScheduleTick(ctx, db, now.UTC())
		}
	}
}

func processBackupScheduleTick(ctx context.Context, db *store.DB, now time.Time) {
	for _, kind := range []string{"daily", "weekly", "monthly"} {
		runBackupIfDue(db, kind, now, func(k string) { runBackupNow(ctx, db, k) })
	}
}

// latestBackupDue returns the most recent scheduled instant of kind at or
// before now (UTC): daily 03:00, weekly Sunday 03:00, monthly the 1st 04:00.
//
// note: pure function of (kind, now); any other kind is treated as daily.
// why: "due" is defined as "the latest scheduled instant has not been served
// yet", which makes catch-up and boundary behaviour a property of one value.
func latestBackupDue(kind string, now time.Time) time.Time {
	now = now.UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 3, 0, 0, 0, time.UTC)
	switch kind {
	case "weekly":
		due := day.AddDate(0, 0, -int(now.Weekday()))
		if due.After(now) {
			due = due.AddDate(0, 0, -7)
		}
		return due
	case "monthly":
		due := time.Date(now.Year(), now.Month(), 1, 4, 0, 0, 0, time.UTC)
		if due.After(now) {
			due = time.Date(now.Year(), now.Month()-1, 1, 4, 0, 0, 0, time.UTC)
		}
		return due
	default:
		if day.After(now) {
			day = day.AddDate(0, 0, -1)
		}
		return day
	}
}

// markPeriod records that the period due on dueDate was started for key.
//
// note: written BEFORE the work runs; if it cannot be written the work is
// skipped and the failure reported.
// why: at-most-once per period (same as cron) — a failing backup must not be
// retried every minute, and without a persisted marker a skip-free run would
// repeat every minute.
func markPeriod(ctx context.Context, db *store.DB, key, dueDate string) bool {
	if err := db.SetSetting(lastRunKeyPrefix+key, dueDate); err != nil {
		logger.Error("scheduler: persist last run", "key", key, "err", err)
		lib.ReportError(ctx, "scheduler: persist last run", err)
		return false
	}
	return true
}

// periodServed reports whether the period due on dueDate (or a later one)
// was already started.
//
// note: ISO dates compare lexically, so ">=" is a date comparison.
// why: ">=" instead of "==" so a backwards clock step cannot re-run a period.
//
// note: a read error counts as "served".
// why: failing safe means skipping one period rather than re-running every
// minute while the settings table is unreadable.
func periodServed(db *store.DB, key, dueDate string) bool {
	last, err := db.GetSetting(lastRunKeyPrefix+key, "")
	if err != nil {
		logger.Error("scheduler: read last run", "key", key, "err", err)
		return true
	}
	return last >= dueDate
}

// runBackupIfDue runs runFn for kind when its latest scheduled instant has not been served yet.
//
// note: fresh databases (no marker) run each kind once at first start.
// why: a backup right after install is harmless and is better than none
// until the first scheduled instant.
func runBackupIfDue(db *store.DB, kind string, now time.Time, runFn func(kind string)) {
	dueDate := latestBackupDue(kind, now).Format("2006-01-02")
	if periodServed(db, "backup_"+kind, dueDate) {
		return
	}
	if !markPeriod(context.Background(), db, "backup_"+kind, dueDate) {
		return
	}
	runFn(kind)
}

// runBackupNow runs one backup.Run call, looking up that kind's retention
// from settings (same source the settings page reads/writes) — logged and
// logged on failure, never fatal to the scheduler loop or the
// caller (also used by the /backups page's on-demand "back up now" button).
func runBackupNow(ctx context.Context, db *store.DB, kind string) {
	settingKey, def := backup.RetentionSetting(kind)
	retention, err := db.GetIntSetting(settingKey, def)
	if err != nil {
		logger.Error("backup: get retention setting", "kind", kind, "err", err)
		retention = def
	}
	path, err := backup.Run(db, kind, retention)
	if err != nil {
		logger.Error("backup failed", "kind", kind, "err", err)
		lib.ReportError(ctx, "backup failed", err)
		return
	}
	logger.Info("backup wrote", "kind", kind, "path", path)
}

// dailySelfTestScheduler enqueues a "test_short" action once a day for
// every disk with daily_selftest_enabled set (see
// store.SetDailySelfTestEnabled) — opt-in per disk, off by default, since
// unconditionally scheduling a self-test for every disk isn't this app's
// call to make (some arrays already run their own testing schedule via
// the offline-auto toggle, which this would just duplicate or interfere
// with). Same persisted once-per-day marker as backupScheduler, with a
// bounded catch-up window (see selfTestCatchUpWindow).
const (
	dailySelfTestHour = 2 // 02:00 UTC — before backup's 03:00/04:00 daily/monthly runs, so the two don't compete for the same disk I/O window
)

func dailySelfTestScheduler(ctx context.Context, db *store.DB) {
	ticks, stop := newTicker(scheduleInterval)
	defer stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticks:
			processDailySelfTestTick(ctx, db, now.UTC())
		}
	}
}

func processDailySelfTestTick(ctx context.Context, db *store.DB, now time.Time) {
	if checkDailySelfTestDue(ctx, db, now) {
		runDailySelfTests(ctx, db)
	}
}

// checkDailySelfTestDue reports whether today's self-test should start now and, if so, records it.
//
// note: due when 02:00 UTC has passed, less than selfTestCatchUpWindow ago,
// and today's marker is not set.
// why: extracted for clock boundary unit testing; see selfTestCatchUpWindow.
func checkDailySelfTestDue(ctx context.Context, db *store.DB, now time.Time) bool {
	due := time.Date(now.Year(), now.Month(), now.Day(), dailySelfTestHour, 0, 0, 0, time.UTC)
	if now.Before(due) || now.Sub(due) >= selfTestCatchUpWindow {
		return false
	}
	dueDate := due.Format("2006-01-02")
	if periodServed(db, "selftest_daily", dueDate) {
		return false
	}
	return markPeriod(ctx, db, "selftest_daily", dueDate)
}

// runDailySelfTests enqueues one test_short action per opted-in disk —
// skipping any disk that already has a self-test genuinely in progress
// (see store.GetActiveSelfTest) rather than letting the enqueue succeed
// and the collector's own smartctl invocation fail with "Can't start
// self-test without aborting current test" on its next tick. A skipped
// disk just gets picked up on tomorrow's run instead.
//
// Also skipped: a disk that still has a self-test action waiting, and a remote
// disk whose system is offline. Both would pile up one action a day and run
// them back to back once the machine returns.
func runDailySelfTests(ctx context.Context, db *store.DB) {
	diskIDs, err := db.ListDailySelfTestDiskIDs()
	if err != nil {
		logger.Error("daily self-test: list opted-in disks", "err", err)
		lib.ReportError(ctx, "daily self-test: list opted-in disks", err)
		return
	}
	// note: on failure online stays empty, so no remote disk is scheduled.
	online := map[int64]bool{}
	systems, err := db.ListSystems()
	if err != nil {
		logger.Error("daily self-test: list systems", "err", err)
		lib.ReportError(ctx, "daily self-test: list systems", err)
	}
	for _, system := range systems {
		online[system.ID] = fleet.Online(system.LastSeen, time.Now().Unix())
	}
	for _, diskID := range diskIDs {
		if fleet.IsRemote(diskID) && !online[fleet.SystemID(diskID)] {
			logger.Info("daily self-test: skipped, system offline", "disk", diskID)
			continue
		}
		disk, err := db.GetDisk(diskID)
		if err != nil {
			logger.Error("daily self-test: get disk", "disk", diskID, "err", err)
			continue
		}
		pending, err := db.ListPendingActions(diskID)
		if err != nil {
			logger.Error("daily self-test: list pending actions", "disk", diskID, "err", err)
			continue
		}
		if slices.ContainsFunc(pending, func(a store.PendingAction) bool { return strings.HasPrefix(a.Action, "test_") }) {
			logger.Info("daily self-test: skipped, test action already pending", "disk", diskID)
			continue
		}
		active, err := db.GetActiveSelfTest(disk.ID)
		if err != nil {
			logger.Error("daily self-test: get active self-test", "disk", diskID, "err", err)
			continue
		}
		if active != nil {
			logger.Info("daily self-test: skipped, test already running", "disk", diskID, "status", active.Status, "remaining_percent", active.RemainingPercent)
			continue
		}
		if err := db.EnqueueAction(diskID, "test_short", time.Now().Unix()); err != nil {
			logger.Error("daily self-test: enqueue", "disk", diskID, "err", err)
			continue
		}
		logger.Info("daily self-test: enqueued", "disk", diskID)
	}
}

// runHealthcheck is invoked by Docker's HEALTHCHECK (exec form, no shell
// available on scratch). Exit 0 = healthy, matching Docker's convention.
func runHealthcheck() int {
	client := newHealthcheckClient()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://localhost"+addr+"/healthz", nil)
	if err != nil {
		logger.Error("healthcheck", "err", err)
		return 1
	}
	resp, err := client.Do(req)
	if err != nil {
		logger.Error("healthcheck", "err", err)
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		logger.Error("healthcheck", "status", resp.StatusCode)
		return 1
	}
	return 0
}

// runBackup writes a consistent, defragmented single-file snapshot of the
// live DB to destPath using SQLite's own VACUUM INTO — safe to run against
// a WAL-mode DB while raymontool is still writing to it, no need to stop
// the server first.
func runBackup(destPath string) int {
	db, err := openReadOnly(dbPath)
	if err != nil {
		logger.Error("backup open store", "err", err)
		return 1
	}
	defer func() { _ = db.Close() }()

	if _, err := db.ExecContext(context.Background(), `VACUUM INTO ?`, destPath); err != nil {
		logger.Error("backup vacuum into", "dest", destPath, "err", err)
		return 1
	}
	logger.Info("backup wrote", "dest", destPath)
	return 0
}

func runIngestAndAggregate(ctx context.Context, db *store.DB) {
	if err := ingest.Scan(db, dataDir); err != nil {
		lib.ReportError(ctx, "ingest failed", err)
	}
	if err := aggregate.Run(db); err != nil {
		lib.ReportError(ctx, "aggregate failed", err)
	}
}

// purgeExpiredSessions deletes sessions past their expiry.
//
// note: runs on the hourly ingest tick; failures are reported, never fatal.
// why: SessionValid and CreateSession only sweep opportunistically, so a
// session whose cookie never comes back would otherwise stay in the DB (and
// every backup) indefinitely.
func purgeExpiredSessions(ctx context.Context, db *store.DB) {
	if err := db.PurgeExpiredSessions(time.Now().Unix()); err != nil {
		lib.ReportError(ctx, "purge expired sessions", err)
	}
}
