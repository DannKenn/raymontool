package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// recordTempEvent appends a temp_events row only when the temperature
// crosses into a new level (normal -> yellow -> red, or back down) since
// the disk's last recorded event — a disk sitting steadily at 55°C should
// log one "entered red" event, not one row per hourly reading forever.
func recordTempEvent(tx *sql.Tx, diskRowID, occurredAt int64, protocol string, tempC int64, t TempThresholds) error {
	newLevel := TempLevel(protocol, tempC, t)

	// note: the latest event's time is read with its level; a reading older
	// than it is ignored.
	// why: a late/backfilled reading would otherwise insert an event dated
	// before the newest one, and its level change is judged against the wrong
	// predecessor, corrupting the timeline.
	var lastLevel string
	var lastAt int64
	err := tx.QueryRowContext(context.Background(), `
		SELECT level, occurred_at FROM temp_events
		WHERE disk_id = ?
		ORDER BY occurred_at DESC
		LIMIT 1
	`, diskRowID).Scan(&lastLevel, &lastAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if occurredAt < lastAt {
		return nil
	}
	if lastLevel == newLevel {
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
