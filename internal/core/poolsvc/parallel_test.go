package poolsvc

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestForRunsEveryIndexOnce(t *testing.T) {
	const count = 50
	seen := make([]int32, count)
	parallelFor(t.Context(), 4, count, func(_ context.Context, i int) {
		atomic.AddInt32(&seen[i], 1)
	})
	for i, n := range seen {
		if n != 1 {
			t.Fatalf("index %d ran %d times, want 1", i, n)
		}
	}
}

// Concurrency cap must hold: an atomic counter records peak simultaneous tasks.
func TestForRespectsConcurrencyLimit(t *testing.T) {
	const limit, count = 3, 36
	var cur, peak int32
	parallelFor(t.Context(), limit, count, func(context.Context, int) {
		n := atomic.AddInt32(&cur, 1)
		for {
			p := atomic.LoadInt32(&peak)
			if n <= p || atomic.CompareAndSwapInt32(&peak, p, n) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		atomic.AddInt32(&cur, -1)
	})
	if peak > limit {
		t.Fatalf("concurrency peak %d over cap %d", peak, limit)
	}
	if peak < 2 {
		t.Fatalf("concurrency peak only %d, not truly parallel", peak)
	}
}

// A canceled ctx dispatches nothing.
func TestForSkipsEverythingWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	var calls int32
	parallelFor(ctx, 4, 20, func(context.Context, int) {
		atomic.AddInt32(&calls, 1)
	})
	if calls != 0 {
		t.Fatalf("ctx canceled, no task should run, got %d", calls)
	}
}

// Edges: count<=0 / workers<=0 should not panic.
func TestForEdgeCases(t *testing.T) {
	parallelFor(t.Context(), 4, 0, func(context.Context, int) { t.Fatal("should not run") })
	parallelFor(t.Context(), 0, 3, func(context.Context, int) {})
}
