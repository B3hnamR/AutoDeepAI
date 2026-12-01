package httpx

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// --- Response writing ---

// TestWriteJSONSetsContentTypeAndBody locks in the outward JSON contract.
func TestWriteJSONSetsContentTypeAndBody(t *testing.T) {
	w := httptest.NewRecorder()
	WriteJSON(w, http.StatusTeapot, map[string]any{"ok": true})

	if got, want := w.Code, http.StatusTeapot; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if body := strings.TrimSpace(w.Body.String()); body != `{"ok":true}` {
		t.Fatalf("response body = %q", body)
	}
}

// TestWriteErrEnvelope locks in the error envelope shape (frontend classifies by error.type).
func TestWriteErrEnvelope(t *testing.T) {
	w := httptest.NewRecorder()
	WriteErr(w, http.StatusBadRequest, "broken", "invalid_request_error")

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", w.Code)
	}
	var got struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    int    `json:"code"`
		} `json:"error"`
	}
	decode(t, w.Body.Bytes(), &got)
	if got.Error.Message != "broken" || got.Error.Type != "invalid_request_error" {
		t.Fatalf("error envelope = %+v", got.Error)
	}
	if got.Error.Code != http.StatusBadRequest {
		t.Fatalf("code should be the HTTP status (historical), got %d", got.Error.Code)
	}
}

// TestWriteRawJSONDoesNotReencode verifies raw bytes are written as-is.
func TestWriteRawJSONDoesNotReencode(t *testing.T) {
	w := httptest.NewRecorder()
	// Key order and whitespace must be preserved (upstream pass-through relies on it).
	raw := []byte(`{"b":1, "a":2}`)
	WriteRawJSON(w, http.StatusOK, raw)

	if body := w.Body.String(); body != string(raw) {
		t.Fatalf("response body = %q, want %q (no re-serialization)", body, raw)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
}

// TestContextWithTimeoutCarriesRequestContext verifies the derived ctx still inherits request cancellation.
func TestContextWithTimeoutCarriesRequestContext(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	ctx, cancel := ContextWithTimeout(r, 0) // 0 = expires immediately, but must still inherit the parent ctx
	defer cancel()

	select {
	case <-ctx.Done():
	default:
		t.Fatal("a ctx with 0 timeout should be done")
	}
	if ctx.Value(anyKey{}) != nil {
		t.Fatal("should not inject values from nowhere")
	}
}

type anyKey struct{}

func decode(t *testing.T, raw []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("parse JSON: %v (raw %q)", err, raw)
	}
}

// --- gzip ---

// TestCompressibleType table-drives the compress-or-not decision.
func TestCompressibleType(t *testing.T) {
	cases := map[string]bool{
		"":                                 false,
		"application/json; charset=utf-8":  true,
		"text/html":                        true,
		"application/javascript":           true,
		"image/svg+xml":                    true,
		"text/event-stream":                false, // SSE must be skipped
		"text/event-stream; charset=utf-8": false,
		"image/png":                        false,
		"application/octet-stream":         false,
	}
	for ct, want := range cases {
		if got := compressibleType(ct); got != want {
			t.Fatalf("compressibleType(%q) = %v, want %v", ct, got, want)
		}
	}
}

// TestAcceptsGzipWeights covers q weight parsing (q=0 rejects, q=0.5 accepts).
func TestAcceptsGzipWeights(t *testing.T) {
	cases := []struct {
		header string
		want   bool
	}{
		{"", false},
		{"gzip", true},
		{"gzip, deflate, br", true},
		{"deflate", false},
		{"gzip;q=0", false},
		{"gzip;q=0.5", true},
		{"GZIP;q=1", true},
		{"br;q=1, gzip;q=0.8", true},
		{"identity", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if c.header != "" {
			r.Header.Set("Accept-Encoding", c.header)
		}
		if got := AcceptsGzip(r); got != c.want {
			t.Fatalf("AcceptsGzip(%q) = %v, want %v", c.header, got, c.want)
		}
	}
}

// TestWithGzipCompressesJSON verifies text responses are really compressed and decompress back.
func TestWithGzipCompressesJSON(t *testing.T) {
	payload := strings.Repeat(`{"k":"v"}`, 200)
	h := WithGzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, payload)
	}))

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if enc := w.Header().Get("Content-Encoding"); enc != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", enc)
	}
	if v := w.Header().Get("Vary"); !strings.Contains(v, "Accept-Encoding") {
		t.Fatalf("Vary = %q, missing Accept-Encoding", v)
	}
	if cl := w.Header().Get("Content-Length"); cl != "" {
		t.Fatalf("Content-Length must be removed when compressed, got %q", cl)
	}

	zr, err := gzip.NewReader(bytes.NewReader(w.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	if string(raw) != payload {
		t.Fatalf("decompressed content differs (%d vs %d bytes)", len(raw), len(payload))
	}
}

// TestWithGzipSkipsWhenClientDoesNotAccept verifies clients without gzip get plaintext.
func TestWithGzipSkipsWhenClientDoesNotAccept(t *testing.T) {
	h := WithGzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))

	if enc := w.Header().Get("Content-Encoding"); enc != "" {
		t.Fatalf("should not compress, Content-Encoding=%q", enc)
	}
	if w.Body.String() != `{"ok":true}` {
		t.Fatalf("response body = %q", w.Body.String())
	}
}

// TestWithGzipSkipsSSE verifies SSE is not compressed (per-frame flush premise).
func TestWithGzipSkipsSSE(t *testing.T) {
	h := WithGzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {}\n\n")
	}))
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if enc := w.Header().Get("Content-Encoding"); enc != "" {
		t.Fatalf("SSE should not be compressed, got %q", enc)
	}
}

// TestWithGzipSkipsBodylessStatus verifies 204/304 carry no Content-Encoding.
//
// A 304 ETag hit is the most common path: adding Content-Encoding makes proxies treat the empty body as a compressed stream.
func TestWithGzipSkipsBodylessStatus(t *testing.T) {
	for _, code := range []int{http.StatusNoContent, http.StatusNotModified} {
		h := WithGzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
		}))
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Accept-Encoding", "gzip")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)

		if w.Code != code {
			t.Fatalf("status = %d, want %d", w.Code, code)
		}
		if enc := w.Header().Get("Content-Encoding"); enc != "" {
			t.Fatalf("%d should have no Content-Encoding, got %q", code, enc)
		}
		if w.Body.Len() != 0 {
			t.Fatalf("%d should have no body, got %q", code, w.Body.String())
		}
	}
}

// TestWithGzipFlushPropagates verifies Flush pushes the buffer out in compressed mode.
func TestWithGzipFlushPropagates(t *testing.T) {
	h := WithGzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"part":1}`)
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, `{"part":2}`)
	}))
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	zr, err := gzip.NewReader(bytes.NewReader(w.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	if string(raw) != `{"part":1}{"part":2}` {
		t.Fatalf("decompressed content = %q", raw)
	}
}

// TestWithGzipKeepsExistingEncoding verifies an upstream-declared Content-Encoding is not re-compressed.
func TestWithGzipKeepsExistingEncoding(t *testing.T) {
	h := WithGzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "br")
		_, _ = io.WriteString(w, "not-really-brotli")
	}))
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if enc := w.Header().Get("Content-Encoding"); enc != "br" {
		t.Fatalf("existing encoding should be kept, got %q", enc)
	}
}

// TestGzipWriterDuplicateWriteHeaderIgnored verifies duplicate WriteHeader avoids superfluous.
func TestGzipWriterDuplicateWriteHeaderIgnored(t *testing.T) {
	w := httptest.NewRecorder()
	gw := &gzipWriter{ResponseWriter: w}
	gw.WriteHeader(http.StatusOK)
	gw.WriteHeader(http.StatusInternalServerError) // should be ignored
	gw.close()

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (second WriteHeader should be ignored)", w.Code)
	}
	if w.Body.Len() != 0 {
		t.Fatalf("empty body, got %q", w.Body.String())
	}
}

// TestGzipWriterUnwrap verifies Unwrap exposes the underlying writer (http.ResponseController relies on it).
func TestGzipWriterUnwrap(t *testing.T) {
	w := httptest.NewRecorder()
	gw := &gzipWriter{ResponseWriter: w}
	if got := gw.Unwrap(); got != w {
		t.Fatalf("Unwrap = %#v, want the original writer", got)
	}
}

// TestWithGzipSkipsHead verifies HEAD responses are never given gzip trailer bytes.
func TestWithGzipSkipsHead(t *testing.T) {
	h := WithGzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
	}))

	r := httptest.NewRequest(http.MethodHead, "/health", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if enc := w.Header().Get("Content-Encoding"); enc != "" {
		t.Fatalf("HEAD should not set Content-Encoding, got %q", enc)
	}
	if w.Body.Len() != 0 {
		t.Fatalf("HEAD should have empty body, got %d bytes", w.Body.Len())
	}
}
