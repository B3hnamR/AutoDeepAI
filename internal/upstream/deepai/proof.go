package deepai

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"autodeepai/internal/platform/configenv"
	"autodeepai/internal/platform/logx"
)

// Generation of X-DeepAI-Code-Proof (the 6th X-DeepAI-Code-* header added in 0.3.52 / lane 8).
//
// The desktop (0.3.53 src/deepai/laneProof.ts) keeps a bundled native helper
// `t3-resource-monitor --attest` running, speaking serial JSONL over stdin/stdout
// (one request JSON line in exchange for one 24–64 char hex signature line; 5s
// timeout, and on abnormal exit or non-conforming output it omits the header and
// lazily restarts on the next request). Two input shapes:
//
//	check-in proof (/theos): {"n": the check-in nonce about to be echoed | "", "a": sha256(apiKey), "m": machine fingerprint,
//	                          "i": instance number, "v": app version}
//	call tag (model call):   {"n": the checkIn.nonce of the latest /theos, "b": sha256(request body)}
//	                         (omit the header when no valid check-in nonce is available)
//
// The gateway lacks that build key, so **whether it can produce a self-proof
// depends on whether ops placed the helper on this machine**. Hence three explicit
// modes (DEEPAI_PROOF) instead of quietly faking it:
//
//	off    don't send the header (historical behavior; measured 2026-11-25 upstream does not validate it, missing header still 200)
//	random send 32 random hex chars: only aligns the "protocol surface", claims no self-proof
//	helper call the resource-monitor pointed to by DEEPAI_PROOF_HELPER to produce a real self-proof;
//	       any failure (missing file / timeout / non-conforming output) **omits the header** — matching the
//	       desktop behavior of "omit when the helper is unavailable"
//
// Why list random separately: upstream does not validate it now, but "faking a
// plausible-looking self-proof" and "explicitly declaring that we are simulating the
// protocol surface" are two different things; writing the mode into an env var makes
// logs and docs line up.
const (
	ProofModeOff    = "off"
	ProofModeRandom = "random"
	ProofModeHelper = "helper"
)

// proofTimeout is the per-call budget for the helper.
//
// The desktop also uses 5s (timeout kills the child and omits the header); aligned
// here, and a budget is **required**: this is an inter-process call on the inference hot path.
const proofTimeout = 5 * time.Second

// proofValuePattern is the upstream-accepted hex length range (24–64).
var proofValuePattern = regexp.MustCompile(`^[0-9a-f]{24,64}$`)

// ProofConfig decides whether and how the gateway generates X-DeepAI-Code-Proof.
type ProofConfig struct {
	Mode   string // off | random | helper (empty equals off)
	Helper string // binary path when Mode=helper
}

// ProofConfigFromEnv reads DEEPAI_PROOF / DEEPAI_PROOF_HELPER.
func ProofConfigFromEnv() ProofConfig {
	return ProofConfig{
		Mode:   strings.ToLower(strings.TrimSpace(configenv.Or("DEEPAI_PROOF", ProofModeOff))),
		Helper: strings.TrimSpace(configenv.Or("DEEPAI_PROOF_HELPER", "")),
	}
}

// normalize maps unknown modes to off (better to send one fewer header than to send something incomprehensible).
func (p ProofConfig) normalize() ProofConfig {
	switch p.Mode {
	case ProofModeRandom:
		return p
	case ProofModeHelper:
		if p.Helper != "" {
			return p
		}
		// helper configured without a path: degrade to off and say so (config errors should not be silent).
		logx.Warn("DEEPAI_PROOF=helper but DEEPAI_PROOF_HELPER is not set, treating as off")
		return ProofConfig{Mode: ProofModeOff}
	default:
		if p.Mode != "" && p.Mode != ProofModeOff {
			logx.Warn("unknown DEEPAI_PROOF mode, treating as off", "mode", p.Mode)
		}
		return ProofConfig{Mode: ProofModeOff}
	}
}

// enabled reports whether the header needs to be generated.
func (p ProofConfig) enabled() bool {
	m := p.normalize().Mode
	return m == ProofModeRandom || m == ProofModeHelper
}

// signProof produces a proof value per the mode; an empty string means "omit the header".
func (c *Client) signProof(input map[string]any) string {
	cfg := c.Proof.normalize()
	switch cfg.Mode {
	case ProofModeRandom:
		// 16 bytes = 32 hex chars, inside the valid 24–64 range.
		var buf [16]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return ""
		}
		return hex.EncodeToString(buf[:])
	case ProofModeHelper:
		return runProofHelper(cfg.Helper, input)
	default:
		return ""
	}
}

// proofPool reuses a resident helper child process keyed by the normalized absolute path.
//
// When several egress proxy Clients share the same helper path, only one child is
// kept, avoiding fork/exec on the hot path or multiplying resident children by proxy
// count; processes are reclaimed on exit by CloseProofHelpers.
var proofPool = struct {
	mu      sync.Mutex
	workers map[string]*proofWorker
}{
	workers: map[string]*proofWorker{},
}

type proofChild struct {
	cmd    *exec.Cmd
	stdin  *os.File
	stdout *os.File
	reader *bufio.Reader
}

type proofWorker struct {
	target string
	mu     sync.Mutex
	child  *proofChild
	closed bool
}

func getProofWorker(target string) *proofWorker {
	proofPool.mu.Lock()
	defer proofPool.mu.Unlock()
	if w, ok := proofPool.workers[target]; ok {
		return w
	}
	w := &proofWorker{target: target}
	proofPool.workers[target] = w
	return w
}

// CloseProofHelpers closes and reclaims all resident proof helper children (called on graceful shutdown and test teardown).
func CloseProofHelpers() {
	proofPool.mu.Lock()
	workers := proofPool.workers
	proofPool.workers = map[string]*proofWorker{}
	proofPool.mu.Unlock()
	for _, w := range workers {
		w.close()
	}
}

func startProofChild(target string) (*proofChild, error) {
	// Build os.Pipe ourselves instead of cmd.StdoutPipe: the parent holds an
	// independent read end, and Wait is called only after killing the process on
	// timeout and reclaiming the read goroutine, completely avoiding the
	// os/exec.StdoutPipe + Wait race condition.
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return nil, err
	}

	// Fixed arguments (only one extra --attest), stdin/stdout via JSONL: not injectable.
	// The path comes from ops config (absolute path + Clean), not request data, so the
	// "non-static command" static warning is treated as reviewed.
	// pi-lens-ignore: go.lang.security.audit.dangerous-exec-command
	cmd := exec.Command(target, "--attest")
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	// stderr left empty (equivalent to desktop stdio: ['pipe', 'pipe', 'ignore']), avoiding a full buffer stalling the child.
	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, err
	}
	// The child inherited its own ends; the parent closes unneeded ends immediately so stdoutR gets EOF right away when the child exits.
	_ = stdinR.Close()
	_ = stdoutW.Close()

	return &proofChild{
		cmd:    cmd,
		stdin:  stdinW,
		stdout: stdoutR,
		reader: bufio.NewReader(stdoutR),
	}, nil
}

func (ch *proofChild) closeIdle() {
	if ch == nil {
		return
	}
	_ = ch.stdin.Close()
	if ch.cmd.Process != nil {
		_ = ch.cmd.Process.Kill()
	}
	_ = ch.cmd.Wait()
	_ = ch.stdout.Close()
}

func (w *proofWorker) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.child != nil {
		w.child.closeIdle()
		w.child = nil
	}
}

func (w *proofWorker) ask(raw []byte, timeout time.Duration) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return ""
	}

	line := make([]byte, len(raw)+1)
	copy(line, raw)
	line[len(raw)] = '\n'
	deadline := time.Now().Add(timeout)

	// At most two rounds: if the reused resident child already exited between calls,
	// drop it and lazily restart once; a fresh child failing or timing out is not
	// retried and the header is omitted.
	for attempt := 0; attempt < 2; attempt++ {
		reused := w.child != nil
		if w.child == nil {
			ch, err := startProofChild(w.target)
			if err != nil {
				return ""
			}
			w.child = ch
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return ""
		}
		ans, retry := w.exchangeLocked(line, rem, reused)
		if retry {
			continue
		}
		return ans
	}
	return ""
}

type proofReadResult struct {
	line string
	err  error
}

// exchangeLocked sends one line to the current child and reads one line while holding the lock.
//
// retry=true only happens when "the reused old child is dead (write pipe failed or
// empty EOF read)", telling the caller to lazily restart once.
func (w *proofWorker) exchangeLocked(line []byte, timeout time.Duration, reused bool) (string, bool) {
	ch := w.child
	if _, err := ch.stdin.Write(line); err != nil {
		ch.closeIdle()
		w.child = nil
		return "", reused
	}

	resCh := make(chan proofReadResult, 1)
	go func(r *bufio.Reader) {
		out, err := r.ReadString('\n')
		resCh <- proofReadResult{line: out, err: err}
	}(ch.reader)

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case res := <-resCh:
		if res.err != nil {
			ch.closeIdle()
			w.child = nil
			// Compatible with one-shot helpers: close stdout directly after valid hex (no trailing newline).
			if res.err == io.EOF && strings.TrimSpace(res.line) != "" {
				return parseProofValue(res.line), false
			}
			if res.err == io.EOF && reused {
				return "", true
			}
			return "", false
		}
		return parseProofValue(res.line), false

	case <-timer.C:
		// Close stdin and kill the child first; the OS then closes the child's stdout
		// write end, the read goroutine gets EOF and exits immediately on both Windows
		// and Unix, then reclaim stdout and Wait.
		_ = ch.stdin.Close()
		if ch.cmd.Process != nil {
			_ = ch.cmd.Process.Kill()
		}
		select {
		case <-resCh:
		case <-time.After(2 * time.Second):
		}
		_ = ch.stdout.Close()
		_ = ch.cmd.Wait()
		w.child = nil
		return "", false
	}
}

func parseProofValue(raw string) string {
	value := strings.ToLower(strings.TrimSpace(raw))
	if !proofValuePattern.MatchString(value) {
		return ""
	}
	return value
}

// runProofHelper calls the bundled resident helper to produce a real self-proof.
//
// Three failure semantics matching the desktop: helper absent / no output within 5s /
// output not 24–64 hex — always return an empty string (omit the header), never
// affecting the request itself.
func runProofHelper(path string, input map[string]any) string {
	return runProofHelperWithTimeout(path, input, proofTimeout)
}

func runProofHelperWithTimeout(path string, input map[string]any, timeout time.Duration) string {
	// Accept only absolute paths and normalize with filepath.Clean: this path comes
	// from ops config (DEEPAI_PROOF_HELPER), not request data, but there is no reason
	// to let relative paths / `..` be resolved here — out-of-bounds execution is the
	// last accident you want on the inference hot path.
	if !filepath.IsAbs(path) {
		logx.Warn("DEEPAI_PROOF_HELPER must be an absolute path, omitting Proof header", "path", path)
		return ""
	}
	target := filepath.Clean(path)
	raw, err := json.Marshal(input)
	if err != nil {
		return ""
	}
	return getProofWorker(target).ask(raw, timeout)
}

// sha256Hex is the a / b field in the self-proof input.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// proofCheckInValue generates the check-in proof on /theos; an empty string means omit.
func (c *Client) proofCheckInValue(acct *Account, nonce string) string {
	if c == nil || !c.Proof.enabled() {
		return ""
	}
	apiKey := ""
	if acct != nil {
		apiKey = acct.APIKey
	}
	return c.signProof(map[string]any{
		"n": nonce,
		"a": sha256Hex([]byte(apiKey)),
		"m": c.machineFingerprint(acct),
		"i": c.Instance,
		"v": AppVersion,
	})
}

// proofCallValue generates the request tag on a model call; an empty string means omit.
//
// Matches desktop 0.3.53 (DeepAIAccount.ts: callProof):
//   - n takes the valid checkIn.nonce issued by the latest /theos response (not the old nonce echoed last time);
//   - when no valid check-in nonce has been obtained, omit the header directly (do not call the helper, do not send empty n).
func (c *Client) proofCallValue(acct *Account, body []byte) string {
	if c == nil || !c.Proof.enabled() {
		return ""
	}
	nonce := latestCheckInNonce(c, acct)
	if nonce == "" {
		return ""
	}
	return c.signProof(map[string]any{
		"n": nonce,
		"b": sha256Hex(body),
	})
}

// latestCheckInNonce returns the valid check-in nonce issued by the account's latest /theos response (empty if none).
//
// The desktop noteCheckIn updates checkIn immediately after every /theos response
// (including 403 refusals); the model call right after uses the latest
// checkIn.nonce to build the call tag; previously taking st.ackedNonce made it empty
// after the first check-in and lagging one cycle from the second round on.
func latestCheckInNonce(c *Client, acct *Account) string {
	if c == nil || acct == nil {
		return ""
	}
	st := c.stateFor(acct)
	c.checkIns.mu.Lock()
	defer c.checkIns.mu.Unlock()
	if st.checkIn == nil || !st.checkIn.Valid() {
		return ""
	}
	return st.checkIn.Nonce
}
