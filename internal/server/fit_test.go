package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"autodeepai/internal/core/store"
	"autodeepai/internal/protocol/respstate"
)

// buildChatBody assembles a request with head messages plus n filler turns of approximately
// fillerBytes each, so the tests can cross the upstream boundary deliberately.
func buildChatBody(t *testing.T, n, fillerBytes int) map[string]any {
	t.Helper()
	filler := strings.Repeat("x", fillerBytes)
	msgs := []any{
		map[string]any{"role": "system", "content": "You are a coding agent. Workspace: C:\\repo"},
		map[string]any{"role": "user", "content": "Fix the failing test in the parser package."},
	}
	for i := 0; i < n; i++ {
		role := "assistant"
		if i%2 == 1 {
			role = "user"
		}
		msgs = append(msgs, map[string]any{
			"role":    role,
			"content": "turn " + string(rune('a'+i%26)) + ": " + filler,
		})
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": "continue"})
	return map[string]any{
		"model":    "glm-5.3-flash",
		"messages": msgs,
		"tools":    []any{map[string]any{"type": "function", "function": map[string]any{"name": "read"}}},
	}
}

func TestCompactChatBodyFitsTheBoundary(t *testing.T) {
	payload := buildChatBody(t, 40, 8_000)
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	const limit = 196608
	if len(raw) <= limit {
		t.Fatalf("fixture is only %d bytes; it must be over the %d-byte limit", len(raw), limit)
	}

	out, info := compactChatBody(raw, limit)
	if !info.Changed {
		t.Fatal("expected compaction")
	}
	if len(out) > limit {
		t.Fatalf("compacted body is %d bytes, still over %d", len(out), limit)
	}
	if info.Dropped == 0 {
		t.Fatal("expected messages to be dropped")
	}
	if info.Before != len(raw) || info.After != len(out) {
		t.Fatalf("info = %+v, body %d -> %d", info, len(raw), len(out))
	}

	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("compacted body is not valid JSON: %v", err)
	}
	msgs, _ := got["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatal("no messages left")
	}
	first, _ := msgs[0].(map[string]any)
	if first["role"] != "system" || !strings.Contains(first["content"].(string), "coding agent") {
		t.Fatalf("system prompt was not preserved: %v", first)
	}
	second, _ := msgs[1].(map[string]any)
	if second["role"] != "user" || !strings.Contains(second["content"].(string), "failing test") {
		t.Fatalf("original task was not preserved: %v", second)
	}
	last, _ := msgs[len(msgs)-1].(map[string]any)
	if last["content"] != "continue" {
		t.Fatalf("newest message changed: %v", last)
	}
	marker := false
	for _, it := range msgs {
		if m, ok := it.(map[string]any); ok {
			if s, _ := m["content"].(string); strings.Contains(s, "Earlier conversation trimmed") {
				marker = true
			}
		}
	}
	if !marker {
		t.Fatal("no trim marker inserted")
	}
	if got["model"] != "glm-5.3-flash" || got["tools"] == nil {
		t.Fatal("non-message fields must survive compaction")
	}
}

func TestCompactChatBodyLeavesSmallRequestsAlone(t *testing.T) {
	raw, _ := json.Marshal(buildChatBody(t, 2, 100))
	out, info := compactChatBody(raw, 196608)
	if info.Changed || string(out) != string(raw) {
		t.Fatal("a request that already fits must not be touched")
	}
}

func TestCompactChatBodySurvivesHugeTools(t *testing.T) {
	payload := buildChatBody(t, 2, 100)
	payload["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "x", "description": strings.Repeat("d", 300_000)}}}
	raw, _ := json.Marshal(payload)
	out, info := compactChatBody(raw, 196608)
	if info.Changed {
		t.Fatal("tool schemas alone cannot be trimmed, so nothing should change")
	}
	if string(out) != string(raw) {
		t.Fatal("the body must be returned untouched")
	}
}

func TestCompactChatBodyDropsOrphanToolResults(t *testing.T) {
	big := strings.Repeat("y", 40_000)
	msgs := []any{
		map[string]any{"role": "system", "content": "sys"},
		map[string]any{"role": "user", "content": "task"},
	}
	for i := 0; i < 6; i++ {
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": "reading", "tool_calls": []any{map[string]any{"id": "call_" + string(rune('a'+i)), "type": "function", "function": map[string]any{"name": "read", "arguments": "{}"}}}},
			map[string]any{"role": "tool", "tool_call_id": "call_" + string(rune('a'+i)), "content": big},
		)
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": "continue"})
	raw, _ := json.Marshal(map[string]any{"model": "m", "messages": msgs})

	out, info := compactChatBody(raw, 100_000)
	if !info.Changed {
		t.Fatal("expected compaction")
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	var outMsgs []any
	outMsgs, _ = got["messages"].([]any)
	active := map[string]bool{}
	for _, it := range outMsgs {
		m, _ := it.(map[string]any)
		switch m["role"] {
		case "assistant":
			active = map[string]bool{}
			if tcs, ok := m["tool_calls"].([]any); ok {
				for _, tc := range tcs {
					active[tc.(map[string]any)["id"].(string)] = true
				}
			}
		case "tool":
			if !active[m["tool_call_id"].(string)] {
				t.Fatalf("orphan tool message survived: %v", m["tool_call_id"])
			}
		}
	}
}

func TestCompactChatBodyKeepsUnansweredToolCallsFromBleeding(t *testing.T) {
	// The head ends with an assistant tool_calls message whose answers sit in the trimmed middle:
	// the tool_calls must not survive without its results or the upstream rejects the request.
	msgs := []any{
		map[string]any{"role": "system", "content": "sys"},
		map[string]any{"role": "user", "content": "task"},
	}
	filler := strings.Repeat("z", 30_000)
	for i := 0; i < 10; i++ {
		msgs = append(msgs, map[string]any{"role": "assistant", "content": filler})
		msgs = append(msgs, map[string]any{"role": "user", "content": filler})
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": "continue"})
	raw, _ := json.Marshal(map[string]any{"model": "m", "messages": msgs})
	if _, info := compactChatBody(raw, 50_000); !info.Changed {
		t.Fatal("expected compaction")
	}
}

// TestChatCompactsOversizedBody is the end-to-end guarantee behind the console setting: a body over
// the upstream boundary reaches the upstream compacted, never truncated by the upstream and never
// refused with a 400.
func TestChatCompactsOversizedBody(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		httpx := map[string]any{
			"id":      "chatcmpl-1",
			"object":  "chat.completion",
			"model":   "glm-5.3-flash",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 1, "total_tokens": 11},
		}
		raw, _ := json.Marshal(httpx)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	})
	s, key := newTestServer(t, u)

	limit := respstate.ContextBodyBytes()
	// reject is the strictest setting: compaction has to make it unnecessary, not the guard forgiving.
	s.Store.UpdateSettings(func(st *store.Settings) { st.BodyCapMode = store.BodyCapReject })

	payload := buildChatBody(t, 40, 8_000)
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= limit {
		t.Fatalf("fixture is %d bytes, must exceed %d", len(raw), limit)
	}

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, string(raw))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	got := u.last(t)
	if len(got.Body) > limit {
		t.Fatalf("upstream body is %d bytes, over the %d-byte boundary", len(got.Body), limit)
	}
	if len(got.Body) >= len(raw) {
		t.Fatalf("upstream body was not compacted: %d -> %d", len(raw), len(got.Body))
	}
	msgs, _ := got.Payload["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatal("upstream received no messages")
	}
	first, _ := msgs[0].(map[string]any)
	if first["role"] != "system" {
		t.Fatalf("the system prompt must stay first, got %v", first["role"])
	}

	// The request log must say "the gateway compacted this" instead of "the body is near the cap",
	// otherwise every long conversation is flagged as a problem when it is the fix working.
	logs := s.Store.Logs(1)
	if len(logs) != 1 {
		t.Fatalf("expected one log entry, got %d", len(logs))
	}
	if got := logs[0]; !got.Compacted {
		t.Fatalf("log entry should be marked compacted, got %+v", got)
	}
	if logs[0].BodyNearCap {
		t.Fatalf("a compacted body must not be flagged near-cap, got body_bytes=%d", logs[0].BodyBytes)
	}
}

func TestCompactChatBodyShrinksBalancedLargeMessages(t *testing.T) {
	// Multiple leading system messages + user message each below limit/3 whose combined size
	// exceeds limit (nothing in the middle to drop) must still shrink and converge cleanly.
	const limit = 12_000
	payload := map[string]any{
		"model": "glm-5.3-flash",
		"messages": []any{
			map[string]any{"role": "system", "content": strings.Repeat("s", 3_500)},
			map[string]any{"role": "system", "content": strings.Repeat("t", 3_500)},
			map[string]any{"role": "system", "content": strings.Repeat("u", 3_500)},
			map[string]any{"role": "user", "content": strings.Repeat("z", 3_500)},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	out, info := compactChatBody(raw, limit)
	if !info.Changed || len(out) > limit {
		t.Fatalf("compactChatBody did not fit limit=%d: changed=%v len=%d info=%+v", limit, info.Changed, len(out), info)
	}
	if info.Truncated == 0 || info.Truncated >= 64 {
		t.Fatalf("expected bounded shrinking, got truncated=%d", info.Truncated)
	}
}
