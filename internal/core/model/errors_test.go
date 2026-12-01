package model

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// mustErr builds an upstream error with the given status and body.
func mustErr(t *testing.T, status int, body string) *HTTPError {
	t.Helper()
	return &HTTPError{Op: "upstream inference", Status: status, Body: []byte(body)}
}

func TestHTTPErrorRetryable(t *testing.T) {
	cases := []struct {
		status int
		want   bool
		why    string
	}{
		{400, false, "request problem"},
		{404, false, "model absent, retry pointless"},
		{422, false, "invalid params"},
		{401, true, "auth failure, can switch"},
		{403, true, ""},
		{409, true, "capacity rejection"},
		{429, true, "rate limited"},
		{500, true, ""},
		{502, true, ""},
		{503, true, ""},
		{504, true, ""},
		{418, false, "unknown 4xx no retry"},
	}
	for _, c := range cases {
		if got := mustErr(t, c.status, "{}").Retryable(); got != c.want {
			t.Errorf("status=%d Retryable()=%v, want %v (%s)", c.status, got, c.want, c.why)
		}
	}
}

func TestHTTPErrorAuthFailed(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   bool
	}{
		{401, `{}`, true},
		{403, `{"error":{"code":"auth_required"}}`, true},
		{403, `{"error":{"code":"invalid_api_key"}}`, true},
		{403, `{"error":{"code":"email_unverified"}}`, true},
		{403, `{"error":{"code":"session_busy"}}`, false},
		{500, `{}`, false},
	}
	for _, c := range cases {
		if got := mustErr(t, c.status, c.body).AuthFailed(); got != c.want {
			t.Errorf("status=%d body=%s AuthFailed()=%v, want %v", c.status, c.body, got, c.want)
		}
	}
}

func TestHTTPErrorCapacityWaiting(t *testing.T) {
	busy := mustErr(t, http.StatusConflict, `{"error":{"code":"session_busy"}}`)
	if !busy.CapacityWaiting() {
		t.Fatal("409 + session_busy should be capacity waiting")
	}
	if !busy.Retryable() {
		t.Fatal("capacity waiting must be retryable")
	}

	conflict := mustErr(t, http.StatusConflict, `{"error":{"code":"duplicate"}}`)
	if conflict.CapacityWaiting() {
		t.Fatal("a non-session_busy 409 should not be capacity waiting")
	}
	if got := mustErr(t, 429, `{"error":{"code":"session_busy"}}`).CapacityWaiting(); got {
		t.Fatal("non-409 with code=session_busy is not capacity waiting")
	}
}

func TestHTTPErrorCodeAndMessage(t *testing.T) {
	e := mustErr(t, 409, `{"error":{"message":"model busy","code":"session_busy"}}`)
	if e.Code() != "session_busy" {
		t.Fatalf("Code() = %q", e.Code())
	}
	if got := e.Error(); !strings.Contains(got, "model busy") {
		t.Fatalf("Error() should prefer the upstream message, got %q", got)
	}

	if got := mustErr(t, 500, "not json").Code(); got != "" {
		t.Fatalf("Code() for a non-JSON body should be empty, got %q", got)
	}
}

func TestHTTPErrorTruncatesLongBody(t *testing.T) {
	// Upstream returns HTML / stacks on faults; do not stuff it all into the error string and logs.
	long := strings.Repeat("A", 1000)
	got := mustErr(t, 502, long).Error()
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("long body should be truncated with an ellipsis: %q", got)
	}
	if strings.Count(got, "A") > 301 {
		t.Fatalf("unreasonable truncation: %d A chars", strings.Count(got, "A"))
	}

	if got := mustErr(t, 500, "   ").Error(); !strings.Contains(got, "HTTP 500") {
		t.Fatalf("empty body should fall back to the status: %q", got)
	}
}

// TestBodyRejectedRequires400 locks in "only 400 with matching text is a body-shape rejection".
func TestBodyRejectedRequires400(t *testing.T) {
	msg := `{"error":{"message":"This request is not one DeepAI Code sends.","code":"invalid_request_error"}}`
	if !mustErr(t, http.StatusBadRequest, msg).BodyRejected() {
		t.Fatal("400 + fixed text should be a body rejection")
	}
	if mustErr(t, http.StatusInternalServerError, msg).BodyRejected() {
		t.Fatal("non-400 should not be a body rejection")
	}
	if mustErr(t, http.StatusBadRequest, `{"error":{"message":"bad param"}}`).BodyRejected() {
		t.Fatal("non-matching text should not be a body rejection")
	}
	if mustErr(t, http.StatusBadRequest, ``).BodyRejected() {
		t.Fatal("empty body should not be a body rejection")
	}
}

// TestBodyRejectedAcceptsNewMessage covers the new text measured 2026-11-13:
// upstream changed that threshold message to "This request cannot be accepted.",
// and missing it means ChatBodyFallback does not retry and the caller eats the 400.
func TestBodyRejectedAcceptsNewMessage(t *testing.T) {
	msg := `{"error":{"message":"This request cannot be accepted.","type":"invalid_request_error","code":"invalid_request_error"}}`
	if !mustErr(t, http.StatusBadRequest, msg).BodyRejected() {
		t.Fatal("400 + new text (cannot be accepted) should be a body rejection")
	}
	if mustErr(t, http.StatusForbidden, msg).BodyRejected() {
		t.Fatal("non-400 should not be a body rejection")
	}
}

// TestQuotaExhaustedDetectionAndReset covers 403 theos_exhausted detection and reset time.
func TestQuotaExhaustedDetectionAndReset(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	// refresh_at must be **relative** to now: hard-coded dates make this a time bomb
	// (once 2026-11-14T00:05:52 passes, QuotaResetAt falls back to now+6h as "expired" and CI goes red).
	resetAt := now.Add(2 * time.Hour)
	stamp := resetAt.Format(time.RFC3339)
	body := `{"error":{"message":"You've used today's Theos. They refresh at ` + stamp + `.",` +
		`"type":"theos_exhausted","code":"theos_exhausted","refresh_at":"` + stamp + `"}}`
	e := mustErr(t, http.StatusForbidden, body)
	if !e.QuotaExhausted() {
		t.Fatal("should be recognized as theos_exhausted")
	}
	if e.SocialLoginRequired() || e.EmailUnverified() || e.MachineRequired() {
		t.Fatal("should not be misjudged as another terminal state")
	}
	if got := e.QuotaResetAt(6*time.Hour, now); !got.Equal(resetAt) {
		t.Fatalf("reset time = %v, want %v", got, resetAt)
	}
	// An expired refresh_at (past time) uses fallback rather than immediate retry.
	past := now.Add(-time.Hour).UTC().Format(time.RFC3339)
	stale := mustErr(t, http.StatusForbidden,
		`{"error":{"code":"theos_exhausted","refresh_at":"`+past+`"}}`)
	if got, want := stale.QuotaResetAt(6*time.Hour, now), now.Add(6*time.Hour); !got.Equal(want) {
		t.Fatalf("expired refresh_at should fall back to now+6h, got %v", got)
	}
	// Other error codes should not match.
	if mustErr(t, http.StatusForbidden, `{"error":{"code":"check_in_refused"}}`).QuotaExhausted() {
		t.Fatal("check_in_refused should not be recognized as quota exhausted")
	}
}
