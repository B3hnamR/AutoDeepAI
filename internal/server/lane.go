package server

import (
	"context"
	"errors"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"autodeepai/internal/core/store"
	"autodeepai/internal/platform/logx"
	"autodeepai/internal/upstream/deepai"
)

// laneTracker holds lane probe throttling and /theos upstream lane observation (zero value usable).
type laneTracker struct {
	mu        sync.Mutex
	checkedAt time.Time
	upstream  atomic.Int64
}

func (l *laneTracker) tryStartProbe() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Since(l.checkedAt) < laneProbeCooldown {
		return false
	}
	l.checkedAt = time.Now()
	return true
}

// laneProbeCooldown is the minimum interval between two lane probes.
//
// When the lane is wrong, 426s arrive in batches (all requests hit at once); without a cooldown,
// a single lane upgrade would turn every failed request into a /models probe.
const laneProbeCooldown = 60 * time.Second

// atoiOr converts a decimal string to int, returning def on failure.
func atoiOr(v string, def int) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return n
}

// UpstreamLane returns the upstream lane reported via /theos (0 = not yet observed).
func (s *Server) UpstreamLane() int { return int(s.lane.upstream.Load()) }

// LaneDrift returns "upstream lane - gateway current lane".
//
// Positive means the client already raised the lane while the gateway still sends the old value: since 2026-11-19 upstream allows <=7 through,
// and requests still succeed, so this path only alerts at the observation level (logs / metrics / console),
// without switching lanes automatically — a new lane may come with request body shape changes; verify before upgrading.
// 0 or negative means no drift (or not yet observed).
func (s *Server) LaneDrift() int {
	up := s.UpstreamLane()
	if up <= 0 {
		return 0
	}
	return up - atoiOr(s.CurrentLane(), 0)
}

// noteUpstreamLane records an upstream lane reported via /theos, leaving a trace on change.
//
// Called by deepai.Client.LaneHook after each successful /theos parse, at the same frequency
// as quota probing (low); it logs only on **value changes**, so steady state is noise-free.
func (s *Server) noteUpstreamLane(v int) {
	if v <= 0 {
		return
	}
	prev := s.lane.upstream.Swap(int64(v))
	if prev == int64(v) {
		return
	}
	compiled := atoiOr(deepai.LaneVersion, 0)
	switch {
	case prev == 0:
		log.Printf("[lane] upstream lane: %d (gateway currently sends %s, compiled %s)", v, s.CurrentLane(), deepai.LaneVersion)
	case v > compiled:
		logx.Warn("upstream lane ahead of gateway: client already raised the lane; consider upgrading the gateway",
			"upstream", v, "gateway", deepai.LaneVersion, "lane", s.CurrentLane())
	default:
		log.Printf("[lane] upstream lane changed: %d -> %d (gateway currently sends %s)", prev, v, s.CurrentLane())
	}
}

// CurrentLane returns the currently effective lane.
//
// When the probe result was verified by the **current build** (LaneBuild == compiled lane), trust it unconditionally,
// even if older than the compiled value — the upstream may only have the old lane left, and continuing to send the compiled value would keep returning 426.
// Otherwise fall back to newerLane: the state file may come from an older version, so after upgrade use the newer compiled value directly.
func (s *Server) CurrentLane() string {
	st := s.Store.Settings()
	lane := strings.TrimSpace(st.Lane)
	if lane != "" && st.LaneBuild == deepai.LaneVersion {
		return lane
	}
	return newerLane(lane)
}

// newerLane returns the newer of the persisted lane value and the compiled default.
//
// Both are compared as decimal integers; if either is not numeric, return the compiled default,
// avoiding a hand-entered odd value pinning the lane (a wrong lane gets 426 upstream, and probing rewrites it).
func newerLane(stored string) string {
	stored = strings.TrimSpace(stored)
	if stored == "" {
		return deepai.LaneVersion
	}
	s, errStored := strconv.Atoi(stored)
	c, errCompiled := strconv.Atoi(deepai.LaneVersion)
	if errStored != nil || errCompiled != nil {
		return deepai.LaneVersion
	}
	if s > c {
		return stored
	}
	return deepai.LaneVersion
}

// RefreshLane probes the available lane once, persists it, and returns the lane in use.
//
// The probe hits /models (no Theos consumed, no check-in triggered), trying deepai.Client's candidate sequence
// (compiled lane first) until a 2xx — after the upstream raises the lane the gateway follows automatically, no code change. **Since 2026-11-14
// /models requires an Api-Key**, so the probe borrows an account's credentials; without accounts the prober
// only gets a 401 and probing is skipped (the compiled LaneVersion + 426 fallback still applies).
// Within the cooldown the current value is returned as-is; on probe failure the old value is kept and the error handed to the caller.
func (s *Server) RefreshLane(ctx context.Context) (string, error) {
	if strings.TrimSpace(s.Up.Machine) == "" {
		return s.CurrentLane(), errors.New("missing machine fingerprint; cannot probe lane")
	}
	acct := s.probeAccount()
	if acct == nil {
		return s.CurrentLane(), errors.New("no account available: upstream /models requires an Api-Key; cannot probe lane")
	}

	if !s.lane.tryStartProbe() {
		return s.CurrentLane(), nil
	}

	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	lane, err := s.Up.DetectLane(cctx, acct)
	if err != nil {
		return s.CurrentLane(), err
	}
	s.applyLane(lane)
	return lane, nil
}

// applyLane writes the lane back into settings and all cached clients.
//
// Client.SetLane uses atomics, so switching lanes here is safe while requests are in flight;
// newly created proxy clients pick up the current lane in clientFor.
func (s *Server) applyLane(lane string) {
	lane = strings.TrimSpace(lane)
	if lane == "" {
		return
	}
	prev := s.CurrentLane()

	s.Store.UpdateSettings(func(st *store.Settings) {
		st.Lane = lane
		st.LaneBuild = deepai.LaneVersion
	})
	if err := s.Store.Save(); err != nil {
		log.Printf("failed to save lane version: %v", err)
	}

	s.Up.SetLane(lane)
	s.proxyClients.setLane(lane)

	if prev != lane {
		log.Printf("[lane] lane switch: %s -> %s", prev, lane)
	}
}
