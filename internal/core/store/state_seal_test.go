package store

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"autodeepai/internal/core/model"
)

func testKey() []byte {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	return key
}

func TestParseMasterKey(t *testing.T) {
	key := testKey()

	if _, err := ParseMasterKey(""); err != nil {
		t.Fatalf("empty string should count as unset: %v", err)
	}
	if got, err := ParseMasterKey("   "); err != nil || got != nil {
		t.Fatalf("whitespace should count as unset: %v %v", got, err)
	}

	// 64-char hex
	hexKey := hex.EncodeToString(key)
	got, err := ParseMasterKey(hexKey)
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("hex parse failed: %v %x", err, got)
	}
	// both hex cases should be accepted
	if got, err := ParseMasterKey(strings.ToUpper(hexKey)); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("uppercase hex parse failed: %v", err)
	}
	// base64 variants
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
	} {
		s := enc.EncodeToString(key)
		if got, err := ParseMasterKey(s); err != nil || !bytes.Equal(got, key) {
			t.Fatalf("base64 (%v) parse failed: %v", enc, err)
		}
	}
	// surrounding whitespace should be trimmed (.env files often carry newlines)
	if got, err := ParseMasterKey(" " + hexKey + "\n"); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("master key with whitespace parse failed: %v", err)
	}

	// error cases
	for _, bad := range []string{"short", strings.Repeat("a", 63), hex.EncodeToString(make([]byte, 16))} {
		if _, err := ParseMasterKey(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestSealUnsealRoundTrip(t *testing.T) {
	key := testKey()
	plain := []byte(`{"accounts":[{"api_key":"sk-secret"}],"machine_id":"m"}`)

	sealed, err := seal(key, plain)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if bytes.Contains(sealed, []byte("sk-secret")) {
		t.Fatal("plaintext must not appear in the ciphertext")
	}
	if !isEnvelope(sealed) {
		t.Fatalf("output is not a valid envelope: %s", sealed)
	}
	var env sealEnvelope
	if err := json.Unmarshal(sealed, &env); err != nil {
		t.Fatalf("envelope is not valid JSON: %v", err)
	}
	if env.V != sealVersion || env.Alg != sealAlg {
		t.Fatalf("wrong envelope header: %#v", env)
	}

	got, encrypted, err := unseal(key, sealed)
	if err != nil {
		t.Fatalf("unseal: %v", err)
	}
	if !encrypted {
		t.Fatal("should report the file as encrypted")
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("round-trip mismatch:\n got=%s\nwant=%s", got, plain)
	}

	// Every encryption must use a different nonce (nonce reuse is fatal in GCM).
	again, _ := seal(key, plain)
	if bytes.Equal(sealed, again) {
		t.Fatal("two encryptions produced identical ciphertext (nonce not randomized)")
	}
}

func TestUnsealRejectsWrongKey(t *testing.T) {
	sealed, err := seal(testKey(), []byte(`{"a":1}`))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	wrong := make([]byte, 32)
	wrong[0] = 0xFF

	if _, _, err := unseal(wrong, sealed); !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("wrong key should return ErrKeyMismatch, got %v", err)
	}
}

func TestUnsealRequiresKey(t *testing.T) {
	sealed, err := seal(testKey(), []byte(`{"a":1}`))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if _, _, err := unseal(nil, sealed); !errors.Is(err, ErrKeyRequired) {
		t.Fatalf("missing key should return ErrKeyRequired, got %v", err)
	}
}

func TestUnsealPlainJSON(t *testing.T) {
	// v1 bare JSON must stay readable without errors.
	plain := []byte(`{"accounts":[],"settings":{}}`)
	got, encrypted, err := unseal(testKey(), plain)
	if err != nil {
		t.Fatalf("plaintext file should not error: %v", err)
	}
	if encrypted {
		t.Fatal("plaintext file should not be marked encrypted")
	}
	if !bytes.Equal(got, plain) {
		t.Fatal("plaintext content was altered")
	}
}

func TestUnsealTamperedCiphertext(t *testing.T) {
	key := testKey()
	sealed, err := seal(key, []byte(`{"a":1}`))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	var env sealEnvelope
	if err := json.Unmarshal(sealed, &env); err != nil {
		t.Fatal(err)
	}
	ct, _ := base64.StdEncoding.DecodeString(env.CT)
	ct[0] ^= 0xFF // flip one byte
	env.CT = base64.StdEncoding.EncodeToString(ct)
	tampered, _ := json.Marshal(env)

	if _, _, err := unseal(key, tampered); !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("tampered ciphertext should fail verification, got %v", err)
	}
}

func TestOpenWithKeyEncryptsOnSave(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	key := testKey()

	st, err := OpenWithKey(path, key)
	if err != nil {
		t.Fatalf("OpenWithKey: %v", err)
	}
	st.UpsertAccount(&model.Account{APIKey: "sk-do-not-leak", Enabled: true})
	st.AddKey("k", "")
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if !st.Encrypted() {
		t.Fatal("Encrypted() should be true")
	}

	// The plaintext key must not appear on disk.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("sk-do-not-leak")) {
		t.Fatalf("plaintext key found on disk:\n%s", raw)
	}
	if !isEnvelope(raw) {
		t.Fatalf("on-disk content is not an encrypted envelope:\n%s", raw)
	}

	// reopen works with the same key.
	back, err := OpenWithKey(path, key)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	if len(back.Accounts()) != 1 || back.Accounts()[0].APIKey != "sk-do-not-leak" {
		t.Fatalf("accounts not decrypted correctly: %#v", back.Accounts())
	}
	if !back.Encrypted() {
		t.Fatal("after reopen Encrypted() should be true")
	}
}

func TestOpenEncryptedWithoutKeyFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	key := testKey()

	st, err := OpenWithKey(path, key)
	if err != nil {
		t.Fatalf("OpenWithKey: %v", err)
	}
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Opening without a key: must error, not silently overwrite as empty state (that would wipe the pool).
	if _, err := OpenWithKey(path, nil); !errors.Is(err, ErrKeyRequired) {
		t.Fatalf("missing key should return ErrKeyRequired, got %v", err)
	}
	// A wrong key must also error.
	wrong := make([]byte, 32)
	wrong[1] = 9
	if _, err := OpenWithKey(path, wrong); !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("wrong key should return ErrKeyMismatch, got %v", err)
	}
	// The file must not be corrupted.
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("state file should not be lost: %v", err)
	}
}

func TestOpenMigratesPlaintextToEncrypted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	key := testKey()

	// First write a legacy-format state in plaintext.
	plain, err := OpenWithKey(path, nil)
	if err != nil {
		t.Fatalf("OpenWithKey(nil): %v", err)
	}
	plain.UpsertAccount(&model.Account{APIKey: "sk-legacy", Enabled: true})
	if err := plain.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	raw, _ := os.ReadFile(path)
	if isEnvelope(raw) {
		t.Fatal("should not encrypt when no key is configured")
	}

	// Then open with a key configured: reading works, and saving converts to encrypted format.
	st, err := OpenWithKey(path, key)
	if err != nil {
		t.Fatalf("migration read failed: %v", err)
	}
	if len(st.Accounts()) != 1 || st.Accounts()[0].APIKey != "sk-legacy" {
		t.Fatalf("accounts lost after migration: %#v", st.Accounts())
	}
	if st.Encrypted() {
		t.Fatal("Encrypted() should be false after reading a plaintext file (not yet rewritten)")
	}
	if err := st.Save(); err != nil {
		t.Fatalf("migration save: %v", err)
	}
	raw, _ = os.ReadFile(path)
	if !isEnvelope(raw) {
		t.Fatal("saving should migrate to encrypted format")
	}
}

func TestOpenFromEnvReadsMasterKey(t *testing.T) {
	t.Setenv(EnvMasterKey, hex.EncodeToString(testKey()))

	path := filepath.Join(t.TempDir(), "state.json")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	st.AddKey("k", "")
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	raw, _ := os.ReadFile(path)
	if !isEnvelope(raw) {
		t.Fatal("should encrypt when a master key env var is configured")
	}
}

func TestOpenRejectsBadMasterKeyEnv(t *testing.T) {
	t.Setenv(EnvMasterKey, "too-short")
	if _, err := Open(filepath.Join(t.TempDir(), "state.json")); err == nil {
		t.Fatal("an invalid master key should fail startup, not silently degrade to plaintext")
	}
}

func TestEncryptedFileHasNoKeyMaterial(t *testing.T) {
	// End to end: account passwords, upstream keys, and gateway keys must never appear as plaintext in the file.
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	st, err := OpenWithKey(path, testKey())
	if err != nil {
		t.Fatalf("OpenWithKey: %v", err)
	}
	st.UpsertAccount(&model.Account{
		APIKey: "sk-upstream-plaintext", Password: "hunter2-plaintext",
		Email: "a@b.com", Enabled: true,
	})
	st.AddKey("console", "")
	if err := st.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"sk-upstream-plaintext", "hunter2-plaintext", "a@b.com", "sk-"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("plaintext %q found in the encrypted file", secret)
		}
	}
}
