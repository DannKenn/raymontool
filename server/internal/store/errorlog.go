package store

import (
	"context"
	"database/sql"

	"raymontool/internal/smart"
)

// insertErrorLogEntries stores ATA/NVMe error log entries for this reading.
// The ATA error log is a small fixed-size circular buffer (smartctl
// commonly reports only its most recent ~5 entries) — error_number 1 gets
// reused for a genuinely different error once the buffer wraps. DO
// NOTHING would have silently kept the stale first occupant of that slot
// forever and dropped the new error; DO UPDATE overwrites it with
// whatever smartctl most recently reported for that slot, which is always
// what we actually want displayed.
func insertErrorLogEntries(tx *sql.Tx, diskRowID, readingID, collectedAt int64, report *smart.Report) error {
	insert := func(errNum int, hours int64, desc string) error {
		_, err := tx.ExecContext(context.Background(), `
			INSERT INTO error_log_entries (disk_id, reading_id, error_number, lifetime_hours, description, first_seen_collected_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (disk_id, error_number) DO UPDATE SET
				reading_id = excluded.reading_id,
				lifetime_hours = excluded.lifetime_hours,
				description = excluded.description,
				-- Only reset first_seen when the error content actually
				-- changed (the buffer wrapped and this slot now holds a
				-- genuinely different error, per this func's doc comment).
				-- Same error re-reported unchanged keeps its original
				-- first_seen, so PruneLogs can actually age it out.
				first_seen_collected_at = CASE
					WHEN error_log_entries.lifetime_hours IS excluded.lifetime_hours
					 AND error_log_entries.description IS excluded.description
					THEN error_log_entries.first_seen_collected_at
					ELSE excluded.first_seen_collected_at
				END
		`, diskRowID, readingID, errNum, hours, desc, collectedAt)
		return err
	}

	if log := report.AtaSmartErrorLog; log != nil && log.Summary != nil {
		for _, e := range log.Summary.Table {
			if err := insert(e.ErrorNumber, e.LifetimeHours, e.ErrorDescription.String); err != nil {
				return err
			}
		}
	}
	if log := report.NvmeErrorInformationLog; log != nil {
		for _, e := range log.Table {
			// e.ErrorCount is the actual NVMe error log entry number — using
			// the Go loop index here instead would reorder/collide across
			// re-ingested reports and violate the UNIQUE(disk_id,
			// error_number) constraint's whole point (stable dedup key).
			// lifetime_hours has no NVMe equivalent in this log (unlike the
			// ATA error log), hence 0/unset here, not a bug.
			if err := insert(int(e.ErrorCount), 0, e.StatusField.String); err != nil {
				return err
			}
		}
	}
	return nil
}

// ErrorLogRow is one error_log_entries row.
type ErrorLogRow struct {
	ErrorNumber   int
	LifetimeHours sql.NullInt64
	Description   sql.NullString
}

// ListErrorLog returns a page of a disk's error log history, most recent
// first.
func (db *DB) ListErrorLog(diskRowID int64, limit, offset int) ([]ErrorLogRow, error) {
	rows, err := db.QueryContext(context.Background(), `
		SELECT error_number, lifetime_hours, description
		FROM error_log_entries
		WHERE disk_id = ?
		ORDER BY error_number DESC
		LIMIT ? OFFSET ?
	`, diskRowID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []ErrorLogRow
	for rows.Next() {
		var r ErrorLogRow
		if err := rows.Scan(&r.ErrorNumber, &r.LifetimeHours, &r.Description); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
