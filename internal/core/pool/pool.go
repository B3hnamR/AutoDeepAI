// Package pool implements pool account selection (group filter + failure-weighted round-robin + quota awareness).
//
// These are business policies, not persistence details; living in store caused:
//   - tests needing a full Store to verify scheduling;
//   - persistence changes for rules like "when is zero quota stale".
//
// Extracted, Scheduler holds no account list; callers pass a snapshot under lock.
package pool

import (
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"autodeepai/internal/core/model"
)

// QuotaStaleAfter is when "zero quota" is stale and needs re-probing.
//
// Newly registered accounts often show 0 at enrollment and get daily quota minutes later
// (see README §6.10). A stale 0 is treated as "unknown" so accounts are never
// permanently excluded from scheduling.
const QuotaStaleAfter = 15 * time.Minute

// Scheduler holds the round-robin cursor for pool selection.
//
// The cursor is atomic rather than int: picking is a per-request hot path, and atomic lets
// the caller (store) pick concurrently under a read lock without a write lock just to advance it.
type Scheduler struct {
	rotate atomic.Int64
}

// New builds a scheduler.
func New() *Scheduler { return &Scheduler{} }

// Pick selects an account by group and health; nil if none available.
//
// Empty group means all groups. Two rounds:
//  1. only accounts with "unknown or > 0 quota" — upstream grants daily free quota per machine,
//     and the pool often has balance=0 accounts that only get a rejection before switching;
//  2. then select from all, so accounts present never hard-block.
//
// Within each round, the least-failing account wins; ties advance the cursor.
func (s *Scheduler) Pick(accounts []*model.Account, group string) *model.Account {
	return s.PickFiltered(accounts, group, nil)
}

// PickFiltered adds an extra filter predicate to Pick.
//
// skip is for temporary exclusions unrelated to health like "slot full" and must be **pure**:
// a second scan runs if the first finds nothing, so one account may be asked twice.
func (s *Scheduler) PickFiltered(accounts []*model.Account, group string, skip func(*model.Account) bool) *model.Account {
	return s.PickFilteredFor(accounts, group, skip, false)
}

// PickFilteredFor adds a hard constraint to PickFiltered: requireQuota.
//
// requireQuota true **skips the fallback round**: paid models (theosPerRequest > 0) must never
// land on balance <= 0 accounts. The old behavior "pick with quota, else fall back to all"
// still chose negative-balance accounts, wasting a 403 theos_exhausted per request,
// then avoided for minutes via the 403 QuotaUntil (2026-11-25 production check).
func (s *Scheduler) PickFilteredFor(accounts []*model.Account, group string, skip func(*model.Account) bool, requireQuota bool) *model.Account {
	group = strings.TrimSpace(group)
	eligible := func(a *model.Account) bool {
		return s.Eligible(a, group) && (skip == nil || !skip(a))
	}
	if a := s.pick(accounts, eligible, true); a != nil {
		return a
	}
	if requireQuota {
		// The pool may have unknown-quota accounts (HasQuota allows unknown), so empty here
		// really means "every schedulable account quota is confirmed non-positive".
		return nil
	}
	return s.pick(accounts, eligible, false)
}

// Eligible reports whether the account is schedulable in the group (enabled / not blocked / quota not exhausted / group matches).
//
// This is the single-account version of the strategy: scheduling, session stickiness (try the bound account first),
// and "any account left" checks must share it, or you get "say there is one, cannot pick it"
// or "bind to a blocked account" inconsistencies.
func (s *Scheduler) Eligible(a *model.Account, group string) bool {
	if a == nil || !a.Enabled {
		return false
	}
	// Upstream policy block (social_login_required) is an account terminal state:
	// polling on just hits a 403 on every request.
	if a.Status == model.StatusBlocked {
		return false
	}
	// Daily quota exhausted (theos_exhausted): out of scheduling until the time, avoiding
	// a wasted 403 per request. Auto-recovers past QuotaUntil with no manual work.
	if a.QuotaUntil > 0 && time.Now().Unix() < a.QuotaUntil {
		return false
	}
	group = strings.TrimSpace(group)
	if group != "" && !strings.EqualFold(a.GroupName(), group) {
		return false
	}
	return true
}

// HasEligible reports whether any schedulable account exists (group / enabled / not blocked),
// ignoring PickFiltered skip. Callers use it to tell "all busy" from "no accounts".
func (s *Scheduler) HasEligible(accounts []*model.Account, group string) bool {
	return s.HasEligibleFor(accounts, group, false)
}

// HasEligibleFor is the strict HasEligible: requireQuota true counts only
// "unknown or > 0 quota" accounts, matching the PickFilteredFor constraint.
func (s *Scheduler) HasEligibleFor(accounts []*model.Account, group string, requireQuota bool) bool {
	group = strings.TrimSpace(group)
	now := time.Now().Unix()
	for _, a := range accounts {
		if a == nil || !a.Enabled || a.Status == model.StatusBlocked {
			continue
		}
		if a.QuotaUntil > 0 && now < a.QuotaUntil {
			continue
		}
		if group != "" && !strings.EqualFold(a.GroupName(), group) {
			continue
		}
		if requireQuota && !HasQuota(a) {
			continue
		}
		return true
	}
	return false
}

// pick selects by "fewest failures + round-robin" among eligible.
//
// needQuota true skips known zero-quota accounts.
func (s *Scheduler) pick(accounts []*model.Account, eligible func(*model.Account) bool, needQuota bool) *model.Account {
	n := len(accounts)
	if n == 0 {
		return nil
	}
	rot := int(s.rotate.Load())
	if rot < 0 || rot >= n {
		rot = 0
	}
	var best *model.Account
	bestIdx := -1
	for i := 0; i < n; i++ {
		idx := (rot + i) % n
		a := accounts[idx]
		if !eligible(a) {
			continue
		}
		if needQuota && !HasQuota(a) {
			continue
		}
		if best == nil || a.Failures < best.Failures {
			best = a
			bestIdx = idx
		}
		if a.Failures == 0 {
			s.rotate.Store(int64((idx + 1) % n))
			return a
		}
	}
	if bestIdx >= 0 {
		s.rotate.Store(int64((bestIdx + 1) % n))
	}
	return best
}

// HasQuota reports whether the account may still have quota.
//
// Conservative: only "probed, enabled, balance parses to 0" counts as exhausted;
// others (unprobed / unparsable / paid) count as possibly usable.
func HasQuota(a *model.Account) bool {
	if a == nil || a.Theos == nil || !a.Theos.Enabled {
		return true
	}
	bal := strings.TrimSpace(a.Theos.Balance)
	if bal == "" {
		return true
	}
	v, err := strconv.ParseFloat(bal, 64)
	if err != nil {
		return true
	}
	if v > 0 {
		return true
	}
	// Negative balance: overdrawn and does not self-correct, only an upstream grant helps. Even a stale snapshot blocks,
	// unless refresh_at has passed (the grant should have been issued, just not snapshotted).
	// On 2026-11-25 only 2 of 17 online accounts had quota_fresh: allowing negatives when "stale"
	// would nullify the paid hard constraint.
	if v < 0 {
		return grantDue(a.Theos.RefreshAt)
	}
	// Zero quota only counts when "just probed".
	if a.Theos.CheckedAt <= 0 {
		return true
	}
	return time.Since(time.Unix(a.Theos.CheckedAt, 0)) > QuotaStaleAfter
}

// grantDue reports whether refresh_at has passed (empty / unparsable treated as passed).
//
// Meaning: "upstream should have granted, snapshot lags" => do not hard-block for no quota.
// Allowing on failure avoids pinning the pool: a wasted 403 beats permanently excluding an account
// for a malformed timestamp.
func grantDue(refreshAt string) bool {
	s := strings.TrimSpace(refreshAt)
	if s == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return true
	}
	return !time.Now().Before(t)
}
