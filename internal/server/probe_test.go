package server

import (
	"io"
	"net/http"
	"testing"
	"time"

	"autodeepai/internal/core/poolsvc"
	"autodeepai/internal/upstream/deepai"
)

// The cooldown after a probe failure must actually hold off the background guardian: otherwise every 5 minutes the same batch of failed accounts is all re-probed (failures tend to come in clusters), turning into a continuous /theos storm.
func TestQuotaNeedsRefreshRespectsProbeCooldown(t *testing.T) {
	now := time.Now()

	cooling := &deepai.Account{ID: "a1", Enabled: true, ProbeAfter: now.Add(time.Hour).Unix()}
	if poolsvc.NeedsRefresh(cooling, now, 6*time.Hour) {
		t.Fatal("must not probe again while cooling down")
	}
	if !poolsvc.NeedsRefresh(cooling, now.Add(2*time.Hour), 6*time.Hour) {
		t.Fatal("after the cooldown expires with no allowance ever probed, it should re-probe")
	}

	fresh := &deepai.Account{
		ID: "a2", Enabled: true,
		Theos: &deepai.Allowance{Enabled: true, CheckedAt: now.Unix()},
	}
	if poolsvc.NeedsRefresh(fresh, now, 6*time.Hour) {
		t.Fatal("must not re-probe while the allowance snapshot is fresh")
	}
}

// check_in_refused must place a 6h probe lock and must not mark the account as error
// (inference stays fully usable; the day simply lands on the stand-in branch).
func TestProbeCheckInRefusedLocksProbe(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"type":"check_in_refused","code":"check_in_refused"},`+
			`"check_in":{"nonce":"0123456789abcdef0123456789abcdef","seconds":600}}`)
	})
	s, _ := newTestServer(t, u)

	s.Pool.ProbeAccounts(s.Store.Accounts())

	a := s.Store.Account("acc-1")
	if a == nil {
		t.Fatal("account must not disappear")
	}
	if a.Status == "error" {
		t.Fatalf("check-in throttling is not a broken account and must not be marked error: %q", a.LastErr)
	}
	if a.ProbeAfter <= time.Now().Unix() {
		t.Fatal("the probe lock should be placed")
	}
	if left := time.Until(time.Unix(a.ProbeAfter, 0)); left < 5*time.Hour {
		t.Fatalf("the probe lock should be about 6h, got %v remaining", left)
	}
}

// A failed on-demand re-probe on the inference hot path must leave a backoff: in production (docs/changes.md §61) one account was re-probed 323 times in an hour because this path only logged and never wrote ProbeAfter.
func TestProbeAsyncFailureRecordsBackoff(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"models temporarily unavailable"}}`)
	})
	s, _ := newTestServer(t, u)

	stale := time.Now().Add(-time.Hour).Unix()
	s.Store.UpsertAccount(&deepai.Account{
		ID: "stale-1", Name: "stale", APIKey: "sk-stale", Enabled: true, Status: "ok",
		Theos: &deepai.Allowance{Enabled: true, CheckedAt: stale},
	})
	a := s.Store.Account("stale-1")
	if a == nil {
		t.Fatal("account does not exist")
	}
	if !poolsvc.NeedsRefresh(a, time.Now(), quotaStaleAfter) {
		t.Fatal("precondition: the allowance snapshot is stale and should need a re-probe")
	}

	if !s.Pool.ProbeAsync(a) {
		t.Fatal("a probe should have been started")
	}
	s.Pool.Wait()

	got := s.Store.Account("stale-1")
	if got.ProbeFailures != 1 {
		t.Fatalf("a failed probe should record one backoff, got ProbeFailures = %d", got.ProbeFailures)
	}
	if got.ProbeAfter <= time.Now().Unix() {
		t.Fatalf("the probe cooldown should be set, got ProbeAfter = %d", got.ProbeAfter)
	}
	if poolsvc.NeedsRefresh(got, time.Now(), quotaStaleAfter) {
		t.Fatal("must not be judged as needing a re-probe during the cooldown (otherwise every request re-probes once)")
	}
	// Hot-path failures must not pollute scheduling: status and failure counters stay untouched.
	if got.Status != "ok" || got.Failures != 0 {
		t.Fatalf("scheduling state must not change: status=%q failures=%d", got.Status, got.Failures)
	}
	if got.Theos == nil || got.Theos.CheckedAt != stale {
		t.Fatal("a failure must not rewrite the allowance snapshot")
	}
}
