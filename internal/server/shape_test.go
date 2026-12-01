package server

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"autodeepai/internal/core/poolsvc"
	"time"

	"autodeepai/internal/core/store"
)

// TestShapeCacheTTLAndLimit covers shape-memory expiry and the entry cap.
func TestShapeCacheTTLAndLimit(t *testing.T) {
	s := &Server{Pool: poolsvc.New(poolsvc.Config{})}
	if s.shapeNeeded("k1") {
		t.Fatal("should not hit before marking")
	}
	s.markShapeNeeded("k1")
	if !s.shapeNeeded("k1") {
		t.Fatal("should hit after marking")
	}
	// Expiry: rewind the deadline into the past.
	s.shape.mu.Lock()
	s.shape.need[shapeCacheKey("k1")] = pastTime()
	s.shape.mu.Unlock()
	if s.shapeNeeded("k1") {
		t.Fatal("expired entries must not hit")
	}

	// Still usable past the cap (stale entries are cleaned / rebuilt internally).
	for i := 0; i < presetShapeMax+10; i++ {
		s.markShapeNeeded("key-" + strings.Repeat("x", i%7) + string(rune('a'+i%26)) + strconv.Itoa(i))
	}
	s.markShapeNeeded("last")
	if !s.shapeNeeded("last") {
		t.Fatal("the newest entry should still hit past the cap")
	}
	if shapeCacheKey("") != "" {
		t.Fatal("empty key must not produce a hash")
	}
}

func pastTime() (t time.Time) { return time.Now().Add(-time.Minute) }

// TestPresetDesktopShapeSkipsRejectedRoundTrip pins P1:
// the first request goes "400 => shape-augmented retry"; afterwards requests prepend system before the
// first send, never repeating a doomed upstream request.
func TestPresetDesktopShapeSkipsRejectedRoundTrip(t *testing.T) {
	var mu sync.Mutex
	var attemptsWithoutSystem []bool
	var calls atomic.Int64
	// The handler must read "the just-recorded body": newUpstream reads r.Body before handing to the handler,
	// so read from u.last here instead of r.Body again (that would yield an empty body).
	var u *upstream
	u = newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/theos") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"enabled":true,"lane_version":5}`)
			return
		}
		payload := u.last(t).Payload
		hasSystem := false
		if msgs, ok := payload["messages"].([]any); ok {
			for _, m := range msgs {
				if mm, ok := m.(map[string]any); ok && mm["role"] == "system" {
					hasSystem = true
				}
			}
		}
		calls.Add(1)
		mu.Lock()
		attemptsWithoutSystem = append(attemptsWithoutSystem, !hasSystem)
		mu.Unlock()
		if !hasSystem {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"This request cannot be accepted.",`+
				`"type":"invalid_request_error","code":"invalid_request_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	})
	s, key := newTestServer(t, u)
	s.Store.UpdateSettings(func(st *store.Settings) { st.PresetDesktopShape = true })

	body := `{"model":"m","stream":false,"messages":[{"role":"user","content":"hi"}]}`

	// First request: learns "shape needed", 2 upstream calls in total (1 rejected + 1 retry).
	if rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, body); rec.Code != http.StatusOK {
		t.Fatalf("first request should be 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if calls.Load() != 2 {
		t.Fatalf("first request should make 2 upstream calls, got %d", calls.Load())
	}

	// Second request: system preset, only 1 upstream call, carrying system.
	before := calls.Load()
	if rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, body); rec.Code != http.StatusOK {
		t.Fatalf("second request should be 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if calls.Load() != before+1 {
		t.Fatalf("second request should make only 1 upstream call, got %d more", calls.Load()-before)
	}
	mu.Lock()
	last := attemptsWithoutSystem[len(attemptsWithoutSystem)-1]
	mu.Unlock()
	if last {
		t.Fatal("the second request should carry system on its first send")
	}
}

// TestPresetDesktopShapeDisabledByDefault: with the switch off nothing is preset; the learning path still applies.
func TestPresetDesktopShapeDisabledByDefault(t *testing.T) {
	var calls atomic.Int64
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/theos") {
			_, _ = io.WriteString(w, `{"enabled":true,"lane_version":5}`)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	})
	s, key := newTestServer(t, u)

	body := `{"model":"m","stream":false,"messages":[{"role":"user","content":"hi"}]}`
	for i := 0; i < 2; i++ {
		if rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, body); rec.Code != http.StatusOK {
			t.Fatalf("should be 200, got %d", rec.Code)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("with the switch off each request should make exactly 1 upstream call, got %d", got)
	}
}
