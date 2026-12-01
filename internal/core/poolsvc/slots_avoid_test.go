package poolsvc

import (
	"testing"

	"autodeepai/internal/upstream/deepai"
)

// TestPickAvoidingFallsBackWhenAllAvoided locks in "switch egress first, drop account second":
// avoid excluded accounts when alternatives exist; when none remain, fall back,
// not report "no schedulable account" (which becomes a 429).
func TestPickAvoidingFallsBackWhenAllAvoided(t *testing.T) {
	st := newTestStore(t)
	seedAccounts(t, st, 3)
	for i, id := range []string{"acc-0", "acc-1", "acc-2"} {
		proxy := []string{"http://e0:1", "http://e1:1", "http://e2:1"}[i]
		if !st.UpdateAccount(id, func(a *deepai.Account) { a.Proxy = proxy }) {
			t.Fatalf("failed to write back account %s", id)
		}
	}
	svc := newService(t, st, nil)

	// Exclude only the first egress: pick one of the other two.
	avoided := "http://e0:1"
	var picked []string
	for i := 0; i < 2; i++ {
		a, ok, candidates := svc.PickAvoiding("", "", func(a *deepai.Account) bool { return a.Proxy == avoided })
		if !ok || !candidates {
			t.Fatalf("pick %d failed ok=%v candidates=%v", i, ok, candidates)
		}
		picked = append(picked, a.Proxy)
		svc.Release(a.ID)
	}
	for _, p := range picked {
		if p == avoided {
			t.Fatalf("picked excluded egress %s (actual %v)", p, picked)
		}
	}

	// Exclude all: must fall back and still return an account.
	all := func(*deepai.Account) bool { return true }
	a, ok, candidates := svc.PickAvoiding("", "", all)
	if !ok || !candidates || a == nil {
		t.Fatal("all excluded should fall back, not report none")
	}
	svc.Release(a.ID)

	// All busy (slots exhausted): ok=false; candidates stays true ("accounts exist but busy") —
	// callers queue instead of reporting "none schedulable".
	for _, id := range []string{"acc-0", "acc-1", "acc-2"} {
		svc.Acquire(id)
		svc.Acquire(id)
	}
	if _, ok, candidates := svc.PickAvoiding("", "", func(*deepai.Account) bool { return false }); ok || !candidates {
		t.Fatalf("all busy should be ok=false candidates=true, got ok=%v candidates=%v", ok, candidates)
	}
}

// TestPickAvoidingHonoursStickyUnlessAvoided locks in "stickiness yields to egress cooldown":
// if the last account egress is cooling, do not prioritize it.
func TestPickAvoidingHonoursStickyUnlessAvoided(t *testing.T) {
	st := newTestStore(t)
	seedAccounts(t, st, 2)
	svc := newService(t, st, nil)

	sticky := "acc-0"
	a, ok, _ := svc.PickAvoiding("", sticky, nil)
	if !ok {
		t.Fatal("first pick failed")
	}
	svc.Release(a.ID)

	// No exclusion: stickiness applies, still acc-0.
	a, ok, _ = svc.PickAvoiding("", sticky, nil)
	if !ok || a.ID != sticky {
		t.Fatalf("stickiness not applied: %v", a)
	}
	svc.Release(a.ID)

	// Exclude the sticky account egress: switch to another.
	a, ok, _ = svc.PickAvoiding("", sticky, func(x *deepai.Account) bool { return x.ID == sticky })
	if !ok || a.ID == sticky {
		t.Fatalf("picked the sticky account after excluding it: %v", a)
	}
	svc.Release(a.ID)
}
