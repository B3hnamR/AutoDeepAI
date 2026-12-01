package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"autodeepai/internal/upstream/deepai"
)

// TestWarmCheckInsConsumesDueOnce pins "background warmup only consumes due accounts, idempotently":
// the first warmup really calls /theos once, and the immediately following second warmup must do
// nothing (the attemptAt minimum interval covers it), otherwise the background would become a new
// check-in storm source.
func TestWarmCheckInsConsumesDueOnce(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"enabled":true,"balance":"10","granted":"20","check_in":{"nonce":"n-1","seconds":600}}`))
	})
	s, _ := newTestServer(t, u)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if got := s.WarmCheckIns(ctx, 4, 2); got != 1 {
		t.Fatalf("the first warmup processed %d accounts, want 1", got)
	}
	if got := s.WarmCheckIns(ctx, 4, 2); got != 0 {
		t.Fatalf("the second warmup processed %d accounts, want 0 (no upstream contact within the minimum interval)", got)
	}
}

// TestWarmCheckInsSkipsDisabled pins "do not call /theos for disabled accounts":
// warmup is an optimization and must not touch disabled accounts on ops' behalf.
func TestWarmCheckInsSkipsDisabled(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"enabled":true,"balance":"10","granted":"20"}`))
	})
	s, _ := newTestServer(t, u)
	disabled := func(a *deepai.Account) bool {
		a.Enabled = false
		return true
	}
	if n := s.Store.UpdateAccounts(disabled); n != 1 {
		t.Fatalf("failed to disable the account (%d changed)", n)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if got := s.WarmCheckIns(ctx, 4, 2); got != 0 {
		t.Fatalf("disabled accounts must not be warmed up, got %d processed", got)
	}
	u.mu.Lock()
	n := len(u.requests)
	u.mu.Unlock()
	if n != 0 {
		t.Fatalf("the upstream received %d requests, want 0", n)
	}
}

// TestCheckInDueAfterAttemptThrottled pins the deep criterion itself:
// when a nonce has never been sent back, the half-life throttle does not apply, but the minimum
// interval (30s) blocks rapid-fire calls.
func TestCheckInDueAfterAttemptThrottled(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"enabled":true,"balance":"10","granted":"20","check_in":{"nonce":"n-1","seconds":600}}`))
	})
	s, _ := newTestServer(t, u)
	acct := s.Store.Accounts()[0]
	client := s.clientFor(acct)

	if !client.CheckInDue(acct) {
		t.Fatal("a new account should be due for check-in")
	}
	out := client.EnsureCheckIn(context.Background(), acct)
	if !out.Attempted || out.Err != nil {
		t.Fatalf("check-in failed: attempted=%v err=%v", out.Attempted, out.Err)
	}
	if client.CheckInDue(acct) {
		t.Fatal("it must not become due again within the minimum interval")
	}
}

// TestWarmCooldownBackoffCurve pins the backoff curve: 2m / 4m / 8m / 16m / 20m (capped),
// and "one success" resets it. The curve itself is policy; hardcoding it here prevents future
// tuning from breaking it.
func TestWarmCooldownBackoffCurve(t *testing.T) {
	var c warmCooldown
	now := time.Unix(1795480000, 0)
	want := []time.Duration{
		2 * time.Minute,
		4 * time.Minute,
		8 * time.Minute,
		16 * time.Minute,
		20 * time.Minute, // capped
		20 * time.Minute,
	}
	for i, d := range want {
		c.note("acc-1", false, now)
		if got := c.fails("acc-1"); got != i+1 {
			t.Fatalf("after failure %d, fails = %d, want %d", i+1, got, i+1)
		}
		// No admission inside the window, admission after it.
		if c.allow("acc-1", now.Add(d-time.Second)) {
			t.Fatalf("failure %d: it must not be admitted inside the backoff window (%v)", i+1, d)
		}
		if !c.allow("acc-1", now.Add(d)) {
			t.Fatalf("failure %d: it should be admitted once the backoff window has passed (%v)", i+1, d)
		}
	}

	// One success resets: no backoff and no leftover failure count.
	c.note("acc-1", true, now)
	if got := c.fails("acc-1"); got != 0 {
		t.Fatalf("after success, fails = %d, want 0", got)
	}
	if !c.allow("acc-1", now) {
		t.Fatal("it should be admitted immediately after success")
	}
}

// TestWarmCooldownZeroValue pins the zero value being usable: accounts with no failures are admitted directly.
func TestWarmCooldownZeroValue(t *testing.T) {
	var c warmCooldown
	if !c.allow("never-seen", time.Now()) {
		t.Fatal("an account with no failure record should be admitted")
	}
	if got := c.fails("never-seen"); got != 0 {
		t.Fatalf("fails = %d, want 0", got)
	}
}

// TestWarmCheckInsHonoursCooldown pins the wiring: accounts in backoff are not sent to the
// upstream at all this round.
//
// The production symptom was "one round every 30s, each round timing out after exactly 10s";
// the backoff exists to cut that loop.
func TestWarmCheckInsHonoursCooldown(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"enabled":true,"balance":"10","granted":"20"}`))
	})
	s, _ := newTestServer(t, u)
	acct := s.Store.Accounts()[0]

	s.warm.note(acct.ID, false, time.Now()) // equivalent to "just failed a round"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if got := s.WarmCheckIns(ctx, 4, 2); got != 0 {
		t.Fatalf("accounts in backoff must not be warmed up, got %d processed", got)
	}
	u.mu.Lock()
	n := len(u.requests)
	u.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d requests were still sent to the upstream during backoff", n)
	}
}
