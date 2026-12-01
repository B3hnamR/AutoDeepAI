package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestConsoleAssetsServed guards the console's asset wiring.
//
// The console is split into "markup + styles + ES modules": one missing entry in `go:embed` or
// an unregistered route becomes a runtime 404 (a blank page while go test stays green). This
// test walks every one of them.
func TestConsoleAssetsServed(t *testing.T) {
	s, key := newTestServer(t, nil)

	cases := []struct {
		path     string
		ctype    string
		contains string
		html     bool
	}{
		{"/", "text/html", "/js/app.js", true},
		{"/style.css", "text/css", "--bg", false},
		{"/js/theme-boot.js", "text/javascript", "data-theme", false},
		{"/js/app.js", "text/javascript", "from './copy.js'", false},
		{"/js/copy.js", "text/javascript", "export function t(", false},
		{"/js/format.js", "text/javascript", "fmtCompact", false},
		{"/js/state.js", "text/javascript", "acctPageSize", false},
		{"/js/render/accounts.js", "text/javascript", "renderAccounts", false},
		{"/js/render/logs.js", "text/javascript", "renderLogs", false},
		{"/js/render/keys.js", "text/javascript", "renderKeys", false},
		{"/js/render/settings.js", "text/javascript", "renderSettings", false},
	}
	for _, c := range cases {
		rec := do(t, s, http.MethodGet, c.path, key, "")
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", c.path, rec.Code)
			continue
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, c.ctype) {
			t.Errorf("GET %s Content-Type = %q, want it to contain %q", c.path, ct, c.ctype)
		}
		if !strings.Contains(rec.Body.String(), c.contains) {
			t.Errorf("GET %s content does not contain %q", c.path, c.contains)
		}
		// The page is not cached (it updates with the binary); static assets use ETag
		// revalidation: no-store would re-download all 17 first-screen modules every time.
		cc := rec.Header().Get("Cache-Control")
		if c.html {
			if cc != "no-store" {
				t.Errorf("GET %s Cache-Control = %q, want no-store", c.path, cc)
			}
		} else {
			if cc != "no-cache" {
				t.Errorf("GET %s Cache-Control = %q, want no-cache", c.path, cc)
			}
			if rec.Header().Get("ETag") == "" {
				t.Errorf("GET %s is missing an ETag (no 304 revalidation possible)", c.path)
			}
		}
		// Both the page and the scripts carry the admin session; CSP must not be omitted.
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
			t.Errorf("GET %s is missing a strict CSP, got %q", c.path, csp)
		}
	}
}

// TestConsoleAssetConditionalGET verifies the ETag hits 304 (naturally invalidated after upgrades).
func TestConsoleAssetConditionalGET(t *testing.T) {
	s, key := newTestServer(t, nil)
	first := do(t, s, http.MethodGet, "/js/app.js", key, "")
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("the first response should have an ETag")
	}

	req := httptest.NewRequest(http.MethodGet, "/js/app.js", nil)
	req.RemoteAddr = "127.0.0.1:34567"
	req.Header.Set("If-None-Match", etag)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("with If-None-Match it should return 304, got %d", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("a 304 must not carry a body, got %d bytes", rec.Body.Len())
	}

	// Changed content (upgraded binary) must be re-served: simulated here with a wrong ETag.
	req2 := httptest.NewRequest(http.MethodGet, "/js/app.js", nil)
	req2.RemoteAddr = "127.0.0.1:34567"
	req2.Header.Set("If-None-Match", `"stale"`)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("an ETag mismatch should return 200, got %d", rec2.Code)
	}
}

// TestConsolePageHasNoInlineAssets confirms the markup no longer inlines styles and scripts.
//
// Inlining again would make style.css / app.js dead files and bypass the asset route tests.
func TestConsolePageHasNoInlineAssets(t *testing.T) {
	page := consoleMarkup()
	if strings.Contains(page, "<style>") {
		t.Error("index.html has an inline <style> again")
	}
	if strings.Contains(page, "<script>") {
		t.Error("index.html has an inline <script> again")
	}
	if !strings.Contains(page, `href="/style.css"`) {
		t.Error("index.html does not reference /style.css")
	}
	if !strings.Contains(page, `type="module" src="/js/app.js"`) {
		t.Error("index.html does not reference /js/app.js as an ES module")
	}
}

// TestConsoleAssetPathIsWhitelisted confirms the asset route accepts no arbitrary paths.
//
// Note that `/js/../../etc/passwd` is first normalized into a 301 redirect by net/http's
// ServeMux, which is equally "this file is not served" - the assertion's point is "no file
// content and not 200".
func TestConsoleAssetPathIsWhitelisted(t *testing.T) {
	s, key := newTestServer(t, nil)
	for _, p := range []string{
		"/js/../../etc/passwd",
		"/js/sub/app.js",
		"/js/render/../../app.js",
		"/web/index.html",
		"/neat.css",
	} {
		rec := do(t, s, http.MethodGet, p, key, "")
		if rec.Code == http.StatusOK {
			t.Errorf("GET %s should not be 200 (it should 404 or be normalized into a 301 by the mux)", p)
		}
		if strings.Contains(rec.Body.String(), "root:x:") {
			t.Errorf("GET %s leaked file content", p)
		}
	}
}
