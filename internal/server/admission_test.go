package server

import (
	"io"
	"net/http"
	"testing"
	"time"
)

// When all slots are busy, queue briefly instead of returning 429 right away (docs/performance.md §14:
// with 14 accounts / 28 concurrency only 48-70% succeeded; instant rejection was one root cause).
func TestAllBusyQueuesInsteadOfRejecting(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, okChatResponse)
	})
	s, key := newTestServer(t, u)
	s.admissionWait = 2 * time.Second

	// Occupy all in-flight slots of the single account.
	if !s.Pool.Acquire("acc-1") || !s.Pool.Acquire("acc-1") {
		t.Fatal("failed to pre-occupy slots")
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		s.Pool.Release("acc-1")
	}()

	begin := time.Now()
	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, chatProbeBody)
	elapsed := time.Since(begin)
	if rec.Code != http.StatusOK {
		t.Fatalf("should succeed once a slot frees up, got %d: %s", rec.Code, rec.Body.String())
	}
	if elapsed < 100*time.Millisecond {
		t.Fatalf("should have queued, not succeeded \"just barely\" immediately (took %v)", elapsed)
	}
}

// Queueing has a cap: with no slot ever freed, return 429 (retryable backpressure) instead of hanging the caller.
func TestAllBusyRejectsAfterAdmissionWait(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, okChatResponse)
	})
	s, key := newTestServer(t, u)
	s.admissionWait = 120 * time.Millisecond
	if !s.Pool.Acquire("acc-1") || !s.Pool.Acquire("acc-1") {
		t.Fatal("failed to pre-occupy slots")
	}

	begin := time.Now()
	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, chatProbeBody)
	elapsed := time.Since(begin)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("want 429, got %d: %s", rec.Code, rec.Body.String())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("queueing must be bounded, took %v", elapsed)
	}
}
