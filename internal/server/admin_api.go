package server

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"

	"autodeepai/internal/core/accountview"
	"autodeepai/internal/core/poolsvc"
	"autodeepai/internal/core/registry"
	"autodeepai/internal/core/store"
	"autodeepai/internal/platform/httpx"
	"autodeepai/internal/security/observe"
	"autodeepai/internal/upstream/deepai"
)

// --- Console read endpoints (overview / paginated accounts / log queries) ---
//
// Motivation for the split: /admin/api/state sent all accounts at once (603 accounts, ~429KB),
// while the console renders only 20 rows per screen. Endpoints are split by "rarely-changing metadata"
// vs "pageable account list", both with ETags so idle refreshes degrade to 304.

// accountView is the account projection sent to the console (full key and machine fingerprint never leak).
func accountView(a *deepai.Account) map[string]any {
	// Quota freshness: the console does not need to compute checked_at vs now itself,
	// otherwise every frontend would copy the "how old is stale" rule.
	age := int64(0)
	if a.Theos != nil && a.Theos.CheckedAt > 0 {
		if d := time.Now().Unix() - a.Theos.CheckedAt; d > 0 {
			age = d
		}
	}
	return map[string]any{
		"id": a.ID, "name": a.Name, "source": a.Source,
		"key": deepai.MaskSecret(a.APIKey), "key_id": a.KeyID(),
		"username": a.Username, "email": a.Email, "is_pro": a.IsPro,
		"plan": a.Plan, "email_verified": a.EmailVerified,
		"user_pk": a.UserPK, "group": a.GroupName(),
		"proxy": deepai.MaskProxy(a.Proxy), "fingerprint": a.Fingerprint,
		// Only the machine fingerprint summary is sent: the upstream grants quota per machine, so the full value need not leave the network.
		"machine": maskMachine(a.MachineID), "has_machine": a.MachineID != "",
		"registered_at": a.RegisteredAt, "last_verified": a.LastVerified,
		"enabled": a.Enabled, "status": a.Status, "note": a.Note,
		"last_err": a.LastErr, "failures": a.Failures, "last_used": a.LastUsed,
		"theos": a.Theos,
		// quota_age is the quota snapshot's age in seconds; quota_due means the on-demand re-probe will refresh it.
		"quota_age": age,
		"quota_due": poolsvc.NeedsRefresh(a, time.Now(), quotaStaleAfter),
	}
}

// handleAdminOverview returns metadata that does not grow with the account count.
//
// Includes: stats, keys, model catalog, settings, machine fingerprint, upstream address.
// For the account list use /admin/api/accounts (supports pagination and filtering).
func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "GET only", "invalid_request_error")
		return
	}
	settings := s.Store.Settings()
	pool := s.poolSnapshot()
	snap := s.metrics.Snapshot()
	byEndpoint := make(map[string]map[string]float64, len(snap.ByEndpoint))
	for ep, hist := range snap.ByEndpoint {
		byEndpoint[ep] = observe.LatencySummary(hist)
	}
	checkinStats := map[string]any{
		"attempts": snap.CheckInStats["attempts"],
		"blocked":  snap.CheckInStats["blocked"],
		"timeouts": snap.CheckInStats["timeouts"],
		"p50_ms":   observe.QuantileMs(snap.CheckIn, 0.50),
		"p95_ms":   observe.QuantileMs(snap.CheckIn, 0.95),
	}
	writeJSONCached(w, r, http.StatusOK, map[string]any{
		"accounts":       pool.Total,
		"ready":          pool.Ready,
		"quota_fresh":    pool.QuotaFresh,
		"quota_due":      pool.QuotaDue,
		"keys":           safeKeyList(s.Store.Keys()),
		"models":         registry.List(s.catalog(), settings.ModelAliases),
		"default_model":  s.Store.DefaultModel(),
		"models_updated": s.Store.ModelsUpdated(),
		"machine_id":     shortMachine(s.Store.MachineID()),
		"encrypted":      s.Store.MasterKeySet(),
		"proof":          deepai.ProofConfigFromEnv().Mode,
		"settings":       sanitizedSettings(settings),
		"stats":          s.Store.Stats(),
		"upstream":       s.Up.Origin,
		// Lane: what the gateway sends / compiled / upstream-reported / drift. Drift > 0 means the client
		// already raised the lane; the console uses it to suggest upgrading (no automatic lane switch).
		"lane":          s.CurrentLane(),
		"lane_compiled": deepai.LaneVersion,
		"lane_upstream": s.UpstreamLane(),
		"lane_drift":    s.LaneDrift(),
		// Runtime health: latency quantiles, check-ins, fallbacks, and upstream error codes (metrics.go).
		"latency":             observe.LatencySummary(snap.Latency),
		"latency_by_endpoint": byEndpoint,
		"checkin":             checkinStats,
		"fallback_total":      snap.Fallback,
		"upstream_errors":     snap.UpstreamErrs,
		// Egress cooling count: the number of proxies with consecutive transport failures (proxy.Health).
		// A non-zero value means some account's egress is being avoided; check the proxy side first when debugging.
		"proxy_cooling": s.ProxyCoolingCount(),
	})
}

// handleAdminAccountsPage returns the account list with pagination.
//
// Query parameters: offset / limit / group / status / q.
// Response: {items, total, offset, limit}, with an ETag.
func (s *Server) handleAdminAccountsPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "GET only", "invalid_request_error")
		return
	}
	q := r.URL.Query()
	offset, _ := strconv.Atoi(q.Get("offset"))
	limit, _ := strconv.Atoi(q.Get("limit"))

	sortKey := strings.TrimSpace(q.Get("sort"))
	desc := strings.EqualFold(q.Get("order"), "desc")

	// Filtering / sorting / pagination are presentation-layer rules (see internal/accountview): the store only provides snapshots.
	page := accountview.Accounts(s.Store.Accounts(), accountview.Query{
		Offset: offset, Limit: limit,
		Group: q.Get("group"), Status: q.Get("status"), Query: q.Get("q"),
		Sort: sortKey, Desc: desc,
	})
	items := make([]map[string]any, 0, len(page.Items))
	for _, a := range page.Items {
		items = append(items, accountView(a))
	}
	writeJSONCached(w, r, http.StatusOK, map[string]any{
		"items":  items,
		"total":  page.Total,
		"offset": offset,
		"limit":  limit,
		"sort":   sortKey,
		"order":  map[bool]string{true: "desc", false: "asc"}[desc],
	})
}

// logFilterFromQuery parses query parameters into store.QueryFilter.
//
// Supports: limit / since / endpoint / account / min_status / q.
func logFilterFromQuery(r *http.Request) store.QueryFilter {
	q := r.URL.Query()
	f := store.QueryFilter{
		Endpoint: strings.TrimSpace(q.Get("endpoint")),
		Account:  strings.TrimSpace(q.Get("account")),
		Keyword:  strings.TrimSpace(q.Get("q")),
	}
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	f.MinStatus, _ = strconv.Atoi(q.Get("min_status"))
	if v, _ := strconv.ParseInt(q.Get("since"), 10, 64); v > 0 {
		f.Since = v
	}
	if f.Limit <= 0 {
		f.Limit = 200
	}
	return f
}

// --- ETag support ---

// writeJSONCached writes JSON with an ETag; a matching If-None-Match returns 304.
func writeJSONCached(w http.ResponseWriter, r *http.Request, code int, v any) {
	raw := jsonEvent(v)
	if raw == nil {
		httpx.WriteErr(w, http.StatusInternalServerError, "response serialization failed", "server_error")
		return
	}
	sum := sha256.Sum256(raw)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	h := w.Header()
	h.Set("ETag", etag)
	h.Set("Cache-Control", "no-cache")
	if httpx.ETagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	httpx.WriteRawJSON(w, code, raw)
}
