package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"autodeepai/internal/core/model"
)

// Logs should be written to a sidecar file and recover across restarts.
func TestLogsPersistAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 0; i < 3; i++ {
		st.Record(LogEntry{Time: int64(100 + i), Endpoint: "chat", Status: 200, Model: "m"}, 1)
	}
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	back, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got := back.Logs(0)
	if len(got) != 3 {
		t.Fatalf("logs not persisted: got %d", len(got))
	}
	if got[0].Time != 100 || got[1].Time != 101 || got[2].Time != 102 {
		t.Fatalf("ring order after reopen = [%d,%d,%d], want chronological [100,101,102]", got[0].Time, got[1].Time, got[2].Time)
	}
	if got[2].Endpoint != "chat" {
		t.Fatalf("wrong log content: %#v", got[2])
	}
	// QueryLogs returns newest first across both scan and in-memory fallback.
	queried := back.QueryLogs(QueryFilter{Limit: 10})
	if len(queried) != 3 || queried[0].Time != 102 || queried[2].Time != 100 {
		t.Fatalf("QueryLogs order = %+v, want newest-first [102,101,100]", queried)
	}
	fallback := back.logs.query(QueryFilter{Limit: 10})
	if len(fallback) != 3 || fallback[0].Time != 102 || fallback[2].Time != 100 {
		t.Fatalf("in-memory query order = %+v, want newest-first [102,101,100]", fallback)
	}
}

// The main state file should no longer contain logs / stats; stats go to their own small file.
func TestStateFileExcludesLogsAndStats(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	st.UpsertAccount(&model.Account{ID: "a1", APIKey: "sk-1", Enabled: true})
	st.Record(LogEntry{Endpoint: "chat", Status: 200}, 2)
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read main file: %v", err)
	}
	if strings.Contains(string(raw), `"logs"`) {
		t.Fatal("main state file still contains logs")
	}
	if strings.Contains(string(raw), `"stats"`) {
		t.Fatal("main state file still contains stats")
	}

	statsPath, logsPath := deriveSidePaths(path)
	if _, err := os.Stat(statsPath); err != nil {
		t.Fatalf("stats sidecar file missing: %v", err)
	}
	if _, err := os.Stat(logsPath); err != nil {
		t.Fatalf("logs sidecar file missing: %v", err)
	}
}

// Legacy format (logs/stats embedded in the main file) should migrate automatically.
func TestMigrateLegacyState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	legacy := legacyState{
		Accounts: []*model.Account{{ID: "old", APIKey: "sk-old", Enabled: true}},
		Keys:     []*APIKey{{Key: "sk-gw", Enabled: true}},
		Settings: DefaultSettings(),
		Stats:    Stats{TotalRequests: 7, StartedAt: 1000},
		Logs:     []LogEntry{{Time: 1000, Endpoint: "chat", Status: 200}, {Time: 1001, Endpoint: "audio", Status: 500}},
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy format: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write legacy file: %v", err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open(legacy): %v", err)
	}
	if got := st.Stats().TotalRequests; got != 7 {
		t.Fatalf("stats not migrated: %d", got)
	}
	if got := len(st.Logs(0)); got != 2 {
		t.Fatalf("logs not migrated: %d", got)
	}

	// The main file should already be rewritten in the new format without logs/stats.
	rewritten, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("re-read main file: %v", err)
	}
	if strings.Contains(string(rewritten), `"logs"`) || strings.Contains(string(rewritten), `"stats"`) {
		t.Fatal("after migration the main file still contains logs/stats")
	}

	// Stats must actually land in the sidecar file: otherwise they live only in memory and are lost on the next restart.
	statsPath, _ := deriveSidePaths(path)
	if _, err := os.Stat(statsPath); err != nil {
		t.Fatalf("stats sidecar file missing after migration: %v", err)
	}
	again, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got := again.Stats().TotalRequests; got != 7 {
		t.Fatalf("stats not preserved across restart: %d", got)
	}
	if got := len(again.Logs(0)); got != 2 {
		t.Fatalf("logs not preserved across restart: %d", got)
	}
}

// QueryLogs supports since / endpoint / status / keyword filtering.
func TestQueryLogsFilters(t *testing.T) {
	st := newStore(t)
	st.Record(LogEntry{Time: 100, Endpoint: "chat", Status: 200, Model: "glm"}, 0)
	st.Record(LogEntry{Time: 200, Endpoint: "chat", Status: 502, Err: "upstream boom"}, 0)
	st.Record(LogEntry{Time: 300, Endpoint: "audio", Status: 200, Model: "whisper"}, 0)

	if got := st.QueryLogs(QueryFilter{Endpoint: "chat"}); len(got) != 2 {
		t.Fatalf("endpoint filter: got %d", len(got))
	}
	if got := st.QueryLogs(QueryFilter{MinStatus: 400}); len(got) != 1 || got[0].Status != 502 {
		t.Fatalf("status filter: %#v", got)
	}
	if got := st.QueryLogs(QueryFilter{Keyword: "boom"}); len(got) != 1 {
		t.Fatalf("keyword filter: %#v", got)
	}
	if got := st.QueryLogs(QueryFilter{Since: 250}); len(got) != 1 || got[0].Time != 300 {
		t.Fatalf("since filter: %#v", got)
	}
	if got := st.QueryLogs(QueryFilter{Limit: 1}); len(got) != 1 {
		t.Fatalf("limit not applied: %d", len(got))
	}
}

// The log ring buffer trims by LogKeep (memory semantics preserved).
func TestLogsTrimmedToKeep(t *testing.T) {
	st := newStore(t)
	st.UpdateSettings(func(s *Settings) { s.LogKeep = 3 })
	for i := 0; i < 10; i++ {
		st.Record(LogEntry{Time: int64(i), Status: 200}, 0)
	}
	if got := len(st.Logs(0)); got != 3 {
		t.Fatalf("should trim to 3 entries, got %d", got)
	}
	if got := st.Stats().TotalRequests; got != 10 {
		t.Fatalf("stats should not be trimmed, got %d", got)
	}
}

// Sorting must be done server-side: ordered before and after pagination slices, with ties broken by ID,
// otherwise the same data can repeat or drop entries across pages.

// TestRecordAccumulatesCacheWriteTokens locks the split accounting of the two "cache read / cache write" segments.
//
// Both are billed with prompt tokens but with opposite semantics: reads are gains, writes are investment.
// Mixing them makes ratios like "hit rate" meaningless (counting first-round cache writes as hits inflates it).
func TestRecordAccumulatesCacheWriteTokens(t *testing.T) {
	st := newStore(t)
	st.Record(LogEntry{Status: 200, TokensIn: 1000, CachedTokens: 600, CacheWriteTokens: 300}, 0)
	st.Record(LogEntry{Status: 200, TokensIn: 500, CacheWriteTokens: 100}, 0)

	got := st.Stats()
	if got.TotalCachedTokens != 600 || got.TotalCacheWriteTokens != 400 {
		t.Fatalf("total read/write = %d/%d, want 600/400", got.TotalCachedTokens, got.TotalCacheWriteTokens)
	}
	if got.DayCachedTokens != 600 || got.DayCacheWriteTokens != 400 {
		t.Fatalf("day read/write = %d/%d, want 600/400", got.DayCachedTokens, got.DayCacheWriteTokens)
	}
}

// TestDayCacheWriteTokensResetOnNewDay ensures the daily "cache write" also resets to zero on a new day.
//
// Missing this field does not error out; it just lets the next day's UI carry a nonexistent numerator/denominator combination
// (daily cache write keeps growing, hit rate keeps dropping) — a classic silent stats drift.
func TestDayCacheWriteTokensResetOnNewDay(t *testing.T) {
	st := newStore(t)
	st.Record(LogEntry{Status: 200, TokensIn: 1000, CachedTokens: 600, CacheWriteTokens: 300}, 0)

	st.mu.Lock()
	st.st.Stats.Day = "2000-01-01"
	st.mu.Unlock()

	got := st.Stats() // read path day-rollover check: only the return value is adjusted
	if got.DayCacheWriteTokens != 0 || got.DayCachedTokens != 0 || got.DayTokensIn != 0 {
		t.Fatalf("day rollover did not reset to zero: %+v", got)
	}
	if got.TotalCacheWriteTokens != 300 {
		t.Fatalf("total must not be reset: %d", got.TotalCacheWriteTokens)
	}
}
