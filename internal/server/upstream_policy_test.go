package server

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"autodeepai/internal/upstream/deepai"
)

func mustParseTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parse time %q: %v", s, err)
	}
	return ts
}

// TestClassifyUpstreamError locks the error -> action mapping (table-driven; update here first when adding error codes).
func TestClassifyUpstreamError(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   upstreamAction
	}{
		{"email unverified", http.StatusForbidden, `{"error":{"code":"email_unverified"}}`, actBlockAndRetry},
		{"policy block", http.StatusForbidden, `{"error":{"code":"social_login_required"}}`, actBlockAndReturn},
		{"missing machine fingerprint", http.StatusBadRequest, `{"error":{"code":"machine_required"}}`, actReturn},
		{"wrong lane", http.StatusUpgradeRequired, `{"error":{"code":"lane_version_unsupported"}}`, actProbeLane},
		{"quota exhausted", http.StatusForbidden, `{"error":{"code":"theos_exhausted"}}`, actQuotaExhausted},
		{"capacity refusal", http.StatusConflict, `{"error":{"code":"session_busy"}}`, actWaitCapacity},
		{"shape rejected (old wording)", http.StatusBadRequest, `{"error":{"message":"This request is not one DeepAI Code sends."}}`, actShapeFallback},
		{"shape rejected (new wording)", http.StatusBadRequest, `{"error":{"message":"This request cannot be accepted."}}`, actShapeFallback},
		{"plain 403", http.StatusForbidden, `{"error":{"code":"forbidden"}}`, actRetryOther},
		{"plain 429", http.StatusTooManyRequests, `{"error":{"code":"rate_limited"}}`, actRetryOther},
		{"shape rejected (code only)", http.StatusBadRequest, `{"error":{"code":"invalid_request_error","message":"unknown wording"}}`, actShapeFallback},
		{"plain 400", http.StatusBadRequest, `{"error":{"code":"bad_param","message":"bad param"}}`, actReturn},
		{"200 must not reach this function", http.StatusOK, `{}`, actReturn},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := &deepai.HTTPError{Status: c.status, Body: []byte(c.body)}
			if got := classifyUpstreamError(e); got != c.want {
				t.Fatalf("classify = %v, want %v", got, c.want)
			}
		})
	}
	if got := classifyUpstreamError(nil); got != actReturn {
		t.Fatalf("a nil error should pass straight through, got %v", got)
	}
}

// TestQuotaResetAt covers refresh_at parsing and the fallback.
func TestQuotaResetAt(t *testing.T) {
	now := mustParseTime(t, "2026-11-13T12:00:00Z")

	withRefresh := &deepai.HTTPError{Status: http.StatusForbidden,
		Body: []byte(`{"error":{"code":"theos_exhausted","refresh_at":"2026-11-14T00:05:52+00:00"}}`)}
	got := withRefresh.QuotaResetAt(quotaExhaustedFallback, now)
	want := mustParseTime(t, "2026-11-14T00:05:52Z")
	if !got.Equal(want) {
		t.Fatalf("refresh_at = %v, want %v", got, want)
	}

	noRefresh := &deepai.HTTPError{Status: http.StatusForbidden, Body: []byte(`{"error":{"code":"theos_exhausted"}}`)}
	got = noRefresh.QuotaResetAt(quotaExhaustedFallback, now)
	if !got.Equal(now.Add(quotaExhaustedFallback)) {
		t.Fatalf("missing refresh_at should fall back to 6h, got %v", got)
	}
}

// TestSameAccountRetryable locks the "retry on the same account" boundary.
//
// Switching accounts implicitly cold-starts the upstream prefix cache (hit rate drops to zero), so any failure
// where "the account is fine, the link just hiccuped" deserves a retry on the same account; while 429 / 403 /
// 400 / 426 are account-level or request-level semantics; retrying on the same account only wastes a round trip.
func TestSameAccountRetryable(t *testing.T) {
	cases := []struct {
		name   string
		err    *deepai.HTTPError
		expect bool
	}{
		{"nil", nil, false},
		{"502 broken stream", &deepai.HTTPError{Status: 502}, true},
		{"503", &deepai.HTTPError{Status: 503}, true},
		{"504", &deepai.HTTPError{Status: 504}, true},
		{"500", &deepai.HTTPError{Status: 500}, true},
		{"429 account-level rate limit", &deepai.HTTPError{Status: 429}, false},
		{"403 policy", &deepai.HTTPError{Status: 403}, false},
		{"400 semantics", &deepai.HTTPError{Status: 400}, false},
		{"426 lane", &deepai.HTTPError{Status: 426}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := sameAccountRetryable(c.err); got != c.expect {
				t.Fatalf("sameAccountRetryable = %v, want %v", got, c.expect)
			}
		})
	}
}

// TestOpenModelRetries5xxOnSameAccount is end-to-end evidence: when the upstream 502s the first time
// and succeeds the second, both requests must hit the **same account** (same upstream Api-Key).
//
// The assertion matches production observation: a 130+ message session hit 98-100% cache hits,
// dropping to 0% exactly on the two account switches. Switch-account retries would make that the norm.
func TestOpenModelRetries5xxOnSameAccount(t *testing.T) {
	var calls atomic.Int32
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, deepai.PathChat) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"enabled":true,"balance":"100.00000","lane_version":8}`)
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"error":{"code":"upstream_error","message":"unexpected EOF"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","object":"chat.completion","model":"glm-5.3-flash",
		  "choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`)
	})

	s, key := newTestServer(t, u)
	// A second account: if the retry switched accounts, the second request's Api-Key would become this one.
	s.Store.UpsertAccount(&deepai.Account{
		ID: "acc-2", Name: "test2", APIKey: "upstream-key-2", Enabled: true, Status: "ok",
	})

	body := `{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`
	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	u.mu.Lock()
	var keys []string
	for _, r := range u.requests {
		if strings.HasSuffix(r.Path, deepai.PathChat) {
			keys = append(keys, r.Header.Get("Api-Key"))
		}
	}
	u.mu.Unlock()
	if len(keys) != 2 {
		t.Fatalf("upstream request count = %d, want 2 (one 502 + one same-account retry)", len(keys))
	}
	if keys[0] != keys[1] {
		t.Fatalf("retry switched accounts: %v — 5xx must retry on the same account to preserve the prefix cache", keys)
	}
}
