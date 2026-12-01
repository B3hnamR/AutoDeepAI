package gateway

import "autodeepai/internal/platform/jsonx"

// Usage is normalized token / cost usage.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	ReasoningTokens  int
	// CachedTokens is the number of prompt tokens that "hit the prefix cache".
	//
	// Upstream shapes differ: OpenAI-style prompt_tokens_details.cached_tokens,
	// Responses-style input_tokens_details.cached_tokens,
	// Anthropic-style cache_read_input_tokens. All three are accepted.
	CachedTokens int
	// CacheWriteTokens is the number of prompt tokens "written to the prefix cache this time".
	//
	// A major component of the seemingly 60–70% hit rate: a new prefix (first turn of a new session, a rewrite after idle past
	// the upstream TTL) must write the cache first; this request block is not "missed",
	// but "only redeemable by later requests". Upstream lists it separately in the Anthropic shape as
	// cache_creation_input_tokens; without it, "cold start" and "should hit but did not"
	// look identical on the console.
	CacheWriteTokens int
	Cost             float64
}

// ParseUsage accepts both chat/completions and responses usage fields.
func ParseUsage(v any) Usage {
	m, ok := v.(map[string]any)
	if !ok {
		return Usage{}
	}
	u := Usage{
		PromptTokens:     jsonx.IntOf(m["prompt_tokens"]),
		CompletionTokens: jsonx.IntOf(m["completion_tokens"]),
		TotalTokens:      jsonx.IntOf(m["total_tokens"]),
		Cost:             jsonx.FloatOf(m["cost"]),
	}
	if u.PromptTokens == 0 {
		u.PromptTokens = jsonx.IntOf(m["input_tokens"])
	}
	if u.CompletionTokens == 0 {
		u.CompletionTokens = jsonx.IntOf(m["output_tokens"])
	}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	if d, ok := m["completion_tokens_details"].(map[string]any); ok {
		u.ReasoningTokens = jsonx.IntOf(d["reasoning_tokens"])
	}
	if d, ok := m["output_tokens_details"].(map[string]any); ok && u.ReasoningTokens == 0 {
		u.ReasoningTokens = jsonx.IntOf(d["reasoning_tokens"])
	}
	u.CachedTokens = cachedTokensOf(m)
	u.CacheWriteTokens = cacheWriteTokensOf(m)
	if c, ok := m["cost_details"].(map[string]any); ok && u.Cost == 0 {
		u.Cost = jsonx.FloatOf(c["upstream_inference_cost"])
	}
	return u
}

// cachedTokensOf gets cache-hit prompt tokens from the three upstream shapes.
func cachedTokensOf(m map[string]any) int {
	for _, key := range []string{"prompt_tokens_details", "input_tokens_details"} {
		if d, ok := m[key].(map[string]any); ok {
			if n := jsonx.IntOf(d["cached_tokens"]); n > 0 {
				return n
			}
		}
	}
	if n := jsonx.IntOf(m["cache_read_input_tokens"]); n > 0 {
		return n
	}
	return 0
}

// cacheWriteTokensOf gets the number of prompt tokens "written to the prefix cache".
//
// Upstream currently gives the Anthropic-shape cache_creation_input_tokens (measured in the 0.3.52
// /chat/completions response); it also accepts the form inside *_tokens_details,
// checking both and taking the first non-zero.
func cacheWriteTokensOf(m map[string]any) int {
	if n := jsonx.IntOf(m["cache_creation_input_tokens"]); n > 0 {
		return n
	}
	for _, key := range []string{"prompt_tokens_details", "input_tokens_details"} {
		if d, ok := m[key].(map[string]any); ok {
			if n := jsonx.IntOf(d["cache_creation_tokens"]); n > 0 {
				return n
			}
		}
	}
	return 0
}
