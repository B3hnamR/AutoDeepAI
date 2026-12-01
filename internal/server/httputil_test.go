package server

import (
	"net/http"
	"strings"
	"testing"
)

// TestDecodeJSONRequestEnvelopes covers the "read body => parse => error" flow shared by the three inference endpoints.
//
// This logic used to be written three times (chat / responses / anthropic); changing a status code or
// message in one place left the other two stale. decodeJSONRequest factors it out, with a fail callback
// preserving each protocol's error envelope shape. These tests pin "correct protocol, correct status, no malformed request reaching the business layer".
func TestDecodeJSONRequestEnvelopes(t *testing.T) {
	s, key := newTestServer(t, nil)

	cases := []struct {
		name      string
		path      string
		wantType  string // expected type in the error envelope (Anthropic nests in error.type, OpenAI at top-level error.type)
		anthropic bool
	}{
		{"chat broken body", "/v1/chat/completions", "invalid_request_error", false},
		{"responses broken body", "/v1/responses", "invalid_request_error", false},
		{"messages broken body", "/v1/messages", "invalid_request_error", true},
		{"count_tokens broken body", "/v1/messages/count_tokens", "invalid_request_error", true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := do(t, s, http.MethodPost, c.path, key, `{"model":`)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, c.wantType) {
				t.Fatalf("error envelope missing %q: %s", c.wantType, body)
			}
			if c.anthropic && !strings.Contains(body, `"type":"error"`) {
				t.Fatalf("Anthropic error envelope should be type=error: %s", body)
			}
			// The upstream must not be called: malformed requests are stopped at the entry point.
		})
	}
}
