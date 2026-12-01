package model

import (
	"strings"
	"testing"
)

func TestRandomTokenIsHexAndUnique(t *testing.T) {
	a, b := RandomToken(16), RandomToken(16)
	if len(a) != 32 {
		t.Fatalf("RandomToken(16) length = %d, want 32", len(a))
	}
	if strings.Trim(a, "0123456789abcdef") != "" {
		t.Fatalf("RandomToken should be lowercase hex, got %q", a)
	}
	if a == b {
		t.Fatal("two RandomToken calls should differ")
	}

	if got := RandomToken(0); got != "" {
		t.Fatalf("RandomToken(0) = %q, want empty", got)
	}
	if got := RandomHex(1); len(got) != 2 {
		t.Fatalf("RandomHex(1) length = %d, want 2", len(got))
	}
}

func TestKeyFingerprintAndShortHash(t *testing.T) {
	// Fingerprint behavior is value-independent; deliberately use a "runtime-built string" rather than a literal,
	// so key scanners (gitleaks generic-api-key) do not treat it as a real credential.
	key := strings.Repeat("fa", 12)
	fp := KeyFingerprint(key)
	if len(fp) != 16 {
		t.Fatalf("KeyFingerprint length = %d, want 16", len(fp))
	}
	if strings.Trim(fp, "0123456789abcdef") != "" {
		t.Fatalf("KeyFingerprint should be lowercase hex, got %q", fp)
	}
	if fp != KeyFingerprint("  "+key+"\n") {
		t.Fatal("KeyFingerprint should TrimSpace first")
	}
	if fp == KeyFingerprint(key+"x") {
		t.Fatal("different Keys should not collide")
	}

	short := ShortHash(key)
	if len(short) != 8 || !strings.HasPrefix(fp, short) {
		t.Fatalf("ShortHash=%q should be the first 8 chars of KeyFingerprint=%q", short, fp)
	}
}
