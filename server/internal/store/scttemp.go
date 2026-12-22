package store

import (
	"context"
	"database/sql"
	"errors"

	"raymontool/internal/smart"
)

// plausibleSCTTempRange bounds what a real drive temperature reading could
// be — the SCT temperature history's circular buffer is padded with an
// "unrecorded" marker before the drive has logged a full cycle. The ATA SCT
// spec's marker is 0x80, i.e. -128 as a signed byte; that is the only
// sentinel this code relies on, and it falls outside the range below.
// Filtering by physical plausibility instead of matching -128 exactly also
// drops other nonsense (e.g. 200) a drive or smartctl build might emit.
//
// note: 0 °C is INSIDE the range and is kept as a genuine reading.
// why: 0 is not a documented "no reading" marker, and a drive (or a cold
// enclosure) can legitimately report 0 °C; dropping it would silently
// skew min/avg upward and hide a real cold excursion. Do not add 0 to the
// filter without a documented source for it as a sentinel.
const (
	minPlausibleSCTTempC = -60
	maxPlausibleSCTTempC = 120
)

// insertSCTTempReading stores this reading's SCT temperature history
// summary (min/max/average over the drive-internal, finer-grained-than-
// hourly-polling log) — a no-op if the collector's smartctl invocation
// didn't request -l scttemp, the drive doesn't support it, or the table
// it returned has no plausible readings yet (see
// plausibleSCTTempRange's doc comment).
func insertSCTTempReading(tx *sql.Tx, diskRowID, readingID int64, report *smart.Report) error {
	h := report.AtaSctTemperatureHistory
	if h == nil || len(h.Table) == 0 {
		return nil
	}
	var minC, maxC, sumC, n int
	for _, t := range h.Table {
		if t < minPlausibleSCTTempC || t > maxPlausibleSCTTempC {
			continue
		}
		if n == 0 || t < minC {
			minC = t
		}
		if n == 0 || t > maxC {
			maxC = t
		}
		sumC += t
		n++
	}
	if n == 0 {
		return nil
	}
	avgC := sumC / n
	_, err := tx.ExecContext(context.Background(), `
		INSERT INTO sct_temp_readings (disk_id, reading_id, min_celsius, max_celsius, avg_celsius)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (disk_id, reading_id) DO NOTHING
	`, diskRowID, readingID, minC, maxC, avgC)
	return err
}

// SCTTempSummary is the most recent SCT temperature history summary for a
// disk — nil (via GetLatestSCTTemp's *SCTTempSummary return) when the
// drive/collector never reported one (see sct_temp_readings' doc comment).
type SCTTempSummary struct {
	MinCelsius int64
	MaxCelsius int64
	AvgCelsius int64
}

// GetLatestSCTTemp returns the most recent SCT temperature history summary
// for a disk, or nil if none has ever been recorded.
func (db *DB) GetLatestSCTTemp(diskRowID int64) (*SCTTempSummary, error) {
	var s SCTTempSummary
	err := db.QueryRowContext(context.Background(), `
		SELECT min_celsius, max_celsius, avg_celsius
		FROM sct_temp_readings
		WHERE disk_id = ?
		ORDER BY reading_id DESC
		LIMIT 1
	`, diskRowID).Scan(&s.MinCelsius, &s.MaxCelsius, &s.AvgCelsius)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}
