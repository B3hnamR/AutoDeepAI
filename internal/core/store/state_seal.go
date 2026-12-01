package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// State file envelope.
//
// The state file holds upstream API keys, console account passwords, and gateway keys; file mode 0600 only
// works on Unix (os.WriteFile on Windows sets no ACL), so optional whole-file encryption is supported:
//
//	v1 (legacy format, bare JSON)  {"accounts":[...],...}
//	v2 (encrypted format)          {"v":2,"alg":"aes-256-gcm","nonce":"...","ct":"..."}
//
// When v1 is read and a master key is configured, the next Save upgrades to v2; with no master key
// configured, v1 is left untouched (existing deployments keep working).
const (
	sealVersion = 2
	sealAlg     = "aes-256-gcm"

	// EnvMasterKey is the env var name holding the state-file encryption master key.
	EnvMasterKey = "AUTODEEP_MASTER_KEY"

	aes256KeyLen = 32
)

// Errors returned by the envelope layer.
var (
	// ErrKeyRequired means the file is encrypted but no master key was provided.
	ErrKeyRequired = errors.New("state file is encrypted but " + EnvMasterKey + " is not set")
	// ErrKeyMismatch means the master key does not match (GCM verification failed after decryption).
	ErrKeyMismatch = errors.New("master key mismatch: cannot decrypt state file")
)

// sealEnvelope is the outer structure of an encrypted state file.
type sealEnvelope struct {
	V     int    `json:"v"`
	Alg   string `json:"alg"`
	Nonce string `json:"nonce"`
	CT    string `json:"ct"`
}

// ParseMasterKey parses a master key: 64-char hex or 44-char base64, must decode to 32 bytes.
func ParseMasterKey(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if key, err := hex.DecodeString(raw); err == nil && len(key) == aes256KeyLen {
		return key, nil
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
	} {
		if key, err := enc.DecodeString(raw); err == nil && len(key) == aes256KeyLen {
			return key, nil
		}
	}
	return nil, fmt.Errorf("%s must be 32 bytes (64-char hex or base64); generate one with openssl rand -hex 32", EnvMasterKey)
}

// MasterKeyFromEnv reads the master key from the env var (nil when unset).
func MasterKeyFromEnv() ([]byte, error) {
	return ParseMasterKey(os.Getenv(EnvMasterKey))
}

// isEnvelope reports whether raw file content is an encrypted envelope.
func isEnvelope(raw []byte) bool {
	var probe sealEnvelope
	if json.Unmarshal(raw, &probe) != nil {
		return false
	}
	return probe.V == sealVersion && probe.Alg != ""
}

// seal encrypts the plaintext state (indented format so the outer structure is human-checkable).
func seal(key, plain []byte) ([]byte, error) {
	return sealWithIndent(key, plain, true)
}

// sealLine encrypts one log line, producing a **single-line** envelope.
//
// Logs are JSONL: the reader splits on \n. The indented seal format would split one record across
// multiple lines and decodeLine could never parse it again (seen as "logs vanish after restart once encryption is on").
// So log lines must use compact serialization.
func sealLine(key, plain []byte) ([]byte, error) {
	return sealWithIndent(key, plain, false)
}

func sealWithIndent(key, plain []byte, indent bool) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("failed to generate random nonce: %w", err)
	}
	ct := gcm.Seal(nil, nonce, plain, nil)
	env := sealEnvelope{
		V:     sealVersion,
		Alg:   sealAlg,
		Nonce: base64.StdEncoding.EncodeToString(nonce),
		CT:    base64.StdEncoding.EncodeToString(ct),
	}
	if indent {
		return json.MarshalIndent(env, "", "  ")
	}
	return json.Marshal(env)
}

// unseal decrypts state file content.
//
// encrypted reports that the file was in encrypted format; plain holds the plaintext bytes.
// Plaintext (v1) files are returned as-is.
func unseal(key, raw []byte) (plain []byte, encrypted bool, err error) {
	if !isEnvelope(raw) {
		return raw, false, nil
	}
	if len(key) == 0 {
		return nil, true, ErrKeyRequired
	}
	var env sealEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, true, fmt.Errorf("failed to parse state file envelope: %w", err)
	}
	if env.Alg != sealAlg {
		return nil, true, fmt.Errorf("unsupported encryption algorithm %q (expected %q)", env.Alg, sealAlg)
	}
	nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil {
		return nil, true, fmt.Errorf("failed to decode nonce: %w", err)
	}
	ct, err := base64.StdEncoding.DecodeString(env.CT)
	if err != nil {
		return nil, true, fmt.Errorf("failed to decode ciphertext: %w", err)
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, true, err
	}
	if len(nonce) != gcm.NonceSize() {
		return nil, true, fmt.Errorf("nonce length %d, expected %d", len(nonce), gcm.NonceSize())
	}
	opened, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		// A GCM verification failure is almost always a wrong key; surface an actionable error instead of the raw one.
		return nil, true, ErrKeyMismatch
	}
	return opened, true, nil
}

// MasterKeyFingerprint returns a short fingerprint of the master key (first 4 sha256 bytes, 8 hex chars).
//
// Used in startup logs and -seal output so the user can confirm which key is in use,
// without writing the key itself to logs. Returns empty when no master key is configured.
func (s *Store) MasterKeyFingerprint() string {
	if len(s.masterKey) == 0 {
		return ""
	}
	sum := sha256.Sum256(s.masterKey)
	return hex.EncodeToString(sum[:4])
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != aes256KeyLen {
		return nil, fmt.Errorf("master key length %d, expected %d", len(key), aes256KeyLen)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
