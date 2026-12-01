package server

import (
	"errors"
	"io"
	"sync"
	"testing"

	"autodeepai/internal/core/poolsvc"
	"autodeepai/internal/core/store"
	"time"
)

// slowBody is a ReadCloser that can be fed bytes at the test's pace.
//
// Channels instead of time.Sleep: the test proves "no data within X ms times out",
// letting Read block on the channel itself while idleTimeoutBody does the timing.
type slowBody struct {
	ch     chan []byte
	once   sync.Once
	closed chan struct{}
}

func newSlowBody() *slowBody {
	return &slowBody{ch: make(chan []byte, 4), closed: make(chan struct{})}
}

func (b *slowBody) Read(p []byte) (int, error) {
	select {
	case data, ok := <-b.ch:
		if !ok {
			return 0, io.EOF
		}
		return copy(p, data), nil
	case <-b.closed:
		return 0, errors.New("closed")
	}
}

func (b *slowBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

// readAsync reads once in the background and returns the result over a channel (Read blocks until timeout).
func readAsync(body io.Reader) <-chan error {
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 8)
		_, err := body.Read(buf)
		done <- err
	}()
	return done
}

// TestIdleTimeoutAllowsSlowFirstByte locks in "non-streaming long thinking is not treated as idle":
// a first byte past the inter-frame idle budget but still within the first-byte budget must be allowed.
func TestIdleTimeoutAllowsSlowFirstByte(t *testing.T) {
	src := newSlowBody()
	body := newIdleTimeoutBody(src, 20*time.Millisecond, 300*time.Millisecond)
	defer body.Close()

	// 80ms > idle(20ms) but < first(300ms): this used to be killed.
	time.Sleep(80 * time.Millisecond)
	src.ch <- []byte("a")

	select {
	case err := <-readAsync(body):
		if err != nil {
			t.Fatalf("first byte within the first-byte budget must not time out: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("first-byte read is stuck")
	}
}

// TestIdleTimeoutAfterFirstByte locks in "after the first byte, switch back to the inter-frame idle budget":
// silence after the first byte exceeding idle must be terminated.
func TestIdleTimeoutAfterFirstByte(t *testing.T) {
	src := newSlowBody()
	body := newIdleTimeoutBody(src, 20*time.Millisecond, 500*time.Millisecond)
	defer body.Close()

	src.ch <- []byte("a")
	if err := <-readAsync(body); err != nil {
		t.Fatalf("the first byte must not time out: %v", err)
	}

	select {
	case err := <-readAsync(body):
		if !errors.Is(err, errUpstreamIdle) {
			t.Fatalf("inter-frame silence should report errUpstreamIdle, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("inter-frame idle did not trigger a timeout")
	}
}

// TestIdleTimeoutFirstByteBudget locks in "first-byte budget exhausted": upstream never sends even a first byte.
func TestIdleTimeoutFirstByteBudget(t *testing.T) {
	src := newSlowBody()
	body := newIdleTimeoutBody(src, 20*time.Millisecond, 30*time.Millisecond)
	defer body.Close()

	select {
	case err := <-readAsync(body):
		if !errors.Is(err, errUpstreamIdle) {
			t.Fatalf("first byte over budget should report errUpstreamIdle, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("first-byte budget did not trigger a timeout")
	}
}

// TestHoldResponseBodyBudgets locks in "streaming and non-streaming use different first-byte budgets".
func TestHoldResponseBodyBudgets(t *testing.T) {
	s := &Server{Pool: poolsvc.New(poolsvc.Config{})}
	rt := store.Settings{}.RuntimeView() // Normalize fills in the default budgets

	streamBody := s.holdResponseBody(newSlowBody(), "acct", true, rt)
	defer streamBody.Close()
	if b, ok := streamBody.(*idleTimeoutBody); !ok {
		t.Fatalf("should return idleTimeoutBody, got %T", streamBody)
	} else if b.first != rt.StreamIdle {
		t.Fatalf("streaming first-byte budget = %v, want %v", b.first, rt.StreamIdle)
	}

	blockBody := s.holdResponseBody(newSlowBody(), "acct", false, rt)
	defer blockBody.Close()
	if b, ok := blockBody.(*idleTimeoutBody); !ok {
		t.Fatalf("should return idleTimeoutBody, got %T", blockBody)
	} else if b.first != rt.FirstByte {
		t.Fatalf("non-streaming first-byte budget = %v, want %v", b.first, rt.FirstByte)
	} else if b.idle != rt.StreamIdle {
		t.Fatalf("non-streaming inter-frame budget = %v, want %v", b.idle, rt.StreamIdle)
	}
}
