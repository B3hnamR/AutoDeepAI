// Bounded-concurrency batch execution.
//
// Six places "run a batch at fixed concurrency": batch registration, ledger rerun,
// quota probing, console inspection, proxy connectivity checks, email re-verification. Each hand-wrote
// jobs channel + WaitGroup with differing cancellation and result collection.
// Unified into For, concurrency cap, ctx cancel and index-based result fill have one implementation.
package poolsvc

import (
	"context"
	"sync"
)

// For runs fn(0)…fn(count-1) with at most workers concurrency.
//
// Semantics:
//   - workers<=0 is 1; workers>count collapses to count;
//   - no new tasks after ctx cancel; started tasks run to completion;
//   - when For returns all dispatched tasks are done; callers may safely read result slices;
//   - fn writes must land on its own index (or use separate sync) to avoid races.
func parallelFor(ctx context.Context, workers, count int, fn func(ctx context.Context, i int)) {
	if count <= 0 || fn == nil {
		return
	}
	if workers <= 0 {
		workers = 1
	}
	if workers > count {
		workers = count
	}
	// Dispatch none when already canceled.
	//
	// select in the dispatch loop is insufficient: ctx.Done() and jobs<-i may be ready together,
	// Go picks randomly, so a canceled ctx still runs some tasks.
	if ctx.Err() != nil {
		return
	}

	jobs := make(chan int)
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := range jobs {
				fn(ctx, i)
			}
		}()
	}

	for i := 0; i < count; i++ {
		select {
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return
		case jobs <- i:
		}
	}
	close(jobs)
	wg.Wait()
}
