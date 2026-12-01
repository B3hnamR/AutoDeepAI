package deepai

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
)

// PKCE (RFC 7636) param names and algorithm, values byte-for-byte identical to desktop 0.3.45 `deepAISignInUrl` / `exchangeDeepAICode`.

// Desktop shape (src/deepai/api.ts since 0.3.45):
//
//	GET  /deepai_code/desktop_auth/?state=…&port=…&code_challenge=…&code_challenge_method=S256
//	POST /deepai_code/desktop_auth/exchange/  {"code": …, "code_verifier": …}
//
// verifier = base64url(32 random bytes) (43 chars, no padding),
// challenge = base64url(sha256(verifier)) (43 chars, no padding).
const (
	// PKCEParamChallenge / PKCEParamVerifier are the param names on both ends.
	PKCEParamChallenge = "code_challenge"
	PKCEParamVerifier  = "code_verifier"
	// PKCEMethodParam declares the challenge digest algorithm.
	PKCEMethodParam = "code_challenge_method"
	// PKCEMethodS256 is the only algorithm this project supports (and the only one the desktop uses).
	PKCEMethodS256 = "S256"

	// pkceVerifierBytes is the verifier entropy (32 bytes -> 43-char base64url).
	pkceVerifierBytes = 32
	// pkceChallengeLen is the fixed S256 challenge/verifier length; upstream validates the format by it:
	// measured 2026-11-22: `code_challenge=xx` got a 400 `Invalid sign-in proof.`.
	pkceChallengeLen = 43
)

// ErrPKCERandom means randomness could not be obtained (does not happen in normal environments).
var ErrPKCERandom = errors.New("PKCE randomness generation failed")

// PKCEChallenge computes the S256 challenge: base64url(sha256(verifier)), no padding.
func PKCEChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// NewPKCE generates a (verifier, challenge) pair.
//
// The returned verifier lives only in memory (loginSession) and is destroyed with the session after redemption.
func NewPKCE() (string, string, error) {
	buf := make([]byte, pkceVerifierBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", "", fmt.Errorf("%w: %v", ErrPKCERandom, err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(buf)
	return verifier, PKCEChallenge(verifier), nil
}

// ValidPKCEVerifier reports whether the verifier meets the S256 format requirement (43-char base64url).
//
// Use: with `AUTODEEP_LOGIN_PKCE=0` no PKCE processing happens, but if the caller gets a verifier
// from elsewhere, at least reject obviously invalid values before sending upstream.
func ValidPKCEVerifier(verifier string) bool {
	if len(verifier) != pkceChallengeLen {
		return false
	}
	if _, err := base64.RawURLEncoding.DecodeString(verifier); err != nil {
		return false
	}
	return true
}

// Package-level note: constants and utilities are centralized here; client.go / login.go only reference them.
