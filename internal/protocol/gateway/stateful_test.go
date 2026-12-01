package gateway

import (
	"errors"
	"testing"

	"autodeepai/internal/platform/jsonx"
)

// TestStatefulParam covers the three "needs upstream state" forms and their empty variants.
//
// The predicate must only accept forms that really carry state: `previous_response_id: ""` equals omission,
// so do not 400 because a client habitually sends an empty string.
func TestStatefulParam(t *testing.T) {
	cases := []struct {
		name    string
		payload map[string]any
		want    string
	}{
		{"no state field", map[string]any{"input": "hi"}, ""},
		{"empty previous_response_id", map[string]any{"previous_response_id": ""}, ""},
		{"null previous_response_id", map[string]any{"previous_response_id": nil}, ""},
		{"previous_response_id", map[string]any{"previous_response_id": "resp_1"}, "previous_response_id"},
		{"empty conversation string", map[string]any{"conversation": ""}, ""},
		{"empty conversation object", map[string]any{"conversation": map[string]any{}}, ""},
		{"conversation string", map[string]any{"conversation": "conv_1"}, "conversation"},
		{"conversation object", map[string]any{"conversation": map[string]any{"id": "conv_1"}}, "conversation"},
		{"item_reference", map[string]any{"input": []any{
			map[string]any{"type": "item_reference", "id": "msg_1"},
		}}, "item_reference"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := StatefulParam(c.payload); got != c.want {
				t.Fatalf("StatefulParam = %q, want %q", got, c.want)
			}
		})
	}
}

// TestResponsesToChatRejectsStateful verifies the synthesis path does not silently ignore continuation fields.
//
// The consequence of silent ignoring is "one Q&A": the client thinks continuation succeeded but the model only sees this turn
// input (the issue #5 amnesia).
func TestResponsesToChatRejectsStateful(t *testing.T) {
	payload := map[string]any{
		"model":                "glm-5.3-flash",
		"previous_response_id": "resp_abc",
		"input":                "What is CODE?",
	}
	_, err := ResponsesToChatPayload(payload, "glm-5.3-flash")
	var perr *StatefulParamError
	if !errors.As(err, &perr) || perr.Param != "previous_response_id" {
		t.Fatalf("err = %v, want StatefulParamError(previous_response_id)", err)
	}

	// Translation works without state fields.
	out, err := ResponsesToChatPayload(map[string]any{
		"model": "glm-5.3-flash", "input": "hi",
	}, "glm-5.3-flash")
	if err != nil {
		t.Fatalf("no state field should not error: %v", err)
	}
	if msgs, _ := out["messages"].([]any); len(msgs) != 1 {
		t.Fatalf("messages = %d, want 1", len(msgs))
	}
}

// TestResponsesInputMessagesPreservesHistory locks in per-item retention of multi-turn / tool history.
//
// This is the regression guard for "history lost by the translation layer": message / function_call /
// function_call_output must land in chat messages in order; reasoning and output-side
// entries (web_search_call etc.) are skipped by design.
func TestResponsesInputMessagesPreservesHistory(t *testing.T) {
	payload := map[string]any{
		"instructions": "You are an assistant",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "turn one"},
			map[string]any{"type": "reasoning", "summary": []any{map[string]any{"type": "summary_text", "text": "thought"}}},
			map[string]any{"type": "function_call", "call_id": "call_1", "name": "lookup", "arguments": `{"q":"x"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "result"},
			map[string]any{"type": "web_search_call", "id": "ws_1", "status": "completed"},
			map[string]any{"type": "message", "role": "assistant", "content": "answer"},
			map[string]any{"type": "message", "role": "user", "content": "turn two"},
		},
	}
	msgs := responsesInputMessages(payload)
	if len(msgs) != 6 {
		t.Fatalf("messages = %d, want 6", len(msgs))
	}
	roles := make([]string, 0, len(msgs))
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		roles = append(roles, jsonx.StrOf(mm["role"]))
	}
	want := []string{"system", "user", "assistant", "tool", "assistant", "user"}
	for i := range want {
		if roles[i] != want[i] {
			t.Fatalf("item %d role = %q, want %q (all: %v)", i, roles[i], want[i], roles)
		}
	}
	// tool items need tool_call_id, otherwise upstream treats them as plain messages.
	tool, _ := msgs[3].(map[string]any)
	if jsonx.StrOf(tool["tool_call_id"]) != "call_1" {
		t.Fatalf("tool_call_id = %v, want call_1", tool["tool_call_id"])
	}
}
