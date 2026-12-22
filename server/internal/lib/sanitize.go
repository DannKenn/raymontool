package lib

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxLogValueLen bounds a sanitized log value (in bytes) so one adversarial
// request can't bloat a single log line arbitrarily.
const maxLogValueLen = 256

// dropLogControl is the strings.Map callback behind SanitizeLogValue: it
// drops every rune that could forge a new log line or hide text from a
// terminal — all Unicode control characters (CR, LF, NUL, ESC, DEL and the C1
// range including NEL U+0085) plus the Unicode line and paragraph separators
// U+2028/U+2029, which line-oriented log viewers treat as line breaks.
func dropLogControl(r rune) rune {
	if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
		return -1
	}
	return r
}

// SanitizeLogValue strips line-breaking and control characters from
// attacker-controlled request data (r.URL.Path, a header value, etc.) before
// it reaches a log line — an embedded newline there can forge a fake log line
// or break downstream structured-log parsing (see the unsanitizedlog lint rule
// this fixes), and an ESC byte can smuggle terminal escape sequences into
// whoever tails the log. The result is at most maxLogValueLen bytes and is
// always valid UTF-8 (truncation never splits a multi-byte character, and an
// invalid byte becomes U+FFFD).
//
// note: control characters are removed before the length cap is applied.
// why: they must not consume the budget, otherwise an attacker could pad a
// value with newlines to push real content out of the truncated window.
func SanitizeLogValue(s string) string {
	// strings.Map returns s itself (no allocation) when nothing is dropped.
	s = strings.Map(dropLogControl, s)
	if len(s) <= maxLogValueLen {
		return s
	}
	// s is valid UTF-8 here, so stepping back to a rune start cannot loop
	// past index 0 for any input: the first byte is always a rune start.
	cut := maxLogValueLen
	for !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
