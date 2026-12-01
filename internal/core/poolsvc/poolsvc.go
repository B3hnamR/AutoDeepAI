// Package poolsvc is the **stateful** part of the pool: in-flight slots, quota probing and dedup, session stickiness,
// enrollment and proxy assignment, startup warmup.
//
// Split with internal/pool: `pool` is a pure selection algorithm (stateless, benchmarkable),
// `poolsvc` handles the other half — who is in use, whose quota just expired, which account a session is pinned to.
//
// Boundary: no HTTP, routing or protocol conversion. It depends only on `store` (accounts and settings),
// `deepai` (client and account types) and three injected capabilities:
//   - ClientFor: get a client per egress (with proxy cache, from server);
//   - Save: persist (error handling and logging decided by server);
//   - a global stop signal (this package own stopCh, closed by Close).
package poolsvc

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"autodeepai/internal/core/store"
	"autodeepai/internal/platform/logx"
	"autodeepai/internal/upstream/deepai"
	"autodeepai/internal/upstream/proxy"
)

// Config is the injected capabilities needed to build a Service.
type Config struct {
	// Store is the only state source for accounts and settings (no account caching, only by ID).
	Store *store.Store
	// ClientFor returns the upstream client by account egress (server caches per proxy).
	ClientFor func(*deepai.Account) *deepai.Client
	// Save persists; failure handling is the caller (server logs a warn).
	Save func() error
}

// Service is the pool runtime state.
type Service struct {
	store     *store.Store
	clientFor func(*deepai.Account) *deepai.Client
	save      func() error

	// inflightMu / inflight is per-account in-flight request counting (see slots.go).
	inflightMu sync.Mutex
	inflight   map[string]int

	// probeMu / probing is the in-flight probe dedup table (by account ID).
	//
	// Three paths probe the same batch: manual checkin, delayed post-enroll re-probe, on-demand
	// re-probe during inference. Without it one account is hit repeatedly, wasting quota and risking control.
	probeMu sync.Mutex
	probing map[string]struct{}

	// probeSem is the global in-flight probe cap (manual / guard / on-demand shared).
	//
	// 653 account quota snapshots age together; without a cap one traffic burst
	// stacks dozens of parallel /theos requests — the most control-prone shape.
	probeSem chan struct{}

	// quotaWG tracks scheduled background persistence (quota re-probe / enroll probe / on-demand re-probe).
	//
	// These goroutines Save() after writing memory; tests must wait for full completion
	// or t.TempDir() cleanup races persistence (CI shows
	// "TempDir RemoveAll cleanup: directory not empty").
	// Close waits on exit, avoiding "background write after the final Save".
	quotaWG sync.WaitGroup

	// stopCh closes on Close, interrupting long background sleeps (quota re-probe backoff up to 12 minutes).
	stopCh   chan struct{}
	stopOnce sync.Once

	// quotaReprobeDelays is the post-enroll zero-quota re-probe backoff (tests inject short values).
	quotaReprobeDelays []time.Duration

	// stickyMu / sticky is session stickiness (affinity -> account), see sticky.go.
	// stickyDirty marks binding changes, awaiting a FlushSticky batch write.
	stickyMu    sync.Mutex
	sticky      map[string]store.StickyBinding
	stickyDirty atomic.Bool

	// enrollPoolOnce / enrollPool is the in-process singleton for auto proxy assignment at enrollment.
	//
	// Browser login enrolls one account at a time; a fresh pool each time starts the cursor at 0,
	// putting all accounts on the first egress (no assignment). The singleton lets consecutive enrollments rotate.
	enrollPoolOnce sync.Once
	enrollPool     *proxy.ProxyPool
}

// New builds the pool runtime state.
func New(cfg Config) *Service {
	return &Service{
		store:              cfg.Store,
		clientFor:          cfg.ClientFor,
		save:               cfg.Save,
		inflight:           map[string]int{},
		probing:            map[string]struct{}{},
		probeSem:           make(chan struct{}, probeWorkers),
		stopCh:             make(chan struct{}),
		quotaReprobeDelays: quotaReprobeDelays,
		sticky:             map[string]store.StickyBinding{},
	}
}

// Save persists and logs failure (skipped when Save is nil).
//
// Logging matches the old server.persist: failure does not change caller semantics,
// but must leave a trace ("change only in memory" is the hardest failure to debug).
func (p *Service) Save() {
	if p == nil || p.save == nil {
		return
	}
	if err := p.save(); err != nil {
		logx.Warn("state file save failed (change exists only in memory)", "err", err, "path", p.store.Path())
	}
}

// Wait blocks until all scheduled background persistence finishes.
//
// Both goroutine kinds write memory then Save(): a test returning on "quota updated"
// races t.TempDir() cleanup (more likely under -race).
func (p *Service) Wait() {
	if p == nil {
		return
	}
	p.quotaWG.Wait()
}

// Close stops background tasks and waits for scheduled persistence (bounded by ctx).
//
// Same as old Server.Close: close stopCh to interrupt up to 12-minute backoff sleeps,
// then wait quotaWG; timeout only logs and does not block exit.
func (p *Service) Close(ctx context.Context) {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() {
		if p.stopCh != nil {
			close(p.stopCh)
		}
	})

	done := make(chan struct{})
	go func() {
		p.quotaWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		// Exit cannot wait forever: probes have a 20s timeout, so this rarely hits.
		log.Printf("[shutdown] background tasks did not finish in time; exiting (unpersisted probe results are lost)")
	}
}

// sleepOrStop waits d, returning false on stop.
func (p *Service) sleepOrStop(d time.Duration) bool {
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-p.stopCh:
		return false
	case <-timer.C:
		return true
	}
}
