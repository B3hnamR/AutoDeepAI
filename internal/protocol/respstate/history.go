// Package respstate implements server-side conversation history staging and replay for /v1/responses.
//
// Background: when a client continues with previous_response_id, the gateway's chat/completions synthesis path is stateless.
// This package records each turn's incremental input and output in-process (indexed by response id with a
// parent chain) and, upon receiving previous_response_id, reassembles the full input along the chain before sending upstream; every
// historyCheckpointEvery turns it stores a full checkpoint, avoiding O(turns^2) memory growth and preventing chain breakage from parent eviction.
//
// File layout:
//   - history.go   Store storage, checkpoints, TTL/capacity eviction, and basic serialization helpers
//   - replay.go    parent-chain reassembly, history overlap dedup, and the Replay main flow
//   - truncate.go  middle-turn truncation and orphaned function_call_output cleanup
//   - budget.go    per-model effective context limits, request-body byte gate, and token/byte estimation
//
// This package does not depend on internal/server and can be tested standalone without the HTTP layer.
package respstate

import (
	"encoding/json"
	"sync"
	"time"

	"autodeepai/internal/platform/configenv"
)

// historyCheckpointEvery is the checkpoint interval (turns).
//
// Too small and snapshots approach full-copy storage; too large and chain walks lengthen with parents evictable, breaking chains.
// 8 makes "worst-case walk of 8 steps" and "extra memory ~1/8 of full" both hold.
const historyCheckpointEvery = 8

// historyEntry is one completed Responses interaction.
//
// input / output store only this turn's delta; earlier history is reassembled via the parent chain;
// snapshot is a checkpoint (the full item sequence before this turn; may be nil).
type historyEntry struct {
	id           string
	parent       string // previous turn's response id; empty means the start of the chain
	input        []any  // this turn's new input (Responses item format)
	instructions string
	output       []any // this turn's assistant output items
	createdAt    time.Time
	depth        int   // chain depth (root is 0); decides whether a checkpoint is created
	snapshot     []any // checkpoint: full item sequence before this turn (may be nil)
	bytes        int64 // estimated entry size, used for the capacity watermark
}

// Turn is the input snapshot taken before a single turn is sent; after the response completes it is stored along with the output.
//
// Input must contain only this turn's new items: the caller must extract it before rewriting the payload for replay,
// otherwise what gets stored is the entire replayed history.
type Turn struct {
	Input        []any
	Instructions string
	Parent       string // previous_response_id from the request (when continuing)
}

// Remember writes this turn's incremental input and output into the store.
func (h *Store) Remember(turn *Turn, respID string, output []any) {
	if h == nil || turn == nil || respID == "" {
		return
	}
	h.put(respID, &historyEntry{
		parent:       turn.Parent,
		input:        turn.Input,
		instructions: turn.Instructions,
		output:       cloneAnySlice(output),
	})
}

// Store is a concurrency-safe conversation history store.
type Store struct {
	mu        sync.RWMutex
	entries   map[string]*historyEntry
	order     []string // insertion order, used for capacity eviction
	ttl       time.Duration
	max       int
	maxBytes  int64
	usedBytes int64
	now       func() time.Time // injectable for tests

	// checkpointEvery is the checkpoint interval (0 = no checkpoints; tests only).
	checkpointEvery int
}

// NewFromEnv builds the store from environment variables.
//
// AUTODEEP_HISTORY_TTL_HOURS   history lifetime in hours (default 24; 0/negative uses the default).
// AUTODEEP_HISTORY_MAX_ENTRIES max retained turns (default 500; 0/negative uses the default).
func NewFromEnv() *Store {
	ttlH := configenv.PositiveInt("AUTODEEP_HISTORY_TTL_HOURS", 24)
	max := configenv.PositiveInt("AUTODEEP_HISTORY_MAX_ENTRIES", 500)
	return New(time.Duration(ttlH)*time.Hour, max)
}

func New(ttl time.Duration, max int) *Store {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	if max <= 0 {
		max = 500
	}
	return &Store{
		entries:         map[string]*historyEntry{},
		ttl:             ttl,
		max:             max,
		maxBytes:        64 << 20,
		now:             time.Now,
		checkpointEvery: historyCheckpointEvery,
	}
}

// put stores one interaction; storing the same id again overwrites it.
func (h *Store) put(id string, e *historyEntry) {
	if h == nil || id == "" || e == nil {
		return
	}
	e.id = id
	if e.createdAt.IsZero() {
		e.createdAt = h.now()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.purgeExpiredLocked()

	// Chain depth and checkpoints both need the parent entry, so they are computed under the lock.
	if parent := h.entries[e.parent]; parent != nil {
		e.depth = parent.depth + 1
		if e.snapshot == nil && h.checkpointEvery > 0 && e.depth%h.checkpointEvery == 0 {
			e.snapshot = h.itemsBefore(e)
		}
	}
	e.bytes = historyEntryBytes(e)
	if e.bytes > h.maxBytes {
		return // single entry too large: do not write (do not evict existing entries)
	}
	if old := h.entries[id]; old != nil {
		h.usedBytes -= old.bytes
	} else {
		h.order = append(h.order, id)
	}
	h.entries[id] = e
	h.usedBytes += e.bytes
	for len(h.order) > h.max || h.usedBytes > h.maxBytes {
		oldest := h.order[0]
		h.order = h.order[1:]
		if old := h.entries[oldest]; old != nil {
			h.usedBytes -= old.bytes
			delete(h.entries, oldest)
		}
	}
}

func (h *Store) purgeExpiredLocked() {
	now := h.now()
	kept := h.order[:0]
	for _, id := range h.order {
		e := h.entries[id]
		if e == nil || now.Sub(e.createdAt) > h.ttl {
			if e != nil {
				h.usedBytes -= e.bytes
			}
			delete(h.entries, id)
			continue
		}
		kept = append(kept, id)
	}
	h.order = kept
}

// itemsBefore returns the full item sequence before e (for building checkpoints; the caller must hold h.mu).
func (h *Store) itemsBefore(e *historyEntry) []any {
	var newer []*historyEntry // from newest to oldest, excluding e
	cur := h.entries[e.parent]
	for i := 0; cur != nil && i <= h.max; i++ { // bounded: the chain cannot be longer than the capacity
		if cur.snapshot != nil {
			out := append([]any(nil), cur.snapshot...)
			out = appendEntryItems(out, cur)
			return appendReversedEntryItems(out, newer)
		}
		newer = append(newer, cur)
		cur = h.entries[cur.parent]
	}
	return appendReversedEntryItems(make([]any, 0, 16), newer)
}

func appendEntryItems(out []any, e *historyEntry) []any {
	out = append(out, e.input...)
	return append(out, e.output...)
}

func appendReversedEntryItems(out []any, entries []*historyEntry) []any {
	for j := len(entries) - 1; j >= 0; j-- {
		out = appendEntryItems(out, entries[j])
	}
	return out
}

// historyEntryBytes estimates the entry's serialized byte size (for the capacity watermark; no full Marshal).
func historyEntryBytes(e *historyEntry) int64 {
	if e == nil {
		return 0
	}
	return 64 + int64(len(e.id)+len(e.parent)+len(e.instructions)) +
		jsonBytesOf(e.input) + jsonBytesOf(e.output) + jsonBytesOf(e.snapshot)
}

func jsonBytesOf(v any) int64 {
	switch t := v.(type) {
	case nil:
		return 4 // null
	case string:
		return int64(len(t)) + 2
	case bool:
		return 5
	case float64, int, int64:
		return 8
	case []any:
		n := int64(2)
		for _, it := range t {
			n += jsonBytesOf(it) + 1
		}
		return n
	case map[string]any:
		n := int64(2)
		for k, val := range t {
			n += int64(len(k)) + 3 + jsonBytesOf(val) + 1
		}
		return n
	default:
		return 16
	}
}

// Len is for tests and monitoring.
func (h *Store) Len() int {
	if h == nil {
		return 0
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.entries)
}

// InputItems normalizes payload.input into a Responses item slice (deep copy).
func InputItems(payload map[string]any) []any {
	switch v := payload["input"].(type) {
	case []any:
		return cloneAnySlice(v)
	case string:
		return []any{map[string]any{"type": "message", "role": "user", "content": v}}
	}
	return nil
}

// cloneAnySlice deep-copies via a JSON round trip; input/output items are pure JSON values.
func cloneAnySlice(in []any) []any {
	if in == nil {
		return nil
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return append([]any(nil), in...)
	}
	var out []any
	if err := json.Unmarshal(raw, &out); err != nil {
		return append([]any(nil), in...)
	}
	return out
}
