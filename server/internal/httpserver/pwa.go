package httpserver

import (
	_ "embed" // note: enables //go:embed on []byte vars. why: icons ship inside the single static binary.
	"net/http"

	"raymontool/internal/lib"
)

// Minimal PWA support: a manifest and home-screen icons, so phones can open
// the app without an address bar.
//
// note: deliberately no service worker and no offline cache.
// why: SMART data must never be served stale.

// Page background per color mode, the value of --bg in templates/base.html.
//
// note: duplicated from the stylesheet; TestPWA_ThemeColorMatchesCSS fails if
// they drift.
// why: the manifest and <meta name="theme-color"> cannot read CSS variables.
const (
	darkBackground  = "#141313"
	lightBackground = "#f6f4f0"
)

// themeColor is one <meta name="theme-color">; an empty Media always applies.
type themeColor struct {
	Media, Color string
}

// Per-mode theme-color metas, shared read-only across requests.
//
// note: System emits one per OS scheme so the browser follows an OS switch.
// why: the app ships no JavaScript; a theme button reloads the page, which
// renders the new value server-side.
var (
	darkThemeColors   = []themeColor{{Color: darkBackground}}
	lightThemeColors  = []themeColor{{Color: lightBackground}}
	systemThemeColors = []themeColor{
		{Media: "(prefers-color-scheme: light)", Color: lightBackground},
		{Media: "(prefers-color-scheme: dark)", Color: darkBackground},
	}
)

// webManifest is the /manifest.webmanifest body.
//
// note: each icon file is listed as both "any" and "maskable"; the artwork is
// full-bleed and stays inside the central 80% safe circle.
// why: Android crops maskable icons to the launcher's shape.
//
// note: one raw literal, colors written out; TestPWA_ManifestMembers compares
// them with darkBackground.
// why: string concatenation in a const is mutated by gremlins but never
// appears in coverage, so it would count against the mutation ratchet.
const webManifest = `{
  "name": "RaymonTool",
  "short_name": "RaymonTool",
  "start_url": "/",
  "scope": "/",
  "display": "standalone",
  "background_color": "#141313",
  "theme_color": "#141313",
  "icons": [
    {"src": "/icon-192.png", "sizes": "192x192", "type": "image/png", "purpose": "any"},
    {"src": "/icon-192.png", "sizes": "192x192", "type": "image/png", "purpose": "maskable"},
    {"src": "/icon-512.png", "sizes": "512x512", "type": "image/png", "purpose": "any"},
    {"src": "/icon-512.png", "sizes": "512x512", "type": "image/png", "purpose": "maskable"}
  ]
}
`

var (
	//go:embed static/apple-touch-icon.png
	appleTouchIcon []byte
	//go:embed static/icon-192.png
	icon192 []byte
	//go:embed static/icon-512.png
	icon512 []byte
)

type pwaAsset struct {
	contentType string
	body        []byte
}

// pwaAssets maps exact request paths to their content.
//
// note: read-only after package init, so concurrent reads need no lock.
// why: one table drives both the routes and the login exemption in
// WithSession, so an asset cannot be served but still redirected to /login.
var pwaAssets = map[string]pwaAsset{
	"/manifest.webmanifest": {"application/manifest+json", []byte(webManifest)},
	"/apple-touch-icon.png": {"image/png", appleTouchIcon},
	"/icon-192.png":         {"image/png", icon192},
	"/icon-512.png":         {"image/png", icon512},
}

// handlePWAAsset serves a pwaAssets entry; it is only routed for those paths.
//
// note: overrides WithSecurityHeaders' no-store, like handleFavicon.
// why: these are public, static files with no SMART data.
func handlePWAAsset(w http.ResponseWriter, r *http.Request) {
	asset := pwaAssets[r.URL.Path]
	w.Header().Set("Content-Type", asset.contentType)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	if _, err := w.Write(asset.body); err != nil {
		lib.ReportError(r.Context(), "httpserver: write pwa asset", err)
	}
}
