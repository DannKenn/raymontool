package store

import (
	"context"
	"database/sql"
	"log/slog"
	"strconv"
)

// Default temperature thresholds — used only when the corresponding
// setting has never been saved (fresh install). HDDs and NVMe SSDs run at
// very different normal operating temperatures (an NVMe SSD sitting at
// 55°C is unremarkable; a spinning HDD at 55°C is a real warning sign), so
// thresholds are picked by protocol. Editable on the settings page —
// see SettingTempHDDYellow etc below.
const (
	DefaultHDDYellowC  = 45
	DefaultHDDRedC     = 55
	DefaultNvmeYellowC = 60
	DefaultNvmeRedC    = 75
)

// Settings keys for the four temperature thresholds.
const (
	SettingTempHDDYellow  = "temp_hdd_yellow_c"
	SettingTempHDDRed     = "temp_hdd_red_c"
	SettingTempNvmeYellow = "temp_nvme_yellow_c"
	SettingTempNvmeRed    = "temp_nvme_red_c"
)

// TempThresholds is the resolved (settings-or-default) yellow/red pair for
// one protocol family.
type TempThresholds struct {
	HDDYellow, HDDRed   int64
	NvmeYellow, NvmeRed int64
}

// GetTempThresholds reads the four temperature threshold settings,
// falling back to the package defaults for any that were never saved.
func (db *DB) GetTempThresholds() (TempThresholds, error) {
	var t TempThresholds
	var err error
	if t.HDDYellow, err = db.GetIntSetting(SettingTempHDDYellow, DefaultHDDYellowC); err != nil {
		return t, err
	}
	if t.HDDRed, err = db.GetIntSetting(SettingTempHDDRed, DefaultHDDRedC); err != nil {
		return t, err
	}
	if t.NvmeYellow, err = db.GetIntSetting(SettingTempNvmeYellow, DefaultNvmeYellowC); err != nil {
		return t, err
	}
	if t.NvmeRed, err = db.GetIntSetting(SettingTempNvmeRed, DefaultNvmeRedC); err != nil {
		return t, err
	}
	return t, nil
}

// TempLevel classifies a temperature reading for a disk of the given
// protocol ("NVMe" vs everything else, i.e. ATA/SCSI/SAT spinning or SSD
// drives) into "normal", "yellow", or "red", using the given thresholds.
func TempLevel(protocol string, celsius int64, t TempThresholds) string {
	yellow, red := t.HDDYellow, t.HDDRed
	if protocol == "NVMe" {
		yellow, red = t.NvmeYellow, t.NvmeRed
	}
	switch {
	case celsius >= red:
		return "red"
	case celsius >= yellow:
		return "yellow"
	default:
		return "normal"
	}
}

// Known settings keys, read by the collector via GET /api/config and edited
// via GET/POST /settings.
const (
	SettingSmartctlDevice  = "smartctl_device"  // -d value, e.g. "auto", "sat", "usbjmicron"
	SettingSmartctlNocheck = "smartctl_nocheck" // -n value, e.g. "never", "standby"

	// Backup retention counts — read by internal/backup via
	// RetentionSetting before pruning old backups (see
	// DefaultBackupRetention* below for the values used until these are
	// saved).
	SettingBackupRetentionDaily   = "backup_retention_daily"
	SettingBackupRetentionWeekly  = "backup_retention_weekly"
	SettingBackupRetentionMonthly = "backup_retention_monthly"

	// How many days of raw smartctl JSON snapshots to keep under
	// /data/smart before ingest.Scan prunes them. The parsed data lives on
	// permanently in SQLite; these files exist only so a recent snapshot
	// can be re-parsed/debugged without waiting for the next collector
	// run — unbounded retention just accumulates tens of thousands of
	// small files over years for no benefit once ingested.
	SettingRawJSONRetentionDays = "raw_json_retention_days"

	// How many days of self-test/error/temperature log history to keep.
	// 0 means unlimited (never pruned) — the settings UI offers
	// 1/7/15/30/unlimited, not a free-form number, since those are the
	// only values that make sense here.
	SettingLogRetentionDays = "log_retention_days"

	// How many days of SMART readings (the "recent readings" history page,
	// and their attribute rows) to keep. Separate from
	// SettingLogRetentionDays: readings are the raw per-poll snapshots
	// (hourly, can add up to tens of thousands of rows/attributes over
	// years), not the self-test/error/temperature log tables that setting
	// governs — a disk owner may want years of self-test history but only
	// a few months of raw hourly snapshots, or vice versa. Same
	// 0-means-unlimited convention.
	SettingReadingsRetentionDays = "readings_retention_days"

	// Webhook URL POSTed to when a disk's SMART status transitions to
	// failed (smart_status.passed becomes false) — "" (the default)
	// disables alerting entirely. Distinct from Sentry: Sentry reports Go
	// application errors, it has no visibility into a disk's own SMART
	// health, so a failed drive with a perfectly healthy raymontool
	// process previously produced no alert anywhere.
	SettingAlertWebhookURL = "alert_webhook_url"

	// Login password hash, PBKDF2-HMAC-SHA256-encoded (see internal/auth).
	// "" means no password has been set yet — WithSession treats that as
	// "first run", redirecting every request to /setup instead of /login.
	// Replaces the old hardcoded BasicAuthUser/BasicAuthPass consts, which
	// shipped the same credential in every deployment's source/binary.
	SettingAuthPasswordHash = "auth_password_hash"
)

// Defaults used when a setting has never been saved (GetIntSetting's
// fallback) — the settings page shows these until a value is explicitly
// set, and GetIntSetting also falls back to them for a corrupt/hand-edited
// row.
const (
	DefaultBackupRetentionDaily   = 7
	DefaultBackupRetentionWeekly  = 4
	DefaultBackupRetentionMonthly = 3
	DefaultRawJSONRetentionDays   = 30
	DefaultLogRetentionDays       = 30 // 0 = unlimited
	DefaultReadingsRetentionDays  = 0  // 0 = unlimited; opt-in, existing installs keep today's "never pruned" behavior
)

// GetSetting returns the stored value for key, or fallback if unset.
func (db *DB) GetSetting(key, fallback string) (string, error) {
	var v string
	err := db.QueryRowContext(context.Background(), `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return fallback, nil
	}
	if err != nil {
		return "", err
	}
	return v, nil
}

// SetSetting upserts a key/value setting.
func (db *DB) SetSetting(key, value string) error {
	_, err := db.ExecContext(context.Background(), `
		INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value
	`, key, value)
	return err
}

// GetIntSetting reads an integer setting, falling back to a default for
// both "not set" and "set but not a valid integer" (e.g. a hand-edited
// settings row) — a corrupt setting value degrades to the default instead
// of failing every page that reads settings. The corrupt case is not
// silently discarded: parseIntOrWarn logs it, so a bad value is visible in
// the logs/Sentry even though it doesn't block the request.
func (db *DB) GetIntSetting(key string, fallback int64) (int64, error) {
	s, err := db.GetSetting(key, "")
	if err != nil {
		return 0, err
	}
	if s == "" {
		return fallback, nil
	}
	n, ok := parseIntOrWarn(db.logger, key, s)
	if !ok {
		return fallback, nil
	}
	return n, nil
}

// parseIntOrWarn wraps strconv.ParseInt with a bool result instead of an
// error — GetIntSetting's caller treats "not a valid integer" as a
// fallback-and-continue case, not a Go error to propagate, so there is no
// error value here to silently discard.
func parseIntOrWarn(logger *slog.Logger, key, raw string) (int64, bool) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		logger.Warn("store: corrupt int setting, using fallback", "key", key, "raw", raw, "err", err)
		return 0, false
	}
	return n, true
}
