package poolsvc

import (
	"io"
	"sync"

	"autodeepai/internal/core/model"
	"autodeepai/internal/core/pool"
)

// MaxInFlightPerAccount is the per-account concurrent upstream request cap.
//
// Scheduling only decides "who this round"; it does not prevent concurrency concentrating on a few accounts;
// at 12 concurrency all may land on 1~2 accounts, a long tail once upstream limits.
const MaxInFlightPerAccount = 2

// Pick scans the pool for an account with a free in-flight slot.
//
// When prefer is non-empty it is tried first (stickiness, see sticky.go): if still schedulable with
// a free slot, use it. Failure (blocked / exhausted / full) silently falls back to round-robin —
// stickiness is never a hard constraint.
//
// Cannot greedily pick max_retries times: at saturation attempts mostly hit busy accounts,
// returning 429 while free slots remain (docs/performance.md §14).
// The third return marks whether any account is selectable: distinguishing "all busy" from "none schedulable",
// the latter letting callers give an actionable reason (social_login / unverified...).
//
// Key points: selection reads once in store (copying only the chosen one); busy accounts are excluded by a pure predicate;
// Acquire only handles the narrow check-to-acquire race, excluding and retrying on failure.
func (p *Service) Pick(group, prefer string) (*model.Account, bool, bool) {
	return p.pickWith(group, prefer, nil, false)
}

// PickAvoiding picks among candidates not excluded by avoid; if that empties the pool
// (or there are no candidates), it falls back to regular scheduling ignoring avoid.
//
// Typical use: an egress proxy is cooling (see proxy.Health); prefer another account,
// but still use the only remaining one — a known-slow egress beats
// a 429 (online 2026-11-22: 16 accounts each bound to a residential proxy,
// often with two or three egresses timing out at once).
func (p *Service) PickAvoiding(group, prefer string, avoid func(*model.Account) bool) (*model.Account, bool, bool) {
	return p.PickAvoidingFor(group, prefer, avoid, false)
}

// PickAvoidingFor is the strict PickAvoiding: requireQuota true means
// confirmed non-positive balance accounts neither schedule nor accept sticky hits.
//
// Paid models (theosPerRequest > 0) must use it: otherwise a negative-balance account is still
// selected (old versions "picked with quota, else all"), wasting an upstream 403
// theos_exhausted per request.
func (p *Service) PickAvoidingFor(group, prefer string, avoid func(*model.Account) bool, requireQuota bool) (*model.Account, bool, bool) {
	if avoid != nil {
		if a, ok, candidates := p.pickWith(group, prefer, avoid, requireQuota); ok || !candidates {
			return a, ok, candidates
		}
	}
	return p.pickWith(group, prefer, nil, requireQuota)
}

// pickWith is the Pick body; avoid non-nil excludes extra accounts.
func (p *Service) pickWith(group, prefer string, avoid func(*model.Account) bool, requireQuota bool) (*model.Account, bool, bool) {
	if prefer != "" {
		if a := p.store.PreferredAccount(prefer, group); a != nil && (avoid == nil || !avoid(a)) &&
			(!requireQuota || pool.HasQuota(a)) && p.Acquire(a.ID) {
			return a, true, true
		}
	}
	// excluded is a slice not a map: retries only happen on a check-acquire collision, usually 0~1,
	// and a slice avoids a map allocation on a per-request hot path.
	var excluded []string
	skip := func(a *model.Account) bool {
		for _, id := range excluded {
			if id == a.ID {
				return true
			}
		}
		if avoid != nil && avoid(a) {
			return true
		}
		return p.Busy(a.ID)
	}
	for {
		a, candidates := p.store.PickAccountFor(group, skip, requireQuota)
		if a == nil {
			return nil, false, candidates
		}
		if p.Acquire(a.ID) {
			return a, true, true
		}
		// Race: filled by another after the predicate saw it free, before acquisition. Exclude and continue.
		excluded = append(excluded, a.ID)
	}
}

// Busy reports whether in-flight slots are full (read-only).
func (p *Service) Busy(id string) bool {
	p.inflightMu.Lock()
	defer p.inflightMu.Unlock()
	return p.inflight[id] >= MaxInFlightPerAccount
}

// Acquire tries to take an in-flight slot; false when full.
func (p *Service) Acquire(id string) bool {
	p.inflightMu.Lock()
	defer p.inflightMu.Unlock()
	if p.inflight == nil {
		p.inflight = map[string]int{}
	}
	if p.inflight[id] >= MaxInFlightPerAccount {
		return false
	}
	p.inflight[id]++
	return true
}

// Release returns an in-flight slot.
func (p *Service) Release(id string) {
	p.inflightMu.Lock()
	defer p.inflightMu.Unlock()
	if p.inflight[id] <= 0 {
		delete(p.inflight, id)
		return
	}
	p.inflight[id]--
	if p.inflight[id] == 0 {
		delete(p.inflight, id)
	}
}

// InFlight returns the number of accounts holding in-flight slots (console / tests).
func (p *Service) InFlight() int {
	p.inflightMu.Lock()
	defer p.inflightMu.Unlock()
	return len(p.inflight)
}

// HasFree reports whether any account has a free in-flight slot.
//
// After 409 it separates "switch now" from "pool full, wait": previously always
// sleeping(Retry-After) before switching, wasting up to 30s and the 90s non-stream budget.
// A single pointer scan + map lookup, no pool copy.
func (p *Service) HasFree() bool {
	return p.store.AnySchedulable(func(a *model.Account) bool {
		return !p.Busy(a.ID)
	})
}

// releaseBody returns the in-flight slot when the body closes.
//
// All upstream call sites defer resp.Body.Close(), so slots release with Body:
// streaming can last minutes, so do not release on connect.
type releaseBody struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (b *releaseBody) Close() error {
	b.once.Do(b.release)
	return b.ReadCloser.Close()
}

// WrapBody wraps the upstream body: Close releases the account in-flight slot.
func (p *Service) WrapBody(rc io.ReadCloser, accountID string) io.ReadCloser {
	if rc == nil {
		return nil
	}
	return &releaseBody{ReadCloser: rc, release: func() { p.Release(accountID) }}
}
