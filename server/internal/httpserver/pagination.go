package httpserver

import (
	"fmt"
	"net/http"
	"strconv"
)

// pageSize is the fixed page length for every paginated log-style list in
// this app (temperature/self-test/error logs, action history) — one shared
// constant so "20 per page" means the same thing everywhere.
const pageSize = 20

const defaultHistoryPageSize = 10

// perPageParam reads a whitelisted rows-per-page size (10, 20, 50) from ?per_page=,
// defaulting to 10 for any missing or invalid value.
func perPageParam(r *http.Request) int {
	switch r.URL.Query().Get("per_page") {
	case "10":
		return 10
	case "20":
		return 20
	case "50":
		return 50
	default:
		return defaultHistoryPageSize
	}
}

type pageSizeOption struct {
	Size   int
	Href   string
	Active bool
}

// pageParam reads a 1-indexed page number from the named query
// parameter, defaulting to (and clamping negative/zero/non-numeric values
// at) 1 — a malformed ?page= is page 1, not a 400.
func pageParam(r *http.Request, name string) int {
	p, err := strconv.Atoi(r.URL.Query().Get(name))
	if err != nil || p < 1 {
		return 1
	}
	return p
}

// pageInfo is what the "pager" template (base.html) needs to render
// prev/next controls for one paginated list. PrevHref/NextHref are
// pre-built by newPageInfo (empty when not applicable) rather than
// assembled in the template — this package's handlers already know their
// own path, and Go's html/template has no query-string-editing helpers
// worth building for what's otherwise a one-line string concat.
//
// Pages with more than one independently-paginated list on them (see
// handleDiskLogs) give each list its own query parameter name, so paging
// one doesn't reset another back to page 1 — but following one list's
// prev/next link does reset the OTHER lists on that page to page 1 (their
// param is simply omitted from the href), which is an acceptable minor
// UX rough edge, not a bug: you weren't looking at their later pages
// anyway.
type pageInfo struct {
	Page      int
	HasPrev   bool
	HasNext   bool
	PrevHref  string
	NextHref  string
	ShowRange string
	Sizes     []pageSizeOption
}

// newPageInfo builds a pageInfo from the page requested and how many rows
// the store layer actually returned. Callers fetch pageSize+1 rows (see
// this package's List* call sites) so HasNext can be determined from that
// extra row's presence instead of a separate COUNT(*) query — gotRows is
// that raw count, before the handler trims the slice down to pageSize for
// display. basePath is the page's own URL path (no query string).
func newPageInfo(basePath, paramName string, page, gotRows int) pageInfo {
	info := pageInfo{Page: page, HasPrev: page > 1, HasNext: gotRows > pageSize}
	if info.HasPrev {
		info.PrevHref = basePath + "?" + paramName + "=" + strconv.Itoa(page-1)
	}
	if info.HasNext {
		info.NextHref = basePath + "?" + paramName + "=" + strconv.Itoa(page+1)
	}
	return info
}

// newSizedPageInfo builds a pageInfo with selectable 10/20/50 row counts.
func newSizedPageInfo(basePath, paramName string, page, size, gotRows int) pageInfo {
	info := pageInfo{Page: page, HasPrev: page > 1, HasNext: gotRows > size}
	if info.HasPrev {
		info.PrevHref = fmt.Sprintf("%s?%s=%d&per_page=%d", basePath, paramName, page-1, size)
	}
	if info.HasNext {
		info.NextHref = fmt.Sprintf("%s?%s=%d&per_page=%d", basePath, paramName, page+1, size)
	}
	if gotRows > 0 {
		shown := min(gotRows, size)
		start := (page-1)*size + 1
		end := start + shown - 1
		info.ShowRange = fmt.Sprintf("showing %d\u2013%d", start, end)
	}
	for _, s := range []int{10, 20, 50} {
		info.Sizes = append(info.Sizes, pageSizeOption{
			Size:   s,
			Href:   fmt.Sprintf("%s?%s=1&per_page=%d", basePath, paramName, s),
			Active: s == size,
		})
	}
	return info
}

// trimToPage drops the lookahead (pageSize+1'th) row a List* call fetched
// only to let newPageInfo detect HasNext — templates must never see it,
// or a page would render one extra row it didn't ask for.
func trimToPage[T any](rows []T) []T {
	return trimToSize(rows, pageSize)
}

func trimToSize[T any](rows []T, size int) []T {
	if len(rows) > size {
		return rows[:size]
	}
	return rows
}
