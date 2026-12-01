package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"autodeepai/internal/core/model"
)

// mustErr builds an upstream error with the given status and body (depends on the leaf package model, not deepai).
func mustErr(t *testing.T, status int, body string) *model.HTTPError {
	t.Helper()
	return &model.HTTPError{Op: "upstream inference", Status: status, Body: []byte(body)}
}

// TestEnsureSystemMessageAddsOnlyWhenMissing locks in "preset shape only adds system".
func TestEnsureSystemMessageAddsOnlyWhenMissing(t *testing.T) {
	body := []byte(`{"model":"m","temperature":0.3,"messages":[{"role":"user","content":"hi"}]}`)
	out, inserted := EnsureSystemMessage(body, "")
	if !inserted {
		t.Fatal("missing system should insert")
	}
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("output is not valid JSON: %v", err)
	}
	msgs := payload["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages length = %d, want 2", len(msgs))
	}
	if msgs[0].(map[string]any)["role"] != "system" {
		t.Fatalf("first should be system: %#v", msgs[0])
	}
	// Other fields must stay as-is (no trimming like ChatBodyFallback).
	if payload["temperature"].(float64) != 0.3 {
		t.Fatalf("temperature rewritten: %#v", payload["temperature"])
	}
	if !bytes.Contains(out, []byte(`"model":"m"`)) {
		t.Fatalf("model lost: %s", out)
	}

	// Leave it alone when system (or developer) already exists.
	for _, role := range []string{"system", "developer"} {
		with := []byte(`{"model":"m","messages":[{"role":"` + role + `","content":"s"},{"role":"user","content":"hi"}]}`)
		out2, inserted := EnsureSystemMessage(with, "")
		if inserted {
			t.Fatalf("existing %s should mean no insert", role)
		}
		if !bytes.Equal(out2, with) {
			t.Fatalf("existing %s should mean no body rewrite", role)
		}
	}

	// Invalid / empty messages: no insert, return false.
	for _, bad := range []string{`not json`, `{}`, `{"messages":[]}`} {
		if _, ins := EnsureSystemMessage([]byte(bad), ""); ins {
			t.Fatalf("body=%q should not insert", bad)
		}
	}
}

// Moved from internal/deepai: shape inference and the field whitelist belong to the protocol layer.

// 400 shape rejection -> desktop field whitelist + add system message.
func TestChatBodyFallback(t *testing.T) {
	body := []byte(`{"model":"m","stream":true,"user":"u1","messages":[{"role":"user","content":"hi"}],"tools":[]}`)
	rejected := mustErr(t, http.StatusBadRequest,
		`{"error":{"message":"This request is not one DeepAI Code sends.","code":"invalid_request_error"}}`)
	if !rejected.BodyRejected() {
		t.Fatal("should be recognized as a body-shape rejection")
	}

	out, ok := ChatBodyFallback(body, "")
	if !ok {
		t.Fatal("parsable messages should allow fallback")
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("fallback result is not valid JSON: %v", err)
	}
	if _, exists := got["user"]; exists {
		t.Fatal("fields outside the whitelist should be dropped")
	}
	if got["stream"] != true || got["model"] != "m" {
		t.Fatalf("whitelisted fields should be kept: %#v", got)
	}
	msgs, _ := got["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("one system message should be inserted, got %d", len(msgs))
	}
	if role, _ := msgs[0].(map[string]any)["role"].(string); role != "system" {
		t.Fatalf("first should be system, got %q", role)
	}

	if _, ok := ChatBodyFallback([]byte(`{"model":"m"}`), ""); ok {
		t.Fatal("no messages should mean no fallback")
	}
}

// A request already carrying system should not get a duplicate insert.
func TestChatBodyFallbackKeepsExistingSystem(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":"hi"}]}`)
	out, ok := ChatBodyFallback(body, "")
	if !ok {
		t.Fatal("should allow fallback")
	}
	var got map[string]any
	_ = json.Unmarshal(out, &got)
	if msgs, _ := got["messages"].([]any); len(msgs) != 2 {
		t.Fatalf("no extra system should be inserted, got %d", len(msgs))
	}
}

// Shape fallback must not casually change sampling: seed / service_tier / stream_options
// change sampling and usage reporting, and fingerprint checks may even switch to a candidate model.
// store is a field the desktop sends on every request and must be kept too.
func TestChatBodyFallbackKeepsSamplingFields(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],` +
		`"seed":7,"service_tier":"flex","stream":true,"store":false,` +
		`"stream_options":{"include_usage":true},"presence_penalty":0.5,"user":"u1"}`)
	out, ok := ChatBodyFallback(body, "")
	if !ok {
		t.Fatal("should allow fallback")
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("fallback result is not JSON: %v", err)
	}
	for _, k := range []string{"seed", "service_tier", "stream_options", "store"} {
		if _, exists := got[k]; !exists {
			t.Errorf("whitelist dropped %s, which changes sampling or usage reporting", k)
		}
	}
	if v, exists := got["store"]; exists && v != false {
		t.Errorf("store should be kept verbatim, got %#v", v)
	}
	for _, k := range []string{"presence_penalty", "user"} {
		if _, exists := got[k]; exists {
			t.Errorf("non-desktop field %s should still be stripped", k)
		}
	}
}

// TestHasSystemMessageIgnoresMalformed covers dirty data in messages.
func TestHasSystemMessageIgnoresMalformed(t *testing.T) {
	cases := []struct {
		name string
		msgs []any
		want bool
	}{
		{"empty", nil, false},
		{"only user", []any{map[string]any{"role": "user"}}, false},
		{"system", []any{map[string]any{"role": "system"}}, true},
		{"developer counts too", []any{map[string]any{"role": "developer"}}, true},
		{"non-object entries skipped", []any{"oops", 42, nil, map[string]any{"role": "system"}}, true},
		{"role not a string", []any{map[string]any{"role": 7}}, false},
		{"case sensitive", []any{map[string]any{"role": "System"}}, false},
	}
	for _, c := range cases {
		if got := hasSystemMessage(c.msgs); got != c.want {
			t.Errorf("%s: hasSystemMessage()=%v, want %v", c.name, got, c.want)
		}
	}
}

// TestChatBodyFallbackDirtyMessages covers fallback even with non-object entries in messages.
func TestChatBodyFallbackDirtyMessages(t *testing.T) {
	body := []byte(`{"model":"m","messages":["oops",{"role":"user","content":"hi"}]}`)
	out, ok := ChatBodyFallback(body, "custom prompt")
	if !ok {
		t.Fatal("non-empty messages should allow fallback")
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("fallback result is not valid JSON: %v", err)
	}
	msgs, _ := got["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("one system should be inserted, got %d", len(msgs))
	}
	first, _ := msgs[0].(map[string]any)
	if first["role"] != "system" || first["content"] != "custom prompt" {
		t.Fatalf("custom prompt not applied: %#v", first)
	}

	if _, ok := ChatBodyFallback([]byte(`not json`), ""); ok {
		t.Fatal("invalid JSON should not fall back")
	}
	if _, ok := ChatBodyFallback([]byte(`{"messages":{}}`), ""); ok {
		t.Fatal("non-array messages should not fall back")
	}
	if _, ok := ChatBodyFallback([]byte(`{"messages":[]}`), ""); ok {
		t.Fatal("empty messages should not fall back")
	}
}
