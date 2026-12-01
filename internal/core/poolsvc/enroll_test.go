package poolsvc

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"autodeepai/internal/upstream/deepai"
)

// --- Enrollment and verification ---
//
// Enrollment is the only write entry coupling "external registration" and "pool":
// admin API and browser login share it, so its idempotency and zero-quota semantics
// are module contracts (R2 findings: repeated enrollment must not duplicate;
// zero quota at enrollment is "unknown", not "confirmed exhausted").

// TestEnrollRegistrationNewThenIdempotent verifies dedup by email without a second copy.
func TestEnrollRegistrationNewThenIdempotent(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)

	reg := deepai.Registration{Email: "a@example.com", APIKey: "sk-first", Source: "register"}
	id, isNew, err := p.EnrollRegistration(reg, nil)
	if err != nil {
		t.Fatalf("first enrollment: %v", err)
	}
	if !isNew {
		t.Fatal("first enrollment should return isNew=true")
	}
	if id == "" {
		t.Fatal("enrollment should return an account ID")
	}

	// Same email with a rotated Key (re-registration changes it): must still hit the same record.
	reg.APIKey = "sk-second"
	id2, isNew2, err := p.EnrollRegistration(reg, nil)
	if err != nil {
		t.Fatalf("repeat enrollment: %v", err)
	}
	if isNew2 {
		t.Fatal("same-email repeat should not add an account")
	}
	if id2 != id {
		t.Fatalf("repeat enrollment ID = %q, want reuse %q", id2, id)
	}
	if n := len(st.Accounts()); n != 1 {
		t.Fatalf("pool size = %d, want 1", n)
	}
}

// TestEnrollRegistrationWritesRuntimeState verifies verification result is written to runtime.
func TestEnrollRegistrationWritesRuntimeState(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)

	al := &deepai.Allowance{Enabled: true, Balance: "7", Granted: "20", CheckedAt: time.Now().Unix()}
	reg := deepai.Registration{
		Email: "b@example.com", APIKey: "sk-b", Source: "register",
		Plan: "pro", EmailVerified: true, Group: "g1",
	}
	id, _, err := p.EnrollRegistration(reg, al)
	if err != nil {
		t.Fatalf("enrollment: %v", err)
	}

	got := st.Account(id)
	if got.Status != "ok" || got.Failures != 0 || got.LastErr != "" {
		t.Fatalf("enrollment should make it healthy: status=%q failures=%d lastErr=%q", got.Status, got.Failures, got.LastErr)
	}
	if got.Plan != "pro" || !got.EmailVerified || got.Group != "g1" {
		t.Fatalf("enrollment should write identity: plan=%q verified=%v group=%q", got.Plan, got.EmailVerified, got.Group)
	}
	if got.Theos == nil || got.Theos.Balance != "7" {
		t.Fatalf("enrollment should carry a quota snapshot, got %+v", got.Theos)
	}
}

// TestEnrollRegistrationRejectsMissingKey verifies a keyless registration is rejected.
func TestEnrollRegistrationRejectsMissingKey(t *testing.T) {
	p := newService(t, newTestStore(t), nil)
	if _, _, err := p.EnrollRegistration(deepai.Registration{Email: "x@example.com"}, nil); err == nil {
		t.Fatal("a registration without an API Key should error")
	}
}

// TestPositiveQuota table-drives the "is quota positive" check.
//
// It decides how soon enrollment is schedulable: 0 is "unknown" (still scheduled),
// not "exhausted" exclusion for 15 minutes (R2: coverage fell 19/50 -> 12~15/50).
func TestPositiveQuota(t *testing.T) {
	cases := []struct {
		name string
		al   *deepai.Allowance
		want bool
	}{
		{"nil", nil, false},
		{"disabled", &deepai.Allowance{Enabled: false, Balance: "10"}, false},
		{"positive quota", &deepai.Allowance{Enabled: true, Balance: "10"}, true},
		{"small quota", &deepai.Allowance{Enabled: true, Balance: "0.5"}, true},
		{"zero quota", &deepai.Allowance{Enabled: true, Balance: "0"}, false},
		{"empty quota", &deepai.Allowance{Enabled: true, Balance: ""}, false},
		{"non-numeric", &deepai.Allowance{Enabled: true, Balance: "many"}, false},
		{"with spaces", &deepai.Allowance{Enabled: true, Balance: " 3 "}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := PositiveQuota(c.al); got != c.want {
				t.Fatalf("PositiveQuota = %v, want %v", got, c.want)
			}
		})
	}
}

// TestAllowanceFromEnrollZeroQuotaIsUnknown verifies zero quota writes no CheckedAt.
func TestAllowanceFromEnrollZeroQuotaIsUnknown(t *testing.T) {
	zero := AllowanceFromEnroll("0", "20", "")
	if zero == nil || !zero.Enabled {
		t.Fatalf("enrollment snapshot should at least be enabled: %+v", zero)
	}
	if zero.CheckedAt != 0 {
		t.Fatalf("zero quota CheckedAt must stay 0 (unknown), got %d", zero.CheckedAt)
	}

	pos := AllowanceFromEnroll("5", "20", "2030-01-01T00:00:00Z")
	if pos.CheckedAt == 0 {
		t.Fatal("positive quota should write CheckedAt now")
	}
	if pos.Balance != "5" || pos.Granted != "20" || pos.RefreshAt == "" {
		t.Fatalf("enrollment snapshot fields lost: %+v", pos)
	}
}

// TestMarkVerifiedByIDAndEmail verifies both email-verified locating paths.
func TestMarkVerifiedByIDAndEmail(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	ids := seedAccounts(t, st, 2)
	st.UpdateAccount(ids[0], func(a *deepai.Account) { a.Email = "first@example.com" })

	if err := p.MarkVerified(ids[0], ""); err != nil {
		t.Fatalf("mark by ID: %v", err)
	}
	if !st.Account(ids[0]).EmailVerified {
		t.Fatal("mark by ID not applied")
	}

	// Fall back to email when the ledger ID is stale.
	if err := p.MarkVerified("stale-id", "first@example.com"); err != nil {
		t.Fatalf("mark by email: %v", err)
	}
	if !st.Account(ids[0]).EmailVerified {
		t.Fatal("mark by email not applied")
	}

	// Idempotent: repeat marking is harmless.
	if err := p.MarkVerified(ids[0], ""); err != nil {
		t.Fatalf("repeat marking: %v", err)
	}

	if err := p.MarkVerified("", ""); err == nil {
		t.Fatal("a missing account should error")
	}
	if err := p.MarkVerified("nope", "nobody@example.com"); err == nil {
		t.Fatal("no ID or email match should error")
	}
}

// TestProbeAccountQuotaRetriesTransientOnce verifies enrollment probe retries a transient once.
func TestProbeAccountQuotaRetriesTransientOnce(t *testing.T) {
	var hits atomic.Int64
	upstreamStub(t, func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			theosFail(w, r) // first a 500 (transient, retryable)
			return
		}
		theosOK(w, r)
	})
	// Shrink the retry backoff to avoid a 1s wait.
	old := probeRetryDelays
	probeRetryDelays = []time.Duration{time.Millisecond}
	t.Cleanup(func() { probeRetryDelays = old })

	p := newService(t, newTestStore(t), func(*deepai.Account) *deepai.Client { return newStubClient(t) })
	seedAccounts(t, p.store, 1)

	al, err := p.ProbeAccountQuota(p.store.Account("acc-0"))
	if err != nil {
		t.Fatalf("should succeed after retry: %v", err)
	}
	if al == nil || al.Balance != "10" {
		t.Fatalf("quota snapshot = %+v", al)
	}
	if hits.Load() != 2 {
		t.Fatalf("upstream hits = %d, want 2 (failure + retry)", hits.Load())
	}
}

// TestProbeAccountQuotaGivesUpOnNonTransient verifies a non-retryable error returns directly.
func TestProbeAccountQuotaGivesUpOnNonTransient(t *testing.T) {
	var hits atomic.Int64
	upstreamStub(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"bad"}}`))
	})
	p := newService(t, newTestStore(t), func(*deepai.Account) *deepai.Client { return newStubClient(t) })
	seedAccounts(t, p.store, 1)

	if _, err := p.ProbeAccountQuota(p.store.Account("acc-0")); err == nil {
		t.Fatal("400 should not be hidden by retry")
	}
	if hits.Load() != 1 {
		t.Fatalf("a non-transient error should hit upstream once, got %d", hits.Load())
	}
}

// TestSaveIsBestEffort verifies Save failure does not change semantics (best effort).
func TestSaveIsBestEffort(t *testing.T) {
	st := newTestStore(t)
	p := New(Config{Store: st, ClientFor: func(*deepai.Account) *deepai.Client { return nil }, Save: nil})
	p.Save() // No Save injected: no-op, no panic
	p2 := New(Config{Store: st})
	p2.Save()
}

// TestCloseIsIdempotent verifies repeat Close does not panic and waits for registered work.
func TestCloseIsIdempotent(t *testing.T) {
	p := New(Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p.Close(ctx)
	p.Close(ctx)
}
