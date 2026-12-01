// Package store persists gateway state (accounts / keys / settings / logs).
//
// Account selection lives in internal/pool; this package only invokes it while holding the lock and delivers the result as a snapshot.
package store

import (
	"sync"
	"sync/atomic"

	"autodeepai/internal/core/model"
	"autodeepai/internal/core/pool"
)

// APIKey is a gateway-issued API key for callers.
type APIKey struct {
	Key       string `json:"key"`
	Name      string `json:"name"`
	Group     string `json:"group,omitempty"`
	Enabled   bool   `json:"enabled"`
	CreatedAt int64  `json:"created_at"`
	LastUsed  int64  `json:"last_used"`
	Requests  int64  `json:"requests"`
}

// Settings holds runtime-adjustable parameters.
type Settings struct {
	ModelAliases   map[string]string `json:"model_aliases"`
	RequestTimeout int               `json:"request_timeout_sec"`
	MaxRetries     int               `json:"max_retries"`
	LogKeep        int               `json:"log_keep"`
	CORSOrigin     string            `json:"cors_origin"`
	AdminPassword  string            `json:"admin_password"`
	FallbackModel  string            `json:"fallback_model"`
	// StrictModel disables the "fall back when unresolvable" behavior: a model name not in the catalog returns 404,
	// rather than silently switching to the default model. Off by default to stay works-out-of-the-box.
	StrictModel bool `json:"strict_model"`

	// Lane is the probed Theos lane version (empty = use the compile-time default).
	// Server.UpstreamLane (the lane_version from /theos).
	Lane string `json:"lane,omitempty"`

	// LaneBuild is the compile-time lane (model.LaneVersion) when Lane was written.
	// It separates "what this build probed" from "leftovers of an older version": normally lanes only move forward, but the upstream may keep only older lanes (or the probe result is older than the compiled value). CurrentLane trusts Lane unconditionally only
	// when LaneBuild matches the current compile value; otherwise max(Lane, compiled) keeps the newer one, avoiding an old lane after upgrade.
	LaneBuild string `json:"lane_build,omitempty"`

	// RateLimitRPS / RateLimitBurst are the per-key token bucket (0 = unlimited).
	// When RateLimitBurst is 0, the capacity is max(2, RPS).
	RateLimitRPS   float64 `json:"rate_limit_rps,omitempty"`
	RateLimitBurst int     `json:"rate_limit_burst,omitempty"`
	// KeyConcurrency is the per-key in-flight request limit (0 = unlimited).
	KeyConcurrency int `json:"key_concurrency,omitempty"`

	// CheckinBlockMS is the wait budget for the synchronous pre-inference check-in (ms; 0 = default 10000).
	// replenished next round) without failing inference.
	CheckinBlockMS int `json:"checkin_block_ms,omitempty"`

	// PresetDesktopShape makes the gateway preset the desktop shape for chat requests missing a system message,
	// instead of eating one 400 before retrying.
	// It applies only to callers already confirmed to need the shape (remembered per API key for 10 minutes);
	// the first attempt still follows the "passthrough -> 400 -> retry with shape" learning path.
	PresetDesktopShape bool `json:"preset_desktop_shape,omitempty"`

	// ContextBodyBytes is the request-body limit toward the upstream (bytes; 0 = default 196608).
	// issue #7: from about 196 KB the upstream "silently beheads" request bodies (dropping the beginning, keeping the tail,
	// usage.prompt_tokens pinned at ~40k). This value is the gateway's only quantitative gate;
	// previously it could only be changed via the AUTODEEP_CONTEXT_BODY_BYTES env var, invisible to the console.
	ContextBodyBytes int `json:"context_body_bytes,omitempty"`

	// BodyCapMode decides what happens when a body exceeds ContextBodyBytes:
	//
	//	warn   alert only (default; keeps the existing "passthrough succeeds but may have been truncated upstream" behavior)
	//	reject return 400 immediately; never send a request known to be truncated
	BodyCapMode string `json:"body_cap_mode,omitempty"`

	// NonStreamBudget is the overall budget for non-streaming requests (seconds; 0 = default 180).
	NonStreamBudget int `json:"nonstream_budget_sec,omitempty"`

	// StreamIdleSec is the budget for "how long without new data means the upstream response is dead" (seconds; 0 = default 120).
	// FirstByteSec is the first-byte budget for non-streaming requests (seconds; 0 = default 300): deep-thinking models
	// can take over 2 minutes before the first byte, so it cannot share a value with inter-frame idle.
	StreamIdleSec int `json:"stream_idle_sec,omitempty"`
	FirstByteSec  int `json:"first_byte_sec,omitempty"`

	// Desktop system tray options (Windows desktop launcher).
	ShowInTray  bool `json:"show_in_tray,omitempty"`
	CloseToTray bool `json:"close_to_tray,omitempty"`
}

// LogEntry is one request log entry (metadata only; conversation content is never stored).
type LogEntry struct {
	Time      int64  `json:"time"`
	Key       string `json:"key"`
	Account   string `json:"account"`
	Model     string `json:"model"`
	Endpoint  string `json:"endpoint"`
	Stream    bool   `json:"stream"`
	Status    int    `json:"status"`
	LatencyMS int64  `json:"latency_ms"`
	PromptLen int    `json:"prompt_len"`
	OutputLen int    `json:"output_len"`
	TokensIn  int    `json:"tokens_in"`
	TokensOut int    `json:"tokens_out"`
	// CachedTokens is the prefix-cache hit token count reported by the upstream (0 when the field is absent).
	CachedTokens int `json:"cached_tokens,omitempty"`
	// CacheWriteTokens is the number of prompt tokens written into the prefix cache this request.
	//   - first turn of a new session / first request after idling past the upstream TTL: this segment must be written to the cache for the next request to hit;
	//   - a miss that should have hit (account switch, prefix changed).
	// The former is a structural ceiling on hit rate; the latter is the real problem to fix.
	CacheWriteTokens int     `json:"cache_write_tokens,omitempty"`
	Cost             float64 `json:"cost"`
	// Messages / Sys is the size of the history fed back to the upstream in this request (no content).
	// Messages=1 usually means the caller sent only this turn (typically relying on previous_response_id continuation
	// while taking the stateless chat synthesis path); Sys=false means not even a system prompt was sent.
	Messages int  `json:"messages,omitempty"`
	Sys      bool `json:"system,omitempty"`
	// BodyBytes is the size of the request body actually sent upstream (bytes).
	//
	// issue #5 self-check guidance: messages / system only say "whether history was sent"; even long history can still be silently truncated upstream (issue #7: the beginning is cut from about 196 KB).
	// Only outbound bytes together with messages can distinguish "client sent no history", "gateway lost the history",
	// and "upstream truncation".
	BodyBytes int `json:"body_bytes,omitempty"`
	// BodyNearCap means this request body reached at least 90% of the safety limit (advisory only, not blocking).
	BodyNearCap bool `json:"body_near_cap,omitempty"`
	// Compacted means the gateway itself shortened the outbound history to fit (BodyBytes is the
	// compacted size). A compacted body sits at the limit by construction, so it is not "near cap".
	Compacted bool `json:"compacted,omitempty"`
	// UA / IP identify the caller and keep only a redacted view (UA truncated to the first 120 chars; IP is the real client address).
	//
	// Why it exists: BodyBytes + Messages only say "how big, how much history" and cannot say "which client is sending". About 10% of /responses 400s in production on 2026-11-27 were all upstream
	// "conversation exceeds the context window"; the gateway cannot work back from size to a caller,
	// and had to ask each downstream caller to check themselves. With these two fields, the next such incident is attributed straight from the logs.
	// Note that UA is forgeable and often pinned to one value by SDKs: it is a clue, not an identity.
	UA string `json:"ua,omitempty"`
	IP string `json:"ip,omitempty"`
	// Affinity / Prefix are fingerprints of "session stickiness" and "cacheable prefix", for attribution only.
	// Affinity is the caller-provided `X-Session-Affinity` / `prompt_cache_key`; when absent it is the `aa1-...`
	// derived by the gateway from "model + system + tools"; Prefix is the `pf-...` short hash over the same prefix. Together the two answer "why did the hit rate drop":
	//
	//   - Prefix changing every turn under the same Affinity -> the client is rewriting system / tools;
	//   - Affinity and Prefix both stable but `cached_tokens=0` -> account switch or upstream TTL expiry.
	// Neither carries content, and neither participates in account selection (selection only looks at affinity).
	Affinity string `json:"affinity,omitempty"`
	Prefix   string `json:"prefix,omitempty"`
	Err      string `json:"err,omitempty"`
}

// Stats holds cumulative statistics.
type Stats struct {
	TotalRequests  int64 `json:"total_requests"`
	FailedRequests int64 `json:"failed_requests"`
	TotalCharsOut  int64 `json:"total_chars_out"`
	TotalTokensIn  int64 `json:"total_tokens_in"`
	TotalTokensOut int64 `json:"total_tokens_out"`
	// TotalCachedTokens is the total prompt tokens the upstream reported as prefix-cache hits,
	// used to compute the cache hit rate (cached / prompt).
	//
	// Note it is a **cumulative value**: combining it with DayTokensIn (today) into a ratio is wrong (it yields a number that is neither the cumulative nor the daily rate). The console therefore also keeps DayCachedTokens.
	TotalCachedTokens int64 `json:"total_cached_tokens,omitempty"`
	// TotalCacheWriteTokens is the total prompt tokens written into the prefix cache.
	//
	// Full breakdown of the hit rate: read hits / cache writes / fresh (prompt - reads - writes). The "write" part is an investment, not a loss: it buys read hits for later requests.
	TotalCacheWriteTokens int64   `json:"total_cache_write_tokens,omitempty"`
	TotalCost             float64 `json:"total_cost"`
	// Day / DayTokensIn / DayTokensOut / DayCachedTokens are per-local-date usage for the current day.
	// Record resets them automatically across day boundaries (no timer needed); Date uses YYYY-MM-DD.
	Day             string `json:"day,omitempty"`
	DayTokensIn     int64  `json:"day_tokens_in,omitempty"`
	DayTokensOut    int64  `json:"day_tokens_out,omitempty"`
	DayCachedTokens int64  `json:"day_cached_tokens,omitempty"`
	// DayCacheWriteTokens is today's prompt tokens written to the cache (same window as DayCachedTokens).
	DayCacheWriteTokens int64 `json:"day_cache_write_tokens,omitempty"`
	// StartedAt is when stats began (first start); ResetAt is the most recent manual reset.
	//
	// They are separate so the console can explain "stats lower than logs" - resets clear only counters, while logs are retained by design. With only StartedAt, post-reset it becomes "startup time", which is ambiguous.
	//
	StartedAt int64 `json:"started_at"`
	ResetAt   int64 `json:"reset_at,omitempty"`
}

// State is all persisted state.
//
// Logs and Stats are deliberately not written into the main file: they change with every request, which would permanently defeat Save's "skip when unchanged". Logs go to the append-only <base>-logs.jsonl,
// and stats to <base>-stats.json.
type State struct {
	Accounts      []*model.Account `json:"accounts"`
	Keys          []*APIKey        `json:"keys"`
	Settings      Settings         `json:"settings"`
	Stats         Stats            `json:"-"`
	Logs          []LogEntry       `json:"-"`
	Models        []model.Model    `json:"models"`
	DefaultModel  string           `json:"default_model"`
	ModelsUpdated int64            `json:"models_updated"`
	MachineID     string           `json:"machine_id"`
}

// legacyState is the pre-split state file format (with logs / stats), used only for read-time migration.
type legacyState struct {
	Accounts      []*model.Account `json:"accounts"`
	Keys          []*APIKey        `json:"keys"`
	Settings      Settings         `json:"settings"`
	Stats         Stats            `json:"stats"`
	Logs          []LogEntry       `json:"logs"`
	Models        []model.Model    `json:"models"`
	DefaultModel  string           `json:"default_model"`
	ModelsUpdated int64            `json:"models_updated"`
	MachineID     string           `json:"machine_id"`
}

// Store is a lock-protected state container.
type Store struct {
	mu    sync.RWMutex
	path  string
	st    *State
	sched *pool.Scheduler

	// statsPath / logsPath / stickyPath are sidecar files derived from the main path.
	statsPath  string
	logsPath   string
	stickyPath string
	logs       *logStore
	// stickyLast is the plaintext of the last binding-table write, used to skip unchanged rewrites.
	stickyLast []byte

	// When masterKey is non-empty, the state file is encrypted wholesale (AES-256-GCM).
	masterKey []byte
	// encrypted records whether the file was encrypted at the last read/write (for startup logs / console hints).
	encrypted bool
	// lastSaved is the plaintext snapshot from the last save, used to skip unchanged rewrites.
	lastSaved []byte
	// statsDirty marks that stats changed (a separate small file; it changes on every request).
	statsDirty bool

	// savesTotal / savedBytes are the main file's actual write count and plaintext byte count.
	//
	// Once the pool grew to 653 accounts, every request mutated account runtime state, easily defeating "skip when unchanged" and degrading into a full ~950KB rewrite every 30s.
	// These counters (not persisted) let load tests observe write amplification directly instead of guessing.
	savesTotal atomic.Int64
	savedBytes atomic.Int64

	// saveMu serializes persistence.
	//
	// Save is called from many goroutines: the 30s background save, every admin operation, and the "one per account" quota re-probe goroutines after batch enrollment. Without it (measured):
	//   - two Saves shared <path>.tmp, truncating each other; a rename could leave a corrupt file;
	//     on Windows more directly: failing with "file in use by another process";
	//   - the earlier rename got overwritten by the later one, so disk could be older than memory;
	//   - lastSaved's backing array raced between readers and writers (reproducible with -race).
	saveMu sync.Mutex
}

// DefaultSettings returns the default settings.
func DefaultSettings() Settings {
	return Settings{
		ModelAliases:   map[string]string{},
		RequestTimeout: DefaultRequestTimeout,
		MaxRetries:     DefaultMaxRetries,
		LogKeep:        DefaultLogKeep,
		// By default only local origins are allowed; configure LAN access explicitly in the console.
		CORSOrigin:    "",
		FallbackModel: "",
		// issue #7 / tail budgets: defaults are spelled out explicitly, consistent with the console's echo.
		ContextBodyBytes: DefaultContextBodyBytes,
		BodyCapMode:      BodyCapWarn,
		NonStreamBudget:  DefaultNonStreamBudget,
		StreamIdleSec:    DefaultStreamIdle,
		FirstByteSec:     DefaultFirstByte,
	}
}
