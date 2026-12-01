package gateway

import (
	"encoding/json"
	"strings"
	"time"

	"autodeepai/internal/platform/jsonx"
)

// --- Responses -> Chat ---

// ResponsesReasoningEffort extracts reasoning effort from a Responses request.
//
// Supports two forms: official {"reasoning":{"effort":"low"}} and a bare string.
func ResponsesReasoningEffort(payload map[string]any) string {
	switch v := payload["reasoning"].(type) {
	case map[string]any:
		return strings.ToLower(strings.TrimSpace(jsonx.StrOf(v["effort"])))
	case string:
		return strings.ToLower(strings.TrimSpace(v))
	}
	return ""
}

// ResponsesToChatPayload translates a Responses request into Chat Completions.
//
// Requests depending on upstream response state (`previous_response_id` / `conversation` /
// `item_reference`) error out here: the synthesis path only has what is in `input`, and
// silently ignoring these fields makes clients think "continuation succeeded" while context is truncated.
func ResponsesToChatPayload(payload map[string]any, modelID string) (map[string]any, error) {
	if p := StatefulParam(payload); p != "" {
		return nil, &StatefulParamError{Param: p}
	}
	out := map[string]any{
		"model":  modelID,
		"stream": jsonx.BoolOf(payload["stream"]),
	}
	if v, ok := payload["temperature"]; ok {
		out["temperature"] = v
	}
	if v, ok := payload["top_p"]; ok {
		out["top_p"] = v
	}
	if v := jsonx.IntOf(payload["max_output_tokens"]); v > 0 {
		out["max_tokens"] = v
	}
	if v, ok := payload["prompt_cache_key"]; ok {
		out["prompt_cache_key"] = v
	}
	// Responses reasoning.effort and chat reasoning_effort are the same knob.
	// Not mapping silently drops the caller reasoning effort (upstream runs the default).
	if effort := ResponsesReasoningEffort(payload); effort != "" {
		out["reasoning_effort"] = effort
	}

	messages := responsesInputMessages(payload)
	if len(messages) == 0 {
		return nil, ErrNoMessages
	}
	out["messages"] = messages

	if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
		converted := make([]any, 0, len(tools))
		for _, tv := range tools {
			t, ok := tv.(map[string]any)
			if !ok || jsonx.StrOf(t["type"]) != "function" {
				continue
			}
			fn := map[string]any{"name": jsonx.StrOf(t["name"])}
			if d := jsonx.StrOf(t["description"]); d != "" {
				fn["description"] = d
			}
			if p, ok := t["parameters"]; ok {
				fn["parameters"] = p
			}
			converted = append(converted, map[string]any{"type": "function", "function": fn})
		}
		if len(converted) > 0 {
			out["tools"] = converted
			if tc, ok := payload["tool_choice"]; ok {
				if mapped := ConvertResponsesToolChoice(tc); mapped != nil {
					out["tool_choice"] = mapped
				}
			}
		}
	}
	return out, nil
}

// responsesInputMessages expands Responses instructions + input into chat messages.
//
// Extracted only for readability and complexity: this is the core of "will history be lost",
// each branch corresponds to one item shape (message / function_call / function_call_output).
// Unrecognized item types (output-side entries like web_search_call, code_interpreter_call) are
// skipped: chat/completions cannot express them, and their user-visible conclusions usually are already in
// message items; item_reference, which really loses context, already errored at the entry.
func responsesInputMessages(payload map[string]any) []any {
	messages := make([]any, 0, 4)
	if instructions, ok := payload["instructions"].(string); ok && strings.TrimSpace(instructions) != "" {
		messages = append(messages, map[string]any{"role": "system", "content": instructions})
	}
	switch input := payload["input"].(type) {
	case string:
		messages = append(messages, map[string]any{"role": "user", "content": input})
	case []any:
		for _, itemv := range input {
			item, ok := itemv.(map[string]any)
			if !ok {
				if s, ok := itemv.(string); ok {
					messages = append(messages, map[string]any{"role": "user", "content": s})
				}
				continue
			}
			switch jsonx.StrOf(item["type"]) {
			case "message", "":
				role := jsonx.StrOf(item["role"])
				if role == "" {
					role = "user"
				}
				messages = append(messages, map[string]any{
					"role": role, "content": ResponsesInputContent(item["content"]),
				})
			case "function_call":
				appendResponsesFunctionCall(&messages, item)
			case "function_call_output":
				messages = append(messages, map[string]any{
					"role":         "tool",
					"tool_call_id": jsonx.FirstString(item["call_id"], item["id"]),
					"content":      ResponsesToolOutput(item["output"]),
				})
			case "reasoning":
				// Historical reasoning content is not fed back upstream (matching the client).
			default:
				// The rest are output-side entries (web_search_call / code_interpreter_call / ...),
				// which chat cannot express; skipping does not affect user-visible history.
			}
		}
	}
	return messages
}

func ResponsesInputContent(v any) any {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		parts := make([]any, 0, len(c))
		for _, pv := range c {
			p, ok := pv.(map[string]any)
			if !ok {
				continue
			}
			switch jsonx.StrOf(p["type"]) {
			case "input_text", "output_text", "text":
				if t := jsonx.StrOf(p["text"]); t != "" {
					parts = append(parts, map[string]any{"type": "text", "text": t})
				}
			case "input_image":
				if u := jsonx.StrOf(p["image_url"]); u != "" {
					parts = append(parts, map[string]any{
						"type": "image_url", "image_url": map[string]any{"url": u},
					})
				}
			case "refusal":
				if t := jsonx.StrOf(p["refusal"]); t != "" {
					parts = append(parts, map[string]any{"type": "text", "text": t})
				}
			}
		}
		if len(parts) == 0 {
			return ""
		}
		return parts
	}
	return ""
}

// appendResponsesFunctionCall merges function_call into the adjacent assistant message.
//
// Responses parallel tool calls are consecutive function_call items; making each its own
// assistant message yields assistant(call1) -> assistant(call2) -> tool(call1),
// while OpenAI requires role=tool right after an assistant with tool_calls.
// After merging, one assistant carries multiple tool_calls so later function_call_output maps correctly.
func appendResponsesFunctionCall(messages *[]any, item map[string]any) {
	call := map[string]any{
		"id": jsonx.FirstString(item["call_id"], item["id"]), "type": "function",
		"function": map[string]any{
			"name":      jsonx.StrOf(item["name"]),
			"arguments": jsonx.StrOf(item["arguments"]),
		},
	}
	if n := len(*messages); n > 0 {
		if last, ok := (*messages)[n-1].(map[string]any); ok && jsonx.StrOf(last["role"]) == "assistant" {
			if tcs, ok := last["tool_calls"].([]any); ok {
				last["tool_calls"] = append(tcs, call)
				return
			}
		}
	}
	*messages = append(*messages, map[string]any{
		"role": "assistant", "content": nil, "tool_calls": []any{call},
	})
}

func ResponsesToolOutput(v any) string {
	switch o := v.(type) {
	case string:
		return o
	case nil:
		return ""
	default:
		raw, err := json.Marshal(o)
		if err != nil {
			return ""
		}
		return string(raw)
	}
}

func ConvertResponsesToolChoice(v any) any {
	switch tc := v.(type) {
	case string:
		return tc
	case map[string]any:
		if jsonx.StrOf(tc["type"]) == "function" && jsonx.StrOf(tc["name"]) != "" {
			return map[string]any{"type": "function", "function": map[string]any{"name": jsonx.StrOf(tc["name"])}}
		}
	}
	return nil
}

// --- Chat -> Responses ---

// ChatToResponsesObject synthesizes a Responses object from a Chat Completions response.
func ChatToResponsesObject(chat map[string]any, publicModel string) map[string]any {
	output := make([]any, 0, 3)
	outputText := ""
	reasoningText := ""

	choices, _ := chat["choices"].([]any)
	if len(choices) > 0 {
		if cm, ok := choices[0].(map[string]any); ok {
			if msg, ok := cm["message"].(map[string]any); ok {
				if r := jsonx.StrOf(msg["reasoning"]); r != "" {
					reasoningText = r
					output = append(output, map[string]any{
						"type": "reasoning", "id": newID("rs"),
						"summary": []any{map[string]any{"type": "summary_text", "text": r}},
					})
				}
				if t := jsonx.StrOf(msg["content"]); t != "" {
					outputText = t
					output = append(output, map[string]any{
						"type": "message", "id": newID("msg"),
						"status": "completed", "role": "assistant",
						"content": []any{map[string]any{"type": "output_text", "text": t, "annotations": []any{}}},
					})
				}
				if tcs, ok := msg["tool_calls"].([]any); ok {
					for _, tcv := range tcs {
						tc, ok := tcv.(map[string]any)
						if !ok {
							continue
						}
						callID := jsonx.StrOf(tc["id"])
						name, args := "", ""
						if fn, ok := tc["function"].(map[string]any); ok {
							name = jsonx.StrOf(fn["name"])
							args = jsonx.StrOf(fn["arguments"])
						}
						output = append(output, map[string]any{
							"type": "function_call", "id": newID("fc"),
							"call_id": callID, "name": name, "arguments": args,
							"status": "completed",
						})
					}
				}
			}
		}
	}

	usage := ParseUsage(chat["usage"])
	resp := map[string]any{
		"id":                  newID("resp"),
		"object":              "response",
		"created_at":          time.Now().Unix(),
		"status":              "completed",
		"model":               publicModel,
		"output":              output,
		"output_text":         outputText,
		"parallel_tool_calls": true,
		"tool_choice":         "auto",
		"tools":               []any{},
		"usage": map[string]any{
			"input_tokens":          usage.PromptTokens,
			"output_tokens":         usage.CompletionTokens,
			"total_tokens":          usage.TotalTokens,
			"input_tokens_details":  map[string]any{"cached_tokens": usage.CachedTokens},
			"output_tokens_details": map[string]any{"reasoning_tokens": usage.ReasoningTokens},
		},
	}
	if reasoningText != "" {
		resp["reasoning"] = map[string]any{"summary": reasoningText}
	}
	return resp
}
