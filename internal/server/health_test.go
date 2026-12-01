package server

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"autodeepai/internal/upstream/deepai"
)

// The /health ready definition directly drives the capsule at the top of the console ("N/M accounts ready").
//
// Regression background: the old implementation used `enabled && status != "error"`, so
//   - one probabilistic EOF / 429 permanently marked an account unhealthy (the badge stuck at 1/16), while
//   - blocked (an account-level block that never self-heals) actually counted as healthy.
//
// These tests pin all three definitions: stale errors count as ready, blocked does not, fresh errors go to degraded.
// Precondition: acc-1 (ok) already exists. Added: stale error, fresh error, blocked, disabled.
func TestHealthReadySemantics(t *testing.T) {
	u := newWarmupUpstream(t)
	s, _ := newTestServer(t, u)

	stale := time.Now().Add(-deepai.ErrorStaleAfter - time.Minute).Unix()
	fresh := time.Now().Unix()

	// These tests pin all three definitions: stale errors count as ready, blocked does not, fresh errors go to degraded.
	s.Store.UpsertAccount(&deepai.Account{ID: "stale-err", Name: "stale", APIKey: "k-stale",
		Enabled: true, Status: deepai.StatusError, LastErrAt: stale})
	s.Store.UpsertAccount(&deepai.Account{ID: "fresh-err", Name: "fresh", APIKey: "k-fresh",
		Enabled: true, Status: deepai.StatusError, LastErrAt: fresh})
	s.Store.UpsertAccount(&deepai.Account{ID: "blocked", Name: "blocked", APIKey: "k-blocked",
		Enabled: true, Status: deepai.StatusBlocked})
	s.Store.UpsertAccount(&deepai.Account{ID: "off", Name: "off", APIKey: "k-off",
		Enabled: false, Status: "ok"})

	rec := do(t, s, http.MethodGet, "/health", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("parse /health: %v", err)
	}

	got := map[string]int{
		"accounts": int(body["accounts"].(float64)),
		"ready":    int(body["ready"].(float64)),
		"degraded": int(body["degraded"].(float64)),
		"blocked":  int(body["blocked"].(float64)),
	}
	want := map[string]int{"accounts": 5, "ready": 2, "degraded": 1, "blocked": 1}
	for k, w := range want {
		if got[k] != w {
			t.Fatalf("%s = %d, want %d (full: %#v)", k, got[k], w, got)
		}
	}
}
