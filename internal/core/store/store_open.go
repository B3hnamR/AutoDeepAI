package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"autodeepai/internal/core/model"
	"autodeepai/internal/core/pool"
)

// Open loads (or initializes) the state file.
//
// The master key comes from AUTODEEP_MASTER_KEY: when set, written state files are encrypted wholesale; when unset they stay plaintext (with a warning in the startup log).
func Open(path string) (*Store, error) {
	key, err := MasterKeyFromEnv()
	if err != nil {
		return nil, err
	}
	return OpenWithKey(path, key)
}

// deriveSidePaths derives sidecar file paths from the main state file path.
func deriveSidePaths(path string) (statsPath, logsPath string) {
	base := path
	if trimmed, ok := strings.CutSuffix(path, ".json"); ok {
		base = trimmed
	}
	return base + "-stats.json", base + "-logs.jsonl"
}

// OpenWithKey loads the state file with the given master key (nil key means no encryption).
//
// Besides the main file there are three sidecar files (derived from the main path):
//   - <base>-stats.json   cumulative stats (a few hundred bytes, written every 30s)
//   - <base>-logs.jsonl   request logs (append-only, rotated by size)
//   - <base>-sticky.json  session affinity bindings (affinity -> account, preserved across restarts)
//
// Older versions embedded logs / stats in the main file; on load they are migrated out and the main file rewritten.
func OpenWithKey(path string, key []byte) (*Store, error) {
	statsPath, logsPath := deriveSidePaths(path)
	s := &Store{
		path: path, statsPath: statsPath, logsPath: logsPath, stickyPath: deriveStickyPath(path),
		st: &State{Settings: DefaultSettings()}, masterKey: key, sched: pool.New(),
	}

	var (
		seedLogs    []LogEntry
		needMigrate bool
	)
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		plain, encrypted, uerr := unseal(key, raw)
		if uerr != nil {
			return nil, uerr
		}
		s.encrypted = encrypted
		var legacy legacyState
		if err := json.Unmarshal(plain, &legacy); err != nil {
			return nil, fmt.Errorf("failed to parse state file: %w", err)
		}
		s.st.Accounts = legacy.Accounts
		s.st.Keys = legacy.Keys
		s.st.Settings = legacy.Settings
		s.st.Models = legacy.Models
		s.st.DefaultModel = legacy.DefaultModel
		s.st.ModelsUpdated = legacy.ModelsUpdated
		s.st.MachineID = legacy.MachineID
		// Remember the original content so the first Save can skip outright.
		s.lastSaved = append([]byte(nil), plain...)
		// Old format: logs / stats still inside the main file -> migrate out and rewrite the main file later.
		if len(legacy.Logs) > 0 || legacy.Stats != (Stats{}) {
			s.st.Stats = legacy.Stats
			seedLogs = legacy.Logs
			needMigrate = true
		}
	case errors.Is(err, os.ErrNotExist):
		s.st.Stats.StartedAt = time.Now().Unix()
	default:
		return nil, err
	}

	s.applySettingsDefaults()

	// Sidecar files are newer than the old embedded fields and take precedence.
	_, statErr := os.Stat(s.statsPath)
	hadStatsFile := statErr == nil
	if err := s.loadStats(); err != nil {
		return nil, err
	}
	if s.st.Stats.StartedAt == 0 {
		s.st.Stats.StartedAt = time.Now().Unix()
	}
	if !hadStatsFile {
		//
		// First run or migrating from the old format: stats must be written to the sidecar file, otherwise they live only in memory and are lost on the next restart.
		s.statsDirty = true
	}

	logs, err := openLogStore(logsPath, key, s.st.Settings.LogKeep)
	if err != nil {
		return nil, err
	}
	s.logs = logs
	if len(seedLogs) > 0 && len(logs.ring) == 0 {
		for _, e := range seedLogs {
			if err := logs.append(e, s.st.Settings.LogKeep); err != nil {
				return nil, err
			}
		}
	}

	if needMigrate {
		// Force a rewrite of the main file: strip logs / stats out of it.
		s.lastSaved = nil
		if err := s.Save(); err != nil {
			return nil, fmt.Errorf("failed to migrate state file: %w", err)
		}
	}
	return s, nil
}

// applySettingsDefaults fills in settings missing from or deprecated in older state files.
func (s *Store) applySettingsDefaults() {
	def := DefaultSettings()
	if s.st.Settings.ModelAliases == nil {
		s.st.Settings.ModelAliases = def.ModelAliases
	}
	if s.st.Settings.RequestTimeout == 0 {
		s.st.Settings.RequestTimeout = def.RequestTimeout
	}
	if s.st.Settings.MaxRetries == 0 {
		s.st.Settings.MaxRetries = def.MaxRetries
	}
	if s.st.Settings.LogKeep == 0 {
		s.st.Settings.LogKeep = def.LogKeep
	}
	if s.st.Settings.CORSOrigin == "*" {
		// Wildcards in historical state files no longer take effect; tightened to local origins only.
		s.st.Settings.CORSOrigin = ""
	}
}

// loadStats reads the stats sidecar file; when it does not exist, the old embedded values are kept.
func (s *Store) loadStats() error {
	raw, err := os.ReadFile(s.statsPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	plain, _, uerr := unseal(s.masterKey, raw)
	if uerr != nil {
		return fmt.Errorf("failed to parse stats file: %w", uerr)
	}
	var st Stats
	if err := json.Unmarshal(plain, &st); err != nil {
		return fmt.Errorf("failed to parse stats file: %w", err)
	}
	s.st.Stats = st
	return nil
}

// Path returns the state file path.
func (s *Store) Path() string { return s.path }

// Save atomically writes the state back (whole-file encryption when a master key is configured).
//
// It has three parts, each with its own "unchanged" check:
//  1. main file (accounts/keys/settings/models): skipped when unchanged;
//  2. stats sidecar file: written only when new requests arrived, just a few hundred bytes;
//  3. logs: handed to logStore's buffered flush.
//
// Serialization happens outside the lock: with 653 accounts in the pool, one marshal is ~1MB,
// and holding the read lock for it would block the write lock on the request path (MarkAccountResult).
func (s *Store) Save() error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	s.mu.RLock()
	snap := s.snapshotLocked()
	key := s.masterKey
	last := s.lastSaved
	enc := s.encrypted
	stats := s.st.Stats
	statsDirty := s.statsDirty
	logs := s.logs
	s.mu.RUnlock()

	plain, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}

	// 1) Main file. When a master key was just configured and the disk still has plaintext, one rewrite is mandatory.
	if !bytes.Equal(plain, last) || (len(key) > 0 && !enc) {
		if err := writeAtomicSealed(s.path, plain, key); err != nil {
			return err
		}
		s.savesTotal.Add(1)
		s.savedBytes.Add(int64(len(plain)))
		s.mu.Lock()
		s.lastSaved = append(s.lastSaved[:0], plain...)
		if len(key) > 0 {
			s.encrypted = true
		}
		s.mu.Unlock()
	}

	// 2) Stats.
	if statsDirty {
		rawStats, err := json.Marshal(stats)
		if err != nil {
			return err
		}
		if err := writeAtomicSealed(s.statsPath, rawStats, key); err != nil {
			return err
		}
		s.clearStatsDirtyIfUnchanged(stats)
	}

	// 3) Log buffer.
	return logs.Flush()
}

// saveTimestampGranularity is the persisted precision (seconds) of runtime timestamps (LastUsed / Theos.CheckedAt).
//
// Both change with every request or probe; second-level precision means "skip when unchanged" never holds under sustained
// traffic: a ~950KB state file with 653 accounts rewritten every 30s is ~115MB/h of write amplification. Timestamps are floored to 5 minutes on disk while memory keeps second-level precision;
// the only cost is that "last used / allowance probe time" drops to 5-minute precision after a restart.
const saveTimestampGranularity = 300

// snapshotLocked builds the persistence snapshot. The caller must hold the read lock.
//
// The snapshot must deep-copy every field modified in place: Save serializes outside the lock, and reusing live pointers would race ToggleKey / DeleteKey against marshal (visible with -race).
func (s *Store) snapshotLocked() State {
	snap := *s.st
	snap.Accounts = make([]*model.Account, len(s.st.Accounts))
	for i, a := range s.st.Accounts {
		c := a.Clone()
		c.LastUsed = quantizeTimestamp(c.LastUsed)
		if c.Theos != nil {
			// Clone already copied the Allowance struct; this mutates the snapshot's own copy.
			c.Theos.CheckedAt = quantizeTimestamp(c.Theos.CheckedAt)
		}
		snap.Accounts[i] = c
	}
	snap.Keys = make([]*APIKey, len(s.st.Keys))
	for i, k := range s.st.Keys {
		c := *k
		snap.Keys[i] = &c
	}
	snap.Models = cloneModels(s.st.Models)
	// ModelAliases is a map: deep-copy it so out-of-lock serialization cannot collide with concurrent writes.
	if s.st.Settings.ModelAliases != nil {
		snap.Settings.ModelAliases = maps.Clone(s.st.Settings.ModelAliases)
	}
	return snap
}

// cloneModels copies the model catalog (including the Input slice and TheosPerSecond map).
func cloneModels(models []model.Model) []model.Model {
	if models == nil {
		return nil
	}
	out := make([]model.Model, len(models))
	for i, m := range models {
		if m.Input != nil {
			m.Input = append([]string(nil), m.Input...)
		}
		if m.TheosPerSecond != nil {
			m.TheosPerSecond = maps.Clone(m.TheosPerSecond)
		}
		out[i] = m
	}
	return out
}

// quantizeTimestamp floors a runtime timestamp to the persisted precision; 0 / negatives are returned as-is.
func quantizeTimestamp(t int64) int64 {
	if t <= 0 {
		return t
	}
	return t - t%saveTimestampGranularity
}

// clearStatsDirtyIfUnchanged clears the dirty flag only when "the written snapshot is still the current stats".
//
// A Record may slip in between Save's snapshot and the write: setting false directly would swallow that increment, leaving the last stat in memory only (lost if the process then exits). Stats is fully comparable,
// so comparing it gives an exact bound.
func (s *Store) clearStatsDirtyIfUnchanged(written Stats) {
	s.mu.Lock()
	if s.st.Stats == written {
		s.statsDirty = false
	}
	s.mu.Unlock()
}

// SaveCounters returns the main file's actual write count and plaintext byte count (to observe write amplification).
func (s *Store) SaveCounters() (saves, bytes int64) {
	return s.savesTotal.Load(), s.savedBytes.Load()
}

// writeAtomicSealed writes atomically via "unique temp file + fsync + rename", encrypting wholesale when required.
func writeAtomicSealed(path string, plain, key []byte) error {
	raw := plain
	if len(key) > 0 {
		sealed, err := seal(key, plain)
		if err != nil {
			return err
		}
		raw = sealed
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	//
	// Temp file names must be unique: the early implementation used a fixed <path>.tmp, and two writers (concurrent Saves, or an accidentally started second gateway instance) would truncate each other.
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }() // a no-op after a successful rename

	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	// fsync before rename: otherwise a power loss could leave a file whose name changed but whose content is empty.
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Encrypted reports whether the state file on disk is in encrypted form.
//
// Note: when a master key is configured but nothing has been saved yet, the disk still holds plaintext and this returns false (use MasterKeySet to know whether encryption is configured).
func (s *Store) Encrypted() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.encrypted
}

// MasterKeySet reports whether a master key is configured (every Save encrypts once it is).
func (s *Store) MasterKeySet() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.masterKey) > 0
}
