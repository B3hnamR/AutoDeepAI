// Package configenv unifies the three basic forms of "read env var + fallback default".
//
// Why one package: this logic previously had 5 separate implementations —
// root env.go (envOr/envInt/envBool), deepai.EnvOr/EnvInt,
// respstate.envPositiveInt, credimport.envOr, and proxy parsing.
// Their handling of "empty string / whitespace / invalid numbers / bool spellings" differed,
// so "set the env var but it did not take effect" meant rechecking which implementation was at fault each time.
//
// Semantics (after unification):
//   - empty string and whitespace are treated as unset, returning the default;
//   - Int returns the default on parse failure (no panic, no error);
//   - Bool accepts 1/true/yes/on and 0/false/no/off (case-insensitive).
package configenv

import (
	"os"
	"strconv"
	"strings"
)

// Or returns the env var value (trimmed), or def when unset or empty.
func Or(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// Int returns an integer env var; def when unset or on parse failure.
func Int(key string, def int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return n
}

// Bool returns a boolean env var; def when unset or unrecognized.
func Bool(key string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

// PositiveInt only accepts positive-integer env vars (def when <=0 or on parse failure).
//
// For "count / duration" configs where zero is meaningless: writing 0 is usually a mistake,
// and silently treating it as 0 disables the whole feature (e.g. setting a history cap to 0).
func PositiveInt(key string, def int) int {
	if n := Int(key, 0); n > 0 {
		return n
	}
	return def
}
