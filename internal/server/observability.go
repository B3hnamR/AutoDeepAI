package server

import (
	"net/http"
	"time"

	"autodeepai/internal/core/poolsvc"
	"autodeepai/internal/platform/httpx"
	"autodeepai/internal/security/observe"
	"autodeepai/internal/upstream/deepai"
)

// --- Observability wiring ---
//
// The metrics state machine, request id / access log middleware, and the
// Prometheus text format all live in internal/observe (with no dependency on
// store / pool / protocol layers). This file adds the two things it should not
// know about:
//
//  1. Pool health snapshot: needs store + quota policy; /health and /metrics
//     share the same criteria.
//  2. Business numbers unrelated to request counting (log entries / key count /
//     lane), passed in via PromExtra.

// poolSnapshot computes pool health.
//
// Its criteria match /health exactly (AccountReady / AccountDegraded / quota
// freshness); it is factored out so the console badge and Prometheus metrics
// cannot contradict each other.
func (s *Server) poolSnapshot() observe.PoolSnapshot {
	var out observe.PoolSnapshot
	now := time.Now()
	for _, a := range s.Store.Accounts() {
		out.Total++
		if deepai.AccountReady(a, now) {
			out.Ready++
		}
		if deepai.AccountDegraded(a, now) {
			out.Degraded++
		}
		if a.Enabled && a.Status == deepai.StatusBlocked {
			out.Blocked++
		}
		if a.Theos != nil && a.Theos.CheckedAt > 0 &&
			now.Sub(time.Unix(a.Theos.CheckedAt, 0)) < quotaStaleAfter {
			out.QuotaFresh++
		}
		if poolsvc.NeedsRefresh(a, now, poolsvc.GuardStaleAfter) {
			out.QuotaDue++
		}
	}
	return out
}

// handleMetrics emits Prometheus text-format metrics.
//
// Mounted behind withAdminAuth: it exposes pool size and request volume, same
// tier as /admin/api/*.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "GET only", "invalid_request_error")
		return
	}
	stats := s.Store.Stats()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	s.metrics.WritePrometheus(w, observe.PromExtra{
		Pool:         s.poolSnapshot(),
		LogRequests:  stats.TotalRequests,
		LogFailed:    stats.FailedRequests,
		Keys:         len(s.Store.Keys()),
		Lane:         atoiOr(s.CurrentLane(), 0),
		CompiledLane: atoiOr(deepai.LaneVersion, 0),
		UpstreamLane: int64(s.UpstreamLane()),
	})
}
