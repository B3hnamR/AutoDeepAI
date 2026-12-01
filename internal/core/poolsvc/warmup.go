package poolsvc

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"sync/atomic"
	"time"

	"autodeepai/internal/core/model"
)

const (
	// WarmWorkers caps warmup concurrency: no need for many with few egresses,
	// nor to saturate proxies at startup with many.
	WarmWorkers = 4
	// WarmTimeout is the per-egress warmup budget (including proxy handshake).
	WarmTimeout = 10 * time.Second
)

// WarmUp hits `/models` once per egress actually seen in the pool, finishing
// DNS / TCP / TLS (and proxy CONNECT) ahead of time.
//
// Why worthwhile: the first real inference pays the whole handshake. In r2 load tests, cold start
// p90 was 4129ms versus ~2000ms warm; `/models` burns no Theos and is the only "free but full
// path" endpoint.
//
// Since 2026-11-14 /models needs an Api-Key, so each egress takes **one real account on it** to warm
// up (not an empty account with only a Proxy); 401 still counts as success — it already
// proves DNS/TCP/TLS/proxy CONNECT all work, the account just has no Key.
//
// Semantics: warm only egresses of enabled accounts (including "direct"), once per egress;
// fail silently (warmup is pure optimization); returns successful egress count.
func (p *Service) WarmUp(ctx context.Context) int {
	byEgress := map[string]*model.Account{}
	for _, a := range p.store.Accounts() {
		if a == nil || !a.Enabled {
			continue
		}
		// Empty means direct (direct client); it is an independent egress here.
		if _, seen := byEgress[a.Proxy]; !seen {
			byEgress[a.Proxy] = a
		}
	}

	targets := make([]string, 0, len(byEgress))
	for proxy := range byEgress {
		targets = append(targets, proxy)
	}
	// Fixed order keeps logs and tests consistent and avoids startup order jitter.
	sort.Strings(targets)

	var ok atomic.Int64
	parallelFor(ctx, WarmWorkers, len(targets), func(ctx context.Context, i int) {
		attempt, cancel := context.WithTimeout(ctx, WarmTimeout)
		defer cancel()
		acct := byEgress[targets[i]]
		client := p.clientFor(acct)
		if _, _, err := client.FetchModels(attempt, acct); err != nil && !warmReachable(err) {
			return
		}
		ok.Add(1)
	})
	return int(ok.Load())
}

// warmReachable judges whether a warmup failure means "the path already works".
//
// 401 = upstream wants a Key and the account here lacks one (or it expired): DNS/TCP/TLS and proxy
// CONNECT already succeeded, achieving the same goal. 5xx / timeout are real failures.
func warmReachable(err error) bool {
	var he *model.HTTPError
	return errors.As(err, &he) && he.Status == http.StatusUnauthorized
}
