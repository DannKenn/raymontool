package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ErrNoSystem means no system matches the given ID or token.
var ErrNoSystem = errors.New("no such system")

// System is one remote machine that reports through raymontool-agent.
type System struct {
	ID       int64
	Name     string
	LastSeen int64  // unix time of the newest report, 0 before the first one
	Report   string // newest host metrics as JSON, "" before the first one
}

// AddSystem registers a system under the hash of its token.
func (db *DB) AddSystem(name, tokenHash string, now int64) (int64, error) {
	res, err := db.ExecContext(context.Background(),
		`INSERT INTO systems (name, token_hash, created_at) VALUES (?, ?, ?)`, name, tokenHash, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// SystemByToken returns the system owning a token hash.
func (db *DB) SystemByToken(tokenHash string) (int64, error) {
	var id int64
	err := db.QueryRowContext(context.Background(), `SELECT id FROM systems WHERE token_hash = ?`, tokenHash).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNoSystem
	}
	return id, err
}

// HoldSystem keeps system id from being removed until release is called. It
// returns ErrNoSystem, holding nothing, when the system is already gone.
func (db *DB) HoldSystem(id int64) (release func(), err error) {
	db.systemsMu.RLock()
	var found int64
	if err := db.QueryRowContext(context.Background(), `SELECT id FROM systems WHERE id = ?`, id).Scan(&found); err != nil {
		db.systemsMu.RUnlock()
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNoSystem
		}
		return nil, err
	}
	return db.systemsMu.RUnlock, nil
}

// SaveSystemReport stores a system's newest metrics.
func (db *DB) SaveSystemReport(id int64, report string, now int64) error {
	_, err := db.ExecContext(context.Background(), `UPDATE systems SET report = ?, last_seen = ? WHERE id = ?`, report, now, id)
	return err
}

// ListSystems returns every system ordered by name.
func (db *DB) ListSystems() ([]System, error) {
	rows, err := db.QueryContext(context.Background(), `SELECT id, name, last_seen, report FROM systems ORDER BY name COLLATE NOCASE, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []System
	for rows.Next() {
		var s System
		if err := rows.Scan(&s.ID, &s.Name, &s.LastSeen, &s.Report); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// RemoveSystem deletes a system (revoking its token) together with its disks,
// their history and their queued actions. diskPrefix is the start of its disk
// IDs; it contains no LIKE wildcards (see fleet.Prefix).
//
// note: one transaction.
// why: a half-removed system would leave disks nobody can delete.
func (db *DB) RemoveSystem(id int64, diskPrefix string) error {
	// note: held for the whole transaction; waits for reports being stored.
	db.systemsMu.Lock()
	defer db.systemsMu.Unlock()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	// note: a no-op after Commit.
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM systems WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(ErrNoSystem, err)
	}
	// note: readings, attributes and logs go with the disk rows (ON DELETE CASCADE).
	if _, err := tx.ExecContext(ctx, `DELETE FROM disks WHERE disk_id LIKE ? || '%'`, diskPrefix); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM pending_actions WHERE disk_id LIKE ? || '%'`, diskPrefix); err != nil {
		return err
	}
	return tx.Commit()
}

// ListSystemDiskIDs returns the stored IDs of all disks under diskPrefix.
func (db *DB) ListSystemDiskIDs(diskPrefix string) (map[string]bool, error) {
	rows, err := db.QueryContext(context.Background(), `SELECT disk_id FROM disks WHERE disk_id LIKE ? || '%'`, diskPrefix)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// HasReadingNear reports whether the disk has a reading less than gap seconds
// from at, other than one at exactly that time.
//
// why: the exact time is the same reading sent again, which InsertReading
// already ignores.
func (db *DB) HasReadingNear(diskID string, at, gap int64) (bool, error) {
	var near sql64Bool
	err := db.QueryRowContext(context.Background(), `
		SELECT EXISTS (
			SELECT 1 FROM readings r JOIN disks d ON d.id = r.disk_id
			WHERE d.disk_id = ? AND r.collected_at > ? AND r.collected_at < ? AND r.collected_at != ?
		)
	`, diskID, at-gap, at+gap, at).Scan(&near)
	return bool(near), err
}

// SystemAction is a queued action for one of a system's disks.
type SystemAction struct {
	ID     int64
	DiskID string
	Action string
}

// ListSystemActions returns the unexecuted actions of all disks under diskPrefix, oldest first.
func (db *DB) ListSystemActions(diskPrefix string) ([]SystemAction, error) {
	rows, err := db.QueryContext(context.Background(), `
		SELECT id, disk_id, action FROM pending_actions
		WHERE disk_id LIKE ? || '%' AND executed_at IS NULL
		ORDER BY created_at, id
	`, diskPrefix)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SystemAction
	for rows.Next() {
		var a SystemAction
		if err := rows.Scan(&a.ID, &a.DiskID, &a.Action); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// MarkSystemActionExecuted is MarkActionExecuted limited to a system's own disks.
//
// why: an agent must not be able to close another machine's action.
func (db *DB) MarkSystemActionExecuted(actionID int64, diskPrefix string, now int64, result string) error {
	_, err := db.ExecContext(context.Background(), `
		UPDATE pending_actions SET executed_at = ?, result = ?
		WHERE id = ? AND executed_at IS NULL AND disk_id LIKE ? || '%'
	`, now, result, actionID, diskPrefix)
	return err
}
