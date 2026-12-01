package poolsvc

import (
	"context"
	"errors"
	"log"
	"strconv"
	"strings"
	"time"

	"autodeepai/internal/core/credimport"
	"autodeepai/internal/core/model"
)

// MarkVerified marks the account email verified (locating by ID or email).
func (p *Service) MarkVerified(id, email string) error {
	// Idempotent: setting true repeatedly is harmless.
	mark := func(a *model.Account) { a.EmailVerified = true }

	// Locate by ID first; reruns may have stale ledger IDs, so fall back to email.
	if id = strings.TrimSpace(id); id != "" && p.store.UpdateAccount(id, mark) {
		return p.store.Save()
	}
	if want := strings.TrimSpace(email); want != "" {
		for _, a := range p.store.Accounts() {
			if strings.EqualFold(a.Email, want) && p.store.UpdateAccount(a.ID, mark) {
				return p.store.Save()
			}
		}
	}
	return errors.New("account not found")
}

// EnrollRegistration is the only enrollment write entry (shared by admin API and browser login).
func (p *Service) EnrollRegistration(reg model.Registration, al *model.Allowance) (string, bool, error) {
	acct, err := credimport.AccountFromRegistration(reg)
	if err != nil {
		return "", false, err
	}
	now := time.Now().Unix()
	acct.Status = "ok"
	acct.LastUsed = now
	acct.LastVerified = now
	acct.Failures = 0
	acct.LastErr = ""
	if al != nil {
		acct.Theos = al
	}

	isNew := p.store.UpsertAccount(acct)
	// Upsert keeps old runtime state; write this verification result back explicitly.
	p.store.UpdateAccount(acct.ID, func(stored *model.Account) {
		stored.Status = "ok"
		stored.Failures = 0
		stored.LastErr = ""
		stored.LastUsed = now
		stored.LastVerified = now
		stored.EmailVerified = reg.EmailVerified
		stored.Plan = reg.Plan
		if al != nil {
			stored.Theos = al.Clone()
		}
	})
	if err := p.store.Save(); err != nil {
		return "", isNew, err
	}

	// Newly registered accounts often have no daily quota issued yet: /theos returns
	// balance=0, but the same Key returns 200 minutes later. Without re-probe, that 0 is
	// cached as fact and scheduling skips the account long-term.
	if al == nil || !PositiveQuota(al) {
		p.ScheduleQuotaReprobe(acct.ID)
	}
	return acct.ID, isNew, nil
}

// PositiveQuota reports whether quota is clearly above 0.
//
// Unparsable / missing is "unknown" (false): better one extra probe
// than to declare a usable account dead.
func PositiveQuota(al *model.Allowance) bool {
	if al == nil || !al.Enabled {
		return false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(al.Balance), 64)
	return err == nil && v > 0
}

// AllowanceFromEnroll builds the quota snapshot carried at enrollment.
//
// Upstream often returns balance=0 for a fresh account (daily quota follows). This 0 is not
// "confirmed exhausted" but "unknown": caching it as confirmed excludes it for up to 15 minutes
// (R2: immediate load test after a new batch let only 12~15 of 50 be selected,
// data plane covered only 19/50). So leave CheckedAt 0 on zero quota, letting pool.HasQuota
// allow "unknown"; real exhaustion gets rejected and failing accounts auto-deprioritized.
func AllowanceFromEnroll(balance, granted, refreshAt string) *model.Allowance {
	al := &model.Allowance{Enabled: true, Balance: balance, Granted: granted, RefreshAt: refreshAt}
	if !PositiveQuota(al) {
		return al
	}
	al.CheckedAt = time.Now().Unix()
	return al
}

// quotaReprobeDelays is the re-probe backoff for zero quota after enrollment.
//
// Measured (R2): only 12~15 of 50 new accounts got quota at enrollment;
// the old 3/6/12-minute sequence only reached 47/50 by minute 9. With 45s/2min/6min,
// the "schedulable" gap shrank from 9 minutes to under 1; stops on positive quota.
var quotaReprobeDelays = []time.Duration{45 * time.Second, 2 * time.Minute, 6 * time.Minute}

// ScheduleQuotaReprobe asynchronously re-probes an account quota (only while still 0).
//
// One goroutine per account with a bounded count, no self-amplification.
func (p *Service) ScheduleQuotaReprobe(id string) {
	if strings.TrimSpace(id) == "" {
		return
	}
	delays := p.quotaReprobeDelays
	if len(delays) == 0 {
		return
	}
	p.quotaWG.Add(1)
	go func() {
		defer p.quotaWG.Done()
		for _, d := range delays {
			// Interruptible by shutdown: backoff is up to 12 minutes and must not block exit.
			if !p.sleepOrStop(d) {
				return
			}
			a := p.store.Account(id)
			if a == nil {
				return // deleted
			}
			if PositiveQuota(a.Theos) {
				return // probed by another path meanwhile
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			al, err := p.clientFor(a).Theos(ctx, a)
			cancel()
			p.SetAllowance(id, al, err)
			if err := p.store.Save(); err != nil {
				log.Printf("[quota] failed to save re-probe result: %v", err)
			}
			if err == nil && PositiveQuota(al) {
				log.Printf("[quota] %s re-probe got quota: balance=%s granted=%s", a.Name, al.Balance, al.Granted)
				return
			}
		}
	}()
}

// SetQuotaReprobeDelays overrides the post-enrollment re-probe backoff (nil / empty = off).
//
// Unused in production: kept so tests can inject millisecond backoff and troubleshooting can disable
// the "auto re-probe after enrollment" background path.
func (p *Service) SetQuotaReprobeDelays(d []time.Duration) {
	p.quotaReprobeDelays = d
}
