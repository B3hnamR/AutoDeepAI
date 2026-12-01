// Package proxy provides the shared pool proxy list: round-robin assignment, masked labels and proxy file reading.
//
// Background: the pool lived inside registration (internal/register). After the email registration module
// was removed, the pool still needs "per-account egress" (upstream daily free quota is shared by egress IP),
// so it was split into its own package with no registration/mailbox dependency.
package proxy

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
)

// ProxyPool is a thread-safe round-robin proxy pool.
type ProxyPool struct {
	entries []string

	mu   sync.Mutex
	next int
}

// NewProxyPool parses a proxy list; returns (nil, nil) when raw is empty.
//
// Supports newline / comma / semicolon separation; entries must be full URLs:
// http://user:pass@host:port, https://... or socks5://...
func NewProxyPool(raw string) (*ProxyPool, error) {
	entries := ParseProxyList(raw)
	if len(entries) == 0 {
		return nil, nil
	}
	for _, entry := range entries {
		u, err := url.Parse(entry)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("invalid proxy format: %s", ProxyLabel(entry))
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "socks5", "socks5h":
		default:
			return nil, fmt.Errorf("unsupported proxy scheme %q: %s", u.Scheme, ProxyLabel(entry))
		}
	}
	return &ProxyPool{entries: entries}, nil
}

// ParseProxyList parses newline / comma separated proxies into a list (empty/dedup/comments removed).
//
// Comments are judged **per line** (leading `#`), not after splitting: spaces / commas /
// semicolons were all separators, so a comment like `#added-2026...(6 entries, no restart)` with spaces or
// commas was cut into fragments that, without a leading `#`, became proxies ->
// `invalid proxy format: invalid` (online 2026-11-22). Comments should be whole lines.
func ParseProxyList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	replacer := strings.NewReplacer(";", "\n", ",", "\n", " ", "\n", "\t", "\n")
	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		// Whole-line comment: skip (spaces / commas / brackets allowed inside).
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		for _, entry := range strings.Split(replacer.Replace(line), "\n") {
			entry = strings.TrimSpace(entry)
			if entry == "" || strings.HasPrefix(entry, "#") || seen[entry] {
				continue
			}
			seen[entry] = true
			out = append(out, entry)
		}
	}
	return out
}

// Len returns the proxy count.
func (p *ProxyPool) Len() int {
	if p == nil {
		return 0
	}
	return len(p.entries)
}

// Next returns a proxy round-robin; empty when the pool is empty.
func (p *ProxyPool) Next() string {
	if p == nil || len(p.entries) == 0 {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	raw := p.entries[p.next%len(p.entries)]
	p.next++
	return raw
}

// ProxyLabel returns host:port without credentials (logs / console).
func ProxyLabel(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "-"
	}
	hasScheme := strings.Contains(raw, "://")
	if !hasScheme {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (!hasScheme && u.Port() == "") {
		return "invalid"
	}
	return u.Host
}

// ReadProxyFile reads a proxy file (one per line, # comments).
func ReadProxyFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
