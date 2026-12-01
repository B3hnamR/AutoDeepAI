package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"autodeepai/internal/core/store"
	"autodeepai/internal/security/guard"
)

// setAdminPassword enables admin password validation.
func setAdminPassword(t *testing.T, s *Server, pw string) {
	t.Helper()
	s.Store.UpdateSettings(func(st *store.Settings) { st.AdminPassword = pw })
}

// hit sends one admin auth request from the given source and returns the status code.
func hit(s *Server, remoteAddr, pw string) int {
	req := httptest.NewRequest(http.MethodPost, "/admin/api/auth", nil)
	req.RemoteAddr = remoteAddr
	if pw != "" {
		req.Header.Set("Authorization", "Bearer "+pw)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec.Code
}

// TestAdminPasswordThrottle is the regression guard for P1-2.
//
// After consecutive failures exceed the threshold, backoff must engage: during it, even a correct password returns 429 (no hint about correctness); recovery happens when backoff expires, and one success resets the counter.
func TestAdminPasswordThrottle(t *testing.T) {
	s, _ := newTestServer(t, nil)
	s.adminGuardBase = 200 * time.Millisecond
	setAdminPassword(t, s, "s3cret")

	const ip = "127.0.0.1:34567" // the default source of newTestServer
	for i := 0; i < guard.FreeAttempts; i++ {
		if code := hit(s, ip, "wrong"); code != http.StatusUnauthorized {
			t.Fatalf("wrong password #%d should return 401, got %d", i+1, code)
		}
	}
	// The 6th failure still counts as "just one wrong attempt": backoff starts its clock from this one.
	if code := hit(s, ip, "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("the attempt that triggers backoff should still return 401, got %d", code)
	}

	// During backoff: both wrong and correct passwords return 429 so the endpoint cannot probe passwords.
	if code := hit(s, ip, "wrong"); code != http.StatusTooManyRequests {
		t.Fatalf("after the threshold it should return 429, got %d", code)
	}
	if code := hit(s, ip, "s3cret"); code != http.StatusTooManyRequests {
		t.Fatalf("a correct password during backoff should also return 429, got %d", code)
	}

	// After backoff expires, access recovers.
	time.Sleep(260 * time.Millisecond)
	if code := hit(s, ip, "s3cret"); code != http.StatusOK {
		t.Fatalf("after backoff ends the request should pass, got %d", code)
	}

	// A success resets the counter: one more wrong attempt is a plain 401, not an immediate 429.
	if code := hit(s, ip, "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("the counter should reset after success, got %d", code)
	}
}

// TestAdminPasswordThrottlePerIP verifies backoff is isolated per source: other machines are unaffected.
func TestAdminPasswordThrottlePerIP(t *testing.T) {
	s, _ := newTestServer(t, nil)
	s.adminGuardBase = 30 * time.Millisecond
	setAdminPassword(t, s, "s3cret")

	const attacker = "10.0.0.9:1234"
	for i := 0; i < guard.FreeAttempts+2; i++ {
		hit(s, attacker, "wrong")
	}
	if code := hit(s, attacker, "s3cret"); code != http.StatusTooManyRequests {
		t.Fatalf("the attacker source should be in backoff, got %d", code)
	}
	// Another source can still authenticate normally.
	if code := hit(s, "127.0.0.1:34567", "s3cret"); code != http.StatusOK {
		t.Fatalf("other sources must not be affected, got %d", code)
	}
}

// TestAdminPasswordNotConfiguredLoopbackOnly guards "when no password is set, only the local machine may manage".
func TestAdminPasswordNotConfiguredLoopbackOnly(t *testing.T) {
	s, _ := newTestServer(t, nil)
	// newTestServer sets no admin password.
	req := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	req.RemoteAddr = "10.1.2.3:5555"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("a non-loopback source should be rejected (403), got %d", rec.Code)
	}
}
