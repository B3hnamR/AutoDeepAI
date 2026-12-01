package main

import (
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"autodeepai/internal/platform/configenv"
)

func desktopListenHost(host string) (string, error) {
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if strings.EqualFold(host, "localhost") {
		return "127.0.0.1", nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return ip.String(), nil
	}
	return "", errors.New("the desktop app requires a loopback listen address (127.0.0.1 or ::1); use the CLI for LAN access")
}

func desktopLocalURL(base, raw string) bool {
	origin, err := url.Parse(base)
	if err != nil {
		return false
	}
	target, err := url.Parse(raw)
	return err == nil && target.User == nil && target.Scheme == origin.Scheme && target.Host == origin.Host
}

func desktopExternalURL(base, raw string) bool {
	target, err := url.Parse(raw)
	if err != nil || target.User != nil {
		return false
	}
	// Open OAuth in the regular browser so the provider can use its own cookies.
	if desktopLocalURL(base, raw) {
		return target.Path == "/login/open" && target.Query().Get("id") != ""
	}
	return target.Scheme == "https" && target.Host == "github.com" &&
		(target.Path == "/B3hnamR/AutoDeepAI" || target.Path == "/B3hnamR/AutoDeepAI/releases")
}

// Startup flag and environment variable parsing.
// Extracted so main() only wires things together and env defaults live in one
// place for easy reference against README §5.

func defaultDataPath() string {
	const name = "autodeepai-data.json"

	if exe, err := os.Executable(); err == nil {
		legacy := filepath.Join(filepath.Dir(exe), name)
		if _, err := os.Stat(legacy); err == nil {
			return legacy
		}
	}
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "autodeepai", name)
	}
	return name
}

// The three "read env var + default" helpers are unified in internal/configenv
// (previously each of root, deepai, respstate, credimport had its own with
// slightly different semantics).
func envOr(key, def string) string      { return configenv.Or(key, def) }
func envInt(key string, def int) int    { return configenv.Int(key, def) }
func envBool(key string, def bool) bool { return configenv.Bool(key, def) }

// isLoopbackListen reports whether the listen address only accepts local connections.
//
// Empty string / 0.0.0.0 / :: all mean listen on every interface, i.e. exposed
// externally, so they don't count as loopback.
func isLoopbackListen(host string) bool {
	host = strings.TrimSpace(host)
	switch strings.ToLower(host) {
	case "", "0.0.0.0", "::", "[::]":
		return false
	case "localhost":
		return true
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		return ip.IsLoopback()
	}
	return false
}
