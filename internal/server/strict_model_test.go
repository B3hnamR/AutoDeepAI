package server

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"autodeepai/internal/core/store"
)

// Strict mode: unrecognized model names return 404 directly instead of silently swapping in the default model.
//
// The point of this behavior is "measuring accurately": loose fallback turns spellings like gpt-6-sol into
// glm-5.3-flash, so callers think they are testing A while actually running B.
func TestStrictModelRejectsUnknown(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	})
	s, key := newTestServer(t, u)
	s.Store.UpdateSettings(func(st *store.Settings) { st.StrictModel = true })

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"gpt-6-sol","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "strict mode") || !strings.Contains(body, "invalid_request_error") {
		t.Fatalf("the error should mention strict mode and the error type: %s", body)
	}
	u.mu.Lock()
	hits := len(u.requests)
	u.mu.Unlock()
	if hits != 0 {
		t.Fatalf("unrecognized models must not hit upstream, got %d hits", hits)
	}

	// Models in the catalog pass through as usual.
	rec = do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("catalog models should pass, status = %d: %s", rec.Code, rec.Body.String())
	}

	// Both the Anthropic and Responses protocols enforce it too, keeping their own error shapes.
	rec = do(t, s, http.MethodPost, "/v1/messages", key,
		`{"model":"gpt-6-sol","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"type":"error"`) {
		t.Fatalf("wrong Anthropic strict-mode error shape: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"gpt-6-sol","input":"hi"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("Responses strict mode status = %d: %s", rec.Code, rec.Body.String())
	}
}

// With strict mode off, the original fallback semantics hold (out-of-the-box usability).
func TestLooseModelStillFallsBack(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"gpt-6-sol","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("loose mode should fall back instead of erroring, status = %d: %s", rec.Code, rec.Body.String())
	}
	if got := u.last(t).Payload["model"]; got == "gpt-6-sol" {
		t.Fatalf("upstream model should resolve to a catalog model, got %v", got)
	}
}

// Unknown model names should carry actionable hints: near candidates + alias entry point.
func TestUnknownModelMessageSuggests(t *testing.T) {
	s, _ := newTestServer(t, nil)
	s.Store.UpdateSettings(func(st *store.Settings) { st.StrictModel = true })
	msg := s.unknownModelMessage("gpt-6-sol")
	if !strings.Contains(msg, "gpt-6-sol") || !strings.Contains(msg, "/v1/models") {
		t.Fatalf("the message should include the model name and available entry point: %s", msg)
	}
	if s.Store.Settings().StrictModel != true {
		t.Fatal("strict mode switch not applied")
	}
}
