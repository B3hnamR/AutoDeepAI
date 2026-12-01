package store

import (
	"time"
)

// --- Settings / stats / logs ---

// Settings returns a normalized settings snapshot.
//
// Normalization happens at read time rather than write time: hand-edited state files and files left by
// older versions with missing fields all get consistent runnable values here, so consumers need no per-consumer fallbacks (see settings.go).
func (s *Store) Settings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := s.st.Settings
	cp.ModelAliases = map[string]string{}
	for k, v := range s.st.Settings.ModelAliases {
		cp.ModelAliases[k] = v
	}
	return cp.Normalize()
}

// UpdateSettings applies a partial settings update.
func (s *Store) UpdateSettings(fn func(*Settings)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.st.Settings)
}

// statsDayLayout is the date-key format for "today's usage" (local timezone).
const statsDayLayout = "2006-01-02"

// StatusClientGone is the log status code for "client disconnected" (nginx's 499 convention).
//
// The value has no HTTP-spec meaning (499 is not a standard code): it appears only in **our own request logs**,
// meaning "the upstream was fine; the caller left first" - client disconnect, tab close, SDK timeout cancellation.
// It is tracked separately because such requests are neither successes nor our/upstream failures; counting them
// into the failure rate draws a fake downward success line and hides whether the upstream is actually stable.
const StatusClientGone = 499

// rollStatsDay zeroes the daily counters and updates the date key on day rollover.
//
// It runs inside Record's write lock: it must change Day and three counters atomically, otherwise a
// "date rolled but counters still yesterday" intermediate state can appear. Callers must hold the s.mu write lock.
func rollStatsDay(st *Stats, now time.Time) {
	today := now.Format(statsDayLayout)
	if st.Day == today {
		return
	}
	st.Day = today
	st.DayTokensIn = 0
	st.DayTokensOut = 0
	st.DayCachedTokens = 0
	st.DayCacheWriteTokens = 0
}

// Stats returns a stats snapshot.
//
// The read path also performs a rollover check (on the copy only): if no request has been sent today after a restart,
// yesterday's daily usage must not be presented as today's.
func (s *Store) Stats() Stats {
	s.mu.RLock()
	st := s.st.Stats
	s.mu.RUnlock()
	if st.Day != time.Now().Format(statsDayLayout) {
		st.Day = time.Now().Format(statsDayLayout)
		st.DayTokensIn = 0
		st.DayTokensOut = 0
		st.DayCachedTokens = 0
		st.DayCacheWriteTokens = 0
	}
	return st
}

// Logs returns the most recent log entries.
func (s *Store) Logs(limit int) []LogEntry {
	s.mu.RLock()
	logs := s.logs
	s.mu.RUnlock()
	if logs == nil {
		return nil
	}
	return logs.tail(limit)
}

// Record logs one request outcome and updates stats.
func (s *Store) Record(e LogEntry, outChars int) {
	s.mu.Lock()
	s.st.Stats.TotalRequests++
	// 499 means "the client left first": counted as neither success nor failure, kept in logs for triage.
	// Otherwise a mere tab close would inflate the production failure rate (in measurements 3/4 of 502s were this).
	if (e.Status >= 400 || e.Err != "") && e.Status != StatusClientGone {
		s.st.Stats.FailedRequests++
	}
	s.st.Stats.TotalCharsOut += int64(outChars)
	s.st.Stats.TotalTokensIn += int64(e.TokensIn)
	s.st.Stats.TotalTokensOut += int64(e.TokensOut)
	s.st.Stats.TotalCachedTokens += int64(e.CachedTokens)
	s.st.Stats.TotalCacheWriteTokens += int64(e.CacheWriteTokens)
	// Daily usage: zeroed on day rollover (no timer job; the read-path check suffices).
	rollStatsDay(&s.st.Stats, time.Now())
	s.st.Stats.DayTokensIn += int64(e.TokensIn)
	s.st.Stats.DayTokensOut += int64(e.TokensOut)
	s.st.Stats.DayCachedTokens += int64(e.CachedTokens)
	s.st.Stats.DayCacheWriteTokens += int64(e.CacheWriteTokens)
	s.st.Stats.TotalCost += e.Cost
	s.statsDirty = true
	keep := s.st.Settings.LogKeep
	logs := s.logs
	s.mu.Unlock()

	// Log writes (including file IO) happen outside the lock: they must not block pool scheduling.
	if logs != nil {
		_ = logs.append(e, keep)
	}
}

// QueryLogs queries logs by criteria.
//
// It scans the file (reading at most the last 4MB), so it can reach further back than the in-memory ring buffer;
// it falls back to the ring buffer when the file is unreadable. limit<=0 defaults to 200.
func (s *Store) QueryLogs(f QueryFilter) []LogEntry {
	if f.Limit <= 0 {
		f.Limit = 200
	}
	s.mu.RLock()
	logs := s.logs
	s.mu.RUnlock()
	if logs == nil {
		return nil
	}
	out, err := logs.scan(f)
	if err != nil {
		return logs.query(f)
	}
	return out
}

// ClearLogs clears the logs (in-memory ring buffer and file).
func (s *Store) ClearLogs() {
	s.mu.RLock()
	logs := s.logs
	s.mu.RUnlock()
	if logs != nil {
		_ = logs.clear()
	}
}

// ClearStats resets the stats.
func (s *Store) ClearStats() {
	s.mu.Lock()
	started := s.st.Stats.StartedAt
	if started == 0 {
		started = time.Now().Unix()
	}
	// StartedAt (process start) is preserved and ResetAt recorded separately: logs are not cleared,
	// and the console needs to be able to explain "stats count lower than log count".
	day := time.Now().Format(statsDayLayout)
	s.st.Stats = Stats{StartedAt: started, ResetAt: time.Now().Unix(), Day: day}
	s.statsDirty = true
	s.mu.Unlock()
}
