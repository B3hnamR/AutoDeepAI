package httpx

import (
	"compress/gzip"
	"net/http"
	"strconv"
	"strings"
)

// --- Response compression ---
//
// A console /admin/api/accounts page defaults to 50 accounts (about 20~40KB JSON),
// and /admin/api/overview with the model catalog is also tens of KB; on a LAN / remote deploy these
// are plain text, and gzip usually compresses to 1/5~1/10. Embedded JS / CSS likewise.
//
// Compress only "clearly compressible" types and **skip SSE**: streaming responses must flush per frame when compressed,
// which many clients mishandle, and the gain is near zero.

// compressibleType reports whether a response should be compressed.
func compressibleType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if ct == "" {
		return false
	}
	// SSE must be skipped: per-frame flush + gzip starves clients of increments.
	if strings.HasPrefix(ct, "text/event-stream") {
		return false
	}
	switch {
	case strings.HasPrefix(ct, "application/json"),
		strings.HasPrefix(ct, "text/"),
		strings.HasPrefix(ct, "application/javascript"),
		strings.HasPrefix(ct, "application/xml"),
		strings.HasPrefix(ct, "image/svg+xml"):
		return true
	}
	return false
}

// gzipWriter decides per Content-Type whether to actually compress.
//
// Deciding is delayed to WriteHeader because handlers usually Set("Content-Type") then
// WriteHeader, when the type is known; deciding earlier would force every handler to declare it.
type gzipWriter struct {
	http.ResponseWriter
	gz        *gzip.Writer
	decided   bool
	compress  bool
	wroteHead bool
}

func (w *gzipWriter) decide() {
	if w.decided {
		return
	}
	w.decided = true
	ct := w.Header().Get("Content-Type")
	// An existing Content-Encoding (e.g. upstream pass-through) means no extra layer.
	if w.Header().Get("Content-Encoding") != "" || !compressibleType(ct) {
		return
	}
	w.compress = true
	w.Header().Del("Content-Length")
	w.Header().Add("Vary", "Accept-Encoding")
	w.Header().Set("Content-Encoding", "gzip")
	w.gz = gzip.NewWriter(w.ResponseWriter)
}

func (w *gzipWriter) WriteHeader(code int) {
	if w.wroteHead {
		return
	}
	w.wroteHead = true
	// 1xx / 204 / 304 have no body: adding Content-Encoding makes proxies and clients
	// treat an empty body as a compressed stream (most likely on a 304 ETag hit).
	if code >= 200 && code != http.StatusNoContent && code != http.StatusNotModified {
		w.decide()
	} else {
		w.decided = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *gzipWriter) Write(p []byte) (int, error) {
	if !w.wroteHead {
		w.WriteHeader(http.StatusOK)
	}
	if w.compress {
		return w.gz.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

// Flush flushes gzip first in compressed mode (otherwise the buffer stalls increments).
func (w *gzipWriter) Flush() {
	if w.compress {
		_ = w.gz.Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *gzipWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// close ends the compressed stream; only meaningful when actually compressed.
func (w *gzipWriter) close() {
	if w.compress && w.gz != nil {
		_ = w.gz.Close()
	}
}

// WithGzip compresses text responses for clients declaring gzip support.
func WithGzip(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead || !AcceptsGzip(r) {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipWriter{ResponseWriter: w}
		defer gw.close()
		next.ServeHTTP(gw, r)
	})
}

// AcceptsGzip reports whether the client accepts gzip (supports q weight; q=0 rejects).
//
// Cannot simply check `strings.Contains(params, "q=0")`: that would treat q=0.5 (accepted)
// as a rejection. Here the number after "q=" is compared.
func AcceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		enc, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(enc), "gzip") {
			continue
		}
		return encodingWeight(params) > 0
	}
	return false
}

// encodingWeight takes weight from params like ";q=0.5", default 1.
func encodingWeight(params string) float64 {
	for _, p := range strings.Split(params, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
			continue
		}
		if w, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return w
		}
		return 0
	}
	return 1
}
