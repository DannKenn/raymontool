package store

import (
	"context"
	"fmt"
)

// WeeklyAttrValue is one attribute's aggregated values for a single week —
// Name is resolved from the most recent attributes.attr_name this disk
// ever reported for AttrID (see attrNamesForDisk), not stored in
// weekly_summary itself, so a renamed/newly-recognized attribute always
// shows its current name rather than whatever name existed when that
// week's row was first written.
type WeeklyAttrValue struct {
	AttrID    int
	Name      string
	AvgValue  *float64
	MaxValue  *int64
	LastValue *int64
}

// WeeklyGroup bundles every attribute aggregated for one ISO week into a
// single row — weekly_summary itself stores one row per (disk, attr,
// week), but the weekly page renders one row per WEEK, all of that week's
// attributes inline, so a disk with 15 tracked attributes doesn't read as
// "15 log entries" for what is actually one week.
type WeeklyGroup struct {
	WeekStart   int64
	WorstHealth int
	Attrs       []WeeklyAttrValue
}

// ListWeeklySummary returns one WeeklyGroup per ISO week for a disk, most
// recent week first, each with every tracked attribute's values attached.
func (db *DB) ListWeeklySummary(diskRowID int64) ([]WeeklyGroup, error) {
	names, err := attrNamesForDisk(db, diskRowID)
	if err != nil {
		return nil, err
	}

	rows, err := db.QueryContext(context.Background(), `
		SELECT week_start, attr_id, avg_value, max_value, last_value, worst_health
		FROM weekly_summary
		WHERE disk_id = ?
		ORDER BY week_start DESC, attr_id ASC
	`, diskRowID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	// Rows arrive pre-sorted by week_start (query's ORDER BY above), so
	// consecutive same-week rows can be folded into the current group
	// without a second pass or a map keyed by week_start.
	var out []WeeklyGroup
	for rows.Next() {
		var weekStart int64
		var attrID int
		var avg *float64
		var max, last *int64
		var worstHealth int
		if err := rows.Scan(&weekStart, &attrID, &avg, &max, &last, &worstHealth); err != nil {
			return nil, err
		}

		if len(out) == 0 || out[len(out)-1].WeekStart != weekStart {
			out = append(out, WeeklyGroup{WeekStart: weekStart, WorstHealth: worstHealth})
		}
		g := &out[len(out)-1]
		name := names[attrID]
		if name == "" {
			name = fmt.Sprintf("#%d", attrID)
		}
		g.Attrs = append(g.Attrs, WeeklyAttrValue{AttrID: attrID, Name: name, AvgValue: avg, MaxValue: max, LastValue: last})
	}
	return out, rows.Err()
}

// attrNamesForDisk returns the most recently reported attr_name for every
// attr_id this disk has ever had a reading for. SQLite's documented
// "bare column alongside a single MAX() aggregate" behavior (the bare
// columns take their values from the row containing the max) is what
// makes a.attr_name here reflect the newest reading per attr_id, not an
// arbitrary one — without relying on a second correlated subquery.
func attrNamesForDisk(db *DB, diskRowID int64) (map[int]string, error) {
	rows, err := db.QueryContext(context.Background(), `
		SELECT a.attr_id, a.attr_name, MAX(r.collected_at)
		FROM attributes a
		JOIN readings r ON r.id = a.reading_id
		WHERE r.disk_id = ?
		GROUP BY a.attr_id
	`, diskRowID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	names := map[int]string{}
	for rows.Next() {
		var attrID int
		var name string
		var collectedAt int64
		if err := rows.Scan(&attrID, &name, &collectedAt); err != nil {
			return nil, err
		}
		names[attrID] = name
	}
	return names, rows.Err()
}
