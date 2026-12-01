package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"autodeepai/internal/core/store"
)

// chatUpstreamOK returns a minimal always-successful chat response.
func chatUpstreamOK(t *testing.T) *upstream {
	t.Helper()
	return newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"gen-1","choices":[{"index":0,"finish_reason":"stop",
			"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	})
}

const chatBody = `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`

// TestRateLimitDisabledByDefault guards "upgrades must not change existing behavior":
// with rate limiting unconfigured, consecutive requests must all succeed.
func TestRateLimitDisabledByDefault(t *testing.T) {
	s, key := newTestServer(t, chatUpstreamOK(t))
	for i := 0; i < 10; i++ {
		rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, chatBody)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d = %d: %s", i, rec.Code, rec.Body.String())
		}
	}
}

// TestRateLimitPerKey verifies the token bucket applies per key and 429 carries Retry-After.
func TestRateLimitPerKey(t *testing.T) {
	s, key := newTestServer(t, chatUpstreamOK(t))
	s.Store.UpdateSettings(func(st *store.Settings) {
		st.RateLimitRPS = 1
		st.RateLimitBurst = 1
	})

	first := do(t, s, http.MethodPost, "/v1/chat/completions", key, chatBody)
	if first.Code != http.StatusOK {
		t.Fatalf("first request should pass, got %d: %s", first.Code, first.Body.String())
	}
	second := do(t, s, http.MethodPost, "/v1/chat/completions", key, chatBody)
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second request should be rate-limited, got %d: %s", second.Code, second.Body.String())
	}
	if ra := second.Header().Get("Retry-After"); ra == "" || ra == "0" {
		t.Fatalf("429 must carry a positive Retry-After, got %q", ra)
	}
	if body := second.Body.String(); !strings.Contains(body, "rate_limit_error") {
		t.Fatalf("429 body should be rate_limit_error: %s", body)
	}

	// Another key is unaffected: rate limiting is per-key, not global.
	other := s.Store.AddKey("other", "").Key
	if rec := do(t, s, http.MethodPost, "/v1/chat/completions", other, chatBody); rec.Code != http.StatusOK {
		t.Fatalf("another key should be unaffected, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestKeyConcurrencyLimit verifies the per-key concurrency gate and slot release.
func TestKeyConcurrencyLimit(t *testing.T) {
	s, _ := newTestServer(t, nil)
	s.Store.UpdateSettings(func(st *store.Settings) { st.KeyConcurrency = 1 })

	release, ok, _ := s.rateLimitGate(httptest.NewRequest(http.MethodPost, "/", nil), "fingerprint-a")
	if !ok {
		t.Fatal("the first request should acquire a concurrency slot")
	}
	if _, ok, _ := s.rateLimitGate(httptest.NewRequest(http.MethodPost, "/", nil), "fingerprint-a"); ok {
		t.Fatal("a second concurrent request with the same key should be refused")
	}
	// Different keys do not affect each other.
	releaseB, okB, _ := s.rateLimitGate(httptest.NewRequest(http.MethodPost, "/", nil), "fingerprint-b")
	if !okB {
		t.Fatal("different keys must not share concurrency slots")
	}
	release()
	releaseB()
	if _, ok, _ := s.rateLimitGate(httptest.NewRequest(http.MethodPost, "/", nil), "fingerprint-a"); !ok {
		t.Fatal("after release, the slot should be acquirable again")
	}
}

// TestRateLimitSettingsRoundTrip verifies the console can save and read back rate limit settings (including explicit 0).
func TestRateLimitSettingsRoundTrip(t *testing.T) {
	s, _ := newTestServer(t, nil)

	rec := do(t, s, http.MethodPost, "/admin/api/settings", "", `{"rate_limit_rps":2.5,"rate_limit_burst":5,"key_concurrency":3}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("failed to save settings: %d %s", rec.Code, rec.Body.String())
	}
	st := s.Store.Settings()
	if st.RateLimitRPS != 2.5 || st.RateLimitBurst != 5 || st.KeyConcurrency != 3 {
		t.Fatalf("settings not applied: %+v", st)
	}

	// Explicit 0 means disabling rate limiting; it must not be swallowed by the old "<= 0 is ignored" logic.
	do(t, s, http.MethodPost, "/admin/api/settings", "", `{"rate_limit_rps":0,"key_concurrency":0}`)
	st = s.Store.Settings()
	if st.RateLimitRPS != 0 || st.KeyConcurrency != 0 {
		t.Fatalf("explicit 0 should disable rate limiting: %+v", st)
	}
}
