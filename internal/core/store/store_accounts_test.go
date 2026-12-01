package store

import (
	"os"
	"testing"
	"time"

	"autodeepai/internal/core/model"
)

// PreferredAccount is the session-affinity account selector: it returns only an account that is still schedulable.
//
// Its checks must match the scheduler (enabled / not blocked / allowance not exhausted / group matches), otherwise a session can stick to an account the upstream has already blocked, turning affinity into persistent failures.
func TestPreferredAccountHonorsEligibility(t *testing.T) {
	st := newStore(t)
	st.UpsertAccount(&model.Account{ID: "a1", Name: "a1", APIKey: "k1", Enabled: true, Status: "ok"})
	st.UpsertAccount(&model.Account{ID: "a2", Name: "a2", APIKey: "k2", Enabled: true, Status: "ok", Group: "vip"})

	if got := st.PreferredAccount("a1", ""); got == nil || got.ID != "a1" {
		t.Fatalf("want a1, got %+v", got)
	}
	// Group mismatch: a1 belongs to default and must not be selected when the vip group is requested.
	if got := st.PreferredAccount("a1", "vip"); got != nil {
		t.Fatalf("group mismatch still returned %+v", got)
	}
	if got := st.PreferredAccount("a2", "vip"); got == nil || got.ID != "a2" {
		t.Fatalf("want a2 from the vip group, got %+v", got)
	}
	// A nonexistent ID and an empty ID both return nil.
	if got := st.PreferredAccount("missing", ""); got != nil {
		t.Fatalf("nonexistent ID returned %+v", got)
	}
	if got := st.PreferredAccount("", ""); got != nil {
		t.Fatalf("empty ID returned %+v", got)
	}
	// Blocked / disabled accounts must not serve as affinity targets.
	// State transitions moved to internal/poolsvc; this only stages preconditions for store query tests.
	st.UpdateAccount("a1", func(a *model.Account) { a.Status = model.StatusBlocked; a.LastErr = "social_login_required" })
	if got := st.PreferredAccount("a1", ""); got != nil {
		t.Fatalf("blocked account still returned: %+v", got)
	}
	st.UpdateAccount("a2", func(a *model.Account) { a.Enabled = false })
	if got := st.PreferredAccount("a2", ""); got != nil {
		t.Fatalf("disabled account still returned: %+v", got)
	}
}

// SaveSticky / LoadSticky are the persistence entry points of the session-affinity binding table: a separate sidecar file, sealed with the same master key as the main state file, not rewritten when unchanged.
func TestStickySidecarRoundTrip(t *testing.T) {
	st := newStore(t)
	want := map[string]StickyBinding{
		"aa1-deadbeef": {AccountID: "a1", At: time.Now().Unix()},
	}
	if err := st.SaveSticky(want); err != nil {
		t.Fatalf("SaveSticky: %v", err)
	}
	if _, err := os.Stat(st.StickyPath()); err != nil {
		t.Fatalf("binding table file missing: %v", err)
	}
	got, err := st.LoadSticky()
	if err != nil {
		t.Fatalf("LoadSticky: %v", err)
	}
	if len(got) != 1 || got["aa1-deadbeef"].AccountID != "a1" {
		t.Fatalf("binding table round-trip mismatch: %#v", got)
	}
	// Reopen the main state file: the binding table must survive (independent of the main file).
	reopened, err := Open(st.Path())
	if err != nil {
		t.Fatalf("reopen state file: %v", err)
	}
	got2, err := reopened.LoadSticky()
	if err != nil {
		t.Fatalf("LoadSticky after reopen: %v", err)
	}
	if got2["aa1-deadbeef"].AccountID != "a1" {
		t.Fatalf("binding lost after reopen: %#v", got2)
	}
}
