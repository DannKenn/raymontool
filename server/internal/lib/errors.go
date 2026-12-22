// Package lib centralizes error reporting: one place that logs and writes
// the HTTP response, so no handler does its own slog.Error + http.Error
// pair. Nothing leaves the process: there is deliberately no telemetry or
// remote error-reporting client (a regression test enforces that). Inner layers (store,
// ingest, aggregate, smart) still just wrap and return errors via
// fmt.Errorf("...: %w", err) — this package is only for the boundary
// (HTTP handlers) and background goroutines that can't return an error
// further up the stack.
package lib

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"runtime/debug"
	"sync/atomic"
)

// logger is what this package's own error-reporting calls log through —
// package-level slog.* calls bypass the process's real injected logger, so
// SetLogger (called once from each cmd/*'s main) replaces this with it.
// The fallback below is only a safety net for a call before that wiring
// (e.g. in a test that never calls SetLogger).
var logger = slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{AddSource: true}))

// SetLogger replaces the logger this package's own RespondError/Fail/
// ReportError/PanicRecovery calls log through.
func SetLogger(l *slog.Logger) { logger = l }

// ErrorRenderer writes an HTML error page for status and reports whether it
// did. Returning false (not a browser request, an API route, a render
// failure) makes HTTPError fall back to the plain-text body.
//
// note: the renderer owns content negotiation and the whole response; it
// must set its own headers and call WriteHeader(status) exactly once when it
// returns true.
// why: lib sits below httpserver (templates, routes) in the dependency graph,
// so the page is injected through this func seam like SetLogger, not imported.
type ErrorRenderer func(w http.ResponseWriter, r *http.Request, status int) bool

// errorRenderer holds the registered *ErrorRenderer (nil = none).
//
// note: atomic.Pointer, written by SetErrorRenderer and read by every error
// response on any goroutine.
// why: registration normally happens once at startup, but tests construct
// several servers concurrently; an atomic keeps that race-free without a
// mutex on the hot error path.
var errorRenderer atomic.Pointer[ErrorRenderer]

// SetErrorRenderer registers the HTML error page renderer (nil removes it).
func SetErrorRenderer(fn ErrorRenderer) {
	if fn == nil {
		errorRenderer.Store(nil)
		return
	}
	errorRenderer.Store(&fn)
}

// HTTPError writes the error response for status: the registered HTML page
// when the renderer accepts the request, otherwise http.Error(w, plain, status).
//
// note: plain is the legacy body, kept byte-for-byte for clients (collector
// curl, JSON API consumers) that depend on it. Never pass internal error text.
// why: one choke point so RespondError, Fail, PanicRecovery and the session
// middleware negotiate identically.
func HTTPError(w http.ResponseWriter, r *http.Request, plain string, status int) {
	if fn := errorRenderer.Load(); fn != nil && (*fn)(w, r, status) {
		return
	}
	http.Error(w, plain, status)
}

// RespondError logs and writes the HTTP response in one place. msg is the
// log line's static description (e.g. "list disks failed"), not the error
// itself — err is attached as a structured field.
func RespondError(w http.ResponseWriter, r *http.Request, status int, msg string, err error) {
	logger.Error(msg, "path", SanitizeLogValue(r.URL.Path), "method", r.Method, "err", err)

	HTTPError(w, r, http.StatusText(status), status)
}

// Fail writes the HTTP error response. Unlike RespondError, it does NOT log — for call sites that already logged with
// their own structured fields (disk ID, action, etc.) immediately above;
// logging again here would just duplicate the same line with less detail.
// note: err is unused beyond the call-site contract.
// why: kept so callers need no change and a future local sink has the value.
func Fail(w http.ResponseWriter, r *http.Request, _ error, status int) {
	HTTPError(w, r, http.StatusText(status), status)
}

// ReportError is for background goroutines (the ingest/aggregate tickers)
// where there's no request to respond to and no further caller to return
// the error to.
func ReportError(ctx context.Context, msg string, err error) {
	if err == nil {
		return
	}
	logger.Error(msg, "err", err)
}

// PanicRecovery is attached at the router root so an unexpected panic in
// any handler becomes a reported 500, not a crashed process — this app is
// a single long-running binary with no external process supervisor beyond
// Docker's restart policy, so an unrecovered panic would take the whole
// server down for however long it takes Docker to notice and restart it.
func PanicRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// note: renamed `rvr` to `panicVal`.
		// why: `rvr` doesn't read as anything on its own; `panicVal` states
		// what the variable actually holds. This is already using slog, so
		// no logging-style change is needed here.
		defer func() {
			if panicVal := recover(); panicVal != nil {
				logger.Error("panic recovered", "panic", panicVal, "path", SanitizeLogValue(r.URL.Path), "stack", string(debug.Stack()))
				HTTPError(w, r, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}
