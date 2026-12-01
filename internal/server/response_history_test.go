package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"autodeepai/internal/platform/jsonx"
	"autodeepai/internal/protocol/respstate"
	"autodeepai/internal/upstream/deepai"
)

// codewordUpstream returns a fake upstream that stringifies all chat messages and checks for the codeword. It answers with the codeword only when both the "question" and the "codeword" appear in the messages,
// otherwise it answers UNKNOWN - used to assert whether the history was truly replayed to the upstream.
//
// Note: it reads r.Body itself and records it (newUpstream's wrapper consumes the body first), so this builds the httptest.Server directly instead of using newUpstream.
func codewordUpstream(t *testing.T, codeword string) *upstream {
	t.Helper()
	u := &upstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		u.mu.Lock()
		u.requests = append(u.requests, recordedRequest{
			Path: r.URL.Path, Header: r.Header.Clone(), Payload: payload, Body: raw,
		})
		u.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		blob, _ := json.Marshal(payload["messages"])
		text := string(blob)
		answer := "UNKNOWN"
		if strings.Contains(text, "What is the codeword") {
			if strings.Contains(text, codeword) {
				answer = "CODEWORD=" + codeword
			}
		} else {
			answer = "STORED"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"index": 0, "message": map[string]any{
					"role": "assistant", "content": answer,
				},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 3},
		})
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func respIDAndText(t *testing.T, rec *httptest.ResponseRecorder) (string, string) {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("response is not JSON: %v\n%s", err, rec.Body.String())
	}
	id, _ := out["id"].(string)
	text, _ := out["output_text"].(string)
	return id, text
}

// TestResponsesChainMemory3Rounds pins "chained memory": across 3+ turns,
// the first turn gives the codeword, the third turn continues with previous_response_id and asks for it, and it must answer correctly.
func TestResponsesChainMemory3Rounds(t *testing.T) {
	const codeword = "ZEBRA42"
	u := codewordUpstream(t, codeword)
	s, key := newTestServer(t, u)

	// Turn 1: give the codeword.
	r1 := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"glm-5.3-flash","input":"Remember codeword ZEBRA42"}`)
	if r1.Code != http.StatusOK {
		t.Fatalf("turn 1 status = %d: %s", r1.Code, r1.Body.String())
	}
	id1, _ := respIDAndText(t, r1)
	if id1 == "" {
		t.Fatal("turn 1 has no id")
	}
	if got := s.history.Len(); got != 1 {
		t.Fatalf("history entries = %d, want 1", got)
	}

	// Turn 2: carry the previous id and ask an unrelated question (extend the chain).
	r2 := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"glm-5.3-flash","previous_response_id":"`+id1+`","input":"Still there?"}`)
	if r2.Code != http.StatusOK {
		t.Fatalf("turn 2 status = %d: %s", r2.Code, r2.Body.String())
	}
	id2, _ := respIDAndText(t, r2)
	if id2 == "" || id2 == id1 {
		t.Fatalf("turn 2 id should be new: id1=%s id2=%s", id1, id2)
	}

	// Turn 3: carry the turn-2 id and ask for the codeword; it must answer correctly.
	r3 := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"glm-5.3-flash","previous_response_id":"`+id2+`","input":"What is the codeword?"}`)
	if r3.Code != http.StatusOK {
		t.Fatalf("turn 3 status = %d: %s", r3.Code, r3.Body.String())
	}
	_, text := respIDAndText(t, r3)
	if !strings.Contains(text, "CODEWORD="+codeword) {
		t.Fatalf("turn 3 amnesia: output_text = %q, want it to contain CODEWORD=%s", text, codeword)
	}

	// Assert the upstream really received the replayed codeword.
	last := u.last(t)
	blob, _ := json.Marshal(last.Payload["messages"])
	if !strings.Contains(string(blob), codeword) {
		t.Fatalf("the upstream did not receive the replayed codeword: %s", blob)
	}
	if n := s.metrics.Snapshot().Stateful["rejected"]; n != 0 {
		t.Fatalf("a successful continuation must not be recorded as a rejection, got = %d", n)
	}
}

// TestResponsesNonChainInputUnchanged verifies the non-chained path (input carrying the full history directly)
// is not rewritten and does not regress: without previous_response_id, input must be untouched.
func TestResponsesNonChainInputUnchanged(t *testing.T) {
	u := codewordUpstream(t, "ZEBRA42")
	s, key := newTestServer(t, u)

	body := `{"model":"glm-5.3-flash","input":[
		{"type":"message","role":"user","content":"Remember codeword ZEBRA42"},
		{"type":"message","role":"assistant","content":"STORED"},
		{"type":"message","role":"user","content":"What is the codeword?"}
	]}`
	rec := do(t, s, http.MethodPost, "/v1/responses", key, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	last := u.last(t)
	msgs, ok := last.Payload["messages"].([]any)
	if !ok || len(msgs) != 3 {
		t.Fatalf("upstream messages count = %d, want 3 (as-is 3 items): %#v", len(msgs), last.Payload["messages"])
	}
	if n := s.metrics.Snapshot().Stateful["rejected"]; n != 0 {
		t.Fatalf("a non-chained request must not be recorded as a stateful rejection, got = %d", n)
	}
}

// TestResponsesStreamChainMemoryAndEvents verifies the streaming path also stores history,
// can replay it, and the event sequence is complete (created -> deltas -> completed).
func TestResponsesStreamChainMemoryAndEvents(t *testing.T) {
	const codeword = "ZEBRA42"
	// Builds its own httptest.Server so the request body can be read (newUpstream consumes it first).
	u := &upstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		u.mu.Lock()
		u.requests = append(u.requests, recordedRequest{
			Path: r.URL.Path, Header: r.Header.Clone(), Payload: payload, Body: raw,
		})
		u.mu.Unlock()
		blob, _ := json.Marshal(payload["messages"])
		answer := "STORED"
		if strings.Contains(string(blob), "What is the codeword") {
			answer = "UNKNOWN"
			if strings.Contains(string(blob), codeword) {
				answer = "CODEWORD=" + codeword
			}
		}
		for _, c := range []string{
			`{"choices":[{"index":0,"delta":{"content":"` + answer + `"}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":3}}`,
			`[DONE]`,
		} {
			_, _ = io.WriteString(w, "data: "+c+"\n\n")
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(u.srv.Close)
	s, key := newTestServer(t, u)

	// Turn 1 (streaming): give the codeword and take out the response id.
	r1 := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"gpt-4o","stream":true,"input":"Remember codeword ZEBRA42"}`)
	if r1.Code != http.StatusOK {
		t.Fatalf("turn 1 status = %d: %s", r1.Code, r1.Body.String())
	}
	events1 := sseEvents(t, r1.Body.String())
	var id1 string
	for _, e := range events1 {
		if e.Event == "response.completed" {
			id1, _ = e.JSON(t)["response"].(map[string]any)["id"].(string)
		}
	}
	if id1 == "" {
		t.Fatal("streaming turn 1 response.completed has no id")
	}
	if got := s.history.Len(); got != 1 {
		t.Fatalf("history entries after streaming = %d, want 1", got)
	}

	// Turn 2 (streaming): carry the id and ask for the codeword.
	r2 := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"gpt-4o","stream":true,"previous_response_id":"`+id1+`","input":"What is the codeword?"}`)
	if r2.Code != http.StatusOK {
		t.Fatalf("turn 2 status = %d: %s", r2.Code, r2.Body.String())
	}

	// The event sequence is complete.
	events2 := sseEvents(t, r2.Body.String())
	names := eventNames(events2)
	if len(names) == 0 || names[0] != "response.created" {
		t.Fatalf("first event = %v, want the sequence to start with response.created", names)
	}
	if last := names[len(names)-1]; last != "response.completed" {
		t.Fatalf("last event = %q, want response.completed (all: %v)", last, names)
	}
	for _, want := range []string{
		"response.output_item.added", "response.output_text.delta",
		"response.output_text.done", "response.completed",
	} {
		found := false
		for _, n := range names {
			if n == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("the stream is missing event %q: %v", want, names)
		}
	}

	// The text contains the codeword -> proof the streaming path replayed the history too.
	var text strings.Builder
	for _, e := range events2 {
		if e.Event == "response.output_text.delta" {
			if d, ok := e.JSON(t)["delta"].(string); ok {
				text.WriteString(d)
			}
		}
	}
	if !strings.Contains(text.String(), "CODEWORD="+codeword) {
		t.Fatalf("streaming amnesia: text = %q", text.String())
	}
}

func TestRememberResponseSkipsIncomplete(t *testing.T) {
	s := &Server{history: respstate.New(time.Hour, 10)}
	turn := &respstate.Turn{Input: []any{"hello"}}
	s.rememberResponse(turn, map[string]any{
		"id": "resp_incomplete", "status": "incomplete",
		"output": []any{map[string]any{"type": "message"}},
	})
	if n := s.history.Len(); n != 0 {
		t.Fatalf("an incomplete response must not enter the history cache, got %d entries", n)
	}
}

// TestResponsesPartialInputWithPrevIDNotDuplicated verifies that when "only the history tail is re-sent",
// no duplicated concatenation happens either: the client brings back the previous turn's user message + that turn's assistant output + a new question,
// the gateway dedups by suffix overlap, the leading codeword survives, and the re-sent content appears only once.
func TestResponsesPartialInputWithPrevIDNotDuplicated(t *testing.T) {
	u := codewordUpstream(t, "ZEBRA42")
	s, key := newTestServer(t, u)

	r1 := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"glm-5.3-flash","input":"Remember codeword ZEBRA42"}`)
	id1, _ := respIDAndText(t, r1)
	r2 := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"glm-5.3-flash","previous_response_id":"`+id1+`","input":"turn 2"}`)
	if r2.Code != http.StatusOK {
		t.Fatalf("turn 2 = %d: %s", r2.Code, r2.Body.String())
	}
	id2, _ := respIDAndText(t, r2)

	var out map[string]any
	if err := json.Unmarshal(r2.Body.Bytes(), &out); err != nil {
		t.Fatalf("turn 2 response is not JSON: %v", err)
	}
	output, _ := out["output"].([]any)
	if len(output) == 0 {
		t.Fatalf("turn 2 has no output: %s", r2.Body.String())
	}

	// Re-send only the last turn (user "turn 2" + that turn's output) + a new question.
	in := append([]any{map[string]any{"type": "message", "role": "user", "content": "turn 2"}}, output...)
	in = append(in, map[string]any{"type": "message", "role": "user", "content": "What is the codeword?"})
	r3 := do(t, s, http.MethodPost, "/v1/responses", key, mustMarshal(t, map[string]any{
		"model": "glm-5.3-flash", "previous_response_id": id2, "input": in,
	}))
	if r3.Code != http.StatusOK {
		t.Fatalf("turn 3 = %d: %s", r3.Code, r3.Body.String())
	}
	if _, text := respIDAndText(t, r3); !strings.Contains(text, "ZEBRA42") {
		t.Fatalf("the leading codeword should survive re-sending the tail, got answer %q", text)
	}

	blob, _ := json.Marshal(u.last(t).Payload["messages"])
	if n := strings.Count(string(blob), `turn 2`); n != 1 {
		t.Fatalf("the re-sent tail must not duplicate (\"turn 2\" appears %d times): %s", n, blob)
	}
}

// TestResponsesConversationStillRejected: conversation / item_reference
// need upstream server-side state that the gateway cannot rebuild, so the explicit 400 stays.
func TestResponsesConversationStillRejected(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("conversation must not reach the upstream")
	})
	s, key := newTestServer(t, u)

	for _, body := range []string{
		`{"model":"glm-5.3-flash","conversation":"conv_abc","input":"hi"}`,
		`{"model":"glm-5.3-flash","input":[{"type":"item_reference","id":"item_1"}]}`,
	} {
		rec := do(t, s, http.MethodPost, "/v1/responses", key, body)
		if rec.Code != http.StatusBadRequest ||
			!strings.Contains(rec.Body.String(), "unsupported_parameter") {
			t.Fatalf("want 400 unsupported_parameter: %s (%s)", rec.Body.String(), body)
		}
	}
}

// TestResponsesTruncationAuto verifies truncation:auto trims the oldest middle turns when over the limit,
// keeps the leading codeword and the most recent messages, and sends upstream as usual (200, codeword still visible).
func TestResponsesTruncationAuto(t *testing.T) {
	const codeword = "ZEBRA42"
	u := codewordUpstream(t, codeword)
	s, key := newTestServer(t, u)
	// Use a global env override to squeeze the effective window to 400 tokens, making multi-turn old-history trimming easy to test.
	t.Setenv("AUTODEEP_EFFECTIVE_CONTEXT_WINDOW", "400")

	// Turn 1: the codeword.
	r1 := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"glm-5.3-flash","input":"Remember codeword ZEBRA42"}`)
	if r1.Code != http.StatusOK {
		t.Fatalf("turn 1 = %d: %s", r1.Code, r1.Body.String())
	}
	id, _ := respIDAndText(t, r1)

	// Accumulate several middle-turn history entries, then trigger old-history trimming with a short question.
	fill := strings.Repeat("filler ", 50)
	body2 := `{"model":"glm-5.3-flash","previous_response_id":"` + id +
		`","truncation":"auto","input":"` + fill + `"}`
	r2 := do(t, s, http.MethodPost, "/v1/responses", key, body2)
	if r2.Code != http.StatusOK {
		t.Fatalf("turn 2 = %d: %s", r2.Code, r2.Body.String())
	}
	id, _ = respIDAndText(t, r2)
	body3 := `{"model":"glm-5.3-flash","previous_response_id":"` + id +
		`","truncation":"auto","input":"What is the codeword?"}`
	r3 := do(t, s, http.MethodPost, "/v1/responses", key, body3)
	if r3.Code != http.StatusOK {
		t.Fatalf("truncation:auto should return 200, got %d: %s", r3.Code, r3.Body.String())
	}

	// The messages received upstream should contain the trim marker, the leading codeword, and the latest question.
	last := u.last(t)
	blob, _ := json.Marshal(last.Payload["messages"])
	text := string(blob)
	if !strings.Contains(text, "Earlier history omitted") {
		t.Fatalf("truncation:auto should insert the trim explanation: %s", text)
	}
	// The trim marker must use the user role: the upstream rejects a system message appearing anywhere but first.
	msgs, _ := last.Payload["messages"].([]any)
	if len(msgs) > 1 {
		for i, m := range msgs {
			mm, _ := m.(map[string]any)
			if i > 0 && jsonx.StrOf(mm["role"]) == "system" {
				t.Fatalf("after trimming a system message appears in a non-first position (the upstream would 400): %s", text)
			}
		}
	}
	if !strings.Contains(text, codeword) {
		t.Fatalf("the leading codeword should survive trimming: %s", text)
	}
	if !strings.Contains(text, "What is the codeword") {
		t.Fatalf("the latest question should survive trimming: %s", text)
	}
}

// TestResponsesTruncationRequired verifies that over the limit without truncation returns an explicit 400,
// never silently cutting history (that is the root of amnesia).
func TestResponsesTruncationRequired(t *testing.T) {
	u := codewordUpstream(t, "ZEBRA42")
	s, key := newTestServer(t, u)
	t.Setenv("AUTODEEP_EFFECTIVE_CONTEXT_WINDOW", "200")

	r1 := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"glm-5.3-flash","input":"Remember codeword ZEBRA42"}`)
	if r1.Code != http.StatusOK {
		t.Fatalf("turn 1 = %d: %s", r1.Code, r1.Body.String())
	}
	id, _ := respIDAndText(t, r1)

	longFill := strings.Repeat("filler word ", 120)
	body2 := `{"model":"glm-5.3-flash","previous_response_id":"` + id +
		`","input":"What is the codeword? ` + longFill + `"}`
	r2 := do(t, s, http.MethodPost, "/v1/responses", key, body2)
	if r2.Code != http.StatusBadRequest {
		t.Fatalf("over the limit without truncation should return 400, got %d: %s", r2.Code, r2.Body.String())
	}
	if !strings.Contains(r2.Body.String(), "contextWindow") ||
		!strings.Contains(r2.Body.String(), "truncation") {
		t.Fatalf("the 400 message should mention contextWindow and truncation: %s", r2.Body.String())
	}
}

// Keeps the deepai import used (the model's IsResponses path is covered by other tests).
var _ = deepai.PathChat

// TestResponsesReplayCountsTools verifies that tools definitions also count into context at replay:
// the tools schema is sent with every turn; not counting it would let requests that just barely exceed the limit slip through the check
// and have the upstream silently truncate the history (exactly the amnesia shape of issue #5).
func TestResponsesReplayCountsTools(t *testing.T) {
	u := codewordUpstream(t, "ZEBRA42")
	s, key := newTestServer(t, u)
	t.Setenv("AUTODEEP_EFFECTIVE_CONTEXT_WINDOW", "120")

	r1 := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"glm-5.3-flash","input":"hi"}`)
	if r1.Code != http.StatusOK {
		t.Fatalf("turn 1 = %d: %s", r1.Code, r1.Body.String())
	}
	id, _ := respIDAndText(t, r1)

	// The history is only a dozen-plus tokens; the tools definition is about 250 tokens: together they exceed the 120-token window.
	tools := `[{"type":"function","name":"lookup","description":"` +
		strings.Repeat("d", 400) + `","parameters":{"type":"object"}}]`
	body := `{"model":"glm-5.3-flash","previous_response_id":"` + id +
		`","input":"again","tools":` + tools + `}`
	r2 := do(t, s, http.MethodPost, "/v1/responses", key, body)
	if r2.Code != http.StatusBadRequest {
		t.Fatalf("tools blowing the window should return 400, got %d: %s", r2.Code, r2.Body.String())
	}
	if !strings.Contains(r2.Body.String(), "contextWindow") {
		t.Fatalf("the 400 message should mention contextWindow: %s", r2.Body.String())
	}
}

// --- incremental store / prefix dedup / output reservation / window override cache ---

// TestResponsesFullInputWithPrevIDNotDuplicated verifies that when "previous_response_id
// and a full input are sent together", the base is no longer concatenated twice: the same history segment appears only once.
func TestResponsesFullInputWithPrevIDNotDuplicated(t *testing.T) {
	u := codewordUpstream(t, "ZEBRA42")
	s, key := newTestServer(t, u)

	r1 := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"glm-5.3-flash","input":"Remember codeword ZEBRA42"}`)
	if r1.Code != http.StatusOK {
		t.Fatalf("turn 1 = %d: %s", r1.Code, r1.Body.String())
	}
	id, _ := respIDAndText(t, r1)

	var out map[string]any
	if err := json.Unmarshal(r1.Body.Bytes(), &out); err != nil {
		t.Fatalf("turn 1 response is not JSON: %v", err)
	}
	output, _ := out["output"].([]any)
	if len(output) == 0 {
		t.Fatalf("turn 1 has no output: %s", r1.Body.String())
	}

	// The client sends back the whole bundle: "turn-1 input + turn-1 output + a new question".
	in := []any{map[string]any{
		"type": "message", "role": "user", "content": "Remember codeword ZEBRA42",
	}}
	in = append(in, output...)
	in = append(in, map[string]any{
		"type": "message", "role": "user", "content": "What is the codeword?",
	})
	r2 := do(t, s, http.MethodPost, "/v1/responses", key, mustMarshal(t, map[string]any{
		"model": "glm-5.3-flash", "previous_response_id": id, "input": in,
	}))
	if r2.Code != http.StatusOK {
		t.Fatalf("turn 2 = %d: %s", r2.Code, r2.Body.String())
	}

	blob, _ := json.Marshal(u.last(t).Payload["messages"])
	if n := strings.Count(string(blob), "Remember codeword ZEBRA42"); n != 1 {
		t.Fatalf("a full input must not concatenate the base again (the codeword appears %d times): %s", n, blob)
	}
}

// TestResponsesReplayReservesMaxOutputTokens verifies max_output_tokens consumes window space:
// when the history hugs the limit, not reserving output budget means the upstream silently truncates.
func TestResponsesReplayReservesMaxOutputTokens(t *testing.T) {
	u := codewordUpstream(t, "ZEBRA42")
	s, key := newTestServer(t, u)
	t.Setenv("AUTODEEP_EFFECTIVE_CONTEXT_WINDOW", "200")

	r1 := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"glm-5.3-flash","input":"hi"}`)
	if r1.Code != http.StatusOK {
		t.Fatalf("turn 1 = %d: %s", r1.Code, r1.Body.String())
	}
	id, _ := respIDAndText(t, r1)

	// The history is only a dozen-plus tokens, but max_output_tokens=300 pushes the total demand past 200.
	r2 := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"glm-5.3-flash","previous_response_id":"`+id+
			`","input":"again","max_output_tokens":300}`)
	if r2.Code != http.StatusBadRequest {
		t.Fatalf("an output budget blowing the window should return 400, got %d: %s", r2.Code, r2.Body.String())
	}
	if !strings.Contains(r2.Body.String(), "max_output_tokens") {
		t.Fatalf("the 400 message should explain the max_output_tokens reservation: %s", r2.Body.String())
	}

	// Contrast: without declaring an output budget, the request passes as usual.
	r3 := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"glm-5.3-flash","previous_response_id":"`+id+`","input":"again"}`)
	if r3.Code != http.StatusOK {
		t.Fatalf("without max_output_tokens it should return 200, got %d: %s", r3.Code, r3.Body.String())
	}
}
