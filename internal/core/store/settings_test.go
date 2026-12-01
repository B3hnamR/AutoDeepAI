package store

import (
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- Settings defaults / normalization / validation ---
//
// These three rules were previously scattered across three places
// (anthropic.requestTimeout's <=0 -> 600, upstream.openModel's <=0 -> 3,
// admin.settingsPatch's >0 check). Now defined once on store.Settings,
// and the tests guard "which zeros are valid semantics" at the same time.

// TestNormalizeFillsUnsetDefaults verifies that fields with "no zero semantics" get default values.
func TestNormalizeFillsUnsetDefaults(t *testing.T) {
	got := Settings{}.Normalize()
	if got.RequestTimeout != DefaultRequestTimeout {
		t.Fatalf("RequestTimeout = %d, want %d", got.RequestTimeout, DefaultRequestTimeout)
	}
	if got.MaxRetries != DefaultMaxRetries {
		t.Fatalf("MaxRetries = %d, want %d", got.MaxRetries, DefaultMaxRetries)
	}
	if got.LogKeep != DefaultLogKeep {
		t.Fatalf("LogKeep = %d, want %d", got.LogKeep, DefaultLogKeep)
	}
	if got.ModelAliases == nil {
		t.Fatal("ModelAliases should not be nil (callers range over it directly)")
	}
}

// TestNormalizeKeepsIntentionalZero locks in fields where "0 is valid semantics" from being rewritten.
//
// These zeros mean respectively: no rate limiting / no concurrency cap / use the client's
// default check-in budget / allow loopback sources only. Once normalized to non-zero, the
// console's "disable rate limiting" would silently stop working.
func TestNormalizeKeepsIntentionalZero(t *testing.T) {
	in := Settings{
		RateLimitRPS:   0,
		RateLimitBurst: 0,
		KeyConcurrency: 0,
		CheckinBlockMS: 0,
		CORSOrigin:     "",
		StrictModel:    false,
	}
	got := in.Normalize()
	if got.RateLimitRPS != 0 || got.RateLimitBurst != 0 || got.KeyConcurrency != 0 {
		t.Fatalf("rate-limit zeros (= disabled) were rewritten: %+v", got)
	}
	if got.CheckinBlockMS != DefaultCheckinBlockMS {
		t.Fatalf("CheckinBlockMS = %d, want it kept at %d (0 = client default)", got.CheckinBlockMS, DefaultCheckinBlockMS)
	}
	if got.CORSOrigin != "" {
		t.Fatalf("empty CORSOrigin (= loopback only) was rewritten to %q", got.CORSOrigin)
	}
}

// TestNormalizeIsIdempotent verifies idempotence (Settings() runs Normalize on every read).
func TestNormalizeIsIdempotent(t *testing.T) {
	first := Settings{RequestTimeout: -5, MaxRetries: -1, RateLimitRPS: -2, CORSOrigin: "  a.com  "}.Normalize()
	second := first.Normalize()
	if first.RequestTimeout != second.RequestTimeout ||
		first.MaxRetries != second.MaxRetries ||
		first.LogKeep != second.LogKeep ||
		first.RateLimitRPS != second.RateLimitRPS ||
		first.CORSOrigin != second.CORSOrigin ||
		len(first.ModelAliases) != len(second.ModelAliases) {
		t.Fatalf("Normalize is not idempotent:\n%+v\n%+v", first, second)
	}
	if first.RequestTimeout != DefaultRequestTimeout || first.MaxRetries != DefaultMaxRetries {
		t.Fatalf("negative values should normalize to defaults: %+v", first)
	}
	if first.RateLimitRPS != 0 {
		t.Fatalf("negative RPS should clamp to 0, got %v", first.RateLimitRPS)
	}
	if first.CORSOrigin != "a.com" {
		t.Fatalf("origin should be trimmed, got %q", first.CORSOrigin)
	}
}

// TestBudgetSettingsDefaultsAndRange pins the issue #7 / long-tail budget settings group.
//
// All of them are console-tunable, so "0 = unset" must get default values, out-of-range must
// be rejected, and reject must be a valid mode - missing any of the three silently changes
// semantics in production.
func TestBudgetSettingsDefaultsAndRange(t *testing.T) {
	def := Settings{}.Normalize()
	if def.ContextBodyBytes != DefaultContextBodyBytes {
		t.Fatalf("ContextBodyBytes = %d, want %d", def.ContextBodyBytes, DefaultContextBodyBytes)
	}
	if def.BodyCapMode != BodyCapWarn {
		t.Fatalf("BodyCapMode = %q, want %q (old state files lack this field)", def.BodyCapMode, BodyCapWarn)
	}
	if def.NonStreamBudget != DefaultNonStreamBudget || def.StreamIdleSec != DefaultStreamIdle || def.FirstByteSec != DefaultFirstByte {
		t.Fatalf("wrong budget defaults: %+v", def)
	}

	rt := def.RuntimeView()
	if rt.NonStreamBudget != time.Duration(DefaultNonStreamBudget)*time.Second {
		t.Fatalf("Runtime.NonStreamBudget = %v", rt.NonStreamBudget)
	}
	if rt.StreamIdle != time.Duration(DefaultStreamIdle)*time.Second || rt.FirstByte != time.Duration(DefaultFirstByte)*time.Second {
		t.Fatalf("Runtime idle/first-byte budgets = %v / %v", rt.StreamIdle, rt.FirstByte)
	}

	// reject is a valid mode (issue #7's strict handling).
	reject := def
	reject.BodyCapMode = BodyCapReject
	if err := reject.Validate(); err != nil {
		t.Fatalf("reject should be accepted: %v", err)
	}

	cases := []struct {
		name string
		mut  func(*Settings)
		want string
	}{
		{"non-stream budget too small", func(s *Settings) { s.NonStreamBudget = MinNonStreamBudget - 1 }, "non-stream budget"},
		{"non-stream budget too large", func(s *Settings) { s.NonStreamBudget = MaxNonStreamBudget + 1 }, "non-stream budget"},
		{"idle timeout too small", func(s *Settings) { s.StreamIdleSec = MinStreamIdle - 1 }, "stream idle timeout"},
		{"first byte too large", func(s *Settings) { s.FirstByteSec = MaxFirstByte + 1 }, "first-byte timeout"},
		{"body cap too small", func(s *Settings) { s.ContextBodyBytes = MinContextBodyBytes - 1 }, "body cap"},
		{"body cap too large", func(s *Settings) { s.ContextBodyBytes = MaxContextBodyBytes + 1 }, "body cap"},
		{"invalid over-limit mode", func(s *Settings) { s.BodyCapMode = "drop" }, "body cap handling"},
	}
	for _, c := range cases {
		st := def
		c.mut(&st)
		err := st.Validate()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: expected error containing %q, got %v", c.name, c.want, err)
		}
	}
}

// TestValidateAcceptsDefaults verifies the default settings pass validation for good reason.
func TestValidateAcceptsDefaults(t *testing.T) {
	if err := DefaultSettings().Normalize().Validate(); err != nil {
		t.Fatalf("default settings should not fail validation: %v", err)
	}
}

// TestValidateRejectsOutOfRange table-driven coverage of each out-of-range case.
func TestValidateRejectsOutOfRange(t *testing.T) {
	base := DefaultSettings()
	cases := []struct {
		name string
		mut  func(*Settings)
		want string // keyword expected to appear in the error
	}{
		{"timeout of 0", func(s *Settings) { s.RequestTimeout = 0 }, "request timeout"},
		{"timeout too large", func(s *Settings) { s.RequestTimeout = MaxRequestTimeout + 1 }, "request timeout"},
		{"retries of 0", func(s *Settings) { s.MaxRetries = 0 }, "retry count"},
		{"retries too large", func(s *Settings) { s.MaxRetries = MaxRetriesCeiling + 1 }, "retry count"},
		{"log keep of 0", func(s *Settings) { s.LogKeep = 0 }, "log retention"},
		{"log keep too large", func(s *Settings) { s.LogKeep = MaxLogKeep + 1 }, "log retention"},
		{"check-in budget too large", func(s *Settings) { s.CheckinBlockMS = MaxCheckinBlockMS + 1 }, "checkin block budget"},
		{"negative RPS", func(s *Settings) { s.RateLimitRPS = -1 }, "requests per second"},
		{"NaN RPS", func(s *Settings) { s.RateLimitRPS = math.NaN() }, "finite number"},
		{"Inf RPS", func(s *Settings) { s.RateLimitRPS = math.Inf(1) }, "finite number"},
		{"negative burst", func(s *Settings) { s.RateLimitBurst = -1 }, "burst capacity"},
		{"negative concurrency", func(s *Settings) { s.KeyConcurrency = -1 }, "concurrency cap"},
		{"origin wildcard", func(s *Settings) { s.CORSOrigin = "https://*.example.com" }, "wildcard"},
		{"origin asterisk", func(s *Settings) { s.CORSOrigin = "*" }, "wildcard"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := base
			c.mut(&st)
			err := st.Validate()
			if err == nil {
				t.Fatalf("%s should fail validation", c.name)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %q, want it to contain %q", err.Error(), c.want)
			}
		})
	}
}

// TestValidateAllowsExplicitOriginList verifies explicitly listed origins pass.
func TestValidateAllowsExplicitOriginList(t *testing.T) {
	st := DefaultSettings()
	st.CORSOrigin = "http://a.example.com, https://b.example.com:8443"
	if err := st.Validate(); err != nil {
		t.Fatalf("explicit origin list should not be rejected: %v", err)
	}
}

// TestRuntimeViewConvertsUnits verifies unit conversion happens only in RuntimeView.
func TestRuntimeViewConvertsUnits(t *testing.T) {
	rt := Settings{RequestTimeout: 90, MaxRetries: 5, LogKeep: 1234, CheckinBlockMS: 2500}.RuntimeView()
	if rt.RequestTimeout != 90*time.Second {
		t.Fatalf("RequestTimeout = %v, want 90s", rt.RequestTimeout)
	}
	if rt.MaxRetries != 5 {
		t.Fatalf("MaxRetries = %d, want 5", rt.MaxRetries)
	}
	if rt.LogKeep != 1234 {
		t.Fatalf("LogKeep = %d, want 1234", rt.LogKeep)
	}
	if rt.CheckinBudget != 2500*time.Millisecond {
		t.Fatalf("CheckinBudget = %v, want 2.5s", rt.CheckinBudget)
	}

	// When unset, RuntimeView normalizes itself; callers need not call Normalize first.
	zero := Settings{}.RuntimeView()
	if zero.RequestTimeout != DefaultRequestTimeout*time.Second {
		t.Fatalf("zero-value RuntimeView.RequestTimeout = %v", zero.RequestTimeout)
	}
	if zero.MaxRetries != DefaultMaxRetries {
		t.Fatalf("zero-value RuntimeView.MaxRetries = %d", zero.MaxRetries)
	}
}

// TestStoreSettingsIsAlwaysNormalized verifies normalization happens at read time (old state files missing fields).
func TestStoreSettingsIsAlwaysNormalized(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("open state file: %v", err)
	}
	// Simulate a "hand-edited / left by an old version" state: zero out three fields.
	st.UpdateSettings(func(s *Settings) {
		s.RequestTimeout = 0
		s.MaxRetries = 0
		s.LogKeep = 0
		s.ModelAliases = nil
	})

	got := st.Settings()
	if got.RequestTimeout != DefaultRequestTimeout || got.MaxRetries != DefaultMaxRetries || got.LogKeep != DefaultLogKeep {
		t.Fatalf("Store.Settings() not normalized: %+v", got)
	}
	if got.ModelAliases == nil {
		t.Fatal("ModelAliases should not be nil")
	}
}
