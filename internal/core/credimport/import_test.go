package credimport

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"autodeepai/internal/core/model"
)

// writeCredential writes a desktop credential file under the given directory.
func writeCredential(t *testing.T, dir, name, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", dir, err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
	return path
}

// TestImportAllFromDesktopExplicitFile covers the shortest path of pointing straight at a credential file.
func TestImportAllFromDesktopExplicitFile(t *testing.T) {
	dir := t.TempDir()
	path := writeCredential(t, dir, CredentialFile,
		`{"apiKey":"sk-desktop-1","username":"alice@example.com","isPro":true}`)

	results, err := ImportAllFromDesktop(path)
	if err != nil {
		t.Fatalf("ImportAllFromDesktop: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("import count = %d, want 1", len(results))
	}
	res := results[0]
	if res.Path != path {
		t.Fatalf("Path = %q, want %q", res.Path, path)
	}
	if res.Account.APIKey != "sk-desktop-1" || res.Account.Username != "alice@example.com" {
		t.Fatalf("bad account fields: %+v", res.Account)
	}
	if res.Account.Source != "desktop" {
		t.Fatalf("Source = %q, want desktop", res.Account.Source)
	}
	if !res.Account.IsPro || !res.Account.Enabled || res.Account.Status != "unknown" {
		t.Fatalf("bad account state: %+v", res.Account)
	}
	if res.Account.Name != "alice@example.com" {
		t.Fatalf("Name should take username, got %q", res.Account.Name)
	}
}

// TestImportAllFromDesktopScansLayouts covers the three baseDir -> userdata/dev secrets directories,
// and verifies the same Key appearing in several places is imported only once.
func TestImportAllFromDesktopScansLayouts(t *testing.T) {
	base := t.TempDir()
	sameKey := `{"apiKey":"sk-dup","username":"dup@example.com"}`

	// The same Key is deliberately written twice: userdata/secrets and secrets.
	writeCredential(t, filepath.Join(base, "userdata", "secrets"), CredentialFile, sameKey)
	writeCredential(t, filepath.Join(base, "secrets"), CredentialFile, sameKey)
	// dev/secrets holds a different account.
	writeCredential(t, filepath.Join(base, "dev", "secrets"), CredentialFile,
		`{"apiKey":"sk-dev","username":"dev@example.com"}`)

	results, err := ImportAllFromDesktop(base)
	if err != nil {
		t.Fatalf("ImportAllFromDesktop: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("after dedup there should be 2 accounts, got %d: %+v", len(results), results)
	}
	keys := map[string]bool{}
	for _, r := range results {
		keys[r.Account.KeyID()] = true
	}
	if len(keys) != 2 {
		t.Fatalf("imported Key fingerprints duplicated: %v", keys)
	}

	// Pointing explicitly at baseDir works the same as pointing at a credential file.
	if got, err := ImportAllFromDesktop(filepath.Join(base, "userdata", "secrets", CredentialFile)); err != nil || len(got) != 1 {
		t.Fatalf("explicit file import failed: %v / %d", err, len(got))
	}
}

func TestImportAllFromDesktopMissing(t *testing.T) {
	base := filepath.Join(t.TempDir(), "no-such-dir")
	_, err := ImportAllFromDesktop(base)
	if err == nil {
		t.Fatal("should error when there is no credential file")
	}
	if !strings.Contains(err.Error(), "no desktop credentials found") {
		t.Fatalf("error text should explain nothing was found, got %v", err)
	}
	if !strings.Contains(err.Error(), base) {
		t.Fatalf("error should list the directories tried, got %v", err)
	}
}

// TestImportAllFromDesktopCorruptFile covers "file present but parse fails":
// it should surface the last error instead of pretending "not found".
func TestImportAllFromDesktopCorruptFile(t *testing.T) {
	base := t.TempDir()
	writeCredential(t, filepath.Join(base, "secrets"), CredentialFile, `{not json`)

	_, err := ImportAllFromDesktop(base)
	if err == nil || !strings.Contains(err.Error(), "failed to parse credentials") {
		t.Fatalf("corrupt credentials should report a parse failure, got %v", err)
	}
}

// TestImportSkipsFilesNamedLikeDirectories confirms no panic when a directory name matches CredentialFile.
func TestImportSkipsFilesNamedLikeDirectories(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "secrets", CredentialFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportAllFromDesktop(base); err == nil || !strings.Contains(err.Error(), "no desktop credentials found") {
		t.Fatalf("should be \"not found\", got %v", err)
	}
}

func TestAccountFromCredentialsNil(t *testing.T) {
	if _, err := AccountFromCredentials(nil, "desktop"); err == nil ||
		!strings.Contains(err.Error(), "credentials are empty") {
		t.Fatalf("nil credentials should error, got %v", err)
	}
}

func TestAccountFromAPIKeyValidation(t *testing.T) {
	cases := []struct {
		name string
		key  string
		want string
	}{
		{"empty", "", "must not be empty"},
		{"whitespace", "   ", "must not be empty"},
		{"too long", strings.Repeat("k", 513), "invalid API key format"},
		{"has space", "sk-a b", "invalid API key format"},
		{"has newline", "sk-a\nb", "invalid API key format"},
		{"has tab", "sk-a\tb", "invalid API key format"},
	}
	for _, c := range cases {
		_, err := AccountFromAPIKey(c.key, "u", "manual", false)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err=%v, want to contain %q", c.name, err, c.want)
		}
	}

	// 512 bytes is exactly the cap and should pass.
	if _, err := AccountFromAPIKey(strings.Repeat("k", 512), "", "", false); err != nil {
		t.Fatalf("a 512-byte Key should be valid, got %v", err)
	}

	acct, err := AccountFromAPIKey("  sk-ok  ", "", "", true)
	if err != nil {
		t.Fatalf("AccountFromAPIKey: %v", err)
	}
	if acct.APIKey != "sk-ok" {
		t.Fatalf("Key not trimmed: %q", acct.APIKey)
	}
	if acct.Source != "manual" {
		t.Fatalf("empty source should fall back to manual, got %q", acct.Source)
	}
	if acct.Group != "default" || !acct.Enabled || acct.Status != "unknown" {
		t.Fatalf("bad default fields: %+v", acct)
	}
	if !acct.IsPro {
		t.Fatal("isPro not passed through")
	}
	if acct.Name != "DeepAI "+model.ShortHash("sk-ok") {
		t.Fatalf("without a username a fallback name should be generated, got %q", acct.Name)
	}
	if acct.ID == "" {
		t.Fatal("ID must not be empty")
	}
	// ID must be 8 random bytes as hex (16 chars).
	if len(acct.ID) != 16 || strings.Trim(acct.ID, "0123456789abcdef") != "" {
		t.Fatalf("ID = %q, want 16 lowercase hex chars", acct.ID)
	}
}

func TestAccountFromRegistration(t *testing.T) {
	r := model.Registration{
		Email:          "  bob@example.com  ",
		Password:       "pw",
		APIKey:         "sk-reg",
		SessionID:      "sess",
		CSRFToken:      "csrf",
		UserPK:         99,
		Plan:           "PRO",
		EmailVerified:  true,
		Group:          "  g2  ",
		Proxy:          " http://p:8080 ",
		Fingerprint:    " fp ",
		MachineID:      " machine ",
		UserAgent:      " UA ",
		AcceptLanguage: " en-US ",
		SecCHUA:        " chromium ",
		Platform:       " win ",
	}

	acct, err := AccountFromRegistration(r)
	if err != nil {
		t.Fatalf("AccountFromRegistration: %v", err)
	}
	if acct.Email != "bob@example.com" || acct.Username != "bob@example.com" {
		t.Fatalf("Email/Username not normalized: %+v", acct)
	}
	if acct.Name != "bob@example.com" {
		t.Fatalf("without username Name should take Email, got %q", acct.Name)
	}
	if !acct.IsPro {
		t.Fatal("Plan=PRO should set isPro")
	}
	if acct.Group != "g2" || acct.Proxy != "http://p:8080" || acct.Fingerprint != "fp" ||
		acct.MachineID != "machine" || acct.UserAgent != "UA" ||
		acct.AcceptLanguage != "en-US" || acct.SecCHUA != "chromium" || acct.Platform != "win" {
		t.Fatalf("registration fields not trimmed/stored: %+v", acct)
	}
	if acct.Password != "pw" || acct.WebSessionID != "sess" || acct.CSRFToken != "csrf" || acct.UserPK != 99 {
		t.Fatalf("web session fields lost: %+v", acct)
	}
	if !acct.EmailVerified || acct.Plan != "PRO" {
		t.Fatalf("verification state/plan lost: %+v", acct)
	}
	if acct.Source != "register" {
		t.Fatalf("empty Source should fall back to register, got %q", acct.Source)
	}
	if acct.RegisteredAt == 0 || acct.LastVerified == 0 {
		t.Fatalf("timestamps not written: %+v", acct)
	}

	// An explicit Source takes priority.
	r.Source = "oauth"
	if acct, _ := AccountFromRegistration(r); acct.Source != "oauth" {
		t.Fatalf("Source = %q, want oauth", acct.Source)
	}
}

func TestAccountFromRegistrationEmptyGroup(t *testing.T) {
	acct, err := AccountFromRegistration(model.Registration{APIKey: "sk-1", Username: "u"})
	if err != nil {
		t.Fatalf("AccountFromRegistration: %v", err)
	}
	if acct.Group != "default" {
		t.Fatalf("empty group should normalize to default, got %q", acct.Group)
	}
	if acct.Name != "u" {
		t.Fatalf("Name = %q, want u", acct.Name)
	}
	if acct.IsPro {
		t.Fatal("empty Plan should not set isPro")
	}
}

func TestNormalizeGroup(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "default"},
		{"   ", "default"},
		{" g2 ", "g2"},
		{"default", "default"},
	}
	for _, c := range cases {
		if got := normalizeGroup(c.in); got != c.want {
			t.Errorf("normalizeGroup(%q)=%q, want %q", c.in, got, c.want)
		}
	}
}

func TestEnvAccount(t *testing.T) {
	t.Setenv("DEEPAI_API_KEY", "")
	if got := EnvAccount(); got != nil {
		t.Fatalf("should return nil when the env var is unset, got %+v", got)
	}

	t.Setenv("DEEPAI_API_KEY", "  sk-env  ")
	t.Setenv("DEEPAI_API_KEY_NAME", "  env-account  ")
	acct := EnvAccount()
	if acct == nil {
		t.Fatal("a valid Key should return an account")
	}
	if acct.APIKey != "sk-env" || acct.Source != "env" || acct.Name != "env-account" {
		t.Fatalf("bad env account fields: %+v", acct)
	}

	// An invalid Key (with a space) should silently return nil and not block gateway startup.
	t.Setenv("DEEPAI_API_KEY", "sk-with space")
	if got := EnvAccount(); got != nil {
		t.Fatalf("invalid Key should return nil, got %+v", got)
	}
}

// Moved from internal/deepai: both cases assert "constructor" behavior,
// unrelated to the HTTP client, so the tests follow the code.

func TestRegistrationCarriesMachineID(t *testing.T) {
	acct, err := AccountFromRegistration(model.Registration{
		APIKey:    "sk-abc",
		Email:     "a@b.com",
		MachineID: "dddddddd-4444-4444-8444-444444444444",
	})
	if err != nil {
		t.Fatalf("AccountFromRegistration: %v", err)
	}
	if acct.MachineID != "dddddddd-4444-4444-8444-444444444444" {
		t.Fatalf("machine fingerprint from registration info lost: %q", acct.MachineID)
	}
	// Leading and trailing whitespace should be trimmed.
	acct2, err := AccountFromRegistration(model.Registration{
		APIKey: "sk-abc", Email: "a@b.com", MachineID: "  eeee  ",
	})
	if err != nil {
		t.Fatal(err)
	}
	if acct2.MachineID != "eeee" {
		t.Fatalf("machine fingerprint not trimmed: %q", acct2.MachineID)
	}
}

func TestAccountFromCredentialsPropagatesInvalidKey(t *testing.T) {
	_, err := AccountFromCredentials(&model.Credentials{APIKey: "bad key"}, "desktop")
	if err == nil || !strings.Contains(err.Error(), "invalid API key format") {
		t.Fatalf("invalid Key should propagate a validation error, got %v", err)
	}

	acct, err := AccountFromCredentials(&model.Credentials{APIKey: "sk-x", Username: "u", IsPro: true}, "")
	if err != nil {
		t.Fatalf("AccountFromCredentials: %v", err)
	}
	if acct.Source != "manual" {
		t.Fatalf("empty source should fall back to manual, got %q", acct.Source)
	}
	if acct.Name != "u" || !acct.IsPro {
		t.Fatalf("fields lost: %+v", acct)
	}
}

// TestHomeDirFallback covers the fallback order when the home directory is unavailable.
func TestHomeDirFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		// On Windows os.UserHomeDir reads USERPROFILE; it only fails when both are cleared.
		t.Setenv("USERPROFILE", "")
		t.Setenv("HOMEDRIVE", "")
		t.Setenv("HOMEPATH", "")
	} else {
		t.Setenv("HOME", "")
	}
	// Whether or not a real home directory is obtained, returning an empty string is not allowed.
	if got := homeDir(); got == "" {
		t.Fatal("HomeDir must not be an empty string")
	}
}

// TestImportCredentialFileReadError covers "path exists but is unreadable".
func TestImportCredentialFileReadError(t *testing.T) {
	dir := t.TempDir()
	if _, err := importCredentialFile(dir); err == nil ||
		!strings.Contains(err.Error(), "failed to read credentials") {
		t.Fatalf("a directory as a credential file should report a read failure, got %v", err)
	}
	if _, err := importCredentialFile(dir + string(os.PathSeparator) + "missing.bin"); err == nil {
		t.Fatal("a nonexistent file should error")
	}
}

// Desktop directory detection cases moved in with homeDir / desktopBaseDirs / desktopSecretDirs.
func TestHomeDirIsNonEmpty(t *testing.T) {
	if got := homeDir(); got == "" {
		t.Fatal("HomeDir must never return an empty string (a fallback must exist)")
	}
}

func TestDesktopBaseDirsExplicit(t *testing.T) {
	got := desktopBaseDirs("/tmp/explicit-home")
	if len(got) != 1 || got[0] != "/tmp/explicit-home" {
		t.Fatalf("an explicit path should return a single element as-is, got %v", got)
	}
}

// TestDesktopBaseDirsFromEnv covers both candidate env vars and verifies dedup.

func TestDesktopBaseDirsFromEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("T3CODE_HOME", dir)
	t.Setenv("DEEPAI_CODE_HOME", "  "+dir+"  ") // same value (with whitespace) should be deduped

	got := desktopBaseDirs("")
	if len(got) != 2 {
		t.Fatalf("want [envDir, ~/.deepai-code], got %v", got)
	}
	if got[0] != dir {
		t.Fatalf("first candidate should come from T3CODE_HOME and be trimmed, got %q", got[0])
	}
	if !strings.HasSuffix(got[1], filepath.Join(".deepai-code")) {
		t.Fatalf("last candidate should be ~/.deepai-code, got %q", got[1])
	}

	// With the env vars cleared only the home directory candidate remains.
	t.Setenv("T3CODE_HOME", "")
	t.Setenv("DEEPAI_CODE_HOME", "")
	if got := desktopBaseDirs(""); len(got) != 1 {
		t.Fatalf("with no env var there should be one candidate, got %v", got)
	}
}

// TestDesktopSecretDirsLayouts covers the four forms of "the user may point at any level".
func TestDesktopSecretDirsLayouts(t *testing.T) {
	base := t.TempDir()

	// 1) Pointing at baseDir: expands to three candidates (userdata/secrets, secrets, dev/secrets).
	got := desktopSecretDirs(base)
	want := []string{
		filepath.Join(base, "userdata", "secrets"),
		filepath.Join(base, "secrets"),
		filepath.Join(base, "dev", "secrets"),
	}
	if len(got) != len(want) {
		t.Fatalf("baseDir expansion = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("baseDir expansion[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// 2) Pointing directly at a credential file: falls back to its directory.
	file := filepath.Join(base, CredentialFile)
	if err := os.WriteFile(file, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := desktopSecretDirs(file); len(got) != 1 || got[0] != base {
		t.Fatalf("a credential file should fall back to its directory, got %v", got)
	}

	// 3) Pointing at a nonexistent path: still expands three candidates (the caller Stats itself).
	missing := filepath.Join(base, "nope")
	if got := desktopSecretDirs(missing); len(got) != 3 {
		t.Fatalf("a nonexistent path should still expand candidates, got %v", got)
	}

	// 4) Empty string: reuse DesktopBaseDirs detection results.
	t.Setenv("T3CODE_HOME", base)
	t.Setenv("DEEPAI_CODE_HOME", "")
	got = desktopSecretDirs("")
	if len(got) != 6 { // 3 for base + 3 for ~/.deepai-code
		t.Fatalf("empty-string detection should give 6 candidates, got %v", got)
	}
}

func TestDedupeNormalizesCaseAndClean(t *testing.T) {
	// Case-insensitive on Windows, cleaner only does path.Clean on Linux;
	// dedupe compares lowercased, so both platforms should keep only one copy.
	got := dedupe([]string{"/a/b", "/a/b/", "/A/B", "/a//b", "/a/c"})
	if len(got) != 2 {
		t.Fatalf("dedupe result = %v, want 2 entries", got)
	}
	if got[0] != "/a/b" {
		t.Fatalf("dedupe should keep the first original value, got %q", got[0])
	}
	if got := dedupe(nil); len(got) != 0 {
		t.Fatalf("nil input should return an empty slice, got %v", got)
	}
}
