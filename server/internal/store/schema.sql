-- raymontool schema. SQLite, no CGo (modernc.org/sqlite).
-- foreign_keys and busy_timeout are set per-connection via the DSN in
-- store.Open (see comment there) rather than here — this Exec only runs
-- once against a single connection, which isn't enough now that the pool
-- allows more than one.
PRAGMA journal_mode = WAL;
-- Explicit rather than relying on SQLite's compiled-in default (also 1000)
-- so the WAL file's growth bound is documented here, not implicit.
PRAGMA wal_autocheckpoint = 1000;

-- One row per physical disk, keyed by its by-id name (stable across reboots,
-- unlike /dev/sdX).
CREATE TABLE IF NOT EXISTS disks (
	id            INTEGER PRIMARY KEY,
	disk_id       TEXT NOT NULL UNIQUE, -- e.g. "wwn-0x5000cca...", matches /dev/disk/by-id/<disk_id>
	model         TEXT,
	serial        TEXT,
	protocol      TEXT, -- "ATA", "SCSI", or "NVMe" (smartctl device.protocol) — picks temperature thresholds in the UI
	firmware_version TEXT,
	rotation_rate INTEGER, -- 0 = SSD/non-rotational, >0 = RPM (HDD)
	form_factor   TEXT,
	-- smartctl's own top-level diagnostic messages (report.smartctl.messages)
	-- from the most recent ingested reading — e.g. "Unable to detect device
	-- type", a USB bridge timeout, or a degraded-but-parseable status. These
	-- were previously only slog.Warn'd (server logs only, invisible in the
	-- UI); reflects current state only, cleared to "" once a reading comes
	-- back clean, not an accumulating history.
	last_smartctl_message  TEXT,
	last_smartctl_severity TEXT,
	-- 0/1: whether a SMART-failure alert has already been sent for this
	-- disk's CURRENT failed streak — set to 1 right after sending, reset
	-- to 0 the moment a reading reports smart_status.passed=true again, so
	-- one failure produces exactly one alert instead of one every hourly
	-- ingest tick for as long as the disk stays failed.
	smart_alert_sent INTEGER NOT NULL DEFAULT 0,
	-- 0/1: opt-in for cmd/raymontool's dailySelfTestScheduler to enqueue a
	-- "test_short" action for this disk once a day. Default off — enabling
	-- self-tests for every disk unconditionally isn't this app's call to
	-- make; some drives/arrays have their own testing schedule already
	-- (see the offline-auto toggle) that a daily short test would just
	-- duplicate or interfere with.
	daily_selftest_enabled INTEGER NOT NULL DEFAULT 0,
	-- Live self-test progress (smartctl's ata_smart_data.self_test.status)
	-- — a snapshot of "what the drive says RIGHT NOW", overwritten on
	-- every poll, not a log. Deliberately separate from self_tests below:
	-- confirmed live, a genuinely in-progress test has NO row at all in
	-- the self-test LOG until it finishes/aborts, so that table can never
	-- answer "is one running right now". "" / NULL once nothing is running.
	live_selftest_status            TEXT DEFAULT '',
	live_selftest_remaining_percent INTEGER,
	capacity_bytes INTEGER,
	-- Unix time before which raw snapshots are never (re-)ingested for this
	-- disk. Set by ClearDiskReadings so the history-page "clear" is not undone
	-- by the next scan re-reading the retained raw JSON files.
	readings_cleared_before INTEGER NOT NULL DEFAULT 0,
	-- Temperature level of the newest reading that had a temperature, and that
	-- reading's time. Kept here, not derived from temp_events, so pruning or
	-- clearing the log never makes a steady temperature look like a crossing.
	temp_level    TEXT NOT NULL DEFAULT '',
	temp_level_at INTEGER NOT NULL DEFAULT 0,
	first_seen    INTEGER NOT NULL, -- unix timestamp
	last_seen     INTEGER NOT NULL
);

-- One row per collector snapshot (one smartctl -x -j run) per disk.
CREATE TABLE IF NOT EXISTS readings (
	id            INTEGER PRIMARY KEY,
	disk_id       INTEGER NOT NULL REFERENCES disks(id) ON DELETE CASCADE,
	collected_at  INTEGER NOT NULL, -- unix timestamp, matches source json filename
	smart_passed  INTEGER NOT NULL, -- overall SMART health from this snapshot: 0 failed, 1 passed, 2 unknown
	raw_json_path TEXT,             -- path to source file, for re-parse/debug
	UNIQUE (disk_id, collected_at)
);

CREATE INDEX IF NOT EXISTS idx_readings_disk_time ON readings (disk_id, collected_at);

-- One row per SMART attribute per reading. Unknown_Attribute (ID 22, not in
-- the smartmontools DB for this WDC drive) is stored as-is like any other
-- attribute; aggregation code decides how/whether to summarize it.
CREATE TABLE IF NOT EXISTS attributes (
	id           INTEGER PRIMARY KEY,
	reading_id   INTEGER NOT NULL REFERENCES readings(id) ON DELETE CASCADE,
	attr_id      INTEGER NOT NULL, -- SMART attribute ID, e.g. 194, 9, 22
	attr_name    TEXT,             -- name reported by smartctl, "Unknown_Attribute" if unrecognized
	raw_value    INTEGER,
	normalized_value INTEGER,
	worst_value  INTEGER,
	threshold    INTEGER,
	when_failed  TEXT,    -- smartctl's direct failure signal: "", "now", or "past"
	prefailure   INTEGER  -- 0/1 — true = SMART pre-failure attribute, false = informational/"old age"
);

CREATE INDEX IF NOT EXISTS idx_attributes_reading ON attributes (reading_id);
CREATE INDEX IF NOT EXISTS idx_attributes_attr_id ON attributes (attr_id, reading_id);

-- Weekly aggregation output. One row per disk per attribute per week bucket.
-- Populated by the Go ticker per the aggregation rules in the roadmap:
--   194           -> avg_value + max_value
--   1,5,197,198,199 -> max_value only
--   9             -> last_value only
--   22 (unknown)  -> not aggregated, skip
CREATE TABLE IF NOT EXISTS weekly_summary (
	id           INTEGER PRIMARY KEY,
	disk_id      INTEGER NOT NULL REFERENCES disks(id) ON DELETE CASCADE,
	attr_id      INTEGER NOT NULL,
	week_start   INTEGER NOT NULL, -- unix timestamp, start of ISO week
	avg_value    REAL,
	max_value    INTEGER,
	last_value   INTEGER,
	worst_health INTEGER, -- lowest smart_passed seen in the week: 0 failed, 1 passed, 2 no verdict all week
	UNIQUE (disk_id, attr_id, week_start)
);

-- Which (disk, week) pairs weekly_summary is current for. reading_count and
-- max_reading_id fingerprint the week's readings at the moment it was last
-- aggregated; internal/aggregate re-aggregates a pair whenever its readings no
-- longer match (late ingest, new disk in an old week, prune), and marks weeks
-- holding only never-aggregated attributes done too so they are not retried
-- every tick. Cleared with the disk's readings (ClearDiskReadings).
CREATE TABLE IF NOT EXISTS weekly_aggregated (
	disk_id        INTEGER NOT NULL REFERENCES disks(id) ON DELETE CASCADE,
	week_start     INTEGER NOT NULL,
	reading_count  INTEGER NOT NULL,
	max_reading_id INTEGER NOT NULL,
	PRIMARY KEY (disk_id, week_start)
);

-- Temperature threshold-crossing history (CrystalDiskInfo/HDD Sentinel
-- "Log" tab equivalent). One row per reading where the temperature moved
-- into yellow or red, or moved back down out of it — not one row per
-- reading, so a disk sitting steadily in the red doesn't spam the log.
CREATE TABLE IF NOT EXISTS temp_events (
	id           INTEGER PRIMARY KEY,
	disk_id      INTEGER NOT NULL REFERENCES disks(id) ON DELETE CASCADE,
	occurred_at  INTEGER NOT NULL, -- unix timestamp, matches the reading's collected_at
	temp_celsius INTEGER NOT NULL,
	level        TEXT NOT NULL, -- "yellow", "red", or "normal" (recovery back below yellow threshold)
	message      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_temp_events_disk_time ON temp_events (disk_id, occurred_at DESC);

-- Self-test history (CrystalDiskInfo/HDD Sentinel-style test log). One row
-- per test result smartctl reports — ATA and NVMe drives both funnel into
-- this same table since the fields needed (type, result, when, failing LBA)
-- map cleanly onto both.
CREATE TABLE IF NOT EXISTS self_tests (
	id             INTEGER PRIMARY KEY,
	disk_id        INTEGER NOT NULL REFERENCES disks(id) ON DELETE CASCADE,
	reading_id     INTEGER NOT NULL REFERENCES readings(id) ON DELETE CASCADE,
	test_type      TEXT NOT NULL, -- "Short offline", "Extended offline", "Conveyance offline", NVMe test codes, ...
	status         TEXT NOT NULL, -- "Completed without error", "Aborted by host", "Failed ...", ...
	passed         INTEGER,       -- 0/1/NULL (NULL = smartctl didn't report a clear pass/fail, e.g. aborted)
	power_on_hours INTEGER,
	failing_lba    INTEGER,       -- NULL unless the test failed on a specific sector
	-- 0-100, only meaningful while status is still "In progress" — was
	-- parsed from smartctl's JSON since day one but never persisted, so a
	-- self-test running across multiple hourly polls showed nothing until
	-- it finished. 0 once complete (smartctl's own convention).
	remaining_percent INTEGER,
	UNIQUE (disk_id, test_type, power_on_hours) -- smartctl re-reports the whole log every run; this dedupes re-ingested entries
);

CREATE INDEX IF NOT EXISTS idx_self_tests_disk ON self_tests (disk_id, power_on_hours DESC);

-- Error log history (ATA error log summary / NVMe error information log).
CREATE TABLE IF NOT EXISTS error_log_entries (
	id                   INTEGER PRIMARY KEY,
	disk_id              INTEGER NOT NULL REFERENCES disks(id) ON DELETE CASCADE,
	reading_id           INTEGER NOT NULL REFERENCES readings(id) ON DELETE CASCADE,
	error_number         INTEGER NOT NULL,
	lifetime_hours       INTEGER,
	description          TEXT,
	-- Set once at first INSERT and never touched again by the ON CONFLICT
	-- UPDATE below — unlike reading_id, which IS refreshed to the newest
	-- reading every time smartctl re-reports this same error (its circular
	-- buffer keeps re-surfacing old entries). PruneLogs ages entries off
	-- this column, not reading_id, so a drive that keeps re-reporting the
	-- same old error doesn't pin it as "never old enough to prune" forever.
	first_seen_collected_at INTEGER NOT NULL,
	UNIQUE (disk_id, error_number) -- smartctl re-reports the whole log every run; this dedupes re-ingested entries
);

CREATE INDEX IF NOT EXISTS idx_error_log_disk ON error_log_entries (disk_id, error_number DESC);

-- Pending smartctl actions (self-test trigger/abort, SMART enable/disable,
-- autosave, offline-auto). The server (this process) and the collector are
-- separate processes on separate machines-ish (container vs host), so a
-- UI button click can't run smartctl directly — it enqueues a row here,
-- the collector polls GET /api/actions/<disk_id> on its next hourly tick,
-- runs the command, then POSTs back to mark it executed.
CREATE TABLE IF NOT EXISTS pending_actions (
	id          INTEGER PRIMARY KEY,
	disk_id     TEXT NOT NULL, -- by-id name, not the disks.id row — collector only knows the by-id name, not our row id
	action      TEXT NOT NULL, -- test_short, test_long, test_conveyance, test_abort, smart_on, smart_off, saveauto_on, saveauto_off, offlineauto_on, offlineauto_off
	created_at  INTEGER NOT NULL,
	executed_at INTEGER, -- NULL until the collector reports it ran
	result      TEXT DEFAULT '' -- smartctl's own stdout+stderr for this action, for "why is this stuck/what happened" visibility — new installs get it in this CREATE TABLE, existing ones via store.go's addColumnIfMissing
);

CREATE INDEX IF NOT EXISTS idx_pending_actions_disk ON pending_actions (disk_id, executed_at);

-- Free-form key/value settings, edited via the UI (GET/POST /settings) and
-- read by the collector over HTTP (GET /api/config) before each smartctl
-- run. Known keys: "smartctl_device" (-d value, e.g. "auto", "sat",
-- "usbjmicron"), "smartctl_nocheck" (-n value, e.g. "never", "standby").
CREATE TABLE IF NOT EXISTS settings (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

-- Remote machines reporting through raymontool-agent. Their disks live in the
-- disks table under the disk_id prefix "s<id>-"; AUTOINCREMENT keeps a removed
-- system's id (and so its prefix) from being handed out again.
CREATE TABLE IF NOT EXISTS systems (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	name       TEXT NOT NULL,
	token_hash TEXT NOT NULL UNIQUE, -- SHA-256 of the agent token; the token itself is never stored
	created_at INTEGER NOT NULL,
	last_seen  INTEGER NOT NULL DEFAULT 0,
	report     TEXT NOT NULL DEFAULT '' -- newest host metrics (JSON)
);

-- Browser login sessions. One row per active session — token is the
-- opaque cookie value (crypto/rand, never guessable), expires_at bounds
-- how long a stolen/leaked cookie stays usable. Deliberately DB-backed,
-- not in-memory, so a container restart (a routine deploy, not a security
-- boundary) doesn't force every browser tab to log in again.
CREATE TABLE IF NOT EXISTS sessions (
	token      TEXT PRIMARY KEY,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions (expires_at);

-- SCT temperature history (smartctl -l scttemp -j) — a drive-internal,
-- higher-resolution temperature log independent of this app's own hourly
-- poll cadence, so a thermal spike between two hourly readings still shows
-- up here. One row per reading that successfully fetched an SCT temp log
-- (not every disk/vendor supports SCT).
CREATE TABLE IF NOT EXISTS sct_temp_readings (
	id           INTEGER PRIMARY KEY,
	disk_id      INTEGER NOT NULL REFERENCES disks(id) ON DELETE CASCADE,
	reading_id   INTEGER NOT NULL REFERENCES readings(id) ON DELETE CASCADE,
	min_celsius  INTEGER,
	max_celsius  INTEGER,
	avg_celsius  INTEGER,
	UNIQUE (disk_id, reading_id)
);
