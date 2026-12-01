package model

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Account health judgment lives here.
//
// Background (docs/changes.md §45): `status` is **the last request result**, not the account
// permanent property. Upstream EOF / 429 "Too many requests today" occur per request; if every
// failure became status=error with no clearing, the badge would stay at 1/16 forever,
// while the pool actually works fine. So:
//
//   - Transient first separates "this attempt failed" from "this account is broken";
//   - AccountReady then factors "is the error recent" into health (ErrorStaleAfter).

// Transient reports whether a failure is "transient": this attempt failed,
// not that the account is broken (no error flag, not a health basis).
//
// Transient: network errors (EOF / reset / timeout), 429, 5xx, 409 session_busy
// (capacity rejection), check_in_refused (can infer, just daily check-in maxed).
// Not transient: 401 / invalid Key, social_login_required, email_unverified,
// and **daily quota maxed** (`Too many requests today`) — the latter is "really unusable today",
// shown honestly as degraded rather than erased as noise.
func Transient(err error) bool {
	if err == nil {
		return false
	}
	var he *HTTPError
	if errors.As(err, &he) {
		// Quota maxed is checked first: even returned as 429, it is not "wait a bit".
		if isDailyQuota(string(he.Body)) {
			return false
		}
		switch {
		case he.Status == http.StatusTooManyRequests:
			return true
		case he.Status >= 500:
			return true
		case he.Status == http.StatusConflict && he.Code() == CodeSessionBusy:
			// Capacity rejection: only seen when the whole pool is full, unrelated to the account.
			return true
		case he.Code() == CodeCheckInRefused:
			// Check-in rate limit: inference proceeds, only the daily check-in quota is maxed.
			return true
		}
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true // timeout / temporary network error
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	// Upstream occasionally puts "restarting / gateway down" in the message, not the status,
	// those cannot be typed, so fall back to text. Note: quota maxed does not count.
	text := strings.ToLower(err.Error())
	if isDailyQuota(text) {
		return false
	}
	for _, needle := range []string{
		"unexpected eof",
		"connection reset",
		"broken pipe",
		"temporarily unavailable",
		"bad gateway",
		"service unavailable",
		"gateway timeout",
		"i/o timeout",
	} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

// isDailyQuota recognizes "daily quota maxed" texts.
//
// These do not self-heal that day (reset at refresh_at), so they are not transient noise:
// the pool must see "this account is unusable today".
func isDailyQuota(text string) bool {
	return strings.Contains(strings.ToLower(text), "too many requests today")
}

// AccountReady reports whether the account counts as "ready" at now.
//
// Rules:
//   - disabled does not count;
//   - blocked (policy block) does not count: it does not self-heal and needs manual work;
//   - status=error but unseen for over ErrorStaleAfter -> ready
//     (historical noise; the scheduler never skipped error accounts anyway);
//   - the rest (ok / unknown / new error) count as ready; unknown is "not probed yet",
//
// so a fresh import must not count as a bad account.
func AccountReady(a *Account, now time.Time) bool {
	if a == nil || !a.Enabled || a.Status == StatusBlocked {
		return false
	}
	// Daily quota exhausted: out of scheduling until QuotaUntil (403 theos_exhausted).
	if a.QuotaUntil > 0 && now.Unix() < a.QuotaUntil {
		return false
	}
	if a.Status != StatusError {
		return true
	}
	return now.Sub(time.Unix(a.LastErrAt, 0)) >= ErrorStaleAfter
}

// AccountDegraded reports whether the account "failed recently" (error still fresh).
//
// health uses it for a second number: how many beyond ready are erroring. Showing only ready/total
// conflates "just got a 429" with "really broken".
func AccountDegraded(a *Account, now time.Time) bool {
	if a == nil || !a.Enabled || a.Status != StatusError {
		return false
	}
	return now.Sub(time.Unix(a.LastErrAt, 0)) < ErrorStaleAfter
}
