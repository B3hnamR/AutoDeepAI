package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"autodeepai/internal/upstream/deepai"
)

// inflightCount reads the current in-flight account slot count (test only).
func inflightCount(s *Server) int { return s.Pool.InFlight() }

// TestShapeFallbackRetryKeepsIdleTimeoutGuard covers the "request body shape fallback" 2xx return path.
//
// Both 2xx paths (normal response / fallback retry) must wrap the same two layers: idle timeout + returning the
// account slot. Historically the fallback path only wrapped releaseBody; when the upstream hung after the first frame,
// the slot and connection stayed held until the client disconnected — exactly the pitfall described in idle.go, just a missed branch.
func TestShapeFallbackRetryKeepsIdleTimeoutGuard(t *testing.T) {
	var chatCalls atomic.Int32
	rejected := `{"error":{"message":"This request is not one DeepAI Code sends.","code":"invalid_request_error"}}`
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		// ModelURL prepends the /deepai_code prefix; compare against the full path here.
		if r.URL.Path != "/deepai_code"+deepai.PathChat {
			http.NotFound(w, r)
			return
		}
		if chatCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, rejected)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	})
	s, _ := newTestServer(t, u)

	body, err := json.Marshal(map[string]any{
		"model":    "glm-5.3-flash",
		"stream":   false,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	resp, acct, err := s.openModel(context.Background(), deepai.PathChat, body, "", "", "", false, false)
	if err != nil {
		t.Fatalf("openModel: %v", err)
	}
	if acct == nil {
		t.Fatal("the success path should return an account")
	}
	if got := chatCalls.Load(); got != 2 {
		t.Fatalf("shape fallback should retry once, got %d chat calls", got)
	}
	if _, ok := resp.Body.(*idleTimeoutBody); !ok {
		t.Fatalf("the fallback path response body lacks the idle timeout wrapper (got %T)", resp.Body)
	}
	if n := inflightCount(s); n != 1 {
		t.Fatalf("in-flight slots mid-request = %d, want 1", n)
	}

	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close response body: %v", err)
	}
	if n := inflightCount(s); n != 0 {
		t.Fatalf("in-flight slots after close = %d, want 0 (releaseBody not applied)", n)
	}
}
