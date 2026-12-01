package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"autodeepai/internal/platform/jsonx"
	"autodeepai/internal/protocol/sse"
)

// --- Upstream SSE frame reading ---

// sseFrame holds the business-relevant content of one upstream SSE frame.
//
// The gateway has two kinds of consumers:
//   - Passthrough (chat / responses passthrough): needs the event name, comment frames, and
//     raw data, so upstream extension events and heartbeats can be forwarded verbatim;
//   - Protocol conversion (anthropic / responses-as-chat): only cares about the parsed JSON.
//
// One struct covers both, so each handler does not have to reimplement the frame-reading loop.
type sseFrame struct {
	// A non-empty Comment marks a comment / heartbeat frame (starting with ":"), used to keep
	// the client connection alive during passthrough.
	Comment string
	// Event is the value of the "event:" field (needed by Anthropic / Responses event streams).
	Event string
	// Data is the raw content after "data:" (leading/trailing whitespace removed).
	Data string
	// Object is the JSON parse result of Data; nil when parsing fails or it is not an object.
	Object map[string]any
}

// sseDone is the explicit end marker of an SSE stream.
const sseDone = "[DONE]"

// forEachSSEFrame parses the upstream SSE frame by frame and hands each frame to fn; stops when fn returns false.
//
// It unifies the frame-reading logic of the four streaming handlers: the data prefix, [DONE]
// termination, the JSON parse result, and the passthrough information for event: / comment
// frames. fn returning false or reaching EOF both count as a normal end.
func forEachSSEFrame(body io.Reader, fn func(f sseFrame) bool) error {
	return sse.Lines(body, func(line string) bool {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			return true
		case strings.HasPrefix(trimmed, ":"):
			return fn(sseFrame{Comment: trimmed})
		}
		if rest, ok := strings.CutPrefix(trimmed, "event:"); ok {
			return fn(sseFrame{Event: strings.TrimSpace(rest)})
		}
		if !strings.HasPrefix(trimmed, "data:") {
			return true
		}
		data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
		if data == "" {
			return true
		}
		if data == sseDone {
			fn(sseFrame{Data: sseDone})
			return false
		}
		var obj map[string]any
		_ = json.Unmarshal([]byte(data), &obj) // Object stays nil when parsing fails
		return fn(sseFrame{Data: data, Object: obj})
	})
}

// forEachChatChunk is a thin wrapper over forEachSSEFrame with chat/completions semantics:
// it delivers only parsed JSON chunks, automatically skipping heartbeats / event: / [DONE] / invalid frames.
func forEachChatChunk(body io.Reader, fn func(chunk map[string]any) bool) error {
	return forEachSSEFrame(body, func(f sseFrame) bool {
		if f.Object == nil {
			return true
		}
		return fn(f.Object)
	})
}

// --- chat completion delta extraction ---

// chatDelta is the protocol-adaptation-relevant delta content of one chat completion chunk.
//
// The Anthropic and Responses adaptation paths each parsed
// choices[0] -> delta -> reasoning/content/tool_calls on their own, with word-for-word identical
// logic; after unifying here, the adapters only render the delta into their own event formats.
type chatDelta struct {
	Reasoning string
	Content   string
	ToolCalls []chatToolDelta
}

// chatToolDelta is one incremental fragment of a tool call.
type chatToolDelta struct {
	Index int
	ID    string
	Name  string
	Args  string
}

// chatChunkDelta extracts the delta content and finish_reason of the chunk's first choice.
//
// An empty finish means this frame carries no finish reason; the delta fields may all be empty
// (e.g. a trailing frame carrying only usage).
func chatChunkDelta(chunk map[string]any) (chatDelta, string) {
	var d chatDelta
	choices, _ := chunk["choices"].([]any)
	if len(choices) == 0 {
		return d, ""
	}
	cm, _ := choices[0].(map[string]any)
	if cm == nil {
		return d, ""
	}

	finish, _ := cm["finish_reason"].(string)
	delta, _ := cm["delta"].(map[string]any)
	if delta == nil {
		return d, finish
	}

	d.Reasoning, _ = delta["reasoning"].(string)
	d.Content, _ = delta["content"].(string)
	tcs, ok := delta["tool_calls"].([]any)
	if !ok {
		return d, finish
	}
	for _, tcv := range tcs {
		tc, ok := tcv.(map[string]any)
		if !ok {
			continue
		}
		td := chatToolDelta{Index: jsonx.IntOf(tc["index"])}
		td.ID, _ = tc["id"].(string)
		if fn, ok := tc["function"].(map[string]any); ok {
			td.Name, _ = fn["name"].(string)
			td.Args, _ = fn["arguments"].(string)
		}
		d.ToolCalls = append(d.ToolCalls, td)
	}
	return d, finish
}

// sseWriter unifies SSE response headers and flushing.
type sseWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
}

func newSSEWriter(w http.ResponseWriter) *sseWriter {
	flusher, _ := w.(http.Flusher)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	// Commit 200 here: any later header write by the caller is judged superfluous by net/http
	// (the old implementation did exactly that, only creating log noise).
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}
	return &sseWriter{w: w, flusher: flusher}
}

func (s *sseWriter) data(raw []byte) {
	_ = sse.WriteData(s.w, raw)
	s.flush()
}

func (s *sseWriter) event(name string, raw []byte) {
	_ = sse.WriteEvent(s.w, name, raw)
	s.flush()
}

func (s *sseWriter) done() {
	_, _ = s.w.Write([]byte("data: [DONE]\n\n"))
	s.flush()
}

func (s *sseWriter) flush() {
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

// jsonEvent serializes an event payload, returning nil on failure.
func jsonEvent(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return raw
}
