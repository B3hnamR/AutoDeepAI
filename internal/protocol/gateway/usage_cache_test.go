package gateway

import "testing"

// TestAnthropicUsageCarriesCacheTokens verifies cache hits split per Anthropic semantics.
//
// Anthropic input_tokens counts only "cache-missed" input; hits are listed separately in
// cache_read_input_tokens. Upstream gives the prompt_tokens total, so subtraction is required here,
// otherwise clients adding both fields get double context.
func TestAnthropicUsageCarriesCacheTokens(t *testing.T) {
	got := AnthropicUsage(Usage{PromptTokens: 10, CompletionTokens: 3, TotalTokens: 13, CachedTokens: 6})
	if got["input_tokens"] != 4 {
		t.Fatalf("input_tokens = %v, want 4 (10 - 6)", got["input_tokens"])
	}
	if got["cache_read_input_tokens"] != 6 {
		t.Fatalf("cache_read_input_tokens = %v, want 6", got["cache_read_input_tokens"])
	}
	if got["cache_creation_input_tokens"] != 0 {
		t.Fatalf("cache_creation_input_tokens = %v, want 0", got["cache_creation_input_tokens"])
	}
	if got["output_tokens"] != 3 {
		t.Fatalf("output_tokens = %v, want 3", got["output_tokens"])
	}

	// Without cache hits input_tokens keeps its value (no new subtraction semantics).
	plain := AnthropicUsage(Usage{PromptTokens: 11, CompletionTokens: 2})
	if plain["input_tokens"] != 11 {
		t.Fatalf("without cache input_tokens = %v, want 11", plain["input_tokens"])
	}
	if _, ok := plain["cache_read_input_tokens"]; ok {
		t.Fatalf("no cache should mean no cache_read_input_tokens: %#v", plain)
	}
}

// TestChatToAnthropicMessageCachedUsage covers end-to-end mapping on the non-streaming path.
func TestChatToAnthropicMessageCachedUsage(t *testing.T) {
	out := map[string]any{
		"choices": []any{map[string]any{
			"finish_reason": "stop",
			"message":       map[string]any{"role": "assistant", "content": "ok"},
		}},
		"usage": map[string]any{
			"prompt_tokens": 20, "completion_tokens": 4, "total_tokens": 24,
			"prompt_tokens_details": map[string]any{"cached_tokens": 16},
		},
	}
	msg := ChatToAnthropicMessage(out, "glm-5.3-flash")
	usage, _ := msg["usage"].(map[string]any)
	if usage["input_tokens"] != 4 || usage["cache_read_input_tokens"] != 16 {
		t.Fatalf("cache usage mapping error: %#v", usage)
	}
}

// TestChatToResponsesObjectCachedTokens verifies the Responses object input_tokens_details.
func TestChatToResponsesObjectCachedTokens(t *testing.T) {
	out := map[string]any{
		"choices": []any{map[string]any{
			"finish_reason": "stop",
			"message":       map[string]any{"role": "assistant", "content": "ok"},
		}},
		"usage": map[string]any{
			"prompt_tokens": 20, "completion_tokens": 4, "total_tokens": 24,
			"prompt_tokens_details": map[string]any{"cached_tokens": 16},
		},
	}
	resp := ChatToResponsesObject(out, "glm-5.3-flash")
	usage, _ := resp["usage"].(map[string]any)
	details, _ := usage["input_tokens_details"].(map[string]any)
	if details["cached_tokens"] != 16 {
		t.Fatalf("cached_tokens = %v, want 16 (upstream already returned it)", details["cached_tokens"])
	}
}

// TestParseUsageCarriesCacheWriteTokens locks in parsing of the "cache write" part.
//
// A major component of the 60–70% hit rate is the request where "this prefix is first written to cache":
// its tokens are neither read hits nor real waste. Without recording it, the console
// cannot tell "new session first turn 0%" from "should hit but missed".
func TestParseUsageCarriesCacheWriteTokens(t *testing.T) {
	cases := []struct {
		name string
		raw  map[string]any
		want int
	}{
		{
			"Anthropic-shape top-level field (the shape upstream actually sends)",
			map[string]any{"prompt_tokens": float64(900), "completion_tokens": float64(1), "cache_creation_input_tokens": float64(768)},
			768,
		},
		{
			"form inside details",
			map[string]any{"prompt_tokens": float64(900), "prompt_tokens_details": map[string]any{"cache_creation_tokens": float64(512)}},
			512,
		},
		{
			"field absent",
			map[string]any{"prompt_tokens": float64(900)},
			0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ParseUsage(c.raw)
			if got.CacheWriteTokens != c.want {
				t.Fatalf("CacheWriteTokens = %d, want %d", got.CacheWriteTokens, c.want)
			}
		})
	}

	// Writes must not count as hits: they are opposite, mixing them inflates the hit rate.
	u := ParseUsage(map[string]any{
		"prompt_tokens":               float64(1000),
		"cache_creation_input_tokens": float64(400),
		"prompt_tokens_details":       map[string]any{"cached_tokens": float64(100)},
	})
	if u.CachedTokens != 100 || u.CacheWriteTokens != 400 {
		t.Fatalf("read/write confusion: cached=%d write=%d, want 100 / 400", u.CachedTokens, u.CacheWriteTokens)
	}
}
