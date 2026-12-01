package respstate

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// perModelContextWindow holds measured "exception" limits: a few models have a reliable window
// below the catalog nominal value, so they cannot use 320k like the rest.
//
// 2026-11-20, measured on 11 free models:
//   - mimo-2.6-flash: 140k complete, silent upstream truncation from 170k; conservatively 140000;
//   - glyph-cluster: 260k complete, hard reject at 320k; matches catalog 256k, so 256000;
//   - the other 9 free models: 320k complete, equal to the catalog nominal value.
//
// Models not listed here (including paid models) use min(nominal, catalogContextCap).
var perModelContextWindow = map[string]int{
	"mimo-2.6-flash": 140000,
	"glyph-cluster":  256000,
}

// catalogContextCap is the generic cap on catalog nominal values; currently all models claim <= 320k.
const catalogContextCap = 320000

// defaultContextBodyBytes is a conservative cap on the upstream request body size (bytes).
//
// 2026-11-22 issue #7 measurement: the upstream silently truncates the beginning of bodies of about 196 KB
// (system / earliest turns), with usage.prompt_tokens pinned at ~40k. Token estimation alone
// triggers 2.5x late for pure English, hence this separate byte gate.
const defaultContextBodyBytes = 196608

// bodyLimitOverride is the runtime limit pushed by console settings (0 = not overridden; fall back to the env var).
//
// This package does not depend on internal/store (to stay unit-testable without the HTTP layer); the server
// pushes SetBodyLimit into each request's settings snapshot. Atomic reads/writes; lock-free hot path.
var bodyLimitOverride atomic.Int64

// SetBodyLimit sets the runtime request body limit (n <= 0 clears the override).
func SetBodyLimit(n int) {
	if n < 0 {
		n = 0
	}
	bodyLimitOverride.Store(int64(n))
}

// ContextBodyBytes returns the per-request request-body limit sent to the upstream (bytes).
//
// Priority: the runtime value pushed by SetBodyLimit > AUTODEEP_CONTEXT_BODY_BYTES > the default.
// An env var of 0 / negative disables this gate (back to the old token-estimation-only behavior).
func ContextBodyBytes() int {
	if n := bodyLimitOverride.Load(); n > 0 {
		return int(n)
	}
	if raw := strings.TrimSpace(os.Getenv("AUTODEEP_CONTEXT_BODY_BYTES")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			if n <= 0 {
				return 0
			}
			return n
		}
	}
	return defaultContextBodyBytes
}

// tooLongMessage builds the over-limit error, stating both the token estimate and the body bytes
// so the caller can tell which gate was hit.
func tooLongMessage(limit, byteLimit, catalog, tokens, bytes, reserve int) string {
	msg := "replayed request (conversation history + tool definitions) is about " + itoaApprox(tokens) + " tokens" + reserveNote(reserve)
	if byteLimit > 0 {
		msg += ", request body about " + itoaApprox(bytes) + " bytes"
	}
	msg += ", exceeding"
	switch {
	case limit > 0 && byteLimit > 0:
		msg += "the model's effective context window contextWindow " + itoaApprox(limit) + " (catalog says " + itoaApprox(catalog) +
			") and the request body safety limit of " + itoaApprox(byteLimit) + " bytes (the upstream starts silently truncating the beginning at about " +
			itoaApprox(defaultContextBodyBytes) + " bytes; see issue #7)"
	case limit > 0:
		msg += "the model's effective context window contextWindow " + itoaApprox(limit) + " (catalog says " + itoaApprox(catalog) + ")"
	default:
		msg += "the request body safety limit of " + itoaApprox(byteLimit) + " bytes (the upstream starts silently truncating the beginning at about " +
			itoaApprox(defaultContextBodyBytes) + " bytes; see issue #7)"
	}
	msg += "; have the client compact the history, or set \"truncation\":\"auto\" in the request to let the gateway trim the oldest middle turns."
	return msg
}

var (
	ctxOverridesMu  sync.Mutex
	ctxOverridesRaw string
	ctxOverridesMap map[string]int
)

// contextWindowOverrides parses and caches AUTODEEP_CONTEXT_WINDOWS.
//
// The cache is keyed by the raw string: changing the env var (including t.Setenv in tests) invalidates it automatically.
// The returned map is read-only and never modified in place.
func contextWindowOverrides() map[string]int {
	raw := strings.TrimSpace(os.Getenv("AUTODEEP_CONTEXT_WINDOWS"))
	if raw == "" {
		return nil
	}
	ctxOverridesMu.Lock()
	defer ctxOverridesMu.Unlock()
	if raw == ctxOverridesRaw {
		return ctxOverridesMap
	}
	ctxOverridesRaw = raw
	ctxOverridesMap = nil
	var m map[string]int
	if err := json.Unmarshal([]byte(raw), &m); err == nil {
		ctxOverridesMap = m
	}
	// Malformed input keeps nil: equivalent to ignoring the whole setting.
	return ctxOverridesMap
}

// EffectiveContextWindow returns the context limit actually usable at replay time (per model).
//
// Priority (high to low):
//  1. AUTODEEP_EFFECTIVE_CONTEXT_WINDOW: global override (0/negative = no limit);
//  2. AUTODEEP_CONTEXT_WINDOWS: per-model-id JSON override;
//  3. perModelContextWindow: measured exception table;
//  4. min(nominal, catalogContextCap); when nominal <= 0, use catalogContextCap.
func EffectiveContextWindow(modelID string, catalog int) int {
	if raw := strings.TrimSpace(os.Getenv("AUTODEEP_EFFECTIVE_CONTEXT_WINDOW")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			if n <= 0 {
				return 0
			}
			return n
		}
	}
	if raw := strings.TrimSpace(os.Getenv("AUTODEEP_CONTEXT_WINDOWS")); raw != "" {
		if n, ok := contextWindowOverrides()[modelID]; ok {
			if n <= 0 {
				return 0
			}
			return n
		}
	}
	if n, ok := perModelContextWindow[modelID]; ok {
		return n
	}
	if catalog <= 0 || catalog > catalogContextCap {
		return catalogContextCap
	}
	return catalog
}

// ItemApproxTokens roughly estimates an item's token count: non-ASCII about 1 token/char, ASCII about 1.6 bytes/token.
// Called only for limit checks; zero overhead in the normal path.
func ItemApproxTokens(item any) int {
	raw, err := json.Marshal(item)
	if err != nil {
		return 0
	}
	tokens := 0
	asciiRun := 0
	flush := func() {
		if asciiRun > 0 {
			tokens += (asciiRun*10 + 15) / 16 // ceil(run / 1.6)
			asciiRun = 0
		}
	}
	for _, r := range string(raw) {
		if r < 0x80 {
			asciiRun++
			continue
		}
		flush()
		tokens++ // one non-ASCII char is about 1 token (CJK, emoji, etc., same order)
	}
	flush()
	return tokens
}

// ItemApproxBytes returns the serialized byte size of the item (complements ItemApproxTokens).
func ItemApproxBytes(item any) int {
	raw, err := json.Marshal(item)
	if err != nil {
		return 0
	}
	return len(raw)
}

func itoaApprox(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
