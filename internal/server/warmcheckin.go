package server

import (
	"context"
	"sync"
	"time"

	"autodeepai/internal/platform/logx"
	"autodeepai/internal/upstream/deepai"
)

// warmCheckInBudget is the per-attempt budget for background warm-up.
//
// Longer than the hot path (2.5s in production): warm-up is not on any request's critical path, so a generous
// budget actually lets the nonce callback succeed. Raised from 10s to 20s online on 2026-11-24: residential proxies
// measured **cold start** at 6-8s (see the proxyProbeTimeout comment in proxyhealth.go), plus
// TLS and upstream RTT, a 10s budget had every warm-up round just barely exhausting it (in 18 minutes online
// 16/16 timed out, ms ~= 10002); while the hot path / manual probes reuse established connections and finish in 0.5-1s.
// Better to let warm-up wait longer per attempt than fail once every 30s forever.
const warmCheckInBudget = 20 * time.Second

// warmCheckInDefault is the max accounts processed per warm-up round.
//
// With 16 accounts and a half-life of seconds/2 (default 300s), only 1-2 accounts fall due per minute in steady state;
// a cap of 4 is enough to absorb due check-ins ahead of time without saturating the proxy at startup.
const warmCheckInDefault = 4

// Backoff parameters after warm-up failures: 1/2/3/4/5+ consecutive failures -> 2m / 4m / 8m / 16m / 20m.
//
// Why backoff: "check-in due" is not "upstream down"; an egress with slow cold start retrying every
// 30s just wastes one /theos call and one log line per minute. Backoff affects **warm-up only** —
// the hot path's EnsureCheckIn keeps trying with its own budget, semantics unchanged.
const (
	warmCooldownBase       = 2 * time.Minute
	warmCooldownMax        = 20 * time.Minute
	warmCooldownMaxEntries = 4096
)

// warmCooldown is the "warm-up failure backoff table" (keyed by account ID).
//
// Zero value usable (map created lazily). Only consecutive failure counts are stored; the backoff window derives from the count.
// One success deletes the entry; the next due check-in warms up normally.
type warmCooldown struct {
	mu sync.Mutex
	m  map[string]warmCooldownEntry
}

type warmCooldownEntry struct {
	fails int
	until time.Time
}

// allow reports whether the account may warm up now (not inside a backoff window).
func (c *warmCooldown) allow(id string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[id]
	return !ok || !now.Before(e.until)
}

// note records one warm-up outcome: success resets, failure backs off at warmCooldownBase*2^(n-1).
func (c *warmCooldown) note(id string, ok bool, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ok {
		delete(c.m, id) // delete on a nil map is a no-op
		return
	}
	if c.m == nil {
		c.m = make(map[string]warmCooldownEntry)
	}
	if len(c.m) >= warmCooldownMaxEntries {
		c.evictLocked(now)
	}
	e := c.m[id]
	e.fails++
	d := warmCooldownBase
	for i := 1; i < e.fails && d < warmCooldownMax; i++ {
		d *= 2
	}
	if d > warmCooldownMax {
		d = warmCooldownMax
	}
	e.until = now.Add(d)
	c.m[id] = e
}

// fails returns the consecutive failure count (0 = healthy).
func (c *warmCooldown) fails(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[id].fails
}

// evictLocked removes expired entries; if it is still full afterwards the pool size is abnormal and it resets outright.
func (c *warmCooldown) evictLocked(now time.Time) {
	for k, e := range c.m {
		if !now.Before(e.until) {
			delete(c.m, k)
		}
	}
	if len(c.m) >= warmCooldownMaxEntries {
		c.m = make(map[string]warmCooldownEntry)
	}
}

// WarmCheckIns performs one background /theos call for accounts whose check-in is due (hot-path warm-up).
//
// Why it is worth doing: check-in is a synchronous pre-inference call (the nonce callback is how the upstream
// validates a real client; it cannot move after inference). In 37 hours online on 2026-11-22 it blocked 940 requests,
// some exhausting the full 10s budget. Once "due" is absorbed in the background, the hot path still calls
// EnsureCheckIn (semantics preserved), but it usually returns immediately because the half-life has not elapsed.
//
// Semantics boundaries:
//   - only enabled accounts; blocked / unverified accounts are untouched (warm-up must not add risk);
//   - silent failure: warm-up is pure optimization; no account error marks, no effect on requests;
//   - shares EnsureCheckIn's criteria and idempotency lock with the hot path, so /theos is never double-hit;
//   - after consecutive failures (typically cold-start egress exhausting the budget), back off via s.warm instead of retrying every round.
func (s *Server) WarmCheckIns(ctx context.Context, limit, workers int) int {
	if s == nil || s.Store == nil {
		return 0
	}
	if limit <= 0 {
		limit = warmCheckInDefault
	}
	if workers <= 0 {
		workers = 2
	}
	if workers > limit {
		workers = limit
	}

	type task struct {
		acct   *deepai.Account
		client *deepai.Client
	}
	var pending []task
	now := time.Now()
	for _, a := range s.Store.Accounts() {
		if a == nil || !a.Enabled {
			continue
		}
		// In backoff: skip upstream this round, saving a doomed-to-timeout /theos and a log line.
		if !s.warm.allow(a.ID, now) {
			continue
		}
		c := s.clientFor(a)
		if !c.CheckInDue(a) {
			continue
		}
		pending = append(pending, task{acct: a, client: c})
		if len(pending) >= limit {
			break
		}
	}
	if len(pending) == 0 {
		return 0
	}

	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	done := 0
	var mu sync.Mutex
	for _, t := range pending {
		wg.Add(1)
		go func(t task) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			out := t.client.EnsureCheckInWithin(ctx, t.acct, warmCheckInBudget)
			if !out.Attempted {
				return
			}
			s.warm.note(t.acct.ID, out.Err == nil, time.Now())
			mu.Lock()
			done++
			mu.Unlock()
			if out.Err != nil {
				// Include out.Err: with only timed_out you cannot tell whether "our budget" or
				// a reset CONNECT / upstream 5xx caused it; production got stuck exactly here on 2026-11-24.
				logx.Info("check-in warm-up incomplete (does not affect inference)",
					"account", acctLabel(t.acct),
					"ms", out.Waited.Milliseconds(),
					"timed_out", out.TimedOut,
					"fails", s.warm.fails(t.acct.ID),
					"err", out.Err)
			}
		}(t)
	}
	wg.Wait()
	return done
}
