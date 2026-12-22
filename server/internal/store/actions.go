package store

import (
	"context"
	"database/sql"

	"raymontool/internal/smartctlopts"
)

// ValidActions, ValidSmartctlDevices, ValidSmartctlNocheck re-export
// smartctlopts' whitelists — kept accessible as store.* since callers
// (notably httpserver) already reference them that way, while the actual
// values live in internal/smartctlopts so cmd/collector (a host CLI that
// never touches SQLite) can depend on just the whitelists without pulling
// in modernc.org/sqlite and everything else this package imports.
var (
	ValidActions         = smartctlopts.ValidActions
	ValidSmartctlDevices = smartctlopts.ValidDevices
	ValidSmartctlNocheck = smartctlopts.ValidNocheck
)

// EnqueueAction records a pending smartctl action for a disk (by its by-id
// name), to be picked up and run by the collector on its next tick.
func (db *DB) EnqueueAction(diskID, action string, now int64) error {
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO pending_actions (disk_id, action, created_at)
		VALUES (?, ?, ?)
	`, diskID, action, now)
	return err
}

// PendingAction is one unexecuted row for the collector to act on.
type PendingAction struct {
	ID     int64
	Action string
}

// ListPendingActions returns a disk's unexecuted actions, oldest first.
func (db *DB) ListPendingActions(diskID string) ([]PendingAction, error) {
	rows, err := db.QueryContext(context.Background(), `
		SELECT id, action FROM pending_actions
		WHERE disk_id = ? AND executed_at IS NULL
		ORDER BY created_at ASC
	`, diskID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []PendingAction
	for rows.Next() {
		var a PendingAction
		if err := rows.Scan(&a.ID, &a.Action); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// MarkActionExecuted records that the collector ran an action (so it's not
// picked up again on the next poll) along with smartctl's own output for
// it — previously this only recorded a timestamp, so a "pending" action
// that had actually already run and failed looked identical in the UI to
// one still waiting on the collector, with no way to tell which.
func (db *DB) MarkActionExecuted(actionID, now int64, result string) error {
	_, err := db.ExecContext(context.Background(), `UPDATE pending_actions SET executed_at = ?, result = ? WHERE id = ?`, now, result, actionID)
	return err
}

// ActionHistoryRow is one row of a disk's smartctl action history —
// executed and still-pending actions both, for display on the disk detail
// page.
type ActionHistoryRow struct {
	Action     string
	CreatedAt  int64
	ExecutedAt sql.NullInt64
	// Result is smartctl's own stdout+stderr for this action (see
	// cmd/collector's runPendingActions and handleAPIActionDone) — empty
	// until executed, or if an older collector build never sent it.
	Result string
}

// ListRecentActions returns a page of a disk's action history (executed
// and pending), most recent first — for display on the disk detail page.
//
// note: ordered by created_at DESC, id DESC only; executed and pending rows
// are interleaved by request time.
// why: the previous ORDER BY (executed_at IS NULL), created_at DESC sorted
// every executed row BEFORE every pending one, so with pagination a request
// the user had just made (still pending) was pushed behind all older,
// finished requests — onto the last page — contradicting "most recent
// first". id breaks ties between requests enqueued in the same second so
// paging is deterministic.
func (db *DB) ListRecentActions(diskID string, limit, offset int) ([]ActionHistoryRow, error) {
	rows, err := db.QueryContext(context.Background(), `
		SELECT action, created_at, executed_at, result FROM pending_actions
		WHERE disk_id = ?
		ORDER BY created_at DESC, id DESC
		LIMIT ? OFFSET ?
	`, diskID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []ActionHistoryRow
	for rows.Next() {
		var a ActionHistoryRow
		if err := rows.Scan(&a.Action, &a.CreatedAt, &a.ExecutedAt, &a.Result); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
