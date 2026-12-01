package deepai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestProofConfigFromEnvModes locks in parsing and downgrade of the three modes.
//
// Upstream does not validate this header now, so "sending wrong" is more dangerous than "not sending": unknown modes must normalize to off,
// and helper without a path must also normalize to off rather than sending plausible-looking garbage.
func TestProofConfigFromEnvModes(t *testing.T) {
	cases := []struct {
		mode, helper string
		wantMode     string
	}{
		{"", "", ProofModeOff},
		{"off", "/x", ProofModeOff},
		{"random", "", ProofModeRandom},
		{"helper", "/usr/local/bin/resource-monitor", ProofModeHelper},
		{"helper", "", ProofModeOff},     // missing path -> off
		{"HELPER", "", ProofModeOff},     // case normalized
		{"random ", "", ProofModeRandom}, // whitespace trimmed
		{"bogus", "", ProofModeOff},      // unknown -> off
	}
	for _, c := range cases {
		t.Setenv("DEEPAI_PROOF", c.mode)
		t.Setenv("DEEPAI_PROOF_HELPER", c.helper)
		got := ProofConfigFromEnv().normalize()
		if got.Mode != c.wantMode {
			t.Fatalf("mode=%q helper=%q -> %q, want %q", c.mode, c.helper, got.Mode, c.wantMode)
		}
	}
}

// TestProofOffOmitsHeader is the default: no header in off mode (as before v0.1.29).
func TestProofOffOmitsHeader(t *testing.T) {
	var got http.Header
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	c.Proof = ProofConfig{Mode: ProofModeOff}

	if _, err := c.OpenModel(context.Background(), &Account{APIKey: "k"}, PathChat, []byte(`{"model":"x"}`), ""); err != nil {
		t.Fatalf("OpenModel: %v", err)
	}
	if v, ok := got[HeaderProof]; ok {
		t.Fatalf("off mode should not send %s, got %v", HeaderProof, v)
	}
}

// TestProofCallOmitsHeaderWithoutCheckIn locks in the desktop 0.3.53 semantics:
// before a valid check-in nonce is received, model calls must omit X-DeepAI-Code-Proof (no empty n),
// while the first /theos check-in may still send n="".
func TestProofCallOmitsHeaderWithoutCheckIn(t *testing.T) {
	var got http.Header
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"1.00000","lane_version":8}`)
	})
	c.Proof = ProofConfig{Mode: ProofModeRandom}
	acct := &Account{APIKey: "k-no-checkin"}

	// Before check-in: model calls must omit the Proof header.
	if _, err := c.OpenModel(context.Background(), acct, PathChat, []byte(`{"model":"x"}`), ""); err != nil {
		t.Fatalf("OpenModel: %v", err)
	}
	if v, ok := got[HeaderProof]; ok {
		t.Fatalf("no check-in nonce should make model calls omit %s, got %v", HeaderProof, v)
	}

	// The first /theos check-in allows n="": random mode still sends the Proof header.
	if _, err := c.Theos(context.Background(), acct); err != nil {
		t.Fatalf("Theos: %v", err)
	}
	if v := got.Get(HeaderProof); !proofValuePattern.MatchString(v) {
		t.Fatalf("the first /theos check-in should send %s, got %q", HeaderProof, v)
	}
}

// TestProofCallUsesLatestCheckInNonce verifies call tags use the latest checkIn.nonce from /theos,
// not the one-cycle-lagging ackedNonce (runs on Windows and Linux).
func TestProofCallUsesLatestCheckInNonce(t *testing.T) {
	const (
		nonce1 = "11111111111111111111111111111111"
		nonce2 = "22222222222222222222222222222222"
	)
	theosCalls := 0
	var gotCallProof string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, PathTheos) {
			theosCalls++
			n := nonce1
			if theosCalls >= 2 {
				n = nonce2
			}
			_, _ = io.WriteString(w, `{"enabled":true,"lane_version":8,"check_in":{"nonce":"`+n+`","seconds":600}}`)
			return
		}
		gotCallProof = r.Header.Get(HeaderProof)
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	c.Proof = ProofConfig{Mode: ProofModeRandom}
	acct := &Account{APIKey: "k-latest"}

	// The 1st /theos gets nonce1 (not echoed yet, ackedNonce still empty).
	if _, err := c.Theos(context.Background(), acct); err != nil {
		t.Fatalf("Theos #1: %v", err)
	}
	if got := latestCheckInNonce(c, acct); got != nonce1 {
		t.Fatalf("latestCheckInNonce after first /theos = %q, want %q", got, nonce1)
	}
	if _, err := c.OpenModel(context.Background(), acct, PathChat, []byte(`{"model":"x"}`), ""); err != nil {
		t.Fatalf("OpenModel #1: %v", err)
	}
	if !proofValuePattern.MatchString(gotCallProof) {
		t.Fatalf("after nonce1 a model call should send %s, got %q", HeaderProof, gotCallProof)
	}

	// The 2nd /theos echoes nonce1 and gets new nonce2: latestCheckInNonce must advance to nonce2.
	if _, err := c.Theos(context.Background(), acct); err != nil {
		t.Fatalf("Theos #2: %v", err)
	}
	if got := latestCheckInNonce(c, acct); got != nonce2 {
		t.Fatalf("latestCheckInNonce after second /theos = %q, want latest %q (not old ackedNonce)", got, nonce2)
	}
}

// TestProofRandomSendsHex aligns the protocol surface: after getting a check-in nonce, random mode sends 32 hex chars (valid range 24–64).
func TestProofRandomSendsHex(t *testing.T) {
	var got http.Header
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	c.Proof = ProofConfig{Mode: ProofModeRandom}
	acct := &Account{APIKey: "k"}
	c.captureCheckIn(acct, []byte(`{"check_in":{"nonce":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","seconds":600}}`))

	if _, err := c.OpenModel(context.Background(), acct, PathChat, []byte(`{"model":"x"}`), ""); err != nil {
		t.Fatalf("OpenModel: %v", err)
	}
	v := got.Get(HeaderProof)
	if !proofValuePattern.MatchString(v) {
		t.Fatalf("%s = %q, want 24–64 lowercase hex chars", HeaderProof, v)
	}

	// Two calls must not return the same value (otherwise it is a constant, not random).
	_, _ = c.OpenModel(context.Background(), acct, PathChat, []byte(`{"model":"x"}`), "")
	if again := got.Get(HeaderProof); again == v {
		t.Fatalf("two random values identical: %q", v)
	}
}

// --- Cross-platform fake resource-monitor binary (runs on Windows / Linux / macOS, zero skips) ---

type fakeHelperConfig struct {
	Mode      string `json:"mode"`       // loop | once | eof_no_nl | hang
	Out       string `json:"out"`        // per-line reply content
	InputFile string `json:"input_file"` // records the most recent request line
	PIDFile   string `json:"pid_file"`   // append a PID line per process start, to verify resident reuse / restart
}

const fakeHelperSrc = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"time"
)

type cfg struct {
	Mode      string ` + "`json:\"mode\"`" + `
	Out       string ` + "`json:\"out\"`" + `
	InputFile string ` + "`json:\"input_file\"`" + `
	PIDFile   string ` + "`json:\"pid_file\"`" + `
}

func main() {
	if len(os.Args) < 2 || os.Args[1] != "--attest" {
		os.Exit(2)
	}
	exe, err := os.Executable()
	if err != nil {
		os.Exit(3)
	}
	raw, err := os.ReadFile(exe + ".cfg")
	if err != nil {
		os.Exit(4)
	}
	var c cfg
	if err := json.Unmarshal(raw, &c); err != nil {
		os.Exit(5)
	}
	if c.PIDFile != "" {
		f, err := os.OpenFile(c.PIDFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Close()
		}
	}
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		line := sc.Text()
		if c.InputFile != "" {
			_ = os.WriteFile(c.InputFile, []byte(line), 0o600)
		}
		switch c.Mode {
		case "hang":
			time.Sleep(30 * time.Second)
			return
		case "eof_no_nl":
			_, _ = os.Stdout.WriteString(c.Out)
			return
		case "once":
			_, _ = fmt.Fprintln(os.Stdout, c.Out)
			return
		default:
			_, _ = fmt.Fprintln(os.Stdout, c.Out)
		}
	}
}
`

var (
	fakeHelperOnce sync.Once
	fakeHelperDir  string
	fakeHelperBin  string
	fakeHelperErr  error
)

func ensureFakeHelperBin(t *testing.T) string {
	t.Helper()
	fakeHelperOnce.Do(func() {
		dir, err := os.MkdirTemp("", "deepai-fake-proof-*")
		if err != nil {
			fakeHelperErr = err
			return
		}
		fakeHelperDir = dir
		srcPath := filepath.Join(dir, "main.go")
		if err := os.WriteFile(srcPath, []byte(fakeHelperSrc), 0o600); err != nil {
			fakeHelperErr = err
			return
		}
		ext := ""
		if runtime.GOOS == "windows" {
			ext = ".exe"
		}
		binPath := filepath.Join(dir, "fake-helper"+ext)
		cmd := exec.Command("go", "build", "-o", binPath, srcPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			fakeHelperErr = &HTTPError{Op: "compile fake helper", Body: out}
			return
		}
		fakeHelperBin = binPath
	})
	if fakeHelperErr != nil {
		t.Fatalf("failed to compile test helper: %v", fakeHelperErr)
	}
	return fakeHelperBin
}

func cleanupProofTestHelpers() {
	CloseProofHelpers()
	if fakeHelperDir != "" {
		_ = os.RemoveAll(fakeHelperDir)
	}
}

// writeHelperWithConfig copies the compiled cross-platform test helper to a separate temp dir and writes config.
func writeHelperWithConfig(t *testing.T, mode, out string) (helperPath, inputFile, pidFile string) {
	t.Helper()
	base := ensureFakeHelperBin(t)
	dir := t.TempDir()
	// LIFO: make sure children are killed and reclaimed first so t.TempDir cleanup does not hit file locks on Windows.
	t.Cleanup(CloseProofHelpers)

	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	helperPath = filepath.Join(dir, "fake-helper"+ext)
	data, err := os.ReadFile(base)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(helperPath, data, 0o700); err != nil {
		t.Fatal(err)
	}
	inputFile = filepath.Join(dir, "input.json")
	pidFile = filepath.Join(dir, "pids.txt")
	cfgRaw, err := json.Marshal(fakeHelperConfig{
		Mode:      mode,
		Out:       out,
		InputFile: inputFile,
		PIDFile:   pidFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(helperPath+".cfg", cfgRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	return helperPath, inputFile, pidFile
}

func writeHelper(t *testing.T, out string) string {
	t.Helper()
	p, _, _ := writeHelperWithConfig(t, "loop", out)
	return p
}

func readPIDLines(t *testing.T, pidFile string) []string {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("failed to read PID log: %v", err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// TestProofHelperUsesOutput verifies helper mode: feed the latest check-in nonce and body digest to the helper and use its output.
func TestProofHelperUsesOutput(t *testing.T) {
	const (
		nonce1 = "11111111111111111111111111111111"
		nonce2 = "22222222222222222222222222222222"
	)
	helper, inputFile, _ := writeHelperWithConfig(t, "loop", "1383b80e3ea1b91f0dd76d74")
	theosCalls := 0
	var got http.Header
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		if strings.HasSuffix(r.URL.Path, PathTheos) {
			theosCalls++
			n := nonce1
			if theosCalls >= 2 {
				n = nonce2
			}
			_, _ = io.WriteString(w, `{"enabled":true,"lane_version":8,"check_in":{"nonce":"`+n+`","seconds":600}}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	c.Proof = ProofConfig{Mode: ProofModeHelper, Helper: helper}
	acct := &Account{APIKey: "k"}

	// Two /theos in a row: the 2nd echoes nonce1 and receives new nonce2.
	if _, err := c.Theos(context.Background(), acct); err != nil {
		t.Fatalf("Theos #1: %v", err)
	}
	if _, err := c.Theos(context.Background(), acct); err != nil {
		t.Fatalf("Theos #2: %v", err)
	}

	if _, err := c.OpenModel(context.Background(), acct, PathChat, []byte(`{"model":"x"}`), ""); err != nil {
		t.Fatalf("OpenModel: %v", err)
	}
	if v := got.Get(HeaderProof); v != "1383b80e3ea1b91f0dd76d74" {
		t.Fatalf("%s = %q, want the helper output", HeaderProof, v)
	}

	// The input must be the call-tag shape: {n=latest nonce2, b=sha256(body)}.
	raw, err := os.ReadFile(inputFile)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, `"n":"`+nonce2+`"`) {
		t.Fatalf("helper received n should be the latest checkIn.nonce %s: %s", nonce2, text)
	}
	if want := sha256Hex([]byte(`{"model":"x"}`)); !strings.Contains(text, `"b":"`+want+`"`) {
		t.Fatalf("helper input missing sha256(body) %s: %s", want, text)
	}
}

// TestProofHelperReusesPersistentProcess verifies the resident JSONL child reuses the same PID across calls,
// and after CloseProofHelpers a later call lazily restarts a new process.
func TestProofHelperReusesPersistentProcess(t *testing.T) {
	helper, _, pidFile := writeHelperWithConfig(t, "loop", "1383b80e3ea1b91f0dd76d74")
	for i := 0; i < 3; i++ {
		got := runProofHelper(helper, map[string]any{"n": "n1", "b": sha256Hex([]byte{byte(i)})})
		if got != "1383b80e3ea1b91f0dd76d74" {
			t.Fatalf("call %d returned %q", i+1, got)
		}
	}
	pids := readPIDLines(t, pidFile)
	if len(pids) != 1 {
		t.Fatalf("resident helper should start only once, actually started %d times: %v", len(pids), pids)
	}

	// After closing, call once more: it should lazily start a new child.
	CloseProofHelpers()
	if got := runProofHelper(helper, map[string]any{"n": "n2", "b": "00"}); got != "1383b80e3ea1b91f0dd76d74" {
		t.Fatalf("lazy restart after CloseProofHelpers returned %q", got)
	}
	pids = readPIDLines(t, pidFile)
	if len(pids) != 2 {
		t.Fatalf("after reclaiming, another call should bring the start count to 2, got %d: %v", len(pids), pids)
	}
}

// TestProofHelperRespawnsAfterExit verifies the helper auto-restarts after exit (including one-shot no-newline output) without dropping a call.
func TestProofHelperRespawnsAfterExit(t *testing.T) {
	for _, mode := range []string{"once", "eof_no_nl"} {
		t.Run(mode, func(t *testing.T) {
			helper, _, pidFile := writeHelperWithConfig(t, mode, "abcdefabcdefabcdefabcdef")
			if got := runProofHelper(helper, map[string]any{"n": "1"}); got != "abcdefabcdefabcdefabcdef" {
				t.Fatalf("call 1 = %q", got)
			}
			if got := runProofHelper(helper, map[string]any{"n": "2"}); got != "abcdefabcdefabcdefabcdef" {
				t.Fatalf("call 2 (auto restart) = %q", got)
			}
			pids := readPIDLines(t, pidFile)
			if len(pids) != 2 {
				t.Fatalf("restart should give 2 processes, got %v", pids)
			}
		})
	}
}

// TestProofHelperTimeoutKillsAndOmitsHeader verifies a stuck helper is killed past the timeout and the header omitted.
func TestProofHelperTimeoutKillsAndOmitsHeader(t *testing.T) {
	helper, _, _ := writeHelperWithConfig(t, "hang", "abcdefabcdefabcdefabcdef")
	start := time.Now()
	got := runProofHelperWithTimeout(helper, map[string]any{"n": "hang"}, 150*time.Millisecond)
	elapsed := time.Since(start)
	if got != "" {
		t.Fatalf("timeout should return an empty string (omit header), got %q", got)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("killing on timeout took too long: %v", elapsed)
	}
}

// TestProofHelperFailuresOmitHeader locks in "omit the header when the helper is unavailable".
//
// All three desktop failure semantics (missing file / timeout / non-conforming output) must degrade to "no header",
// never crashing the inference request itself due to a proof failure.
func TestProofHelperFailuresOmitHeader(t *testing.T) {
	cases := []struct {
		name   string
		helper string
	}{
		{"helper missing", filepath.Join(t.TempDir(), "missing")},
		{"output not hex", writeHelper(t, "not-a-hex-value")},
		{"output too short", writeHelper(t, "abc")},
		{"relative path", "fake-helper"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got http.Header
			cli, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Clone()
				_, _ = io.WriteString(w, `{"ok":true}`)
			})
			cli.Proof = ProofConfig{Mode: ProofModeHelper, Helper: c.helper}
			acct := &Account{APIKey: "k"}
			// Pre-seed a valid check-in nonce so the helper execution failure path is actually hit instead of an early omission for empty nonce.
			cli.captureCheckIn(acct, []byte(`{"check_in":{"nonce":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","seconds":600}}`))
			if _, err := cli.OpenModel(context.Background(), acct, PathChat, []byte(`{"model":"x"}`), ""); err != nil {
				t.Fatalf("OpenModel should not error due to a proof failure: %v", err)
			}
			if v, ok := got[HeaderProof]; ok {
				t.Fatalf("should omit %s, got %v", HeaderProof, v)
			}
		})
	}
}

// TestProofOnCheckIn verifies /theos also carries a proof, with the check-in proof shape.
func TestProofOnCheckIn(t *testing.T) {
	helper, inputFile, _ := writeHelperWithConfig(t, "loop", "abcdefabcdefabcdefabcdef")
	var got http.Header
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"1.00000","lane_version":8}`)
	})
	c.Proof = ProofConfig{Mode: ProofModeHelper, Helper: helper}
	if _, err := c.Theos(context.Background(), &Account{APIKey: "sk-x"}); err != nil {
		t.Fatalf("Theos: %v", err)
	}
	if v := got.Get(HeaderProof); v != "abcdefabcdefabcdefabcdef" {
		t.Fatalf("%s = %q", HeaderProof, v)
	}
	raw, err := os.ReadFile(inputFile)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	// Check-in proof fields: n / a=sha256(apiKey) / m / i / v
	for _, key := range []string{`"n":`, `"a":"`, `"m":`, `"i":`, `"v":"`} {
		if !strings.Contains(text, key) {
			t.Fatalf("check-in proof missing field %s: %s", key, text)
		}
	}
	if !strings.Contains(text, sha256Hex([]byte("sk-x"))) {
		t.Fatalf("check-in proof a should be sha256(apiKey): %s", text)
	}
}
