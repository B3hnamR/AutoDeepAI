package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// ResealReport describes the result of sealing existing plaintext at rest.
type ResealReport struct {
	// Files lists the files actually rewritten (missing ones are skipped).
	Files []string
	// SealedLines counts historical plaintext log lines converted to ciphertext.
	SealedLines int
	// KeptLines counts lines that could not be parsed and were kept verbatim (neither decrypted nor dropped).
	KeptLines int
	// Accounts is the account count in the main file, to confirm no empty pool was written out.
	Accounts int
}

// Reseal seals all existing plaintext in the main file, stats sidecar, and logs into ciphertext under the current master key.
//
// Why it exists: enabling encryption only affects data written afterwards. The main file and stats get fully
// rewritten to v2 on the next Save, but request logs are append-only - historical plaintext lines do not
// disappear just because a master key is configured (decodeLine tolerates mixed formats and reading never errors).
// Merely "setting an env var" would leave long-lived plaintext traces, so this rewrites explicitly.
//
// Idempotent: already-encrypted lines are kept as-is (but verified with the same key; key mismatch fails immediately).
// The running gateway must be stopped first: this method renames the main and log files.
func (s *Store) Reseal() (ResealReport, error) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	if len(s.masterKey) == 0 {
		return ResealReport{}, fmt.Errorf("%s is not set; cannot encrypt", EnvMasterKey)
	}
	key := s.masterKey

	s.mu.RLock()
	snap := s.snapshotLocked()
	accounts := len(s.st.Accounts)
	stats := s.st.Stats
	s.mu.RUnlock()

	rep := ResealReport{Accounts: accounts}

	plain, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return rep, err
	}
	if err := writeAtomicSealed(s.path, plain, key); err != nil {
		return rep, fmt.Errorf("failed to rewrite state file: %w", err)
	}
	s.savesTotal.Add(1)
	s.savedBytes.Add(int64(len(plain)))
	rep.Files = append(rep.Files, s.path)

	rawStats, err := json.Marshal(stats)
	if err != nil {
		return rep, err
	}
	if err := writeAtomicSealed(s.statsPath, rawStats, key); err != nil {
		return rep, fmt.Errorf("failed to rewrite stats file: %w", err)
	}
	rep.Files = append(rep.Files, s.statsPath)

	converted, kept, err := s.logs.reseal(key)
	if err != nil {
		return rep, err
	}
	rep.SealedLines += converted
	rep.KeptLines += kept
	if converted+kept > 0 {
		rep.Files = append(rep.Files, s.logsPath)
	}

	// The rotated file (<logs>.1) may also contain plaintext; process it too, skip if missing.
	rotated := s.logsPath + ".1"
	if c, k, existed, err := resealLogFile(rotated, key); err != nil {
		return rep, err
	} else if existed {
		rep.SealedLines += c
		rep.KeptLines += k
		rep.Files = append(rep.Files, rotated)
	}

	// The session stickiness binding table is also a sidecar file (session ID => account ID); seal it too.
	if sticky, err := s.LoadSticky(); err != nil {
		return rep, fmt.Errorf("failed to read binding table: %w", err)
	} else if len(sticky) > 0 {
		rawSticky, merr := json.MarshalIndent(sticky, "", "  ")
		if merr != nil {
			return rep, merr
		}
		if werr := writeAtomicSealed(s.stickyPath, rawSticky, key); werr != nil {
			return rep, fmt.Errorf("failed to rewrite binding table: %w", werr)
		}
		rep.Files = append(rep.Files, s.stickyPath)
	}

	if err := verifySealedStateFile(s.path, key); err != nil {
		return rep, fmt.Errorf("seal verification failed: %w", err)
	}
	if err := verifySealedStateFile(s.statsPath, key); err != nil {
		return rep, fmt.Errorf("seal verification failed: %w", err)
	}
	if err := verifySealedLogFile(s.logsPath); err != nil {
		return rep, fmt.Errorf("seal verification failed: %w", err)
	}
	if err := verifySealedLogFile(rotated); err != nil {
		return rep, fmt.Errorf("seal verification failed: %w", err)
	}

	s.mu.Lock()
	s.lastSaved = append(s.lastSaved[:0], plain...)
	s.encrypted = true
	s.statsDirty = false
	s.mu.Unlock()

	return rep, nil
}

// reseal rewrites the log file and syncs its size back into memory (used for rotation decisions).
func (l *logStore) reseal(key []byte) (converted, kept int, err error) {
	if l == nil {
		return 0, 0, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	converted, kept, _, err = resealLogFile(l.path, key)
	if err != nil {
		return converted, kept, err
	}
	if fi, statErr := os.Stat(l.path); statErr == nil {
		l.size = fi.Size()
	} else {
		l.size = 0
	}
	return converted, kept, nil
}

// resealLogFile seals plaintext in a JSONL file line by line; existed reports whether the file was present.
//
// Lines that do not parse as JSON are kept verbatim: better one bad line than discarding whole
// troubleshooting logs over format noise. Already-encrypted lines are first decrypted with the same key to
// catch key mismatch before it "looks sealed but cannot be opened".
func resealLogFile(path string, key []byte) (converted, kept int, existed bool, err error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, true, err
	}

	var out bytes.Buffer
	out.Grow(len(raw))
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		if isEnvelope(trimmed) {
			if _, _, uerr := unseal(key, trimmed); uerr != nil {
				return converted, kept, true, fmt.Errorf("%s: %w", path, uerr)
			}
			out.Write(trimmed)
			out.WriteByte('\n')
			continue
		}
		if !json.Valid(trimmed) {
			kept++
			out.Write(trimmed)
			out.WriteByte('\n')
			continue
		}
		sealed, serr := sealLine(key, trimmed)
		if serr != nil {
			return converted, kept, true, serr
		}
		out.Write(sealed)
		out.WriteByte('\n')
		converted++
	}

	// With a nil key, writeAtomicSealed only performs an atomic write without re-sealing.
	if err := writeAtomicSealed(path, out.Bytes(), nil); err != nil {
		return converted, kept, true, err
	}
	return converted, kept, true, nil
}

// verifySealedStateFile validates whole-file JSON such as the main/stats files: it must be an envelope the current key can open.
func verifySealedStateFile(path string, key []byte) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !isEnvelope(raw) {
		return fmt.Errorf("%s is still plaintext", path)
	}
	if _, _, err := unseal(key, raw); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// verifySealedLogFile validates a JSONL file: every valid JSON log line must be an envelope.
// Non-JSON lines intentionally preserved verbatim by resealLogFile are tolerated.
func verifySealedLogFile(path string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for i, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if !isEnvelope(line) && json.Valid(line) {
			return fmt.Errorf("%s line %d is still plaintext", path, i+1)
		}
	}
	return nil
}
