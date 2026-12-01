package server

import (
	"autodeepai/internal/platform/httpx"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

var hex16 = regexp.MustCompile(`^[0-9a-f]{16}$`)

// TestRequestIDGeneratedAndEchoed guards the request-id middleware.
//
// This capability previously existed only in CORS's Expose-Headers declaration (declared but never generated), so logs and responses could never be correlated.
func TestRequestIDGeneratedAndEchoed(t *testing.T) {
	s, _ := newTestServer(t, nil)

	rec := do(t, s, http.MethodGet, "/ping", "", "")
	if got := rec.Header().Get("X-Request-Id"); !hex16.MatchString(got) {
		t.Fatalf("a 16-char hex request id should be generated, got %q", got)
	}

	// A valid incoming value is echoed as-is (handy for cross-service correlation).
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Request-Id", "trace-abc_123")
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req)
	if got := rec2.Header().Get("X-Request-Id"); got != "trace-abc_123" {
		t.Fatalf("a valid request id should be echoed, got %q", got)
	}

	// An invalid incoming value must be replaced (guarding against log injection / header pollution).
	req3 := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req3.RemoteAddr = "127.0.0.1:1234"
	req3.Header.Set("X-Request-Id", "bad id\nwith newline")
	rec3 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec3, req3)
	if got := rec3.Header().Get("X-Request-Id"); !hex16.MatchString(got) {
		t.Fatalf("an invalid request id should be replaced, got %q", got)
	}
}

// TestMetricsEndpoint verifies the format and auth of /metrics.
func TestMetricsEndpoint(t *testing.T) {
	s, _ := newTestServer(t, nil)
	do(t, s, http.MethodGet, "/health", "", "") // create one request count

	rec := do(t, s, http.MethodGet, "/metrics", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics = %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("Content-Type = %q, want the Prometheus text format", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"# TYPE gateway_requests_total counter",
		`gateway_requests_total{class="2xx"}`,
		"gateway_request_duration_seconds_sum",
		"gateway_inflight_requests",
		`gateway_accounts{state="total"}`,
		"go_goroutines",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output is missing %q:\n%s", want, body)
		}
	}
	if rec := do(t, s, http.MethodPost, "/metrics", "", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /metrics should return 405, got %d", rec.Code)
	}
}

// TestGzipCompressesJSON verifies JSON responses are compressed and the content is recoverable.
func TestGzipCompressesJSON(t *testing.T) {
	s, _ := newTestServer(t, nil)

	req := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("missing Vary: Accept-Encoding; proxies may cache the wrong version")
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gunzip failed: %v", err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("failed to read decompressed content: %v", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(raw)), "{") {
		t.Fatalf("decompressed content is not JSON: %s", raw)
	}
}

// TestGzipSkipsSSE verifies streaming responses are not compressed (per-frame flush semantics must not break).
func TestGzipSkipsSSE(t *testing.T) {
	h := httpx.WithGzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"a\":1}\n\n"))
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if enc := rec.Header().Get("Content-Encoding"); enc != "" {
		t.Fatalf("SSE must not be compressed, Content-Encoding = %q", enc)
	}
	if body := rec.Body.String(); !strings.Contains(body, "data:") {
		t.Fatalf("the SSE body should be output verbatim: %q", body)
	}
}

// TestGzipSkipsBodylessStatus verifies 304/204 are never given a Content-Encoding.
//
// The easiest trap is an asset hitting ETag and returning 304: a 304 has no body, and with a gzip header proxies
func TestGzipSkipsBodylessStatus(t *testing.T) {
	for _, code := range []int{http.StatusNotModified, http.StatusNoContent} {
		h := httpx.WithGzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
		}))
		req := httptest.NewRequest(http.MethodGet, "/js/app.js", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if enc := rec.Header().Get("Content-Encoding"); enc != "" {
			t.Fatalf("status %d must not carry Content-Encoding, got %q", code, enc)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("status %d must not carry a body, got %d bytes", code, rec.Body.Len())
		}
	}
}

// TestGzipHonorsQZero verifies gzip;q=0 is honored (the client explicitly refuses).
func TestGzipHonorsQZero(t *testing.T) {
	if httpx.AcceptsGzip(reqWithEncoding("gzip;q=0")) {
		t.Fatal("gzip;q=0 should be treated as refusal")
	}
	if !httpx.AcceptsGzip(reqWithEncoding("deflate, gzip;q=0.5")) {
		t.Fatal("gzip;q=0.5 should be treated as acceptance")
	}
	if httpx.AcceptsGzip(reqWithEncoding("")) {
		t.Fatal("an empty Accept-Encoding should not compress")
	}
}

func reqWithEncoding(enc string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if enc != "" {
		r.Header.Set("Accept-Encoding", enc)
	}
	return r
}
