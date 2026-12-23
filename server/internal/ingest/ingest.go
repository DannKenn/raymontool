// Package ingest walks the collector's output directory
// (/data/smart/<disk-id>/<unix-timestamp>.json) and loads new snapshots
// into the store.
package ingest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"raymontool/internal/lib"
	"raymontool/internal/smart"
	"raymontool/internal/smartalert"
	"raymontool/internal/store"
)

// readDir lists a directory for Scan (default os.ReadDir).
//
// note: package-level var, assigned only by tests before calling Scan and
// restored via t.Cleanup; production never reassigns it, so no lock is needed.
// why: Scan lists directories by path AFTER opening the os.Root, so a
// directory can still vanish or lose permissions in between (a disk folder
// removed by the collector mid-scan); that window is too narrow to hit
// without a seam, and the handling decides whether one bad folder aborts the
// whole scan.
var readDir = os.ReadDir

// ErrBadSnapshot marks a failure caused by the snapshot's own file name or
// content (not a timestamp, not parseable SMART JSON) as opposed to a
// transient store/IO failure.
//
// note: matched with errors.Is; wrapped with %w by ingestFile and Snapshot.
// why: only content errors are stable until the document changes, so only they
// may be reported once per file version, or skipped in an agent's report;
// DB/IO errors must keep reporting and be retried.
var ErrBadSnapshot = errors.New("bad snapshot file")

// badFileKey identifies one version of one unparseable file.
type badFileKey struct {
	path  string
	mtime time.Time
}

// reportedBad remembers the unparseable files already reported by the
// previous Scan.
//
// note: guarded by reportedBadMu, which is held only for the pointer-sized
// load/store of the map, never while scanning; each Scan builds a fresh map
// and swaps it in, so the map itself is never mutated concurrently.
// why: Scan re-reads every retained raw file every tick, so one corrupt file
// was reported as an error every tick for the whole raw retention window. The
// set is rebuilt from the bad files seen this scan, so it can never hold more
// entries than there are bad files on disk and forgets deleted ones.
var (
	reportedBadMu sync.Mutex
	reportedBad   = map[badFileKey]struct{}{}
)

// agentNoData remembers the agents' disks already logged as having no device
// data; a disk is forgotten once it delivers a reading.
//
// why: Snapshot is called once per report, so a per-call memory would log the
// same disk every time.
var agentNoData lib.LogGate

// Scan walks dataDir/<disk-id>/<timestamp>.json and ingests every file.
// InsertReading is idempotent on (disk_id, collected_at), so re-scanning
// already-ingested files is safe and cheap — this lets Scan run on every
// timer tick without tracking its own "already seen" state.
func Scan(db *store.DB, dataDir string) error {
	// note: os.OpenRoot scopes every subsequent read under dataDir.
	// why: replaces the manual safeJoin prefix-check; the kernel enforces
	// the root boundary (including symlink targets), eliminating the
	// gosec G304 "file inclusion via variable" finding on os.ReadFile(path)
	// while keeping the same traversal-escape protection safeJoin provided.
	dataRoot, err := os.OpenRoot(dataDir)
	if err != nil {
		return fmt.Errorf("ingest: open data root %s: %w", dataDir, err)
	}
	defer func() { _ = dataRoot.Close() }()

	diskDirs, err := readDir(dataDir)
	if err != nil {
		return fmt.Errorf("ingest: read data dir %s: %w", dataDir, err)
	}

	// A device smartctl can never identify (see ingestFile's "no device
	// data" comment) never gets ingested, so re-scanning its retained raw
	// JSON snapshots every tick previously re-logged the identical warning
	// once per FILE, every tick, for as long as raw_json_retention_days
	// keeps them around — confirmed live, hundreds of duplicate lines per
	// scan for one undetectable eMMC boot device. noData caps that at one
	// warning per disk per Scan() call.
	var noData lib.LogGate

	reportedBadMu.Lock()
	prevBad := reportedBad
	reportedBadMu.Unlock()
	nextBad := map[badFileKey]struct{}{}
	defer func() {
		reportedBadMu.Lock()
		reportedBad = nextBad
		reportedBadMu.Unlock()
	}()

	for _, d := range diskDirs {
		if !d.IsDir() {
			continue
		}
		diskID := d.Name()

		// note: OpenRoot on a child dir of dataRoot, not a freeform path.
		// why: each disk's files are read through this scoped root so
		// ReadFile calls below are bounded to that disk's own directory —
		// a symlink or crafted filename that would escape it is rejected
		// by the kernel, not just by a string prefix check.
		diskRoot, err := dataRoot.OpenRoot(diskID)
		if err != nil {
			lib.ReportError(context.Background(), "ingest: open disk root", fmt.Errorf("%s: %w", diskID, err))
			continue
		}

		files, err := readDir(filepath.Join(dataDir, diskID))
		if err != nil {
			_ = diskRoot.Close()
			lib.ReportError(context.Background(), "ingest: read disk dir", fmt.Errorf("%s: %w", diskID, err))
			continue
		}

		// note: floor is read once per disk dir.
		// why: snapshots older than it (cleared history, or outside the
		// readings retention window) would be deleted again right away.
		floor, err := db.ReadingsFloor(diskID)
		if err != nil {
			_ = diskRoot.Close()
			lib.ReportError(context.Background(), "ingest: readings floor", fmt.Errorf("%s: %w", diskID, err))
			continue
		}

		// newest is the disk's most recent snapshot in this directory (files
		// are listed in name order, i.e. oldest first, so the last successful
		// one wins).
		var newest *snapshot
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			snap, err := ingestFile(db, diskID, diskRoot, f.Name(), floor, &noData)
			if err != nil {
				reportFileError(diskRoot, diskID, f.Name(), err, prevBad, nextBad)
				continue
			}
			if snap != nil && (newest == nil || snap.collectedAt >= newest.collectedAt) {
				newest = snap
			}
		}
		_ = diskRoot.Close()

		// note: the alert state follows the NEWEST snapshot only, evaluated
		// once per disk per scan, whether or not that file was newly stored.
		// why: evaluating every replayed file reset smart_alert_sent on each
		// healthy older file and re-posted the webhook for the failing one
		// every scan; evaluating the newest one still retries a failed
		// delivery on the next scan and never fires twice for one failure.
		if newest != nil {
			if err := alertOnSmartFailure(context.Background(), db, newest.diskRowID, diskID, newest.report); err != nil {
				lib.ReportError(context.Background(), "ingest: smart alert", err)
			}
		}
	}

	// Raw JSON snapshot pruning does NOT happen here — /data/smart is
	// mounted read-only into this container (see docker-compose.yml),
	// deliberately, so the server can never modify the collector's own
	// output. Confirmed live: an earlier version of this pruning ran here
	// and only ever produced "read-only file system" errors. The collector
	// owns that directory and runs on the host with real write access, so
	// it prunes its own old files itself (see cmd/collector's pruneOldSnapshots).
	if n, err := db.PruneLogs(); err != nil {
		lib.ReportError(context.Background(), "ingest: prune logs", err)
	} else if n > 0 {
		db.Logger().Info("ingest: pruned log rows", "count", n)
	}
	if n, err := db.PruneReadings(); err != nil {
		lib.ReportError(context.Background(), "ingest: prune readings", err)
	} else if n > 0 {
		db.Logger().Info("ingest: pruned reading rows", "count", n)
	}

	return nil
}

// snapshot is the outcome of ingesting one file that held real device data.
type snapshot struct {
	collectedAt int64
	diskRowID   int64
	report      *smart.Report
}

// reportFileError reports an ingestFile failure. Bad-file errors are
// reported once per path+mtime (see reportedBad); everything else every time.
//
// note: os.Root.Stat supplies the mtime; if it fails the error is simply
// reported without deduping.
// why: a rewritten file has a new mtime and deserves a fresh report.
func reportFileError(diskRoot *os.Root, diskID, name string, err error, prev, next map[badFileKey]struct{}) {
	wrapped := fmt.Errorf("%s/%s: %w", diskID, name, err)
	if errors.Is(err, ErrBadSnapshot) {
		if fi, statErr := diskRoot.Stat(name); statErr == nil {
			key := badFileKey{path: diskID + "/" + name, mtime: fi.ModTime()}
			next[key] = struct{}{}
			if _, seen := prev[key]; seen {
				return
			}
		}
	}
	lib.ReportError(context.Background(), "ingest", wrapped)
}

// ingestFile reads one JSON snapshot from diskRoot using only the base
// filename (never a full path), parses it, and upserts it into the store.
//
// note: diskRoot is an *os.Root scoped to the disk's own data directory.
// why: replacing os.ReadFile(path) with diskRoot.ReadFile(filename) removes
// the gosec G304 "file inclusion via variable" finding. os.Root enforces the
// directory boundary at the kernel level — no path-traversal or symlink
// escape is possible regardless of what filename contains, making the old
// string-prefix safeJoin check unnecessary here.
func ingestFile(db *store.DB, diskID string, diskRoot *os.Root, filename string, floor int64, noData *lib.LogGate) (*snapshot, error) {
	tsStr := strings.TrimSuffix(filename, ".json")
	collectedAt, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("filename %q is not a unix timestamp: %w: %w", tsStr, ErrBadSnapshot, err)
	}
	if collectedAt < floor {
		return nil, nil
	}

	data, err := diskRoot.ReadFile(filename)
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	return storeSnapshot(db, diskID, collectedAt, data, filepath.Join(diskRoot.Name(), filename), noData)
}

// Snapshot ingests one smartctl JSON document that did not come from the data
// directory (a remote agent's). stored is false for a document that was left
// out: older than the retention floor or without device data. It sends no
// alert; see Alert.
func Snapshot(db *store.DB, diskID string, collectedAt int64, data []byte) (stored bool, err error) {
	floor, err := db.ReadingsFloor(diskID)
	if err != nil {
		return false, fmt.Errorf("readings floor: %w", err)
	}
	if collectedAt < floor {
		return false, nil
	}
	snap, err := storeSnapshot(db, diskID, collectedAt, data, "", &agentNoData)
	if snap != nil {
		agentNoData.Clear(diskID)
	}
	return snap != nil, err
}

// Alert sends or resets the SMART failure alert of one disk according to its
// newest stored reading. A disk without one is left alone. Cancelling ctx
// aborts a delivery.
//
// why: judged on what is stored, a late or resent old reading cannot alert
// again.
func Alert(ctx context.Context, db *store.DB, diskID string) error {
	disk, err := db.GetDisk(diskID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // note: removed meanwhile, or nothing was stored.
	}
	if err != nil {
		// note: %w keeps the database error inspectable.
		return fmt.Errorf("find disk: %w", err)
	}
	if !disk.HasReading {
		return nil
	}
	report := &smart.Report{ModelName: disk.Model}
	report.SmartStatus = smart.Status{Passed: disk.LatestSmartPassed, Unknown: disk.LatestSmartUnknown}
	return alertOnSmartFailure(ctx, db, disk.ID, diskID, report)
}

// storeSnapshot parses one snapshot and upserts it; rawPath is where the
// document is kept, "" if nowhere.
func storeSnapshot(db *store.DB, diskID string, collectedAt int64, data []byte, rawPath string, noData *lib.LogGate) (*snapshot, error) {
	report, err := smart.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadSnapshot, err)
	}

	// smartctl couldn't identify the device at all (confirmed live: an
	// eMMC/SD boot device returns valid-but-empty JSON — "Unable to detect
	// device type" — with no model_name and no SMART data of any kind).
	// That's not a disk reading, it's smartctl declining to talk to this
	// device; recording it as a zero-attribute "unhealthy" disk would be a
	// misleading UI entry, not a real health signal. Skip it instead of
	// inserting a hollow row.
	if report.ModelName == "" {
		// A disk skipped because it sleeps (-n) is alive: keep it current
		// without storing a reading. An unknown one still falls through.
		if skippedAsleep(report) {
			msg, severity := smartctlMessage(report)
			known, err := db.MarkDiskAsleep(diskID, derivePowerMode(report), msg, severity, collectedAt)
			if err != nil || known {
				return nil, err
			}
		}
		// note: one line even without any smartctl message.
		// why: a document such as {} would otherwise vanish without a trace.
		if noData.First(diskID) {
			message, _ := smartctlMessage(report)
			db.Logger().Warn("ingest: skipping, no device data", "disk", diskID, "exit_status", report.Smartctl.ExitStatus, "message", message)
		}
		return nil, nil
	}

	msg, severity := smartctlMessage(report)
	meta := store.DiskMeta{
		Model:                report.ModelName,
		Serial:               report.SerialNumber,
		Protocol:             report.Device.Protocol,
		FirmwareVersion:      report.FirmwareVersion,
		RotationRate:         report.RotationRate,
		FormFactor:           report.FormFactor.Name,
		LastSmartctlMessage:  msg,
		LastSmartctlSeverity: severity,
		PowerMode:            derivePowerMode(report),
		CapacityBytes:        report.UserCapacity.Bytes,
	}
	if sp := report.InterfaceSpeed; sp != nil {
		meta.InterfaceSpeedCurrent = sp.Current.String
		meta.InterfaceSpeedMax = sp.Max.String
	}
	if sec := report.AtaSecurity; sec != nil {
		meta.SecurityState = sec.String
		meta.SecurityFrozen = sec.Frozen
	}
	if erc := report.AtaSctErc; erc != nil {
		if erc.Read != nil && erc.Read.Enabled {
			meta.SCTErcReadDeciseconds = &erc.Read.Deciseconds
		}
		if erc.Write != nil && erc.Write.Enabled {
			meta.SCTErcWriteDeciseconds = &erc.Write.Deciseconds
		}
	}

	// note: UpsertDisk never lets an older snapshot overwrite newer metadata
	// or move last_seen backwards, so replaying retained files is harmless.
	diskRowID, err := db.UpsertDisk(diskID, meta, collectedAt)
	if err != nil {
		return nil, err
	}

	inserted, err := db.InsertReading(diskRowID, collectedAt, report, rawPath)
	if err != nil {
		return nil, err
	}

	// Only a newly stored reading logs its smartctl errors; a replayed file
	// already did when it was first ingested.
	if inserted {
		for _, m := range report.Smartctl.Messages {
			if m.Severity == "error" {
				db.Logger().Warn("ingest: smartctl warning", "disk", diskID, "message", m.String)
			}
		}
	}

	return &snapshot{collectedAt: collectedAt, diskRowID: diskRowID, report: report}, nil
}

// skippedAsleep reports whether smartctl left the drive alone because of -n.
//
// note: matches "Device is in <mode> mode, exit(<n>)", the only trace such a
// run leaves (smartmontools ataprint.cpp, scsiprint.cpp, smartctl.cpp): an
// information message and the -n exit status, no identity and no SMART data.
func skippedAsleep(report *smart.Report) bool {
	for _, m := range report.Smartctl.Messages {
		if strings.HasPrefix(m.String, "Device is in ") && strings.Contains(m.String, " mode, exit(") {
			return true
		}
	}
	return false
}

// alertOnSmartFailure sends a webhook (see internal/smartalert) the moment
// a disk's overall SMART health transitions to failed, and resets the
// alert-sent flag the moment it's healthy again — so one failure produces
// exactly one alert, not one every hourly ingest tick for as long as the
// disk stays failed (see schema.sql's smart_alert_sent doc comment).
func alertOnSmartFailure(ctx context.Context, db *store.DB, diskRowID int64, diskID string, report *smart.Report) error {
	// note: an unknown verdict neither sends nor resets.
	// why: it is no failure, and resetting would repeat the alert of a failing
	// disk after one verdict-less run.
	if report.SmartStatus.Unknown {
		return nil
	}
	if report.SmartStatus.Passed {
		return db.SetSmartAlertSent(diskRowID, false)
	}

	webhookURL, err := db.GetSetting(store.SettingAlertWebhookURL, "")
	if err != nil {
		return fmt.Errorf("get webhook setting: %w", err)
	}
	if webhookURL == "" {
		// Alerting disabled — deliberately leave smart_alert_sent
		// untouched (not marked sent) so a URL configured later, while
		// this disk is still failing, alerts on its very next ingest
		// tick instead of waiting for a fresh fail/recover cycle.
		return nil
	}

	alreadySent, err := db.GetSmartAlertSent(diskRowID)
	if err != nil {
		return fmt.Errorf("check alert state: %w", err)
	}
	if alreadySent {
		return nil
	}

	if err := smartalert.Send(ctx, webhookURL, diskID, report.ModelName); err != nil {
		return err
	}
	return db.SetSmartAlertSent(diskRowID, true)
}

// smartctlMessage joins report.Smartctl.Messages into the single
// message/severity pair stored on the disk row (see DiskMeta's doc
// comment) — previously these were only ever slog.Warn'd, invisible
// anywhere in the UI. Empty return clears any previously stored message,
// since this reflects only the current reading, not accumulated history.
func smartctlMessage(report *smart.Report) (msg, severity string) {
	if len(report.Smartctl.Messages) == 0 {
		return "", ""
	}
	texts := make([]string, 0, len(report.Smartctl.Messages))
	for _, m := range report.Smartctl.Messages {
		texts = append(texts, m.String)
		if m.Severity == "error" {
			severity = "error"
		} else if severity == "" {
			severity = m.Severity
		}
	}
	return strings.Join(texts, "; "), severity
}

// derivePowerMode infers the drive's power state from smartctl's own
// diagnostic messages — smartctl has no dedicated JSON field for this, it
// only ever mentions power state as free text when the collector's -n
// (nocheck) setting causes it to skip waking a sleeping drive rather than
// running a full check. "" (undetermined) is far more common than any of
// the specific states, since most polls happen against an active drive
// that never triggers this message at all.
func derivePowerMode(report *smart.Report) string {
	for _, m := range report.Smartctl.Messages {
		lower := strings.ToLower(m.String)
		switch {
		case strings.Contains(lower, "standby"):
			return "STANDBY"
		case strings.Contains(lower, "sleep"):
			return "SLEEP"
		case strings.Contains(lower, "idle"):
			return "IDLE"
		}
	}
	if report.ModelName != "" {
		return "ACTIVE"
	}
	return ""
}
