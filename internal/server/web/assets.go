// Package web is the console static-asset package: it embeds HTML / CSS / ES modules / icons into the binary
// and is responsible for response headers such as content fingerprints (ETag), Content-Type, and CSP.
//
// These assets used to be an embed.FS plus 200 lines of serving code inside internal/server, tangled with routing and protocol implementation. The assets are fixed at compile time with no runtime dependencies, so after extraction into their own package:
//   - internal/server only needs `web.ServeAsset(w, r, name)`;
//   - asset path validity (the whitelist) stays in the routing layer; the embed is not exposed for browsing;
//   - contract tests (console_*.go) can assert directly against the web package.
package web

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"

	"autodeepai/internal/platform/httpx"
)

// The console is a static bundle of "markup + styles + a set of ES modules", all embedded in the binary:
// no external dependencies, no build step, offline-capable.
//
//go:embed index.html login.html style.css logo.svg favicon.ico apple-touch-icon.png js/*.js js/render/*.js
var FS embed.FS

// HTML is the console page markup (no inline scripts or styles).
//
// It stays a variable so contract tests can assert against the markup directly (see internal/server/console_test.go).
var HTML = MustRead("index.html")

// LoginHTML is the /login page markup (the login page has its own DOM, different from index.html).
var LoginHTML = MustRead("login.html")

// CSS is the console stylesheet (extracted from index.html into its own asset).
var CSS = MustRead("style.css")

// Read reads one embedded asset.
//
// Asset names are relative to this package's directory ("index.html" / "js/app.js"), matching the //go:embed spelling.
//
// A "web/" prefix was once also accepted (when assets lived under internal/server/web/); keeping two spellings left call sites guessing which to use, so it was removed.
func Read(name string) ([]byte, error) {
	return FS.ReadFile(name)
}

// MustRead reads one embedded asset and panics when missing (compile-time assets; a missing one is a build error).
func MustRead(name string) []byte {
	b, err := Read(name)
	if err != nil {
		panic("missing console asset: " + name + ": " + err.Error())
	}
	return b
}

// ScriptNames returns the resource names of all embedded scripts (sorted; can be fed straight to Read).
//
// Why it is exposed separately: contract tests validate id references grouped by "which page this script belongs to" (login.js's #loginPw lives in login.html, not index.html).
func ScriptNames() []string {
	var names []string
	for _, dir := range []string{"js", "js/render"} {
		entries, err := FS.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".js") {
				continue
			}
			names = append(names, dir+"/"+e.Name())
		}
	}
	sort.Strings(names)
	return names
}

// Scripts returns the concatenation of all modular scripts, for contract tests' "string presence" assertions.
//
// The frontend is split into multiple ES modules: when asserting that a function name / selector exists, all scripts must be scanned, otherwise tests silently stop passing after the split (more dangerous than a wrong assertion).
func Scripts() string {
	var b strings.Builder
	for _, name := range ScriptNames() {
		if raw, err := Read(name); err == nil {
			b.Write(raw)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// assetType gives the Content-Type of an embedded asset.
func assetType(name string) string {
	switch path.Ext(name) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".ico":
		//
		// The official type is image/vnd.microsoft.icon (RFC 7903), but image/x-icon is the most common spelling in the wild and understood by every browser; nginx's default is matched here.
		return "image/x-icon"
	case ".png":
		return "image/png"
	case ".svg":
		return "image/svg+xml"
	default:
		return "application/octet-stream"
	}
}

// CSP is the content security policy of the console pages.
//
// The console holds the admin password, making it the page most worth protecting with a CSP. All assets are same-origin with no external references, so no directive needs loosening:
//   - script-src 'self': inline scripts are banned outright (the theme bootstrap script is an external file too);
//   - style-src 'self': inline style attributes were removed from the markup (replaced with named utility classes);
//   - connect-src 'self': the console only calls its own /admin/api/*;
//   - frame-ancestors 'none' + form-action 'self': guard against clickjacking and exfiltration.
const CSP = "default-src 'self'; script-src 'self'; style-src 'self'; " +
	"img-src 'self' data:; connect-src 'self'; font-src 'self'; " +
	"base-uri 'none'; form-action 'self'; frame-ancestors 'none'; object-src 'none'"

// assetETags caches content fingerprints of embedded assets (assets are fixed at compile time; computing once is enough).
var assetETags sync.Map // name -> string

// assetETag returns the asset's content ETag (of the form "abc...").
func assetETag(name string, raw []byte) string {
	if v, ok := assetETags.Load(name); ok {
		return v.(string)
	}
	sum := sha256.Sum256(raw)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	assetETags.Store(name, etag)
	return etag
}

// ServeAsset writes one embedded asset (page / style / script / icon).
func ServeAsset(w http.ResponseWriter, r *http.Request, name string) {
	raw, err := Read(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", assetType(name))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	// Pages and scripts share an origin, so the CSP applies to both (pages contain no inline scripts / styles).
	h.Set("Content-Security-Policy", CSP)

	// Assets update together with the binary: HTML is revalidated every time, JS/CSS hit 304 via ETag.
	// The old implementation used no-store everywhere, re-downloading all 17 first-screen modules on every load.
	etag := assetETag(name, raw)
	h.Set("ETag", etag)
	if strings.HasSuffix(name, ".html") {
		h.Set("Cache-Control", "no-store")
	} else {
		h.Set("Cache-Control", "no-cache")
		if httpx.ETagMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	_, _ = w.Write(raw)
}
