package pool

import (
	"testing"
	"time"

	"autodeepai/internal/core/model"
)

func acct(id, group string) *model.Account {
	return &model.Account{ID: id, Name: id, APIKey: "sk-" + id, Group: group, Enabled: true}
}

// Three healthy accounts should be evenly split.
func TestPickRoundRobins(t *testing.T) {
	s := New()
	accounts := []*model.Account{acct("a", ""), acct("b", ""), acct("c", "")}

	seen := map[string]int{}
	for i := 0; i < 30; i++ {
		got := s.Pick(accounts, "")
		if got == nil {
			t.Fatal("should have an available account")
		}
		seen[got.ID]++
	}
	for _, id := range []string{"a", "b", "c"} {
		if seen[id] != 10 {
			t.Fatalf("account %s selected %d times, want 10; dist=%v", id, seen[id], seen)
		}
	}
}

func TestPickSkipsDisabledAndFailed(t *testing.T) {
	s := New()
	good, bad, off := acct("good", ""), acct("bad", ""), acct("off", "")
	bad.Failures = 3
	bad.Status = "error"
	off.Enabled = false
	accounts := []*model.Account{good, bad, off}

	for i := 0; i < 10; i++ {
		got := s.Pick(accounts, "")
		if got == nil || got.ID != "good" {
			t.Fatalf("should only pick healthy accounts, got %v", got)
		}
	}
}

// All failing must not return nil: better to send the request than hard-block.
func TestPickFallsBackWhenAllFailed(t *testing.T) {
	s := New()
	a, b := acct("a", ""), acct("b", "")
	a.Failures = 5
	b.Failures = 2
	if got := s.Pick([]*model.Account{a, b}, ""); got == nil {
		t.Fatal("all failing should fall back to the least-failing account")
	}
}

func TestPickRespectsGroup(t *testing.T) {
	s := New()
	accounts := []*model.Account{acct("g1", "g1"), acct("g2", "g2")}

	for i := 0; i < 5; i++ {
		if got := s.Pick(accounts, "g1"); got == nil || got.GroupName() != "g1" {
			t.Fatalf("group isolation broken: %v", got)
		}
	}
	if got := s.Pick(accounts, "nope"); got != nil {
		t.Fatalf("a nonexistent group should return nil, got %v", got)
	}
	// Empty group = all groups.
	if got := s.Pick(accounts, ""); got == nil {
		t.Fatal("empty group should cover all accounts")
	}
}

// Quota-bearing accounts first: avoid an upstream rejection before switching.
func TestPickPrefersQuota(t *testing.T) {
	s := New()
	now := time.Now().Unix()
	empty, full := acct("empty", ""), acct("full", "")
	empty.Theos = &model.Allowance{Enabled: true, Balance: "0.00000", CheckedAt: now}
	full.Theos = &model.Allowance{Enabled: true, Balance: "2.50000", CheckedAt: now}

	for i := 0; i < 10; i++ {
		if got := s.Pick([]*model.Account{empty, full}, ""); got == nil || got.ID != "full" {
			t.Fatalf("should prefer quota-bearing accounts, got %v", got)
		}
	}
}

// Zero quota only counts as exhausted when "just probed".
func TestHasQuota(t *testing.T) {
	now := time.Now().Unix()
	cases := []struct {
		name string
		a    *model.Account
		want bool
	}{
		{"nil", nil, true},
		{"no Theos", &model.Account{}, true},
		{"quota disabled", &model.Account{Theos: &model.Allowance{Enabled: false, Balance: "0"}}, true},
		{"empty balance", &model.Account{Theos: &model.Allowance{Enabled: true}}, true},
		{"unparsable", &model.Account{Theos: &model.Allowance{Enabled: true, Balance: "n/a"}}, true},
		{"has balance", &model.Account{Theos: &model.Allowance{Enabled: true, Balance: "1.5"}}, true},
		{"just probed 0", &model.Account{Theos: &model.Allowance{Enabled: true, Balance: "0", CheckedAt: now}}, false},
		{"stale 0", &model.Account{Theos: &model.Allowance{
			Enabled: true, Balance: "0",
			CheckedAt: now - int64(QuotaStaleAfter/time.Second) - 60,
		}}, true},
		{"0 without timestamp", &model.Account{Theos: &model.Allowance{Enabled: true, Balance: "0"}}, true},
	}
	for _, c := range cases {
		if got := HasQuota(c.a); got != c.want {
			t.Fatalf("%s: HasQuota = %v, want %v", c.name, got, c.want)
		}
	}
}

// PickFilteredFor(requireQuota) is a hard constraint: paid models must never land on negative balance.
//
// Old behavior (PickFiltered) was "pick with quota, else all", so negative-balance accounts
// were still selected, wasting a 403 theos_exhausted per request (2026-11-25 production check).
func TestPickFilteredForRequiresQuota(t *testing.T) {
	s := New()
	now := time.Now().Unix()
	neg, pos := acct("neg", ""), acct("pos", "")
	// Negative balance needs a future refresh_at to count as definitely no quota (see HasQuota).
	neg.Theos = &model.Allowance{
		Enabled: true, Balance: "-13.89000", CheckedAt: now,
		RefreshAt: time.Now().Add(6 * time.Hour).UTC().Format(time.RFC3339),
	}
	pos.Theos = &model.Allowance{Enabled: true, Balance: "2.50000", CheckedAt: now}

	// Free models (requireQuota=false): old semantics, never hard-block while accounts remain.
	if got := s.PickFilteredFor([]*model.Account{neg}, "", nil, false); got == nil {
		t.Fatal("free models should not run out due to negative balance")
	}
	// Paid models (requireQuota=true): nil when only negatives remain, caller reports "no available account".
	if got := s.PickFilteredFor([]*model.Account{neg}, "", nil, true); got != nil {
		t.Fatalf("paid models should not pick negative-balance accounts, got %v", got.ID)
	}
	// With both present, pick the funded one.
	for i := 0; i < 10; i++ {
		if got := s.PickFilteredFor([]*model.Account{neg, pos}, "", nil, true); got == nil || got.ID != "pos" {
			t.Fatalf("paid models should pick a funded account, got %v", got)
		}
	}
}

// HasEligibleFor and PickFilteredFor must agree, or "say there is one, cannot pick".
func TestHasEligibleForRequiresQuota(t *testing.T) {
	s := New()
	now := time.Now().Unix()
	neg := acct("neg", "")
	neg.Theos = &model.Allowance{Enabled: true, Balance: "0", CheckedAt: now}

	if !s.HasEligibleFor([]*model.Account{neg}, "", false) {
		t.Fatal("free-model criteria should report a schedulable account")
	}
	if s.HasEligibleFor([]*model.Account{neg}, "", true) {
		t.Fatal("paid-model criteria should report none")
	}
}

func TestPickEmpty(t *testing.T) {
	if got := New().Pick(nil, ""); got != nil {
		t.Fatalf("empty pool should return nil, got %v", got)
	}
}

// Accounts blocked (social_login_required) should no longer be scheduled.
func TestPickSkipsBlocked(t *testing.T) {
	s := New()
	blocked, good := acct("blocked", ""), acct("good", "")
	blocked.Status = model.StatusBlocked
	accounts := []*model.Account{blocked, good}

	for i := 0; i < 10; i++ {
		if got := s.Pick(accounts, ""); got == nil || got.ID != "good" {
			t.Fatalf("should skip blocked accounts, got %v", got)
		}
	}
	if got := s.Pick([]*model.Account{blocked}, ""); got != nil {
		t.Fatalf("only blocked accounts should return nil, got %v", got)
	}
}

// TestPickSkipsQuotaExhausted locks in the "daily quota exhausted" skip:
// unselectable before QuotaUntil (else a 403 per request), auto-recovering after.
func TestPickSkipsQuotaExhausted(t *testing.T) {
	now := time.Now().Unix()
	accts := []*model.Account{
		{ID: "a", Enabled: true, Status: "ok", QuotaUntil: now + 3600},
		{ID: "b", Enabled: true, Status: "ok"},
	}
	s := New()
	for i := 0; i < 3; i++ {
		got := s.Pick(accts, "")
		if got == nil || got.ID != "b" {
			t.Fatalf("should only pick unexhausted accounts, got %+v", got)
		}
	}

	// Selectable again after expiry.
	accts[0].QuotaUntil = now - 1
	seen := map[string]bool{}
	for i := 0; i < 8; i++ {
		if got := s.Pick(accts, ""); got != nil {
			seen[got.ID] = true
		}
	}
	if !seen["a"] || !seen["b"] {
		t.Fatalf("after recovery both accounts should rotate, got %v", seen)
	}
}

// TestHasQuotaNegativeBalance locks in "negative balance != stale 0".
//
// 0 may be "just enrolled, daily quota not issued", so stale means allow; negatives are overdrawn,
// only an upstream grant (refresh_at) helps. Only 2 of 17 online accounts were quota_fresh on 2026-11-25,
// and allowing stale negatives would make requireQuota block only the just-probed few.
func TestHasQuotaNegativeBalance(t *testing.T) {
	now := time.Now()
	future := now.Add(6 * time.Hour).UTC().Format(time.RFC3339)
	past := now.Add(-6 * time.Hour).UTC().Format(time.RFC3339)
	staleChecked := now.Add(-2 * time.Hour).Unix()

	cases := []struct {
		name string
		a    *model.Account
		want bool
	}{
		{"negative + refresh not due (very old snapshot)", &model.Account{Theos: &model.Allowance{
			Enabled: true, Balance: "-13.89402", RefreshAt: future, CheckedAt: staleChecked,
		}}, false},
		{"negative + refresh passed (grant should be issued)", &model.Account{Theos: &model.Allowance{
			Enabled: true, Balance: "-13.89402", RefreshAt: past, CheckedAt: staleChecked,
		}}, true},
		{"negative + no refresh", &model.Account{Theos: &model.Allowance{
			Enabled: true, Balance: "-0.04773", CheckedAt: staleChecked,
		}}, true},
		{"negative + malformed refresh", &model.Account{Theos: &model.Allowance{
			Enabled: true, Balance: "-0.04773", RefreshAt: "2026-11-26 09:56", CheckedAt: staleChecked,
		}}, true},
		{"old 0 (stale allowed)", &model.Account{Theos: &model.Allowance{
			Enabled: true, Balance: "0", RefreshAt: future, CheckedAt: staleChecked,
		}}, true},
	}
	for _, c := range cases {
		if got := HasQuota(c.a); got != c.want {
			t.Fatalf("%s: HasQuota = %v, want %v", c.name, got, c.want)
		}
	}
}
