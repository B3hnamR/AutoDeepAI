package poolsvc

import (
	"log"
	"maps"
	"time"

	"autodeepai/internal/core/store"
)

// Session stickiness: bind an affinity to a specific account.
//
// Background: affinity (`X-Session-Affinity` / body `prompt_cache_key`) was only passed
// through as a header; selection only looked at group. With hundreds of accounts, consecutive requests of a session
// land on different accounts; upstream prefix cache is **partitioned by prefix** (measured: same account, same
// 2687-token prefix, second call `cached_tokens=2560`; a different `prompt_cache_key` immediately
// misses). Switching accounts cold-starts cache and upstream session context each time.
//
// Policy: a binding hit that is still schedulable -> try it first; invalid binding (blocked / exhausted /
// full / past TTL) -> fall back and rebind. Only affects "who is tried first",
// not availability: a binding is never a hard constraint.
//
// Persistence: the binding table is a separate side file (store.SaveSticky), kept across restarts; in-process changes
// only mark dirty, flushed by the 30s cycle and exit, avoiding a write per request.
const (
	// StickyTTL is the binding idle lifetime.
	//
	// More conservative than prefix cache lifetime: a session idle over 10 minutes has likely changed
	// context; staying pinned spreads load.
	StickyTTL = 10 * time.Minute
	// StickyMax caps the binding table (by affinity).
	//
	// Past it, expired entries are reclaimed; if still over, the table is cleared — bindings are only optimization,
	// clearing equals "relearn", no correctness issue.
	StickyMax = 2048
)

// LoadSticky restores the binding table from the side file (once at startup).
//
// Missing file / parse failure only logs: bindings are cache, loss is harmless.
// Expired entries are dropped here so restarts do not pin stale sessions back.
func (p *Service) LoadSticky() {
	m, err := p.store.LoadSticky()
	if err != nil {
		log.Printf("[sticky] failed to read binding table (starting empty): %v", err)
		return
	}
	now := time.Now()
	alive := make(map[string]store.StickyBinding, len(m))
	for k, b := range m {
		if k == "" || b.AccountID == "" {
			continue
		}
		if now.Sub(time.Unix(b.At, 0)) > StickyTTL {
			continue
		}
		alive[k] = b
	}
	p.stickyMu.Lock()
	p.sticky = alive
	p.stickyMu.Unlock()
	if len(alive) > 0 {
		log.Printf("[sticky] restored %d session bindings (dropped %d expired)", len(alive), len(m)-len(alive))
	}
}

// StickyAccount returns the account ID bound to affinity (empty if none / expired).
func (p *Service) StickyAccount(affinity string) string {
	if affinity == "" {
		return ""
	}
	p.stickyMu.Lock()
	defer p.stickyMu.Unlock()
	b, ok := p.sticky[affinity]
	if !ok {
		return ""
	}
	if time.Since(time.Unix(b.At, 0)) > StickyTTL {
		delete(p.sticky, affinity)
		p.stickyDirty.Store(true)
		return ""
	}
	return b.AccountID
}

// BindSticky binds affinity to the just-succeeded account.
func (p *Service) BindSticky(affinity, accountID string) {
	if affinity == "" || accountID == "" {
		return
	}
	p.stickyMu.Lock()
	defer p.stickyMu.Unlock()
	if p.sticky == nil {
		p.sticky = map[string]store.StickyBinding{}
	}
	if _, exists := p.sticky[affinity]; !exists && len(p.sticky) >= StickyMax {
		p.gcStickyLocked()
	}
	p.sticky[affinity] = store.StickyBinding{AccountID: accountID, At: time.Now().Unix()}
	p.stickyDirty.Store(true)
}

// DropSticky unbinds when an account is judged dead (blocked / exhausted).
//
// Delete only if the binding points at this account: a retry chain may have rebound the session,
// and deleting then would harm the new binding.
func (p *Service) DropSticky(affinity, accountID string) {
	if affinity == "" {
		return
	}
	p.stickyMu.Lock()
	defer p.stickyMu.Unlock()
	if b, ok := p.sticky[affinity]; ok && b.AccountID == accountID {
		delete(p.sticky, affinity)
		p.stickyDirty.Store(true)
	}
}

// gcStickyLocked reclaims expired bindings; clears if still over. Caller holds stickyMu.
func (p *Service) gcStickyLocked() {
	now := time.Now()
	for k, b := range p.sticky {
		if now.Sub(time.Unix(b.At, 0)) > StickyTTL {
			delete(p.sticky, k)
		}
	}
	if len(p.sticky) >= StickyMax {
		clear(p.sticky)
	}
}

// FlushSticky writes the binding table to the side file (skips when unchanged).
//
// Called by the 30s cycle and Close: bindings change far less than requests, batch writes suffice.
func (p *Service) FlushSticky() {
	if !p.stickyDirty.Swap(false) {
		return
	}
	p.stickyMu.Lock()
	snap := maps.Clone(p.sticky)
	p.stickyMu.Unlock()
	if err := p.store.SaveSticky(snap); err != nil {
		// Write failure does not change semantics but leaves a trace and retries next round.
		p.stickyDirty.Store(true)
		log.Printf("[sticky] failed to save binding table (retrying next round): %v", err)
	}
}

// Bindings returns the current binding count (console / tests).
func (p *Service) Bindings() int {
	p.stickyMu.Lock()
	defer p.stickyMu.Unlock()
	return len(p.sticky)
}
