// Package envfile injects .env into the process environment for the gateway and registration CLI.
//
// Why a separate package: `os.Setenv` is a process-level side effect, only meaningful before
// reading config (store.Open master key, flag default evaluation). Previously this
// logic was buried in internal/register and triggered lazily by LoadConfig, so gateway startup
// never read AUTODEEP_MASTER_KEY from .env and the state file could only stay plaintext.
package envfile

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Load loads .env by priority, once only.
//
// Path order:
//  1. explicit AUTODEEP_ENV_FILE;
//  2. working directory .env (source / unpacked deploy);
//  3. .env next to the executable (distribution deploy);
//  4. .env in the executable parent directory (artifacts built under bin/).
//
// Real env vars take priority: existing keys are not overwritten (loadDotEnv skips them).
func Load() {
	once.Do(func() { LoadFiles(defaultPaths()...) })
}

var once sync.Once

// defaultPaths returns the default .env candidate paths (by priority).
func defaultPaths() []string {
	var paths []string
	if p := strings.TrimSpace(os.Getenv("AUTODEEP_ENV_FILE")); p != "" {
		paths = append(paths, p)
	}
	if wd, err := os.Getwd(); err == nil {
		paths = append(paths, filepath.Join(wd, ".env"))
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		paths = append(paths, filepath.Join(dir, ".env"), filepath.Join(dir, "..", ".env"))
	}
	return paths
}

// LoadFiles loads the given .env files in order and returns the number of keys actually injected.
//
// Later files do not overwrite values injected earlier, and real env vars are not overwritten either.
// For tests and callers needing custom paths; use Load on the normal path.
func LoadFiles(paths ...string) int {
	n := 0
	for _, p := range paths {
		n += loadDotEnv(p)
	}
	return n
}

// loadDotEnv parses one .env file and injects env vars, returning the number of keys injected.
//
// Supports `KEY=VALUE`, `export KEY=VALUE`, # comments and paired quotes;
// lines that fail to parse are skipped silently (as before, so one bad line cannot sink startup).
func loadDotEnv(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()

	n := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		if k == "" || os.Getenv(k) != "" {
			continue
		}
		if err := os.Setenv(k, v); err == nil {
			n++
		}
	}
	return n
}
