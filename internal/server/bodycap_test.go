package server

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"autodeepai/internal/core/store"
	"autodeepai/internal/protocol/respstate"
)

// TestBodyCapReached covers the two handling modes of issue #7.
func TestBodyCapReached(t *testing.T) {
	base := store.Settings{}.Normalize()
	big := bytes.Repeat([]byte("x"), base.ContextBodyBytes+1)
	small := bytes.Repeat([]byte("x"), 1024)

	// warn (default): bodies over the cap pass through as usual; reqlog marks body_near_cap.
	if err := bodyCapReached(base, big); err != nil {
		t.Fatalf("warn mode must not reject, got %v", err)
	}

	reject := base
	reject.BodyCapMode = store.BodyCapReject
	if err := bodyCapReached(reject, small); err != nil {
		t.Fatalf("under the cap must not reject, got %v", err)
	}
	err := bodyCapReached(reject, big)
	if err == nil {
		t.Fatal("reject mode must refuse over-cap bodies")
	}
	var bce *bodyCapError
	if !errors.As(err, &bce) {
		t.Fatalf("error type should be *bodyCapError, got %T", err)
	}
	if bce.Bytes != len(big) || bce.Limit != base.ContextBodyBytes {
		t.Fatalf("the error should carry byte count and cap, got bytes=%d limit=%d", bce.Bytes, bce.Limit)
	}
	// The log status code must be 400: recording 502 mixes "caller request too large" with "proxy failure".
	if got := StatusOf(err); got != http.StatusBadRequest {
		t.Fatalf("StatusOf = %d, want 400", got)
	}
	if !strings.Contains(err.Error(), "issue #7") {
		t.Fatalf("the error text should mention issue #7, got %q", err.Error())
	}
}

// TestChatRejectsOversizedBodyWhenConfigured confirms reject mode end-to-end:
// the request is refused before account selection (upstream never called), returning 400 invalid_request_error.
func TestChatRejectsOversizedBodyWhenConfigured(t *testing.T) {
	var upstreamCalls atomic.Int32
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		http.Error(w, "must not be called", http.StatusInternalServerError)
	})
	s, key := newTestServer(t, u)

	// Set the cap to the smallest legal value and handling to reject.
	cap := store.MinContextBodyBytes
	reject := store.BodyCapReject
	s.Store.UpdateSettings(func(st *store.Settings) {
		st.ContextBodyBytes = cap
		st.BodyCapMode = reject
	})
	respstate.SetBodyLimit(cap)
	t.Cleanup(func() { respstate.SetBodyLimit(0) })

	padding := strings.Repeat("x", cap+1024)
	body := `{"model":"glm-5.3-flash","messages":[{"role":"user","content":"` + padding + `"}]}`
	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, body)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "invalid_request_error") {
		t.Fatalf("error type should be invalid_request_error, got %s", rec.Body.String())
	}
	if n := upstreamCalls.Load(); n != 0 {
		t.Fatalf("an over-cap body should be refused before account selection; upstream was called %d times", n)
	}
}
