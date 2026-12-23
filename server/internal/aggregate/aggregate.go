// Package aggregate computes weekly per-disk, per-attribute summaries from
// raw readings/attributes rows, per the rules:
//
//	194 (Temperature)                 -> AVG and MAX
//	1,5,197,198,199 (error counters)  -> MAX only
//	9 (Power_On_Hours)                -> LAST value
//	SMART overall health              -> worst result in the period
//	22 (Unknown_Attribute)             -> stored raw, never aggregated
package aggregate

import (
	"context"
	"fmt"
	"time"

	"raymontool/internal/store"
)

// pendingWeek is one (disk, ISO week) whose readings changed since it was
// last aggregated, carrying the fingerprint to record once it is done.
//
// note: readingCount/maxReadingID are taken BEFORE aggregating.
// why: a reading inserted while the week is being aggregated changes the
// fingerprint, so the next Run picks it up instead of being marked done.
type pendingWeek struct {
	diskRowID    int64
	weekStart    int64
	readingCount int64
	maxReadingID int64
}

// Run recomputes the weekly summary of every (disk, ISO week) whose readings
// changed since that pair was last aggregated — late-ingested readings, new
// disks in an old week, pruned readings and the in-progress week all included
// — and nothing else. Safe to re-run: weekly_summary rows are upserted and a
// second Run with no new readings does no work.
func Run(db *store.DB) error {
	pending, err := pendingWeeks(db)
	if err != nil {
		return err
	}
	for _, pw := range pending {
		if err := aggregateDiskWeek(db, pw.diskRowID, pw.weekStart, pw.weekStart+weekSeconds); err != nil {
			return fmt.Errorf("aggregate: week %s: disk %d: %w", time.Unix(pw.weekStart, 0).Format(time.RFC3339), pw.diskRowID, err)
		}
		if err := markAggregated(db, pw); err != nil {
			return fmt.Errorf("aggregate: week %s: disk %d: %w", time.Unix(pw.weekStart, 0).Format(time.RFC3339), pw.diskRowID, err)
		}
	}
	return nil
}

// weekSeconds is the length of one ISO week.
const weekSeconds = 7 * 24 * 3600

// pendingWeeks returns every (disk, week) whose current readings fingerprint
// (row count + highest reading id) differs from the one recorded in
// weekly_aggregated when it was last aggregated, or that was never
// aggregated. The fingerprint is a plain change detector: a late reading
// raises max id and count, a prune lowers the count, and a week whose only
// attributes are never aggregated (e.g. attribute 22) is still marked done
// by Run, so it is not pending forever.
//
// note: the week bucket is computed in SQL (floor to Monday 00:00 UTC,
// epoch 0 is a Thursday so Monday is offset 345600), matching weekStart.
// why: one grouped query over the (disk_id, collected_at) index instead of
// loading every timestamp into Go each tick.
func pendingWeeks(db *store.DB) ([]pendingWeek, error) {
	rows, err := db.QueryContext(context.Background(), `
		SELECT r.disk_id, r.week, r.cnt, r.max_id
		FROM (
			SELECT disk_id,
			       collected_at - (((collected_at - 345600) % 604800) + 604800) % 604800 AS week,
			       COUNT(*) AS cnt, MAX(id) AS max_id
			FROM readings GROUP BY disk_id, week
		) r
		LEFT JOIN weekly_aggregated w ON w.disk_id = r.disk_id AND w.week_start = r.week
		WHERE w.disk_id IS NULL OR w.reading_count != r.cnt OR w.max_reading_id != r.max_id
		ORDER BY r.week, r.disk_id
	`)
	if err != nil {
		return nil, fmt.Errorf("query pending weeks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []pendingWeek
	for rows.Next() {
		var pw pendingWeek
		if err := rows.Scan(&pw.diskRowID, &pw.weekStart, &pw.readingCount, &pw.maxReadingID); err != nil {
			return nil, err
		}
		out = append(out, pw)
	}
	return out, rows.Err()
}

// markAggregated records the fingerprint a (disk, week) was aggregated at.
func markAggregated(db *store.DB, pw pendingWeek) error {
	if _, err := db.ExecContext(context.Background(), `
		INSERT INTO weekly_aggregated (disk_id, week_start, reading_count, max_reading_id)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (disk_id, week_start) DO UPDATE SET
			reading_count = excluded.reading_count,
			max_reading_id = excluded.max_reading_id
	`, pw.diskRowID, pw.weekStart, pw.readingCount, pw.maxReadingID); err != nil {
		return fmt.Errorf("mark aggregated: %w", err)
	}
	return nil
}

// weekStart returns the unix timestamp of Monday 00:00 UTC for the ISO week
// containing ts.
func weekStart(ts int64) int64 {
	t := time.Unix(ts, 0).UTC()
	weekday := int(t.Weekday())
	if weekday == 0 { // Sunday -> ISO day 7
		weekday = 7
	}
	daysSinceMonday := weekday - 1
	monday := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -daysSinceMonday)
	return monday.Unix()
}

func aggregateDiskWeek(db *store.DB, diskRowID, start, end int64) error {
	worstHealth, err := worstHealthInRange(db, diskRowID, start, end)
	if err != nil {
		return fmt.Errorf("worst health: %w", err)
	}

	attrIDs, err := attrIDsInRange(db, diskRowID, start, end)
	if err != nil {
		return fmt.Errorf("attr ids: %w", err)
	}

	for _, attrID := range attrIDs {
		var avgVal *float64
		var maxVal, lastVal *int64

		switch {
		case attrID == store.AttrTemperature:
			avgVal, maxVal, err = avgMax(db, diskRowID, attrID, start, end)
		case attrID == store.AttrNvmeCriticalWarning:
			// Bitmask of independent warning flags, not a counter: MAX
			// would silently merge two different single-bit readings from
			// different days into a combined value that was never
			// actually observed, and could hide that an earlier bit was
			// ever raised at all if a later reading cleared it. OR-ing
			// every raw value seen this week preserves "was this bit ever
			// set," which is the only thing worth reporting for a
			// bitmask field.
			maxVal, err = bitwiseOrValue(db, diskRowID, attrID, start, end)
		case store.MaxOnly(attrID):
			_, maxVal, err = avgMax(db, diskRowID, attrID, start, end)
		case store.MinOnly(attrID):
			maxVal, err = minValue(db, diskRowID, attrID, start, end)
		case attrID == store.AttrPowerOnHours:
			lastVal, err = lastValue(db, diskRowID, attrID, start, end)
		default:
			// No defined rule for this attribute ID: skip. Covers ID 22
			// (Unknown_Attribute, no defined aggregation per rules) and any
			// new attribute ID that needs an explicit rule added above,
			// not a silent guess.
			continue
		}
		if err != nil {
			return fmt.Errorf("attr %d: %w", attrID, err)
		}

		if _, err := db.ExecContext(context.Background(), `
			INSERT INTO weekly_summary (disk_id, attr_id, week_start, avg_value, max_value, last_value, worst_health)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (disk_id, attr_id, week_start) DO UPDATE SET
				avg_value = excluded.avg_value,
				max_value = excluded.max_value,
				last_value = excluded.last_value,
				worst_health = excluded.worst_health
		`, diskRowID, attrID, start, avgVal, maxVal, lastVal, worstHealth); err != nil {
			return fmt.Errorf("upsert weekly_summary: %w", err)
		}
	}
	return nil
}

func worstHealthInRange(db *store.DB, diskRowID, start, end int64) (int, error) {
	// smart_passed: 0 failed, 1 passed, 2 unknown. MIN lets failed beat passed
	// and any real verdict beat unknown.
	var worst int
	err := db.QueryRowContext(context.Background(), `
		SELECT MIN(smart_passed) FROM readings
		WHERE disk_id = ? AND collected_at >= ? AND collected_at < ?
	`, diskRowID, start, end).Scan(&worst)
	return worst, err
}

func attrIDsInRange(db *store.DB, diskRowID, start, end int64) ([]int, error) {
	rows, err := db.QueryContext(context.Background(), `
		SELECT DISTINCT a.attr_id
		FROM attributes a
		JOIN readings r ON r.id = a.reading_id
		WHERE r.disk_id = ? AND r.collected_at >= ? AND r.collected_at < ?
	`, diskRowID, start, end)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func avgMax(db *store.DB, diskRowID int64, attrID int, start, end int64) (*float64, *int64, error) {
	var avg *float64
	var max *int64
	err := db.QueryRowContext(context.Background(), `
		SELECT AVG(a.raw_value), MAX(a.raw_value)
		FROM attributes a
		JOIN readings r ON r.id = a.reading_id
		WHERE r.disk_id = ? AND a.attr_id = ? AND r.collected_at >= ? AND r.collected_at < ?
	`, diskRowID, attrID, start, end).Scan(&avg, &max)
	return avg, max, err
}

// minValue returns the minimum raw_value in range — stored into
// weekly_summary's max_value column (reused as "worst value observed" for
// MinOnly attributes like NVMe available spare, where lower is worse).
func minValue(db *store.DB, diskRowID int64, attrID int, start, end int64) (*int64, error) {
	var min *int64
	err := db.QueryRowContext(context.Background(), `
		SELECT MIN(a.raw_value)
		FROM attributes a
		JOIN readings r ON r.id = a.reading_id
		WHERE r.disk_id = ? AND a.attr_id = ? AND r.collected_at >= ? AND r.collected_at < ?
	`, diskRowID, attrID, start, end).Scan(&min)
	return min, err
}

// bitwiseOrValue ORs together every raw_value seen in range — SQLite has
// no built-in bitwise-OR aggregate, so this is done in Go. Stored into
// weekly_summary's max_value column (reused as "combined bits seen" for
// bitmask attributes like NVMe critical_warning).
func bitwiseOrValue(db *store.DB, diskRowID int64, attrID int, start, end int64) (*int64, error) {
	rows, err := db.QueryContext(context.Background(), `
		SELECT a.raw_value
		FROM attributes a
		JOIN readings r ON r.id = a.reading_id
		WHERE r.disk_id = ? AND a.attr_id = ? AND r.collected_at >= ? AND r.collected_at < ?
	`, diskRowID, attrID, start, end)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var result int64
	var seen bool
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		result |= v
		seen = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !seen {
		return nil, nil
	}
	return &result, nil
}

func lastValue(db *store.DB, diskRowID int64, attrID int, start, end int64) (*int64, error) {
	var last *int64
	err := db.QueryRowContext(context.Background(), `
		SELECT a.raw_value
		FROM attributes a
		JOIN readings r ON r.id = a.reading_id
		WHERE r.disk_id = ? AND a.attr_id = ? AND r.collected_at >= ? AND r.collected_at < ?
		ORDER BY r.collected_at DESC
		LIMIT 1
	`, diskRowID, attrID, start, end).Scan(&last)
	return last, err
}
