package server

import (
	"autodeepai/internal/server/web"
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestConsoleFaviconServed guards the fixed "/favicon.ico" path browsers request automatically for the tab icon.
//
// There used to be no favicon: every open of the console / login page made the browser fire one shot at /favicon.ico (landing in access logs as a 404). The icon reuses the DeepAI Code desktop app icon (see docs/assets), so this verifies not only a 200 but also that the content really is ICO / PNG - guarding against some change stuffing in an empty file.
func TestConsoleFaviconServed(t *testing.T) {
	s, key := newTestServer(t, nil)

	cases := []struct {
		path  string
		ctype string
		magic []byte
	}{
		// ICO header: reserved=0, type=1, count>0
		{"/favicon.ico", "image/x-icon", []byte{0x00, 0x00, 0x01, 0x00}},
		{"/apple-touch-icon.png", "image/png", []byte("\x89PNG\r\n\x1a\n")},
		{"/logo.svg", "image/svg+xml", []byte("<svg ")},
	}
	for _, c := range cases {
		rec := do(t, s, http.MethodGet, c.path, key, "")
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", c.path, rec.Code)
			continue
		}
		if ct := rec.Header().Get("Content-Type"); ct != c.ctype {
			t.Errorf("GET %s Content-Type = %q, want %q", c.path, ct, c.ctype)
		}
		if body := rec.Body.Bytes(); !bytes.HasPrefix(body, c.magic) {
			t.Errorf("GET %s is not valid %s (first 8 bytes %x)", c.path, c.ctype, body[:min(8, len(body))])
		}
		// Static assets revalidate via ETag: they follow binary updates, but the browser must not re-download them fully every time.
		if rec.Header().Get("ETag") == "" {
			t.Errorf("GET %s is missing an ETag", c.path)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("GET %s Cache-Control = %q, want no-cache", c.path, cc)
		}
		if xcto := rec.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
			t.Errorf("GET %s is missing nosniff", c.path)
		}

		// Conditional requests must hit 304 (icons update with the version, but need not be re-downloaded every time).
		req := httptest.NewRequest(http.MethodGet, c.path, nil)
		req.RemoteAddr = "127.0.0.1:34567"
		req.Header.Set("If-None-Match", rec.Header().Get("ETag"))
		rec2 := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec2, req)
		if rec2.Code != http.StatusNotModified {
			t.Errorf("GET %s with If-None-Match should return 304, got %d", c.path, rec2.Code)
		}
	}
}

// TestConsolePagesReferenceFavicon confirms both pages declare the icon.
//
// Embedding the file into the binary is not enough: without a <link rel="icon"> in the page, the browser still guesses the default path, and mobile "add to home screen" gets no icon.
func TestConsolePagesReferenceFavicon(t *testing.T) {
	for _, name := range []string{"index.html", "login.html"} {
		page := string(web.MustRead(name))
		for _, want := range []string{
			`<link rel="icon" href="/favicon.ico" sizes="any">`,
			`<link rel="apple-touch-icon" href="/apple-touch-icon.png">`,
			`<img src="/logo.svg" alt="" width="33" height="31">`,
		} {
			if !strings.Contains(page, want) {
				t.Errorf("%s is missing the icon declaration: %s", name, want)
			}
		}
	}
}

// TestConsoleFaviconMatchesDocsAsset guards "a single source of truth for the icon".
//
// The console's favicon.ico is a copy of assets/logo.ico (embed can only read files inside the package). Forgetting to sync after a logo change yields "README shows the new image, the tab still shows the old one" -
// nearly invisible to the eye, yet genuinely two brand assets. This test compares bytes directly.
func TestConsoleFaviconMatchesDocsAsset(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("..", "..", "assets", "logo.ico"))
	if err != nil {
		t.Fatalf("failed to read assets/logo.ico: %v", err)
	}
	got := web.MustRead("favicon.ico")
	if !bytes.Equal(got, want) {
		t.Fatalf("web/favicon.ico differs from assets/logo.ico (%d vs %d bytes): "+
			"both copies must be updated when the icon changes", len(got), len(want))
	}
}
