package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"autodeepai/internal/core/poolsvc"
	"autodeepai/internal/core/store"
	"autodeepai/internal/platform/jsonx"
	"autodeepai/internal/upstream/deepai"
)

// ctxT returns a test context with a timeout.
func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// timeAgo returns a point in time d in the past (used to create expired bindings).
func timeAgo(d time.Duration) time.Time { return time.Now().Add(-d) }

// httptestRequestWithHeader builds a request carrying only the given header.
func httptestRequestWithHeader(name, value string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set(name, value)
	return req
}

// --- Regression tests for protocol fixes (v0.1.8) ---

// TestAnthropicStreamErrorOmitsTerminalEvents locks in the "error terminates the stream" semantics.
//
// In Anthropic's event model `error` is a terminal event: message_delta / message_stop must not
// follow it. The old implementation appended a message_delta after the error anyway (writing
// stop_reason as end_turn), declaring a stream that failed mid-flight as a normal end - a
// client would treat a half-delivered tool call as success.
func TestAnthropicStreamErrorOmitsTerminalEvents(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// Declare a Content-Length longer than what is actually written: the client reads
		// io.ErrUnexpectedEOF, the same shape as an upstream mid-stream disconnect.
		w.Header().Set("Content-Length", "4096")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"half\"}}]}\n\n")
		w.(http.Flusher).Flush()
	})
	s, key := newTestServer(t, u)

	body := `{"model":"claude-sonnet-4","max_tokens":64,"stream":true,
	  "messages":[{"role":"user","content":"hi"}]}`
	rec := do(t, s, http.MethodPost, "/v1/messages", key, body)

	events := sseEvents(t, rec.Body.String())
	names := eventNames(events)
	sawError := false
	for _, n := range names {
		switch n {
		case "error":
			sawError = true
		case "message_delta", "message_stop":
			t.Fatalf("%q should not be sent after an error: %v", n, names)
		}
	}
	if !sawError {
		t.Fatalf("an interrupted stream should produce an error event: %v", names)
	}
}

// TestResponsesStreamCachedTokens verifies cached-token counts pass through into the Responses usage.
//
// The upstream sends `prompt_tokens_details.cached_tokens` in the final frame; the old
// implementation hardcoded it to 0, so every client on the Responses protocol saw a permanent
// 0% cache hit rate.
func TestResponsesStreamCachedTokens(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		chunks := []string{
			`{"choices":[{"index":0,"delta":{"content":"hi"}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11,"prompt_tokens_details":{"cached_tokens":6}}}`,
			`[DONE]`,
		}
		for _, c := range chunks {
			_, _ = io.WriteString(w, "data: "+c+"\n\n")
			w.(http.Flusher).Flush()
		}
	})
	s, key := newTestServer(t, u)

	body := `{"model":"glm-5.3-flash","stream":true,"input":"hi"}`
	rec := do(t, s, http.MethodPost, "/v1/responses", key, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	var cached float64 = -1
	for _, e := range sseEvents(t, rec.Body.String()) {
		m := e.JSON(t)
		// response.completed nests usage inside the response object.
		resp, ok := m["response"].(map[string]any)
		if !ok {
			continue
		}
		usage, ok := resp["usage"].(map[string]any)
		if !ok {
			continue
		}
		details, ok := usage["input_tokens_details"].(map[string]any)
		if !ok {
			continue
		}
		if v, ok := details["cached_tokens"].(float64); ok {
			cached = v
		}
	}
	if cached != 6 {
		t.Fatalf("input_tokens_details.cached_tokens = %v, want 6 (the upstream already sent it)", cached)
	}
}

// TestStickyPersistsAcrossRestart verifies the binding table uses a sidecar file and survives restarts.
//
// Bindings are a cache: losing them does not break correctness, but relearning on every restart
// flushes the prefix cache once per upgrade, so they must be persisted.
func TestStickyPersistsAcrossRestart(t *testing.T) {
	s, _ := newTestServer(t, nil)
	fillPool(t, s, 2)
	s.Pool.BindSticky("sess-restart", "acc-1")
	s.Pool.FlushSticky()

	// Reopen a Server on the same state file: the binding should already be there.
	s2 := New(s.Store)
	defer s2.Close(ctxT(t))
	if got := s2.Pool.StickyAccount("sess-restart"); got != "acc-1" {
		t.Fatalf("binding after restart = %q, want acc-1", got)
	}
	if n := s2.Pool.Bindings(); n != 1 {
		t.Fatalf("binding count after restart = %d, want 1", n)
	}
}

// TestStickySkipsExpiredOnLoad verifies expired bindings are dropped at load time.
func TestStickySkipsExpiredOnLoad(t *testing.T) {
	s, _ := newTestServer(t, nil)
	fillPool(t, s, 2)
	if err := s.Store.SaveSticky(map[string]store.StickyBinding{
		"old": {AccountID: "acc-0", At: timeAgo(poolsvc.StickyTTL * 2).Unix()},
		"new": {AccountID: "acc-1", At: time.Now().Unix()},
	}); err != nil {
		t.Fatalf("SaveSticky: %v", err)
	}

	s2 := New(s.Store)
	defer s2.Close(ctxT(t))
	if got := s2.Pool.StickyAccount("old"); got != "" {
		t.Fatalf("an expired binding should not be restored, got %q", got)
	}
	if got := s2.Pool.StickyAccount("new"); got != "acc-1" {
		t.Fatalf("a valid binding was not restored, got %q", got)
	}
}

// TestUpstreamLaneDrift verifies the lane_version returned by /theos becomes an observable signal.
//
// Since 2026-11-19 the upstream allows everything <=7, so /models probing can no longer detect
// "the client has moved lanes"; lane_version is the only signal and must be visible in /health
// and the metrics.
func TestUpstreamLaneDrift(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != deepai.ModelBasePath+deepai.PathTheos {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"enabled":true,"balance":"1","lane_version":9}`)
	})
	s, _ := newTestServer(t, u)

	acct := s.Store.Account("acc-1")
	if _, err := s.Up.Theos(ctxT(t), acct); err != nil {
		t.Fatalf("Theos: %v", err)
	}
	if got := s.UpstreamLane(); got != 9 {
		t.Fatalf("UpstreamLane = %d, want 9", got)
	}
	drift := s.LaneDrift()
	if drift <= 0 {
		t.Fatalf("upstream 9 > gateway %s, drift should be positive, got %d", s.CurrentLane(), drift)
	}

	rec := do(t, s, http.MethodGet, "/health", "", "")
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("parse /health: %v", err)
	}
	if out["lane_upstream"].(float64) != 9 || out["lane_drift"].(float64) != float64(drift) {
		t.Fatalf("bad /health lane fields: %#v", out)
	}
}

// TestSessionAffinityDerivation verifies clients without session headers still get a stable
// affinity (both the prefix-cache partition and pick stickiness rely on it): Claude Code and
// plain OpenAI SDK callers send no session header, yet the two request shapes differ.
func TestSessionAffinityDerivation(t *testing.T) {
	base := map[string]any{
		"model":  "glm-5.3-flash",
		"system": "you are an assistant",
		"messages": []any{
			map[string]any{"role": "system", "content": "you are an assistant"},
			map[string]any{"role": "user", "content": "turn 1"},
		},
		"tools": []any{map[string]any{"name": "f"}},
	}
	next := map[string]any{
		"model":  "glm-5.3-flash",
		"system": "you are an assistant",
		"messages": []any{
			map[string]any{"role": "system", "content": "you are an assistant"},
			map[string]any{"role": "user", "content": "turn 1"},
			map[string]any{"role": "assistant", "content": "ans"},
			map[string]any{"role": "user", "content": "turn 2"},
		},
		"tools": []any{map[string]any{"name": "f"}},
	}
	other := map[string]any{
		"model":  "glm-5.3-flash",
		"system": "another persona",
		"messages": []any{
			map[string]any{"role": "system", "content": "another persona"},
			map[string]any{"role": "user", "content": "turn 1"},
		},
		"tools": []any{map[string]any{"name": "f"}},
	}

	a1 := sessionAffinity(nil, base)
	a2 := sessionAffinity(nil, next)
	a3 := sessionAffinity(nil, other)
	if a1 == "" || !affinityPattern.MatchString(a1) {
		t.Fatalf("derived affinity is invalid: %q", a1)
	}
	if a1 != a2 {
		t.Fatalf("the same session (only growing user turns) should keep the same affinity: %q vs %q", a1, a2)
	}
	if a1 == a3 {
		t.Fatalf("a different system should yield a different affinity: %q", a1)
	}

	// A caller-supplied session header wins.
	req := httptestRequestWithHeader("X-Session-Affinity", "client-sess")
	if got := sessionAffinity(req, base); got != "client-sess" {
		t.Fatalf("the caller's session header should take priority, got %q", got)
	}

	// Responses shape: the system prompt is in instructions, the body in input;
	// changing only user turns must not change the affinity.
	resp1 := map[string]any{
		"model":        "glm-5.3-flash",
		"instructions": "you are an assistant",
		"input":        []any{map[string]any{"role": "user", "content": "turn 1"}},
		"tools":        []any{map[string]any{"name": "f"}},
	}
	resp2 := map[string]any{
		"model":        "glm-5.3-flash",
		"instructions": "you are an assistant",
		"input": []any{
			map[string]any{"role": "user", "content": "turn 1"},
			map[string]any{"role": "user", "content": "turn 2"},
		},
		"tools": []any{map[string]any{"name": "f"}},
	}
	r1, r2 := sessionAffinity(nil, resp1), sessionAffinity(nil, resp2)
	if r1 == "" || r1 != r2 {
		t.Fatalf("the Responses shape should yield a stable affinity: %q vs %q", r1, r2)
	}
}

// TestSessionAffinitySkipsBareRequests verifies "bare" requests with no cacheable prefix do not derive one.
//
// Otherwise a lone "hi" (no system, no tools) would also derive the same affinity, pinning a
// large number of unrelated short requests onto one account - that is load concentration, not
// cache hits.
func TestSessionAffinitySkipsBareRequests(t *testing.T) {
	bare := map[string]any{
		"model":    "glm-5.3-flash",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	if got := sessionAffinity(nil, bare); got != "" {
		t.Fatalf("a bare request should not derive an affinity, got %q", got)
	}
	// Tools make the prefix cacheable, so it should derive.
	withTools := map[string]any{
		"model":    "glm-5.3-flash",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"tools":    []any{map[string]any{"name": "f"}},
	}
	if got := sessionAffinity(nil, withTools); got == "" {
		t.Fatal("a request with tools should derive an affinity")
	}
}

// --- issue #5: context / amnesia ---

// TestResponsesStatefulRejectedWhenHistoryMissing locks in "no more silently dropping history".
//
// Non-openai-responses models go through the chat synthesis path, which only has what is in
// input; if previous_response_id were ignored, the client would believe the continuation
// succeeded while the model only sees the current turn.
func TestResponsesStatefulRejectedWhenHistoryMissing(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the upstream should not be hit when history is missing, path %s", r.URL.Path)
		w.WriteHeader(http.StatusOK)
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"glm-5.3-flash","previous_response_id":"resp_abc","input":"What is CODE?"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "unsupported_parameter") ||
		!strings.Contains(rec.Body.String(), "previous_response_id") {
		t.Fatalf("the error should name the field and type: %s", rec.Body.String())
	}
	if n := s.metrics.Snapshot().Stateful["rejected"]; n != 1 {
		t.Fatalf("rejection count = %d, want 1", n)
	}
}

// TestResponsesStatefulForwardedOnResponsesModel verifies the passthrough branch does not rewrite fields.
//
// Models like gpt-6-astra are handled by the upstream /responses; the gateway forwards as-is
// and only logs: whether continuation works is the upstream's call (as of 2026-11-19 that model
// kept returning 429, still unverified).
func TestResponsesStatefulForwardedOnResponsesModel(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_2","object":"response","status":"completed","output_text":"ok"}`)
	})
	s, key := newTestServer(t, u)
	s.Store.SetModels([]deepai.Model{{ID: "resp-model", API: "openai-responses"}}, "resp-model")

	rec := do(t, s, http.MethodPost, "/v1/responses", key,
		`{"model":"resp-model","previous_response_id":"resp_1","input":"and then?"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	last := u.last(t)
	if last.Path != deepai.ModelBasePath+deepai.PathResponses {
		t.Fatalf("it should pass through to the upstream /responses, got %q", last.Path)
	}
	if got, _ := last.Payload["previous_response_id"].(string); got != "resp_1" {
		t.Fatalf("previous_response_id was rewritten/dropped: %#v", last.Payload["previous_response_id"])
	}
	if n := s.metrics.Snapshot().Stateful["previous_response_id"]; n != 1 {
		t.Fatalf("previous_response_id count = %d, want 1", n)
	}
}

// TestChatMultiTurnHistoryPreserved verifies multi-turn history passes through verbatim (the
// gateway neither rewrites nor truncates).
func TestChatMultiTurnHistoryPreserved(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ALPHA-7"}}]}`)
	})
	s, key := newTestServer(t, u)

	body := `{"model":"glm-5.3-flash","stream":false,"messages":[
	  {"role":"system","content":"Remember CODE=ALPHA-7."},
	  {"role":"user","content":"What is CODE?"},
	  {"role":"assistant","content":"ALPHA-7"},
	  {"role":"user","content":"Again?"}]}`
	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	msgs, _ := u.last(t).Payload["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("the upstream received %d messages, want 4 (history was truncated): %s", len(msgs), string(u.last(t).Body))
	}
	first, _ := msgs[0].(map[string]any)
	if jsonx.StrOf(first["content"]) != "Remember CODE=ALPHA-7." {
		t.Fatalf("the system content was rewritten: %v", first["content"])
	}
}

// TestAnthropicMultiTurnToolsPreserved covers the Anthropic multi-turn + tool result conversion.
func TestAnthropicMultiTurnToolsPreserved(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	})
	s, key := newTestServer(t, u)

	body := `{"model":"claude-sonnet-5-5","max_tokens":64,"messages":[
	  {"role":"user","content":"check the weather"},
	  {"role":"assistant","content":[
	    {"type":"text","text":"let me look"},
	    {"type":"tool_use","id":"call_1","name":"get_weather","input":{"city":"SF"}}]},
	  {"role":"user","content":[
	    {"type":"tool_result","tool_use_id":"call_1","content":"sunny 26C"},
	    {"type":"text","text":"should I take an umbrella?"}]}]}`
	rec := do(t, s, http.MethodPost, "/v1/messages", key, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	msgs, _ := u.last(t).Payload["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("the upstream received %d messages, want 4 (user/assistant(tool_use)/tool/user): %s", len(msgs), string(u.last(t).Body))
	}
	assistant, _ := msgs[1].(map[string]any)
	if _, ok := assistant["tool_calls"]; !ok {
		t.Fatalf("the assistant message is missing tool_calls: %v", assistant)
	}
	tool, _ := msgs[2].(map[string]any)
	if jsonx.StrOf(tool["role"]) != "tool" || jsonx.StrOf(tool["tool_call_id"]) != "call_1" {
		t.Fatalf("invalid tool message: %v", tool)
	}
	last, _ := msgs[3].(map[string]any)
	if jsonx.StrOf(last["role"]) != "user" {
		t.Fatalf("text after a tool_result should become a user message: %v", last)
	}
}

// TestHistoryStats covers the history size statistics in logs (excluding message bodies).
func TestHistoryStats(t *testing.T) {
	msgs, sys := historyStats(map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "s"},
			map[string]any{"role": "user", "content": "u"},
		},
	})
	if msgs != 2 || !sys {
		t.Fatalf("messages shape: msgs=%d sys=%v", msgs, sys)
	}

	msgs, sys = historyStats(map[string]any{
		"instructions": "s",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "u"},
			map[string]any{"type": "function_call", "call_id": "c", "name": "f"},
		},
	})
	if msgs != 1 || !sys {
		t.Fatalf("responses shape: msgs=%d sys=%v", msgs, sys)
	}

	msgs, sys = historyStats(map[string]any{"input": "hi"})
	if msgs != 1 || sys {
		t.Fatalf("input shorthand: msgs=%d sys=%v", msgs, sys)
	}
}

// TestShapeFallbackKeepsHistory verifies the "shape fallback retry" does not eat the history.
//
// The fallback path trims non-whitelisted fields (things like user are dropped), but messages
// must be kept verbatim - otherwise one 400 fallback could truncate a multi-turn conversation
// into a single turn, looking like "amnesia" again.
func TestShapeFallbackKeepsHistory(t *testing.T) {
	var calls atomic.Int64
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, deepai.PathTheos) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"enabled":true,"lane_version":7}`)
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"This request is not one DeepAI Code sends.",`+
				`"code":"invalid_request_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	})
	s, key := newTestServer(t, u)

	body := `{"model":"glm-5.3-flash","stream":false,"messages":[
	  {"role":"user","content":"turn-1"},
	  {"role":"assistant","content":"reply-1"},
	  {"role":"user","content":"turn-2"}],"user":"u1"}`
	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if calls.Load() != 2 {
		t.Fatalf("it should retry once, got %d calls", calls.Load())
	}
	msgs, _ := u.last(t).Payload["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("after the fallback retry %d messages, want 4 (3 history + the inserted system): %s", len(msgs), string(u.last(t).Body))
	}
	// Order: system first, the rest in original order (turn order must not be shuffled).
	wantRoles := []string{"system", "user", "assistant", "user"}
	for i, mv := range msgs {
		m, _ := mv.(map[string]any)
		if got := jsonx.StrOf(m["role"]); got != wantRoles[i] {
			t.Fatalf("message %d role = %q, want %q", i, got, wantRoles[i])
		}
	}
	if got := jsonx.StrOf(msgs[2].(map[string]any)["content"]); got != "reply-1" {
		t.Fatalf("the history body was rewritten: %q", got)
	}
}

// TestPrefixFingerprintTracksCacheablePrefix locks in the "prefix fingerprint" decision boundary.
//
// It answers one question: is the **cacheable prefix** the client sent this turn (model +
// system + tools) the same segment as last turn? Growing user turns does not count as a change
// (conversations naturally get longer), but a one-byte change in system or tools does - the
// upstream prefix cache matches by byte prefix exactly.
func TestPrefixFingerprintTracksCacheablePrefix(t *testing.T) {
	base := map[string]any{
		"model":  "glm-5.3-flash",
		"system": "you are a code assistant",
		"messages": []any{
			map[string]any{"role": "system", "content": "you are a code assistant"},
			map[string]any{"role": "user", "content": "turn 1"},
		},
		"tools": []any{map[string]any{"name": "read_file"}},
	}
	next := map[string]any{
		"model":  "glm-5.3-flash",
		"system": "you are a code assistant",
		"messages": []any{
			map[string]any{"role": "system", "content": "you are a code assistant"},
			map[string]any{"role": "user", "content": "turn 1"},
			map[string]any{"role": "assistant", "content": "done"},
			map[string]any{"role": "user", "content": "turn 2"},
		},
		"tools": []any{map[string]any{"name": "read_file"}},
	}
	toolsChanged := map[string]any{
		"model":    "glm-5.3-flash",
		"system":   "you are a code assistant",
		"messages": base["messages"],
		"tools":    []any{map[string]any{"name": "read_file"}, map[string]any{"name": "write_file"}},
	}
	systemChanged := map[string]any{
		"model":  "glm-5.3-flash",
		"system": "you are a code assistant (it is now 10:31)",
		"messages": []any{
			map[string]any{"role": "system", "content": "you are a code assistant (it is now 10:31)"},
			map[string]any{"role": "user", "content": "turn 1"},
		},
		"tools": []any{map[string]any{"name": "read_file"}},
	}

	p1 := prefixFingerprint(base)
	if p1 == "" || p1[:3] != "pf-" {
		t.Fatalf("invalid prefix fingerprint: %q", p1)
	}
	if p2 := prefixFingerprint(next); p1 != p2 {
		t.Fatalf("growing only user turns must not change the prefix fingerprint: %q vs %q", p1, p2)
	}
	if got := prefixFingerprint(toolsChanged); got == p1 {
		t.Fatal("tools changed but the prefix fingerprint did not - hit-rate attribution breaks")
	}
	if got := prefixFingerprint(systemChanged); got == p1 {
		t.Fatal("system changed but the prefix fingerprint did not - hit-rate attribution breaks")
	}

	// It shares the digest with sessionAffinity: the derived session id is aa1-<the same hex>.
	if a := sessionAffinity(nil, base); a[4:] != p1[3:] {
		t.Fatalf("affinity and prefix should be based on the same digest: %q vs %q", a, p1)
	}
	// A bare request (no system / tools) has no cacheable prefix; neither value should be set.
	bare := map[string]any{"model": "glm-5.3-flash", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	if got := prefixFingerprint(bare); got != "" {
		t.Fatalf("a bare request should have no prefix fingerprint, got %q", got)
	}
}
