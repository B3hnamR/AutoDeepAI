package poolsvc

import (
	"context"
	"errors"
	"testing"
	"time"
)

var errBoom = errors.New("boom")

func alwaysRetryable(error) bool { return true }

func TestDoSucceedsFirstTry(t *testing.T) {
	calls := 0
	err := retryDo(t.Context(), []time.Duration{time.Second}, nil, func(context.Context) error {
		calls++
		return nil
	})
	if err != nil || calls != 1 {
		t.Fatalf("err=%v calls=%d, want one success", err, calls)
	}
}

func TestDoRetriesThenSucceeds(t *testing.T) {
	calls := 0
	err := retryDo(t.Context(), []time.Duration{0, 0}, alwaysRetryable, func(context.Context) error {
		calls++
		if calls < 3 {
			return errBoom
		}
		return nil
	})
	if err != nil {
		t.Fatalf("the 3rd call should succeed, got %v", err)
	}
	if calls != 3 {
		t.Fatalf("call count = %d, want 3", calls)
	}
}

// A non-retryable error returns immediately, not waiting backoff.
func TestDoStopsOnNonRetryable(t *testing.T) {
	calls := 0
	start := time.Now()
	err := retryDo(t.Context(), []time.Duration{time.Hour}, func(error) bool { return false },
		func(context.Context) error {
			calls++
			return errBoom
		})
	if !errors.Is(err, errBoom) {
		t.Fatalf("error should pass through, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("call count = %d, want 1", calls)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("should not wait backoff, took %v", elapsed)
	}
}

// Exhausted backoff returns the last error.
func TestDoReturnsLastErrorAfterExhausted(t *testing.T) {
	calls := 0
	err := retryDo(t.Context(), []time.Duration{0, 0}, alwaysRetryable, func(context.Context) error {
		calls++
		return errBoom
	})
	if !errors.Is(err, errBoom) {
		t.Fatalf("should return the last error, got %v", err)
	}
	if calls != 3 {
		t.Fatalf("1 initial + 2 retries = 3, got %d", calls)
	}
}

// A canceled ctx makes no new attempt and returns the existing error.
//
// A 1-hour backoff avoids sleep races: after cancel the first attempt still runs,
// the following backoff is surely interrupted, making it deterministic.
func TestDoAbortsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	calls := 0
	err := retryDo(ctx, []time.Duration{time.Hour}, alwaysRetryable, func(context.Context) error {
		calls++
		return errBoom
	})
	if !errors.Is(err, errBoom) {
		t.Fatalf("cancel should return the existing error, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("no attempts after cancel, got %d", calls)
	}
}

// Empty delays means one attempt.
func TestDoSingleAttemptWithoutDelays(t *testing.T) {
	calls := 0
	err := retryDo(t.Context(), nil, alwaysRetryable, func(context.Context) error {
		calls++
		return errBoom
	})
	if !errors.Is(err, errBoom) || calls != 1 {
		t.Fatalf("err=%v calls=%d, want one attempt", err, calls)
	}
}
