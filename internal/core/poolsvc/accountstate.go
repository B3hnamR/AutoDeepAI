package poolsvc

import (
	"context"
	"errors"
	"time"

	"autodeepai/internal/core/model"
)

// --- Account state transitions ---
//
// These lived in internal/store: persistence also carried "how a call result is
// recorded on an account" policy (transient errors not error, blocks as blocked, probe failures
// back off). Reading a pool issue jumped across store / pool / poolsvc.
//
// Now: store only provides locked primitives (UpdateAccount / UpdateAccounts / Save),
// and all transition **decisions** live here. Persistence timing stays with callers (no Save here),
// as before.

// MarkResult records one account call result.
//
// Whether a failure marks the account error is decided by immediate: the caller already knows to record
// a hard failure with true; otherwise use MarkFailure (which judges transience).
func (p *Service) MarkResult(id string, ok bool, note string) {
	p.markResult(id, ok, note, false)
}

// MarkFailure records a failure with an error object.
//
// Transient failures (EOF / 429 / 5xx / capacity rejection / check-in limit) only bump Failures and
// last_err, **without touching status**: one hiccup must not keep the account unhealthy on the console
// (docs/changes.md §45).
func (p *Service) MarkFailure(id string, err error) {
	if err == nil {
		return
	}
	// Canceled context = we abandoned the request (client disconnect / caller teardown),
	// not the account.
	if errors.Is(err, context.Canceled) {
		return
	}
	p.markResult(id, false, err.Error(), model.Transient(err))
}

// markResult is the shared implementation of MarkResult / MarkFailure.
func (p *Service) markResult(id string, ok bool, note string, transient bool) {
	p.store.UpdateAccount(id, func(a *model.Account) {
		now := time.Now().Unix()
		a.LastUsed = now
		if ok {
			a.Failures = 0
			a.Status = "ok"
			a.LastErr = ""
			a.LastErrAt = 0
			// A successful inference means quota recovered (or the 403 was historical noise).
			a.QuotaUntil = 0
			// Note: ProbeAfter is not cleared here — successful inference does not mean /theos succeeds.
			// Check-in-limited accounts "can infer, cannot check in"; clearing cooldown makes the background guard
			// hit a 403 every minute again. SetAllowance resets it on success.
			if note != "" {
				a.Note = note
			}
			return
		}
		a.Failures++
		a.LastErr = note
		a.LastErrAt = now
		if !transient {
			a.Status = model.StatusError
		}
	})
}

// RecoverStaleErrors reverts error accounts "unseen for a long time" to ok, returning the count.
//
// status drives display and sorting; lazy AccountReady alone leaves list red dots
// and the top badge out of sync. The background runs it every 30s (O(n), same order as accounts).
//
// blocked untouched: it does not self-heal and needs a successful /theos or manual work.
func (p *Service) RecoverStaleErrors(now time.Time) int {
	return p.store.UpdateAccounts(func(a *model.Account) bool {
		if a.Status != model.StatusError {
			return false
		}
		if now.Sub(time.Unix(a.LastErrAt, 0)) < model.ErrorStaleAfter {
			return false
		}
		// Keep last_err / failures as history; only revert "healthy now".
		a.Status = "ok"
		return true
	})
}

// Block marks the account as "upstream policy block" (currently social_login_required).
//
// Unlike plain failures: not network/quota, account switching does not save it. The scheduler skips
// blocked until a successful /theos sets it back to ok (see SetAllowance).
func (p *Service) Block(id, reason string) {
	p.store.UpdateAccount(id, func(a *model.Account) {
		a.LastUsed = time.Now().Unix()
		a.Status = model.StatusBlocked
		a.LastErr = reason
		if a.Failures < 1 {
			a.Failures = 1
		}
	})
}

// MarkQuotaExhausted marks the account "daily quota used up"; the scheduler skips it until until.
//
// Unlike Block: self-healing (auto-recovers), no manual work,
// and the console should not show it as "policy blocked".
func (p *Service) MarkQuotaExhausted(id string, until time.Time) {
	p.store.UpdateAccount(id, func(a *model.Account) {
		a.QuotaUntil = until.Unix()
		a.LastErr = "daily quota used up (recovers at " + until.Format(time.RFC3339) + ")"
		a.LastErrAt = time.Now().Unix()
	})
}

// ClearQuotaExhausted clears the quota mark (on detected recovery).
func (p *Service) ClearQuotaExhausted(id string) {
	p.store.UpdateAccount(id, func(a *model.Account) { a.QuotaUntil = 0 })
}

// SetAllowance caches one quota probe result.
func (p *Service) SetAllowance(id string, al *model.Allowance, err error) {
	p.store.UpdateAccount(id, func(a *model.Account) {
		a.LastUsed = time.Now().Unix()
		if err != nil {
			// Transient errors (EOF / 429 / check-in limit) must not flag the account error:
			// probe failures are often bursty egress flakiness, not a broken account.
			if !model.Transient(err) {
				a.Status = model.StatusError
			}
			a.LastErr = err.Error()
			a.LastErrAt = time.Now().Unix()
			a.Failures++
			bumpProbeBackoff(a)
			return
		}
		a.Theos = al
		a.Status = "ok"
		a.LastErr = ""
		a.LastErrAt = 0
		a.Failures = 0
		a.ProbeFailures = 0
		a.ProbeAfter = 0
	})
}

// RecordProbeFailure records an "automatic re-probe" failure: advances backoff only, no scheduling state.
//
// Unlike the SetAllowance error branch: this comes from on-demand probes on the inference path; one egress
// hiccup must not make the scheduler judge it broken or overwrite a more specific console reason.
//
// But backoff **must** remain: without ProbeAfter NeedsRefresh is always true,
// and every request selecting it re-probes (measured 323/hour, docs/changes.md §61).
func (p *Service) RecordProbeFailure(id string) {
	p.store.UpdateAccount(id, func(a *model.Account) { bumpProbeBackoff(a) })
}

// LockProbe silently locks the account quota probe (currently check_in_refused).
//
// Unlike plain failures: upstream is fine and inference works, only the daily restart count is exhausted;
// locking avoids repeated 403s from the guard and pre-inference check-in.
func (p *Service) LockProbe(id string, until time.Time, note string) {
	p.store.UpdateAccount(id, func(a *model.Account) {
		a.LastUsed = time.Now().Unix()
		if until.Unix() > a.ProbeAfter {
			a.ProbeAfter = until.Unix()
		}
		if note != "" {
			a.LastErr = note
		}
	})
}

// bumpProbeBackoff advances probe backoff (caller holds the lock).
func bumpProbeBackoff(a *model.Account) {
	a.ProbeFailures++
	a.ProbeAfter = time.Now().Add(probeBackoff(a.ProbeFailures)).Unix()
}

// probeBackoff gives cooldown after consecutive probe failures: 2min -> 10min -> 1h (capped).
//
// Without caching failures, the guard re-probes the same failed batch every 5 minutes;
// failures are often bursty (egress faults / upstream flakiness), a constant
// /theos storm at 653 accounts. Same constraint as "check-in is a finite resource" in docs/recon.md.
func probeBackoff(consecutive int) time.Duration {
	switch {
	case consecutive <= 1:
		return 2 * time.Minute
	case consecutive == 2:
		return 10 * time.Minute
	default:
		return time.Hour
	}
}
