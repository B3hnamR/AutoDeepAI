package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"

	"autodeepai/internal/platform/jsonx"
	"autodeepai/internal/protocol/gateway"
	"autodeepai/internal/upstream/deepai"
)

func TestResponsesNonStreamMapping(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
		  "id":"chatcmpl-2",
		  "choices":[{"index":0,"finish_reason":"tool_calls","message":{
		    "role":"assistant",
		    "reasoning":"need to call a tool",
		    "content":"one moment",
		    "tool_calls":[{"id":"call_7","type":"function",
		      "function":{"name":"lookup","arguments":"{\"q\":\"x\"}"}}]
		  }}],
		  "usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}
		}`)
	})
	s, key := newTestServer(t, u)

	body := `{
	  "model":"gpt-4o",
	  "instructions":"you are an assistant",
	  "max_output_tokens":128,
	  "input":[
	    {"type":"message","role":"user","content":[{"type":"input_text","text":"look it up for me"}]},
	    {"type":"function_call","call_id":"call_0","name":"lookup","arguments":"{\"q\":\"a\"}"},
	    {"type":"function_call_output","call_id":"call_0","output":"result A"}
	  ],
	  "tools":[{"type":"function","name":"lookup","description":"lookup",
	            "parameters":{"type":"object","properties":{"q":{"type":"string"}}}}]
	}`
	rec := do(t, s, http.MethodPost, "/v1/responses", key, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	// --- Upstream request mapping ---
	up := u.last(t)
	if up.Path != "/deepai_code/chat/completions" {
		t.Fatalf("non-responses models should route to the chat endpoint, got %q", up.Path)
	}
	if got, _ := up.Payload["max_tokens"].(float64); got != 128 {
		t.Fatalf("max_output_tokens should map to max_tokens, got %#v", up.Payload["max_tokens"])
	}
	msgs, _ := up.Payload["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("message count = %d, want 4 (system + user + assistant + tool): %#v", len(msgs), msgs)
	}
	if msgs[0].(map[string]any)["role"] != "system" {
		t.Fatalf("instructions should become the system message: %#v", msgs[0])
	}
	if msgs[0].(map[string]any)["content"] != "you are an assistant" {
		t.Fatalf("wrong instructions content: %#v", msgs[0])
	}
	if msgs[1].(map[string]any)["role"] != "user" {
		t.Fatalf("the second entry should be user: %#v", msgs[1])
	}
	asst := msgs[2].(map[string]any)
	calls, _ := asst["tool_calls"].([]any)
	if len(calls) != 1 || calls[0].(map[string]any)["id"] != "call_0" {
		t.Fatalf("function_call should convert to assistant.tool_calls: %#v", asst)
	}
	tool := msgs[3].(map[string]any)
	if tool["role"] != "tool" || tool["tool_call_id"] != "call_0" || tool["content"] != "result A" {
		t.Fatalf("function_call_output should convert to a tool message: %#v", tool)
	}
	tools, _ := up.Payload["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["function"].(map[string]any)["name"] != "lookup" {
		t.Fatalf("wrong tool mapping: %#v", up.Payload["tools"])
	}

	// --- Gateway response: synthesized Responses object ---
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	if out["object"] != "response" || out["status"] != "completed" {
		t.Fatalf("wrong response skeleton: %#v", out)
	}
	if id, _ := out["id"].(string); !strings.HasPrefix(id, "resp_") {
		t.Fatalf("wrong id prefix: %q", id)
	}
	if out["output_text"] != "one moment" {
		t.Fatalf("output_text = %v", out["output_text"])
	}
	items, _ := out["output"].([]any)
	if len(items) != 3 {
		t.Fatalf("output item count = %d, want 3 (reasoning/message/function_call): %#v", len(items), items)
	}
	if items[0].(map[string]any)["type"] != "reasoning" {
		t.Fatalf("the first item should be reasoning: %#v", items[0])
	}
	msgItem := items[1].(map[string]any)
	if msgItem["type"] != "message" {
		t.Fatalf("the second item should be message: %#v", msgItem)
	}
	parts, _ := msgItem["content"].([]any)
	if len(parts) != 1 || parts[0].(map[string]any)["type"] != "output_text" {
		t.Fatalf("wrong message.content structure: %#v", msgItem["content"])
	}
	fc := items[2].(map[string]any)
	if fc["type"] != "function_call" || fc["call_id"] != "call_7" || fc["name"] != "lookup" {
		t.Fatalf("wrong function_call item: %#v", fc)
	}
	if fc["arguments"] != `{"q":"x"}` {
		t.Fatalf("arguments should pass through unchanged: %v", fc["arguments"])
	}
	usage, _ := out["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 3 || usage["output_tokens"].(float64) != 4 {
		t.Fatalf("wrong usage mapping: %#v", usage)
	}
	if out["reasoning"] == nil {
		t.Fatal("with a reasoning chain present, a reasoning summary should be emitted")
	}
}

func TestResponsesStringInput(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}]}`)
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"gpt-4o","input":"give a string directly"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	msgs, _ := u.last(t).Payload["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("message count = %d, want 1: %#v", len(msgs), msgs)
	}
	if msgs[0].(map[string]any)["content"] != "give a string directly" {
		t.Fatalf("string input not mapped: %#v", msgs[0])
	}
}

func TestResponsesRejectsEmptyInput(t *testing.T) {
	s, key := newTestServer(t, nil)
	rec := do(t, s, http.MethodPost, "/v1/responses", key, `{"model":"gpt-4o"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
}

func TestResponsesStreamEventSequence(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range []string{
			`{"choices":[{"index":0,"delta":{"reasoning":"thinking"}}]}`,
			`{"choices":[{"index":0,"delta":{"content":"hello"}}]}`,
			`{"choices":[{"index":0,"delta":{"content":"world"}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2}}`,
			`[DONE]`,
		} {
			_, _ = io.WriteString(w, "data: "+c+"\n\n")
			w.(http.Flusher).Flush()
		}
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"gpt-4o","stream":true,"input":"hi"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	events := sseEvents(t, rec.Body.String())
	names := eventNames(events)
	if len(names) == 0 {
		t.Fatal("received no events")
	}
	if names[0] != "response.created" {
		t.Fatalf("first event = %q, want response.created", names[0])
	}
	if last := names[len(names)-1]; last != "response.completed" {
		t.Fatalf("last event = %q, want response.completed (all: %v)", last, names)
	}

	// All required event types present.
	for _, want := range []string{
		"response.output_item.added",
		"response.output_text.delta",
		"response.output_text.done",
		"response.completed",
	} {
		found := false
		for _, n := range names {
			if n == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing event %q: %v", want, names)
		}
	}

	// Concatenated text deltas should equal the full text.
	var text strings.Builder
	for _, e := range events {
		if e.Event == "response.output_text.delta" {
			if d, ok := e.JSON(t)["delta"].(string); ok {
				text.WriteString(d)
			}
		}
	}
	if text.String() != "helloworld" {
		t.Fatalf("concatenated text deltas = %q", text.String())
	}

	// response.completed must carry the full response object.
	var completed map[string]any
	for _, e := range events {
		if e.Event == "response.completed" {
			completed, _ = e.JSON(t)["response"].(map[string]any)
		}
	}
	if completed == nil {
		t.Fatal("response.completed lacks the response field")
	}
	if completed["status"] != "completed" {
		t.Fatalf("status = %v", completed["status"])
	}
	if completed["output_text"] != "helloworld" {
		t.Fatalf("output_text = %v", completed["output_text"])
	}
}

func TestResponsesFunctionCallStream(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range []string{
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"f","arguments":"{\"a\":"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`[DONE]`,
		} {
			_, _ = io.WriteString(w, "data: "+c+"\n\n")
			w.(http.Flusher).Flush()
		}
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"gpt-4o","stream":true,"input":"hi"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	events := sseEvents(t, rec.Body.String())
	var sawArgsDelta bool
	var completed map[string]any
	for _, e := range events {
		switch e.Event {
		case "response.function_call_arguments.delta":
			if strings.Contains(e.JSON(t)["delta"].(string), `{"a":`) {
				sawArgsDelta = true
			}
		case "response.completed":
			completed, _ = e.JSON(t)["response"].(map[string]any)
		}
	}
	if !sawArgsDelta {
		t.Fatalf("missing tool arguments delta event: %v", eventNames(events))
	}
	if completed == nil {
		t.Fatal("missing response.completed")
	}
	items, _ := completed["output"].([]any)
	if len(items) != 1 {
		t.Fatalf("output item count = %d: %#v", len(items), items)
	}
	fc := items[0].(map[string]any)
	if fc["type"] != "function_call" || fc["call_id"] != "call_1" {
		t.Fatalf("wrong function_call item: %#v", fc)
	}
	if fc["arguments"] != `{"a":1}` {
		t.Fatalf("argument fragments not concatenated: %v", fc["arguments"])
	}
}

// The pass-through path must rewrite model to the external model name.
//
// The historical implementation rewrote the parsed object but wrote the original data
// string back to the client, so the rewrite was silently dropped — clients saw the upstream's internal model name.
func TestResponsesPassthroughRewritesModel(t *testing.T) {
	const internal = "upstream-internal-model"
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range []string{
			`{"type":"response.created","response":{"id":"resp_1","model":"` + internal + `","status":"in_progress"}}`,
			`{"type":"response.output_text.delta","delta":"hi"}`,
			`{"type":"response.completed","response":{"id":"resp_1","model":"` + internal + `","status":"completed","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`,
			`[DONE]`,
		} {
			_, _ = io.WriteString(w, "data: "+c+"\n\n")
			w.(http.Flusher).Flush()
		}
	})
	s, key := newTestServer(t, u)
	// Only models with api=openai-responses in the catalog take the pass-through branch.
	s.Store.SetModels([]deepai.Model{{ID: "resp-model", API: "openai-responses"}}, "resp-model")

	rec := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"resp-model","stream":true,"input":"hi"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if got := u.last(t).Path; got != "/deepai_code/responses" {
		t.Fatalf("responses models should pass through to the upstream /responses, got %q", got)
	}

	events := sseEvents(t, rec.Body.String())
	if len(events) == 0 {
		t.Fatal("pass-through produced no events")
	}
	for _, e := range events {
		if e.Data == "" || e.Data == sseDone {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(e.Data), &obj); err != nil {
			t.Fatalf("downstream event is not valid JSON: %q", e.Data)
		}
		if jsonx.StrOf(obj["model"]) == internal {
			t.Fatalf("top-level model not rewritten: %s", e.Data)
		}
		if resp, ok := obj["response"].(map[string]any); ok && jsonx.StrOf(resp["model"]) == internal {
			t.Fatalf("response.model not rewritten: %s", e.Data)
		}
	}
}

// Responses' reasoning.effort must be translated to chat's reasoning_effort:
// failing to map silently drops the caller's reasoning effort.
func TestResponsesReasoningEffortMapping(t *testing.T) {
	cases := []struct {
		name    string
		payload map[string]any
		want    string
	}{
		{"official shape", map[string]any{"model": "m", "input": "hi", "reasoning": map[string]any{"effort": "medium"}}, "medium"},
		{"string form", map[string]any{"model": "m", "input": "hi", "reasoning": "high"}, "high"},
		{"case normalization", map[string]any{"model": "m", "input": "hi", "reasoning": map[string]any{"effort": " LOW "}}, "low"},
		{"no reasoning", map[string]any{"model": "m", "input": "hi"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := gateway.ResponsesToChatPayload(c.payload, "m")
			if err != nil {
				t.Fatalf("translate: %v", err)
			}
			got, _ := out["reasoning_effort"].(string)
			if got != c.want {
				t.Fatalf("reasoning_effort = %q, want %q", got, c.want)
			}
		})
	}
}

// TestResponsesOutputSortedByOutputIndex guards the order of response.output.
//
// The upstream may stream tool call fragments before the text (tools first); while complete()'s closing order
// is fixed "text -> reasoning -> tools". Without re-sorting by output_index, the final output would place
// text before tools, contradicting the output_index reported in the stream.
func TestResponsesOutputSortedByOutputIndex(t *testing.T) {
	rec := httptest.NewRecorder()
	g := newResponsesStreamGen(newSSEWriter(rec), "m")
	g.toolCall(0, "call_a", "a", `{"x":1}`)
	g.toolCall(1, "call_b", "b", `{"y":2}`)
	g.textDelta("done")
	g.complete(gateway.Usage{})

	if len(g.output) != 3 {
		t.Fatalf("output = %d items, want 3", len(g.output))
	}
	idxs := make([]int, 0, len(g.output))
	wantIdx := []int{0, 1, 2}
	for _, it := range g.output {
		idxs = append(idxs, it.index)
	}
	sort.Ints(idxs)
	if !slices.Equal(idxs, wantIdx) {
		t.Fatalf("output_index set = %v, want %v", idxs, wantIdx)
	}
	types := make([]string, 0, 3)
	for _, it := range g.sortedOutput() {
		m, _ := it.(map[string]any)
		typ, _ := m["type"].(string)
		types = append(types, typ)
	}
	want := []string{"function_call", "function_call", "message"}
	if strings.Join(types, ",") != strings.Join(want, ",") {
		t.Fatalf("output type order = %v, want %v", types, want)
	}
}
