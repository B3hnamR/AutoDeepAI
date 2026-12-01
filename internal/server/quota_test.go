package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"autodeepai/internal/core/poolsvc"
	"autodeepai/internal/upstream/deepai"
)

// quotaAccount builds an account with a quota snapshot.
func quotaAccount(id string, checkedAt int64, refreshAt string) *deepai.Account {
	a := &deepai.Account{ID: id, Name: id, APIKey: "sk-" + id, Enabled: true}
	if checkedAt > 0 {
		a.Theos = &deepai.Allowance{
			Enabled: true, Balance: "0.00000", RefreshAt: refreshAt, CheckedAt: checkedAt,
		}
	}
	return a
}

func TestQuotaNeedsRefresh(t *testing.T) {
	now := time.Now()
	future := now.Add(2 * time.Hour).UTC().Format(time.RFC3339)
	past := now.Add(-time.Hour).UTC().Format(time.RFC3339)

	cases := []struct {
		name       string
		acct       *deepai.Account
		staleAfter time.Duration
		want       bool
	}{
		{"nil", nil, 0, false},
		{"disabled", &deepai.Account{Enabled: false}, 0, false},
		{"never probed", quotaAccount("a", 0, ""), 0, true},
		{"refresh passed", quotaAccount("b", now.Unix(), past), 0, true},
		{"refresh future strict", quotaAccount("c", now.Unix(), future), 0, false},
		{"refresh future but stale", quotaAccount("d", now.Add(-16*time.Minute).Unix(), future), 15 * time.Minute, true},
		{"fresh", quotaAccount("e", now.Add(-time.Minute).Unix(), future), 15 * time.Minute, false},
	}
	for _, tc := range cases {
		if got := poolsvc.NeedsRefresh(tc.acct, now, tc.staleAfter); got != tc.want {
			t.Errorf("%s: quotaNeedsRefresh = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Batching: a single request probes only limit accounts and reports total / probed / remaining.
func TestCheckinBatchesAndReportsRemaining(t *testing.T) {
	var hits atomic.Int64
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"1.00"}`)
	})
	s, _ := newTestServer(t, u) // acc-1
	for i := 0; i < 4; i++ {
		s.Store.UpsertAccount(&deepai.Account{
			ID: "batch-" + string(rune('a'+i)), APIKey: "sk-b" + string(rune('a'+i)), Enabled: true,
		})
	}

	rec := postAdmin(t, s, "/admin/api/checkin", `{"limit":3}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	if out["total"] != float64(5) || out["probed"] != float64(3) || out["remaining"] != float64(2) {
		t.Fatalf("bad batch counters: %#v", out)
	}
	if results, _ := out["results"].([]any); len(results) != 3 {
		t.Fatalf("results count = %d, want 3", len(results))
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("the first batch probed the upstream %d times, want 3", got)
	}

	// The second batch should cover the unprobed accounts and drive remaining to zero.
	rec2 := postAdmin(t, s, "/admin/api/checkin", `{"limit":3}`)
	out2 := decodeJSON[map[string]any](t, rec2.Body.Bytes())
	if out2["remaining"] != float64(0) {
		t.Fatalf("second batch remaining = %v, want 0", out2["remaining"])
	}
	for i := 0; i < 4; i++ {
		id := "batch-" + string(rune('a'+i))
		if a := s.Store.Account(id); a == nil || a.Theos == nil || a.Theos.CheckedAt == 0 {
			t.Fatalf("account %s was not probed: %#v", id, a)
		}
	}
}

// group / stale_only filters: unrelated accounts must not be probed.
func TestCheckinFiltersByGroupAndStaleness(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Header.Get("Api-Key")]++
		mu.Unlock()
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"1.00"}`)
	})
	s, _ := newTestServer(t, u)
	stale := time.Now().Add(-time.Hour).Unix()
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)

	// g2's accounts are stale; g1 has one stale and one freshly probed.
	s.Store.UpsertAccount(quotaAccount("g1-stale", stale, future))
	s.Store.UpdateAccount("g1-stale", func(a *deepai.Account) { a.Group = "g1" })
	s.Store.UpsertAccount(quotaAccount("g1-fresh", time.Now().Unix(), future))
	s.Store.UpdateAccount("g1-fresh", func(a *deepai.Account) { a.Group = "g1" })
	s.Store.UpsertAccount(quotaAccount("g2-stale", stale, future))
	s.Store.UpdateAccount("g2-stale", func(a *deepai.Account) { a.Group = "g2" })

	rec := postAdmin(t, s, "/admin/api/checkin", `{"group":"g2"}`)
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	if out["total"] != float64(1) || out["probed"] != float64(1) {
		t.Fatalf("bad group filtering: %#v", out)
	}
	mu.Lock()
	if seen["sk-g2-stale"] != 1 {
		mu.Unlock()
		t.Fatalf("the g2 account was not probed: %#v", seen)
	}
	mu.Unlock()

	// stale_only should skip the freshly probed g1-fresh (but acc-1 has never been probed and
	// gets counted in).
	seen = map[string]int{}
	rec2 := postAdmin(t, s, "/admin/api/checkin", `{"stale_only":true}`)
	out2 := decodeJSON[map[string]any](t, rec2.Body.Bytes())
	mu.Lock()
	freshHits := seen["sk-g1-fresh"]
	mu.Unlock()
	if freshHits != 0 {
		t.Fatalf("stale_only still probed the freshly probed account: %#v", seen)
	}
	if out2["probed"] == float64(0) {
		t.Fatalf("stale_only should probe at least the never-probed account: %#v", out2)
	}
}

// Only one probe per account at a time (manual + background + on-demand all collide).
func TestProbeBatchDedupesInFlight(t *testing.T) {
	var hits atomic.Int64
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"1.00"}`)
	})
	s, _ := newTestServer(t, u)
	a := s.Store.Account("acc-1")

	if !s.Pool.ClaimProbe(a.ID) {
		t.Fatal("the first claim of a probe slot should succeed")
	}
	out := s.Pool.ProbeBatch(t.Context(), []*deepai.Account{a}, time.Second, true)
	s.Pool.ReleaseProbe(a.ID)

	if len(out) != 1 || !out[0].Skipped {
		t.Fatalf("it should be marked Skipped while in flight: %#v", out)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("in-flight dedupe failed, the upstream was probed %d times", got)
	}
}

// The background guard only picks stale accounts; fresh accounts must not be probed again.
func TestReprobeStaleOnlyProbesDueAccounts(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Header.Get("Api-Key")]++
		mu.Unlock()
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"1.00"}`)
	})
	s, _ := newTestServer(t, u) // acc-1: never probed -> should be probed
	future := time.Now().Add(12 * time.Hour).UTC().Format(time.RFC3339)
	s.Store.UpsertAccount(quotaAccount("fresh", time.Now().Unix(), future))
	s.Store.UpdateAccount("fresh", func(a *deepai.Account) { a.Group = "g" })

	if n := s.Pool.ReprobeStale(context.Background(), 0); n != 1 {
		t.Fatalf("background reprobe count = %d, want 1 (only the never-probed acc-1)", n)
	}
	mu.Lock()
	freshHits := seen["sk-fresh"]
	accHits := seen["upstream-key"]
	mu.Unlock()
	if freshHits != 0 {
		t.Fatalf("the fresh account was probed in the background %d times", freshHits)
	}
	if accHits != 1 {
		t.Fatalf("the stale account should be probed once, got %d", accHits)
	}
}

// When inference hits an account whose quota snapshot is stale, one async reprobe should be
// triggered (without blocking this request).
func TestInferenceRefreshesStaleQuota(t *testing.T) {
	var mu sync.Mutex
	theosHits := 0
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "theos") {
			mu.Lock()
			theosHits++
			mu.Unlock()
			_, _ = io.WriteString(w, `{"enabled":true,"balance":"9.00"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"glm-5.3-flash",`+
			`"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],`+
			`"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	})
	s, key := newTestServer(t, u)
	past := time.Now().Add(-time.Hour)
	s.Store.UpdateAccount("acc-1", func(a *deepai.Account) {
		a.Theos = &deepai.Allowance{
			Enabled: true, Balance: "0.00", CheckedAt: past.Unix(),
			RefreshAt: past.Add(48 * time.Hour).UTC().Format(time.RFC3339),
		}
	})

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	// Wait for the async probe to finish (this also avoids goroutines writing into the temp
	// directory after the test ends).
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		busy := s.Pool.Probing() > 0
		mu.Lock()
		hits := theosHits
		mu.Unlock()
		if !busy && hits > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	hits := theosHits
	mu.Unlock()
	if hits == 0 {
		t.Fatal("hitting a stale-quota account during inference did not trigger an async reprobe")
	}
	if a := s.Store.Account("acc-1"); a == nil || a.Theos == nil || a.Theos.Balance != "9.00" {
		t.Fatalf("the reprobe result was not written back: %#v", a.Theos)
	}
}

// A failed automatic reprobe must not mark an account that is serving inference as error or
// accumulate Failures.
func TestProbeAsyncFailureDoesNotMarkAccount(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	s, _ := newTestServer(t, u)
	a := s.Store.Account("acc-1")

	if !s.Pool.ProbeAsync(a) {
		t.Fatal("the first async probe should have been started")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		busy := s.Pool.Probing() > 0
		if !busy {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	got := s.Store.Account("acc-1")
	if got.Status != "ok" || got.Failures != 0 {
		t.Fatalf("the failed automatic reprobe polluted the account state: status=%q failures=%d", got.Status, got.Failures)
	}
}

// TestCheckinSkipsInFlightProbes guards the counting semantics when "a probe is already running".
//
// Previously probed was simply len(batch), counting skipped accounts as probed this round; and
// the skipped entry was also put into settled, so remaining considered it "converged" too.
// Result: the console reported "quota refresh complete: N accounts" with some of them never
// actually tested; and once remaining hit zero it never retried.
func TestCheckinSkipsInFlightProbes(t *testing.T) {
	var hits atomic.Int64
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"1.00"}`)
	})
	s, _ := newTestServer(t, u)

	// Hold acc-1's probe slot, simulating "another path is probing it".
	if !s.Pool.ClaimProbe("acc-1") {
		t.Fatal("failed to claim the probe slot")
	}
	defer s.Pool.ReleaseProbe("acc-1")

	rec := postAdmin(t, s, "/admin/api/checkin", `{"id":"acc-1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	if out["probed"] != float64(0) {
		t.Fatalf("a skipped probe was counted as probed: %#v", out)
	}
	if out["skipped"] != float64(1) {
		t.Fatalf("skipped = %v, want 1: %#v", out["skipped"], out)
	}
	// Skipped != probed: it is still in an unknown state and must stay in remaining for the next batch.
	if out["remaining"] != float64(1) {
		t.Fatalf("remaining = %v, want 1 (skipped must not converge)", out["remaining"])
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("a skipped probe must not hit the upstream, got %d calls", got)
	}
	results, _ := out["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results count = %d, want 1", len(results))
	}
	if item, _ := results[0].(map[string]any); item["skipped"] != true {
		t.Fatalf("results[0] should be marked skipped: %#v", results[0])
	}
}
