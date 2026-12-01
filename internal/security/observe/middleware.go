package observe

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"

	"autodeepai/internal/platform/logx"
	"autodeepai/internal/security/guard"
)

// --- request id / access log / metrics middleware ---
//
// Done in one middleware layer rather than scattered across handlers:
//   - request id: generate and echo X-Request-Id (CORS already declared it in Expose-Headers,
//     but it was never generated), so logs and responses can be correlated;
//   - access log: one JSON line (method/path/status/ms/bytes/remote/request_id),
//     excluding static assets to avoid spam;
//   - metrics: status classes, duration totals and in-flight counts into atomic counters for /metrics.

type requestIDKey struct{}

// NewRequestID generates a 16-hex-char request id.
func NewRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Falls back to a timestamp without randomness: request ids only correlate logs, no crypto strength needed.
		return fmt.Sprintf("%016x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// SanitizeRequestID accepts only length-bounded, charset-safe incoming ids (for cross-service tracing).
func SanitizeRequestID(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 64 {
		return ""
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.':
		default:
			return ""
		}
	}
	return s
}

// statusWriter records status and response bytes, passing through Flush / Unwrap.
//
// Unwrap is required: http.ResponseController and some middleware use it to get the underlying
// ResponseWriter (unused here but kept for the future).
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// isStaticAsset reports static assets that need no access log.
func isStaticAsset(path string) bool {
	switch {
	// favicon / apple-touch-icon are here too: browsers auto-request them on every page open,
	// and without this whitelist each console visit adds two log lines.
	case path == "/style.css", path == "/logo.svg", path == "/ping",
		path == "/favicon.ico", path == "/apple-touch-icon.png":
		return true
	case strings.HasPrefix(path, "/js/"):
		return true
	}
	return false
}

// IsStaticAsset reports a "no access log" static asset path.
func IsStaticAsset(path string) bool { return isStaticAsset(path) }

// Middleware installs request id, access log and metrics.
//
// Depends only on *Metrics: pool/lane numbers do not affect request counts, keeping this layer store-free.
func Middleware(m *Metrics, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := SanitizeRequestID(r.Header.Get("X-Request-Id"))
		if id == "" {
			id = NewRequestID()
		}
		w.Header().Set("X-Request-Id", id)

		sw := &statusWriter{ResponseWriter: w}
		m.inflight.Add(1)
		start := time.Now()

		next.ServeHTTP(sw, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))

		d := time.Since(start)
		m.inflight.Add(-1)
		status := sw.status
		if status == 0 {
			status = http.StatusOK
		}
		if strings.HasPrefix(r.URL.Path, "/admin/") {
			m.ObserveBasic(status, d)
		} else {
			m.Observe(EndpointLabel(r.URL.Path), status, d)
		}

		if !isStaticAsset(r.URL.Path) {
			logx.Info("access",
				"request_id", id,
				"method", r.Method,
				"path", r.URL.Path,
				"status", status,
				"ms", d.Milliseconds(),
				"bytes", sw.bytes,
				"remote", guard.ClientIP(r.RemoteAddr),
			)
		}
	})
}
