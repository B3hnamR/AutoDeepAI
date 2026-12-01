package server

import (
	"autodeepai/internal/platform/httpx"
	"autodeepai/internal/security/guard"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"net/url"
	"strings"
)

// --- Data plane / admin plane authentication ---

// withAuth validates the Bearer key.
//
// When no key has been issued yet:
//   - requests from local loopback pass (first-use convenience, and helps console bootstrapping);
//   - requests from non-loopback sources always get 503 setup_required.
//     Otherwise, when listening on 0.0.0.0 (container / LAN), from first start until the first key is created
//     the gateway would be an unauthenticated open relay.
//
// Once a key is issued, all sources are enforced.
func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.Store.HasKeys() {
			if guard.IsLoopbackAddr(r.RemoteAddr) {
				next(w, r)
				return
			}
			httpx.WriteErr(w, http.StatusServiceUnavailable,
				"gateway has not issued any API keys; create one in the local console first (/admin)", "setup_required")
			return
		}
		key := extractKey(r)
		if key == "" {
			httpx.WriteErr(w, http.StatusUnauthorized, "missing API key", "invalid_request_error")
			return
		}
		if !s.Store.ValidKey(key) {
			httpx.WriteErr(w, http.StatusUnauthorized, "API key invalid or disabled", "invalid_request_error")
			return
		}
		// Per-key rate limiting: token bucket (RPS) + in-flight concurrency. Default 0 = unlimited.
		release, ok, retryAfter := s.rateLimitGate(r, key)
		if !ok {
			guard.WriteRateLimited(w, retryAfter)
			return
		}
		defer release()
		next(w, r)
	}
}

// withAdminAuth protects console endpoints.
//
// Auth policy:
//   - admin password set: must be provided via X-Admin-Password or Authorization: Bearer;
//   - admin password unset: only loopback requests allowed (avoiding exposure on the LAN).
//
// Additionally, write operations (non GET/HEAD/OPTIONS) get a same-origin check to block cross-site request forgery.
func (s *Server) withAdminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if pw := s.settings(r).AdminPassword; pw != "" {
			// Check backoff first: sources inside a backoff window get 429 immediately, with no hint about the password being right or wrong.
			if !s.checkAdminThrottle(w, r) {
				return
			}
			if !secureEqual(adminPasswordFrom(r), pw) {
				s.noteAdminAuthFailure(r)
				httpx.WriteErr(w, http.StatusUnauthorized, "admin password missing or incorrect", "invalid_request_error")
				return
			}
			s.noteAdminAuthSuccess(r)
		} else if !guard.IsLoopbackAddr(r.RemoteAddr) {
			httpx.WriteErr(w, http.StatusForbidden, "admin password not set; admin endpoints allow local access only", "invalid_request_error")
			return
		}

		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			if !s.adminSameOrigin(r) {
				httpx.WriteErr(w, http.StatusForbidden, "cross-site request refused", "invalid_request_error")
				return
			}
		}
		next(w, r)
	}
}

func adminPasswordFrom(r *http.Request) string {
	if v := r.Header.Get("X-Admin-Password"); v != "" {
		return v
	}
	if h := r.Header.Get("Authorization"); h != "" {
		if v, ok := strings.CutPrefix(h, "Bearer "); ok {
			return strings.TrimSpace(v)
		}
		return strings.TrimSpace(h)
	}
	return ""
}

func secureEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

func (s *Server) adminSameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	return guard.InAllowList(origin, s.settings(r).CORSOrigin)
}

func (s *Server) resolveKeyRef(ref string) string {
	for _, k := range s.Store.Keys() {
		if k.Key == ref || mask(k.Key) == ref {
			return k.Key
		}
	}
	return ref
}

// keyExists reports whether a full key still exists in the pool.
//
// resolveKeyRef returns its input unchanged when not found, so "a non-empty resolution result" does not mean existence;
// confirm with this function before delete / toggle, otherwise deleting an already-revoked key would also report success.
func (s *Server) keyExists(key string) bool {
	if key == "" {
		return false
	}
	for _, k := range s.Store.Keys() {
		if k.Key == key {
			return true
		}
	}
	return false
}

func extractKey(r *http.Request) string {
	if h := r.Header.Get("Authorization"); h != "" {
		if v, ok := strings.CutPrefix(h, "Bearer "); ok {
			return strings.TrimSpace(v)
		}
		return strings.TrimSpace(h)
	}
	if v := r.Header.Get("x-api-key"); v != "" {
		return strings.TrimSpace(v)
	}
	return ""
}

// handleAdminAuth validates the admin password itself (used by the login page).
//
// Registered via withAdminAuth, so "password missing or incorrect" is already rejected there with 401;
// reaching this handler means the password is correct. It deliberately returns neither the password nor settings; just ok.
func (s *Server) handleAdminAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "POST only", "invalid_request_error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}
