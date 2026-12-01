package poolsvc

import (
	"context"
	"log"
	"sort"
	"strings"
	"time"

	"autodeepai/internal/upstream/deepai"
)

// --- Account quota probing ---

const (
	// probeWorkers caps concurrent batch probes.
	//
	// Serial probing of 20 accounts takes up to 10 minutes (30s timeout each); full concurrency makes
	// the probe itself a control signal; 4 balances speed and restraint in practice.
	probeWorkers = 4

	// QuotaGuardInterval / QuotaGuardBatch are the background quota guard cadence.
	//
	// Only pick "refresh_at passed / never probed / not probed in 6 hours"; steady state
	// generates almost no requests; at the daily refresh the whole pool comes due, drained at 24 / 5 minutes
	// (653 accounts in ~2.3 hours). No full concurrent scan — an obvious
	// control signal that turns probes into traffic.
	QuotaGuardInterval = 5 * time.Minute
	QuotaGuardBatch    = 24

	// GuardStaleAfter is the guard "too old" threshold.
	// Much wider than on-demand: active accounts refresh via inference; the guard is a fallback.
	GuardStaleAfter = 6 * time.Hour

	// MaxCheckinBatch caps accounts per /admin/api/checkin call.
	//
	// All 653 serially takes 11 minutes, beyond browser / reverse-proxy patience; now batches +
	// remaining, and the console continues with remaining (probed checked_at
	// updates to now, so the next batch gets unprobed ones).
	MaxCheckinBatch = 200
)

// probeRetryDelays is the pre-enrollment quota probe backoff.
//
// Enrollment is the only probe blocking callers, and /theos failures are nearly all egress flakiness
// (No exit node / TLS handshake / unexpected EOF); one retry saves most.
var probeRetryDelays = []time.Duration{time.Second}

// quotaRefreshAt parses upstream refresh_at; zero when unparsable.
func quotaRefreshAt(a *deepai.Account) time.Time {
	if a == nil || a.Theos == nil {
		return time.Time{}
	}
	raw := strings.TrimSpace(a.Theos.RefreshAt)
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t
	}
	// Tolerates zoneless variants as UTC (upstream uses RFC3339).
	if t, err := time.Parse("2006-01-02T15:04:05", raw); err == nil {
		return t
	}
	return time.Time{}
}

// NeedsRefresh reports whether the account quota info is untrustworthy.
//
// staleAfter<=0 is strict: only "never probed" and "refresh_at passed",
// for manual checkin stale_only (avoid re-probing just-probed accounts).
func NeedsRefresh(a *deepai.Account, now time.Time, staleAfter time.Duration) bool {
	if a == nil || !a.Enabled {
		return false
	}
	// Cooldown after failure: failures are bursty (egress faults / upstream flakiness);
	// without caching the guard re-probes the same batch every 5 minutes.
	if a.ProbeAfter > now.Unix() {
		return false
	}
	if a.Theos == nil || a.Theos.CheckedAt <= 0 {
		return true
	}
	if rt := quotaRefreshAt(a); !rt.IsZero() && !now.Before(rt) {
		return true
	}
	if staleAfter > 0 && now.Sub(time.Unix(a.Theos.CheckedAt, 0)) >= staleAfter {
		return true
	}
	return false
}

// quotaDueRank gives probe priority: 0 = refresh_at passed (just refreshed, most due),
// 1 = never probed, 2 = merely old.
func quotaDueRank(a *deepai.Account, now time.Time) int {
	if rt := quotaRefreshAt(a); !rt.IsZero() && !now.Before(rt) {
		return 0
	}
	if a.Theos == nil || a.Theos.CheckedAt <= 0 {
		return 1
	}
	return 2
}

// SortByDue puts the most due accounts first (ties by checked_at ascending).
//
// Batch probing relies on it: probing only the first N, fresh and never-probed come first,
// so budget is not spent on already-fresh accounts.
func SortByDue(accts []*deepai.Account, now time.Time) {
	sort.SliceStable(accts, func(i, j int) bool {
		ri, rj := quotaDueRank(accts[i], now), quotaDueRank(accts[j], now)
		if ri != rj {
			return ri < rj
		}
		return checkedAt(accts[i]) < checkedAt(accts[j])
	})
}

func checkedAt(a *deepai.Account) int64 {
	if a == nil || a.Theos == nil {
		return 0
	}
	return a.Theos.CheckedAt
}

// cooldownLeft returns remaining probe cooldown (0 when none / expired).
//
// Log only: makes "retry in %s" clear so ops do not dig ProbeAfter.
func cooldownLeft(a *deepai.Account) time.Duration {
	if a == nil || a.ProbeAfter <= 0 {
		return 0
	}
	left := time.Until(time.Unix(a.ProbeAfter, 0))
	if left <= 0 {
		return 0
	}
	// Logs need no sub-second precision; rounding is more readable.
	return left.Round(time.Second)
}

// ClaimProbe takes an account probe slot; false if one is running.
//
// Three paths probe the same batch: manual checkin, delayed post-enroll re-probe, on-demand
// re-probe. Without dedup they stack and hit one account three times.
func (p *Service) ClaimProbe(id string) bool {
	if strings.TrimSpace(id) == "" {
		return false
	}
	p.probeMu.Lock()
	defer p.probeMu.Unlock()
	if p.probing == nil {
		p.probing = map[string]struct{}{}
	}
	if _, busy := p.probing[id]; busy {
		return false
	}
	p.probing[id] = struct{}{}
	return true
}

// ReleaseProbe returns a probe slot.
func (p *Service) ReleaseProbe(id string) {
	p.probeMu.Lock()
	delete(p.probing, id)
	p.probeMu.Unlock()
}

// Probing returns the current in-flight probe count (console / tests).
func (p *Service) Probing() int {
	p.probeMu.Lock()
	defer p.probeMu.Unlock()
	return len(p.probing)
}

// Outcome is one account probe result.
type Outcome struct {
	Account   *deepai.Account
	Allowance *deepai.Allowance
	Err       error
	// Skipped means a probe was already running and upstream was not hit.
	Skipped bool
}

// ProbeBatch probes a batch with bounded concurrency; results align by index.
//
// strict=true records failures in account state (manual probe: user wants to know which is unusable);
// strict=false trusts only successes (auto re-probe: a hiccup should not mark a serving
// account error, nor bump Failures and skew scheduling).
func (p *Service) ProbeBatch(ctx context.Context, accts []*deepai.Account, timeout time.Duration, strict bool) []Outcome {
	out := make([]Outcome, len(accts))
	indexes := make([]int, 0, len(accts))
	for i, a := range accts {
		if a == nil {
			continue
		}
		out[i].Account = a
		if !p.ClaimProbe(a.ID) {
			out[i].Skipped = true
			continue
		}
		indexes = append(indexes, i)
	}
	if len(indexes) == 0 {
		return out
	}
	defer func() {
		for _, i := range indexes {
			p.ReleaseProbe(accts[i].ID)
		}
	}()

	parallelFor(ctx, probeWorkers, len(indexes), func(ctx context.Context, k int) {
		i := indexes[k]
		a := accts[i]
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		// Global in-flight cap: manual, guard, on-demand share 4 slots.
		select {
		case p.probeSem <- struct{}{}:
			defer func() { <-p.probeSem }()
		case <-cctx.Done():
			return
		}
		al, err := p.clientFor(a).Theos(cctx, a)
		out[i].Allowance, out[i].Err = al, err
		// Policy block / check-in limit are independent of strict: not "quota probe failure"
		// but account terminal states and silent locks to apply. Previously "!strict early return" came first,
		// so auto batches (guard / enroll re-probe) never marked accounts asked to switch to
		// Google/Apple sign-in as blocked — relying on an hourly backoff retry,
		// while hot-path ProbeAsync did block, the paths disagreed.
		if deepai.IsSocialLoginRequired(err) {
			p.Block(a.ID, err.Error())
			return
		}
		// Check-in rate limit is not a bad account: inference works, just no more check-in today.
		// Lock quota probing so the guard does not hit a 403 every 5 minutes.
		if deepai.IsCheckInRefused(err) {
			p.LockProbe(a.ID, time.Now().Add(deepai.CheckInRefusedLock), err.Error())
			return
		}
		if err != nil && !strict {
			// Auto batches also need backoff (returning here writes no state, or the next
			// NeedsRefresh picks it again immediately).
			p.RecordProbeFailure(a.ID)
			return
		}
		p.SetAllowance(a.ID, al, err)
	})

	// Nothing to save when all were deduped.
	if len(indexes) > 0 {
		p.Save()
	}
	return out
}

// ProbeAccounts probes a batch and persists (ignores per-item results).
func (p *Service) ProbeAccounts(accts []*deepai.Account) {
	p.ProbeBatch(context.Background(), accts, 20*time.Second, true)
}

// ProbeAndSave probes one account and persists (blocking; callers are usually in background).
func (p *Service) ProbeAndSave(a *deepai.Account) {
	p.ProbeAccounts([]*deepai.Account{a})
}

// ProbeAndSaveAsync probes one account in background and registers on quotaWG.
//
// Add must precede the goroutine: the probe writes memory then Save(); a test returning early
// exits and background persistence races t.TempDir() cleanup, showing on CI as
// "TempDir RemoveAll cleanup: directory not empty".
func (p *Service) ProbeAndSaveAsync(a *deepai.Account) {
	if a == nil {
		return
	}
	p.quotaWG.Add(1)
	go func() {
		defer p.quotaWG.Done()
		p.ProbeAndSave(a)
	}()
}

// ProbeBatchAsync probes a batch in background and registers on quotaWG.
//
// Admin actions (e.g. assigning a machine fingerprint) change state and trigger a re-probe; that
// is outside the request scope, so exit must wait for it to persist.
func (p *Service) ProbeBatchAsync(accts []*deepai.Account) {
	if len(accts) == 0 {
		return
	}
	p.quotaWG.Add(1)
	go func() {
		defer p.quotaWG.Done()
		p.ProbeAccounts(accts)
	}()
}

// ProbeAsync refreshes one account quota in background; returns whether started.
//
// Take slots synchronously before the goroutine: otherwise each request starts one that exits at once,
// a pointless scheduling storm under load.
func (p *Service) ProbeAsync(a *deepai.Account) bool {
	if a == nil || !p.ClaimProbe(a.ID) {
		return false
	}
	// Give up without a global slot: leave stale quota for the next round (guard or next request),
	// not queueing on the hot path nor stacking probes into a control signal.
	select {
	case p.probeSem <- struct{}{}:
	default:
		p.ReleaseProbe(a.ID)
		return false
	}
	p.quotaWG.Add(1)
	go func() {
		defer p.quotaWG.Done()
		defer func() { <-p.probeSem }()
		defer p.ReleaseProbe(a.ID)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		al, err := p.clientFor(a).Theos(ctx, a)
		if err != nil {
			// Auto re-probe failure does not change account state: inference does not depend on it,
			// and writing transient errors to Status/Failures only misleads scheduling.
			// But social_login_required is a policy terminal state and must persist so scheduling stops.
			if deepai.IsSocialLoginRequired(err) {
				p.Block(a.ID, err.Error())
				if saveErr := p.store.Save(); saveErr != nil {
					log.Printf("[quota] failed to save policy block state: %v", saveErr)
				}
				log.Printf("[quota] %s was required by upstream to switch to Google/Apple sign-in (social_login_required)", a.Name)
				return
			}
			// Backoff must remain: otherwise quota is always stale and every selecting request re-probes,
			// turning the hot path into a /theos storm.
			p.RecordProbeFailure(a.ID)
			if saveErr := p.store.Save(); saveErr != nil {
				log.Printf("[quota] failed to save probe backoff: %v", saveErr)
			}
			log.Printf("[quota] %s quota re-probe failed (no scheduling impact, retry in %s): %v",
				a.Name, cooldownLeft(p.store.Account(a.ID)), err)
			return
		}
		p.SetAllowance(a.ID, al, nil)
		if err := p.store.Save(); err != nil {
			log.Printf("[quota] failed to save re-probe result: %v", err)
		}
	}()
	return true
}

// ReprobeStale probes stale accounts and returns the count actually started.
//
// limit<=0 is unlimited (tests); production uses QuotaGuardBatch.
func (p *Service) ReprobeStale(ctx context.Context, limit int) int {
	now := time.Now()
	accts := p.store.Accounts()
	due := make([]*deepai.Account, 0, len(accts))
	for _, a := range accts {
		if NeedsRefresh(a, now, GuardStaleAfter) {
			due = append(due, a)
		}
	}
	if len(due) == 0 {
		return 0
	}
	SortByDue(due, now)
	if limit > 0 && len(due) > limit {
		due = due[:limit]
	}
	out := p.ProbeBatch(ctx, due, 20*time.Second, false)
	probed := 0
	for _, o := range out {
		if o.Account != nil && !o.Skipped {
			probed++
		}
	}
	return probed
}

// ProbeAccountQuota probes one account quota; retries a transient error once (enrollment only, blocking).
func (p *Service) ProbeAccountQuota(acct *deepai.Account) (*deepai.Allowance, error) {
	var al *deepai.Allowance
	err := retryDo(context.Background(), probeRetryDelays, deepai.IsTransient, func(parent context.Context) error {
		ctx, cancel := context.WithTimeout(parent, 20*time.Second)
		defer cancel()
		got, err := p.clientFor(acct).Theos(ctx, acct)
		if err != nil {
			return err
		}
		al = got
		return nil
	})
	if err != nil {
		return nil, err
	}
	return al, nil
}
