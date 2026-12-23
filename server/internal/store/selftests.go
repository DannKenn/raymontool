package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"raymontool/internal/smart"
)

// insertSelfTests stores self-test log entries (ATA standard/extended or
// NVMe) for this reading. (disk_id, test_type, power_on_hours) dedupes
// smartctl's whole-log-every-run reporting so re-ingested entries don't
// accumulate duplicate rows. ON CONFLICT DO UPDATE, not DO NOTHING: a
// still-running test keeps the same key across polls while its status
// evolves ("in progress" -> "Completed without error") and
// remaining_percent counts down — DO NOTHING would have permanently
// frozen every test at whatever status its first-seen poll caught it at,
// including never recording a genuinely completed result if the test
// started and finished between two hourly polls.
func insertSelfTests(tx *sql.Tx, diskRowID, readingID int64, report *smart.Report) error {
	insert := func(testType, status string, passed *bool, hours int64, lba *int64, remainingPercent *int) error {
		var passedVal any
		if passed != nil {
			passedVal = boolToInt(*passed)
		}
		var lbaVal any
		if lba != nil {
			lbaVal = *lba
		}
		var remainingVal any
		if remainingPercent != nil {
			remainingVal = *remainingPercent
		}
		_, err := tx.ExecContext(context.Background(), `
			INSERT INTO self_tests (disk_id, reading_id, test_type, status, passed, power_on_hours, failing_lba, remaining_percent)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (disk_id, test_type, power_on_hours) DO UPDATE SET
				reading_id = excluded.reading_id,
				status = excluded.status,
				passed = excluded.passed,
				failing_lba = excluded.failing_lba,
				remaining_percent = excluded.remaining_percent
		`, diskRowID, readingID, testType, status, passedVal, hours, lbaVal, remainingVal)
		return err
	}

	if log := report.AtaSmartSelfTestLog; log != nil {
		for _, tbl := range []*smart.SelfTestLog{log.Standard, log.Extended} {
			if tbl == nil {
				continue
			}
			for _, e := range tbl.Table {
				passed := e.Status.Passed
				remaining := e.Status.RemainingPercent
				if err := insert(e.Type.String, e.Status.String, &passed, e.LifetimeHours, e.LBA, &remaining); err != nil {
					return err
				}
			}
		}
	}
	if log := report.NvmeSelfTestLog; log != nil {
		for _, e := range log.Table {
			passed := nvmeSelfTestPassed(e.SelfTestResult.String)
			if err := insert(e.SelfTestCode.String, e.SelfTestResult.String, passed, e.PowerOnHours, nil, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// nvmeSelfTestPassed derives a pass/fail bool from smartctl's NVMe
// self-test result string — unlike the ATA self-test log, smartctl's NVMe
// self-test entries carry no separate boolean "passed" field, only this
// free-text result. Without deriving it, NVMe self-tests always rendered
// as a neutral gray badge in the UI, never green/red.
func nvmeSelfTestPassed(result string) *bool {
	lower := strings.ToLower(result)
	switch {
	case strings.Contains(lower, "fail"):
		f := false
		return &f
	case strings.Contains(lower, "complet") || strings.Contains(lower, "pass"):
		t := true
		return &t
	default:
		return nil // in-progress, aborted, or an unrecognized result string
	}
}

// SelfTestRow is one self_tests row.
type SelfTestRow struct {
	TestType         string
	Status           string
	Passed           sql.NullBool
	PowerOnHours     int64
	FailingLBA       sql.NullInt64
	RemainingPercent sql.NullInt64
}

// ListSelfTests returns a page of a disk's self-test history, most recent
// first.
func (db *DB) ListSelfTests(diskRowID int64, limit, offset int) ([]SelfTestRow, error) {
	rows, err := db.QueryContext(context.Background(), `
		SELECT test_type, status, passed, power_on_hours, failing_lba, remaining_percent
		FROM self_tests
		WHERE disk_id = ?
		ORDER BY power_on_hours DESC
		LIMIT ? OFFSET ?
	`, diskRowID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []SelfTestRow
	for rows.Next() {
		var r SelfTestRow
		if err := rows.Scan(&r.TestType, &r.Status, &r.Passed, &r.PowerOnHours, &r.FailingLBA, &r.RemainingPercent); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ActiveSelfTest is a currently-running self-test on a disk — see
// GetActiveSelfTest. No TestType field: smartctl's live status field
// (ata_smart_data.self_test.status) reports progress but never which
// test (short/long/conveyance) is running — that's only recorded once
// the test finishes, in the separate self-test LOG (see SelfTestRow).
type ActiveSelfTest struct {
	Status           string
	RemainingPercent int
}

// GetActiveSelfTest returns the disk's in-progress self-test, if any,
// from the live status snapshot (see schema.sql's live_selftest_status
// doc comment for why this can't come from the self_tests log table —
// confirmed live, a genuinely running test has no row there at all until
// it finishes/aborts). Used to disable "start a new self-test" buttons on
// the actions page instead of letting a click fail outright with
// smartctl's "Can't start self-test without aborting current test" error,
// which is confusing without already knowing there's one running. nil
// means no test is currently running.
//
// note: a status starting with "no " is idle even though it contains "in progress".
// why: an idle NVMe drive reports "No self-test in progress".
func (db *DB) GetActiveSelfTest(diskRowID int64) (*ActiveSelfTest, error) {
	var status sql.NullString
	var remaining sql.NullInt64
	err := db.QueryRowContext(context.Background(), `
		SELECT live_selftest_status, live_selftest_remaining_percent FROM disks WHERE id = ?
	`, diskRowID).Scan(&status, &remaining)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	lower := strings.ToLower(status.String)
	if !status.Valid || !strings.Contains(lower, "in progress") || strings.HasPrefix(lower, "no ") {
		return nil, nil
	}
	return &ActiveSelfTest{Status: status.String, RemainingPercent: int(remaining.Int64)}, nil
}

// SetLiveSelfTestStatus records the drive's current self-test status
// snapshot (see schema.sql's live_selftest_status doc comment) — called
// on every full ingest pass and every collector lightweight poll alike,
// always overwriting whatever was there, since this is "what the drive
// says right now," never a history to preserve.
func (db *DB) SetLiveSelfTestStatus(diskRowID int64, status string, remainingPercent int) error {
	_, err := db.ExecContext(context.Background(), `
		UPDATE disks SET live_selftest_status = ?, live_selftest_remaining_percent = ? WHERE id = ?
	`, status, remainingPercent, diskRowID)
	return err
}

// updateLiveSelfTestStatusTx is SetLiveSelfTestStatus's transaction-scoped
// twin, called from InsertReading's own tx during a full ingest pass — a
// full smartctl -x report carries the live status too (see
// smart.Report.LiveSelfTest), so a full pass keeps it current even between
// the collector's lightweight polls. A no-op if the report has none (SCSI,
// or a drive that doesn't support self-tests).
//
// note: only the disk's newest reading sets the status.
// why: an old reading that arrives late (an agent's backlog) would bring a
// long finished test back to "running".
func updateLiveSelfTestStatusTx(tx *sql.Tx, diskRowID, collectedAt int64, report *smart.Report) error {
	status, remaining, ok := report.LiveSelfTest()
	if !ok {
		return nil
	}
	_, err := tx.ExecContext(context.Background(), `
		UPDATE disks SET live_selftest_status = ?, live_selftest_remaining_percent = ?
		WHERE id = ? AND NOT EXISTS (SELECT 1 FROM readings WHERE disk_id = ? AND collected_at > ?)
	`, status, remaining, diskRowID, diskRowID, collectedAt)
	return err
}
