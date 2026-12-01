package poolsvc

import (
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"autodeepai/internal/upstream/deepai"
)

// --- In-flight slots ---
//
// Slots are the only constraint between "who is picked" and "how many are allowed"; failures show as
// accounts pinned forever (leak) or a void cap (overrun), neither erroring immediately,
// only lowering success rate under load — so concurrency cases press the invariant.

// TestAcquireReleaseNoLeak verifies no slot leaks after concurrent acquire/release.
func TestAcquireReleaseNoLeak(t *testing.T) {
	p := newService(t, newTestStore(t), nil)

	const (
		workers = 64
		rounds  = 50
	)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		id := "acc-0"
		if w%2 == 0 {
			id = "acc-1"
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				if !p.Acquire(id) {
					continue // full, retry next time
				}
				p.Release(id)
			}
		}(id)
	}
	wg.Wait()

	if n := p.InFlight(); n != 0 {
		t.Fatalf("%d accounts still hold slots after concurrent acquire/release (leak)", n)
	}
	// Another leak form: count stuck non-zero but account absent from the table.
	if got := p.inflight["acc-0"]; got != 0 {
		t.Fatalf("acc-0 count = %d, want 0", got)
	}
}

// TestAcquireEnforcesPerAccountCap verifies the per-account cap.
func TestAcquireEnforcesPerAccountCap(t *testing.T) {
	p := newService(t, newTestStore(t), nil)

	for i := 0; i < MaxInFlightPerAccount; i++ {
		if !p.Acquire("acc-0") {
			t.Fatalf("acquire %d should succeed", i+1)
		}
	}
	if p.Acquire("acc-0") {
		t.Fatalf("acquire over cap %d succeeded", MaxInFlightPerAccount)
	}
	if !p.Busy("acc-0") {
		t.Fatal("Busy should be true when full")
	}

	p.Release("acc-0")
	if p.Busy("acc-0") {
		t.Fatal("Busy should be false after one release")
	}
	if !p.Acquire("acc-0") {
		t.Fatal("acquire again after release should work")
	}
}

// TestReleaseUnknownAccountIsNoop verifies releasing an unknown account does not go negative.
func TestReleaseUnknownAccountIsNoop(t *testing.T) {
	p := newService(t, newTestStore(t), nil)

	p.Release("never-acquired")
	if n := p.InFlight(); n != 0 {
		t.Fatalf("InFlight = %d, want 0", n)
	}
	if v, ok := p.inflight["never-acquired"]; ok {
		t.Fatalf("an unknown account should not stay in the table: %v", v)
	}

	// After releasing an unknown account, that account capacity is still full (not polluted).
	for i := 0; i < MaxInFlightPerAccount; i++ {
		if !p.Acquire("never-acquired") {
			t.Fatalf("acquire %d should succeed", i+1)
		}
	}
}

// TestWrapBodyReleasesOnClose verifies release on body close, once only.
func TestWrapBodyReleasesOnClose(t *testing.T) {
	p := newService(t, newTestStore(t), nil)

	if !p.Acquire("acc-0") {
		t.Fatal("acquire should succeed")
	}
	body := p.WrapBody(io.NopCloser(strings.NewReader("hello")), "acc-0")
	if body == nil {
		t.Fatal("WrapBody returned nil")
	}
	raw, err := io.ReadAll(body)
	if err != nil || string(raw) != "hello" {
		t.Fatalf("read body failed: %q %v", raw, err)
	}
	// After reading the slot is not yet released: streaming can last minutes.
	if !p.Busy("acc-0") && p.InFlight() != 1 {
		t.Fatalf("reading must not release, InFlight = %d", p.InFlight())
	}

	if err := body.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := p.InFlight(); n != 0 {
		t.Fatalf("InFlight after Close = %d, want 0", n)
	}

	// Repeat Close should not release again (or the count goes negative / steals a slot).
	_ = body.Close()
	if n := p.InFlight(); n != 0 {
		t.Fatalf("after repeat Close InFlight = %d, want 0", n)
	}
}

// TestWrapBodyNil verifies nil body returns nil (upstream 204 etc.).
func TestWrapBodyNil(t *testing.T) {
	p := newService(t, newTestStore(t), nil)
	if got := p.WrapBody(nil, "acc-0"); got != nil {
		t.Fatalf("WrapBody(nil) = %v, want nil", got)
	}
}

// TestPickReportsBusyVersusEmpty covers both semantics of Pick third return.
//
// It decides "retry later (429)" versus "no available account (503 + reason)",
// and confusion sends ops chasing a fully blocked pool with a 429.
func TestPickReportsBusyVersusEmpty(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)

	// Empty pool: none schedulable.
	if a, ok, candidates := p.Pick("", ""); a != nil || ok || candidates {
		t.Fatalf("empty Pick = (%v,%v,%v), want (nil,false,false)", a, ok, candidates)
	}

	seedAccounts(t, st, 1)
	for i := 0; i < MaxInFlightPerAccount; i++ {
		if !p.Acquire("acc-0") {
			t.Fatalf("acquire %d should succeed", i+1)
		}
	}
	a, ok, candidates := p.Pick("", "")
	if a != nil || ok {
		t.Fatalf("all busy should pick nothing, got %+v ok=%v", a, ok)
	}
	if !candidates {
		t.Fatal("all busy candidates should be true (accounts exist, no slot)")
	}
	if p.HasFree() {
		t.Fatal("all busy HasFree should be false")
	}

	p.Release("acc-0")
	if !p.HasFree() {
		t.Fatal("HasFree should be true after release")
	}
	if a, ok, _ := p.Pick("", ""); !ok || a == nil {
		t.Fatalf("free slot should pick an account, got %+v ok=%v", a, ok)
	}
}

// TestPickPrefersStickyThenFallsBack verifies stickiness only affects "who first".
func TestPickPrefersStickyThenFallsBack(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	seedAccounts(t, st, 3)

	p.BindSticky("sess", "acc-2")
	a, ok, _ := p.Pick("", p.StickyAccount("sess"))
	if !ok || a == nil || a.ID != "acc-2" {
		t.Fatalf("should prefer bound acc-2, got %+v ok=%v", a, ok)
	}
	p.Release(a.ID)

	// A full bound account silently falls back, not blocking.
	for i := 0; i < MaxInFlightPerAccount; i++ {
		if !p.Acquire("acc-2") {
			t.Fatalf("acquire %d should succeed", i+1)
		}
	}
	a2, ok, _ := p.Pick("", p.StickyAccount("sess"))
	if !ok || a2 == nil {
		t.Fatal("a full bound account should fall back")
	}
	if a2.ID == "acc-2" {
		t.Fatal("a full bound account should not be picked")
	}
}

// TestPickSkipsUnschedulableAccount verifies blocked accounts are not picked.
func TestPickSkipsUnschedulableAccount(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	seedAccounts(t, st, 2)
	p.Block("acc-0", "social_login_required: use google")

	for i := 0; i < 10; i++ {
		a, ok, _ := p.Pick("", "")
		if !ok || a == nil {
			t.Fatal("accounts remain, Pick should not fail")
		}
		if a.ID == "acc-0" {
			t.Fatal("a blocked account should not be picked")
		}
		p.Release(a.ID)
	}
}

// TestPickExcludesBusyPreferred verifies a busy preferred account falls back, no deadlock.
func TestPickExcludesBusyPreferred(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	seedAccounts(t, st, 2)
	for i := 0; i < MaxInFlightPerAccount; i++ {
		if !p.Acquire("acc-0") {
			t.Fatalf("acquire %d should succeed", i+1)
		}
	}

	done := make(chan *deepai.Account, 1)
	go func() {
		a, _, _ := p.Pick("", "acc-0")
		done <- a
	}()
	select {
	case a := <-done:
		if a == nil || a.ID != "acc-1" {
			t.Fatalf("a full preferred should fall back to acc-1, got %+v", a)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Pick stuck on a full preferred (possible deadlock)")
	}
}
