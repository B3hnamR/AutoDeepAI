package store

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// logMaxBytes rotates past this size: the current file is renamed to .1 and the previous .1 is discarded.
//
// Logs are for post-hoc troubleshooting only; keeping one generation on rotation is enough, with no unbounded growth.
const logMaxBytes = 8 << 20

// logStore is an append-only request log file (JSONL) plus an in-memory ring buffer.
//
// Why it was split out of the main state file: logs change with every request; keeping them in State would permanently defeat Save's "skip when unchanged" - the background 30s save would degrade into rewriting the whole
// 1.1MB state file plus fsync (measured ~130MB/hour write amplification).
//
// Writes use "open+write+close per append" instead of a resident handle:
//   - a resident handle prevents the temp directory / log file from being deleted or renamed on Windows;
//   - the gateway's request rate is single-digit to tens of rps, so one open/close is negligible;
//   - no buffer-flush logic is needed, and a crash cannot lose the most recent logs.
//
// When a master key is configured, lines are encrypted one by one: one seal envelope per line, keyed the same as the main state file.
type logStore struct {
	path string
	key  []byte

	mu   sync.Mutex
	size int64 // current file size (for rotation checks; initialized at open)
	ring []LogEntry
	keep int
}

// openLogStore opens (or creates) the log file and loads the most recent keep entries into the in-memory ring buffer.
func openLogStore(path string, key []byte, keep int) (*logStore, error) {
	l := &logStore{path: path, key: key, keep: keep}
	if fi, err := os.Stat(path); err == nil {
		l.size = fi.Size()
	}
	if err := l.loadTail(); err != nil {
		return nil, err
	}
	return l, nil
}

// loadTail reads the file's most recent keep entries to fill the ring buffer (oldest to newest).
func (l *logStore) loadTail() error {
	if l.keep <= 0 {
		return nil
	}
	entries, err := l.scan(QueryFilter{Limit: l.keep})
	if err != nil {
		return err
	}
	// scan returns newest to oldest; ring is maintained oldest to newest so append/tail/trim agree.
	reverseLogEntries(entries)
	l.ring = entries
	return nil
}

// append appends one log entry: writes the file + updates the ring buffer.
//
// keep is passed in by the caller according to current settings (LogKeep is adjustable live in the console).
func (l *logStore) append(e LogEntry, keep int) error {
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(l.key) > 0 {
		sealed, err := sealLine(l.key, raw)
		if err != nil {
			return err
		}
		raw = sealed
	}
	raw = append(raw, '\n')

	l.mu.Lock()
	defer l.mu.Unlock()

	if err := l.writeLocked(raw); err != nil {
		return err
	}
	l.ring = append(l.ring, e)
	if keep > 0 && len(l.ring) > keep {
		l.ring = l.ring[len(l.ring)-keep:]
	}
	return nil
}

// writeLocked appends one line to the file (the caller holds the lock).
func (l *logStore) writeLocked(raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return err
	}
	if l.size >= logMaxBytes {
		_ = os.Remove(l.path + ".1")
		if err := os.Rename(l.path, l.path+".1"); err == nil {
			l.size = 0
			l.ring = nil
		}
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	n, werr := f.Write(raw)
	cerr := f.Close()
	l.size += int64(n)
	if werr != nil {
		return werr
	}
	return cerr
}

// Flush is a no-op kept for old call sites: writes never linger in a buffer.
func (l *logStore) Flush() error { return nil }

// tail returns the most recent limit entries (limit<=0 means all).
func (l *logStore) tail(limit int) []LogEntry {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(l.ring)
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]LogEntry, limit)
	copy(out, l.ring[n-limit:])
	return out
}

// query filters the in-memory ring buffer (newest to oldest, matching scan).
func (l *logStore) query(f QueryFilter) []LogEntry {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]LogEntry, 0, 64)
	for i := len(l.ring) - 1; i >= 0; i-- {
		if !f.match(l.ring[i]) {
			continue
		}
		out = append(out, l.ring[i])
		if f.Limit > 0 && len(out) >= f.Limit {
			break
		}
	}
	return out
}

// clear empties the in-memory buffer and truncates the file.
func (l *logStore) clear() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ring = nil
	l.size = 0
	if err := os.Truncate(l.path, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// scan scans the log file and applies filters (newest to oldest, at most limit entries).
//
// Used for history beyond the in-memory ring buffer: only the file tail is read (at most 4MB), so one large scan cannot slow the admin API.
func (l *logStore) scan(f QueryFilter) ([]LogEntry, error) {
	const maxScan = 4 << 20

	fh, err := os.Open(l.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer fh.Close()

	fi, err := fh.Stat()
	if err != nil {
		return nil, err
	}
	start := fi.Size() - maxScan
	if start < 0 {
		start = 0
	}
	if _, err := fh.Seek(start, 0); err != nil {
		return nil, err
	}

	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	out := make([]LogEntry, 0, 64)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		// The start position may cut mid-line: skip anything that is not valid JSON.
		e, ok := l.decodeLine([]byte(line))
		if !ok || !f.match(e) {
			continue
		}
		out = append(out, e)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	reverseLogEntries(out)
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

// decodeLine parses one line (unsealing first when a master key is configured).
func (l *logStore) decodeLine(raw []byte) (LogEntry, bool) {
	var e LogEntry
	body := raw
	if len(l.key) > 0 && isEnvelope(raw) {
		plain, _, err := unseal(l.key, raw)
		if err != nil {
			return e, false
		}
		body = plain
	}
	if err := json.Unmarshal(body, &e); err != nil {
		return e, false
	}
	return e, true
}

func reverseLogEntries(xs []LogEntry) {
	for i, j := 0, len(xs)-1; i < j; i, j = i+1, j-1 {
		xs[i], xs[j] = xs[j], xs[i]
	}
}

// QueryFilter describes one log query.
//
// It only touches the in-memory ring buffer (the most recent LogKeep entries) or the file tail, keeping the admin API from becoming a long transaction. All conditions are ANDed.
type QueryFilter struct {
	// Limit is the maximum number of entries returned (0 means unbounded; the caller applies a floor).
	Limit int
	// Since keeps only logs after this unix second (0 means unbounded).
	Since int64
	// Endpoint / Account filter by equality (empty string means unfiltered).
	Endpoint string
	Account  string
	// MinStatus keeps only logs with status >= MinStatus (0 means unbounded).
	MinStatus int
	// Keyword does a case-insensitive substring match against model and err.
	Keyword string
}

func (f QueryFilter) match(e LogEntry) bool {
	if f.Since > 0 && e.Time < f.Since {
		return false
	}
	if f.Endpoint != "" && e.Endpoint != f.Endpoint {
		return false
	}
	if f.Account != "" && e.Account != f.Account {
		return false
	}
	if f.MinStatus > 0 && e.Status < f.MinStatus {
		return false
	}
	if f.Keyword != "" {
		kw := strings.ToLower(f.Keyword)
		if !strings.Contains(strings.ToLower(e.Model), kw) &&
			!strings.Contains(strings.ToLower(e.Err), kw) {
			return false
		}
	}
	return true
}
