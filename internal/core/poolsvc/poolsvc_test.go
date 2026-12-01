package poolsvc

import (
	"context"
	"testing"
	"time"

	"autodeepai/internal/core/store"
)

// TestCloseWaitsForProbes verifies Close waits for registered background persistence.
//
// White-box (uses quotaWG): this is the contract between "write memory then Save()" goroutines and
// process exit; the test must simulate a registered unfinished job.
func TestCloseWaitsForProbes(t *testing.T) {
	p := New(Config{})

	started := make(chan struct{})
	p.quotaWG.Add(1)
	go func() {
		defer p.quotaWG.Done()
		close(started)
		time.Sleep(100 * time.Millisecond)
	}()
	<-started

	begin := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p.Close(ctx)
	if elapsed := time.Since(begin); elapsed < 90*time.Millisecond {
		t.Fatalf("Close returned early (%s): background task not awaited", elapsed)
	}
}

// TestCloseInterruptsBackoff verifies Close interrupts re-probe backoff sleep.
//
// Backoff is up to 12 minutes; not interrupting drags shutdown to timeout.
func TestCloseInterruptsBackoff(t *testing.T) {
	p := New(Config{})
	p.quotaReprobeDelays = []time.Duration{time.Hour}
	p.ScheduleQuotaReprobe("acc-1")

	done := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		p.Close(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return in 2s: backoff sleep not interrupted by stop")
	}
}

// TestStickyExpired verifies expired bindings act unbound and get cleared.
func TestStickyExpired(t *testing.T) {
	p := New(Config{})
	p.sticky["sess"] = store.StickyBinding{AccountID: "acc-0", At: time.Now().Add(-2 * StickyTTL).Unix()}
	if got := p.StickyAccount("sess"); got != "" {
		t.Fatalf("expired binding should be invalid, got %q", got)
	}
	if p.Bindings() != 0 {
		t.Fatalf("expired binding should be cleared, %d remain", p.Bindings())
	}
}
