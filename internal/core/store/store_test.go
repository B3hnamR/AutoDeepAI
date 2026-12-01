package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"autodeepai/internal/core/model"
	"autodeepai/internal/core/pool"
)

// newStore opens an empty state file in a temp directory.
func newStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return st
}

func addAccount(t *testing.T, st *Store, key, group string) *model.Account {
	t.Helper()
	a := &model.Account{
		ID:      model.ShortHash(key)[:8],
		Name:    key,
		APIKey:  key,
		Group:   group,
		Enabled: true,
	}
	if !st.UpsertAccount(a) {
		t.Fatalf("account %s should be newly added", key)
	}
	return a
}

func TestOpenCreatesDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "state.json")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	s := st.Settings()
	if s.RequestTimeout <= 0 || s.MaxRetries <= 0 || s.LogKeep <= 0 {
		t.Fatalf("default settings not filled: %#v", s)
	}
	if st.Stats().StartedAt == 0 {
		t.Fatal("StartedAt should be initialized")
	}
	if st.HasKeys() {
		t.Fatal("new state should have no keys")
	}
	if got := st.Accounts(); len(got) != 0 {
		t.Fatalf("new state should have no accounts: %d", len(got))
	}
}

func TestOpenRejectsCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("a corrupt state file should error, not silently reset")
	}
}

func TestSaveAndReopenRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	addAccount(t, st, "sk-aaa", "g1")
	k := st.AddKey("console", "")
	st.SetMachineID("machine-1")
	st.SetModels([]model.Model{{ID: "m1", Name: "M1"}}, "m1")
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// The state file must be owner read/write only (Unix only: on Windows os.WriteFile mode
	// bits have no effect and ACLs cannot be narrowed via chmod; encryption is the fallback).
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(path); err == nil {
			if perm := fi.Mode().Perm(); perm&0o077 != 0 {
				t.Fatalf("state file permissions too broad: %o", perm)
			}
		}
	}

	back, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if len(back.Accounts()) != 1 || back.Accounts()[0].APIKey != "sk-aaa" {
		t.Fatalf("account not persisted: %#v", back.Accounts())
	}
	if !back.ValidKey(k.Key) {
		t.Fatal("key not persisted")
	}
	if back.MachineID() != "machine-1" {
		t.Fatalf("machine fingerprint not persisted: %q", back.MachineID())
	}
	if back.DefaultModel() != "m1" {
		t.Fatalf("model catalog not persisted: %q", back.DefaultModel())
	}
}

func TestSaveIsAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	addAccount(t, st, "sk-1", "")
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// The temp file must have been renamed away; no .tmp may remain.
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("leftover temp file: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(raw) {
		t.Fatalf("state file is not valid JSON:\n%s", raw)
	}
}

func TestUpsertDedupesByKeyAndEmail(t *testing.T) {
	st := newStore(t)
	a := addAccount(t, st, "sk-same", "")

	// Re-importing the same key updates instead of adding, and the ID stays the same.
	again := &model.Account{APIKey: "sk-same", Name: "renamed"}
	if st.UpsertAccount(again) {
		t.Fatal("same key should be an update")
	}
	if again.ID != a.ID {
		t.Fatalf("ID should stay %q after update, got %q", a.ID, again.ID)
	}
	if got := len(st.Accounts()); got != 1 {
		t.Fatalf("account count = %d, want 1", got)
	}

	// Same email with a rotated key is still treated as the same account.
	rotated := &model.Account{APIKey: "sk-new", Email: "x@y.com"}
	st.UpsertAccount(rotated)
	sameEmailAcct := &model.Account{APIKey: "sk-newer", Email: "X@Y.com"}
	if st.UpsertAccount(sameEmailAcct) {
		t.Fatal("same email (different case) should be an update")
	}
	if got := len(st.Accounts()); got != 2 {
		t.Fatalf("account count = %d, want 2", got)
	}

	// Same username (empty email) with a rotated key is also treated as the same account.
	byUser := &model.Account{APIKey: "sk-user-1", Username: "AliceUser"}
	st.UpsertAccount(byUser)
	byUserRotated := &model.Account{APIKey: "sk-user-2", Username: "aliceuser"}
	if st.UpsertAccount(byUserRotated) {
		t.Fatal("same username (different case) with rotated key should be an update")
	}
	if byUserRotated.ID != byUser.ID {
		t.Fatalf("ID should stay %q after username dedup update, got %q", byUser.ID, byUserRotated.ID)
	}
	if got := len(st.Accounts()); got != 3 {
		t.Fatalf("account count = %d, want 3", got)
	}
}

func TestUpsertPreservesRuntimeState(t *testing.T) {
	st := newStore(t)
	a := addAccount(t, st, "sk-1", "")
	markResult(st, a.ID, false, "boom")
	setAllowance(st, a.ID, &model.Allowance{Balance: "3"}, nil)

	// Re-importing (e.g. the desktop client rotated the key) must not clear failure counts or the quota cache.
	st.UpsertAccount(&model.Account{APIKey: "sk-1", Name: "n"})
	got := st.Account(a.ID)
	if got == nil {
		t.Fatal("account lost")
	}
	if got.LastErr != "" {
		t.Fatalf("a successful SetAccountAllowance should clear LastErr, got %q", got.LastErr)
	}
	if got.Theos == nil || got.Theos.Balance != "3" {
		t.Fatalf("quota cache lost: %#v", got.Theos)
	}
}

func TestNextAccountRotationIsFair(t *testing.T) {
	st := newStore(t)
	for _, k := range []string{"sk-a", "sk-b", "sk-c"} {
		addAccount(t, st, k, "")
	}

	seen := map[string]int{}
	for i := 0; i < 30; i++ {
		a := st.NextAccountGroup("")
		if a == nil {
			t.Fatal("should have an available account")
		}
		seen[a.APIKey]++
	}
	// Round-robin: 30 requests should be split evenly across 3 accounts.
	for _, k := range []string{"sk-a", "sk-b", "sk-c"} {
		if seen[k] != 10 {
			t.Errorf("account %s selected %d times, want 10; distribution=%v", k, seen[k], seen)
		}
	}
}

func TestNextAccountSkipsFailedAndDisabled(t *testing.T) {
	st := newStore(t)
	good := addAccount(t, st, "sk-good", "")
	bad := addAccount(t, st, "sk-bad", "")
	off := addAccount(t, st, "sk-off", "")

	markResult(st, bad.ID, false, "api down")
	// Consistent with /admin/api/accounts enable/disable: writes go through UpdateAccount.
	st.UpdateAccount(off.ID, func(x *model.Account) { x.Enabled = false })

	for i := 0; i < 10; i++ {
		if got := st.NextAccountGroup(""); got == nil || got.ID != good.ID {
			t.Fatalf("should only pick healthy accounts, got %#v", got)
		}
	}
}

func TestNextAccountFallsBackWhenAllFailed(t *testing.T) {
	// When the whole group failed, must not return nil: better to fire the request than hard-block.
	st := newStore(t)
	a := addAccount(t, st, "sk-1", "")
	addAccount(t, st, "sk-2", "")
	markResult(st, a.ID, false, "x")
	markResult(st, a.ID, false, "x")

	if got := st.NextAccountGroup(""); got == nil {
		t.Fatal("when all failed, fall back to the account with fewest failures instead of nil")
	}
}

func TestNextAccountGroupIsolation(t *testing.T) {
	st := newStore(t)
	addAccount(t, st, "sk-g1", "g1")
	addAccount(t, st, "sk-g2", "g2")

	for i := 0; i < 5; i++ {
		if got := st.NextAccountGroup("g1"); got == nil || got.GroupName() != "g1" {
			t.Fatalf("got %#v from the g1 group", got)
		}
	}
	if got := st.NextAccountGroup("missing"); got != nil {
		t.Fatalf("a missing group should return nil, got %#v", got)
	}
	// An empty group equals "all groups".
	if got := st.NextAccountGroup(""); got == nil {
		t.Fatal("an empty group should match all accounts")
	}
}

func TestNextAccountEmptyPool(t *testing.T) {
	st := newStore(t)
	if got := st.NextAccountGroup(""); got != nil {
		t.Fatalf("an empty pool should return nil, got %#v", got)
	}
}

func TestRemoveAccount(t *testing.T) {
	st := newStore(t)
	a := addAccount(t, st, "sk-1", "")
	if !st.RemoveAccount(a.ID) {
		t.Fatal("delete should succeed")
	}
	if st.RemoveAccount(a.ID) {
		t.Fatal("repeated delete should return false")
	}
	if st.Account(a.ID) != nil {
		t.Fatal("account still exists")
	}
}

func TestKeysLifecycle(t *testing.T) {
	st := newStore(t)
	if st.HasKeys() {
		t.Fatal("empty state should have no keys")
	}

	k := st.AddKey("cli", "grp")
	if k.Key == "" || k.Group != "grp" || !k.Enabled {
		t.Fatalf("key creation wrong: %#v", k)
	}
	if !st.HasKeys() {
		t.Fatal("HasKeys should be true")
	}
	if !st.ValidKey(k.Key) {
		t.Fatal("a valid key should pass validation")
	}
	if got := st.KeyGroup(k.Key); got != "grp" {
		t.Fatalf("KeyGroup = %q", got)
	}
	if st.KeyGroup("sk-unknown") != "" {
		t.Fatal("KeyGroup of an unknown key should be empty")
	}

	// Rebinding the group keeps the key value unchanged; an empty group maps to default.
	if !st.SetKeyGroup(k.Key, "default") {
		t.Fatal("SetKeyGroup should find the existing key")
	}
	if got := st.KeyGroup(k.Key); got != "default" {
		t.Fatalf("KeyGroup after rebind = %q", got)
	}
	if !st.SetKeyGroup(k.Key, "  ") || st.KeyGroup(k.Key) != "default" {
		t.Fatalf("an empty group should normalize to default, got %q", st.KeyGroup(k.Key))
	}
	if st.SetKeyGroup("sk-unknown", "x") {
		t.Fatal("rebinding an unknown key must not succeed")
	}
	if k.Key == "" || len(st.Keys()) != 1 {
		t.Fatal("rebinding must not affect key count or value")
	}

	// Counting: ValidKey increments the usage counter.
	k2 := st.Keys()[0]
	if k2.Requests != 1 || k2.LastUsed == 0 {
		t.Fatalf("usage not accumulated: %#v", k2)
	}

	st.ToggleKey(k.Key)
	if st.ValidKey(k.Key) {
		t.Fatal("a disabled key must not pass validation")
	}
	if st.ToggleKey("sk-unknown") {
		t.Fatal("Toggle of an unknown key should return false")
	}

	if !st.DeleteKey(k.Key) {
		t.Fatal("key delete should succeed")
	}
	if st.DeleteKey(k.Key) {
		t.Fatal("repeated delete should return false")
	}
	if st.HasKeys() {
		t.Fatal("no keys should remain after deletion")
	}
}

func TestAddKeyDefaultsToDefaultGroup(t *testing.T) {
	st := newStore(t)
	k := st.AddKey("x", "   ")
	if k.Group != "default" {
		t.Fatalf("an empty group should normalize to default, got %q", k.Group)
	}
}

func TestRecordTrimsLogs(t *testing.T) {
	st := newStore(t)
	st.UpdateSettings(func(s *Settings) { s.LogKeep = 3 })

	for i := 0; i < 10; i++ {
		st.Record(LogEntry{Model: "m", Endpoint: "chat", Status: 200}, 10)
	}
	logs := st.Logs(0)
	if len(logs) != 3 {
		t.Fatalf("logs should be trimmed to 3 entries, got %d", len(logs))
	}
	// The retained entries should be the newest.
	if st.Stats().TotalRequests != 10 {
		t.Fatalf("stats should not be trimmed, got %d", st.Stats().TotalRequests)
	}
}

func TestRecordCountsFailures(t *testing.T) {
	st := newStore(t)
	st.Record(LogEntry{Status: 200}, 5)
	st.Record(LogEntry{Status: 502}, 0)
	s := st.Stats()
	if s.TotalRequests != 2 || s.FailedRequests != 1 {
		t.Fatalf("stats wrong: %#v", s)
	}
}

func TestModelCatalog(t *testing.T) {
	st := newStore(t)
	// DefaultModel is empty until the catalog is fetched; the fallback lives in server.resolveModel
	// (empty catalog -> model.DefaultModelEntry).
	if got := st.DefaultModel(); got != "" {
		t.Fatalf("DefaultModel should be empty when the catalog is unset, got %q", got)
	}
	st.SetModels([]model.Model{{ID: "a"}, {ID: "b"}}, "b")
	if st.DefaultModel() != "b" {
		t.Fatalf("DefaultModel = %q", st.DefaultModel())
	}
	if st.ModelsUpdated() == 0 {
		t.Fatal("ModelsUpdated should be filled")
	}
	if len(st.Models()) != 2 {
		t.Fatalf("model count = %d", len(st.Models()))
	}

	// With an empty def, fall back to the first catalog entry; an existing default is not overwritten by empty.
	st2 := newStore(t)
	st2.SetModels([]model.Model{{ID: "first"}}, "")
	if st2.DefaultModel() != "first" {
		t.Fatalf("an empty def should fall back to the first model, got %q", st2.DefaultModel())
	}
	st2.SetModels([]model.Model{{ID: "second"}}, "")
	if st2.DefaultModel() != "first" {
		t.Fatalf("an existing default must not be overwritten by empty, got %q", st2.DefaultModel())
	}
}

func TestSettingsSnapshotIsCopy(t *testing.T) {
	st := newStore(t)
	st.UpdateSettings(func(s *Settings) {
		s.ModelAliases = map[string]string{"a": "b"}
		s.AdminPassword = "pw"
	})

	snap := st.Settings()
	snap.ModelAliases["a"] = "mutated"

	// Maps are reference types and must be copied; scalar fields are safe via Go value semantics.
	if fresh := st.Settings(); fresh.ModelAliases["a"] != "b" {
		t.Fatal("the alias table returned by Settings should be isolated from internal state")
	}
	if fresh := st.Settings(); fresh.AdminPassword != "pw" {
		t.Fatal("the Settings snapshot must not affect internal state")
	}
}

func TestConcurrentAccessIsRaceFree(t *testing.T) {
	// Run with -race: pool scheduling, key validation, log writes, and concurrent saves.
	st := newStore(t)
	for _, k := range []string{"sk-a", "sk-b"} {
		addAccount(t, st, k, "")
	}
	key := st.AddKey("k", "")

	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 50; j++ {
				if a := st.NextAccountGroup(""); a != nil {
					markResult(st, a.ID, j%2 == 0, "")
				}
				_ = st.ValidKey(key.Key)
				st.Record(LogEntry{Status: 200}, 1)
				_ = st.Accounts()
				_ = st.Settings()
			}
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	if err := st.Save(); err != nil {
		t.Fatalf("Save after concurrency: %v", err)
	}
}

func TestNextAccountPrefersAccountsWithQuota(t *testing.T) {
	// The upstream grants daily quota per machine, so the pool often holds balance=0 accounts;
	// accounts with quota should be picked first to avoid an upstream rejection every time.
	st := newStore(t)
	empty := addAccount(t, st, "sk-empty", "")
	full := addAccount(t, st, "sk-full", "")
	now := time.Now().Unix()
	setAllowance(st, empty.ID, &model.Allowance{Enabled: true, Balance: "0.00000", CheckedAt: now}, nil)
	setAllowance(st, full.ID, &model.Allowance{Enabled: true, Balance: "2.50000", CheckedAt: now}, nil)

	for i := 0; i < 10; i++ {
		got := st.NextAccountGroup("")
		if got == nil || got.ID != full.ID {
			t.Fatalf("accounts with quota should be preferred, got %#v", got)
		}
	}
}

func TestNextAccountFallsBackToZeroQuota(t *testing.T) {
	// When the whole group has zero quota, must not return nil or requests fail outright.
	st := newStore(t)
	a := addAccount(t, st, "sk-a", "")
	b := addAccount(t, st, "sk-b", "")
	now := time.Now().Unix()
	setAllowance(st, a.ID, &model.Allowance{Enabled: true, Balance: "0", CheckedAt: now}, nil)
	setAllowance(st, b.ID, &model.Allowance{Enabled: true, Balance: "0.0", CheckedAt: now}, nil)

	if got := st.NextAccountGroup(""); got == nil {
		t.Fatal("with an all-zero-quota group, fall back instead of returning nil")
	}
}

func TestNextAccountUnknownQuotaIsUsable(t *testing.T) {
	// Unprobed / unparseable / free-quota disabled must not count as "no quota".
	cases := []*model.Allowance{
		nil,
		{Enabled: true, Balance: "abc"},
		{Enabled: true, Balance: ""},
		{Enabled: false, Balance: "0"},
	}
	for _, al := range cases {
		st := newStore(t)
		a := addAccount(t, st, "sk-1", "")
		setAllowance(st, a.ID, al, nil)
		if got := st.NextAccountGroup(""); got == nil || got.ID != a.ID {
			t.Fatalf("quota state %#v must not cause the account to be skipped", al)
		}
	}
}

func TestUpsertPreservesMachineID(t *testing.T) {
	st := newStore(t)
	a := addAccount(t, st, "sk-1", "")
	// The pool no longer hands out live pointers; field changes must go through UpdateAccount.
	st.UpdateAccount(a.ID, func(x *model.Account) { x.MachineID = "machine-keep" })

	// Re-importing (e.g. the desktop client refreshed the key) must not clear the machine fingerprint,
	// otherwise the account's upstream quota attribution breaks.
	st.UpsertAccount(&model.Account{APIKey: "sk-1", Name: "n"})
	if got := st.Account(a.ID); got.MachineID != "machine-keep" {
		t.Fatalf("machine fingerprint was cleared: %q", got.MachineID)
	}

	// Overwriting should be allowed when the new value is non-empty.
	st.UpsertAccount(&model.Account{APIKey: "sk-1", MachineID: "machine-new"})
	if got := st.Account(a.ID); got.MachineID != "machine-new" {
		t.Fatalf("new fingerprint not applied: %q", got.MachineID)
	}
}

func TestSaveSkipsUnchangedWrites(t *testing.T) {
	// Save runs every 30s in the background; unchanged content must not rewrite the whole state file repeatedly.
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	addAccount(t, st, "sk-1", "")
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	first, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// Content unchanged -> skip (mtime unchanged).
	time.Sleep(10 * time.Millisecond)
	if err := st.Save(); err != nil {
		t.Fatalf("second Save: %v", err)
	}
	second, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !first.ModTime().Equal(second.ModTime()) {
		t.Fatal("the file must not be rewritten when content is unchanged")
	}

	// Content changed -> must be written.
	st.AddKey("new", "")
	if err := st.Save(); err != nil {
		t.Fatalf("Save after change: %v", err)
	}
	third, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if third.ModTime().Equal(second.ModTime()) {
		t.Fatal("the file must be rewritten after content changes")
	}
	back, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if !back.HasKeys() {
		t.Fatal("change not persisted")
	}
}

func TestZeroQuotaGoesStale(t *testing.T) {
	// A zero quota captured at registration must not permanently disqualify an account; a stale zero is treated as "unknown" again.
	now := time.Now().Unix()

	fresh := &model.Account{ID: "a", Enabled: true,
		Theos: &model.Allowance{Enabled: true, Balance: "0.00000", CheckedAt: now}}
	if pool.HasQuota(fresh) {
		t.Fatal("a freshly probed zero quota must not count as usable")
	}

	stale := &model.Account{ID: "b", Enabled: true,
		Theos: &model.Allowance{Enabled: true, Balance: "0.00000",
			CheckedAt: now - int64(pool.QuotaStaleAfter/time.Second) - 60}}
	if !pool.HasQuota(stale) {
		t.Fatal("a zero quota past the deadline should be treated as unknown (allowing re-probing)")
	}

	// A zero without a probe timestamp: treat as unknown.
	noStamp := &model.Account{ID: "c", Enabled: true,
		Theos: &model.Allowance{Enabled: true, Balance: "0"}}
	if !pool.HasQuota(noStamp) {
		t.Fatal("a zero quota without CheckedAt should be treated as unknown")
	}
}

func TestStaleZeroQuotaIsSchedulable(t *testing.T) {
	// End-to-end: an account with a stale zero quota must still be schedulable.
	st := newStore(t)
	a := addAccount(t, st, "sk-stale", "")
	setAllowance(st, a.ID, &model.Allowance{
		Enabled: true, Balance: "0.00000",
		CheckedAt: time.Now().Add(-time.Hour).Unix(),
	}, nil)
	if got := st.NextAccountGroup(""); got == nil || got.ID != a.ID {
		t.Fatalf("an account with a stale zero quota should be schedulable, got %#v", got)
	}
}

// TestRecordClientGoneIsNotFailure guards the counting semantics of 499.
//
// Client disconnects (closed tab / SDK cancel) used to be recorded as 502 and counted in failed_requests:
// in production, 3 of 4 measured 502s were of this kind, inflating the failure rate while hiding real upstream stability.
// Now 499 only goes to the log, not the failure count (nor the success count — it is neither).
func TestRecordClientGoneIsNotFailure(t *testing.T) {
	st := newStore(t)
	st.Record(LogEntry{Status: 200}, 1)
	st.Record(LogEntry{Status: StatusClientGone, Err: "context canceled"}, 0)
	s := st.Stats()
	if s.TotalRequests != 2 {
		t.Fatalf("TotalRequests = %d, want 2", s.TotalRequests)
	}
	if s.FailedRequests != 0 {
		t.Fatalf("FailedRequests = %d, want 0 (499 does not count as failure)", s.FailedRequests)
	}
	// The entry must still be visible in the log, otherwise "client went away" becomes a silent black hole.
	if logs := st.QueryLogs(QueryFilter{Limit: 10}); len(logs) != 2 {
		t.Fatalf("log entry count = %d, want 2", len(logs))
	}
}

// TestStatsDayCachedTokens guards the numerator of the "daily cache hit rate".
//
// The console hit rate originally used total_cached_tokens / total_tokens_in (cumulative / cumulative),
// which looked like a daily metric next to "today's tokens in" but always lagged. A daily figure requires
// accumulating cached tokens per day and resetting on day rollover.
func TestStatsDayCachedTokens(t *testing.T) {
	st := newStore(t)
	st.Record(LogEntry{Status: 200, TokensIn: 100, CachedTokens: 80}, 0)
	st.Record(LogEntry{Status: 200, TokensIn: 100, CachedTokens: 0}, 0)
	s := st.Stats()
	if s.DayTokensIn != 200 || s.DayCachedTokens != 80 {
		t.Fatalf("daily token stats wrong: in=%d cached=%d", s.DayTokensIn, s.DayCachedTokens)
	}
	if s.TotalCachedTokens != 80 || s.TotalTokensIn != 200 {
		t.Fatalf("total token stats wrong: in=%d cached=%d", s.TotalTokensIn, s.TotalCachedTokens)
	}

	// Simulate day rollover: set the date key to yesterday; the next Record should reset daily counters (including cached) to zero.
	st.mu.Lock()
	st.st.Stats.Day = "2000-01-01"
	st.st.Stats.DayTokensIn = 999
	st.st.Stats.DayCachedTokens = 999
	st.mu.Unlock()
	st.Record(LogEntry{Status: 200, TokensIn: 10, CachedTokens: 7}, 0)
	s = st.Stats()
	if s.DayTokensIn != 10 || s.DayCachedTokens != 7 {
		t.Fatalf("day rollover did not reset: in=%d cached=%d", s.DayTokensIn, s.DayCachedTokens)
	}
	if s.TotalCachedTokens != 87 {
		t.Fatalf("total cached must not be reset on day rollover: %d", s.TotalCachedTokens)
	}
}
