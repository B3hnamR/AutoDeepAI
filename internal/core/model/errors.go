package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Upstream error vocabulary.
//
// In model, not the transport layer: store / pool / poolsvc / server all use
// **domain judgments** like "is this social_login_required", "is quota used up today"
// to change account state, and should not depend on an HTTP client for it.

// HTTPError is a non-2xx response from upstream.
type HTTPError struct {
	Op     string
	Status int
	Body   []byte
}

// Error returns readable error text (prefers upstream error.message).
func (e *HTTPError) Error() string {
	var payload struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(e.Body, &payload) == nil && payload.Error.Message != "" {
		return fmt.Sprintf("%s: %s", e.Op, payload.Error.Message)
	}
	body := strings.TrimSpace(string(e.Body))
	if len(body) > 200 {
		body = body[:200] + "…"
	}
	if body == "" {
		return fmt.Sprintf("%s: HTTP %d", e.Op, e.Status)
	}
	return fmt.Sprintf("%s: HTTP %d: %s", e.Op, e.Status, body)
}

// Code returns upstream error.code.
func (e *HTTPError) Code() string {
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(e.Body, &payload) == nil {
		return payload.Error.Code
	}
	return ""
}

// Retryable reports whether the error is worth switching accounts / retrying.
//
// 400 / 404 / 422 are request problems; retrying is pointless;
// 401 / 403 / 409 / 429 / 5xx relate to accounts or capacity and can retry.
// Exception: policy error codes (social_login_required / machine_required /
// lane_version_unsupported) are account or client terminal states; switching / retrying is useless.
func (e *HTTPError) Retryable() bool {
	switch e.Code() {
	case CodeSocialLogin, CodeMachineRequired, CodeLaneUnsupported:
		return false
	}
	switch e.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusConflict,
		http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return e.Status >= 500
}

// AuthFailed reports an account auth failure.
func (e *HTTPError) AuthFailed() bool {
	if e.Status == http.StatusUnauthorized {
		return true
	}
	code := e.Code()
	return code == CodeAuthRequired || code == CodeInvalidAPIKey || code == CodeEmailUnverified
}

// SocialLoginRequired reports whether upstream requires switching to Google/Apple sign-in.
//
// Since 0.3.19 upstream returns 403 on /theos and inference for "email + password" accounts;
// this is an account-level policy block, neither auth failure nor retryable.
func (e *HTTPError) SocialLoginRequired() bool { return e.Code() == CodeSocialLogin }

// MachineRequired reports rejection for a missing machine fingerprint (metered models only).
func (e *HTTPError) MachineRequired() bool { return e.Code() == CodeMachineRequired }

// EmailUnverified reports rejection because the email is unverified.
//
// Unlike a plain 403: the account login is invalid, switching accounts does not help,
// so mark and skip it (not a retryable failure to switch repeatedly).
func (e *HTTPError) EmailUnverified() bool { return e.Code() == CodeEmailUnverified }

// LaneUnsupported reports the lane version is no longer accepted (426).
func (e *HTTPError) LaneUnsupported() bool {
	return e.Status == http.StatusUpgradeRequired || e.Code() == CodeLaneUnsupported
}

// BodyRejected reports rejection because "the body is not the DeepAI Code shape".
//
// Upstream added body validation for new lanes; typical response is 400 + code=invalid_request_error,
// with two measured message texts:
//   - `This request is not one DeepAI Code sends.` (old, since 2026-11-07)
//   - `This request cannot be accepted.` (since 2026-11-13, 0.3.36 era)
//
// Both must be recognized: missing the new text means ChatBodyFallback (add system + coerce fields) does not retry,
// and the caller eats the 400.
//
// Since 2026-11-15 an extra fallback: the wording may change again while the code stays
// invalid_request_error. Any 400 + that code is treated as a shape rejection (only the chat path
// really retries); if it still fails after patching the shape, the second error passes through, not swallowed.
func (e *HTTPError) BodyRejected() bool {
	if e.Status != http.StatusBadRequest {
		return false
	}
	body := strings.ToLower(string(e.Body))
	if strings.Contains(body, CodeNotDeepAICodeMsg) || strings.Contains(body, CodeNotAcceptedMsg) {
		return true
	}
	return e.Code() == CodeInvalidReq
}

// QuotaExhausted reports the account daily quota is exhausted (paid models / negative balance).
func (e *HTTPError) QuotaExhausted() bool { return e.Code() == CodeTheosExhausted }

// QuotaResetAt parses refresh_at (RFC3339) from quota errors.
//
// Body like {"error":{"code":"theos_exhausted","refresh_at":"2026-11-14T00:05:52+00:00"}};
// Uses fallback when unparsable (callers usually pass 6h, matching "Try again tomorrow").
func (e *HTTPError) QuotaResetAt(fallback time.Duration, now time.Time) time.Time {
	var payload struct {
		Error struct {
			RefreshAt string `json:"refresh_at"`
		} `json:"error"`
	}
	if len(e.Body) > 0 && json.Unmarshal(e.Body, &payload) == nil && payload.Error.RefreshAt != "" {
		if ts, err := time.Parse(time.RFC3339, payload.Error.RefreshAt); err == nil && ts.After(now) {
			return ts
		}
	}
	return now.Add(fallback)
}

// CheckInRefused reports check-in rate limiting by "daily restart count".
//
// It differs from account unavailability: inference still returns 200, just on the stand-in branch
// (see docs/recon.md §5.1), so the account must not be marked error.
func (e *HTTPError) CheckInRefused() bool { return e.Code() == CodeCheckInRefused }

// IsSocialLoginRequired reports whether err is social_login_required.
func IsSocialLoginRequired(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.SocialLoginRequired()
}

// IsCheckInRefused reports whether err is check-in rate limiting (check_in_refused).
func IsCheckInRefused(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.CheckInRefused()
}

// CapacityWaiting reports a "session busy" capacity rejection.
func (e *HTTPError) CapacityWaiting() bool {
	return e.Status == http.StatusConflict && e.Code() == "session_busy"
}
