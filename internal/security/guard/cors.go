package guard

import (
	"net"
	"net/http"
	"net/url"
	"strings"
)

// --- CORS and origin validation ---
//
// All pure functions: settings are passed in, easing tests (see cors_test.go).

// Origin returns the Allow-Origin value to send the browser; empty means not allowed.
//
// configured is the explicit allow list from console settings (comma separated): when non-empty, only exact
// matches in the list are accepted (no wildcards; entries containing '*' are invalid). An empty list falls back to the default
// policy: allow loopback sources only (localhost / 127.0.0.1 / [::1], any port).
func Origin(raw, configured string) string {
	if raw == "" || raw == "null" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}

	// 1) explicit allow list (comma separated, values from console settings)
	if cfg := strings.TrimSpace(configured); cfg != "" {
		if InAllowList(raw, cfg) {
			return raw
		}
		return ""
	}

	// 2) default local only: the host must be in the loopback set
	if !isLoopbackHost(u.Hostname()) {
		return ""
	}
	if port := u.Port(); port != "" {
		return u.Scheme + "://" + net.JoinHostPort(u.Hostname(), port)
	}
	return u.Scheme + "://" + u.Hostname()
}

// InAllowList reports whether origin hits the explicit allow list.
//
// Exact match per entry (case-insensitive); wildcard entries are invalid — better to reject than to
// silently become `*`. Admin same-origin checks and console CORS share this predicate.
func InAllowList(origin, configured string) bool {
	for _, entry := range strings.Split(configured, ",") {
		entry = strings.TrimSpace(entry)
		if entry != "" && !hasWildcard(entry) && strings.EqualFold(entry, origin) {
			return true
		}
	}
	return false
}

// WriteHeaders writes CORS response headers only when the origin passed validation.
func WriteHeaders(w http.ResponseWriter, allowed string) {
	if allowed == "" || hasWildcard(allowed) {
		return
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", allowed)
	h.Set("Vary", "Origin")
	h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, x-api-key, anthropic-version, anthropic-beta, X-Admin-Password, X-Session-Affinity")
	h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	h.Set("Access-Control-Expose-Headers", "X-Request-Id, Retry-After")
}

func hasWildcard(s string) bool { return strings.IndexByte(s, '*') >= 0 }

func isLoopbackHost(host string) bool {
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// IsLoopbackAddr reports whether remoteAddr is from local loopback.
func IsLoopbackAddr(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
