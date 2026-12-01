package poolsvc

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"autodeepai/internal/core/model"
)

// --- Account state transitions ---
//
// Moved from internal/store: these lock the "how a call/probe result is
// recorded on an account" judgments (transient not error, blocks blocked,
// probe failures back off); code moved to internal/poolsvc/accountstate.go.

func transientErr() error {
	return &model.HTTPError{Op: "upstream", Status: http.StatusTooManyRequests, Body: []byte(`{}`)}
}

func hardErr() error {
	return &model.HTTPError{Op: "upstream", Status: http.StatusUnauthorized,
		Body: []byte(`{"error":{"code":"invalid_api_key"}}`)}
}

func TestMarkAccountFailureTransientKeepsStatus(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	st.UpsertAccount(&model.Account{ID: "a1", APIKey: "k1", Enabled: true, Status: "ok"})

	p.MarkFailure("a1", transientErr())

	a := st.Accounts()[0]
	if a.Status != "ok" {
		t.Fatalf("a transient failure should not change status, got %q", a.Status)
	}
	if a.Failures != 1 || a.LastErr == "" || a.LastErrAt == 0 {
		t.Fatalf("failure history should be recorded: failures=%d lastErr=%q lastErrAt=%d", a.Failures, a.LastErr, a.LastErrAt)
	}
}

func TestMarkAccountFailureHardMarksError(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	st.UpsertAccount(&model.Account{ID: "a1", APIKey: "k1", Enabled: true, Status: "ok"})

	p.MarkFailure("a1", hardErr())

	a := st.Accounts()[0]
	if a.Status != model.StatusError {
		t.Fatalf("an account-level failure should set error, got %q", a.Status)
	}
	if a.LastErrAt == 0 {
		t.Fatal("setting error must write last_err_at, or it cannot decay")
	}
}

func TestMarkAccountSuccessClearsError(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	st.UpsertAccount(&model.Account{ID: "a1", APIKey: "k1", Enabled: true,
		Status: model.StatusError, LastErr: "old error", LastErrAt: time.Now().Unix()})

	p.MarkResult("a1", true, "")

	a := st.Accounts()[0]
	if a.Status != "ok" || a.LastErr != "" || a.LastErrAt != 0 || a.Failures != 0 {
		t.Fatalf("success should clear all error traces: status=%q lastErr=%q lastErrAt=%d failures=%d",
			a.Status, a.LastErr, a.LastErrAt, a.Failures)
	}
}

func TestRecoverStaleErrors(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	stale := time.Now().Add(-model.ErrorStaleAfter - time.Minute).Unix()
	fresh := time.Now().Unix()
	st.UpsertAccount(&model.Account{ID: "stale", APIKey: "k-stale", Enabled: true, Status: model.StatusError, LastErrAt: stale})
	st.UpsertAccount(&model.Account{ID: "fresh", APIKey: "k-fresh", Enabled: true, Status: model.StatusError, LastErrAt: fresh})
	st.UpsertAccount(&model.Account{ID: "blocked", APIKey: "k-blocked", Enabled: true, Status: model.StatusBlocked, LastErrAt: stale})
	// Old state files lack last_err_at: must still self-heal.
	st.UpsertAccount(&model.Account{ID: "legacy", APIKey: "k-legacy", Enabled: true, Status: model.StatusError})

	if n := p.RecoverStaleErrors(time.Now()); n != 2 {
		t.Fatalf("should heal 2 (stale + legacy), got %d", n)
	}
	byID := map[string]*model.Account{}
	for _, a := range st.Accounts() {
		byID[a.ID] = a
	}
	if byID["stale"].Status != "ok" || byID["legacy"].Status != "ok" {
		t.Fatalf("stale errors should revert to ok: stale=%q legacy=%q", byID["stale"].Status, byID["legacy"].Status)
	}
	if byID["fresh"].Status != model.StatusError {
		t.Fatalf("a fresh error should be untouched: %q", byID["fresh"].Status)
	}
	if byID["blocked"].Status != model.StatusBlocked {
		t.Fatalf("blocked does not self-heal and should stay: %q", byID["blocked"].Status)
	}
	// Idempotent: a second run changes nothing.
	if n := p.RecoverStaleErrors(time.Now()); n != 0 {
		t.Fatalf("second run should be 0, got %d", n)
	}
}

func TestSetAccountAllowanceTransientKeepsStatus(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	st.UpsertAccount(&model.Account{ID: "a1", APIKey: "k1", Enabled: true, Status: "ok"})

	// Probe failure (EOF): should not flag a good account error, but must back off.
	p.SetAllowance("a1", nil, errors.New("Get \"https://api.deepai.org\": unexpected EOF"))

	a := st.Accounts()[0]
	if a.Status != "ok" {
		t.Fatalf("a transient probe failure should not change status, got %q", a.Status)
	}
	if a.ProbeFailures != 1 || a.ProbeAfter == 0 {
		t.Fatalf("should still bump probe backoff: probeFailures=%d probeAfter=%d", a.ProbeFailures, a.ProbeAfter)
	}

	// Account-level failures must set error.
	p.SetAllowance("a1", nil, hardErr())
	if got := st.Accounts()[0].Status; got != model.StatusError {
		t.Fatalf("an account-level probe failure should set error, got %q", got)
	}
}

// LockAccountProbe only adds cooldown and note: no status change, no failure bump.
//
// Under check_in_refused the account can still infer (on the stand-in branch),
// and error would pollute health display though not scheduling (only blocked is skipped);
// what to prevent is the guard hitting a 403 every 5 minutes — a re-probe storm
// (docs/performance.md §14).
func TestLockAccountProbeKeepsStatus(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	st.UpsertAccount(&model.Account{ID: "a1", APIKey: "k1", Enabled: true, Status: "ok"})
	p.SetAllowance("a1", &model.Allowance{Enabled: true}, nil)
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	until := time.Now().Add(6 * time.Hour).Truncate(time.Second)
	p.LockProbe("a1", until, "check_in_refused: too many restarts today")

	a := st.Accounts()[0]
	if a.Status != "ok" {
		t.Fatalf("status should not change, got %q", a.Status)
	}
	if a.Failures != 0 {
		t.Fatalf("failure count should not increase, got %d", a.Failures)
	}
	if a.ProbeAfter != until.Unix() {
		t.Fatalf("probe cooldown = %d, want %d", a.ProbeAfter, until.Unix())
	}
	if !strings.Contains(a.LastErr, "check_in_refused") {
		t.Fatalf("note not written: %q", a.LastErr)
	}
	if a.Theos == nil {
		t.Fatal("allowance snapshot should not be cleared")
	}
}

// A shorter lock must not shorten an existing longer cooldown.
func TestLockAccountProbeKeepsLongerCooldown(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	st.UpsertAccount(&model.Account{ID: "a1", APIKey: "k1", Enabled: true})
	far := time.Now().Add(12 * time.Hour).Truncate(time.Second)
	p.LockProbe("a1", far, "")
	p.LockProbe("a1", time.Now().Add(time.Minute), "")
	if got := st.Accounts()[0].ProbeAfter; got != far.Unix() {
		t.Fatalf("cooldown shortened: %d, want %d", got, far.Unix())
	}
}

// Unknown account: no panic, no side effects.
func TestLockAccountProbeUnknown(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	p.LockProbe("nope", time.Now().Add(time.Hour), "x")
	if got := st.Accounts(); len(got) != 0 {
		t.Fatalf("should not create an account: %+v", got)
	}
}

// Probe failures back off 2m -> 10m -> 1h, reset on success.
func TestProbeCooldownBackoff(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	st.UpsertAccount(&model.Account{ID: "a1", APIKey: "k1", Enabled: true})

	steps := []time.Duration{2 * time.Minute, 10 * time.Minute, time.Hour, time.Hour}
	for i, want := range steps {
		p.SetAllowance("a1", nil, errors.New("Theos query: HTTP 502"))
		a := st.Accounts()[0]
		if a.ProbeFailures != i+1 {
			t.Fatalf("ProbeFailures after failure %d = %d", i+1, a.ProbeFailures)
		}
		got := time.Until(time.Unix(a.ProbeAfter, 0))
		if got < want-time.Minute || got > want+time.Minute {
			t.Fatalf("cooldown after failure %d = %v, want about %v", i+1, got, want)
		}
	}

	p.SetAllowance("a1", &model.Allowance{Enabled: true}, nil)
	a := st.Accounts()[0]
	if a.ProbeAfter != 0 || a.ProbeFailures != 0 {
		t.Fatalf("success should clear cooldown, got after=%d failures=%d", a.ProbeAfter, a.ProbeFailures)
	}
}

// RecordProbeFailure only advances backoff: on a hot-path on-demand failure,
// the account must not be marked bad (Status/Failures unchanged) but ProbeAfter must advance,
// or quotaNeedsRefresh stays true and every selecting request re-probes
// (docs/changes.md §61: 323 times/hour for one account).
func TestRecordProbeFailureBacksOffOnlyProbe(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	st.UpsertAccount(&model.Account{
		ID: "a1", APIKey: "k1", Enabled: true, Status: "ok",
		Theos: &model.Allowance{Enabled: true, CheckedAt: time.Now().Add(-time.Hour).Unix()},
	})

	p.RecordProbeFailure("a1")

	a := st.Accounts()[0]
	if a.ProbeFailures != 1 {
		t.Fatalf("ProbeFailures = %d, want 1", a.ProbeFailures)
	}
	left := time.Until(time.Unix(a.ProbeAfter, 0))
	if left < 90*time.Second || left > 3*time.Minute {
		t.Fatalf("first failure cooldown = %v, want about 2 minutes", left)
	}
	if a.Status != "ok" || a.Failures != 0 {
		t.Fatalf("should not change scheduling state: status=%q failures=%d", a.Status, a.Failures)
	}
	if a.Theos == nil {
		t.Fatal("allowance snapshot should not be cleared")
	}

	// Second failure extends to 10 minutes, third caps at 1 hour.
	for i, want := range []time.Duration{10 * time.Minute, time.Hour} {
		p.RecordProbeFailure("a1")
		a = st.Accounts()[0]
		left = time.Until(time.Unix(a.ProbeAfter, 0))
		if left < want-time.Minute || left > want+time.Minute {
			t.Fatalf("cooldown after failure %d = %v, want about %v", i+2, left, want)
		}
	}

	// Probe success (any allowance write) must reset backoff.
	p.SetAllowance("a1", &model.Allowance{Enabled: true}, nil)
	a = st.Accounts()[0]
	if a.ProbeAfter != 0 || a.ProbeFailures != 0 {
		t.Fatalf("success should reset backoff, got after=%d failures=%d", a.ProbeAfter, a.ProbeFailures)
	}
}

// Unknown account: no panic, no effect on others.
func TestRecordProbeFailureUnknownAccount(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	st.UpsertAccount(&model.Account{ID: "a1", APIKey: "k1", Enabled: true})
	p.RecordProbeFailure("nope")
	if a := st.Accounts()[0]; a.ProbeFailures != 0 || a.ProbeAfter != 0 {
		t.Fatalf("should not affect other accounts: %+v", a)
	}
}

func TestMarkAccountResultResetsFailures(t *testing.T) {
	st := newTestStore(t)
	p := newService(t, st, nil)
	seedAccounts(t, st, 1)
	a := st.Account("acc-0")
	p.MarkResult(a.ID, false, "boom")
	p.MarkResult(a.ID, false, "boom2")
	if got := st.Account(a.ID); got.Failures != 2 || got.Status != "error" || got.LastErr != "boom2" {
		t.Fatalf("bad failure count: %#v", got)
	}

	p.MarkResult(a.ID, true, "")
	if got := st.Account(a.ID); got.Failures != 0 || got.Status != "ok" || got.LastErr != "" {
		t.Fatalf("should reset after success: %#v", got)
	}
}
