package store

import (
	"context"
	"database/sql"
)

// DiskSummary is one row for the disk list view (GET / and GET /api/disks).
type DiskSummary struct {
	ID                int64
	DiskID            string
	Model             string
	Serial            string
	Protocol          string
	CapacityBytes     int64
	LastSeen          int64
	LatestSmartPassed bool
	// LatestSmartUnknown: the latest reading carried no verdict;
	// LatestSmartPassed is then false.
	LatestSmartUnknown bool
	HasReading         bool
	LatestTempCelsius  *int64
	Thresholds         TempThresholds // resolved settings-or-default, populated by ListDisks/GetDisk
	RotationRate       int            // 0 = SSD/non-rotational, >0 = RPM (HDD) — written on every ingest, was never read back until now
	FormFactor         string         // e.g. "3.5 inches" — same as above
	// smartctl's own diagnostic message from the most recent reading (see
	// DiskMeta's doc comment) — only populated by GetDisk, not ListDisks,
	// since this is disk-detail-page-only content.
	LastSmartctlMessage    string
	LastSmartctlSeverity   string
	SecurityState          string
	SecurityFrozen         bool
	PowerMode              string
	SCTErcReadDeciseconds  sql.NullInt64
	SCTErcWriteDeciseconds sql.NullInt64
	// FirmwareVersion/InterfaceSpeed*: also disk-detail-page-only (see
	// LastSmartctlMessage's doc comment above, same reasoning) — only
	// GetDisk selects these, not ListDisks.
	FirmwareVersion       string
	InterfaceSpeedCurrent string
	InterfaceSpeedMax     string
	// DailySelfTestEnabled: also disk-detail-page-only, see
	// SetDailySelfTestEnabled's doc comment.
	DailySelfTestEnabled bool
	// FreeBytes/TotalBytes: the host filesystem's free/total space, if this
	// disk has one mounted (see collector's GET /diskspace) — live data
	// from the collector, not stored in the DB, so ListDisks/GetDisk leave
	// these nil; httpserver fills them in after the query (see
	// handleIndex's fetchCollectorDiskSpace call). nil means "no mounted
	// filesystem found", not "zero bytes free".
	FreeBytes  *uint64
	TotalBytes *uint64
	// NoFilesystem: true when the collector was reachable and answered, but
	// this disk simply had no entry in its result (no mounted filesystem on
	// it at all -- e.g. a raw/unformatted drive). Distinguishes that case
	// from "collector unreachable, space unknown" so the UI can say "no
	// filesystem" instead of the ambiguous "—" it'd otherwise share with a
	// down collector. Only set by handleIndex; false (zero value) whenever
	// the collector fetch itself failed.
	NoFilesystem bool
}

// InterfaceLinkDegraded reports whether this disk is currently linked
// slower than it's capable of (Current != Max, both non-empty) — a real
// diagnostic signal (bad cable, backplane fault, controller fallback)
// that's otherwise invisible: nothing else in this UI would show it.
func (d DiskSummary) InterfaceLinkDegraded() bool {
	return d.InterfaceSpeedCurrent != "" && d.InterfaceSpeedMax != "" && d.InterfaceSpeedCurrent != d.InterfaceSpeedMax
}

// PowerModeClass maps PowerMode to a badge style — ACTIVE/IDLE are normal
// operating states (green, like a pass badge), not the muted "unknown/no
// data" gray the plain "na" badge class means elsewhere. STANDBY/SLEEP are
// intentional power-saving states, not failures either, so they get a
// neutral-but-distinct treatment rather than a warning color.
func (d DiskSummary) PowerModeClass() string {
	switch d.PowerMode {
	case "ACTIVE", "IDLE":
		return "pass"
	default:
		return "na"
	}
}

// DiskSpacePercent returns the used-space percentage for a disk with a
// mounted filesystem, or 0 if TotalBytes is nil/zero — mirrors the old
// top-level DiskUsedPercent's "0%, not NaN%" convention for the same
// reason: a template rendering 0% on missing data is far less confusing
// than one rendering "NaN%".
func (d DiskSummary) DiskSpacePercent() float64 {
	if d.TotalBytes == nil || *d.TotalBytes == 0 {
		return 0
	}
	used := *d.TotalBytes - *d.FreeBytes
	return float64(used) / float64(*d.TotalBytes) * 100
}

// IsSSD reports whether this disk is non-rotational — RotationRate is 0
// for both SSDs and some drives smartctl couldn't determine a spindle
// speed for, so this is a best-effort label, not a hard guarantee.
func (d DiskSummary) IsSSD() bool { return d.RotationRate == 0 }

// SmartFailed reports whether the latest reading says the drive is failing; no
// reading and an unknown verdict are not failures.
func (d DiskSummary) SmartFailed() bool {
	return d.HasReading && !d.LatestSmartPassed && !d.LatestSmartUnknown
}

// setSmartVerdict fills the health fields from a readings.smart_passed value;
// an invalid (NULL) one means the disk has no reading.
func (d *DiskSummary) setSmartVerdict(passed sql.NullInt64) {
	if !passed.Valid {
		return
	}
	d.HasReading = true
	d.LatestSmartUnknown = passed.Int64 == healthUnknown
	d.LatestSmartPassed = passed.Int64 != 0 && !d.LatestSmartUnknown
}

// TempClass returns the CSS class ("temp-normal"/"temp-yellow"/"temp-red")
// for this disk's latest temperature, or "" if no reading yet.
func (d DiskSummary) TempClass() string {
	if d.LatestTempCelsius == nil {
		return ""
	}
	return "temp-" + TempLevel(d.Protocol, *d.LatestTempCelsius, d.Thresholds)
}

// staleAfterSeconds is how long since LastSeen before a disk is flagged
// stale — 3x the collector's hourly cadence, so one or two missed/delayed
// ticks (RandomizedDelaySec jitter, a slow collector run) don't trigger a
// false alarm, but a genuinely dead collector or disconnected disk does.
const staleAfterSeconds = 3 * 3600

// IsStale reports whether this disk hasn't reported in long enough that
// something's probably wrong (collector down, disk unplugged, USB bridge
// dropped) rather than just "hasn't happened to report the last hour".
func (d DiskSummary) IsStale() bool {
	return d.HasReading && timeNowUnix()-d.LastSeen > staleAfterSeconds
}

// LEDClass returns the drive-bay indicator color for this disk's overall
// status — health failure always wins (a disk can be perfectly cool and
// still be failing), then staleness (no news is NOT good news — collector
// down or disk unplugged looks identical to "all fine" otherwise), then
// temperature level, else green.
func (d DiskSummary) LEDClass() string {
	if !d.HasReading {
		return "led-off"
	}
	if d.SmartFailed() {
		return "led-red"
	}
	if d.IsStale() {
		return "led-yellow"
	}
	if d.LatestTempCelsius != nil {
		switch TempLevel(d.Protocol, *d.LatestTempCelsius, d.Thresholds) {
		case "red":
			return "led-red"
		case "yellow":
			return "led-yellow"
		}
	}
	// note: last, so a hot or stale disk still shows that.
	// why: without a verdict the lamp must not claim "healthy".
	if d.LatestSmartUnknown {
		return "led-off"
	}
	return ""
}

// ListDisks returns every known disk with its most recent reading's health
// and temperature, newest-seen first. One query total — the latest reading
// per disk is joined in via a correlated subquery rather than a Go-side
// loop issuing one query per disk (which would be O(n) round trips).
func (db *DB) ListDisks() ([]DiskSummary, error) {
	rows, err := db.QueryContext(context.Background(), `
		SELECT
			d.id, d.disk_id, d.model, d.serial, d.protocol, d.capacity_bytes, d.last_seen,
			d.rotation_rate, d.form_factor,
			r.smart_passed,
			(SELECT a.raw_value FROM attributes a WHERE a.reading_id = r.id AND a.attr_id = ? LIMIT 1)
		FROM disks d
		LEFT JOIN readings r ON r.id = (
			SELECT r2.id FROM readings r2
			WHERE r2.disk_id = d.id
			ORDER BY r2.collected_at DESC
			LIMIT 1
		)
		ORDER BY d.last_seen DESC
	`, AttrTemperature)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var disks []DiskSummary
	for rows.Next() {
		var d DiskSummary
		var passed sql.NullInt64
		if err := rows.Scan(&d.ID, &d.DiskID, &d.Model, &d.Serial, &d.Protocol, &d.CapacityBytes, &d.LastSeen, &d.RotationRate, &d.FormFactor, &passed, &d.LatestTempCelsius); err != nil {
			return nil, err
		}
		d.setSmartVerdict(passed)
		disks = append(disks, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	thresholds, err := db.GetTempThresholds()
	if err != nil {
		return nil, err
	}
	for i := range disks {
		disks[i].Thresholds = thresholds
	}

	return disks, nil
}

// GetDisk fetches one disk row by its by-id name, including its most
// recent reading's health and temperature (same join ListDisks uses) — the
// disk detail page's temperature warning banner depends on this being
// populated, not just the list view.
func (db *DB) GetDisk(diskID string) (*DiskSummary, error) {
	var d DiskSummary
	var passed sql.NullInt64
	var securityFrozen, dailySelfTest sql64Bool
	err := db.QueryRowContext(context.Background(), `
		SELECT
			d.id, d.disk_id, d.model, d.serial, d.protocol, d.capacity_bytes, d.last_seen,
			d.rotation_rate, d.form_factor, d.last_smartctl_message, d.last_smartctl_severity,
			d.security_state, d.security_frozen, d.power_mode,
			d.sct_erc_read_deciseconds, d.sct_erc_write_deciseconds,
			d.firmware_version, d.interface_speed_current, d.interface_speed_max,
			d.daily_selftest_enabled,
			r.smart_passed,
			(SELECT a.raw_value FROM attributes a WHERE a.reading_id = r.id AND a.attr_id = ? LIMIT 1)
		FROM disks d
		LEFT JOIN readings r ON r.id = (
			SELECT r2.id FROM readings r2
			WHERE r2.disk_id = d.id
			ORDER BY r2.collected_at DESC
			LIMIT 1
		)
		WHERE d.disk_id = ?
	`, AttrTemperature, diskID).Scan(
		&d.ID, &d.DiskID, &d.Model, &d.Serial, &d.Protocol, &d.CapacityBytes, &d.LastSeen,
		&d.RotationRate, &d.FormFactor, &d.LastSmartctlMessage, &d.LastSmartctlSeverity,
		&d.SecurityState, &securityFrozen, &d.PowerMode,
		&d.SCTErcReadDeciseconds, &d.SCTErcWriteDeciseconds,
		&d.FirmwareVersion, &d.InterfaceSpeedCurrent, &d.InterfaceSpeedMax,
		&dailySelfTest,
		&passed, &d.LatestTempCelsius,
	)
	if err != nil {
		return nil, err
	}
	d.SecurityFrozen = bool(securityFrozen)
	d.DailySelfTestEnabled = bool(dailySelfTest)
	d.setSmartVerdict(passed)
	if d.Thresholds, err = db.GetTempThresholds(); err != nil {
		return nil, err
	}
	return &d, nil
}
