package deepai

import (
	"strings"
	"testing"
)

func TestMaskSecret(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"a", "a***"},
		{"abcdefghij", "a***"},           // len == 10 takes the short branch
		{"abcdefghijk", "abcdef...hijk"}, // only len 11 keeps first 6 and last 4
		{"sk-1234567890abcdef", "sk-123...cdef"},
	}
	for _, c := range cases {
		if got := MaskSecret(c.in); got != c.want {
			t.Errorf("MaskSecret(%q)=%q, want %q", c.in, got, c.want)
		}
	}
}

// TestMaskProxyNeverLeaksCredentials is a security assertion: the proxy username/password
// must never appear in logs or console labels.
func TestMaskProxyNeverLeaksCredentials(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"http://user:secret@10.0.0.1:8080", "10.0.0.1:8080"},
		{"  socks5://u:p@proxy.local:1080  ", "proxy.local:1080"},
		{"http://10.0.0.1:8080", "10.0.0.1:8080"},
		{"not-a-url", ""},
		{"http://", ""},
	}
	for _, c := range cases {
		got := MaskProxy(c.in)
		if got != c.want {
			t.Errorf("MaskProxy(%q)=%q, want %q", c.in, got, c.want)
		}
		if strings.Contains(got, "secret") || strings.Contains(got, "u:p") {
			t.Errorf("MaskProxy(%q) leaked credentials: %q", c.in, got)
		}
	}
}
