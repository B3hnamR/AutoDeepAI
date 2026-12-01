// Package guard is the gateway "admission and origin validation" layer: data-plane per-key rate limiting, admin password
// failure backoff, and CORS origin checks.
//
// This layer is memory-only (token buckets / in-flight counts / failure table), persisting nothing and touching no routing table or state
// file; the only external deps are internal/deepai key fingerprints and internal/httpx error bodies.
// So it can be tested and benchmarked without the gateway (see limiter_test.go / adminauth_test.go).
package guard

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"autodeepai/internal/core/model"
	"autodeepai/internal/platform/httpx"
)

// KeyID maps a key to a rate-limit bucket key.
//
// Use a fingerprint, not plaintext: the limiter is a long-resident map and need not keep full keys.
func KeyID(key string) string { return model.KeyFingerprint(key) }

// --- Data plane: per-key rate limiting ---
//
// Background: issued gateway keys previously only had two states, "valid / invalid". Any key could
// saturate the whole pool — accounts are finite and upstream quota is issued daily, so one runaway script suffices
// to 429 all callers together. Two gates are added, both off by default (0 = unlimited),
// so upgrades do not change behavior:
//
//   - token bucket rate limiting (requests per second + burst);
//   - per-key concurrency cap (in-flight requests).
//
// Both isolate by "key": one group / key being limited does not affect other keys.

// RateConfig is the rate limit active for a key (0 for any field = unlimited).
type RateConfig struct {
	RPS         float64 // token bucket rate (requests per second)
	Burst       int     // burst capacity
	Concurrency int     // per-key in-flight request cap
}

// Limiter is an in-process per-key rate limiter.
//
// Not persisted: rate windows are seconds long, resetting on restart is fine, and it avoids writing runtime state to disk.
type Limiter struct {
	mu       sync.Mutex
	buckets  map[string]*tokenBucket
	inflight map[string]int
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

const (
	// limiterMaxBuckets caps the bucket table: when exceeded, idle buckets are reclaimed before creating new ones.
	//
	// Buckets are indexed by key fingerprint; after key rotation / deletion old buckets are not referenced automatically, and without a cap
	// a long-running gateway keeps buckets for these "historical keys" in memory forever.
	limiterMaxBuckets = 512
	// limiterIdleTTL is the idle reclaim duration for buckets.
	//
	// Much longer than refilling takes: a bucket idle 30 minutes is already full, dropping it equals
	// "creating a fresh full bucket" and does not over-admit callers.
	limiterIdleTTL = 30 * time.Minute
)

// NewLimiter returns an unlimited limiter (buckets and in-flight table grow on demand).
func NewLimiter() *Limiter {
	return &Limiter{
		buckets:  map[string]*tokenBucket{},
		inflight: map[string]int{},
	}
}

// Allow does a token bucket check per rps/burst; rps <= 0 means unlimited.
//
// Returns retryAfter for the 429 Retry-After header (rounded up to seconds, at least 1s).
func (l *Limiter) Allow(id string, rps float64, burst int) (bool, time.Duration) {
	if rps <= 0 {
		return true, 0
	}
	if burst <= 0 {
		burst = int(rps)
		if burst < 2 {
			burst = 2
		}
	}

	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	b := l.buckets[id]
	if b == nil {
		// When full, reclaim idle buckets first (locked, see sweepLocked) so key rotation does not balloon memory.
		if len(l.buckets) >= limiterMaxBuckets {
			l.sweepLocked(now)
		}
		b = &tokenBucket{tokens: float64(burst), last: now}
		l.buckets[id] = b
	}
	// Refill tokens by elapsed time, capped at bucket capacity.
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * rps
		if b.tokens > float64(burst) {
			b.tokens = float64(burst)
		}
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	// Seconds still needed to accumulate one token.
	wait := time.Duration((1 - b.tokens) / rps * float64(time.Second))
	if wait < time.Second {
		wait = time.Second
	}
	return false, wait
}

// sweepLocked reclaims long-unused buckets (caller holds the lock).
//
// Buckets with in-flight requests are not reclaimed: their tokens/last still participate in concurrency checks.
func (l *Limiter) sweepLocked(now time.Time) {
	for id, b := range l.buckets {
		if now.Sub(b.last) <= limiterIdleTTL {
			continue
		}
		if _, busy := l.inflight[id]; busy {
			continue
		}
		delete(l.buckets, id)
	}
}

// acquire tries to take a concurrency slot; limit <= 0 means unlimited.
func (l *Limiter) acquire(id string, limit int) bool {
	if limit <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inflight[id] >= limit {
		return false
	}
	l.inflight[id]++
	return true
}

// release returns a concurrency slot.
func (l *Limiter) release(id string, limit int) {
	if limit <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inflight[id] <= 1 {
		delete(l.inflight, id)
		return
	}
	l.inflight[id]--
}

// Gate rate-limits a new request: token bucket first, then a concurrency slot.
//
// On pass it returns release (caller defers the return); on rejection ok=false,
// retryAfter is for the 429 Retry-After.
func (l *Limiter) Gate(id string, cfg RateConfig) (release func(), ok bool, retryAfter time.Duration) {
	if allowed, wait := l.Allow(id, cfg.RPS, cfg.Burst); !allowed {
		return nil, false, wait
	}
	if !l.acquire(id, cfg.Concurrency) {
		return nil, false, time.Second
	}
	limit := cfg.Concurrency
	return func() { l.release(id, limit) }, true, 0
}

// WriteRateLimited writes a 429 (OpenAI-compatible rate_limit_error).
func WriteRateLimited(w http.ResponseWriter, retryAfter time.Duration) {
	secs := int(retryAfter.Round(time.Second) / time.Second)
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	httpx.WriteErr(w, http.StatusTooManyRequests,
		"Too many requests (this API key hit the rate limit); retry in "+strconv.Itoa(secs)+" seconds", "rate_limit_error")
}
