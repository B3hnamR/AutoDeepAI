package deepai

import (
	"net/url"
	"strings"
)

// MaskSecret masks a sensitive string, keeping only the leading and trailing fragments.
func MaskSecret(s string) string {
	if s == "" {
		return ""
	}
	if len(s) <= 10 {
		return s[:1] + "***"
	}
	return s[:6] + "..." + s[len(s)-4:]
}

// MaskProxy returns only the proxy host:port (never leaks username/password).
func MaskProxy(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	hasScheme := strings.Contains(raw, "://")
	if !hasScheme {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (!hasScheme && u.Port() == "") {
		return ""
	}
	return u.Host
}
