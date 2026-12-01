package server

import (
	"net/http"
	"strings"

	"autodeepai/internal/server/web"
)

// This file now only holds the "route whitelist": mapping URLs to embedded asset names.
//
// Asset contents, ETag, Content-Type, and CSP all live in the internal/server/web package;
// the whitelist stays in the server package because it is a routing contract (which URLs are valid),
// independent of asset content.

// serveConsole serves the console single page.
func serveConsole(w http.ResponseWriter, r *http.Request) {
	web.ServeAsset(w, r, "index.html")
}

// serveLogin serves the admin password login page (/login).
//
// Same static assets and response headers as the console; the page does one thing: verify the password once, then jump to /.
func serveLogin(w http.ResponseWriter, r *http.Request) {
	web.ServeAsset(w, r, "login.html")
}

// handleConsoleAsset serves the console stylesheet, logo, icons, and scripts.
//
// A whitelist instead of path building: the console has only these entry points, and writing "allowed names" as explicit rules
// removes any need to reason about path traversal on the embed FS.
func (s *Server) handleConsoleAsset(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/")
	var name string
	switch {
	case p == "style.css":
		name = "style.css"
	case p == "logo.svg":
		name = "logo.svg"
	case p == "favicon.ico":
		// Fixed path requested automatically by browsers; tab/bookmark icon (multi-size ICO, see assets/)
		name = "favicon.ico"
	case p == "apple-touch-icon.png":
		// The iOS home screen icon only accepts PNG (ICO is ignored), so a separate 180x180 image is shipped
		name = "apple-touch-icon.png"
	case strings.HasPrefix(p, "js/render/"):
		// Under render/ only one level of flat file names is allowed
		rest := strings.TrimPrefix(p, "js/render/")
		if rest == "" || strings.ContainsAny(rest, "/\\") || strings.Contains(rest, "..") {
			http.NotFound(w, r)
			return
		}
		name = "js/render/" + rest
	case strings.HasPrefix(p, "js/"):
		rest := strings.TrimPrefix(p, "js/")
		// Only flat file names: no subdirectories, backslashes, or ..
		if rest == "" || strings.ContainsAny(rest, "/\\") || strings.Contains(rest, "..") {
			http.NotFound(w, r)
			return
		}
		name = "js/" + rest
	default:
		http.NotFound(w, r)
		return
	}
	web.ServeAsset(w, r, name)
}
