package server

import (
	"net/http"

	"autodeepai/internal/security/guard"
)

// --- CORS and origin validation (wiring) ---
//
// Decision logic lives in internal/guard (pure functions, unit-testable). This file only wires the middleware.

// withCORS handles cross-origin requests.
//
// By default only local origins are allowed (localhost / 127.0.0.1 / [::1], any port); for LAN access, list comma-separated origins explicitly in settings. No wildcards.
func (s *Server) withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		guard.WriteHeaders(w, guard.Origin(r.Header.Get("Origin"), s.settings(r).CORSOrigin))
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
