package proxy

import (
	"sync"
	"time"
)

// Health is the egress proxy health ledger: consecutive failures enter cooldown with exponential backoff,
// one success resets. In-process (cleared on restart), not persisted —
// proxy quality is a minute-level runtime fact, and persistence would carry stale verdicts across restarts.
//
// Use: order cooling egresses last during scheduling (poolsvc.PickAvoiding),
// instead of blacklisting the account. Online 2026-11-22: 16 accounts each bound to a residential
// proxy failing with 504 / unexpected EOF (account fine),
// hence "switch egress first, drop account second".
type Health struct {
	mu      sync.Mutex
	entries map[string]*healthEntry

	// Base / Max / Now can be injected by tests; zero uses defaults.
	Base time.Duration
	Max  time.Duration
	Now  func() time.Time
}

type healthEntry struct {
	fails int
	until time.Time
}

const (
	// defaultHealthBase is the first-failure cooldown.
	defaultHealthBase = 30 * time.Second
	// defaultHealthMax caps consecutive-failure backoff.
	defaultHealthMax = 10 * time.Minute
)

// NewHealth returns an empty health ledger.
func NewHealth() *Health { return &Health{entries: map[string]*healthEntry{}} }

func (h *Health) now() time.Time {
	if h != nil && h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *Health) base() time.Duration {
	if h.Base > 0 {
		return h.Base
	}
	return defaultHealthBase
}

func (h *Health) max() time.Duration {
	if h.Max > 0 {
		return h.Max
	}
	return defaultHealthMax
}

// Report records an egress result: ok=false bumps failures and extends cooldown, ok=true resets.
//
// key is the raw proxy string (with credentials), so same-host different-credential entries stay separate.
func (h *Health) Report(key string, ok bool) {
	if h == nil || key == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.entries == nil {
		h.entries = map[string]*healthEntry{}
	}
	e := h.entries[key]
	if e == nil {
		e = &healthEntry{}
		h.entries[key] = e
	}
	if ok {
		e.fails = 0
		e.until = time.Time{}
		return
	}
	e.fails++
	d := h.base() << (e.fails - 1)
	if d > h.max() || d <= 0 { // overflow or over cap
		d = h.max()
	}
	e.until = h.now().Add(d)
}

// Cooling reports whether the egress is still cooling.
func (h *Health) Cooling(key string) bool {
	if h == nil || key == "" {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.entries[key]
	if e == nil || e.until.IsZero() {
		return false
	}
	return h.now().Before(e.until)
}

// Fails returns the egress consecutive failure count (diagnostics).
func (h *Health) Fails(key string) int {
	if h == nil || key == "" {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.entries[key]; e != nil {
		return e.fails
	}
	return 0
}

// CoolingCount returns the cooling egress count (overview).
func (h *Health) CoolingCount() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	n := 0
	for _, e := range h.entries {
		if !e.until.IsZero() && now.Before(e.until) {
			n++
		}
	}
	return n
}
