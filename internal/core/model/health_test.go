package model

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// This group locks in the criterion for "does one failure mean a broken account".
//
// Regression background: the old implementation wrote every failure as status=error with no clearing; probabilistic upstream
// EOF / 429 kept the badge at 1/16 (docs/changes.md §45).

func httpErr(status int, body string) error {
	return &HTTPError{Op: "upstream", Status: status, Body: []byte(body)}
}

func TestTransient(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"unexpected EOF", io.ErrUnexpectedEOF, true},
		{"EOF", io.EOF, true},
		{"timeout", context.DeadlineExceeded, true},
		{"429 rate limited", httpErr(http.StatusTooManyRequests, `{}`), true},
		{"500", httpErr(http.StatusInternalServerError, `{}`), true},
		{"502", httpErr(http.StatusBadGateway, `{}`), true},
		{"capacity rejection 409", httpErr(http.StatusConflict, `{"error":{"code":"session_busy"}}`), true},
		{"check-in rate limited", httpErr(http.StatusForbidden, `{"error":{"code":"check_in_refused"}}`), true},
		{"401 invalid Key", httpErr(http.StatusUnauthorized, `{"error":{"code":"invalid_api_key"}}`), false},
		{"social_login_required", httpErr(http.StatusForbidden, `{"error":{"code":"social_login_required"}}`), false},
		{"plain text unexpected EOF", errors.New("Get \"https://api.deepai.org\": unexpected EOF"), true},
		{"daily quota exhausted", errors.New(`upstream: DeepAI Code has restarted its check-in too many times today`), false},
		// Quota maxed does not self-heal that day: show degraded, do not erase as noise.
		{"daily quota maxed (text)", errors.New("Theos query: Too many requests today"), false},
		{"daily quota maxed (429 body)", httpErr(http.StatusTooManyRequests, `{"error":{"message":"Too many requests today"}}`), false},
		{"network error", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		{"plain business error", errors.New("boom"), false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Transient(c.err); got != c.want {
				t.Fatalf("Transient(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}

func TestAccountReady(t *testing.T) {
	now := time.Now()
	stale := now.Add(-defaultStale - time.Minute).Unix()
	fresh := now.Add(-time.Minute).Unix()

	cases := []struct {
		name string
		a    *Account
		want bool
	}{
		{"nil", nil, false},
		{"disabled", &Account{Enabled: false, Status: "ok"}, false},
		{"ok", &Account{Enabled: true, Status: "ok"}, true},
		{"unknown treated usable", &Account{Enabled: true, Status: "unknown"}, true},
		{"blocked never ready", &Account{Enabled: true, Status: StatusBlocked}, false},
		{"fresh error", &Account{Enabled: true, Status: StatusError, LastErrAt: fresh}, false},
		{"stale error self-heals", &Account{Enabled: true, Status: StatusError, LastErrAt: stale}, true},
		// Old state files lack last_err_at (=0): treat as "historical noise", otherwise after upgrade
		// all historical error accounts show unhealthy forever.
		{"error missing last_err_at", &Account{Enabled: true, Status: StatusError}, true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := AccountReady(c.a, now); got != c.want {
				t.Fatalf("AccountReady = %v, want %v", got, c.want)
			}
		})
	}
}

func TestAccountDegraded(t *testing.T) {
	now := time.Now()
	fresh := now.Add(-time.Minute).Unix()
	stale := now.Add(-defaultStale - time.Minute).Unix()

	if !AccountDegraded(&Account{Enabled: true, Status: StatusError, LastErrAt: fresh}, now) {
		t.Fatal("a fresh error should count degraded")
	}
	if AccountDegraded(&Account{Enabled: true, Status: StatusError, LastErrAt: stale}, now) {
		t.Fatal("a stale error should not count degraded")
	}
	if AccountDegraded(&Account{Enabled: true, Status: "ok"}, now) {
		t.Fatal("ok should not count degraded")
	}
	if AccountDegraded(&Account{Enabled: false, Status: StatusError, LastErrAt: fresh}, now) {
		t.Fatal("a disabled account should not count degraded")
	}
}

// defaultStale aliases ErrorStaleAfter, extracted to avoid the table depending on the constant name.
const defaultStale = ErrorStaleAfter

// TestAccountReadyHonorsQuotaUntil locks in "daily quota exhausted" skip semantics:
// unschedulable before the point, auto-recovering after (no manual work).
func TestAccountReadyHonorsQuotaUntil(t *testing.T) {
	now := time.Now()
	a := &Account{Enabled: true, Status: "ok"}
	if !AccountReady(a, now) {
		t.Fatal("no quota mark should be ready")
	}
	a.QuotaUntil = now.Add(time.Hour).Unix()
	if AccountReady(a, now) {
		t.Fatal("quota exhausted unexpired should not be ready")
	}
	if !AccountReady(a, now.Add(2*time.Hour)) {
		t.Fatal("past the recovery time it should auto-recover")
	}
}
