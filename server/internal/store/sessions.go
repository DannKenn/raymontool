package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
)

// hashToken returns the value stored in sessions.token for a raw cookie token.
//
// note: hex(SHA-256(token)); the raw token only ever lives in the browser cookie.
// why: the sessions table is copied into downloadable backups, so a plaintext
// token there would be a ready-made login. The token is 256 bits of crypto/rand
// (see internal/auth), so a fast unsalted hash is sufficient — there is nothing
// to brute-force. Rows written by older versions held the plaintext token; they
// no longer match any lookup, so those sessions simply stop validating and the
// user logs in again (accepted one-time cost of the migration).
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreateSession inserts a new login session row. token must already be a
// cryptographically random value (see internal/auth) — this function only
// persists its hash, it doesn't generate one. Expired rows (relative to
// createdAt, the caller's clock) are purged first.
//
// note: purge-on-create is the only sweep for sessions nobody revisits.
// why: SessionValid only deletes the one row it is asked about, so an expired
// session whose cookie never comes back would otherwise stay forever (and be
// copied into every backup). Logins are the natural cadence to sweep on, and
// this needs no scheduler wiring.
func (db *DB) CreateSession(token string, createdAt, expiresAt int64) error {
	if _, err := db.ExecContext(context.Background(), `DELETE FROM sessions WHERE expires_at <= ?`, createdAt); err != nil {
		return fmt.Errorf("store: purge expired sessions: %w", err)
	}
	if _, err := db.ExecContext(context.Background(), `
		INSERT INTO sessions (token, created_at, expires_at) VALUES (?, ?, ?)
	`, hashToken(token), createdAt, expiresAt); err != nil {
		return fmt.Errorf("store: insert session: %w", err)
	}
	return nil
}

// RotateCredentials stores a new password hash and makes token the only valid
// session, atomically.
//
// note: one transaction — setting upsert, DELETE of every session, INSERT of the new one.
// why: after a password change every other browser (including a thief's) must
// be logged out, and the current browser gets a fresh token so a leaked old
// cookie value is dead too. Doing it atomically means a failure can never leave
// the new password active with the old sessions still alive.
func (db *DB) RotateCredentials(passwordHash, token string, createdAt, expiresAt int64) error {
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("store: begin rotate credentials: %w", err)
	}
	// note: deferred rollback runs once, on every non-commit return; after a successful Commit it returns sql.ErrTxDone, which is ignored.
	// why: guarantees the transaction is released on each early return.
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(context.Background(), `
		INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value
	`, SettingAuthPasswordHash, passwordHash); err != nil {
		return fmt.Errorf("store: rotate password hash: %w", err)
	}
	if _, err := tx.ExecContext(context.Background(), `DELETE FROM sessions`); err != nil {
		return fmt.Errorf("store: revoke sessions: %w", err)
	}
	if _, err := tx.ExecContext(context.Background(), `
		INSERT INTO sessions (token, created_at, expires_at) VALUES (?, ?, ?)
	`, hashToken(token), createdAt, expiresAt); err != nil {
		return fmt.Errorf("store: insert rotated session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit rotate credentials: %w", err)
	}
	return nil
}

// InitPasswordHash stores the first-run password hash only if none exists yet,
// reporting whether this call stored it.
//
// note: single INSERT ... ON CONFLICT DO UPDATE ... WHERE value = ” RETURNING
// statement — a returned row means this call stored the hash, no row means the
// conflict WHERE rejected it.
// why: with an unconditional upsert, two concurrent /setup submissions both
// "win" and the last writer silently owns the install. SQLite serialises
// writers, so exactly one caller gets the row back. An existing row with
// an empty value counts as "no password" (matching the readers' hash == "" test).
func (db *DB) InitPasswordHash(hash string) (bool, error) {
	var key string
	err := db.QueryRowContext(context.Background(), `
		INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value WHERE settings.value = ''
		RETURNING key
	`, SettingAuthPasswordHash, hash).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: init password hash: %w", err)
	}
	return true, nil
}

// SessionValid reports whether token names a session that hasn't expired.
// An expired row is deleted as a side effect of the check.
func (db *DB) SessionValid(token string, now int64) (bool, error) {
	h := hashToken(token)
	var expiresAt int64
	err := db.QueryRowContext(context.Background(), `SELECT expires_at FROM sessions WHERE token = ?`, h).Scan(&expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: session lookup: %w", err)
	}
	if expiresAt <= now {
		// note: logged, not returned; neither token nor hash is logged.
		// why: the session is invalid either way.
		if _, err := db.ExecContext(context.Background(), `DELETE FROM sessions WHERE token = ?`, h); err != nil {
			db.Logger().Warn("store: delete expired session", "err", err)
		}
		return false, nil
	}
	return true, nil
}

// DeleteSession removes one session row (logout).
func (db *DB) DeleteSession(token string) error {
	if _, err := db.ExecContext(context.Background(), `DELETE FROM sessions WHERE token = ?`, hashToken(token)); err != nil {
		return fmt.Errorf("store: delete session: %w", err)
	}
	return nil
}

// PurgeExpiredSessions deletes every session whose expires_at is at or before now.
//
// note: for a periodic caller (the hourly loop); CreateSession purges too.
// why: expired sessions nobody revisits would otherwise sit in the table and
// in every backup until the next login.
func (db *DB) PurgeExpiredSessions(now int64) error {
	if _, err := db.ExecContext(context.Background(), `DELETE FROM sessions WHERE expires_at <= ?`, now); err != nil {
		return fmt.Errorf("store: purge expired sessions: %w", err)
	}
	return nil
}
