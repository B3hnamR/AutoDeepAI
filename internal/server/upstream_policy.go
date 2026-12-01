package server

import (
	"time"

	"autodeepai/internal/upstream/deepai"
)

// upstreamAction is the action the gateway should take after one upstream rejection.
//
// Extracting the decision from openModel's if-chain serves to:
//   - turn "which status/error code should switch accounts, blacklist, wait, or return" into a table-testable pure function (account-switching and terminal-state semantics changed several times historically);
//   - make new error codes (e.g. theos_exhausted added 2026-11-13) a one-place change;
//   - leave openModel with only "execute the action", so its branches stop growing with error codes.
type upstreamAction int

const (
	// actRetryOther retries with a different account (401/403 ordinary failures, 429, 5xx, etc.).
	actRetryOther upstreamAction = iota
	// actReturn passes the upstream error straight back to the caller (a problem with the request itself / missing machine fingerprint).
	actReturn
	// actBlockAndRetry marks blocked and switches accounts (email unverified: the account's login state is unusable).
	actBlockAndRetry
	// actBlockAndReturn marks blocked and returns directly (account-level policy block).
	actBlockAndReturn
	// actProbeLane probes the lane first and retries on the new lane when one is found.
	actProbeLane
	// actWaitCapacity capacity rejection: switch accounts when the pool has free ones; wait for Retry-After only when the whole pool is busy.
	actWaitCapacity
	// actQuotaExhausted the account's daily allowance is used up: mark until refresh_at and switch accounts.
	actQuotaExhausted
	// actShapeFallback the body shape was rejected: add the desktop shape and retry once on the same account.
	actShapeFallback
)

// classifyUpstreamError is a pure function: error -> action.
//
// The decision order matters (account terminal states first, then lane/quota/capacity, and generic retryability last).
func classifyUpstreamError(e *deepai.HTTPError) upstreamAction {
	switch {
	case e == nil:
		return actReturn
	case e.EmailUnverified():
		return actBlockAndRetry
	case e.SocialLoginRequired():
		return actBlockAndReturn
	case e.MachineRequired():
		return actReturn
	case e.LaneUnsupported():
		return actProbeLane
	case e.QuotaExhausted():
		return actQuotaExhausted
	case e.CapacityWaiting():
		return actWaitCapacity
	case e.BodyRejected():
		return actShapeFallback
	case e.Retryable():
		return actRetryOther
	}
	return actReturn
}

// sameAccountRetryable reports whether this upstream rejection is worth "one more try on the same account".
//
// The criterion is "the account is fine, the path just hiccuped":
//   - 5xx (502 unexpected EOF and the like): one-off failure of the upstream or edge; the account is still usable;
//   - 429: account-level rate limiting; retrying the same account just gets rejected again, so it must switch;
//   - 403 / 400 / 426: policy, semantic, or lane problems; retrying the same account is pointless.
//
// Why this deserves its own function: switching accounts silently pays for a full cold start of the upstream prefix cache.
// In production logs the same session's hit rate is 98-100%, and only the account switches are 0% - cache hits
// discount first-byte latency and upstream cost, and never surface as errors.
func sameAccountRetryable(e *deepai.HTTPError) bool {
	if e == nil {
		return false
	}
	switch e.Status {
	case 500, 502, 503, 504:
		return true
	}
	return false
}

// quotaExhaustedFallback is the recovery wait when theos_exhausted carries no refresh_at.
//
// The upstream text is "They refresh at <RFC3339>" and is usually parseable; when it is not, 6h is used,
// the same order of magnitude as check_in_refused's "Try again tomorrow".
const quotaExhaustedFallback = 6 * time.Hour
