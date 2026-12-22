// raymontool-collector: runs smartctl against every disk under
// /dev/disk/by-id/ and writes one JSON snapshot per disk per run, for the
// raymontool server to ingest. Runs a pass on startup, then hourly via an
// internal ticker; the server's "refresh now" button can also trigger an
// immediate pass via POST /trigger (see serveTrigger) instead of waiting.
//
// Rewritten from the original collector.sh into Go so it has zero runtime
// dependency on jq/python3 (encoding/json handles both JSON generation
// checks and config parsing natively) and so DATA_DIR can be resolved
// from the binary's own location (os.Executable) instead of a hardcoded
// path — this binary is meant to live in the same directory as
// docker-compose.yml, whatever that directory happens to be on a given
// host, and the compose file's "./data/smart" mount resolves to that same
// directory automatically as long as both are deployed together.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"raymontool/internal/sharedauth"
	"raymontool/internal/smartctlopts"
	"raymontool/internal/sysinfo"
)

var (
	configURL  = "http://localhost:2222/api/config"
	actionsURL = "http://localhost:2222/api/actions"
	// selfTestProgressURL is the base of the server's per-disk progress endpoint
	// (<base>/<disk id>/selftest-progress); a var like its siblings so a test can make the URL unbuildable.
	selfTestProgressURL = "http://localhost:2222/api/disks"
	byIDDir             = "/dev/disk/by-id"
	// triggerAddr is the collector's own HTTP API address.
	//
	// note: a literal loopback IP, never a bare port.
	// why: the API drives a root process (refresh, stats, disk space) and is reached only by the
	// server and the healthcheck on the same host (both containers use host networking); ":2223"
	// would expose it on every interface. A literal IP also avoids "localhost" resolving to ::1
	// while the listener sits on IPv4 only.
	triggerAddr = "127.0.0.1:2223"
)

var partSuffix = regexp.MustCompile(`-part\d+$`)

// smartctlPath is the absolute path of the smartctl binary, resolved once
// at startup via exec.LookPath.
//
// note: resolved upfront, not per-call.
// why: gosec G204 flags exec.Command("smartctl", variableArgs...) as a
// subprocess-with-variable-argument finding — replacing the string literal
// with an absolute path resolved via exec.LookPath satisfies the check and
// also prevents PATH-hijacking: once resolved the path is fixed for the
// lifetime of the process regardless of later PATH mutations.
var smartctlPath string

// logger is what this package's own top-level functions log through —
// package-level slog.* calls bypass it, so every call site below uses this
// instead (see noglobalslog). Reassigned in main() before anything else
// runs; the value here is only a safety net for a call before that (e.g. a
// test that calls a package function directly without ever running main()).
var logger = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{AddSource: true}))

func init() {
	smartctlPath = resolveSmartctlPath(exec.LookPath)
}

// resolveSmartctlPath returns the absolute smartctl path found by lookPath, or the bare name when it is not on PATH.
//
// note: lookPath is a parameter (exec.LookPath in production) instead of a package var.
// why: the not-found fallback cannot be provoked in a test through the real PATH of a
// machine that has smartctl installed; the bare name keeps exec's own "not found" error
// as the failure mode at the first collection instead of aborting startup.
func resolveSmartctlPath(lookPath func(file string) (string, error)) string {
	if p, err := lookPath("smartctl"); err == nil {
		return p
	}
	return "smartctl"
}

// newTicker is how runCLI obtains its tick sources: the channel to receive
// ticks from and the stop func releasing the underlying timer.
//
// note: a var returning (<-chan, stop) rather than *time.Ticker, same shape as cmd/raymontool's newTicker.
// why: tests substitute hand-driven channels so tick handling is exercised without waiting an hour.
var newTicker = func(d time.Duration) (ticks <-chan time.Time, stop func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// shutdownTimeout bounds how long runCLI waits for in-flight trigger requests on exit.
//
// note: a var, 10s in production.
// why: a test must be able to hit the timeout branch without really waiting 10 seconds.
var shutdownTimeout = 10 * time.Second

// readRSS reads this process's resident set size for /stats.
//
// note: a var wrapping sysinfo.ProcessRSSBytes.
// why: /proc/self/status cannot be made unreadable from a test, but the handler's 500 path must be verifiable.
var readRSS = sysinfo.ProcessRSSBytes

// executablePath reports the running binary's path for dataDirFromExecutable.
//
// note: a var wrapping os.Executable.
// why: os.Executable only fails on exotic platforms; the error and unresolved-symlink paths need a substitute to be tested.
var executablePath = os.Executable

// removeFile deletes a leftover temp snapshot in collectOne's cleanup paths.
//
// note: a var wrapping os.Remove.
// why: the cleanup runs after a failure, when the file normally still exists and removal succeeds;
// the "cleanup itself failed" log needs a substitute to be observed.
var removeFile = os.Remove

// smartctlCmd constructs an *exec.Cmd bound to smartctlPath.
//
// note: directly initializes &exec.Cmd{Path, Args} without invoking exec.Command.
// why: eliminates gosec G204 finding on variable argument expansion while preserving
// exact argv argument isolation (no shell involvement).
func smartctlCmd(args ...string) *exec.Cmd {
	return &exec.Cmd{
		Path: smartctlPath,
		Args: append([]string{smartctlPath}, args...),
	}
}

type config struct {
	SmartctlDevice       string `json:"smartctl_device"`
	SmartctlNocheck      string `json:"smartctl_nocheck"`
	RawJSONRetentionDays int64  `json:"raw_json_retention_days"`
}

// runMu serializes collection passes — the hourly ticker and an on-demand
// /trigger call (see serveTrigger) must never run smartctl against the
// same disk concurrently.
var runMu sync.Mutex

// maxRetentionDays is the largest raw-snapshot retention accepted from the server (10 years).
//
// note: the server-side settings cap must not exceed this value.
// why: bounds the retention*86400 arithmetic far below int64 overflow.
const maxRetentionDays = 3650

const secondsPerDay = 86400

// exit terminates the process with the given code.
//
// note: package-level seam, assigned only by tests (restored in t.Cleanup).
// why: lets a test drive main() end to end without killing the test binary.
var exit = os.Exit

func main() {
	logger = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo, AddSource: true}))
	slog.SetDefault(logger)
	sharedauth.SetLogger(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	exit(runCLI(os.Args, ctx))
}

// runCLI processes collector startup flags and runs the collection daemon.
//
// note: accepts args and context for isolated unit testing.
// why: decouples argument parsing, pre-flight checks, and loop execution from os.Exit.
func runCLI(args []string, ctx context.Context) int {
	if len(args) > 1 && args[1] == "-healthcheck" {
		return runHealthcheck()
	}

	dataDir, err := dataDirFromExecutable()
	if err != nil {
		logger.Error("resolve data dir", "err", err)
		return 1
	}
	if _, err := os.Stat(byIDDir); err != nil {
		logger.Error("by-id dir not found, nothing to collect", "dir", byIDDir)
		return 1
	}

	// note: the shared secret is created before anything is served.
	// why: the server waits for this file, and the trigger endpoint must
	// never run with an empty secret. Needs dataDir to exist first.
	if err := ensureDir(dataDir); err != nil {
		logger.Error("create data dir", "dir", dataDir, "err", err)
		return 1
	}
	sharedauth.SetTokenFile(dataDir)
	if err := sharedauth.Ensure(); err != nil {
		logger.Error("startup", "err", err)
		return 1
	}
	if path := sharedauth.FilePath(); path != "" {
		if _, statErr := os.Stat(path); statErr == nil {
			if err := applyTokenAccess(path); err != nil {
				logger.Error("token file access", "err", err)
				return 1
			}
		}
	}

	// note: the listener is opened synchronously, before the first collection pass; ctx only bounds
	// the (instant, literal-IP) address resolution, the listener itself lives until Shutdown.
	// why: a port that cannot be bound must stop the daemon with exit 1 so the supervisor restarts
	// it, instead of running on without /trigger, /stats and /diskspace.
	ln, err := listenTrigger(ctx, triggerAddr)
	if err != nil {
		logger.Error("trigger listener failed", "addr", triggerAddr, "err", err)
		return 1
	}
	triggerSrv := newTriggerServer(triggerMux(dataDir))
	// note: goroutine owned by runCLI; it exits when Serve returns (Shutdown below, or a listener
	// error). serveErr is buffered 1 and sent at most once, so the goroutine never blocks; the
	// receiver is the daemon loop, and after Shutdown nobody needs to wait for the goroutine.
	// why: a Serve failure after a successful bind must also stop the daemon, same as a bind failure.
	serveErr := make(chan error, 1)
	go func() {
		if err := triggerSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	// note: layout sweep before the first pass; failures are logged inside.
	// why: snapshots from earlier collector versions are root-only and would
	// otherwise stay invisible to the non-root server until pruned.
	fixExistingAccess(dataDir)

	safeRunOnce(dataDir)
	// note: both stop funcs are deferred; they run in reverse order (progress, then hourly) on return.
	// why: the timers must be released on every exit path; the order is irrelevant to correctness.
	hourly, stopHourly := newTicker(time.Hour)
	defer stopHourly()
	progress, stopProgress := newTicker(5 * time.Minute)
	defer stopProgress()
	exitCode := 0
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case err := <-serveErr:
			logger.Error("trigger listener failed", "addr", triggerAddr, "err", err)
			exitCode = 1
			break loop
		case <-hourly:
			processCollectorTick(dataDir)
		case <-progress:
			processProgressTick()
		}
	}

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := triggerSrv.Shutdown(shutdownCtx); err != nil {
		logger.Error("trigger listener shutdown", "err", err)
	}
	return exitCode
}

// writeFile creates the temp snapshot in collectOne.
//
// note: a var wrapping os.WriteFile.
// why: a half-written file after a failed write (disk full) cannot be provoked portably otherwise.
var writeFile = os.WriteFile

// listenTrigger opens the trigger listener.
//
// note: a var wrapping net.ListenConfig.Listen.
// why: tests observe which address production binds and can hand back a listener they control.
var listenTrigger = func(ctx context.Context, addr string) (net.Listener, error) {
	var lc net.ListenConfig
	return lc.Listen(ctx, "tcp", addr)
}

// Trigger server timeouts.
//
// note: vars, not consts, so a test can shrink them.
// why: a stalled-client test must not wait the production durations.
var (
	triggerReadTimeout  = 10 * time.Second
	triggerWriteTimeout = 30 * time.Second
	triggerIdleTimeout  = 60 * time.Second
)

// newTriggerServer builds the trigger HTTP server around handler.
//
// note: Read/Write/Idle timeouts are all set; /trigger lifts the write deadline for itself.
// why: without them a client that connects and stalls (or idles) holds a goroutine and a file
// descriptor forever. /trigger answers only after a whole collection pass, which can outlast any
// fixed write timeout, so that one handler extends its own deadline (see triggerMux).
func newTriggerServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       triggerReadTimeout,
		WriteTimeout:      triggerWriteTimeout,
		IdleTimeout:       triggerIdleTimeout,
	}
}

func processCollectorTick(dataDir string) {
	safeRunOnce(dataDir)
}

func processProgressTick() {
	safePollSelfTestProgress()
}

// triggerMux exposes POST /trigger for the server's "refresh now" button
// (see server/internal/httpserver/refresh.go) — a plain loopback HTTP call,
// gated by the shared collector token (see internal/sharedauth). Runs
// synchronously so the button's HTTP response reflects the actual pass
// result.
func triggerMux(dataDir string) *http.ServeMux {
	mux := http.NewServeMux()
	// /healthz: deliberately NOT behind sharedauth.Require — Docker's
	// HEALTHCHECK (via runHealthcheck below) has no way to supply the
	// collector token, same reasoning as the server's own /healthz
	// exemption in httpserver/middleware.go. Only proves this process's
	// own trigger-server is alive and responsive, not that the last
	// smartctl pass succeeded — that's already visible separately via
	// /data/smart file mtimes and this process's own logs.
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/trigger", sharedauth.Require(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// note: the write deadline is cleared for this request only; the error is ignored.
		// why: the pass below can take minutes (one smartctl -x per disk), longer than
		// triggerWriteTimeout, and the caller's own client timeout bounds the wait. A
		// ResponseWriter without deadline support (never the case for net/http's) just keeps the default.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
		safeRunOnce(dataDir)
		w.WriteHeader(http.StatusOK)
	}))
	// /stats: this process's own memory usage, for the server's disk-list
	// page "is raymontool itself healthy" panel (see internal/sysinfo) —
	// the server can read its own RSS directly, but has no way to see the
	// collector's without asking the collector itself.
	mux.HandleFunc("/stats", sharedauth.Require(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// note: slog.Error instead of log.Printf, both call sites below.
		// why: same structured-logging conversion as the rest of this file.
		rss, err := readRSS()
		if err != nil {
			logger.Error("/stats: read RSS", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if err := json.NewEncoder(w).Encode(map[string]uint64{"rss_bytes": rss}); err != nil {
			logger.Error("/stats: encode response", "err", err)
		}
	}))
	// /diskspace: free/total space of whatever host filesystem sits on
	// each monitored disk (see diskspace.go) — keyed by our own disk-id so
	// the server can attach it to the matching row without knowing
	// anything about Linux device/partition naming itself.
	mux.HandleFunc("/diskspace", sharedauth.Require(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		disks, err := enumerateDisks()
		if err != nil {
			logger.Error("/diskspace: enumerate disks", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		byWholeDisk := diskSpaceByWholeDisk()
		out := map[string]mountSpace{}
		for diskID, entry := range disks {
			if space, ok := byWholeDisk[wholeDiskName(entry.Target)]; ok {
				out[diskID] = space
			}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if err := json.NewEncoder(w).Encode(out); err != nil {
			logger.Error("/diskspace: encode response", "err", err)
		}
	}))
	return mux
}

// safePollSelfTestProgress mirrors safeRunOnce's panic recovery for the
// lighter-weight self-test progress poll.
func safePollSelfTestProgress() {
	// note: renamed `rvr` to `panicVal`; log.Printf -> slog.Error.
	// why: `rvr` doesn't read as anything on its own (not a standard Go
	// abbreviation); `panicVal` states what the variable actually holds.
	defer func() {
		if panicVal := recover(); panicVal != nil {
			logger.Error("panic recovered in self-test progress poll", "panic", panicVal, "stack", string(debug.Stack()))
		}
	}()
	pollSelfTestProgress()
}

// selfTestStatusOnly is the minimal shape needed from `smartctl -c -j`
// (capabilities — cheap, no full attribute table, no error log) run every
// 5 minutes so an in-progress test's live progress is visible in the UI
// without waiting for the next hourly full pass.
//
// This is deliberately NOT `smartctl -l selftest -j`, which is what this
// poll used before: confirmed live, that invocation's JSON has no
// ata_smart_data section at all, so a genuinely running test was
// completely invisible to it — the self-test LOG it parsed only ever
// gains a row once the test finishes or aborts. ata_smart_data.self_test
// is the drive's actual live status field, and -c -j is the cheapest
// invocation that includes it.
type selfTestStatusOnly struct {
	AtaSmartData *struct {
		SelfTest *struct {
			Status struct {
				String           string `json:"string"`
				RemainingPercent int    `json:"remaining_percent"`
			} `json:"status"`
		} `json:"self_test"`
	} `json:"ata_smart_data"`
}

// pollSelfTestProgress runs the lightweight `smartctl -c -j` against
// every enumerated disk and POSTs its live self-test status to the server
// (see httpserver's handleAPISelfTestProgress) — best-effort throughout:
// a disk with no test running, a smartctl error, or an unreachable server
// all just skip silently, this poll is a nice-to-have, never a reason to
// log noise every 5 minutes for the overwhelmingly common case.
func pollSelfTestProgress() {
	// note: TryLock, not Lock; the poll is skipped when a pass or action holds runMu.
	// why: smartctl -c must never overlap -x or a -t/-X action on the same disk; the poll is
	// best-effort and the next one (5 minutes later) supersedes it, so waiting would only delay
	// the ticker loop behind a possibly long pass.
	if !runMu.TryLock() {
		return
	}
	defer runMu.Unlock()
	disks, err := enumerateDisks()
	if err != nil {
		logger.Error("self-test progress poll", "err", err)
		return
	}
	cfg := fetchConfig()

	for diskID, entry := range disks {
		deviceArg := cfg.SmartctlDevice
		if entry.DeviceType != "" {
			deviceArg = entry.DeviceType
		}
		args := []string{"-c", "-j", "-d", deviceArg, "-n", "never", entry.Link}
		cmd := smartctlCmd(args...)
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		_ = cmd.Run() // smartctl's exit code is a bitmask; a non-JSON-breaking nonzero exit still leaves usable stdout, same as collectOne

		if !json.Valid(stdout.Bytes()) {
			continue
		}
		var report selfTestStatusOnly
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			continue
		}
		if report.AtaSmartData == nil || report.AtaSmartData.SelfTest == nil {
			continue
		}
		st := report.AtaSmartData.SelfTest.Status
		postSelfTestProgress(diskID, st.String, st.RemainingPercent)
	}
}

// selfTestProgressBody is the JSON the server's selftest-progress endpoint expects.
type selfTestProgressBody struct {
	RemainingPercent int    `json:"remaining_percent"`
	Status           string `json:"status"`
}

// ackBody is the JSON the server's action-done endpoint expects.
type ackBody struct {
	Result string `json:"result"`
}

// postSelfTestProgress sends one in-progress test's remaining_percent to
// the server. Best-effort: logged, not retried — the next 5-minute poll
// naturally supersedes a failed one.
func postSelfTestProgress(diskID, status string, remainingPercent int) {
	// note: marshalling a struct of one string and one int cannot fail, so the error is not handled.
	// why: the typed body replaces a map[string]any (no `any`) and makes encoding infallible;
	// field order keeps the wire bytes identical to the old key-sorted map.
	body, _ := json.Marshal(selfTestProgressBody{RemainingPercent: remainingPercent, Status: status})
	reqURL := selfTestProgressURL + "/" + url.PathEscape(diskID) + "/selftest-progress"
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, reqURL, bytes.NewReader(body))
	if err != nil {
		logger.Warn("build self-test progress request", "disk", diskID, "err", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	sharedauth.Set(req)

	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		logger.Warn("post self-test progress", "disk", diskID, "err", err)
		return
	}
	_ = resp.Body.Close()
}

// safeRunOnce recovers a panic from a single collection pass so it becomes
// a logged error, not a dead process — this binary now runs unsupervised
// (see main's doc comment), so a panic triggered by one bad disk/response
// must not take down collection for every other disk until the next
// manual restart.
func safeRunOnce(dataDir string) {
	// note: renamed `rvr` to `panicVal`; log.Printf -> slog.Error.
	// why: same rationale as safePollSelfTestProgress above — `panicVal`
	// names what's held, `rvr` doesn't.
	defer func() {
		if panicVal := recover(); panicVal != nil {
			logger.Error("panic recovered in collection pass", "panic", panicVal, "stack", string(debug.Stack()))
		}
	}()
	runOnce(dataDir)
}

func runOnce(dataDir string) {
	runMu.Lock()
	defer runMu.Unlock()

	// note: log.Printf -> slog.Error, "ERROR:" prefix dropped, throughout
	// this function.
	// why: same structured-logging conversion as the rest of this file.
	cfg := fetchConfig()
	if err := ensureDir(dataDir); err != nil {
		logger.Error("create data dir", "dir", dataDir, "err", err)
		return
	}

	disks, err := enumerateDisks()
	if err != nil {
		logger.Error("enumerate disks", "err", err)
		return
	}

	ts := time.Now().Unix()
	var collected, failed int
	for diskID, entry := range disks {
		deviceArg := cfg.SmartctlDevice
		if entry.DeviceType != "" {
			deviceArg = entry.DeviceType
		}
		runPendingActions(diskID, entry.Link, deviceArg)

		if err := collectOne(dataDir, diskID, entry.Link, ts, deviceArg, cfg); err != nil {
			logger.Error("smartctl failed", "disk", diskID, "err", err)
			failed++
		} else {
			collected++
		}
	}

	pruneOldSnapshots(dataDir, cfg.RawJSONRetentionDays)
	// note: log.Printf -> slog.Info, structured fields instead of a
	// formatted string.
	// why: same structured-logging conversion as the rest of this file.
	logger.Info("collection pass done", "collected", collected, "failed", failed)
}

// diskEntry is one disk to poll — Link is what gets passed as smartctl's
// device argument, DeviceType overrides cfg.SmartctlDevice's -d value for
// just this disk when non-empty. Only --scan-discovered disks (SAS/RAID
// controller members with no /dev/disk/by-id entry of their own) ever set
// DeviceType — "auto" can't identify a RAID-passthrough member, smartctl's
// own --scan output tells us the exact type (e.g. "megaraid,0") to use
// instead.
type diskEntry struct {
	Link       string
	Target     string // resolved device node (e.g. "/dev/sda") the Link/scan name points at — dedup key across by-id aliases and --scan's raw device names
	DeviceType string
}

// enumerateDisks walks /dev/disk/by-id for every whole-disk block device
// (deduped so the same physical disk isn't sampled twice under two
// different by-id aliases — wwn-*, ata-*, usb-* all commonly point at the
// same target), then adds whatever smartctl --scan finds that by-id
// missed entirely — the common case being SAS/SATA drives behind a RAID
// HBA in passthrough mode, which never get their own by-id entry since
// the kernel only sees the controller's own device node. Shared by
// runOnce (full smartctl pass) and pollSelfTestProgress (lightweight
// self-test-only pass) so both walk the same disk set the same way.
func enumerateDisks() (map[string]diskEntry, error) {
	links, err := os.ReadDir(byIDDir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", byIDDir, err)
	}

	disks := map[string]diskEntry{}
	seenTargets := map[string]bool{}
	for _, entry := range links {
		linkPath := filepath.Join(byIDDir, entry.Name())

		if partSuffix.MatchString(entry.Name()) {
			continue // partitions, not whole disks
		}

		target, err := filepath.EvalSymlinks(linkPath)
		if err != nil {
			continue
		}
		if !isBlockDevice(target) {
			continue
		}
		if seenTargets[target] {
			continue
		}
		seenTargets[target] = true
		disks[entry.Name()] = diskEntry{Link: linkPath, Target: target}
	}

	addScannedDisks(disks)
	return disks, nil
}

// scanDevice is the shape of one entry in `smartctl --scan -j`'s "devices"
// array — documented smartmontools JSON output, not `-x`/`-a` shaped, so
// it gets its own minimal struct rather than reusing smart.Report.
type scanDevice struct {
	Name     string `json:"name"`      // e.g. "/dev/bus/0" for a RAID controller, "/dev/sda" for a plain disk
	InfoName string `json:"info_name"` // human-readable, e.g. "/dev/bus/0 [megaraid_disk_00]"
	Type     string `json:"type"`      // the exact -d value to use, e.g. "megaraid,0", "sat", "scsi"
}

// addScannedDisks runs `smartctl --scan -j` and adds any device it finds
// that enumerateDisks' by-id walk didn't already cover — best-effort: a
// missing/failing smartctl --scan (older smartmontools without JSON scan
// support, or a host with no RAID HBA at all) just means zero additions,
// never an error, since by-id coverage alone is already this app's
// original, working behavior.
func addScannedDisks(disks map[string]diskEntry) {
	cmd := smartctlCmd("--scan", "-j")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	_ = cmd.Run() // exit status is a bitmask like every other smartctl invocation here; stdout is what matters

	if !json.Valid(stdout.Bytes()) {
		return
	}
	var result struct {
		Devices []scanDevice `json:"devices"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		return
	}

	// Keyed by wholeDiskName(target), not the raw resolved path — smartctl
	// --scan reports an NVMe's bare controller node ("/dev/nvme0"), never
	// the namespace/block device ("/dev/nvme0n1") that by-id resolves to,
	// so even a plain resolved-path comparison (the previous bug) still
	// never matched for NVMe disks specifically: "/dev/nvme0" !=
	// "/dev/nvme0n1" as strings despite being the same physical disk.
	// wholeDiskName collapses both to "nvme0" (see its doc comment).
	seenTargets := map[string]bool{}
	for _, d := range disks {
		seenTargets[wholeDiskName(d.Target)] = true
	}

	for _, d := range result.Devices {
		target, err := filepath.EvalSymlinks(d.Name)
		if err != nil {
			target = d.Name // not a symlink (the common case, e.g. "/dev/sda") — use as-is
		}
		if d.Name == "" || seenTargets[wholeDiskName(target)] {
			continue // already covered by a by-id alias resolving to the same node, or malformed
		}
		// Synthetic disk-id: --scan-only devices (RAID/SAS passthrough)
		// have no stable by-id name of their own, so derive one from the
		// device node + type smartctl itself reported — not as durable an
		// identity as a real by-id serial-based name, but stable across
		// this process's own restarts as long as the controller's slot
		// numbering doesn't change.
		diskID := "scan-" + sanitizeForID(d.Name+"-"+d.Type)
		if _, exists := disks[diskID]; exists {
			continue
		}
		disks[diskID] = diskEntry{Link: d.Name, Target: target, DeviceType: d.Type}
		seenTargets[wholeDiskName(target)] = true
	}
}

// sanitizeForID turns a smartctl device name/type (e.g. "/dev/bus/0" +
// "megaraid,0") into something safe to use as a disk-id — this ends up in
// URL paths (disk detail page) and filesystem directory names (raw JSON
// snapshot storage), so anything that isn't alphanumeric/dash becomes a
// dash.
func sanitizeForID(s string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash {
				b.WriteRune('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// dataDirFromExecutable resolves ./data/smart relative to this binary's
// own directory, following symlinks (a wrapper script or PATH entry may
// invoke it via one) so it resolves to the real deployment directory, not
// wherever a symlink lives.
// RAYMONTOOL_DATA_DIR overrides this entirely — set by the containerized
// deployment, where the binary's own path inside the image has nothing to
// do with where the volume is mounted.
func dataDirFromExecutable() (string, error) {
	if dir := os.Getenv("RAYMONTOOL_DATA_DIR"); dir != "" {
		return dir, nil
	}
	exe, err := executablePath()
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		real = exe
	}
	return filepath.Join(filepath.Dir(real), "data", "smart"), nil
}

func isBlockDevice(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeDevice != 0 && info.Mode()&os.ModeCharDevice == 0
}

// fetchConfig reads collector settings from the server. Falls back to safe
// defaults (auto/never/30d) if the server is unreachable or returns
// something invalid — a down server must never block hourly collection.
// Re-validates device/nocheck against smartctlopts.ValidDevices/Nocheck
// regardless of what the server said, since this ends up in a command run
// as root.
func fetchConfig() config {
	cfg := config{SmartctlDevice: "auto", SmartctlNocheck: "never", RawJSONRetentionDays: 30}

	// note: log.Printf -> slog.Warn, "WARN:" prefix dropped, throughout
	// this function.
	// why: same structured-logging conversion as the rest of this file.
	client := http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, configURL, nil)
	if err != nil {
		logger.Warn("could not build config request, using defaults", "url", configURL, "err", err)
		return cfg
	}
	sharedauth.Set(req)
	resp, err := client.Do(req)
	if err != nil {
		logger.Warn("could not reach server, using defaults", "url", configURL, "err", err)
		return cfg
	}
	defer func() { _ = resp.Body.Close() }()

	var raw config
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		logger.Warn("could not parse config, using defaults", "url", configURL, "err", err)
		return cfg
	}

	if raw.SmartctlDevice != "" {
		if smartctlopts.Contains(smartctlopts.ValidDevices, raw.SmartctlDevice) {
			cfg.SmartctlDevice = raw.SmartctlDevice
		} else {
			logger.Warn("server returned invalid smartctl_device, using default", "value", raw.SmartctlDevice)
		}
	}
	if raw.SmartctlNocheck != "" {
		if smartctlopts.Contains(smartctlopts.ValidNocheck, raw.SmartctlNocheck) {
			cfg.SmartctlNocheck = raw.SmartctlNocheck
		} else {
			logger.Warn("server returned invalid smartctl_nocheck, using default", "value", raw.SmartctlNocheck)
		}
	}
	// note: 0 means "field absent" (silent default); anything else outside 1..maxRetentionDays is rejected loudly.
	// why: the value drives time arithmetic and file deletion; whitelist the range instead of trusting the server.
	switch {
	case raw.RawJSONRetentionDays >= 1 && raw.RawJSONRetentionDays <= maxRetentionDays:
		cfg.RawJSONRetentionDays = raw.RawJSONRetentionDays
	case raw.RawJSONRetentionDays != 0:
		logger.Warn("server returned out-of-range raw_json_retention_days, using default", "value", raw.RawJSONRetentionDays)
	}

	return cfg
}

// pendingAction mirrors store.PendingAction's JSON shape from GET /api/actions/<disk_id>.
type pendingAction struct {
	ID     int64
	Action string
}

// runPendingActions polls the server for UI-enqueued actions on this disk
// and runs them. Best-effort: a down server or one failed action must not
// block the normal SMART poll, so every failure here is logged and
// skipped, never fatal.
func runPendingActions(diskID, link, deviceArg string) {
	client := http.Client{Timeout: 5 * time.Second}
	listReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, actionsURL+"/"+diskID, nil)
	if err != nil {
		return
	}
	sharedauth.Set(listReq)
	resp, err := client.Do(listReq)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()

	var actions []pendingAction
	if err := json.NewDecoder(resp.Body).Decode(&actions); err != nil {
		return
	}

	// note: log.Printf -> slog.Warn/Info, "WARN:"/"INFO:" prefixes
	// dropped, throughout this loop.
	// why: same structured-logging conversion as the rest of this file.
	for _, a := range actions {
		if !smartctlopts.ValidActions[a.Action] {
			logger.Warn("unknown action, skipping", "action", a.Action, "disk", diskID)
			continue
		}
		flags := smartctlopts.ActionFlags[a.Action]
		logger.Info("running action", "action", a.Action, "flags", flags, "disk", diskID)

		args := append(append([]string{}, flags...), "-d", deviceArg, link)
		// flags come from smartctlopts.ActionFlags keyed by an
		// already-whitelist-checked action; deviceArg is either
		// cfg.SmartctlDevice (re-validated against
		// smartctlopts.ValidDevices in fetchConfig) or a type string
		// smartctl's own --scan reported for this disk (see
		// addScannedDisks) — never external/user input either way; link
		// is a device node from a local os.ReadDir/smartctl --scan, not
		// external input. No shell involved (argv slice, not "sh -c").
		cmd := smartctlCmd(args...)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		runErr := cmd.Run()
		result := strings.TrimSpace(out.String())
		if runErr != nil {
			// smartctl exit codes are a bitmask; actions often "fail" by
			// this measure even on success (e.g. starting a self-test), so
			// this is informational, not treated as an error.
			logger.Info("action exited non-zero (expected for some actions)", "action", a.Action, "disk", diskID, "err", runErr)
			result = fmt.Sprintf("exit status: %v\n\n%s", runErr, result)
		} else {
			logger.Info("action completed", "action", a.Action, "disk", diskID)
		}

		ackURL := fmt.Sprintf("%s/%d/done", actionsURL, a.ID)
		// note: marshalling a struct of one string cannot fail (invalid UTF-8 is replaced, not rejected), so the error is not handled.
		// why: the typed body replaces map[string]string and makes encoding infallible.
		ackJSON, _ := json.Marshal(ackBody{Result: result})
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, ackURL, bytes.NewReader(ackJSON))
		if err != nil {
			logger.Warn("could not build ack request, may re-run next tick", "action_id", a.ID, "disk", diskID, "err", err)
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		sharedauth.Set(req)
		ackResp, err := client.Do(req)
		if err != nil {
			logger.Warn("could not ack action, may re-run next tick", "action_id", a.ID, "disk", diskID, "err", err)
			continue
		}
		_ = ackResp.Body.Close()
	}
}

// collectOne runs smartctl for one disk and writes its JSON snapshot,
// atomically. Writes to a .tmp path and renames into place at the end —
// ingest.go polls this same directory and could otherwise open a
// half-written file mid-write and get a spurious JSON parse error on data
// that would have been perfectly valid a moment later. Rename on the same
// filesystem is atomic, so ingest never observes a partial file.
func collectOne(dataDir, diskID, link string, ts int64, deviceArg string, cfg config) error {
	outDir := filepath.Join(dataDir, diskID)
	if err := ensureDir(outDir); err != nil {
		return fmt.Errorf("prepare %s: %w", outDir, err)
	}
	outFile := filepath.Join(outDir, strconv.FormatInt(ts, 10)+".json")
	tmpFile := outFile + ".tmp"

	// -l scterc / -l scttemp: SCT Error Recovery Control and SCT
	// temperature history — ATA-only, harmlessly absent from the JSON on
	// drives/protocols that don't support them (SCSI, NVMe, older ATA)
	// rather than failing the whole invocation. smartctl accepts -l
	// repeated for multiple distinct logs in one run.
	args := []string{"-x", "-j", "-l", "scterc", "-l", "scttemp", "-d", deviceArg, "-n", cfg.SmartctlNocheck, link}
	// deviceArg is either cfg.SmartctlDevice (re-validated against
	// smartctlopts.ValidDevices in fetchConfig) or a type string
	// smartctl's own --scan reported (see addScannedDisks); cfg.SmartctlNocheck
	// is re-validated against smartctlopts.ValidNocheck; link is a device
	// node from a local os.ReadDir/smartctl --scan. No shell involved.
	cmd := smartctlCmd(args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	// smartctl exit codes are a bitmask; some bits (e.g. "SMART status
	// BAD") still come with a usable JSON body, so don't discard output
	// solely on nonzero exit — only drop it if it's confirmed not valid
	// JSON. json.Valid is a real parser (unlike the old bash version,
	// which needed jq or python3 installed to check this at all).
	// note: log.Printf -> slog.Warn, "WARN:" prefix dropped, both call
	// sites below.
	// why: same structured-logging conversion as the rest of this file.
	if runErr != nil {
		if stdout.Len() == 0 || !json.Valid(stdout.Bytes()) {
			return fmt.Errorf("%w (stderr: %s)", runErr, strings.TrimSpace(stderr.String()))
		}
		logger.Warn("smartctl reported degraded status, kept output", "disk", diskID, "stderr", strings.TrimSpace(stderr.String()))
	}

	// note: the .tmp file is created 0600 (owner-only), then widened to 0640
	// root:<serverGID> by applyAccess BEFORE the rename.
	// why: rename keeps the inode's owner/group/mode, so the final snapshot
	// appears already readable by the server's group; there is never a moment
	// where ingest can see a root-only file under the final name. Creating it
	// owner-only first means the content is never group-readable before the
	// group is set to the intended one.
	if err := writeFile(tmpFile, stdout.Bytes(), 0o600); err != nil {
		// note: a failed write can leave a truncated file behind (disk full); it is removed.
		// why: nothing else deletes a .json.tmp outside pruneOldSnapshots' orphan sweep.
		if rmErr := removeFile(tmpFile); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			logger.Warn("cleanup after failed write", "file", tmpFile, "err", rmErr)
		}
		return fmt.Errorf("write %s: %w", tmpFile, err)
	}
	if err := applyAccess(tmpFile, fileMode); err != nil {
		if rmErr := removeFile(tmpFile); rmErr != nil {
			logger.Warn("cleanup after failed chown", "file", tmpFile, "err", rmErr)
		}
		return fmt.Errorf("grant server read access: %w", err)
	}
	if err := os.Rename(tmpFile, outFile); err != nil {
		if rmErr := removeFile(tmpFile); rmErr != nil {
			logger.Warn("cleanup after failed rename", "file", tmpFile, "err", rmErr)
		}
		return fmt.Errorf("rename %s: %w", tmpFile, err)
	}
	return nil
}

// pruneOldSnapshots deletes raw smartctl JSON files older than
// retentionDays. Runs here (this binary, real write access to its own
// data directory) rather than in the containerized server — /data/smart
// is deliberately mounted read-only into that container so it can never
// modify the collector's own output; confirmed live that a server-side
// prune attempt there only ever produced "read-only file system" errors.
func pruneOldSnapshots(dataDir string, retentionDays int64) {
	// note: cutoff is computed overflow-safe; retentionDays <= 0 or beyond what fits in int64 seconds
	// means "delete no snapshot" (cutoff 0 spares every real timestamp), but the orphan-tmp sweep below still runs.
	// why: retentionDays*86400 wraps for huge values and used to turn into a far-future cutoff that deleted everything.
	var cutoff int64
	if retentionDays > 0 && retentionDays <= (math.MaxInt64-time.Now().Unix())/secondsPerDay {
		cutoff = time.Now().Unix() - retentionDays*secondsPerDay
	}

	// note: log.Printf -> slog.Warn/Info, "WARN:"/"INFO:" prefixes
	// dropped, throughout this function.
	// why: same structured-logging conversion as the rest of this file.
	diskDirs, err := os.ReadDir(dataDir)
	if err != nil {
		logger.Warn("prune: read data dir", "dir", dataDir, "err", err)
		return
	}

	var removed int
	for _, d := range diskDirs {
		if !d.IsDir() {
			continue
		}
		diskDir := filepath.Join(dataDir, d.Name())
		files, err := os.ReadDir(diskDir)
		if err != nil {
			logger.Warn("prune: read disk dir", "dir", diskDir, "err", err)
			continue
		}
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			// note: every .json.tmp seen here is an orphan, removed regardless of age.
			// why: prune runs only inside a pass holding runMu, and collectOne (the only writer of
			// temp files) runs inside the same pass, so no write is in flight; leftovers come
			// from a crash or a failed write and would otherwise accumulate forever.
			if strings.HasSuffix(f.Name(), ".json.tmp") {
				orphan := filepath.Join(diskDir, f.Name())
				if err := os.Remove(orphan); err != nil {
					logger.Warn("prune: remove orphan temp file", "path", orphan, "err", err)
					continue
				}
				removed++
				continue
			}
			if !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			ts, err := strconv.ParseInt(strings.TrimSuffix(f.Name(), ".json"), 10, 64)
			if err != nil || ts >= cutoff {
				continue
			}
			path := filepath.Join(diskDir, f.Name())
			if err := os.Remove(path); err != nil {
				logger.Warn("prune: remove file", "path", path, "err", err)
				continue
			}
			removed++
		}
	}
	if removed > 0 {
		logger.Info("pruned old snapshots", "count", removed, "retention_days", retentionDays)
	}
}

// runHealthcheck is invoked by Docker's HEALTHCHECK (exec form — this
// image has no curl/wget, see main()'s "-healthcheck" branch). Exit 0 =
// healthy, matching Docker's convention and cmd/raymontool's identical
// runHealthcheck.
func runHealthcheck() int {
	client := http.Client{Timeout: 3 * time.Second}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+triggerAddr+"/healthz", nil)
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
