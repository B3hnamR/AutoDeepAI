package server

import (
	"context"
	"strconv"
	"testing"
	"time"

	"autodeepai/internal/core/poolsvc"
	"autodeepai/internal/upstream/deepai"
)

// fillPool replaces the pool with n available accounts (clearing the one newTestServer ships with first).
func fillPool(t *testing.T, s *Server, n int) {
	t.Helper()
	for _, a := range s.Store.Accounts() {
		s.Store.RemoveAccount(a.ID)
	}
	for i := 0; i < n; i++ {
		id := "acc-" + strconv.Itoa(i)
		s.Store.UpsertAccount(&deepai.Account{
			ID: id, Name: id, APIKey: "key-" + strconv.Itoa(i),
			Enabled: true, Status: "ok",
		})
	}
}

// TestPickFreeAccountAllocationsBounded is the regression guard for P0-1.
//
// The old implementation looped n times with "Accounts() whole-pool deep copy + NextAccountGroup write lock",
// making allocations grow linearly with pool size (a single pick allocated thousands of times with 500 accounts).
// Now it should be only "the one selected account + a small constant overhead".
func TestPickFreeAccountAllocationsBounded(t *testing.T) {
	s, _ := newTestServer(t, nil)
	fillPool(t, s, 500)

	const budget = 40 // far below 500 (the old implementation allocated at least 500*2 times)
	got := testing.AllocsPerRun(50, func() {
		a, ok, _ := s.Pool.Pick("", "")
		if !ok || a == nil {
			t.Fatalf("expected an account to be picked")
		}
		s.Pool.Release(a.ID)
	})
	if got > budget {
		t.Fatalf("single pick allocated %.1f times, budget %d: whole-pool copying again?", got, budget)
	}
}

// TestPickFreeAccountSkipsBusy verifies concurrency slots are excluded during picking,
// and that "all busy" can be distinguished from "no schedulable accounts".
func TestPickFreeAccountSkipsBusy(t *testing.T) {
	s, _ := newTestServer(t, nil)
	fillPool(t, s, 2)

	// Each account allows up to poolsvc.MaxInFlightPerAccount concurrent requests; fill them all first.
	var held []string
	for i := 0; i < 2*poolsvc.MaxInFlightPerAccount; i++ {
		a, ok, candidates := s.Pool.Pick("", "")
		if !ok {
			t.Fatalf("iteration %d should still have a free slot (candidates=%v)", i, candidates)
		}
		held = append(held, a.ID)
	}
	if len(held) != 2*poolsvc.MaxInFlightPerAccount {
		t.Fatalf("expected to fill 2 accounts x %d slots, got %d", poolsvc.MaxInFlightPerAccount, len(held))
	}
	// All slots full: no account can be picked, but candidates must be true (the pool has accounts, just busy).
	if a, ok, candidates := s.Pool.Pick("", ""); ok || a != nil || !candidates {
		t.Fatalf("all-busy should pick no account: a=%v ok=%v candidates=%v", a, ok, candidates)
	}
	for _, id := range held {
		s.Pool.Release(id)
	}
	if a, ok, _ := s.Pool.Pick("", ""); !ok || a == nil {
		t.Fatal("an account should be pickable again once slots are released")
	}
}

// TestPickFreeAccountEmptyPool distinguishes "no accounts" from "all busy".
func TestPickFreeAccountEmptyPool(t *testing.T) {
	s, _ := newTestServer(t, nil)
	for _, a := range s.Store.Accounts() {
		s.Store.RemoveAccount(a.ID)
	}
	if a, ok, candidates := s.Pool.Pick("", ""); ok || a != nil || candidates {
		t.Fatalf("empty pool should return (nil,false,false), got (%v,%v,%v)", a, ok, candidates)
	}
}

// TestCloseInterruptsReprobeBackoff is the regression guard for P0-3.
//
// The quota reprobe backoff can last up to 12 minutes; Close must interrupt the sleep and return promptly,
// otherwise process shutdown hangs until timeout.
func TestCloseInterruptsReprobeBackoff(t *testing.T) {
	s, _ := newTestServer(t, nil)
	s.Pool.SetQuotaReprobeDelays([]time.Duration{time.Hour})

	s.Pool.ScheduleQuotaReprobe("acc-1")

	done := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.Close(ctx)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return within 2s: the backoff sleep was not interrupted by shutdown")
	}
}
