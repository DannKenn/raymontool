package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"raymontool/internal/smart"
)

// InsertReading stores one smartctl snapshot and its attribute rows.
// Idempotent on (disk_id, collected_at): re-ingesting the same file is a
// no-op, so the ingest loop can be re-run safely after a crash. The bool
// reports whether a new row was stored (false for that dedupe no-op), so
// callers can act on genuinely new readings only.
func (db *DB) InsertReading(diskRowID int64, collectedAt int64, report *smart.Report, rawPath string) (bool, error) {
	// note: read before the transaction starts.
	// why: the pool is small; concurrent ingests each holding a transaction's
	// connection while waiting for a second one would deadlock into
	// SQLITE_BUSY.
	tempC, hasTemp := readingTempCelsius(report)
	var thresholds TempThresholds
	if hasTemp {
		var err error
		if thresholds, err = db.GetTempThresholds(); err != nil {
			return false, fmt.Errorf("store: get temp thresholds: %w", err)
		}
	}

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		return false, fmt.Errorf("store: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// note: RETURNING id yields the new row id, and no row at all when the
	// conflict clause skipped the insert (sql.ErrNoRows).
	// why: replaces RowsAffected+LastInsertId, whose error returns never fire
	// on this driver, with one Scan whose only outcomes are real ones.
	var readingID int64
	err = tx.QueryRowContext(context.Background(), `
		INSERT INTO readings (disk_id, collected_at, smart_passed, raw_json_path)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (disk_id, collected_at) DO NOTHING
		RETURNING id
	`, diskRowID, collectedAt, healthValue(report.SmartStatus), rawPath).Scan(&readingID)
	if errors.Is(err, sql.ErrNoRows) {
		// Already ingested this snapshot: nothing was written, so report false.
		return false, tx.Commit()
	}
	if err != nil {
		return false, fmt.Errorf("store: insert reading: %w", err)
	}

	for _, a := range report.AtaSmartAttributes.Table {
		rawValue := normalizeRawValue(a.ID, a.Raw.Value)
		// Only attribute 9 (Power_On_Hours) gets a Warn on masking: its mask
		// was verified against exactly one drive model, so any drive that
		// hits it is worth a trail. Attribute 194 (Temperature) is excluded
		// here — its packing is routine/expected on WDC drives (see
		// normalizeRawValue's doc comment) and fires on nearly every
		// ingest, so Warn-ing there would just be constant noise masking
		// the signal this line exists to catch.
		if a.ID == AttrPowerOnHours && rawValue != a.Raw.Value {
			db.logger.Warn("store: masked vendor-packed raw attribute value",
				"disk_row_id", diskRowID, "attr_id", a.ID, "attr_name", a.Name,
				"raw_value", a.Raw.Value, "masked_value", rawValue)
		}
		if _, err := tx.ExecContext(context.Background(), `
			INSERT INTO attributes (reading_id, attr_id, attr_name, raw_value, normalized_value, worst_value, threshold, when_failed, prefailure)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, readingID, a.ID, a.Name, rawValue, a.Value, a.Worst, a.Thresh, a.WhenFailed, boolToInt(a.Flags.Prefailure)); err != nil {
			return false, fmt.Errorf("store: insert attribute id=%d: %w", a.ID, err)
		}
	}

	if nv := report.NvmeSmartHealthInformationLog; nv != nil {
		if err := insertNvmeAttributes(tx, readingID, nv); err != nil {
			return false, err
		}
	}

	if err := insertSelfTests(tx, diskRowID, readingID, report); err != nil {
		return false, fmt.Errorf("store: insert self tests: %w", err)
	}
	if err := insertErrorLogEntries(tx, diskRowID, readingID, collectedAt, report); err != nil {
		return false, fmt.Errorf("store: insert error log entries: %w", err)
	}
	if err := insertSCTTempReading(tx, diskRowID, readingID, report); err != nil {
		return false, fmt.Errorf("store: insert sct temp reading: %w", err)
	}
	if err := updateLiveSelfTestStatusTx(tx, diskRowID, collectedAt, report); err != nil {
		return false, fmt.Errorf("store: update live self-test status: %w", err)
	}

	if hasTemp {
		if err := recordTempEvent(tx, diskRowID, collectedAt, report.Device.Protocol, tempC, thresholds); err != nil {
			return false, fmt.Errorf("store: record temp event: %w", err)
		}
	}

	// note: inserted is true exactly when the commit succeeded.
	// why: one expression keeps "stored" and "commit error" from disagreeing.
	err = tx.Commit()
	return err == nil, err
}

// readingTempCelsius extracts the current temperature from whichever
// source this report has (ATA attribute 194, packing-corrected, or the
// NVMe health log's plain "temperature" field).
func readingTempCelsius(report *smart.Report) (int64, bool) {
	if nv := report.NvmeSmartHealthInformationLog; nv != nil {
		return nv.Temperature, true
	}
	for _, a := range report.AtaSmartAttributes.Table {
		if a.ID == AttrTemperature {
			return normalizeRawValue(a.ID, a.Raw.Value), true
		}
	}
	return 0, false
}

// ReadingRow is one snapshot in the attribute-history view, with the
// attributes callers care about (see keyAttrIDs) pulled onto the row so
// templates can render a flat table without a nested query per cell.
type ReadingRow struct {
	CollectedAt int64
	SmartPassed bool
	// SmartUnknown: the reading carried no verdict; SmartPassed is then false.
	SmartUnknown bool
	Attrs        map[int]int64 // attr_id -> raw_value
}

// ListReadings returns a page of a disk's readings, most recent first
// (matches every other log-style list in this package — ListTempEvents,
// ListSelfTests, ListErrorLog — rather than the chronological-oldest-first
// order this function used to reverse into), with key attribute values
// attached. limit+1 rows are fetched so the caller can tell whether a
// next page exists without a separate COUNT(*) query — see
// httpserver.paginate's doc comment for that convention.
func (db *DB) ListReadings(diskRowID int64, limit, offset int) ([]ReadingRow, error) {
	rows, err := db.QueryContext(context.Background(), `
		SELECT id, collected_at, smart_passed
		FROM readings
		WHERE disk_id = ?
		ORDER BY collected_at DESC
		LIMIT ? OFFSET ?
	`, diskRowID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	type idRow struct {
		id int64
		ReadingRow
	}
	var idRows []idRow
	for rows.Next() {
		var r idRow
		var passed int64
		if err := rows.Scan(&r.id, &r.CollectedAt, &passed); err != nil {
			return nil, err
		}
		r.SmartUnknown = passed == healthUnknown
		r.SmartPassed = passed != 0 && !r.SmartUnknown
		r.Attrs = map[int]int64{}
		idRows = append(idRows, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(idRows) > 0 {
		// One batched query instead of one `attributes` lookup per reading
		// (previously N+1: this ran once per row returned above, i.e. up to
		// `limit` extra round trips on every disk/history/API page load,
		// since these pages self-refresh via meta tag).
		byReadingID := make(map[int64]int, len(idRows))
		placeholders := make([]string, len(idRows))
		args := make([]any, len(idRows))
		for i, r := range idRows {
			byReadingID[r.id] = i
			placeholders[i] = "?"
			args[i] = r.id
		}

		aRows, err := db.QueryContext(context.Background(),
			`SELECT reading_id, attr_id, raw_value FROM attributes WHERE reading_id IN (`+strings.Join(placeholders, ",")+`)`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		defer func() { _ = aRows.Close() }()
		for aRows.Next() {
			var readingID int64
			var attrID int
			var val int64
			if err := aRows.Scan(&readingID, &attrID, &val); err != nil {
				return nil, err
			}
			idRows[byReadingID[readingID]].Attrs[attrID] = val
		}
		if err := aRows.Err(); err != nil {
			return nil, err
		}
	}

	out := make([]ReadingRow, len(idRows))
	for i, r := range idRows {
		out[i] = r.ReadingRow
	}
	return out, nil
}
