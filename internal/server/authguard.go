package server

import (
	"log"
	"net/http"
	"strconv"
	"time"

	"autodeepai/internal/platform/httpx"
	"autodeepai/internal/security/guard"
)

// --- Admin console password backoff wiring ---
//
// The failure table and backoff algorithm live in internal/guard.AdminGuard; this
// file owns the HTTP semantics (429 + Retry-After) and logging. adminGuardBase is
// kept on Server so tests can inject a shorter first-backoff duration instead of
// actually waiting 1 second.

// adminGuardPolicy returns the effective backoff policy.
func (s *Server) adminGuardPolicy() guard.BackoffPolicy {
	p := guard.DefaultBackoffPolicy()
	if s.adminGuardBase > 0 {
		p.Base = s.adminGuardBase
	}
	return p
}

// checkAdminThrottle is called before comparing the password: while in backoff it answers 429 directly.
func (s *Server) checkAdminThrottle(w http.ResponseWriter, r *http.Request) bool {
	delay, blocked := s.adminGuard.Blocked(guard.ClientIP(r.RemoteAddr), time.Now())
	if !blocked {
		return true
	}
	secs := int(delay.Round(time.Second) / time.Second)
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	httpx.WriteErr(w, http.StatusTooManyRequests,
		"too many admin password attempts, retry in "+strconv.Itoa(secs)+" seconds", "invalid_request_error")
	return false
}

// noteAdminAuthFailure records a failure and logs when backoff starts.
func (s *Server) noteAdminAuthFailure(r *http.Request) {
	ip := guard.ClientIP(r.RemoteAddr)
	backoff := s.adminGuard.Failure(ip, time.Now(), s.adminGuardPolicy())
	if backoff > 0 {
		log.Printf("[admin-auth] repeated admin password failures from %s, backing off %s (%s %s)",
			ip, backoff, r.Method, r.URL.Path)
	}
}

// noteAdminAuthSuccess resets the failure count on a correct password.
func (s *Server) noteAdminAuthSuccess(r *http.Request) {
	s.adminGuard.Success(guard.ClientIP(r.RemoteAddr))
}
