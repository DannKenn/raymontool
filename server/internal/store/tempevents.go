package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// recordTempEvent appends a temp_events row only when the temperature
// crosses into a new level (normal -> yellow -> red, or back down) since
// the disk's previous temperature reading — a disk sitting steadily at 55°C
// should log one "entered red" event, not one row per hourly reading forever.
// A first reading in the normal range is no crossing.
func recordTempEvent(tx *sql.Tx, diskRowID, occurredAt int64, protocol string, tempC int64, t TempThresholds) error {
	newLevel := TempLevel(protocol, tempC, t)

	// note: a reading older than the one that set the level is ignored.
	// why: a late/backfilled reading would otherwise insert an event dated
	// before the newest one, judged against the wrong predecessor.
	lastLevel, lastAt, err := lastTempLevel(tx, diskRowID, occurredAt, protocol, t)
	if err != nil {
		return err
	}
	if occurredAt < lastAt {
		return nil
	}
	if _, err := tx.ExecContext(context.Background(), `UPDATE disks SET temp_level = ?, temp_level_at = ? WHERE id = ?`, newLevel, occurredAt, diskRowID); err != nil {
		return err
	}
	if lastLevel == newLevel || (lastLevel == "" && newLevel == "normal") {
		return nil
	}

	yellow, red := t.HDDYellow, t.HDDRed
	if protocol == "NVMe" {
		yellow, red = t.NvmeYellow, t.NvmeRed
	}
	var limit int64
	var message string
	switch newLevel {
	case "red":
		limit = red
		message = fmt.Sprintf("Temperature: %d °C, Limit: %d °C : Red temperature level reached.", tempC, limit)
	case "yellow":
		limit = yellow
		message = fmt.Sprintf("Temperature: %d °C, Limit: %d °C : Yellow temperature level reached.", tempC, limit)
	default:
		message = fmt.Sprintf("Temperature: %d °C : back to normal range.", tempC)
	}

	_, err = tx.ExecContext(context.Background(), `
		INSERT INTO temp_events (disk_id, occurred_at, temp_celsius, level, message)
		VALUES (?, ?, ?, ?, ?)
	`, diskRowID, occurredAt, tempC, newLevel, message)
	return err
}

// lastTempLevel is the disk's level before this reading and when it was seen;
// "" means the disk never reported a temperature.
//
// note: a database from before disks.temp_level has "" there; the newest event
// stands in, and after pruned or cleared logs the previous reading.
// why: an upgrade must not log a crossing for a steady temperature.
func lastTempLevel(tx *sql.Tx, diskRowID, occurredAt int64, protocol string, t TempThresholds) (level string, at int64, err error) {
	err = tx.QueryRowContext(context.Background(), `SELECT temp_level, temp_level_at FROM disks WHERE id = ?`, diskRowID).Scan(&level, &at)
	if (err != nil && !errors.Is(err, sql.ErrNoRows)) || level != "" {
		return level, at, err
	}
	err = tx.QueryRowContext(context.Background(), `
		SELECT level, occurred_at FROM temp_events
		WHERE disk_id = ?
		ORDER BY occurred_at DESC
		LIMIT 1
	`, diskRowID).Scan(&level, &at)
	if !errors.Is(err, sql.ErrNoRows) {
		return level, at, err
	}
	var celsius int64
	err = tx.QueryRowContext(context.Background(), `
		SELECT a.raw_value, r.collected_at FROM readings r
		JOIN attributes a ON a.reading_id = r.id AND a.attr_id = ?
		WHERE r.disk_id = ? AND r.collected_at < ?
		ORDER BY r.collected_at DESC
		LIMIT 1
	`, AttrTemperature, diskRowID, occurredAt).Scan(&celsius, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	return TempLevel(protocol, celsius, t), at, nil
}

// TempEvent is one temp_events row — a temperature threshold crossing.
type TempEvent struct {
	OccurredAt  int64
	TempCelsius int64
	Level       string
	Message     string
}

// ListTempEvents returns a page of a disk's temperature threshold-crossing
// history, most recent first (CrystalDiskInfo/HDD Sentinel "Log" tab
// equivalent).
func (db *DB) ListTempEvents(diskRowID int64, limit, offset int) ([]TempEvent, error) {
	rows, err := db.QueryContext(context.Background(), `
		SELECT occurred_at, temp_celsius, level, message
		FROM temp_events
		WHERE disk_id = ?
		ORDER BY occurred_at DESC
		LIMIT ? OFFSET ?
	`, diskRowID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []TempEvent
	for rows.Next() {
		var e TempEvent
		if err := rows.Scan(&e.OccurredAt, &e.TempCelsius, &e.Level, &e.Message); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
