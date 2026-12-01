package respstate

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"autodeepai/internal/platform/jsonx"
)

// msgItem builds a standard Responses message item (test helper).
func msgItem(role, content string) map[string]any {
	return map[string]any{"type": "message", "role": role, "content": content}
}

// itemCostsOf computes token estimates for a group of items (test helper).
func itemCostsOf(items []any) []int {
	costs := make([]int, len(items))
	for i, it := range items {
		costs[i] = ItemApproxTokens(it)
	}
	return costs
}

// hasItemText reports whether a piece of text appears in any item's JSON (test helper).
func hasItemText(items []any, want string) bool {
	for _, it := range items {
		raw, err := json.Marshal(it)
		if err == nil && strings.Contains(string(raw), want) {
			return true
		}
	}
	return false
}

// hasEntry reports whether the entry still exists (also triggers TTL cleanup, matching the old get semantics).
func hasEntry(h *Store, id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.purgeExpiredLocked()
	return h.entries[id] != nil
}

// historyDrop simulates capacity eviction: removes entries from the cache directly.
func historyDrop(h *Store, ids ...string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, id := range ids {
		delete(h.entries, id)
	}
	kept := h.order[:0]
	for _, id := range h.order {
		if _, ok := h.entries[id]; ok {
			kept = append(kept, id)
		}
	}
	h.order = kept
}

// TestHistoryOverlap locks the "in prefix overlaps base suffix" decision:
// full resend, partial resend, a new turn, and "repeated text that is not a resend".
func TestHistoryOverlap(t *testing.T) {
	base := []any{
		msgItem("user", "q1"), msgItem("assistant", "r1"),
		msgItem("user", "q2"), msgItem("assistant", "r2"),
	}
	cases := []struct {
		name string
		in   []any
		want int
	}{
		{"new turn", []any{msgItem("user", "q3")}, 0},
		{"full resend", []any{
			msgItem("user", "q1"), msgItem("assistant", "r1"),
			msgItem("user", "q2"), msgItem("assistant", "r2"),
			msgItem("user", "q3"),
		}, 4},
		{"partial resend (last turn)", []any{
			msgItem("user", "q2"), msgItem("assistant", "r2"), msgItem("user", "q3"),
		}, 2},
		{"resend only the last message", []any{msgItem("assistant", "r2"), msgItem("user", "q3")}, 1},
		// Repeating the same user question while the base ends with an assistant output: not a resend,
		// otherwise the previous answer would be wrongly dropped.
		{"repeated text but not a resend", []any{msgItem("user", "q1")}, 0},
		{"empty input", nil, 0},
	}
	for _, c := range cases {
		if got := historyOverlap(c.in, base); got != c.want {
			t.Fatalf("%s: historyOverlap = %d, want %d", c.name, got, c.want)
		}
	}
	if got := historyOverlap(base, nil); got != 0 {
		t.Fatalf("should be 0 with an empty base, got %d", got)
	}
}

// TestHistoryReplayDedupesResentHistory verifies replay dedupes by overlap:
// neither full nor partial resends stitch the same history twice.
func TestHistoryReplayDedupesResentHistory(t *testing.T) {
	h := New(time.Hour, 10)
	h.Remember(&Turn{Input: []any{msgItem("user", "q1")}}, "resp_0",
		[]any{msgItem("assistant", "r1")})
	h.Remember(&Turn{Parent: "resp_0", Input: []any{msgItem("user", "q2")}}, "resp_1",
		[]any{msgItem("assistant", "r2")})

	turns := []struct {
		name string
		in   []any
		want int
	}{
		{"new turn", []any{msgItem("user", "q3")}, 5},
		{"partial resend", []any{
			msgItem("user", "q2"), msgItem("assistant", "r2"), msgItem("user", "q3"),
		}, 5},
		{"full resend", []any{
			msgItem("user", "q1"), msgItem("assistant", "r1"),
			msgItem("user", "q2"), msgItem("assistant", "r2"),
			msgItem("user", "q3"),
		}, 5},
	}
	for _, c := range turns {
		payload := map[string]any{"input": c.in}
		outcome, msg := h.Replay(payload, "resp_1", "glm-5.3-flash", 320000)
		if outcome != OK {
			t.Fatalf("%s: Replay = %v (%s)", c.name, outcome, msg)
		}
		items, _ := payload["input"].([]any)
		if len(items) != c.want {
			t.Fatalf("%s: item count after replay = %d, want %d (overlap stitched twice)", c.name, len(items), c.want)
		}
		if !hasItemText(items, "q1") || !hasItemText(items, "q3") {
			t.Fatalf("%s: should keep both the head and this turn's input: %v", c.name, items)
		}
		if _, ok := payload["previous_response_id"]; ok {
			t.Fatalf("%s: previous_response_id should be removed after replay", c.name)
		}
	}
}

// TestTruncateHistoryRejectsOversizedItems verifies that when a single oversized message cannot be trimmed,
// the trimmed result still exceeds the limit (the caller returns a clear error).
func TestTruncateHistoryRejectsOversizedItems(t *testing.T) {
	items := []any{
		msgItem("user", strings.Repeat("x", 500)),
		msgItem("assistant", "ok"),
		msgItem("user", "latest"),
	}
	got := truncateHistoryWithCosts(items, itemCostsOf(items), 100)
	total := 0
	for _, item := range got {
		total += ItemApproxTokens(item)
	}
	if total <= 100 {
		t.Fatalf("want a single message to still exceed the limit so replay errors out, estimate=%d", total)
	}
}

// TestTruncateHistoryDropsOrphanToolOutputs verifies that when the trim point lands inside a tool-call pair,
// no orphaned function_call_output remains: the gateway translates output into a role=tool message,
// and the upstream requires a tool message right after the assistant with tool_calls, otherwise the whole turn gets 400.
func TestTruncateHistoryDropsOrphanToolOutputs(t *testing.T) {
	filler := strings.Repeat("x", 2000)

	// Case 1: the function_call falls in the trimmed middle and its output in the tail -> the output must be dropped.
	orphaned := []any{
		msgItem("system", "sys"),
		msgItem("user", "opening codeword ZEBRA42"),
		map[string]any{"type": "function_call", "call_id": "c0", "name": "lookup", "arguments": "{}"},
		msgItem("user", filler),
		map[string]any{"type": "function_call_output", "call_id": "c0", "output": "result"},
		msgItem("user", "latest question"),
	}
	costs := itemCostsOf(orphaned)
	// Only head + two tail items fit (output and latest question); the call stays in the middle and gets trimmed.
	budget := costs[0] + costs[1] + costs[4] + costs[5] + 60
	out := truncateHistoryWithCosts(orphaned, costs, budget)

	if !hasItemText(out, "latest question") {
		t.Fatalf("the tail's latest question should be kept: %#v", out)
	}
	for _, it := range out {
		m, _ := it.(map[string]any)
		if jsonx.StrOf(m["type"]) == "function_call_output" {
			t.Fatalf("the paired function_call was trimmed but an orphan output remains (upstream would 400): %#v", out)
		}
	}

	// Case 2: both paired items fall in the tail -> both must be kept, not wrongly dropped.
	paired := []any{
		msgItem("system", "sys"),
		msgItem("user", "head"),
		msgItem("user", filler),
		map[string]any{"type": "function_call", "call_id": "c1", "name": "lookup", "arguments": "{}"},
		map[string]any{"type": "function_call_output", "call_id": "c1", "output": "result"},
		msgItem("user", "latest"),
	}
	pcosts := itemCostsOf(paired)
	pbudget := pcosts[0] + pcosts[1] + pcosts[3] + pcosts[4] + pcosts[5] + 60
	pout := truncateHistoryWithCosts(paired, pcosts, pbudget)

	var calls, outputs int
	for _, it := range pout {
		m, _ := it.(map[string]any)
		switch jsonx.StrOf(m["type"]) {
		case "function_call":
			calls++
		case "function_call_output":
			outputs++
		}
	}
	if calls != 1 || outputs != 1 {
		t.Fatalf("paired tool calls should be kept intact, got call=%d output=%d: %#v", calls, outputs, pout)
	}
}

// TestTruncateHistoryMarkerFitsBudget verifies that the inserted marker message itself counts against the budget.
// The old behavior used the full budget when picking the tail; adding the marker then exceeded the limit,
// so replay returned 400 for requests that "should have fit".
func TestTruncateHistoryMarkerFitsBudget(t *testing.T) {
	items := []any{msgItem("system", "sys"), msgItem("user", "head")}
	for i := 0; i < 5; i++ {
		items = append(items, msgItem("user", strings.Repeat("y", 400)))
	}
	costs := itemCostsOf(items)
	budget := costs[0] + costs[1] + 2*costs[2] // a budget that overflows if two tail items are kept
	out := truncateHistoryWithCosts(items, costs, budget)

	total := 0
	for _, it := range out {
		total += ItemApproxTokens(it)
	}
	if total > budget {
		t.Fatalf("trimmed result %d tokens exceeds budget %d (marker not counted): %#v", total, budget, out)
	}
}

// TestItemApproxTokensCalibration verifies the estimate stays within ±30% of upstream input_tokens.
// Stress-test measured: 160k ASCII bytes -> upstream input_tokens=100,761 (ratio 1.59).
func TestItemApproxTokensCalibration(t *testing.T) {
	ascii := strings.Repeat("a", 160000)
	got := ItemApproxTokens(ascii)
	want := 100761 // upstream measured value
	if diff := float64(got-want) / float64(want); diff > 0.30 || diff < -0.30 {
		t.Fatalf("ASCII token estimate = %d, upstream measured %d, deviation %.1f%% exceeds ±30%%", got, want, diff*100)
	}
	// CJK: roughly 1 token per character.
	zh := ItemApproxTokens(strings.Repeat("\u4e2d", 1000))
	if zh < 800 || zh > 1200 {
		t.Fatalf("CJK token estimate = %d, want about 1000", zh)
	}
}

// TestEffectiveContextWindow verifies the effective window looked up per model.
func TestEffectiveContextWindow(t *testing.T) {
	want := map[string]int{
		"mimo-2.6-flash":      140000, // 140k intact, silent truncation from 170k -> conservatively 140k
		"glyph-cluster":       256000, // 260k intact, hard reject at 320k -> catalog lists 256k
		"glm-5.3-flash":       320000,
		"deepseek-v4.1-flash": 320000,
		"qwen-3.8-flash":      320000,
		"minimax-m3.1-flash":  320000,
		"muse-ember":          320000,
		"solar-mini-4":        320000,
		"gpt-6-luna":          320000,
		"mimo-2.6-pro":        320000,
		"deepai-cyber":        320000,
	}
	for id, exp := range want {
		if got := EffectiveContextWindow(id, 320000); got != exp {
			t.Fatalf("%s effective window = %d, want %d", id, got, exp)
		}
	}
	// Unknown / paid models: min(stated, 320k); no longer hard-capped at 120k.
	if got := EffectiveContextWindow("some-paid-model", 320000); got != 320000 {
		t.Fatalf("unknown model with 320k stated should be 320000, got %d", got)
	}
	if got := EffectiveContextWindow("some-paid-model", 200); got != 200 {
		t.Fatalf("a stated value below the cap should be kept as-is, got %d", got)
	}

	// Global env override (legacy behavior kept).
	t.Setenv("AUTODEEP_EFFECTIVE_CONTEXT_WINDOW", "64000")
	if got := EffectiveContextWindow("glm-5.3-flash", 320000); got != 64000 {
		t.Fatalf("global env override should be 64000, got %d", got)
	}
	t.Setenv("AUTODEEP_EFFECTIVE_CONTEXT_WINDOW", "0")
	if got := EffectiveContextWindow("glm-5.3-flash", 320000); got != 0 {
		t.Fatalf("global 0 should disable the cap, got %d", got)
	}
}

// TestEffectiveContextWindowPerModelOverride verifies that AUTODEEP_CONTEXT_WINDOWS
// per-model JSON override only changes the named models, not others; the global override wins over per-model.
func TestEffectiveContextWindowPerModelOverride(t *testing.T) {
	t.Setenv("AUTODEEP_EFFECTIVE_CONTEXT_WINDOW", "")
	t.Setenv("AUTODEEP_CONTEXT_WINDOWS", `{"glm-5.3-flash":64000,"mimo-2.6-flash":0}`)
	if got := EffectiveContextWindow("glm-5.3-flash", 320000); got != 64000 {
		t.Fatalf("per-model override for glm should be 64000, got %d", got)
	}
	if got := EffectiveContextWindow("mimo-2.6-flash", 320000); got != 0 {
		t.Fatalf("per-model override setting mimo to 0 should disable the cap, got %d", got)
	}
	// Models not listed in the JSON still use the table / stated value.
	if got := EffectiveContextWindow("glyph-cluster", 320000); got != 256000 {
		t.Fatalf("glyph without an override should be 256000, got %d", got)
	}
	// The global override takes precedence over per-model.
	t.Setenv("AUTODEEP_EFFECTIVE_CONTEXT_WINDOW", "100000")
	if got := EffectiveContextWindow("glm-5.3-flash", 320000); got != 100000 {
		t.Fatalf("the global override should take precedence, got %d", got)
	}
	// Malformed JSON should be ignored.
	t.Setenv("AUTODEEP_EFFECTIVE_CONTEXT_WINDOW", "")
	t.Setenv("AUTODEEP_CONTEXT_WINDOWS", `not-json`)
	if got := EffectiveContextWindow("glm-5.3-flash", 320000); got != 320000 {
		t.Fatalf("malformed JSON should be ignored, got %d", got)
	}
}

// TestTruncationPointFollowsModelWindow verifies that truncation:auto's trim point follows
// each model's cap: with ~200k tokens of history, mimo-flash (140k) trims while glm (320k)
// does not — proving the old blanket trim at 120k is gone.
func TestTruncationPointFollowsModelWindow(t *testing.T) {
	// Back-computed with ItemApproxTokens: generate ~200000 tokens of ASCII (~1.6 bytes per token).
	bigFill := strings.Repeat("a", 200000*8/5) // 320000 bytes -> about 200000 tokens
	items := []any{
		msgItem("user", "opening codeword ZEBRA42"),
		msgItem("user", bigFill),
		msgItem("user", "latest question"),
	}
	total := 0
	for _, it := range items {
		total += ItemApproxTokens(it)
	}
	if total < 150000 || total > 250000 {
		t.Fatalf("test data token estimate = %d, want about 200k", total)
	}

	// Simulate replay's decision: trim only when total > limit.
	maybeTruncate := func(modelID string) ([]any, int) {
		limit := EffectiveContextWindow(modelID, 320000)
		if total > limit {
			return truncateHistoryWithCosts(cloneAnySlice(items), itemCostsOf(items), limit), limit
		}
		return cloneAnySlice(items), limit
	}

	// mimo-2.6-flash: cap 140k, 200k history overflows -> should trim and leave a marker.
	mimoOut, mimoLimit := maybeTruncate("mimo-2.6-flash")
	if mimoLimit != 140000 {
		t.Fatalf("mimo cap = %d, want 140000", mimoLimit)
	}
	mimoBlob, _ := json.Marshal(mimoOut)
	if !strings.Contains(string(mimoBlob), "omitted") {
		t.Fatalf("mimo should trim at the 140k cap and leave a marker, but did not")
	}

	// glm: cap 320k, the same 200k history fits -> should not trim.
	glmOut, glmLimit := maybeTruncate("glm-5.3-flash")
	if glmLimit != 320000 {
		t.Fatalf("glm cap = %d, want 320000", glmLimit)
	}
	glmBlob, _ := json.Marshal(glmOut)
	if strings.Contains(string(glmBlob), "omitted") {
		t.Fatalf("glm should not trim 200k of history at the 320k cap, but it did")
	}
}

// TestContextWindowOverridesCached verifies the window override JSON is parsed once,
// and invalidated as soon as the env var changes (t.Setenv must take effect immediately in tests).
func TestContextWindowOverridesCached(t *testing.T) {
	ptr := func(m map[string]int) uintptr { return uintptr(reflect.ValueOf(m).UnsafePointer()) }

	t.Setenv("AUTODEEP_CONTEXT_WINDOWS", `{"a":1,"b":2}`)
	first := contextWindowOverrides()
	if first["a"] != 1 || first["b"] != 2 {
		t.Fatalf("wrong parse result: %v", first)
	}
	if ptr(contextWindowOverrides()) != ptr(first) {
		t.Fatal("the same env value should hit the cache, not re-parse every time")
	}

	t.Setenv("AUTODEEP_CONTEXT_WINDOWS", `{"a":3}`)
	next := contextWindowOverrides()
	if next["a"] != 3 {
		t.Fatalf("should re-parse after the env var changes, got %v", next)
	}
	if ptr(next) == ptr(first) {
		t.Fatal("should switch to a fresh parse after the env var changes")
	}

	t.Setenv("AUTODEEP_CONTEXT_WINDOWS", `not-json`)
	if got := contextWindowOverrides(); got != nil {
		t.Fatalf("malformed input should be ignored entirely (nil), got %v", got)
	}
}

// TestHistoryByteLimit verifies oversized single entries are not written and do not evict existing history.
func TestHistoryByteLimit(t *testing.T) {
	h := New(time.Hour, 10)
	h.maxBytes = 128
	h.put("small", &historyEntry{input: []any{"ok"}})
	h.put("large", &historyEntry{input: []any{strings.Repeat("x", 256)}})
	if hasEntry(h, "large") || !hasEntry(h, "small") {
		t.Fatal("should reject an oversized single entry and keep the existing small one")
	}
	if h.usedBytes > h.maxBytes {
		t.Fatalf("cache usage %d exceeds cap %d", h.usedBytes, h.maxBytes)
	}
}

// TestHistoryTTLAndMax verifies TTL and the capacity cap.
func TestHistoryTTLAndMax(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h := New(time.Hour, 2)
	h.now = func() time.Time { return base }

	h.put("a", &historyEntry{input: []any{"a"}})
	h.now = func() time.Time { return base.Add(30 * time.Minute) }
	h.put("b", &historyEntry{input: []any{"b"}})
	h.now = func() time.Time { return base.Add(90 * time.Minute) } // a has expired
	h.put("c", &historyEntry{input: []any{"c"}})
	if hasEntry(h, "a") {
		t.Fatal("expired entry a should be purged")
	}
	if !hasEntry(h, "b") || !hasEntry(h, "c") {
		t.Fatal("unexpired entries should be kept")
	}

	// Capacity cap: after two more puts only the newest 2 entries remain.
	h.now = func() time.Time { return base.Add(95 * time.Minute) }
	h.put("d", &historyEntry{input: []any{"d"}})
	h.put("e", &historyEntry{input: []any{"e"}})
	if h.Len() != 2 {
		t.Fatalf("entries after capacity cap = %d, want 2", h.Len())
	}
	if hasEntry(h, "b") || hasEntry(h, "c") {
		t.Fatal("the oldest b/c should be evicted")
	}
	if !hasEntry(h, "d") || !hasEntry(h, "e") {
		t.Fatal("the newest d/e should be kept")
	}
}

// TestHistoryChainCompact verifies the cache stores deltas rather than the full history per turn:
// with 5 turns of 2000-char filler, full storage would use ~30k and delta storage ~10k.
func TestHistoryChainCompact(t *testing.T) {
	h := New(time.Hour, 100)
	filler := strings.Repeat("f", 2000)
	prev := ""
	for i := 0; i < 5; i++ {
		id := "resp_" + itoaApprox(i)
		h.Remember(&Turn{
			Parent: prev,
			Input:  []any{msgItem("user", filler)},
		}, id, []any{msgItem("assistant", "ok")})
		prev = id
	}
	if h.Len() != 5 {
		t.Fatalf("cache entries = %d, want 5", h.Len())
	}
	// Full storage: 1+2+3+4+5 = 15 copies of filler ~= 30k bytes; delta storage: 5 copies ~= 10k.
	if used := h.usedBytes; used > 16000 {
		t.Fatalf("cache uses %d bytes; delta storage should be far below the ~30k full copy (deltas, not full)", used)
	}
}

// TestHistoryCheckpointSurvivesEviction verifies checkpoints:
// after a parent entry is evicted, as long as the latest snapshot remains, continuation can still rebuild the full history.
func TestHistoryCheckpointSurvivesEviction(t *testing.T) {
	h := New(time.Hour, 100)
	h.checkpointEvery = 2 // create two checkpoints within 5 turns

	prev := ""
	ids := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		id := "resp_" + itoaApprox(i)
		text := "turn " + itoaApprox(i)
		if i == 0 {
			text = "Remember codeword ZEBRA42"
		}
		h.Remember(&Turn{Parent: prev, Input: []any{msgItem("user", text)}}, id,
			[]any{msgItem("assistant", "ok")})
		prev = id
		ids = append(ids, id)
	}

	// Evict the oldest three entries (including the depth-0 root): the last entry's checkpoint should still allow continuation.
	historyDrop(h, ids[:3]...)

	payload := map[string]any{"input": "What is the codeword?"}
	outcome, msg := h.Replay(payload, ids[4], "glm-5.3-flash", 320000)
	if outcome != OK {
		t.Fatalf("with a checkpoint, continuation should work, got outcome=%v (%s)", outcome, msg)
	}
	if !hasItemText(payload["input"].([]any), "ZEBRA42") {
		t.Fatalf("the opening codeword should survive continuation: %v", payload["input"])
	}
}

// TestHistoryBrokenChainIsExplicit verifies a broken chain (parent evicted, no checkpoint) returns
// NotFound instead of sending a half history upstream (which would be silent amnesia).
func TestHistoryBrokenChainIsExplicit(t *testing.T) {
	h := New(time.Hour, 100) // default interval 8: a 3-turn chain has no checkpoint
	prev := ""
	ids := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		id := "resp_" + itoaApprox(i)
		h.Remember(&Turn{Parent: prev, Input: []any{msgItem("user", "turn "+itoaApprox(i))}}, id,
			[]any{msgItem("assistant", "ok")})
		prev = id
		ids = append(ids, id)
	}

	historyDrop(h, ids[0])
	payload := map[string]any{"input": "What is the codeword?"}
	if outcome, _ := h.Replay(payload, ids[2], "glm-5.3-flash", 320000); outcome != NotFound {
		t.Fatalf("a broken chain should return NotFound, got %v", outcome)
	}
	if _, ok := payload["input"].(string); !ok {
		t.Fatalf("payload must not be rewritten on NotFound: %v", payload["input"])
	}
}

// TestReplayBodyBytesCeiling verifies the byte gate from issue #7:
// the upstream silently cuts the head of bodies around 196 KB; with pure English the token estimate
// (1.6 B/token) only fires at 320k and cannot catch it; replay must reject / trim by bytes early.
func TestReplayBodyBytesCeiling(t *testing.T) {
	newChain := func(t *testing.T) (*Store, string) {
		t.Helper()
		h := New(time.Hour, 10)
		h.Remember(&Turn{Input: []any{msgItem("user", "opening codeword ZEBRA42")}}, "resp_0",
			[]any{msgItem("assistant", "ok")})
		return h, "resp_0"
	}
	// 250 KB ASCII: token estimate ~156k (well below the stated 320k), but bytes already exceed 196,608.
	big := strings.Repeat("a", 250000)

	t.Run("reject by default and explain the byte cap", func(t *testing.T) {
		h, prev := newChain(t)
		payload := map[string]any{"input": []any{msgItem("user", big)}}
		outcome, msg := h.Replay(payload, prev, "glm-5.3-flash", 320000)
		if outcome != TooLong {
			t.Fatalf("a 250 KB body should return TooLong, got %v", outcome)
		}
		if !strings.Contains(msg, "bytes") || !strings.Contains(msg, "issue #7") {
			t.Fatalf("the error should explain the byte gate and issue #7, got: %s", msg)
		}
		if !strings.Contains(msg, "contextWindow") {
			t.Fatalf("the error should still carry contextWindow so clients can locate it: %s", msg)
		}
	})

	t.Run("truncation auto trims the oversized middle", func(t *testing.T) {
		// 60 turns of 5 KB each: total body ~300 KB, but history can be dropped in segments,
		// unlike "a single message itself over the limit" (which can only return TooLong).
		h := New(time.Hour, 100)
		h.Remember(&Turn{Input: []any{msgItem("user", "opening codeword ZEBRA42")}}, "resp_0",
			[]any{msgItem("assistant", "ok")})
		prev := "resp_0"
		chunk := strings.Repeat("b", 5000)
		for i := range 60 {
			id := "resp_" + itoaApprox(i+1)
			h.Remember(&Turn{Parent: prev, Input: []any{msgItem("user", chunk)}}, id,
				[]any{msgItem("assistant", "ok")})
			prev = id
		}
		payload := map[string]any{
			"input":      []any{msgItem("user", "latest question")},
			"truncation": "auto",
		}
		outcome, msg := h.Replay(payload, prev, "glm-5.3-flash", 320000)
		if outcome != OK {
			t.Fatalf("truncation:auto should succeed, got %v (%s)", outcome, msg)
		}
		items, _ := payload["input"].([]any)
		if !hasItemText(items, "ZEBRA42") {
			t.Fatalf("the head should survive trimming: %v", items)
		}
		if !hasItemText(items, "omitted") {
			t.Fatalf("an omission marker should be inserted after trimming: %v", items)
		}
		raw, err := json.Marshal(payload["input"])
		if err != nil {
			t.Fatalf("failed to marshal trimmed result: %v", err)
		}
		if limit := ContextBodyBytes(); limit > 0 && len(raw) > limit {
			t.Fatalf("trimmed input still has %d bytes, over the cap %d", len(raw), limit)
		}
	})

	t.Run("env var can disable the byte gate", func(t *testing.T) {
		t.Setenv("AUTODEEP_CONTEXT_BODY_BYTES", "0")
		h, prev := newChain(t)
		payload := map[string]any{"input": []any{msgItem("user", big)}}
		if outcome, msg := h.Replay(payload, prev, "glm-5.3-flash", 320000); outcome != OK {
			t.Fatalf("with the byte gate off it should pass (tokens under the limit), got %v (%s)", outcome, msg)
		}
	})
}

// TestSetBodyLimitOverridesEnv locks the precedence: console setting > env var > default.
//
// The issue #7 cap is now pushed by the server in each request's settings snapshot; the env var remains for
// probe CLI / unit tests without a server. SetBodyLimit(0) must fall back to the env var,
// otherwise tests pollute each other (the classic global-atomic pitfall).
func TestSetBodyLimitOverridesEnv(t *testing.T) {
	t.Setenv("AUTODEEP_CONTEXT_BODY_BYTES", "12345")
	if got := ContextBodyBytes(); got != 12345 {
		t.Fatalf("env var not applied: %d", got)
	}
	SetBodyLimit(40000)
	t.Cleanup(func() { SetBodyLimit(0) })
	if got := ContextBodyBytes(); got != 40000 {
		t.Fatalf("runtime override not applied: %d (want 40000)", got)
	}
	SetBodyLimit(0)
	if got := ContextBodyBytes(); got != 12345 {
		t.Fatalf("after clearing the override it should return to the env var: %d (want 12345)", got)
	}
}
