package server

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

// "Learned memory" of request body shape.
//
// 2026-11-13 in production: requests from the same machine + node UA + missing system got a 400 upstream
// ("This request cannot be accepted."). The gateway's current policy is "pass through -> 400 ->
// retry with desktop shape", costing an extra upstream hit per such request (99 hits in 82 minutes online).
//
// Memory is keyed by API key hash (not plaintext) for 10 minutes: once a caller is confirmed to need the
// desktop shape, later requests missing system get system added **before the first send**, saving the
// doomed round trip; requests that already carry system are never rewritten.
//
// Active only when Settings.PresetDesktopShape is enabled (off by default):
// this changes sampling semantics (an extra system message), so it is opt-in.
const (
	presetShapeTTL = 10 * time.Minute
	// presetShapeMax caps memory entries to avoid memory exhaustion from random keys.
	presetShapeMax = 1024
)

func shapeCacheKey(apiKey string) string {
	if apiKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:6])
}

// shapeMemory remembers which callers recently triggered desktop-shape rejections upstream (zero value usable).
type shapeMemory struct {
	mu   sync.Mutex
	need map[string]time.Time
}

func (m *shapeMemory) needed(apiKey string) bool {
	k := shapeCacheKey(apiKey)
	if k == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	until, ok := m.need[k]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(m.need, k)
		return false
	}
	return true
}

func (m *shapeMemory) mark(apiKey string) {
	k := shapeCacheKey(apiKey)
	if k == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.need == nil {
		m.need = map[string]time.Time{}
	}
	if len(m.need) >= presetShapeMax {
		// Simple cleanup: drop expired entries first; rebuild entirely if still over (better to forget old memories).
		now := time.Now()
		for key, until := range m.need {
			if now.After(until) {
				delete(m.need, key)
			}
		}
		if len(m.need) >= presetShapeMax {
			m.need = map[string]time.Time{}
		}
	}
	m.need[k] = time.Now().Add(presetShapeTTL)
}

// shapeNeeded reports whether this caller was recently rejected upstream for shape.
func (s *Server) shapeNeeded(apiKey string) bool { return s.shape.needed(apiKey) }

// markShapeNeeded remembers "this caller needs the desktop shape".
func (s *Server) markShapeNeeded(apiKey string) { s.shape.mark(apiKey) }
