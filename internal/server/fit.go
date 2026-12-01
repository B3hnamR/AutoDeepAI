package server

import (
	"encoding/json"
	"log"
	"strings"
	"unicode/utf8"

	"autodeepai/internal/protocol/respstate"
)

// fit.go keeps requests under the upstream's silent-truncation boundary (issue #7) by compacting
// the conversation instead of failing it.
//
// The upstream starts dropping the *beginning* of any body larger than roughly 196 KB, which is
// exactly where the system prompt and the original task live. Clients such as agentic IDE plugins
// happily send 1 MB transcripts and then behave as if the conversation never happened. Neither
// accepting that body (silent amnesia) nor rejecting it (a 400 mid-run) is acceptable, so the
// gateway rebuilds the transcript: system prompt + first user message + the newest turns that fit,
// with a marker where the middle was cut.

const (
	// fitMarkerFormat is inserted at the trim point. It must use the user role: the upstream only
	// accepts a system message as the very first item, so a second one mid-body is a 400.
	fitMarkerFormat = "[gateway] Earlier conversation trimmed (%d messages omitted) to fit the upstream context window."
	// fitTruncSuffix replaces the part of a message that had to be cut.
	fitTruncSuffix = "\n...[gateway: %d bytes truncated]"
	// fitMinShrink is the smallest content worth keeping when a single message is cut.
	fitMinShrink = 512
)

// compactBeforeSend applies the compaction policy to one outbound request body.
//
// It never fails the request: when the body cannot be brought under the boundary (a single tool
// schema, a giant system prompt) it says so in the log and lets the max-size guard decide, which
// is why the console setting exists.
func compactBeforeSend(body []byte, path string) ([]byte, fitInfo) {
	limit := respstate.ContextBodyBytes()
	if limit <= 0 || len(body) <= limit {
		return body, fitInfo{Before: len(body), After: len(body)}
	}
	out, info := compactChatBody(body, limit)
	if info.Changed {
		log.Printf("compacted request to fit the upstream context window: endpoint=%s bytes=%d->%d messages_dropped=%d messages_truncated=%d limit=%d",
			path, info.Before, info.After, info.Dropped, info.Truncated, limit)
		return out, info
	}
	log.Printf("request body exceeds the upstream context window and cannot be compacted safely: endpoint=%s bytes=%d limit=%d",
		path, len(body), limit)
	return body, info
}

// fitInfo reports what compaction did, for the log line and the tests.
type fitInfo struct {
	Before, After int // request body bytes before/after
	Dropped       int // messages removed
	Truncated     int // messages whose content was shortened
	Changed       bool
}

// compactChatBody shrinks an oversized chat-style request body (messages[]) to fit limit bytes.
//
// It returns the original body unchanged when the request already fits, when the shape is not
// chat-style, or when the non-message overhead (tools, sampling params) alone exceeds the limit -
// in that last case there is nothing to trim that would not corrupt the request.
func compactChatBody(body []byte, limit int) ([]byte, fitInfo) {
	info := fitInfo{Before: len(body), After: len(body)}
	if limit <= 0 || len(body) <= limit {
		return body, info
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return body, info
	}
	rawMsgs, ok := payload["messages"].([]any)
	if !ok || len(rawMsgs) < 2 {
		return body, info
	}
	// Everything that is not a message (tool schemas, model, sampling params) cannot be trimmed and
	// still has to fit, so it is measured first and deducted from the budget.
	overhead := 0
	{
		probe := make(map[string]any, len(payload))
		for k, v := range payload {
			probe[k] = v
		}
		probe["messages"] = []any{}
		raw, err := json.Marshal(probe)
		if err != nil {
			return body, info
		}
		overhead = len(raw) + 256 // slack for the marker and JSON separators
	}
	budget := limit - overhead
	if budget < fitMinShrink*2 {
		return body, info
	}

	costs := make([]int, len(rawMsgs))
	for i, m := range rawMsgs {
		raw, err := json.Marshal(m)
		if err != nil {
			return body, info
		}
		costs[i] = len(raw) + 1
	}

	// Head = the leading system message(s) (the agent's instructions) plus the first user message
	// (the original task). Those are the two things worth protecting most.
	headEnd := 0
	for headEnd < len(rawMsgs) && isSystemLike(chatRole(rawMsgs[headEnd])) {
		headEnd++
	}
	if headEnd < len(rawMsgs) {
		headEnd++
	}
	used := 0
	for _, c := range costs[:headEnd] {
		used += c
	}
	// Tail = as many of the newest messages as still fit.
	tailStart := len(rawMsgs)
	for tailStart > headEnd && used+costs[tailStart-1] <= budget {
		used += costs[tailStart-1]
		tailStart--
	}
	if tailStart == len(rawMsgs) {
		tailStart = len(rawMsgs) - 1 // always keep the newest message; it is the actual turn
	}
	if tailStart < headEnd {
		tailStart = headEnd
	}

	dropped := tailStart - headEnd
	out := make([]any, 0, headEnd+1+len(rawMsgs)-tailStart)
	out = append(out, rawMsgs[:headEnd]...)
	if dropped > 0 {
		out = append(out, map[string]any{
			"role":    "user",
			"content": strings.Replace(fitMarkerFormat, "%d", itoa(dropped), 1),
		})
	}
	out = append(out, rawMsgs[tailStart:]...)
	out = sanitizeChatToolPairs(out)

	compact := func(msgs []any) []byte {
		next := make(map[string]any, len(payload))
		for k, v := range payload {
			next[k] = v
		}
		next["messages"] = msgs
		raw, err := json.Marshal(next)
		if err != nil {
			return nil
		}
		return raw
	}

	encoded := compact(out)
	if encoded == nil {
		return body, info
	}
	// The byte accounting above is an estimate: shrink the largest remaining messages until the
	// marshaled body really fits, so a caller never sees a body that is still over the boundary.
	truncated := 0
	for len(encoded) > limit && truncated < 64 {
		idx := largestShrinkable(out)
		if idx < 0 {
			break
		}
		excess := len(encoded) - limit
		cur := contentBytes(out[idx].(map[string]any))
		target := cur - excess - 64
		if target > limit/3 {
			target = limit / 3
		}
		if target >= cur-64 {
			target = cur / 2
		}
		if !shrinkMessage(out[idx], target) {
			break
		}
		truncated++
		encoded = compact(out)
		if encoded == nil {
			return body, info
		}
	}
	if len(encoded) > limit || len(encoded) >= len(body) {
		return body, info
	}
	info.After = len(encoded)
	info.Dropped = dropped
	info.Truncated = truncated
	info.Changed = true
	return encoded, info
}

// sanitizeChatToolPairs drops tool results whose assistant request was trimmed away, and removes
// tool_calls that no longer have an answer.
//
// The upstream requires every tool message to directly follow the assistant message that carries
// the matching tool_calls; trimming cuts at arbitrary message boundaries, so both halves of a pair
// can end up on different sides of the cut and turn the whole request into a 400.
func sanitizeChatToolPairs(msgs []any) []any {
	out := make([]any, 0, len(msgs))
	active := map[string]struct{}{}
	for i, it := range msgs {
		m, ok := it.(map[string]any)
		if !ok {
			out = append(out, it)
			active = map[string]struct{}{}
			continue
		}
		switch chatRole(m) {
		case "assistant":
			active = map[string]struct{}{}
			tcs, _ := m["tool_calls"].([]any)
			for _, tc := range tcs {
				if id := toolCallID(tc); id != "" {
					active[id] = struct{}{}
				}
			}
			out = append(out, m)
		case "tool":
			id := jsonStr(m["tool_call_id"])
			if _, ok := active[id]; !ok {
				continue // its assistant was trimmed: drop it, otherwise the upstream answers 400
			}
			delete(active, id)
			out = append(out, m)
		default:
			if !isSystemLike(chatRole(m)) {
				active = map[string]struct{}{}
			}
			out = append(out, m)
		}
		_ = i
	}
	return out
}

// largestShrinkable returns the index of the message with the most content bytes that can still be
// shortened, or -1 when every remaining message is already small.
func largestShrinkable(msgs []any) int {
	// The newest message carries the turn that is actually being answered, so it is only cut when
	// nothing older is left to give.
	best, bestLen := -1, 0
	for i, it := range msgs {
		if i == len(msgs)-1 {
			continue
		}
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		n := contentBytes(m)
		if n > fitMinShrink && n > bestLen {
			best, bestLen = i, n
		}
	}
	if best >= 0 || len(msgs) == 0 {
		return best
	}
	if m, ok := msgs[len(msgs)-1].(map[string]any); ok && contentBytes(m) > fitMinShrink {
		return len(msgs) - 1
	}
	return -1
}

// shrinkMessage cuts one message's text content down so the resulting string (including the
// truncation marker) fits within cap bytes and is strictly shorter than before.
func shrinkMessage(it any, cap int) bool {
	m, ok := it.(map[string]any)
	if !ok {
		return false
	}
	s, ok := m["content"].(string)
	if !ok {
		return false
	}
	// Reserve room for the marker so the shortened string does not exceed cap and trigger a no-op loop.
	suffixMax := len(fitTruncSuffix) + 12
	cut := cap - suffixMax
	if cut < fitMinShrink {
		cut = fitMinShrink
	}
	if len(s) <= cut+suffixMax {
		return false
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	next := s[:cut] + strings.Replace(fitTruncSuffix, "%d", itoa(len(s)-cut), 1)
	if len(next) >= len(s) {
		return false
	}
	m["content"] = next
	return true
}

// contentBytes is the size of a message's text content (0 for multimodal arrays).
func contentBytes(m map[string]any) int {
	if s, ok := m["content"].(string); ok {
		return len(s)
	}
	return 0
}

// chatRole returns a message's role.
func chatRole(it any) string {
	m, ok := it.(map[string]any)
	if !ok {
		return ""
	}
	return jsonStr(m["role"])
}

// isSystemLike reports whether role is one of the instruction roles.
func isSystemLike(role string) bool {
	return role == "system" || role == "developer"
}

// jsonStr returns a JSON string value, or "" for anything else.
func jsonStr(v any) string {
	s, _ := v.(string)
	return s
}

// toolCallID reads the id out of a tool_calls entry.
func toolCallID(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	if id := jsonStr(m["id"]); id != "" {
		return id
	}
	return jsonStr(m["call_id"])
}

// itoa is a tiny strconv.Itoa to keep the import list short.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
