package server

import (
	"autodeepai/internal/platform/jsonx"
	"autodeepai/internal/upstream/deepai"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The inbound request body cap moved to httpx.MaxRequestBody (used by httpx.ReadBodyWithLimit).

// affinityPattern matches the desktop client: only session identifiers in the safe charset pass through.
var affinityPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,256}$`)

// affinityFor resolves the session sticky identifier (response header first, then prompt_cache_key).
func affinityFor(r *http.Request, payload map[string]any) string {
	if r != nil {
		if v := strings.TrimSpace(r.Header.Get("X-Session-Affinity")); affinityPattern.MatchString(v) {
			return v
		}
	}
	if payload != nil {
		if v, ok := payload["prompt_cache_key"].(string); ok && affinityPattern.MatchString(strings.TrimSpace(v)) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// sessionAffinity resolves the session sticky identifier: an explicit caller value wins, otherwise derive from a stable prefix.
//
// Two classes of clients send no session header:
//   - Claude Code (Anthropic `/v1/messages`) sends neither `X-Session-Affinity` nor
//     `prompt_cache_key`; it only marks `cache_control` on system / tools;
//   - most OpenAI SDK callers do not send `prompt_cache_key`.
//
// Derived key = model + system prompt + tools (**excluding conversation body**: the conversation grows each turn,
// including it would change the id every turn and break both stickiness and cache partitioning). Two request shapes supported:
// chat's `messages` and Responses' `instructions` / `input`.
//
// Same prefix -> same affinity -> the upstream prefix cache lands in one partition (measured: changing the key misses immediately),
// and account selection pins the same session to one account based on this (see sticky.go).
// Used only as affinity (-> `X-Session-Affinity` header); the request body is not modified.
func sessionAffinity(r *http.Request, payload map[string]any) string {
	if a := affinityFor(r, payload); a != "" {
		return a
	}
	sum, ok := prefixDigest(payload)
	if !ok {
		return ""
	}
	return "aa1-" + hex.EncodeToString(sum)
}

// prefixFingerprint turns the "cacheable prefix" into a short label (`pf-` + 8 bytes of hex),
// written only to request logs, not used in account selection.
//
// Why it exists: session stickiness only proves "requests with the same affinity land on the same account";
// it cannot prove "the client actually sent the same prefix each turn". If the former holds but the latter varies,
// the hit rate is still 0 — having both affinity and prefix fingerprint in the log separates the two cases:
//   - same affinity, prefix fingerprint changing each turn -> the client is rewriting system / tools;
//   - same affinity, stable prefix fingerprint but cached_tokens=0 -> account switch or upstream TTL expiry.
//
// Returns an empty string when there is no cacheable prefix (bare request), consistent with sessionAffinity's criteria.
func prefixFingerprint(payload map[string]any) string {
	sum, ok := prefixDigest(payload)
	if !ok {
		return ""
	}
	return "pf-" + hex.EncodeToString(sum)
}

// prefixDigest computes the digest of the cacheable prefix: model + system prompt + tools.
//
// These three are exactly the upstream prefix cache's partition key (measured: changing prompt_cache_key misses immediately,
// see poolsvc/sticky.go); the conversation body is excluded — it grows every turn, so hashing it means
// switching sessions every turn.
func prefixDigest(payload map[string]any) ([]byte, bool) {
	h := sha256.New()
	h.Write([]byte(jsonx.StrOf(payload["model"])))
	// Only requests "with a cacheable prefix" derive one: bare requests without system / tools
	// (e.g. a single "hi") have no prefix to hit anyway; deriving would pin many unrelated
	// short requests onto one account, concentrating load for nothing.
	hasPrefix := false
	// Responses' system prompt usually sits in top-level instructions; chat's in messages.
	if ins := jsonx.StrOf(payload["instructions"]); ins != "" {
		h.Write([]byte(ins))
		hasPrefix = true
	}
	if hashSystemMessages(h, payload["messages"]) {
		hasPrefix = true
	}
	if hashSystemMessages(h, payload["input"]) {
		hasPrefix = true
	}
	if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
		if raw, err := json.Marshal(tools); err == nil {
			h.Write(raw)
			hasPrefix = true
		}
	}
	if !hasPrefix {
		return nil, false
	}
	return h.Sum(nil)[:8], true
}

// hashSystemMessages writes system / developer role message content into the hash,
// returning whether anything was written.
//
// All other roles are skipped: user / assistant bodies change every turn; hashing them means switching sessions every turn.
func hashSystemMessages(h hash.Hash, v any) bool {
	msgs, ok := v.([]any)
	if !ok {
		return false
	}
	wrote := false
	for _, mv := range msgs {
		m, ok := mv.(map[string]any)
		if !ok {
			continue
		}
		role := jsonx.StrOf(m["role"])
		if role != "system" && role != "developer" {
			continue
		}
		switch c := m["content"].(type) {
		case string:
			h.Write([]byte(c))
			wrote = true
		default:
			if raw, err := json.Marshal(c); err == nil {
				h.Write(raw)
				wrote = true
			}
		}
	}
	return wrote
}

// nonStreamBudgetOf returns this request's non-streaming budget (from the settings snapshot, normalized).
//
// The old version was a hardcoded 90s (overall budget for account selection + retries + body reading):
// in 6 hours online on 2026-11-25, all 60 of /v1/chat/completions' 504s landed at ms=90000,
// the absolute main cause of 5xx at the time. The default is now settings'
// nonstream_budget_sec (store.DefaultNonStreamBudget = 180s, range 30-600).
func (s *Server) nonStreamBudgetOf(ctx context.Context) time.Duration {
	return s.settingsOf(ctx).RuntimeView().NonStreamBudget
}

// requestModelName extracts the model field from the request.
func requestModelName(payload map[string]any) string {
	v, _ := payload["model"].(string)
	return strings.TrimSpace(v)
}

// estimatePromptLen roughly counts characters in messages / input.
func estimatePromptLen(payload map[string]any) int {
	if v, ok := payload["messages"]; ok {
		if raw, err := json.Marshal(v); err == nil {
			return len(raw)
		}
	}
	if v, ok := payload["input"]; ok {
		if raw, err := json.Marshal(v); err == nil {
			return len(raw)
		}
	}
	return 0
}

// chatTextLen counts content + reasoning-chain characters in a chat response.
func chatTextLen(m map[string]any) int {
	choices, _ := m["choices"].([]any)
	total := 0
	for _, c := range choices {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if msg, ok := cm["message"].(map[string]any); ok {
			total += jsonx.LenOfString(msg["content"])
			total += jsonx.LenOfString(msg["reasoning"])
		}
		if d, ok := cm["delta"].(map[string]any); ok {
			total += jsonx.LenOfString(d["content"])
			total += jsonx.LenOfString(d["reasoning"])
		}
	}
	return total
}

// requestGroup returns the pool group bound to the current request's key (empty without a key = all groups).
func (s *Server) requestGroup(r *http.Request) string {
	if r == nil {
		return ""
	}
	key := extractKey(r)
	if key == "" {
		return ""
	}
	return s.Store.KeyGroup(key)
}

// nextAccount picks a round-robin account for the request's group.
func (s *Server) nextAccount(r *http.Request) *deepai.Account {
	return s.Store.NextAccountGroup(s.requestGroup(r))
}

// proxyClientCache reuses upstream clients per proxy string (zero value usable, has its own lock).
type proxyClientCache struct {
	mu      sync.Mutex
	clients map[string]*deepai.Client
}

func (p *proxyClientCache) getOrCreate(proxyRaw string, build func() *deepai.Client) *deepai.Client {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.clients == nil {
		p.clients = map[string]*deepai.Client{}
	}
	if c, ok := p.clients[proxyRaw]; ok {
		return c
	}
	c := build()
	p.clients[proxyRaw] = c
	return c
}

func (p *proxyClientCache) setLane(lane string) {
	p.mu.Lock()
	for _, c := range p.clients {
		c.SetLane(lane)
	}
	p.mu.Unlock()
}

func (p *proxyClientCache) snapshot() []*deepai.Client {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*deepai.Client, 0, len(p.clients))
	for _, c := range p.clients {
		out = append(out, c)
	}
	return out
}

// clientFor returns the upstream client bound to the account (cached per proxy).
//
// A dedicated egress must first pass an availability probe (proxyUsable): when the probe has not passed or is cooling down, the global client is used.
func (s *Server) clientFor(acct *deepai.Account) *deepai.Client {
	if acct == nil || strings.TrimSpace(acct.Proxy) == "" {
		return s.Up
	}
	// While the egress is cooling (consecutive transport failures / WAF HTML 403), fall back to the global egress too:
	// this is "automatic degradation" not "abandoning the account" — the account keeps serving, just not through that egress.
	if !s.proxyUsable(acct) || s.proxyCooling(acct) {
		return s.Up
	}
	return s.proxyClients.getOrCreate(acct.Proxy, func() *deepai.Client {
		c := deepai.NewClientWithProxy(acct.Proxy)
		// Proxy-egress clients must also report the upstream lane, otherwise lane_version probed by proxied accounts never reaches the console.
		c.LaneHook = s.noteUpstreamLane
		// Runtime-adjustable items (lane / check-in budget) are pulled by the client, no longer pushed item by item.
		c.Runtime = s.runtimeConfig
		return c
	})
}

// historyStats measures the history size fed back upstream in this request: message count and whether a system prompt is present.
//
// Counts entries and roles only, never touching content. Purpose: separating the three causes in issue #5:
//   - the client sent no history (messages has 1 entry) -> caller problem;
//   - the gateway lost history (client sent N entries but the log shows 1) -> gateway bug;
//   - the upstream ignored history (log count normal, answers still amnesiac) -> upstream behavior.
//
// Both shapes supported: chat's messages and Responses' instructions + input.
func historyStats(payload map[string]any) (msgs int, hasSystem bool) {
	if v, ok := payload["messages"].([]any); ok {
		for _, mv := range v {
			m, ok := mv.(map[string]any)
			if !ok {
				continue
			}
			role := jsonx.StrOf(m["role"])
			if role == "" {
				if _, isStr := m["content"].(string); isStr {
					msgs++ // literal message with role omitted (allowed by OpenAI)
				}
				continue
			}
			msgs++
			if role == "system" || role == "developer" {
				hasSystem = true
			}
		}
		return msgs, hasSystem
	}
	if ins := jsonx.StrOf(payload["instructions"]); ins != "" {
		hasSystem = true
	}
	if v, ok := payload["input"].([]any); ok {
		for _, mv := range v {
			m, ok := mv.(map[string]any)
			if !ok {
				continue
			}
			if t := jsonx.StrOf(m["type"]); t != "" && t != "message" {
				continue
			}
			role := jsonx.StrOf(m["role"])
			if role == "" {
				role = "user"
			}
			msgs++
			if role == "system" || role == "developer" {
				hasSystem = true
			}
		}
	}
	if msgs == 0 && jsonx.StrOf(payload["input"]) != "" {
		msgs = 1 // Responses' string shorthand is equivalent to one user message
	}
	return msgs, hasSystem
}
