package server

import (
	"net/http"
	"time"

	"autodeepai/internal/security/guard"
)

// --- Data-plane rate limiting wiring ---
//
// The state machines (token bucket / in-flight counts / idle reclamation) live in internal/guard; this file only translates settings into one decision. It sits inside withAuth (after key validation) rather than a global middleware:
// rate limiting is per-key, so keyless requests (local bootstrap before any key is issued) must not count against anyone's quota.
func (s *Server) rateLimitGate(r *http.Request, key string) (release func(), ok bool, retryAfter time.Duration) {
	st := s.settings(r)
	return s.limiter.Gate(guard.KeyID(key), guard.RateConfig{
		RPS:         st.RateLimitRPS,
		Burst:       st.RateLimitBurst,
		Concurrency: st.KeyConcurrency,
	})
}
