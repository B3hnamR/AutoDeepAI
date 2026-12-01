package poolsvc

import (
	"context"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"autodeepai/internal/upstream/deepai"
)

// --- Quota probing ---
//
// Three invariants of the probe chain:
//   1. dedup: one probe per account at a time (three paths collide);
//   2. limiting: global in-flight probes never exceed probeWorkers (or probes become control signals);
//   3. failure semantics: auto re-probe failure only backs off, not marking a serving account error.

// TestNeedsRefresh table-drives every freshness tier.
func TestNeedsRefresh(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name       string
		acct       *deepai.Account
		staleAfter time.Duration
		want       bool
	}{
		{"nil account", nil, time.Hour, false},
		{"disabled account", &deepai.Account{Enabled: false}, time.Hour, false},
		{"never probed", &deepai.Account{Enabled: true}, time.Hour, true},
		{
			"just probed (strict no re-probe)",
			&deepai.Account{Enabled: true, Theos: &deepai.Allowance{CheckedAt: now.Unix()}},
			0, false,
		},
		{
			"past staleAfter",
			&deepai.Account{Enabled: true, Theos: &deepai.Allowance{CheckedAt: now.Add(-2 * time.Hour).Unix()}},
			time.Hour, true,
		},
		{
			"within staleAfter",
			&deepai.Account{Enabled: true, Theos: &deepai.Allowance{CheckedAt: now.Add(-30 * time.Minute).Unix()}},
			time.Hour, false,
		},
		{
			"refresh_at passed (just refreshed)",
			&deepai.Account{Enabled: true, Theos: &deepai.Allowance{
				CheckedAt: now.Unix(),
				RefreshAt: now.Add(-time.Minute).Format(time.RFC3339),
			}},
			time.Hour, true,
		},
		{
			"refresh_at not due",
			&deepai.Account{Enabled: true, Theos: &deepai.Allowance{
				CheckedAt: now.Unix(),
				RefreshAt: now.Add(time.Hour).Format(time.RFC3339),
			}},
			time.Hour, false,
		},
		{
			"probe cooling",
			&deepai.Account{Enabled: true, ProbeAfter: now.Add(time.Minute).Unix()},
			time.Hour, false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := NeedsRefresh(c.acct, now, c.staleAfter); got != c.want {
				t.Fatalf("NeedsRefresh = %v, want %v", got, c.want)
			}
		})
	}
}

// TestSortByDue verifies priority: refresh_at passed -> never probed -> merely old.
func TestSortByDue(t *testing.T) {
	now := time.Now()
	stale := &deepai.Account{ID: "stale", Enabled: true, Theos: &deepai.Allowance{CheckedAt: now.Add(-2 * time.Hour).Unix()}}
	never := &deepai.Account{ID: "never", Enabled: true}
	due := &deepai.Account{ID: "due", Enabled: true, Theos: &deepai.Allowance{
		CheckedAt: now.Unix(),
		RefreshAt: now.Add(-time.Minute).Format(time.RFC3339),
	}}

	// Ties by checked_at ascending: both "never probed" have 0, preserving stable order.
	got := []*deepai.Account{stale, never, due}
	SortByDue(got, now)
	want := []string{"due", "never", "stale"}
	for i, id := range want {
		if got[i].ID != id {
			t.Fatalf("position %d = %s, want %s (order %v)", i, got[i].ID, id, idsOf(got))
		}
	}
}

func idsOf(accts []*deepai.Account) []string {
	out := make([]string, len(accts))
	for i, a := range accts {
		out[i] = a.ID
	}
	return out
}

// TestClaimProbeDedup verifies concurrent probes on one account are deduped.
func TestClaimProbeDedup(t *testing.T) {
	p := New(Config{})

	if !p.ClaimProbe("acc-0") {
		t.Fatal("first ClaimProbe should succeed")
	}
	if p.ClaimProbe("acc-0") {
		t.Fatal("second ClaimProbe on the same account should fail (dedup)")
	}
	if n := p.Probing(); n != 1 {
		t.Fatalf("Probing = %d, want 1", n)
	}
	if !p.ClaimProbe("acc-1") {
		t.Fatal("different accounts should probe concurrently")
	}

	p.ReleaseProbe("acc-0")
	if !p.ClaimProbe("acc-0") {
		t.Fatal("ClaimProbe should work again after ReleaseProbe")
	}
	if p.ClaimProbe("") {
		t.Fatal("an empty ID should not take a probe slot")
	}
}

// TestProbeBatchBoundedConcurrency verifies the batch concurrency cap.
func TestProbeBatchBoundedConcurrency(t *testing.T) {
	meter := &concurrencyMeter{}
	g := newGate(probeWorkers * 2)
	upstreamStub(t, meter.track(func(w http.ResponseWriter, r *http.Request) {
		g.wait(t)
		theosOK(w, r)
	}))
	p := newService(t, newTestStore(t), func(*deepai.Account) *deepai.Client { return newStubClient(t) })
	seedAccounts(t, p.store, probeWorkers*2)

	accts := p.store.Accounts()
	go func() {
		// Wait until saturated then release at once, avoiding hangs.
		for i := 0; i < probeWorkers; i++ {
			<-g.entered
		}
		g.open()
	}()
	out := p.ProbeBatch(context.Background(), accts, 5*time.Second, false)

	if len(out) != len(accts) {
		t.Fatalf("result count = %d, want %d (aligned by index)", len(out), len(accts))
	}
	for i, o := range out {
		if o.Account == nil || o.Account.ID != accts[i].ID {
			t.Fatalf("item %d account = %+v, want %s", i, o.Account, accts[i].ID)
		}
		if o.Skipped || o.Err != nil {
			t.Fatalf("item %d should not skip/fail: skipped=%v err=%v", i, o.Skipped, o.Err)
		}
	}
	if peak := meter.peak.Load(); peak > int64(probeWorkers) {
		t.Fatalf("probe concurrency peak = %d over cap %d", peak, probeWorkers)
	}
}

// TestProbeBatchSkipsInFlightAccount verifies an in-flight account is marked skipped.
func TestProbeBatchSkipsInFlightAccount(t *testing.T) {
	upstreamStub(t, theosOK)
	p := newService(t, newTestStore(t), func(*deepai.Account) *deepai.Client { return newStubClient(t) })
	seedAccounts(t, p.store, 2)
	accts := p.store.Accounts()

	if !p.ClaimProbe(accts[0].ID) {
		t.Fatal("pre-claim failed")
	}
	defer p.ReleaseProbe(accts[0].ID)

	out := p.ProbeBatch(context.Background(), accts, 5*time.Second, false)
	if !out[0].Skipped {
		t.Fatal("an account already probing should be skipped")
	}
	if out[1].Skipped {
		t.Fatal("an account not probing should not be skipped")
	}
}

// TestProbeBatchAutoFailureOnlyBacksOff verifies "auto failure only backs off".
//
// A real pitfall (docs/changes.md §61: 323/hour /theos storm for one account):
// without state or backoff, NeedsRefresh stays true and each request re-probes.
func TestProbeBatchAutoFailureOnlyBacksOff(t *testing.T) {
	upstreamStub(t, theosFail)
	p := newService(t, newTestStore(t), func(*deepai.Account) *deepai.Client { return newStubClient(t) })
	seedAccounts(t, p.store, 1)
	accts := p.store.Accounts()

	out := p.ProbeBatch(context.Background(), accts, 5*time.Second, false)
	if out[0].Err == nil {
		t.Fatal("fake upstream returns 500, should record an error")
	}

	got := p.store.Account(accts[0].ID)
	if got.Status == deepai.StatusError {
		t.Fatal("auto re-probe transient failure should not flag error")
	}
	if got.ProbeFailures == 0 {
		t.Fatal("auto failure must bump ProbeFailures")
	}
	if got.ProbeAfter <= time.Now().Unix() {
		t.Fatal("auto failure must leave cooldown (or the hot path re-probes)")
	}
}

// TestProbeBatchStrictFailureMarksStatus verifies manual probe (strict) records state.
func TestProbeBatchStrictFailureMarksStatus(t *testing.T) {
	upstreamStub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest) // non-transient error
		_, _ = w.Write([]byte(`{"error":{"message":"bad request"}}`))
	})
	p := newService(t, newTestStore(t), func(*deepai.Account) *deepai.Client { return newStubClient(t) })
	seedAccounts(t, p.store, 1)

	p.ProbeBatch(context.Background(), p.store.Accounts(), 5*time.Second, true)
	got := p.store.Account("acc-0")
	if got.Status != deepai.StatusError {
		t.Fatalf("manual non-transient failure should set error, got %q", got.Status)
	}
	if got.LastErr == "" {
		t.Fatal("should record last_err")
	}
}

// TestProbeBatchSocialLoginBlocksAccount verifies a policy block sets blocked.
func TestProbeBatchSocialLoginBlocksAccount(t *testing.T) {
	upstreamStub(t, theosSocial)
	p := newService(t, newTestStore(t), func(*deepai.Account) *deepai.Client { return newStubClient(t) })
	seedAccounts(t, p.store, 1)

	p.ProbeBatch(context.Background(), p.store.Accounts(), 5*time.Second, false)
	got := p.store.Account("acc-0")
	if got.Status != deepai.StatusBlocked {
		t.Fatalf("social_login_required should set blocked, got %q", got.Status)
	}
	if a, _ := p.store.PickAccount("", nil); a != nil {
		t.Fatalf("a blocked account should not schedule: %s", a.ID)
	}
}

// TestProbeAsyncRespectsSemaphore verifies hot-path on-demand probes do not storm.
func TestProbeAsyncRespectsSemaphore(t *testing.T) {
	g := newGate(probeWorkers * 4)
	upstreamStub(t, func(w http.ResponseWriter, r *http.Request) {
		g.wait(t)
		theosOK(w, r)
	})
	p := newService(t, newTestStore(t), func(*deepai.Account) *deepai.Client { return newStubClient(t) })
	const n = probeWorkers * 3
	seedAccounts(t, p.store, n)
	accts := p.store.Accounts()

	started := 0
	for _, a := range accts {
		if p.ProbeAsync(a) {
			started++
		} else {
			break // full, later ones surely fail
		}
	}
	g.open()
	if started > probeWorkers {
		t.Fatalf("on-demand probes started %d, over global cap %d", started, probeWorkers)
	}
	if started == 0 {
		t.Fatal("at least one on-demand probe should start")
	}
}

// TestProbeAsyncDeduplicates verifies no repeat while in flight.
func TestProbeAsyncDeduplicates(t *testing.T) {
	g := newGate(4)
	upstreamStub(t, func(w http.ResponseWriter, r *http.Request) {
		g.wait(t)
		theosOK(w, r)
	})
	p := newService(t, newTestStore(t), func(*deepai.Account) *deepai.Client { return newStubClient(t) })
	seedAccounts(t, p.store, 1)
	acct := p.store.Account("acc-0")

	if !p.ProbeAsync(acct) {
		t.Fatal("first on-demand probe should start")
	}
	if p.ProbeAsync(acct) {
		t.Fatal("no repeat while in flight")
	}
	if p.ProbeAsync(nil) {
		t.Fatal("nil account should not start")
	}
	g.open()
}

// TestReprobeStaleLimit verifies the guard batch limit.
func TestReprobeStaleLimit(t *testing.T) {
	meter := &concurrencyMeter{}
	upstreamStub(t, meter.track(theosOK))
	p := newService(t, newTestStore(t), func(*deepai.Account) *deepai.Client { return newStubClient(t) })
	seedAccounts(t, p.store, 6)

	if got := p.ReprobeStale(context.Background(), 2); got != 2 {
		t.Fatalf("ReprobeStale(2) = %d, want 2", got)
	}
	if hits := meter.hits.Load(); hits != 2 {
		t.Fatalf("upstream hits = %d, want 2 (only due, limited)", hits)
	}
	// Successfully probed accounts are no longer due.
	if got := p.ReprobeStale(context.Background(), 0); got != 4 {
		t.Fatalf("second round should leave 4 due, got %d", got)
	}
}

// TestScheduleQuotaReprobeStopsOnClose verifies enroll re-probe is interruptible.
func TestScheduleQuotaReprobeStopsOnClose(t *testing.T) {
	var hits atomic.Int64
	upstreamStub(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		theosOK(w, r)
	})
	st := newTestStore(t)
	p := New(Config{Store: st, ClientFor: func(*deepai.Account) *deepai.Client { return newStubClient(t) }, Save: st.Save})
	seedAccounts(t, st, 1)
	// Every account has 0 quota: ensure re-probe runs (PositiveQuota false).
	st.UpdateAccount("acc-0", func(a *deepai.Account) {
		a.Theos = &deepai.Allowance{Enabled: true, Balance: "0"}
	})
	p.SetQuotaReprobeDelays([]time.Duration{time.Hour})

	p.ScheduleQuotaReprobe("acc-0")
	p.ScheduleQuotaReprobe("   ") // empty ID: return directly

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	begin := time.Now()
	p.Close(ctx)
	if elapsed := time.Since(begin); elapsed > 2*time.Second {
		t.Fatalf("Close took %s, backoff sleep not interrupted", elapsed)
	}
	if hits.Load() != 0 {
		t.Fatalf("no upstream after stop, got %d", hits.Load())
	}
}

// TestWarmUpDedupesEgressAndCountsReachable verifies dedup by egress and 401 counts as reachable.
func TestWarmUpDedupesEgressAndCountsReachable(t *testing.T) {
	meter := &concurrencyMeter{}
	upstreamStub(t, meter.track(func(w http.ResponseWriter, r *http.Request) {
		// Upstream /models needs an Api-Key; 401 proves the path works (goal met).
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"auth_required"}}`))
	}))
	p := newService(t, newTestStore(t), func(a *deepai.Account) *deepai.Client {
		// Build clients per egress: warmup aims to "run the path per egress",
		// sharing a direct client treats proxies as direct and misses dedup/proxy branches.
		return deepai.NewClientWithProxy(a.Proxy)
	})
	ids := seedAccounts(t, p.store, 5)
	// Create two egresses: direct ("") and an unreachable proxy.
	// The reachable egress hits /models once; the unreachable one misses the stub.
	p.store.UpdateAccount(ids[0], func(a *deepai.Account) { a.Proxy = "" })
	p.store.UpdateAccount(ids[1], func(a *deepai.Account) { a.Proxy = "" })
	p.store.UpdateAccount(ids[2], func(a *deepai.Account) { a.Proxy = "http://127.0.0.1:1" })

	n := p.WarmUp(context.Background())
	if n == 0 {
		t.Fatal("at least one egress should warm successfully")
	}
	if hits := meter.hits.Load(); hits != 1 {
		t.Fatalf("direct egress should hit /models once, got %d (dedup broken)", hits)
	}
}

// TestWarmUpSkipsDisabledAccounts verifies disabled accounts are skipped.
func TestWarmUpSkipsDisabledAccounts(t *testing.T) {
	meter := &concurrencyMeter{}
	upstreamStub(t, meter.track(theosOK))
	st := newTestStore(t)
	p := newService(t, st, func(*deepai.Account) *deepai.Client { return newStubClient(t) })
	ids := seedAccounts(t, st, 2)
	st.UpdateAccount(ids[0], func(a *deepai.Account) { a.Enabled = false })
	st.UpdateAccount(ids[1], func(a *deepai.Account) { a.Enabled = false })

	if n := p.WarmUp(context.Background()); n != 0 {
		t.Fatalf("warmup count with no enabled account = %d, want 0", n)
	}
	if hits := meter.hits.Load(); hits != 0 {
		t.Fatalf("disabled accounts should produce no warmup, got %d", hits)
	}
}

// TestEnrollProxyPoolNilWhenUnconfigured verifies nil when unconfigured (skip auto assign).
func TestEnrollProxyPoolNilWhenUnconfigured(t *testing.T) {
	t.Setenv("PROXY_POOL", "")
	t.Setenv("PROXY_POOL_FILE", "")
	p := New(Config{})
	if pool := p.EnrollProxyPool(); pool != nil {
		t.Fatalf("unconfigured should return nil, got %+v", pool)
	}
	// Singleton: second call reuses the result (nil).
	if pool := p.EnrollProxyPool(); pool != nil {
		t.Fatalf("second call should also return nil, got %+v", pool)
	}
}

// TestQuotaRefreshAtParsesBothFormats covers both upstream refresh_at formats.
func TestQuotaRefreshAtParsesBothFormats(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	a := &deepai.Account{Theos: &deepai.Allowance{RefreshAt: now.Format(time.RFC3339)}}
	if got := quotaRefreshAt(a); !got.Equal(now) {
		t.Fatalf("RFC3339 parse = %v, want %v", got, now)
	}
	noZone := now.Format("2006-01-02T15:04:05")
	a.Theos.RefreshAt = noZone
	if got := quotaRefreshAt(a); got.IsZero() {
		t.Fatal("a zoneless variant should parse")
	}
	for _, raw := range []string{"", "not-a-time"} {
		a.Theos.RefreshAt = raw
		if got := quotaRefreshAt(a); !got.IsZero() {
			t.Fatalf("invalid %q should return zero, got %v", raw, got)
		}
	}
	if got := quotaRefreshAt(nil); !got.IsZero() {
		t.Fatal("nil account should return zero")
	}
	if got := quotaRefreshAt(&deepai.Account{}); !got.IsZero() {
		t.Fatal("no Theos should return zero")
	}
}

// TestMaxCheckinBatchSanity locks batch constants (console continuation contract).
func TestMaxCheckinBatchSanity(t *testing.T) {
	if MaxCheckinBatch <= 0 || MaxCheckinBatch > 1000 {
		t.Fatalf("MaxCheckinBatch = %d, out of range", MaxCheckinBatch)
	}
	if QuotaGuardBatch <= 0 || QuotaGuardBatch > MaxCheckinBatch {
		t.Fatalf("QuotaGuardBatch = %d, should be less than a manual batch", QuotaGuardBatch)
	}
	_ = strconv.Itoa(QuotaGuardBatch)
}
