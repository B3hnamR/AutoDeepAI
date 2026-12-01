package store

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// --- Defaults, normalization, and validation of settings ---
//
// Why centralized here: Settings is a flat struct of 15 fields that the console
// can rewrite freely at runtime. Previously every consumer had its own fallback —
//
//	anthropic.requestTimeout()  if sec <= 0 { sec = 600 }
//	upstream.openModel()        if maxTries <= 0 { maxTries = 3 }
//	admin.settingsPatch.apply() if *p.X > 0 { ... }
//
// Three copies of the rules meant changing a default required three edits, and
// "0 means off" vs "0 means unset" were mixed in the same condition (rate limit
// 0 = off, retry count 0 = unset). Now:
//
//	Normalize()  only fills fields where "0 has no meaning", and must be idempotent
//	Validate()   called before admin writes; returns a readable reason (4xx text)
//	Runtime()    converts common items to Duration / int so consumers stop computing

// Defaults for settings (also the targets when "reset to zero").
const (
	DefaultRequestTimeout = 600   // seconds; total budget for long upstream replies + retries
	DefaultMaxRetries     = 3     // max accounts tried per request
	DefaultLogKeep        = 500   // request log entries kept
	DefaultCheckinBlockMS = 0     // 0 = use client default budget (10s)
	MaxRequestTimeout     = 86400 // one day; longer only masks hangs
	MaxRetriesCeiling     = 20
	MaxLogKeep            = 100000
	MaxCheckinBlockMS     = 600000 // 10 min; checkin cap itself is on the 10s scale
)

// Defaults and ranges for the non-stream budget / upstream response timeouts / body cap (issue #7, 2026-11-25 long tail).
const (
	// DefaultNonStreamBudget is the overall budget for non-stream requests: wider than
	// the old hardcoded 90s, but shorter than request_timeout (default 600s) so slow
	// requests don't hold pool accounts for a long time.
	DefaultNonStreamBudget = 180
	MinNonStreamBudget     = 30
	MaxNonStreamBudget     = 600

	// DefaultStreamIdle is the inter-frame idle budget for streaming; DefaultFirstByte is the first-byte budget for non-streaming.
	DefaultStreamIdle = 120
	MinStreamIdle     = 10
	MaxStreamIdle     = 600
	DefaultFirstByte  = 300
	MinFirstByte      = 30
	MaxFirstByte      = 600

	// DefaultContextBodyBytes is the safe cap on upstream request bodies (issue #7 measured silent truncation from ~196 KB).
	DefaultContextBodyBytes = 196608
	MinContextBodyBytes     = 4096
	MaxContextBodyBytes     = 64 << 20

	// BodyCapWarn only warns (existing behavior); BodyCapReject returns 400 directly.
	BodyCapWarn   = "warn"
	BodyCapReject = "reject"
)

// Runtime is a "converted, ready-to-use" view of the settings.
//
// It only holds values the hot path actually needs with a single conversion rule;
// other fields are read directly from Settings.
type Runtime struct {
	// RequestTimeout is the overall per-request budget (guaranteed > 0).
	RequestTimeout time.Duration
	// MaxRetries is the max number of accounts tried per request (guaranteed >= 1).
	MaxRetries int
	// LogKeep is the number of log entries kept (guaranteed >= 1).
	LogKeep int
	// CheckinBudget is the wait budget for the pre-inference synchronous checkin; 0 = use the client default.
	CheckinBudget time.Duration
	// NonStreamBudget is the overall budget for non-stream requests (guaranteed > 0).
	NonStreamBudget time.Duration
	// StreamIdle / FirstByte are the inter-frame idle / first-byte budgets for upstream responses (guaranteed > 0).
	StreamIdle time.Duration
	FirstByte  time.Duration
}

// Normalize returns a normalized copy of the settings (idempotent).
//
// Only fields where "0 / negative has no meaning" are handled. The following zeros are
// **valid semantics** and must be preserved:
//   - CORSOrigin empty = only allow same-machine origins;
//   - RateLimitRPS / RateLimitBurst / KeyConcurrency 0 = unlimited;
//   - CheckinBlockMS 0 = use the client default 10s;
//   - StrictModel / PresetDesktopShape false = disabled.
func (s Settings) Normalize() Settings {
	if s.RequestTimeout <= 0 {
		s.RequestTimeout = DefaultRequestTimeout
	}
	if s.MaxRetries <= 0 {
		s.MaxRetries = DefaultMaxRetries
	}
	if s.LogKeep <= 0 {
		s.LogKeep = DefaultLogKeep
	}
	// Negatives are clamped to 0 (only possible from hand-edited state files).
	if s.RateLimitRPS < 0 {
		s.RateLimitRPS = 0
	}
	if s.RateLimitBurst < 0 {
		s.RateLimitBurst = 0
	}
	if s.KeyConcurrency < 0 {
		s.KeyConcurrency = 0
	}
	if s.CheckinBlockMS < 0 {
		s.CheckinBlockMS = 0
	}
	if s.NonStreamBudget <= 0 {
		s.NonStreamBudget = DefaultNonStreamBudget
	}
	if s.StreamIdleSec <= 0 {
		s.StreamIdleSec = DefaultStreamIdle
	}
	if s.FirstByteSec <= 0 {
		s.FirstByteSec = DefaultFirstByte
	}
	if s.ContextBodyBytes <= 0 {
		s.ContextBodyBytes = DefaultContextBodyBytes
	}
	// BodyCapMode: empty (old state file / first start) equals warn, preserving existing semantics.
	s.BodyCapMode = strings.ToLower(strings.TrimSpace(s.BodyCapMode))
	if s.BodyCapMode == "" {
		s.BodyCapMode = BodyCapWarn
	}
	s.CORSOrigin = strings.TrimSpace(s.CORSOrigin)
	s.FallbackModel = strings.TrimSpace(s.FallbackModel)
	s.Lane = strings.TrimSpace(s.Lane)
	if s.ModelAliases == nil {
		s.ModelAliases = map[string]string{}
	}
	return s
}

// Validate checks whether the settings are usable; the returned error is sent directly as 4xx text.
//
// Division of labor vs Normalize: Normalize tolerates "unset" (fills defaults), Validate only rejects
// values that were explicitly set but cannot hold (out of range, NaN, wildcard origins).
func (s Settings) Validate() error {
	if s.RequestTimeout < 1 || s.RequestTimeout > MaxRequestTimeout {
		return fmt.Errorf("request timeout must be between 1 and %d seconds (got %d)", MaxRequestTimeout, s.RequestTimeout)
	}
	if s.MaxRetries < 1 || s.MaxRetries > MaxRetriesCeiling {
		return fmt.Errorf("retry count must be between 1 and %d (got %d)", MaxRetriesCeiling, s.MaxRetries)
	}
	if s.LogKeep < 1 || s.LogKeep > MaxLogKeep {
		return fmt.Errorf("log retention must be between 1 and %d entries (got %d)", MaxLogKeep, s.LogKeep)
	}
	if s.CheckinBlockMS < 0 || s.CheckinBlockMS > MaxCheckinBlockMS {
		return fmt.Errorf("checkin block budget must be between 0 and %d ms (got %d)", MaxCheckinBlockMS, s.CheckinBlockMS)
	}
	if err := s.validateBudgets(); err != nil {
		return err
	}
	if math.IsNaN(s.RateLimitRPS) || math.IsInf(s.RateLimitRPS, 0) {
		return fmt.Errorf("requests per second must be a finite number (got %v)", s.RateLimitRPS)
	}
	if s.RateLimitRPS < 0 {
		return fmt.Errorf("requests per second cannot be negative (got %v)", s.RateLimitRPS)
	}
	if s.RateLimitBurst < 0 {
		return fmt.Errorf("burst capacity cannot be negative (got %d)", s.RateLimitBurst)
	}
	if s.KeyConcurrency < 0 {
		return fmt.Errorf("per-key concurrency cap cannot be negative (got %d)", s.KeyConcurrency)
	}
	// A wildcard origin would open the admin surface to any site (including SameSite/CORS preflight),
	// matching guard.Origin's "no wildcards" policy.
	for _, origin := range strings.Split(s.CORSOrigin, ",") {
		origin = strings.TrimSpace(origin)
		if origin == "" {
			continue
		}
		if strings.Contains(origin, "*") {
			return fmt.Errorf("CORS origins do not support wildcards: %q (list them individually, or use an empty value to allow only same-machine)", origin)
		}
	}
	return nil
}

// validateBudgets validates the "budget-like" fields: timeouts / body caps.
//
// Split out separately because they differ only in numeric ranges (and new fields keep
// appearing); leaving them in Validate would pile that function up with ifs — complexity
// high enough to hide the real business rules (e.g. the CORS wildcard ban). When the two
// disagree, Normalize wins (0 = unset).
func (s Settings) validateBudgets() error {
	check := func(name string, v, min, max int, unit string) error {
		if v < min || v > max {
			return fmt.Errorf("%s must be between %d and %d %s (got %d)", name, min, max, unit, v)
		}
		return nil
	}
	if err := check("non-stream budget", s.NonStreamBudget, MinNonStreamBudget, MaxNonStreamBudget, "seconds"); err != nil {
		return err
	}
	if err := check("stream idle timeout", s.StreamIdleSec, MinStreamIdle, MaxStreamIdle, "seconds"); err != nil {
		return err
	}
	if err := check("first-byte timeout", s.FirstByteSec, MinFirstByte, MaxFirstByte, "seconds"); err != nil {
		return err
	}
	if err := check("body cap", s.ContextBodyBytes, MinContextBodyBytes, MaxContextBodyBytes, "bytes"); err != nil {
		return err
	}
	if s.BodyCapMode != BodyCapWarn && s.BodyCapMode != BodyCapReject {
		return fmt.Errorf("body cap handling must be %q or %q (got %q)", BodyCapWarn, BodyCapReject, s.BodyCapMode)
	}
	return nil
}

// RuntimeView returns the converted runtime view (normalizes first; callers need no preprocessing).
func (s Settings) RuntimeView() Runtime {
	s = s.Normalize()
	return Runtime{
		RequestTimeout:  time.Duration(s.RequestTimeout) * time.Second,
		MaxRetries:      s.MaxRetries,
		LogKeep:         s.LogKeep,
		CheckinBudget:   time.Duration(s.CheckinBlockMS) * time.Millisecond,
		NonStreamBudget: time.Duration(s.NonStreamBudget) * time.Second,
		StreamIdle:      time.Duration(s.StreamIdleSec) * time.Second,
		FirstByte:       time.Duration(s.FirstByteSec) * time.Second,
	}
}
