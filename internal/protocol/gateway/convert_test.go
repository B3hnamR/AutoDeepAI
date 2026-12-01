package gateway

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"autodeepai/internal/platform/jsonx"
)

// This file directly covers the conversion layer itself.
//
// These functions were previously only exercised indirectly by internal/server end-to-end cases (package coverage 13%),
// and breaking a branch only alarmed via "an integration test that happened to reach it". Filled in per function here:
// the convention is "invalid/missing input returns zero or a clear error, never panic" — upstream field types are unstable,
// and this layer must not turn one odd shape into a 500 for the whole request.

// raw marshals any value into json.RawMessage, sparing manual escaping.
func raw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("serialize: %v", err)
	}
	return b
}

func f64(v float64) *float64 { return &v }

// --- Anthropic → Chat ---

func TestAnthropicToChatPayload(t *testing.T) {
	req := &AnthropicRequest{
		Model:         "claude-x",
		MaxTokens:     256,
		Temperature:   f64(0.3),
		StopSequences: []string{"END"},
		System:        raw(t, []any{map[string]any{"type": "text", "text": "You are an assistant"}}),
		Messages: []AnthropicMessage{
			{Role: "user", Content: raw(t, []any{
				map[string]any{"type": "text", "text": "look at the image"},
				map[string]any{"type": "image", "source": map[string]any{
					"type": "base64", "media_type": "image/jpeg", "data": "AAAA",
				}},
			})},
			{Role: "assistant", Content: raw(t, []any{
				map[string]any{"type": "text", "text": "look it up"},
				map[string]any{"type": "tool_use", "id": "tu_1", "name": "lookup",
					"input": map[string]any{"q": "x"}},
			})},
			{Role: "user", Content: raw(t, []any{
				map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": "result"},
			})},
		},
		Thinking:   raw(t, map[string]any{"type": "enabled", "budget_tokens": 8000}),
		ToolChoice: raw(t, map[string]any{"type": "auto"}),
		Tools: []AnthropicTool{{
			Name: "lookup", Description: "lookup",
			InputSchema: raw(t, map[string]any{"type": "object"}),
		}},
	}

	out, err := AnthropicToChatPayload(req, "glm-5.3-flash")
	if err != nil {
		t.Fatalf("conversion failed: %v", err)
	}
	if out["model"] != "glm-5.3-flash" || out["max_tokens"] != 256 {
		t.Fatalf("base fields not mapped: %#v", out)
	}
	if out["temperature"] != 0.3 {
		t.Fatalf("temperature = %v", out["temperature"])
	}
	if got := out["reasoning_effort"]; got != "medium" {
		t.Fatalf("reasoning_effort = %v, want medium", got)
	}
	if got := out["tool_choice"]; !equalJSON(got, "auto") {
		t.Fatalf("tool_choice = %#v", got)
	}

	msgs, _ := out["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("message count = %d, want 4 (system + user + assistant + tool): %#v", len(msgs), msgs)
	}
	if m0 := msgs[0].(map[string]any); m0["role"] != "system" || m0["content"] != "You are an assistant" {
		t.Fatalf("bad system message: %#v", m0)
	}
	// user text + image merge into one multimodal message.
	u := msgs[1].(map[string]any)
	parts, _ := u["content"].([]any)
	if len(parts) != 2 {
		t.Fatalf("user multimodal part count = %d: %#v", len(parts), u)
	}
	img := parts[1].(map[string]any)
	if img["type"] != "image_url" {
		t.Fatalf("image part type = %v", img["type"])
	}
	if url := img["image_url"].(map[string]any)["url"]; url != "data:image/jpeg;base64,AAAA" {
		t.Fatalf("image data URL = %v", url)
	}
	// assistant tool_use becomes tool_calls.
	a := msgs[2].(map[string]any)
	calls, _ := a["tool_calls"].([]any)
	if len(calls) != 1 {
		t.Fatalf("assistant tool_calls = %#v", a)
	}
	fn := calls[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "lookup" || fn["arguments"] != `{"q":"x"}` {
		t.Fatalf("tool_call arguments = %#v", fn)
	}
	// tool_result becomes role=tool.
	tr := msgs[3].(map[string]any)
	if tr["role"] != "tool" || tr["tool_call_id"] != "tu_1" || tr["content"] != "result" {
		t.Fatalf("tool message = %#v", tr)
	}
}

func TestAnthropicToChatPayloadRejectsEmpty(t *testing.T) {
	_, err := AnthropicToChatPayload(&AnthropicRequest{Model: "m"}, "m")
	if err == nil {
		t.Fatal("no messages should error instead of sending empty messages upstream")
	}
}

func TestAnthropicEffort(t *testing.T) {
	cases := []struct {
		name string
		req  *AnthropicRequest
		want string
	}{
		{"nil request", nil, ""},
		{"no thinking", &AnthropicRequest{}, ""},
		{"output_config priority", &AnthropicRequest{
			OutputConfig: &struct {
				Effort string `json:"effort"`
			}{Effort: "HIGH"},
			Thinking: raw(t, map[string]any{"type": "disabled"}),
		}, "high"},
		{"disabled → none", &AnthropicRequest{
			Thinking: raw(t, map[string]any{"type": "disabled"}),
		}, "none"},
		{"enabled no budget -> empty", &AnthropicRequest{
			Thinking: raw(t, map[string]any{"type": "enabled"}),
		}, ""},
		{"budget < 4096 -> low", &AnthropicRequest{
			Thinking: raw(t, map[string]any{"type": "enabled", "budget_tokens": 1024}),
		}, "low"},
		{"budget 4096~16383 -> medium", &AnthropicRequest{
			Thinking: raw(t, map[string]any{"type": "enabled", "budget_tokens": 8000}),
		}, "medium"},
		{"budget 16384~32767 -> high", &AnthropicRequest{
			Thinking: raw(t, map[string]any{"type": "enabled", "budget_tokens": 32000}),
		}, "high"},
		{"budget 32768~65535 -> xhigh", &AnthropicRequest{
			Thinking: raw(t, map[string]any{"type": "enabled", "budget_tokens": 40000}),
		}, "xhigh"},
		{"budget >= 65536 -> max", &AnthropicRequest{
			Thinking: raw(t, map[string]any{"type": "enabled", "budget_tokens": 80000}),
		}, "max"},
		{"thinking not an object", &AnthropicRequest{Thinking: raw(t, "enabled")}, ""},
		{"unknown type", &AnthropicRequest{
			Thinking: raw(t, map[string]any{"type": "weird"}),
		}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := AnthropicEffort(c.req); got != c.want {
				t.Fatalf("AnthropicEffort = %q, want %q", got, c.want)
			}
		})
	}
}

func TestAppendAnthropicMessage(t *testing.T) {
	t.Run("string content", func(t *testing.T) {
		var msgs []any
		if err := AppendAnthropicMessage(&msgs, AnthropicMessage{Role: "user", Content: raw(t, "hi")}); err != nil {
			t.Fatalf("conversion failed: %v", err)
		}
		if len(msgs) != 1 || msgs[0].(map[string]any)["content"] != "hi" {
			t.Fatalf("result = %#v", msgs)
		}
	})

	t.Run("empty role defaults user", func(t *testing.T) {
		var msgs []any
		_ = AppendAnthropicMessage(&msgs, AnthropicMessage{Content: raw(t, "hi")})
		if msgs[0].(map[string]any)["role"] != "user" {
			t.Fatalf("role = %v", msgs[0].(map[string]any)["role"])
		}
	})

	t.Run("assistant only tool_use", func(t *testing.T) {
		var msgs []any
		err := AppendAnthropicMessage(&msgs, AnthropicMessage{Role: "assistant", Content: raw(t, []any{
			map[string]any{"type": "tool_use", "id": "t1", "name": "f", "input": map[string]any{}},
		})})
		if err != nil {
			t.Fatalf("conversion failed: %v", err)
		}
		if len(msgs) != 1 {
			t.Fatalf("should produce 1 message: %#v", msgs)
		}
	})

	t.Run("all-empty assistant produces no message", func(t *testing.T) {
		var msgs []any
		_ = AppendAnthropicMessage(&msgs, AnthropicMessage{Role: "assistant", Content: raw(t, []any{
			map[string]any{"type": "text", "text": ""},
		})})
		if len(msgs) != 0 {
			t.Fatalf("empty assistant should produce no message: %#v", msgs)
		}
	})

	t.Run("document without image data degrades to text", func(t *testing.T) {
		var msgs []any
		_ = AppendAnthropicMessage(&msgs, AnthropicMessage{Role: "user", Content: raw(t, []any{
			map[string]any{"type": "document", "title": "contract.pdf", "source": map[string]any{
				"type": "base64", "media_type": "application/pdf", "data": "AAAA",
			}},
		})})
		parts := msgs[0].(map[string]any)["content"].([]any)
		if got := parts[0].(map[string]any)["text"]; got != "[document] contract.pdf" {
			t.Fatalf("degraded text = %v", got)
		}
	})

	// OpenAI requires role=tool right after an assistant with tool_calls; Anthropic often puts
	// tool_result and follow-up text in one user message, so tool must be sent before text.
	t.Run("tool_result before text in the same message", func(t *testing.T) {
		var msgs []any
		err := AppendAnthropicMessage(&msgs, AnthropicMessage{Role: "user", Content: raw(t, []any{
			map[string]any{"type": "text", "text": "additional note"},
			map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": "result"},
		})})
		if err != nil {
			t.Fatalf("conversion failed: %v", err)
		}
		if len(msgs) != 2 {
			t.Fatalf("message count = %d, want tool + user: %#v", len(msgs), msgs)
		}
		if role := msgs[0].(map[string]any)["role"]; role != "tool" {
			t.Fatalf("first should be tool, got %v: %#v", role, msgs)
		}
		if role := msgs[1].(map[string]any)["role"]; role != "user" {
			t.Fatalf("second should be user, got %v: %#v", role, msgs)
		}
	})

	t.Run("content neither string nor array", func(t *testing.T) {
		var msgs []any
		if err := AppendAnthropicMessage(&msgs, AnthropicMessage{Role: "user", Content: raw(t, 42)}); err == nil {
			t.Fatal("should return an error")
		}
	})
}

func TestAnthropicSystemText(t *testing.T) {
	cases := []struct {
		name string
		in   json.RawMessage
		want string
	}{
		{"empty", nil, ""},
		{"string", raw(t, "  sys  "), "sys"},
		{"text blocks array", raw(t, []any{
			map[string]any{"type": "text", "text": "A"},
			map[string]any{"type": "image", "source": map[string]any{}},
			map[string]any{"type": "text", "text": "B"},
		}), "A\nB"},
		{"invalid JSON", json.RawMessage(`{bad`), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := AnthropicSystemText(c.in); got != c.want {
				t.Fatalf("AnthropicSystemText = %q, want %q", got, c.want)
			}
		})
	}
}

func TestAnthropicToolResultText(t *testing.T) {
	cases := []struct {
		name string
		in   map[string]any
		want string
	}{
		{"string", map[string]any{"content": "ok"}, "ok"},
		{"text block", map[string]any{"content": []any{
			map[string]any{"type": "text", "text": "A"},
			map[string]any{"type": "text", "text": "B"},
		}}, "A\nB"},
		{"image block degrades", map[string]any{"content": []any{
			map[string]any{"type": "image"},
		}}, "[image omitted]"},
		{"unexpected structure", map[string]any{"content": 42}, ""},
		{"missing", map[string]any{}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := AnthropicToolResultText(c.in); got != c.want {
				t.Fatalf("= %q, want %q", got, c.want)
			}
		})
	}
}

func TestAnthropicToolChoice(t *testing.T) {
	cases := []struct {
		name string
		in   json.RawMessage
		want any
	}{
		{"empty", nil, nil},
		{"auto", raw(t, map[string]any{"type": "auto"}), "auto"},
		{"any → required", raw(t, map[string]any{"type": "any"}), "required"},
		{"none", raw(t, map[string]any{"type": "none"}), "none"},
		{"tool with name", raw(t, map[string]any{"type": "tool", "name": "f"}),
			map[string]any{"type": "function", "function": map[string]any{"name": "f"}}},
		{"tool missing name", raw(t, map[string]any{"type": "tool"}), nil},
		{"unknown type", raw(t, map[string]any{"type": "weird"}), nil},
		{"invalid JSON", json.RawMessage(`{bad`), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := AnthropicToolChoice(c.in); !equalJSON(got, c.want) {
				t.Fatalf("= %#v, want %#v", got, c.want)
			}
		})
	}
}

// --- Chat → Anthropic ---

func TestChatToAnthropicMessage(t *testing.T) {
	out := map[string]any{
		"choices": []any{map[string]any{
			"finish_reason": "tool_calls",
			"message": map[string]any{
				"reasoning": "think first",
				"content":   "okay",
				"tool_calls": []any{
					map[string]any{"id": "c1", "function": map[string]any{
						"name": "lookup", "arguments": `{"q":"x"}`,
					}},
					map[string]any{"id": "c2", "function": map[string]any{
						"name": "broken", "arguments": `{not json`,
					}},
				},
			},
		}},
		"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 4},
	}

	msg := ChatToAnthropicMessage(out, "glm-5.3-flash")
	if msg["type"] != "message" || msg["role"] != "assistant" || msg["model"] != "glm-5.3-flash" {
		t.Fatalf("bad envelope fields: %#v", msg)
	}
	if msg["stop_reason"] != "tool_use" {
		t.Fatalf("stop_reason = %v", msg["stop_reason"])
	}
	content := msg["content"].([]any)
	// Order: thinking -> text -> tool_use x2
	if len(content) != 4 {
		t.Fatalf("content block count = %d: %#v", len(content), content)
	}
	if content[0].(map[string]any)["type"] != "thinking" {
		t.Fatalf("first block should be thinking: %#v", content[0])
	}
	if content[1].(map[string]any)["text"] != "okay" {
		t.Fatalf("text block = %#v", content[1])
	}
	tu := content[2].(map[string]any)
	if !equalJSON(tu["input"], map[string]any{"q": "x"}) {
		t.Fatalf("tool_use input = %#v", tu["input"])
	}
	// Invalid JSON arguments must keep the raw text and not be silently dropped.
	broken := content[3].(map[string]any)
	if !equalJSON(broken["input"], map[string]any{"_raw": `{not json`}) {
		t.Fatalf("invalid arguments kept no raw text: %#v", broken["input"])
	}
	usage := msg["usage"].(map[string]any)
	if usage["input_tokens"] != 3 || usage["output_tokens"] != 4 {
		t.Fatalf("usage = %#v", usage)
	}
}

func TestChatToAnthropicMessageEmpty(t *testing.T) {
	msg := ChatToAnthropicMessage(map[string]any{}, "m")
	content := msg["content"].([]any)
	if len(content) != 1 || content[0].(map[string]any)["type"] != "text" {
		t.Fatalf("an empty response should still have one text block (clients render by it): %#v", content)
	}
	if msg["stop_reason"] != "end_turn" {
		t.Fatalf("stop_reason = %v", msg["stop_reason"])
	}
}

func TestAnthropicStopReason(t *testing.T) {
	cases := map[string]string{
		"tool_calls":     "tool_use",
		"function_call":  "tool_use",
		"length":         "max_tokens",
		"content_filter": "end_turn",
		"stop":           "end_turn",
		"":               "end_turn",
	}
	for in, want := range cases {
		if got := AnthropicStopReason(in); got != want {
			t.Fatalf("AnthropicStopReason(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAnthropicTextLen(t *testing.T) {
	msg := map[string]any{"content": []any{
		map[string]any{"type": "text", "text": "ab"},
		map[string]any{"type": "thinking", "thinking": "abc"},
		map[string]any{"type": "tool_use", "input": map[string]any{}},
	}}
	if got := AnthropicTextLen(msg); got != 5 {
		t.Fatalf("AnthropicTextLen = %d, want 5 (counted by rune)", got)
	}
}

// --- Responses → Chat ---

func TestResponsesToChatPayload(t *testing.T) {
	payload := map[string]any{
		"instructions":      "You are an assistant",
		"max_output_tokens": float64(128),
		"temperature":       0.2,
		"reasoning":         map[string]any{"effort": "LOW"},
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{
				map[string]any{"type": "input_text", "text": "look it up for me"},
				map[string]any{"type": "input_image", "image_url": "https://x/y.png"},
			}},
			map[string]any{"type": "function_call", "call_id": "c0", "name": "lookup", "arguments": `{"q":"a"}`},
			map[string]any{"type": "function_call_output", "call_id": "c0", "output": map[string]any{"ok": true}},
			map[string]any{"type": "reasoning", "summary": "not fed back"},
		},
		"tools":       []any{map[string]any{"type": "function", "name": "lookup", "parameters": map[string]any{"type": "object"}}},
		"tool_choice": map[string]any{"type": "function", "name": "lookup"},
	}

	out, err := ResponsesToChatPayload(payload, "glm-5.3-flash")
	if err != nil {
		t.Fatalf("conversion failed: %v", err)
	}
	if out["model"] != "glm-5.3-flash" || out["max_tokens"] != 128 {
		t.Fatalf("base fields = %#v", out)
	}
	if out["reasoning_effort"] != "low" {
		t.Fatalf("reasoning_effort = %v (should be lowercased)", out["reasoning_effort"])
	}
	msgs := out["messages"].([]any)
	// instructions -> system; reasoning items in input are dropped.
	if len(msgs) != 4 {
		t.Fatalf("message count = %d: %#v", len(msgs), msgs)
	}
	if msgs[0].(map[string]any)["role"] != "system" {
		t.Fatalf("first should be system: %#v", msgs[0])
	}
	parts := msgs[1].(map[string]any)["content"].([]any)
	if len(parts) != 2 || parts[1].(map[string]any)["type"] != "image_url" {
		t.Fatalf("multimodal content = %#v", parts)
	}
	tool := msgs[3].(map[string]any)
	if tool["role"] != "tool" || tool["tool_call_id"] != "c0" {
		t.Fatalf("function_call_output not converted to a tool message: %#v", tool)
	}
	if got := tool["content"]; got != `{"ok":true}` {
		t.Fatalf("tool output = %v (should be JSON-serialized)", got)
	}
	if tc := out["tool_choice"]; !equalJSON(tc, map[string]any{
		"type": "function", "function": map[string]any{"name": "lookup"},
	}) {
		t.Fatalf("tool_choice = %#v", tc)
	}
}

// Parallel tool calls: consecutive function_call items must merge into one assistant message,
// otherwise tool messages do not follow an assistant with tool_calls and upstream rejects or mismatches.
func TestResponsesToChatParallelToolCalls(t *testing.T) {
	out, err := ResponsesToChatPayload(map[string]any{
		"input": []any{
			map[string]any{"type": "function_call", "call_id": "c0", "name": "a", "arguments": `{"x":1}`},
			map[string]any{"type": "function_call", "call_id": "c1", "name": "b", "arguments": `{"y":2}`},
			map[string]any{"type": "function_call_output", "call_id": "c0", "output": "r0"},
			map[string]any{"type": "function_call_output", "call_id": "c1", "output": "r1"},
		},
	}, "m")
	if err != nil {
		t.Fatalf("conversion failed: %v", err)
	}
	msgs := out["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("message count = %d, want assistant + 2 tool: %#v", len(msgs), msgs)
	}
	asst := msgs[0].(map[string]any)
	if asst["role"] != "assistant" {
		t.Fatalf("first should be assistant: %#v", asst)
	}
	calls := asst["tool_calls"].([]any)
	if len(calls) != 2 {
		t.Fatalf("assistant tool_calls = %d, want 2: %#v", len(calls), calls)
	}
	if id := calls[0].(map[string]any)["id"]; id != "c0" {
		t.Fatalf("tool_calls[0].id = %v", id)
	}
	if id := calls[1].(map[string]any)["id"]; id != "c1" {
		t.Fatalf("tool_calls[1].id = %v", id)
	}
	for i, want := range []string{"c0", "c1"} {
		tool := msgs[i+1].(map[string]any)
		if tool["role"] != "tool" || tool["tool_call_id"] != want {
			t.Fatalf("tool message %d = %#v", i, tool)
		}
	}
}

func TestResponsesToChatPayloadStringInput(t *testing.T) {
	out, err := ResponsesToChatPayload(map[string]any{"input": "hi"}, "m")
	if err != nil {
		t.Fatalf("conversion failed: %v", err)
	}
	msgs := out["messages"].([]any)
	if len(msgs) != 1 || msgs[0].(map[string]any)["content"] != "hi" {
		t.Fatalf("string input should become one user message: %#v", msgs)
	}
}

func TestResponsesToChatPayloadNoInput(t *testing.T) {
	_, err := ResponsesToChatPayload(map[string]any{}, "m")
	if !errors.Is(err, ErrNoMessages) {
		t.Fatalf("err = %v, want ErrNoMessages", err)
	}
}

func TestResponsesInputContent(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want any
	}{
		{"string as-is", "hi", "hi"},
		{"nil", nil, ""},
		{"number", 3, ""},
		{"text block", []any{map[string]any{"type": "input_text", "text": "A"}},
			[]any{map[string]any{"type": "text", "text": "A"}}},
		{"refusal as text", []any{map[string]any{"type": "refusal", "refusal": "nope"}},
			[]any{map[string]any{"type": "text", "text": "nope"}}},
		{"empty array -> empty string", []any{}, ""},
		{"unrecognized block ignored", []any{map[string]any{"type": "weird"}}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ResponsesInputContent(c.in); !equalJSON(got, c.want) {
				t.Fatalf("= %#v, want %#v", got, c.want)
			}
		})
	}
}

// --- Chat → Responses ---

func TestChatToResponsesObject(t *testing.T) {
	chat := map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{
			"reasoning": "hmm",
			"content":   "answer",
			"tool_calls": []any{map[string]any{"id": "c1", "function": map[string]any{
				"name": "lookup", "arguments": `{"q":1}`,
			}}},
		}}},
		"usage": map[string]any{
			"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15,
			"completion_tokens_details": map[string]any{"reasoning_tokens": 2},
		},
	}
	resp := ChatToResponsesObject(chat, "glm-5.3-flash")
	if resp["object"] != "response" || resp["status"] != "completed" || resp["model"] != "glm-5.3-flash" {
		t.Fatalf("envelope fields = %#v", resp)
	}
	if resp["output_text"] != "answer" {
		t.Fatalf("output_text = %v", resp["output_text"])
	}
	if !strings.HasPrefix(resp["id"].(string), "resp_") {
		t.Fatalf("id = %v", resp["id"])
	}
	output := resp["output"].([]any)
	if len(output) != 3 {
		t.Fatalf("output item count = %d: %#v", len(output), output)
	}
	if output[0].(map[string]any)["type"] != "reasoning" {
		t.Fatalf("first item should be reasoning: %#v", output[0])
	}
	if output[2].(map[string]any)["type"] != "function_call" {
		t.Fatalf("third item should be function_call: %#v", output[2])
	}
	usage := resp["usage"].(map[string]any)
	if usage["input_tokens"] != 10 || usage["output_tokens"] != 5 || usage["total_tokens"] != 15 {
		t.Fatalf("usage = %#v", usage)
	}
	if d := usage["output_tokens_details"].(map[string]any); d["reasoning_tokens"] != 2 {
		t.Fatalf("reasoning_tokens = %#v", d)
	}
}

func TestChatToResponsesObjectEmpty(t *testing.T) {
	resp := ChatToResponsesObject(map[string]any{}, "m")
	output := resp["output"].([]any)
	if len(output) != 0 {
		t.Fatalf("an empty response should produce no output: %#v", output)
	}
	if resp["output_text"] != "" {
		t.Fatalf("output_text = %v", resp["output_text"])
	}
}

// --- Usage normalization ---

func TestParseUsage(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want Usage
	}{
		{"nil", nil, Usage{}},
		{"non-object", "x", Usage{}},
		{"chat shape", map[string]any{
			"prompt_tokens": 10, "completion_tokens": 4, "total_tokens": 14,
		}, Usage{PromptTokens: 10, CompletionTokens: 4, TotalTokens: 14}},
		{"responses shape", map[string]any{
			"input_tokens": 8, "output_tokens": 2,
		}, Usage{PromptTokens: 8, CompletionTokens: 2, TotalTokens: 10}},
		{"add when total missing", map[string]any{
			"prompt_tokens": 3, "completion_tokens": 7,
		}, Usage{PromptTokens: 3, CompletionTokens: 7, TotalTokens: 10}},
		{"cache hit (openai)", map[string]any{
			"prompt_tokens": 10, "completion_tokens": 1,
			"prompt_tokens_details": map[string]any{"cached_tokens": 6},
		}, Usage{PromptTokens: 10, CompletionTokens: 1, TotalTokens: 11, CachedTokens: 6}},
		{"cache hit (anthropic)", map[string]any{
			"input_tokens": 10, "output_tokens": 1, "cache_read_input_tokens": 9,
		}, Usage{PromptTokens: 10, CompletionTokens: 1, TotalTokens: 11, CachedTokens: 9}},
		{"reasoning tokens", map[string]any{
			"prompt_tokens": 1, "completion_tokens": 5,
			"completion_tokens_details": map[string]any{"reasoning_tokens": 4},
		}, Usage{PromptTokens: 1, CompletionTokens: 5, TotalTokens: 6, ReasoningTokens: 4}},
		{"cost", map[string]any{
			"prompt_tokens": 1, "completion_tokens": 1,
			"cost_details": map[string]any{"upstream_inference_cost": 0.25},
		}, Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2, Cost: 0.25}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ParseUsage(c.in); got != c.want {
				t.Fatalf("ParseUsage = %+v, want %+v", got, c.want)
			}
		})
	}
}

// Argument fragments of parallel tool calls may interleave: they must be placed by tool index,
// not written into tool#0 block (a block cannot be appended after close).
func TestAnthropicBlockWriterInterleavedToolCalls(t *testing.T) {
	type ev struct {
		name string
		body map[string]any
	}
	var events []ev
	b := NewAnthropicBlockWriter(func(name string, v any) {
		events = append(events, ev{name: name, body: v.(map[string]any)})
	})

	b.ToolCall(0, "t1", "lookup", `{"a"`)
	b.ToolCall(1, "t2", "other", `{"b"`)
	b.ToolCall(0, "", "", `:1}`)
	b.ToolCall(1, "", "", `:2}`)
	b.Finish()

	type block struct {
		id, name, args string
		closed         bool
	}
	var blocks []*block
	var open *block
	for _, e := range events {
		switch e.name {
		case "content_block_start":
			cb, _ := e.body["content_block"].(map[string]any)
			open = &block{id: jsonx.StrOf(cb["id"]), name: jsonx.StrOf(cb["name"])}
			blocks = append(blocks, open)
		case "content_block_delta":
			d, _ := e.body["delta"].(map[string]any)
			if jsonx.StrOf(d["type"]) == "input_json_delta" && open != nil {
				open.args += jsonx.StrOf(d["partial_json"])
			}
		case "content_block_stop":
			if open != nil {
				open.closed = true
				open = nil
			}
		}
	}
	if len(blocks) != 2 {
		t.Fatalf("tool block count = %d, want 2: %#v", len(blocks), blocks)
	}
	if blocks[0].id != "t1" || blocks[0].name != "lookup" || blocks[0].args != `{"a":1}` {
		t.Fatalf("tool#0 = %#v", blocks[0])
	}
	if blocks[1].id != "t2" || blocks[1].name != "other" || blocks[1].args != `{"b":2}` {
		t.Fatalf("tool#1 = %#v", blocks[1])
	}
	if !blocks[0].closed || !blocks[1].closed {
		t.Fatalf("all tool blocks must be closed: %#v", blocks)
	}
}

// --- Streaming block management ---

func TestAnthropicBlockWriter(t *testing.T) {
	type ev struct {
		name string
		body map[string]any
	}
	var events []ev
	b := NewAnthropicBlockWriter(func(name string, v any) {
		events = append(events, ev{name: name, body: v.(map[string]any)})
	})

	b.Thinking("think")
	b.Thinking("more") // no repeated open within the same block
	b.Text("answer")   // switching blocks closes the previous one first
	b.ToolCall(0, "t1", "lookup", `{"q":1}`)
	b.ToolCall(0, "t1", "lookup", "") // no repeated open for the same tool block
	b.ToolCall(1, "t2", "other", `{}`)
	b.Finish()
	b.Close() // idempotent: no event once closed

	var starts, stops, deltas int
	for _, e := range events {
		switch e.name {
		case "content_block_start":
			starts++
		case "content_block_stop":
			stops++
		case "content_block_delta":
			deltas++
		}
	}
	// thinking / text / tool / tool = 4 blocks
	if starts != 4 || stops != 4 {
		t.Fatalf("block count start=%d stop=%d, want 4/4: %#v", starts, stops, events)
	}
	// 2 thinking deltas + 1 text + 2 tool json = 5
	if deltas != 5 {
		t.Fatalf("delta count = %d, want 5", deltas)
	}
	// index must increase and match stop.
	last := -1
	for _, e := range events {
		if e.name != "content_block_start" {
			continue
		}
		if idx := jsonx.IntOf(e.body["index"]); idx <= last {
			t.Fatalf("block index not increasing: %d -> %d", last, idx)
		} else {
			last = idx
		}
	}
}

// TestAnthropicBlockWriterCloseKeepsToolsBuffered guards "error path does not flush tools".
//
// Arguments JSON may be half-received on a streaming error; emitting buffered tool blocks as complete would
// give clients unparsable input. Close only closes open blocks; Finish flushes.
func TestAnthropicBlockWriterCloseKeepsToolsBuffered(t *testing.T) {
	var events []string
	b := NewAnthropicBlockWriter(func(name string, _ any) { events = append(events, name) })

	b.ToolCall(0, "t1", "lookup", `{"a":1`)
	b.Close()
	for _, name := range events {
		if name == "content_block_start" {
			t.Fatal("Close should not emit buffered tool blocks (arguments JSON may be incomplete)")
		}
	}

	b.Finish()
	found := false
	for _, name := range events {
		if name == "content_block_start" {
			found = true
		}
	}
	if !found {
		t.Fatal("Finish should emit buffered tool blocks")
	}
}
