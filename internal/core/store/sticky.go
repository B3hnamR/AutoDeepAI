package store

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// --- Session sticky bindings (sidecar file) ---
//
// The binding table (affinity -> account) is cache-like data: losing it only makes the next
// request re-learn, it does not affect correctness. But it also must not be wiped on restart —
// after a restart the same session would switch accounts immediately, wasting the prefix cache once. Hence a separate sidecar file instead of the main state file:
//
//   - The main state file (accounts / keys / settings) is large and rewritten every 30s; stuffing the
//     binding table in would defeat the "skip if unchanged" check (old problem from docs/optimization-plan-r2.md §0.4);
//   - The binding table holds at most 2048 entries and records only affinity and account ID, so writing it separately is nearly free;
//   - Like stats, it is sealed with the master key; an affinity may be a session identifier and must not lie around in plaintext.

// StickyBinding is one session sticky binding.
type StickyBinding struct {
	// AccountID is the bound account.
	AccountID string `json:"account_id"`
	// At is the binding time (Unix seconds), used for TTL checks.
	At int64 `json:"at"`
}

// StickyPath returns the sidecar file path for the binding table.
func (s *Store) StickyPath() string { return s.stickyPath }

// deriveStickyPath derives the binding table path from the main state file path.
func deriveStickyPath(path string) string {
	base := path
	if trimmed, ok := strings.CutSuffix(path, ".json"); ok {
		base = trimmed
	}
	return base + "-sticky.json"
}

// LoadSticky reads the binding table; returns an empty table when the file does not exist (first start / upgrade from an older version).
//
// It returns an error on parse failure or key mismatch; callers should only log and continue starting up:
// losing bindings only costs some cache hits and must never refuse service.
func (s *Store) LoadSticky() (map[string]StickyBinding, error) {
	if s.stickyPath == "" {
		return map[string]StickyBinding{}, nil
	}
	raw, err := os.ReadFile(s.stickyPath)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]StickyBinding{}, nil
		}
		return nil, err
	}
	plain, _, uerr := unseal(s.masterKey, raw)
	if uerr != nil {
		return nil, uerr
	}
	out := map[string]StickyBinding{}
	if err := json.Unmarshal(plain, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// SaveSticky writes the binding table atomically; skips when the content matches the last write.
//
// Unlike Save, no timestamp quantization here: the table is small and only called
// when bindings actually change (once per 30s in background + once before exit); write amplification is negligible.
func (s *Store) SaveSticky(m map[string]StickyBinding) error {
	if s.stickyPath == "" {
		return nil
	}
	if m == nil {
		m = map[string]StickyBinding{}
	}
	plain, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if bytes.Equal(plain, s.stickyLast) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.stickyPath), 0o700); err != nil {
		return err
	}
	if err := writeAtomicSealed(s.stickyPath, plain, s.masterKey); err != nil {
		return err
	}
	s.stickyLast = append(s.stickyLast[:0], plain...)
	return nil
}
