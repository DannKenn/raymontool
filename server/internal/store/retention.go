package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ClearDiskLogs deletes all self-test, error, and temperature log history
// for one disk — the settings-page "clear" button, for a disk whose
// history is no longer useful (e.g. after replacing it) without waiting
// out the retention window.
func (db *DB) ClearDiskLogs(diskRowID int64) error {
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Three fully static statements instead of looping over a table-name
	// slice with string-built SQL — no runtime query concatenation at all,
	// so there's nothing here for a SQL-injection scanner to flag even
	// though the old loop's table names never came from user input either.
	if _, err := tx.ExecContext(context.Background(), `DELETE FROM self_tests WHERE disk_id = ?`, diskRowID); err != nil {
		return fmt.Errorf("clear self_tests: %w", err)
	}
	if _, err := tx.ExecContext(context.Background(), `DELETE FROM error_log_entries WHERE disk_id = ?`, diskRowID); err != nil {
		return fmt.Errorf("clear error_log_entries: %w", err)
	}
	if _, err := tx.ExecContext(context.Background(), `DELETE FROM temp_events WHERE disk_id = ?`, diskRowID); err != nil {
		return fmt.Errorf("clear temp_events: %w", err)
	}
	return tx.Commit()
}

// ClearDiskReadings deletes all readings rows for one disk (and, via
// schema.sql's ON DELETE CASCADE, their attributes/self_tests/
// error_log_entries/sct_temp_readings rows too, same cascade PruneReadings
// relies on) — the history-page "clear" button, for a disk whose reading
// history is no longer useful without waiting out the retention window.
func (db *DB) ClearDiskReadings(diskRowID int64) error {
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("clear readings: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// note: the high-water mark is max(now, newest reading + 1) and is set
	// in the same transaction as the delete.
	// why: Scan re-reads every retained raw JSON file each tick; without the
	// mark the next scan re-inserts the just-cleared history. Only snapshots
	// collected at/after the mark are ingested again. The +1 covers a reading
	// stamped by a collector clock ahead of ours.
	if _, err := tx.ExecContext(context.Background(), `
		UPDATE disks SET readings_cleared_before = MAX(?, COALESCE((SELECT MAX(collected_at) + 1 FROM readings WHERE disk_id = disks.id), 0))
		WHERE id = ?
	`, timeNowUnix(), diskRowID); err != nil {
		return fmt.Errorf("clear readings: set cleared mark: %w", err)
	}
	if _, err := tx.ExecContext(context.Background(), `DELETE FROM readings WHERE disk_id = ?`, diskRowID); err != nil {
		return fmt.Errorf("clear readings: %w", err)
	}
	// The weekly aggregation markers describe readings that no longer exist.
	if _, err := tx.ExecContext(context.Background(), `DELETE FROM weekly_aggregated WHERE disk_id = ?`, diskRowID); err != nil {
		return fmt.Errorf("clear readings: clear aggregation markers: %w", err)
	}
	// note: PruneReadings keeps summaries as long-term history; an explicit clear does not.
	// why: the button promises to delete this disk's history, e.g. after a drive swap.
	if _, err := tx.ExecContext(context.Background(), `DELETE FROM weekly_summary WHERE disk_id = ?`, diskRowID); err != nil {
		return fmt.Errorf("clear readings: clear weekly summaries: %w", err)
	}
	return tx.Commit()
}

// ReadingsFloor returns the oldest collected_at worth ingesting for a disk:
// the later of the disk's cleared-readings high-water mark (see
// ClearDiskReadings) and the readings-retention cutoff (see PruneReadings).
// Snapshots older than it would be deleted or cleared again, so Scan skips
// them instead of inserting and pruning them every tick. Unknown disks only
// get the retention cutoff; 0 means no floor.
func (db *DB) ReadingsFloor(diskID string) (int64, error) {
	retentionDays, err := db.GetIntSetting(SettingReadingsRetentionDays, DefaultReadingsRetentionDays)
	if err != nil {
		return 0, err
	}
	var floor int64
	if retentionDays > 0 {
		floor = timeNowUnix() - retentionDays*86400
	}
	var cleared int64
	err = db.QueryRowContext(context.Background(), `SELECT readings_cleared_before FROM disks WHERE disk_id = ?`, diskID).Scan(&cleared)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("readings floor: %w", err)
	}
	return max(floor, cleared), nil
}

// PruneLogs deletes self-test/error/temperature log rows older than the
// configured retention window (see SettingLogRetentionDays) — 0 means
// unlimited, prune does nothing. self_tests has no wall-clock column of its
// own (only drive-relative power_on_hours), so age is judged via its
// reading's collected_at. That reading_id is NOT pinned at first-seen:
// insertSelfTests upserts with DO UPDATE, re-pointing reading_id at the
// latest reading that still reports the test. So a self-test the drive keeps
// listing in its log stays as fresh as the newest reading carrying it and is
// never pruned, while one the drive has dropped from its log ages out from
// the last reading that reported it. error_log_entries instead ages off its
// own first_seen_collected_at column, NOT reading_id — that column is only
// reset when the entry's content changes (see insertErrorLogEntries), so an
// error the drive keeps re-reporting unchanged still ages out from when it
// was first seen, which joining through readings.collected_at (re-pointed on
// every re-ingest) could never do.
func (db *DB) PruneLogs() (int64, error) {
	retentionDays, err := db.GetIntSetting(SettingLogRetentionDays, DefaultLogRetentionDays)
	if err != nil {
		return 0, err
	}
	if retentionDays <= 0 {
		return 0, nil // unlimited
	}
	cutoff := timeNowUnix() - retentionDays*86400

	var total int64
	res, err := db.ExecContext(context.Background(), `DELETE FROM temp_events WHERE occurred_at < ?`, cutoff)
	if err != nil {
		return total, fmt.Errorf("prune temp_events: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil {
		total += n
	}

	res, err = db.ExecContext(context.Background(), `
		DELETE FROM self_tests WHERE reading_id IN (
			SELECT id FROM readings WHERE collected_at < ?
		)
	`, cutoff)
	if err != nil {
		return total, fmt.Errorf("prune self_tests: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil {
		total += n
	}

	res, err = db.ExecContext(context.Background(), `DELETE FROM error_log_entries WHERE first_seen_collected_at < ?`, cutoff)
	if err != nil {
		return total, fmt.Errorf("prune error_log_entries: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil {
		total += n
	}

	return total, nil
}

// PruneReadings deletes readings rows (and, via schema.sql's ON DELETE
// CASCADE, their attributes/self_tests/error_log_entries/sct_temp_readings
// rows too) older than SettingReadingsRetentionDays — 0 means unlimited,
// prune does nothing. Because self_tests and error_log_entries cascade off
// reading_id, this can remove log history newer than
// SettingLogRetentionDays would have on its own if readings retention is
// set shorter than log retention — that's a real interaction, not a bug:
// there's no reading_id-independent copy of a self-test/error row to keep
// once its reading is gone, so the two settings' effective retention for
// those two tables is whichever is shorter. Documented on the settings page
// next to this field, not hidden.
func (db *DB) PruneReadings() (int64, error) {
	retentionDays, err := db.GetIntSetting(SettingReadingsRetentionDays, DefaultReadingsRetentionDays)
	if err != nil {
		return 0, err
	}
	if retentionDays <= 0 {
		return 0, nil // unlimited
	}
	cutoff := timeNowUnix() - retentionDays*86400

	res, err := db.ExecContext(context.Background(), `DELETE FROM readings WHERE collected_at < ?`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("prune readings: %w", err)
	}
	// note: RowsAffected's error is discarded.
	// why: modernc.org/sqlite's result type always returns a nil error here.
	n, _ := res.RowsAffected()
	return n, nil
}
