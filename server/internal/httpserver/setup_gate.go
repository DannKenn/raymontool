package httpserver

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"sync"

	"raymontool/internal/auth"
	"raymontool/internal/store"
)

// newSetupCode generates the one-time first-run code.
//
// note: package-level seam, reassigned only by tests (restored in t.Cleanup).
// why: crypto/rand failure cannot be provoked for real; the seam proves New
// refuses to start an open /setup when no code can be generated.
var newSetupCode = auth.NewSessionToken

// setupGate guards the first-run /setup wizard.
//
// note: holds only SHA-256(code) in memory — the code itself is logged once at
// start-up and never stored (not in the DB, not in backups). armed is true
// from New until a setup succeeds.
// why: without a gate, anyone who can reach the port before the owner does
// picks the password. The code proves read access to the server's logs, i.e.
// operator-level access. mu protects hash/armed for the few instructions of a
// compare or a flip; it is never held across hashing or I/O.
type setupGate struct {
	mu    sync.Mutex
	hash  [sha256.Size]byte
	armed bool
}

// newSetupGate arms a gate when db has no password yet, and logs the code.
//
// note: returns an unarmed gate when a password already exists; the code is
// printed exactly once, at WARN with channel=security.
// why: a restart before setup completes prints a fresh code (the old one died
// with the process), which is the intended recovery path for a lost code.
func newSetupGate(db *store.DB) (*setupGate, error) {
	hash, err := db.GetSetting(store.SettingAuthPasswordHash, "")
	if err != nil {
		return nil, fmt.Errorf("httpserver: setup gate read password hash: %w", err)
	}
	g := &setupGate{}
	if hash != "" {
		return g, nil
	}
	code, err := newSetupCode()
	if err != nil {
		return nil, fmt.Errorf("httpserver: setup gate generate code: %w", err)
	}
	g.hash = sha256.Sum256([]byte(code))
	g.armed = true
	db.Logger().Warn("security: first-run setup code — enter it on /setup to set the password (shown once; restart the server to get a new one)",
		"event", "security.setup_code",
		"setup_code", code,
		"channel", "security",
	)
	return g, nil
}

// isArmed reports whether first-run setup is still open.
func (g *setupGate) isArmed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.armed
}

// check reports whether code is the live setup code.
//
// note: both sides are SHA-256 digests (equal length) compared with
// subtle.ConstantTimeCompare.
// why: no timing signal about how much of the code matched, and no length leak.
func (g *setupGate) check(code string) bool {
	sum := sha256.Sum256([]byte(code))
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.armed && subtle.ConstantTimeCompare(sum[:], g.hash[:]) == 1
}

// disarm closes the gate for good (until a restart with no password).
func (g *setupGate) disarm() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.armed = false
}
