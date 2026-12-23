package fleet

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"raymontool/internal/ingest"
	"raymontool/internal/lib"
	"raymontool/internal/store"
)

// minReportGap rejects a system that reports far faster than the agent ever does.
const minReportGap = 2 * time.Second

// NewToken returns a new agent token and the hash to store for it.
func NewToken() (token, hash string) {
	b := make([]byte, 32)
	// note: crypto/rand.Read never returns an error since Go 1.24; it aborts instead.
	_, _ = rand.Read(b)
	token = hex.EncodeToString(b)
	return token, hashToken(token)
}

// TokenHash returns the hash to store for a token, false if it is not shaped like one from NewToken.
func TokenHash(token string) (string, bool) {
	if b, err := hex.DecodeString(token); err != nil || len(b) != 32 {
		return "", false
	}
	return hashToken(token), true
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Receiver is the agent listener's handler. It also holds what waits for a
// system's next report.
type Receiver struct {
	db     *store.DB
	now    func() time.Time
	mux    *http.ServeMux
	alerts *alerter

	// note: mu protects the maps below; held only for the map access.
	mu       sync.Mutex
	last     map[int64]time.Time   // by system ID
	refresh  map[int64]bool        // systems asked to read their disks now
	locks    map[int64]*sync.Mutex // by system ID, see lockSystem
	expected map[string]int64      // by stored disk ID: until when a reading was asked for

	// note: two gates with their own locks. warned takes keys an agent chooses
	// and is never cleared; failing takes one key per system and condition,
	// cleared on recovery.
	// why: a flood of made-up disk IDs must not use up the bound that the other
	// warnings need.
	warned, failing lib.LogGate
}

// Handler serves the agent listener: one authenticated POST. The caller must
// Close it before closing db.
func Handler(db *store.DB) *Receiver {
	rc := &Receiver{
		db: db, now: time.Now, mux: http.NewServeMux(), alerts: newAlerter(db),
		last: map[int64]time.Time{}, refresh: map[int64]bool{}, locks: map[int64]*sync.Mutex{},
		expected: map[string]int64{},
	}
	rc.mux.HandleFunc("POST "+ReportPath, rc.report)
	return rc
}

// Close cancels alert deliveries and waits for the goroutine sending them. An
// alert not delivered is sent again after the disk's next report.
func (rc *Receiver) Close() { rc.alerts.close() }

// lockSystem serializes the reports of one system.
//
// note: the returned unlock releases a mutex held for one whole apply; it is
// taken before HoldSystem, and RemoveSystem never takes it.
// why: two overlapping reports would each see room under maxDisks and no
// recent reading.
func (rc *Receiver) lockSystem(systemID int64) (unlock func()) {
	rc.mu.Lock()
	lock := rc.locks[systemID]
	if lock == nil {
		lock = &sync.Mutex{}
		rc.locks[systemID] = lock
	}
	rc.mu.Unlock()
	lock.Lock()
	return lock.Unlock
}

// validDiskID checks an agent's disk ID and logs a rejected one once.
func (rc *Receiver) validDiskID(systemID int64, diskID string) bool {
	if diskIDPattern.MatchString(diskID) {
		return true
	}
	diskID = cleanText(diskID)
	if rc.warned.First(Prefix(systemID) + "id:" + diskID) {
		rc.db.Logger().Warn("fleet: disk ignored, unusable disk ID", "system", systemID, "disk", diskID)
	}
	return false
}

// expect marks disks whose next reading the server asked for.
func (rc *Receiver) expect(diskID string, now int64) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.expected[diskID] = now + expectWindow
}

// isExpected reports whether a reading of the disk was asked for recently.
func (rc *Receiver) isExpected(diskID string, now int64) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return rc.expected[diskID] > now
}

// fulfilled forgets that a reading of the disk was asked for.
func (rc *Receiver) fulfilled(diskID string) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	delete(rc.expected, diskID)
}

// ServeHTTP implements http.Handler.
func (rc *Receiver) ServeHTTP(w http.ResponseWriter, r *http.Request) { rc.mux.ServeHTTP(w, r) }

// RequestRefresh asks a system's agent, in the answer to its next report, to
// read all disks now.
//
// note: kept in memory only.
// why: after a server restart the request is stale, and the button is there.
func (rc *Receiver) RequestRefresh(systemID int64) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.refresh[systemID] = true
}

// takeRefresh reports a pending request and forgets it, so it is delivered once.
func (rc *Receiver) takeRefresh(systemID int64) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	asked := rc.refresh[systemID]
	delete(rc.refresh, systemID)
	return asked
}

func (rc *Receiver) tooSoon(systemID int64) bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	now := rc.now()
	if now.Sub(rc.last[systemID]) < minReportGap {
		return true
	}
	rc.last[systemID] = now
	return false
}

func (rc *Receiver) report(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	// note: authentication happens before the body is read.
	// why: an unauthenticated peer must not make the server buffer or parse anything.
	systemID, err := rc.db.SystemByToken(hashToken(token))
	if errors.Is(err, store.ErrNoSystem) {
		rc.db.Logger().Warn("fleet: unknown agent token", "remote", r.RemoteAddr, "channel", "security")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if err != nil {
		rc.db.Logger().Error("fleet: look up token", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if rc.tooSoon(systemID) {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}

	// note: unknown fields are ignored.
	// why: a newer agent must not go dark on an older server.
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxReportBytes))
	var report Report
	err = dec.Decode(&report)
	if err == nil {
		if _, tokenErr := dec.Token(); !errors.Is(tokenErr, io.EOF) {
			// note: errors.Join drops a nil tokenErr (a second value decoded fine).
			err = errors.Join(errors.New("data after the report"), tokenErr)
		}
	}
	// note: once per system until a good report.
	// why: an agent repeats the same report every 30 seconds.
	if rc.failing.Failed(Prefix(systemID)+"report", err) {
		rc.db.Logger().Warn("fleet: bad report", "system", systemID, "err", err)
	}
	if err != nil {
		http.Error(w, "bad report", http.StatusBadRequest)
		return
	}

	response, err := rc.apply(systemID, &report)
	if errors.Is(err, store.ErrNoSystem) {
		http.Error(w, "unauthorized", http.StatusUnauthorized) // note: removed while reporting.
		return
	}
	if err != nil {
		rc.db.Logger().Error("fleet: apply report", "system", systemID, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		rc.db.Logger().Warn("fleet: write response", "err", err)
	}
}

// apply stores a report under systemID and returns what the agent should do next.
func (rc *Receiver) apply(systemID int64, report *Report) (*Response, error) {
	now := rc.now().Unix()
	metrics := report.Metrics
	sanitize(&metrics)
	raw, err := json.Marshal(metrics)
	if err != nil {
		return nil, fmt.Errorf("encode metrics: %w", err)
	}
	for diskID := range report.Metrics.DiskSpace {
		rc.validDiskID(systemID, diskID) // note: only to log; sanitize dropped it.
	}
	unlock := rc.lockSystem(systemID)
	// note: three defers, run in reverse order: release the system, hand the
	// stored disks to the alert goroutine, unlock the system's reports.
	// why: alerts must not be delivered while the system is held, and are due
	// for what was stored even when a later step fails.
	defer unlock()
	var touched []string
	defer func() { rc.alerts.add(touched) }()
	release, err := rc.db.HoldSystem(systemID)
	if err != nil {
		return nil, fmt.Errorf("hold system: %w", err)
	}
	defer release()
	if err := rc.db.SaveSystemReport(systemID, string(raw), now); err != nil {
		return nil, fmt.Errorf("save report: %w", err)
	}

	prefix := Prefix(systemID)
	if touched, err = rc.storeSnapshots(systemID, report, now); err != nil {
		return nil, err
	}

	// note: after the snapshots.
	// why: a disk's row comes with its first snapshot, and the live state is at
	// least as new as any reading in the same report.
	if err := rc.applyProgress(systemID, report.Progress); err != nil {
		return nil, err
	}

	for _, res := range report.Results[:min(len(report.Results), maxEntries)] {
		result := res.Result[:min(len(res.Result), maxResultBytes)]
		if err := rc.db.MarkSystemActionExecuted(res.ActionID, prefix, now, result); err != nil {
			return nil, fmt.Errorf("record action result: %w", err)
		}
	}

	pending, err := rc.db.ListSystemActions(prefix)
	if err != nil {
		return nil, fmt.Errorf("list actions: %w", err)
	}
	response := &Response{Actions: make([]Action, 0, len(pending))}
	for _, a := range pending {
		response.Actions = append(response.Actions, Action{ID: a.ID, DiskID: BaseName(a.DiskID), Action: a.Action})
		rc.expect(a.DiskID, now) // note: the agent reads the disk after an action.
	}
	if response.SmartctlDevice, err = rc.db.GetSetting(store.SettingSmartctlDevice, "auto"); err != nil {
		return nil, fmt.Errorf("get device setting: %w", err)
	}
	if response.SmartctlNocheck, err = rc.db.GetSetting(store.SettingSmartctlNocheck, "never"); err != nil {
		return nil, fmt.Errorf("get nocheck setting: %w", err)
	}
	// note: taken last, and put back on failure.
	// why: a report that fails must not use the request up.
	if response.Refresh = rc.takeRefresh(systemID); response.Refresh {
		disks, err := rc.db.ListSystemDiskIDs(prefix)
		if err != nil {
			rc.RequestRefresh(systemID)
			return nil, fmt.Errorf("list disks: %w", err)
		}
		for diskID := range disks {
			rc.expect(diskID, now)
		}
	}
	return response, nil
}

// storeSnapshots ingests a report's snapshots under the system's prefix and
// returns the disks whose alert state is to be checked.
//
// note: an unusable snapshot is logged and skipped, but a storage error fails
// the report.
// why: resending cannot repair a bad document, while a 200 would make the agent
// forget a reading that was never stored.
func (rc *Receiver) storeSnapshots(systemID int64, report *Report, now int64) ([]string, error) {
	if len(report.Snapshots) == 0 {
		return nil, nil
	}
	prefix := Prefix(systemID)
	known, err := rc.db.ListSystemDiskIDs(prefix)
	if err != nil {
		return nil, fmt.Errorf("list disks: %w", err)
	}
	var skew int64
	if d := now - report.SentAt; report.SentAt > 0 && (d > maxClockSkew || d < -maxClockSkew) {
		skew = d
	}
	if skew == 0 {
		rc.failing.Clear(prefix + "skew")
	} else if rc.failing.First(prefix + "skew") {
		rc.db.Logger().Warn("fleet: agent clock skew", "system", systemID, "seconds", skew)
	}
	var touched []string
	for _, snap := range report.Snapshots[:min(len(report.Snapshots), maxSnapshots)] {
		if !rc.validDiskID(systemID, snap.DiskID) {
			continue
		}
		diskID := prefix + snap.DiskID
		if len(snap.Smartctl) > maxSnapshotBytes {
			rc.db.Logger().Warn("fleet: snapshot too large, skipped", "system", systemID, "disk", diskID, "bytes", len(snap.Smartctl))
			continue
		}
		if !known[diskID] && len(known) >= maxDisks {
			if rc.warned.First(prefix + "disks") {
				rc.db.Logger().Warn("fleet: disk limit reached, further disks are ignored", "system", systemID, "limit", maxDisks, "disk", diskID)
			}
			continue
		}
		// note: a time still in the future after the skew is replaced by the
		// server's.
		// why: it would never look stale and would shadow later readings.
		at := snap.CollectedAt
		if at > 0 {
			at += skew
		}
		if at <= 0 || at > now+300 {
			at = now
		}
		near, err := rc.db.HasReadingNear(diskID, at, minReadingSpacing)
		if err != nil {
			return touched, fmt.Errorf("check reading spacing: %w", err)
		}
		if near && !rc.isExpected(diskID, now) {
			// note: still checked for an alert.
			// why: a resent report may differ by a second from what was stored
			// before the request failed.
			touched = append(touched, diskID)
			continue
		}
		stored, err := ingest.Snapshot(rc.db, diskID, at, snap.Smartctl)
		if errors.Is(err, ingest.ErrBadSnapshot) {
			rc.db.Logger().Warn("fleet: ingest snapshot", "system", systemID, "disk", diskID, "err", err)
			continue
		}
		if err != nil {
			// note: %w keeps the database error inspectable.
			return touched, fmt.Errorf("ingest snapshot: %w", err)
		}
		if stored {
			known[diskID] = true
			touched = append(touched, diskID)
			if near {
				rc.fulfilled(diskID)
			}
		}
	}
	return touched, nil
}

// applyProgress stores the live self-test state of a system's disks; the
// system's prefix keeps it to its own.
func (rc *Receiver) applyProgress(systemID int64, progress []Progress) error {
	for _, p := range progress[:min(len(progress), maxEntries)] {
		if !rc.validDiskID(systemID, p.DiskID) {
			continue
		}
		disk, err := rc.db.GetDisk(Prefix(systemID) + p.DiskID)
		if errors.Is(err, sql.ErrNoRows) {
			continue // note: no reading of it has arrived yet.
		}
		if err != nil {
			// note: %w keeps the database error inspectable.
			return fmt.Errorf("find disk: %w", err)
		}
		if err := rc.db.SetLiveSelfTestStatus(disk.ID, cleanText(p.Status), max(0, min(p.RemainingPercent, 100))); err != nil {
			return fmt.Errorf("record self-test progress: %w", err)
		}
	}
	return nil
}

// cleanText cuts agent-supplied text to maxText bytes without control characters.
//
// note: ToValidUTF8 drops the half rune a byte cut can leave behind.
func cleanText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s[:min(len(s), maxText)], ""))
}

// sanitize forces agent-supplied metrics into their limits.
func sanitize(m *Metrics) {
	m.Hostname = cleanText(m.Hostname)
	m.DiskSpace = sanitizeSpace(m.DiskSpace)
	m.CPUPercent = clamp(m.CPUPercent, 100)
	for i := range m.Load {
		m.Load[i] = clamp(m.Load[i], 1e6)
	}
	m.MemUsed = min(m.MemUsed, m.MemTotal)
	m.RootUsed = min(m.RootUsed, m.RootTotal)
	if m.TempCelsius != nil && !(*m.TempCelsius > -100 && *m.TempCelsius < 250) {
		m.TempCelsius = nil
	}
}

// sanitizeSpace keeps the plausible entries of at most maxDisks disks.
//
// note: IDs are taken in order.
// why: which ones fit must not change from report to report.
func sanitizeSpace(in map[string]DiskSpace) map[string]DiskSpace {
	out := make(map[string]DiskSpace, min(len(in), maxDisks))
	for _, id := range slices.Sorted(maps.Keys(in)) {
		if space := in[id]; len(out) < maxDisks && diskIDPattern.MatchString(id) && space.TotalBytes > 0 && space.FreeBytes <= space.TotalBytes {
			out[id] = space
		}
	}
	return out
}

// clamp bounds v to [0, hi]; NaN becomes 0.
func clamp(v, hi float64) float64 {
	if math.IsNaN(v) {
		return 0
	}
	return max(0, min(v, hi))
}
