package guard

import (
	"net/http/httptest"
	"testing"
)

// TestOriginLoopbackDefaults verifies the default policy: only echo local sources.
func TestOriginLoopbackDefaults(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"http://localhost:5173", "http://localhost:5173"},
		{"http://127.0.0.1:10087", "http://127.0.0.1:10087"},
		{"http://[::1]:8080", "http://[::1]:8080"},
		{"https://evil.example.com", ""},
		{"null", ""},
		{"", ""},
		{"file:///etc/passwd", ""},
		{"http://localhost.evil.com", ""},
	}
	for _, c := range cases {
		if got := Origin(c.raw, ""); got != c.want {
			t.Fatalf("Origin(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

// TestOriginAllowList verifies the explicit list: only exact matches pass, wildcard entries are invalid.
func TestOriginAllowList(t *testing.T) {
	const cfg = " https://app.example.com , https://*.evil.com "
	if got := Origin("https://app.example.com", cfg); got != "https://app.example.com" {
		t.Fatalf("an in-list origin should pass, got %q", got)
	}
	if got := Origin("https://other.example.com", cfg); got != "" {
		t.Fatalf("an out-of-list origin should be rejected, got %q", got)
	}
	// Even a local origin follows the list when one is configured.
	if got := Origin("http://localhost:5173", cfg); got != "" {
		t.Fatalf("with a list configured even local origins follow it, got %q", got)
	}
	if got := Origin("https://x.evil.com", cfg); got != "" {
		t.Fatalf("wildcard entries should not apply, got %q", got)
	}
}

// TestInAllowList verifies list-check edges (empty entries, case, wildcards).
func TestInAllowList(t *testing.T) {
	if !InAllowList("https://A.example.com", " , https://a.example.com ") {
		t.Fatal("should match case-insensitively")
	}
	if InAllowList("https://a.example.com", "") {
		t.Fatal("an empty list should not match")
	}
	if InAllowList("https://a.example.com", "*") {
		t.Fatal("a wildcard entry should not match")
	}
}

// TestWriteHeaders verifies CORS headers are written only when allowed, with Vary: Origin.
func TestWriteHeaders(t *testing.T) {
	w := httptest.NewRecorder()
	WriteHeaders(w, "https://app.example.com")
	h := w.Header()
	if got := h.Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Fatalf("Allow-Origin = %q", got)
	}
	if got := h.Get("Vary"); got != "Origin" {
		t.Fatalf("Vary = %q, want Origin", got)
	}
	if got := h.Get("Access-Control-Expose-Headers"); got == "" {
		t.Fatal("should declare Expose-Headers (X-Request-Id / Retry-After)")
	}

	// No header is written when not allowed.
	w2 := httptest.NewRecorder()
	WriteHeaders(w2, "")
	if got := w2.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("no Allow-Origin when not allowed, got %q", got)
	}
}

// TestIsLoopbackAddr verifies source classification.
func TestIsLoopbackAddr(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:34567": true,
		"[::1]:8080":      true,
		"10.0.0.9:1234":   false,
		"192.168.1.5:80":  false,
		"garbage":         false,
	}
	for in, want := range cases {
		if got := IsLoopbackAddr(in); got != want {
			t.Fatalf("IsLoopbackAddr(%q) = %v, want %v", in, got, want)
		}
	}
}
