package respstate

import (
	"reflect"

	"autodeepai/internal/platform/jsonx"
)

// replayOutcome is the semantic classification of a replay result.
type replayOutcome int

const (
	OK       replayOutcome = iota // replayed (possibly auto-truncated)
	NotFound                      // id not found / expired -> 400 unsupported_parameter
	TooLong                       // exceeds contextWindow and truncation:auto not enabled -> 400
)

// chain collects prevID and all ancestors along the parent chain (newest to oldest).
//
// Returning false means the chain is incomplete: prevID does not exist, or an entry on the path was evicted by TTL/capacity.
// In that case, return an explicit 400 rather than sending a partial history upstream - the latter is exactly "silent amnesia".
func (h *Store) chain(prevID string) ([]*historyEntry, bool) {
	if h == nil || prevID == "" {
		return nil, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.purgeExpiredLocked()

	limit := h.max + 1 // no surviving chain can be longer than the capacity limit
	chain := make([]*historyEntry, 0, 8)
	seen := make(map[string]struct{}, 8)
	for id := prevID; id != ""; {
		if len(chain) >= limit {
			return nil, false
		}
		if _, dup := seen[id]; dup {
			return nil, false // cycle: fail explicitly on bad data instead of looping forever
		}
		seen[id] = struct{}{}
		e := h.entries[id]
		if e == nil {
			return nil, false
		}
		chain = append(chain, e)
		// A checkpoint carries the full sequence "before this turn": farther ancestors are unneeded and no longer
		// cause chain-break verdicts when evicted (that is exactly the checkpoint's value).
		if e.snapshot != nil {
			return chain, true
		}
		id = e.parent
	}
	return chain, true
}

// materializeChain reassembles the chain into the full item sequence "before this turn" plus a fallback instructions string.
//
// A snapshot overrides the prefix accumulated so far, so the base resets whenever one is encountered;
// entries are immutable once published, so item slices can be shared directly (read-only).
func materializeChain(chain []*historyEntry) ([]any, string) {
	var base []any
	for i := len(chain) - 1; i >= 0; i-- { // oldest to newest
		e := chain[i]
		if e.snapshot != nil {
			base = append([]any(nil), e.snapshot...)
		}
		base = append(base, e.input...)
		base = append(base, e.output...)
	}
	var instructions string
	for _, e := range chain { // newest to oldest: take the most recent non-empty instructions
		if e.instructions != "" {
			instructions = e.instructions
			break
		}
	}
	return base, instructions
}

// historyOverlap returns the number of items where "the prefix of in overlaps the suffix of base".
//
// Used to detect clients re-sending history:
//   - k == len(base): full resend (including the beginning);
//   - 0 < k < len(base): partial resend (only the tail);
//   - k == 0: a new turn; the base is kept entirely.
//
// The overlap must hug the end of base; scanning front to back, the first hit is the maximal overlap.
// Cost is bounded by two limits: first-item comparison walks base at most once, and full-segment verification runs at most 16 times,
// preventing pathological data from dragging the hot path into O(n*m).
func historyOverlap(in, base []any) int {
	if len(in) == 0 || len(base) == 0 {
		return 0
	}
	const maxChecks = 16 // cap on full-segment verifications
	checks := 0
	for j := 0; j < len(base); j++ {
		k := len(base) - j
		if k > len(in) {
			continue // this segment is longer than in: it cannot fully fall inside in's prefix
		}
		if !reflect.DeepEqual(in[0], base[j]) {
			continue
		}
		if checks++; checks > maxChecks {
			break
		}
		match := true
		for i := 1; i < k; i++ {
			if !reflect.DeepEqual(in[i], base[j+i]) {
				match = false
				break
			}
		}
		if match {
			return k
		}
	}
	return 0
}

// Replay merges the history referenced by previous_response_id into the current request.
//
// On success: payload.input is replaced with the full history, previous_response_id is removed,
// the original instructions are restored when needed; returns OK.
// Not found / expired / a missing link in the chain -> NotFound (the caller returns 400 unsupported_parameter).
//
// If the effective window > 0 and the replayed chain exceeds the limit:
//   - payload["truncation"] == "auto": trim the oldest middle turns (keeping the leading system/first message
//     and the most recent range that fits), send upstream as usual, and return OK.
//   - otherwise: leave payload untouched, return TooLong with a clear message (the caller returns 400),
//     never silently cutting history - that is the root of "amnesia".
func (h *Store) Replay(payload map[string]any, prevID, modelID string, contextWindow int) (replayOutcome, string) {
	chain, ok := h.chain(prevID)
	if !ok {
		return NotFound, ""
	}
	base, inherited := materializeChain(chain)
	in := InputItems(payload)

	// Dedup via maximal suffix overlap: k=0 means no overlap (new turn), k=len(base) means a full resend.
	k := historyOverlap(in, base)
	merged := make([]any, 0, len(base)+len(in)-k+4)
	merged = append(merged, base[:len(base)-k]...)
	merged = append(merged, in...)

	// The effective window is looked up per measured model values (see EffectiveContextWindow).
	limit := EffectiveContextWindow(modelID, contextWindow)
	byteLimit := ContextBodyBytes()
	instructions := jsonx.StrOf(payload["instructions"])
	if instructions == "" {
		instructions = inherited
	}
	// Fixed overhead = instructions + tools definitions: both are sent with every turn and both consume context.
	fixedTokens := ItemApproxTokens(instructions)
	fixedBytes := ItemApproxBytes(instructions)
	if tools, ok := payload["tools"]; ok {
		fixedTokens += ItemApproxTokens(tools)
		fixedBytes += ItemApproxBytes(tools)
	}
	// Output budget: the client's max_output_tokens must also fit the window.
	reserve := 0
	if n := jsonx.IntOf(payload["max_output_tokens"]); n > 0 {
		reserve = n
	}
	if limit > 0 || byteLimit > 0 {
		costs := make([]int, len(merged))
		byteCosts := make([]int, len(merged))
		total, totalBytes := fixedTokens, fixedBytes
		for i, it := range merged {
			costs[i] = ItemApproxTokens(it)
			byteCosts[i] = ItemApproxBytes(it)
			total += costs[i]
			totalBytes += byteCosts[i]
		}
		overTokens := limit > 0 && total+reserve > limit
		overBytes := byteLimit > 0 && totalBytes > byteLimit
		if overTokens || overBytes {
			if jsonx.StrOf(payload["truncation"]) != "auto" {
				return TooLong, tooLongMessage(limit, byteLimit, contextWindow, total, totalBytes, reserve)
			}
			marker := historyTruncMarker()
			if overTokens {
				merged = truncateHistoryByCosts(merged, costs, limit-fixedTokens-reserve, ItemApproxTokens(marker))
			}
			if byteLimit > 0 {
				// Token truncation may already have brought the body under the byte limit; re-measure before deciding.
				byteCosts = make([]int, len(merged))
				totalBytes = fixedBytes
				for i, it := range merged {
					byteCosts[i] = ItemApproxBytes(it)
					totalBytes += byteCosts[i]
				}
				if totalBytes > byteLimit {
					merged = truncateHistoryByCosts(merged, byteCosts, byteLimit-fixedBytes, ItemApproxBytes(marker))
				}
			}
			// Re-measure the actual size after truncation (including the inserted marker message).
			// Integer accumulation (not string concatenation): ast-grep's string-concat-in-loop
			// matches on `+=` and would false-positive here; see the ignorePaths in .pi-lens.json.
			remaining, remainingBytes := fixedTokens, fixedBytes
			for _, it := range merged {
				remaining += ItemApproxTokens(it)
				remainingBytes += ItemApproxBytes(it)
			}
			if (limit > 0 && remaining+reserve > limit) || (byteLimit > 0 && remainingBytes > byteLimit) {
				return TooLong, "truncation:auto could not compress the conversation into the safe range: " +
					tooLongMessage(limit, byteLimit, contextWindow, remaining, remainingBytes, reserve)
			}
		}
	}

	payload["input"] = merged
	if jsonx.StrOf(payload["instructions"]) == "" && inherited != "" {
		payload["instructions"] = inherited
	}
	delete(payload, "previous_response_id")
	return OK, ""
}

// reserveNote appends the "reserved for max_output_tokens" note to the error message (empty when nothing is reserved).
func reserveNote(reserve int) string {
	if reserve <= 0 {
		return ""
	}
	return " (reserved " + itoaApprox(reserve) + " tokens for max_output_tokens)"
}
