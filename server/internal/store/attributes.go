package store

import (
	"context"
	"database/sql"
	"fmt"

	"raymontool/internal/smart"
)

// Attribute IDs with defined aggregation behavior (see roadmap). Anything
// else, notably ID 22 (Unknown_Attribute on this WDC drive), is stored raw
// and never aggregated.
const (
	AttrTemperature          = 194
	AttrPowerOnHours         = 9
	AttrReallocatedSectors   = 5
	AttrPendingSectors       = 197
	AttrUncorrectableSectors = 198
)

// NVMe drives report health as a flat named log (nvme_smart_health_information_log),
// not an ATA-style numeric attribute table. To reuse the same attributes
// table/UI/aggregation, each NVMe field gets a synthetic ID here — outside
// the real ATA attribute ID range (1-255) so it can never collide with an
// actual ATA attribute. Temperature and power-on-hours map onto the real
// AttrTemperature/AttrPowerOnHours IDs instead of getting their own
// synthetic ID, so existing weekly aggregation rules apply to NVMe drives
// too without duplicating logic.
const (
	AttrNvmeCriticalWarning = 9001
	AttrNvmeAvailableSpare  = 9002
	AttrNvmeSpareThreshold  = 9003
	AttrNvmePercentageUsed  = 9004
	AttrNvmeDataUnitsRead   = 9005
	AttrNvmeDataUnitsWrite  = 9006
	AttrNvmeHostReads       = 9007
	AttrNvmeHostWrites      = 9008
	AttrNvmeControllerBusy  = 9009
	AttrNvmePowerCycles     = 9010
	AttrNvmeUnsafeShutdowns = 9011
	AttrNvmeMediaErrors     = 9012
	AttrNvmeErrLogEntries   = 9013
	AttrNvmeWarningTempTime = 9014
	AttrNvmeCritCompTime    = 9015
)

// nvmeAttrNames labels synthetic NVMe attribute IDs for display — mirrors
// the naming smartctl/CrystalDiskInfo use so the UI reads the same way.
var nvmeAttrNames = map[int]string{
	AttrNvmeCriticalWarning: "Critical Warning",
	AttrNvmeAvailableSpare:  "Available Spare (%)",
	AttrNvmeSpareThreshold:  "Available Spare Threshold",
	AttrNvmePercentageUsed:  "Percentage Used",
	AttrNvmeDataUnitsRead:   "Data Units Read (512000 Bytes)",
	AttrNvmeDataUnitsWrite:  "Data Units Written (512000 Bytes)",
	AttrNvmeHostReads:       "Host Read Commands",
	AttrNvmeHostWrites:      "Host Write Commands",
	AttrNvmeControllerBusy:  "Controller Busy Time (minutes)",
	AttrNvmePowerCycles:     "Power Cycles",
	AttrNvmeUnsafeShutdowns: "Unsafe Shutdowns",
	AttrNvmeMediaErrors:     "Media and Data Integrity Errors",
	AttrNvmeErrLogEntries:   "Number of Error Information Log Entries",
	AttrNvmeWarningTempTime: "Warning Composite Temperature Time (minutes)",
	AttrNvmeCritCompTime:    "Critical Composite Temperature Time (minutes)",
}

var maxOnlyAttrs = map[int]bool{
	1: true, 5: true, 197: true, 198: true, 199: true,
	// NVMe wear/error counters are cumulative — MAX-only mirrors the same
	// "worst value seen this week" treatment as their ATA error-counter
	// equivalents. Previously these synthetic IDs hit aggregate.go's
	// default case and were silently skipped every week — NVMe wear never
	// showed up in weekly reports at all.
	// NOTE: AttrNvmeCriticalWarning is deliberately NOT here — it's a
	// bitmask of independent warning flags, not a counter, so MAX would
	// silently merge two different single-bit readings into a value that
	// was never actually observed and could hide that an earlier bit was
	// ever set. See aggregate.go's dedicated bitwise-OR handling for it.
	AttrNvmePercentageUsed:  true,
	AttrNvmeDataUnitsRead:   true,
	AttrNvmeDataUnitsWrite:  true,
	AttrNvmeHostReads:       true,
	AttrNvmeHostWrites:      true,
	AttrNvmeControllerBusy:  true,
	AttrNvmePowerCycles:     true,
	AttrNvmeUnsafeShutdowns: true,
	AttrNvmeMediaErrors:     true,
	AttrNvmeErrLogEntries:   true,
	AttrNvmeWarningTempTime: true,
	AttrNvmeCritCompTime:    true,
}

// minOnlyAttrs are counters where the worst value seen is the LOWEST one —
// currently just NVMe available spare, which starts at 100% and decreases
// toward the drive's failure threshold as it wears out.
var minOnlyAttrs = map[int]bool{AttrNvmeAvailableSpare: true}

// MaxOnly reports whether attr should be aggregated as MAX-only.
func MaxOnly(attrID int) bool { return maxOnlyAttrs[attrID] }

// MinOnly reports whether attr should be aggregated as MIN-only.
func MinOnly(attrID int) bool { return minOnlyAttrs[attrID] }

// LatestAttribute is one row of the full attribute dump on the disk detail
// page — CrystalDiskInfo-style "every field the drive reports", not just
// the fixed history columns.
type LatestAttribute struct {
	AttrID     int
	Name       string
	Value      int64
	Normalized sql.NullInt64
	Worst      sql.NullInt64
	Threshold  sql.NullInt64
	WhenFailed sql.NullString
	Prefailure bool
}

// IsATA reports whether this attribute ID is a real ATA SMART ID (as
// opposed to a synthetic NVMe ID, see store.AttrNvme*) — used by the UI to
// decide whether to show a hex ID alongside the decimal one.
func (a LatestAttribute) IsATA() bool { return a.AttrID < 256 }

// StatusClass classifies one attribute row into "ok"/"warn"/"bad" — an
// actual recorded failure (WhenFailed set) always wins, then how close the
// normalized value is to its failure threshold (SMART fails an attribute
// when normalized drops TO OR BELOW threshold, so "only a little above
// threshold" is a real warning sign, not just binary pass/fail). Threshold
// 0 means "SMART defines none for this attribute" — not comparable, so it
// falls through to "ok" rather than a false "at threshold" alarm.
func (a LatestAttribute) StatusClass() string {
	if a.WhenFailed.Valid && a.WhenFailed.String != "" {
		return "bad"
	}
	if a.Normalized.Valid && a.Threshold.Valid && a.Threshold.Int64 > 0 {
		margin := a.Normalized.Int64 - a.Threshold.Int64
		switch {
		case margin <= 0:
			return "bad"
		case margin <= 10:
			return "warn"
		}
	}
	// Non-zero raw count on critical sector/media error counters is never healthy.
	switch a.AttrID {
	case AttrReallocatedSectors, AttrPendingSectors, AttrUncorrectableSectors, AttrNvmeMediaErrors:
		if a.Value > 0 {
			return "warn"
		}
	}
	return "ok"
}

// NormPercent scales the normalized value (typically 0-100, occasionally
// higher on some vendors) to a 0-100 bar width — capped, not clamped-and-
// distorted, so a 150 reads as a full bar rather than overflowing it.
func (a LatestAttribute) NormPercent() int {
	if !a.Normalized.Valid {
		return 0
	}
	n := a.Normalized.Int64
	if n > 100 {
		n = 100
	}
	if n < 0 {
		n = 0
	}
	return int(n)
}

// ListLatestAttributes returns every attribute from a disk's most recent
// reading, ordered by attribute ID.
func (db *DB) ListLatestAttributes(diskRowID int64) ([]LatestAttribute, error) {
	rows, err := db.QueryContext(context.Background(), `
		SELECT a.attr_id, a.attr_name, a.raw_value, a.normalized_value, a.worst_value, a.threshold, a.when_failed, a.prefailure
		FROM attributes a
		WHERE a.reading_id = (
			SELECT r.id FROM readings r
			WHERE r.disk_id = ?
			ORDER BY r.collected_at DESC
			LIMIT 1
		)
		ORDER BY a.attr_id ASC
	`, diskRowID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []LatestAttribute
	for rows.Next() {
		var a LatestAttribute
		var prefailure sql.NullInt64
		if err := rows.Scan(&a.AttrID, &a.Name, &a.Value, &a.Normalized, &a.Worst, &a.Threshold, &a.WhenFailed, &prefailure); err != nil {
			return nil, err
		}
		a.Prefailure = prefailure.Valid && prefailure.Int64 != 0
		out = append(out, a)
	}
	return out, rows.Err()
}

// insertNvmeAttributes stores an NVMe health log as attribute rows, reusing
// the ATA temperature/power-on-hours IDs so aggregation/UI code doesn't
// need an NVMe-specific path, and synthetic 9xxx IDs (see const block
// above) for fields with no ATA equivalent.
func insertNvmeAttributes(tx *sql.Tx, readingID int64, nv *smart.NvmeSmartLog) error {
	fields := []struct {
		id  int
		val int64
	}{
		{AttrTemperature, nv.Temperature},
		{AttrPowerOnHours, nv.PowerOnHours},
		{AttrNvmeCriticalWarning, nv.CriticalWarning},
		{AttrNvmeAvailableSpare, nv.AvailableSpare},
		{AttrNvmeSpareThreshold, nv.AvailableSpareThreshold},
		{AttrNvmePercentageUsed, nv.PercentageUsed},
		{AttrNvmeDataUnitsRead, nv.DataUnitsRead},
		{AttrNvmeDataUnitsWrite, nv.DataUnitsWritten},
		{AttrNvmeHostReads, nv.HostReads},
		{AttrNvmeHostWrites, nv.HostWrites},
		{AttrNvmeControllerBusy, nv.ControllerBusyTime},
		{AttrNvmePowerCycles, nv.PowerCycles},
		{AttrNvmeUnsafeShutdowns, nv.UnsafeShutdowns},
		{AttrNvmeMediaErrors, nv.MediaErrors},
		{AttrNvmeErrLogEntries, nv.NumErrLogEntries},
		{AttrNvmeWarningTempTime, nv.WarningTempTime},
		{AttrNvmeCritCompTime, nv.CriticalCompTime},
	}
	// Extra per-sensor temperatures (e.g. some Kingston NVMe SSDs report a
	// "Temperature Sensor 2") get sequential synthetic IDs starting at
	// 9016, past the fixed single-field IDs above. Most drives report zero
	// of these — nv.TemperatureSensors is nil — so the loop is a no-op then.
	const firstTempSensorID = 9016
	for i, tempC := range nv.TemperatureSensors {
		fields = append(fields, struct {
			id  int
			val int64
		}{firstTempSensorID + i, tempC})
	}

	for _, f := range fields {
		name := attrDisplayName(f.id)
		if _, err := tx.ExecContext(context.Background(), `
			INSERT INTO attributes (reading_id, attr_id, attr_name, raw_value, normalized_value, worst_value, threshold)
			VALUES (?, ?, ?, ?, NULL, NULL, NULL)
		`, readingID, f.id, name, f.val); err != nil {
			return fmt.Errorf("store: insert nvme attribute id=%d: %w", f.id, err)
		}
	}
	return nil
}

// attrDisplayName labels an attribute ID for the two synthetic-ID cases
// (real ATA IDs already carry their own name from smartctl's own table).
func attrDisplayName(attrID int) string {
	switch attrID {
	case AttrTemperature:
		return "Composite Temperature"
	case AttrPowerOnHours:
		return "Power On Hours"
	default:
		if attrID >= 9016 {
			return fmt.Sprintf("Temperature Sensor %d", attrID-9016+2) // sensor 1 is the composite AttrTemperature above
		}
		return nvmeAttrNames[attrID]
	}
}

// normalizeRawValue undoes vendor packing in smartctl's raw attribute
// value. Confirmed live against a WDC WD180EDGZ: attribute 194
// (Temperature_Celsius) raw.value came back as 236224249891 while
// raw.string read "35 (Min/Max 16/55)" — the drive packs current temp into
// the low byte and min/max history into the higher bytes of the same
// 48-bit raw field. Storing the packed value uncorrected would report a
// multi-billion-degree "temperature", so it's masked down to the low byte
// here at the ingest boundary, before it ever reaches aggregation or the UI.
//
// Confirmed live against a Seagate ST1000LM035-1RK172: attribute 9
// (Power_On_Hours) raw.value came back as 67607080237380 (rendered as
// "~7.7 billion years" in the UI), while the low 32 bits alone decode to
// 31044 hours (~3.5 years), matching the drive's actual age — Seagate packs
// vendor-specific data into the upper bits of the 48-bit raw field for this
// attribute too. Masked to the low 32 bits here for the same reason as
// attribute 194 above.
func normalizeRawValue(attrID int, raw int64) int64 {
	switch attrID {
	case AttrTemperature:
		return raw & 0xFF
	case AttrPowerOnHours:
		return raw & 0xFFFFFFFF
	default:
		return raw
	}
}
