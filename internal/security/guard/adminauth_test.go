package guard

import (
	"testing"
	"time"
)

// TestAdminGuardBackoff locks in the backoff curve: the first Free are just 401, then base×2^n increasing
// and capped at Max; one success resets.
func TestAdminGuardBackoff(t *testing.T) {
	g := NewAdminGuard()
	now := time.Now()
	p := BackoffPolicy{Free: 2, Base: 10 * time.Millisecond, Max: 100 * time.Millisecond}

	for i := 0; i < p.Free; i++ {
		if d := g.Failure("1.2.3.4", now, p); d != 0 {
			t.Fatalf("failure %d should not back off, got %s", i+1, d)
		}
	}
	if d := g.Failure("1.2.3.4", now, p); d != 10*time.Millisecond {
		t.Fatalf("first backoff should be base (10ms), got %s", d)
	}
	if delay, blocked := g.Blocked("1.2.3.4", now); !blocked || delay != 10*time.Millisecond {
		t.Fatalf("should be blocked during backoff (10ms), got %s / %v", delay, blocked)
	}
	if d := g.Failure("1.2.3.4", now, p); d != 20*time.Millisecond {
		t.Fatalf("second backoff should double to 20ms, got %s", d)
	}
	// Keep doubling and cap.
	for _, want := range []time.Duration{40 * time.Millisecond, 80 * time.Millisecond, 100 * time.Millisecond, 100 * time.Millisecond} {
		if d := g.Failure("1.2.3.4", now, p); d != want {
			t.Fatalf("backoff should cap at %s, got %s", want, d)
		}
	}
	// No block once backoff expires.
	if _, blocked := g.Blocked("1.2.3.4", now.Add(200*time.Millisecond)); blocked {
		t.Fatal("no block after backoff expires")
	}
	// Success resets: another failure is just a normal one.
	g.Success("1.2.3.4")
	if _, blocked := g.Blocked("1.2.3.4", now); blocked {
		t.Fatal("success should reset")
	}
	if d := g.Failure("1.2.3.4", now, p); d != 0 {
		t.Fatalf("one failure after reset should not back off, got %s", d)
	}
}

// TestAdminGuardPerIPIsolation verifies backoff isolates by source.
func TestAdminGuardPerIPIsolation(t *testing.T) {
	g := NewAdminGuard()
	now := time.Now()
	p := BackoffPolicy{Free: 1, Base: time.Second, Max: time.Second}

	g.Failure("10.0.0.9", now, p)
	g.Failure("10.0.0.9", now, p)
	if _, blocked := g.Blocked("10.0.0.9", now); !blocked {
		t.Fatal("the attacking source should be backing off")
	}
	if _, blocked := g.Blocked("127.0.0.1", now); blocked {
		t.Fatal("other sources should not be affected")
	}
}

// TestClientIP verifies source parsing: strip port, return raw on parse failure.
func TestClientIP(t *testing.T) {
	cases := map[string]string{
		"127.0.0.1:34567": "127.0.0.1",
		"[::1]:8080":      "::1",
		"10.0.0.9":        "10.0.0.9",
		"  10.0.0.9  ":    "10.0.0.9",
	}
	for in, want := range cases {
		if got := ClientIP(in); got != want {
			t.Fatalf("ClientIP(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestBackoffPolicyDefaults verifies zeros use the default policy (others still apply when server injects only Base).
func TestBackoffPolicyDefaults(t *testing.T) {
	p := BackoffPolicy{Base: 200 * time.Millisecond}.normalized()
	if p.Free != FreeAttempts || p.Max != backoffMax || p.Base != 200*time.Millisecond {
		t.Fatalf("normalized result mismatch: %+v", p)
	}
	if d := DefaultBackoffPolicy(); d.Free != FreeAttempts || d.Base != backoffBase || d.Max != backoffMax {
		t.Fatalf("default policy mismatch: %+v", d)
	}
}
