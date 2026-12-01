package model

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Identifiers and fingerprints: stable short ids for accounts / keys / sessions.
//
// In model, not deepai: store (account dedup), credimport (new accounts),
// guard (per-key limiting) all need it, and should not depend on transport for it.

// RandomHex generates a random hex string of n bytes.
//
// **Panics** on entropy failure instead of a predictable placeholder:
// Its output is account IDs and OAuth state. Silently returning zeros gives two accounts
// the same ID (UpsertAccount dedups by ID -> overwrite) and makes state guessable.
// An environment without entropy cannot work safely; failing early beats corrupting later.
func RandomHex(n int) string {
	if n <= 0 {
		return ""
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable; refusing to generate a predictable ID: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// RandomToken generates a hex string of n random bytes (for OAuth state).
func RandomToken(n int) string { return RandomHex(n) }

// KeyFingerprint returns the first 16 hex chars of the API Key sha256.
func KeyFingerprint(key string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(key)))
	return hex.EncodeToString(sum[:8])
}

// ShortHash returns a short API Key hash for display.
func ShortHash(key string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(key)))
	return hex.EncodeToString(sum[:4])
}
