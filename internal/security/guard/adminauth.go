package guard

import (
	"net"
	"strings"
	"sync"
	"time"
)

// --- Admin surface: password brute-force protection ---
//
// The admin password is the only defense for the console and server state, and /login is public. Previously
// withAdminAuth only did a constant-time compare with no cost on failure — the LAN could guess without limit.
//
// Policy (by source IP):
//   - the first free failures return 401 as usual;
//   - after that, exponential backoff (base×2^n, capped at max), returning 429 + Retry-After during backoff;
//   - one success resets it;
//   - when the table hits its cap, drop expired entries so forged sources cannot blow up memory.

const (
	// FreeAttempts is the consecutive failures allowed before backoff.
	FreeAttempts = 5
	// backoffBase is the first backoff duration (Server injects the setting into policy.Base).
	backoffBase = time.Second
	// backoffMax is the backoff cap: too long locks ops out too.
	backoffMax = 30 * time.Second
	// adminGuardMaxEntries is the table cap; expired entries are pruned first when exceeded.
	adminGuardMaxEntries = 4096
)

// BackoffPolicy is the backoff policy (injected by server from settings/tests; zero uses defaults).
type BackoffPolicy struct {
	Free int           // consecutive failures before backoff (<=0 uses FreeAttempts)
	Base time.Duration // first backoff duration (<=0 uses backoffBase)
	Max  time.Duration // backoff cap (<=0 uses backoffMax)
}

// DefaultBackoffPolicy returns the default policy.
func DefaultBackoffPolicy() BackoffPolicy {
	return BackoffPolicy{Free: FreeAttempts, Base: backoffBase, Max: backoffMax}
}

func (p BackoffPolicy) normalized() BackoffPolicy {
	if p.Free <= 0 {
		p.Free = FreeAttempts
	}
	if p.Base <= 0 {
		p.Base = backoffBase
	}
	if p.Max <= 0 {
		p.Max = backoffMax
	}
	return p
}

// adminGuardEntry is one source IP failure count and backoff deadline.
type adminGuardEntry struct {
	fails int
	until time.Time
}

// AdminGuard records admin password failures.
type AdminGuard struct {
	mu      sync.Mutex
	entries map[string]*adminGuardEntry
}

// NewAdminGuard returns an empty failure table.
func NewAdminGuard() *AdminGuard {
	return &AdminGuard{entries: map[string]*adminGuardEntry{}}
}

// ClientIP extracts the source IP (without port); returns the raw string on parse failure.
func ClientIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return strings.TrimSpace(remoteAddr)
	}
	return host
}

// Blocked reports whether the source is in backoff with the remaining duration.
func (g *AdminGuard) Blocked(ip string, now time.Time) (time.Duration, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.entries[ip]
	if e == nil || e.until.IsZero() {
		return 0, false
	}
	if now.Before(e.until) {
		return e.until.Sub(now), true
	}
	return 0, false
}

// Failure records a failure and returns the backoff duration chosen (0 means not yet backing off).
func (g *AdminGuard) Failure(ip string, now time.Time, policy BackoffPolicy) time.Duration {
	policy = policy.normalized()
	g.mu.Lock()
	defer g.mu.Unlock()

	if len(g.entries) >= adminGuardMaxEntries {
		g.pruneLocked(now)
	}
	e := g.entries[ip]
	if e == nil {
		e = &adminGuardEntry{}
		g.entries[ip] = e
	}
	e.fails++
	if e.fails <= policy.Free {
		return 0
	}
	// First backoff is base, doubling each time.
	shift := e.fails - policy.Free - 1
	backoff := policy.Base
	for i := 0; i < shift && backoff < policy.Max; i++ {
		backoff *= 2
	}
	if backoff > policy.Max {
		backoff = policy.Max
	}
	e.until = now.Add(backoff)
	return backoff
}

// Success clears the source failure record.
func (g *AdminGuard) Success(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.entries, ip)
}

// pruneLocked drops entries past their backoff and now meaningless (caller holds the lock).
func (g *AdminGuard) pruneLocked(now time.Time) {
	for ip, e := range g.entries {
		if e.until.IsZero() || now.After(e.until) {
			delete(g.entries, ip)
		}
	}
}
