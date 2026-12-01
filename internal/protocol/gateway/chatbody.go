package gateway

import "encoding/json"

// Pure functions to "coerce the chat request body into the desktop shape": upstream occasionally rejects
// pure user-only requests with "This request is not one DeepAI Code sends.", and the
// gateway then adds a system message (or trims fields wholesale) and retries.
//
// Part of the same protocol adaptation as the rest of internal/gateway: stdlib only, no HTTP /
// store / pool. It previously lived in internal/deepai (transport), so the caller (server) depended on the
// whole upstream client package for one shape patch.

// DefaultSystemPrompt is the fallback prompt used when filling in a system message.
//
// Upstream request validation since 0.3.19 only accepts "the shape DeepAI Code sends"; the desktop sends
// a system prompt and tools on every request; pure user-only requests occasionally get a 400
// invalid_request_error. Here only a system message is added, user content is not rewritten;
// existing system / developer messages are kept as-is, never replaced.
const DefaultSystemPrompt = "You are a helpful AI assistant. Answer the user's request directly."

// desktopChatKeys is "fields the desktop sends ∪ knobs that change sampling/usage".
//
// Used only as a fallback after upstream rejects with "This request is not one DeepAI Code sends.";
// the normal path still passes the client original fields through.
//
// Measured against the desktop (0.3.20; 0.3.41 on 2026-11-18, 0.3.43 on 2026-11-21, 0.3.44 / 0.3.45 on 2026-11-22, 0.3.47 on 2026-11-23, 0.3.48 / 0.3.50 on 2026-11-24,
// rechecked with 0.3.52 on 2026-11-25; pi runtime is 1.3.0 throughout, 0.3.50 `openai-completions.js` only added `extra_content` backfill,
// the 0.3.52 top-level copy has exactly that version sha256 (`f0dd1d00…`), request body fields unchanged;
// rechecked with 0.3.53 on 2026-11-27: top-level copy is still the same `f0dd1d00…`, request field set unchanged;
// rechecked with 0.3.54 on 2026-11-30: top-level copy is still `f0dd1d00…` (nested dsh-llm-pi-ai bumped to pi-ai 1.5.2), request field set unchanged)
// Every chat request sends:
//
//	model / messages / stream / stream_options / store=false /
//	max_completion_tokens / temperature / tools / tool_choice /
//	reasoning_effort("none" when a reasoning model has thinking off)
//
// So store must stay whitelisted (early versions missed it, and reordering left one fewer field than the desktop).
// As for seed / service_tier / top_p / stop / prompt_cache_key: the desktop does not send them,
// but they are explicit sampling/usage params from gateway callers; dropping them silently changes semantics, so keep them.
var desktopChatKeys = map[string]bool{
	"model":                 true,
	"messages":              true,
	"tools":                 true,
	"tool_choice":           true,
	"parallel_tool_calls":   true,
	"max_tokens":            true,
	"max_completion_tokens": true,
	"temperature":           true,
	"top_p":                 true,
	"stop":                  true,
	"stream":                true,
	"stream_options":        true,
	"store":                 true,
	"seed":                  true,
	"service_tier":          true,
	"reasoning_effort":      true,
	"prompt_cache_key":      true,
}

// ChatBodyFallback coerces the chat request body into the desktop shape for retry after a 400.
//
// Rules:
//   - keep only whitelisted fields;
//   - ensure the first message is system (insert the default prompt when missing).
//
// ok=false means the body cannot be parsed / has no messages and is not worth retrying.
func ChatBodyFallback(body []byte, systemPrompt string) ([]byte, bool) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, false
	}
	msgs, ok := payload["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return nil, false
	}
	if systemPrompt == "" {
		systemPrompt = DefaultSystemPrompt
	}

	strict := make(map[string]any, len(desktopChatKeys))
	for k, v := range payload {
		if desktopChatKeys[k] {
			strict[k] = v
		}
	}

	if !hasSystemMessage(msgs) {
		withSystem := make([]any, 0, len(msgs)+1)
		withSystem = append(withSystem, map[string]any{"role": "system", "content": systemPrompt})
		withSystem = append(withSystem, msgs...)
		strict["messages"] = withSystem
	}

	out, err := json.Marshal(strict)
	if err != nil {
		return nil, false
	}
	return out, true
}

func hasSystemMessage(msgs []any) bool {
	for _, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		if role == "system" || role == "developer" {
			return true
		}
	}
	return false
}

// EnsureSystemMessage only adds a default prompt when a system / developer message is missing.
//
// Difference from ChatBodyFallback: other fields are **untouched** here (no whitelist trimming),
// so it can run on the normal path without silently changing caller-supplied sampling params.
// inserted=true means the body was rewritten.
func EnsureSystemMessage(body []byte, systemPrompt string) ([]byte, bool) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, false
	}
	msgs, ok := payload["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return nil, false
	}
	if hasSystemMessage(msgs) {
		return body, false
	}
	if systemPrompt == "" {
		systemPrompt = DefaultSystemPrompt
	}
	withSystem := make([]any, 0, len(msgs)+1)
	withSystem = append(withSystem, map[string]any{"role": "system", "content": systemPrompt})
	withSystem = append(withSystem, msgs...)
	payload["messages"] = withSystem
	out, err := json.Marshal(payload)
	if err != nil {
		return nil, false
	}
	return out, true
}
