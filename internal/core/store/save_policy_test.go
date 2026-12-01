package store

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"autodeepai/internal/core/model"
)

// On Save, LastUsed should be quantized to 5 minutes: it changes every request, and second-level precision would
// defeat "skip if unchanged" under sustained traffic (pool 653 rewrote ~950KB each time).
func TestSaveQuantizesLastUsed(t *testing.T) {
	st := newStore(t)
	acct := addAccount(t, st, "sk-quant", "default")
	now := time.Now().Unix()
	st.UpdateAccount(acct.ID, func(a *model.Account) {
		a.LastUsed = now
		a.Theos = &model.Allowance{Enabled: true, Balance: "0.00000", CheckedAt: now}
	})

	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	raw, err := os.ReadFile(st.Path())
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	var disk struct {
		Accounts []struct {
			LastUsed int64 `json:"last_used"`
			Theos    struct {
				CheckedAt int64 `json:"checked_at"`
			} `json:"theos"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatalf("parse state file: %v", err)
	}
	if len(disk.Accounts) != 1 {
		t.Fatalf("account count = %d", len(disk.Accounts))
	}
	got := disk.Accounts[0].LastUsed
	if got%saveTimestampGranularity != 0 {
		t.Fatalf("on-disk LastUsed = %d, not quantized to %ds", got, saveTimestampGranularity)
	}
	if got > now {
		t.Fatalf("on-disk LastUsed = %d is later than current time %d", got, now)
	}
	// The allowance probe timestamp is quantized too: it changes on every probe, otherwise write amplification returns.
	if ca := disk.Accounts[0].Theos.CheckedAt; ca%saveTimestampGranularity != 0 {
		t.Fatalf("on-disk checked_at = %d, not quantized to %ds", ca, saveTimestampGranularity)
	}
	// In-memory precision stays at seconds.
	if mem := st.Account(acct.ID).LastUsed; mem != now {
		t.Fatalf("in-memory LastUsed = %d, want %d", mem, now)
	}
}

// New requests within the same 5-minute window must not trigger a second main-file rewrite.
func TestSaveSkipsRewriteWithinGranularityWindow(t *testing.T) {
	st := newStore(t)
	acct := addAccount(t, st, "sk-window", "default")
	base := time.Now().Unix() - time.Now().Unix()%saveTimestampGranularity
	st.UpdateAccount(acct.ID, func(a *model.Account) { a.LastUsed = base + 1 })
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	saves, _ := st.SaveCounters()

	st.UpdateAccount(acct.ID, func(a *model.Account) { a.LastUsed = base + 120 })
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got, _ := st.SaveCounters(); got != saves {
		t.Fatalf("main file written again within the same window: %d -> %d", saves, got)
	}
}

// If a request advances stats after the write, the dirty flag must not be cleared, otherwise the last stat lives only in memory.
func TestStatsDirtyKeptWhenRecordArrivesAfterSnapshot(t *testing.T) {
	st := newStore(t)

	written := st.Stats() // simulate the snapshot Save takes
	st.Record(LogEntry{Status: 200}, 0)
	st.clearStatsDirtyIfUnchanged(written)

	st.mu.RLock()
	dirty := st.statsDirty
	st.mu.RUnlock()
	if !dirty {
		t.Fatal("stats arriving after the snapshot cleared the dirty flag; the last increment will not hit disk")
	}

	// Clearing the dirty flag is allowed only when the snapshot matches current values.
	st.clearStatsDirtyIfUnchanged(st.Stats())
	st.mu.RLock()
	dirty = st.statsDirty
	st.mu.RUnlock()
	if dirty {
		t.Fatal("the dirty flag should be cleared when stats are unchanged")
	}
}

func TestClearStatsKeepsStartedAtAndRecordsReset(t *testing.T) {
	st := newStore(t)
	st.Record(LogEntry{Status: 200}, 0)
	started := st.Stats().StartedAt
	time.Sleep(1100 * time.Millisecond) // both StartedAt / ResetAt are second-granular

	st.ClearStats()
	got := st.Stats()
	if got.StartedAt != started {
		t.Fatalf("StartedAt was reset: %d -> %d", started, got.StartedAt)
	}
	if got.ResetAt <= started {
		t.Fatalf("ResetAt = %d, should be later than StartedAt = %d", got.ResetAt, started)
	}
	if got.TotalRequests != 0 {
		t.Fatalf("TotalRequests after reset = %d", got.TotalRequests)
	}
}

// Snapshots must be isolated from live data: Save serializes outside the lock, and shared pointers would race with in-place mutation.
func TestSnapshotIsolatesKeysAndModels(t *testing.T) {
	st := newStore(t)
	k1 := st.AddKey("a", "")
	k2 := st.AddKey("b", "")
	st.SetModels([]model.Model{{
		ID:             "m1",
		Input:          []string{"text"},
		TheosPerSecond: map[string]string{"out": "1"},
	}}, "m1")

	st.mu.RLock()
	snap := st.snapshotLocked()
	st.mu.RUnlock()

	// Changes made after the snapshot must not pollute it in reverse.
	st.ToggleKey(k1.Key)
	st.DeleteKey(k2.Key)
	st.SetModels([]model.Model{{ID: "m2"}}, "m2")

	if len(snap.Keys) != 2 {
		t.Fatalf("snapshot key count = %d, want 2", len(snap.Keys))
	}
	if !snap.Keys[0].Enabled {
		t.Fatal("snapshot key was mutated by a later ToggleKey")
	}
	if len(snap.Models) != 1 || snap.Models[0].ID != "m1" {
		t.Fatalf("snapshot model was mutated by a later SetModels: %#v", snap.Models)
	}
	if len(snap.Models[0].Input) != 1 || snap.Models[0].Input[0] != "text" {
		t.Fatalf("model Input not deep-copied: %#v", snap.Models[0].Input)
	}
	if snap.Models[0].TheosPerSecond["out"] != "1" {
		t.Fatalf("model map not deep-copied: %#v", snap.Models[0].TheosPerSecond)
	}
}

// Concurrency: key add/delete/toggle runs alongside Save (verified with -race for no shared writes).
func TestSaveWithConcurrentKeyMutations(t *testing.T) {
	st := newStore(t)
	st.AddKey("base", "")

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 40; i++ {
			k := st.AddKey("tmp", "")
			st.ToggleKey(k.Key)
			st.DeleteKey(k.Key)
		}
	}()
	for i := 0; i < 20; i++ {
		if err := st.Save(); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}
	<-done
}

func TestSaveCountersTrackMainFileWrites(t *testing.T) {
	st := newStore(t)
	addAccount(t, st, "sk-counter", "default")
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	saves, written := st.SaveCounters()
	if saves != 1 || written <= 0 {
		t.Fatalf("first save counters = (%d, %d)", saves, written)
	}
	// Content unchanged: must not write again.
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if again, _ := st.SaveCounters(); again != saves {
		t.Fatalf("disk written despite no changes: %d -> %d", saves, again)
	}
}

// The core -seal promise: historical plaintext log lines must also be sealed and stay readable after reopen.
func TestResealSealsLegacyPlaintextLogs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	key := bytes.Repeat([]byte{0x2a}, 32)

	// 1) First write plaintext state and plaintext logs in no-key mode (simulating legacy data).
	plain, err := OpenWithKey(path, nil)
	if err != nil {
		t.Fatalf("OpenWithKey(nil): %v", err)
	}
	if plain.MasterKeySet() {
		t.Fatal("precondition failed: no-key mode must not report a master key configured")
	}
	addAccount(t, plain, "sk-legacy", "default")
	plain.Record(LogEntry{Time: 1, Status: 200}, 0)
	if err := plain.Save(); err != nil {
		t.Fatalf("plaintext Save: %v", err)
	}

	statsPath, logsPath := deriveSidePaths(path)
	extras := []string{
		logsPath,
		logsPath + ".1",
	}
	for _, p := range extras {
		if err := os.WriteFile(p, []byte(`{"time":2,"status":200}`+"\n"), 0o600); err != nil {
			t.Fatalf("write plaintext log %s: %v", p, err)
		}
	}

	// 2) Reopen with the master key and seal.
	st, err := OpenWithKey(path, key)
	if err != nil {
		t.Fatalf("OpenWithKey(key): %v", err)
	}
	rep, err := st.Reseal()
	if err != nil {
		t.Fatalf("Reseal: %v", err)
	}
	if rep.Accounts != 1 {
		t.Fatalf("Reseal account count = %d", rep.Accounts)
	}
	if rep.SealedLines < 2 {
		t.Fatalf("sealed plaintext log lines = %d, want >=2", rep.SealedLines)
	}

	// 3) No file remains plaintext.
	assertSealedFile(t, path)
	assertSealedFile(t, statsPath)
	for _, p := range extras {
		assertSealedLines(t, p)
	}

	// 4) Historical logs remain readable after reopen (sealing did not corrupt content).
	reopened, err := OpenWithKey(path, key)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if logs := reopened.Logs(10); len(logs) < 1 {
		t.Fatalf("logs lost after sealing: %d", len(logs))
	}

	// 5) Idempotent: rerunning must not "convert" any more lines.
	again, err := st.Reseal()
	if err != nil {
		t.Fatalf("second Reseal: %v", err)
	}
	if again.SealedLines != 0 {
		t.Fatalf("second Reseal converted %d lines; must be idempotent", again.SealedLines)
	}
}

// With encryption on, logs must still be readable after restart: this is the regression test for sealLine (single-line envelope).
//
// When logs switched to an indented envelope, one record was split across multiple lines and the line-splitting
// decodeLine could not parse it, showing up as "logs vanish on restart once encryption is enabled".
func TestEncryptedLogsSurviveReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	key := bytes.Repeat([]byte{0x11}, 32)

	st, err := OpenWithKey(path, key)
	if err != nil {
		t.Fatalf("OpenWithKey: %v", err)
	}
	st.Record(LogEntry{Time: 100, Status: 200, Model: "glm-5.3-flash"}, 0)
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	_, logsPath := deriveSidePaths(path)
	assertSealedLines(t, logsPath)

	reopened, err := OpenWithKey(path, key)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	logs := reopened.Logs(10)
	if len(logs) != 1 {
		t.Fatalf("log lines after restart = %d, want 1", len(logs))
	}
	if logs[0].Status != 200 || logs[0].Model != "glm-5.3-flash" {
		t.Fatalf("log content corrupted: %#v", logs[0])
	}
}

func TestResealRequiresMasterKey(t *testing.T) {
	st := newStore(t) // no master key configured
	if _, err := st.Reseal(); err == nil {
		t.Fatal("Reseal should error when no master key is configured")
	}
}

func assertSealedFile(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !isEnvelope(raw) {
		t.Fatalf("%s is still plaintext", path)
	}
}

func assertSealedLines(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	for i, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if !isEnvelope(line) {
			t.Fatalf("%s line %d is still plaintext: %q", path, i+1, line)
		}
	}
}
