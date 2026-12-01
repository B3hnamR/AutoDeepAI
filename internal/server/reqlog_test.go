package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"autodeepai/internal/core/store"
	"autodeepai/internal/protocol/gateway"
	"autodeepai/internal/protocol/respstate"
	"autodeepai/internal/upstream/deepai"
)

// TestReqLogDoneIsIdempotent pins "the same request logs exactly one entry".
//
// Handlers pass reqLog by value, and done may be invoked once per branch (early returns + defer fallback). Without the idempotence flag, one request would be logged twice, doubling both throughput and error rates.
func TestReqLogDoneIsIdempotent(t *testing.T) {
	s, _ := newTestServer(t, nil)
	rl := s.newReqLog("sk-test", nil, "glm-5.3-flash", "chat", false, time.Now(), 12)

	rl.done(3, gateway.Usage{PromptTokens: 5, CompletionTokens: 2}, nil)
	rl.done(3, gateway.Usage{PromptTokens: 5, CompletionTokens: 2}, nil) // the second call should be ignored
	copied := rl
	copied.done(3, gateway.Usage{}, nil) // copies share the same flag, so this is ignored too

	logs := s.Store.Logs(10)
	if len(logs) != 1 {
		t.Fatalf("log lines = %d, want 1 (done must be idempotent)", len(logs))
	}
	if logs[0].Status != http.StatusOK || logs[0].PromptLen != 12 {
		t.Fatalf("unexpected log fields: %+v", logs[0])
	}
}

// TestStatusOfUsesUpstreamStatusCode guarantees the logged status code matches what the client received.
//
// The old implementation logged every error as 502, while the upstream's 400 / 426 / 429 are passed back to the client as-is by writeUpstreamErr; the console's "status >=" filter and error attribution were therefore distorted for a long time.
func TestStatusOfUsesUpstreamStatusCode(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"no error", nil, http.StatusOK},
		{"upstream 400", &deepai.HTTPError{Op: "chat", Status: 400, Body: []byte(`{"error":"bad"}`)}, 400},
		{"upstream 426", &deepai.HTTPError{Op: "chat", Status: 426}, 426},
		{"upstream 429", &deepai.HTTPError{Op: "chat", Status: 429}, 429},
		{"wrapped upstream 403", wrap(&deepai.HTTPError{Op: "chat", Status: 403}), 403},
		{"plain error returns 502", errors.New("boom"), http.StatusBadGateway},
		// Client disconnects / our own timeouts must align with writeUpstreamErr's actual responses:
		// the former writes nothing (the connection is gone), the latter writes 504. Logging everything as 502 used to mix
		// "upstream 5xx", "client went away", and "we timed out" into one heap in the logs.
		{"context canceled logs 499", context.Canceled, store.StatusClientGone},
		{"wrapped context cancel", wrap(context.Canceled), store.StatusClientGone},
		{"context deadline logs 504", context.DeadlineExceeded, http.StatusGatewayTimeout},
		{"abnormal status returns 502", &deepai.HTTPError{Op: "x", Status: 0}, http.StatusBadGateway},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := StatusOf(c.err); got != c.want {
				t.Fatalf("statusOf = %d, want %d", got, c.want)
			}
		})
	}
}

// wrap wraps an error in one %w layer, verifying statusOf uses errors.As rather than a type assertion.
func wrap(err error) error { return errors.Join(errors.New("outer"), err) }

// TestPassthroughNonJSONIsLogged covers the branch "the upstream returned neither JSON nor a stream".
//
// This branch once returned directly: the client got the verbatim 200, but the log contained **no record at all**, making "the upstream occasionally returns an HTML login page" completely invisible in the console.
func TestPassthroughNonJSONIsLogged(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body>login required</body></html>")
	})
	s, key := newTestServer(t, u)
	s.Store.SetModels([]deepai.Model{{ID: "resp-model", API: "openai-responses"}}, "resp-model")

	rec := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"resp-model","input":"hi"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (should stay a verbatim passthrough 200): %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "login required") {
		t.Fatalf("original body not passed through: %s", rec.Body.String())
	}

	logs := s.Store.Logs(10)
	if len(logs) != 1 {
		t.Fatalf("log lines = %d, want 1 (this branch must not skip logging)", len(logs))
	}
	got := logs[0]
	if got.Status != http.StatusOK {
		t.Fatalf("logged status = %d, want 200 (the client actually received 200)", got.Status)
	}
	if !strings.Contains(got.Err, "is not valid JSON") {
		t.Fatalf("the log did not record the failure reason: %+v", got)
	}
	if stats := s.Store.Stats(); stats.FailedRequests != 1 {
		t.Fatalf("FailedRequests = %d, want 1 (a non-empty Err counts as a failure)", stats.FailedRequests)
	}
}

// TestReqLogRecordsOutboundBytes pins the troubleshooting fields of issue #5 / #7:
// outbound body bytes must land in the log, with a marker when close to the upstream's silent truncation threshold (~196 KB).
func TestReqLogRecordsOutboundBytes(t *testing.T) {
	limit := respstate.ContextBodyBytes()
	if limit <= 0 {
		t.Fatalf("the default byte gate must not be disabled (got %d)", limit)
	}

	t.Run("near the limit", func(t *testing.T) {
		s, _ := newTestServer(t, nil)
		rl := s.newReqLog("sk-test", nil, "glm-5.3-flash", "chat", false, time.Now(), 12).
			withOutboundBytes(limit)
		rl.done(0, gateway.Usage{}, nil)

		logs := s.Store.Logs(1)
		if len(logs) != 1 {
			t.Fatalf("log lines = %d, want 1", len(logs))
		}
		if logs[0].BodyBytes != limit {
			t.Fatalf("BodyBytes = %d, want %d", logs[0].BodyBytes, limit)
		}
		if !logs[0].BodyNearCap {
			t.Fatal("BodyNearCap should be marked at the limit")
		}
	})

	t.Run("normal size", func(t *testing.T) {
		s, _ := newTestServer(t, nil)
		rl := s.newReqLog("sk-test", nil, "glm-5.3-flash", "chat", false, time.Now(), 12).
			withOutboundBytes(4096)
		rl.done(0, gateway.Usage{}, nil)

		logs := s.Store.Logs(1)
		if len(logs) != 1 {
			t.Fatalf("log lines = %d, want 1", len(logs))
		}
		if logs[0].BodyBytes != 4096 {
			t.Fatalf("BodyBytes = %d, want 4096", logs[0].BodyBytes)
		}
		if logs[0].BodyNearCap {
			t.Fatal("4 KB must not mark BodyNearCap")
		}
	})
}

// TestReqLogRecordsClientIdentity pins the "who is sending" troubleshooting fields.
//
// About 10% of /responses 400s in production on 2026-11-27 were all the upstream's "conversation exceeds the context window", but the logs only had size and message counts, so the gateway could not attribute them to a specific client; each downstream caller had to check themselves. With UA / IP persisted, the next such incident can be located directly in the logs.
func TestReqLogRecordsClientIdentity(t *testing.T) {
	cases := []struct {
		name   string
		remote string
		header map[string]string
		wantIP string
	}{
		{"Cloudflare first", "10.0.0.5:443", map[string]string{
			"CF-Connecting-IP": "203.0.113.7",
			"X-Forwarded-For":  "198.51.100.9, 10.0.0.5",
		}, "203.0.113.7"},
		{"XFF takes the first segment", "10.0.0.5:443", map[string]string{
			"X-Forwarded-For": "198.51.100.9, 10.0.0.5",
		}, "198.51.100.9"},
		{"direct connection falls back to RemoteAddr", "127.0.0.1:51234", nil, "127.0.0.1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, _ := newTestServer(t, nil)
			req, err := http.NewRequest(http.MethodPost, "/v1/responses", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.RemoteAddr = c.remote
			for k, v := range c.header {
				req.Header.Set(k, v)
			}
			req.Header.Set("User-Agent", "codex_cli_rs/0.61.0")

			s.newReqLog("sk-test", nil, "glm-5.3-flash", "responses", true, time.Now(), 12).
				withClient(req).done(0, gateway.Usage{}, nil)

			logs := s.Store.Logs(1)
			if len(logs) != 1 {
				t.Fatalf("log lines = %d, want 1", len(logs))
			}
			if logs[0].IP != c.wantIP {
				t.Fatalf("IP = %q, want %q", logs[0].IP, c.wantIP)
			}
			if logs[0].UA != "codex_cli_rs/0.61.0" {
				t.Fatalf("UA = %q", logs[0].UA)
			}
		})
	}

	t.Run("UA truncated to 120 chars", func(t *testing.T) {
		s, _ := newTestServer(t, nil)
		req, err := http.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.RemoteAddr = "127.0.0.1:1"
		req.Header.Set("User-Agent", strings.Repeat("x", 400))

		s.newReqLog("sk-test", nil, "glm-5.3-flash", "chat", false, time.Now(), 1).
			withClient(req).done(0, gateway.Usage{}, nil)

		got := []rune(s.Store.Logs(1)[0].UA)
		if len(got) != 120 {
			t.Fatalf("UA char count = %d, want 120", len(got))
		}
	})

	t.Run("nil request does not panic", func(t *testing.T) {
		s, _ := newTestServer(t, nil)
		s.newReqLog("sk-test", nil, "glm-5.3-flash", "chat", false, time.Now(), 1).
			withClient(nil).done(0, gateway.Usage{}, nil)
		if got := s.Store.Logs(1)[0].UA; got != "" {
			t.Fatalf("UA should be empty, got %q", got)
		}
	})
}

// TestReqLogRecordsSessionFingerprints pins persistence of the "session / prefix fingerprints".
//
// The fingerprint pair addresses the same kind of question: is a 0 hit rate the client rewriting the prefix, or the gateway switching accounts / the upstream TTL expiring? Losing either field merges those causes again.
func TestReqLogRecordsSessionFingerprints(t *testing.T) {
	s, _ := newTestServer(t, nil)
	payload := map[string]any{
		"model":    "glm-5.3-flash",
		"system":   "you are a coding assistant",
		"messages": []any{map[string]any{"role": "system", "content": "you are a coding assistant"}},
		"tools":    []any{map[string]any{"name": "read_file"}},
	}
	rl := s.newReqLog("sk-test", nil, "glm-5.3-flash", "chat", false, time.Now(), 3).
		withHistory(payload).
		withAffinity("client-sess-1")
	rl.done(0, gateway.Usage{}, nil)

	logs := s.Store.Logs(1)
	if len(logs) != 1 {
		t.Fatalf("log lines = %d, want 1", len(logs))
	}
	got := logs[0]
	if got.Affinity != "client-sess-1" {
		t.Fatalf("Affinity = %q", got.Affinity)
	}
	if want := prefixFingerprint(payload); got.Prefix != want {
		t.Fatalf("Prefix = %q, want %q", got.Prefix, want)
	}
	if got.Prefix == "" || got.Prefix[:3] != "pf-" {
		t.Fatalf("Prefix shape is wrong: %q", got.Prefix)
	}

	// affinity comes from request headers/body and its length is untrusted: it must be truncated before persistence.
	long := strings.Repeat("a", 300)
	rl2 := s.newReqLog("sk-test", nil, "glm-5.3-flash", "chat", false, time.Now(), 1).withAffinity(long)
	rl2.done(0, gateway.Usage{}, nil)
	if n := len([]rune(s.Store.Logs(1)[0].Affinity)); n != 64 {
		t.Fatalf("Affinity char count = %d, want 64", n)
	}
}
