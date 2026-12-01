package respstate

import "autodeepai/internal/platform/jsonx"

// truncateHistoryWithCosts is the token-based convenience wrapper around truncateHistoryByCosts.
//
// budget is "the token budget allocatable to conversation items", with instructions /
// tools already deducted by the caller; the marker message's own tokens are deducted here.
// costs are computed once by the caller so the same items are not repeatedly JSON-serialized.
func truncateHistoryWithCosts(items []any, costs []int, budget int) []any {
	return truncateHistoryByCosts(items, costs, budget, ItemApproxTokens(historyTruncMarker()))
}

// truncateHistoryByCosts drops the oldest middle turns: it keeps the head (system
// messages + the first user message, usually important context) and the newest
// tail that fits; a marker message is inserted in between.
//
// The unit of costs is decided by the caller (tokens or bytes); markerCost is the
// marker's cost in the same unit. One trimming logic serves both gates (token
// estimation + request body bytes) to avoid two implementations drifting apart.
func truncateHistoryByCosts(items []any, costs []int, budget, markerCost int) []any {
	if budget <= 0 || len(items) <= 2 {
		return items
	}
	if len(costs) != len(items) { // defensive: estimate ourselves when the caller's lengths mismatch
		costs = make([]int, len(items))
		for i, it := range items {
			costs[i] = ItemApproxTokens(it)
		}
	}
	marker := historyTruncMarker()
	// The marker also consumes budget: without deducting it first, the trimmed result
	// would just barely exceed the budget and replay would wrongly think it cannot shrink.
	avail := budget - markerCost
	if avail < 1 {
		avail = 1
	}
	// head = the leading run of system messages, plus the first non-system message.
	headEnd := 0
	for headEnd < len(items) {
		m, ok := items[headEnd].(map[string]any)
		if !ok || jsonx.StrOf(m["role"]) != "system" {
			break
		}
		headEnd++
	}
	if headEnd < len(items) {
		headEnd++
	}
	used := 0
	for _, c := range costs[:headEnd] {
		used += c
	}

	// tail = from the newest item backwards, fitting as much as possible.
	tailStart := len(items)
	for tailStart > headEnd {
		c := costs[tailStart-1]
		if used+c > avail {
			break
		}
		used += c
		tailStart--
	}
	if tailStart >= len(items) {
		tailStart = len(items) - 1 // keep at least the newest item
	}
	if tailStart <= headEnd {
		return items
	}

	out := make([]any, 0, headEnd+(len(items)-tailStart)+1)
	out = append(out, items[:headEnd]...)
	out = append(out, marker)
	out = append(out, items[tailStart:]...)
	return dropOrphanToolOutputs(out)
}

// historyTruncMarker is the marker message inserted at the trim point.
//
// It must use the user role: the upstream rejects request bodies where a system
// message appears anywhere but first.
func historyTruncMarker() map[string]any {
	return map[string]any{
		"type": "message", "role": "user",
		"content": "(Earlier history omitted: context length)",
	}
}

// dropOrphanToolOutputs drops function_call_output items whose paired function_call was trimmed away.
//
// Responses pairs function_call / function_call_output by call_id; trimming cuts at
// item boundaries, which can put the two on different sides. The upstream requires a
// tool message to immediately follow the assistant message carrying the tool_calls;
// an orphaned tool message gets a 400. The check is positional, not a global set: the
// inserted user marker in the middle also breaks the assistant's tool_calls chain.
func dropOrphanToolOutputs(items []any) []any {
	if len(items) == 0 {
		return items
	}
	// active = call_ids carried by the previous assistant message (including merged consecutive function_calls).
	active := make(map[string]struct{}, 4)
	reset := func() { active = make(map[string]struct{}, 4) }
	out := items[:0]
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			reset() // a plain-string item becomes a user message
			out = append(out, it)
			continue
		}
		switch jsonx.StrOf(m["type"]) {
		case "function_call":
			if id := toolCallID(m); id != "" {
				active[id] = struct{}{}
			}
		case "function_call_output":
			if _, ok := active[toolCallID(m)]; !ok {
				continue // the paired function_call was trimmed: drop it, otherwise the upstream returns 400
			}
		case "message", "":
			if jsonx.StrOf(m["role"]) != "system" {
				reset()
			}
		}
		out = append(out, it)
	}
	return out
}

// toolCallID returns the pairing id of function_call / function_call_output;
// it follows the same fallback rules as the gateway's FirstString(call_id, id).
func toolCallID(m map[string]any) string {
	if id := jsonx.StrOf(m["call_id"]); id != "" {
		return id
	}
	return jsonx.StrOf(m["id"])
}
