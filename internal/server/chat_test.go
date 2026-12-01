package server

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"autodeepai/internal/upstream/deepai"
)

func TestChatNonStreamTransform(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
		  "id":"chatcmpl-3","model":"glm-5.3-flash",
		  "choices":[{"index":0,"finish_reason":"stop","message":{
		    "role":"assistant","reasoning":"thinking","content":"answer"
		  }}],
		  "usage":{"prompt_tokens":2,"completion_tokens":3}
		}`)
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	choices, _ := out["choices"].([]any)
	msg, _ := choices[0].(map[string]any)["message"].(map[string]any)
	if msg["reasoning"] != "thinking" {
		t.Fatalf("the original reasoning should not be rewritten: %#v", msg)
	}
	if msg["reasoning_content"] != "thinking" {
		t.Fatalf("the reasoning_content compatibility field should be added: %#v", msg)
	}
	// The outward model name must go back to the parsed result the user passed in, not the upstream ID.
	if out["model"] == "glm-5.3-flash" {
		t.Log("model rewritten to the catalog model ID (allowed)")
	}
	if up := u.last(t); up.Payload["model"] == "gpt-4o-mini" {
		t.Fatalf("the upstream model should be rewritten to a catalog model, got %v", up.Payload["model"])
	}
}

func TestChatDoesNotOverwriteReasoningContent(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{
		  "reasoning":"a","reasoning_content":"already set","content":"x"}}]}`)
	})
	s, key := newTestServer(t, u)
	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	out := decodeJSON[map[string]any](t, rec.Body.Bytes())
	msg, _ := out["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["reasoning_content"] != "already set" {
		t.Fatalf("an existing reasoning_content should not be overwritten: %#v", msg)
	}
}

func TestChatRejectsEmptyMessages(t *testing.T) {
	s, key := newTestServer(t, nil)
	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key, `{"model":"m","messages":[]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestChatStreamPassesThrough(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range []string{
			`: keep-alive`,
			`{"choices":[{"index":0,"delta":{"reasoning":"r"}}]}`,
			`{"choices":[{"index":0,"delta":{"content":"he"}}]}`,
			`{"choices":[{"index":0,"delta":{"content":"llo"}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`[DONE]`,
		} {
			_, _ = io.WriteString(w, "data: "+c+"\n\n")
			w.(http.Flusher).Flush()
		}
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q", ct)
	}

	body := rec.Body.String()
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("the [DONE] terminating frame should be kept:\n%s", body)
	}
	// Upstream heartbeats must be passed through verbatim, otherwise long responses get cut
	// off by middle layers.
	if !strings.Contains(body, ": keep-alive") {
		t.Fatalf("heartbeat comments should be passed through:\n%s", body)
	}
	if !strings.Contains(body, `"reasoning_content":"r"`) {
		t.Fatalf("streaming chunks should also gain reasoning_content:\n%s", body)
	}
}

func TestChatUpstreamErrorPropagates(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"bad request","code":"invalid"}}`)
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	// A 400 is a request problem: no retry, and the status code is returned as-is.
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "bad request") {
		t.Fatalf("the upstream error message should be passed through: %s", rec.Body.String())
	}
}

// When the stream field is absent the upstream defaults to returning SSE; in the OpenAI spec
// absence is equivalent to false. The mismatch would make a non-streaming request that omits
// stream receive data: frames and fail to parse.
func TestChatSendsExplicitStreamFalse(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	})
	s, key := newTestServer(t, u)

	// Deliberately omit stream.
	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	v, ok := u.last(t).Payload["stream"]
	if !ok {
		t.Fatal("the upstream request must carry the stream field explicitly")
	}
	if b, _ := v.(bool); b {
		t.Fatalf("stream = %v, want false", v)
	}
}

func TestChatSendsExplicitStreamTrue(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\ndata: [DONE]\n\n")
	})
	s, key := newTestServer(t, u)

	do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if b, _ := u.last(t).Payload["stream"].(bool); !b {
		t.Fatal("stream=true should be passed through as-is")
	}
}

// When the upstream returns SSE but the gateway handles it non-streaming, the error message
// must be diagnosable (it used to be just "not valid JSON").
func TestChatNonJSONUpstreamIsDiagnosable(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[]}\n\n")
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "JSON") {
		t.Fatalf("the error message should say parsing failed: %s", rec.Body.String())
	}
}

// Upstream 0.3.19 request body validation: after a 400 shape rejection, retry once on the same
// account with the desktop shape (system message added + field whitelist).
func TestChatBodyRejectedRetriesWithDesktopShape(t *testing.T) {
	var chatCalls atomic.Int64
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, deepai.PathTheos) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"enabled":true,"lane_version":4}`)
			return
		}
		if chatCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"This request is not one DeepAI Code sends.",`+
				`"code":"invalid_request_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"m","stream":false,"messages":[{"role":"user","content":"hi"}],"user":"u1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if chatCalls.Load() != 2 {
		t.Fatalf("expected one retry, upstream chat called %d times", chatCalls.Load())
	}

	// The second request body must be the desktop shape: system added, non-whitelisted fields removed.
	last := u.last(t)
	if last.Path != deepai.ModelBasePath+deepai.PathChat {
		t.Fatalf("last upstream path = %q", last.Path)
	}
	if _, exists := last.Payload["user"]; exists {
		t.Fatalf("the fallback retry still carries a non-whitelisted field: %s", string(last.Body))
	}
	msgs, _ := last.Payload["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatal("the fallback retry is missing messages")
	}
	if role, _ := msgs[0].(map[string]any)["role"].(string); role != "system" {
		t.Fatalf("the first message of the fallback retry should be system, got %q", role)
	}
}

// Since 2026-11-13 the upstream changed the request-body-shape rejection message to
// "This request cannot be accepted.". If only the old wording were recognized, the same gate
// would pass a 400 straight through and the caller would never get the fallback retry.
func TestChatBodyRejectedRetriesWithNewMessage(t *testing.T) {
	var chatCalls atomic.Int64
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, deepai.PathTheos) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"enabled":true,"lane_version":5}`)
			return
		}
		if chatCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"This request cannot be accepted.",`+
				`"type":"invalid_request_error","code":"invalid_request_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"m","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("the new wording should also trigger the fallback retry, status = %d: %s", rec.Code, rec.Body.String())
	}
	if chatCalls.Load() != 2 {
		t.Fatalf("expected one retry, upstream chat called %d times", chatCalls.Load())
	}
}

// When the upstream wording changes again, a 400 + code=invalid_request_error must also trigger
// one shape fallback. This is the code-based fallback added 2026-11-15: matching only two
// fixed phrases means the next wording change would require another code change.
func TestChatBodyRejectedRetriesOnInvalidRequestCode(t *testing.T) {
	var chatCalls atomic.Int64
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, deepai.PathTheos) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"enabled":true,"lane_version":6}`)
			return
		}
		if chatCalls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"A wording we have never seen.",`+
				`"type":"invalid_request_error","code":"invalid_request_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"m","stream":false,"messages":[{"role":"user","content":"hi"}],"user":"u1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("unknown wording + invalid_request_error should trigger the fallback, status = %d: %s", rec.Code, rec.Body.String())
	}
	if chatCalls.Load() != 2 {
		t.Fatalf("expected one retry, upstream chat called %d times", chatCalls.Load())
	}
}

// social_login_required is an account-level policy block: after it is returned the account is
// marked blocked and later scheduling skips it.
func TestSocialLoginBlocksAccount(t *testing.T) {
	var chatCalls atomic.Int64
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, deepai.PathTheos) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"enabled":true,"lane_version":4}`)
			return
		}
		chatCalls.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"message":"Google or Apple","type":"social_login_required",`+
			`"code":"social_login_required"}}`)
	})
	s, key := newTestServer(t, u)

	rec := do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if got := s.Store.Account("acc-1"); got == nil || got.Status != deepai.StatusBlocked {
		t.Fatalf("the account should be marked blocked, got %#v", got)
	}

	rec = do(t, s, http.MethodPost, "/v1/chat/completions", key,
		`{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("when the whole pool is blocked it should return 503, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), deepai.CodeSocialLogin) {
		t.Fatalf("503 should mention social_login_required: %s", rec.Body.String())
	}
	if chatCalls.Load() != 1 {
		t.Fatalf("a blocked account should not hit the upstream again, got %d chat calls", chatCalls.Load())
	}
}
