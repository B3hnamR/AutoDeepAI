// Package server exposes OpenAI-compatible HTTP endpoints.
package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"autodeepai/internal/core/poolsvc"
	"autodeepai/internal/core/registry"
	"autodeepai/internal/core/store"
	"autodeepai/internal/platform/httpx"
	"autodeepai/internal/protocol/respstate"
	"autodeepai/internal/security/guard"
	"autodeepai/internal/security/observe"
	"autodeepai/internal/upstream/deepai"
	"autodeepai/internal/upstream/proxy"
)

// Server is the gateway HTTP service.
type Server struct {
	Store *store.Store
	Up    *deepai.Client
	// Login holds in-progress browser login sessions (in-memory).
	Login *loginSessions

	// Pool is the account pool runtime state (in-flight slots / probe dedup / session stickiness / enrollment proxies).
	Pool *poolsvc.Service

	refreshMu    sync.Mutex
	proxyClients proxyClientCache

	// proxyHealth is the egress proxy health ledger (consecutive failures -> cooldown).
	proxyHealth *proxy.Health

	// proxyProbe is the egress availability pre-check cache (CONNECT + /theos probe dedup with 10m cache).
	proxyProbe exitProber

	// warm is the background check-in warm-up backoff table (consecutive failures -> 2m...20m no more warm-up).
	warm warmCooldown

	// assignPool is the pool used for "assigning proxies": the cursor persists across calls and reloads automatically on config changes.
	assignPool assignPoolCache

	// lane manages lane probe cooldown and upstream lane observation reported via /theos.
	lane laneTracker

	// admissionWait is the queue limit when "all slots are full" (tests can inject 0 for an immediate 429).
	admissionWait time.Duration

	// limiter is the per-key token bucket + concurrency gate (data-plane rate limiting).
	limiter *guard.Limiter

	// adminGuard is the admin password failure backoff (anti-brute-force); adminGuardBase is injectable by tests.
	adminGuard     *guard.AdminGuard
	adminGuardBase time.Duration

	// metrics holds the in-process counters exported by /metrics (atomics, no lock needed).
	metrics *observe.Metrics

	// Version is the build version (injected by main via -ldflags); an empty value presents as dev externally.
	Version string

	// update manages the 6-hour cache of the latest GitHub release and coalesced concurrent queries.
	update versionChecker

	// shape remembers "which callers need the desktop shape" (see shape.go).
	shape shapeMemory

	// history is the server-side conversation history cache for /v1/responses (see internal/respstate).
	history *respstate.Store

	// OnSettingsSaved is an optional callback invoked after /admin/api/settings persists changes
	// (used by the Windows desktop launcher to sync tray settings live).
	OnSettingsSaved func(store.Settings)
}

// New constructs the service.
func New(st *store.Store) *Server {
	s := &Server{
		Store:         st,
		Up:            deepai.NewClient(),
		Login:         newLoginSessions(),
		proxyHealth:   proxy.NewHealth(),
		admissionWait: admissionWait,
		limiter:       guard.NewLimiter(),
		adminGuard:    guard.NewAdminGuard(),
		metrics:       observe.NewMetrics(),
		history:       respstate.NewFromEnv(),
	}
	// Runtime-adjustable items (lane / check-in budget) are **pull-based**: the client reads them on every request,
	// no longer relying on the Server pushing to "the direct client + every proxy client".
	// The last probed lane is read from settings by CurrentLane (persisted across restarts).
	s.Up.Runtime = s.runtimeConfig
	// Observation hook for upstream lane drift: every successful /theos reports lane_version.
	s.Up.LaneHook = s.noteUpstreamLane
	s.Pool = poolsvc.New(poolsvc.Config{
		Store:     st,
		ClientFor: s.clientFor,
		Save:      st.Save,
	})
	// Session sticky bindings survive restarts (sidecar file; losing them does not affect correctness).
	s.Pool.LoadSticky()
	return s
}

// runtimeConfig returns the upstream client's runtime configuration (pull-based source of truth).
//
// Lane and check-in budget are both adjustable at runtime in the console. Previously a "push" model: changing settings had to
// iterate cached clients one by one, and new clients needed a second pass (duplicated in server.go / request.go);
// missing one spot showed up as "proxied accounts behaving differently from direct ones".
// Now the client reads once per request; there is exactly one source of truth.
func (s *Server) runtimeConfig() deepai.RuntimeConfig {
	return deepai.RuntimeConfig{
		Lane:          s.CurrentLane(),
		CheckInBudget: time.Duration(s.Store.Settings().CheckinBlockMS) * time.Millisecond,
	}
}

// Handler returns the full route table.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Liveness
	mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("pong"))
	})
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/healthz", s.handleHealth)

	// Inference (OpenAI compatible)
	mux.HandleFunc("/v1/models", s.withAuth(s.handleModels))
	mux.HandleFunc("/v1/chat/completions", s.withAuth(s.handleChatCompletions))
	mux.HandleFunc("/v1/responses", s.withAuth(s.handleResponses))

	// Anthropic compatible
	mux.HandleFunc("/v1/messages", s.withAuth(s.handleAnthropicMessages))
	mux.HandleFunc("/v1/messages/count_tokens", s.withAuth(s.handleAnthropicCountTokens))

	// Audio
	mux.HandleFunc("/v1/audio/transcriptions", s.withAuth(s.handleTranscriptions))
	mux.HandleFunc("/v1/audio/translations", s.withAuth(s.handleTranscriptions))

	// DeepAI native capability extensions
	mux.HandleFunc("/v1/deepai/web_search", s.withAuth(s.handleWebSearch))
	mux.HandleFunc("/v1/deepai/find_service", s.withAuth(s.handleFindService))
	mux.HandleFunc("/v1/deepai/theos", s.withAuth(s.handleTheos))
	mux.HandleFunc("/v1/deepai/usage", s.withAuth(s.handleUsage))
	// Compatibility shorthands
	mux.HandleFunc("/v1/web_search", s.withAuth(s.handleWebSearch))
	mux.HandleFunc("/v1/theos", s.withAuth(s.handleTheos))
	mux.HandleFunc("/v1/usage", s.withAuth(s.handleUsage))

	// Console API (admin auth + same-origin check on all)
	mux.HandleFunc("/admin/api/overview", s.withAdminAuth(s.handleAdminOverview))
	mux.HandleFunc("/admin/api/accounts", s.withAdminAuth(s.handleAdminAccounts))
	mux.HandleFunc("/admin/api/keys", s.withAdminAuth(s.handleAdminKeys))
	mux.HandleFunc("/admin/api/logs", s.withAdminAuth(s.handleAdminLogs))
	mux.HandleFunc("/admin/api/stats", s.withAdminAuth(s.handleAdminStats))
	mux.HandleFunc("/admin/api/settings", s.withAdminAuth(s.handleAdminSettings))
	mux.HandleFunc("/admin/api/checkin", s.withAdminAuth(s.handleAdminCheckin))
	// Version and update checks (the server queries GitHub on behalf; the frontend CSP forbids direct access).
	mux.HandleFunc("/admin/api/version", s.withAdminAuth(s.handleAdminVersion))

	// Monitoring: Prometheus text format (same auth level as /admin/api/*).
	mux.HandleFunc("/metrics", s.withAdminAuth(s.handleMetrics))

	mux.HandleFunc("/admin/api/models", s.withAdminAuth(s.handleAdminModels))
	mux.HandleFunc("/admin/api/login/start", s.withAdminAuth(s.handleLoginStart))
	mux.HandleFunc("/admin/api/login/poll", s.withAdminAuth(s.handleLoginPoll))
	// Pasted callback URL: for Docker / remote deployments where the browser callback is unreachable, this entry completes the exchange.
	mux.HandleFunc("/admin/api/login/callback", s.withAdminAuth(s.handleLoginCallback))
	// Browser login redirect: the session id is a one-time random value; the server redirects only to the fixed upstream login page.
	mux.HandleFunc("/login/open", s.handleLoginOpen)

	// Password login page: the console top bar no longer hosts a password input; unauthenticated users are redirected here.
	mux.HandleFunc("/login", serveLogin)
	// Password check endpoint: only answers "is this password correct", returning no sensitive information.
	mux.HandleFunc("/admin/api/auth", s.withAdminAuth(s.handleAdminAuth))

	// Console static assets: stylesheet, tab icons, and ES module scripts (the page itself is served at /).
	mux.HandleFunc("/style.css", s.handleConsoleAsset)
	mux.HandleFunc("/logo.svg", s.handleConsoleAsset)
	// Fixed paths browsers request automatically: omitting them adds a 404 to every console open.
	mux.HandleFunc("/favicon.ico", s.handleConsoleAsset)
	mux.HandleFunc("/apple-touch-icon.png", s.handleConsoleAsset)
	mux.HandleFunc("/js/", s.handleConsoleAsset)
	mux.HandleFunc("/", s.handleRoot)

	// Order (outermost to innermost): settings snapshot -> CORS -> observability -> gzip -> routing.
	// The settings snapshot must be outermost: CORS origin checks, auth, rate limiting, handlers, and upstream calls
	// must all see the same settings (a single request must not mix new and old).
	// Compression is innermost: outer layers (observability) see compressed byte counts.
	return s.withSettingsSnapshot(s.withCORS(observe.Middleware(s.metrics, httpx.WithGzip(mux))))
}

// RefreshModels fetches the model catalog from upstream and persists it.
func (s *Server) RefreshModels(ctx context.Context) ([]deepai.Model, error) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// Since 2026-11-14 upstream /models requires an Api-Key: without an account, return an actionable error early
	// instead of surfacing the upstream 401 raw to the console (which looks like "key invalid").
	acct := s.probeAccount()
	if acct == nil {
		return nil, errors.New("upstream /models requires an Api-Key: import or add an account before refreshing the catalog")
	}
	models, def, err := s.Up.FetchModels(ctx, acct)
	if err != nil {
		return nil, err
	}
	s.Store.SetModels(models, def)
	if err := s.Store.Save(); err != nil {
		log.Printf("failed to save model catalog: %v", err)
	}
	return models, nil
}

// --- Basic endpoints ---

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	settings := s.settings(r)
	// Criteria: deepai.AccountReady / AccountDegraded and quota freshness;
	// shares poolSnapshot with /metrics so the two never report contradictory numbers.
	pool := s.poolSnapshot()
	models := s.catalog()
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"status":        "ok",
		"version":       s.currentVersion(),
		"accounts":      pool.Total,
		"ready":         pool.Ready,
		"degraded":      pool.Degraded,
		"blocked":       pool.Blocked,
		"quota_fresh":   pool.QuotaFresh,
		"quota_due":     pool.QuotaDue,
		"lane":          s.CurrentLane(),
		"lane_compiled": deepai.LaneVersion,
		"lane_upstream": s.UpstreamLane(),
		"lane_drift":    s.LaneDrift(),
		// How the Proof self-attestation header is generated (off/random/helper): after deployment one glance shows
		// which mode this deployment runs in, without digging through the process environment.
		"proof":         deepai.ProofConfigFromEnv().Mode,
		"models":        len(models),
		"default_model": s.Store.DefaultModel(),
		"strict_model":  settings.StrictModel,
		"machine_id":    shortMachine(s.Store.MachineID()),
		"machine_ready": s.Store.MachineID() != "",
		// The console uses this to decide whether to send users to /login: without a password, loopback passes directly.
		"admin_required": settings.AdminPassword != "",
	})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "GET only", "invalid_request_error")
		return
	}
	catalog := s.catalog()
	settings := s.settings(r)
	models := registry.List(catalog, settings.ModelAliases)
	data := make([]map[string]any, 0, len(models))
	now := time.Now().Unix()
	for _, m := range models {
		data = append(data, map[string]any{
			"id":       m.ID,
			"object":   "model",
			"created":  now,
			"owned_by": "deepai",
			"deepai": map[string]any{
				"name":              m.Name,
				"reasoning":         m.Reasoning,
				"input":             m.Input,
				"context_window":    m.ContextWindow,
				"max_tokens":        m.MaxTokens,
				"premier":           m.Premier,
				"free":              m.Free(),
				"api":               m.API,
				"theos_per_request": m.TheosPerRequest,
				"theos_per_second":  m.TheosPerSecond,
				// context_window is the upstream catalog's nominal value (320,000), **not** the actually usable
				// cap: issue #7 measured the upstream silently truncating body heads from ~196 KB.
				// The effective value is reported separately, avoiding mismatch with the upstream catalog / console if the nominal value changes.
				"effective_context_window": respstate.EffectiveContextWindow(m.ID, m.ContextWindow),
				"context_body_bytes":       respstate.ContextBodyBytes(),
			},
		})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// handleRoot serves the console single page; other unknown paths return 404.
func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		httpx.WriteErr(w, http.StatusNotFound, "path not found", "invalid_request_error")
		return
	}
	serveConsole(w, r)
}
