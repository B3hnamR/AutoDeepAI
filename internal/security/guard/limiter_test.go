package guard

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestTokenBucketRefill verifies tokens refill over time (not permanently blocked).
func TestTokenBucketRefill(t *testing.T) {
	l := NewLimiter()
	if ok, _ := l.Allow("k", 20, 1); !ok {
		t.Fatal("the bucket should start with one token")
	}
	if ok, _ := l.Allow("k", 20, 1); ok {
		t.Fatal("reject immediately once tokens are exhausted")
	}
	// At 20 rps about 50ms refills one token; leave margin.
	time.Sleep(120 * time.Millisecond)
	if ok, _ := l.Allow("k", 20, 1); !ok {
		t.Fatal("tokens should refill at the rate after waiting")
	}
}

// TestGateConcurrency verifies the per-key concurrency gate and slot return.
func TestGateConcurrency(t *testing.T) {
	l := NewLimiter()
	cfg := RateConfig{Concurrency: 1}

	release, ok, _ := l.Gate("a", cfg)
	if !ok {
		t.Fatal("the first request should get the concurrency slot")
	}
	if _, ok, _ := l.Gate("a", cfg); ok {
		t.Fatal("a second concurrent request on the same key should be rejected")
	}
	// Different keys do not affect each other.
	releaseB, okB, _ := l.Gate("b", cfg)
	if !okB {
		t.Fatal("different keys should not share a concurrency slot")
	}
	release()
	releaseB()
	if _, ok, _ := l.Gate("a", cfg); !ok {
		t.Fatal("the slot is obtainable again after release")
	}
}

// TestGateRateLimited verifies 429 semantics: Retry-After at least 1 second, body
// an OpenAI-compatible rate_limit_error.
func TestGateRateLimited(t *testing.T) {
	l := NewLimiter()
	cfg := RateConfig{RPS: 1, Burst: 1}
	if _, ok, _ := l.Gate("k", cfg); !ok {
		t.Fatal("the first request should pass")
	}
	if _, ok, retryAfter := l.Gate("k", cfg); ok {
		t.Fatal("rate limit immediately once burst is used")
	} else if retryAfter < time.Second {
		t.Fatalf("Retry-After should be at least 1s, got %s", retryAfter)
	}

	w := httptest.NewRecorder()
	WriteRateLimited(w, time.Second)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", w.Code)
	}
	if ra := w.Header().Get("Retry-After"); ra != "1" {
		t.Fatalf("Retry-After = %q, want 1", ra)
	}
	if body := w.Body.String(); !strings.Contains(body, "rate_limit_error") {
		t.Fatalf("body should be rate_limit_error: %s", body)
	}
}

// TestTokenBucketSweepsIdleEntries covers bucket reclaim: old buckets must not linger after rotation.
//
// Buckets are keyed by fingerprint and key deletion / rotation does not notify the limiter. Without reclaim, a long-running
// gateway grows memory linearly with key history (a few hundred bytes each; small but never shrinking).
func TestTokenBucketSweepsIdleEntries(t *testing.T) {
	l := NewLimiter()

	// Fill a table of idle buckets: push last past the TTL to avoid waiting 30 minutes in tests.
	for i := 0; i < limiterMaxBuckets; i++ {
		id := "old-" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		l.Allow(id, 1, 1)
	}
	l.mu.Lock()
	for _, b := range l.buckets {
		b.last = time.Now().Add(-2 * limiterIdleTTL)
	}
	l.mu.Unlock()

	// Creating one more bucket triggers reclaim.
	if ok, _ := l.Allow("fresh", 1, 1); !ok {
		t.Fatal("a new key should rate-limit normally")
	}
	l.mu.Lock()
	n := len(l.buckets)
	_, kept := l.buckets["fresh"]
	l.mu.Unlock()

	if n > limiterMaxBuckets {
		t.Fatalf("bucket table not reclaimed: %d (cap %d)", n, limiterMaxBuckets)
	}
	if !kept {
		t.Fatal("the new bucket should not be reclaimed")
	}

	// Buckets with in-flight requests are not reclaimed: their tokens/last still participate in concurrency checks.
	l.mu.Lock()
	l.buckets["busy"] = &tokenBucket{tokens: 1, last: time.Now().Add(-2 * limiterIdleTTL)}
	l.mu.Unlock()
	l.acquire("busy", 1)
	for i := 0; i < limiterMaxBuckets; i++ {
		l.Allow("fill-"+string(rune('a'+i%26))+string(rune('a'+i/26)), 1, 1)
	}
	l.mu.Lock()
	_, stillThere := l.buckets["busy"]
	l.mu.Unlock()
	l.release("busy", 1)
	if !stillThere {
		t.Fatal("a bucket with in-flight requests should not be reclaimed")
	}
}
