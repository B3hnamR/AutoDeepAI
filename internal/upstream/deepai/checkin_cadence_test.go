package deepai

import (
	"context"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// nonceServer issues a **new** nonce on every /theos (matching real upstream behavior).
//
// This detail was the root cause of the old bug: judging whether to supplement by "latest nonce != acked nonce"
// becomes true again after each echo, bypassing the seconds/2 cadence into checkInMinInterval.
func nonceServer(t *testing.T, hits *int) *Client {
	t.Helper()
	var mu sync.Mutex
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*hits++
		mu.Unlock()
		if r.Header.Get(HeaderCheckIn) == "" {
			_, _ = io.WriteString(w, `{"enabled":true,"check_in":{"nonce":"`+repeatHex("a")+`","seconds":600}}`)
			return
		}
		_, _ = io.WriteString(w, `{"enabled":true,"check_in":{"nonce":"`+repeatHex("b")+`","seconds":600}}`)
	})
	return c
}

func repeatHex(ch string) string {
	out := ""
	for i := 0; i < 32; i++ {
		out += ch
	}
	return out
}

// TestEnsureCheckInFollowsHalfLife locks in the desktop cadence:
// within seconds/2 (600s -> 300s) after a completed echo upstream is left alone;
// only past the half-life is one supplement done. The old implementation hit every 30s.
func TestEnsureCheckInFollowsHalfLife(t *testing.T) {
	hits := 0
	c := nonceServer(t, &hits)
	acct := &Account{APIKey: "k-cadence"}
	ctx := context.Background()

	// Cold start: got a challenge but have not echoed yet.
	if _, err := c.Theos(ctx, acct); err != nil {
		t.Fatalf("Theos: %v", err)
	}
	if hits != 1 {
		t.Fatalf("first /theos should be called once, got %d", hits)
	}

	// First supplement: echo immediately (must not wait the half-life, or nothing is checked in for the first 5 minutes).
	if out := c.EnsureCheckIn(ctx, acct); !out.Attempted {
		t.Fatal("the first inference after cold start should supplement")
	}
	if hits != 2 {
		t.Fatalf("supplement should call /theos, got %d", hits)
	}

	// Within the half-life: set attemptAt to 1 minute ago (avoiding the 30s fallback), still no supplement.
	st := c.stateFor(acct)
	c.checkIns.mu.Lock()
	st.attemptAt = time.Now().Add(-time.Minute)
	c.checkIns.mu.Unlock()
	if out := c.EnsureCheckIn(ctx, acct); out.Attempted {
		t.Fatal("no supplement within the half-life")
	}
	if hits != 2 {
		t.Fatalf("no upstream request within the half-life, got %d", hits)
	}

	// Past the half-life (600s/2=300s): one supplement is expected.
	c.checkIns.mu.Lock()
	st.ackedAt = time.Now().Add(-301 * time.Second)
	st.attemptAt = time.Now().Add(-time.Minute)
	c.checkIns.mu.Unlock()
	if out := c.EnsureCheckIn(ctx, acct); !out.Attempted {
		t.Fatal("supplement expected past the half-life")
	}
	if hits != 3 {
		t.Fatalf("upstream request expected past the half-life, got %d", hits)
	}
}

// TestEnsureCheckInBudget locks in "check-in budget is tunable": release inference immediately after upstream timeout,
// mark the result TimedOut, and do not affect later supplements.
func TestEnsureCheckInBudget(t *testing.T) {
	var hits atomic.Int64
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(300 * time.Millisecond)
		_, _ = io.WriteString(w, `{"enabled":true}`)
	})
	c.SetCheckInBudget(40 * time.Millisecond)

	start := time.Now()
	out := c.EnsureCheckIn(context.Background(), &Account{APIKey: "k-budget"})
	elapsed := time.Since(start)

	if !out.Attempted {
		t.Fatal("should attempt check-in")
	}
	if !out.TimedOut {
		t.Fatalf("should report TimedOut, got err=%v", out.Err)
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("a 40ms budget should return quickly, actually waited %v", elapsed)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream call count = %d, want 1", got)
	}
}

// TestSetCheckInBudgetNegative covers out-of-range values: negatives become zero (= use the 10s default).
func TestSetCheckInBudgetNegative(t *testing.T) {
	c := NewClient()
	c.SetCheckInBudget(-time.Second)
	if c.CheckInBudget != 0 {
		t.Fatalf("negative budget should become zero, got %v", c.CheckInBudget)
	}
	if got := c.checkInBudget(); got != checkInAttemptTimeout {
		t.Fatalf("default budget = %v, want %v", got, checkInAttemptTimeout)
	}
}
