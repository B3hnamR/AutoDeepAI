package server

import (
	"errors"
	"io"
	"sync"
	"time"

	"autodeepai/internal/core/store"
)

// upstreamIdleTimeout is how long the upstream response may go without new data before the connection is judged dead.
//
// Why it is needed: a streaming response's account slot (inflight) is only released when the Body closes, and streams can run for minutes. If the upstream stalls after the first frame, the old implementation relied only on r.Context() -
// waiting forever while the client stays connected, with the slot and connection held indefinitely and no log telling whether it
// is "stuck" or "still generating".
//
// The 120s basis: inference p50 is about 1.1s with a 10s-scale tail; deep-thinking models may take
// a dozen-plus seconds for the first frame. Zero bytes within 120s almost certainly means a dead connection or silent upstream packet loss.
//
// It is now only the **default**: at runtime settings.stream_idle_sec is used (range 10-600),
// read per request by holdResponseBody.
const upstreamIdleTimeout = store.DefaultStreamIdle * time.Second

// upstreamFirstByteTimeout is the budget for waiting for the first byte of a **non-streaming** response.
//
// The two production 502s on 2026-11-13 (125.7s / 131.1s, both /v1/responses non-streaming) were falsely killed by the 120s above: a non-streaming long thinking phase can legitimately exceed two minutes before the first byte,
// while the request's own budget is request_timeout (default 600s). Separating "waiting for the first byte" from
// "inter-frame idle": wait up to 300s for the first byte, then still apply the 120s death verdict.
//
// Streaming keeps 120s unchanged: if SSE cannot even produce a first frame within 120s, the slot is better released.
//
// Like the idle above, this is now only the default: settings.first_byte_sec is used at runtime.
const upstreamFirstByteTimeout = store.DefaultFirstByte * time.Second

// errUpstreamIdle is the error reported upward after an idle timeout.
//
// It is a distinct value so callers log the request as upstream_error instead of "read EOF", making the console's last_err show at a glance that the gateway ended it deliberately.
var errUpstreamIdle = errors.New("upstream response idle timeout (" + upstreamIdleTimeout.String() + " with no data)")

// idleTimeoutBody closes the underlying Body when no successful read happens within d.
//
// Closing the underlying Body is currently the only reliable interruption: net/http's response body exposes no
// SetReadDeadline, and the transport itself interrupts in-flight reads with "cancel ctx -> Close Body",
// so concurrent Close with Read is a supported pattern.
type idleTimeoutBody struct {
	rc io.ReadCloser
	// idle is the inter-frame idle budget after the first byte; first is the first-byte budget.
	idle  time.Duration
	first time.Duration
	timer *time.Timer

	mu       sync.Mutex
	closed   bool
	timedOut bool
}

// newIdleTimeoutBody wraps an idle-timeout layer; returns rc unchanged when idle <= 0.
//
// first is the first-byte budget (<=0 uses idle): non-stream requests use it to avoid "long thinking being treated as idle"; streams can just pass idle. After the first byte arrives, everything switches back to idle.
func newIdleTimeoutBody(rc io.ReadCloser, idle, first time.Duration) io.ReadCloser {
	if rc == nil || idle <= 0 {
		return rc
	}
	if first <= 0 {
		first = idle
	}
	b := &idleTimeoutBody{rc: rc, idle: idle, first: first}
	b.timer = time.AfterFunc(first, b.onIdle)
	return b
}

// onIdle is fired by the timer: it marks the timeout and closes the underlying connection so a blocked Read returns immediately.
func (b *idleTimeoutBody) onIdle() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.timedOut = true
	b.mu.Unlock()
	_ = b.rc.Close()
}

func (b *idleTimeoutBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		// After the first byte, switch from first back to idle; once the timeout fired the connection is already closed and is not revived.
		b.mu.Lock()
		if !b.closed && !b.timedOut {
			b.timer.Reset(b.idle)
		}
		b.mu.Unlock()
	}
	if err != nil {
		b.mu.Lock()
		timedOut := b.timedOut
		b.mu.Unlock()
		if timedOut {
			return n, errUpstreamIdle
		}
	}
	return n, err
}

func (b *idleTimeoutBody) Close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.timer.Stop()
	return b.rc.Close()
}

// TimedOut reports whether this read was ended by an idle timeout.
func (b *idleTimeoutBody) TimedOut() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.timedOut
}
