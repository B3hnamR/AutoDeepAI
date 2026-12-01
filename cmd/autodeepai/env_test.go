package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestIsLoopbackListen(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{"127.0.0.1", true},
		{"127.0.0.2", true},
		{"localhost", true},
		{"LOCALHOST", true},
		{"  localhost  ", true},
		{"::1", true},
		{"[::1]", true},
		{"", false},
		{"0.0.0.0", false},
		{"::", false},
		{"[::]", false},
		{"192.168.1.10", false},
		{"10.0.0.1", false},
		{"example.com", false},
	}
	for _, c := range cases {
		if got := isLoopbackListen(c.host); got != c.want {
			t.Errorf("isLoopbackListen(%q) = %v, want %v", c.host, got, c.want)
		}
	}
}

func TestEnvHelpers(t *testing.T) {
	t.Setenv("TEST_ENV_STR", "custom")
	t.Setenv("TEST_ENV_INT", "42")
	t.Setenv("TEST_ENV_BOOL", "true")

	if got := envOr("TEST_ENV_STR", "def"); got != "custom" {
		t.Fatalf("envOr = %q, want custom", got)
	}
	if got := envOr("TEST_ENV_MISSING", "def"); got != "def" {
		t.Fatalf("envOr missing = %q, want def", got)
	}
	if got := envInt("TEST_ENV_INT", 7); got != 42 {
		t.Fatalf("envInt = %d, want 42", got)
	}
	if got := envInt("TEST_ENV_MISSING", 7); got != 7 {
		t.Fatalf("envInt missing = %d, want 7", got)
	}
	if got := envBool("TEST_ENV_BOOL", false); !got {
		t.Fatal("envBool = false, want true")
	}
	if got := envBool("TEST_ENV_MISSING", true); !got {
		t.Fatal("envBool missing = false, want true")
	}
}

func TestDefaultDataPath(t *testing.T) {
	got := defaultDataPath()
	if !strings.HasSuffix(filepath.ToSlash(got), "autodeepai-data.json") {
		t.Fatalf("defaultDataPath() = %q, should end with autodeepai-data.json", got)
	}
}

func TestDesktopListenHost(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{" localhost ", "127.0.0.1"}, {"127.0.0.1", "127.0.0.1"}, {"[::1]", "::1"},
		{"0.0.0.0", ""}, {"::", ""}, {"", ""}, {"192.168.1.10", ""}, {"example.com", ""},
	} {
		got, err := desktopListenHost(tc.input)
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("desktopListenHost(%q) = %q, %v; want %q", tc.input, got, err, tc.want)
		}
	}
}

func TestDesktopNavigation(t *testing.T) {
	const base = "http://127.0.0.1:10087/"
	for _, tc := range []struct {
		raw             string
		local, external bool
	}{
		{base, true, false},
		{base + "login", true, false},
		{base + "login/open?id=session", true, true},
		{base + "login/open", true, false},
		{"https://github.com/B3hnamR/AutoDeepAI", false, true},
		{"https://github.com/B3hnamR/AutoDeepAI/releases", false, true},
		{"https://github.com.example/B3hnamR/AutoDeepAI", false, false},
		{"https://user@github.com/B3hnamR/AutoDeepAI", false, false},
		{"http://127.0.0.1:1234/login/open?id=session", false, false},
		{"javascript:alert(1)", false, false},
		{"file:///C:/example", false, false},
	} {
		if got := desktopLocalURL(base, tc.raw); got != tc.local {
			t.Errorf("desktopLocalURL(%q) = %v; want %v", tc.raw, got, tc.local)
		}
		if got := desktopExternalURL(base, tc.raw); got != tc.external {
			t.Errorf("desktopExternalURL(%q) = %v; want %v", tc.raw, got, tc.external)
		}
	}
}
