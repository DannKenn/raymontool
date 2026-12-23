// Package auth implements this app's password hashing/verification
// (PBKDF2-HMAC-SHA256) and session-token generation. Deliberately
// stdlib-only (crypto/hmac + crypto/sha256, no golang.org/x/crypto) — this
// project already keeps its dependency list to three direct modules (see
// go.mod), and PBKDF2 is simple enough to implement correctly against the
// stdlib primitives without pulling in and vendoring a new module for it.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
)

// iterations is PBKDF2's cost factor — OWASP's 2023 recommendation for
// PBKDF2-HMAC-SHA256 is >=600,000; baked into the stored hash string
// itself (not just this const) so a future increase doesn't invalidate
// passwords hashed under the old count — verifyPBKDF2 always reads the
// count back out of the stored value, never assumes "current".
const iterations = 600_000

const saltLen = 16 // bytes; crypto/rand, never reused across hashes

// pbkdf2 derives a key of the given byte length from password+salt using
// HMAC-SHA256 as the PRF, per RFC 8018. Implemented directly against
// crypto/hmac since the stdlib has no pbkdf2 package of its own.
func pbkdf2(password, salt []byte, iter, keyLen int) []byte {
	h := hmac.New(sha256.New, password)
	hashLen := h.Size()
	numBlocks := (keyLen + hashLen - 1) / hashLen

	out := make([]byte, 0, numBlocks*hashLen)
	buf := make([]byte, 4)
	for block := 1; block <= numBlocks; block++ {
		buf[0] = byte(block >> 24)
		buf[1] = byte(block >> 16)
		buf[2] = byte(block >> 8)
		buf[3] = byte(block)

		h.Reset()
		h.Write(salt)
		h.Write(buf)
		u := h.Sum(nil)
		t := make([]byte, hashLen)
		copy(t, u)
		for i := 1; i < iter; i++ {
			h.Reset()
			h.Write(u)
			u = h.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}

// randRead fills b with cryptographically secure random bytes.
//
// note: package-level var (default crypto/rand.Read), assigned only by tests
// and restored via t.Cleanup; production never reassigns it.
// why: since Go 1.24 the real crypto/rand.Read never returns an error (it
// aborts the process instead), so the fail-closed error handling in
// HashPassword and NewSessionToken — never store a hash with a bad salt,
// never hand out a predictable session cookie — can only be exercised by
// injecting a failing source.
var randRead = rand.Read

// HashPassword returns an encoded "pbkdf2-sha256$<iterations>$<salt>$<hash>"
// string (salt/hash base64-encoded) suitable for storing as the
// store.SettingAuthPasswordHash value. A fresh random salt is generated
// per call, so hashing the same password twice never produces the same
// stored value.
func HashPassword(password string) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := randRead(salt); err != nil {
		return "", fmt.Errorf("auth: generate salt: %w", err)
	}
	derived := pbkdf2([]byte(password), salt, iterations, sha256.Size)
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s",
		iterations,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(derived),
	), nil
}

// VerifyPassword reports whether password matches the given encoded hash
// (as produced by HashPassword). A malformed stored value (shouldn't
// happen outside manual DB edits) is treated as "does not match" rather
// than a panic/error — a corrupt credential must never fail open.
func VerifyPassword(password, encoded string) bool {
	iter, salt, want, ok := parseHash(encoded)
	if !ok {
		return false
	}
	got := pbkdf2([]byte(password), salt, iter, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// ValidHash reports whether encoded is a stored value some password can match.
//
// why: lets a failed login tell a corrupt stored hash from a wrong password.
func ValidHash(encoded string) bool {
	_, _, _, ok := parseHash(encoded)
	return ok
}

// parseHash splits a value made by HashPassword.
func parseHash(encoded string) (iter int, salt, want []byte, ok bool) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return 0, nil, nil, false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter <= 0 {
		return 0, nil, nil, false
	}
	salt, err = base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil {
		return 0, nil, nil, false
	}
	want, err = base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil {
		return 0, nil, nil, false
	}
	// note: an empty salt or an empty expected hash is rejected up front.
	// why: HashPassword never produces either. With an empty expected hash,
	// pbkdf2 derives zero bytes and ConstantTimeCompare of two empty slices
	// is 1, so a blank/truncated stored value ("pbkdf2-sha256$N$salt$")
	// would accept EVERY password — exactly the fail-open this function's
	// contract forbids.
	if len(salt) == 0 || len(want) == 0 {
		return 0, nil, nil, false
	}
	return iter, salt, want, true
}

// NewSessionToken returns a fresh 32-byte crypto/rand value, base64-encoded,
// for use as an opaque session cookie value (unpadded URL-safe base64, 43
// characters) — unguessable and unrelated to the password itself.
func NewSessionToken() (string, error) {
	b := make([]byte, 32)
	if _, err := randRead(b); err != nil {
		return "", fmt.Errorf("auth: generate session token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
