// Package model is the upstream protocol data contract: domain types (Account / Model / Allowance, etc.) and protocol constants.
//
// This package depends only on the Go stdlib and, as a zero-internal-dependency leaf, is shared by store / pool / registry /
// credimport / respstate / gateway / deepai / poolsvc / server.
// Full per-version reverse-engineering notes are in docs/recon.md and docs/changes.md.
package model

import (
	"strings"
	"time"
)

// Upstream protocol constants.
const (
	// LaneVersion is the Theos billing lane this gateway targets (8 since 0.3.52, 7 for 0.3.41–0.3.50).
	// The server threshold adjusts dynamically (retested 2026-11-28: 7 returns 426, only 8 passes),
	// and drift from the server lane is observed via /theos lane_version (see Client.LaneHook).
	LaneVersion = "8"

	// AppVersion is the app version upstream uses to identify the client (heartbeat v= and proof check-in v field).
	// Wire protocol 0.3.53 / 0.3.54 vs 0.3.52 rechecked with zero changes (see docs/changes.md §88 / §99 / §102).
	AppVersion = "0.3.54"

	// DesktopUserAgent is the User-Agent the desktop uses for the sponsored-slot render proxy
	// (/gravity-display-proxy).
	//
	// Note: it is used **only** on this one path; other root-path requests like /get_usage_summary still send
	// the Node fetch `node` (see deepai.Client.UsageSummary).
	DesktopUserAgent = "DeepAI-Code"

	// Header names.
	HeaderKeyName  = "Api-Key"             // Upstream uses Api-Key uniformly (case-insensitive)
	HeaderLane     = "X-DeepAI-Code-Theos" // lane version
	HeaderMachine  = "X-DeepAI-Code-Machine"
	HeaderAffinity = "X-Session-Affinity"
	// HeaderInstance is a process-level random instance number (hex of 16 random bytes); the desktop generates one per
	// process and sends it with every JSON request.
	HeaderInstance = "X-DeepAI-Code-Instance"
	// HeaderCheckIn is the check-in nonce issued by /theos, echoed only on /theos requests.
	HeaderCheckIn = "X-DeepAI-Code-Check-In"
	// HeaderBeacon is the client heartbeat on /theos requests.
	//
	// Shape `v=<version>;up=<seconds>;pi=<0|1>;focus=<0|1>`, where focus appears only when
	// the focus state is known (see deepaiBeacon): the gateway has no window focus, so it is omitted.
	HeaderBeacon = "X-DeepAI-Code-Beacon"
	// HeaderProof is the self-proof header added in 0.3.52 (lane 8).
	//
	// The value is computed by the bundled native helper `t3-resource-monitor --attest` with "this build key"
	// (24–64 hex), with /theos and model calls each sending the helper one request shape:
	//   - check-in proof: `{n: nonce about to be echoed | "", a: sha256(apiKey), m: machine fingerprint, i: instance number, v: version}`
	//   - call tag: `{n: checkIn.nonce from the latest /theos, b: sha256(request body)}` (omitted before a nonce is available)
	// The client omits the header when the helper is missing / 5s timeout / non-conforming output.
	//
	// The gateway explicitly controls the policy via DEEPAI_PROOF (off/random/helper) (see internal/deepai/proof.go);
	// measured 2026-11-28 upstream still does not validate (missing header / random value / real helper all 200).
	HeaderProof = "X-DeepAI-Code-Proof"

	// Upstream error codes.
	CodeSessionBusy     = "session_busy"
	CodeLaneUnsupported = "lane_version_unsupported"
	CodeSocialLogin     = "social_login_required"
	CodeMachineRequired = "machine_required"
	CodeEmailUnverified = "email_unverified"
	CodeAuthRequired    = "auth_required"
	CodeInvalidAPIKey   = "invalid_api_key"
	CodeInvalidReq      = "invalid_request_error"
	// CodeCheckInRefused is check-in rate limiting: the account is fine and inference works,
	// but check-in is blocked that day — it stays on the stand-in branch until tomorrow.
	CodeCheckInRefused = "check_in_refused"
	// CodeTheosExhausted is "account daily quota used up": when paid models are drained / balance negative
	// upstream returns 403 with refresh_at in the body (next grant time).
	//
	// Measured 2026-11-13 (v0.1.3 era): balance=-7.58 hitting minimax-m3 gave
	// {"error":{"code":"theos_exhausted","refresh_at":"..."}}.
	//
	// It is an account-level, same-day self-healing terminal state: switching helps, retrying the same account does not.
	CodeTheosExhausted = "theos_exhausted"
	// CodeNotDeepAICodeMsg is the old "body is not the desktop shape" rejection text.
	CodeNotDeepAICodeMsg = "not one deepai code sends"
	// CodeNotAcceptedMsg is the new text for the same threshold (measured 2026-11-13):
	// 400 {"error":{"message":"This request cannot be accepted.",
	// "type":"invalid_request_error","code":"invalid_request_error"}}.
	// Trigger: UA=node + known client machine fingerprint + missing system message (adding system yields 200,
	// tools not needed); unknown fingerprint or a different UA do not trigger. Both texts count as BodyRejected.
	CodeNotAcceptedMsg = "this request cannot be accepted"

	// StatusBlocked is the account-level "upstream policy block" status (currently from social_login_required).
	//
	// Unlike plain errors: not a network/quota issue, account switching does not save it,
	// the scheduler skips it until a successful /theos sets it back to ok.
	StatusBlocked = "blocked"

	// StatusError is the "last call failed" state. It self-heals: on the next success, or
	// after ErrorStaleAfter without another failure it no longer counts (see AccountReady).
	StatusError = "error"

	// ErrorStaleAfter is the window in which an error still represents the present.
	//
	// 10 minutes is chosen because upstream failures like EOF / 429 "Too many requests today" arrive
	// per request and in bursts, while account monitoring / real traffic retry within 5 minutes;
	// over 10 minutes without failure means historical noise that should not weigh on the badge.
	ErrorStaleAfter = 10 * time.Minute

	// Path prefix.
	ModelBasePath = "/deepai_code"

	// Model catalog paths (relative to ModelBasePath).
	PathModels       = "/models"
	PathChat         = "/chat/completions"
	PathResponses    = "/responses"
	PathTheos        = "/theos"
	PathWebSearch    = "/web_search"
	PathFindService  = "/find_service"
	PathSessionsList = "/sessions/list"
	PathSessionsGet  = "/sessions/get"
	PathSessionsDel  = "/sessions/delete"
	PathSessionsSave = "/sessions/save" // Added in 0.3.20: cloud sessions / preference upload
	// PathSessionsSaveRecords is the incremental history snapshot endpoint added in 0.3.41 (metadata + appended records,
	// falling back to /sessions/save past 20,000 records / 32 MiB / 64 KiB metadata).
	// The gateway does not implement cloud session sync; the endpoint set is only registered here.
	PathSessionsSaveRecords = "/sessions/save_records"
	PathSessionTurn         = "/session_turn"
	PathSignIn              = "/desktop_auth/"
	PathExchange            = "/desktop_auth/exchange/"
	PathExchangeV2          = "/desktop_auth/exchange/v2/"

	// Root paths (not under /deepai_code).
	PathUsageSummary      = "/get_usage_summary"
	PathSpeechToText      = "/speech_to_text"
	PathAttachments       = "/chat_attachments/upload"
	PathAttachmentsGet    = "/chat_attachments/get"
	PathGravityDisplay    = "/gravity-display-proxy"
	PathGravityImpression = "/gravity-imp"

	// DefaultOrigin is the production primary upstream (and the domain the browser login page is pinned to).
	DefaultOrigin = "https://api.deepai.org"
	// AlternateOrigin is the backup production upstream used by default from desktop 0.3.50+.
	AlternateOrigin = "https://api2.deepai.org"

	// DefaultModel is the fallback model when the catalog is unavailable.
	DefaultModel = "glm-5.3-flash"
)

// SignInOrigin returns the upstream origin the browser login page should use.
//
// Matches desktop 0.3.50–0.3.54 (src/deepai/api.ts: deepAISignInUrl):
// both production domains (api.deepai.org / api2.deepai.org) are pinned to api.deepai.org,
// avoiding OAuth redirects to api2; non-production overrides (self-hosted proxy / local stub) are kept.
func SignInOrigin(apiOrigin string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(apiOrigin), "/")
	if strings.EqualFold(trimmed, DefaultOrigin) || strings.EqualFold(trimmed, AlternateOrigin) {
		return DefaultOrigin
	}
	return trimmed
}

// Model is one entry in the upstream model catalog.
type Model struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	Reasoning       bool              `json:"reasoning"`
	Input           []string          `json:"input"`
	ContextWindow   int               `json:"contextWindow"`
	MaxTokens       int               `json:"maxTokens"`
	Premier         bool              `json:"premier,omitempty"`
	API             string            `json:"api,omitempty"` // empty = chat/completions; openai-responses = /responses
	TheosPerRequest string            `json:"theosPerRequest,omitempty"`
	TheosPerSecond  map[string]string `json:"theosPerSecond,omitempty"`
}

// IsResponses reports whether the model uses the OpenAI Responses endpoint.
func (m Model) IsResponses() bool { return m.API == "openai-responses" }

// Free reports whether the model is free (0 Theos per request).
func (m Model) Free() bool {
	if m.TheosPerRequest != "" {
		return m.TheosPerRequest == "0" || m.TheosPerRequest == "0.0" || m.TheosPerRequest == "0.00"
	}
	return !m.Premier
}

// SupportsImage reports whether the model accepts image input.
func (m Model) SupportsImage() bool {
	for _, in := range m.Input {
		if in == "image" {
			return true
		}
	}
	return false
}

// Credentials are DeepAI account credentials saved by the desktop.
type Credentials struct {
	APIKey   string `json:"apiKey"`
	Username string `json:"username"`
	IsPro    bool   `json:"isPro"`
}

// CheckIn is the check-in challenge in a /theos response (issued on success and refusal).
//
// The desktop caches it and sends X-DeepAI-Code-Check-In: <nonce> on the next /theos,
// re-checking in every half of seconds.
type CheckIn struct {
	Nonce   string `json:"nonce"`
	Seconds int    `json:"seconds"`
}

// Valid reports whether the challenge is echoable (nonce is 32 lowercase hex, seconds positive).
func (c *CheckIn) Valid() bool {
	if c == nil || c.Seconds <= 0 || len(c.Nonce) != 32 {
		return false
	}
	for _, r := range c.Nonce {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// Allowance is the quota info returned by /theos.
type Allowance struct {
	Enabled     bool     `json:"enabled"`
	Balance     string   `json:"balance,omitempty"`
	Granted     string   `json:"granted,omitempty"`
	RefreshAt   string   `json:"refresh_at,omitempty"`
	LaneVersion int      `json:"lane_version,omitempty"`
	CheckIn     *CheckIn `json:"check_in,omitempty"`
	CheckedAt   int64    `json:"checked_at,omitempty"`
}

// Clone returns a copy of the allowance (nil safe).
func (a *Allowance) Clone() *Allowance {
	if a == nil {
		return nil
	}
	cp := *a
	if a.CheckIn != nil {
		ci := *a.CheckIn
		cp.CheckIn = &ci
	}
	return &cp
}

// UsageSummary is the /get_usage_summary response (fields kept as needed).
type UsageSummary struct {
	IsPro             bool    `json:"is_pro"`
	Plan              string  `json:"plan"`
	IsAuthenticated   bool    `json:"is_authenticated"`
	CreditsRemaining  float64 `json:"credits_remaining"`
	TotalOverageCost  float64 `json:"total_overage_cost"`
	HasOverages       bool    `json:"has_overages"`
	PeriodDescription string  `json:"period_description"`
}

// Account is one DeepAI upstream account (= one API Key).
type Account struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Source   string `json:"source"` // desktop / manual / oauth / register
	APIKey   string `json:"api_key"`
	Username string `json:"username"`
	IsPro    bool   `json:"is_pro"`

	// Web account info (written by registration; for reruns and audit).
	Email         string `json:"email,omitempty"`
	Password      string `json:"password,omitempty"`
	WebSessionID  string `json:"session_id,omitempty"`
	CSRFToken     string `json:"csrf_token,omitempty"`
	UserPK        int64  `json:"user_pk,omitempty"`
	Plan          string `json:"plan,omitempty"`
	EmailVerified bool   `json:"email_verified"`
	RegisteredAt  int64  `json:"registered_at,omitempty"`
	LastVerified  int64  `json:"last_verified,omitempty"`

	// Group is the pool group (empty equals default).
	Group string `json:"group,omitempty"`

	// Proxy is the upstream proxy for this account inference (full URL, local only).
	Proxy       string `json:"proxy,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`

	// Browser fingerprint snapshot (written at registration). The inference side sends the same headers, otherwise "register with Chrome,
	// infer with empty UA" is itself a detectable anomaly.
	UserAgent      string `json:"user_agent,omitempty"`
	AcceptLanguage string `json:"accept_language,omitempty"`
	SecCHUA        string `json:"sec_ch_ua,omitempty"`
	Platform       string `json:"platform,omitempty"`

	// MachineID is the account-specific raw machine fingerprint (UUID).
	//
	// Upstream grants free quota once per day per X-DeepAI-Code-Machine; accounts sharing
	// one fingerprint means only the first gets quota. Generated per account at registration.
	// Empty falls back to the process-level MachineID() (historical accounts + desktop import).
	MachineID string `json:"machine_id,omitempty"`

	Enabled  bool   `json:"enabled"`
	Status   string `json:"status"` // ok / error / blocked / unknown
	Note     string `json:"note"`
	LastUsed int64  `json:"last_used"`
	LastErr  string `json:"last_err"`
	Failures int    `json:"failures"`

	// LastErrAt is the last time it was marked error (Unix seconds, 0 = older record).
	//
	// Reason: status=error is **the last request result**, not a permanent property.
	// Without a timestamp one probabilistic EOF / 429 keeps the account "unhealthy" forever,
	// the badge stuck at 1/16 while the pool works (see docs/changes.md §45).
	// With it, "is the error recent" can be a health criterion.
	LastErrAt int64 `json:"last_err_at,omitempty"`

	// ProbeAfter is the next allowed quota probe time (Unix seconds, 0 = no cooldown).
	//
	// Failed probes back off per attempt: without this, the background quota guard re-probes the same batch every 5 minutes
	// of failed accounts (another write amplification beyond docs/performance.md §14),
	// while failures often come in bursts (egress faults / upstream flakiness).
	ProbeAfter int64 `json:"probe_after,omitempty"`
	// ProbeFailures is the consecutive probe failure count (reset on success).
	ProbeFailures int `json:"probe_failures,omitempty"`

	// Theos is the latest /theos probe result (display only, no scheduling).
	Theos *Allowance `json:"theos,omitempty"`

	// QuotaUntil is the "daily quota used up" recovery time (Unix seconds, 0 = none).
	//
	// Source: inference returns 403 theos_exhausted (paid models / negative balance). Unlike
	// Blocked it needs no manual work and returns to usable after this time; before then
	// the scheduler skips it, avoiding a wasted 403 per request.
	QuotaUntil int64 `json:"quota_until,omitempty"`
}

// Clone returns a deep copy of the account (including Theos).
//
// The pool holds the only mutable instance; Clone is always returned so callers do not
// mutate fields outside the lock and race scheduling / background probes.
func (a *Account) Clone() *Account {
	if a == nil {
		return nil
	}
	cp := *a
	cp.Theos = a.Theos.Clone()
	return &cp
}

// MergeFrom folds existing account ex runtime state and missing identity fields into a.
//
// For "same account re-imported / re-registered", with two policies:
//   - runtime state (Failures / Status / LastErr / LastUsed / Theos) follows ex:
//     an import must not wipe failure counts and quota cache;
//   - identity fields prefer a non-empty a, falling back to ex only when empty: re-import must not clear
//     "earned" info like machine fingerprint, proxy, fingerprint snapshot (clearing breaks
//
// upstream quota attribution or makes registration/inference traits inconsistent).
func (a *Account) MergeFrom(ex *Account) {
	if a == nil || ex == nil {
		return
	}
	a.ID = ex.ID
	a.Failures = ex.Failures
	a.LastUsed = ex.LastUsed
	a.Status = ex.Status
	a.LastErr = ex.LastErr
	a.LastErrAt = ex.LastErrAt
	a.Theos = ex.Theos
	a.ProbeAfter = ex.ProbeAfter
	a.ProbeFailures = ex.ProbeFailures
	a.QuotaUntil = ex.QuotaUntil
	// If the API key rotated (e.g. fresh browser sign-in), clear stale probe backoff and errors so the new key probes immediately.
	if a.APIKey != "" && ex.APIKey != "" && a.APIKey != ex.APIKey {
		a.ProbeAfter = 0
		a.ProbeFailures = 0
		a.QuotaUntil = 0
		a.Failures = 0
		if a.Status == StatusError || a.Status == StatusBlocked {
			a.Status = "unknown"
			a.LastErr = ""
			a.LastErrAt = 0
		}
	}

	fill := []struct {
		dst *string
		src string
	}{
		{&a.Name, ex.Name},
		{&a.Email, ex.Email},
		{&a.Password, ex.Password},
		{&a.Note, ex.Note},
		{&a.Proxy, ex.Proxy},
		{&a.Fingerprint, ex.Fingerprint},
		{&a.MachineID, ex.MachineID},
		{&a.UserAgent, ex.UserAgent},
		{&a.AcceptLanguage, ex.AcceptLanguage},
		{&a.SecCHUA, ex.SecCHUA},
		{&a.Platform, ex.Platform},
	}
	for _, f := range fill {
		if *f.dst == "" {
			*f.dst = f.src
		}
	}
	if !a.EmailVerified {
		a.EmailVerified = ex.EmailVerified
	}
	if (a.Group == "" || a.Group == "default") && ex.Group != "" {
		a.Group = ex.Group
	}
	if a.RegisteredAt == 0 {
		a.RegisteredAt = ex.RegisteredAt
	}
}

// GroupName returns the normalized group name.
func (a *Account) GroupName() string {
	if a == nil {
		return "default"
	}
	g := strings.TrimSpace(a.Group)
	if g == "" {
		return "default"
	}
	return g
}

// Registration is account info produced by the web registration path.
type Registration struct {
	Email          string
	Password       string
	Username       string
	APIKey         string
	SessionID      string
	CSRFToken      string
	UserPK         int64
	Plan           string
	EmailVerified  bool
	Group          string
	Proxy          string
	Fingerprint    string
	MachineID      string
	UserAgent      string
	AcceptLanguage string
	SecCHUA        string
	Platform       string
	Source         string
}

// KeyID returns a stable short API Key id (for dedup and logs, no plaintext).
func (a *Account) KeyID() string { return KeyFingerprint(a.APIKey) }

// SessionID returns a session id for display/troubleshooting.
func (a *Account) SessionID() string { return ShortHash(a.APIKey) }

// DefaultModelEntry is the built-in fallback entry when the catalog is unavailable.
//
// Field values are the measured 2026-11-20 online /models values for glm-5.3-flash:
// `contextWindow 320,000` / `maxTokens 131,072` / `theosPerRequest "0"` /
// `input [text,image]` / `reasoning true`. The fallback is used only on "first start before the catalog is fetched"
// and "catalog refresh failure"; values must match upstream — an earlier hard-coded `1,048,576`
// made clients build 1M-context requests that upstream rejected (all catalog entries converged to 320,000 since lane 7).
func DefaultModelEntry() Model {
	return Model{
		ID:              DefaultModel,
		Name:            "GLM 5.3 Flash",
		Reasoning:       true,
		Input:           []string{"text", "image"},
		ContextWindow:   320000,
		MaxTokens:       131072,
		TheosPerRequest: "0",
	}
}
