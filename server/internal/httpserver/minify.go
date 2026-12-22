package httpserver

import (
	"bytes"
	"context"

	"github.com/tdewolff/minify/v2"
	"github.com/tdewolff/minify/v2/css"
	"github.com/tdewolff/minify/v2/html"

	"raymontool/internal/lib"
)

// minifier is shared across requests — tdewolff/minify's M is safe for
// concurrent use once its type mappings are registered, so one instance
// for the process is correct, not a per-request allocation.
var minifier = newMinifier()

func newMinifier() *minify.M {
	m := minify.New()
	m.AddFunc("text/html", html.Minify)
	m.AddFunc("text/css", css.Minify)
	return m
}

// minifyHTML compresses a fully-rendered page (whitespace, comments,
// redundant attributes, plus the inline <style> block via the CSS
// minifier chained in above). Deliberately run AFTER html/template has
// already executed all {{if}}/{{range}} actions into their final output,
// never on the raw .html template source — minifying the source first
// would risk mangling Go template delimiters, since a generic HTML
// minifier has no idea "{{if .X}}" is meaningful syntax rather than inert
// text. By the time this runs, that risk doesn't exist: it's just HTML.
func minifyHTML(rendered []byte) []byte {
	var out bytes.Buffer
	if err := minifier.Minify("text/html", &out, bytes.NewReader(rendered)); err != nil {
		// Fall back to the unminified page rather than failing the
		// request — a slightly larger response beats a 500 for a
		// cosmetic optimization.
		lib.ReportError(context.Background(), "httpserver: minify", err)
		return rendered
	}
	return out.Bytes()
}
