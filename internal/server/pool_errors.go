package server

import (
	"errors"
	"net/http"
	"strings"

	"autodeepai/internal/core/pool"
	"autodeepai/internal/upstream/deepai"
)

// quotaStaleAfter is the "re-probe on demand" threshold: an in-use account's quota info older than
// this is refreshed asynchronously once. Aligned with the scheduler's pool.QuotaStaleAfter —
// the scheduler stops trusting balance=0 past the same threshold; both sides must agree.
const quotaStaleAfter = pool.QuotaStaleAfter

// --- Pool-related client-facing errors ---
//
// This layer stays in server rather than poolsvc: it is **response text** (HTTP status + actionable
// error body), unrelated to "how the pool schedules". poolsvc only reports facts (busy / no schedulable account).

// errAllAccountsBusy means every candidate account has hit its concurrency cap.
//
// 429 rather than 502: this is retryable backpressure; clients should retry later.
func errAllAccountsBusy() error {
	return &deepai.HTTPError{
		Op:     "account scheduling",
		Status: http.StatusTooManyRequests,
		Body:   []byte(`{"error":{"message":"all accounts at concurrency limit, retry later","type":"rate_limit_error"}}`),
	}
}

// blockedReason prefixes the upstream error code into the account's last_err.
//
// Storing only the message loses the code: when the whole pool is blocked, it distinguishes
// social_login_required / email_unverified so callers get an actionable error.
func blockedReason(he *deepai.HTTPError) string {
	if code := he.Code(); code != "" {
		return code + ": " + he.Error()
	}
	return he.Error()
}

// noAccountError returns an actionable error when no account is selectable.
//
// When every account in the pool is told by upstream to switch to Google/Apple login, replying only
// "all accounts unavailable" is not enough — that is an operational policy change callers must see.
func (s *Server) noAccountError() error {
	accts := s.Store.Accounts()
	if len(accts) == 0 {
		return errors.New("no account available; import desktop credentials or add an API key in the console first")
	}
	blocked := 0
	for _, a := range accts {
		if a.Status == deepai.StatusBlocked {
			blocked++
		}
	}
	if blocked > 0 && blocked == len(accts) {
		// When everything is blocked, explain why: "all unavailable" alone makes people think the gateway is broken.
		social, unverified := 0, 0
		for _, a := range accts {
			switch {
			case strings.Contains(a.LastErr, deepai.CodeSocialLogin):
				social++
			case strings.Contains(a.LastErr, deepai.CodeEmailUnverified):
				unverified++
			}
		}
		if unverified > 0 && social == 0 {
			return &deepai.HTTPError{
				Op:     "account scheduling",
				Status: http.StatusServiceUnavailable,
				Body:   []byte(`{"error":{"message":"all accounts rejected upstream as email unverified (email_unverified); verify the email and retry","type":"email_unverified","code":"email_unverified"}}`),
			}
		}
		if social > 0 {
			return &deepai.HTTPError{
				Op:     "account scheduling",
				Status: http.StatusServiceUnavailable,
				Body:   []byte(`{"error":{"message":"all accounts required by upstream to switch to Google/Apple login (social_login_required); accounts registered with email/password can no longer run inference","type":"social_login_required","code":"social_login_required"}}`),
			}
		}
		return &deepai.HTTPError{
			Op:     "account scheduling",
			Status: http.StatusServiceUnavailable,
			Body:   []byte(`{"error":{"message":"all accounts blocked upstream (policy / login state); check each account's last_err in the console","type":"account_blocked","code":"account_blocked"}}`),
		}
	}
	return errors.New("all accounts unavailable")
}
