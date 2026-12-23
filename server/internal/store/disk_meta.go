package store

import (
	"context"
	"fmt"
)

// DiskMeta bundles the identifying/descriptive fields from a smartctl
// report that go on the disks row — grouped into a struct rather than
// growing UpsertDisk's positional-arg list every time smartctl gives us
// one more descriptive field worth keeping.
type DiskMeta struct {
	Model                string
	Serial               string
	Protocol             string
	FirmwareVersion      string
	RotationRate         int
	FormFactor           string
	CapacityBytes        int64
	LastSmartctlMessage  string // "" clears it — reflects the most recent reading only, see schema.sql
	LastSmartctlSeverity string

	// ATA Security feature set state (report.ata_security) — "" when
	// unsupported/not ATA. Frozen matters most: a frozen drive silently
	// refuses SECURITY SET PASSWORD/ERASE UNIT commands until a power
	// cycle, a common surprise on hot-plugged drives.
	SecurityState  string
	SecurityFrozen bool

	// PowerMode is derived from smartctl's own diagnostic messages (see
	// ingest.go's derivePowerMode) — "ACTIVE", "IDLE", "STANDBY", "SLEEP",
	// or "" if undetermined. smartctl has no dedicated top-level JSON field
	// for this; it only ever surfaces power state as a free-text message
	// when -n causes it to skip waking a sleeping drive.
	PowerMode string

	// SCT Error Recovery Control read/write timeouts in deciseconds
	// (report.ata_sct_erc, only present when the collector's smartctl
	// invocation included -l scterc) — nil when unsupported/not requested.
	// Matters for RAID members: a read/write timeout here longer than the
	// RAID controller's own command timeout risks the controller kicking
	// an otherwise-healthy drive out of the array on a slow-but-recoverable
	// sector read.
	SCTErcReadDeciseconds  *int
	SCTErcWriteDeciseconds *int

	// InterfaceSpeedCurrent/Max (report.interface_speed, ATA/SATA only) —
	// e.g. "6.0 Gb/s" for both when a drive is linked at its full
	// capability, but Current < Max is a real, otherwise-invisible-in-this-
	// UI problem: a bad cable, a backplane fault, or a controller falling
	// back to a slower mode all show up this way before anything else
	// does. "" when unsupported/not ATA (NVMe has no equivalent concept).
	InterfaceSpeedCurrent string
	InterfaceSpeedMax     string
}

// UpsertDisk ensures a disks row exists for diskID, updating metadata and
// last_seen. Returns the disk's internal row id.
//
// note: an existing row is only updated when seenAt >= its last_seen.
// why: ingest replays retained raw snapshots oldest-first; an older (or
// backfilled) snapshot must never overwrite the metadata of a newer one or
// move last_seen backwards. Equal timestamps rewrite identical data.
func (db *DB) UpsertDisk(diskID string, meta DiskMeta, seenAt int64) (int64, error) {
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO disks (
			disk_id, model, serial, protocol, firmware_version, rotation_rate, form_factor,
			last_smartctl_message, last_smartctl_severity,
			security_state, security_frozen, power_mode,
			sct_erc_read_deciseconds, sct_erc_write_deciseconds,
			interface_speed_current, interface_speed_max,
			capacity_bytes, first_seen, last_seen
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (disk_id) DO UPDATE SET
			model = excluded.model,
			serial = excluded.serial,
			protocol = excluded.protocol,
			firmware_version = excluded.firmware_version,
			rotation_rate = excluded.rotation_rate,
			form_factor = excluded.form_factor,
			last_smartctl_message = excluded.last_smartctl_message,
			last_smartctl_severity = excluded.last_smartctl_severity,
			security_state = excluded.security_state,
			security_frozen = excluded.security_frozen,
			power_mode = excluded.power_mode,
			sct_erc_read_deciseconds = excluded.sct_erc_read_deciseconds,
			sct_erc_write_deciseconds = excluded.sct_erc_write_deciseconds,
			interface_speed_current = excluded.interface_speed_current,
			interface_speed_max = excluded.interface_speed_max,
			capacity_bytes = excluded.capacity_bytes,
			last_seen = excluded.last_seen
		WHERE excluded.last_seen >= disks.last_seen
	`, diskID, meta.Model, meta.Serial, meta.Protocol, meta.FirmwareVersion, meta.RotationRate, meta.FormFactor,
		meta.LastSmartctlMessage, meta.LastSmartctlSeverity,
		meta.SecurityState, meta.SecurityFrozen, meta.PowerMode,
		meta.SCTErcReadDeciseconds, meta.SCTErcWriteDeciseconds,
		meta.InterfaceSpeedCurrent, meta.InterfaceSpeedMax,
		meta.CapacityBytes, seenAt, seenAt)
	if err != nil {
		return 0, fmt.Errorf("store: upsert disk %s: %w", diskID, err)
	}

	var id int64
	if err := db.QueryRowContext(context.Background(), `SELECT id FROM disks WHERE disk_id = ?`, diskID).Scan(&id); err != nil {
		return 0, fmt.Errorf("store: fetch disk id %s: %w", diskID, err)
	}
	return id, nil
}

// MarkDiskAsleep records that a known disk answered "asleep" at seenAt: it
// advances last_seen and sets the power mode and smartctl's message. Model,
// health, temperature and every other stored value stay as they were. known is
// false when no such disk exists; none is created.
//
// note: like UpsertDisk, an older document never overwrites a newer one.
func (db *DB) MarkDiskAsleep(diskID, powerMode, message, severity string, seenAt int64) (known bool, err error) {
	if _, err := db.ExecContext(context.Background(), `
		UPDATE disks SET power_mode = ?, last_smartctl_message = ?, last_smartctl_severity = ?, last_seen = ?
		WHERE disk_id = ? AND last_seen <= ?
	`, powerMode, message, severity, seenAt, diskID, seenAt); err != nil {
		// note: %w keeps the database error inspectable.
		return false, fmt.Errorf("store: mark disk %s asleep: %w", diskID, err)
	}
	var n int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM disks WHERE disk_id = ?`, diskID).Scan(&n); err != nil {
		return false, fmt.Errorf("store: find disk %s: %w", diskID, err)
	}
	return n > 0, nil
}

// GetSmartAlertSent reports whether a SMART-failure alert has already been
// sent for this disk's current failed streak (see schema.sql's
// smart_alert_sent doc comment) — checked before sending another one, so a
// disk stuck failing doesn't re-alert every hourly ingest tick.
func (db *DB) GetSmartAlertSent(diskRowID int64) (bool, error) {
	var sent sql64Bool
	err := db.QueryRowContext(context.Background(), `SELECT smart_alert_sent FROM disks WHERE id = ?`, diskRowID).Scan(&sent)
	return bool(sent), err
}

// SetSmartAlertSent records whether an alert has been sent for the disk's
// current failed streak — true right after actually sending one, false
// again the moment a reading reports healthy, so the next failure (a
// distinct incident) produces its own alert.
func (db *DB) SetSmartAlertSent(diskRowID int64, sent bool) error {
	_, err := db.ExecContext(context.Background(), `UPDATE disks SET smart_alert_sent = ? WHERE id = ?`, sent, diskRowID)
	return err
}

// SetDailySelfTestEnabled toggles a disk's opt-in for
// cmd/raymontool's dailySelfTestScheduler (see schema.sql's
// daily_selftest_enabled doc comment).
func (db *DB) SetDailySelfTestEnabled(diskRowID int64, enabled bool) error {
	_, err := db.ExecContext(context.Background(), `UPDATE disks SET daily_selftest_enabled = ? WHERE id = ?`, enabled, diskRowID)
	return err
}

// ListDailySelfTestDiskIDs returns the by-id names of every disk with
// daily self-testing enabled — used by dailySelfTestScheduler to decide
// which disks to enqueue a test_short action for.
func (db *DB) ListDailySelfTestDiskIDs() ([]string, error) {
	rows, err := db.QueryContext(context.Background(), `SELECT disk_id FROM disks WHERE daily_selftest_enabled = 1`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
