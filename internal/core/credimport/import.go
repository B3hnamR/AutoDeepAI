// Package credimport turns "external credentials" into pool accounts.
//
// There are three sources: desktop credential files (deepai-account.bin),
// manually entered API keys, and results from the web registration / browser
// login path. Their common trait is that they **touch the filesystem** (scanning
// T3CODE_HOME / ~/.deepai-code) — which is why it was split out of internal/deepai:
// a package that only wants the Account type should not be forced to touch the
// user directory.
//
// Dependency direction: credimport → deepai (only the Account/Credentials/
// Registration data types and two hash helpers).
package credimport

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"autodeepai/internal/core/model"
	"autodeepai/internal/platform/configenv"
)

// Desktop credential file names.
const (
	CredentialFile     = "deepai-account.bin"
	CredentialUserFlag = "deepai-account-user-managed.bin"
)

// ImportResult is the outcome of one desktop credential import.
type ImportResult struct {
	Account *model.Account
	Path    string
}

// ImportAllFromDesktop scans the local DeepAI Code desktop credential files.
//
// When explicit is empty it auto-detects T3CODE_HOME / ~/.deepai-code; you can also
// pass a path at any level (baseDir / stateDir / secrets / credential file).
func ImportAllFromDesktop(explicit string) ([]ImportResult, error) {
	dirs := desktopSecretDirs(explicit)

	// When pointing directly at a credential file, read it first.
	if explicit != "" {
		if info, err := os.Stat(explicit); err == nil && !info.IsDir() {
			if res, err := importCredentialFile(explicit); err == nil {
				return []ImportResult{*res}, nil
			}
		}
	}

	seen := map[string]bool{}
	var out []ImportResult
	var lastErr error
	for _, dir := range dirs {
		path := filepath.Join(dir, CredentialFile)
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			continue
		}
		res, err := importCredentialFile(path)
		if err != nil {
			lastErr = err
			continue
		}
		fp := res.Account.KeyID()
		if seen[fp] {
			continue
		}
		seen[fp] = true
		out = append(out, *res)
	}
	if len(out) == 0 {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("no desktop credentials found (tried: %s)", strings.Join(dirs, ", "))
	}
	return out, nil
}

func importCredentialFile(path string) (*ImportResult, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read credentials: %w", err)
	}
	var cred model.Credentials
	if err := json.Unmarshal(raw, &cred); err != nil {
		return nil, fmt.Errorf("failed to parse credentials (%s): %w", path, err)
	}
	acct, err := AccountFromCredentials(&cred, "desktop")
	if err != nil {
		return nil, err
	}
	return &ImportResult{Account: acct, Path: path}, nil
}

// AccountFromCredentials converts credentials into an account.
func AccountFromCredentials(cred *model.Credentials, source string) (*model.Account, error) {
	if cred == nil {
		return nil, errors.New("credentials are empty")
	}
	acct, err := AccountFromAPIKey(cred.APIKey, cred.Username, source, cred.IsPro)
	if err != nil {
		return nil, err
	}
	return acct, nil
}

// AccountFromAPIKey validates and builds an account.
func AccountFromAPIKey(key, username, source string, isPro bool) (*model.Account, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, errors.New("API key must not be empty")
	}
	if len(key) > 512 || strings.ContainsAny(key, " \t\r\n") {
		return nil, errors.New("invalid API key format")
	}
	username = strings.TrimSpace(username)
	name := username
	if name == "" {
		name = "DeepAI " + model.ShortHash(key)
	}
	if source == "" {
		source = "manual"
	}
	return &model.Account{
		ID:       model.RandomHex(8),
		Name:     name,
		Source:   source,
		APIKey:   key,
		Username: username,
		IsPro:    isPro,
		Group:    "default",
		Enabled:  true,
		Status:   "unknown",
	}, nil
}

// AccountFromRegistration builds an account from a web registration result.
func AccountFromRegistration(r model.Registration) (*model.Account, error) {
	acct, err := AccountFromAPIKey(r.APIKey, r.Username, r.Source, strings.EqualFold(r.Plan, "pro"))
	if err != nil {
		return nil, err
	}
	email := strings.TrimSpace(r.Email)
	if acct.Name == "" || acct.Name == "DeepAI "+model.ShortHash(r.APIKey) {
		if email != "" {
			acct.Name = email
		}
	}
	if r.Username == "" && email != "" {
		acct.Username = email
	}
	acct.Email = email
	acct.Password = r.Password
	acct.WebSessionID = r.SessionID
	acct.CSRFToken = r.CSRFToken
	acct.UserPK = r.UserPK
	acct.Plan = r.Plan
	acct.EmailVerified = r.EmailVerified
	acct.RegisteredAt = timeNowUnix()
	acct.LastVerified = timeNowUnix()
	acct.Group = normalizeGroup(r.Group)
	acct.Proxy = strings.TrimSpace(r.Proxy)
	acct.Fingerprint = strings.TrimSpace(r.Fingerprint)
	acct.MachineID = strings.TrimSpace(r.MachineID)
	acct.UserAgent = strings.TrimSpace(r.UserAgent)
	acct.AcceptLanguage = strings.TrimSpace(r.AcceptLanguage)
	acct.SecCHUA = strings.TrimSpace(r.SecCHUA)
	acct.Platform = strings.TrimSpace(r.Platform)
	acct.Source = r.Source
	if acct.Source == "" {
		acct.Source = "register"
	}
	if acct.Username == "" {
		acct.Username = acct.Email
	}
	if acct.Name == "" {
		acct.Name = acct.Username
	}
	if acct.Name == "" {
		acct.Name = "DeepAI " + model.ShortHash(r.APIKey)
	}
	return acct, nil
}

// normalizeGroup normalizes a group name.
func normalizeGroup(g string) string {
	g = strings.TrimSpace(g)
	if g == "" {
		return "default"
	}
	return g
}

func timeNowUnix() int64 { return time.Now().Unix() }

// EnvAccount builds an account from the DEEPAI_API_KEY env var (optional).
func EnvAccount() *model.Account {
	key := strings.TrimSpace(os.Getenv("DEEPAI_API_KEY"))
	if key == "" {
		return nil
	}
	acct, err := AccountFromAPIKey(key, configenv.Or("DEEPAI_API_KEY_NAME", ""), "env", false)
	if err != nil {
		return nil
	}
	return acct
}

// homeDir returns the current user's home directory (falls back to the current directory on failure).
func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	if h := os.Getenv("USERPROFILE"); h != "" {
		return h
	}
	return "."
}

// desktopBaseDirs returns candidate DeepAI Code desktop data directories on this machine.
//
// Upstream logic (apps/desktop/DesktopStatePaths.ts):
//
//	baseDir = T3CODE_HOME || ~/.deepai-code
//	stateDir = baseDir/userdata (uses baseDir/dev in dev mode without an explicit override)
//
// secrets live in stateDir/secrets.
func desktopBaseDirs(explicit string) []string {
	if explicit != "" {
		return []string{explicit}
	}
	var out []string
	for _, env := range []string{"T3CODE_HOME", "DEEPAI_CODE_HOME"} {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			out = append(out, v)
		}
	}
	out = append(out, filepath.Join(homeDir(), ".deepai-code"))
	return dedupe(out)
}

// desktopSecretDirs expands baseDir into directories that may contain secrets.
//
// It also accepts baseDir, stateDir, the secrets directory or the credential file
// itself, so users can point the path at any level.
func desktopSecretDirs(explicit string) []string {
	var out []string
	for _, base := range desktopBaseDirs(explicit) {
		base = strings.TrimSpace(base)
		if base == "" {
			continue
		}
		info, err := os.Stat(base)
		if err == nil && !info.IsDir() {
			out = append(out, filepath.Dir(base))
			continue
		}
		out = append(out,
			filepath.Join(base, "userdata", "secrets"),
			filepath.Join(base, "secrets"),
			filepath.Join(base, "dev", "secrets"),
		)
	}
	return dedupe(out)
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, v := range in {
		key := strings.ToLower(filepath.Clean(v))
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, v)
	}
	return out
}
