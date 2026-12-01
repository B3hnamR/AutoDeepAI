package server

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// /v1/theos is cached for 10 minutes: it doubles as the check-in channel, and high-frequency polling
// would blow through the upstream's per-day "restart check-in" allowance (403 check_in_refused).
func TestTheosEndpointCachesForTenMinutes(t *testing.T) {
	hits := 0
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"200","granted":"200"}`)
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodGet, "/v1/theos", key, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("first query failed: %d %s", rec.Code, rec.Body.String())
	}
	if hits != 1 {
		t.Fatalf("first query should hit upstream once, got %d", hits)
	}
	if strings.Contains(rec.Body.String(), `"cached":true`) {
		t.Fatalf("first query must not be served from cache: %s", rec.Body.String())
	}

	rec = do(t, s, http.MethodGet, "/v1/theos", key, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("cached query failed: %d", rec.Code)
	}
	if hits != 1 {
		t.Fatalf("within 10 minutes the cache should hit, but upstream was hit %d extra times", hits-1)
	}
	if !strings.Contains(rec.Body.String(), `"cached":true`) {
		t.Fatalf("should be marked cached: %s", rec.Body.String())
	}

	// force=1 bypasses the cache.
	rec = do(t, s, http.MethodGet, "/v1/theos?force=1", key, "")
	if rec.Code != http.StatusOK || hits != 2 {
		t.Fatalf("force=1 should hit upstream, hits=%d code=%d", hits, rec.Code)
	}
}
