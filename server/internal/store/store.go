// Package store wraps the SQLite database: schema bootstrap and the
// inserts/queries the collector-ingest and HTTP layers need.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"raymontool/internal/lib"
	"raymontool/internal/smart"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

func timeNowUnix() int64 { return time.Now().Unix() }

// fallbackLogger is what a *DB logs through until the caller wires in the
// process's real configured logger via SetLogger (see cmd/raymontool/
// main.go) — never used in normal operation, only as a safety net for a
// DB opened by a path that skips that wiring (e.g. some test helpers).
var fallbackLogger = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{AddSource: true}))

// DB wraps *sql.DB with this package's schema/migration bootstrap — every
// query/exec method on the embedded *sql.DB is available directly on DB.
type DB struct {
	*sql.DB
	logger *slog.Logger
	// note: systemsMu protects the set of systems for as long as one report is
	// being stored (read side) or a system is being removed (write side).
	// why: a report authenticated before the removal would otherwise re-create
	// its disks under a prefix that no system owns.
	systemsMu sync.RWMutex
	// logged keeps a lasting database failure seen by page views to one line.
	logged lib.LogGate
}

// SetLogger replaces db's logger with the process's real injected
// *slog.Logger (carrying whatever base attrs main wired in) — package-level
// slog.* calls bypass that, so every store method logs through db.logger
// instead (see noglobalslog).
func (db *DB) SetLogger(l *slog.Logger) { db.logger = l }

// Logger returns db's logger, for callers outside this package (ingest)
// that hold a *DB and want to log through the same injected logger rather
// than a package-level slog.* call.
func (db *DB) Logger() *slog.Logger { return db.logger }

// sqlOpen is database/sql's Open, indirected so tests can force the
// open-failure branch.
//
// note: only tests reassign it, always restoring it in t.Cleanup.
// why: sql.Open with a registered driver never fails on its own, so the
// error branch is otherwise unreachable.
var sqlOpen = sql.Open

// Open opens (creating if needed) the SQLite database at path and applies
// schema.sql. WAL + foreign_keys are set inside schema.sql itself so every
// opener gets the same pragmas.
func Open(path string) (*DB, error) {
	// foreign_keys and busy_timeout are per-connection settings in SQLite —
	// unlike journal_mode=WAL (a database-file-level setting that persists
	// for every future connection automatically), these reset to off/0 on
	// each new connection. Now that MaxOpenConns > 1, setting them only via
	// schema.sql's PRAGMA Exec (which ran once, on whichever connection
	// happened to serve it) would silently leave every other pool
	// connection without FK enforcement or a busy retry. Setting them in
	// the DSN applies them to every connection modernc.org/sqlite opens.
	dsn := path + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	sqlDB, err := sqlOpen("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	// WAL mode (see schema.sql) allows concurrent readers alongside one
	// writer — capping to a single connection serialized EVERY request
	// (including plain HTTP page reads and /healthz) behind whatever the
	// hourly ingest transaction was doing, so a slow ingest run could make
	// the whole UI (and the Docker healthcheck) hang. A small pool lets
	// reads proceed concurrently; SQLite's own locking still serializes
	// actual writes safely, it does not need application-level help. The
	// busy_timeout in schema.sql covers the remaining brief write/write or
	// read/write contention instead of failing immediately with
	// "database is locked".
	sqlDB.SetMaxOpenConns(4)

	if _, err := sqlDB.ExecContext(context.Background(), schemaSQL); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("store: apply schema: %w", err)
	}
	if err := migrateErrorLogFirstSeen(sqlDB); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("store: migrate error_log_entries: %w", err)
	}
	for _, m := range columnMigrations {
		if err := addColumnIfMissing(sqlDB, m.table, m.column, m.ddl); err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("store: migrate %s.%s: %w", m.table, m.column, err)
		}
	}
	return &DB{DB: sqlDB, logger: fallbackLogger}, nil
}

type columnMigration struct {
	table, column, ddl string
}

var columnMigrations = []columnMigration{
	{"disks", "last_smartctl_message", `TEXT DEFAULT ''`},
	{"disks", "last_smartctl_severity", `TEXT DEFAULT ''`},
	{"disks", "smart_alert_sent", `INTEGER NOT NULL DEFAULT 0`},
	{"self_tests", "remaining_percent", `INTEGER`},
	{"disks", "security_state", `TEXT DEFAULT ''`},
	{"disks", "security_frozen", `INTEGER NOT NULL DEFAULT 0`},
	{"disks", "power_mode", `TEXT DEFAULT ''`},
	{"disks", "sct_erc_read_deciseconds", `INTEGER`},
	{"disks", "sct_erc_write_deciseconds", `INTEGER`},
	{"pending_actions", "result", `TEXT DEFAULT ''`},
	{"disks", "interface_speed_current", `TEXT DEFAULT ''`},
	{"disks", "interface_speed_max", `TEXT DEFAULT ''`},
	{"disks", "daily_selftest_enabled", `INTEGER NOT NULL DEFAULT 0`},
	{"disks", "live_selftest_status", `TEXT DEFAULT ''`},
	{"disks", "live_selftest_remaining_percent", `INTEGER`},
	{"disks", "readings_cleared_before", `INTEGER NOT NULL DEFAULT 0`},
	{"disks", "temp_level", `TEXT NOT NULL DEFAULT ''`},
	{"disks", "temp_level_at", `INTEGER NOT NULL DEFAULT 0`},
}

// addColumnIfMissing runs `ALTER TABLE table ADD COLUMN column columnDDL`
// exactly once per database — schema.sql's CREATE TABLE IF NOT EXISTS is a
// no-op against an already-existing table, so a column added after a
// table's first release needs this instead, or existing installs hit "no
// such column" the moment code that reads/writes it runs.
func addColumnIfMissing(sqlDB *sql.DB, table, column, columnDDL string) error {
	hasColumn, err := tableHasColumn(sqlDB, table, column)
	if err != nil {
		return err
	}
	if hasColumn {
		return nil
	}

	_, err = sqlDB.ExecContext(context.Background(), `ALTER TABLE `+table+` ADD COLUMN `+column+` `+columnDDL)
	return err
}

// tableHasColumn reports whether table has a column named column.
//
// note: uses the pragma_table_info table-valued function with a bound name
// and a single-row COUNT(*) instead of iterating PRAGMA table_info rows.
// why: one QueryRow+Scan has no per-row Scan/rows.Err() steps that can only
// fail on a broken driver, and column names stay bound parameters. table is
// bound too (pragma_table_info accepts it as an argument).
func tableHasColumn(sqlDB *sql.DB, table, column string) (bool, error) {
	var n int
	err := sqlDB.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// migrateErrorLogFirstSeen adds error_log_entries.first_seen_collected_at
// for databases created before that column existed — schema.sql's CREATE
// TABLE IF NOT EXISTS is a no-op against an already-existing table, so a
// new NOT NULL column there needs its own explicit ALTER TABLE, or every
// existing install would hit "no such column" the moment insertErrorLogEntries
// runs. Existing rows are backfilled from their linked reading's
// collected_at — the closest available approximation of "when was this
// error first seen" for entries ingested before this column existed. An
// entry whose reading no longer exists (an orphan left by a period when
// foreign keys were not enforced on every pooled connection) has no
// reading to take a time from; it is backfilled with 0 ("oldest possible")
// so the NOT NULL column accepts it and PruneLogs ages it out, instead of
// the whole UPDATE failing and Open refusing to start the server.
func migrateErrorLogFirstSeen(sqlDB *sql.DB) error {
	hasColumn, err := tableHasColumn(sqlDB, "error_log_entries", "first_seen_collected_at")
	if err != nil {
		return err
	}
	if hasColumn {
		return nil
	}

	if _, err := sqlDB.ExecContext(context.Background(), `ALTER TABLE error_log_entries ADD COLUMN first_seen_collected_at INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	_, err = sqlDB.ExecContext(context.Background(), `
		UPDATE error_log_entries
		SET first_seen_collected_at = COALESCE(
			(SELECT collected_at FROM readings WHERE readings.id = error_log_entries.reading_id), 0)
		WHERE first_seen_collected_at = 0
	`)
	return err
}

// OpenReadOnly opens path without applying schema.sql — used by
// internal/backup, which only needs to run VACUUM INTO against an existing
// DB and must not attempt any DDL. Applying schema.sql's CREATE TABLE
// statements would fail outright if the source volume is mounted read-only.
func OpenReadOnly(path string) (*DB, error) {
	// SQLite only honors the mode=ro query parameter when the filename is a
	// "file:" URI; with a bare path it is silently ignored, which made this
	// handle read-write and let it create an empty database at a mistyped
	// path (so a backup of a wrong dbPath "succeeded" with an empty
	// snapshot). In a URI, '%', '?' and '#' in the path itself must be
	// escaped so they are not read as URI syntax.
	escaped := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
	dsn := "file:" + escaped + "?_pragma=busy_timeout(5000)&mode=ro"
	sqlDB, err := sqlOpen("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open %s (read-only): %w", path, err)
	}
	return &DB{DB: sqlDB, logger: fallbackLogger}, nil
}

// sql64Bool scans SQLite's 0/1 INTEGER into a Go bool.
type sql64Bool bool

func (b *sql64Bool) Scan(src interface{}) error {
	switch v := src.(type) {
	case int64:
		*b = v != 0
	case nil:
		*b = false
	default:
		*b = false
	}
	return nil
}

// healthUnknown is the smart_passed value of a reading without a verdict; 0 is
// failed and 1 passed.
//
// note: 2, not NULL or a negative number.
// why: the column is NOT NULL (existing rows stay valid without a table
// rebuild), and weekly aggregation takes MIN, so unknown must never outrank a
// real verdict.
const healthUnknown = 2

// healthValue is the smart_passed column value of a verdict.
func healthValue(s smart.Status) int {
	if s.Unknown {
		return healthUnknown
	}
	return boolToInt(s.Passed)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// DBSizeBytes returns the current SQLite database size in bytes (best-effort; 0 on error).
func (db *DB) DBSizeBytes(ctx context.Context) uint64 {
	var size uint64
	err := db.QueryRowContext(ctx, `SELECT page_count * page_size FROM pragma_page_count(), pragma_page_size()`).Scan(&size)
	// note: a cancelled request says nothing about the database; logged once
	// until a query works again.
	// why: every page view asks.
	if !errors.Is(err, context.Canceled) && db.logged.Failed("size", err) {
		db.Logger().Warn("store: database size", "err", err)
	}
	if err != nil {
		return 0
	}
	return size
}
