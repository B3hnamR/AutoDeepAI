package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"autodeepai/internal/core/store"
	"autodeepai/internal/upstream/deepai"
)

// newEmptyServer builds a gateway with no keys and no accounts (for auth boundary tests).
func newEmptyServer(t *testing.T) *Server {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/state.json")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	return New(st)
}

// call sends a request from the given source address.
func call(t *testing.T, s *Server, remoteAddr string, headers map[string]string, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = remoteAddr
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// With no keys issued, loopback still works (bootstrap / local debugging).
func TestAuthWithoutKeysAllowsLoopback(t *testing.T) {
	s := newEmptyServer(t)

	for _, addr := range []string{"127.0.0.1:1", "[::1]:2", "127.0.0.1:65535"} {
		if rec := call(t, s, addr, nil, "/v1/models"); rec.Code == http.StatusServiceUnavailable {
			t.Fatalf("loopback source %s should not be blocked by setup_required", addr)
		}
	}
}

// With no keys issued, non-loopback sources must be rejected - otherwise a 0.0.0.0 listener is an open relay.
func TestAuthWithoutKeysRejectsNonLoopback(t *testing.T) {
	s := newEmptyServer(t)

	for _, addr := range []string{"192.168.1.10:5555", "10.0.0.1:1", "8.8.8.8:443", ""} {
		rec := call(t, s, addr, nil, "/v1/models")
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("source %q status = %d, want 503", addr, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "setup_required") {
			t.Fatalf("error type should be setup_required, got %s", rec.Body.String())
		}
	}
}

// Once a key is issued, non-loopback sources need the correct key.
func TestAuthWithKeys(t *testing.T) {
	s := newEmptyServer(t)
	key := s.Store.AddKey("k", "").Key

	if rec := call(t, s, "192.168.1.10:1", nil, "/v1/models"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing key -> %d, want 401", rec.Code)
	}
	if rec := call(t, s, "192.168.1.10:1", map[string]string{"Authorization": "Bearer sk-wrong"}, "/v1/models"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong key -> %d, want 401", rec.Code)
	}
	if rec := call(t, s, "192.168.1.10:1", map[string]string{"Authorization": "Bearer " + key}, "/v1/models"); rec.Code != http.StatusOK {
		t.Fatalf("correct key -> %d, want 200: %s", rec.Code, rec.Body.String())
	}
	// x-api-key is accepted too (Anthropic client convention).
	if rec := call(t, s, "192.168.1.10:1", map[string]string{"x-api-key": key}, "/v1/models"); rec.Code != http.StatusOK {
		t.Fatalf("x-api-key -> %d, want 200", rec.Code)
	}
}

func TestAuthRejectsDisabledKey(t *testing.T) {
	s := newEmptyServer(t)
	key := s.Store.AddKey("k", "").Key
	s.Store.ToggleKey(key)

	if rec := call(t, s, "192.168.1.10:1", map[string]string{"Authorization": "Bearer " + key}, "/v1/models"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled key -> %d, want 401", rec.Code)
	}
}

// Without an admin password, admin endpoints only allow this machine.
func TestAdminAuthLoopbackOnlyWithoutPassword(t *testing.T) {
	s := newEmptyServer(t)

	if rec := call(t, s, "192.168.1.10:1", nil, "/admin/api/overview"); rec.Code != http.StatusForbidden {
		t.Fatalf("LAN access -> %d, want 403", rec.Code)
	}
	if rec := call(t, s, "127.0.0.1:1", nil, "/admin/api/overview"); rec.Code != http.StatusOK {
		t.Fatalf("local access -> %d, want 200: %s", rec.Code, rec.Body.String())
	}
}

// With an admin password set, every source must present the correct password.
func TestAdminAuthRequiresPassword(t *testing.T) {
	s := newEmptyServer(t)
	s.Store.UpdateSettings(func(st *store.Settings) { st.AdminPassword = "secret" })

	if rec := call(t, s, "127.0.0.1:1", nil, "/admin/api/overview"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing password -> %d, want 401", rec.Code)
	}
	if rec := call(t, s, "127.0.0.1:1", map[string]string{"X-Admin-Password": "bad"}, "/admin/api/overview"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password -> %d, want 401", rec.Code)
	}
	if rec := call(t, s, "192.168.1.10:1", map[string]string{"X-Admin-Password": "secret"}, "/admin/api/overview"); rec.Code != http.StatusOK {
		t.Fatalf("correct password -> %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if rec := call(t, s, "192.168.1.10:1", map[string]string{"Authorization": "Bearer secret"}, "/admin/api/overview"); rec.Code != http.StatusOK {
		t.Fatalf("Bearer password -> %d, want 200", rec.Code)
	}
}

// Write operations perform a same-origin check to block CSRF.
func TestAdminWriteRequiresSameOrigin(t *testing.T) {
	s := newEmptyServer(t)
	s.Store.UpdateSettings(func(st *store.Settings) { st.AdminPassword = "pw" })

	post := func(origin string) int {
		req := httptest.NewRequest(http.MethodPost, "/admin/api/settings", strings.NewReader("{}"))
		req.RemoteAddr = "127.0.0.1:1"
		req.Host = "127.0.0.1:10087"
		req.Header.Set("X-Admin-Password", "pw")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec.Code
	}

	if code := post(""); code == http.StatusForbidden {
		t.Fatal("requests without Origin (CLI / curl) should not be blocked by the CSRF check")
	}
	if code := post("http://evil.example"); code != http.StatusForbidden {
		t.Fatalf("cross-site origin -> %d, want 403", code)
	}
	if code := post("http://127.0.0.1:10087"); code == http.StatusForbidden {
		t.Fatalf("same-origin write request was wrongly blocked (%d)", code)
	}
}

// CORS echoes back only loopback origins by default, not arbitrary sites.
func TestCORSDefaultsToLoopback(t *testing.T) {
	s := newEmptyServer(t)

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("Origin", "http://localhost:5173")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:5173" {
		t.Fatalf("loopback origin should be allowed, got %q", got)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req2.RemoteAddr = "127.0.0.1:1"
	req2.Header.Set("Origin", "https://evil.example")
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	if got := rec2.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("external origin should not be allowed, got %q", got)
	}
}

// Health checks need no key (for probes / load balancers).
func TestHealthRequiresNoKey(t *testing.T) {
	s := newEmptyServer(t)
	for _, p := range []string{"/ping", "/health", "/healthz"} {
		if rec := call(t, s, "8.8.8.8:1", nil, p); rec.Code != http.StatusOK {
			t.Fatalf("%s -> %d, want 200", p, rec.Code)
		}
	}
}

// An empty pool yields a readable error instead of a 500.
func TestNoAccountsError(t *testing.T) {
	s := newEmptyServer(t)
	key := s.Store.AddKey("k", "").Key

	rec := call(t, s, "127.0.0.1:1", map[string]string{"Authorization": "Bearer " + key}, "/v1/models")
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models does not depend on accounts and should return 200, got %d", rec.Code)
	}

	// The inference endpoint should error with no accounts (the exact status is decided by
	// writeUpstreamErr, but it must not be 200).
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("Authorization", "Bearer "+key)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req)
	if rec2.Code == http.StatusOK {
		t.Fatalf("an empty pool should not return 200: %s", rec2.Body.String())
	}
	if !strings.Contains(rec2.Body.String(), "account") {
		t.Fatalf("the error message should mention missing accounts, got %s", rec2.Body.String())
	}
}

// Confirm the empty-pool error message does not leak upstream details.
func TestErrorMessageDoesNotLeakKey(t *testing.T) {
	s := newEmptyServer(t)
	s.Store.UpsertAccount(&deepai.Account{ID: "a", Name: "n", APIKey: "sk-super-secret", Enabled: true})
	key := s.Store.AddKey("k", "").Key

	req := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if strings.Contains(rec.Body.String(), "sk-super-secret") {
		t.Fatalf("admin endpoints should not return the upstream plaintext key: %s", rec.Body.String())
	}
}
