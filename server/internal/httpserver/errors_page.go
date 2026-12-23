package httpserver

import (
	"bytes"
	"net/http"
	"strconv"
	"strings"

	"raymontool/internal/lib"
)

// errorCopy is the human text of one status: the heading/title suffix and a
// one-sentence explanation with the next step (WCAG 2.4.2, 3.3.x).
type errorCopy struct{ title, explanation string }

// errorCopies lists the statuses this app emits.
//
// note: text is static, never built from request data or error values.
// why: nothing internal may leak into a page and no user input may be
// reflected (the cause is logged by lib.RespondError instead).
var errorCopies = map[int]errorCopy{
	http.StatusBadRequest:            {"bad request", "The request was incomplete or contained a value this page does not accept. Go back, correct it and try again."},
	http.StatusUnauthorized:          {"login required", "You need to log in before you can do that."},
	http.StatusForbidden:             {"forbidden", "This request was refused. Open the page from the dashboard again and repeat the action."},
	http.StatusNotFound:              {"page not found", "There is nothing at this address. It may have been moved, or the disk may no longer be listed."},
	http.StatusMethodNotAllowed:      {"method not allowed", "This address does not accept that kind of request. Open it from a link or button in the dashboard."},
	http.StatusConflict:              {"conflict", "The request conflicts with the current state. Reload the page and check what changed before trying again."},
	http.StatusRequestEntityTooLarge: {"request too large", "The data you sent is larger than this page accepts. Send less and try again."},
	http.StatusTooManyRequests:       {"too many requests", "Too many attempts in a short time. Wait a moment and try again."},
	http.StatusInternalServerError:   {"server error", "Something went wrong on the server. It has been logged; try again in a moment."},
	http.StatusServiceUnavailable:    {"service unavailable", "The server cannot answer right now. Try again in a moment."},
}

// errorCopyFor returns the copy for status, with a generic one for any
// status not listed above.
func errorCopyFor(status int) errorCopy {
	if c, ok := errorCopies[status]; ok {
		return c
	}
	if status >= 500 {
		return errorCopy{"server error", "Something went wrong on the server. It has been logged; try again in a moment."}
	}
	return errorCopy{"request failed", "The request could not be completed. Go back and try again."}
}

// wantsErrorPage reports whether r is a browser page request.
//
// note: true only for non-API, non-probe paths whose Accept lists text/html.
// why: /api/* (JSON and collector curl), /healthz (Docker probe) and /favicon.svg
// keep their machine-readable plain bodies; browsers always send text/html on
// navigations and form posts, clients that send none keep the old behavior.
func wantsErrorPage(r *http.Request) bool {
	p := r.URL.Path
	if strings.HasPrefix(p, "/api/") || p == "/healthz" || p == "/favicon.svg" {
		return false
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// renderErrorPage is the lib.ErrorRenderer: negotiate, then write the page.
func (s *Server) renderErrorPage(w http.ResponseWriter, r *http.Request, status int) bool {
	if !wantsErrorPage(r) {
		return false
	}
	return s.writeErrorPage(w, r, status, "")
}

// writeErrorPage renders the error template and writes it with status.
//
// note: detail is shown only for 4xx (html/template escapes it); 5xx never
// shows one. Returns false, writing nothing, if the template fails so the
// caller can fall back to plain text.
// why: validation messages ("yellow threshold must be lower...") are the
// helpful text WCAG 3.3.1 asks for, but a 5xx cause is internal. Rendering
// into a buffer first avoids a half-written page followed by a second status.
func (s *Server) writeErrorPage(w http.ResponseWriter, r *http.Request, status int, detail string) bool {
	c := errorCopyFor(status)
	if status >= 500 {
		detail = ""
	}
	// note: only chrome fields the old map set are set; the refresh fields stay zero.
	// why: this page is never reloaded, so it does not go through render/fill.
	data := &errorView{
		pageView:    pageView{Title: strconv.Itoa(status) + " — " + c.title, NoRefresh: true, NoStats: true, CurrentURL: "/"},
		Heading:     strconv.Itoa(status) + " — " + c.title,
		Explanation: c.explanation,
		Detail:      detail,
		ShowLogin:   status == http.StatusUnauthorized || status == http.StatusForbidden,
	}
	data.addTheme(r)
	var buf bytes.Buffer
	if err := s.pages["error"].ExecuteTemplate(&buf, "base", data); err != nil {
		s.db.Logger().Error("httpserver: render error page", "status", status, "err", err)
		return false
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Del("Content-Length")
	w.WriteHeader(status)
	if _, err := w.Write(minifyHTML(buf.Bytes())); err != nil {
		lib.ReportError(r.Context(), "httpserver: write error page", err)
	}
	return true
}

// maxErrorDetail caps the plain-text message captured from http.Error.
const maxErrorDetail = 1024

// errorCapture holds back a plain-text 4xx/5xx so errorPages can swap it for the page.
//
// note: only the first WriteHeader counts, as in net/http. A response with
// another Content-Type (download, JSON) is passed through untouched.
// why: ~40 call sites use http.Error directly (and the mux emits 404/405 the
// same way); intercepting here covers all without touching them, keeps the
// Allow header of a 405, and surfaces their message as the 4xx detail.
type errorCapture struct {
	http.ResponseWriter
	wroteHeader bool
	captured    bool
	status      int
	body        bytes.Buffer
}

func (c *errorCapture) WriteHeader(status int) {
	if c.wroteHeader {
		return
	}
	c.wroteHeader = true
	if status >= 400 && strings.HasPrefix(c.Header().Get("Content-Type"), "text/plain") {
		c.captured, c.status = true, status
		return
	}
	c.ResponseWriter.WriteHeader(status)
}

func (c *errorCapture) Write(b []byte) (int, error) {
	if !c.wroteHeader {
		c.WriteHeader(http.StatusOK)
	}
	if !c.captured {
		return c.ResponseWriter.Write(b)
	}
	if room := maxErrorDetail - c.body.Len(); room > 0 {
		c.body.Write(b[:min(room, len(b))])
	}
	return len(b), nil
}

// Unwrap lets http.ResponseController reach the connection (write deadlines).
func (c *errorCapture) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// errorPages replaces plain-text error responses to browser requests by the
// error page; every other request runs untouched.
func (s *Server) errorPages(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !wantsErrorPage(r) {
			next.ServeHTTP(w, r)
			return
		}
		c := &errorCapture{ResponseWriter: w}
		next.ServeHTTP(c, r)
		if !c.captured {
			return
		}
		detail := strings.TrimSpace(c.body.String())
		// The mux's own bodies ("404 page not found", "Method Not Allowed")
		// only repeat the heading.
		if detail == http.StatusText(c.status) || detail == "404 page not found" {
			detail = ""
		}
		if s.writeErrorPage(w, r, c.status, detail) {
			return
		}
		w.WriteHeader(c.status)
		if _, err := w.Write(c.body.Bytes()); err != nil {
			lib.ReportError(r.Context(), "httpserver: write error fallback", err)
		}
	})
}
