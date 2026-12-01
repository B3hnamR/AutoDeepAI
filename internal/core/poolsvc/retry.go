// Backoff retry based on "transient error" judgment.
//
// Several "retry on failure" paths exist (/theos liveness, enrollment quota probe,
// proxy connectivity check). They share one criterion (deepai.IsTransient) but each
// hand-wrote a backoff loop and was easily missed. Unified, the
// "how many retries, how long each, what not to retry" has one definition.
package poolsvc

import (
	"context"
	"time"
)

// retryClassifier reports whether an error is worth retrying.
type retryClassifier func(error) bool

// Do runs fn; on failure deemed retryable, backs off through delays and retries.
//
// Semantics:
//   - empty delays means one attempt;
//   - a first failure judged non-retryable returns immediately;
//   - ctx is passed into fn so each attempt can set its own timeout;
//   - ctx expiry during backoff returns the last error (no new attempt).
//
// nil means one attempt succeeded.
func retryDo(ctx context.Context, delays []time.Duration, retryable retryClassifier, fn func(context.Context) error) error {
	var lastErr error
	for attempt := 0; ; attempt++ {
		if attempt > 0 && !sleep(ctx, delays[attempt-1]) {
			return lastErr
		}
		err := fn(ctx)
		if err == nil {
			return nil
		}
		lastErr = err
		if retryable != nil && !retryable(err) {
			return err
		}
		if attempt >= len(delays) {
			return lastErr
		}
	}
}

// sleep waits d, returning false on ctx expiry.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
