package proxy

import (
	"testing"
	"time"
)

// TestHealthCooldownBacksOff locks in "exponential backoff on failures + cap":
// one failure 30s, two 60s, four 240s, no growth past the cap.
func TestHealthCooldownBacksOff(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	h := NewHealth()
	h.Now = func() time.Time { return now }

	if h.Cooling("p1") {
		t.Fatal("an egress with no failure should not cool")
	}
	steps := []struct {
		want int
		step time.Duration
	}{
		{1, 30 * time.Second},
		{2, 60 * time.Second},
		{3, 120 * time.Second},
	}
	for _, c := range steps {
		h.Report("p1", false)
		if got := h.Fails("p1"); got != c.want {
			t.Fatalf("consecutive failures = %d, want %d", got, c.want)
		}
		if !h.Cooling("p1") {
			t.Fatalf("should cool after failure %d", c.want)
		}
		// One millisecond short is still cooling; the full span expires it.
		now = now.Add(c.step - time.Millisecond)
		if !h.Cooling("p1") {
			t.Fatalf("failure %d: cooldown ended early (%v)", c.want, c.step)
		}
		now = now.Add(time.Millisecond)
		if h.Cooling("p1") {
			t.Fatalf("failure %d: cooldown did not end after %v", c.want, c.step)
		}
	}

	// Backoff cap: even 20 failures never exceed Max.
	for i := 0; i < 20; i++ {
		h.Report("p1", false)
	}
	h.Report("p1", false)
	now = now.Add(defaultHealthMax - time.Millisecond)
	if !h.Cooling("p1") {
		t.Fatal("cooldown should cap at 10m")
	}
	now = now.Add(time.Millisecond)
	if h.Cooling("p1") {
		t.Fatal("cooldown ends past Max")
	}
}

// TestHealthSuccessResets locks in "one success resets": failing again right after success
// returns to the shortest tier instead of doubling from the old count.
func TestHealthSuccessResets(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	h := NewHealth()
	h.Now = func() time.Time { return now }

	h.Report("p", false)
	h.Report("p", false)
	h.Report("p", false)
	if got := h.Fails("p"); got != 3 {
		t.Fatalf("consecutive failures = %d, want 3", got)
	}
	h.Report("p", true)
	if got := h.Fails("p"); got != 0 {
		t.Fatalf("success should reset, got %d", got)
	}
	if h.Cooling("p") {
		t.Fatal("no cooldown after success")
	}
	h.Report("p", false)
	now = now.Add(defaultHealthBase)
	if h.Cooling("p") {
		t.Fatal("the first failure after reset should cooldown Base only")
	}
}

// TestHealthIsolatesKeys locks in "separate by proxy string": same host, different credentials do not interact,
// empty key (direct) is not tracked.
func TestHealthIsolatesKeys(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	h := NewHealth()
	h.Now = func() time.Time { return now }

	h.Report("http://u1:pw@host:1", false)
	if h.Cooling("http://u2:pw@host:1") {
		t.Fatal("different-credential egresses should not share cooldown")
	}
	if h.Cooling("") {
		t.Fatal("empty key (direct) should not cool")
	}
	h.Report("", false)
	if h.CoolingCount() != 1 {
		t.Fatalf("cooling egress count = %d, want 1", h.CoolingCount())
	}
}

// TestHealthNilSafe locks in "no panic when unconfigured": server fields may be nil.
func TestHealthNilSafe(t *testing.T) {
	var h *Health
	h.Report("p", false)
	if h.Cooling("p") || h.Fails("p") != 0 || h.CoolingCount() != 0 {
		t.Fatal("nil ledger should return zeros")
	}
}
