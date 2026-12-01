package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"autodeepai/internal/protocol/gateway"
)

// anthropicChatResponse is a standard OpenAI chat response returned by the upstream (with
// reasoning and a tool call).
const anthropicChatResponse = `{
  "id": "chatcmpl-1",
  "object": "chat.completion",
  "model": "glm-5.3-flash",
  "choices": [{
    "index": 0,
    "finish_reason": "tool_calls",
    "message": {
      "role": "assistant",
      "reasoning": "check the weather first",
      "content": "let me look it up",
      "tool_calls": [{
        "id": "call_1",
        "type": "function",
        "function": {"name": "get_weather", "arguments": "{\"city\":\"SF\"}"}
      }]
    }
  }],
  "usage": {"prompt_tokens": 11, "completion_tokens": 22, "total_tokens": 33}
}`

// gateway.AnthropicRequest is a typical Claude Code request covering system / images / tools / stops.
const anthropicRequestBody = `{
  "model": "claude-sonnet-4",
  "max_tokens": 512,
  "temperature": 0.3,
  "stop_sequences": ["\n\nHuman:"],
  "system": [{"type":"text","text":"you are an assistant"},{"type":"text","text":"keep answers short"}],
  "messages": [
    {"role":"user","content":[
      {"type":"text","text":"what is this?"},
      {"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAA"}}
    ]}
  ],
  "tools": [{
    "name": "get_weather",
    "description": "look up the weather",
    "input_schema": {"type":"object","properties":{"city":{"type":"string"}}}
  }],
  "tool_choice": {"type":"any"}
}`

func TestAnthropicBlockingRoundTrip(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, anthropicChatResponse)
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/messages", key, anthropicRequestBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	// --- Upstream request: the Anthropic -> OpenAI mapping ---
	up := u.last(t)
	if up.Path != "/deepai_code/chat/completions" {
		t.Fatalf("upstream path = %q", up.Path)
	}
	if got := up.Header.Get("Api-Key"); got != "upstream-key" {
		t.Fatalf("upstream Api-Key = %q", got)
	}
	if got, _ := up.Payload["model"].(string); got == "" || got == "claude-sonnet-4" {
		t.Fatalf("model should be rewritten to a catalog model, got %q", got)
	}
	if got, _ := up.Payload["max_tokens"].(float64); got != 512 {
		t.Fatalf("max_tokens = %v", up.Payload["max_tokens"])
	}
	if got, _ := up.Payload["temperature"].(float64); got != 0.3 {
		t.Fatalf("temperature = %v", up.Payload["temperature"])
	}
	if got, _ := up.Payload["stream"].(bool); got {
		t.Fatal("a non-streaming request should not carry stream=true")
	}
	if stops, _ := up.Payload["stop"].([]any); len(stops) != 1 || stops[0] != "\n\nHuman:" {
		t.Fatalf("stop_sequences not mapped: %#v", up.Payload["stop"])
	}
	if got, _ := up.Payload["tool_choice"].(string); got != "required" {
		t.Fatalf("tool_choice any should map to required, got %#v", up.Payload["tool_choice"])
	}

	msgs, _ := up.Payload["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("message count = %d, want 2 (system + user): %#v", len(msgs), msgs)
	}
	sys := msgs[0].(map[string]any)
	if sys["role"] != "system" {
		t.Fatalf("first message should be system: %#v", sys)
	}
	// The two system text blocks are joined with "\n".
	if got, _ := sys["content"].(string); got != "you are an assistant\nkeep answers short" {
		t.Fatalf("bad system concatenation: %q", got)
	}
	user := msgs[1].(map[string]any)
	parts, _ := user["content"].([]any)
	if len(parts) != 2 {
		t.Fatalf("user content block count = %d, want 2 (text + image): %#v", len(parts), parts)
	}
	if parts[1].(map[string]any)["type"] != "image_url" {
		t.Fatalf("image block should become image_url: %#v", parts[1])
	}
	imgURL := parts[1].(map[string]any)["image_url"].(map[string]any)["url"]
	if imgURL != "data:image/png;base64,AAA" {
		t.Fatalf("bad image URL concatenation: %v", imgURL)
	}
	tools, _ := up.Payload["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools count = %d", len(tools))
	}
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "get_weather" || fn["description"] != "look up the weather" {
		t.Fatalf("bad tool definition mapping: %#v", fn)
	}
	if fn["parameters"] == nil {
		t.Fatal("input_schema should map to parameters")
	}

	// --- Gateway response: the OpenAI -> Anthropic mapping ---
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	if out["type"] != "message" || out["role"] != "assistant" {
		t.Fatalf("bad response skeleton: %#v", out)
	}
	if id, _ := out["id"].(string); !strings.HasPrefix(id, "msg_") {
		t.Fatalf("bad id prefix: %q", id)
	}
	if out["stop_reason"] != "tool_use" {
		t.Fatalf("tool_calls should map to stop_reason=tool_use, got %v", out["stop_reason"])
	}

	content, _ := out["content"].([]any)
	if len(content) != 3 {
		t.Fatalf("content block count = %d, want 3 (thinking + text + tool_use): %#v", len(content), content)
	}
	if b := content[0].(map[string]any); b["type"] != "thinking" || b["thinking"] != "check the weather first" {
		t.Fatalf("bad reasoning block: %#v", b)
	}
	if b := content[1].(map[string]any); b["type"] != "text" || b["text"] != "let me look it up" {
		t.Fatalf("bad text block: %#v", b)
	}
	tool := content[2].(map[string]any)
	if tool["type"] != "tool_use" || tool["id"] != "call_1" || tool["name"] != "get_weather" {
		t.Fatalf("bad tool block: %#v", tool)
	}
	input, _ := tool["input"].(map[string]any)
	if input["city"] != "SF" {
		t.Fatalf("tool arguments should be parsed into an object: %#v", tool["input"])
	}

	usage, _ := out["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 11 || usage["output_tokens"].(float64) != 22 {
		t.Fatalf("bad usage mapping: %#v", usage)
	}
}

func TestAnthropicStreamEventSequence(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		chunks := []string{
			`{"choices":[{"index":0,"delta":{"reasoning":"th"}}]}`,
			`{"choices":[{"index":0,"delta":{"reasoning":"ink"}}]}`,
			`{"choices":[{"index":0,"delta":{"content":"hello"}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_9","function":{"name":"f","arguments":"{\"a\""}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":":1}"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":9}}`,
			`[DONE]`,
		}
		for _, c := range chunks {
			_, _ = io.WriteString(w, "data: "+c+"\n\n")
			w.(http.Flusher).Flush()
		}
	})
	s, key := newTestServer(t, u)

	body := `{"model":"claude-sonnet-4","max_tokens":64,"stream":true,
	  "messages":[{"role":"user","content":"hi"}]}`
	rec := do(t, s, http.MethodPost, "/v1/messages", key, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q", ct)
	}
	if got, _ := u.last(t).Payload["stream"].(bool); !got {
		t.Fatal("the upstream should receive stream=true")
	}

	events := sseEvents(t, rec.Body.String())
	names := eventNames(events)
	if len(names) < 5 {
		t.Fatalf("too few events: %v", names)
	}
	if names[0] != "message_start" {
		t.Fatalf("first event should be message_start, got %v", names)
	}
	if last := names[len(names)-1]; last != "message_stop" {
		t.Fatalf("last event should be message_stop, got %q", last)
	}

	// Every content_block_start must have a paired content_block_stop, with increasing index.
	var openIdx, starts, stops []float64
	for _, e := range events {
		m := e.JSON(t)
		switch e.Event {
		case "content_block_start":
			idx := m["index"].(float64)
			starts = append(starts, idx)
			openIdx = append(openIdx, idx)
			// Before opening a new block, the previous one must already be closed.
			if len(openIdx) > 1 {
				t.Fatalf("blocks %v left open when new block %v started", openIdx[:len(openIdx)-1], idx)
			}
		case "content_block_stop":
			idx := m["index"].(float64)
			stops = append(stops, idx)
			if len(openIdx) == 0 || openIdx[len(openIdx)-1] != idx {
				t.Fatalf("content_block_stop index=%v does not match open block %v", idx, openIdx)
			}
			openIdx = openIdx[:len(openIdx)-1]
		}
	}
	if len(openIdx) != 0 {
		t.Fatalf("unclosed content blocks: %v", openIdx)
	}
	if len(starts) != 3 {
		t.Fatalf("content block count = %d, want 3 (thinking/text/tool): %v", len(starts), starts)
	}
	for i, idx := range starts {
		if idx != float64(i) {
			t.Fatalf("block indexes should increase consecutively, got %v", starts)
		}
	}

	// Verify key deltas: reasoning, text, and tool argument fragments.
	var sawThinking, sawText, sawToolArgs bool
	for _, e := range events {
		if e.Event != "content_block_delta" {
			continue
		}
		delta, _ := e.JSON(t)["delta"].(map[string]any)
		switch delta["type"] {
		case "thinking_delta":
			sawThinking = true
		case "text_delta":
			if delta["text"] == "hello" {
				sawText = true
			}
		case "input_json_delta":
			if strings.Contains(delta["partial_json"].(string), `{"a"`) {
				sawToolArgs = true
			}
		}
	}
	if !sawThinking || !sawText || !sawToolArgs {
		t.Fatalf("missing delta events: thinking=%v text=%v tool=%v", sawThinking, sawText, sawToolArgs)
	}

	// message_delta must carry stop_reason and usage.
	var sawDelta bool
	for _, e := range events {
		if e.Event != "message_delta" {
			continue
		}
		sawDelta = true
		m := e.JSON(t)
		d, _ := m["delta"].(map[string]any)
		if d["stop_reason"] != "tool_use" {
			t.Fatalf("stop_reason = %v, want tool_use", d["stop_reason"])
		}
		usage, _ := m["usage"].(map[string]any)
		if usage["input_tokens"].(float64) != 5 || usage["output_tokens"].(float64) != 9 {
			t.Fatalf("usage not passed through: %#v", usage)
		}
	}
	if !sawDelta {
		t.Fatal("missing message_delta event")
	}
}

func TestAnthropicStopReasonMapping(t *testing.T) {
	cases := map[string]string{
		"tool_calls":     "tool_use",
		"function_call":  "tool_use",
		"length":         "max_tokens",
		"stop":           "end_turn",
		"content_filter": "end_turn",
		"":               "end_turn",
	}
	for in, want := range cases {
		if got := gateway.AnthropicStopReason(in); got != want {
			t.Errorf("finish_reason=%q -> %q, want %q", in, got, want)
		}
	}
}

func TestAnthropicRejectsEmptyMessages(t *testing.T) {
	s, key := newTestServer(t, nil)
	rec := do(t, s, http.MethodPost, "/v1/messages", key, `{"model":"m","max_tokens":10,"messages":[]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	if out["type"] != "error" {
		t.Fatalf("should return an Anthropic-style error: %#v", out)
	}
}

func TestAnthropicRejectsWrongMethod(t *testing.T) {
	s, key := newTestServer(t, nil)
	if rec := do(t, s, http.MethodGet, "/v1/messages", key, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET should return 405, got %d", rec.Code)
	}
}

func TestAnthropicToolResultBecomesToolRole(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}]}`)
	})
	s, key := newTestServer(t, u)

	// assistant emits tool_use, user replies tool_result: it should expand into
	// assistant(tool_calls) + a tool message.
	body := `{"model":"m","max_tokens":10,"messages":[
	  {"role":"assistant","content":[
	    {"type":"text","text":"done"},
	    {"type":"tool_use","id":"call_1","name":"get_weather","input":{"city":"SH"}}
	  ]},
	  {"role":"user","content":[
	    {"type":"tool_result","tool_use_id":"call_1","content":[{"type":"text","text":"sunny 30C"}]}
	  ]}
	]}`
	if rec := do(t, s, http.MethodPost, "/v1/messages", key, body); rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	msgs, _ := u.last(t).Payload["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("message count = %d, want 2: %#v", len(msgs), msgs)
	}
	asst := msgs[0].(map[string]any)
	if asst["role"] != "assistant" || asst["content"] != "done" {
		t.Fatalf("bad assistant message: %#v", asst)
	}
	calls, _ := asst["tool_calls"].([]any)
	if len(calls) != 1 {
		t.Fatalf("tool_calls count = %d", len(calls))
	}
	if got := calls[0].(map[string]any)["function"].(map[string]any)["arguments"]; got != `{"city":"SH"}` {
		t.Fatalf("bad tool argument serialization: %v", got)
	}
	tool := msgs[1].(map[string]any)
	if tool["role"] != "tool" || tool["tool_call_id"] != "call_1" || tool["content"] != "sunny 30C" {
		t.Fatalf("bad tool_result mapping: %#v", tool)
	}
}

func TestAnthropicToolChoiceMapping(t *testing.T) {
	cases := []struct {
		raw  string
		want any
	}{
		{`{"type":"auto"}`, "auto"},
		{`{"type":"any"}`, "required"},
		{`{"type":"none"}`, "none"},
		{`{"type":"tool","name":"f"}`, `map`},
		{`{"type":"tool"}`, nil},    // missing name should be ignored
		{`{"type":"unknown"}`, nil}, // unknown types ignored
		{``, nil},                   // empty
	}
	for _, c := range cases {
		var raw []byte
		if c.raw != "" {
			raw = []byte(c.raw)
		}
		got := gateway.AnthropicToolChoice(raw)
		if c.want == `map` {
			m, ok := got.(map[string]any)
			if !ok || m["type"] != "function" {
				t.Errorf("%s -> %#v, want a function object", c.raw, got)
			}
			continue
		}
		if got != c.want {
			t.Errorf("%s -> %#v, want %#v", c.raw, got, c.want)
		}
	}
}

func TestAnthropicSystemTextExtraction(t *testing.T) {
	cases := map[string]string{
		``:               `""`,
		`"plain string"`: "plain string",
		`[{"type":"text","text":"a"},{"type":"image"}]`: "a",
	}
	for raw, want := range cases {
		var got string
		if want == `""` {
			got = gateway.AnthropicSystemText([]byte(raw))
			if got != "" {
				t.Errorf("%q -> %q, want empty", raw, got)
			}
			continue
		}
		got = gateway.AnthropicSystemText([]byte(raw))
		if got != want {
			t.Errorf("%q -> %q, want %q", raw, got, want)
		}
	}
}

func TestAnthropicCountTokensMonotonic(t *testing.T) {
	s, key := newTestServer(t, nil)

	small := decodeJSON[map[string]any](t, do(t, s, http.MethodPost, "/v1/messages/count_tokens", key,
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`).Body.Bytes())
	big := decodeJSON[map[string]any](t, do(t, s, http.MethodPost, "/v1/messages/count_tokens", key,
		`{"model":"m","messages":[{"role":"user","content":"`+strings.Repeat("this is a fairly long piece of text.", 200)+`"}]}`).Body.Bytes())

	smallN, _ := small["input_tokens"].(float64)
	bigN, _ := big["input_tokens"].(float64)
	if smallN <= 0 {
		t.Fatalf("the estimate should be > 0, got %v", smallN)
	}
	if bigN <= smallN {
		t.Fatalf("longer input should estimate more tokens (%v vs %v)", bigN, smallN)
	}
}

func TestAnthropicUpstreamErrorMapping(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"bad key","code":"invalid_api_key"}}`)
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/messages", key,
		`{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	// Only one account and auth failed: the upstream status code is returned after retries are exhausted.
	if rec.Code == http.StatusOK {
		t.Fatalf("auth failure should not return 200: %s", rec.Body.String())
	}
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	if out["type"] != "error" {
		t.Fatalf("should return an Anthropic-style error: %#v", out)
	}
	errBody, _ := out["error"].(map[string]any)
	if errBody["message"] == "" {
		t.Fatalf("error message is empty: %#v", out)
	}
}

// Anthropic's thinking / output_config.effort must map to the upstream reasoning_effort:
// previously it was parsed and then discarded, silently downgrading the caller's requested
// reasoning effort to the upstream default.
func TestAnthropicEffortMapping(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"output_config wins", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"output_config":{"effort":"high"}}`, "high"},
		{"thinking disabled", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"disabled"}}`, "none"},
		{"small budget", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"enabled","budget_tokens":2048}}`, "low"},
		{"medium budget", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"enabled","budget_tokens":8000}}`, "medium"},
		{"large budget", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"enabled","budget_tokens":32000}}`, "high"},
		{"enabled without budget", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"enabled"}}`, ""},
		{"neither present", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var req gateway.AnthropicRequest
			if err := json.Unmarshal([]byte(c.body), &req); err != nil {
				t.Fatalf("parse request: %v", err)
			}
			payload, err := gateway.AnthropicToChatPayload(&req, "m")
			if err != nil {
				t.Fatalf("translate: %v", err)
			}
			got, _ := payload["reasoning_effort"].(string)
			if got != c.want {
				t.Fatalf("reasoning_effort = %q, want %q", got, c.want)
			}
		})
	}
}
