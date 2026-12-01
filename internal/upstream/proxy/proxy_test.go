package proxy

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseProxyList(t *testing.T) {
	raw := "http://a:1\n#c\nhttp://b:2, http://a:1; http://c:3\n"
	got := ParseProxyList(raw)
	want := []string{"http://a:1", "http://b:2", "http://c:3"}
	if len(got) != len(want) {
		t.Fatalf("ParseProxyList length = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestNewProxyPoolRejectsBadScheme(t *testing.T) {
	if _, err := NewProxyPool("ftp://a:1"); err == nil {
		t.Fatal("unsupported scheme should error")
	}
	if _, err := NewProxyPool("http://a:1"); err != nil {
		t.Fatalf("valid proxy rejected: %v", err)
	}
	if p, err := NewProxyPool(""); err != nil || p != nil {
		t.Fatalf("empty config should return (nil, nil), got (%v, %v)", p, err)
	}
}

func TestProxyPoolNextRoundRobin(t *testing.T) {
	p, err := NewProxyPool("http://a:1,http://b:2")
	if err != nil {
		t.Fatal(err)
	}
	first := p.Next()
	second := p.Next()
	third := p.Next()
	if first == second {
		t.Fatalf("round-robin should switch, both were %q", first)
	}
	if third != first {
		t.Fatalf("two egresses should return to the first, got %q vs %q", third, first)
	}
	var nilPool *ProxyPool
	if got := nilPool.Next(); got != "" {
		t.Fatalf("nil pool should return empty, got %q", got)
	}
	if nilPool.Len() != 0 {
		t.Fatal("nil pool length should be 0")
	}
}

func TestProxyLabelHidesCredentials(t *testing.T) {
	if got := ProxyLabel("http://user:pass@eu.example:10001"); got != "eu.example:10001" {
		t.Fatalf("ProxyLabel = %q", got)
	}
	if got := ProxyLabel(""); got != "-" {
		t.Fatalf("empty proxy label = %q", got)
	}
	if got := ProxyLabel("not a url"); got != "invalid" {
		t.Fatalf("invalid proxy label = %q", got)
	}
}

func TestReadProxyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxies.txt")
	if err := os.WriteFile(path, []byte("http://a:1\nhttp://b:2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := ReadProxyFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(ParseProxyList(raw)); got != 2 {
		t.Fatalf("file proxy count = %d, want 2", got)
	}
}

// TestParseProxyListCommentsWithSpaces locks in the 2026-11-22 pitfall:
// comment lines with spaces / commas / brackets must not become proxy fragments.
func TestParseProxyListCommentsWithSpaces(t *testing.T) {
	raw := `#added-20261122-1218 bringyour bundle 5 (6 entries, no restart needed)
https://a.example.com:7161
#blocked-20261119-1900 deepai-403-exitip https://dead.example.com:7131
https://b.example.com:7155
	# indented comments are also skipped
https://a.example.com:7161
`
	got := ParseProxyList(raw)
	want := []string{"https://a.example.com:7161", "https://b.example.com:7155"}
	if len(got) != len(want) {
		t.Fatalf("parsed %d entries (%v), want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entry %d = %q, want %q", i, got[i], want[i])
		}
	}
	if _, err := NewProxyPool(raw); err != nil {
		t.Fatalf("a pool with spaced comments should not error: %v", err)
	}
}

// TestParseProxyListInlineSeparators locks in "separate multiple proxies on one line by comma / semicolon / space"
// still working (the original form; do not break it with the comment fix).
func TestParseProxyListInlineSeparators(t *testing.T) {
	got := ParseProxyList("http://a:1,http://b:2;http://c:3 http://d:4")
	if len(got) != 4 {
		t.Fatalf("parsed %d entries (%v), want 4", len(got), got)
	}
}
